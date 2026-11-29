// This file enforces the ACP lifecycle boundary on the generic config-graph
// surfaces and owns the atomic graph-commit hook that records revocation
// intent. An edit that touches an ACP provider must not bypass the
// authenticated, serialized lifecycle the dedicated ACP management routes
// follow: it fails closed when no management token is configured, commits
// under the ACP lifecycle lock, and every credential reference a graph write
// removes - including one removed by deleting the last provider of a runner -
// becomes a durable pending revocation inside the same SQLite transaction as
// the graph change itself, together with the recoverable runner transport
// needed to execute it later.
package api

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	"providerbridge/internal/acprunner"
	"providerbridge/internal/config"
	"providerbridge/internal/service/configgraph"
	"providerbridge/internal/service/store"
)

// acpPendingRevocationReason is the durable intent recorded when a graph
// write removes a credential reference.
const acpPendingRevocationReason = "a config graph change removed the credential reference"

// acpRunnerTransport is the recoverable dial configuration recorded with a
// durable pending revocation. A revocation whose provider was deleted (for
// example the last provider of a runner) cannot be dialed from the fresh
// graph, so the transport the credential was staged at is captured in the
// same transaction that removes the reference. It carries transport
// coordinates only - never credential material.
type acpRunnerTransport struct {
	RunnerID           string `json:"runner_id,omitempty"`
	Address            string `json:"address,omitempty"`
	ServerName         string `json:"server_name,omitempty"`
	CAFile             string `json:"ca_file,omitempty"`
	CertFile           string `json:"cert_file,omitempty"`
	KeyFile            string `json:"key_file,omitempty"`
	BridgeID           string `json:"bridge_id,omitempty"`
	ProfileID          string `json:"profile_id,omitempty"`
	CredentialRevision uint64 `json:"credential_revision,omitempty"`
	StoreID            string `json:"credential_store_id,omitempty"`
	TrustAnchor        string `json:"credential_trust_anchor,omitempty"`
}

func acpTransportOf(acp config.ACPProviderConfig) acpRunnerTransport {
	return acpRunnerTransport{
		RunnerID:           acp.RunnerID,
		Address:            acp.Address,
		ServerName:         acp.ServerName,
		CAFile:             acp.CAFile,
		CertFile:           acp.CertFile,
		KeyFile:            acp.KeyFile,
		BridgeID:           acp.BridgeID,
		ProfileID:          acp.ProfileID,
		CredentialRevision: acp.CredentialRevision,
		StoreID:            acp.StoreID,
		TrustAnchor:        acp.TrustAnchor,
	}
}

func (t acpRunnerTransport) config() config.ACPProviderConfig {
	return config.ACPProviderConfig{
		RunnerID:    t.RunnerID,
		Address:     t.Address,
		ServerName:  t.ServerName,
		CAFile:      t.CAFile,
		CertFile:    t.CertFile,
		KeyFile:     t.KeyFile,
		BridgeID:    t.BridgeID,
		ProfileID:   t.ProfileID,
		StoreID:     t.StoreID,
		TrustAnchor: t.TrustAnchor,
	}
}

func (t acpRunnerTransport) usable() bool {
	return t.Address != "" && t.StoreID != "" && t.TrustAnchor != ""
}

func encodeACPTransport(t acpRunnerTransport) string {
	encoded, err := json.Marshal(t)
	if err != nil {
		return ""
	}
	return string(encoded)
}

func decodeACPTransport(metadata string) (acpRunnerTransport, error) {
	if strings.TrimSpace(metadata) == "" {
		return acpRunnerTransport{}, errors.New("no runner transport recorded")
	}
	var t acpRunnerTransport
	if err := json.Unmarshal([]byte(metadata), &t); err != nil {
		return acpRunnerTransport{}, fmt.Errorf("decode recorded runner transport: %w", err)
	}
	return t, nil
}

// A bound reference carries the store identity and original TLS trust
// anchor. Older references retain their declared CA and are unproven.
type acpRunnerTrust struct {
	runnerID, caFile, storeID, trustAnchor string
}

func (t acpRunnerTransport) trust() acpRunnerTrust {
	return acpRunnerTrust{t.RunnerID, t.CAFile, t.StoreID, t.TrustAnchor}
}

type acpCredentialLocation struct {
	acpRunnerTrust
	instance          string
	version, revision uint64
}

func acpLocation(acp *config.ACPProviderConfig) acpCredentialLocation {
	if acp == nil {
		return acpCredentialLocation{}
	}
	return acpCredentialLocation{acpTransportOf(*acp).trust(), acp.CredentialInstance, acp.CredentialVersion, acp.CredentialRevision}
}

func acpRevocationRow(transport acpRunnerTransport, instance string, version uint64, revision string) store.OperationalStateRow {
	id := base64.RawURLEncoding.EncodeToString
	trust := sha256.Sum256([]byte(transport.TrustAnchor))
	return store.OperationalStateRow{
		ScopeKey: fmt.Sprintf("%s:v5:%s:%s:%d:%s:%s:%s:%d", acpPendingRevocationKind,
			id([]byte(transport.RunnerID)), id([]byte(instance)), version, id([]byte(transport.CAFile)),
			id([]byte(transport.StoreID)), id(trust[:]), transport.CredentialRevision),
		Kind:       acpPendingRevocationKind,
		Reason:     acpPendingRevocationReason,
		Generation: revision,
		Metadata:   encodeACPTransport(transport),
	}
}

// acpBindCommit is a per-transaction authorization created only after the
// dedicated lifecycle has staged and probed this exact reference.
type acpBindCommitKey struct{}

type acpBindCommit struct {
	provider string
	target   config.ACPProviderConfig
}

// acpProviderConfigEqual compares two ACP references field by field. The struct
// carries a slice (the approved MCP server names) so it is no longer comparable
// with ==; every other coordinate still has to match exactly.
func acpProviderConfigEqual(a, b config.ACPProviderConfig) bool {
	if a.RunnerID != b.RunnerID || a.Address != b.Address || a.ServerName != b.ServerName ||
		a.CAFile != b.CAFile || a.CertFile != b.CertFile || a.KeyFile != b.KeyFile ||
		a.ProfileID != b.ProfileID || a.CredentialInstance != b.CredentialInstance ||
		a.CredentialVersion != b.CredentialVersion || a.CredentialRevision != b.CredentialRevision ||
		a.BridgeID != b.BridgeID || a.StoreID != b.StoreID || a.TrustAnchor != b.TrustAnchor {
		return false
	}
	if len(a.MCP) != len(b.MCP) {
		return false
	}
	for i := range a.MCP {
		if a.MCP[i] != b.MCP[i] {
			return false
		}
	}
	return true
}

func requiresACPBind(old, next *config.ACPProviderConfig) bool {
	if next == nil || next.CredentialInstance == "" {
		return false
	}
	return old == nil || acpLocation(old) != acpLocation(next) ||
		old.ProfileID != next.ProfileID
}

// acpGraphCommitHook authorizes new references and writes removed references
// in the graph transaction.
type acpGraphCommitHook struct{}

func (acpGraphCommitHook) GraphCommitRows(ctx context.Context, old, new config.FileConfig, revision string) ([]store.OperationalStateRow, error) {
	bind, _ := ctx.Value(acpBindCommitKey{}).(acpBindCommit)
	var retiring acpCredentialLocation
	var retiringTransport acpRunnerTransport
	var retiringSuccessor uint64
	live := make(map[acpCredentialLocation]bool)
	for key, def := range new.Providers {
		if def.Protocol != config.ProtocolACP || def.ACP == nil {
			continue
		}
		next := config.ACPProviderConfig(*def.ACP)
		previousDef := old.Providers[key]
		var previous *config.ACPProviderConfig
		if previousDef.Protocol == config.ProtocolACP && previousDef.ACP != nil {
			value := config.ACPProviderConfig(*previousDef.ACP)
			previous = &value
		}
		loc := acpLocation(&next)
		live[loc] = true
		if !requiresACPBind(previous, &next) {
			continue
		}
		if key != bind.provider || !acpProviderConfigEqual(next, bind.target) || strconv.FormatUint(next.CredentialRevision, 10) != revision {
			return nil, fmt.Errorf("%w: %s", store.ErrACPCredentialVerification, key)
		}
		if prev := acpLocation(previous); prev.storeID != "" && prev.acpRunnerTrust == loc.acpRunnerTrust && prev.instance == loc.instance {
			if loc.version <= prev.version {
				return nil, fmt.Errorf("%w: credential version must advance", store.ErrACPCredentialVerification)
			}
			retiring = prev
			retiringTransport = acpTransportOf(*previous)
			retiringSuccessor = loc.version
		}
	}
	if bind.provider != "" {
		target := acpLocation(&bind.target)
		for key, def := range new.Providers {
			if key == bind.provider || def.Protocol != config.ProtocolACP || def.ACP == nil {
				continue
			}
			if (def.ACP.RunnerID == target.runnerID || (target.storeID != "" && def.ACP.StoreID == target.storeID)) && def.ACP.CredentialInstance == target.instance {
				return nil, errACPCredentialShared
			}
		}
	}
	rows := make([]store.OperationalStateRow, 0)
	// Every credential reference a graph write removes becomes a durable
	// revocation intent, even when a surviving unpinned legacy provider may
	// still reference the same runner/instance/version: the row preserves
	// the executable transport, and reconcile fails the revocation closed
	// while that reference survives (acpRevocationBlockedByUnpinned) - the
	// recorded intent must never erase a credential the graph still
	// references through a store it cannot prove.
	for _, key := range sortedProviderKeys(old.Providers) {
		def := old.Providers[key]
		if def.Protocol != config.ProtocolACP || def.ACP == nil {
			continue
		}
		acp := config.ACPProviderConfig(*def.ACP)
		loc := acpLocation(&acp)
		if loc.instance == "" || loc.version == 0 || live[loc] || loc == retiring {
			continue
		}
		rows = append(rows, acpRevocationRow(acpTransportOf(acp), loc.instance, loc.version, revision))
		live[loc] = true
	}
	// The same-instance rotation's predecessor is deliberately NOT a pending
	// revocation - a revocation would cancel its live turns. Its drain intent
	// is recorded here, inside the same transaction, so a bind the runner
	// never confirms (followed by a provider deletion or a later rotation)
	// cannot lose the cleanup; reconciliation drives it as a
	// credential/retire at the recorded store proof.
	if retiring.instance != "" {
		rows = append(rows, acpPredecessorRow(retiringTransport, retiring.instance, retiring.version, retiringSuccessor, revision))
	}
	return rows, nil
}

func sortedProviderKeys[V any](providers map[string]V) []string {
	keys := make([]string, 0, len(providers))
	for key := range providers {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func isACPProviderDef(def config.ProviderDef) bool {
	return def.Protocol == config.ProtocolACP && def.ACP != nil
}

// requireACPManagementAuth enforces the ACP management authentication rule
// on a generic graph edit that touches ACP: the bridge must have a
// configured management token. (When a token exists, the outer auth
// middleware has already verified the bearer credential.) Without a token
// the request is denied instead of passing through anonymously.
func (r *Router) requireACPManagementAuth(w http.ResponseWriter) bool {
	if token := r.server.CurrentConfig().AuthToken(); token == "" {
		respondError(w, http.StatusForbidden, "acp_auth_not_configured",
			"this config edit touches an ACP provider, which requires a configured server auth token; refusing anonymous access")
		return false
	}
	return true
}

// offerTargetProvider splits a "provider/model" resource or staged-change
// target into its provider key, reporting false for shapes that cannot name
// one.
func offerTargetProvider(target string) (string, bool) {
	idx := strings.Index(target, "/")
	if idx <= 0 || idx == len(target)-1 {
		return "", false
	}
	return target[:idx], true
}

// patchTouchesACP reports whether a graph patch can change an ACP provider:
// any provider-kind operation on a provider that is (or becomes) ACP, and
// any offer-kind operation whose target provider is ACP.
func patchTouchesACP(cfg *config.Config, req configgraph.PatchRequest) bool {
	for _, op := range req.Changes {
		switch op.Kind {
		case configgraph.ResourceProvider:
			if def, ok := cfg.ProviderDefs[op.ID]; ok && isACPProviderDef(def) {
				return true
			}
			if op.Field == "protocol" {
				if protocol, _ := op.Value.(string); protocol == config.ProtocolACP {
					return true
				}
			}
			if len(op.Field) >= 3 && op.Field[:3] == "acp" {
				return true
			}
		case configgraph.ResourceProviderOffer:
			providerKey, ok := offerTargetProvider(op.ID)
			if !ok {
				// An unparsable offer id still names an offer resource on a
				// provider that may be ACP; treat it as touching ACP so the
				// edit is validated under the lifecycle boundary.
				return true
			}
			if def, ok := cfg.ProviderDefs[providerKey]; ok && isACPProviderDef(def) {
				return true
			}
		}
	}
	return false
}

// createdProviderTouchesACP reports whether a provider (or offer) resource
// creation would install or mutate ACP provider state.
func createdProviderTouchesACP(cfg *config.Config, kind configgraph.ResourceKind, id string, value map[string]any) bool {
	switch kind {
	case configgraph.ResourceProvider:
		if protocol, _ := value["protocol"].(string); protocol == config.ProtocolACP {
			return true
		}
		_, hasACP := value["acp"]
		return hasACP
	case configgraph.ResourceProviderOffer:
		providerKey, ok := offerTargetProvider(id)
		if !ok {
			return true
		}
		if def, exists := cfg.ProviderDefs[providerKey]; exists && isACPProviderDef(def) {
			return true
		}
		if providerValue, has := value["provider"].(string); has && providerValue != "" {
			if def, exists := cfg.ProviderDefs[providerValue]; exists && isACPProviderDef(def) {
				return true
			}
		}
	}
	return false
}

// importTouchesACP reports whether an imported configuration carries ACP
// provider definitions.
func importTouchesACP(cfg config.Config) bool {
	for _, def := range cfg.ProviderDefs {
		if isACPProviderDef(def) {
			return true
		}
	}
	return false
}

var (
	errACPAuthRequired      = errors.New("this config edit touches an ACP provider and requires a configured server auth token")
	errACPOfferVerification = errors.New("ACP offers must be verified through the ACP provider offers endpoint")
)

// guardACPGraphCandidate checks the exact graph being written, including
// changes to offer availability through provider-level allowlist edits.
func (r *Router) guardACPGraphCandidate(before, after *config.Config) error {
	for key, old := range before.ProviderDefs {
		if isACPProviderDef(old) && !sameProviderDefinition(old, after.ProviderDefs[key]) && r.server.CurrentConfig().AuthToken() == "" {
			return errACPAuthRequired
		}
	}
	for key, next := range after.ProviderDefs {
		if !isACPProviderDef(next) {
			continue
		}
		old := before.ProviderDefs[key]
		if sameProviderDefinition(old, next) {
			continue
		}
		if r.server.CurrentConfig().AuthToken() == "" {
			return errACPAuthRequired
		}

		if requiresACPBind(old.ACP, next.ACP) {
			return fmt.Errorf("%w: %s", store.ErrACPCredentialVerification, key)
		}

		selectionContextChanged := old.ACP != nil &&
			(old.ACP.RunnerID != next.ACP.RunnerID || old.ACP.CAFile != next.ACP.CAFile || old.ACP.ProfileID != next.ACP.ProfileID)
		for _, offer := range next.Offers {
			previous, existed := old.Offer(offer.Model)
			// Removal and deactivation are safe generic operations. Any
			// creation, option edit or reactivation needs a fresh probe.
			enabled := next.OfferAvailability(offer.Model) == config.OfferAvailable
			activated := previous.Disabled && !offer.Disabled || enabled &&
				(old.OfferAvailability(offer.Model) != config.OfferAvailable || selectionContextChanged)
			previous.Disabled = offer.Disabled
			if !isACPProviderDef(old) || !existed || !reflect.DeepEqual(previous, offer) || activated {
				return fmt.Errorf("%w: %s/%s", errACPOfferVerification, key, offer.Model)
			}
		}
	}
	return nil
}

func sameProviderDefinition(old, next config.ProviderDef) bool {
	// Models is derived from the shared catalog rather than written as part
	// of the provider definition.
	old.Models, next.Models = nil, nil
	return reflect.DeepEqual(old, next)
}

func stagedChangeTouchesACP(before, after *config.Config, ch store.ChangeRow) bool {
	isACP := func(key string) bool {
		return isACPProviderDef(before.ProviderDefs[key]) || isACPProviderDef(after.ProviderDefs[key])
	}
	switch ch.Resource {
	case "provider":
		if isACP(ch.TargetKey) {
			return true
		}
		var fields struct {
			Protocol string          `json:"protocol"`
			ACP      json.RawMessage `json:"acp"`
		}
		return ch.After != "" && json.Unmarshal([]byte(ch.After), &fields) == nil &&
			(fields.Protocol == config.ProtocolACP || (len(fields.ACP) != 0 && string(fields.ACP) != "null"))
	case "offer":
		if key, ok := offerTargetProvider(ch.TargetKey); ok && isACP(key) {
			return true
		}
		// Upserts use the payload's provider_key rather than the target.
		var fields struct {
			Provider string `json:"provider_key"`
		}
		return ch.After != "" && json.Unmarshal([]byte(ch.After), &fields) == nil && isACP(fields.Provider)
	default:
		return false
	}
}

// retryPendingACPRevocationsNow runs under the graph/lifecycle lock.
func (r *Router) retryPendingACPRevocationsNow(ctx context.Context, committedRevision string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
	defer cancel()
	cfg, err := r.store.LoadAll()
	if err != nil {
		slog.Warn("acp graph edit follow-up skipped: config unavailable", "error", err)
		return
	}
	rows, err := r.listPendingACPRevocations(ctx)
	if err != nil {
		slog.Warn("acp graph edit follow-up could not list pending revocations", "error", err)
		return
	}
	for _, row := range rows {
		target, ok := parseACPRevocationKey(row.ScopeKey)
		if !ok || ctx.Err() != nil || committedRevision != "" && row.Generation != committedRevision {
			continue
		}
		outcome := &acpReconcileOutcome{}
		r.reconcilePendingRevocation(ctx, cfg, row, target, false, outcome)
		for _, warning := range outcome.RevocationErrs {
			slog.Warn("acp graph edit follow-up revocation pending", "runner", target.RunnerID, "reason", warning)
		}
	}
}

// acpPendingLifecycleRunners includes runners that have pending work but no
// provider in the graph, including interrupted first enrollments.
func (r *Router) acpPendingLifecycleRunners(ctx context.Context) ([]string, error) {
	rows, err := r.listPendingACPRevocations(ctx)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool)
	out := make([]string, 0)
	for _, row := range rows {
		target, ok := parseACPRevocationKey(row.ScopeKey)
		if !ok || seen[target.RunnerID] {
			continue
		}
		seen[target.RunnerID] = true
		out = append(out, target.RunnerID)
	}
	stages, err := r.listACPOperationalStates(ctx, acpStageIntentKind)
	if err != nil {
		return nil, err
	}
	for _, row := range stages {
		intent, err := decodeACPStageIntent(row)
		if err != nil {
			slog.Warn("cannot decode ACP stage intent", "revision", row.Generation, "error", err)
			continue
		}
		if id := intent.Transport.RunnerID; !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	predecessors, err := r.listACPOperationalStates(ctx, acpPredecessorKind)
	if err != nil {
		return nil, err
	}
	for _, row := range predecessors {
		target, _, ok := parseACPPredecessorKey(row.ScopeKey)
		if !ok || seen[target.RunnerID] {
			continue
		}
		seen[target.RunnerID] = true
		out = append(out, target.RunnerID)
	}

	sort.Strings(out)
	return out, nil
}

// acpRevocationAlreadyGone reports whether a runner revoke failed because
// the generation is already gone at the verified credential store (for
// example, an earlier attempt revoked it before returning a response).
func acpRevocationAlreadyGone(err error) bool {
	var rpcErr *acprunner.Error
	if !errors.As(err, &rpcErr) {
		return false
	}
	switch rpcErr.Code {
	case acprunner.CodeNotFound:
		return true
	default:
		return false
	}
}
