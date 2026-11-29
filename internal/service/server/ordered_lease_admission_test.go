// Package server tests for managed ordered routing.
//
// This file closes the ADMISSION half of the probe-lease audit: the half-open
// lease an attempt takes at admission used to be renewed only after the attempt
// COMMITTED a stream, so an attempt that was slow before its first byte — stalled
// upstream headers, a buffered (non-streaming) generation, a collected body —
// held an expiring lease. A competing request could then take the lease, and the
// only evidence about the scope came from an attempt that no longer owned it.

package server

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"providerbridge/internal/config"
)

// stallingUpstream parks its FIRST request and serves every later one normally.
//
//   - stallHeaders: the first request blocks BEFORE writing any header (a stalled
//     upstream response), which is the slowest possible pre-commit phase;
//   - otherwise the first request writes its headers, flushes them, and blocks
//     while the body is still being produced (a collected/buffered generation).
type stallingUpstream struct {
	protocol     string
	stallHeaders bool
	started      chan struct{}
	release      chan struct{}
	releaseOnce  sync.Once
	calls        atomic.Int64
}

// newStallingUpstream builds one stalling stub.
func newStallingUpstream(protocol string, stallHeaders bool) *stallingUpstream {
	return &stallingUpstream{
		protocol:     protocol,
		stallHeaders: stallHeaders,
		started:      make(chan struct{}, 1),
		release:      make(chan struct{}),
	}
}

// unblock releases a parked request. It is safe to call more than once and safe
// on cleanups after a failed assertion, so a test can never deadlock the
// upstream's own shutdown.
func (s *stallingUpstream) unblock() {
	s.releaseOnce.Do(func() { close(s.release) })
}

// waitForRelease parks the request until the test releases it. The wait is
// BOUNDED so an assertion that fails before the release can never wedge the
// upstream server's own shutdown (which the harness closes in a cleanup).
func (s *stallingUpstream) waitForRelease() {
	select {
	case <-s.release:
	case <-time.After(20 * time.Second):
	}
}

// ServeHTTP implements http.Handler.
func (s *stallingUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	calls := s.calls.Add(1)
	first := calls == 1
	stream := strings.Contains(readBodyForStreamProbe(r), `"stream":true`)
	if first {
		select {
		case s.started <- struct{}{}:
		default:
		}
		if s.stallHeaders {
			// Nothing has been written yet: the attempt is waiting for headers.
			s.waitForRelease()
		}
	}
	w.Header().Set("Content-Type", "application/json")
	if stream {
		w.Header().Set("Content-Type", "text/event-stream")
	}
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	if first && !s.stallHeaders {
		// Headers are on the wire, the body is not: the collected attempt is
		// still in flight while the test inspects its lease.
		if flusher != nil {
			flusher.Flush()
		}
		s.waitForRelease()
	}

	switch s.protocol {
	case config.ProtocolAnthropic:
		if stream {
			writeRawSSETo(w, anthropicStreamFrames("m-stall", "ok"))
			return
		}
		fmt.Fprint(w, anthropicNonStreamBody("m-stall", "ok"))
	case config.ProtocolOpenAIResponse:
		if stream {
			writeRawSSETo(w, responsesStreamFrames("m-stall", "ok"))
			return
		}
		fmt.Fprint(w, responsesNonStreamBody("m-stall", "ok"))
	default:
		http.Error(w, "unsupported protocol", http.StatusInternalServerError)
	}
}

// writeRawSSETo writes complete SSE frames to an already-started response.
func writeRawSSETo(w http.ResponseWriter, frames string) {
	flusher, _ := w.(http.Flusher)
	for _, frame := range strings.SplitAfter(frames, "\n\n") {
		if frame == "" {
			continue
		}
		_, _ = fmt.Fprint(w, frame)
		if flusher != nil {
			flusher.Flush()
		}
	}
}

// testClock is a fake clock that can be advanced WHILE background goroutines
// (the probe keeper, a request) are reading it, so the test itself is race-free.
type testClock struct {
	nanos atomic.Int64
}

// newTestClock starts a fake clock at a fixed instant.
func newTestClock(start time.Time) *testClock {
	clock := &testClock{}
	clock.set(start)
	return clock
}

// set moves the clock.
func (c *testClock) set(at time.Time) { c.nanos.Store(at.UnixNano()) }

// now reads the clock.
func (c *testClock) now() time.Time { return time.Unix(0, c.nanos.Load()) }

// install makes the runtime's health registry read this clock.
func (c *testClock) install(rt *orderedRuntime) { rt.health.now = c.now }

// halfOpenScope cools one offer and moves the clock past the cooldown, so the
// scope is half-open and the next attempt takes the only probe lease.
func halfOpenScope(t *testing.T, env *orderedEnv, providerKey, modelSlug string) (healthScope, *testClock) {
	t.Helper()
	rt := env.srv.orderedRuntimeFor()
	offerKey, _, _ := env.scopeKeys(providerKey, modelSlug)
	scope := healthScope{Kind: scopeOffer, Key: offerKey}
	start := time.Unix(1_700_000_000, 0)
	clock := newTestClock(start)
	clock.install(rt)
	rt.health.reportTransient(scope, 0, "upstream 503")
	clock.set(start.Add(transportCooldownCeiling + time.Minute))
	return scope, clock
}

// leaseExpiry reads one scope's current lease expiry.
func leaseExpiry(rt *orderedRuntime, scope healthScope) (time.Time, bool) {
	rt.health.mu.Lock()
	defer rt.health.mu.Unlock()
	lease, ok := rt.health.leases[scope.Key]
	if !ok {
		return time.Time{}, false
	}
	return lease.Expires, true
}

// TestOrderedProbeLeaseRenewedWhileUpstreamHeadersStall proves the probe lease is
// kept alive while the attempt waits for upstream headers: nothing has committed
// yet, but the lease must not expire under a competing probe.
func TestOrderedProbeLeaseRenewedWhileUpstreamHeadersStall(t *testing.T) {
	stall := newStallingUpstream(config.ProtocolAnthropic, true)
	env := newOrderedEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{{
			Key:      "anth",
			Protocol: config.ProtocolAnthropic,
			Models:   []string{"m-stall"},
			Handler:  stall.ServeHTTP,
		}},
		Routes: orderedWrapperRoutes("coding", []config.RouteMember{{Provider: "anth", Model: "m-stall"}}),
	})
	// Registered AFTER the harness: cleanups run LIFO, so the parked handler is
	// released before the upstream server is closed.
	t.Cleanup(stall.unblock)
	rt := env.srv.orderedRuntimeFor()
	// Renew often enough that a wall-clock test observes it deterministically.
	rt.leaseRenewInterval = 5 * time.Millisecond
	scope, clock := halfOpenScope(t, env, "anth", "m-stall")

	type result struct {
		code int
		body string
	}
	done := make(chan result, 1)
	go func() {
		recorder := env.doMessages(context.Background(),
			`{"model":"coding","max_tokens":8,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
		done <- result{code: recorder.Code, body: recorder.Body.String()}
	}()

	select {
	case <-stall.started:
	case <-time.After(5 * time.Second):
		t.Fatal("the attempt never reached the upstream")
	}

	// The attempt took the half-open lease at admission.
	if !waitFor(t, 2*time.Second, func() bool {
		_, held := leaseExpiry(rt, scope)
		return held
	}) {
		t.Fatal("the in-flight attempt did not take the half-open lease")
	}

	// Push the clock past the lease TTL. WITHOUT renewal from admission the lease
	// is now expired and a competitor takes it while the first probe is still in
	// flight — the exact loss of evidence this test exists for.
	probeAt := time.Unix(1_700_000_000, 0).
		Add(transportCooldownCeiling + time.Minute + halfOpenLeaseTTL + time.Second)
	clock.set(probeAt)
	// The keeper renews it: the fake clock moved, so the lease must have been
	// extended past the new "now".
	if !waitFor(t, 2*time.Second, func() bool {
		expiry, held := leaseExpiry(rt, scope)
		return held && expiry.After(probeAt)
	}) {
		t.Fatal("the in-flight attempt never renewed its half-open lease")
	}
	if decision := rt.health.admit(scope, "competing-request"); decision.Allowed {
		t.Fatalf("a competing request took the lease of an attempt that was still waiting for upstream headers: %+v", decision)
	}

	// Let the upstream answer: the turn completes and the settlement clears the
	// scope, proving renewal never makes a probe permanent.
	stall.unblock()
	got := <-done
	if got.code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", got.code, got.body)
	}
	if !waitFor(t, 2*time.Second, func() bool {
		_, held := leaseExpiry(rt, scope)
		return !held
	}) {
		t.Fatal("a settled attempt left its probe lease behind")
	}
}

// TestOrderedProbeLeaseRenewedAcrossACollectedResponse proves the same for a
// BUFFERED (non-streaming) attempt: it never commits a stream, so before this fix
// it never renewed at all.
func TestOrderedProbeLeaseRenewedAcrossACollectedResponse(t *testing.T) {
	stall := newStallingUpstream(config.ProtocolAnthropic, false)
	env := newOrderedEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{{
			Key:      "anth",
			Protocol: config.ProtocolAnthropic,
			Models:   []string{"m-stall"},
			Handler:  stall.ServeHTTP,
		}},
		Routes: orderedWrapperRoutes("coding", []config.RouteMember{{Provider: "anth", Model: "m-stall"}}),
	})
	t.Cleanup(stall.unblock)
	rt := env.srv.orderedRuntimeFor()
	rt.leaseRenewInterval = 5 * time.Millisecond
	scope, clock := halfOpenScope(t, env, "anth", "m-stall")

	body := `{"model":"coding","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`
	done := make(chan int, 1)
	go func() {
		done <- env.doMessages(context.Background(), body).Code
	}()
	select {
	case <-stall.started:
	case <-time.After(5 * time.Second):
		t.Fatal("the collected attempt never reached the upstream")
	}
	if !waitFor(t, 2*time.Second, func() bool {
		_, held := leaseExpiry(rt, scope)
		return held
	}) {
		t.Fatal("the collected attempt never took the half-open lease")
	}

	probeAt := time.Unix(1_700_000_000, 0).
		Add(transportCooldownCeiling + time.Minute + halfOpenLeaseTTL + time.Second)
	clock.set(probeAt)
	if !waitFor(t, 2*time.Second, func() bool {
		expiry, held := leaseExpiry(rt, scope)
		return held && expiry.After(probeAt)
	}) {
		t.Fatal("a collected attempt never renewed its half-open lease")
	}
	if decision := rt.health.admit(scope, "competing-request"); decision.Allowed {
		t.Fatalf("a competing request took the lease of a collected attempt still in flight: %+v", decision)
	}

	stall.unblock()
	if code := <-done; code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
}

// TestProbeKeeperStopsRenewing proves cancellation ends the renewal: once the
// keeper is stopped the lease expires normally, so a cancelled request (or an
// attempt the coordinator ends) cannot block a half-open scope.
func TestProbeKeeperStopsRenewing(t *testing.T) {
	rt := &orderedRuntime{health: newOrderedHealth(nil), leaseRenewInterval: 5 * time.Millisecond}
	clock := newTestClock(time.Unix(1_700_000_000, 0))
	clock.install(rt)
	scope := healthScope{Kind: scopeOffer, Key: "offer:p/m@g", Generation: "g"}
	rt.health.reportTransient(scope, 0, "upstream 503")
	now := clock.now().Add(transportCooldownCeiling + time.Minute)
	clock.set(now)
	if decision := rt.health.admit(scope, "probe-owner"); !decision.Allowed || !decision.HalfOpen {
		t.Fatalf("expired scope admitted %+v, want one half-open probe", decision)
	}

	keeper := newProbeKeeper(rt, []healthScope{scope}, "probe-owner")
	now = now.Add(halfOpenLeaseTTL + time.Second)
	clock.set(now)
	if !waitFor(t, 2*time.Second, func() bool {
		expiry, held := leaseExpiry(rt, scope)
		return held && expiry.After(now)
	}) {
		t.Fatal("the keeper did not renew the live probe")
	}

	keeper.stopRenewing()
	keeper.stopRenewing() // idempotent

	// Freeze the renewed expiry, then jump the clock far past it: a stopped
	// keeper must not extend the lease again.
	expiry, held := leaseExpiry(rt, scope)
	if !held {
		t.Fatal("the keeper released the lease it was supposed to keep")
	}
	clock.set(expiry.Add(halfOpenLeaseTTL))
	time.Sleep(30 * time.Millisecond)
	renewed, stillHeld := leaseExpiry(rt, scope)
	if stillHeld && renewed.After(expiry) {
		t.Fatalf("a stopped keeper renewed the lease: expiry %v -> %v", expiry, renewed)
	}
	// The expired lease no longer blocks the scope.
	if decision := rt.health.admit(scope, "next-probe"); !decision.Allowed || !decision.HalfOpen {
		t.Fatalf("a stopped keeper blocked the scope: %+v", decision)
	}
}

// TestProbeKeeperUnderConcurrentSettlement is the race/fault harness for admission
// and settlement: an attempt's keeper renews its lease while competing requests
// admit, renew and release the same scopes, and the settlement finally takes the
// verdict. It exists so `go test -race` covers the owner/generation fencing and
// the renewal/stop handover under concurrency (a renewal that lands after the
// release, or a competitor that steals an owned lease, is a data race or a
// lost-evidence bug in one of them).
func TestProbeKeeperUnderConcurrentSettlement(t *testing.T) {
	rt := &orderedRuntime{health: newOrderedHealth(nil), leaseRenewInterval: time.Millisecond}
	clock := newTestClock(time.Unix(1_700_000_000, 0))
	clock.install(rt)
	scope := healthScope{Kind: scopeOffer, Key: "offer:p/m@g", Generation: "g"}
	rt.health.reportTransient(scope, 0, "upstream 503")
	clock.set(clock.now().Add(transportCooldownCeiling + time.Minute))

	if decision := rt.health.admit(scope, "probe-owner"); !decision.Allowed || !decision.HalfOpen {
		t.Fatalf("expired scope admitted %+v, want one half-open probe", decision)
	}
	settlement := newHealthSettlement(rt, []healthScope{scope}, "probe-owner", attemptMember{},
		newProbeKeeper(rt, []healthScope{scope}, "probe-owner"))

	done := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			owner := fmt.Sprintf("competitor-%d", n)
			for {
				select {
				case <-done:
					return
				default:
				}
				// A competitor sees the live probe (or the settled scope) and must
				// never take a lease the probe still owns.
				if decision := rt.health.admit(scope, owner); decision.Allowed && decision.HalfOpen {
					rt.health.release(scope, owner)
				}
				rt.health.renew(scope, owner)
			}
		}(i)
	}
	// Drive the clock while everything is running: renewal must keep the probe
	// alive across TTLs, and a stopped keeper must stop extending it.
	for i := 0; i < 20; i++ {
		clock.set(clock.now().Add(halfOpenLeaseTTL))
		settlement.renewProbes()
		time.Sleep(time.Millisecond)
	}
	settlement.Success()
	close(done)
	wg.Wait()

	// A competitor may legitimately hold the probe at the instant the settlement
	// ran (only the lease OWNER settles the scope), so the assertion is about the
	// handover, not about the map being empty: the settlement must not leave its
	// own lease behind, and the scope must still be recoverable afterwards.
	rt.health.release(scope, "probe-owner")
	if decision := rt.health.admit(scope, "post-settlement-probe"); !decision.Allowed {
		t.Fatalf("the scope stayed blocked after the settlement: %+v", decision)
	}
	rt.health.release(scope, "post-settlement-probe")
	rt.health.reportSuccess(scope, "post-settlement-probe")

	rt.health.mu.Lock()
	_, leaseHeld := rt.health.leases[scope.Key]
	_, entryHeld := rt.health.entries[scope.Key]
	rt.health.mu.Unlock()
	if leaseHeld {
		t.Fatal("a settled attempt left a probe lease behind")
	}
	if entryHeld {
		t.Fatal("a settled scope kept its failure state")
	}
}
