// Package server serves the Provider Bridge inbound wire protocols.
//
// This file integrates ordered wrappers into the OpenAI Responses inbound:
// managed Chat and Messages members go through the existing adapter dispatch,
// raw Responses members keep their preserved wire fields and get an
// attempt-local staged writer, ACP members run as agent turns that produce Core
// and are rendered through the inbound client adapters, and all of them are
// driven by the shared attempt coordinator. The single-provider (non-wrapper)
// Responses paths are untouched.

package server

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"providerbridge/internal/config"
	"providerbridge/internal/format"
	"providerbridge/internal/protocol/openai"
	"providerbridge/internal/service/provider"
	"providerbridge/internal/service/runtime"
	"providerbridge/internal/service/stats"

	mbtrace "providerbridge/internal/service/trace"
)

// isWrapperRoute reports whether the resolved route is an ordered wrapper.
func isWrapperRoute(route *provider.ResolvedRoute) bool {
	return route != nil && route.Explicit
}

// orderedDispatchRequired reports whether a resolved route must be served by the
// attempt coordinator: an explicit wrapper, or a route whose members include an
// ACP offer. An ACP offer has no HTTP dispatch path, so a direct slug that
// resolves to one takes the same ordered path a wrapper does (with a
// single-member plan).
func orderedDispatchRequired(route *provider.ResolvedRoute) bool {
	if route == nil {
		return false
	}
	return route.Explicit || routeHasACP(route)
}

// routeHasACP reports whether any resolved candidate is a runner-backed ACP
// offer.
func routeHasACP(route *provider.ResolvedRoute) bool {
	if route == nil {
		return false
	}
	for _, candidate := range route.Candidates {
		if candidate.Protocol == config.ProtocolACP {
			return true
		}
	}
	return false
}

// effectiveResponsesStore returns the effective Responses storage flag: the
// documented API default is true when the field is omitted.
func effectiveResponsesStore(req openai.ResponsesRequest) bool {
	if req.Store == nil {
		return true
	}
	return *req.Store
}

// serveOrderedResponses serves one managed wrapper request on /v1/responses.
func (s *Server) serveOrderedResponses(
	w http.ResponseWriter,
	r *http.Request,
	snap *runtime.ConfigSnapshot,
	req openai.ResponsesRequest,
	route *provider.ResolvedRoute,
	record mbtrace.Record,
	requestStart time.Time,
	rawBody []byte,
) {
	rt := s.orderedRuntimeFor()
	plan := s.planOrderedAttempt(snap, inboundResponses, req.Model, route, attemptOptions{
		StoreRequested:     effectiveResponsesStore(req),
		PreviousResponseID: req.PreviousResponseID,
		Stream:             req.Stream,
		Responses:          &req,
		RawBody:            rawBody,
	})

	// coreOutcome captures a committed extension (ACP) member: its Core result is
	// rendered after the coordinator returns, so the commit boundary stays the
	// same for every member protocol.
	var coreOutcome *coreUpstreamOutcome
	attemptOutcome, orderedErr := s.coordinate(r.Context(), plan, func(ctx context.Context, member attemptMember, owner string) (bool, *attemptFailure) {
		candidate := member.Candidate
		// Every attempt gets a fresh copy of the request and its own
		// cancellation scope (ctx), so one member cannot mutate the next
		// attempt's input and a cancellation reaches only the active member.
		attemptReq := req
		attemptRequest := r.WithContext(ctx)

		if executor := s.memberExecutorFor(candidate.Protocol); executor != nil {
			coreExecutor, ok := executor.(orderedCoreMemberExecutor)
			if !ok {
				return false, &attemptFailure{Kind: failureInternal,
					Message: "extension member executor has no Core result path for this inbound"}
			}
			outcome, failure := coreExecutor.ExecuteCoreMember(ctx, orderedMemberRequest{
				Inbound:   inboundResponses,
				Model:     req.Model,
				Responses: &attemptReq,
				RawBody:   rawBody,
				Session:   s.sessionForRequest(r),
			}, member)
			if failure != nil {
				return false, failure
			}
			// Completion pricing reads the pinned snapshot, so the actual offer
			// is billed against the revision that resolved it.
			outcome.PricingMgr = plan.snapshotManager()
			committed, failure := s.stageCoreOutcome(ctx, outcome, rt, &coreOutcome)
			if committed && failure == nil {
				// The attempt committed output the consumer has not received yet: a
				// Core stream still has to render its terminal, and a collected Core
				// result still has to be encoded and written. Health settles after that,
				// from what was actually delivered.
				markAttemptHealthDeferred(ctx)
			}
			return committed, failure
		}

		header, protocol := stagedWriterProtocol(req.Stream, req.Model)
		stage := newStagedAttemptWriter(w, protocol, header, stageLimitFor(protocol, rt.stageLimit),
			rt.firstContentBudget, rt.now)
		stage.requestContext = r.Context()

		switch member.Mechanism {
		case mechanismRawResponses:
			s.handleOpenAIResponse(stage, attemptRequest, attemptReq, []provider.ProviderCandidate{candidate}, record)
		case mechanismAdapter:
			single := &provider.ResolvedRoute{Explicit: true, Candidates: []provider.ProviderCandidate{candidate}}
			s.handleWithAdapters(stage, attemptRequest, attemptReq, single)
		default:
			return false, &attemptFailure{
				Kind:    failureInternal,
				Message: "member mechanism " + string(member.Mechanism) + " has no ordered executor yet",
			}
		}

		settled := stage.Finish()
		if settled.Committed && settled.Failure != nil {
			// Bytes already reached the client: no second member may contribute.
			// The staged writer already emitted (or forwarded) the ONE
			// protocol-native failure terminal, so the coordinator classifies the
			// attempt as a committed failure and never appends a second one.
			return true, settled.Failure
		}
		return settled.Committed, settled.Failure
	})

	if orderedErr != nil {
		writeOrderedOpenAIError(w, orderedErr)
		s.onRequestCompleted(req.Model, "", "", requestStart, zeroUsage("adapter", "none"), 0,
			"error", orderedErr.Message)
		return
	}
	if coreOutcome != nil {
		settlement := (*healthSettlement)(nil)
		if attemptOutcome != nil {
			settlement = attemptOutcome.Settlement
		}
		s.renderACPResponses(w, r, req, coreOutcome, settlement, record, requestStart)
	}
}

// renderACPResponses renders a committed ACP member's Core result on the
// Responses wire. The attempt already committed, so no other member may
// contribute: a later failure is rendered as the protocol-native terminal.
func (s *Server) renderACPResponses(
	w http.ResponseWriter,
	r *http.Request,
	req openai.ResponsesRequest,
	outcome *coreUpstreamOutcome,
	settlement *healthSettlement,
	record mbtrace.Record,
	requestStart time.Time,
) {
	ctx := r.Context()
	if !req.Stream {
		s.renderACPResponsesCollection(w, ctx, req, outcome, settlement, record, requestStart)
		return
	}

	clientStream, ok := s.adapterRegistry.GetClientStream(config.ProtocolOpenAIResponse)
	if !ok {
		settlement.Fail(&attemptFailure{Kind: failureInternal, Message: "no client stream adapter is registered for the Responses inbound"})
		writeOrderedOpenAIError(w, &orderedError{
			Kind:    orderedErrTerminal,
			Status:  http.StatusInternalServerError,
			Message: "no client stream adapter is registered for the Responses inbound",
		})
		return
	}
	// The response is committed: from here on the stream owns the connection, so
	// even a rendering failure must end as the protocol-native terminal frame.
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)

	// The Core request only supplies the inbound-facing context the adapter
	// needs; ACP admits no tools, so the tool map is empty.
	coreReq := &format.CoreRequest{Model: req.Model, Stream: true}
	// Tee the Core events so the outcome remembers the verified usage the
	// terminal event carried: completion accounting reads the Core report, never
	// a re-decoded consumer wire.
	outcome.CoreEvents = teeCoreUsage(ctx, outcome.CoreEvents, outcome)
	streamAny, err := clientStream.FromCoreStream(ctx, coreReq, outcome.CoreEvents)
	if err != nil {
		writePostCommitFailure(w, "", req.Model, -1, "response rendering failed")
		settlement.Fail(&attemptFailure{Kind: failureTransient, Message: "response rendering failed"})
		record.Error = traceError("acp_from_core_stream", err)
		s.writeTrace(record)
		return
	}
	stream, ok := streamAny.(*openai.OpenAIStreamResult)
	if !ok {
		writePostCommitFailure(w, "", req.Model, -1, "response rendering failed")
		settlement.Fail(&attemptFailure{Kind: failureTransient, Message: "response rendering failed"})
		record.Error = traceError("acp_stream_type", fmt.Errorf("unexpected stream result type %T", streamAny))
		s.writeTrace(record)
		return
	}

	// Public model identity: a wrapper reports its own ID and a direct ACP slug
	// reports the requested ID, while billing keeps the actual offer.
	writer := &modelRewriteWriter{dst: w, transform: rewriteResponsesModelFrames(req.Model)}
	var finalResponse *openai.Response
	// openedID is the response id the stream OPENED with, and terminal is the
	// FIRST terminal that reached the client. A managed stream carries exactly
	// one terminal: settling on the LAST terminal the adapter emitted would let a
	// late response.failed contradict a response.completed the consumer already
	// received (and would bill a delivered answer as a failure).
	openedID := ""
	openedModel := ""
	// openedSeq is the highest sequence_number the stream carried, so a native
	// failure terminal continues the sequence instead of restarting it.
	openedSeq := int64(-1)
	terminal := ""
	// clientGone records that the destination rejected a write: a downstream
	// disconnect must never penalize member health.
	clientGone := false
	for event := range stream.Chan() {
		if terminal != "" {
			// Nothing may follow the single terminal of a managed stream.
			continue
		}
		lifecycle, isLifecycle := event.Data.(openai.ResponseLifecycleEvent)
		if isLifecycle {
			if id := strings.TrimSpace(lifecycle.Response.ID); id != "" && openedID == "" {
				openedID = id
			}
			if model := strings.TrimSpace(lifecycle.Response.Model); model != "" && openedModel == "" {
				openedModel = model
			}
			if lifecycle.SequenceNumber >= 0 && lifecycle.SequenceNumber > openedSeq {
				openedSeq = lifecycle.SequenceNumber
			}
		}
		terminalEvent := event.Event == "response.completed" ||
			event.Event == "response.incomplete" || event.Event == "response.failed"
		if terminalEvent && isLifecycle {
			captured := lifecycle.Response
			finalResponse = &captured
		}
		if terminalEvent && event.Event != "response.failed" {
			// A success terminal must be the snapshot its event type promises and
			// must name THIS stream's response: an undecodable or foreign terminal
			// is never forwarded, and the stream is closed with ONE native failure.
			if message, ok := validateResponsesLifecycle(event.Event, finalResponse, openedID); !ok {
				settlement.Fail(&attemptFailure{Kind: failureTransient, Message: message})
				writePostCommitFailure(w, openedID, openedModelOrDefault(openedModel, req.Model), failureSequence(openedSeq), message)
				drainResponsesStream(stream)
				record.Error = map[string]string{"stage": "acp_terminal", "message": message}
				s.writeTrace(record)
				s.onRequestCompletedFor(ctx, req.Model, outcome.Preferred.UpstreamModel, outcome.Preferred.ProviderKey,
					requestStart, zeroUsage(config.ProtocolACP, "none"), 0, "error", message)
				return
			}
		}
		if err := writeSSE(writer, event); err != nil {
			record.Error = traceError("acp_sse_write", err)
			clientGone = true
			break
		}
		if terminalEvent {
			terminal = event.Event
		}
	}
	if clientGone {
		// The adapter goroutine blocks on its output channel until someone reads
		// it; draining lets the handler finish instead of leaking it.
		drainResponsesStream(stream)
	}
	switch terminal {
	case "response.completed", "response.incomplete":
		if finalResponse == nil {
			// A terminal frame without a Response object is a protocol
			// violation, not a success: never fabricate a completed snapshot.
			settlement.Fail(&attemptFailure{Kind: failureTransient,
				Message: "terminal frame carried no Response object"})
			record.Error = map[string]string{"stage": "acp_terminal", "message": "terminal frame carried no Response object"}
			s.writeTrace(record)
			s.onRequestCompletedFor(ctx, req.Model, outcome.Preferred.UpstreamModel, outcome.Preferred.ProviderKey,
				requestStart, zeroUsage(config.ProtocolACP, "none"), 0, "error", "terminal frame carried no response")
			return
		}
		if clientGone {
			// The rendering of the terminal failed: the consumer never received it,
			// so this attempt is not a success. A downstream disconnect cools
			// nothing.
			settlement.Fail(&attemptFailure{Kind: failureCanceled, ClientGone: true,
				Message: "client disconnected before the terminal was delivered"})
			record.Error = map[string]string{"stage": "acp_sse_write", "message": "client disconnected before the terminal"}
			s.writeTrace(record)
			s.onRequestCompletedFor(ctx, req.Model, outcome.Preferred.UpstreamModel, outcome.Preferred.ProviderKey,
				requestStart, zeroUsage(config.ProtocolACP, "none"), 0, "error", "client disconnected before the terminal")
			return
		}
		// The consumer received the validated success terminal: only now may the
		// attempt's scopes clear.
		settlement.Success()
		record.OpenAIResponse = finalResponse
		s.writeTrace(record)
		usage, reported := outcome.ReportedUsage()
		s.recordACPCompletion(req.Model, outcome, usage, reported, requestStart)
	default:
		// A failed terminal (or a stream that ended without any terminal after
		// commit) is a FAILED turn: the trace keeps the failed snapshot the
		// adapter emitted, the consumer completion is an error, and the failed
		// turn's usage is never billed as a successful completion.
		message := "response stream ended without a terminal event"
		if terminal == "response.failed" {
			message = "upstream reported response.failed"
		}
		if finalResponse != nil {
			record.OpenAIResponse = finalResponse
		}
		if clientGone {
			// The consumer went away: nothing is cooled, and the completion is an
			// error only because it could not be delivered.
			settlement.Fail(&attemptFailure{Kind: failureCanceled, ClientGone: true, Message: message})
		} else {
			settlement.Fail(&attemptFailure{Kind: failureTransient, Message: message})
		}
		record.Error = map[string]string{"stage": "acp_terminal", "message": message}
		s.writeTrace(record)
		s.onRequestCompletedFor(ctx, req.Model, outcome.Preferred.UpstreamModel, outcome.Preferred.ProviderKey,
			requestStart, zeroUsage(config.ProtocolACP, "none"), 0, "error", message)
	}
}

// renderACPResponsesCollection renders a committed non-streaming ACP result.
func (s *Server) renderACPResponsesCollection(
	w http.ResponseWriter,
	ctx context.Context,
	req openai.ResponsesRequest,
	outcome *coreUpstreamOutcome,
	settlement *healthSettlement,
	record mbtrace.Record,
	requestStart time.Time,
) {
	clientAdapter, ok := s.adapterRegistry.GetClient(config.ProtocolOpenAIResponse)
	if !ok || outcome.CoreResp == nil {
		settlement.Fail(&attemptFailure{Kind: failureInternal,
			Message: "no client adapter is registered for the Responses inbound"})
		writeOrderedOpenAIError(w, &orderedError{
			Kind:    orderedErrTerminal,
			Status:  http.StatusInternalServerError,
			Message: "no client adapter is registered for the Responses inbound",
		})
		return
	}
	rendered, err := clientAdapter.FromCoreResponse(ctx, outcome.CoreResp)
	if err != nil {
		settlement.Fail(&attemptFailure{Kind: failureInternal,
			Message: "the ACP result could not be rendered as a Response"})
		writeOrderedOpenAIError(w, &orderedError{
			Kind:    orderedErrTerminal,
			Status:  http.StatusBadGateway,
			Message: "the ACP result could not be rendered as a Response",
		})
		record.Error = traceError("acp_from_core_response", err)
		s.writeTrace(record)
		return
	}
	record.OpenAIResponse = rendered
	s.writeTrace(record)
	writeErr := writeCollectedJSON(ctx, w, http.StatusOK, rendered)
	if writeErr == nil {
		writeErr = ctx.Err()
	}
	if writeErr != nil {
		// The consumer never received the body: a downstream write failure is not
		// evidence about the upstream, so the probe is abandoned and nothing is
		// billed.
		settlement.Abandon()
		s.onRequestCompletedFor(ctx, req.Model, outcome.Preferred.UpstreamModel, outcome.Preferred.ProviderKey,
			requestStart, zeroUsage(config.ProtocolACP, "none"), 0, "error",
			"client disconnected before the collected body was delivered: "+writeErr.Error())
		return
	}
	// A buffered attempt settles only once its WHOLE body reached the consumer.
	settlement.Success()
	usage, reported := outcome.ReportedUsage()
	s.recordACPCompletion(req.Model, outcome, usage, reported, requestStart)
}

// recordACPCompletion records one consumer completion for a committed ACP
// attempt. Measured usage is billed; absent usage is reported as unmeasured and
// never priced as zero tokens.
func (s *Server) recordACPCompletion(modelAlias string, outcome *coreUpstreamOutcome, usage format.CoreUsage, reported bool, requestStart time.Time) {
	if outcome == nil {
		return
	}
	// Only a measured report from a trusted provenance is billable: absent usage
	// and a diagnostic or unverified source never become a bill.
	if !reported || outcome.OmitUsage || !usage.Billable() {
		s.onRequestCompleted(modelAlias, outcome.Preferred.UpstreamModel, outcome.Preferred.ProviderKey,
			requestStart, zeroUsage(config.ProtocolACP, "none"), 0, "success", "")
		return
	}
	// Price with the snapshot the request pinned, not whatever revision is live
	// when the response completes: a reload mid-turn must not reprice an offer
	// under a different provider's prices.
	pm := s.pricingManager(outcome)
	billing := acpBillingUsage(usage)
	cost := computeCostWithProviderPricing(pm, s.stats, modelAlias, outcome.Preferred.UpstreamModel, outcome.Preferred.ProviderKey, billing)
	if s.stats != nil {
		// Accounting records measured usage only. A verified zero is recorded as
		// the zero it was measured to be; an absent report never reaches here.
		s.stats.Record(modelAlias, outcome.Preferred.UpstreamModel, stats.Usage{
			InputTokens:          usage.InputTokens,
			OutputTokens:         usage.OutputTokens,
			CacheReadInputTokens: usage.CachedInputTokens,
		})
	}
	s.onRequestCompleted(modelAlias, outcome.Preferred.UpstreamModel, outcome.Preferred.ProviderKey,
		requestStart, usageFromAnthropic(config.ProtocolACP, "acp", usage, false), cost, "success", "")
}

// acpBillingUsage converts reported Core usage to billing usage.
func acpBillingUsage(usage format.CoreUsage) stats.BillingUsage {
	return stats.BillingUsage{
		FreshInputTokens:     usage.InputTokens,
		ProviderInputTokens:  usage.InputTokens,
		OutputTokens:         usage.OutputTokens,
		CacheReadInputTokens: usage.CachedInputTokens,
	}
}

// modelRewriteWriter applies a frame transform to every write. The Responses
// inbound adapter does not set the model identity of its own frames, so the
// public ID is injected here — after commit, where no member can contribute
// again.
type modelRewriteWriter struct {
	dst       http.ResponseWriter
	transform func([]byte) []byte
}

// Header implements http.ResponseWriter.
func (w *modelRewriteWriter) Header() http.Header { return w.dst.Header() }

// WriteHeader implements http.ResponseWriter.
func (w *modelRewriteWriter) WriteHeader(status int) { w.dst.WriteHeader(status) }

// Write applies the transform and forwards the bytes.
func (w *modelRewriteWriter) Write(p []byte) (int, error) {
	if w.transform == nil {
		return w.dst.Write(p)
	}
	transformed := w.transform(p)
	if _, err := w.dst.Write(transformed); err != nil {
		return 0, err
	}
	return len(p), nil
}

// Flush implements http.Flusher.
func (w *modelRewriteWriter) Flush() {
	if flusher, ok := w.dst.(http.Flusher); ok {
		flusher.Flush()
	}
}

// stagedWriterProtocol selects the staging strategy and frame transform for an
// attempt: a streaming Responses request is staged frame by frame and rewritten
// to the public wrapper ID, a buffered response body is staged whole.
func stagedWriterProtocol(stream bool, publicModel string) (transform func([]byte) []byte, protocol stageProtocol) {
	transform = rewriteResponsesModelFrames(publicModel)
	if stream {
		return transform, stageResponsesSSE
	}
	return transform, stageJSONBody
}

// stageLimitFor widens the staging bound for a buffered JSON body: a complete
// non-streaming response is held until it can be rewritten and committed.
func stageLimitFor(protocol stageProtocol, base int) int {
	if protocol == stageJSONBody {
		return 32 << 20
	}
	return base
}

// validateResponsesLifecycle validates a success terminal the ACP renderer is
// about to forward: the snapshot its event type promises, no error, a response
// id, and the SAME id the stream opened with. It returns the reason a terminal is
// not a validated success.
func validateResponsesLifecycle(eventType string, response *openai.Response, openedID string) (string, bool) {
	if response == nil {
		return "terminal frame carried no Response object", false
	}
	if response.Error != nil && response.Error.Message != "" {
		return response.Error.Message, false
	}
	want := strings.TrimPrefix(eventType, "response.")
	if response.Status != want {
		return fmt.Sprintf("terminal %s carried status %q", eventType, response.Status), false
	}
	if strings.TrimSpace(response.ID) == "" {
		return fmt.Sprintf("terminal %s carried no response id", eventType), false
	}
	if openedID != "" && response.ID != openedID {
		return fmt.Sprintf("terminal named response %q, want the opened %q", response.ID, openedID), false
	}
	return "", true
}

// drainResponsesStream reads and discards an abandoned Responses stream so the
// adapter goroutine can finish instead of blocking on a full channel.
func drainResponsesStream(stream *openai.OpenAIStreamResult) {
	go func() {
		for range stream.Chan() {
		}
	}()
}

// failureSequence returns the sequence number a native failure terminal appends:
// one past the last event the stream carried, or -1 when it carried none (the
// failure frame then omits the field instead of fabricating a sequence).
func failureSequence(last int64) int64 {
	if last < 0 {
		return -1
	}
	return last + 1
}

// openedModelOrDefault returns the model the stream opened with, falling back to
// the requested public model.
func openedModelOrDefault(opened, fallback string) string {
	if strings.TrimSpace(opened) != "" {
		return opened
	}
	return fallback
}
