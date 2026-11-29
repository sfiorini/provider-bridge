// This file journals staged credential writes across bridge restarts.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"

	"providerbridge/internal/acprunner"
	"providerbridge/internal/config"
	"providerbridge/internal/service/store"
)

const acpStageIntentKind = "acp_stage_intent"

type acpStageIntent struct {
	Transport acpRunnerTransport `json:"transport"`
	Instance  string             `json:"instance"`
	Version   uint64             `json:"version,omitempty"`
	StageID   string             `json:"stage_id,omitempty"`
}

func (r *Router) saveACPStageIntent(ctx context.Context, intent acpStageIntent) (store.OperationalStateRow, error) {
	ops := r.acpOperationalStore()
	if ops == nil {
		return store.OperationalStateRow{}, errors.New("credential staging requires durable operational state")
	}
	data, err := json.Marshal(intent)
	if err != nil {
		return store.OperationalStateRow{}, err
	}
	revision := strconv.FormatUint(intent.Transport.CredentialRevision, 10)
	row := store.OperationalStateRow{
		ScopeKey: acpStageIntentKind + ":" + intent.StageID,
		Kind:     acpStageIntentKind, Generation: revision, Metadata: string(data),
	}
	return row, ops.UpsertOperationalState(ctx, row)
}

func (r *Router) finishACPStageIntent(ctx context.Context, row store.OperationalStateRow) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), acpRecoveryTimeout)
	defer cancel()
	if err := r.acpOperationalStore().DeleteOperationalState(ctx, row.ScopeKey); err != nil {
		slog.Warn("ACP stage intent remains pending", "revision", row.Generation, "error", err)
	}
}

func decodeACPStageIntent(row store.OperationalStateRow) (acpStageIntent, error) {
	var intent acpStageIntent
	if err := json.Unmarshal([]byte(row.Metadata), &intent); err != nil {
		return intent, err
	}
	if !intent.Transport.usable() || intent.Transport.RunnerID == "" || intent.Transport.CredentialRevision == 0 || intent.Instance == "" ||
		intent.StageID == "" {
		return intent, errors.New("invalid ACP stage intent")
	}
	return intent, nil
}

func (r *Router) reconcileACPStageIntent(ctx context.Context, cfg *config.Config, row store.OperationalStateRow, intent acpStageIntent) error {
	ops := r.acpOperationalStore()
	for _, def := range cfg.ProviderDefs {
		if !isACPProviderDef(def) || def.ACP.CredentialInstance != intent.Instance ||
			(intent.Version != 0 && def.ACP.CredentialVersion != intent.Version) {
			continue
		}
		if def.ACP.StoreID == intent.Transport.StoreID && def.ACP.CredentialRevision == intent.Transport.CredentialRevision {
			// The committed reference now owns recovery of this stage.
			return ops.DeleteOperationalState(ctx, row.ScopeKey)
		}
		if def.ACP.StoreID == "" && def.ACP.RunnerID == intent.Transport.RunnerID {
			return errors.New("an unpinned credential reference prevents safe stage cleanup")
		}
	}
	req := acprunner.RevokeRequest{
		InstanceID: intent.Instance, Version: intent.Version, StageID: intent.StageID,
		GraphRevision: intent.Transport.CredentialRevision, MatchGraphRevision: true,
	}
	_, err := r.revokeACPAtVerifiedStore(ctx, cfg, intent.Transport, req)
	if err != nil {
		return fmt.Errorf("clean staged credential %s version %d: %w", intent.Instance, intent.Version, err)
	}
	return ops.DeleteOperationalState(ctx, row.ScopeKey)
}
