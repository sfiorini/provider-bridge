// Package api tests cover the masked-secret boundary of POST /config/import.
//
// A masked export (GET /config/export without include_secrets) is the only
// backup/sharing form the console offers, so it must round-trip: importing it
// back has to leave existing credentials untouched instead of persisting the
// mask placeholder ("sk-a****5678") as the real API key.
package api

import (
	"net/http"
	"strings"
	"testing"
)

// TestE2EConfigImportRoundTripKeepsMaskedSecrets walks the full backup cycle
// (export masked -> import -> apply) and asserts the stored provider API key
// and web search keys survive unchanged.
func TestE2EConfigImportRoundTripKeepsMaskedSecrets(t *testing.T) {
	f := newFixture(t)

	const (
		// Longer than 8 characters so maskAPIKey yields first4 + "****" + last4.
		providerKey    = "anthropic"
		providerSecret = "sk-import-roundtrip-5678"
		tavilySecret   = "tvly-import-roundtrip-9876"
	)
	providerMask := maskAPIKey(providerSecret)
	tavilyMask := maskAPIKey(tavilySecret)

	// Rotate the seeded provider's key and set the web search keys, so the
	// round trip has real credentials to preserve.
	if resp := f.request("PUT", "/providers/"+providerKey, map[string]any{"api_key": providerSecret}); resp.Code != http.StatusAccepted {
		t.Fatalf("PUT /providers/%s returned %d: %s", providerKey, resp.Code, resp.Body.String())
	}
	if resp := f.request("PUT", "/web-search", map[string]any{
		"support":           "injected",
		"max_uses":          2,
		"tavily_api_key":    tavilySecret,
		"firecrawl_api_key": "",
		"search_max_rounds": 1,
	}); resp.Code != http.StatusAccepted {
		t.Fatalf("PUT /web-search returned %d: %s", resp.Code, resp.Body.String())
	}
	if resp := f.request("POST", "/changes/apply", nil); resp.Code != http.StatusOK {
		t.Fatalf("POST /changes/apply returned %d: %s", resp.Code, resp.Body.String())
	}

	before, err := f.store.LoadAll()
	if err != nil {
		t.Fatalf("LoadAll before round trip: %v", err)
	}
	if before.ProviderDefs[providerKey].APIKey != providerSecret {
		t.Fatal("setup: provider api_key was not stored verbatim")
	}
	if before.TavilyAPIKey != tavilySecret {
		t.Fatal("setup: tavily_api_key was not stored verbatim")
	}

	// Step 1: masked export must not leak the real secrets.
	exportResp := f.request("GET", "/config/export", nil)
	if exportResp.Code != http.StatusOK {
		t.Fatalf("GET /config/export returned %d: %s", exportResp.Code, exportResp.Body.String())
	}
	exported := exportResp.Body.String()
	if strings.Contains(exported, providerSecret) || strings.Contains(exported, tavilySecret) {
		t.Fatal("masked export leaked a real secret")
	}
	if !strings.Contains(exported, providerMask) || !strings.Contains(exported, tavilyMask) {
		t.Fatalf("expected mask placeholders %q and %q in the masked export", providerMask, tavilyMask)
	}

	// Step 2: importing the masked document must not stage the placeholders as
	// credentials.
	importResp := f.request("POST", "/config/import", map[string]string{"yaml": exported})
	if importResp.Code != http.StatusOK {
		t.Fatalf("POST /config/import of masked export returned %d: %s", importResp.Code, importResp.Body.String())
	}
	pending, err := f.store.ListPendingChanges()
	if err != nil {
		t.Fatalf("ListPendingChanges: %v", err)
	}
	if len(pending) == 0 {
		t.Fatal("expected the import to stage pending changes")
	}
	for _, ch := range pending {
		if strings.Contains(ch.After, "****") {
			t.Fatalf("staged %s %q carries a mask placeholder as a credential", ch.Resource, ch.TargetKey)
		}
	}

	// Step 3: apply must keep the existing real credentials.
	if resp := f.request("POST", "/changes/apply", nil); resp.Code != http.StatusOK {
		t.Fatalf("POST /changes/apply after import returned %d: %s", resp.Code, resp.Body.String())
	}
	after, err := f.store.LoadAll()
	if err != nil {
		t.Fatalf("LoadAll after round trip: %v", err)
	}
	if got := after.ProviderDefs[providerKey].APIKey; got != providerSecret {
		t.Fatalf("masked round trip replaced the stored provider api_key (masked now=%v)", isMaskedSecret(got, providerSecret))
	}
	if after.TavilyAPIKey != tavilySecret {
		t.Fatalf("masked round trip replaced the stored tavily_api_key (masked now=%v)", isMaskedSecret(after.TavilyAPIKey, tavilySecret))
	}
	rtDef, ok := f.rt.Current().Config.ProviderDefs[providerKey]
	if !ok {
		t.Fatalf("runtime config lost provider %q", providerKey)
	}
	if rtDef.APIKey != providerSecret {
		t.Fatal("runtime config lost the provider api_key after the masked round trip")
	}
}

// TestE2EConfigImportRejectsMaskedSecretForNewProvider asserts a mask
// placeholder can never create a provider: nothing is staged, nothing applied.
func TestE2EConfigImportRejectsMaskedSecretForNewProvider(t *testing.T) {
	f := newFixture(t)

	importYAML := `mode: Transform
providers:
  brand-new-provider:
    base_url: https://brand-new.test/api
    api_key: sk-a****5678
    protocol: anthropic
    offers:
      - model: gpt-4o
        priority: 1
        pricing:
          input_price: 2.5
          output_price: 10.0
models:
  gpt-4o:
    display_name: GPT-4o Imported
    context_window: 128000
`
	resp := f.request("POST", "/config/import", map[string]string{"yaml": importYAML})
	if resp.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for a masked api_key on a new provider, got %d: %s", resp.Code, resp.Body.String())
	}
	pending, err := f.store.ListPendingChanges()
	if err != nil {
		t.Fatalf("ListPendingChanges: %v", err)
	}
	if len(pending) != 0 {
		t.Fatalf("expected no staged changes, got %d", len(pending))
	}
	cfg, err := f.store.LoadAll()
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	if _, ok := cfg.ProviderDefs["brand-new-provider"]; ok {
		t.Fatal("masked import must not create a provider")
	}
}

// TestLooksMaskedSecret pins the placeholder shapes the import must recognize.
func TestLooksMaskedSecret(t *testing.T) {
	cases := []struct {
		value string
		want  bool
	}{
		{"", false},
		{"******", true},
		{"****", true},
		{"sk-a****5678", true},
		{"****5678", false},
		{"sk-abcdefgh5678", false},
		{"sk-a***x5678", false},
		{"abcd****wxyz****", false},
	}
	for _, tc := range cases {
		if got := looksMaskedSecret(tc.value); got != tc.want {
			t.Fatalf("looksMaskedSecret(%q) = %v, want %v", tc.value, got, tc.want)
		}
	}
}
