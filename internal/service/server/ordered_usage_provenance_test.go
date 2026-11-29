// Package server tests for managed ordered routing.
//
// This file closes the usage-provenance and failed-terminal half of the audit:
//
//   - a completion is billed only from a TRUSTED, measured source; absent usage
//     stays absent and a reported all-zero report stays a measurement, on the
//     HTTP Messages and raw Responses wires too (not just the ACP path);
//   - a failed Responses terminal is never recorded as a successful snapshot,
//     never fabricates a completed Response object, and never bills the failed
//     turn's usage.

package server

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"providerbridge/internal/acprunner"
	"providerbridge/internal/config"
	"providerbridge/internal/service/stats"
)

// usageProbeHandler serves a protocol response whose usage object is either
// omitted entirely or present and all-zero.
type usageProbeHandler struct {
	protocol string
	omit     bool
}

// ServeHTTP implements http.Handler.
func (h usageProbeHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	stream := strings.Contains(readBodyForStreamProbe(r), `"stream":true`)
	switch h.protocol {
	case config.ProtocolAnthropic:
		if stream {
			writeRawSSE(w, anthropicUsageProbeStream(h.omit))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(anthropicUsageProbeBody(h.omit)))
	case config.ProtocolOpenAIResponse:
		if stream {
			writeRawSSE(w, responsesUsageProbeStream(h.omit))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(responsesUsageProbeBody(h.omit)))
	default:
		http.Error(w, "unsupported protocol", http.StatusInternalServerError)
	}
}

// anthropicUsageProbeBody is a Messages response that omits `usage` or reports it
// as explicit zeros.
func anthropicUsageProbeBody(omit bool) string {
	usage := `,"usage":{"input_tokens":0,"output_tokens":0}`
	if omit {
		usage = ""
	}
	return `{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn"` + usage + `}`
}

// anthropicUsageProbeStream is the streaming counterpart: message_start and
// message_delta carry usage only when it is reported. An absent provider reports
// nothing at all — a message_start usage object would BE a verified report, so
// the omit case must drop it there too.
func anthropicUsageProbeStream(omit bool) string {
	deltaUsage := `,"usage":{"output_tokens":0}`
	startUsage := `,"usage":{"input_tokens":0,"output_tokens":0}`
	if omit {
		deltaUsage = ""
		startUsage = ""
	}
	frames := []string{
		`event: message_start
data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[],"stop_reason":null` + startUsage + `}}

`,
		`event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

`,
		`event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ok"}}

`,
		`event: content_block_stop
data: {"type":"content_block_stop","index":0}

`,
		`event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null}` + deltaUsage + `}

`,
		`event: message_stop
data: {"type":"message_stop"}

`,
	}
	return strings.Join(frames, "")
}

// responsesUsageProbeBody is a Responses object with an omitted or all-zero usage.
func responsesUsageProbeBody(omit bool) string {
	usage := `,"usage":{"input_tokens":0,"output_tokens":0,"total_tokens":0}`
	if omit {
		usage = ""
	}
	return `{"id":"resp_1","object":"response","created":1,"status":"completed","model":"m","output":[{"type":"message","role":"assistant","id":"msg_1","content":[{"type":"output_text","text":"ok"}]}]` + usage + `}`
}

// responsesUsageProbeStream is the streaming counterpart.
func responsesUsageProbeStream(omit bool) string {
	usage := `,"usage":{"input_tokens":0,"output_tokens":0,"total_tokens":0}`
	if omit {
		usage = ""
	}
	frames := []string{
		`event: response.created
data: {"type":"response.created","response":{"id":"resp_1","object":"response","status":"in_progress","model":"m"}}

`,
		`event: response.output_item.added
data: {"type":"response.output_item.added","output_index":0,"item":{"id":"msg_1","type":"message","role":"assistant","content":[]}}

`,
		`event: content_part.added
data: {"type":"response.content_part.added","item_id":"msg_1","output_index":0,"content_index":0,"part":{"type":"output_text","text":""}}

`,
		`event: response.output_text.delta
data: {"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"ok"}

`,
		`event: response.completed
data: {"type":"response.completed","response":{"id":"resp_1","object":"response","status":"completed","model":"m","output":[{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}]` + usage + `}}

`,
	}
	return strings.Join(frames, "")
}

// TestOrderedMessagesUsageAbsentVersusRealZero proves the Messages inbound keeps
// absent usage absent and a reported all-zero usage a measurement, streaming and
// collected.
func TestOrderedMessagesUsageAbsentVersusRealZero(t *testing.T) {
	cases := []struct {
		name      string
		omit      bool
		wantInput int
		wantNone  bool
	}{
		{name: "absent", omit: true, wantNone: true},
		{name: "real-zero", omit: false},
	}
	for _, testCase := range cases {
		testCase := testCase
		for _, stream := range []bool{false, true} {
			stream := stream
			t.Run(testCase.name+"/stream="+boolLabel(stream), func(t *testing.T) {
				env := newOrderedEnv(t, orderedEnvConfig{
					Providers: []orderedProviderSpec{{
						Key:      "anth",
						Protocol: config.ProtocolAnthropic,
						Models:   []string{"m-anth"},
						Handler:  usageProbeHandler{protocol: config.ProtocolAnthropic, omit: testCase.omit}.ServeHTTP,
					}},
					Routes: orderedWrapperRoutes("coding", []config.RouteMember{{Provider: "anth", Model: "m-anth"}}),
				})
				env.srv.stats = stats.NewSessionStats()
				capture, registry := captureCompletion()
				env.srv.pluginRegistry = registry

				body := `{"model":"coding","max_tokens":8,"messages":[{"role":"user","content":"hi"}]`
				if stream {
					body += `,"stream":true`
				}
				body += "}"
				recorder := env.doMessages(context.Background(), body)
				if recorder.Code != http.StatusOK {
					t.Fatalf("status = %d, want 200 (body=%s)", recorder.Code, recorder.Body.String())
				}
				if !capture.called {
					t.Fatal("no completion was recorded")
				}
				summary := env.srv.stats.Summary()
				if testCase.wantNone {
					if capture.result.Usage.UsageSource != "none" {
						t.Fatalf("usage source = %q, want none for absent usage", capture.result.Usage.UsageSource)
					}
					if capture.result.Cost != 0 {
						t.Fatalf("absent usage was billed %v", capture.result.Cost)
					}
					if summary.Requests != 0 {
						t.Fatalf("accounting recorded %d request(s) for absent usage, want none", summary.Requests)
					}
					return
				}
				if capture.result.Usage.UsageSource != "core" {
					t.Fatalf("usage source = %q, want core for a reported zero", capture.result.Usage.UsageSource)
				}
				if summary.Requests != 1 {
					t.Fatalf("accounting recorded %d request(s) for a measured zero, want exactly 1", summary.Requests)
				}
				if summary.InputTokens != 0 || summary.OutputTokens != 0 {
					t.Fatalf("measured zero was recorded as %d/%d tokens", summary.InputTokens, summary.OutputTokens)
				}
			})
		}
	}
}

// TestOrderedRawResponsesUsageAbsentVersusRealZero is the raw Responses
// passthrough counterpart: usage presence follows the upstream object, and an
// omitted report never becomes a measured zero.
func TestOrderedRawResponsesUsageAbsentVersusRealZero(t *testing.T) {
	cases := []struct {
		name     string
		omit     bool
		wantNone bool
	}{
		{name: "absent", omit: true, wantNone: true},
		{name: "real-zero", omit: false},
	}
	for _, testCase := range cases {
		testCase := testCase
		for _, stream := range []bool{false, true} {
			stream := stream
			t.Run(testCase.name+"/stream="+boolLabel(stream), func(t *testing.T) {
				env := newOrderedEnv(t, orderedEnvConfig{
					Providers: []orderedProviderSpec{{
						Key:      "raw",
						Protocol: config.ProtocolOpenAIResponse,
						Models:   []string{"m-raw"},
						Handler:  usageProbeHandler{protocol: config.ProtocolOpenAIResponse, omit: testCase.omit}.ServeHTTP,
					}},
					Routes: orderedWrapperRoutes("coding", []config.RouteMember{{Provider: "raw", Model: "m-raw"}}),
				})
				env.srv.stats = stats.NewSessionStats()
				capture, registry := captureCompletion()
				env.srv.pluginRegistry = registry

				recorder := env.doResponses(context.Background(), orderedResponsesBody("coding", stream, map[string]any{"store": false}))
				if recorder.Code != http.StatusOK {
					t.Fatalf("status = %d, want 200 (body=%s)", recorder.Code, recorder.Body.String())
				}
				if !capture.called {
					t.Fatal("no completion was recorded")
				}
				summary := env.srv.stats.Summary()
				if testCase.wantNone {
					if capture.result.Usage.UsageSource != "none" {
						t.Fatalf("usage source = %q, want none for absent usage", capture.result.Usage.UsageSource)
					}
					if summary.Requests != 0 {
						t.Fatalf("accounting recorded %d request(s) for absent usage, want none", summary.Requests)
					}
					return
				}
				if capture.result.Usage.UsageSource == "none" {
					t.Fatal("a reported all-zero usage object was treated as absent")
				}
				if summary.Requests != 1 {
					t.Fatalf("accounting recorded %d request(s) for a measured zero, want exactly 1", summary.Requests)
				}
			})
		}
	}
}

// TestOrderedACPResponsesFailedTerminalIsAccountingFailure proves a committed
// Responses stream that ends with response.failed is recorded as a FAILED turn:
// no fabricated completed snapshot, no successful completion, and no billing of
// the failed turn's usage.
func TestOrderedACPResponsesFailedTerminalIsAccountingFailure(t *testing.T) {
	for _, stream := range []bool{false, true} {
		stream := stream
		t.Run("stream="+boolLabel(stream), func(t *testing.T) {
			runner := &orderedFakeRunner{}
			env := newACPEnv(t, orderedEnvConfig{
				Providers: []orderedProviderSpec{acpProviderSpec("acp")},
				Routes:    orderedWrapperRoutes("qualified", []config.RouteMember{{Provider: "acp", Model: "glm-5"}}),
			}, runner)
			env.srv.stats = stats.NewSessionStats()
			runner.setScript(func(turn *orderedFakeTurnStream) {
				if !stream {
					turn.terminal(acprunner.TurnResult{
						Outcome: acprunner.OutcomeFailure,
						Failure: &acprunner.TurnError{Code: "agent_error", Message: "agent crashed"},
						Usage:   &acprunner.TurnUsage{InputTokens: 11, OutputTokens: 7, Source: acprunner.UsageSourceAgentReported},
					})
					return
				}
				// Commit on text, then fail: the failure terminal is emitted after
				// bytes already reached the client.
				if !turn.update(acprunner.TurnUpdate{Kind: acprunner.UpdateText, Text: "partial"}) {
					return
				}
				turn.terminal(acprunner.TurnResult{
					Outcome: acprunner.OutcomeFailure,
					Failure: &acprunner.TurnError{Code: "agent_error", Message: "agent crashed"},
					Usage:   &acprunner.TurnUsage{InputTokens: 11, OutputTokens: 7, Source: acprunner.UsageSourceAgentReported},
				})
			})
			capture, registry := captureCompletion()
			env.srv.pluginRegistry = registry

			recorder := env.doResponses(context.Background(), orderedResponsesBody("qualified", stream, map[string]any{"store": false}))
			body := recorder.Body.String()
			if stream {
				if !strings.Contains(body, "response.failed") {
					t.Fatalf("a failed terminal must reach the committed stream:\n%s", body)
				}
			} else if recorder.Code == http.StatusOK {
				t.Fatalf("a failed turn must not be rendered as a successful Response (body=%s)", body)
			}
			if !capture.called {
				t.Fatal("no completion was recorded for the failed turn")
			}
			if capture.result.Status != "error" {
				t.Fatalf("completion status = %q, want error", capture.result.Status)
			}
			if capture.result.Cost != 0 || capture.result.InputTokens != 0 || capture.result.OutputTokens != 0 {
				t.Fatalf("a failed turn was billed: cost=%v input=%d output=%d",
					capture.result.Cost, capture.result.InputTokens, capture.result.OutputTokens)
			}
			if summary := env.srv.stats.Summary(); summary.Requests != 0 {
				t.Fatalf("accounting recorded %d request(s) for a failed turn, want none", summary.Requests)
			}
		})
	}
}

// TestOrderedACPStreamWithoutTerminalIsNotSuccess proves a committed Responses
// stream that ends without any terminal frame is never reported as a completed
// response: the trace keeps the failure and the completion is an error.
func TestOrderedACPStreamWithoutTerminalIsNotSuccess(t *testing.T) {
	runner := &orderedFakeRunner{}
	env := newACPEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{acpProviderSpec("acp")},
		Routes:    orderedWrapperRoutes("qualified", []config.RouteMember{{Provider: "acp", Model: "glm-5"}}),
	}, runner)
	runner.setScript(func(turn *orderedFakeTurnStream) {
		// Text commits, then the runner connection dies with no terminal result.
		if !turn.update(acprunner.TurnUpdate{Kind: acprunner.UpdateText, Text: "partial"}) {
			return
		}
		turn.endStream()
	})
	capture, registry := captureCompletion()
	env.srv.pluginRegistry = registry

	recorder := env.doResponses(context.Background(), orderedResponsesBody("qualified", true, map[string]any{"store": false}))
	if !strings.Contains(recorder.Body.String(), "response.failed") {
		t.Fatalf("a stream without a terminal must end in a failure frame:\n%s", recorder.Body.String())
	}
	if !capture.called {
		t.Fatal("no completion was recorded")
	}
	if capture.result.Status != "error" {
		t.Fatalf("completion status = %q, want error", capture.result.Status)
	}
}
