// Tests for the second independent ACP runner audit (of commit 38a6cf2): a
// refused probe prompt is never an authentication or selection success, and
// revoking a generation the runner does not know answers not_found on the
// real wire, which is the contract the gateway relies on to complete
// already-gone pending revocations.
package acprunner

import (
	"context"
	"testing"
	"time"
)

// TestProbeRefusalIsNotAuthenticationSuccess: the probe prompt is a
// verification generation ("Reply with exactly: OK"). An agent that refuses
// proves nothing - a vendor-rejected credential often surfaces exactly that
// way - so refusal must map to a failed probe, not a success.
func TestProbeRefusalIsNotAuthenticationSuccess(t *testing.T) {
	tm := newTestManager(t, newTestProfile(t, "refusal"))
	result, err := tm.manager.Probe(context.Background(), 1, ProbeRequest{
		InstanceID:        testInstanceID,
		ProfileID:         tm.profile.ID,
		CredentialVersion: 1,
		ModelOption:       "recorder/rec-a",
		Prompt:            "Reply with exactly: OK",
	})
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if result.Prompt == nil {
		t.Fatal("probe prompt result is missing")
	}
	if result.Prompt.Outcome == OutcomeSuccess {
		t.Fatalf("refused probe counted as success: %+v", result.Prompt)
	}
	if result.Prompt.Outcome != OutcomeFailure || result.Prompt.Error == nil || result.Prompt.Error.Code != "agent_refused" {
		t.Fatalf("refused probe = %+v, want a typed failure (agent_refused)", result.Prompt)
	}
	if result.Prompt.StopReason != "refusal" {
		t.Fatalf("refused probe stop reason = %q, want the wire value preserved", result.Prompt.StopReason)
	}
}

// TestTurnRefusalRemainsSuccessfulStop keeps the consumer-facing contract:
// a refusal on a real turn is a legitimate terminal outcome, not a failure.
func TestTurnRefusalRemainsSuccessfulStop(t *testing.T) {
	tm := newTestManager(t, newTestProfile(t, "refusal"))
	sink := newRecordSink()
	if _, err := tm.manager.StartTurn(context.Background(), 1, tm.turnRequest(func(r *TurnRequest) {
		r.Prompt = "Do something questionable"
	}), sink); err != nil {
		t.Fatalf("start turn: %v", err)
	}
	result := sink.wait(t, 30*time.Second)
	if result.Outcome != OutcomeSuccess || result.StopReason != "refusal" {
		t.Fatalf("refused turn = outcome %q stop %q, want success/refusal", result.Outcome, result.StopReason)
	}
}

// TestProbeRefusalOverRealRunner exercises the refusal mapping end to end
// through the real runner RPC surface.
func TestProbeRefusalOverRealRunner(t *testing.T) {
	tr := startTestRunner(t, "refusal", nil)
	client := tr.dial(t)
	bindTestCredential(t, client, "inst-refusal")
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	probe, err := client.Probe(ctx, ProbeRequest{
		InstanceID:        "inst-refusal",
		ProfileID:         "helper",
		CredentialVersion: 1,
		ModelOption:       "recorder/rec-a",
		Prompt:            "Reply with exactly: OK",
	})
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if probe.Prompt == nil || probe.Prompt.Outcome == OutcomeSuccess {
		t.Fatalf("refused probe over RPC = %+v, want a failed prompt outcome", probe.Prompt)
	}
	if probe.Prompt.Error == nil || probe.Prompt.Error.Code != "agent_refused" {
		t.Fatalf("refused probe error = %+v, want agent_refused", probe.Prompt.Error)
	}
}

// TestRevokeUnknownGenerationOverRealRunner pins the wire contract the
// gateway's already-gone handling depends on: revoking a generation the
// runner does not know answers the typed not_found code.
func TestRevokeUnknownGenerationOverRealRunner(t *testing.T) {
	tr := startTestRunner(t, "text", nil)
	client := tr.dial(t)
	bindTestCredential(t, client, "inst-revoke")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// An unknown version of a known instance.
	if _, err := client.Revoke(ctx, RevokeRequest{InstanceID: "inst-revoke", Version: 99}); !isRPCError(err, CodeNotFound) {
		t.Fatalf("revoke unknown version error = %v, want not_found", err)
	}
	// A completely unknown instance.
	if _, err := client.Revoke(ctx, RevokeRequest{InstanceID: "inst-never", Version: 1}); !isRPCError(err, CodeNotFound) {
		t.Fatalf("revoke unknown instance error = %v, want not_found", err)
	}
	// The bound generation is untouched and still serves.
	probe, err := client.Probe(ctx, ProbeRequest{InstanceID: "inst-revoke", ProfileID: "helper", CredentialVersion: 1})
	if err != nil {
		t.Fatalf("probe after unknown revokes: %v", err)
	}
	if probe.Prompt != nil {
		t.Fatalf("probe unexpectedly prompted: %+v", probe.Prompt)
	}
}

// TestProbeRefusedStagedCredentialIsRejectedBeforeCommit documents the
// enrollment consequence: a staged credential whose probe is refused never
// reaches a bound state, so the graph must not commit it.
func TestProbeRefusedStagedCredentialIsRejectedBeforeCommit(t *testing.T) {
	tr := startTestRunner(t, "refusal", nil)
	client := tr.dial(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	staged, err := client.Stage(ctx, StageRequest{
		InstanceID:    "inst-staged-refusal",
		ProfileID:     "helper",
		AuthMethod:    "api-key",
		Secret:        "whatever-vendor-key",
		GraphRevision: 9,
	})
	if err != nil {
		t.Fatalf("stage: %v", err)
	}
	probe, err := client.Probe(ctx, ProbeRequest{
		InstanceID:        staged.InstanceID,
		ProfileID:         "helper",
		CredentialVersion: staged.Version,
		StageID:           staged.StageID,
		Prompt:            "Reply with exactly: OK",
	})
	if err != nil {
		t.Fatalf("probe staged: %v", err)
	}
	if probe.Prompt == nil || probe.Prompt.Outcome == OutcomeSuccess {
		t.Fatalf("refused staged-credential probe = %+v, want failure", probe.Prompt)
	}
	if probe.Prompt.Error == nil || probe.Prompt.Error.Code != "agent_refused" {
		t.Fatalf("refused staged probe error = %+v, want agent_refused", probe.Prompt.Error)
	}
	// Nothing was bound.
	status, err := client.Status(ctx, staged.InstanceID)
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if len(status) != 1 || status[0].BoundVersion != 0 {
		t.Fatalf("status after refused probe = %+v, want no bound version", status)
	}
}
