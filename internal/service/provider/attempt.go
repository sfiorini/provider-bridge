// Package provider manages multiple upstream LLM providers and routes
// requests to the correct provider based on the requested model.
//
// This file holds the single-attempt context marker. A managed ordered wrapper
// owns retry and fallback: when one of its members is dispatched, the member
// attempt must not perform a nested retry of its own (API-key rotation), because
// the coordinator has already committed that attempt's budget and because a
// hidden rotation would bill an unreported credential. The marker travels in the
// request context so no call signature has to grow a "retry" boolean.
package provider

import "context"

// singleAttemptKey is the context key type for the single-attempt marker.
type singleAttemptKey struct{}

// WithSingleAttempt marks ctx so nested upstream retries (API-key rotation)
// are disabled for the duration of one ordered attempt.
func WithSingleAttempt(ctx context.Context) context.Context {
	return context.WithValue(ctx, singleAttemptKey{}, true)
}

// IsSingleAttempt reports whether ctx was marked by WithSingleAttempt.
// A false result keeps the historical rotation behavior.
func IsSingleAttempt(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	marked, _ := ctx.Value(singleAttemptKey{}).(bool)
	return marked
}
