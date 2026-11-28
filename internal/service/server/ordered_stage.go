// Package server serves the Provider Bridge inbound wire protocols.
//
// This file implements the commit boundary for coordinated attempts.
//
// A managed wrapper may only fall back to a later member while nothing has been
// written to the client. Because the existing wire writers flush eagerly, the
// coordinator hands every attempt a staging writer instead: headers, status,
// lifecycle frames, role/ping chunks and empty deltas are held in bounded
// attempt-local storage, and the response commits — all staged bytes flush in
// order — immediately before the first semantic content or a validated terminal
// success. After the commit no other member may contribute; a later failure is
// rendered as a protocol-native failure terminal.
//
// The same rule is applied one layer up for the Core-event inbounds, where the
// staging unit is a format.CoreStreamEvent rather than a wire frame.

package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"providerbridge/internal/format"
)

// errStageAbort signals that the staged attempt must stop: it overflowed, spent
// its first-content budget, or received a failure frame. The attempt closure
// turns it into a classified attemptFailure.
var errStageAbort = errors.New("attempt staging aborted")

// frameClass is the commit classification of one staged frame.
type frameClass int

const (
	// frameLifecycle is safe to write only after commit (or discard on retry).
	frameLifecycle frameClass = iota
	// frameSemantic commits the attempt.
	frameSemantic
	// frameTerminalSuccess commits the attempt: a validated successful end.
	frameTerminalSuccess
	// frameFailure aborts the attempt before commit.
	frameFailure
)

// stageProtocol selects the frame classifier for a staged wire body.
type stageProtocol string

const (
	// stageResponsesSSE stages a Responses event stream frame by frame.
	stageResponsesSSE stageProtocol = "responses-sse"
	// stageJSONBody stages a complete JSON body and commits it in one write.
	stageJSONBody stageProtocol = "json-body"
)

// stagedAttemptWriter is an http.ResponseWriter that holds an attempt's output
// until commit. It implements io.Writer and http.Flusher so the existing wire
// writers need no knowledge of it.
type stagedAttemptWriter struct {
	mu     sync.Mutex
	dst    http.ResponseWriter
	header http.Header

	status    int
	committed bool
	aborted   bool
	abortErr  error

	// pending holds staged bytes; post holds post-commit SSE frame fragments
	// that still need the model rewrite.
	pending []byte
	post    []byte

	protocol  stageProtocol
	transform func([]byte) []byte
	limit     int
	budget    time.Duration
	start     time.Time
	now       func() time.Time

	sawTerminal bool
	sawFailure  bool
	failureMsg  string
	writeErr    error
}

// newStagedAttemptWriter builds a staging writer around dst.
func newStagedAttemptWriter(dst http.ResponseWriter, protocol stageProtocol, transform func([]byte) []byte, limit int, budget time.Duration, now func() time.Time) *stagedAttemptWriter {
	if now == nil {
		now = time.Now
	}
	if limit <= 0 {
		limit = stagedAttemptLimit
	}
	return &stagedAttemptWriter{
		dst:       dst,
		header:    make(http.Header),
		protocol:  protocol,
		transform: transform,
		limit:     limit,
		budget:    budget,
		start:     now(),
		now:       now,
	}
}

// Header implements http.ResponseWriter.
func (w *stagedAttemptWriter) Header() http.Header { return w.header }

// WriteHeader records the status. Nothing reaches the client until commit.
func (w *stagedAttemptWriter) WriteHeader(status int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.status == 0 {
		w.status = status
	}
}

// Flush implements http.Flusher. Flushing a staged attempt is a no-op: the
// coordinator owns the commit point.
func (w *stagedAttemptWriter) Flush() {}

// Write implements io.Writer.
func (w *stagedAttemptWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	if w.committed {
		w.mu.Unlock()
		return w.passThrough(p)
	}
	if w.aborted {
		err := w.abortErr
		w.mu.Unlock()
		return 0, err
	}
	if w.budget > 0 && len(w.pending) > 0 && w.now().Sub(w.start) > w.budget {
		w.aborted = true
		w.abortErr = fmt.Errorf("%w: time to first content exceeded %s", errStageAbort, w.budget)
		err := w.abortErr
		w.mu.Unlock()
		return 0, err
	}
	w.pending = append(w.pending, p...)
	if len(w.pending) > w.limit {
		w.aborted = true
		w.abortErr = fmt.Errorf("%w: staged output exceeded %d bytes before any content", errStageAbort, w.limit)
		err := w.abortErr
		w.mu.Unlock()
		return 0, err
	}
	commit := w.classifyPendingLocked()
	aborted := w.aborted
	abortErr := w.abortErr
	w.mu.Unlock()

	if commit {
		if err := w.Commit(); err != nil {
			return 0, err
		}
	}
	if aborted {
		return 0, abortErr
	}
	return len(p), nil
}

// classifyPendingLocked classifies complete staged frames and reports whether the
// attempt must commit now. The caller holds the lock.
func (w *stagedAttemptWriter) classifyPendingLocked() bool {
	if w.protocol != stageResponsesSSE {
		// A buffered JSON body is classified by its status in Finish: error
		// statuses never commit, so the coordinator can still fall back.
		return false
	}
	offset := 0
	for {
		idx := bytes.Index(w.pending[offset:], []byte("\n\n"))
		if idx < 0 {
			return false
		}
		end := offset + idx + 2
		frame := w.pending[offset:end]
		class, message := classifySSEFrame(frame)
		switch class {
		case frameSemantic, frameTerminalSuccess:
			// Commit: every staged lifecycle frame is flushed in order with
			// the frame that decided the commit.
			if class == frameTerminalSuccess {
				w.sawTerminal = true
			}
			return true
		case frameFailure:
			w.sawFailure = true
			w.failureMsg = message
			w.aborted = true
			w.abortErr = fmt.Errorf("%w: upstream failure frame: %s", errStageAbort, message)
			return false
		}
		offset = end
	}
}

// Commit flushes the staged status, headers and bytes, then switches to
// passthrough. It is idempotent.
func (w *stagedAttemptWriter) Commit() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.committed {
		return nil
	}
	status := w.status
	if status == 0 {
		status = http.StatusOK
	}
	for key, values := range w.header {
		for _, value := range values {
			w.dst.Header().Add(key, value)
		}
	}
	w.dst.WriteHeader(status)
	w.committed = true
	if len(w.pending) == 0 {
		return nil
	}
	payload := w.pending
	w.pending = nil
	if w.transform != nil {
		payload = w.transform(payload)
	}
	if _, err := w.dst.Write(payload); err != nil {
		w.writeErr = err
		return err
	}
	w.flush()
	return nil
}

// passThrough writes post-commit bytes to the client. When a frame transformer is
// set, SSE frames are reassembled so a JSON object split across writes is still
// rewritten correctly.
func (w *stagedAttemptWriter) passThrough(p []byte) (int, error) {
	w.mu.Lock()
	transform := w.transform
	protocol := w.protocol
	if transform == nil || protocol != stageResponsesSSE {
		w.mu.Unlock()
		return w.writeRaw(p)
	}
	w.post = append(w.post, p...)
	var out bytes.Buffer
	for {
		idx := bytes.Index(w.post, []byte("\n\n"))
		if idx < 0 {
			break
		}
		frame := w.post[:idx+2]
		w.post = w.post[idx+2:]
		out.Write(transform(frame))
	}
	w.mu.Unlock()
	if out.Len() > 0 {
		if _, err := w.writeRaw(out.Bytes()); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

// writeRaw writes bytes straight to the destination and records a failure.
func (w *stagedAttemptWriter) writeRaw(p []byte) (int, error) {
	n, err := w.dst.Write(p)
	if err != nil {
		w.mu.Lock()
		w.writeErr = err
		w.mu.Unlock()
		return n, err
	}
	w.flush()
	return n, nil
}

// flush flushes the destination when it supports it.
func (w *stagedAttemptWriter) flush() {
	if flusher, ok := w.dst.(http.Flusher); ok {
		flusher.Flush()
	}
}

// Committed reports whether anything reached the client.
func (w *stagedAttemptWriter) Committed() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.committed
}

// Finish closes the attempt and returns its classification: whether the attempt
// committed, and — when it did not — why it failed. A successful empty response
// and a complete 2xx JSON body are both committed here.
func (w *stagedAttemptWriter) Finish() (committed bool, failure *attemptFailure) {
	w.mu.Lock()
	status := w.status
	aborted := w.aborted
	abortErr := w.abortErr
	sawTerminal := w.sawTerminal
	sawFailure := w.sawFailure
	failureMsg := w.failureMsg
	writeErr := w.writeErr
	pending := len(w.pending)
	protocol := w.protocol
	committedFlag := w.committed
	post := len(w.post)
	w.mu.Unlock()

	if writeErr != nil {
		return true, &attemptFailure{Kind: failureTransient,
			Message: fmt.Sprintf("client write failed: %v", writeErr)}
	}
	if committedFlag {
		// Flush any trailing SSE fragment that never formed a complete frame.
		if post > 0 {
			w.mu.Lock()
			tail := w.post
			w.post = nil
			transform := w.transform
			w.mu.Unlock()
			if len(tail) > 0 {
				if transform != nil {
					tail = transform(tail)
				}
				if _, err := w.writeRaw(tail); err != nil {
					return true, &attemptFailure{Kind: failureTransient,
						Message: fmt.Sprintf("client write failed: %v", err)}
				}
			}
		}
		if protocol == stageResponsesSSE && !sawTerminal {
			// The client already has content, but the upstream never produced
			// a terminal event: close the stream with a native failure rather
			// than letting a truncated stream look successful.
			return true, &attemptFailure{Kind: failureTransient,
				Message: "upstream stream ended without a terminal event"}
		}
		return true, nil
	}
	if status >= 400 {
		retryAfter := w.headerRetryAfter()
		if status == http.StatusTooManyRequests || status == http.StatusPaymentRequired {
			return false, &attemptFailure{Kind: failureQuota, Status: status,
				Message: fmt.Sprintf("upstream rejected the request with HTTP %d", status), RetryAfter: retryAfter}
		}
		return false, &attemptFailure{Kind: classifyStatus(status), Status: status,
			Message: fmt.Sprintf("upstream returned HTTP %d", status), RetryAfter: retryAfter}
	}
	if sawFailure {
		return false, &attemptFailure{Kind: failureTransient, Status: status,
			Message: failureMsg, RetryAfter: w.headerRetryAfter()}
	}
	if aborted {
		return false, &attemptFailure{Kind: failureTransient, Message: abortErr.Error()}
	}
	if protocol == stageResponsesSSE && !sawTerminal {
		// EOF without a terminal event is a failure, even after staged
		// lifecycle output (a truncated stream must never look successful).
		message := "upstream stream ended without a terminal event"
		if pending == 0 {
			message = "upstream stream produced no output"
		}
		return false, &attemptFailure{Kind: failureTransient, Status: status, Message: message}
	}
	if status == 0 || (status >= 200 && status < 300) {
		// A successful empty response is eligible to commit.
		if err := w.Commit(); err != nil {
			return true, &attemptFailure{Kind: failureTransient,
				Message: fmt.Sprintf("client write failed: %v", err)}
		}
		return true, nil
	}
	return false, &attemptFailure{Kind: failureTransient, Status: status,
		Message: fmt.Sprintf("upstream returned HTTP %d without a body", status)}
}

// headerRetryAfter reads the parsed Retry-After of the staged upstream headers.
func (w *stagedAttemptWriter) headerRetryAfter() time.Duration {
	w.mu.Lock()
	raw := w.header.Get("Retry-After")
	w.mu.Unlock()
	return parseRetryAfter(raw, w.now())
}

// ============================================================================
// SSE frame classification
// ============================================================================

// sseFrameProbe is the union shape used to classify Responses, Anthropic and
// Chat SSE frames without committing to one protocol's types.
type sseFrameProbe struct {
	Type  string          `json:"type"`
	Delta json.RawMessage `json:"delta"`
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
	} `json:"error"`
	Choices []struct {
		Delta struct {
			Role             string            `json:"role"`
			Content          string            `json:"content"`
			ReasoningContent string            `json:"reasoning_content"`
			ToolCalls        []json.RawMessage `json:"tool_calls"`
		} `json:"delta"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
	ContentBlock *struct {
		Type  string          `json:"type"`
		Text  string          `json:"text"`
		Input json.RawMessage `json:"input"`
	} `json:"content_block"`
	Usage json.RawMessage `json:"usage"`
}

// classifySSEFrame classifies one complete SSE frame (including its trailing
// blank line).
func classifySSEFrame(frame []byte) (frameClass, string) {
	payload, eventName := ssePayload(frame)
	if len(payload) == 0 {
		return frameLifecycle, ""
	}
	if string(payload) == "[DONE]" {
		return frameTerminalSuccess, ""
	}

	var probe sseFrameProbe
	if err := json.Unmarshal(payload, &probe); err != nil {
		// An unparseable frame is treated as semantic: never silently drop
		// content, and never retry after forwarding it.
		return frameSemantic, ""
	}
	if eventName == "error" || probe.Type == "error" || probe.Type == "response.failed" {
		message := "upstream reported an error"
		if probe.Error != nil && probe.Error.Message != "" {
			message = probe.Error.Message
		}
		return frameFailure, message
	}
	if strings.Contains(string(payload), "\"choices\"") {
		return classifyChatChunk(&probe)
	}

	switch probe.Type {
	case "ping":
		return frameLifecycle, ""
	case "response.created", "response.in_progress",
		"response.output_item.added", "response.content_part.added",
		"response.reasoning_summary_part.added":
		return frameLifecycle, ""
	case "response.completed", "response.incomplete", "message_stop", "message_delta":
		return frameTerminalSuccess, ""
	case "message_start", "content_block_start":
		if contentBlockHasPayload(&probe) {
			return frameSemantic, ""
		}
		return frameLifecycle, ""
	case "content_block_delta":
		if deltaHasPayload(probe.Delta) {
			return frameSemantic, ""
		}
		return frameLifecycle, ""
	case "response.output_text.delta", "response.function_call_arguments.delta",
		"response.reasoning_summary_text.delta", "response.reasoning_text.delta":
		if deltaHasPayload(probe.Delta) {
			return frameSemantic, ""
		}
		return frameLifecycle, ""
	case "content_block_stop", "response.output_item.done", "response.content_part.done",
		"response.output_text.done", "response.function_call_arguments.done",
		"response.reasoning_summary_text.done", "response.reasoning_summary_part.done":
		return frameSemantic, ""
	}
	// Unknown frames are semantic: forwarding them means the client already has
	// part of the response, so the attempt must commit rather than fall back.
	return frameSemantic, ""
}

// classifyChatChunk classifies a Chat Completions chunk.
func classifyChatChunk(probe *sseFrameProbe) (frameClass, string) {
	if len(probe.Choices) == 0 {
		// A usage-only chunk is the terminal success; an empty chunk is
		// lifecycle noise.
		if len(probe.Usage) > 0 && string(probe.Usage) != "null" {
			return frameTerminalSuccess, ""
		}
		return frameLifecycle, ""
	}
	for _, choice := range probe.Choices {
		if choice.Delta.Content != "" || choice.Delta.ReasoningContent != "" || len(choice.Delta.ToolCalls) > 0 {
			return frameSemantic, ""
		}
		if choice.FinishReason != nil && *choice.FinishReason != "" {
			return frameTerminalSuccess, ""
		}
	}
	return frameLifecycle, ""
}

// contentBlockHasPayload reports whether a content_block_start already carries
// content (a non-empty text block or tool input).
func contentBlockHasPayload(probe *sseFrameProbe) bool {
	if probe.ContentBlock == nil {
		return false
	}
	if probe.ContentBlock.Text != "" {
		return true
	}
	input := strings.TrimSpace(string(probe.ContentBlock.Input))
	return input != "" && input != "null" && input != "{}"
}

// deltaHasPayload reports whether a delta field carries non-empty text.
func deltaHasPayload(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return text != ""
	}
	var probe struct {
		Text        string `json:"text"`
		Thinking    string `json:"thinking"`
		PartialJSON string `json:"partial_json"`
	}
	if err := json.Unmarshal(raw, &probe); err == nil {
		return probe.Text != "" || probe.Thinking != "" || probe.PartialJSON != ""
	}
	return true
}

// ssePayload extracts the data payload and event name from one frame.
func ssePayload(frame []byte) ([]byte, string) {
	var data []byte
	event := ""
	for _, line := range strings.Split(string(frame), "\n") {
		line = strings.TrimRight(line, "\r")
		switch {
		case strings.HasPrefix(line, "data:"):
			chunk := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			if len(data) > 0 {
				data = append(data, '\n')
			}
			data = append(data, chunk...)
		case strings.HasPrefix(line, "event:"):
			event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		}
	}
	return data, event
}

// ============================================================================
// Model identity rewrite (public alias ↔ actual offer)
// ============================================================================

// rewriteResponsesModelFrames builds a transform that reports the public wrapper
// ID in every Responses object and nested stream snapshot, while the actual
// offer stays in the internal usage/billing records.
func rewriteResponsesModelFrames(publicModel string) func([]byte) []byte {
	if publicModel == "" {
		return nil
	}
	return func(payload []byte) []byte {
		return rewriteModelFields(payload, publicModel)
	}
}

// rewriteModelFields rewrites "model" (and nested "response.model") inside an SSE
// byte stream or a single JSON body.
func rewriteModelFields(payload []byte, publicModel string) []byte {
	if len(payload) == 0 {
		return payload
	}
	if !bytes.Contains(payload, []byte("\"model\"")) &&
		!bytes.Contains(payload, []byte("\"data:\"")) &&
		!bytes.Contains(payload, []byte("data: ")) {
		return payload
	}
	if bytes.Contains(payload, []byte("data: ")) {
		var out bytes.Buffer
		for _, line := range strings.SplitAfter(string(payload), "\n") {
			trimmed := strings.TrimRight(line, "\n")
			if strings.HasPrefix(trimmed, "data:") {
				rest := strings.TrimPrefix(trimmed, "data:")
				rest = strings.TrimPrefix(rest, " ")
				if rest == "[DONE]" || strings.TrimSpace(rest) == "" {
					out.WriteString(line)
					continue
				}
				out.WriteString("data: ")
				out.Write(rewriteModelJSON([]byte(rest), publicModel, true))
				if strings.HasSuffix(line, "\n") {
					out.WriteString("\n")
				}
				continue
			}
			out.WriteString(line)
		}
		return out.Bytes()
	}
	return rewriteModelJSON(payload, publicModel, false)
}

// rewriteModelJSON sets the model identity of one JSON object. For an SSE
// envelope the nested Response object (and an existing top-level model) is
// rewritten — the envelope itself is not a Response and gains no model field. For
// a plain non-streaming Response body the top-level model is set.
func rewriteModelJSON(payload []byte, publicModel string, envelope bool) []byte {
	var body map[string]any
	if err := json.Unmarshal(payload, &body); err != nil {
		return payload
	}
	if envelope {
		if _, ok := body["model"]; ok {
			body["model"] = publicModel
		}
		if nested, ok := body["response"].(map[string]any); ok {
			nested["model"] = publicModel
		}
	} else {
		body["model"] = publicModel
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		return payload
	}
	return encoded
}

// ============================================================================
// Core event staging (Messages / Chat inbounds)
// ============================================================================

// coreStage holds Core events until the attempt commits.
type coreStage struct {
	events []format.CoreStreamEvent
	bytes  int
	limit  int
	budget time.Duration
	start  time.Time
	now    func() time.Time
	commit bool
}

// newCoreStage builds a Core event stager.
func newCoreStage(limit int, budget time.Duration, now func() time.Time) *coreStage {
	if now == nil {
		now = time.Now
	}
	if limit <= 0 {
		limit = stagedAttemptLimit
	}
	return &coreStage{limit: limit, budget: budget, start: now(), now: now}
}

// add classifies one event and reports whether the attempt is settled: either
// committed (semantic content or a validated terminal success) or failed.
func (st *coreStage) add(event format.CoreStreamEvent) (settled bool, failure *attemptFailure) {
	if st.commit {
		return true, nil
	}
	switch event.Type {
	case format.CoreEventFailed:
		message := "upstream reported an error"
		if event.Error != nil && event.Error.Message != "" {
			message = event.Error.Message
		}
		return true, &attemptFailure{Kind: failureTransient, Message: message}
	case format.CoreEventCompleted, format.CoreEventIncomplete:
		st.events = append(st.events, event)
		st.commit = true
		return true, nil
	case format.CoreTextDelta:
		if event.Delta != "" {
			st.events = append(st.events, event)
			st.commit = true
			return true, nil
		}
	case format.CoreToolCallArgsDelta, format.CoreToolCallArgsDone, format.CoreContentBlockDone:
		st.events = append(st.events, event)
		st.commit = true
		return true, nil
	}
	st.events = append(st.events, event)
	st.bytes += eventWeight(event)
	if st.bytes > st.limit {
		return true, &attemptFailure{Kind: failureTransient,
			Message: fmt.Sprintf("staged stream exceeded %d bytes before any content", st.limit)}
	}
	if st.budget > 0 && st.now().Sub(st.start) > st.budget {
		return true, &attemptFailure{Kind: failureTransient,
			Message: fmt.Sprintf("time to first content exceeded %s", st.budget)}
	}
	return false, nil
}

// eventWeight is a cheap size proxy for the staged-byte limit.
func eventWeight(event format.CoreStreamEvent) int {
	weight := 48 + len(event.Delta) + len(event.Model) + len(event.ItemID)
	if event.ContentBlock != nil {
		weight += len(event.ContentBlock.Text) + len(event.ContentBlock.ReasoningText) + len(event.ContentBlock.ToolInput)
	}
	return weight
}

// replayCoreEvents returns a channel that first re-emits the staged events and
// then continues with rest. A stream that ends without a terminal event is
// closed with a failure event so the client adapter renders a protocol-native
// error terminal instead of a silently truncated stream.
func replayCoreEvents(staged []format.CoreStreamEvent, rest <-chan format.CoreStreamEvent, onDone func()) <-chan format.CoreStreamEvent {
	if onDone == nil {
		onDone = func() {}
	}
	out := make(chan format.CoreStreamEvent)
	go func() {
		defer close(out)
		defer onDone()
		sawTerminal := false
		for _, event := range staged {
			if isTerminalCoreEvent(event) {
				sawTerminal = true
			}
			out <- event
		}
		for event := range rest {
			if isTerminalCoreEvent(event) {
				sawTerminal = true
			}
			out <- event
		}
		if !sawTerminal {
			out <- format.CoreStreamEvent{
				Type:  format.CoreEventFailed,
				Error: &format.CoreError{Type: "upstream_error", Message: "upstream stream ended without a terminal event"},
			}
		}
	}()
	return out
}

// isTerminalCoreEvent reports whether an event ends the stream.
func isTerminalCoreEvent(event format.CoreStreamEvent) bool {
	switch event.Type {
	case format.CoreEventCompleted, format.CoreEventIncomplete, format.CoreEventFailed:
		return true
	}
	return false
}

// drainCoreEvents reads and discards an abandoned stream so the upstream
// goroutine can finish instead of blocking on a full channel.
func drainCoreEvents(events <-chan format.CoreStreamEvent) {
	go func() {
		for range events {
		}
	}()
}

// writePostCommitFailure emits a protocol-native failure terminal for a staged
// Responses attempt whose upstream died after commit.
func writePostCommitFailure(w http.ResponseWriter, message string) {
	payload, err := json.Marshal(map[string]any{
		"type": "response.failed",
		"response": map[string]any{
			"status": "failed",
			"error": map[string]any{
				"code":    "upstream_error",
				"message": message,
			},
		},
	})
	if err != nil {
		return
	}
	_, _ = io.WriteString(w, "event: response.failed\ndata: "+string(payload)+"\n\n")
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
}
