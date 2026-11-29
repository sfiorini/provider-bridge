// Package server serves the Provider Bridge inbound wire protocols.
//
// This file implements the ordered attempt coordinator: the single place that
// decides which member of a managed route wrapper serves a request. It owns
//
//   - eligibility filtering (inbound wire × upstream protocol × feature),
//   - attempt-local state (fresh request copy, cancellation scope, side-effect
//     tracking, response-commit tracking),
//   - health: durable quota/quarantine state plus ephemeral transport
//     cooldowns, keyed by credential generation so a rotated key recovers
//     immediately,
//   - half-open leases so a cooling scope admits exactly one probe at a time,
//   - and the aggregate terminal error (400 / 429 + Retry-After / 503 / 504).
//
// The coordinator never executes a provider call itself: a caller supplies one
// attempt closure that runs a single member and reports whether it committed a
// response. That keeps the protocol handlers in charge of their own wire shape
// while every retry decision stays in one reviewed place.
//
// 4C (ACP) plugs in through the same seam: an ACP member is another
// attemptMechanism whose attempt closure streams runner updates into the same
// staging/commit boundary. Nothing in this file needs to know about ACP.

package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"providerbridge/internal/config"
	"providerbridge/internal/extension/plugin"
	"providerbridge/internal/format"
	"providerbridge/internal/protocol/openai"
	"providerbridge/internal/service/provider"
	"providerbridge/internal/service/runtime"
	"providerbridge/internal/service/store"
	"providerbridge/internal/session"
)

// ============================================================================
// Tunables
// ============================================================================

const (
	// quotaCooldownFloor is the cooldown for a quota rejection without a
	// Retry-After hint. It doubles on consecutive failures.
	quotaCooldownFloor = 30 * time.Second
	// quotaCooldownCeiling bounds the doubled quota cooldown.
	quotaCooldownCeiling = 5 * time.Minute
	// transportCooldownFloor is the initial backoff after a replay-safe
	// transport/5xx failure. It doubles up to transportCooldownCeiling.
	transportCooldownFloor = 2 * time.Second
	// transportCooldownCeiling bounds the doubled transport cooldown.
	transportCooldownCeiling = time.Minute
	// quarantineProbeAfter is how long a quarantined scope waits before it
	// admits a single half-open probe on live traffic.
	quarantineProbeAfter = 60 * time.Second
	// halfOpenLeaseTTL bounds a half-open probe so a crashed probe cannot
	// block the scope forever.
	halfOpenLeaseTTL = 30 * time.Second
	// halfOpenLeaseRenewDivisor sets how often a live probe re-asserts its lease:
	// TTL/3 leaves two renewal windows of slack before the lease could expire.
	halfOpenLeaseRenewDivisor = 3
	// halfOpenLeaseLifetimeCap bounds how long a deferred settlement may keep
	// RENEWING its leases. Renewal must not make a probe immortal: a renderer that
	// dies without settling stops renewing at this cap, the lease then expires,
	// and the scope is probed again. It is deliberately longer than the default
	// attempt timeout, because a slow consumer may legitimately still be reading.
	halfOpenLeaseLifetimeCap = 10 * time.Minute
	// defaultAttemptTimeout bounds one member attempt. The request deadline
	// always wins; this only stops a hung member from consuming the whole
	// request budget.
	defaultAttemptTimeout = 5 * time.Minute
	// defaultFirstContentBudget bounds the time an attempt may spend in
	// lifecycle-only output before its first semantic content. A member that
	// pings forever without producing content fails the attempt pre-commit.
	defaultFirstContentBudget = 90 * time.Second
	// stagedAttemptLimit bounds pre-commit staging. Overflow fails the
	// attempt before anything is written to the client.
	stagedAttemptLimit = 512 << 10
)

// ============================================================================
// Health scopes
// ============================================================================

// scopeKind classifies a health scope.
type scopeKind string

const (
	// scopeOffer is one provider/model pair: model-missing quarantines and
	// provider-wide failures are recorded here.
	scopeOffer scopeKind = "offer"
	// scopeQuota is one provider credential generation: a 429 cools the
	// whole credential, because per-model quota cannot be verified.
	scopeQuota scopeKind = "quota"
	// scopeProvider is one provider key: credentials rejected by the
	// upstream (401/403) quarantine here.
	scopeProvider scopeKind = "provider"
	// scopeRunner is one ACP runner: an unreachable or crashed runner cools
	// here, so every profile it hosts skips together instead of each offer
	// rediscovering the outage.
	scopeRunner scopeKind = "runner"
)

// healthScope is one namespaced availability domain.
type healthScope struct {
	Kind       scopeKind
	Key        string
	Generation string
}

// scopeForKind returns the scope of one kind from a member's admitted scope set.
// Failure reporting reuses this set so it writes exactly the keys admission
// read; deriving a key again from the live graph could drop (or invent) the
// pinned credential generation.
func scopeForKind(scopes []healthScope, kind scopeKind) (healthScope, bool) {
	for _, scope := range scopes {
		if scope.Kind == kind {
			return scope, true
		}
	}
	return healthScope{}, false
}

// generationScopedKey appends a credential generation to a scope key prefix.
//
// EVERY availability key is generation-qualified — offer, provider and quota —
// so rotation starts from a clean state (a quarantined profile or a cooled
// endpoint is scoped to the credential that produced it) and a late report from
// the retired generation cannot reach the current generation's entry or lease.
// Keying only the quota domain by generation left offer/provider state shared
// across rotations, which both delayed recovery and let a stale attempt cool or
// clear its successor.
//
// Upgrade note: durable rows written by an earlier version under the
// unqualified keys ("offer:p/m", "provider:p") are no longer consulted, so a
// quarantine recorded before the upgrade does not carry over. That is the safe
// direction — the first attempt after an upgrade re-quarantines a broken
// credential — and those rows are never rewritten.
func generationScopedKey(prefix, generation string) string {
	if generation == "" {
		return prefix
	}
	return prefix + "@" + generation
}

// offerScope returns the generation-scoped pair scope for a candidate.
func offerScope(c provider.ProviderCandidate, generation string) healthScope {
	return healthScope{
		Kind:       scopeOffer,
		Key:        generationScopedKey("offer:"+c.ProviderKey+"/"+c.ModelSlug, generation),
		Generation: generation,
	}
}

// providerScope returns the generation-scoped provider-wide scope for a candidate.
func providerScope(c provider.ProviderCandidate, generation string) healthScope {
	return healthScope{
		Kind:       scopeProvider,
		Key:        generationScopedKey("provider:"+c.ProviderKey, generation),
		Generation: generation,
	}
}

// quotaScope returns the generation-scoped quota domain for a candidate. HTTP
// providers do not publish per-model quota domains, so the conservative and
// verifiable scope is the credential itself.
func quotaScope(c provider.ProviderCandidate, generation string) healthScope {
	return healthScope{Kind: scopeQuota, Key: "quota:" + c.ProviderKey + ":" + generation, Generation: generation}
}

// runnerScope returns the availability domain of one ACP runner. It is
// deliberately NOT credential-scoped: a crashed, restarting or unreachable
// runner is unavailable for every profile and instance it hosts, whatever
// credential generation each of them holds, and rotation must not hide that.
func runnerScope(runnerID string) healthScope {
	return healthScope{Kind: scopeRunner, Key: "runner:" + runnerID}
}

// credentialGeneration derives a short, non-reversible identifier for the
// provider's active credential. Rotation therefore produces a new scope key and
// immediately recovers from a quota block scoped to the old credential.
func credentialGeneration(pm *provider.ProviderManager, providerKey string) string {
	return credentialGenerationAt(pm, providerKey, -1)
}

// credentialGenerationAt derives the credential generation of the API key at one
// rotation index (-1 = the provider's active index). A managed attempt pins the
// index it will actually use, so the recorded generation names the key that
// signed the request rather than whichever key happened to be active when the
// scope was derived.
func credentialGenerationAt(pm *provider.ProviderManager, providerKey string, idx int) string {
	key := ""
	if pm != nil {
		if idx >= 0 {
			key = pm.ProviderAPIKeyIndex(providerKey, idx)
		} else {
			key = pm.ProviderAPIKey(providerKey)
		}
	}
	if key == "" {
		return "none"
	}
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:6])
}

// scopesForGeneration returns every scope that must be admitted before one
// attempt and reported after it, all qualified by the SAME credential
// generation. Admission and failure reporting therefore read and write exactly
// the same keys.
func scopesForGeneration(c provider.ProviderCandidate, generation string) []healthScope {
	return []healthScope{offerScope(c, generation), providerScope(c, generation), quotaScope(c, generation)}
}

// scopesForCandidate returns the scopes of one HTTP candidate at the credential
// generation of the manager it was resolved from (the pinned snapshot manager
// for a managed request).
func scopesForCandidate(pm *provider.ProviderManager, c provider.ProviderCandidate) []healthScope {
	return scopesForCandidateAt(pm, c, -1)
}

// scopesForCandidateAt returns the scopes of one HTTP candidate scoped to the
// API key at one rotation index (-1 = active).
func scopesForCandidateAt(pm *provider.ProviderManager, c provider.ProviderCandidate, idx int) []healthScope {
	return scopesForGeneration(c, credentialGenerationAt(pm, c.ProviderKey, idx))
}

// acpCredentialGeneration derives the health generation of one pinned ACP
// credential. An ACP provider has no API key to hash, so without this every ACP
// provider would share the "none" generation and a rotation could never recover
// its own quota or quarantine scope.
func acpCredentialGeneration(acp *config.ACPProviderConfig) string {
	if acp == nil {
		return ""
	}
	coordinate := fmt.Sprintf("acp|%s|%s|%d|%d|%s",
		acp.RunnerID, acp.CredentialInstance, acp.CredentialVersion, acp.CredentialRevision, acp.StoreID)
	sum := sha256.Sum256([]byte(coordinate))
	return hex.EncodeToString(sum[:6])
}

// scopesForMember returns the health scopes of one planned member. A member
// whose runtime was pinned at plan time scopes its state to that exact
// generation, so a graph commit or a credential rotation during the request
// cannot inherit or clear another generation's cooldown. A member on a runner
// also carries the runner scope: a crashed or unreachable runner affects every
// profile it hosts, not just the offer this attempt happened to address.
func scopesForMember(pm *provider.ProviderManager, member attemptMember) []healthScope {
	if member.Runtime.ACP == nil {
		if member.Runtime.Generation != "" {
			return scopesForGeneration(member.Candidate, member.Runtime.Generation)
		}
		return scopesForCandidateAt(pm, member.Candidate, member.Runtime.keyIndex())
	}
	generation := member.Runtime.Generation
	if generation == "" {
		generation = acpCredentialGeneration(member.Runtime.ACP)
	}
	scopes := scopesForGeneration(member.Candidate, generation)
	if runner := member.Runtime.ACP.RunnerID; runner != "" {
		scopes = append(scopes, runnerScope(runner))
	}
	return scopes
}

// ============================================================================
// Parsed Retry-After
// ============================================================================

// parseRetryAfter parses an upstream Retry-After value: either delta-seconds or
// an HTTP date. It returns 0 when the header is absent or invalid. A value in
// the past is clamped to zero (immediately retryable) rather than negative.
func parseRetryAfter(raw string, now time.Time) time.Duration {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	if seconds, err := strconv.Atoi(raw); err == nil {
		if seconds <= 0 {
			return 0
		}
		return time.Duration(seconds) * time.Second
	}
	if when, err := http.ParseTime(raw); err == nil {
		d := when.Sub(now)
		if d <= 0 {
			return 0
		}
		return d
	}
	return 0
}

// ============================================================================
// Health registry
// ============================================================================

// healthEntry is the in-memory view of one scope.
type healthEntry struct {
	FailureCount int
	CoolUntil    time.Time
	Quarantined  bool
	Reason       string
	Generation   string
}

// healthLease is a half-open probe ownership record.
type healthLease struct {
	Owner      string
	Expires    time.Time
	Generation string
}

// admission is the decision for one scope.
type admission struct {
	Allowed     bool
	RetryAfter  time.Duration
	HalfOpen    bool
	Quarantined bool
}

// orderedHealth tracks durable quota/quarantine state and ephemeral transport
// cooldowns, and serializes half-open probes per scope.
//
// Durable writes are ASYNCHRONOUS and therefore reorderable: an upsert captured
// before a success cleared the scope could otherwise land after the delete and
// resurrect a cooldown the in-memory state already dropped. Every in-memory
// change to a scope therefore bumps a per-scope version, and each durable write
// carries the version it was captured at. Writes for one scope are serialized,
// and a write whose version is no longer current is discarded — a late upsert
// can never resurrect cleared state, and a late delete can never remove a newer
// report.
type orderedHealth struct {
	mu      sync.Mutex
	entries map[string]*healthEntry
	leases  map[string]*healthLease
	// versions is the monotonic per-scope change counter that orders durable
	// writes. Keys are bounded by the scope-key space (provider/model pairs and
	// their generations).
	versions map[string]uint64
	now      func() time.Time
	jitter   func(time.Duration) time.Duration
	durable  store.OperationalStateStore
	log      *slog.Logger
	// verdictHook, when set, runs at the START of a verdict report, before the
	// report takes the lock. It is a test seam: the interval between an attempt's
	// verdict and the release of its half-open probe lease is not observable
	// otherwise, and it is exactly the ordering a synchronous settlement must get
	// right (the report has to land while the attempt still OWNS the probe). Nil
	// in production.
	verdictHook func(scope healthScope)
}

// healthVersionSeq stamps every in-memory scope change with a PROCESS-WIDE
// monotonic version. A per-registry counter restarted at zero for every rebuilt
// registry, so two registries sharing one store could both write "version 1" for
// different states and an older registry could overwrite a newer one. The
// sequence makes the version comparable across registries.
var healthVersionSeq atomic.Uint64

// healthWriteGate serializes durable writes for one scope key and records the
// newest version actually APPLIED. It is package level because health registries
// are rebuilt on restart (and a process may run more than one), so ordering must
// hold across registries sharing the store: a write at or below the applied
// version is stale no matter which registry captured it.
type healthWriteGate struct {
	mu      sync.Mutex
	applied uint64
}

// healthWriteGates maps a scope key to its write gate.
var healthWriteGates sync.Map // scopeKey -> *healthWriteGate

// healthWriteGateFor returns the write gate for one scope.
func healthWriteGateFor(scopeKey string) *healthWriteGate {
	gate, _ := healthWriteGates.LoadOrStore(scopeKey, &healthWriteGate{})
	return gate.(*healthWriteGate)
}

// newOrderedHealth builds an empty registry. durable may be nil (tests, or a
// deployment without persistence).
func newOrderedHealth(durable store.OperationalStateStore) *orderedHealth {
	return &orderedHealth{
		entries:  make(map[string]*healthEntry),
		leases:   make(map[string]*healthLease),
		versions: make(map[string]uint64),
		now:      time.Now,
		jitter: func(base time.Duration) time.Duration {
			if base <= 0 {
				return 0
			}
			// ±20% deterministic-for-tests jitter.
			return time.Duration(rand.Int63n(int64(base/2+1))) - base/4
		},
		durable: durable,
		log:     slog.Default(),
	}
}

// load restores durable quota/quarantine rows. Ephemeral transport cooldowns
// deliberately do not survive a restart.
func (h *orderedHealth) load(ctx context.Context) {
	if h.durable == nil {
		return
	}
	rows, err := h.durable.LoadOperationalStates(ctx)
	if err != nil {
		h.log.Warn("ordered attempt health: durable state unavailable", "error", err)
		return
	}
	now := h.now()
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, row := range rows {
		entry := &healthEntry{
			FailureCount: row.FailureCount,
			Quarantined:  row.Quarantined,
			Reason:       row.Reason,
			Generation:   row.Generation,
		}
		if row.CoolUntilMillis > 0 {
			entry.CoolUntil = time.UnixMilli(row.CoolUntilMillis)
		}
		if !row.Quarantined && !entry.CoolUntil.After(now) {
			// Fully expired transient state: nothing to restore.
			continue
		}
		h.entries[row.ScopeKey] = entry
	}
}

// admit decides whether one scope may serve right now. A cooling scope is
// skipped; an expired-failure scope admits exactly one half-open probe (the
// lease is taken atomically here).
func (h *orderedHealth) admit(scope healthScope, owner string) admission {
	now := h.now()
	h.mu.Lock()
	defer h.mu.Unlock()

	entry := h.entries[scope.Key]
	if entry == nil {
		return admission{Allowed: true}
	}
	if scope.Generation != "" && entry.Generation != "" && entry.Generation != scope.Generation {
		// The credential generation moved on (rotation): the block does not
		// apply to this credential.
		delete(h.entries, scope.Key)
		delete(h.leases, scope.Key)
		version := h.bumpVersionLocked(scope.Key)
		h.persistDelete(scope.Key, version)
		return admission{Allowed: true}
	}
	if entry.CoolUntil.After(now) {
		return admission{Allowed: false, RetryAfter: entry.CoolUntil.Sub(now), Quarantined: entry.Quarantined}
	}
	if entry.Quarantined && entry.CoolUntil.IsZero() {
		// Quarantined without a probe window still gets one probe after the
		// quarantine grace period.
		if lease, ok := h.leases[scope.Key]; ok && lease.Owner != owner {
			if lease.Expires.After(now) {
				return admission{Allowed: false, RetryAfter: lease.Expires.Sub(now), Quarantined: true}
			}
		}
		h.leases[scope.Key] = &healthLease{Owner: owner, Expires: now.Add(halfOpenLeaseTTL), Generation: entry.Generation}
		return admission{Allowed: true, HalfOpen: true, Quarantined: true}
	}
	if entry.FailureCount > 0 || entry.Quarantined {
		// Cooling finished but the scope is still marked failing: single probe.
		if lease, ok := h.leases[scope.Key]; ok && lease.Owner != owner && lease.Expires.After(now) {
			return admission{Allowed: false, RetryAfter: lease.Expires.Sub(now)}
		}
		h.leases[scope.Key] = &healthLease{Owner: owner, Expires: now.Add(halfOpenLeaseTTL), Generation: entry.Generation}
		return admission{Allowed: true, HalfOpen: true}
	}
	return admission{Allowed: true}
}

// generationMatches reports whether a report, entry or lease carrying `other`
// belongs to the same credential generation as `scope`. An empty value on either
// side is treated as "unqualified" (tests and deployments without credentials),
// so the guard can never reject a legitimate report.
func generationMatches(scope healthScope, other string) bool {
	return scope.Generation == "" || other == "" || scope.Generation == other
}

// release drops the probe lease held by owner for one scope. Only the current
// owner of the CURRENT credential generation clears it, so a stale attempt
// cannot disturb a newer probe — or another generation's lease.
func (h *orderedHealth) release(scope healthScope, owner string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	lease, ok := h.leases[scope.Key]
	if !ok || lease.Owner != owner {
		return
	}
	if !generationMatches(scope, lease.Generation) {
		// A retired generation must never clear the lease a rotated credential
		// is currently probing with.
		return
	}
	delete(h.leases, scope.Key)
}

// renew re-asserts a half-open lease for its current owner, extending it by one
// TTL. A stream can outlive the TTL — a slow consumer, a long generation — and
// without renewal a COMPETING request could take the lease while the first probe
// was still in flight, so the only evidence about the scope would come from an
// attempt that no longer owns it. Only the CURRENT owner of the CURRENT credential
// generation may renew: a superseded owner or a retired generation can neither
// keep nor steal a live probe.
func (h *orderedHealth) renew(scope healthScope, owner string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	lease, ok := h.leases[scope.Key]
	if !ok || lease.Owner != owner || !generationMatches(scope, lease.Generation) {
		return false
	}
	if entry, ok := h.entries[scope.Key]; ok && !generationMatches(scope, entry.Generation) {
		// The scope moved on to another credential generation: keeping this
		// generation's probe alive would block the current one.
		return false
	}
	lease.Expires = h.now().Add(halfOpenLeaseTTL)
	return true
}

// reportSuccess clears a scope's failure state. Only a success clears it, and
// only for the generation that reported it: a stale attempt can neither delete a
// newer generation's cooldown nor release its half-open lease.
func (h *orderedHealth) reportSuccess(scope healthScope, owner string) {
	if h.verdictHook != nil {
		h.verdictHook(scope)
	}
	h.mu.Lock()
	if lease, ok := h.leases[scope.Key]; ok {
		if !generationMatches(scope, lease.Generation) {
			// Late success from a retired credential generation: leave the
			// current generation's entry and probe lease untouched.
			h.mu.Unlock()
			return
		}
		if lease.Owner != owner {
			// Another request holds the half-open probe for this scope. Only that
			// probe settles the scope: a non-owner success is not proof the scope
			// recovered, so it must neither clear the failure entry nor release
			// the lease the probe owner is relying on.
			h.mu.Unlock()
			return
		}
	}
	if entry, ok := h.entries[scope.Key]; ok && !generationMatches(scope, entry.Generation) {
		// The entry belongs to another generation (a rotated credential's
		// cooldown written under the same key): a retired attempt's success must
		// not clear it.
		h.mu.Unlock()
		return
	}
	delete(h.entries, scope.Key)
	delete(h.leases, scope.Key)
	version := h.bumpVersionLocked(scope.Key)
	h.mu.Unlock()
	h.persistDelete(scope.Key, version)
}

// reportQuota cools a quota scope. A hint (upstream Retry-After) wins; without
// one the cooldown starts at the floor and doubles per consecutive failure.
func (h *orderedHealth) reportQuota(scope healthScope, hint time.Duration, reason string) time.Duration {
	return h.reportBlock(scope, hint, reason, quotaCooldownCeiling, true)
}

// reportTransient cools an offer/provider scope after a replay-safe transport,
// 5xx or timeout failure.
func (h *orderedHealth) reportTransient(scope healthScope, hint time.Duration, reason string) time.Duration {
	return h.reportBlock(scope, hint, reason, transportCooldownCeiling, false)
}

// reportQuarantine quarantines a scope until a successful probe or a corrected
// configuration (a new credential generation) clears it.
func (h *orderedHealth) reportQuarantine(scope healthScope, reason string) {
	h.reportBlock(scope, quarantineProbeAfter, reason, quarantineProbeAfter, true)
}

// reportBlock applies one failure to a scope and returns the resulting cooldown.
func (h *orderedHealth) reportBlock(scope healthScope, hint time.Duration, reason string, ceiling time.Duration, durable bool) time.Duration {
	now := h.now()
	h.mu.Lock()
	entry := h.entries[scope.Key]
	if entry != nil && !generationMatches(scope, entry.Generation) {
		// The block on record belongs to a DIFFERENT credential generation.
		// A late failure from the retired generation must not overwrite, extend
		// or shorten the current generation's cooldown or quarantine.
		remaining := time.Duration(0)
		if entry.CoolUntil.After(now) {
			remaining = entry.CoolUntil.Sub(now)
		}
		h.mu.Unlock()
		h.log.Warn("ordered attempt health: ignoring a report from a retired credential generation",
			"scope", scope.Key, "scope_generation", scope.Generation, "entry_generation", entry.Generation)
		return remaining
	}
	if entry == nil {
		entry = &healthEntry{}
		h.entries[scope.Key] = entry
	}
	if scope.Generation != "" {
		entry.Generation = scope.Generation
	}
	entry.FailureCount++
	entry.Reason = reason
	entry.Quarantined = durable
	cooldown := hint
	if hint > 0 {
		// An upstream hint is honored exactly (including an HTTP-date): the
		// ceiling only bounds backoff the bridge computes for itself.
		entry.Quarantined = entry.Quarantined || scope.Kind == scopeQuota
	} else {
		cooldown = transportCooldownFloor
		if scope.Kind == scopeQuota || durable {
			cooldown = quotaCooldownFloor
		}
		for i := 1; i < entry.FailureCount && cooldown < ceiling; i++ {
			cooldown *= 2
		}
		if scope.Kind != scopeQuota && !durable {
			cooldown += h.jitter(cooldown)
		}
		if cooldown > ceiling {
			cooldown = ceiling
		}
	}
	if cooldown <= 0 {
		cooldown = time.Millisecond
	}
	entry.CoolUntil = now.Add(cooldown)
	snapshot := *entry
	version := h.bumpVersionLocked(scope.Key)
	h.mu.Unlock()

	if durable || scope.Kind == scopeQuota {
		h.persist(scope, snapshot, version)
	}
	return cooldown
}

// bumpVersionLocked stamps a scope change with the next process-wide version and
// records it as the registry's newest change for that scope. The caller holds
// h.mu.
func (h *orderedHealth) bumpVersionLocked(scopeKey string) uint64 {
	version := healthVersionSeq.Add(1)
	if h.versions == nil {
		h.versions = make(map[string]uint64)
	}
	h.versions[scopeKey] = version
	return version
}

// versionCurrent reports whether version is still the newest change for a scope.
func (h *orderedHealth) versionCurrent(scopeKey string, version uint64) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.versions[scopeKey] == version
}

// persist writes a durable row (best-effort), at the version the state change
// captured. A write for a superseded version is dropped instead of resurrecting
// state the in-memory registry already cleared.
func (h *orderedHealth) persist(scope healthScope, entry healthEntry, version uint64) {
	if h.durable == nil {
		return
	}
	row := store.OperationalStateRow{
		ScopeKey:     scope.Key,
		Kind:         string(scope.Kind),
		FailureCount: entry.FailureCount,
		Quarantined:  entry.Quarantined,
		Reason:       entry.Reason,
		Generation:   entry.Generation,
		UpdatedAt:    h.now().UTC().Format(time.RFC3339),
	}
	if !entry.CoolUntil.IsZero() {
		row.CoolUntilMillis = entry.CoolUntil.UnixMilli()
	}
	go func() {
		gate := healthWriteGateFor(scope.Key)
		gate.mu.Lock()
		defer gate.mu.Unlock()
		if !h.versionCurrent(scope.Key, version) || version <= gate.applied {
			// Superseded locally, or already overtaken by a newer write from an
			// independent registry sharing this store.
			h.log.Debug("ordered attempt health: superseded durable write dropped",
				"scope", scope.Key, "version", version, "applied", gate.applied)
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := h.durable.UpsertOperationalState(ctx, row); err != nil {
			h.log.Warn("ordered attempt health: durable write failed", "scope", scope.Key, "error", err)
			return
		}
		gate.applied = version
	}()
}

// persistDelete removes a durable row (best-effort) at the version that cleared
// the scope. A delete for a superseded version is dropped: a newer report for
// the same scope must survive it.
func (h *orderedHealth) persistDelete(scopeKey string, version uint64) {
	if h.durable == nil {
		return
	}
	go func() {
		gate := healthWriteGateFor(scopeKey)
		gate.mu.Lock()
		defer gate.mu.Unlock()
		if !h.versionCurrent(scopeKey, version) || version <= gate.applied {
			h.log.Debug("ordered attempt health: superseded durable delete dropped",
				"scope", scopeKey, "version", version, "applied", gate.applied)
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := h.durable.DeleteOperationalState(ctx, scopeKey); err != nil {
			h.log.Warn("ordered attempt health: durable delete failed", "scope", scopeKey, "error", err)
			return
		}
		gate.applied = version
	}()
}

// ============================================================================
// Member executor seam (4C insertion point)
// ============================================================================

// orderedMemberRequest carries one member attempt's inputs to an extension
// executor. It is the seam story 4C uses: an ACP member executor receives the
// same attempt scope and the same Core request the HTTP members get, so agent
// text updates, terminal mapping and cancellation land in the same
// commit/side-effect boundary without the coordinator learning about ACP.
type orderedMemberRequest struct {
	// Inbound is the consumer's wire protocol.
	Inbound inboundWire
	// Model is the requested public model ID (wrapper or direct slug).
	Model string
	// Responses is set for the Responses inbound (preserved wire fields).
	Responses *openai.ResponsesRequest
	// Core is set for the Messages/Chat inbounds.
	Core *format.CoreRequest
	// RawBody is the original Responses body when the inbound is Responses. An
	// executor that models fewer fields than the wire use it to fail closed on
	// fields it cannot represent instead of ignoring them.
	RawBody json.RawMessage
	// Session is the request session (reasoning replay and plugin scanning).
	Session *session.Session
}

// orderedMemberExecutor is implemented by an extension protocol executor. An
// ACP member is the runner-backed agent turn (story 4C); its protocol becomes
// part of the eligibility matrix automatically.
type orderedMemberExecutor interface {
	// Supports reports whether this executor handles the upstream protocol.
	Supports(protocol string) bool
	// Ineligible reports the first requested feature this member cannot honor,
	// so the coordinator can skip it before dispatch and explain why in the
	// aggregate 400. The member carries the runtime pinned at plan time.
	Ineligible(inbound inboundWire, member attemptMember, req orderedMemberRequest) string
}

// orderedMemberRuntimeResolver is an extension executor that pins an immutable
// per-request runtime for a candidate. The plan calls it once per member, before
// eligibility, so nothing between planning and execution re-reads the graph.
type orderedMemberRuntimeResolver interface {
	orderedMemberExecutor
	// PinMemberRuntime captures the runtime this member must use, read from the
	// ONE immutable snapshot the request was resolved against. A zero runtime
	// means the reference is unusable (unbound credential, no profile, no runner
	// identity); the member stays planned so execution reports it with the same
	// credential/internal classification — and the same failover — the live
	// graph read used to produce.
	PinMemberRuntime(snap *runtime.ConfigSnapshot, candidate provider.ProviderCandidate) memberRuntime
}

// orderedCoreMemberExecutor is the execution half of an extension member: it
// produces a Core result (complete response or ordered event stream), which the
// coordinator stages and the inbound adapters render. Extensions never write the
// consumer's wire directly, so the commit boundary and the wire contracts stay
// in one reviewed place.
type orderedCoreMemberExecutor interface {
	orderedMemberExecutor
	ExecuteCoreMember(ctx context.Context, req orderedMemberRequest, member attemptMember) (*coreUpstreamOutcome, *attemptFailure)
}

// memberExecutorFor returns the registered extension executor for a protocol.
func (s *Server) memberExecutorFor(protocol string) orderedMemberExecutor {
	for _, executor := range s.memberExecutors {
		if executor.Supports(protocol) {
			return executor
		}
	}
	return nil
}

// ============================================================================
// Attempt plan (eligibility)
// ============================================================================

// inboundWire identifies the inbound wire protocol of one request.
type inboundWire string

const (
	inboundResponses inboundWire = "responses"
	inboundMessages  inboundWire = "messages"
	inboundChat      inboundWire = "chat-completions"
)

// attemptMechanism selects how one member is executed.
type attemptMechanism string

const (
	// mechanismRawResponses forwards the preserved Responses wire fields to a
	// raw Responses upstream through an attempt-local staged writer.
	mechanismRawResponses attemptMechanism = "raw-responses"
	// mechanismAdapter converts Responses → Core → anthropic/chat upstream.
	mechanismAdapter attemptMechanism = "adapter"
	// mechanismCore runs the shared Core upstream executor for the Messages
	// and Chat inbounds.
	mechanismCore attemptMechanism = "core"
	// mechanismACP is reserved for 4C: the runner-backed ACP member. It is
	// declared here so the seam exists, and never selected by 4A/4B.
	mechanismACP attemptMechanism = "acp"
)

// attemptMember is one ordered member that passed eligibility.
type attemptMember struct {
	Candidate provider.ProviderCandidate
	Ordinal   int
	Mechanism attemptMechanism
	// Runtime is the immutable per-request runtime the member executor pinned
	// at plan time (an ACP runner/profile/credential reference). Eligibility,
	// execution and health scopes all read this snapshot, so a graph commit in
	// the middle of a request can never redirect a turn to a different runner,
	// profile or credential generation.
	Runtime memberRuntime
}

// memberRuntime is the immutable runtime a member attempt uses. Only the ACP
// executor populates it today; HTTP members resolve their upstream from the
// candidate itself.
type memberRuntime struct {
	// ACP is a copy of the provider's durable runner/profile/credential
	// reference, taken once at plan time.
	ACP *config.ACPProviderConfig
	// Generation is the health-scope generation of the pinned credential. For an
	// HTTP member it is the generation of the API key at KeyIndex.
	Generation string
	// KeyIndex is the API-key rotation index this attempt pinned at plan time
	// (nil = not pinned, use the provider's active index). Execution signs the
	// request with exactly this key, so the health generation and the wire agree.
	KeyIndex *int
	// Unusable reports that the pinned reference cannot serve at all (no
	// profile, no bound credential generation, no runner identity) and
	// classifies the failure execution must report. ACP is nil in that case.
	Unusable     string
	UnusableKind failureKind
}

// keyIndex returns the pinned rotation index, or -1 when the attempt did not pin
// one.
func (r memberRuntime) keyIndex() int {
	if r.KeyIndex == nil {
		return -1
	}
	return *r.KeyIndex
}

// ineligibleMember records a member skipped before dispatch, with the reason.
type ineligibleMember struct {
	Ordinal  int
	Provider string
	Model    string
	Reason   string
}

// attemptPlan is the immutable, revision-local resolution of one wrapper.
//
// Snapshot is the single published runtime revision the request is served from:
// resolution produced Route from it, planning pins member runtimes out of it,
// execution reads the pinned runtime, and completion prices the actual offer
// through its provider manager. A reload that lands anywhere between resolution
// and completion therefore cannot mix two graph revisions inside one request.
type attemptPlan struct {
	Stream     bool
	Model      string
	Inbound    inboundWire
	Members    []attemptMember
	Ineligible []ineligibleMember
	Skipped    []provider.SkippedMember
	Snapshot   *runtime.ConfigSnapshot
}

// snapshotManager returns the provider manager of the pinned snapshot, or nil
// when the request was planned without one (a deployment with no runtime).
func (p *attemptPlan) snapshotManager() *provider.ProviderManager {
	if p == nil || p.Snapshot == nil {
		return nil
	}
	return p.Snapshot.ProviderMgr
}

// pinRequestSnapshot captures the published runtime snapshot ONE managed request
// is served from. Resolution, planning, execution and pricing all read this
// snapshot, so a reload landing mid-request cannot mix two graph revisions (for
// example resolving against the old provider set and then pinning a rotated ACP
// credential generation, or pricing an offer under a revision that no longer
// contains it).
func (s *Server) pinRequestSnapshot() *runtime.ConfigSnapshot {
	if s == nil {
		return nil
	}
	return s.runtimeSnapshot()
}

// resolveModelInSnapshot resolves a model name against one pinned snapshot.
// When the snapshot has no provider manager the legacy fallback applies, but a
// snapshot that exists is never bypassed: `activeProviderManager` would read a
// SECOND, possibly reloaded revision.
func (s *Server) resolveModelInSnapshot(snap *runtime.ConfigSnapshot, modelName string) (*provider.ResolvedRoute, error) {
	if snap != nil && snap.ProviderMgr != nil {
		return snap.ProviderMgr.ResolveModel(modelName)
	}
	return s.resolveModelOrFallback(modelName)
}

// attemptOptions carry the request features eligibility depends on.
type attemptOptions struct {
	// StoreRequested is the effective Responses storage flag (omitted = true).
	StoreRequested bool
	// PreviousResponseID is the Responses continuation handle, if any.
	PreviousResponseID string
	// Stream reports whether the inbound request asks for a stream.
	Stream bool
	// Responses is the original Responses wire request (eligibility for
	// members that inspect preserved fields).
	Responses *openai.ResponsesRequest
	// RawBody is the original inbound body, so an executor can reject fields the
	// shared DTO does not model instead of silently ignoring them.
	RawBody json.RawMessage
	// Core is the converted Core request for the Messages/Chat inbounds.
	Core *format.CoreRequest
}

// ineligible400Message builds a native 400 message naming unsupported fields.
func (p *attemptPlan) ineligible400Message() string {
	if len(p.Ineligible) == 0 {
		return fmt.Sprintf("model %q has no member able to honor this request", p.Model)
	}
	parts := make([]string, 0, len(p.Ineligible))
	for _, m := range p.Ineligible {
		parts = append(parts, fmt.Sprintf("%s/%s (%s)", m.Provider, m.Model, m.Reason))
	}
	return fmt.Sprintf("model %q cannot honor this request: %s", p.Model, strings.Join(parts, ", "))
}

// planOrderedAttempt filters a wrapper's members for one inbound request.
// Members that cannot honor the complete request are skipped before dispatch —
// never silently degraded.
func (s *Server) planOrderedAttempt(snap *runtime.ConfigSnapshot, inbound inboundWire, model string, route *provider.ResolvedRoute, opts attemptOptions) *attemptPlan {
	if s.planObserver != nil {
		// Test seam: a test publishes a newer graph revision exactly in the
		// window between resolution and planning, which is the window the pinned
		// snapshot must close.
		s.planObserver()
	}
	plan := &attemptPlan{Model: model, Inbound: inbound, Stream: opts.Stream, Skipped: route.Skipped, Snapshot: snap}
	if plan.Model == "" {
		plan.Model = "route"
	}

	candidates := route.Candidates
	storageMembers := make([]int, 0, len(candidates))
	for i, candidate := range candidates {
		if candidate.Protocol == config.ProtocolOpenAIResponse && inbound == inboundResponses {
			storageMembers = append(storageMembers, i)
		}
	}

	for ordinal, candidate := range candidates {
		member := attemptMember{
			Candidate: candidate,
			Ordinal:   ordinal,
			Mechanism: memberMechanism(inbound, candidate),
		}
		if resolver, ok := s.memberExecutorFor(candidate.Protocol).(orderedMemberRuntimeResolver); ok {
			member.Runtime = resolver.PinMemberRuntime(snap, candidate)
		}
		if member.Runtime.ACP == nil {
			// An HTTP member has no extension runtime, but its credential
			// generation is just as immutable: pin the API-key rotation index
			// here, derive the health generation from THAT key, and hand the
			// index to execution. A concurrent rotation therefore cannot make
			// the attempt send one key while its cooldown names another.
			if pm := snapshotManager(snap); pm != nil {
				idx := pm.ActiveKeyIndex(candidate.ProviderKey)
				member.Runtime.KeyIndex = &idx
				member.Runtime.Generation = credentialGenerationAt(pm, candidate.ProviderKey, idx)
			}
		}
		reason := s.memberIneligibility(inbound, member, opts)
		if reason == "" && opts.PreviousResponseID != "" {
			reason = s.continuationIneligibility(candidate, storageMembers)
		}
		if reason != "" {
			plan.Ineligible = append(plan.Ineligible, ineligibleMember{
				Ordinal:  ordinal,
				Provider: candidate.ProviderKey,
				Model:    candidate.ModelSlug,
				Reason:   reason,
			})
			continue
		}
		plan.Members = append(plan.Members, member)
	}
	return plan
}

// memberMechanism maps (inbound, upstream protocol) to an execution mechanism.
func memberMechanism(inbound inboundWire, candidate provider.ProviderCandidate) attemptMechanism {
	if candidate.Protocol == config.ProtocolACP {
		return mechanismACP
	}
	if inbound == inboundResponses {
		if candidate.Protocol == config.ProtocolOpenAIResponse {
			return mechanismRawResponses
		}
		return mechanismAdapter
	}
	return mechanismCore
}

// memberIneligibility reports why a member cannot honor this request, or "".
func (s *Server) memberIneligibility(inbound inboundWire, member attemptMember, opts attemptOptions) string {
	candidate := member.Candidate
	if executor := s.memberExecutorFor(candidate.Protocol); executor != nil {
		// An extension executor (ACP) declares its own wire guarantees: a
		// stateful agent turn represents far less than an HTTP completion, so it
		// decides per request and per inbound instead of accepting everything.
		return executor.Ineligible(inbound, member, orderedMemberRequest{
			Inbound:   inbound,
			Responses: opts.Responses,
			Core:      opts.Core,
			RawBody:   opts.RawBody,
		})
	}
	switch inbound {
	case inboundResponses:
		switch candidate.Protocol {
		case config.ProtocolOpenAIResponse:
			return ""
		case config.ProtocolAnthropic, config.ProtocolOpenAIChat:
			if opts.StoreRequested {
				// Core conversion cannot provide upstream response storage,
				// ownership or retrieval semantics.
				return "no Responses storage semantics for store=true"
			}
			return ""
		default:
			return fmt.Sprintf("protocol %q has no ordered executor for this inbound", candidate.Protocol)
		}
	case inboundMessages, inboundChat:
		switch candidate.Protocol {
		case config.ProtocolAnthropic, config.ProtocolOpenAIChat:
			return ""
		case config.ProtocolOpenAIResponse:
			return "raw Responses upstream has no tested Core conversion for this inbound"
		default:
			return fmt.Sprintf("protocol %q has no ordered executor for this inbound", candidate.Protocol)
		}
	default:
		return fmt.Sprintf("inbound %q is not supported", inbound)
	}
}

// continuationIneligibility reports why a previous_response_id cannot be replayed
// on this member. Cross-member replay is never allowed: a stored response is
// bound to the upstream storage domain that created it.
func (s *Server) continuationIneligibility(candidate provider.ProviderCandidate, storageMembers []int) string {
	if candidate.Protocol != config.ProtocolOpenAIResponse {
		return "previous_response_id requires the upstream storage domain"
	}
	if len(storageMembers) > 1 {
		return "previous_response_id has no recorded member affinity"
	}
	return ""
}

// ============================================================================
// Attempt state
// ============================================================================

// attemptStateKey is the context key type for the live attempt state.
type attemptStateKey struct{}

// attemptState tracks one member attempt independently of its wire output. Both
// facts matter after a failure:
//
//   - SideEffects: upstream work may already have produced an external effect
//     (server-side web search, a mutating server action). Such an attempt is
//     never replayed, even if nothing was written to the client.
//   - Committed: bytes reached the client. The coordinator records it, and no
//     second member may contribute.
//
// The state also collects the consumer completion of the attempt so exactly one
// completion is emitted for the whole request: the committed attempt's record is
// flushed by the coordinator, and a failed attempt's record is discarded.
type attemptState struct {
	owner       string
	member      attemptMember
	sideEffects bool
	completion  *completionRecord
	// cancel cancels the attempt scope. The coordinator cancels it when the
	// attempt settles, unless the attempt detached a committed stream: a
	// committed Core stream is still being written after the closure returns,
	// so its owner cancels when the stream ends instead.
	cancel   context.CancelFunc
	detached bool
	// healthDeferred records that the attempt committed output whose TERMINAL is
	// not known yet: the renderer that consumes the rest of the stream settles
	// the health after it sees the terminal, because only the terminal proves
	// what the consumer received.
	healthDeferred bool
}

// markAttemptHealthDeferred marks the current attempt as owing its health
// settlement to whoever renders its terminal. Safe to call with no attempt.
func markAttemptHealthDeferred(ctx context.Context) {
	if state := attemptFromContext(ctx); state != nil {
		state.healthDeferred = true
	}
}

// detachAttemptCancellation marks a committed streaming attempt as still owning
// its cancellation scope and returns the cancel function for the stream owner.
func detachAttemptCancellation(ctx context.Context) context.CancelFunc {
	state := attemptFromContext(ctx)
	if state == nil {
		return func() {}
	}
	state.detached = true
	if state.cancel == nil {
		return func() {}
	}
	return state.cancel
}

// completionRecord is one captured consumer-completion call.
type completionRecord struct {
	Model       string
	ActualModel string
	ProviderKey string
	Start       time.Time
	Usage       plugin.RequestUsage
	Cost        float64
	Status      string
	Error       string
}

// capture records the attempt's consumer completion instead of emitting it.
func (st *attemptState) capture(record completionRecord) {
	st.completion = &record
}

// failCompletion reclassifies the captured completion of a committed attempt
// whose stream failed afterwards. The consumer received an error terminal, so
// accounting, plugin hooks and usage records must see an error — a completion
// captured as "success" before the truncation was detected must never survive.
func (st *attemptState) failCompletion(failure *attemptFailure) {
	if st.completion == nil || failure == nil {
		return
	}
	st.completion.Status = "error"
	st.completion.Error = failure.Message
	// The turn was not delivered, so nothing may be billed for it: the counts and
	// the cost captured before the failure was detected belong to a completion the
	// consumer never received.
	st.completion.Usage = zeroUsage(st.completion.Usage.Protocol, "none")
	st.completion.Cost = 0
}

// flushCompletion emits the captured completion for a committed attempt.
func (st *attemptState) flushCompletion(s *Server) {
	if st.completion == nil {
		return
	}
	record := *st.completion
	s.onRequestCompleted(record.Model, record.ActualModel, record.ProviderKey,
		record.Start, record.Usage, record.Cost, record.Status, record.Error)
}

// attemptFromContext returns the live attempt state, if any.
func attemptFromContext(ctx context.Context) *attemptState {
	if ctx == nil {
		return nil
	}
	state, _ := ctx.Value(attemptStateKey{}).(*attemptState)
	return state
}

// markAttemptSideEffects records that the current attempt crossed a boundary
// after which replaying would risk duplicating an external effect. Safe to call
// when no attempt is active (legacy paths, tests).
func markAttemptSideEffects(ctx context.Context) {
	if state := attemptFromContext(ctx); state != nil {
		if !state.sideEffects {
			slog.Default().Warn("ordered attempt: side effects possible; retry window closed",
				"provider", state.member.Candidate.ProviderKey,
				"model", state.member.Candidate.ModelSlug)
		}
		state.sideEffects = true
	}
}

// clearAttemptSideEffects reopens the retry window of an attempt whose
// dispatch was provably rejected before it could produce an external effect.
// It exists for exactly one case: a typed runner rejection of turn/start, which
// the runner contract guarantees happens before the prompt is dispatched. A
// lost acknowledgement, a transport failure or any post-acknowledge failure
// must never clear the mark.
func clearAttemptSideEffects(ctx context.Context, reason string) {
	state := attemptFromContext(ctx)
	if state == nil || !state.sideEffects {
		return
	}
	state.sideEffects = false
	slog.Default().Info("ordered attempt: dispatch provably rejected before prompt; retry window reopened",
		"provider", state.member.Candidate.ProviderKey,
		"model", state.member.Candidate.ModelSlug,
		"reason", reason)
}

// attemptPossiblySideEffecting reports whether the attempt may have produced an
// external effect.
func attemptPossiblySideEffecting(ctx context.Context) bool {
	state := attemptFromContext(ctx)
	return state != nil && state.sideEffects
}

// ============================================================================
// Failure classification
// ============================================================================

// failureKind classifies one failed attempt.
type failureKind int

const (
	// failureTransient is a replay-safe network/5xx/timeout failure: try the
	// next candidate after cooling the scope.
	failureTransient failureKind = iota
	// failureQuota is a 429 (or 402) quota rejection: cool the credential.
	failureQuota
	// failureCredential is a rejected credential (401/403): quarantine the
	// provider scope and try the next member.
	failureCredential
	// failureModelMissing means the upstream does not know the model:
	// quarantine the offer and try the next member.
	failureModelMissing
	// failureDeterministic is a rejected request (bad input, unsupported
	// field): terminal, never retried.
	failureDeterministic
	// failureAmbiguous means the attempt may have produced an external effect:
	// terminal, never retried.
	failureAmbiguous
	// failureDeadline means the request deadline expired: terminal 504.
	failureDeadline
	// failureCanceled means the client went away: terminal, silent.
	failureCanceled
	// failureInternal is a bridge-side failure (conversion, configuration):
	// terminal 502 unless nothing was written and a sibling can serve.
	failureInternal
	// failureRunner is an ACP runner that is down, restarting or unreachable:
	// replay-safe (no prompt was dispatched) but attributable to the RUNNER, so
	// its whole profile set cools instead of one offer at a time.
	failureRunner
)

// attemptFailure is one classified failed attempt.
type attemptFailure struct {
	Kind       failureKind
	Status     int
	Message    string
	RetryAfter time.Duration
	// ClientGone marks a failure caused by the consumer connection going away.
	// Committed output cannot be retried and a downstream disconnect must never
	// penalize member health, so the coordinator records it without a cooldown.
	ClientGone bool
}

// retryable reports whether another member may serve the request.
func (f *attemptFailure) retryable() bool {
	switch f.Kind {
	case failureTransient, failureQuota, failureCredential, failureModelMissing, failureInternal, failureRunner:
		return true
	default:
		return false
	}
}

// classifyStatus maps an upstream HTTP status to a failure kind.
func classifyStatus(status int) failureKind {
	switch {
	case status == http.StatusTooManyRequests, status == http.StatusPaymentRequired:
		return failureQuota
	case status == http.StatusUnauthorized, status == http.StatusForbidden:
		return failureCredential
	case status == http.StatusNotFound:
		return failureModelMissing
	case status == http.StatusRequestTimeout, status == http.StatusGatewayTimeout:
		return failureTransient
	case status >= 500:
		return failureTransient
	case status == http.StatusBadRequest, status == http.StatusConflict,
		status == http.StatusUnprocessableEntity:
		return failureDeterministic
	case status >= 400:
		return failureDeterministic
	default:
		return failureTransient
	}
}

// ============================================================================
// Aggregate outcome
// ============================================================================

// orderedErrorKind is the aggregate terminal category.
type orderedErrorKind int

const (
	// orderedErrUnsupported: no member can honor the request → 400.
	orderedErrUnsupported orderedErrorKind = iota
	// orderedErrQuotaBlocked: every compatible member is quota-blocked → 429.
	orderedErrQuotaBlocked
	// orderedErrUnavailable: other exhaustion (quarantine, transport) → 503.
	orderedErrUnavailable
	// orderedErrDeadline: the request deadline expired → 504.
	orderedErrDeadline
	// orderedErrTerminal: a specific terminal failure (deterministic rejection,
	// ambiguous side effect) → its own status.
	orderedErrTerminal
	// orderedErrClientGone: the client disconnected; nothing is written.
	orderedErrClientGone
)

// orderedError is the terminal result of a coordinated request.
type orderedError struct {
	Kind       orderedErrorKind
	Status     int
	Message    string
	RetryAfter time.Duration
	Diagnostic string
}

// Error implements error.
func (e *orderedError) Error() string {
	if e == nil {
		return ""
	}
	return e.Message
}

// httpStatus is the status to write for this error.
func (e *orderedError) httpStatus() int {
	if e.Status != 0 {
		return e.Status
	}
	switch e.Kind {
	case orderedErrUnsupported:
		return http.StatusBadRequest
	case orderedErrQuotaBlocked:
		return http.StatusTooManyRequests
	case orderedErrUnavailable:
		return http.StatusServiceUnavailable
	case orderedErrDeadline:
		return http.StatusGatewayTimeout
	case orderedErrClientGone:
		return 0
	default:
		return http.StatusBadGateway
	}
}

// retryAfterSeconds renders the Retry-After header value (rounded up seconds).
func (e *orderedError) retryAfterSeconds() string {
	if e.RetryAfter <= 0 {
		return ""
	}
	seconds := int64((e.RetryAfter + time.Second - 1) / time.Second)
	return strconv.FormatInt(seconds, 10)
}

// orderedOutcome is the result of a coordination that committed output.
type orderedOutcome struct {
	Member    attemptMember
	Committed bool
	// Failed reports a committed attempt whose stream ended in a failure. The
	// consumer received the protocol-native terminal and accounting recorded an
	// error, never a success.
	Failed  bool
	Failure *attemptFailure
	// Settlement is set when the attempt committed before its terminal was
	// known. The renderer that owns the terminal MUST settle it exactly once:
	// Success clears the scopes, Fail cools the implicated ones. Until then the
	// scopes stay exactly as admission found them.
	Settlement *healthSettlement
}

// probeKeeper keeps the half-open probe leases ONE attempt took at admission
// alive for as long as that attempt can still produce evidence about the scope.
//
// It starts at ADMISSION, not at the commit. The lease TTL bounds a crashed
// probe, but an attempt can be slow BEFORE anything is committed — an upstream
// that stalls its response headers, a buffered (non-streaming) generation, a
// collected Responses body — and a renewal loop that only starts once the
// attempt committed leaves exactly that window unprotected: a competing request
// takes the lease after the TTL, and the only evidence about the scope then
// comes from an attempt that no longer owns it. The same keeper is handed to the
// deferred settlement when the attempt commits a stream (whose terminal can be
// minutes away) and stopped by every path that ends without one.
type probeKeeper struct {
	rt     *orderedRuntime
	scopes []healthScope
	owner  string

	stopOnce sync.Once
	stop     chan struct{}
	done     chan struct{}
	// running records that the renewal goroutine exists, so stopRenewing never
	// waits on a goroutine that was never started (nil scopes, no health
	// registry).
	running bool
}

// newProbeKeeper starts keeping an attempt's probe leases alive. A nil or
// scope-less keeper is inert, and every method tolerates a nil receiver.
func newProbeKeeper(rt *orderedRuntime, scopes []healthScope, owner string) *probeKeeper {
	keeper := &probeKeeper{rt: rt, scopes: scopes, owner: owner}
	keeper.start()
	return keeper
}

// start launches the renewal loop. Renewal is bounded: after
// halfOpenLeaseLifetimeCap it stops, so a renderer that dies without settling
// lets the lease expire instead of keeping the scope probing forever.
func (k *probeKeeper) start() {
	if k == nil || k.rt == nil || k.rt.health == nil || len(k.scopes) == 0 {
		return
	}
	interval := k.rt.leaseRenewInterval
	if interval <= 0 {
		interval = halfOpenLeaseTTL / halfOpenLeaseRenewDivisor
	}
	k.stop = make(chan struct{})
	k.done = make(chan struct{})
	k.running = true
	go func() {
		defer close(k.done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		started := k.rt.health.now()
		for {
			select {
			case <-k.stop:
				return
			case <-ticker.C:
				if k.rt.health.now().Sub(started) > halfOpenLeaseLifetimeCap {
					return
				}
				k.renewOnce()
			}
		}
	}()
}

// renewOnce re-asserts ownership of every lease this keeper holds. Only the
// current owner of the current credential generation is extended (see
// orderedHealth.renew): a superseded owner or a retired generation can neither
// keep nor steal a live probe.
func (k *probeKeeper) renewOnce() {
	if k == nil || k.rt == nil || k.rt.health == nil {
		return
	}
	for _, scope := range k.scopes {
		k.rt.health.renew(scope, k.owner)
	}
}

// stopRenewing ends the renewal loop and waits for it, so a settled attempt can
// never renew a lease it has already released. It is idempotent and safe on a
// keeper that never started.
func (k *probeKeeper) stopRenewing() {
	if k == nil {
		return
	}
	k.stopOnce.Do(func() {
		if !k.running {
			return
		}
		close(k.stop)
		<-k.done
	})
}

// healthSettlement settles the health of one committed attempt AFTER its
// terminal is known. Exactly one outcome counts; later calls are ignored.
//
// A deferred settlement OWNS the half-open probe lease the attempt took at
// admission: the lease is not released at the commit, because until the consumer
// has received the terminal (or gone away) no other request may probe the scope.
// Every settlement path — success, failure, abandon — releases it.
type healthSettlement struct {
	once   sync.Once
	rt     *orderedRuntime
	scopes []healthScope
	owner  string
	member attemptMember
	// probes is the keeper the attempt started at ADMISSION. Adopting it (rather
	// than starting a second one at the commit) means the lease is renewed
	// continuously from admission through settlement: there is no window in which
	// a slow attempt holds an expired lease.
	probes *probeKeeper
}

// newHealthSettlement builds a deferred settlement over the probe leases the
// attempt took at admission. When the attempt's keeper is supplied it is
// adopted; otherwise a keeper is started here, so a directly constructed
// settlement is still self-renewing. The return value is nil-safe: every method
// tolerates a nil receiver, so callers may hold nil for a non-deferred attempt.
func newHealthSettlement(rt *orderedRuntime, scopes []healthScope, owner string, member attemptMember, probes ...*probeKeeper) *healthSettlement {
	settlement := &healthSettlement{rt: rt, scopes: scopes, owner: owner, member: member}
	if len(probes) > 0 && probes[0] != nil {
		settlement.probes = probes[0]
		return settlement
	}
	settlement.probes = newProbeKeeper(rt, scopes, owner)
	return settlement
}

// renewProbes re-asserts ownership of every probe lease this settlement holds.
func (h *healthSettlement) renewProbes() {
	if h == nil {
		return
	}
	h.probes.renewOnce()
}

// stopRenewal ends the renewal loop and waits for it, so a settled attempt
// cannot renew a lease it has already released.
func (h *healthSettlement) stopRenewal() {
	if h == nil {
		return
	}
	h.probes.stopRenewing()
}

// Success clears the scopes of the attempt that committed a validated success
// terminal.
func (h *healthSettlement) Success() {
	if h == nil {
		return
	}
	h.once.Do(func() {
		for _, scope := range h.scopes {
			h.rt.health.reportSuccess(scope, h.owner)
		}
		h.releaseProbes()
	})
}

// Fail cools the scopes implicated by a committed attempt whose terminal was a
// failure. A downstream disconnect never penalizes health.
func (h *healthSettlement) Fail(failure *attemptFailure) {
	if h == nil {
		return
	}
	h.once.Do(func() {
		if failure != nil && !failure.ClientGone {
			reportCommittedFailureHealth(h.rt, h.scopes, h.member, failure)
		}
		h.releaseProbes()
	})
}

// Abandon settles nothing: the consumer went away before the terminal, so no
// outcome is evidence about the upstream. Only the probe lease is released, so a
// disconnected request cannot block a half-open scope for its whole TTL.
func (h *healthSettlement) Abandon() {
	if h == nil {
		return
	}
	h.once.Do(h.releaseProbes)
}

// releaseProbes drops the probe leases this settlement owns. A lease another
// request took over (or a retired generation's lease) is left untouched by
// release's owner/generation guards.
func (h *healthSettlement) releaseProbes() {
	if h.rt == nil {
		return
	}
	// Stop renewing BEFORE releasing: a renewal that landed after the release
	// could extend a lease the scope no longer owns.
	h.stopRenewal()
	for _, scope := range h.scopes {
		h.rt.health.release(scope, h.owner)
	}
}

// reportCommittedFailureHealth records the health of a committed attempt that
// failed afterwards. Only a scope the failure implicates cools: the offer always
// (a truncated stream or a 5xx body is the upstream's fault), and the runner
// when the failure is a runner outage. A success is never reported: nothing
// clears a cooldown for an attempt the consumer saw fail.
func reportCommittedFailureHealth(rt *orderedRuntime, scopes []healthScope, member attemptMember, failure *attemptFailure) {
	if failure == nil {
		return
	}
	if failure.Kind == failureRunner {
		if runner, ok := scopeForKind(scopes, scopeRunner); ok {
			cool := rt.health.reportTransient(runner, failure.RetryAfter, failure.Message)
			slog.Default().Warn("ordered attempt: committed runner failure cooled the runner scope",
				"runner", strings.TrimPrefix(runner.Key, "runner:"),
				"provider", member.Candidate.ProviderKey, "cooldown", cool, "reason", failure.Message)
		}
	}
	if offer, ok := scopeForKind(scopes, scopeOffer); ok {
		cool := rt.health.reportTransient(offer, failure.RetryAfter, failure.Message)
		slog.Default().Warn("ordered attempt: committed failure cooled the offer scope",
			"provider", member.Candidate.ProviderKey, "model_slug", member.Candidate.ModelSlug,
			"scope", offer.Key, "credential_generation", offer.Generation,
			"cooldown", cool, "reason", failure.Message)
	}
}

// ============================================================================
// Coordinator
// ============================================================================

// attemptFunc executes one member. It returns committed=true exactly when
// bytes reached the client (successfully committed output). When committed is
// false, the returned failure explains why the member could not serve — and is
// nil only when the failure was already classified as terminal by the caller.
type attemptFunc func(ctx context.Context, member attemptMember, owner string) (committed bool, failure *attemptFailure)

// orderedRuntime bundles the coordinator's mutable state.
type orderedRuntime struct {
	health             *orderedHealth
	pm                 func() *provider.ProviderManager
	now                func() time.Time
	attemptTimeout     time.Duration
	firstContentBudget time.Duration
	stageLimit         int
	// leaseRenewInterval overrides how often a deferred settlement re-asserts its
	// half-open leases (tests set it to drive renewal deterministically). Zero
	// uses halfOpenLeaseTTL/halfOpenLeaseRenewDivisor.
	leaseRenewInterval time.Duration
}

// orderedRuntimeFor lazily builds this server's coordinator state.
func (s *Server) orderedRuntimeFor() *orderedRuntime {
	s.orderedOnce.Do(func() {
		var durable store.OperationalStateStore
		if s.store != nil {
			if candidate, ok := s.store.(store.OperationalStateStore); ok {
				durable = candidate
			}
		}
		health := newOrderedHealth(durable)
		health.load(context.Background())
		s.ordered = &orderedRuntime{
			health:             health,
			pm:                 s.activeProviderManager,
			now:                time.Now,
			attemptTimeout:     defaultAttemptTimeout,
			firstContentBudget: defaultFirstContentBudget,
			stageLimit:         stagedAttemptLimit,
		}
	})
	return s.ordered
}

// coordinate walks the plan's members in administrator order and returns the
// first committed attempt or an aggregate terminal error. Each member gets at
// most one attempt per request, bounded by the request deadline.
func (s *Server) coordinate(ctx context.Context, plan *attemptPlan, attempt attemptFunc) (*orderedOutcome, *orderedError) {
	rt := s.orderedRuntimeFor()
	pm := plan.snapshotManager()
	if pm == nil {
		pm = rt.pm()
	}

	var (
		quotaWaits   []time.Duration
		otherWaits   []time.Duration
		diagnostics  []string
		skippedQuota int
		skippedOther int
		attempts     int
		lastFailure  *attemptFailure
		// mixedExhaustion records that at least one thing other than quota
		// happened: a member skipped for a non-quota scope, or an attempt that
		// failed for a non-quota reason. The aggregate error is a 429 only when
		// quota is the ONLY reason nothing served — a mixed exhaustion is a 503
		// even when the LAST attempt was a quota rejection.
		mixedExhaustion bool
	)

	if len(plan.Members) == 0 {
		message := plan.ineligible400Message()
		if len(plan.Skipped) > 0 {
			message += fmt.Sprintf("; unavailable members: %s", skippedDetail(plan.Skipped))
		}
		return nil, &orderedError{Kind: orderedErrUnsupported, Message: message}
	}

	for _, member := range plan.Members {
		if err := ctx.Err(); err != nil {
			return nil, deadlineOrCanceledError(ctx, plan.Model)
		}
		candidate := member.Candidate
		scopes := scopesForMember(pm, member)
		// The owner token must be unique per request: a repeated token would
		// let two requests share one half-open lease.
		owner := fmt.Sprintf("%s#%d#%d#%d", plan.Model, member.Ordinal, attempts, nextAttemptOwnerID())

		admitted := true
		admittedScopes := make([]healthScope, 0, len(scopes))
		// probeScopes are the scopes whose half-open probe lease this attempt
		// actually took. They are renewed from admission onward: the attempt may
		// spend its whole TTL waiting for upstream headers, collecting a buffered
		// body or rendering a terminal.
		probeScopes := make([]healthScope, 0, 1)
		for _, scope := range scopes {
			decision := rt.health.admit(scope, owner)
			if decision.HalfOpen {
				probeScopes = append(probeScopes, scope)
			}
			if !decision.Allowed {
				admitted = false
				// Any half-open lease already taken for this member is
				// released again: a member that cannot be admitted must not
				// block the scope for other requests.
				for _, held := range admittedScopes {
					rt.health.release(held, owner)
				}
				if scope.Kind == scopeQuota {
					// The SCOPE CLASS decides the aggregate error, not the quarantine
					// flag: a quota block is durable and therefore quarantined, but
					// "every member is rate limited" must stay a 429 with the
					// earliest Retry-After, never a 503.
					skippedQuota++
					quotaWaits = append(quotaWaits, decision.RetryAfter)
					diagnostics = append(diagnostics, fmt.Sprintf("%d:%s/%s skipped (quota cooling)",
						member.Ordinal, candidate.ProviderKey, candidate.ModelSlug))
				} else {
					skippedOther++
					mixedExhaustion = true
					otherWaits = append(otherWaits, decision.RetryAfter)
					diagnostics = append(diagnostics, fmt.Sprintf("%d:%s/%s skipped (%s cooling)",
						member.Ordinal, candidate.ProviderKey, candidate.ModelSlug, scope.Kind))
				}
				break
			}
			admittedScopes = append(admittedScopes, scope)
		}
		if !admitted {
			continue
		}

		attempts++
		timeout := rt.attemptTimeout
		if deadline, ok := ctx.Deadline(); ok {
			if remaining := time.Until(deadline); remaining < timeout {
				timeout = remaining
			}
		}
		attemptCtx, cancel := context.WithTimeout(ctx, timeout)
		// Hold the probe lease from ADMISSION: until this attempt settles, no
		// other request may probe a scope whose only evidence is still in flight.
		probes := newProbeKeeper(rt, probeScopes, owner)
		state := &attemptState{owner: owner, member: member, cancel: cancel}
		attemptCtx = context.WithValue(attemptCtx, attemptStateKey{}, state)
		// The attempt's transport, credential selection, feature policy and
		// pricing all read the ONE snapshot this request was resolved against.
		// A reload (or credential rotation) landing mid-request can therefore
		// not swap the upstream endpoint, key or price under a served attempt.
		attemptCtx = withPinnedRuntime(attemptCtx, plan.Snapshot, pm)
		// Pin the exact API key the plan derived this attempt's health
		// generation from: every client helper and rotation path reads it, so
		// the credential that signs the request is the credential the scope
		// names.
		if idx := member.Runtime.keyIndex(); idx >= 0 {
			attemptCtx = provider.WithPinnedKeyIndex(attemptCtx, candidate.ProviderKey, idx)
		}
		// A member attempt never performs a nested retry of its own.
		attemptCtx = provider.WithSingleAttempt(attemptCtx)

		committed, failure := attempt(attemptCtx, member, owner)
		if !committed || !state.detached {
			cancel()
		}

		// releaseLeases ends this attempt's probe leases. It is called AFTER the
		// verdict (the success/failure report), never before: releasing first would
		// let a competing request take the half-open lease in between, so this
		// attempt's evidence would be recorded against a scope another request now
		// owns. Renewal is stopped first, so no renewal can outlive the lease. A
		// committed stream whose terminal is not rendered yet hands its keeper to
		// the deferred settlement instead, which releases it at its own verdict.
		releaseLeases := func() {
			probes.stopRenewing()
			for _, scope := range scopes {
				rt.health.release(scope, owner)
			}
		}

		if committed {
			if !plan.Stream && !state.healthDeferred && ctx.Err() != nil {
				failure = &attemptFailure{Kind: failureCanceled, ClientGone: true, Message: ctx.Err().Error()}
			}
			if failure != nil {
				// A committed attempt that failed afterwards is a FAILED request.
				// Bytes already reached the consumer (and at most one
				// protocol-native failure terminal), so no other member may
				// contribute — but the outcome is not a success: the completion is
				// reclassified as an error, the implicated scopes cool (a downstream
				// disconnect never does), and nothing is cleared as a success.
				state.failCompletion(failure)
				if !failure.ClientGone {
					reportCommittedFailureHealth(rt, scopes, member, failure)
				}
				releaseLeases()
				state.flushCompletion(s)
				slog.Default().Info("ordered attempt committed then failed",
					"model", plan.Model, "provider", candidate.ProviderKey,
					"model_slug", candidate.ModelSlug, "ordinal", member.Ordinal,
					"client_gone", failure.ClientGone, "reason", failure.Message)
				return &orderedOutcome{Member: member, Committed: true, Failed: true, Failure: failure}, nil
			}
			if state.healthDeferred {
				// The attempt committed output the consumer has not received yet: a
				// stream still has to render its terminal, and a collected body still
				// has to be encoded and written. The renderer settles health once it
				// knows what was actually delivered; reporting success here would clear
				// a cooldown for a turn that may still die unterminated (or never be
				// written at all).
				state.flushCompletion(s)
				slog.Default().Info("ordered attempt committed; health settles after delivery",
					"model", plan.Model, "provider", candidate.ProviderKey,
					"model_slug", candidate.ModelSlug, "ordinal", member.Ordinal)
				return &orderedOutcome{Member: member, Committed: true,
					Settlement: newHealthSettlement(rt, scopes, owner, member, probes)}, nil
			}
			// A synchronous (buffered or non-streaming) attempt settles its health
			// HERE: the report is the verdict, and the lease is kept until it lands
			// so no competing probe can interleave with its own evidence.
			for _, scope := range scopes {
				rt.health.reportSuccess(scope, owner)
			}
			releaseLeases()
			state.flushCompletion(s)
			slog.Default().Info("ordered attempt committed",
				"model", plan.Model, "provider", candidate.ProviderKey,
				"model_slug", candidate.ModelSlug, "ordinal", member.Ordinal,
				"side_effects", state.sideEffects)
			return &orderedOutcome{Member: member, Committed: true}, nil
		}
		// A client cancellation (or the request deadline) wins over every
		// fallback decision, including the side-effect boundary: there is no
		// consumer left to answer, and a downstream disconnect must never
		// penalize member health.
		if ctx.Err() != nil {
			releaseLeases()
			return nil, deadlineOrCanceledError(ctx, plan.Model)
		}

		if state.sideEffects {
			// Crossing the boundary closed the retry window, regardless of how
			// the attempt failed afterwards.
			releaseLeases()
			message := fmt.Sprintf("model %q: attempt on %s/%s may have produced side effects and cannot be retried",
				plan.Model, candidate.ProviderKey, candidate.ModelSlug)
			return nil, &orderedError{Kind: orderedErrTerminal, Status: http.StatusBadGateway,
				Message: message, Diagnostic: failureDetail(failure)}
		}

		if failure == nil {
			failure = &attemptFailure{Kind: failureInternal, Status: http.StatusBadGateway,
				Message: "attempt failed without a classified cause"}
		}
		lastFailure = failure
		if failure.Kind != failureQuota {
			mixedExhaustion = true
		}

		if failure.Kind == failureCanceled || ctx.Err() != nil {
			releaseLeases()
			return nil, deadlineOrCanceledError(ctx, plan.Model)
		}

		// Record health for the scopes this failure implicates. The scopes are
		// the SAME generation-scoped ones admission read (pinned generation
		// included), so a failure reported by an attempt that started on the old
		// credential generation can never cool, quarantine or clear the new
		// generation's entry.
		switch failure.Kind {
		case failureQuota:
			scope, ok := scopeForKind(scopes, scopeQuota)
			if !ok {
				slog.Default().Error("ordered attempt: member has no quota scope; failure not recorded",
					"provider", candidate.ProviderKey, "model_slug", candidate.ModelSlug)
				break
			}
			cool := rt.health.reportQuota(scope, failure.RetryAfter, failure.Message)
			quotaWaits = append(quotaWaits, cool)
			slog.Default().Warn("ordered attempt: quota cooldown",
				"model", plan.Model, "provider", candidate.ProviderKey,
				"model_slug", candidate.ModelSlug, "scope", scope.Key,
				"credential_generation", scope.Generation,
				"cooldown", cool, "reason", failure.Message)
		case failureCredential:
			scope, ok := scopeForKind(scopes, scopeProvider)
			if !ok {
				slog.Default().Error("ordered attempt: member has no provider scope; failure not recorded",
					"provider", candidate.ProviderKey)
				break
			}
			rt.health.reportQuarantine(scope, failure.Message)
			skippedOther++
			slog.Default().Warn("ordered attempt: credential quarantined",
				"model", plan.Model, "provider", candidate.ProviderKey,
				"scope", scope.Key, "credential_generation", scope.Generation,
				"reason", failure.Message)
		case failureModelMissing:
			scope, ok := scopeForKind(scopes, scopeOffer)
			if !ok {
				slog.Default().Error("ordered attempt: member has no offer scope; failure not recorded",
					"provider", candidate.ProviderKey, "model_slug", candidate.ModelSlug)
				break
			}
			rt.health.reportQuarantine(scope, failure.Message)
			skippedOther++
			slog.Default().Warn("ordered attempt: offer quarantined",
				"model", plan.Model, "provider", candidate.ProviderKey,
				"model_slug", candidate.ModelSlug,
				"scope", scope.Key, "credential_generation", scope.Generation,
				"reason", failure.Message)
		case failureTransient:
			scope, ok := scopeForKind(scopes, scopeOffer)
			if !ok {
				slog.Default().Error("ordered attempt: member has no offer scope; failure not recorded",
					"provider", candidate.ProviderKey, "model_slug", candidate.ModelSlug)
				break
			}
			cool := rt.health.reportTransient(scope, failure.RetryAfter, failure.Message)
			otherWaits = append(otherWaits, cool)
			slog.Default().Warn("ordered attempt: transient cooldown",
				"model", plan.Model, "provider", candidate.ProviderKey,
				"model_slug", candidate.ModelSlug,
				"scope", scope.Key, "credential_generation", scope.Generation,
				"cooldown", cool, "reason", failure.Message)
		case failureRunner:
			// A runner that is down or crashed is an outage of the RUNNER: cool
			// that scope so every profile it hosts skips immediately instead of
			// rediscovering the same outage through its own offer.
			if runner, ok := scopeForKind(scopes, scopeRunner); ok {
				cool := rt.health.reportTransient(runner, failure.RetryAfter, failure.Message)
				otherWaits = append(otherWaits, cool)
				slog.Default().Warn("ordered attempt: runner cooldown",
					"model", plan.Model, "runner", strings.TrimPrefix(runner.Key, "runner:"),
					"provider", candidate.ProviderKey, "model_slug", candidate.ModelSlug,
					"scope", runner.Key, "cooldown", cool, "reason", failure.Message)
			} else {
				slog.Default().Error("ordered attempt: member has no runner scope; failure not recorded",
					"provider", candidate.ProviderKey, "model_slug", candidate.ModelSlug)
			}
			if offer, ok := scopeForKind(scopes, scopeOffer); ok {
				cool := rt.health.reportTransient(offer, failure.RetryAfter, failure.Message)
				otherWaits = append(otherWaits, cool)
				slog.Default().Warn("ordered attempt: transient cooldown",
					"model", plan.Model, "provider", candidate.ProviderKey,
					"model_slug", candidate.ModelSlug,
					"scope", offer.Key, "credential_generation", offer.Generation,
					"cooldown", cool, "reason", failure.Message)
			}
		}

		diagnostics = append(diagnostics, fmt.Sprintf("%d:%s/%s failed: %s",
			member.Ordinal, candidate.ProviderKey, candidate.ModelSlug, failure.Message))

		// The verdict is recorded: release the probe leases it was recorded under
		// (unless a deferred settlement still owns them).
		releaseLeases()

		if !failure.retryable() {
			// Deterministic rejection: terminal with the upstream status
			// sanitized to a bridge error.
			status := failure.Status
			if status == 0 || status < 400 {
				status = http.StatusBadGateway
			}
			if failure.Kind == failureDeterministic {
				status = http.StatusBadGateway
			}
			return nil, &orderedError{
				Kind:   orderedErrTerminal,
				Status: status,
				Message: fmt.Sprintf("model %q: upstream %s/%s rejected the request: %s",
					plan.Model, candidate.ProviderKey, candidate.ModelSlug, failure.Message),
				RetryAfter: failure.RetryAfter,
				Diagnostic: failureDetail(failure),
			}
		}
	}

	// Nothing committed: build the aggregate terminal error.
	if ctx.Err() != nil {
		return nil, deadlineOrCanceledError(ctx, plan.Model)
	}
	detail := strings.Join(diagnostics, "; ")
	// Every eligible member was blocked by quota and nothing else: that alone is
	// a 429 with the earliest usable Retry-After. A mixed exhaustion — any
	// quarantine, transport failure or other attempt — is a 503, even when the
	// last attempt happened to be a quota rejection.
	if !mixedExhaustion {
		if skippedQuota > 0 && lastFailure == nil {
			return nil, &orderedError{
				Kind:       orderedErrQuotaBlocked,
				Message:    fmt.Sprintf("model %q: all eligible members are rate limited", plan.Model),
				RetryAfter: earliestUsable(quotaWaits),
				Diagnostic: detail,
			}
		}
		if lastFailure != nil && lastFailure.Kind == failureQuota {
			return nil, &orderedError{
				Kind:       orderedErrQuotaBlocked,
				Message:    fmt.Sprintf("model %q: upstream quota exhausted", plan.Model),
				RetryAfter: earliestUsable(quotaWaits),
				Diagnostic: detail,
			}
		}
	}
	waits := append(append([]time.Duration{}, quotaWaits...), otherWaits...)
	return nil, &orderedError{
		Kind:       orderedErrUnavailable,
		Message:    fmt.Sprintf("model %q: no member could serve the request", plan.Model),
		RetryAfter: earliestUsable(waits),
		Diagnostic: detail,
	}
}

// deadlineOrCanceledError distinguishes a bridge deadline (504) from a client
// disconnect (nothing to write).
func deadlineOrCanceledError(ctx context.Context, model string) *orderedError {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return &orderedError{
			Kind:    orderedErrDeadline,
			Status:  http.StatusGatewayTimeout,
			Message: fmt.Sprintf("model %q: the request deadline expired before any member produced a response", model),
		}
	}
	return &orderedError{Kind: orderedErrClientGone, Message: "client disconnected"}
}

// attemptOwnerSeq makes every half-open lease owner unique per request.
var attemptOwnerSeq atomic.Int64

// nextAttemptOwnerID returns a process-unique owner id.
func nextAttemptOwnerID() int64 {
	return attemptOwnerSeq.Add(1)
}

// earliestUsable returns the smallest positive duration in the list: the soonest
// point at which any member could serve again. Zero when nothing is cooling.
func earliestUsable(values []time.Duration) time.Duration {
	var earliest time.Duration
	for _, v := range values {
		if v <= 0 {
			continue
		}
		if earliest == 0 || v < earliest {
			earliest = v
		}
	}
	return earliest
}

// skippedDetail renders provider-skipped members for a 400 message.
func skippedDetail(skipped []provider.SkippedMember) string {
	parts := make([]string, 0, len(skipped))
	for _, member := range skipped {
		parts = append(parts, fmt.Sprintf("%s/%s (%s)", member.Provider, member.Model, member.Reason))
	}
	return strings.Join(parts, ", ")
}

// asNoAvailableMember reports whether err is a wrapper whose current members
// can all be skipped (disabled, not allowlisted, unknown).
func asNoAvailableMember(err error) (*provider.NoAvailableMemberError, bool) {
	var noMember *provider.NoAvailableMemberError
	if errors.As(err, &noMember) {
		return noMember, true
	}
	return nil, false
}

// failureDetail renders a sanitized diagnostic string (no credentials).
func failureDetail(failure *attemptFailure) string {
	if failure == nil {
		return ""
	}
	if failure.Status != 0 {
		return fmt.Sprintf("status %d: %s", failure.Status, failure.Message)
	}
	return failure.Message
}

// onRequestCompletedFor is the attempt-aware consumer-completion hook. Inside a
// coordinated attempt the call is captured instead of emitted, so a discarded
// attempt never produces a second consumer completion: the coordinator emits the
// committed attempt's record (or one aggregate failure record) per request.
func (server *Server) onRequestCompletedFor(ctx context.Context, model, actualModel, providerKey string, startTime time.Time, usage plugin.RequestUsage, cost float64, status, errMsg string) {
	if state := attemptFromContext(ctx); state != nil {
		state.capture(completionRecord{
			Model:       model,
			ActualModel: actualModel,
			ProviderKey: providerKey,
			Start:       startTime,
			Usage:       usage,
			Cost:        cost,
			Status:      status,
			Error:       errMsg,
		})
		return
	}
	server.onRequestCompleted(model, actualModel, providerKey, startTime, usage, cost, status, errMsg)
}

// ============================================================================
// Error rendering
// ============================================================================

// writeOrderedOpenAIError renders an aggregate error in the OpenAI error shape
// (used by the Responses and Chat Completions inbounds).
func writeOrderedOpenAIError(w http.ResponseWriter, err *orderedError) {
	if err == nil || err.Kind == orderedErrClientGone {
		return
	}
	status := err.httpStatus()
	if retry := err.retryAfterSeconds(); retry != "" {
		w.Header().Set("Retry-After", retry)
	}
	code := "provider_error"
	switch err.Kind {
	case orderedErrUnsupported:
		code = "unsupported_request"
	case orderedErrQuotaBlocked:
		code = "rate_limit_exceeded"
	case orderedErrUnavailable:
		code = "provider_unavailable"
	case orderedErrDeadline:
		code = "request_timeout"
	}
	errType := "server_error"
	if status < 500 {
		errType = "invalid_request_error"
	}
	writeOpenAIError(w, status, openaiErrorPayload(errType, code, err.Message))
}

// writeOrderedAnthropicError renders an aggregate error in the Anthropic shape.
func writeOrderedAnthropicError(w http.ResponseWriter, err *orderedError) {
	if err == nil || err.Kind == orderedErrClientGone {
		return
	}
	status := err.httpStatus()
	if retry := err.retryAfterSeconds(); retry != "" {
		w.Header().Set("Retry-After", retry)
	}
	writeAnthropicError(w, status, inboundAnthropicErrorType(status), err.Message)
}

// openaiErrorPayload builds the OpenAI error envelope.
func openaiErrorPayload(errType, code, message string) openai.ErrorResponse {
	return openai.ErrorResponse{Error: openai.ErrorObject{
		Message: message,
		Type:    errType,
		Code:    code,
	}}
}
