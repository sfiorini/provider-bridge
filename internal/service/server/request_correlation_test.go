// Package server serves the Provider Bridge inbound wire protocols.
//
// This file pins the request correlation id: a caller-supplied id is accepted
// only when it is bounded and log-safe, and one managed ACP request carries it
// through the dispatch, the runner acknowledgement and the terminal result.
package server

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"providerbridge/internal/config"
	"providerbridge/internal/protocol/openai"
)

func TestSanitizeCorrelation(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"qual-1-abc", "qual-1-abc"},
		{"  req:42.1_x  ", "req:42.1_x"},
		{"", ""},
		{"has space", ""},
		{"line\nbreak", ""},
		{`quote"break`, ""},
		{strings.Repeat("a", requestCorrelationLimit+1), ""},
		{strings.Repeat("a", requestCorrelationLimit), strings.Repeat("a", requestCorrelationLimit)},
	}
	for _, testCase := range cases {
		if got := sanitizeCorrelation(testCase.in); got != testCase.want {
			t.Fatalf("sanitizeCorrelation(%q) = %q, want %q", testCase.in, got, testCase.want)
		}
	}
}

func TestWithRequestCorrelationKeepsCallerIDAndGeneratesOtherwise(t *testing.T) {
	req := httptestRequestWithHeader(requestCorrelationHeader, "qual-abc-1")
	if got := requestCorrelationFrom(withRequestCorrelation(context.Background(), req)); got != "qual-abc-1" {
		t.Fatalf("correlation = %q, want the caller-supplied id", got)
	}

	plain := httptestRequestWithHeader("", "")
	first := requestCorrelationFrom(withRequestCorrelation(context.Background(), plain))
	second := requestCorrelationFrom(withRequestCorrelation(context.Background(), plain))
	if !strings.HasPrefix(first, "req-") || first == second {
		t.Fatalf("generated correlation ids = %q and %q, want distinct bridge-generated ids", first, second)
	}

	bad := httptestRequestWithHeader(requestCorrelationHeader, "bad id with spaces")
	generated := requestCorrelationFrom(withRequestCorrelation(context.Background(), bad))
	if generated == "bad id with spaces" || !strings.HasPrefix(generated, "req-") {
		t.Fatalf("an unusable supplied id was kept: %q", generated)
	}
}

// TestRequestCorrelationReachesACPTurnLogs proves one request's id is carried by
// every line an ACP turn produces: dispatch, runner acknowledgement and terminal
// result. The gate relies on that chain to attribute turns per request.
func TestRequestCorrelationReachesACPTurnLogs(t *testing.T) {
	runner := &orderedFakeRunner{}
	env := newACPEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{acpProviderSpec("acp")},
		Routes:    orderedWrapperRoutes("qualified", []config.RouteMember{{Provider: "acp", Model: "glm-5"}}),
	}, runner)

	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(previous) })

	const correlation = "qual-correlation-1"
	body := orderedResponsesBody("qualified", false, map[string]any{"store": false})
	request := newJSONRequest(t, "/v1/responses", body)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set(requestCorrelationHeader, correlation)
	recorder := recordRequest(t, env, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", recorder.Code, recorder.Body.String())
	}

	wanted := map[string]bool{"acp turn dispatch": false, "acp turn started": false, "acp turn result": false}
	for _, line := range strings.Split(logs.String(), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			continue
		}
		message, _ := entry["msg"].(string)
		if _, ok := wanted[message]; !ok {
			continue
		}
		if entry["request_id"] != correlation {
			t.Fatalf("%s line has request_id %v, want %q", message, entry["request_id"], correlation)
		}
		if entry["turn_id"] == "" || entry["turn_id"] == nil {
			t.Fatalf("%s line has no turn_id", message)
		}
		wanted[message] = true
	}
	for message, seen := range wanted {
		if !seen {
			t.Fatalf("no %s line carried the correlation id (logs=%s)", message, logs.String())
		}
	}
}

func httptestRequestWithHeader(name, value string) *http.Request {
	request, _ := http.NewRequest(http.MethodPost, "/v1/responses", nil)
	if name != "" && value != "" {
		request.Header.Set(name, value)
	}
	return request
}

var _ = openai.ResponsesRequest{}
