package format_test

import (
	"encoding/json"
	"testing"

	"providerbridge/internal/format"
)

// TestCoreUsagePresentDistinguishesAbsentFromMeasuredZero pins the usage
// presence contract: a zero value (or nil) is ABSENT usage, while a report a
// verified source produced is present even when every count is zero.
func TestCoreUsagePresentDistinguishesAbsentFromMeasuredZero(t *testing.T) {
	var absent *format.CoreUsage
	if absent.Present() {
		t.Fatal("nil usage reported as present")
	}
	if (&format.CoreUsage{}).Present() {
		t.Fatal("an unreported zero usage reported as present")
	}
	measuredZero := &format.CoreUsage{Reported: true, Source: format.UsageProvenanceAgentPrompt}
	if !measuredZero.Present() {
		t.Fatal("a verified zero report was dropped as absent")
	}
	for _, usage := range []*format.CoreUsage{
		{InputTokens: 1},
		{OutputTokens: 1},
		{TotalTokens: 1},
		{CachedInputTokens: 1},
	} {
		if !usage.Present() {
			t.Fatalf("usage %+v reported as absent", usage)
		}
	}
}

// TestCoreUsageProvenanceIsNotOnTheWire proves provenance is internal: it must
// never leak into a provider payload or a plugin's raw usage JSON.
func TestCoreUsageProvenanceIsNotOnTheWire(t *testing.T) {
	usage := format.CoreUsage{
		InputTokens:  11,
		OutputTokens: 2,
		Reported:     true,
		Source:       format.UsageProvenanceAgentPrompt,
	}
	encoded, err := json.Marshal(usage)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if _, leaked := decoded["Reported"]; leaked {
		t.Fatalf("provenance flag leaked into JSON: %s", encoded)
	}
	if _, leaked := decoded["Source"]; leaked {
		t.Fatalf("provenance source leaked into JSON: %s", encoded)
	}
	if decoded["input_tokens"] != float64(11) || decoded["output_tokens"] != float64(2) {
		t.Fatalf("counts changed shape: %s", encoded)
	}
}
