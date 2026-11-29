// This file enforces the ACP lifecycle boundary on the generic config-graph
// surfaces: graph patches, resource create/delete, YAML import and the
// pending-changes apply. An edit that touches an ACP provider must not bypass
// the authenticated, serialized lifecycle the dedicated ACP management routes
// follow - it fails closed when no management token is configured, commits
// under the ACP lifecycle lock, and hands removed credential references to
// the durable pending-revocation machinery so the runner converges through
// reconcile.
package api

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"time"

	"providerbridge/internal/acprunner"
	"providerbridge/internal/config"
	"providerbridge/internal/service/configgraph"
)

// acpRunnerRef is one runner-scoped credential reference snapshot used to
// diff a graph edit's before/after state.
type acpRunnerRef struct {
	RunnerID   string
	InstanceID string
	Version    uint64
}

func acpGraphRefs(cfg *config.Config) []acpRunnerRef {
	refs := make([]acpRunnerRef, 0)
	for _, def := range cfg.ProviderDefs {
		if def.Protocol != config.ProtocolACP || def.ACP == nil {
			continue
		}
		if def.ACP.CredentialInstance == "" || def.ACP.CredentialVersion == 0 {
			continue
		}
		refs = append(refs, acpRunnerRef{
			RunnerID:   def.ACP.RunnerID,
			InstanceID: def.ACP.CredentialInstance,
			Version:    def.ACP.CredentialVersion,
		})
	}
	return refs
}

func acpRunnerRefSet(refs []acpRunnerRef) map[acpRunnerRef]bool {
	out := make(map[acpRunnerRef]bool, len(refs))
	for _, ref := range refs {
		out[ref] = true
	}
	return out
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

// patchTouchesACP reports whether a graph patch can change an ACP provider:
// any provider-kind operation on a provider that is (or becomes) ACP.
func patchTouchesACP(cfg *config.Config, req configgraph.PatchRequest) bool {
	for _, op := range req.Changes {
		if op.Kind != configgraph.ResourceProvider {
			continue
		}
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
	}
	return false
}

// createdProviderTouchesACP reports whether a provider resource creation
// would install an ACP provider definition.
func createdProviderTouchesACP(kind configgraph.ResourceKind, value map[string]any) bool {
	if kind != configgraph.ResourceProvider {
		return false
	}
	if protocol, _ := value["protocol"].(string); protocol == config.ProtocolACP {
		return true
	}
	_, hasACP := value["acp"]
	return hasACP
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

// pendingChangesTouchACP reports whether staged (pending) changes can
// change an ACP provider. Both the target's current definition and the staged
// After payload are considered, so converting a provider to ACP, editing an
// existing ACP provider and deleting one are all covered.
func (r *Router) pendingChangesTouchACP() (bool, error) {
	changes, err := r.store.ListPendingChanges()
	if err != nil {
		return false, err
	}
	if len(changes) == 0 {
		return false, nil
	}
	cfg, err := r.store.LoadAll()
	if err != nil {
		return false, err
	}
	for _, ch := range changes {
		if ch.Resource != "provider" {
			continue
		}
		if def, ok := cfg.ProviderDefs[ch.TargetKey]; ok && isACPProviderDef(def) {
			return true, nil
		}
		if ch.After == "" {
			continue
		}
		var after map[string]any
		if err := json.Unmarshal([]byte(ch.After), &after); err != nil {
			// The apply path will surface the malformed row; treat it as
			// not touching ACP here.
			continue
		}
		if protocol, _ := after["protocol"].(string); protocol == config.ProtocolACP {
			return true, nil
		}
		if acpValue, ok := after["acp"]; ok && acpValue != nil {
			return true, nil
		}
	}
	return false, nil
}

// afterACPGraphEdit runs after a graph edit that touched ACP committed. It
// diffs the runner-scoped credential references around the commit, records a
// durable pending revocation for every reference the edit removed, and then
// retries those revocations immediately, dialing each runner with the
// coordinates the BEFORE graph still holds (a deletion can remove the last
// provider configured for a runner, so the after graph alone cannot always
// provide transport coordinates). A retry that cannot complete leaves the
// durable row for the next reconcile.
func (r *Router) afterACPGraphEdit(ctx context.Context, before *config.Config) {
	cfg, err := r.store.LoadAll()
	if err != nil {
		slog.Warn("acp graph edit follow-up skipped: config unavailable", "error", err)
		return
	}
	after := acpRunnerRefSet(acpGraphRefs(cfg))
	removedByRunner := make(map[string][]acpRunnerRef)
	for _, ref := range acpGraphRefs(before) {
		if after[ref] {
			continue
		}
		removedByRunner[ref.RunnerID] = append(removedByRunner[ref.RunnerID], ref)
	}
	if len(removedByRunner) == 0 {
		return
	}
	revision, err := r.store.CurrentRevision()
	if err != nil {
		slog.Warn("acp graph edit follow-up could not read the revision", "error", err)
	}
	// Durable first: every removed reference becomes a pending revocation
	// before any runner is contacted, so an interruption at any point leaves
	// the revocation retryable.
	for runnerID, refs := range removedByRunner {
		for _, ref := range refs {
			r.recordPendingACPRevocation(ctx, runnerID, ref.InstanceID, ref.Version,
				parseRevisionOrZero(revision), "a config graph edit removed the credential reference")
			slog.Warn("acp graph edit removed a credential reference; the pending revocation is persisted",
				"runner", runnerID, "instance", ref.InstanceID, "version", ref.Version)
		}
	}
	retryCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	runnerIDs := make([]string, 0, len(removedByRunner))
	for id := range removedByRunner {
		runnerIDs = append(runnerIDs, id)
	}
	sort.Strings(runnerIDs)
	for _, runnerID := range runnerIDs {
		acp, ok := acpConfigForRunner(before, runnerID)
		if !ok {
			slog.Warn("acp graph edit removed the last provider of a runner; its pending revocations wait for a reconcile with fresh coordinates",
				"runner", runnerID)
			continue
		}
		runner, err := r.acpRunner(retryCtx, acp)
		if err != nil {
			slog.Warn("acp graph edit follow-up could not dial the runner; pending revocations remain durable",
				"runner", runnerID, "error", err)
			continue
		}
		for _, ref := range removedByRunner[runnerID] {
			if _, err := runner.Revoke(retryCtx, acprunner.RevokeRequest{
				InstanceID: ref.InstanceID,
				Version:    ref.Version,
			}); err != nil {
				slog.Warn("acp graph edit follow-up revoke failed; the pending revocation stays durable for reconcile",
					"runner", runnerID, "instance", ref.InstanceID, "version", ref.Version, "error", err)
				continue
			}
			if err := r.cancelPendingACPRevocationRow(retryCtx, acpRevocationKey(ref.RunnerID, ref.InstanceID, ref.Version)); err != nil {
				slog.Warn("acp pending revocation completed but could not be cleared",
					"runner", runnerID, "instance", ref.InstanceID, "version", ref.Version, "error", err)
			}
		}
		runner.Close()
	}
}

func parseRevisionOrZero(revision string) uint64 {
	out, err := strconv.ParseUint(revision, 10, 64)
	if err != nil {
		return 0
	}
	return out
}
