// Package provider tests for the pinned API-key index.
//
// A managed ordered attempt pins the rotation index its health generation was
// derived from, and every key-selection path must honor it: the key that signs
// the request and the credential the availability scope names have to be the
// same key, even when a concurrent request advances the provider's active index
// between planning and dispatch.

package provider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"providerbridge/internal/config"
	"providerbridge/internal/protocol/chat"
)

// multiKeyChatManager builds a chat provider with two keys.
func multiKeyChatManager(t *testing.T, baseURL string) *ProviderManager {
	t.Helper()
	pm, err := NewProviderManager(map[string]ProviderConfig{
		"k": {
			BaseURL:    baseURL,
			APIKey:     "k1,k2",
			Protocol:   config.ProtocolOpenAIChat,
			ModelNames: []string{"m"},
		},
	}, nil)
	if err != nil {
		t.Fatalf("NewProviderManager: %v", err)
	}
	return pm
}

// TestWithPinnedKeyIndexRoundTrips proves the pin is per provider key and that an
// absent pin is distinguishable from index 0.
func TestWithPinnedKeyIndexRoundTrips(t *testing.T) {
	ctx := context.Background()
	if _, ok := PinnedKeyIndex(ctx, "k"); ok {
		t.Fatal("a fresh context reported a pinned index")
	}
	ctx = WithPinnedKeyIndex(ctx, "k", 1)
	if idx, ok := PinnedKeyIndex(ctx, "k"); !ok || idx != 1 {
		t.Fatalf("PinnedKeyIndex(k) = %d,%v, want 1,true", idx, ok)
	}
	if _, ok := PinnedKeyIndex(ctx, "other"); ok {
		t.Fatal("the pin leaked to another provider key")
	}
	// An invalid pin is ignored rather than silently pinning index 0.
	if _, ok := PinnedKeyIndex(WithPinnedKeyIndex(context.Background(), "k", -1), "k"); ok {
		t.Fatal("a negative index was recorded as a pin")
	}
}

// TestRunWithRotationHonorsPinnedIndex proves a single-attempt (managed) caller
// signs with the pinned key, not with whichever key is active at call time.
func TestRunWithRotationHonorsPinnedIndex(t *testing.T) {
	var auths []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auths = append(auths, r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"c1","object":"chat.completion","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
	}))
	defer upstream.Close()

	pm := multiKeyChatManager(t, upstream.URL)
	// A concurrent request rotated the provider to key 2.
	if !pm.AdvanceKeyIndex("k", 0, 1) {
		t.Fatal("AdvanceKeyIndex(0 -> 1) = false")
	}
	ctx := WithPinnedKeyIndex(WithSingleAttempt(context.Background()), "k", 0)
	called := 0
	err := pm.runWithRotation(ctx, "k", func(idx int) error {
		called++
		client := chat.NewClient(chat.ClientConfig{
			BaseURL: pm.ProviderBaseURL("k"),
			APIKey:  pm.ProviderAPIKeyIndex("k", idx),
		})
		_, err := client.CreateChat(ctx, &chat.ChatRequest{
			Model: "m", Messages: []chat.ChatMessage{{Role: "user", Content: "hi"}},
		})
		return err
	})
	if err != nil {
		t.Fatalf("runWithRotation: %v", err)
	}
	if called != 1 {
		t.Fatalf("attempts = %d, want exactly 1 (a managed attempt owns retry)", called)
	}
	if len(auths) != 1 || auths[0] != "Bearer k1" {
		t.Fatalf("upstream saw %v, want the pinned key k1 (the active key k2 is a concurrent rotation)", auths)
	}
	if idx := pm.ActiveKeyIndex("k"); idx != 1 {
		t.Fatalf("active index = %d, want the concurrent rotation preserved", idx)
	}
}
