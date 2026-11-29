package acprunner

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// RunnerVersion is the runner's own build version, reported to the gateway.
const RunnerVersion = "0.1.0"

// ProtocolVersion is the runner RPC version. A gateway and a runner with
// different major versions refuse to operate instead of guessing.
const ProtocolVersion = 1

// Frame envelope version. Independent of the method protocol version so a
// future transport change is distinguishable from a contract change.
const EnvelopeVersion = 1

// RPC method names. Only the bridge may call "requests"; the runner emits
// notifications. The split is enforced, not documented: a peer that sends a
// notification as a request, or a request as a notification, is disconnected.
const (
	MethodInitialize          = "runner/initialize"
	MethodHealth              = "runner/health"
	MethodShutdown            = "runner/shutdown"
	MethodProfiles            = "profiles/list"
	MethodCredentialStage     = "credential/stage"
	MethodCredentialBind      = "credential/bind"
	MethodCredentialRevoke    = "credential/revoke"
	MethodCredentialRetire    = "credential/retire"
	MethodCredentialStatus    = "credential/status"
	MethodCredentialReconcile = "credential/reconcile"
	MethodProbe               = "probe"
	MethodTurnStart           = "turn/start"
	MethodTurnCancel          = "turn/cancel"

	NotifyTurnUpdate   = "turn/update"
	NotifyTurnTerminal = "turn/terminal"
)

// Frame kinds.
const (
	frameKindRequest      = "req"
	frameKindResponse     = "res"
	frameKindError        = "err"
	frameKindNotification = "note"
)

// RPC error codes. Stable strings the gateway maps onto its own surfaces.
const (
	CodeInvalidParams              = "invalid_params"
	CodeNotFound                   = "not_found"
	CodeConflict                   = "conflict"
	CodeUnauthorized               = "unauthorized"
	CodeRevoked                    = "revoked"
	CodeUnavailable                = "unavailable"
	CodeLimitExceeded              = "limit_exceeded"
	CodeMalformed                  = "malformed"
	CodeUnsupportedProtocolVersion = "unsupported_protocol_version"
	CodeUnknownMethod              = "unknown_method"
	CodeCanceled                   = "canceled"
	CodeUnsupportedCapability      = "unsupported_capability"
	CodeReapTimeout                = "reap_timeout"
	CodeInternal                   = "internal"
)

var (
	errFrameMalformed = errors.New("acprunner: malformed frame")
	errFrameTooLarge  = errors.New("acprunner: frame exceeds the size limit")
	errPeerNotBridge  = errors.New("acprunner: peer identity is not authorized")
	errNoTerminal     = errors.New("acprunner: connection ended before the turn reached a terminal result")
)

// Identity is the private runner identity and boot generation. A generation
// changes on every runner start; every lease and turn is tagged with it, so a
// restarted runner can never satisfy a stale lease.
type Identity struct {
	RunnerID   string `json:"runnerId"`
	Generation uint64 `json:"generation"`
}

// Error is one typed RPC failure.
type Error struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	Retryable bool   `json:"retryable,omitempty"`
	// Transport marks an error the client synthesized locally after the request
	// may already have reached the runner (write failure, lost response,
	// cancellation or connection loss while awaiting the reply, undecodable
	// reply). Delivery is then undetermined: a non-idempotent call such as
	// turn/start must never be replayed. Errors decoded from a runner error
	// frame leave this false, because the runner rejected the request without
	// performing it.
	//
	// It is never serialized, so a peer cannot claim (or hide) undetermined
	// delivery.
	Transport bool `json:"-"`
}

// DeliveryUndetermined reports whether the request that produced this error may
// still have reached the runner. Only an error with determined non-delivery may
// be replayed by the caller.
func (e *Error) DeliveryUndetermined() bool {
	return e != nil && e.Transport
}

// Error implements error.
func (e *Error) Error() string {
	if e == nil {
		return "<nil>"
	}
	return fmt.Sprintf("acprunner rpc %s: %s", e.Code, e.Message)
}

// frame is one wire envelope.
type frame struct {
	V      int             `json:"v"`
	Kind   string          `json:"kind"`
	ID     uint64          `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *Error          `json:"error,omitempty"`
}

// readFrame reads one length-prefixed frame. A zero or oversized length, a
// truncated body, invalid JSON or an unknown envelope version is a framing
// error: the stream is no longer trustworthy and the caller closes it.
func readFrame(r io.Reader, maxBytes int) (frame, error) {
	var header [4]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return frame{}, err
	}
	size := int(binary.BigEndian.Uint32(header[:]))
	if size <= 0 {
		return frame{}, fmt.Errorf("%w: zero-length frame", errFrameMalformed)
	}
	if maxBytes > 0 && size > maxBytes {
		return frame{}, fmt.Errorf("%w: %d > %d bytes", errFrameTooLarge, size, maxBytes)
	}
	payload := make([]byte, size)
	if _, err := io.ReadFull(r, payload); err != nil {
		return frame{}, fmt.Errorf("%w: truncated frame: %v", errFrameMalformed, err)
	}
	var f frame
	if err := json.Unmarshal(payload, &f); err != nil {
		return frame{}, fmt.Errorf("%w: %v", errFrameMalformed, err)
	}
	if f.V != EnvelopeVersion {
		return frame{}, fmt.Errorf("%w: unsupported envelope version %d", errFrameMalformed, f.V)
	}
	switch f.Kind {
	case frameKindRequest, frameKindResponse, frameKindError, frameKindNotification:
	default:
		return frame{}, fmt.Errorf("%w: unknown frame kind %q", errFrameMalformed, f.Kind)
	}
	return f, nil
}

// writeFrame writes one length-prefixed frame.
func writeFrame(w io.Writer, maxBytes int, f frame) error {
	f.V = EnvelopeVersion
	payload, err := json.Marshal(f)
	if err != nil {
		return fmt.Errorf("acprunner: encode frame: %w", err)
	}
	if maxBytes > 0 && len(payload) > maxBytes {
		return fmt.Errorf("%w: encoded frame %d bytes", errFrameTooLarge, len(payload))
	}
	var header [4]byte
	binary.BigEndian.PutUint32(header[:], uint32(len(payload)))
	if _, err := w.Write(header[:]); err != nil {
		return err
	}
	_, err = w.Write(payload)
	return err
}

// --- server ---------------------------------------------------------------

// ServerConfig is everything the runner RPC server needs. TLS is mandatory and
// must already require and verify client certificates.
type ServerConfig struct {
	Identity         Identity
	BridgeIdentity   string
	SelfHealth       bool
	Profiles         []Profile
	Limits           Limits
	CredentialDir    string
	WorkspaceDir     string
	TLS              *tls.Config
	Logger           *slog.Logger
	Now              func() time.Time
	PermissionPolicy PermissionPolicy
}

// Server is the runner-side RPC endpoint. It owns the credential store, the
// session manager and every connection-scoped turn.
type Server struct {
	cfg     ServerConfig
	log     *slog.Logger
	creds   *CredentialStore
	manager *Manager
	limits  Limits
	tls     *tls.Config

	mu      sync.Mutex
	ln      net.Listener
	conns   map[*serverConn]struct{}
	connSeq uint64
	closed  bool
	wg      sync.WaitGroup
	sweep   chan struct{}

	startedAt time.Time
}

// NewServer validates configuration, opens the credential volume (including
// the crash sweep) and builds the manager.
func NewServer(cfg ServerConfig) (*Server, error) {
	if strings.TrimSpace(cfg.Identity.RunnerID) == "" || cfg.Identity.Generation == 0 {
		return nil, fmt.Errorf("%w: runner identity and generation are required", ErrConfig)
	}
	if strings.TrimSpace(cfg.BridgeIdentity) == "" {
		return nil, fmt.Errorf("%w: bridge identity is required", ErrConfig)
	}
	if len(cfg.Profiles) == 0 {
		return nil, fmt.Errorf("%w: at least one profile is required", ErrConfig)
	}
	if cfg.TLS == nil || len(cfg.TLS.Certificates) == 0 || cfg.TLS.ClientCAs == nil {
		return nil, fmt.Errorf("%w: mutual TLS configuration is required", ErrConfig)
	}
	if cfg.TLS.ClientAuth != tls.RequireAndVerifyClientCert {
		return nil, fmt.Errorf("%w: client certificates must be required and verified", ErrConfig)
	}
	log := cfg.Logger
	if log == nil {
		log = slog.Default()
	}
	now := cfg.Now
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	limits := cfg.Limits.Sanitized()
	creds, err := OpenCredentialStore(cfg.CredentialDir, cfg.Identity.Generation, WithLogger(log), WithClock(now))
	if err != nil {
		return nil, err
	}
	creds.stagedTTL = limits.StageTimeout
	creds.maxLease = limits.LeaseTTL
	manager, err := NewManager(cfg.Identity, cfg.Profiles, creds, cfg.WorkspaceDir, limits,
		WithManagerLogger(log), WithManagerClock(now), WithPermissionPolicy(cfg.PermissionPolicy))
	if err != nil {
		_ = creds.Close()
		return nil, err
	}
	tlsCfg := cfg.TLS.Clone()
	bridgeIdentity := cfg.BridgeIdentity
	runnerIdentity := cfg.Identity.RunnerID
	selfHealth := cfg.SelfHealth
	tlsCfg.VerifyConnection = func(state tls.ConnectionState) error {
		role, err := peerRole(state, bridgeIdentity, runnerIdentity, selfHealth)
		if err != nil {
			return err
		}
		_ = role
		return nil
	}
	s := &Server{
		cfg:       cfg,
		log:       log,
		creds:     creds,
		manager:   manager,
		limits:    limits,
		tls:       tlsCfg,
		conns:     map[*serverConn]struct{}{},
		sweep:     make(chan struct{}),
		startedAt: now(),
	}
	return s, nil
}

// Identity returns the runner identity.
func (s *Server) Identity() Identity { return s.cfg.Identity }

// Manager exposes the session manager (read-only use).
func (s *Server) Manager() *Manager { return s.manager }

// Credentials exposes the credential store (read-only use).
func (s *Server) Credentials() *CredentialStore { return s.creds }

// Serve accepts mutually authenticated connections until the listener is
// closed or Shutdown is called. It starts the credential sweeper.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	if ln == nil {
		return fmt.Errorf("%w: listener is required", ErrConfig)
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = ln.Close()
		return ErrTurnShuttingDown
	}
	s.ln = ln
	s.mu.Unlock()

	s.wg.Add(1)
	go s.sweeper(ctx)

	for {
		raw, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil || s.isClosed() {
				return nil
			}
			return fmt.Errorf("acprunner: accept: %w", err)
		}
		conn, err := s.handshake(ctx, raw)
		if err != nil {
			s.log.Warn("acprunner rejected connection", "error", err)
			_ = raw.Close()
			continue
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.serveConn(ctx, conn)
		}()
	}
}

func (s *Server) handshake(ctx context.Context, raw net.Conn) (*serverConn, error) {
	tlsConn, ok := raw.(*tls.Conn)
	if !ok {
		return nil, fmt.Errorf("%w: connection is not TLS", errPeerNotBridge)
	}
	hsCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := tlsConn.HandshakeContext(hsCtx); err != nil {
		return nil, fmt.Errorf("%w: %v", errPeerNotBridge, err)
	}
	state := tlsConn.ConnectionState()
	role, err := peerRole(state, s.cfg.BridgeIdentity, s.cfg.Identity.RunnerID, s.cfg.SelfHealth)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.connSeq++
	id := s.connSeq
	s.mu.Unlock()
	return &serverConn{srv: s, tls: tlsConn, id: id, role: role}, nil
}

// peerRole resolves the peer identity from its certificate. Only the configured
// bridge (full RPC access) and, when enabled, the runner's own identity
// (health-only, for container readiness) are accepted.
func peerRole(state tls.ConnectionState, bridgeID, runnerID string, selfHealth bool) (string, error) {
	if len(state.PeerCertificates) == 0 {
		return "", fmt.Errorf("%w: no peer certificate", errPeerNotBridge)
	}
	cert := state.PeerCertificates[0]
	if !hasClientAuthUsage(cert) {
		return "", fmt.Errorf("%w: certificate is not valid for client authentication", errPeerNotBridge)
	}
	for _, id := range certIdentities(cert) {
		if id == bridgeID {
			return "bridge", nil
		}
	}
	if selfHealth {
		for _, id := range certIdentities(cert) {
			if id == runnerID {
				return "self", nil
			}
		}
	}
	return "", fmt.Errorf("%w: certificate identity is not authorized", errPeerNotBridge)
}

func hasClientAuthUsage(cert *x509.Certificate) bool {
	if len(cert.ExtKeyUsage) == 0 {
		return true // no EKU constraint: chain validation is sufficient
	}
	for _, usage := range cert.ExtKeyUsage {
		if usage == x509.ExtKeyUsageClientAuth || usage == x509.ExtKeyUsageAny {
			return true
		}
	}
	return false
}

func certIdentities(cert *x509.Certificate) []string {
	ids := make([]string, 0, 3)
	if cert.Subject.CommonName != "" {
		ids = append(ids, cert.Subject.CommonName)
	}
	ids = append(ids, cert.DNSNames...)
	for _, uri := range cert.URIs {
		ids = append(ids, uri.String())
		if uri.Host != "" {
			ids = append(ids, uri.Host)
		}
	}
	return ids
}

func (s *Server) serveConn(ctx context.Context, conn *serverConn) {
	// Every request dispatched on this connection derives from connCtx, so a
	// closed connection aborts in-flight probes and turn startup immediately.
	connCtx, cancelConn := context.WithCancel(ctx)
	defer func() {
		cancelConn()
		conn.markClosed()
		_ = conn.tls.Close()
		done := make(chan struct{})
		go func() {
			conn.dispatchWG.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(s.limits.CancelGrace + s.limits.KillTimeout):
		}
		cancelCtx, cancel := context.WithTimeout(context.Background(), s.limits.CancelGrace+s.limits.KillTimeout)
		defer cancel()
		cancelled := s.manager.CancelConn(cancelCtx, conn.id)
		if len(cancelled) > 0 {
			s.log.Info("acprunner connection closed; cancelled its turns", "conn", conn.id, "turns", len(cancelled))
		}
		s.mu.Lock()
		delete(s.conns, conn)
		s.mu.Unlock()
	}()
	s.mu.Lock()
	s.conns[conn] = struct{}{}
	s.mu.Unlock()

	for {
		f, err := readFrame(conn.tls, s.limits.MaxFrameBytes)
		if err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) {
				return
			}
			if ctx.Err() != nil {
				return
			}
			// Framing errors make the stream unusable: report and close.
			_ = conn.sendError(0, &Error{Code: CodeMalformed, Message: err.Error()})
			s.log.Warn("acprunner closing connection after framing error", "conn", conn.id, "error", err)
			return
		}
		switch f.Kind {
		case frameKindRequest:
			if f.ID == 0 || f.Method == "" {
				_ = conn.sendError(f.ID, &Error{Code: CodeMalformed, Message: "request id and method are required"})
				return
			}
			if !conn.claimRequest(f.ID) {
				_ = conn.sendError(f.ID, &Error{Code: CodeConflict, Message: "request id is already in flight"})
				return
			}
			conn.dispatchWG.Add(1)
			go func(f frame) {
				defer conn.dispatchWG.Done()
				defer conn.releaseRequest(f.ID)
				s.dispatch(connCtx, conn, f)
			}(f)
		case frameKindResponse, frameKindError, frameKindNotification:
			// The bridge never answers runner requests and never sends
			// notifications: that is an unauthorized direction.
			_ = conn.sendError(f.ID, &Error{Code: CodeUnauthorized, Message: "peer sent a frame the bridge may not send"})
			return
		}
	}
}

func (s *Server) dispatch(ctx context.Context, conn *serverConn, f frame) {
	var (
		result any
		err    error
	)
	switch f.Method {
	case MethodHealth:
		health := Health{
			OK:              true,
			ProtocolVersion: ProtocolVersion,
			RunnerID:        s.cfg.Identity.RunnerID,
			Generation:      s.cfg.Identity.Generation,
			ActiveTurns:     s.manager.ActiveTurns(),
			Profiles:        len(s.manager.Profiles()),
			StartedAt:       s.startedAt,
			UptimeSeconds:   int(time.Since(s.startedAt).Seconds()),
		}
		if conn.role != "bridge" {
			health.ActiveTurns = 0
			health.Profiles = 0
		}
		result = health
	case MethodInitialize:
		result, err = s.handleInitialize(conn, f.Params)
	case MethodProfiles:
		if err = s.requireBridge(conn); err == nil {
			result = ProfilesResponse{Profiles: s.manager.Profiles()}
		}
	case MethodCredentialStage:
		result, err = s.handleStage(conn, f.Params)
	case MethodCredentialBind:
		result, err = s.handleBind(conn, f.Params)
	case MethodCredentialRevoke:
		result, err = s.handleRevoke(ctx, conn, f.Params)
	case MethodCredentialRetire:
		result, err = s.handleRetire(ctx, conn, f.Params)
	case MethodCredentialStatus:
		result, err = s.handleStatus(conn, f.Params)
	case MethodCredentialReconcile:
		result, err = s.handleReconcile(ctx, conn, f.Params)
	case MethodProbe:
		result, err = s.handleProbe(ctx, conn, f.Params)
	case MethodTurnStart:
		err = s.handleTurnStart(ctx, conn, f)
		if err == nil {
			return
		}
	case MethodTurnCancel:
		result, err = s.handleTurnCancel(ctx, conn, f.Params)
	case MethodShutdown:
		if err = s.requireBridge(conn); err == nil {
			result = ShutdownResponse{Accepted: true}
			if sendErr := conn.sendResult(f.ID, result); sendErr != nil {
				conn.fail(sendErr)
				return
			}
			go func() {
				shutdownCtx, cancel := context.WithTimeout(context.Background(), s.limits.ShutdownGrace+s.limits.KillTimeout)
				defer cancel()
				_ = s.Shutdown(shutdownCtx)
			}()
			return
		}
	default:
		err = &Error{Code: CodeUnknownMethod, Message: "unknown method " + f.Method}
	}
	if err != nil {
		if sendErr := conn.sendError(f.ID, errorToRPC(err)); sendErr != nil {
			conn.fail(sendErr)
		}
		return
	}
	if sendErr := conn.sendResult(f.ID, result); sendErr != nil {
		conn.fail(sendErr)
	}
}

func (s *Server) handleInitialize(conn *serverConn, raw json.RawMessage) (any, error) {
	var req InitializeRequest
	if err := decodeParams(raw, &req); err != nil {
		return nil, err
	}
	if req.ProtocolVersion != ProtocolVersion {
		return nil, &Error{Code: CodeUnsupportedProtocolVersion,
			Message: fmt.Sprintf("runner protocol %d, bridge requested %d", ProtocolVersion, req.ProtocolVersion)}
	}
	if strings.TrimSpace(req.BridgeID) == "" {
		return nil, &Error{Code: CodeInvalidParams, Message: "bridgeId is required"}
	}
	if req.BridgeID != s.cfg.BridgeIdentity {
		return nil, &Error{Code: CodeUnauthorized, Message: "bridgeId does not match the configured bridge identity"}
	}
	challenge, err := credentialStoreChallenge(conn.tls)
	if err != nil {
		return nil, fmt.Errorf("acprunner: derive credential store challenge: %w", err)
	}
	conn.mu.Lock()
	conn.maxFrameBytes = s.limits.MaxFrameBytes
	if req.MaxFrameBytes > 0 && req.MaxFrameBytes < conn.maxFrameBytes {
		conn.maxFrameBytes = req.MaxFrameBytes
	}
	conn.mu.Unlock()
	conn.mu.Lock()
	conn.initialized = true
	conn.mu.Unlock()
	var profiles []ProfileInfo
	if conn.role == "bridge" {
		profiles = s.manager.Profiles()
	}
	return InitializeResponse{
		ProtocolVersion:      ProtocolVersion,
		Runner:               s.cfg.Identity,
		RunnerVersion:        RunnerVersion,
		Profiles:             profiles,
		CredentialDirOK:      true,
		CredentialStoreID:    s.creds.ID(),
		CredentialStoreProof: ed25519.Sign(s.creds.identityKey, challenge),
		ScopedRevocation:     true,
		StartedAt:            s.startedAt,
		Limits:               s.limits,
	}, nil
}

func (s *Server) requireBridge(conn *serverConn) error {
	conn.mu.Lock()
	initialized := conn.initialized
	conn.mu.Unlock()
	if conn.role != "bridge" {
		return &Error{Code: CodeUnauthorized, Message: "this identity may only call runner/health"}
	}
	if !initialized {
		return &Error{Code: CodeUnauthorized, Message: "runner/initialize must complete first"}
	}
	return nil
}

func (s *Server) handleStage(conn *serverConn, raw json.RawMessage) (any, error) {
	if err := s.requireBridge(conn); err != nil {
		return nil, err
	}
	var req StageRequest
	if err := decodeParams(raw, &req); err != nil {
		return nil, err
	}
	profile, ok := s.manager.Profile(req.ProfileID)
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrTurnProfile, req.ProfileID)
	}
	if len(profile.AuthMethods) == 0 {
		return nil, fmt.Errorf("%w: profile %q declares no supported authentication method", ErrUnsupportedAuth, profile.ID)
	}
	if req.AuthMethod == "" {
		req.AuthMethod = profile.AuthMethods[0]
	}
	if !contains(profile.AuthMethods, req.AuthMethod) {
		return nil, fmt.Errorf("%w: profile %q supports %v", ErrUnsupportedAuth, profile.ID, profile.AuthMethods)
	}
	info, err := s.creds.Stage(req)
	if err != nil {
		return nil, err
	}
	return StageResponse{Credential: info}, nil
}

func (s *Server) handleBind(conn *serverConn, raw json.RawMessage) (any, error) {
	if err := s.requireBridge(conn); err != nil {
		return nil, err
	}
	var req BindRequest
	if err := decodeParams(raw, &req); err != nil {
		return nil, err
	}
	info, err := s.creds.Bind(req)
	if err != nil {
		return nil, err
	}
	return BindResponse{Credential: info}, nil
}

func (s *Server) handleRevoke(ctx context.Context, conn *serverConn, raw json.RawMessage) (any, error) {
	if err := s.requireBridge(conn); err != nil {
		return nil, err
	}
	var req RevokeRequest
	if err := decodeParams(raw, &req); err != nil {
		return nil, err
	}
	res, revokeErr := s.creds.Revoke(req)
	if revokeErr != nil && len(res.CancelledLeases) == 0 {
		return nil, revokeErr
	}
	cancelCtx, cancel := context.WithTimeout(ctx, s.limits.CancelGrace+s.limits.KillTimeout)
	defer cancel()
	cancelled, cancelErr := s.manager.CancelLeases(cancelCtx, res.CancelledLeases)
	if cancelErr != nil || revokeErr != nil {
		return nil, errors.Join(revokeErr, cancelErr)
	}
	return RevokeResponse{
		Info:           res.Info,
		CancelledTurns: cancelled,
		AlreadyRevoked: res.AlreadyRevoked,
		InstanceKnown:  res.InstanceProvided,
	}, nil
}

// handleRetire drains one superseded credential version. Cancelling is
// limited to the probe leases released when a staged predecessor is
// revoked; live turn leases drain on their own.
func (s *Server) handleRetire(ctx context.Context, conn *serverConn, raw json.RawMessage) (any, error) {
	if err := s.requireBridge(conn); err != nil {
		return nil, err
	}
	var req RetireRequest
	if err := decodeParams(raw, &req); err != nil {
		return nil, err
	}
	res, retireErr := s.creds.Retire(req)
	if retireErr != nil && len(res.CancelledLeases) == 0 {
		return nil, retireErr
	}
	cancelCtx, cancel := context.WithTimeout(ctx, s.limits.CancelGrace+s.limits.KillTimeout)
	defer cancel()
	cancelled, cancelErr := s.manager.CancelLeases(cancelCtx, res.CancelledLeases)
	if cancelErr != nil || retireErr != nil {
		return nil, errors.Join(retireErr, cancelErr)
	}
	return RetireResponse{RetireResult: res, CancelledTurns: cancelled}, nil
}

func (s *Server) handleStatus(conn *serverConn, raw json.RawMessage) (any, error) {
	if err := s.requireBridge(conn); err != nil {
		return nil, err
	}
	var req StatusRequest
	if err := decodeParams(raw, &req); err != nil {
		return nil, err
	}
	if req.InstanceID == "" {
		return StatusResponse{Instances: s.creds.StatusAll()}, nil
	}
	status, err := s.creds.Status(req.InstanceID)
	if err != nil {
		return nil, err
	}
	return StatusResponse{Instances: []CredentialStatus{status}}, nil
}

func (s *Server) handleReconcile(ctx context.Context, conn *serverConn, raw json.RawMessage) (any, error) {
	if err := s.requireBridge(conn); err != nil {
		return nil, err
	}
	var req ReconcileRequest
	if err := decodeParams(raw, &req); err != nil {
		return nil, err
	}
	res, reconcileErr := s.creds.Reconcile(req)
	cancelCtx, cancel := context.WithTimeout(ctx, s.limits.CancelGrace+s.limits.KillTimeout)
	defer cancel()
	cancelled, cancelErr := s.manager.CancelLeases(cancelCtx, res.ExpiredLeases)
	if cancelErr != nil || reconcileErr != nil {
		return nil, errors.Join(reconcileErr, cancelErr)
	}
	return ReconcileResponse{ReconcileResult: res, CancelledTurns: cancelled}, nil
}

func (s *Server) handleProbe(ctx context.Context, conn *serverConn, raw json.RawMessage) (any, error) {
	if err := s.requireBridge(conn); err != nil {
		return nil, err
	}
	var req ProbeRequest
	if err := decodeParams(raw, &req); err != nil {
		return nil, err
	}
	probeCtx, cancel := context.WithTimeout(ctx, s.limits.StartupTimeout+s.limits.TurnTimeout)
	defer cancel()
	res, err := s.manager.Probe(probeCtx, conn.id, req)
	if err != nil {
		return nil, err
	}
	return res, nil
}

func (s *Server) handleTurnStart(ctx context.Context, conn *serverConn, f frame) error {
	if err := s.requireBridge(conn); err != nil {
		return err
	}
	var req TurnRequest
	if err := decodeParams(f.Params, &req); err != nil {
		return err
	}
	sink := &connSink{conn: conn}
	start, err := s.manager.StartTurn(ctx, conn.id, req, sink)
	if err != nil {
		return err
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	if err := conn.sendResult(f.ID, start); err != nil {
		conn.fail(err)
		return err
	}
	sink.ready = true
	for _, n := range sink.pending {
		if err := conn.notify(n.method, n.payload); err != nil {
			conn.fail(err)
			return err
		}
	}
	sink.pending = nil
	return nil
}

func (s *Server) handleTurnCancel(ctx context.Context, conn *serverConn, raw json.RawMessage) (any, error) {
	if err := s.requireBridge(conn); err != nil {
		return nil, err
	}
	var req CancelTurnRequest
	if err := decodeParams(raw, &req); err != nil {
		return nil, err
	}
	cancelCtx, cancel := context.WithTimeout(ctx, s.limits.CancelGrace+s.limits.KillTimeout)
	defer cancel()
	s.manager.mu.Lock()
	t := s.manager.turns[req.TurnID]
	s.manager.mu.Unlock()
	if t == nil || t.connID != conn.id || (req.LeaseID == "" || req.LeaseID != t.lease.ID || req.Generation != t.lease.Generation) {
		return CancelResult{TurnID: req.TurnID}, nil
	}
	return s.manager.cancelAttempt(cancelCtx, t)
}

// Shutdown stops the listener, cancels live turns, waits for cleanup and closes
// the credential volume.
func (s *Server) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	ln := s.ln
	conns := make([]*serverConn, 0, len(s.conns))
	for c := range s.conns {
		conns = append(conns, c)
	}
	s.mu.Unlock()
	close(s.sweep)
	if ln != nil {
		_ = ln.Close()
	}
	for _, c := range conns {
		_ = c.tls.Close()
	}
	managerErr := s.manager.Shutdown(ctx)
	if managerErr == nil {
		_ = s.creds.Close()
	} else {
		go func() { s.manager.wg.Wait(); _ = s.creds.Close() }()
	}
	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
		if managerErr == nil {
			managerErr = ctx.Err()
		}
	}
	return managerErr
}

func (s *Server) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

func (s *Server) sweeper(ctx context.Context) {
	defer s.wg.Done()
	interval := min(30*time.Second, s.limits.StageTimeout, s.limits.LeaseTTL)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.sweep:
			return
		case <-ticker.C:
			expired := s.creds.Sweep()
			if len(expired) == 0 {
				continue
			}
			cancelCtx, cancel := context.WithTimeout(context.Background(), s.limits.CancelGrace+s.limits.KillTimeout)
			cancelled, err := s.manager.CancelLeases(cancelCtx, expired)
			if err != nil {
				s.log.Warn("acprunner expired lease cancellation failed", "error", err)
			}
			cancel()
			s.log.Warn("acprunner expired credential leases", "leases", len(expired), "cancelledTurns", len(cancelled))
		}
	}
}

// --- server connection ----------------------------------------------------

type serverConn struct {
	srv           *Server
	tls           *tls.Conn
	id            uint64
	role          string
	maxFrameBytes int

	dispatchWG sync.WaitGroup

	mu          sync.Mutex
	writeMu     sync.Mutex
	initialized bool
	closed      bool
	inflight    map[uint64]bool
}

func (c *serverConn) claimRequest(id uint64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return false
	}
	if c.inflight == nil {
		c.inflight = map[uint64]bool{}
	}
	if c.inflight[id] {
		return false
	}
	c.inflight[id] = true
	return true
}

func (c *serverConn) releaseRequest(id uint64) {
	c.mu.Lock()
	delete(c.inflight, id)
	c.mu.Unlock()
}

func (c *serverConn) markClosed() {
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
}

// fail makes a framing or write failure visible to the read loop and all
// in-flight requests. A stream that cannot deliver its response is unusable.
func (c *serverConn) fail(err error) {
	c.markClosed()
	_ = c.tls.Close()
	c.srv.log.Warn("acprunner closing connection after response write failure", "conn", c.id, "error", err)
}

func (c *serverConn) sendResult(id uint64, result any) error {
	payload, err := json.Marshal(result)
	if err != nil {
		return c.sendError(id, &Error{Code: CodeInternal, Message: err.Error()})
	}
	return c.write(frame{Kind: frameKindResponse, ID: id, Result: payload})
}

func (c *serverConn) sendError(id uint64, rpcErr *Error) error {
	return c.write(frame{Kind: frameKindError, ID: id, Error: rpcErr})
}

func (c *serverConn) notify(method string, payload any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	return c.write(frame{Kind: frameKindNotification, Method: method, Params: raw})
}

func (c *serverConn) write(f frame) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	c.mu.Lock()
	closed := c.closed
	c.mu.Unlock()
	if closed {
		return net.ErrClosed
	}
	if err := c.tls.SetWriteDeadline(time.Now().Add(c.srv.limits.StartupTimeout)); err != nil {
		return err
	}
	maxFrameBytes := c.srv.limits.MaxFrameBytes
	c.mu.Lock()
	if c.maxFrameBytes > 0 {
		maxFrameBytes = c.maxFrameBytes
	}
	c.mu.Unlock()
	return writeFrame(c.tls, maxFrameBytes, f)
}

// connSink is the turn update sink for one connection. A write failure (closed
// connection) is reported to the manager, which cancels the turn.
type notification struct {
	method  string
	payload any
}
type connSink struct {
	conn    *serverConn
	mu      sync.Mutex
	ready   bool
	pending []notification
}

func (s *connSink) send(method string, v any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.ready {
		s.pending = append(s.pending, notification{method, v})
		return nil
	}
	if err := s.conn.notify(method, v); err != nil {
		// A client waiting for a terminal must never be left on an open
		// connection after an oversized/malformed notification cannot be sent.
		s.conn.fail(err)
		return err
	}
	return nil
}
func (s *connSink) Update(u TurnUpdate) error   { return s.send(NotifyTurnUpdate, u) }
func (s *connSink) Terminal(r TurnResult) error { return s.send(NotifyTurnTerminal, r) }

// --- wire request/response types ------------------------------------------

// InitializeRequest opens the contract. The bridge identity is repeated inside
// the encrypted channel so a mis-issued certificate cannot impersonate it.
// The TLS exporter is specific to this connection. Signing it proves the
// peer holds the durable store key without adding fields to the v1 request.
const storeProofExporterLabel = "EXPORTER-providerbridge-acp-credential-store"

func credentialStoreChallenge(conn *tls.Conn) ([]byte, error) {
	state := conn.ConnectionState()
	return state.ExportKeyingMaterial(storeProofExporterLabel, nil, 32)
}

type InitializeRequest struct {
	ProtocolVersion int    `json:"protocolVersion"`
	BridgeID        string `json:"bridgeId"`
	MaxFrameBytes   int    `json:"maxFrameBytes,omitempty"`
}

// InitializeResponse is the runner's contract acceptance.
type InitializeResponse struct {
	ProtocolVersion      int           `json:"protocolVersion"`
	Runner               Identity      `json:"runner"`
	RunnerVersion        string        `json:"runnerVersion"`
	Profiles             []ProfileInfo `json:"profiles"`
	CredentialDirOK      bool          `json:"credentialDirOk"`
	CredentialStoreID    string        `json:"credentialStoreId,omitempty"`
	CredentialStoreProof []byte        `json:"credentialStoreProof,omitempty"`
	ScopedRevocation     bool          `json:"scopedRevocation,omitempty"`
	StartedAt            time.Time     `json:"startedAt"`
	Limits               Limits        `json:"limits"`
}

// Health is the readiness and liveness view. It carries no secrets.
type Health struct {
	OK              bool      `json:"ok"`
	ProtocolVersion int       `json:"protocolVersion"`
	RunnerID        string    `json:"runnerId"`
	Generation      uint64    `json:"generation"`
	ActiveTurns     int       `json:"activeTurns"`
	Profiles        int       `json:"profiles"`
	StartedAt       time.Time `json:"startedAt"`
	UptimeSeconds   int       `json:"uptimeSeconds"`
}

// ProfilesResponse is the installed-profile inventory.
type ProfilesResponse struct {
	Profiles []ProfileInfo `json:"profiles"`
}

// StageResponse acknowledges a write-only secret stage.
type StageResponse struct {
	Credential CredentialInfo `json:"credential"`
}

// BindResponse acknowledges a bind.
type BindResponse struct {
	Credential CredentialInfo `json:"credential"`
}

// RevokeResponse reports revocation and exactly which turns were cancelled.
type RevokeResponse struct {
	Info           []CredentialInfo `json:"info"`
	CancelledTurns []string         `json:"cancelledTurns"`
	AlreadyRevoked bool             `json:"alreadyRevoked"`
	InstanceKnown  bool             `json:"instanceKnown"`
}

// RetireResponse wraps the retire result with the probe turns cancelled
// when a staged predecessor was revoked.
type RetireResponse struct {
	RetireResult
	CancelledTurns []string `json:"cancelledTurns,omitempty"`
}

// StatusRequest names one instance or asks for all.
type StatusRequest struct {
	InstanceID string `json:"instanceId,omitempty"`
}

// StatusResponse is the redacted credential status.
type StatusResponse struct {
	Instances []CredentialStatus `json:"instances"`
}

// ReconcileResponse wraps the reconciliation result.
type ReconcileResponse struct {
	ReconcileResult
	CancelledTurns []string `json:"cancelledTurns,omitempty"`
}

// CancelTurnRequest names the turn to cancel.
type CancelTurnRequest struct {
	LeaseID    string `json:"leaseId,omitempty"`
	Generation uint64 `json:"runnerGeneration,omitempty"`
	TurnID     string `json:"turnId"`
}

// ShutdownResponse acknowledges a requested shutdown.
type ShutdownResponse struct {
	Accepted bool `json:"accepted"`
}

// ProbeRequest discovers the exact options of one profile. A probe with an
// empty Prompt creates a disposable session only; a non-empty Prompt performs
// one real generation for an authentication test. StageID probes the staged
// (not yet bound) credential written by the management flow, so rotation can
// verify a replacement key before the graph commits it.
type ProbeRequest struct {
	InstanceID        string        `json:"instanceId"`
	ProfileID         string        `json:"profileId"`
	CredentialVersion uint64        `json:"credentialVersion,omitempty"`
	StageID           string        `json:"stageId,omitempty"`
	ModelOption       string        `json:"modelOption,omitempty"`
	Prompt            string        `json:"prompt,omitempty"`
	MCP               []string      `json:"mcp,omitempty"`
	PermissionMode    string        `json:"permissionMode,omitempty"`
	Images            []PromptImage `json:"images,omitempty"`
}

// ModelOption is one advertised model value.
type ModelOption struct {
	Value   string `json:"value"`
	Name    string `json:"name,omitempty"`
	Default bool   `json:"default"`
}

// ProbeResult is the capability probe answer. No upstream model identity is
// claimed here: that needs wire-level evidence.
type ProbeResult struct {
	StageProtected     bool          `json:"stageProtected,omitempty"`
	ProfileID          string        `json:"profileId"`
	InstanceID         string        `json:"instanceId"`
	CredentialVersion  uint64        `json:"credentialVersion,omitempty"`
	AgentVersion       string        `json:"agentVersion,omitempty"`
	ACPProtocolVersion int           `json:"acpProtocolVersion"`
	MCPHTTP            bool          `json:"mcpHttp"`
	MCPSse             bool          `json:"mcpSse"`
	AuthMethods        []string      `json:"authMethods"`
	ModelConfigID      string        `json:"modelConfigId"`
	ModelOptions       []ModelOption `json:"modelOptions"`
	CurrentModelOption string        `json:"currentModelOption,omitempty"`
	AppliedModelOption string        `json:"appliedModelOption,omitempty"`
	NegotiatedMCP      []string      `json:"negotiatedMcp,omitempty"`
	Prompt             *ProbePrompt  `json:"prompt,omitempty"`
}

// ProbePrompt is the optional authentication-test generation.
type ProbePrompt struct {
	Outcome    string     `json:"outcome"`
	StopReason string     `json:"stopReason,omitempty"`
	Usage      *TurnUsage `json:"usage,omitempty"`
	Error      *TurnError `json:"error,omitempty"`
}

// --- client ---------------------------------------------------------------

// DialConfig configures the gateway side of the runner RPC.
type DialConfig struct {
	Address       string
	TLS           *tls.Config
	BridgeID      string
	RunnerID      string
	MaxFrameBytes int
	// These ceilings bound runner-advertised startup and cleanup waits. Zero
	// selects the client maximum; runner values are clamped to the ceiling.
	MaxStartupTimeout time.Duration
	MaxCancelGrace    time.Duration
	MaxKillTimeout    time.Duration
	Logger            *slog.Logger
}

const (
	maxClientStartupTimeout = 5 * time.Minute
	maxClientCancelGrace    = 2 * time.Minute
	maxClientKillTimeout    = time.Minute
)

// Client is the gateway-side runner connection. Story 3C uses it for
// enrollment, probe, discovery, rotation and revocation; story 4C uses it for
// turns.
type Client struct {
	cfg        DialConfig
	log        *slog.Logger
	conn       *tls.Conn
	limits     Limits
	hand       InitializeResponse
	frameLimit atomic.Int64

	mu        sync.Mutex
	nextID    uint64
	pending   map[uint64]chan frame
	turns     map[string]*TurnStream
	closed    bool
	closeOnce sync.Once
	done      chan struct{}
	readErr   error

	writeMu sync.Mutex
}

// Dial connects and performs the versioned handshake. The runner certificate
// identity must match RunnerID; the handshake runner ID and generation must
// agree with it.
func Dial(ctx context.Context, cfg DialConfig) (*Client, error) {
	if strings.TrimSpace(cfg.Address) == "" {
		return nil, fmt.Errorf("%w: runner address is required", ErrConfig)
	}
	if cfg.TLS == nil {
		return nil, fmt.Errorf("%w: client TLS configuration is required", ErrConfig)
	}
	log := cfg.Logger
	if log == nil {
		log = slog.Default()
	}
	tlsCfg := cfg.TLS.Clone()
	if tlsCfg.ServerName == "" && cfg.RunnerID != "" {
		tlsCfg.ServerName = cfg.RunnerID
	}
	dialer := &tls.Dialer{Config: tlsCfg}
	raw, err := dialer.DialContext(ctx, "tcp", cfg.Address)
	if err != nil {
		return nil, fmt.Errorf("acprunner: dial %s: %w", cfg.Address, err)
	}
	conn, ok := raw.(*tls.Conn)
	if !ok {
		_ = raw.Close()
		return nil, fmt.Errorf("%w: connection is not TLS", errPeerNotBridge)
	}
	if cfg.RunnerID != "" {
		cert := conn.ConnectionState().PeerCertificates
		if len(cert) == 0 {
			_ = conn.Close()
			return nil, fmt.Errorf("%w: runner presented no certificate", errPeerNotBridge)
		}
		matched := false
		for _, id := range certIdentities(cert[0]) {
			if id == cfg.RunnerID {
				matched = true
				break
			}
		}
		if !matched {
			_ = conn.Close()
			return nil, fmt.Errorf("%w: runner certificate does not match %q", errPeerNotBridge, cfg.RunnerID)
		}
	}
	limits := clientLimits(cfg)
	c := &Client{
		cfg:     cfg,
		log:     log,
		conn:    conn,
		limits:  limits,
		pending: map[uint64]chan frame{},
		turns:   map[string]*TurnStream{},
		done:    make(chan struct{}),
	}
	c.frameLimit.Store(int64(limits.MaxFrameBytes))
	go c.readLoop()
	initCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var hand InitializeResponse
	if err := c.call(initCtx, MethodInitialize, InitializeRequest{ProtocolVersion: ProtocolVersion, BridgeID: cfg.BridgeID, MaxFrameBytes: limits.MaxFrameBytes}, &hand); err != nil {
		_ = c.Close()
		return nil, err
	}
	if hand.ProtocolVersion != ProtocolVersion {
		_ = c.Close()
		return nil, &Error{Code: CodeUnsupportedProtocolVersion, Message: fmt.Sprintf("runner protocol %d", hand.ProtocolVersion)}
	}
	if cfg.RunnerID != "" && hand.Runner.RunnerID != cfg.RunnerID {
		_ = c.Close()
		return nil, &Error{Code: CodeUnauthorized, Message: "handshake runner id does not match the expected runner"}
	}
	if hand.Runner.Generation == 0 {
		_ = c.Close()
		return nil, &Error{Code: CodeUnavailable, Message: "runner reported no generation"}
	}
	if hand.ScopedRevocation {
		challenge, challengeErr := credentialStoreChallenge(conn)
		key, keyErr := base64.RawURLEncoding.DecodeString(hand.CredentialStoreID)
		if challengeErr != nil || keyErr != nil || len(key) != ed25519.PublicKeySize ||
			!ed25519.Verify(ed25519.PublicKey(key), challenge, hand.CredentialStoreProof) {
			_ = c.Close()
			return nil, &Error{Code: CodeUnauthorized, Message: "runner credential store proof did not verify"}
		}
	}

	c.limits = clampClientLimits(hand.Limits, limits)
	c.hand = hand
	c.hand.Limits = c.limits
	c.frameLimit.Store(int64(c.limits.MaxFrameBytes))
	return c, nil
}

func clientLimits(cfg DialConfig) Limits {
	ceiling := func(value, fallback, hardMax time.Duration) time.Duration {
		if value <= 0 {
			value = fallback
		}
		return min(value, hardMax)
	}
	return Limits{
		MaxFrameBytes:  cfg.MaxFrameBytes,
		StartupTimeout: ceiling(cfg.MaxStartupTimeout, maxClientStartupTimeout, maxClientStartupTimeout),
		CancelGrace:    ceiling(cfg.MaxCancelGrace, maxClientCancelGrace, maxClientCancelGrace),
		KillTimeout:    ceiling(cfg.MaxKillTimeout, maxClientKillTimeout, maxClientKillTimeout),
	}.Sanitized()
}

func clampClientLimits(remote, local Limits) Limits {
	remote = remote.Sanitized()
	local = local.Sanitized()
	clampDuration := func(value, ceiling time.Duration) time.Duration {
		if value > ceiling {
			return ceiling
		}
		return value
	}
	remote.StartupTimeout = clampDuration(remote.StartupTimeout, local.StartupTimeout)
	remote.TurnTimeout = clampDuration(remote.TurnTimeout, local.TurnTimeout)
	remote.CancelGrace = clampDuration(remote.CancelGrace, local.CancelGrace)
	remote.KillTimeout = clampDuration(remote.KillTimeout, local.KillTimeout)
	remote.PermissionTimeout = clampDuration(remote.PermissionTimeout, local.PermissionTimeout)
	remote.ShutdownGrace = clampDuration(remote.ShutdownGrace, local.ShutdownGrace)
	remote.StageTimeout = clampDuration(remote.StageTimeout, local.StageTimeout)
	remote.LeaseTTL = clampDuration(remote.LeaseTTL, local.LeaseTTL)
	if remote.MaxFrameBytes > local.MaxFrameBytes {
		remote.MaxFrameBytes = local.MaxFrameBytes
	}
	if remote.MaxUpdates > local.MaxUpdates {
		remote.MaxUpdates = local.MaxUpdates
	}
	if remote.MaxDiagnostic > local.MaxDiagnostic {
		remote.MaxDiagnostic = local.MaxDiagnostic
	}
	if remote.MaxConcurrent > local.MaxConcurrent {
		remote.MaxConcurrent = local.MaxConcurrent
	}
	if remote.MaxPromptBytes > local.MaxPromptBytes {
		remote.MaxPromptBytes = local.MaxPromptBytes
	}
	return remote
}

// Handshake returns the runner identity and inventory from initialize.
func (c *Client) Handshake() InitializeResponse { return c.hand }

// TrustAnchorPEM returns the trust anchor from the authenticated TLS session.
// Persisting it lets recovery use the original trust even after CA-file edits.
func (c *Client) TrustAnchorPEM() string {
	chains := c.conn.ConnectionState().VerifiedChains
	if len(chains) == 0 || len(chains[0]) == 0 {
		return ""
	}
	chain := chains[0]
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: chain[len(chain)-1].Raw}))
}

// Generation returns the runner generation bound to this connection.
func (c *Client) Generation() uint64 { return c.hand.Runner.Generation }

// Health asks for the runner's readiness view.
func (c *Client) Health(ctx context.Context) (Health, error) {
	var out Health
	err := c.call(ctx, MethodHealth, struct{}{}, &out)
	return out, err
}

// Profiles lists installed profiles.
func (c *Client) Profiles(ctx context.Context) ([]ProfileInfo, error) {
	var out ProfilesResponse
	if err := c.call(ctx, MethodProfiles, struct{}{}, &out); err != nil {
		return nil, err
	}
	return out.Profiles, nil
}

// Stage writes a write-only secret at the runner. Nothing is bound yet.
func (c *Client) Stage(ctx context.Context, req StageRequest) (CredentialInfo, error) {
	var out StageResponse
	if err := c.call(ctx, MethodCredentialStage, req, &out); err != nil {
		return CredentialInfo{}, err
	}
	return out.Credential, nil
}

// Bind activates a staged version after the gateway committed the graph.
func (c *Client) Bind(ctx context.Context, req BindRequest) (CredentialInfo, error) {
	var out BindResponse
	if err := c.call(ctx, MethodCredentialBind, req, &out); err != nil {
		return CredentialInfo{}, err
	}
	return out.Credential, nil
}

// Revoke revokes a credential version and cancels exactly its live turns.
func (c *Client) Revoke(ctx context.Context, req RevokeRequest) (RevokeResponse, error) {
	if req.MatchGraphRevision && !c.hand.ScopedRevocation {
		return RevokeResponse{}, &Error{Code: CodeUnavailable, Message: "runner lacks scoped credential revocation"}
	}
	var out RevokeResponse
	err := c.call(ctx, MethodCredentialRevoke, req, &out)
	return out, err
}

// Retire drains one superseded credential version at this verified store.
// Scoped recovery requires the store-proof-capable runner; a legacy runner
// is refused before the request is sent so recovery can distinguish an
// unsupported peer from a failed drain.
func (c *Client) Retire(ctx context.Context, req RetireRequest) (RetireResponse, error) {
	if req.MatchGraphRevision && !c.hand.ScopedRevocation {
		return RetireResponse{}, &Error{Code: CodeUnavailable, Message: "runner lacks scoped credential lifecycle support"}
	}
	var out RetireResponse
	err := c.call(ctx, MethodCredentialRetire, req, &out)
	return out, err
}

// Status reports credential status for one instance (or all when empty).
func (c *Client) Status(ctx context.Context, instanceID string) ([]CredentialStatus, error) {
	var out StatusResponse
	if err := c.call(ctx, MethodCredentialStatus, StatusRequest{InstanceID: instanceID}, &out); err != nil {
		return nil, err
	}
	return out.Instances, nil
}

// Reconcile compares the runner store with the durable graph references.
func (c *Client) Reconcile(ctx context.Context, req ReconcileRequest) (ReconcileResponse, error) {
	var out ReconcileResponse
	err := c.call(ctx, MethodCredentialReconcile, req, &out)
	return out, err
}

// Probe discovers exact options (and optionally performs one generation).
func (c *Client) Probe(ctx context.Context, req ProbeRequest) (ProbeResult, error) {
	var out ProbeResult
	err := c.call(ctx, MethodProbe, req, &out)
	return out, err
}

// StartTurn opens a turn stream. The request is sent exactly once: the
// transport never retries turn start.
func (c *Client) StartTurn(ctx context.Context, req TurnRequest) (*TurnStream, error) {
	if err := ctx.Err(); err != nil {
		return nil, &Error{Code: CodeCanceled, Message: err.Error()}
	}
	stream := newTurnStream(c, req.TurnID)
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, net.ErrClosed
	}
	if len(c.turns) >= 1024 {
		c.mu.Unlock()
		return nil, ErrTurnLimit
	}
	if _, dup := c.turns[req.TurnID]; dup {
		c.mu.Unlock()
		return nil, ErrTurnDuplicate
	}
	c.turns[req.TurnID] = stream
	c.mu.Unlock()

	var start TurnStart
	response := make(chan error, 1)
	go func() { response <- c.call(context.Background(), MethodTurnStart, req, &start) }()
	forget := func() {
		c.mu.Lock()
		if c.turns[req.TurnID] == stream {
			delete(c.turns, req.TurnID)
		}
		c.mu.Unlock()
	}
	select {
	case err := <-response:
		if err != nil {
			forget()
			return nil, err
		}
	case <-ctx.Done():
		stream.mu.Lock()
		stream.abandoned = true
		stream.mu.Unlock()
		go func() {
			ackTimeout := c.limits.StartupTimeout + c.limits.CancelGrace + c.limits.KillTimeout
			timer := time.NewTimer(ackTimeout)
			defer timer.Stop()
			select {
			case err := <-response:
				if err != nil {
					forget()
					return
				}
			case <-timer.C:
				// Without an acknowledgement, the client cannot safely identify
				// the server-side lease to cancel. Closing the connection makes
				// the server cancel every turn owned by this connection.
				_ = c.Close()
				return
			}
			if start.TurnID != req.TurnID || start.RunnerGeneration != c.Generation() {
				return
			}
			cancelCtx, cancel := context.WithTimeout(context.Background(), c.limits.CancelGrace+c.limits.KillTimeout)
			defer cancel()
			var result CancelResult
			_ = c.call(cancelCtx, MethodTurnCancel, CancelTurnRequest{TurnID: req.TurnID, LeaseID: start.LeaseID, Generation: start.RunnerGeneration}, &result)
		}()
		return nil, &Error{Code: CodeCanceled, Message: ctx.Err().Error(), Transport: true}
	}
	if start.TurnID != req.TurnID {
		forget()
		// The runner accepted a different turn: something was started, so this
		// attempt cannot be replayed safely.
		return nil, &Error{Code: CodeConflict, Message: "runner acknowledged a different turn id", Transport: true}
	}
	if start.RunnerGeneration != c.hand.Runner.Generation {
		forget()
		return nil, &Error{Code: CodeConflict, Message: "runner acknowledged a different generation", Transport: true}
	}
	stream.mu.Lock()
	stream.start = start
	stream.mu.Unlock()
	return stream, nil
}

// CancelTurn asks the runner to cancel one turn and waits for the terminal
// acknowledgement within the runner's grace period.
func (c *Client) CancelTurn(ctx context.Context, turnID string) (CancelResult, error) {
	c.mu.Lock()
	stream := c.turns[turnID]
	c.mu.Unlock()
	if stream == nil {
		return CancelResult{TurnID: turnID}, nil
	}
	return stream.Cancel(ctx)
}

// Shutdown asks the runner to stop. The connection is closed afterwards.
func (c *Client) Shutdown(ctx context.Context) error {
	var out ShutdownResponse
	err := c.call(ctx, MethodShutdown, struct{}{}, &out)
	_ = c.Close()
	return err
}

// Close closes the RPC connection. Active turns end with a typed
// runner_disconnected failure; the gateway never treats that as a successful
// finish.
func (c *Client) Close() error {
	var err error
	c.closeOnce.Do(func() {
		c.mu.Lock()
		c.closed = true
		c.pending = map[uint64]chan frame{}
		turns := c.turns
		c.turns = map[string]*TurnStream{}
		readErr := c.readErr
		c.mu.Unlock()
		close(c.done)
		err = c.conn.Close()
		reason := "runner connection closed"
		if readErr != nil {
			reason = readErr.Error()
		}
		for _, stream := range turns {
			stream.fail(&TurnError{Code: "runner_disconnected", Message: reason, Retryable: true})
		}
	})
	return err
}

func (c *Client) call(ctx context.Context, method string, req any, out any) error {
	payload, err := json.Marshal(req)
	if err != nil {
		return &Error{Code: CodeInvalidParams, Message: err.Error()}
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return net.ErrClosed
	}
	if len(c.pending) >= 1024 {
		c.mu.Unlock()
		return &Error{Code: CodeUnavailable, Message: "pending request limit reached"}
	}
	c.nextID++
	id := c.nextID
	ch := make(chan frame, 1)
	c.pending[id] = ch
	c.mu.Unlock()
	c.writeMu.Lock()
	err = c.conn.SetWriteDeadline(time.Now().Add(c.limits.StartupTimeout))
	if err == nil {
		err = writeFrame(c.conn, c.limits.MaxFrameBytes, frame{Kind: frameKindRequest, ID: id, Method: method, Params: payload})
	}
	c.writeMu.Unlock()
	if err != nil {
		_ = c.Close()
		// A failed write may have delivered a complete frame before the failure,
		// so delivery is undetermined.
		return &Error{Code: CodeUnavailable, Message: err.Error(), Retryable: true, Transport: true}
	}
	select {
	case <-ctx.Done():
		return &Error{Code: CodeCanceled, Message: ctx.Err().Error(), Transport: true}
	case <-c.done:
		return &Error{Code: CodeUnavailable, Message: "runner connection closed", Retryable: true, Transport: true}
	case f, ok := <-ch:
		if !ok {
			return &Error{Code: CodeUnavailable, Message: "runner connection closed", Retryable: true, Transport: true}
		}
		if f.Kind == frameKindError {
			if f.Error == nil {
				return &Error{Code: CodeInternal, Message: "runner returned an empty error", Transport: true}
			}
			return f.Error
		}
		if out != nil && len(f.Result) > 0 {
			if err := json.Unmarshal(f.Result, out); err != nil {
				// The runner answered, so the request was delivered even though the
				// reply is unusable here.
				return &Error{Code: CodeInternal, Message: "decode runner response: " + err.Error(), Transport: true}
			}
		}
		return nil
	}
}

func (c *Client) readLoop() {
	for {
		f, err := readFrame(c.conn, int(c.frameLimit.Load()))
		if err != nil {
			c.mu.Lock()
			c.readErr = err
			c.mu.Unlock()
			_ = c.Close()
			return
		}
		switch f.Kind {
		case frameKindResponse, frameKindError:
			c.mu.Lock()
			ch := c.pending[f.ID]
			delete(c.pending, f.ID)
			c.mu.Unlock()
			if ch == nil {
				c.protocolViolation("response for an unknown request id")
				continue
			}
			select {
			case ch <- f:
			case <-c.done:
			}
		case frameKindNotification:
			c.handleNotification(f)
		case frameKindRequest:
			// The runner never sends requests to the gateway in this contract.
			c.protocolViolation("runner sent an unsupported request")
		}
	}
}

func (c *Client) handleNotification(f frame) {
	switch f.Method {
	case NotifyTurnUpdate:
		var update TurnUpdate
		if err := json.Unmarshal(f.Params, &update); err != nil {
			c.protocolViolation("malformed turn update: " + err.Error())
			return
		}
		c.routeUpdate(update.TurnID, &update, nil)
	case NotifyTurnTerminal:
		var terminal TurnResult
		if err := json.Unmarshal(f.Params, &terminal); err != nil {
			c.protocolViolation("malformed turn terminal: " + err.Error())
			return
		}
		c.routeUpdate(terminal.TurnID, nil, &terminal)
	default:
		c.protocolViolation("unexpected notification " + f.Method)
	}
}

func (c *Client) routeUpdate(turnID string, update *TurnUpdate, terminal *TurnResult) {
	c.mu.Lock()
	stream := c.turns[turnID]
	c.mu.Unlock()
	if stream == nil {
		c.protocolViolation("notification for an unknown turn")
		return
	}
	if update != nil {
		stream.deliverUpdate(*update)
	}
	if terminal != nil {
		stream.deliverTerminal(*terminal)
	}
}

func (c *Client) protocolViolation(message string) {
	c.log.Error("acprunner client protocol violation", "error", message)
	c.mu.Lock()
	c.readErr = fmt.Errorf("%w: %s", errFrameMalformed, message)
	c.mu.Unlock()
	_ = c.Close()
}

// TurnStream is the ordered event stream of one turn.
type TurnStream struct {
	abandoned bool
	client    *Client
	turnID    string
	start     TurnStart
	events    chan TurnEvent
	done      chan TurnResult

	mu       sync.Mutex
	lastSeq  uint64
	terminal *TurnResult
	closed   bool
}

// TurnEvent is either one ordered update or the terminal result. The channel
// closes after the terminal event.
type TurnEvent struct {
	Update   *TurnUpdate `json:"update,omitempty"`
	Terminal *TurnResult `json:"terminal,omitempty"`
}

const turnEventBuffer = 512

func newTurnStream(client *Client, turnID string) *TurnStream {
	return &TurnStream{
		client: client,
		turnID: turnID,
		events: make(chan TurnEvent, turnEventBuffer+1),
		done:   make(chan TurnResult, 1),
	}
}

// TurnID is the opaque turn identifier.
func (s *TurnStream) TurnID() string { return s.turnID }

// Start is the runner's acknowledgement, valid once StartTurn returned.
func (s *TurnStream) Start() TurnStart {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.start
}

// Events yields updates then exactly one terminal event.
func (s *TurnStream) Events() <-chan TurnEvent { return s.events }

// Wait blocks until the terminal result is known.
func (s *TurnStream) Wait(ctx context.Context) (TurnResult, error) {
	select {
	case res := <-s.done:
		// Keep the value available for other callers.
		s.done <- res
		return res, nil
	case <-ctx.Done():
		return TurnResult{}, ctx.Err()
	}
}

// Cancel asks the runner to cancel this turn.
func (s *TurnStream) Cancel(ctx context.Context) (CancelResult, error) {
	start := s.Start()
	var out CancelResult
	err := s.client.call(ctx, MethodTurnCancel, CancelTurnRequest{TurnID: s.turnID, LeaseID: start.LeaseID, Generation: start.RunnerGeneration}, &out)
	return out, err
}

func (s *TurnStream) deliverUpdate(update TurnUpdate) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	if update.Seq <= s.lastSeq {
		s.mu.Unlock()
		s.client.protocolViolation("turn update sequence did not increase")
		return
	}
	s.lastSeq = update.Seq
	if s.abandoned {
		s.mu.Unlock()
		return
	}
	if len(s.events) < cap(s.events)-1 {
		s.events <- TurnEvent{Update: &update}
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()
	// A gateway that cannot keep up must not silently lose ordered
	// updates. Dropping or reordering them would corrupt the consumer's
	// stream, so fail closed: the connection ends, every turn it owns is
	// cancelled, and each stream reports a typed failure.
	s.client.protocolViolation("turn update buffer overflow")
}

func (s *TurnStream) deliverTerminal(terminal TurnResult) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	if terminal.Seq <= s.lastSeq {
		s.mu.Unlock()
		s.client.protocolViolation("turn terminal sequence did not increase")
		return
	}
	s.lastSeq = terminal.Seq
	s.closed = true
	s.terminal = &terminal
	s.mu.Unlock()
	s.events <- TurnEvent{Terminal: &terminal}
	close(s.events)
	select {
	case s.done <- terminal:
	default:
	}
	s.client.mu.Lock()
	delete(s.client.turns, s.turnID)
	s.client.mu.Unlock()
}

// fail closes the stream with a synthetic terminal failure when the runner
// connection ends without a terminal result. The gateway must not treat EOF as
// success.
func (s *TurnStream) fail(turnErr *TurnError) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	seq := s.lastSeq + 1
	s.lastSeq = seq
	start := s.start
	s.mu.Unlock()
	terminal := TurnResult{
		Seq:               seq,
		TurnID:            s.turnID,
		SessionID:         start.SessionID,
		InstanceID:        start.InstanceID,
		ProfileID:         start.ProfileID,
		ModelOption:       start.AppliedModelOption,
		CredentialVersion: start.CredentialVersion,
		LeaseID:           start.LeaseID,
		RunnerGeneration:  start.RunnerGeneration,
		Outcome:           OutcomeFailure,
		Failure:           turnErr,
		EndedAt:           time.Now().UTC(),
	}
	s.events <- TurnEvent{Terminal: &terminal}
	close(s.events)
	select {
	case s.done <- terminal:
	default:
	}
}

// --- helpers --------------------------------------------------------------

// decodeParams decodes request parameters strictly. An unknown field is an
// error, not something to ignore: a gateway that sends a capability the runner
// does not implement (for example a per-turn token limit) must be told, never
// silently downgraded.
func decodeParams(raw json.RawMessage, out any) error {
	if len(raw) == 0 {
		return &Error{Code: CodeInvalidParams, Message: "request parameters are required"}
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil {
		return &Error{Code: CodeInvalidParams, Message: "decode parameters: " + err.Error()}
	}
	if dec.More() {
		return &Error{Code: CodeInvalidParams, Message: "decode parameters: trailing content"}
	}
	return nil
}

// errorToRPC maps internal typed errors onto stable wire codes.
func errorToRPC(err error) *Error {
	var rpcErr *Error
	if errors.As(err, &rpcErr) {
		return rpcErr
	}
	code := CodeInternal
	retryable := false
	switch {
	case errors.Is(err, ErrCredentialNotFound), errors.Is(err, ErrLeaseNotFound),
		errors.Is(err, ErrTurnUnknown), errors.Is(err, ErrTurnProfile):
		code = CodeNotFound
	case errors.Is(err, ErrGraphRevision), errors.Is(err, ErrLeaseGeneration),
		errors.Is(err, ErrTurnDuplicate), errors.Is(err, ErrCredentialProfile),
		errors.Is(err, ErrCredentialNotBound), errors.Is(err, ErrCredentialNotStaged):
		code = CodeConflict
	case errors.Is(err, ErrCredentialRevoked):
		code = CodeRevoked
	case errors.Is(err, ErrUnsupportedAuth):
		code = CodeInvalidParams
	case errors.Is(err, ErrSecretEmpty), errors.Is(err, ErrSecretTooLarge),
		errors.Is(err, ErrTurnPrompt), errors.Is(err, ErrTurnPromptCaps),
		errors.Is(err, ErrTurnPermission), errors.Is(err, ErrTurnMCP),
		errors.Is(err, ErrTurnModelUnpinned), errors.Is(err, ErrLeaseTTL),
		errors.Is(err, ErrConfig):
		code = CodeInvalidParams
	case errors.Is(err, ErrTurnModelMismatch), errors.Is(err, ErrTurnProtocol):
		code = CodeConflict
	case errors.Is(err, ErrTurnTokenCap):
		code = CodeUnsupportedCapability
	case errors.Is(err, ErrTurnLimit):
		code = CodeLimitExceeded
		retryable = true
	case errors.Is(err, ErrTurnShuttingDown), errors.Is(err, ErrCredentialStore),
		errors.Is(err, ErrLeaseExpired):
		code = CodeUnavailable
		retryable = true
	case errors.Is(err, ErrReapTimeout):
		code = CodeReapTimeout
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		code = CodeCanceled
		retryable = true
	}
	return &Error{Code: code, Message: err.Error(), Retryable: retryable}
}

func contains(values []string, want string) bool {
	for _, v := range values {
		if v == want {
			return true
		}
	}
	return false
}

// ServerTLSConfig loads the runner's mutual-TLS material. The runner presents
// CertFile, trusts only ClientCAFile, and requires a verified client
// certificate; peer identity is checked after the handshake by the server.
func ServerTLSConfig(certFile, keyFile, clientCAFile string) (*tls.Config, error) {
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("acprunner: load runner certificate: %w", err)
	}
	pem, err := os.ReadFile(clientCAFile)
	if err != nil {
		return nil, fmt.Errorf("acprunner: read client CA: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("acprunner: client CA contains no certificates")
	}
	return &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{cert},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    pool,
	}, nil
}

// ClientTLSConfig loads the gateway's client material for the runner.
func ClientTLSConfig(certFile, keyFile, serverCAFile, serverName string) (*tls.Config, error) {
	var certs []tls.Certificate
	if certFile != "" || keyFile != "" {
		cert, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			return nil, fmt.Errorf("acprunner: load client certificate: %w", err)
		}
		certs = []tls.Certificate{cert}
	}
	pem, err := os.ReadFile(serverCAFile)
	if err != nil {
		return nil, fmt.Errorf("acprunner: read server CA: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("acprunner: server CA contains no certificates")
	}
	return &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: certs,
		RootCAs:      pool,
		ServerName:   serverName,
	}, nil
}
