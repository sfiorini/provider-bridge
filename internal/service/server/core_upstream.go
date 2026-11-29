// Core-level upstream execution shared by the inbound protocol handlers
// (Anthropic Messages, Chat Completions). The OpenAI Responses inbound path
// keeps its own dispatch (handleWithAdapters/handleAdapterStream); this
// executor provides the same upstream semantics — provider adapter
// conversion, web-search injection loops, visual orchestration, DeepSeek
// reasoning replay — for inbounds that start from a CoreRequest.

package server

import (
	"context"
	"fmt"
	"log/slog"
	"sync"

	"providerbridge/internal/config"
	visualpkg "providerbridge/internal/extension/visual"
	"providerbridge/internal/extension/websearchinjected"
	"providerbridge/internal/format"
	"providerbridge/internal/protocol/anthropic"
	"providerbridge/internal/protocol/chat"
	"providerbridge/internal/protocol/openai"
	"providerbridge/internal/service/provider"
	"providerbridge/internal/session"
)

// coreUpstreamOutcome carries the result of upstream execution: either a
// complete CoreResponse (non-streaming) or a Core event stream (streaming).
type coreUpstreamOutcome struct {
	ModelAlias string
	Preferred  provider.ProviderCandidate
	Adapter    format.ProviderAdapter
	WSMode     string
	WSInjected bool
	CoreResp   *format.CoreResponse
	CoreEvents <-chan format.CoreStreamEvent
	// OmitUsage marks an outcome whose usage source is unknown (an ACP turn that
	// reported none). Absent usage must never be rendered or recorded as a
	// measured zero, while a verified report of all zeros is a measurement and
	// is kept (OmitUsage stays false).
	OmitUsage bool
	// ProviderBuf returns the raw upstream stream events for post-stream
	// processing (trace capture, DeepSeek reasoning replay). Only set for
	// streaming requests.
	ProviderBuf func() []any
	// PricingMgr is the provider manager of the immutable runtime snapshot this
	// request was resolved against. Completion accounting prices the ACTUAL offer
	// through it, so a graph reload that lands between resolution and the
	// completion cannot reprice the turn under another revision's provider,
	// model metadata or credit.
	PricingMgr *provider.ProviderManager

	// streamUsage is the last Core usage a STREAMING attempt carried, recorded
	// while the events flow to the inbound adapter. It keeps the presence flag
	// (Reported) of the upstream report, so an inbound whose wire always renders
	// a usage object can still tell an ABSENT report from a measured all-zero
	// one instead of billing zeros.
	streamUsageMu sync.Mutex
	streamUsage   format.CoreUsage
}

// noteStreamUsage records the usage a stream event carried, MERGING it with the
// report already seen instead of replacing it.
//
// A streaming turn is measured in halves: an Anthropic upstream reports the
// prompt count on message_start and the output count on message_delta, and the
// delta's own input_tokens is 0. Keeping only the LAST report therefore erased
// the measured prompt count from accounting — the turn billed zero input tokens
// for a prompt the upstream had measured. The merge keeps each half from the
// report that measured it, and an unmeasured placeholder never erases a
// measurement.
func (o *coreUpstreamOutcome) noteStreamUsage(usage *format.CoreUsage) {
	if o == nil || usage == nil {
		return
	}
	o.streamUsageMu.Lock()
	o.streamUsage = mergeStreamUsage(o.streamUsage, *usage)
	o.streamUsageMu.Unlock()
}

// mergeStreamUsage folds one stream usage report into the report already seen.
// Both reports are measurements of the same turn, so a half the newer report did
// not measure (a zero count on a delta that only measures output) is kept from
// the older one. A report that is NOT a measurement never replaces a measured
// one.
func mergeStreamUsage(previous, next format.CoreUsage) format.CoreUsage {
	if !next.Present() {
		return previous
	}
	if !previous.Present() {
		return next
	}
	if !next.Reported {
		// A placeholder (or an unverified source) must not overwrite a
		// measurement the stream already delivered.
		if previous.Reported {
			return previous
		}
		return next
	}
	if !previous.Reported {
		// The newer report is the measurement: start from it and keep nothing.
		return next
	}
	merged := next
	if merged.InputTokens == 0 && merged.CachedInputTokens == 0 &&
		(previous.InputTokens != 0 || previous.CachedInputTokens != 0) {
		merged.InputTokens = previous.InputTokens
		merged.CachedInputTokens = previous.CachedInputTokens
	}
	if merged.OutputTokens == 0 && previous.OutputTokens != 0 {
		merged.OutputTokens = previous.OutputTokens
	}
	if merged.TotalTokens < merged.InputTokens+merged.OutputTokens {
		merged.TotalTokens = merged.InputTokens + merged.OutputTokens
	}
	merged.Reported = true
	merged.Source = next.Source
	return merged
}

// StreamUsage returns the last Core usage a streaming attempt reported, and
// whether a verified source reported it.
func (o *coreUpstreamOutcome) StreamUsage() (format.CoreUsage, bool) {
	if o == nil {
		return format.CoreUsage{}, false
	}
	o.streamUsageMu.Lock()
	defer o.streamUsageMu.Unlock()
	return o.streamUsage, o.streamUsage.Present()
}

// ReportedUsage returns the verified usage the attempt reported, and whether a
// verified source reported it at all. An outcome marked OmitUsage reports
// nothing. The value comes from the Core result the attempt produced — never
// from a re-decoded consumer wire, which could only repeat what an adapter
// chose to render.
func (o *coreUpstreamOutcome) ReportedUsage() (format.CoreUsage, bool) {
	if o == nil || o.OmitUsage {
		return format.CoreUsage{}, false
	}
	if o.CoreResp != nil {
		usage := o.CoreResp.Usage
		return usage, usage.Present()
	}
	return o.StreamUsage()
}

// teeCoreUsage wraps a Core event channel so the outcome remembers the usage
// report without altering the events the inbound adapter renders.
//
// The report is FROZEN at the first terminal event. A Core stream is over when it
// says so, and an upstream adapter that keeps emitting frames afterwards (a late
// Anthropic delta, a duplicated message_delta) must not be able to rewrite what
// the delivered turn is billed for: the counts that describe the consumer's
// answer are the ones the terminal carried.
//
// The channel honours ctx on every send and stops AT the terminal, draining the
// remainder of the source: the adapter returns on the terminal, so forwarding
// more (or blocking on a send nobody reads) would leak this goroutine and leave
// the upstream producer blocked on a full channel.
func teeCoreUsage(ctx context.Context, events <-chan format.CoreStreamEvent, outcome *coreUpstreamOutcome) <-chan format.CoreStreamEvent {
	if events == nil || outcome == nil {
		return events
	}
	if ctx == nil {
		ctx = context.Background()
	}
	out := make(chan format.CoreStreamEvent)
	go func() {
		defer close(out)
		frozen := false
		for event := range events {
			if !frozen {
				outcome.noteStreamUsage(event.Usage)
			}
			select {
			case out <- event:
			case <-ctx.Done():
				drainCoreEvents(events)
				return
			}
			if !frozen && isTerminalCoreEvent(event) {
				frozen = true
				drainCoreEvents(events)
				return
			}
		}
	}()
	return out
}

// injectCoreWebSearchAlias is the alias-only variant of injectCoreWebSearch
// for inbounds that are not the OpenAI Responses protocol. injectCoreWebSearch
// only reads the model alias from the request, so a stub suffices.
func (s *Server) injectCoreWebSearchAlias(ctx context.Context, coreReq *format.CoreRequest, preferred provider.ProviderCandidate, modelAlias string, wsMode string) bool {
	return s.injectCoreWebSearch(ctx, coreReq, preferred, openai.ResponsesRequest{Model: modelAlias}, wsMode)
}

// executeCoreUpstream dispatches a CoreRequest to the resolved upstream
// provider and returns the Core-level result. coreReq.Stream selects the
// streaming path.
//
// Supported upstream protocols: anthropic and openai-chat (the protocols
// behind all configured providers). Other protocols return an error that
// the calling handler renders in its own wire format.
func (s *Server) executeCoreUpstream(
	ctx context.Context,
	coreReq *format.CoreRequest,
	route *provider.ResolvedRoute,
	modelAlias string,
	sess *session.Session,
) (*coreUpstreamOutcome, error) {
	pm := s.providerManagerFor(ctx)

	preferred, ok := route.Preferred()
	if !ok {
		return nil, fmt.Errorf("no provider candidate for model %q", modelAlias)
	}

	switch preferred.Protocol {
	case config.ProtocolAnthropic, config.ProtocolOpenAIChat:
	default:
		return nil, fmt.Errorf("upstream protocol %q is not supported by this inbound endpoint", preferred.Protocol)
	}

	providerAdapter, ok := s.adapterRegistry.GetProvider(preferred.Protocol)
	if !ok {
		return nil, fmt.Errorf("no provider adapter for protocol %q", preferred.Protocol)
	}

	outcome := &coreUpstreamOutcome{ModelAlias: modelAlias, Preferred: preferred, Adapter: providerAdapter}

	// Override the Core model alias with the upstream model name.
	coreReq.Model = preferred.UpstreamModel

	outcome.WSMode = resolvedWebSearchMode(pm, modelAlias, preferred)
	outcome.WSInjected = s.injectCoreWebSearchAlias(ctx, coreReq, preferred, modelAlias, outcome.WSMode)
	if outcome.WSInjected {
		// Bridge-executed search crosses the side-effect boundary: the attempt
		// is no longer replayable even if it fails before producing content.
		markAttemptSideEffects(ctx)
	}
	searchCfg := s.resolvedSearchConfig(ctx, preferred.ProviderKey, modelAlias)

	// Tell the adapter which provider it is converting for: the chat adapter
	// gates the reasoning_content echo on this (DeepSeek requires it, others 422).
	if coreReq.Extensions == nil {
		coreReq.Extensions = make(map[string]any)
	}
	coreReq.Extensions["provider_key"] = preferred.ProviderKey

	upstreamAny, err := providerAdapter.FromCoreRequest(ctx, coreReq)
	if err != nil {
		return nil, fmt.Errorf("upstream conversion failed: %w", err)
	}

	switch preferred.Protocol {
	case config.ProtocolAnthropic:
		return s.executeAnthropicUpstream(ctx, coreReq, upstreamAny, outcome, searchCfg, sess)
	case config.ProtocolOpenAIChat:
		return s.executeChatUpstream(ctx, coreReq, upstreamAny, outcome, searchCfg, sess)
	default:
		return nil, fmt.Errorf("upstream protocol %q is not supported by this inbound endpoint", preferred.Protocol)
	}
}

// executeAnthropicUpstream runs the anthropic-protocol upstream half.
func (s *Server) executeAnthropicUpstream(
	ctx context.Context,
	coreReq *format.CoreRequest,
	upstreamAny any,
	outcome *coreUpstreamOutcome,
	searchCfg searchConfig,
	sess *session.Session,
) (*coreUpstreamOutcome, error) {
	anthReq, ok := upstreamAny.(*anthropic.MessageRequest)
	if !ok {
		return nil, fmt.Errorf("unexpected anthropic upstream request type %T", upstreamAny)
	}

	// Image-capability gate shared by both branches below: only requests
	// whose images the upstream cannot consume natively get visual assist
	// (or the strip fallback).
	hasImage := coreRequestHasImage(coreReq)
	supportsImg := s.candidateSupportsImageFor(ctx, outcome.Preferred)
	needsAssist := hasImage && !supportsImg
	visRan := false

	if outcome.WSMode == "enabled" {
		injectAnthropicWebSearch(anthReq)
	}
	if s.pluginRegistry != nil && sess != nil {
		prependCachedThinking(anthReq, sess)
	}

	finalizeAnthropic := func(_ context.Context, upstream any) (any, error) {
		msgReq, err := normalizeAnthropicRequest(upstream)
		if err != nil {
			return nil, err
		}
		if outcome.WSMode == "enabled" {
			injectAnthropicWebSearch(&msgReq)
		}
		if s.pluginRegistry != nil && sess != nil {
			prependCachedThinking(&msgReq, sess)
		}
		return &msgReq, nil
	}

	if coreReq.Stream {
		providerStream, ok := s.adapterRegistry.GetProviderStream(config.ProtocolAnthropic)
		if !ok {
			return nil, fmt.Errorf("anthropic stream adapter not available")
		}

		// Visual orchestrator: for image inputs the upstream cannot consume
		// natively, run non-streaming orchestration and synthesize a Core
		// stream.
		if needsAssist && s.pluginRegistry != nil && s.runtime != nil {
			if visProv := s.wrapWithVisual(ctx, outcome.ModelAlias, outcome.Preferred, outcome.Adapter, finalizeAnthropic); visProv != nil {
				visRan = true
				coreResp, err := visProv.CreateCore(ctx, coreReq)
				if err != nil {
					return nil, fmt.Errorf("visual orchestration failed: %w", err)
				}
				if outcome.WSInjected {
					coreResp, err = executeCoreSearchLoop(ctx, visProv, coreReq, coreResp, searchCfg.tavilyKey, searchCfg.firecrawlKey, searchCfg.maxRounds)
					if err != nil {
						return nil, fmt.Errorf("visual search orchestration failed: %w", err)
					}
				}
				// A synthesized stream still reports usage on its terminal event;
				// keep the same presence evidence the provider streams give.
				outcome.CoreEvents = teeCoreUsage(ctx, coreResponseToCoreStream(ctx, coreResp), outcome)
				return outcome, nil
			}
		}

		effectiveProvider := outcome.Preferred.Client
		if effectiveProvider == nil {
			return nil, fmt.Errorf("no upstream provider for model %q", coreReq.Model)
		}
		typedClient, err := provider.AsAnthropicUpstream(effectiveProvider)
		if err != nil {
			return nil, fmt.Errorf("provider %q does not support anthropic streaming", outcome.Preferred.ProviderKey)
		}

		if needsAssist && !visRan {
			slog.Default().Warn("visual assist unavailable; stripping images before forwarding to a text-only upstream",
				"provider", outcome.Preferred.ProviderKey, "model", outcome.Preferred.UpstreamModel)
			stripped, _ := visualpkg.StripImagesFromAnthropic(*anthReq)
			anthReq = &stripped
		}

		stream, err := typedClient.StreamMessage(ctx, *anthReq)
		if err != nil {
			return nil, fmt.Errorf("upstream stream error: %w", err)
		}
		sr, err := providerToCoreStream(ctx, providerStream, coreReq, stream)
		if err != nil {
			return nil, fmt.Errorf("anthropic stream conversion failed: %w", err)
		}
		outcome.CoreEvents = teeCoreUsage(ctx, sr.Events, outcome)
		outcome.ProviderBuf = sr.StreamBuffer
		return outcome, nil
	}

	// Non-streaming.
	effectiveProvider := outcome.Preferred.Client
	if effectiveProvider == nil {
		return nil, fmt.Errorf("no upstream provider for model %q", coreReq.Model)
	}
	if outcome.WSInjected {
		if typedClient, terr := provider.AsAnthropicUpstream(effectiveProvider); terr == nil {
			wrapped := websearchinjected.WrapProvider(typedClient, searchCfg.tavilyKey, searchCfg.firecrawlKey, searchCfg.maxRounds, s.proxyHTTP)
			effectiveProvider = &searchProviderAdapter{wrapped: wrapped}
		}
	}

	if needsAssist {
		if visProv := s.wrapWithVisual(ctx, outcome.ModelAlias, outcome.Preferred, outcome.Adapter, finalizeAnthropic); visProv != nil {
			visRan = true
			coreResp, err := visProv.CreateCore(ctx, coreReq)
			if err != nil {
				return nil, fmt.Errorf("visual orchestration failed: %w", err)
			}
			if outcome.WSInjected {
				coreResp, err = executeCoreSearchLoop(ctx, visProv, coreReq, coreResp, searchCfg.tavilyKey, searchCfg.firecrawlKey, searchCfg.maxRounds)
				if err != nil {
					return nil, fmt.Errorf("visual search orchestration failed: %w", err)
				}
			}
			outcome.CoreResp = coreResp
			return outcome, nil
		}
	}

	if needsAssist && !visRan {
		slog.Default().Warn("visual assist unavailable; stripping images before forwarding to a text-only upstream",
			"provider", outcome.Preferred.ProviderKey, "model", outcome.Preferred.UpstreamModel)
		stripped, _ := visualpkg.StripImagesFromAnthropic(*anthReq)
		anthReq = &stripped
	}

	var msgResp anthropic.MessageResponse
	if outcome.WSInjected {
		// WS-injected: effectiveProvider is the searchProviderAdapter
		// wrapping the orchestrator, which already holds the rotating
		// typed client and rotates internally.
		rawResp, err := effectiveProvider.CreateMessage(ctx, *anthReq)
		if err != nil {
			return nil, fmt.Errorf("upstream error: %w", err)
		}
		resp, ok := rawResp.(anthropic.MessageResponse)
		if !ok {
			return nil, fmt.Errorf("unexpected anthropic response type %T", rawResp)
		}
		msgResp = resp
	} else {
		typedClient, err := provider.AsAnthropicUpstream(effectiveProvider)
		if err != nil {
			return nil, fmt.Errorf("provider %q does not support anthropic upstream calls", outcome.Preferred.ProviderKey)
		}
		msgResp, err = typedClient.CreateMessage(ctx, *anthReq)
		if err != nil {
			return nil, fmt.Errorf("upstream error: %w", err)
		}
	}
	coreResp, err := providerToCoreResponse(ctx, outcome.Adapter, coreReq, &msgResp)
	if err != nil {
		return nil, fmt.Errorf("response conversion failed: %w", err)
	}
	outcome.CoreResp = coreResp
	return outcome, nil
}

// executeChatUpstream runs the openai-chat-protocol upstream half.
func (s *Server) executeChatUpstream(
	ctx context.Context,
	coreReq *format.CoreRequest,
	upstreamAny any,
	outcome *coreUpstreamOutcome,
	searchCfg searchConfig,
	sess *session.Session,
) (*coreUpstreamOutcome, error) {
	chatReq, ok := upstreamAny.(*chat.ChatRequest)
	if !ok {
		return nil, fmt.Errorf("unexpected chat upstream request type %T", upstreamAny)
	}

	if s.pluginRegistry != nil && sess != nil {
		prependCachedReasoningForChat(chatReq, sess, outcome.Preferred.ProviderKey)
	}

	finalizeChat := func(_ context.Context, upstream any) (any, error) {
		req, ok := upstream.(*chat.ChatRequest)
		if !ok {
			return nil, fmt.Errorf("finalizeChat: expected *chat.ChatRequest, got %T", upstream)
		}
		if s.pluginRegistry != nil && sess != nil {
			prependCachedReasoningForChat(req, sess, outcome.Preferred.ProviderKey)
		}
		return req, nil
	}

	chatCaller := s.activeChatCallerFor(ctx, outcome.Preferred.ProviderKey)
	if chatCaller == nil {
		return nil, fmt.Errorf("no chat client for provider %q", outcome.Preferred.ProviderKey)
	}

	// Non-streaming search loop / streaming buffered search both need the
	// visual candidate with the chat caller attached.
	visualCandidate := outcome.Preferred
	visualCandidate.Client = &chatProviderClient{c: chatCaller}

	// Image-capability gate shared by both branches below: only requests
	// whose images the upstream cannot consume natively get visual assist
	// (or the strip fallback).
	hasImage := coreRequestHasImage(coreReq)
	supportsImg := s.candidateSupportsImageFor(ctx, outcome.Preferred)
	needsAssist := hasImage && !supportsImg
	visRan := false

	if coreReq.Stream {
		providerStream, ok := s.adapterRegistry.GetProviderStream(config.ProtocolOpenAIChat)
		if !ok {
			return nil, fmt.Errorf("chat stream adapter not available")
		}

		// Visual orchestrator path.
		if needsAssist && s.pluginRegistry != nil && s.runtime != nil {
			if visProv := s.wrapWithVisual(ctx, outcome.ModelAlias, visualCandidate, outcome.Adapter, finalizeChat); visProv != nil {
				visRan = true
				coreResp, err := visProv.CreateCore(ctx, coreReq)
				if err != nil {
					return nil, fmt.Errorf("chat visual orchestration failed: %w", err)
				}
				if outcome.WSInjected {
					coreResp, err = executeCoreSearchLoop(ctx, visProv, coreReq, coreResp, searchCfg.tavilyKey, searchCfg.firecrawlKey, searchCfg.maxRounds)
					if err != nil {
						return nil, fmt.Errorf("visual search orchestration failed: %w", err)
					}
				}
				// A synthesized stream still reports usage on its terminal event;
				// keep the same presence evidence the provider streams give.
				outcome.CoreEvents = teeCoreUsage(ctx, coreResponseToCoreStream(ctx, coreResp), outcome)
				return outcome, nil
			}
		}

		if needsAssist && !visRan {
			slog.Default().Warn("visual assist unavailable; stripping images before forwarding to a text-only upstream",
				"provider", outcome.Preferred.ProviderKey, "model", outcome.Preferred.UpstreamModel)
			strippedReq, _ := visualpkg.StripImagesFromChat(*chatReq)
			chatReq = &strippedReq
		}

		var chatStream <-chan chat.ChatStreamChunk
		var err error
		if outcome.WSInjected {
			chatStream, err = s.chatSearchBufferedStream(ctx, outcome.Preferred.ProviderKey, chatCaller, chatReq, searchCfg.tavilyKey, searchCfg.firecrawlKey, searchCfg.maxRounds)
		} else {
			chatStream, err = chatCaller.StreamChat(ctx, chatReq)
		}
		if err != nil {
			return nil, fmt.Errorf("chat stream error: %w", err)
		}
		sr, err := providerToCoreStream(ctx, providerStream, coreReq, chatStream)
		if err != nil {
			return nil, fmt.Errorf("chat stream conversion failed: %w", err)
		}
		outcome.CoreEvents = teeCoreUsage(ctx, sr.Events, outcome)
		outcome.ProviderBuf = sr.StreamBuffer
		return outcome, nil
	}

	// Non-streaming.
	if needsAssist {
		if visProv := s.wrapWithVisual(ctx, outcome.ModelAlias, visualCandidate, outcome.Adapter, finalizeChat); visProv != nil {
			visRan = true
			coreResp, err := visProv.CreateCore(ctx, coreReq)
			if err != nil {
				return nil, fmt.Errorf("chat visual orchestration failed: %w", err)
			}
			if outcome.WSInjected {
				coreResp, err = executeCoreSearchLoop(ctx, visProv, coreReq, coreResp, searchCfg.tavilyKey, searchCfg.firecrawlKey, searchCfg.maxRounds)
				if err != nil {
					return nil, fmt.Errorf("visual search orchestration failed: %w", err)
				}
			}
			outcome.CoreResp = coreResp
			return outcome, nil
		}
	}

	if needsAssist && !visRan {
		slog.Default().Warn("visual assist unavailable; stripping images before forwarding to a text-only upstream",
			"provider", outcome.Preferred.ProviderKey, "model", outcome.Preferred.UpstreamModel)
		strippedReq, _ := visualpkg.StripImagesFromChat(*chatReq)
		chatReq = &strippedReq
	}

	var chatResp *chat.ChatResponse
	var err error
	if outcome.WSInjected {
		chatResp, err = s.executeChatSearchLoop(ctx, outcome.Preferred.ProviderKey, chatCaller, chatReq, searchCfg.tavilyKey, searchCfg.firecrawlKey, searchCfg.maxRounds)
	} else {
		chatResp, err = chatCaller.CreateChat(ctx, chatReq)
	}
	if err != nil {
		return nil, fmt.Errorf("chat upstream error: %w", err)
	}
	coreResp, err := providerToCoreResponse(ctx, outcome.Adapter, coreReq, chatResp)
	if err != nil {
		return nil, fmt.Errorf("chat response conversion failed: %w", err)
	}
	outcome.CoreResp = coreResp

	// Cache reasoning for DeepSeek thinking replay.
	if sess != nil {
		for _, choice := range chatResp.Choices {
			if choice.Message.ReasoningContent != "" && len(choice.Message.ToolCalls) > 0 {
				var tcIDs []string
				for _, tc := range choice.Message.ToolCalls {
					tcIDs = append(tcIDs, tc.ID)
				}
				cacheReasoningForChat(sess, tcIDs, choice.Message.ReasoningContent)
			}
		}
	}

	return outcome, nil
}
