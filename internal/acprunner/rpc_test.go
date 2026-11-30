package acprunner

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// ----------------------------------------------------------------------------
// Runner fixtures
// ----------------------------------------------------------------------------

type testRunner struct {
	server  *Server
	addr    string
	ca      *testCA
	profile Profile
	cancel  context.CancelFunc
}

func startTestRunner(t *testing.T, scenario string, mutate func(*ServerConfig)) *testRunner {
	t.Helper()
	profile := newTestProfile(t, scenario)
	ca := newTestCA(t)
	cfg := ServerConfig{
		Identity:       Identity{RunnerID: "runner-1", Generation: 77},
		BridgeIdentity: "bridge",
		SelfHealth:     true,
		Profiles:       []Profile{profile},
		Limits: Limits{
			StartupTimeout:    30 * time.Second,
			TurnTimeout:       30 * time.Second,
			CancelGrace:       2 * time.Second,
			KillTimeout:       2 * time.Second,
			PermissionTimeout: time.Second,
			MaxFrameBytes:     256 << 10,
		},
		CredentialDir: t.TempDir(),
		WorkspaceDir:  t.TempDir(),
		TLS:           ca.serverTLS(t, "runner-1"),
	}
	if mutate != nil {
		mutate(&cfg)
	}
	server, err := NewServer(cfg)
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	raw, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	ln := tls.NewListener(raw, cfg.TLS)
	serveErr := make(chan error, 1)
	go func() { serveErr <- server.Serve(ctx, ln) }()
	t.Cleanup(func() {
		cancel()
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer shutdownCancel()
		_ = server.Shutdown(shutdownCtx)
		_ = raw.Close()
		select {
		case <-serveErr:
		case <-time.After(5 * time.Second):
		}
	})
	return &testRunner{server: server, addr: raw.Addr().String(), ca: ca, profile: profile, cancel: cancel}
}

func (tr *testRunner) dial(t *testing.T, opts ...func(*DialConfig)) *Client {
	t.Helper()
	cfg := DialConfig{
		Address:  tr.addr,
		TLS:      tr.ca.clientTLS(t, "bridge", "runner-1"),
		BridgeID: "bridge",
		RunnerID: "runner-1",
	}
	for _, opt := range opts {
		opt(&cfg)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	client, err := Dial(ctx, cfg)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func bindTestCredential(t *testing.T, client *Client, instanceID string) CredentialInfo {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	staged, err := client.Stage(ctx, StageRequest{
		InstanceID:    instanceID,
		ProfileID:     "helper",
		AuthMethod:    "api-key",
		Secret:        testSecret,
		GraphRevision: testRevision,
	})
	if err != nil {
		t.Fatalf("stage: %v", err)
	}
	bound, err := client.Bind(ctx, BindRequest{InstanceID: instanceID, Version: staged.Version, StageID: staged.StageID, GraphRevision: testRevision})
	if err != nil {
		t.Fatalf("bind: %v", err)
	}
	return bound
}

func rpcTurnRequest(instanceID string) TurnRequest {
	return TurnRequest{
		TurnID:            "turn-" + instanceID + "-" + time.Now().Format("150405.000000"),
		InstanceID:        instanceID,
		CredentialVersion: 1,
		ProfileID:         "helper",
		ModelOption:       "recorder/rec-a",
		Prompt:            "Reply OK",
		PermissionMode:    PermissionDeny,
	}
}

func waitActiveTurns(t *testing.T, server *Server, want int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if server.Manager().ActiveTurns() == want {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("active turns = %d, want %d", server.Manager().ActiveTurns(), want)
}

// ----------------------------------------------------------------------------
// Raw frames
// ----------------------------------------------------------------------------

type rawConn struct {
	t    *testing.T
	conn *tls.Conn
	r    *bufio.Reader
}

func (tr *testRunner) dialRaw(t *testing.T, cn string) *rawConn {
	t.Helper()
	tlsCfg := tr.ca.clientTLS(t, cn, "runner-1")
	dialer := &tls.Dialer{Config: tlsCfg}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	raw, err := dialer.DialContext(ctx, "tcp", tr.addr)
	if err != nil {
		t.Fatalf("raw dial: %v", err)
	}
	conn := raw.(*tls.Conn)
	t.Cleanup(func() { _ = conn.Close() })
	return &rawConn{t: t, conn: conn, r: bufio.NewReader(conn)}
}

func (r *rawConn) send(f frame) {
	r.t.Helper()
	if err := writeFrame(r.conn, 256<<10, f); err != nil {
		r.t.Fatalf("write frame: %v", err)
	}
}

func (r *rawConn) sendRaw(payload []byte) {
	r.t.Helper()
	var header [4]byte
	header[0] = byte(len(payload) >> 24)
	header[1] = byte(len(payload) >> 16)
	header[2] = byte(len(payload) >> 8)
	header[3] = byte(len(payload))
	if _, err := r.conn.Write(header[:]); err != nil {
		r.t.Fatalf("write header: %v", err)
	}
	if _, err := r.conn.Write(payload); err != nil {
		r.t.Fatalf("write payload: %v", err)
	}
}

func (r *rawConn) sendLength(n uint32) {
	r.t.Helper()
	var header [4]byte
	header[0] = byte(n >> 24)
	header[1] = byte(n >> 16)
	header[2] = byte(n >> 8)
	header[3] = byte(n)
	if _, err := r.conn.Write(header[:]); err != nil {
		r.t.Fatalf("write header: %v", err)
	}
}

func (r *rawConn) read() (frame, error) {
	return readFrame(r.r, 256<<10)
}

func (r *rawConn) request(id uint64, method string, params any) (frame, error) {
	r.t.Helper()
	raw, err := json.Marshal(params)
	if err != nil {
		r.t.Fatalf("marshal params: %v", err)
	}
	r.send(frame{Kind: frameKindRequest, ID: id, Method: method, Params: raw})
	return r.read()
}

func (r *rawConn) initialize() {
	r.t.Helper()
	resp, err := r.request(1, MethodInitialize, InitializeRequest{ProtocolVersion: ProtocolVersion, BridgeID: "bridge"})
	if err != nil || resp.Kind != frameKindResponse {
		r.t.Fatalf("initialize: %+v, %v", resp, err)
	}
}

// ----------------------------------------------------------------------------
// Handshake, identity and authorization
// ----------------------------------------------------------------------------

func TestHandshakeHealthAndIdentity(t *testing.T) {
	tr := startTestRunner(t, "text", nil)
	client := tr.dial(t)
	hand := client.Handshake()
	if hand.ProtocolVersion != ProtocolVersion {
		t.Fatalf("protocol = %d", hand.ProtocolVersion)
	}
	if hand.Runner.RunnerID != "runner-1" || hand.Runner.Generation != 77 {
		t.Fatalf("runner identity = %+v", hand.Runner)
	}
	if hand.Limits.StartupTimeout != tr.server.limits.StartupTimeout || hand.Limits.CancelGrace != tr.server.limits.CancelGrace || hand.Limits.KillTimeout != tr.server.limits.KillTimeout {
		t.Fatalf("handshake limits = %+v, want runner limits %+v", hand.Limits, tr.server.limits)
	}
	if len(hand.Profiles) != 1 || hand.Profiles[0].ID != "helper" {
		t.Fatalf("profiles = %+v", hand.Profiles)
	}
	if !hand.CredentialDirOK || !hand.ScopedRevocation || hand.CredentialStoreID != tr.server.Credentials().ID() {
		t.Fatalf("credential store capability missing: %+v", hand)
	}
	if block, _ := pem.Decode([]byte(client.TrustAnchorPEM())); block == nil || !bytes.Equal(block.Bytes, tr.ca.cert.Raw) {
		t.Fatal("client did not capture the root from the authenticated TLS chain")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	health, err := client.Health(ctx)
	if err != nil {
		t.Fatalf("health: %v", err)
	}
	if !health.OK || health.RunnerID != "runner-1" || health.Generation != 77 || health.Profiles != 1 {
		t.Fatalf("health = %+v", health)
	}

	t.Run("self identity is health only", func(t *testing.T) {
		self := tr.dial(t, func(cfg *DialConfig) {
			cfg.TLS = tr.ca.clientTLS(t, "runner-1", "runner-1")
		})
		if len(self.Handshake().Profiles) != 0 {
			t.Fatal("self handshake leaked inventory")
		}
		if h, err := self.Health(ctx); err != nil || h.Profiles != 0 || h.ActiveTurns != 0 {
			t.Fatalf("self health: %v", err)
		}
		if _, err := self.Profiles(ctx); !isRPCError(err, CodeUnauthorized) {
			t.Fatalf("self profile inventory error = %v, want unauthorized", err)
		}
	})

	t.Run("untrusted identity is rejected at handshake", func(t *testing.T) {
		_, err := Dial(ctx, DialConfig{
			Address:  tr.addr,
			TLS:      tr.ca.clientTLS(t, "intruder", "runner-1"),
			BridgeID: "bridge",
			RunnerID: "runner-1",
		})
		if err == nil {
			t.Fatalf("intruder identity was accepted")
		}
	})

	t.Run("wrong runner identity is rejected", func(t *testing.T) {
		_, err := Dial(ctx, DialConfig{
			Address:  tr.addr,
			TLS:      tr.ca.clientTLS(t, "bridge", "runner-2"),
			BridgeID: "bridge",
			RunnerID: "runner-2",
		})
		if err == nil {
			t.Fatalf("wrong runner identity was accepted")
		}
	})

	t.Run("bridge identity must match the configured peer", func(t *testing.T) {
		_, err := Dial(ctx, DialConfig{
			Address:  tr.addr,
			TLS:      tr.ca.clientTLS(t, "bridge", "runner-1"),
			BridgeID: "another-bridge",
			RunnerID: "runner-1",
		})
		if !isRPCError(err, CodeUnauthorized) {
			t.Fatalf("error = %v, want unauthorized", err)
		}
	})
}

func isRPCError(err error, code string) bool {
	var rpcErr *Error
	if errors.As(err, &rpcErr) {
		return rpcErr.Code == code
	}
	return false
}

func TestUnauthorizedAndUnknownRPC(t *testing.T) {
	tr := startTestRunner(t, "text", nil)

	t.Run("methods require initialize", func(t *testing.T) {
		conn := tr.dialRaw(t, "bridge")
		resp, err := conn.request(1, MethodProfiles, struct{}{})
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if resp.Error == nil || resp.Error.Code != CodeUnauthorized {
			t.Fatalf("response = %+v, want unauthorized", resp)
		}
	})

	t.Run("unknown method", func(t *testing.T) {
		conn := tr.dialRaw(t, "bridge")
		conn.initialize()
		resp, err := conn.request(2, "runner/does-not-exist", struct{}{})
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if resp.Error == nil || resp.Error.Code != CodeUnknownMethod {
			t.Fatalf("response = %+v, want unknown_method", resp)
		}
	})

	t.Run("bridge may not send notifications", func(t *testing.T) {
		conn := tr.dialRaw(t, "bridge")
		conn.initialize()
		conn.send(frame{Kind: frameKindNotification, Method: NotifyTurnUpdate, Params: json.RawMessage(`{}`)})
		resp, err := conn.read()
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if resp.Error == nil || resp.Error.Code != CodeUnauthorized {
			t.Fatalf("response = %+v, want unauthorized", resp)
		}
		if _, err := conn.read(); err == nil {
			t.Fatalf("connection stayed open after an unauthorized frame")
		}
	})

	t.Run("duplicate in-flight request id", func(t *testing.T) {
		conn := tr.dialRaw(t, "bridge")
		conn.initialize()
		// A probe spawns a real agent, so the first request stays in flight
		// long enough for the second one to collide deterministically.
		conn.send(frame{Kind: frameKindRequest, ID: 9, Method: MethodProbe, Params: json.RawMessage(`{"profileId":"helper"}`)})
		resp, err := conn.request(9, MethodHealth, struct{}{})
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if resp.Error == nil || resp.Error.Code != CodeConflict {
			t.Fatalf("response = %+v, want conflict", resp)
		}
	})
}

func TestNegotiationRejectsUnsupportedProtocol(t *testing.T) {
	tr := startTestRunner(t, "text", nil)
	conn := tr.dialRaw(t, "bridge")
	resp, err := conn.request(1, MethodInitialize, InitializeRequest{ProtocolVersion: 2, BridgeID: "bridge"})
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if resp.Error == nil || resp.Error.Code != CodeUnsupportedProtocolVersion {
		t.Fatalf("response = %+v, want unsupported_protocol_version", resp)
	}
}

func TestMalformedFramesCloseTheConnection(t *testing.T) {
	tr := startTestRunner(t, "text", func(cfg *ServerConfig) { cfg.Limits.MaxFrameBytes = 4096 })
	cases := []struct {
		name string
		send func(*rawConn)
	}{
		{"zero length", func(c *rawConn) { c.sendLength(0) }},
		{"oversized length", func(c *rawConn) { c.sendLength(1 << 20) }},
		{"truncated body", func(c *rawConn) {
			c.sendLength(64)
			_, _ = c.conn.Write([]byte(`{"v":1`))
			_ = c.conn.CloseWrite()
		}},
		{"invalid json", func(c *rawConn) { c.sendRaw([]byte(`not-json`)) }},
		{"unsupported envelope", func(c *rawConn) { c.sendRaw([]byte(`{"v":2,"kind":"req","id":1,"method":"runner/health"}`)) }},
		{"unknown kind", func(c *rawConn) { c.sendRaw([]byte(`{"v":1,"kind":"bogus","id":1}`)) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			conn := tr.dialRaw(t, "bridge")
			tc.send(conn)
			// The server reports the framing error once, then closes.
			resp, err := conn.read()
			if err == nil {
				if resp.Kind != frameKindError || resp.Error == nil || resp.Error.Code != CodeMalformed {
					t.Fatalf("response = %+v, want a malformed error frame", resp)
				}
			}
			_ = conn.conn.SetReadDeadline(time.Now().Add(2 * time.Second))
			if _, err := conn.read(); err == nil {
				t.Fatalf("connection stayed open after a framing error")
			}
		})
	}

	// The server survives every malformed peer.
	client := tr.dial(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := client.Health(ctx); err != nil {
		t.Fatalf("server unhealthy after malformed frames: %v", err)
	}
}

// ----------------------------------------------------------------------------
// Credential RPC lifecycle
// ----------------------------------------------------------------------------

func TestCredentialLifecycleOverRPC(t *testing.T) {
	tr := startTestRunner(t, "text", nil)
	client := tr.dial(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	staged, err := client.Stage(ctx, StageRequest{
		InstanceID:    "inst-rpc",
		ProfileID:     "helper",
		AuthMethod:    "api-key",
		Secret:        testSecret,
		GraphRevision: 4,
	})
	if err != nil {
		t.Fatalf("stage: %v", err)
	}
	if staged.State != credentialStaged {
		t.Fatalf("staged state = %q", staged.State)
	}
	if _, err := client.Bind(ctx, BindRequest{InstanceID: "inst-rpc", Version: staged.Version, StageID: staged.StageID, GraphRevision: 5}); !isRPCError(err, CodeConflict) {
		t.Fatalf("bind with wrong revision = %v, want conflict", err)
	}
	bound, err := client.Bind(ctx, BindRequest{InstanceID: "inst-rpc", Version: staged.Version, StageID: staged.StageID, GraphRevision: 4})
	if err != nil {
		t.Fatalf("bind: %v", err)
	}
	if bound.State != credentialBound {
		t.Fatalf("bound state = %q", bound.State)
	}

	status, err := client.Status(ctx, "inst-rpc")
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if len(status) != 1 || status[0].BoundVersion != staged.Version {
		t.Fatalf("status = %+v", status)
	}

	if _, err := client.Stage(ctx, StageRequest{
		InstanceID: "inst-rpc-2", ProfileID: "helper", AuthMethod: "browser-login", Secret: testSecret,
	}); !isRPCError(err, CodeInvalidParams) {
		t.Fatalf("unsupported auth method error = %v, want invalid_params", err)
	}
	if _, err := client.Stage(ctx, StageRequest{
		InstanceID: "inst-rpc-2", ProfileID: "unknown", Secret: testSecret,
	}); !isRPCError(err, CodeNotFound) {
		t.Fatalf("unknown profile error = %v, want not_found", err)
	}

	revoked, err := client.Revoke(ctx, RevokeRequest{InstanceID: "inst-rpc", Version: staged.Version})
	if err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if len(revoked.Info) != 1 || revoked.Info[0].State != credentialRevoked {
		t.Fatalf("revoke info = %+v", revoked.Info)
	}
	req := rpcTurnRequest("inst-rpc")
	if _, err := client.StartTurn(ctx, req); !isRPCError(err, CodeRevoked) {
		t.Fatalf("turn on revoked credential error = %v, want revoked", err)
	}
}

func TestReconcileOverRPCReclaimsAbandonedStage(t *testing.T) {
	clock := newFakeClock()
	tr := startTestRunner(t, "text", func(cfg *ServerConfig) { cfg.Now = clock.Now })
	client := tr.dial(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := client.Stage(ctx, StageRequest{
		InstanceID: "inst-abandoned", ProfileID: "helper", AuthMethod: "api-key", Secret: testSecret, GraphRevision: 1,
	}); err != nil {
		t.Fatalf("stage: %v", err)
	}
	res, err := client.Reconcile(ctx, ReconcileRequest{})
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if len(res.Removed) != 0 {
		t.Fatalf("a fresh stage was reclaimed before its TTL: %+v", res.Removed)
	}
	clock.Advance(DefaultStageTimeout + time.Minute)
	res, err = client.Reconcile(ctx, ReconcileRequest{})
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if len(res.Removed) != 1 || res.Removed[0].InstanceID != "inst-abandoned" {
		t.Fatalf("reconcile removed = %+v", res.Removed)
	}
	status, err := client.Status(ctx, "inst-abandoned")
	if err != nil {
		t.Fatalf("abandoned instance status: %v", err)
	}
	if len(status) != 1 || len(status[0].Versions) != 0 || status[0].BoundVersion != 0 {
		t.Fatalf("abandoned stage still visible: %+v", status)
	}
}

// ----------------------------------------------------------------------------
// Turns
// ----------------------------------------------------------------------------

func TestTurnStreamIsOrderedOverRPC(t *testing.T) {
	tr := startTestRunner(t, "many", nil)
	client := tr.dial(t)
	bindTestCredential(t, client, "inst-turn")
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	stream, err := client.StartTurn(ctx, rpcTurnRequest("inst-turn"))
	if err != nil {
		t.Fatalf("start turn: %v", err)
	}
	if stream.Start().AppliedModelOption != "recorder/rec-a" {
		t.Fatalf("start = %+v", stream.Start())
	}
	var (
		lastSeq  uint64
		updates  int
		terminal *TurnResult
	)
	deadline := time.After(60 * time.Second)
	for terminal == nil {
		select {
		case event, ok := <-stream.Events():
			if !ok {
				t.Fatalf("event stream closed without a terminal")
			}
			if event.Terminal != nil {
				terminal = event.Terminal
				break
			}
			if event.Update == nil {
				t.Fatalf("empty event")
			}
			if event.Update.Seq != lastSeq+1 {
				t.Fatalf("seq gap: got %d after %d", event.Update.Seq, lastSeq)
			}
			lastSeq = event.Update.Seq
			updates++
		case <-deadline:
			t.Fatalf("timed out waiting for the turn")
		}
	}
	if updates != 200 {
		t.Fatalf("updates = %d, want 200", updates)
	}
	if terminal.Seq != lastSeq+1 {
		t.Fatalf("terminal seq = %d, want %d", terminal.Seq, lastSeq+1)
	}
	if terminal.Outcome != OutcomeSuccess {
		t.Fatalf("terminal = %+v", terminal)
	}
	waitActiveTurns(t, tr.server, 0, 10*time.Second)
	if leases := tr.server.Credentials().StatusAll()[0].Versions[0].Leases; leases != 0 {
		t.Fatalf("lease leaked: %d", leases)
	}
}

func TestCancelTurnOverRPC(t *testing.T) {
	tr := startTestRunner(t, "stall", nil)
	client := tr.dial(t)
	bindTestCredential(t, client, "inst-cancel")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	stream, err := client.StartTurn(ctx, rpcTurnRequest("inst-cancel"))
	if err != nil {
		t.Fatalf("start turn: %v", err)
	}
	start := waitHelperEvent(t, helperLogPath(tr.profile), "start", 10*time.Second)
	pid := int(start["pid"].(float64))
	waitHelperEvent(t, helperLogPath(tr.profile), "prompt", 10*time.Second)

	other := tr.dial(t)
	ack := stream.Start()
	for _, test := range []struct {
		client     *Client
		lease      string
		generation uint64
	}{{other, ack.LeaseID, ack.RunnerGeneration}, {client, "stale", ack.RunnerGeneration}, {client, ack.LeaseID, ack.RunnerGeneration + 1}} {
		var attempted CancelResult
		err := test.client.call(ctx, MethodTurnCancel, CancelTurnRequest{TurnID: stream.TurnID(), LeaseID: test.lease, Generation: test.generation}, &attempted)
		if err != nil || attempted.Found {
			t.Fatalf("cancel escaped ownership check: %+v %v", attempted, err)
		}
	}
	res, err := client.CancelTurn(ctx, stream.TurnID())
	if err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if res.Terminal == nil || res.Terminal.Outcome != OutcomeCancelled {
		t.Fatalf("cancel result = %+v", res)
	}
	result, err := stream.Wait(ctx)
	if err != nil {
		t.Fatalf("wait: %v", err)
	}
	if result.Outcome != OutcomeCancelled {
		t.Fatalf("terminal = %+v", result)
	}
	waitProcessGone(t, pid, 10*time.Second)
	waitActiveTurns(t, tr.server, 0, 10*time.Second)
	if entries := workspaceEntries(t, tr.server.Manager().workspaceRoot); len(entries) != 0 {
		t.Fatalf("workspace root not erased: %v", entries)
	}
}

func TestRevocationCancelsOnlyMatchingTurns(t *testing.T) {
	tr := startTestRunner(t, "stall", nil)
	client := tr.dial(t)
	bindTestCredential(t, client, "inst-a")
	bindTestCredential(t, client, "inst-b")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	streamA, err := client.StartTurn(ctx, rpcTurnRequest("inst-a"))
	if err != nil {
		t.Fatalf("start A: %v", err)
	}
	streamB, err := client.StartTurn(ctx, rpcTurnRequest("inst-b"))
	if err != nil {
		t.Fatalf("start B: %v", err)
	}
	if _, err := waitHelperEvent(t, helperLogPath(tr.profile), "prompt", 10*time.Second), error(nil); err != nil {
		t.Fatalf("prompt never started")
	}
	waitActiveTurns(t, tr.server, 2, 10*time.Second)

	res, err := client.Revoke(ctx, RevokeRequest{InstanceID: "inst-a", Version: 1})
	if err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if len(res.CancelledTurns) != 1 || res.CancelledTurns[0] != streamA.TurnID() {
		t.Fatalf("revoked turns = %v, want only %s", res.CancelledTurns, streamA.TurnID())
	}
	if _, err := streamA.Wait(ctx); err != nil {
		t.Fatalf("wait A: %v", err)
	}
	waitActiveTurns(t, tr.server, 1, 10*time.Second)
	if _, err := client.CancelTurn(ctx, streamB.TurnID()); err != nil {
		t.Fatalf("cancel B: %v", err)
	}
	if resB, err := streamB.Wait(ctx); err != nil || resB.Outcome != OutcomeCancelled {
		t.Fatalf("terminal B = %+v, %v", resB, err)
	}
}

func TestConnectionLossCancelsAndCleansUpTurns(t *testing.T) {
	tr := startTestRunner(t, "stall", nil)
	client := tr.dial(t)
	bindTestCredential(t, client, "inst-eof")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	stream, err := client.StartTurn(ctx, rpcTurnRequest("inst-eof"))
	if err != nil {
		t.Fatalf("start turn: %v", err)
	}
	start := waitHelperEvent(t, helperLogPath(tr.profile), "start", 10*time.Second)
	pid := int(start["pid"].(float64))
	waitHelperEvent(t, helperLogPath(tr.profile), "prompt", 10*time.Second)

	_ = client.Close()
	result, err := stream.Wait(ctx)
	if err != nil {
		t.Fatalf("wait: %v", err)
	}
	if result.Outcome != OutcomeFailure || result.Failure == nil || result.Failure.Code != "runner_disconnected" {
		t.Fatalf("terminal after disconnect = %+v", result)
	}
	waitProcessGone(t, pid, 15*time.Second)
	waitActiveTurns(t, tr.server, 0, 15*time.Second)
	if leases := tr.server.Credentials().StatusAll()[0].Versions[0].Leases; leases != 0 {
		t.Fatalf("lease leaked after disconnect: %d", leases)
	}
	if entries := workspaceEntries(t, tr.server.Manager().workspaceRoot); len(entries) != 0 {
		t.Fatalf("workspace not erased after disconnect: %v", entries)
	}
}

func TestDuplicateTurnAndLimitOverRPC(t *testing.T) {
	tr := startTestRunner(t, "stall", func(cfg *ServerConfig) { cfg.Limits.MaxConcurrent = 1 })
	client := tr.dial(t)
	bindTestCredential(t, client, "inst-limit")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	req := rpcTurnRequest("inst-limit")
	first, err := client.StartTurn(ctx, req)
	if err != nil {
		t.Fatalf("first turn: %v", err)
	}
	if _, err := client.StartTurn(ctx, req); !errors.Is(err, ErrTurnDuplicate) {
		t.Fatalf("duplicate turn error = %v, want ErrTurnDuplicate", err)
	}
	second := rpcTurnRequest("inst-limit")
	if _, err := client.StartTurn(ctx, second); !isRPCError(err, CodeLimitExceeded) {
		t.Fatalf("limit error = %v, want limit_exceeded", err)
	}
	if _, err := client.CancelTurn(ctx, first.TurnID()); err != nil {
		t.Fatalf("cancel: %v", err)
	}
}

func TestTurnRejectsTokenCapsAndUnknownFieldsOverRPC(t *testing.T) {
	tr := startTestRunner(t, "text", nil)
	client := tr.dial(t)
	bindTestCredential(t, client, "inst-caps")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	cap := 8
	req := rpcTurnRequest("inst-caps")
	req.MaxTokens = &cap
	if _, err := client.StartTurn(ctx, req); !isRPCError(err, CodeUnsupportedCapability) {
		t.Fatalf("token cap error = %v, want unsupported_capability", err)
	}
	if _, err := os.Stat(helperLogPath(tr.profile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("an agent was started for a rejected token cap")
	}

	// An unknown field is rejected instead of silently ignored.
	conn := tr.dialRaw(t, "bridge")
	conn.initialize()
	resp, err := conn.request(2, MethodTurnStart, map[string]any{
		"turnId": "turn-unknown", "instanceId": "inst-caps", "credentialVersion": 1,
		"profileId": "helper", "modelOption": "recorder/rec-a", "prompt": "hi",
		"someFutureCapability": true,
	})
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if resp.Error == nil || resp.Error.Code != CodeInvalidParams {
		t.Fatalf("unknown field response = %+v, want invalid_params", resp)
	}
}

func TestProbeOverRPC(t *testing.T) {
	tr := startTestRunner(t, "text", nil)
	client := tr.dial(t)
	bindTestCredential(t, client, "inst-probe")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	probe, err := client.Probe(ctx, ProbeRequest{InstanceID: "inst-probe", ProfileID: "helper", CredentialVersion: 1})
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if len(probe.ModelOptions) != 2 || probe.CurrentModelOption != "recorder/rec-a" {
		t.Fatalf("probe options = %+v", probe)
	}
	if !probe.MCPHTTP || probe.MCPSse {
		t.Fatalf("probe MCP caps = http:%v sse:%v", probe.MCPHTTP, probe.MCPSse)
	}
	if probe.Prompt != nil {
		t.Fatalf("probe generated without a prompt request")
	}
	withPrompt, err := client.Probe(ctx, ProbeRequest{
		InstanceID: "inst-probe", ProfileID: "helper", CredentialVersion: 1,
		ModelOption: "recorder/rec-b", Prompt: "Reply OK",
	})
	if err != nil {
		t.Fatalf("probe with prompt: %v", err)
	}
	if withPrompt.AppliedModelOption != "recorder/rec-b" || withPrompt.Prompt == nil || withPrompt.Prompt.Outcome != OutcomeSuccess {
		t.Fatalf("probe with prompt = %+v", withPrompt)
	}
}

func TestShutdownOverRPC(t *testing.T) {
	tr := startTestRunner(t, "text", nil)
	client := tr.dial(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := client.Shutdown(ctx); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, err := Dial(ctx, DialConfig{
			Address:  tr.addr,
			TLS:      tr.ca.clientTLS(t, "bridge", "runner-1"),
			BridgeID: "bridge",
			RunnerID: "runner-1",
		})
		if err != nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("runner still accepts connections after shutdown")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// ----------------------------------------------------------------------------
// Client-side protocol validation and no-retry behaviour
// ----------------------------------------------------------------------------

type fakePeer struct {
	addr    string
	ca      *testCA
	mu      sync.Mutex
	inbound []string
	handler func(p *fakePeer, conn *tls.Conn, f frame) bool
}

func startFakePeer(t *testing.T, handler func(p *fakePeer, conn *tls.Conn, f frame) bool) *fakePeer {
	t.Helper()
	ca := newTestCA(t)
	p := &fakePeer{ca: ca, handler: handler}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{ca.issue(t, "runner-1", true)},
		ClientAuth:   tls.RequireAnyClientCert,
	})
	if err != nil {
		t.Fatalf("fake peer listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	p.addr = ln.Addr().String()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				tlsConn := conn.(*tls.Conn)
				for {
					f, err := readFrame(tlsConn, 1<<20)
					if err != nil {
						return
					}
					p.mu.Lock()
					p.inbound = append(p.inbound, f.Method)
					p.mu.Unlock()
					if !p.handler(p, tlsConn, f) {
						return
					}
				}
			}(conn)
		}
	}()
	return p
}

func (p *fakePeer) methods() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.inbound...)
}

func (p *fakePeer) countMethod(method string) int {
	n := 0
	for _, m := range p.methods() {
		if m == method {
			n++
		}
	}
	return n
}

func fakeInitialize(t *testing.T, conn *tls.Conn, f frame) {
	t.Helper()
	result, _ := json.Marshal(InitializeResponse{
		ProtocolVersion: ProtocolVersion,
		Runner:          Identity{RunnerID: "runner-1", Generation: 5},
		RunnerVersion:   "test",
		CredentialDirOK: true,
	})
	_ = writeFrame(conn, 1<<20, frame{Kind: frameKindResponse, ID: f.ID, Result: result})
}

func TestStoreProofCannotBeReplayedOnAnotherTLSConnection(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	var previousProof []byte
	var mu sync.Mutex
	peer := startFakePeer(t, func(_ *fakePeer, conn *tls.Conn, f frame) bool {
		mu.Lock()
		defer mu.Unlock()
		if previousProof == nil {
			challenge, err := credentialStoreChallenge(conn)
			if err != nil {
				t.Error(err)
				return false
			}
			previousProof = ed25519.Sign(priv, challenge)
		}
		payload, _ := json.Marshal(InitializeResponse{
			ProtocolVersion: ProtocolVersion, Runner: Identity{RunnerID: "runner-1", Generation: 1},
			ScopedRevocation: true, CredentialStoreID: base64.RawURLEncoding.EncodeToString(pub), CredentialStoreProof: previousProof,
		})
		_ = writeFrame(conn, 1<<20, frame{Kind: frameKindResponse, ID: f.ID, Result: payload})
		return true
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cfg := DialConfig{Address: peer.addr, TLS: peer.ca.clientTLS(t, "bridge", "runner-1"), BridgeID: "bridge", RunnerID: "runner-1"}
	client, err := Dial(ctx, cfg)
	if err != nil {
		t.Fatalf("valid TLS-bound store proof was refused: %v", err)
	}
	client.Close()
	if replayed, err := Dial(ctx, cfg); !isRPCError(err, CodeUnauthorized) {
		if replayed != nil {
			replayed.Close()
		}
		t.Fatalf("replayed store proof was accepted: %v", err)
	}
}

func TestClientDoesNotSendScopedRevokeToLegacyRunner(t *testing.T) {
	peer := startFakePeer(t, func(_ *fakePeer, conn *tls.Conn, f frame) bool {
		if f.Method == MethodInitialize {
			fakeInitialize(t, conn, f)
			return true
		}
		return false
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client, err := Dial(ctx, DialConfig{
		Address: peer.addr, TLS: peer.ca.clientTLS(t, "bridge", "runner-1"), BridgeID: "bridge", RunnerID: "runner-1",
	})
	if err != nil {
		t.Fatalf("legacy runner's v1 handshake failed: %v", err)
	}
	defer client.Close()
	if _, err := client.Revoke(ctx, RevokeRequest{InstanceID: "instance", Version: 1, MatchGraphRevision: true}); !isRPCError(err, CodeUnavailable) {
		t.Fatalf("legacy runner accepted scoped revoke: %v", err)
	}
	if calls := peer.methods(); len(calls) != 1 || calls[0] != MethodInitialize {
		t.Fatalf("sent unexpected calls to legacy runner: %v", calls)
	}
}

func TestTurnStartIsNotRetried(t *testing.T) {
	peer := startFakePeer(t, func(p *fakePeer, conn *tls.Conn, f frame) bool {
		switch f.Method {
		case MethodInitialize:
			fakeInitialize(t, conn, f)
			return true
		case MethodTurnStart:
			// Lose the acknowledgement: the transport must not resend it.
			return false
		}
		return true
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client, err := Dial(ctx, DialConfig{
		Address:  peer.addr,
		TLS:      peer.ca.clientTLS(t, "bridge", "runner-1"),
		BridgeID: "bridge",
		RunnerID: "runner-1",
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer client.Close()
	_, err = client.StartTurn(ctx, rpcTurnRequest("inst-no-retry"))
	if err == nil {
		t.Fatalf("turn start unexpectedly succeeded")
	}
	if count := peer.countMethod(MethodTurnStart); count != 1 {
		t.Fatalf("turn/start sent %d times, want exactly 1", count)
	}
}

func TestTurnStartLostAckIsUndeterminedDelivery(t *testing.T) {
	peer := startFakePeer(t, func(p *fakePeer, conn *tls.Conn, f frame) bool {
		switch f.Method {
		case MethodInitialize:
			fakeInitialize(t, conn, f)
			return true
		case MethodTurnStart:
			// The runner received the request and may already be running the
			// prompt; the acknowledgement never arrives. Delivery is therefore
			// undetermined and the caller must not replay the turn.
			return false
		}
		return true
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client, err := Dial(ctx, DialConfig{
		Address:  peer.addr,
		TLS:      peer.ca.clientTLS(t, "bridge", "runner-1"),
		BridgeID: "bridge",
		RunnerID: "runner-1",
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer client.Close()
	_, err = client.StartTurn(ctx, rpcTurnRequest("inst-lost-ack"))
	if err == nil {
		t.Fatal("turn start unexpectedly succeeded")
	}
	var rpcErr *Error
	if !errors.As(err, &rpcErr) {
		t.Fatalf("error = %v, want a typed rpc error", err)
	}
	if !rpcErr.DeliveryUndetermined() {
		t.Fatalf("lost acknowledgement is not marked as undetermined delivery: %+v", rpcErr)
	}
}

func TestTurnStartRejectionIsDeterminedDelivery(t *testing.T) {
	peer := startFakePeer(t, func(p *fakePeer, conn *tls.Conn, f frame) bool {
		switch f.Method {
		case MethodInitialize:
			fakeInitialize(t, conn, f)
			return true
		case MethodTurnStart:
			// A typed rejection frame: the runner refused before dispatching.
			_ = writeFrame(conn, 1<<20, frame{Kind: frameKindError, ID: f.ID,
				Error: &Error{Code: CodeNotFound, Message: "no such profile"}})
			return true
		}
		return true
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client, err := Dial(ctx, DialConfig{
		Address:  peer.addr,
		TLS:      peer.ca.clientTLS(t, "bridge", "runner-1"),
		BridgeID: "bridge",
		RunnerID: "runner-1",
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer client.Close()
	_, err = client.StartTurn(ctx, rpcTurnRequest("inst-rejected"))
	var rpcErr *Error
	if !errors.As(err, &rpcErr) || rpcErr.Code != CodeNotFound {
		t.Fatalf("error = %v, want not_found", err)
	}
	if rpcErr.DeliveryUndetermined() {
		t.Fatal("a runner rejection frame was misread as undetermined delivery")
	}
}

func TestTurnStartErrorIsNotRetried(t *testing.T) {
	peer := startFakePeer(t, func(p *fakePeer, conn *tls.Conn, f frame) bool {
		switch f.Method {
		case MethodInitialize:
			fakeInitialize(t, conn, f)
			return true
		case MethodTurnStart:
			_ = writeFrame(conn, 1<<20, frame{Kind: frameKindError, ID: f.ID, Error: &Error{Code: CodeUnavailable, Message: "no agent"}})
			return true
		}
		return true
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client, err := Dial(ctx, DialConfig{
		Address:  peer.addr,
		TLS:      peer.ca.clientTLS(t, "bridge", "runner-1"),
		BridgeID: "bridge",
		RunnerID: "runner-1",
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer client.Close()
	if _, err := client.StartTurn(ctx, rpcTurnRequest("inst-error")); !isRPCError(err, CodeUnavailable) {
		t.Fatalf("error = %v, want unavailable", err)
	}
	if count := peer.countMethod(MethodTurnStart); count != 1 {
		t.Fatalf("turn/start sent %d times, want exactly 1", count)
	}
}

func TestClientRejectsBadSequencesAndMalformedFrames(t *testing.T) {
	t.Run("sequence regression", func(t *testing.T) {
		release := make(chan struct{})
		releasePeer := sync.OnceFunc(func() { close(release) })
		defer releasePeer()
		peer := startFakePeer(t, func(p *fakePeer, conn *tls.Conn, f frame) bool {
			switch f.Method {
			case MethodInitialize:
				fakeInitialize(t, conn, f)
			case MethodTurnStart:
				var req TurnRequest
				_ = json.Unmarshal(f.Params, &req)
				result, _ := json.Marshal(TurnStart{TurnID: req.TurnID, RunnerGeneration: 5})
				_ = writeFrame(conn, 1<<20, frame{Kind: frameKindResponse, ID: f.ID, Result: result})
				<-release
				update, _ := json.Marshal(TurnUpdate{TurnID: req.TurnID, Seq: 1, Kind: UpdateText, Text: "a"})
				_ = writeFrame(conn, 1<<20, frame{Kind: frameKindNotification, Method: NotifyTurnUpdate, Params: update})
				// Repeating a sequence number is a protocol violation.
				_ = writeFrame(conn, 1<<20, frame{Kind: frameKindNotification, Method: NotifyTurnUpdate, Params: update})
			}
			return true
		})
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		client, err := Dial(ctx, DialConfig{
			Address: peer.addr, TLS: peer.ca.clientTLS(t, "bridge", "runner-1"),
			BridgeID: "bridge", RunnerID: "runner-1",
		})
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		defer client.Close()
		stream, err := client.StartTurn(ctx, rpcTurnRequest("inst-seq"))
		if err != nil {
			t.Fatalf("start: %v", err)
		}
		releasePeer()
		result, err := stream.Wait(ctx)
		if err != nil {
			t.Fatalf("wait: %v", err)
		}
		if result.Failure == nil || result.Failure.Code != "runner_disconnected" {
			t.Fatalf("terminal = %+v, want a typed disconnect failure", result)
		}
	})

	t.Run("notification for an unknown turn", func(t *testing.T) {
		release := make(chan struct{})
		releasePeer := sync.OnceFunc(func() { close(release) })
		defer releasePeer()
		peer := startFakePeer(t, func(p *fakePeer, conn *tls.Conn, f frame) bool {
			if f.Method == MethodInitialize {
				fakeInitialize(t, conn, f)
				<-release
				update, _ := json.Marshal(TurnUpdate{TurnID: "ghost", Seq: 1, Kind: UpdateText, Text: "a"})
				_ = writeFrame(conn, 1<<20, frame{Kind: frameKindNotification, Method: NotifyTurnUpdate, Params: update})
			}
			return true
		})
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		client, err := Dial(ctx, DialConfig{
			Address: peer.addr, TLS: peer.ca.clientTLS(t, "bridge", "runner-1"),
			BridgeID: "bridge", RunnerID: "runner-1",
		})
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		defer client.Close()
		releasePeer()
		deadline := time.Now().Add(5 * time.Second)
		for {
			_, err := client.Health(ctx)
			if err != nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("client accepted a notification for an unknown turn")
			}
			time.Sleep(20 * time.Millisecond)
		}
	})

	t.Run("malformed notification frame", func(t *testing.T) {
		peer := startFakePeer(t, func(p *fakePeer, conn *tls.Conn, f frame) bool {
			if f.Method == MethodInitialize {
				fakeInitialize(t, conn, f)
				var header [4]byte
				header[0], header[1], header[2], header[3] = 0, 0, 0, 0
				_, _ = conn.Write(header[:])
			}
			return true
		})
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		client, err := Dial(ctx, DialConfig{
			Address: peer.addr, TLS: peer.ca.clientTLS(t, "bridge", "runner-1"),
			BridgeID: "bridge", RunnerID: "runner-1",
		})
		if err == nil {
			defer client.Close()
			deadline := time.Now().Add(5 * time.Second)
			for {
				if _, healthErr := client.Health(ctx); healthErr != nil {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("client accepted a malformed frame")
				}
				time.Sleep(20 * time.Millisecond)
			}
		}
	})
}

// ----------------------------------------------------------------------------
// Peer role and TLS loaders
// ----------------------------------------------------------------------------

func TestPeerRole(t *testing.T) {
	clientAuthOnly := &x509.Certificate{Subject: pkixName("bridge"), ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
	serverOnly := &x509.Certificate{Subject: pkixName("bridge"), ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	runnerCert := &x509.Certificate{Subject: pkixName("runner-1"), ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
	intruder := &x509.Certificate{Subject: pkixName("intruder"), ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}

	if role, err := peerRole(tls.ConnectionState{PeerCertificates: []*x509.Certificate{clientAuthOnly}}, "bridge", "runner-1", true); err != nil || role != "bridge" {
		t.Fatalf("bridge role = %q, %v", role, err)
	}
	if role, err := peerRole(tls.ConnectionState{PeerCertificates: []*x509.Certificate{runnerCert}}, "bridge", "runner-1", true); err != nil || role != "self" {
		t.Fatalf("self role = %q, %v", role, err)
	}
	if _, err := peerRole(tls.ConnectionState{PeerCertificates: []*x509.Certificate{runnerCert}}, "bridge", "runner-1", false); err == nil {
		t.Fatalf("self role accepted with selfHealth disabled")
	}
	if _, err := peerRole(tls.ConnectionState{PeerCertificates: []*x509.Certificate{serverOnly}}, "bridge", "runner-1", true); err == nil {
		t.Fatalf("server-only certificate accepted as a client")
	}
	if _, err := peerRole(tls.ConnectionState{PeerCertificates: []*x509.Certificate{intruder}}, "bridge", "runner-1", true); err == nil {
		t.Fatalf("intruder certificate accepted")
	}
	if _, err := peerRole(tls.ConnectionState{}, "bridge", "runner-1", true); err == nil {
		t.Fatalf("peer without a certificate accepted")
	}
}

func pkixName(cn string) pkix.Name { return pkix.Name{CommonName: cn} }

func TestFileBasedTLSLoaders(t *testing.T) {
	ca := newTestCA(t)
	serverCert, serverKey, caFile := ca.writePEMFiles(t, "runner-1", true)
	bridgeCert, bridgeKey, _ := ca.writePEMFiles(t, "bridge", false)

	serverTLS, err := ServerTLSConfig(serverCert, serverKey, caFile)
	if err != nil {
		t.Fatalf("server TLS: %v", err)
	}
	if serverTLS.ClientAuth != tls.RequireAndVerifyClientCert {
		t.Fatalf("server does not require client certificates")
	}
	clientTLS, err := ClientTLSConfig(bridgeCert, bridgeKey, caFile, "runner-1")
	if err != nil {
		t.Fatalf("client TLS: %v", err)
	}

	ln, err := tls.Listen("tcp", "127.0.0.1:0", serverTLS)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	accepted := make(chan x509.Certificate, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		if err := conn.(*tls.Conn).Handshake(); err == nil {
			accepted <- *conn.(*tls.Conn).ConnectionState().PeerCertificates[0]
		}
	}()
	conn, err := tls.Dial("tcp", ln.Addr().String(), clientTLS)
	if err != nil {
		t.Fatalf("mutual TLS dial: %v", err)
	}
	defer conn.Close()
	select {
	case cert := <-accepted:
		if cert.Subject.CommonName != "bridge" {
			t.Fatalf("server saw peer %q", cert.Subject.CommonName)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("server did not complete the handshake")
	}
	if _, err := ServerTLSConfig(serverCert, serverKey, "/nonexistent/ca"); err == nil {
		t.Fatalf("missing client CA accepted")
	}
}

func TestLateStartAckCancelsOnlyAcknowledgedLease(t *testing.T) {
	received := make(chan struct{})
	reply := make(chan struct{})
	cancelled := make(chan CancelTurnRequest, 1)
	peer := startFakePeer(t, func(p *fakePeer, conn *tls.Conn, f frame) bool {
		switch f.Method {
		case MethodInitialize:
			fakeInitialize(t, conn, f)
		case MethodTurnStart:
			close(received)
			<-reply
			var req TurnRequest
			_ = json.Unmarshal(f.Params, &req)
			start, _ := json.Marshal(TurnStart{TurnID: req.TurnID, LeaseID: "late-lease", RunnerGeneration: 5})
			_ = writeFrame(conn, 1<<20, frame{Kind: frameKindResponse, ID: f.ID, Result: start})
			update, _ := json.Marshal(TurnUpdate{TurnID: req.TurnID, Seq: 1, Kind: UpdateText, Text: "late"})
			_ = writeFrame(conn, 1<<20, frame{Kind: frameKindNotification, Method: NotifyTurnUpdate, Params: update})
		case MethodTurnCancel:
			var req CancelTurnRequest
			_ = json.Unmarshal(f.Params, &req)
			cancelled <- req
			_ = writeFrame(conn, 1<<20, frame{Kind: frameKindResponse, ID: f.ID, Result: json.RawMessage("{}")})
		case MethodHealth:
			_ = writeFrame(conn, 1<<20, frame{Kind: frameKindResponse, ID: f.ID, Result: json.RawMessage(`{"ok":true}`)})
		}
		return true
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client, err := Dial(ctx, DialConfig{Address: peer.addr, TLS: peer.ca.clientTLS(t, "bridge", "runner-1"), BridgeID: "bridge", RunnerID: "runner-1"})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	attempt, abandon := context.WithCancel(ctx)
	defer abandon()
	req := rpcTurnRequest("late")
	done := make(chan error, 1)
	go func() { _, err := client.StartTurn(attempt, req); done <- err }()
	select {
	case <-received:
	case <-ctx.Done():
		t.Fatal("no start")
	}
	abandon()
	if err := <-done; !isRPCError(err, CodeCanceled) {
		t.Fatal(err)
	}
	close(reply)
	select {
	case got := <-cancelled:
		if got.TurnID != req.TurnID || got.LeaseID != "late-lease" || got.Generation != 5 {
			t.Fatal(got)
		}
	case <-ctx.Done():
		t.Fatal("no cancel after late acknowledgement")
	}
	if h, err := client.Health(ctx); err != nil || !h.OK {
		t.Fatalf("late frames broke connection: %+v %v", h, err)
	}
}

func TestAbandonedStartClosesConnectionWhenAckNeverArrives(t *testing.T) {
	received := make(chan struct{})
	release := make(chan struct{})
	peer := startFakePeer(t, func(_ *fakePeer, conn *tls.Conn, f frame) bool {
		switch f.Method {
		case MethodInitialize:
			fakeInitialize(t, conn, f)
		case MethodTurnStart:
			close(received)
			<-release
		}
		return true
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client, err := Dial(ctx, DialConfig{Address: peer.addr, TLS: peer.ca.clientTLS(t, "bridge", "runner-1"), BridgeID: "bridge", RunnerID: "runner-1"})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	client.limits.StartupTimeout = 30 * time.Millisecond
	client.limits.CancelGrace = 20 * time.Millisecond
	client.limits.KillTimeout = 20 * time.Millisecond
	attempt, abandon := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { _, err := client.StartTurn(attempt, rpcTurnRequest("never-ack")); done <- err }()
	select {
	case <-received:
	case <-ctx.Done():
		t.Fatal("turn/start did not reach fake runner")
	}
	abandon()
	if err := <-done; !isRPCError(err, CodeCanceled) {
		t.Fatalf("abandoned start error = %v, want cancelled", err)
	}
	select {
	case <-client.done:
	case <-time.After(time.Second):
		t.Fatal("client left the unacknowledged start and connection pending indefinitely")
	}
	close(release)
}

func TestOversizedAgentUpdateClosesConnectionAndFailsStream(t *testing.T) {
	tr := startTestRunner(t, "huge-text", func(cfg *ServerConfig) {
		cfg.Limits.MaxFrameBytes = 4096
	})
	client := tr.dial(t)
	bindTestCredential(t, client, testInstanceID)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	stream, err := client.StartTurn(ctx, rpcTurnRequest(testInstanceID))
	if err != nil {
		t.Fatalf("start turn: %v", err)
	}
	result, err := stream.Wait(ctx)
	if err != nil {
		t.Fatalf("wait for terminal: %v", err)
	}
	if result.Outcome != OutcomeFailure || result.Failure == nil || result.Failure.Code != "runner_disconnected" {
		t.Fatalf("stream result = %+v, want typed runner_disconnected failure", result)
	}
	waitActiveTurns(t, tr.server, 0, 5*time.Second)
}

func TestNegotiatedLimitsNeverWidenGatewayBounds(t *testing.T) {
	local := Limits{}.Sanitized()
	remote := local
	remote.MaxFrameBytes *= 4
	remote.StartupTimeout *= 100
	remote.CancelGrace *= 100
	remote.KillTimeout *= 100
	remote.MaxUpdates *= 100
	got := clampClientLimits(remote, local)
	if got.MaxFrameBytes != local.MaxFrameBytes || got.StartupTimeout != local.StartupTimeout || got.CancelGrace != local.CancelGrace || got.KillTimeout != local.KillTimeout || got.MaxUpdates != local.MaxUpdates {
		t.Fatalf("remote limits widened local bounds: got %+v, local %+v", got, local)
	}
	remote.MaxFrameBytes = 1024
	remote.StartupTimeout = time.Second
	got = clampClientLimits(remote, local)
	if got.MaxFrameBytes != 1024 || got.StartupTimeout != time.Second {
		t.Fatalf("lower runner bounds were not respected: got %+v", got)
	}
}

func TestHandshakeNegotiatesSharedFrameBound(t *testing.T) {
	tr := startTestRunner(t, "text", nil)
	client := tr.dial(t, func(cfg *DialConfig) { cfg.MaxFrameBytes = 4096 })
	if got := client.Handshake().Limits.MaxFrameBytes; got != 4096 {
		t.Fatalf("negotiated frame limit = %d, want 4096", got)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := client.Profiles(ctx); err != nil {
		t.Fatalf("profile response within negotiated bound: %v", err)
	}
}

func TestDispatchClosesConnectionWhenErrorResponseCannotFit(t *testing.T) {
	tr := startTestRunner(t, "text", func(cfg *ServerConfig) { cfg.Limits.MaxFrameBytes = 1024 })
	serverRaw, clientRaw := net.Pipe()
	t.Cleanup(func() { _ = clientRaw.Close() })
	conn := &serverConn{srv: tr.server, tls: tls.Server(serverRaw, tr.server.cfg.TLS), id: 123, role: "bridge"}
	tr.server.dispatch(context.Background(), conn, frame{ID: 1, Method: strings.Repeat("x", 4096)})
	conn.mu.Lock()
	closed := conn.closed
	conn.mu.Unlock()
	if !closed {
		t.Fatal("oversized RPC error response left the connection open")
	}
}

func TestRevokeCancelsTurnWhenSecretRemovalFails(t *testing.T) {
	tr := startTestRunner(t, "ignore-signals", func(cfg *ServerConfig) {
		cfg.Limits.CancelGrace = 100 * time.Millisecond
		cfg.Limits.KillTimeout = 300 * time.Millisecond
	})
	client := tr.dial(t)
	bound := bindTestCredential(t, client, testInstanceID)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	stream, err := client.StartTurn(ctx, rpcTurnRequest(testInstanceID))
	if err != nil {
		t.Fatalf("start turn: %v", err)
	}
	waitHelperEvent(t, helperLogPath(tr.profile), "prompt", 10*time.Second)

	secret := tr.server.creds.secretPath(tr.server.creds.instanceDir(testInstanceID), bound.Version)
	if err := os.Remove(secret); err != nil {
		t.Fatalf("remove secret before fault injection: %v", err)
	}
	if err := os.Mkdir(secret, 0o700); err != nil {
		t.Fatalf("replace secret with directory: %v", err)
	}
	if err := os.WriteFile(filepath.Join(secret, "keep"), []byte("x"), 0o600); err != nil {
		t.Fatalf("make secret directory non-empty: %v", err)
	}

	if _, err := client.Revoke(ctx, RevokeRequest{InstanceID: testInstanceID, Version: bound.Version}); err == nil {
		t.Fatal("revoke RPC succeeded despite secret erase failure")
	}
	result, err := stream.Wait(ctx)
	if err != nil {
		t.Fatalf("wait for revoked turn: %v", err)
	}
	if result.Outcome != OutcomeCancelled {
		t.Fatalf("terminal after failed secret cleanup = %+v, want cancelled", result)
	}
	waitActiveTurns(t, tr.server, 0, 5*time.Second)
}

func TestFullUpdateBufferReservesTerminal(t *testing.T) {
	c := &Client{turns: map[string]*TurnStream{}}
	stream := newTurnStream(c, "full")
	for i := 1; i < cap(stream.events); i++ {
		stream.deliverUpdate(TurnUpdate{Seq: uint64(i)})
	}
	stream.fail(&TurnError{Code: "runner_disconnected"})
	var terminal *TurnResult
	for e := range stream.Events() {
		if e.Terminal != nil {
			terminal = e.Terminal
		}
	}
	if terminal == nil || terminal.Failure.Code != "runner_disconnected" {
		t.Fatal("missing terminal on full buffer")
	}
}

func TestStartAcknowledgementPrecedesEveryUpdate(t *testing.T) {
	tr := startTestRunner(t, "many", nil)
	bindTestCredential(t, tr.dial(t), "ack")
	conn := tr.dialRaw(t, "bridge")
	conn.initialize()
	_ = conn.conn.SetReadDeadline(time.Now().Add(15 * time.Second))
	f, err := conn.request(2, MethodTurnStart, rpcTurnRequest("ack"))
	if err != nil || f.Kind != frameKindResponse || f.ID != 2 {
		t.Fatalf("first frame: %+v %v", f, err)
	}
	var seq uint64
	for {
		f, err = conn.read()
		if err != nil {
			t.Fatal(err)
		}
		var event struct{ Seq uint64 }
		if err := json.Unmarshal(f.Params, &event); err != nil || event.Seq != seq+1 {
			t.Fatalf("sequence: %+v %v", event, err)
		}
		seq++
		if f.Method == NotifyTurnTerminal {
			break
		}
	}
	if seq < 2 {
		t.Fatal("expected ordered updates before terminal")
	}
}

// ----------------------------------------------------------------------------
// Staged-credential authentication against the real runner
// ----------------------------------------------------------------------------

// helperAuthClasses decodes the auth_verify classifications the helper agent
// recorded, proving the runner actually injected each staged secret into the
// agent process (the recording upstream).
func helperAuthClasses(t *testing.T, path string) []string {
	t.Helper()
	out := make([]string, 0)
	for _, entry := range readHelperLog(t, path) {
		if entry["event"] != "auth_verify" {
			continue
		}
		if class, ok := entry["class"].(string); ok {
			out = append(out, class)
		}
	}
	return out
}

func TestStagedProbeVerifiesCredentialOverRealRunner(t *testing.T) {
	clock := newFakeClock()
	tr := startTestRunner(t, "auth-verify", func(cfg *ServerConfig) { cfg.Now = clock.Now })
	client := tr.dial(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	stage := func(secret string) CredentialInfo {
		staged, err := client.Stage(ctx, StageRequest{
			InstanceID:    "inst-auth",
			ProfileID:     "helper",
			AuthMethod:    "api-key",
			Secret:        secret,
			GraphRevision: 9,
		})
		if err != nil {
			t.Fatalf("stage %q: %v", secret, err)
		}
		return staged
	}
	probeStaged := func(info CredentialInfo) ProbeResult {
		probe, err := client.Probe(ctx, ProbeRequest{
			InstanceID:        "inst-auth",
			ProfileID:         "helper",
			CredentialVersion: info.Version,
			StageID:           info.StageID,
			Prompt:            "Reply with exactly: OK",
		})
		if err != nil {
			t.Fatalf("probe staged version %d: %v", info.Version, err)
		}
		return probe
	}

	// An invalid secret must fail the staged probe: the recording upstream
	// answers with the vendor's rejection and the previous generation is
	// retained (nothing was bound).
	invalid := stage("invalid-secret")
	if probe := probeStaged(invalid); probe.Prompt == nil || probe.Prompt.Outcome != OutcomeFailure {
		t.Fatalf("invalid-credential probe = %+v, want a failed prompt outcome", probe)
	}

	// A working secret must pass the staged probe with one real generation.
	valid := stage("valid-secret")
	probe := probeStaged(valid)
	if probe.Prompt == nil || probe.Prompt.Outcome != OutcomeSuccess {
		t.Fatalf("valid-credential probe = %+v, want a successful prompt outcome", probe)
	}

	// The recording upstream must show the runner injected both secrets,
	// classified by content, in attempt order.
	classes := helperAuthClasses(t, helperLogPath(tr.profile))
	if len(classes) != 2 || classes[0] != "invalid" || classes[1] != "valid" {
		t.Fatalf("recording upstream classifications = %v", classes)
	}

	// The probe has released its lease. Historical revocation and periodic
	// cleanup must leave the verified stage intact while the graph commits.
	if _, err := client.Revoke(ctx, RevokeRequest{InstanceID: "inst-auth", Version: valid.Version}); err == nil {
		t.Fatal("historical revoke erased a verified stage")
	}
	clock.Advance(24 * time.Hour)
	tr.server.creds.Sweep()

	// Bind the working secret, then revoke it: a probe of the revoked
	// version must be refused before any process starts.
	if _, err := client.Bind(ctx, BindRequest{
		StageID:       valid.StageID,
		InstanceID:    "inst-auth",
		Version:       valid.Version,
		GraphRevision: 9,
	}); err != nil {
		t.Fatalf("bind: %v", err)
	}
	if _, err := client.Revoke(ctx, RevokeRequest{InstanceID: "inst-auth", Version: valid.Version}); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if _, err := client.Probe(ctx, ProbeRequest{
		InstanceID:        "inst-auth",
		ProfileID:         "helper",
		CredentialVersion: valid.Version,
		Prompt:            "Reply with exactly: OK",
	}); !isRPCError(err, CodeRevoked) {
		t.Fatalf("probe on revoked credential error = %v, want revoked", err)
	}

	// The invalid stage was never bound and never served a generation.
	status, err := client.Status(ctx, "inst-auth")
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if len(status) != 1 || status[0].BoundVersion != 0 {
		t.Fatalf("status after failed probes = %+v, want no bound version", status)
	}
}

func TestCredentialedProbeAndTurnRequireCredentialInjection(t *testing.T) {
	// A profile without credentialEnv can never inject a secret, so a
	// credentialed probe or turn on it would run anonymously and "succeed"
	// regardless of the secret. Both must be rejected up front.
	tr := startTestRunner(t, "auth-verify", func(cfg *ServerConfig) {
		profile := cfg.Profiles[0]
		profile.CredentialEnv = ""
		cfg.Profiles[0] = profile
	})
	client := tr.dial(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	staged, err := client.Stage(ctx, StageRequest{
		InstanceID:    "inst-noinject",
		ProfileID:     "helper",
		AuthMethod:    "api-key",
		Secret:        "valid-secret",
		GraphRevision: 9,
	})
	if err != nil {
		t.Fatalf("stage: %v", err)
	}
	if _, err := client.Probe(ctx, ProbeRequest{
		InstanceID:        "inst-noinject",
		ProfileID:         "helper",
		CredentialVersion: staged.Version,
		StageID:           staged.StageID,
		Prompt:            "Reply with exactly: OK",
	}); !isRPCError(err, CodeInvalidParams) {
		t.Fatalf("staged probe without credential injection error = %v, want invalid_params", err)
	}
	if _, err := client.Bind(ctx, BindRequest{
		StageID:       staged.StageID,
		InstanceID:    "inst-noinject",
		Version:       staged.Version,
		GraphRevision: 9,
	}); err != nil {
		t.Fatalf("bind: %v", err)
	}
	if _, err := client.StartTurn(ctx, TurnRequest{
		TurnID:            "turn-noinject",
		InstanceID:        "inst-noinject",
		CredentialVersion: staged.Version,
		ProfileID:         "helper",
		ModelOption:       "recorder/rec-a",
		Prompt:            "Reply OK",
		PermissionMode:    PermissionDeny,
	}); !isRPCError(err, CodeInvalidParams) {
		t.Fatalf("credentialed turn without credential injection error = %v, want invalid_params", err)
	}
}

func TestVerifiedStageSurvivesInterruptedBindAndRunnerRestart(t *testing.T) {
	clock := newFakeClock()
	tr := startTestRunner(t, "auth-verify", func(cfg *ServerConfig) { cfg.Now = clock.Now })
	client := tr.dial(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	stage, err := client.Stage(ctx, StageRequest{
		InstanceID: "interrupted", ProfileID: "helper", AuthMethod: "api-key",
		Secret: "valid-secret", GraphRevision: 12,
	})
	if err != nil {
		t.Fatal(err)
	}
	probe, err := client.Probe(ctx, ProbeRequest{
		InstanceID: stage.InstanceID, ProfileID: stage.ProfileID,
		CredentialVersion: stage.Version, StageID: stage.StageID, Prompt: "Reply with exactly: OK",
	})
	if err != nil || probe.Prompt == nil || probe.Prompt.Outcome != OutcomeSuccess {
		t.Fatalf("verification failed: %+v, %v", probe, err)
	}

	creds := tr.server.Credentials()
	obstacle := filepath.Join(creds.instanceDir(stage.InstanceID), "state.json.tmp")
	if err := os.Mkdir(obstacle, 0700); err != nil {
		t.Fatal(err)
	}
	bind := BindRequest{StageID: stage.StageID, InstanceID: stage.InstanceID, Version: stage.Version, GraphRevision: stage.GraphRevision}
	if _, err := client.Bind(ctx, bind); err == nil {
		t.Fatal("bind should fail while manifest writes are blocked")
	}
	if err := os.Remove(obstacle); err != nil {
		t.Fatal(err)
	}
	clock.Advance(24 * time.Hour)
	creds.Sweep()
	if err := tr.server.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}

	restarted := newCredentialStore(t, creds.Dir(), creds.Generation()+1, clock)
	restarted.Sweep()
	ref := CredentialReference{InstanceID: stage.InstanceID, Version: stage.Version, GraphRevision: stage.GraphRevision, ProfileID: stage.ProfileID}
	result, err := restarted.Reconcile(ReconcileRequest{References: []CredentialReference{ref}})
	if err != nil || len(result.Retained) != 1 || len(result.Missing) != 0 {
		t.Fatalf("committed credential did not survive: %+v, %v", result, err)
	}
	if _, err := restarted.Bind(bind); err != nil {
		t.Fatalf("recovery bind: %v", err)
	}
}

// TestRetireOverRPCDrainsPredecessor covers the predecessor cleanup RPC end
// to end: retiring a bound version never cancels its live turn (the turn
// streams to its own terminal), the staged-predecessor revoke reports the
// probe leases it cancelled, a wrong revision is refused, and the legacy
// runner guard rejects a scoped retire before it is sent.
func TestRetireOverRPCDrainsPredecessor(t *testing.T) {
	tr := startTestRunner(t, "stall", nil)
	client := tr.dial(t)
	bindTestCredential(t, client, "inst-retire")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	stream, err := client.StartTurn(ctx, rpcTurnRequest("inst-retire"))
	if err != nil {
		t.Fatalf("start turn: %v", err)
	}
	if _, err := waitHelperEvent(t, helperLogPath(tr.profile), "prompt", 10*time.Second), error(nil); err != nil {
		t.Fatalf("prompt never started")
	}
	waitActiveTurns(t, tr.server, 1, 10*time.Second)

	if _, err := client.Retire(ctx, RetireRequest{InstanceID: "inst-retire", Version: 1, GraphRevision: testRevision + 1, MatchGraphRevision: true}); !isRPCError(err, CodeConflict) {
		t.Fatalf("retire with wrong revision = %v, want conflict", err)
	}
	res, err := client.Retire(ctx, RetireRequest{InstanceID: "inst-retire", Version: 1, GraphRevision: testRevision, MatchGraphRevision: true})
	if err != nil {
		t.Fatalf("retire: %v", err)
	}
	if res.Info.State != credentialRetired || len(res.CancelledTurns) != 0 {
		t.Fatalf("retire result = %+v, want a drain without cancelled turns", res)
	}
	// The draining predecessor keeps serving its live turn to completion.
	if _, err := client.CancelTurn(ctx, stream.TurnID()); err != nil {
		t.Fatalf("cancel the draining turn: %v", err)
	}
	if terminal, err := stream.Wait(ctx); err != nil || terminal.Outcome != OutcomeCancelled {
		t.Fatalf("terminal = %+v, %v; want the drained turn to finish on its own cancellation", terminal, err)
	}
	// The drained predecessor was collected once its last turn finished, so
	// an idempotent re-retire answers not_found (the store-level AlreadyDraining
	// path is covered in credentials_test).
	if _, err := client.Retire(ctx, RetireRequest{InstanceID: "inst-retire", Version: 1, GraphRevision: testRevision, MatchGraphRevision: true}); !isRPCError(err, CodeNotFound) {
		t.Fatalf("re-retire after drain = %v, want not_found", err)
	}
	if _, err := client.Retire(ctx, RetireRequest{InstanceID: "inst-retire", Version: 9, GraphRevision: testRevision, MatchGraphRevision: true}); !isRPCError(err, CodeNotFound) {
		t.Fatalf("retire of a missing version = %v, want not_found", err)
	}
}
