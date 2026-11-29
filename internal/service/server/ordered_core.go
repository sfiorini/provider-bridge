// Package server serves the Provider Bridge inbound wire protocols.
//
// This file integrates ordered wrappers into the Anthropic Messages and OpenAI
// Chat Completions inbounds. Both already convert their request to Core early;
// a managed wrapper replaces the single executeCoreUpstream call with an ordered
// walk over eligible members. The staging unit here is a Core stream event, so a
// member that fails before its first semantic content (or before a validated
// terminal success) is discarded without the client noticing.

package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"providerbridge/internal/format"
	"providerbridge/internal/protocol/anthropic"
	"providerbridge/internal/protocol/chat"
	"providerbridge/internal/service/provider"
	"providerbridge/internal/service/runtime"
	"providerbridge/internal/session"
)

// executeOrderedCoreUpstream runs one managed wrapper request for the Messages
// and Chat inbounds. It returns either a committed Core result (complete
// response or event stream) or an aggregate terminal error.
//
// EVERY committed attempt returns a healthSettlement: the commit is not the
// outcome. A Core STREAM still has to render its terminal, and a collected Core
// result still has to be encoded and written, so the renderer that owns the
// consumer wire settles health exactly once after it knows what was actually
// delivered. The settlement holds the attempt's half-open probe lease until then
// (or until a disconnect abandons it).
func (s *Server) executeOrderedCoreUpstream(
	ctx context.Context,
	snap *runtime.ConfigSnapshot,
	coreReq *format.CoreRequest,
	modelAlias string,
	route *provider.ResolvedRoute,
	sess *session.Session,
	inbound inboundWire,
	rawBody []byte,
) (*coreUpstreamOutcome, *healthSettlement, *orderedError) {
	rt := s.orderedRuntimeFor()
	plan := s.planOrderedAttempt(snap, inbound, modelAlias, route, attemptOptions{Stream: coreReq.Stream, Core: coreReq, RawBody: rawBody})

	var committed *coreUpstreamOutcome
	orderedOutcome, orderedErr := s.coordinate(ctx, plan, func(attemptCtx context.Context, member attemptMember, owner string) (bool, *attemptFailure) {
		// Fresh request copy and cancellation scope per attempt.
		attemptReq := cloneCoreRequest(coreReq)
		single := &provider.ResolvedRoute{Explicit: true, Candidates: []provider.ProviderCandidate{member.Candidate}}

		var outcome *coreUpstreamOutcome
		var failure *attemptFailure
		if executor := s.memberExecutorFor(member.Candidate.Protocol); executor != nil {
			coreExecutor, ok := executor.(orderedCoreMemberExecutor)
			if !ok {
				return false, &attemptFailure{Kind: failureInternal,
					Message: "extension member executor has no Core result path for this inbound"}
			}
			outcome, failure = coreExecutor.ExecuteCoreMember(attemptCtx, orderedMemberRequest{
				Inbound: inbound,
				Model:   modelAlias,
				Core:    attemptReq,
				RawBody: rawBody,
				Session: sess,
			}, member)
		} else {
			outcome, failure = s.executeCoreMember(attemptCtx, attemptReq, single, modelAlias, sess, rt)
		}
		if failure != nil {
			return false, failure
		}
		// Price the completion through the snapshot this request resolved
		// against, never a revision that landed while the turn was running.
		outcome.PricingMgr = plan.snapshotManager()
		committedNow, failure := s.stageCoreOutcome(attemptCtx, outcome, rt, &committed)
		if committedNow && failure == nil {
			// The attempt committed output whose TERMINAL the consumer has not
			// received yet: a Core stream's terminal is still being rendered, and a
			// collected Core result still has to be encoded and WRITTEN. Either way
			// the renderer that owns the consumer wire settles health exactly once
			// after it knows what was actually delivered. Reporting success at the
			// commit would clear a cooldown (and bill a completion) for a body the
			// consumer may never receive — a write that fails is a downstream
			// disconnect, which is not evidence about the upstream.
			markAttemptHealthDeferred(attemptCtx)
		}
		return committedNow, failure
	})

	if orderedErr != nil {
		return nil, nil, orderedErr
	}
	var settlement *healthSettlement
	if orderedOutcome != nil {
		settlement = orderedOutcome.Settlement
	}
	return committed, settlement, nil
}

// executeCoreMember runs one HTTP Core member (anthropic or openai-chat).
func (s *Server) executeCoreMember(
	ctx context.Context,
	attemptReq *format.CoreRequest,
	single *provider.ResolvedRoute,
	modelAlias string,
	sess *session.Session,
	rt *orderedRuntime,
) (*coreUpstreamOutcome, *attemptFailure) {
	outcome, err := s.executeCoreUpstream(ctx, attemptReq, single, modelAlias, sess)
	if err != nil {
		return nil, classifyCoreFailure(err, rt.now)
	}
	if outcome == nil {
		return nil, &attemptFailure{Kind: failureInternal, Message: "upstream executor returned no result"}
	}
	return outcome, nil
}

// stageCoreOutcome drives one Core-level attempt through the commit boundary.
//
// A complete Core response is buffered: nothing reached the client, so committing
// it here is safe and — before the commit — the next member may still serve. What
// the commit does NOT do is settle the attempt: the body still has to be rendered
// and written to the consumer, so the caller marks health deferred. A Core stream
// is staged event by event until it produces semantic content or a validated
// terminal success; from that point the remaining events flow to the caller's
// adapters under the attempt's still-live cancellation scope.
func (s *Server) stageCoreOutcome(attemptCtx context.Context, outcome *coreUpstreamOutcome, rt *orderedRuntime, committed **coreUpstreamOutcome) (bool, *attemptFailure) {
	if outcome == nil {
		return false, &attemptFailure{Kind: failureInternal, Message: "upstream executor returned no result"}
	}
	if outcome.CoreEvents == nil {
		if outcome.CoreResp == nil {
			return false, &attemptFailure{Kind: failureInternal, Message: "upstream executor returned neither a response nor a stream"}
		}
		*committed = outcome
		return true, nil
	}

	stage := newCoreStage(rt.stageLimit, rt.firstContentBudget, rt.now)
	for {
		select {
		case <-attemptCtx.Done():
			drainCoreEvents(outcome.CoreEvents)
			return false, canceledFailure(attemptCtx)
		case event, ok := <-outcome.CoreEvents:
			if !ok {
				return false, &attemptFailure{Kind: failureTransient,
					Message: "upstream stream ended before any content"}
			}
			settled, failure := stage.add(event)
			if failure != nil {
				drainCoreEvents(outcome.CoreEvents)
				return false, failure
			}
			if settled {
				if !stage.commit {
					return false, failure
				}
				// Commit: replay the staged events, then continue with the live
				// remainder (guarded by a terminal event). The attempt keeps its
				// cancellation scope until the stream ends — cancelling here would
				// truncate it.
				release := detachAttemptCancellation(attemptCtx)
				outcome.CoreEvents = replayCoreEvents(attemptCtx, stage.events, outcome.CoreEvents, release)
				*committed = outcome
				return true, nil
			}
		}
	}
}

// cloneCoreRequest returns an independent copy of a Core request. The attempt
// executor mutates Model, Tools (web-search injection) and Extensions, so each
// member must start from the original request rather than a sibling's leftovers.
func cloneCoreRequest(req *format.CoreRequest) *format.CoreRequest {
	if req == nil {
		return nil
	}
	clone := *req
	clone.System = append([]format.CoreContentBlock(nil), req.System...)
	clone.Messages = make([]format.CoreMessage, len(req.Messages))
	for i, message := range req.Messages {
		copied := message
		copied.Content = append([]format.CoreContentBlock(nil), message.Content...)
		clone.Messages[i] = copied
	}
	clone.Tools = append([]format.CoreTool(nil), req.Tools...)
	clone.StopSequences = append([]string(nil), req.StopSequences...)
	if req.Extensions != nil {
		clone.Extensions = make(map[string]any, len(req.Extensions))
		for key, value := range req.Extensions {
			clone.Extensions[key] = value
		}
	}
	return &clone
}

// classifyCoreFailure maps an upstream executor error to an attempt failure.
func classifyCoreFailure(err error, now func() time.Time) *attemptFailure {
	if err == nil {
		return nil
	}
	var anthropicErr *anthropic.ProviderError
	if errors.As(err, &anthropicErr) {
		return providerErrorFailure(anthropicErr.StatusCode, anthropicErr.RetryAfter, anthropicErr.Message, now)
	}
	var chatErr *chat.ProviderError
	if errors.As(err, &chatErr) {
		return providerErrorFailure(chatErr.StatusCode, chatErr.RetryAfter, chatErr.Message, now)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return &attemptFailure{Kind: failureTransient, Status: http.StatusGatewayTimeout,
			Message: "upstream attempt timed out"}
	}
	if errors.Is(err, context.Canceled) {
		return &attemptFailure{Kind: failureCanceled, Message: "attempt canceled"}
	}
	// An untyped executor error is a bridge-side conversion/configuration
	// failure for this member: it must not be replayed blindly, but a sibling
	// member with a supported protocol may still serve.
	return &attemptFailure{Kind: failureInternal, Message: err.Error()}
}

// providerErrorFailure builds a classified failure from a typed upstream error.
func providerErrorFailure(status int, retryAfterRaw, message string, now func() time.Time) *attemptFailure {
	kind := classifyStatus(status)
	return &attemptFailure{
		Kind:       kind,
		Status:     status,
		Message:    message,
		RetryAfter: parseRetryAfter(retryAfterRaw, now()),
	}
}

// canceledFailure classifies an attempt cancelled by its own scope.
func canceledFailure(ctx context.Context) *attemptFailure {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return &attemptFailure{Kind: failureTransient, Status: http.StatusGatewayTimeout,
			Message: "attempt deadline exceeded"}
	}
	return &attemptFailure{Kind: failureCanceled, Message: "attempt canceled"}
}

// orderedPublicModel returns the model ID to report on the wire: the wrapper's
// public ID for a managed route, and "" (no rewrite) for a legacy route.
func orderedPublicModel(route *provider.ResolvedRoute, modelAlias string) string {
	if !isWrapperRoute(route) {
		return ""
	}
	return modelAlias
}

// applyAnthropicPublicModel rewrites the model identity of an Anthropic message
// or stream event to the public wrapper ID while billing keeps the actual offer.
func applyAnthropicPublicModel(publicModel string, event *anthropic.StreamEvent) {
	if publicModel == "" || event == nil || event.Message == nil {
		return
	}
	event.Message.Model = publicModel
}

// applyChatPublicModel rewrites the model identity of a Chat chunk.
func applyChatPublicModel(publicModel string, chunk chat.ChatStreamChunk) chat.ChatStreamChunk {
	if publicModel == "" {
		return chunk
	}
	chunk.Model = publicModel
	return chunk
}

// orderedUpstreamMessage renders a stable English diagnostic for logs.
func orderedUpstreamMessage(model string, err *orderedError) string {
	if err == nil {
		return ""
	}
	if err.Diagnostic == "" {
		return fmt.Sprintf("model %q: %s", model, err.Message)
	}
	return fmt.Sprintf("model %q: %s (%s)", model, err.Message, err.Diagnostic)
}
