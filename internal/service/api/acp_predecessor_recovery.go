// This file drives the durable predecessor cleanup intent: the drain a
// same-instance rotation owes the version it replaced. The intent is
// recorded by the graph commit hook in the same SQLite transaction as the
// rotation, so a bind the runner never confirms - including a provider
// deletion or a later rotation that follows it - cannot lose the cleanup.
// Recovery partitions every action by the verified credential-store proof:
// only the recorded store identity and TLS trust anchor may execute the
// drain, and a legacy unpinned reference never authorizes (nor silently
// blocks) cleanup at another store.
package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"providerbridge/internal/acprunner"
	"providerbridge/internal/config"
	"providerbridge/internal/service/store"
)

// acpPredecessorKind is the operational_state row kind for one rotation's
// predecessor cleanup: the replaced version must drain (its live leases
// keep serving) instead of being revoked, so it gets its own intent rather
// than a pending revocation.
const acpPredecessorKind = "acp_predecessor"

// acpPredecessorIntent is one durable predecessor cleanup. Transport
// carries the verified store proof of the volume the predecessor lived at,
// including the predecessor's own commit revision; Successor is the version
// that replaced it. Credential material is never stored.
type acpPredecessorIntent struct {
	Transport acpRunnerTransport `json:"transport"`
	Instance  string             `json:"instance"`
	Version   uint64             `json:"version"`
	Successor uint64             `json:"successor"`
}

func encodeACPPredecessorIntent(intent acpPredecessorIntent) string {
	raw, err := json.Marshal(intent)
	if err != nil {
		return ""
	}
	return string(raw)
}

func decodeACPPredecessorIntent(row store.OperationalStateRow) (acpPredecessorIntent, error) {
	var intent acpPredecessorIntent
	if strings.TrimSpace(row.Metadata) == "" {
		return intent, errors.New("no runner transport recorded")
	}
	if err := json.Unmarshal([]byte(row.Metadata), &intent); err != nil {
		return intent, fmt.Errorf("decode predecessor cleanup intent: %w", err)
	}
	target, _, ok := parseACPPredecessorKey(row.ScopeKey)
	if !ok || !intent.Transport.usable() || intent.Transport.RunnerID != target.RunnerID ||
		intent.Instance != target.InstanceID || intent.Version != target.Version || intent.Successor == 0 {
		return intent, errors.New("invalid predecessor cleanup intent")
	}
	return intent, nil
}

// acpPredecessorRow builds the durable drain intent for one rotation. The
// scope key pins runner, instance, predecessor version and the rotation
// commit revision, so a later rotation (or a re-enrollment after a store
// rebuild) can never collide with a lingering older row.
func acpPredecessorRow(transport acpRunnerTransport, instance string, version, successor uint64, revision string) store.OperationalStateRow {
	id := base64.RawURLEncoding.EncodeToString
	return store.OperationalStateRow{
		ScopeKey: fmt.Sprintf("%s:v1:%s:%s:%d:%s", acpPredecessorKind,
			id([]byte(transport.RunnerID)), id([]byte(instance)), version, revision),
		Kind:       acpPredecessorKind,
		Reason:     "a rotation replaced this credential generation before the runner confirmed the bind",
		Generation: revision,
		Metadata:   encodeACPPredecessorIntent(acpPredecessorIntent{Transport: transport, Instance: instance, Version: version, Successor: successor}),
	}
}

func parseACPPredecessorKey(scopeKey string) (target acpPendingRevocationTarget, revision string, ok bool) {
	parts := strings.Split(scopeKey, ":")
	if len(parts) != 6 || parts[0] != acpPredecessorKind || parts[1] != "v1" || parts[5] == "" {
		return acpPendingRevocationTarget{}, "", false
	}
	decode := base64.RawURLEncoding.DecodeString
	runner, runnerErr := decode(parts[2])
	instance, instanceErr := decode(parts[3])
	version, versionErr := strconv.ParseUint(parts[4], 10, 64)
	target = acpPendingRevocationTarget{RunnerID: string(runner), InstanceID: string(instance), Version: version}
	return target, parts[5], runnerErr == nil && instanceErr == nil && versionErr == nil &&
		len(runner) > 0 && len(instance) > 0 && version > 0
}

// acpPredecessorOwnership partitions the current graph by verified store
// proof for one predecessor intent. reowned reports that a reference pinned
// to the intent's exact store identity re-references the predecessor (the
// graph owns its lifecycle again); blocked reports that an unpinned
// reference on the same runner may still own the credential at an unknown
// store - recovery fails closed and the row waits for operator action.
// References pinned to other stores never interfere: a different volume's
// same-named instance and version is a different credential.
func acpPredecessorOwnership(cfg *config.Config, intent acpPredecessorIntent) (blocked, reowned bool) {
	if cfg == nil {
		return false, false
	}
	for _, key := range sortedProviderKeys(cfg.ProviderDefs) {
		def := cfg.ProviderDefs[key]
		if !isACPProviderDef(def) || def.ACP.RunnerID != intent.Transport.RunnerID || def.ACP.CredentialInstance != intent.Instance {
			continue
		}
		if def.ACP.StoreID == "" {
			blocked = true
			continue
		}
		if def.ACP.StoreID != intent.Transport.StoreID || def.ACP.TrustAnchor != intent.Transport.TrustAnchor {
			continue
		}
		if def.ACP.CredentialVersion == intent.Version {
			reowned = true
		}
	}
	return blocked, reowned
}

// acpCleanupView is the operator-facing view of one remaining predecessor
// cleanup row.
func acpCleanupView(row store.OperationalStateRow, target acpPendingRevocationTarget) acpPendingRevocationView {
	intent, err := decodeACPPredecessorIntent(row)
	return acpPendingRevocationView{
		IntentID: row.ScopeKey, Kind: acpPredecessorKind,
		RunnerID: target.RunnerID, InstanceID: target.InstanceID, Version: target.Version,
		GraphRevision: row.Generation, Attempts: row.FailureCount, Reason: row.Reason,
		Exhausted:        row.FailureCount >= acpRevocationAutoAttemptLimit,
		TransportMissing: err != nil || !intent.Transport.usable() || intent.Transport.RunnerID != target.RunnerID,
	}
}

// reconcileACPPredecessor finishes one durable predecessor cleanup: it
// verifies the recorded store proof, checks that the graph has not re-owned
// the predecessor at that store, then drains the version through
// credential/retire at the recorded endpoint (or a configured alias under
// the same trust root and store identity). A drain never cancels live
// turns; only a staged predecessor's probe leases are cancelled. The row is
// cleared on a confirmed drain or an already-gone version; failures charge
// the same durable budget as pending revocations.
func (r *Router) reconcileACPPredecessor(ctx context.Context, cfg *config.Config, row store.OperationalStateRow, target acpPendingRevocationTarget, manual bool, outcome *acpReconcileOutcome) {
	view := acpCleanupView(row, target)
	var err error
	intent, intentErr := decodeACPPredecessorIntent(row)
	switch {
	case intentErr != nil:
		err = intentErr
	case view.Exhausted && !manual:
		err = errors.New("automatic retry budget exhausted")
	case ctx.Err() != nil:
		err = ctx.Err()
	default:
		blocked, reowned := acpPredecessorOwnership(cfg, intent)
		switch {
		case reowned:
			// The verified store's graph re-references the predecessor; its
			// own lifecycle owns it again.
			if derr := r.cancelPendingACPRevocationRow(ctx, row.ScopeKey); derr != nil {
				err = derr
			} else {
				return
			}
		case blocked:
			// An unpinned reference may still own the credential at an
			// unknown store: never authorize cleanup at another store.
			err = errors.New("an unpinned credential reference prevents safe predecessor cleanup")
		default:
			_, err = r.attemptACPPredecessorRetire(ctx, cfg, intent.Transport, target, &row)
			if err == nil {
				return
			}
		}
		view = acpCleanupView(row, target)
	}
	outcome.PredecessorCleanups = append(outcome.PredecessorCleanups, view)
	outcome.PredecessorErrs = append(outcome.PredecessorErrs, fmt.Sprintf("retire %s version %d: %v", target.InstanceID, target.Version, err))
}

// attemptACPPredecessorRetire charges the durable budget before dialing, so
// outages and interrupted calls count. The intent is cleared only on a
// confirmed drain or a not-found from a verified credential store.
func (r *Router) attemptACPPredecessorRetire(ctx context.Context, cfg *config.Config, transport acpRunnerTransport, target acpPendingRevocationTarget, row *store.OperationalStateRow) (acprunner.RetireResponse, error) {
	var result acprunner.RetireResponse
	if !transport.usable() {
		return result, errors.New("original credential store identity, TLS trust anchor or transport is unavailable")
	}
	ops := r.acpOperationalStore()
	if row != nil && ops != nil {
		row.FailureCount++
		if err := ops.UpsertOperationalState(ctx, *row); err != nil {
			return result, err
		}
	}

	req := acprunner.RetireRequest{
		InstanceID: target.InstanceID, Version: target.Version,
		GraphRevision: transport.CredentialRevision, MatchGraphRevision: true,
	}
	var err error
	for _, candidate := range acpRevocationTransports(cfg, transport) {
		callCtx, cancel := context.WithTimeout(ctx, acpRecoveryTimeout)
		runner, callErr := r.acpRunner(callCtx, candidate.config())
		if callErr == nil {
			result, callErr = runner.Retire(callCtx, req)
			runner.Close()
		}
		cancel()
		if runner != nil && (callErr == nil || acpRevocationAlreadyGone(callErr)) {
			err = nil
			break
		}
		err = errors.Join(err, callErr)
		var rpcErr *acprunner.Error
		if ctx.Err() != nil || (runner != nil && errors.As(callErr, &rpcErr) && rpcErr.Code != acprunner.CodeUnavailable) {
			break
		}
	}
	if row == nil || ops == nil {
		return result, err
	}
	writeCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), acpRecoveryTimeout)
	defer stop()
	if err == nil {
		return result, r.cancelPendingACPRevocationRow(writeCtx, row.ScopeKey)
	}
	row.Reason = err.Error()
	return result, errors.Join(err, ops.UpsertOperationalState(writeCtx, *row))
}

// finishACPPredecessorIntents runs the durable predecessor cleanups of one
// runner inline after a lifecycle step (a confirmed or attempted bind),
// under the ACP lifecycle lock. Failures stay durable for reconcile.
func (r *Router) finishACPPredecessorIntents(ctx context.Context, runnerID string) {
	ops := r.acpOperationalStore()
	if ops == nil {
		return
	}
	rows, err := r.listACPOperationalStates(ctx, acpPredecessorKind)
	if err != nil || len(rows) == 0 {
		if err != nil {
			slog.Warn("acp predecessor cleanup could not list intents", "runner", runnerID, "error", err)
		}
		return
	}
	cfg, err := r.store.LoadAll()
	if err != nil {
		slog.Warn("acp predecessor cleanup skipped: config unavailable", "runner", runnerID, "error", err)
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
	defer cancel()
	for _, row := range rows {
		target, _, ok := parseACPPredecessorKey(row.ScopeKey)
		if !ok || target.RunnerID != runnerID {
			continue
		}
		outcome := &acpReconcileOutcome{}
		r.reconcileACPPredecessor(ctx, cfg, row, target, false, outcome)
		for _, warning := range outcome.PredecessorErrs {
			slog.Warn("acp predecessor cleanup pending", "runner", runnerID, "warning", warning)
		}
	}
}
