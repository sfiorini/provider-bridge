// Package provider manages multiple upstream LLM providers and routes
// requests to the correct provider based on the requested model.

package provider

import "context"

// pinnedKeyIndexesKey is the context key carrying the API-key rotation indexes a
// managed ordered attempt selected at plan time.
type pinnedKeyIndexesKey struct{}

// WithPinnedKeyIndex records that one request must use the API key at idx for
// providerKey. A managed ordered attempt pins the index it derived its health
// generation from, so the key that actually signs the request and the
// credential the availability scope names can never disagree — even when a
// concurrent request advances the provider's active index between planning and
// dispatch.
func WithPinnedKeyIndex(ctx context.Context, providerKey string, idx int) context.Context {
	if ctx == nil || providerKey == "" || idx < 0 {
		return ctx
	}
	existing, _ := ctx.Value(pinnedKeyIndexesKey{}).(map[string]int)
	next := make(map[string]int, len(existing)+1)
	for key, value := range existing {
		next[key] = value
	}
	next[providerKey] = idx
	return context.WithValue(ctx, pinnedKeyIndexesKey{}, next)
}

// PinnedKeyIndex returns the rotation index this request pinned for providerKey.
// The second result is false when the request did not pin one, in which case the
// provider's active index applies.
func PinnedKeyIndex(ctx context.Context, providerKey string) (int, bool) {
	if ctx == nil {
		return 0, false
	}
	indexes, _ := ctx.Value(pinnedKeyIndexesKey{}).(map[string]int)
	idx, ok := indexes[providerKey]
	return idx, ok
}
