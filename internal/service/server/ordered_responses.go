// Package server serves the Provider Bridge inbound wire protocols.
//
// This file integrates ordered wrappers into the OpenAI Responses inbound:
// managed Chat and Messages members go through the existing adapter dispatch,
// raw Responses members keep their preserved wire fields and get an
// attempt-local staged writer, and both are driven by the shared attempt
// coordinator. The single-provider (non-wrapper) Responses paths are untouched.

package server

import (
	"context"
	"net/http"
	"time"

	"providerbridge/internal/protocol/openai"
	"providerbridge/internal/service/provider"

	mbtrace "providerbridge/internal/service/trace"
)

// isWrapperRoute reports whether the resolved route is an ordered wrapper.
func isWrapperRoute(route *provider.ResolvedRoute) bool {
	return route != nil && route.Explicit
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
	req openai.ResponsesRequest,
	route *provider.ResolvedRoute,
	record mbtrace.Record,
	requestStart time.Time,
) {
	rt := s.orderedRuntimeFor()
	plan := s.planOrderedAttempt(inboundResponses, req.Model, route, attemptOptions{
		StoreRequested:     effectiveResponsesStore(req),
		PreviousResponseID: req.PreviousResponseID,
		Stream:             req.Stream,
	})

	outcome, orderedErr := s.coordinate(r.Context(), plan, func(ctx context.Context, member attemptMember, owner string) (bool, *attemptFailure) {
		candidate := member.Candidate
		// Every attempt gets a fresh copy of the request and its own
		// cancellation scope (ctx), so one member cannot mutate the next
		// attempt's input and a cancellation reaches only the active member.
		attemptReq := req
		header, protocol := stagedWriterProtocol(req.Stream, req.Model)
		stage := newStagedAttemptWriter(w, protocol, header, stageLimitFor(protocol, rt.stageLimit),
			rt.firstContentBudget, rt.now)
		attemptRequest := r.WithContext(ctx)

		if executor := s.memberExecutorFor(candidate.Protocol); executor != nil {
			return executor.ExecuteMember(ctx, orderedMemberRequest{
				Inbound:   inboundResponses,
				Model:     req.Model,
				Responses: &attemptReq,
				Writer:    stage,
				Session:   s.sessionForRequest(r),
			}, member)
		}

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
	if outcome == nil {
		return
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
