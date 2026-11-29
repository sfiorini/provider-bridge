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
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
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
	RunnerID   string `json:"runner_id,omitempty"`
	Address    string `json:"address,omitempty"`
	ServerName string `json:"server_name,omitempty"`
	CAFile     string `json:"ca_file,omitempty"`
	CertFile   string `json:"cert_file,omitempty"`
	KeyFile    string `json:"key_file,omitempty"`
	BridgeID   string `json:"bridge_id,omitempty"`
	ProfileID  string `json:"profile_id,omitempty"`
}

func acpTransportOf(acp config.ACPProviderConfig) acpRunnerTransport {
	return acpRunnerTransport{
		RunnerID:   acp.RunnerID,
		Address:    acp.Address,
		ServerName: acp.ServerName,
		CAFile:     acp.CAFile,
		CertFile:   acp.CertFile,
		KeyFile:    acp.KeyFile,
		BridgeID:   acp.BridgeID,
		ProfileID:  acp.ProfileID,
	}
}

func (t acpRunnerTransport) config() config.ACPProviderConfig {
	return config.ACPProviderConfig{
		RunnerID:   t.RunnerID,
		Address:    t.Address,
		ServerName: t.ServerName,
		CAFile:     t.CAFile,
		CertFile:   t.CertFile,
		KeyFile:    t.KeyFile,
		BridgeID:   t.BridgeID,
		ProfileID:  t.ProfileID,
	}
}

func (t acpRunnerTransport) usable() bool {
	return t.Address != ""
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

// acpFileRef is one runner-scoped credential reference in file-config shape.
type acpFileRef struct {
	RunnerID   string
	InstanceID string
	Version    uint64
	Transport  acpRunnerTransport
}

func acpFileConfigRefs(fc config.FileConfig) []acpFileRef {
	refs := make([]acpFileRef, 0)
	for _, def := range fc.Providers {
		if def.Protocol != config.ProtocolACP || def.ACP == nil {
			continue
		}
		if def.ACP.CredentialInstance == "" || def.ACP.CredentialVersion == 0 {
			continue
		}
		refs = append(refs, acpFileRef{
			RunnerID:   def.ACP.RunnerID,
			InstanceID: def.ACP.CredentialInstance,
			Version:    def.ACP.CredentialVersion,
			Transport: acpTransportOf(config.ACPProviderConfig{
				RunnerID:   def.ACP.RunnerID,
				Address:    def.ACP.Address,
				ServerName: def.ACP.ServerName,
				CAFile:     def.ACP.CAFile,
				CertFile:   def.ACP.CertFile,
				KeyFile:    def.ACP.KeyFile,
				BridgeID:   def.ACP.BridgeID,
				ProfileID:  def.ACP.ProfileID,
			}),
		})
	}
	return refs
}

// acpGraphCommitHook implements store.GraphCommitHook. It runs inside every
// graph-write transaction (patch, resource create/delete, ACP lifecycle
// commits and the staged-changes apply), so no ACP-changing path can remove
// a credential reference without the revocation intent and the recoverable
// runner transport being durably recorded in the same commit - even when the
// process crashes immediately after the transaction.
type acpGraphCommitHook struct{}

// GraphCommitRows returns one durable pending-revocation row for every
// credential reference the write removes, unless the same runner instance is
// still referenced at another version (a rotation: the runner keeps the
// retired version serving live leases and its own reconcile garbage-collects
// it once unreferenced, so an eager revoke would cancel in-flight turns).
func (acpGraphCommitHook) GraphCommitRows(old, new config.FileConfig, revision string) ([]store.OperationalStateRow, error) {
	oldRefs := acpFileConfigRefs(old)
	if len(oldRefs) == 0 {
		return nil, nil
	}
	newVersionRefs := make(map[acpFileRef]bool)
	newInstanceRefs := make(map[string]bool)
	for _, ref := range acpFileConfigRefs(new) {
		newVersionRefs[ref] = true
		newInstanceRefs[ref.RunnerID+"\x00"+ref.InstanceID] = true
	}
	rows := make([]store.OperationalStateRow, 0)
	for _, ref := range oldRefs {
		if newVersionRefs[ref] {
			continue
		}
		if newInstanceRefs[ref.RunnerID+"\x00"+ref.InstanceID] {
			continue
		}
		rows = append(rows, store.OperationalStateRow{
			ScopeKey:   acpRevocationKey(ref.RunnerID, ref.InstanceID, ref.Version),
			Kind:       acpPendingRevocationKind,
			Reason:     acpPendingRevocationReason,
			Generation: revision,
			Metadata:   encodeACPTransport(ref.Transport),
		})
	}
	return rows, nil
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
	idx := strings.LastIndex(target, "/")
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

// stagedChangeTouchesACP reports whether one staged change row can change an
// ACP provider: provider rows by target definition or after payload, offer
// rows by their target provider.
func stagedChangeTouchesACP(cfg *config.Config, ch store.ChangeRow) bool {
	switch ch.Resource {
	case "provider":
		if def, ok := cfg.ProviderDefs[ch.TargetKey]; ok && isACPProviderDef(def) {
			return true
		}
		if ch.After == "" {
			return ch.Before != ""
		}
		var after map[string]any
		if err := json.Unmarshal([]byte(ch.After), &after); err != nil {
			// The apply path will surface the malformed row; treat it as
			// touching ACP so it commits under the lifecycle boundary.
			return true
		}
		if protocol, _ := after["protocol"].(string); protocol == config.ProtocolACP {
			return true
		}
		if acpValue, ok := after["acp"]; ok && acpValue != nil {
			return true
		}
		return false
	case "offer":
		providerKey, ok := offerTargetProvider(ch.TargetKey)
		if !ok {
			return true
		}
		if def, exists := cfg.ProviderDefs[providerKey]; exists && isACPProviderDef(def) {
			return true
		}
		if ch.After == "" {
			return false
		}
		var after map[string]any
		if err := json.Unmarshal([]byte(ch.After), &after); err != nil {
			return true
		}
		if providerValue, _ := after["provider_key"].(string); providerValue != "" {
			if def, exists := cfg.ProviderDefs[providerValue]; exists && isACPProviderDef(def) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

// pendingChangesTouchACP reports whether staged (pending) changes can change
// an ACP provider or its offers. Both the target's current definition and the
// staged After payload are considered, so converting a provider to ACP,
// editing an existing ACP provider, deleting one and mutating its offers are
// all covered.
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
		if stagedChangeTouchesACP(cfg, ch) {
			return true, nil
		}
	}
	return false, nil
}

// retryPendingACPRevocationsNow retries every durable pending revocation that
// a graph write just recorded (or an earlier write left behind), dialing each
// runner with the fresh graph transport when a provider still names it and
// otherwise with the transport recorded in the row itself - which is the
// only recoverable transport after the last provider of a runner was
// deleted. The caller must hold the ACP lifecycle lock: the graph reload,
// the obsolete-reference check and the runner revokes are serialized against
// enrollment, rotation and reconcile, so a credential that was re-referenced
// concurrently can never be revoked here.
func (r *Router) retryPendingACPRevocationsNow(ctx context.Context) {
	rows, err := r.listPendingACPRevocations(ctx)
	if err != nil {
		slog.Warn("acp graph edit follow-up could not list pending revocations", "error", err)
		return
	}
	if len(rows) == 0 {
		return
	}
	cfg, err := r.store.LoadAll()
	if err != nil {
		slog.Warn("acp graph edit follow-up skipped: config unavailable", "error", err)
		return
	}
	byRunner := make(map[string][]store.OperationalStateRow)
	for _, row := range rows {
		target, ok := parseACPRevocationKey(row.ScopeKey)
		if !ok {
			continue
		}
		byRunner[target.RunnerID] = append(byRunner[target.RunnerID], row)
	}
	runnerIDs := make([]string, 0, len(byRunner))
	for id := range byRunner {
		runnerIDs = append(runnerIDs, id)
	}
	sort.Strings(runnerIDs)

	retryCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	for _, runnerID := range runnerIDs {
		outcome := &acpReconcileOutcome{}
		acp, ok := acpConfigForRunner(cfg, runnerID)
		if !ok {
			transport, transportErr := acpPendingRowTransport(byRunner[runnerID])
			if transportErr != nil {
				slog.Warn("acp graph edit removed the last provider of a runner and its pending revocations carry no usable transport; they stay durable for reconcile",
					"runner", runnerID, "error", transportErr)
				continue
			}
			acp = transport.config()
		}
		runner, err := r.acpRunner(retryCtx, acp)
		if err != nil {
			slog.Warn("acp graph edit follow-up could not dial the runner; pending revocations remain durable",
				"runner", runnerID, "error", err)
			continue
		}
		r.reconcilePendingRevocations(retryCtx, cfg, runnerID, runner, outcome)
		runner.Close()
		for _, warn := range outcome.RevocationErrs {
			slog.Warn("acp graph edit follow-up revocation pending", "runner", runnerID, "reason", warn)
		}
	}
}

// acpPendingRowTransport recovers one dialable transport from the metadata
// of a runner's pending-revocation rows.
func acpPendingRowTransport(rows []store.OperationalStateRow) (acpRunnerTransport, error) {
	for _, row := range rows {
		transport, err := decodeACPTransport(row.Metadata)
		if err != nil {
			continue
		}
		if transport.usable() {
			return transport, nil
		}
	}
	return acpRunnerTransport{}, errors.New("no pending revocation row carries a usable runner transport")
}

// acpPendingRevocationRunners lists every runner that has durable pending
// revocations, including runners whose providers were all deleted.
func (r *Router) acpPendingRevocationRunners(ctx context.Context) ([]string, error) {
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
	sort.Strings(out)
	return out, nil
}

// acpRevocationAlreadyGone reports whether a runner revoke failed because
// the generation is already gone at the runner (revoked earlier, dropped by
// a reconcile or never known to a rebuilt runner). Such a target is
// completed, not pending: the row is cleared instead of retried forever.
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

func parseRevisionOrZero(revision string) uint64 {
	out, err := strconv.ParseUint(revision, 10, 64)
	if err != nil {
		return 0
	}
	return out
}
