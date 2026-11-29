// Inbound HTTP handlers for the Anthropic Messages and OpenAI Chat
// Completions endpoints. Both convert their wire requests to Core early and
// share the Core-level upstream executor (executeCoreUpstream), inheriting
// model alias/slug resolution, web-search injection, visual orchestration,
// DeepSeek reasoning replay, sessions, tracing, and usage stats.

package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"providerbridge/internal/config"
	"providerbridge/internal/format"
	"providerbridge/internal/protocol/anthropic"
	"providerbridge/internal/protocol/chat"
	"providerbridge/internal/protocol/openai"
	"providerbridge/internal/service/stats"
	mbtrace "providerbridge/internal/service/trace"
)

// ============================================================================
// Shared helpers
// ============================================================================

// writeAnthropicError writes an Anthropic-shaped error response.
func writeAnthropicError(w http.ResponseWriter, status int, errType, message string) {
	writeJSON(w, status, map[string]any{
		"type": "error",
		"error": map[string]any{
			"type":    errType,
			"message": message,
		},
	})
}

// inboundAnthropicErrorType maps an error to the Anthropic error type.
func inboundAnthropicErrorType(status int) string {
	switch {
	case status == http.StatusBadRequest:
		return "invalid_request_error"
	case status == http.StatusUnauthorized:
		return "authentication_error"
	case status == http.StatusNotFound:
		return "not_found_error"
	case status == http.StatusRequestEntityTooLarge:
		return "request_too_large"
	case status == http.StatusTooManyRequests:
		return "rate_limit_error"
	case status >= 500:
		return "api_error"
	default:
		return "api_error"
	}
}

// recordInboundCompletion logs completion, records stats, and notifies
// plugins for an inbound request served from a Core result. reported says the
// rendered usage (including a real all-zero report) was measured; when it is
// false the usage is unknown and is never logged, priced or stored as zero
// tokens.
func (s *Server) recordInboundCompletion(
	modelAlias string,
	outcome *coreUpstreamOutcome,
	usage format.CoreUsage,
	reported bool,
	requestStart time.Time,
	stream bool,
) {
	// Only a measured report from a trusted provenance is billable: an absent
	// report and a diagnostic one (the agent's context-window occupancy) never
	// become consumer usage, accounting or cost.
	reported = reported && !outcome.OmitUsage && usage.Billable()
	pm := s.pricingManager(outcome)
	if s.pluginRegistry != nil {
		freshInput := usage.InputTokens - usage.CachedInputTokens
		if freshInput < 0 {
			freshInput = 0
		}
		billingUsage := stats.BillingUsage{
			FreshInputTokens:     freshInput,
			OutputTokens:         usage.OutputTokens,
			CacheReadInputTokens: usage.CachedInputTokens,
		}
		if !reported {
			billingUsage = stats.BillingUsage{}
		}
		reqCost := computeCostWithProviderPricing(pm, s.stats, modelAlias, outcome.Preferred.UpstreamModel, outcome.Preferred.ProviderKey, billingUsage)

		status := "success"
		pathLabel := "non-streaming"
		if stream {
			pathLabel = "streaming"
		}
		slog.Info("request completed",
			"request_model", modelAlias,
			"actual_model", outcome.Preferred.UpstreamModel,
			"provider", outcome.Preferred.ProviderKey,
			"inbound", pathLabel,
			"usage_reported", reported,
			"input_total", usage.InputTokens,
			"input_cached_tokens", usage.CachedInputTokens,
			"output_tokens", usage.OutputTokens,
			"request_cost", reqCost,
			"duration", time.Since(requestStart),
		)

		pluginUsage := usageFromAnthropic(outcome.Preferred.Protocol, "core", usage, true)
		if !reported {
			// An ACP turn that reported no usage must not reach consumers as a
			// measured zero.
			pluginUsage = zeroUsage(outcome.Preferred.Protocol, "none")
		}
		s.onRequestCompleted(
			modelAlias, outcome.Preferred.UpstreamModel, outcome.Preferred.ProviderKey,
			requestStart, pluginUsage, reqCost, status, "",
		)

		if s.stats != nil && reported {
			// Accounting records measured usage only: absent usage (an ACP turn
			// that reported none) is never recorded as a measured zero, while a
			// verified zero report is recorded as the zero it was measured to be.
			s.stats.Record(modelAlias, outcome.Preferred.UpstreamModel, stats.Usage{
				InputTokens:          usage.InputTokens,
				OutputTokens:         usage.OutputTokens,
				CacheReadInputTokens: usage.CachedInputTokens,
			})
		}
	}
}

// inboundErrorCompletion records a failed inbound request for metrics.
func (s *Server) inboundErrorCompletion(modelAlias string, requestStart time.Time, errMsg string) {
	s.onRequestCompleted(modelAlias, "", "", requestStart, zeroUsage("inbound", "none"), 0, "error", errMsg)
}

// inboundStreamVerdict reports what the consumer ACTUALLY received on a
// streamed inbound. A commit only proves bytes were staged and flushed; it says
// nothing about whether the turn reached a validated terminal.
type inboundStreamVerdict struct {
	// Terminal names the validated success terminal that reached the client
	// ("message_stop", "finish_reason"), or "" when none did.
	Terminal string
	// Failed records that an upstream failure envelope was delivered.
	Failed bool
	// ClientGone records that the destination rejected a write: nothing more
	// could be delivered, and a downstream disconnect never penalizes health.
	ClientGone bool
	// Message is the failure detail, when the upstream supplied one.
	Message string
}

// failed reports whether the turn must be accounted as a failure.
func (v inboundStreamVerdict) failed() bool {
	return v.ClientGone || v.Failed || v.Terminal == ""
}

// settleInboundStream settles one committed stream attempt exactly once, from
// the only evidence that exists: the terminal the consumer received.
//
//   - client gone  → the probe lease is released and NOTHING is recorded: a
//     disconnect is not evidence about the upstream;
//   - failure or no terminal → the offer cools and the completion is an error;
//   - validated success terminal → health clears and the measured usage bills.
//
// A nil settlement (the single-provider path) only affects completion
// accounting, which must still never report a failed turn as a success.
func (s *Server) settleInboundStream(
	modelAlias string,
	outcome *coreUpstreamOutcome,
	settlement *healthSettlement,
	verdict inboundStreamVerdict,
	usage format.CoreUsage,
	reported bool,
	requestStart time.Time,
	stream bool,
) {
	switch {
	case verdict.ClientGone:
		settlement.Abandon()
		s.inboundStreamFailureCompletion(modelAlias, outcome, requestStart,
			"client disconnected before the terminal was delivered")
	case verdict.Failed || verdict.Terminal == "":
		message := verdict.Message
		if message == "" {
			message = "upstream stream ended without a terminal event"
		}
		settlement.Fail(&attemptFailure{Kind: failureTransient, Message: message})
		s.inboundStreamFailureCompletion(modelAlias, outcome, requestStart, message)
	default:
		settlement.Success()
		s.recordInboundCompletion(modelAlias, outcome, usage, reported, requestStart, stream)
	}
}

// settleInboundCollection settles one COLLECTED (buffered) Core attempt exactly
// once, from the only evidence that exists: the body the consumer received.
//
// Nothing reached the consumer before the write, so the settlement stays deferred
// until it succeeds. A write that failed is a DOWNSTREAM DISCONNECT: the probe
// lease is released, health is untouched and nothing is billed, because a client
// that went away is not evidence about the upstream. Only a body the consumer
// received whole settles success and bills its measured usage.
func (s *Server) settleInboundCollection(
	ctx context.Context,
	modelAlias string,
	outcome *coreUpstreamOutcome,
	settlement *healthSettlement,
	usage format.CoreUsage,
	reported bool,
	requestStart time.Time,
	writeErr error,
) {
	if writeErr == nil {
		writeErr = ctx.Err()
	}
	if writeErr != nil {
		if errors.Is(writeErr, errCollectedEncode) {
			// Nothing reached the wire: the body could not be rendered. Health is
			// still not penalized (the upstream answered correctly), but the failure
			// is a bridge bug and is logged as one.
			slog.Error("collected response could not be encoded", "model", modelAlias, "error", writeErr)
		}
		settlement.Abandon()
		s.inboundStreamFailureCompletion(modelAlias, outcome, requestStart,
			"the collected body was not delivered: "+writeErr.Error())
		return
	}
	settlement.Success()
	s.recordInboundCompletion(modelAlias, outcome, usage, reported, requestStart, false)
}

// inboundStreamFailureCompletion records a streamed turn the consumer saw fail.
// Its usage is never billed: a turn that never delivered a validated terminal is
// not a completion, so its counts cannot be attributed to a delivered answer.
func (s *Server) inboundStreamFailureCompletion(modelAlias string, outcome *coreUpstreamOutcome, requestStart time.Time, message string) {
	protocol := "inbound"
	upstreamModel, providerKey := "", ""
	if outcome != nil {
		protocol = outcome.Preferred.Protocol
		upstreamModel = outcome.Preferred.UpstreamModel
		providerKey = outcome.Preferred.ProviderKey
	}
	s.onRequestCompleted(modelAlias, upstreamModel, providerKey, requestStart,
		zeroUsage(protocol, "none"), 0, "error", message)
}

// ============================================================================
// Anthropic Messages inbound
// ============================================================================

// handleAnthropicMessages serves POST /v1/messages.
func (s *Server) handleAnthropicMessages(w http.ResponseWriter, r *http.Request) {
	r = r.WithContext(withRequestCorrelation(r.Context(), r))
	log := slog.Default().With("path", "/v1/messages", "method", r.Method,
		"request_id", requestCorrelationFrom(r.Context()))
	requestStart := time.Now()

	if r.Method != http.MethodPost {
		writeAnthropicError(w, http.StatusMethodNotAllowed, "invalid_request_error", "only POST requests are supported")
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, 100<<20))
	if err != nil {
		log.Error("failed to read request body", "error", err)
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", "failed to read request body")
		return
	}

	anthReq, err := anthropic.ParseMessageRequest(body)
	if err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}

	modelAlias := anthReq.Model
	sess := s.sessionForRequest(r)

	record := mbtrace.Record{
		HTTPRequest:      mbtrace.NewHTTPRequest(r),
		AnthropicRequest: anthReq,
		Model:            modelAlias,
	}
	defer func() {
		s.writeTrace(record)
	}()

	// One pinned runtime snapshot serves the whole request: resolution, member
	// planning, execution and completion pricing.
	snap := s.pinRequestSnapshot()
	route, err := s.resolveModelInSnapshot(snap, modelAlias)
	if err != nil {
		log.Warn("model resolution failed", "model", modelAlias, "error", err)
		if noMember, isNoMember := asNoAvailableMember(err); isNoMember {
			writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", noMember.Error())
			s.inboundErrorCompletion(modelAlias, requestStart, "model_unavailable")
			return
		}
		writeAnthropicError(w, http.StatusNotFound, "not_found_error", err.Error())
		s.inboundErrorCompletion(modelAlias, requestStart, "resolve_model")
		return
	}

	clientAdapter, ok := s.adapterRegistry.GetClient(anthropic.ClientProtocolID)
	if !ok {
		writeAnthropicError(w, http.StatusInternalServerError, "api_error", "inbound adapter not available")
		s.inboundErrorCompletion(modelAlias, requestStart, "client_adapter")
		return
	}

	coreReq, err := clientAdapter.ToCoreRequest(r.Context(), anthReq)
	if err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		s.inboundErrorCompletion(modelAlias, requestStart, "to_core_request")
		return
	}

	var outcome *coreUpstreamOutcome
	var settlement *healthSettlement
	if orderedDispatchRequired(route) {
		// Managed ordered route: the coordinator owns member selection, retry,
		// the commit boundary and the aggregate terminal error. An ACP-only
		// route is ineligible for Messages and yields the native 400 naming
		// max_tokens.
		orderedOutcome, orderedSettlement, orderedErr := s.executeOrderedCoreUpstream(r.Context(), snap, coreReq, modelAlias, route, sess, inboundMessages, nil)
		if orderedErr != nil {
			log.Warn("ordered upstream exhausted", "model", modelAlias, "diagnostic", orderedUpstreamMessage(modelAlias, orderedErr))
			record.Error = traceError("ordered_upstream", fmt.Errorf("%s", orderedUpstreamMessage(modelAlias, orderedErr)))
			writeOrderedAnthropicError(w, orderedErr)
			s.inboundErrorCompletion(modelAlias, requestStart, orderedUpstreamMessage(modelAlias, orderedErr))
			return
		}
		outcome = orderedOutcome
		settlement = orderedSettlement
	} else {
		outcome, err = s.executeCoreUpstream(r.Context(), coreReq, route, modelAlias, sess)
		if err != nil {
			log.Error("upstream execution failed", "error", err)
			record.Error = traceError("core_upstream", err)
			writeAnthropicError(w, http.StatusBadGateway, inboundAnthropicErrorType(http.StatusBadGateway), err.Error())
			s.inboundErrorCompletion(modelAlias, requestStart, "core_upstream")
			return
		}
	}
	publicModel := orderedPublicModel(route, modelAlias)

	if anthReq.Stream {
		streamAdapter, ok := s.adapterRegistry.GetClientStream(anthropic.ClientProtocolID)
		if !ok {
			settlement.Fail(&attemptFailure{Kind: failureInternal, Message: "inbound stream adapter not available"})
			writeAnthropicError(w, http.StatusInternalServerError, "api_error", "inbound stream adapter not available")
			s.inboundErrorCompletion(modelAlias, requestStart, "client_stream_adapter")
			return
		}
		streamAny, err := streamAdapter.FromCoreStream(r.Context(), coreReq, outcome.CoreEvents)
		if err != nil {
			settlement.Fail(&attemptFailure{Kind: failureInternal, Message: "response rendering failed: " + err.Error()})
			writeAnthropicError(w, http.StatusInternalServerError, "api_error", err.Error())
			s.inboundErrorCompletion(modelAlias, requestStart, "from_core_stream")
			return
		}
		streamResult, ok := streamAny.(*anthropic.AnthropicStreamResult)
		if !ok {
			settlement.Fail(&attemptFailure{Kind: failureInternal, Message: "unexpected stream result type"})
			writeAnthropicError(w, http.StatusInternalServerError, "api_error", "unexpected stream result type")
			s.inboundErrorCompletion(modelAlias, requestStart, "stream_type")
			return
		}
		usage, verdict := s.writeAnthropicSSE(w, r, streamResult, record, outcome, publicModel)
		// The Anthropic wire always carries a usage object, so the rendered
		// counts cannot say whether the upstream measured anything. The Core
		// stream is the evidence: an upstream that omitted usage (or an ACP turn
		// that reported none) is ABSENT usage and must never be billed as a
		// measured zero, while a reported all-zero usage object stays measured.
		streamUsage, reported := outcome.StreamUsage()
		if reported {
			usage = streamUsage
		} else {
			usage = format.CoreUsage{}
		}
		reported = reported && !outcome.OmitUsage
		s.settleInboundStream(modelAlias, outcome, settlement, verdict, usage, reported, requestStart, true)
		return
	}

	respAny, err := clientAdapter.FromCoreResponse(r.Context(), outcome.CoreResp)
	if err != nil {
		log.Error("failed to convert response", "error", err)
		record.Error = traceError("from_core_response", err)
		settlement.Fail(&attemptFailure{Kind: failureInternal, Message: "response rendering failed: " + err.Error()})
		writeAnthropicError(w, http.StatusBadGateway, "api_error", err.Error())
		s.inboundErrorCompletion(modelAlias, requestStart, "from_core_response")
		return
	}
	msgResp, ok := respAny.(*anthropic.MessageResponse)
	if !ok {
		settlement.Fail(&attemptFailure{Kind: failureInternal, Message: "unexpected response type"})
		writeAnthropicError(w, http.StatusInternalServerError, "api_error", "unexpected response type")
		s.inboundErrorCompletion(modelAlias, requestStart, "response_type")
		return
	}
	if publicModel != "" {
		// Public identity is the requested wrapper; the actual offer stays in
		// the internal usage/billing records.
		msgResp.Model = publicModel
	}

	record.UpstreamRequest = msgResp
	writeErr := writeCollectedJSON(r.Context(), w, http.StatusOK, msgResp)
	// Usage presence comes from the Core response the adapter produced from the
	// upstream wire: an upstream that omitted usage reported nothing, and that
	// absence is never recorded as a measured zero.
	usage := format.CoreUsage{}
	reported := false
	if outcome.CoreResp != nil {
		usage = outcome.CoreResp.Usage
		reported = usage.Present()
	}
	// A buffered (non-streaming) attempt settles health and accounting only once
	// the whole body reached the consumer. A failed write is a disconnect: the
	// probe is abandoned and nothing is billed.
	s.settleInboundCollection(r.Context(), modelAlias, outcome, settlement, usage, reported && !outcome.OmitUsage, requestStart, writeErr)
}

// handleAnthropicCountTokens serves POST /v1/messages/count_tokens with a
// character-based estimate. Exact counting is optional for clients; Claude
// Code falls back to its own estimate when the endpoint is absent.
func (s *Server) handleAnthropicCountTokens(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeAnthropicError(w, http.StatusMethodNotAllowed, "invalid_request_error", "only POST requests are supported")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 100<<20))
	if err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", "failed to read request body")
		return
	}
	var payload struct {
		Messages json.RawMessage `json:"messages"`
		System   json.RawMessage `json:"system"`
		Tools    json.RawMessage `json:"tools"`
	}
	_ = json.Unmarshal(body, &payload)
	estimate := (len(payload.Messages) + len(payload.System) + len(payload.Tools)) / 4
	writeJSON(w, http.StatusOK, map[string]any{"input_tokens": estimate})
}

// writeAnthropicSSE writes the Anthropic SSE stream and returns the final usage
// extracted from the stream events plus the verdict on what the consumer
// actually received.
func (s *Server) writeAnthropicSSE(
	w http.ResponseWriter,
	r *http.Request,
	result *anthropic.AnthropicStreamResult,
	record mbtrace.Record,
	outcome *coreUpstreamOutcome,
	publicModel string,
) (format.CoreUsage, inboundStreamVerdict) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)

	verdict := inboundStreamVerdict{}
	// A success terminal is only delivered when BOTH halves of the Anthropic end
	// of turn reached the client: the message_delta carrying the stop reason and
	// the message_stop frame. Either one alone is a truncated stream.
	sawStopReason, sawStop := false, false
	for ev := range result.Chan() {
		applyAnthropicPublicModel(publicModel, &ev)
		if verdict.Terminal != "" {
			// Nothing follows the validated terminal of a managed stream.
			continue
		}
		if ev.Type == "error" {
			verdict.Failed = true
			if ev.Error != nil && ev.Error.Message != "" {
				verdict.Message = ev.Error.Message
			}
		}
		if err := writeSSE(w, openai.StreamEvent{Event: ev.Type, Data: ev}); err != nil {
			slog.Default().Warn("SSE write failed; aborting stream", "error", err)
			verdict.ClientGone = true
			break
		}
		switch ev.Type {
		case "message_delta":
			if ev.Delta.StopReason != "" {
				sawStopReason = true
			}
		case "message_stop":
			sawStop = true
		}
		if sawStop && sawStopReason {
			verdict.Terminal = "message_stop"
		}
	}
	if verdict.ClientGone {
		// The adapter goroutine blocks on its output channel until someone reads
		// it; draining lets FinalUsage/Buffer finish instead of hanging the
		// handler after a disconnected client.
		drainAnthropicStream(result)
	}

	finalUsage := result.FinalUsage()
	coreUsage := format.CoreUsage{
		InputTokens:       finalUsage.InputTokens,
		OutputTokens:      finalUsage.OutputTokens,
		TotalTokens:       finalUsage.InputTokens + finalUsage.OutputTokens,
		CachedInputTokens: finalUsage.CacheReadInputTokens,
	}

	// DeepSeek reasoning replay: cache reasoning from chat upstream streams.
	if outcome != nil && outcome.ProviderBuf != nil && outcome.Preferred.Protocol == config.ProtocolOpenAIChat {
		s.cacheChatStreamReasoning(outcome, r)
	}

	// Trace capture.
	if s.tracer != nil && s.tracer.Enabled() {
		var anthBuf []anthropic.StreamEvent
		for _, raw := range result.Buffer() {
			if ev, ok := raw.(anthropic.StreamEvent); ok {
				anthBuf = append(anthBuf, ev)
			}
		}
		record.AnthropicStreamEvents = anthBuf
	}

	return coreUsage, verdict
}

// drainAnthropicStream reads and discards an abandoned client stream so the
// adapter goroutine can finish instead of blocking on a full channel.
func drainAnthropicStream(result *anthropic.AnthropicStreamResult) {
	go func() {
		for range result.Chan() {
		}
	}()
}

// cacheChatStreamReasoning extracts reasoning + tool call ids from the chat
// provider buffer and caches them for DeepSeek thinking replay.
func (s *Server) cacheChatStreamReasoning(outcome *coreUpstreamOutcome, r *http.Request) {
	sess := s.sessionForRequest(r)
	if sess == nil || outcome.ProviderBuf == nil {
		return
	}
	raw := outcome.ProviderBuf()
	var streamReasoning string
	var toolCallIDs []string
	seen := make(map[string]struct{})
	for _, item := range raw {
		chunk, ok := item.(chat.ChatStreamChunk)
		if !ok {
			continue
		}
		for _, sc := range chunk.Choices {
			if sc.Delta.ReasoningContent != "" {
				streamReasoning += sc.Delta.ReasoningContent
			}
			for _, tc := range sc.Delta.ToolCalls {
				if tc.ID == "" {
					continue
				}
				if _, dup := seen[tc.ID]; dup {
					continue
				}
				seen[tc.ID] = struct{}{}
				toolCallIDs = append(toolCallIDs, tc.ID)
			}
		}
	}
	if streamReasoning != "" && len(toolCallIDs) > 0 {
		cacheReasoningForChat(sess, toolCallIDs, streamReasoning)
	}
}

// ============================================================================
// OpenAI Chat Completions inbound
// ============================================================================

// handleChatCompletions serves POST /v1/chat/completions.
func (s *Server) handleChatCompletions(w http.ResponseWriter, r *http.Request) {
	r = r.WithContext(withRequestCorrelation(r.Context(), r))
	log := slog.Default().With("path", "/v1/chat/completions", "method", r.Method,
		"request_id", requestCorrelationFrom(r.Context()))
	requestStart := time.Now()

	if r.Method != http.MethodPost {
		payload := openai.ErrorResponse{Error: openai.ErrorObject{
			Message: "only POST requests are supported", Type: "invalid_request_error", Code: "method_not_allowed",
		}}
		writeOpenAIError(w, http.StatusMethodNotAllowed, payload)
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, 100<<20))
	if err != nil {
		log.Error("failed to read request body", "error", err)
		payload := openai.ErrorResponse{Error: openai.ErrorObject{
			Message: "failed to read request body", Type: "invalid_request_error",
		}}
		writeOpenAIError(w, http.StatusBadRequest, payload)
		return
	}

	chatReq, err := chat.ParseChatCompletionsRequest(body)
	if err != nil {
		payload := openai.ErrorResponse{Error: openai.ErrorObject{
			Message: err.Error(), Type: "invalid_request_error", Code: "invalid_request",
		}}
		writeOpenAIError(w, http.StatusBadRequest, payload)
		return
	}

	modelAlias := chatReq.Model
	sess := s.sessionForRequest(r)

	record := mbtrace.Record{
		HTTPRequest: mbtrace.NewHTTPRequest(r),
		ChatRequest: chatReq,
		Model:       modelAlias,
	}
	defer func() {
		s.writeTrace(record)
	}()

	// One pinned runtime snapshot serves the whole request: resolution, member
	// planning, execution and completion pricing.
	snap := s.pinRequestSnapshot()
	route, err := s.resolveModelInSnapshot(snap, modelAlias)
	if err != nil {
		log.Warn("model resolution failed", "model", modelAlias, "error", err)
		if noMember, isNoMember := asNoAvailableMember(err); isNoMember {
			writeOpenAIError(w, http.StatusBadRequest, openaiErrorPayload("invalid_request_error", "model_unavailable", noMember.Error()))
			s.inboundErrorCompletion(modelAlias, requestStart, "model_unavailable")
			return
		}
		payload := openai.ErrorResponse{Error: openai.ErrorObject{
			Message: err.Error(), Type: "invalid_request_error", Code: "model_not_found",
		}}
		writeOpenAIError(w, http.StatusNotFound, payload)
		s.inboundErrorCompletion(modelAlias, requestStart, "resolve_model")
		return
	}

	clientAdapter, ok := s.adapterRegistry.GetClient(chat.ClientProtocolID)
	if !ok {
		payload := openai.ErrorResponse{Error: openai.ErrorObject{
			Message: "inbound adapter not available", Type: "server_error",
		}}
		writeOpenAIError(w, http.StatusInternalServerError, payload)
		s.inboundErrorCompletion(modelAlias, requestStart, "client_adapter")
		return
	}

	coreReq, err := clientAdapter.ToCoreRequest(r.Context(), chatReq)
	if err != nil {
		payload := openai.ErrorResponse{Error: openai.ErrorObject{
			Message: err.Error(), Type: "invalid_request_error", Code: "conversion_error",
		}}
		writeOpenAIError(w, http.StatusBadRequest, payload)
		s.inboundErrorCompletion(modelAlias, requestStart, "to_core_request")
		return
	}

	var outcome *coreUpstreamOutcome
	var settlement *healthSettlement
	if orderedDispatchRequired(route) {
		orderedOutcome, orderedSettlement, orderedErr := s.executeOrderedCoreUpstream(r.Context(), snap, coreReq, modelAlias, route, sess, inboundChat, body)
		if orderedErr != nil {
			log.Warn("ordered upstream exhausted", "model", modelAlias, "diagnostic", orderedUpstreamMessage(modelAlias, orderedErr))
			record.Error = traceError("ordered_upstream", fmt.Errorf("%s", orderedUpstreamMessage(modelAlias, orderedErr)))
			writeOrderedOpenAIError(w, orderedErr)
			s.inboundErrorCompletion(modelAlias, requestStart, orderedUpstreamMessage(modelAlias, orderedErr))
			return
		}
		outcome = orderedOutcome
		settlement = orderedSettlement
	} else {
		outcome, err = s.executeCoreUpstream(r.Context(), coreReq, route, modelAlias, sess)
		if err != nil {
			log.Error("upstream execution failed", "error", err)
			record.Error = traceError("core_upstream", err)
			payload := openai.ErrorResponse{Error: openai.ErrorObject{
				Message: err.Error(), Type: "server_error", Code: "provider_error",
			}}
			writeOpenAIError(w, http.StatusBadGateway, payload)
			s.inboundErrorCompletion(modelAlias, requestStart, "core_upstream")
			return
		}
	}
	publicModel := orderedPublicModel(route, modelAlias)

	if chatReq.Stream {
		streamAdapter, ok := s.adapterRegistry.GetClientStream(chat.ClientProtocolID)
		if !ok {
			settlement.Fail(&attemptFailure{Kind: failureInternal, Message: "inbound stream adapter not available"})
			payload := openai.ErrorResponse{Error: openai.ErrorObject{
				Message: "inbound stream adapter not available", Type: "server_error",
			}}
			writeOpenAIError(w, http.StatusInternalServerError, payload)
			s.inboundErrorCompletion(modelAlias, requestStart, "client_stream_adapter")
			return
		}
		streamAny, err := streamAdapter.FromCoreStream(r.Context(), coreReq, outcome.CoreEvents)
		if err != nil {
			settlement.Fail(&attemptFailure{Kind: failureInternal, Message: "response rendering failed: " + err.Error()})
			payload := openai.ErrorResponse{Error: openai.ErrorObject{
				Message: err.Error(), Type: "server_error", Code: "conversion_error",
			}}
			writeOpenAIError(w, http.StatusInternalServerError, payload)
			s.inboundErrorCompletion(modelAlias, requestStart, "from_core_stream")
			return
		}
		streamResult, ok := streamAny.(*chat.ChatClientStreamResult)
		if !ok {
			settlement.Fail(&attemptFailure{Kind: failureInternal, Message: "unexpected stream result type"})
			payload := openai.ErrorResponse{Error: openai.ErrorObject{
				Message: "unexpected stream result type", Type: "server_error",
			}}
			writeOpenAIError(w, http.StatusInternalServerError, payload)
			s.inboundErrorCompletion(modelAlias, requestStart, "stream_type")
			return
		}
		usage, reported, verdict := s.writeChatSSE(w, streamResult, record, publicModel)
		if s.tracer != nil && s.tracer.Enabled() && outcome.ProviderBuf != nil {
			var providerChunks []chat.ChatStreamChunk
			for _, raw := range outcome.ProviderBuf() {
				if chunk, ok := raw.(chat.ChatStreamChunk); ok {
					providerChunks = append(providerChunks, chunk)
				}
			}
			if len(providerChunks) > 0 {
				record.ChatStreamEvents = providerChunks
			}
		}
		s.cacheChatStreamReasoning(outcome, r)
		s.settleInboundStream(modelAlias, outcome, settlement, verdict, usage, reported, requestStart, true)
		return
	}

	respAny, err := clientAdapter.FromCoreResponse(r.Context(), outcome.CoreResp)
	if err != nil {
		log.Error("failed to convert response", "error", err)
		record.Error = traceError("from_core_response", err)
		settlement.Fail(&attemptFailure{Kind: failureInternal, Message: "response rendering failed: " + err.Error()})
		payload := openai.ErrorResponse{Error: openai.ErrorObject{
			Message: err.Error(), Type: "server_error", Code: "conversion_error",
		}}
		writeOpenAIError(w, http.StatusBadGateway, payload)
		s.inboundErrorCompletion(modelAlias, requestStart, "from_core_response")
		return
	}
	chatResp, ok := respAny.(*chat.ChatResponse)
	if !ok {
		settlement.Fail(&attemptFailure{Kind: failureInternal, Message: "unexpected response type"})
		payload := openai.ErrorResponse{Error: openai.ErrorObject{
			Message: "unexpected response type", Type: "server_error",
		}}
		writeOpenAIError(w, http.StatusInternalServerError, payload)
		s.inboundErrorCompletion(modelAlias, requestStart, "response_type")
		return
	}
	if publicModel != "" {
		chatResp.Model = publicModel
	}

	record.ChatResponse = chatResp
	writeErr := writeCollectedJSON(r.Context(), w, http.StatusOK, chatResp)

	// Presence, not magnitude: an included usage object is a measurement even
	// when every count is zero, and an omitted one is absent.
	usage := format.CoreUsage{}
	if chatResp.Usage != nil {
		usage = chatUsageToCore(chatResp.Usage)
	}
	// A buffered (non-streaming) attempt settles health and accounting only once
	// the whole body reached the consumer: a failed write is a downstream
	// disconnect, so the probe is abandoned and nothing is billed.
	s.settleInboundCollection(r.Context(), modelAlias, outcome, settlement, usage, chatResp.Usage != nil, requestStart, writeErr)
}

// chatUsageToCore maps the Chat wire usage shape onto Core usage. The counts are
// a MEASUREMENT of a usage object that was actually present (the callers only
// call it for a non-nil usage), so an all-zero report stays a measured zero
// instead of collapsing into absence.
func chatUsageToCore(usage *chat.Usage) format.CoreUsage {
	out := format.CoreUsage{
		InputTokens:  usage.PromptTokens,
		OutputTokens: usage.CompletionTokens,
		TotalTokens:  usage.TotalTokens,
		Reported:     true,
		Source:       format.UsageProvenanceUpstream,
	}
	if usage.PromptTokensDetails != nil {
		out.CachedInputTokens = usage.PromptTokensDetails.CachedTokens
	}
	return out
}

// writeChatSSE writes the Chat Completions SSE stream and returns the final
// usage, whether it was reported, and the verdict on what the consumer actually
// received.
func (s *Server) writeChatSSE(
	w http.ResponseWriter,
	result *chat.ChatClientStreamResult,
	record mbtrace.Record,
	publicModel string,
) (format.CoreUsage, bool, inboundStreamVerdict) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)

	var usage format.CoreUsage
	reported := false
	verdict := inboundStreamVerdict{}
	for chunk := range result.Chan() {
		chunk = applyChatPublicModel(publicModel, chunk)
		// Accounting uses the measured usage whether or not the caller asked for
		// it on the wire. A chunk with no usage means the stream never measured
		// any: accounting must record absence, not zero.
		if recorded := chunk.Usage; recorded != nil {
			usage = chatUsageToCore(recorded)
			reported = true
		} else if recorded := chunk.AccountingUsage; recorded != nil {
			usage = chatUsageToCore(recorded)
			reported = true
		}
		if chunk.Error != nil {
			verdict.Failed = true
			if chunk.Error.Message != "" {
				verdict.Message = chunk.Error.Message
			}
		}
		payload, err := json.Marshal(chunk)
		if err != nil {
			continue
		}
		if _, err := w.Write([]byte("data: " + string(payload) + "\n\n")); err != nil {
			slog.Default().Warn("SSE write failed; aborting stream", "error", err)
			verdict.ClientGone = true
			break
		}
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		for _, choice := range chunk.Choices {
			if choice.FinishReason != "" {
				verdict.Terminal = "finish_reason"
			}
		}
	}
	if verdict.ClientGone {
		drainChatStream(result)
	}
	// Terminal marker required by the Chat Completions streaming protocol. It is
	// NOT a success signal: a stream that carried an error envelope or never
	// delivered a finish_reason ends without it, so a client cannot mistake a
	// failed turn for a completed one.
	if !verdict.failed() {
		// The marker is part of the delivered turn: if it could not be written the
		// consumer never received the end of the stream, so the attempt is NOT a
		// success — a rejected [DONE] write used to be discarded while the turn was
		// still accounted (and settled) as delivered.
		if _, err := w.Write([]byte("data: [DONE]\n\n")); err != nil {
			slog.Default().Warn("SSE [DONE] write failed; the turn was not delivered", "error", err)
			verdict.ClientGone = true
		} else if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
	}
	// A stream that ended without an upstream finish_reason is a TRUNCATED turn,
	// not an empty success: the consumer is told with ONE error envelope (and no
	// [DONE]) instead of being left with a stream that merely stops.
	if verdict.Terminal == "" && !verdict.Failed && !verdict.ClientGone {
		message := "upstream stream ended without a finish_reason"
		verdict.Failed = true
		verdict.Message = message
		envelope := chat.ChatStreamChunk{Error: &chat.ChatStreamError{Message: message, Type: "server_error"}}
		if payload, err := json.Marshal(envelope); err == nil {
			if _, err := w.Write([]byte("data: " + string(payload) + "\n\n")); err != nil {
				slog.Default().Warn("SSE error envelope write failed", "error", err)
				verdict.ClientGone = true
			} else if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
		}
	}

	// Trace capture.
	if s.tracer != nil && s.tracer.Enabled() {
		var chatBuf []chat.ChatStreamChunk
		for _, raw := range result.Buffer() {
			if chunk, ok := raw.(chat.ChatStreamChunk); ok {
				chatBuf = append(chatBuf, chunk)
			}
		}
		record.ChatStreamEvents = chatBuf
	}

	return usage, reported, verdict
}

// drainChatStream reads and discards an abandoned client stream so the adapter
// goroutine can finish instead of blocking on a full channel.
func drainChatStream(result *chat.ChatClientStreamResult) {
	go func() {
		for range result.Chan() {
		}
	}()
}
