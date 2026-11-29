package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"providerbridge/internal/config"
	"providerbridge/internal/extension/plugin"
	"providerbridge/internal/logger"
	"providerbridge/internal/protocol/openai"
	"providerbridge/internal/service/provider"
	"providerbridge/internal/service/stats"

	mbtrace "providerbridge/internal/service/trace"
)

func (server *Server) onRequestCompleted(model, actualModel, providerKey string, startTime time.Time, usage plugin.RequestUsage, cost float64, status, errMsg string) {
	if server.pluginRegistry == nil {
		return
	}
	inputTokens := usage.NormalizedInputTokens
	outputTokens := usage.NormalizedOutputTokens
	cacheCreation := usage.NormalizedCacheCreation
	cacheRead := usage.NormalizedCacheRead
	server.pluginRegistry.OnRequestCompleted(
		&plugin.RequestContext{ModelAlias: model},
		plugin.RequestResult{
			Model:         model,
			ActualModel:   actualModel,
			ProviderKey:   providerKey,
			InputTokens:   inputTokens,
			OutputTokens:  outputTokens,
			CacheCreation: cacheCreation,
			CacheRead:     cacheRead,
			Cost:          cost,
			Duration:      time.Since(startTime),
			Status:        status,
			ErrorMessage:  errMsg,
			Usage:         usage,
		},
	)
}
func (server *Server) handleResponses(writer http.ResponseWriter, request *http.Request) {
	// Attach the request correlation id first: everything this request causes
	// (ACP dispatch, runner acknowledgement, terminal outcome) logs it.
	request = request.WithContext(withRequestCorrelation(request.Context(), request))
	log := slog.Default().With("path", request.URL.Path, "method", request.Method,
		"remote", request.RemoteAddr, "request_id", requestCorrelationFrom(request.Context()))
	log.Debug("request received")
	requestStart := time.Now()
	if request.Method != http.MethodPost {
		log.Warn("method not allowed", "method", request.Method)
		writeOpenAIError(writer, http.StatusMethodNotAllowed, openai.ErrorResponse{Error: openai.ErrorObject{
			Message: "method not allowed",
			Type:    "invalid_request_error",
			Code:    "method_not_allowed",
		}})
		return
	}

	server.sessionForRequest(request)

	body, err := io.ReadAll(request.Body)
	record := mbtrace.Record{HTTPRequest: mbtrace.NewHTTPRequest(request), OpenAIRequest: mbtrace.RawJSONOrString(body)}
	if err != nil {
		log.Error("failed to read request body", "error", err)
		payload := openai.ErrorResponse{Error: openai.ErrorObject{
			Message: "failed to read request body",
			Type:    "invalid_request_error",
			Code:    "invalid_request_body",
		}}
		record.Error = traceError("read_openai_request", err)
		record.OpenAIResponse = payload
		server.writeTrace(record)
		writeOpenAIError(writer, http.StatusBadRequest, payload)
		return
	}

	var responsesRequest openai.ResponsesRequest
	if err := json.Unmarshal(body, &responsesRequest); err != nil {
		log.Warn("invalid JSON body", "error", err)
		payload := openai.ErrorResponse{Error: openai.ErrorObject{
			Message: "invalid JSON body",
			Type:    "invalid_request_error",
			Code:    "invalid_json",
		}}
		record.Error = traceError("decode_openai_request", err)
		record.OpenAIResponse = payload
		server.writeTrace(record)
		writeOpenAIError(writer, http.StatusBadRequest, payload)
		return
	}

	record.Model = responsesRequest.Model
	// ONE pinned runtime snapshot serves this request end to end: resolution,
	// planning, execution and pricing. A reload landing after this point cannot
	// make the request resolve against one graph revision and then dispatch or
	// bill against another.
	snap := server.pinRequestSnapshot()
	resolvedRoute, resolveErr := server.resolveModelInSnapshot(snap, responsesRequest.Model)
	if resolveErr == nil {
		var candidateInfo string
		for i, c := range resolvedRoute.Candidates {
			if i > 0 {
				candidateInfo += ", "
			}
			candidateInfo += c.ProviderKey + "=" + c.UpstreamModel + "(p" + fmt.Sprint(i) + ")"
		}
		log.Debug("route resolution result", "model", responsesRequest.Model, "candidates", candidateInfo)
	}
	if resolveErr != nil {
		if noMember, isNoMember := asNoAvailableMember(resolveErr); isNoMember {
			// The wrapper exists but nothing in it can serve right now: an
			// explicit client error, never a silent redirect to a default.
			log.Warn("wrapper has no available member", "model", responsesRequest.Model, "error", noMember)
			payload := openaiErrorPayload("invalid_request_error", "model_unavailable", noMember.Error())
			record.Error = traceError("model_unavailable", noMember)
			record.OpenAIResponse = payload
			server.writeTrace(record)
			writeOpenAIError(writer, http.StatusBadRequest, payload)
			return
		}
		log.Warn("requested unknown model", "model", responsesRequest.Model)
		payload := openai.ErrorResponse{Error: openai.ErrorObject{
			Message: fmt.Sprintf("unknown model: %q", responsesRequest.Model),
			Type:    "invalid_request_error",
			Code:    "model_not_found",
		}}
		record.Error = traceError("model_not_found", fmt.Errorf("model %q not found", responsesRequest.Model))
		record.OpenAIResponse = payload
		server.writeTrace(record)
		writeOpenAIError(writer, http.StatusNotFound, payload)
		return
	}

	// Filter candidates by request features (e.g., image input).
	filteredCandidates, filterReason := server.filterCandidatesByInput(snap, resolvedRoute.Candidates, responsesRequest.Input)
	if len(filteredCandidates) == 0 {
		log.Warn("no available provider after filtering", "model", responsesRequest.Model, "reason", filterReason)
		// An ordered route filters its members inside the coordinator. If the
		// request still has no member, the caller asked for a capability no
		// member verifies: that is a client error, never an upstream failure.
		status := http.StatusBadGateway
		code := "provider_error"
		message := fmt.Sprintf("no available provider for model %q with the requested features", responsesRequest.Model)
		if orderedDispatchRequired(resolvedRoute) {
			status = http.StatusBadRequest
			code = "unsupported_request"
			message = fmt.Sprintf("model %q has no member that accepts the requested input (%s)", responsesRequest.Model, filterReason)
		}
		payload := openai.ErrorResponse{Error: openai.ErrorObject{
			Message: message,
			Type:    "invalid_request_error",
			Code:    code,
		}}
		record.Error = traceError("provider_filtered", fmt.Errorf("candidates filtered: %s", filterReason))
		record.OpenAIResponse = payload
		server.writeTrace(record)
		writeOpenAIError(writer, status, payload)
		return
	}
	resolvedRoute.Candidates = filteredCandidates
	if filterReason != "" {
		log.Info("candidate filter", "model", responsesRequest.Model, "reason", filterReason)
	}

	// Protocol branch: get preferred candidate.
	preferred, ok := resolvedRoute.Preferred()
	if ok {
		log.Debug("provider selected", "model", responsesRequest.Model, "provider", preferred.ProviderKey, "upstream", preferred.UpstreamModel)
	}
	if !ok {
		log.Error("model resolution produced no available provider", "model", responsesRequest.Model)
		payload := openai.ErrorResponse{Error: openai.ErrorObject{
			Message: fmt.Sprintf("no available provider for model %q", responsesRequest.Model),
			Type:    "server_error",
			Code:    "provider_error",
		}}
		record.Error = traceError("provider_error", fmt.Errorf("no available provider for %q", responsesRequest.Model))
		record.OpenAIResponse = payload
		server.writeTrace(record)
		writeOpenAIError(writer, http.StatusBadGateway, payload)
		return
	}

	// Managed ordered routes: an explicit wrapper, or any route containing an ACP
	// offer (a runner-backed member has no HTTP dispatch path). The coordinator
	// owns member selection, retry and the response commit boundary across every
	// member protocol. Ordinary single-provider HTTP routes keep their existing
	// dispatch untouched.
	if orderedDispatchRequired(resolvedRoute) {
		server.serveOrderedResponses(writer, request, snap, responsesRequest, resolvedRoute, record, requestStart, body)
		return
	}

	if preferred.Protocol == config.ProtocolOpenAIResponse {
		server.handleOpenAIResponse(writer, request, responsesRequest, resolvedRoute.Candidates, record)
		return
	}

	// Adapter dispatch path for all non-OpenAI-Response protocols.
	if server.adapterRegistry != nil {
		if _, ok := server.adapterRegistry.GetProvider(preferred.Protocol); ok {
			server.handleWithAdapters(writer, request, responsesRequest, resolvedRoute)
			return
		}
	}

	// No adapter path available.
	log.Error("no adapter path configured", "model", responsesRequest.Model, "protocol", preferred.Protocol)
	payload := openai.ErrorResponse{Error: openai.ErrorObject{
		Message: fmt.Sprintf("no adapter path configured for protocol %q", preferred.Protocol),
		Type:    "server_error",
		Code:    "adapter_not_configured",
	}}
	record.Error = traceError("no_adapter_path", fmt.Errorf("no adapter path"))
	record.OpenAIResponse = payload
	server.writeTrace(record)
	writeOpenAIError(writer, http.StatusInternalServerError, payload)
	server.onRequestCompletedFor(request.Context(),
		responsesRequest.Model, "", "", requestStart,
		zeroUsage("anthropic", "none"), 0, "error", "no adapter path",
	)
}
func (server *Server) writeTrace(record mbtrace.Record) {
	if server.tracer == nil || !server.tracer.Enabled() {
		return
	}
	requestNumber := server.tracer.NextRequestNumber()

	// Chat category: requests/responses for the openai-chat protocol
	if shouldWriteChatTrace(record) {
		server.writeTraceCategory("Chat", requestNumber, mbtrace.Record{
			HTTPRequest:      record.HTTPRequest,
			Model:            record.Model,
			ChatRequest:      record.ChatRequest,
			ChatResponse:     record.ChatResponse,
			ChatStreamEvents: record.ChatStreamEvents,
			Error:            record.Error,
		})
	}

	if shouldWriteResponseTrace(record) {
		server.writeTraceCategory("Response", requestNumber, mbtrace.Record{
			HTTPRequest:        record.HTTPRequest,
			OpenAIRequest:      record.OpenAIRequest,
			Model:              record.Model,
			OpenAIResponse:     record.OpenAIResponse,
			OpenAIStreamEvents: record.OpenAIStreamEvents,
			UpstreamRequest:    record.UpstreamRequest,
			UpstreamResponse:   record.UpstreamResponse,
			Error:              record.Error,
		})
	}
	if shouldWriteAnthropicTrace(record) {
		server.writeTraceCategory("Anthropic", requestNumber, mbtrace.Record{
			HTTPRequest:           record.HTTPRequest,
			AnthropicRequest:      record.AnthropicRequest,
			Model:                 record.Model,
			AnthropicResponse:     record.AnthropicResponse,
			AnthropicStreamEvents: record.AnthropicStreamEvents,
			Error:                 record.Error,
		})
	}
}
func (server *Server) writeTraceCategory(category string, requestNumber uint64, record mbtrace.Record) {
	if _, err := server.tracer.WriteNumbered(category, requestNumber, record); err != nil && server.traceErrors != nil {
		fmt.Fprintf(server.traceErrors, "trace %s write failed: %v\n", category, err)
	}
}
func shouldWriteResponseTrace(record mbtrace.Record) bool {
	return record.OpenAIRequest != nil || record.OpenAIResponse != nil || record.OpenAIStreamEvents != nil || record.UpstreamRequest != nil
}
func shouldWriteAnthropicTrace(record mbtrace.Record) bool {
	return record.AnthropicRequest != nil || record.AnthropicResponse != nil || record.AnthropicStreamEvents != nil
}
func shouldWriteChatTrace(record mbtrace.Record) bool {
	return record.ChatRequest != nil || record.ChatResponse != nil || record.ChatStreamEvents != nil
}

func traceError(stage string, err error) map[string]string {
	return map[string]string{"stage": stage, "message": err.Error()}
}
func writeJSON(writer http.ResponseWriter, status int, payload any) {
	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(status)
	_ = json.NewEncoder(writer).Encode(payload)
}

// errCollectedEncode marks a collected body that could not be ENCODED, so nothing
// was written to the consumer. A write error is a downstream disconnect; an encode
// error is a bridge-side rendering failure.
var errCollectedEncode = errors.New("collected response body could not be encoded")

// writeCollectedJSON renders one buffered body and reports whether the consumer
// received ALL of it.
//
// The payload is encoded BEFORE the status is written, so a payload that cannot be
// marshaled never leaves the consumer with a 200 and no body. A managed collected
// attempt needs the write error: the commit is not the outcome, and a write that
// fails is a downstream disconnect — never evidence about the upstream.
func writeCollectedJSON(ctx context.Context, writer http.ResponseWriter, status int, payload any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		// Nothing was written, so this is a bridge-side rendering failure rather
		// than a disconnect; the caller distinguishes it (errCollectedEncode).
		return fmt.Errorf("%w: %v", errCollectedEncode, err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(status)
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := writeWholeBody(writer, encoded); err != nil {
		return fmt.Errorf("write response body: %w", err)
	}
	return ctx.Err()
}

func writeWholeBody(writer io.Writer, body []byte) error {
	n, err := writer.Write(body)
	if err == nil && n != len(body) {
		return io.ErrShortWrite
	}
	return err
}

func writeOpenAIError(writer http.ResponseWriter, status int, payload openai.ErrorResponse) {
	writeJSON(writer, status, payload)
}

// requestHasServerSideSearch reports whether the request declares a tool the
// upstream executes server-side (native web search). Such a request's outcome is
// ambiguous once dispatched, so the attempt must not be replayed.
func requestHasServerSideSearch(tools []openai.Tool) bool {
	for _, tool := range tools {
		switch tool.Type {
		case "web_search", "web_search_preview", "web_search_2025_08_26", "web_search_20250305":
			return true
		}
	}
	return false
}

func writeSSE(writer http.ResponseWriter, event openai.StreamEvent) error {
	var payload []byte
	if event.Data == nil {
		payload = []byte("{}")
	} else {
		payload, _ = json.Marshal(event.Data)
	}
	if _, err := writer.Write([]byte("event: " + event.Event + "\n")); err != nil {
		return err
	}
	if _, err := writer.Write([]byte("data: " + string(payload) + "\n\n")); err != nil {
		return err
	}
	if flusher, ok := writer.(http.Flusher); ok {
		flusher.Flush()
	}
	return nil
}

func (server *Server) handleOpenAIResponse(writer http.ResponseWriter, request *http.Request, responsesRequest openai.ResponsesRequest, candidates []provider.ProviderCandidate, record mbtrace.Record) {
	proxyStart := time.Now()
	var hookErr string
	var lastErr error
	var lastProviderKey string
	actualModel := "" // updated with the successfully used upstream model
	// Managed attempts carry the revision they were resolved against; a plain
	// (legacy) request reads the live one. Endpoint URL, credential, key pool,
	// web-search policy and pricing therefore all come from ONE revision.
	pm := server.providerManagerFor(request.Context())
	defer func() {
		if hookErr != "" {
			server.onRequestCompletedFor(request.Context(),
				responsesRequest.Model, actualModel, lastProviderKey, proxyStart,
				zeroUsage(config.ProtocolOpenAIResponse, "none"), 0, "error", hookErr,
			)
		}
	}()
	log := slog.Default().With("path", request.URL.Path, "method", request.Method)
	if pm == nil {
		log.Error("provider manager for OpenAI Responses passthrough not configured")
		payload := openai.ErrorResponse{Error: openai.ErrorObject{
			Message: "provider routing not configured",
			Type:    "server_error",
			Code:    "internal_error",
		}}
		record.Error = map[string]string{"stage": "openai_provider_config", "message": "provider manager not configured"}
		record.OpenAIResponse = payload
		server.writeTrace(record)
		writeOpenAIError(writer, http.StatusBadGateway, payload)
		hookErr = "provider manager not configured"
		return
	}

	// Filter to only OpenAI-response protocol candidates.
	openaiCandidates := make([]provider.ProviderCandidate, 0, len(candidates))
	for _, c := range candidates {
		if c.Protocol == config.ProtocolOpenAIResponse {
			openaiCandidates = append(openaiCandidates, c)
		}
	}
	if len(openaiCandidates) == 0 {
		log.Error("no provider candidates for the OpenAI Responses protocol")
		payload := openai.ErrorResponse{Error: openai.ErrorObject{
			Message: "no available provider",
			Type:    "server_error",
			Code:    "provider_error",
		}}
		record.Error = map[string]string{"stage": "openai_provider_config", "message": "no openai-response candidates"}
		record.OpenAIResponse = payload
		server.writeTrace(record)
		writeOpenAIError(writer, http.StatusBadGateway, payload)
		hookErr = "no openai-response candidates"
		return
	}

candidateLoop:
	for i, candidate := range openaiCandidates {
		providerKey := candidate.ProviderKey
		lastProviderKey = providerKey
		isLast := i == len(openaiCandidates)-1
		log := logger.L().With("provider", providerKey, "attempt", i+1)
		if candidate.Client == nil {
			if dynamicClient, err := pm.ClientForKey(providerKey); err == nil {
				candidate.Client = dynamicClient
			}
		}

		baseURL := pm.ProviderBaseURL(providerKey)
		keyIdx := -1
		if pinned, ok := provider.PinnedKeyIndex(request.Context(), providerKey); ok {
			keyIdx = pinned
		}
		apiKey := pm.ProviderAPIKey(providerKey)
		if keyIdx >= 0 {
			apiKey = pm.ProviderAPIKeyIndex(providerKey, keyIdx)
		}
		if baseURL == "" {
			if isLast {
				log.Error("OpenAI provider missing base_url")
				payload := openai.ErrorResponse{Error: openai.ErrorObject{
					Message: "provider not configured",
					Type:    "server_error",
					Code:    "internal_error",
				}}
				record.Error = map[string]string{"stage": "openai_provider_config", "message": "missing base_url"}
				record.OpenAIResponse = payload
				server.writeTrace(record)
				hookErr = "missing base_url"
				writeOpenAIError(writer, http.StatusBadGateway, payload)
				return
			}
			logger.Warn("OpenAI provider missing base_url; trying next candidate",
				"provider", providerKey,
				"request_model", responsesRequest.Model,
				"attempt", i+1)
			lastErr = fmt.Errorf("provider %q has empty base_url", providerKey)
			continue
		}

		// Build upstream URL: baseURL + /v1/responses
		upstreamURL := strings.TrimRight(baseURL, "/")
		if !strings.HasSuffix(upstreamURL, "/v1/responses") && !strings.HasSuffix(upstreamURL, "/responses") {
			upstreamURL += "/v1/responses"
		}

		upstreamRequest := responsesRequest
		upstreamRequest.Model = candidate.UpstreamModel
		actualModel = candidate.UpstreamModel

		// Inject web_search tool if enabled for this model. The upstream executes
		// the search server-side, so the attempt's outcome is ambiguous from
		// here on: mark the retry window closed before dispatching.
		if pm.ResolvedWebSearchForModel(responsesRequest.Model) == "enabled" {
			upstreamRequest.Tools = InjectWebSearchTool(upstreamRequest.Tools)
			markAttemptSideEffects(request.Context())
		}
		if requestHasServerSideSearch(upstreamRequest.Tools) {
			markAttemptSideEffects(request.Context())
		}

		body, err := json.Marshal(upstreamRequest)
		if err != nil {
			if isLast {
				log.Error("failed to serialize request", "error", err)
				payload := openai.ErrorResponse{Error: openai.ErrorObject{
					Message: "internal error",
					Type:    "server_error",
					Code:    "internal_error",
				}}
				record.Error = traceError("encode_openai_upstream_request", err)
				record.OpenAIResponse = payload
				hookErr = "encode upstream request"
				server.writeTrace(record)
				writeOpenAIError(writer, http.StatusInternalServerError, payload)
				return
			}
			logger.Warn("OpenAI request serialization failed; trying next candidate",
				"provider", providerKey,
				"request_model", responsesRequest.Model,
				"attempt", i+1,
				"error", err)
			lastErr = err
			continue
		}

		client := server.openAIHTTP
		if client == nil {
			client = &http.Client{Timeout: 0}
		}

		// Inner rotation loop over the provider's API keys: the active key
		// is tried first; a 429/402 response rotates to the next key.
		// Single-key providers run the loop exactly once (byte-identical
		// behavior). Transport errors NEVER rotate — they fall back to the
		// next provider candidate as before.
		keyCount := pm.ProviderKeyCount(providerKey)
		if keyCount == 0 {
			keyCount = 1 // provider with no split keys: single attempt with the resolved key
		}
		startIdx := pm.ActiveKeyIndex(providerKey)
		if pinned, ok := provider.PinnedKeyIndex(request.Context(), providerKey); ok {
			// A managed attempt pinned the index its health generation names:
			// sign this request with exactly that key.
			startIdx = pinned
		}
		// A managed ordered attempt owns retry: one key, no hidden rotation.
		singleAttempt := provider.IsSingleAttempt(request.Context())
		var activeBody []byte         // buffered active-key response body (429/402 bodies are small)
		var activeResp *http.Response // active-key response, replayed verbatim on full rotation failure
		var upstreamResp *http.Response
		for k := 0; k < keyCount; k++ {
			idx := (startIdx + k) % keyCount
			if singleAttempt {
				idx = startIdx
				if keyCount > 1 {
					// Rotation disabled: only the ACTIVE key is used.
					if k > 0 {
						break
					}
				}
			}
			// Fetch the key by index uniformly for every attempt: the k==0
			// attempt uses the LIVE startIdx key (never a captured one). An
			// empty result (unknown provider) falls back to the resolved key,
			// preserving the single-attempt behavior.
			key := pm.ProviderAPIKeyIndex(providerKey, idx)
			if key == "" {
				key = apiKey
			}
			upstreamReq, err := http.NewRequestWithContext(request.Context(), http.MethodPost, upstreamURL, bytes.NewReader(body))
			if err != nil {
				if isLast {
					log.Error("failed to create upstream request", "error", err)
					payload := openai.ErrorResponse{Error: openai.ErrorObject{
						Message: "upstream request failed",
						Type:    "server_error",
						Code:    "internal_error",
					}}
					record.Error = traceError("create_openai_upstream_request", err)
					hookErr = "create upstream request"
					record.OpenAIResponse = payload
					server.writeTrace(record)
					writeOpenAIError(writer, http.StatusBadGateway, payload)
					return
				}
				logger.Warn("OpenAI upstream request creation failed; trying next candidate",
					"provider", providerKey,
					"request_model", responsesRequest.Model,
					"attempt", i+1,
					"error", err)
				lastErr = err
				continue candidateLoop
			}
			upstreamReq.Header.Set("Content-Type", "application/json")
			upstreamReq.Header.Set("Authorization", "Bearer "+key)
			resp, doErr := client.Do(upstreamReq)
			if doErr != nil {
				// Transport error: NEVER rotate — keep the existing
				// candidate-fallback behavior verbatim.
				if isLast {
					log.Error("OpenAI upstream request failed",
						"request_model", responsesRequest.Model,
						"actual_model", upstreamRequest.Model,
						"error", doErr.Error(),
						"stage", "openai_upstream",
					)
					payload := openai.ErrorResponse{Error: openai.ErrorObject{
						Message: doErr.Error(),
						Type:    "server_error",
						Code:    "provider_error",
					}}
					hookErr = doErr.Error()
					record.Error = traceError("openai_upstream", doErr)
					record.OpenAIResponse = payload
					server.writeTrace(record)
					writeOpenAIError(writer, http.StatusBadGateway, payload)
					return
				}
				logger.Warn("OpenAI upstream connection failed; falling back to next candidate",
					"request_model", responsesRequest.Model,
					"attempt", i+1,
					"provider", providerKey,
					"error", doErr,
				)
				lastErr = doErr
				continue candidateLoop
			}
			if provider.IsRotatableStatus(resp.StatusCode) {
				// Rotatable status (429/402): buffer the body (small) and try
				// the next key. The ACTIVE key's response is kept for the
				// verbatim replay on full rotation failure.
				buf, _ := io.ReadAll(resp.Body)
				resp.Body.Close()
				if k == 0 {
					activeResp, activeBody = resp, buf
				}
				if k < keyCount-1 {
					slog.Warn("upstream key rotation: retrying with next API key",
						"provider", providerKey, "from_index", idx, "to_index", (idx+1)%keyCount, "status", resp.StatusCode)
					continue
				}
				// The last key also failed rotatable: full rotation failure —
				// fall through to the verbatim active-key replay below.
				break
			}
			// Advance the active index ONLY on a 2xx success: a non-2xx
			// response at k>0 is still proxied verbatim, but the failing key
			// must NOT become the active one (mirrors runWithRotation's
			// advance-on-success rule).
			if k > 0 && idx != startIdx && resp.StatusCode >= 200 && resp.StatusCode < 300 {
				pm.AdvanceKeyIndex(providerKey, startIdx, idx)
			}
			upstreamResp = resp
			break
		}
		if upstreamResp == nil {
			if activeResp != nil {
				// Full rotation failure: every key returned 429/402. Replay the
				// ACTIVE-key response verbatim — status, headers and body are
				// identical to what today's single-key passthrough sends for
				// that response.
				upstreamResp = activeResp
				upstreamResp.Body = io.NopCloser(bytes.NewReader(activeBody))
			} else {
				// No response and nothing buffered: unreachable (the loop runs
				// at least once) — fall back to the next candidate defensively.
				lastErr = fmt.Errorf("provider %q returned no upstream response", providerKey)
				continue candidateLoop
			}
		}
		defer upstreamResp.Body.Close()

		// Log successful fallback if not on the first candidate
		if i > 0 {
			logger.Info("OpenAI fallback succeeded",
				"request_model", responsesRequest.Model,
				"final_provider", providerKey,
				"final_model", candidate.UpstreamModel,
				"attempt", i+1,
			)
		}

		// Copy response headers and status
		for key, values := range upstreamResp.Header {
			for _, v := range values {
				writer.Header().Add(key, v)
			}
		}
		writer.WriteHeader(upstreamResp.StatusCode)

		traceEnabled := server.tracer != nil && server.tracer.Enabled()
		usageEnabled := upstreamResp.StatusCode >= 200 && upstreamResp.StatusCode <= 299 && (server.stats != nil || server.pluginRegistry != nil)

		// A MANAGED attempt's writer gates the frames: some of the bytes this
		// passthrough "wrote" (a duplicate terminal, a foreign frame, a raw tail)
		// never reached the consumer. Completion accounting for it is therefore
		// handed to the writer, which prices only a validated, DELIVERED terminal
		// parsed from the frames it actually forwarded — so it never needs the body
		// again. Only tracing still wants the upstream wire: re-reading the body a
		// second time solely for usage would hold a whole answer in memory.
		managed, managedAttempt := writer.(*stagedAttemptWriter)
		shouldCapture := captureStreamedBody(traceEnabled, usageEnabled, managedAttempt)

		var captured bytes.Buffer
		target := io.Writer(writer)
		if shouldCapture {
			target = io.MultiWriter(writer, &captured)
		}
		if managedAttempt {
			// Register the completion BEFORE forwarding. A read that fails partway
			// through the upstream body returns from io.Copy directly, and a
			// registration placed after the copy therefore never ran for exactly the
			// turns whose evidence matters most: a stream that delivered its
			// terminal and THEN hit a read error was recorded as a generic copy
			// failure with nothing billed, instead of as the delivered turn it was.
			server.deferManagedRawCompletion(managed, request.Context(), responsesRequest.Model, actualModel,
				providerKey, proxyStart, pm, responsesRequest.Stream)
		}
		if _, err := io.Copy(target, upstreamResp.Body); err != nil {
			hookErr = "copy upstream response"
			log.Error("failed to copy upstream response", "error", err)
			if managedAttempt {
				// Tell the stage HOW the body ended: a collected 200 body that was cut
				// short must not commit, while a stream whose validated terminal already
				// reached the consumer stays the delivered success it was.
				managed.noteUpstreamBodyError(err)
			}
			return
		}

		if traceEnabled {
			// The trace records the UPSTREAM wire (what the provider sent), which
			// is diagnostic evidence, not a billing source.
			record.OpenAIResponse = mbtrace.RawJSONOrString(captured.Bytes())
			server.writeTrace(record)
		}

		if managedAttempt {
			record.Model = fmt.Sprintf("%s (%s)", responsesRequest.Model, providerKey)
			return
		}

		// Capture usage for metrics recording.
		var billingUsage stats.BillingUsage
		var metricTelemetry plugin.RequestUsage
		if usageEnabled {
			if u, raw, source, ok := openAIUsageFromResponse(captured.Bytes(), responsesRequest.Stream); ok {
				billingUsage = u.BillingUsage()
				metricTelemetry = usageFromStats(config.ProtocolOpenAIResponse, source, u, raw)
				if server.stats != nil {
					server.stats.RecordBilling(responsesRequest.Model, actualModel, billingUsage)
					logBillingUsageLine(responsesRequest.Model, actualModel, billingUsage, server.stats)
				}
			}
		}
		if metricTelemetry.Protocol == "" {
			metricTelemetry = zeroUsage(config.ProtocolOpenAIResponse, "none")
		}

		// Record metrics via plugin hooks.
		status := "success"
		errMsg := ""
		if upstreamResp.StatusCode < 200 || upstreamResp.StatusCode >= 300 {
			status = "error"
			errMsg = fmt.Sprintf("HTTP %d", upstreamResp.StatusCode)
		}
		cost := float64(0)
		if server.stats != nil {
			cost = computeCostWithProviderPricing(pm, server.stats, responsesRequest.Model, actualModel, providerKey, billingUsage)
		}
		server.onRequestCompletedFor(request.Context(),
			responsesRequest.Model, actualModel, providerKey, proxyStart,
			metricTelemetry,
			cost, status, errMsg,
		)

		// Record trace including final provider info
		record.Model = fmt.Sprintf("%s (%s)", responsesRequest.Model, providerKey)

		return // success
	}

	// All candidates failed
	log.Error("all OpenAI Responses provider candidates failed",
		"request_model", responsesRequest.Model,
		"candidates_count", len(openaiCandidates),
		"last_error", lastErr,
	)
	if hookErr == "" {
		hookErr = fmt.Sprintf("all %d candidates failed: %v", len(openaiCandidates), lastErr)
	}
}

// captureStreamedBody reports whether the passthrough needs a copy of the upstream
// body. A MANAGED attempt does not: its completion is priced from the usage the
// delivered terminal carried (see deferManagedRawCompletion), so re-reading the
// body for usage would hold a whole answer in memory a second time. Only tracing
// still wants the upstream wire, and tracing is diagnostic, never a billing source.
func captureStreamedBody(traceEnabled, usageEnabled, managed bool) bool {
	return traceEnabled || (usageEnabled && !managed)
}

// deferManagedRawCompletion hands a managed raw passthrough's completion record to
// the staging writer that owns the consumer wire. The record is emitted when the
// attempt closes, from the frames the terminal gate actually DELIVERED:
//
//   - a validated success terminal was delivered → bill the usage that terminal
//     carried, frozen by the writer when it was forwarded (parsed with the shared
//     SSE reader, so CRLF framing is read);
//   - no delivered terminal → the turn is an ERROR completion and nothing is
//     billed, however much usage an upstream frame the gate suppressed carried.
//
// The writer keeps only the frozen usage, never the streamed body: pricing a
// managed turn no longer requires holding its whole answer in memory.
func (server *Server) deferManagedRawCompletion(
	stage *stagedAttemptWriter,
	ctx context.Context,
	model, actualModel, providerKey string,
	start time.Time,
	pm *provider.ProviderManager,
	stream bool,
) {
	if stage == nil {
		return
	}
	stage.DeferCompletion(func(delivered stagedDeliveredUsage) {
		var billingUsage stats.BillingUsage
		var metricTelemetry plugin.RequestUsage
		status, errMsg := "success", ""
		switch {
		case !delivered.Delivered:
			status = "error"
			errMsg = "the consumer received no validated success terminal"
		case delivered.Present:
			billingUsage = delivered.Usage.BillingUsage()
			metricTelemetry = usageFromStats(config.ProtocolOpenAIResponse, delivered.Source, delivered.Usage, delivered.Raw)
			if server.stats != nil {
				server.stats.RecordBilling(model, actualModel, billingUsage)
				logBillingUsageLine(model, actualModel, billingUsage, server.stats)
			}
		}
		if metricTelemetry.Protocol == "" {
			metricTelemetry = zeroUsage(config.ProtocolOpenAIResponse, "none")
		}
		cost := float64(0)
		if server.stats != nil && delivered.Delivered {
			cost = computeCostWithProviderPricing(pm, server.stats, model, actualModel, providerKey, billingUsage)
		}
		server.onRequestCompletedFor(ctx, model, actualModel, providerKey, start,
			metricTelemetry, cost, status, errMsg)
	})
}
