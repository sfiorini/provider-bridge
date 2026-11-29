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
	_, orderedErr := s.coordinate(r.Context(), plan, func(ctx context.Context, member attemptMember, owner string) (bool, *attemptFailure) {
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
			return s.stageCoreOutcome(ctx, outcome, rt, &coreOutcome)
		}

		header, protocol := stagedWriterProtocol(req.Stream, req.Model)
		stage := newStagedAttemptWriter(w, protocol, header, stageLimitFor(protocol, rt.stageLimit),
			rt.firstContentBudget, rt.now)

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

		committed, failure := stage.Finish()
		if committed && failure != nil {
			// Bytes already reached the client: no second member may
			// contribute. Emit the protocol-native failure terminal.
			writePostCommitFailure(w, failure.Message)
			return true, failure
		}
		return committed, failure
	})

	if orderedErr != nil {
		writeOrderedOpenAIError(w, orderedErr)
		s.onRequestCompleted(req.Model, "", "", requestStart, zeroUsage("adapter", "none"), 0,
			"error", orderedErr.Message)
		return
	}
	if coreOutcome != nil {
		s.renderACPResponses(w, r, req, coreOutcome, record, requestStart)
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
	record mbtrace.Record,
	requestStart time.Time,
) {
	ctx := r.Context()
	if !req.Stream {
		s.renderACPResponsesCollection(w, ctx, req, outcome, record, requestStart)
		return
	}

	clientStream, ok := s.adapterRegistry.GetClientStream(config.ProtocolOpenAIResponse)
	if !ok {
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
	streamAny, err := clientStream.FromCoreStream(ctx, coreReq, outcome.CoreEvents)
	if err != nil {
		writePostCommitFailure(w, "response rendering failed")
		record.Error = traceError("acp_from_core_stream", err)
		s.writeTrace(record)
		return
	}
	stream, ok := streamAny.(*openai.OpenAIStreamResult)
	if !ok {
		writePostCommitFailure(w, "response rendering failed")
		record.Error = traceError("acp_stream_type", fmt.Errorf("unexpected stream result type %T", streamAny))
		s.writeTrace(record)
		return
	}

	// Public model identity: a wrapper reports its own ID and a direct ACP slug
	// reports the requested ID, while billing keeps the actual offer.
	writer := &modelRewriteWriter{dst: w, transform: rewriteResponsesModelFrames(req.Model)}
	var finalResponse *openai.Response
	terminal := ""
	for event := range stream.Chan() {
		switch event.Event {
		case "response.completed", "response.incomplete", "response.failed":
			// The LAST terminal wins: response.failed may follow a lifecycle
			// sequence that was already forwarded.
			terminal = event.Event
			if lifecycle, ok := event.Data.(openai.ResponseLifecycleEvent); ok {
				captured := lifecycle.Response
				finalResponse = &captured
			}
		}
		if err := writeSSE(writer, event); err != nil {
			record.Error = traceError("acp_sse_write", err)
			break
		}
	}
	switch terminal {
	case "response.completed", "response.incomplete":
		if finalResponse == nil {
			// A terminal frame without a Response object is a protocol
			// violation, not a success: never fabricate a completed snapshot.
			record.Error = map[string]string{"stage": "acp_terminal", "message": "terminal frame carried no Response object"}
			s.writeTrace(record)
			s.onRequestCompletedFor(ctx, req.Model, outcome.Preferred.UpstreamModel, outcome.Preferred.ProviderKey,
				requestStart, zeroUsage(config.ProtocolACP, "none"), 0, "error", "terminal frame carried no response")
			return
		}
		record.OpenAIResponse = finalResponse
		s.writeTrace(record)
		s.recordACPCompletion(req.Model, outcome, coreUsageFromOpenAIResponse(finalResponse), requestStart)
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
	record mbtrace.Record,
	requestStart time.Time,
) {
	clientAdapter, ok := s.adapterRegistry.GetClient(config.ProtocolOpenAIResponse)
	if !ok || outcome.CoreResp == nil {
		writeOrderedOpenAIError(w, &orderedError{
			Kind:    orderedErrTerminal,
			Status:  http.StatusInternalServerError,
			Message: "no client adapter is registered for the Responses inbound",
		})
		return
	}
	rendered, err := clientAdapter.FromCoreResponse(ctx, outcome.CoreResp)
	if err != nil {
		writeOrderedOpenAIError(w, &orderedError{
			Kind:    orderedErrTerminal,
			Status:  http.StatusBadGateway,
			Message: "the ACP result could not be rendered as a Response",
		})
		record.Error = traceError("acp_from_core_response", err)
		s.writeTrace(record)
		return
	}
	response, _ := rendered.(*openai.Response)
	record.OpenAIResponse = rendered
	s.writeTrace(record)
	writeJSON(w, http.StatusOK, rendered)
	s.recordACPCompletion(req.Model, outcome, coreUsageFromOpenAIResponse(response), requestStart)
}

// recordACPCompletion records one consumer completion for a committed ACP
// attempt. Measured usage is billed; absent usage is reported as unmeasured and
// never priced as zero tokens.
func (s *Server) recordACPCompletion(modelAlias string, outcome *coreUpstreamOutcome, usage format.CoreUsage, requestStart time.Time) {
	if outcome == nil {
		return
	}
	// Only a measured report from a trusted provenance is billable: absent usage
	// and a diagnostic source never become a bill.
	if outcome.OmitUsage || !usage.Billable() {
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

// coreUsageFromOpenAIResponse reads the usage a rendered Response reported.
// Absent usage stays absent: a Response with no usage object measured nothing,
// and is never accounting input equal to zero tokens.
func coreUsageFromOpenAIResponse(response *openai.Response) format.CoreUsage {
	if response == nil || response.Usage == nil {
		return format.CoreUsage{}
	}
	return format.CoreUsage{
		InputTokens:       response.Usage.InputTokens,
		OutputTokens:      response.Usage.OutputTokens,
		TotalTokens:       response.Usage.TotalTokens,
		CachedInputTokens: response.Usage.InputTokensDetails.CachedTokens,
		Reported:          true,
		Source:            format.UsageProvenanceAgentPrompt,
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
