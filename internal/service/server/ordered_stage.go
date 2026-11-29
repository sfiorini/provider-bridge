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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"providerbridge/internal/format"
	"providerbridge/internal/protocol/openai"
	"providerbridge/internal/service/stats"
)

// errStageAbort signals that the staged attempt must stop: it overflowed, spent
// its first-content budget, or received a failure frame. The attempt closure
// turns it into a classified attemptFailure.
var errStageAbort = errors.New("attempt staging aborted")

// postCommitFrameLimit bounds ONE post-commit SSE frame the writer still has to
// reassemble before it can classify it. The verdict is frozen at the one
// terminal, so a frame that arrives after it is discarded without being buffered
// (see verdictFrozen). This bound covers the frames BEFORE the verdict: a frame
// bigger than it can never be parsed within a bounded amount of memory, so the
// stream is sealed as a failure instead of growing without limit. It is
// deliberately far above a normal Responses terminal (which carries the whole
// response object) and far above the pre-commit staging limit.
//
// The bound is enforced on EVERY frame — one that is already complete inside a
// single write as well as one that is still being reassembled — so it does not
// depend on where the upstream's write boundaries happen to fall: a 9 MiB frame
// delivered as one write and the same frame delivered as sixteen writes are
// refused identically.
const postCommitFrameLimit = 8 << 20

// frameClass is the commit classification of one staged frame.
type frameClass int

const (
	// frameLifecycle is safe to write only after commit (or discard on retry).
	frameLifecycle frameClass = iota
	// frameSemantic commits the attempt.
	frameSemantic
	// frameTerminalSuccess commits the attempt: a validated successful end.
	frameTerminalSuccess
	// frameTerminalInvalid is a success-terminal EVENT whose payload is not a
	// valid terminal (no Response object, no id/status, or an error). It is
	// never forwarded: before the commit it aborts the attempt, and after the
	// commit it is dropped so Finish closes the stream with one native failure
	// terminal instead of handing the client a terminal it cannot decode.
	frameTerminalInvalid
	// frameTerminalFailure is a DECODABLE native failure terminal: a Responses
	// `response.failed` event carrying a Response object with status "failed"
	// and, when the stream opened with one, that stream's response id. Only this
	// shape may be forwarded as the failure terminal.
	frameTerminalFailure
	// frameFailure aborts the attempt before commit. After the commit it is
	// NORMALIZED: a generic `error` event, or a response.failed whose payload is
	// not a decodable Responses terminal, is replaced by the bridge's own typed
	// response.failed frame — forwarding it raw would hand a strict client a
	// terminal it cannot decode.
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
//
// After the commit the writer is no longer a pass-through: it reassembles SSE
// frames and gates them, tracking the terminal the client actually received. A
// managed stream carries EXACTLY ONE terminal, and nothing follows it. Without
// that gate the writer could only see pre-commit frames — and a stream that
// committed at its first text delta would report "no terminal" at Finish and
// append response.failed after response.completed.
type stagedAttemptWriter struct {
	requestContext context.Context // original consumer context for collected delivery
	mu             sync.Mutex
	dst            http.ResponseWriter
	header         http.Header

	status    int
	committed bool
	aborted   bool
	abortErr  error

	// pending holds staged bytes; post holds post-commit SSE frame fragments
	// that still need the model rewrite and the terminal gate.
	pending []byte
	post    []byte

	protocol  stageProtocol
	transform func([]byte) []byte
	limit     int
	budget    time.Duration
	start     time.Time
	now       func() time.Time

	// sawTerminal records a validated success terminal in the stream (staged or
	// already forwarded); terminalForwarded/failureWritten record the ONE
	// terminal frame that actually reached the client. sawFailure/failureMsg
	// describe an upstream failure frame, whether or not it was forwarded.
	sawTerminal       bool
	sawFailure        bool
	terminalForwarded bool
	failureWritten    bool
	failureMsg        string
	writeErr          error
	// sealed records that the committed stream is already a FAILURE: an invalid
	// terminal (or a terminal belonging to another protocol) was received after
	// the commit. Nothing may recover it into a success afterwards — a later
	// valid terminal is not forwarded, and Finish closes the stream with ONE
	// protocol-native failure terminal.
	sealed bool
	// responseID is the Responses object id the stream OPENED with. A terminal
	// naming a different response is not this request's terminal, and the native
	// failure terminal names the opened response.
	responseID string
	// responseModel is the model identity the stream OPENED with, echoed on the
	// native failure terminal.
	responseModel string
	// lastSeqNum is the highest sequence_number the stream carried, so the native
	// failure terminal continues the sequence instead of restarting it.
	lastSeqNum int64
	sawSeq     bool
	// upstreamBodyErr records that the upstream body could not be read to its end,
	// as reported by the wire writer that copies it (io.Copy). It is NOT a client
	// write failure (writeErr): a body read that failed partway is upstream
	// evidence. A collected (non-streaming) body that was cut short is a TRUNCATED
	// response and must never be committed as a success; a stream that already
	// delivered its terminal stays a success, because the consumer received a
	// complete, validated turn before the read failed.
	upstreamBodyErr error
	// deliveredUsage is the BILLING evidence of what the consumer received: the
	// last measured usage report the DELIVERED frames carried, frozen when the
	// validated terminal reached it. It replaces retaining the whole streamed body
	// solely to price it — a large answer used to be held in memory twice (trace
	// capture plus delivery) for one usage object — and it cannot be altered by a
	// frame the terminal gate drops, or by a frame that arrives after the terminal.
	deliveredUsage stagedDeliveredUsage
	completion     func(delivered stagedDeliveredUsage)
	finished       bool
}

// stagedDeliveredUsage is the bounded billing verdict of one managed raw
// passthrough.
//
// Delivered is true only when a VALIDATED success terminal reached the consumer;
// Present says the delivered frames carried a measured usage report, and the
// frozen values are that report. A turn that delivered no terminal is billed as
// an error, and an absent report is never recorded as a measured zero.
type stagedDeliveredUsage struct {
	Delivered bool
	Present   bool
	Usage     stats.Usage
	Raw       openai.Usage
	Source    string
}

// stageOutcome is the result of closing one staged attempt.
type stageOutcome struct {
	// Committed reports that bytes reached the client: no other member may
	// contribute, and the request belongs to this attempt.
	Committed bool
	// Failure describes what went wrong AFTER the commit (nil on success).
	Failure *attemptFailure
	// Rendered reports that the failure terminal already reached the client, so
	// the caller must not emit a second one.
	Rendered bool
	// ClientGone reports that the destination rejected the write. Nothing more
	// can be sent, and a downstream disconnect must not penalize health.
	ClientGone bool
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

// noteUpstreamBodyError records that reading the upstream body failed. It is
// called by the raw passthrough that copies the body into this writer, so the
// stage can tell a truncated 200 body (never committable) from a stream whose
// terminal already reached the consumer (a delivered success).
func (w *stagedAttemptWriter) noteUpstreamBodyError(err error) {
	if err == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.upstreamBodyErr == nil {
		w.upstreamBodyErr = err
	}
}

// verdictFrozen reports whether the ONE terminal verdict already reached the
// consumer (or the stream was sealed as a failure). Once it has, nothing may
// change the wire, the health verdict or the billing verdict — and nothing may
// be buffered for a later frame that can never be forwarded.
func (w *stagedAttemptWriter) verdictFrozen() bool {
	return w.terminalForwarded || w.failureWritten || w.sealed
}

// Write implements io.Writer.
func (w *stagedAttemptWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	if w.committed {
		err := w.emitLocked(p, false)
		w.mu.Unlock()
		return len(p), err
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
	var emitErr error
	if commit {
		emitErr = w.commitLocked()
	}
	w.mu.Unlock()
	if emitErr != nil {
		return 0, emitErr
	}
	if aborted {
		return 0, abortErr
	}
	return len(p), nil
}

// nextSSEFrame returns the length of the complete frame at the start of buf,
// including its blank-line terminator, and whether one is present. SSE accepts
// both LF and CRLF line endings, so a frame ends at the earliest "\n\n" or
// "\r\n\r\n": matching only "\n\n" treated a CRLF stream as one endless tail,
// which never committed and failed the whole request.
func nextSSEFrame(buf []byte) (int, bool) {
	lfEnd, crlfEnd := -1, -1
	if idx := bytes.Index(buf, []byte("\n\n")); idx >= 0 {
		lfEnd = idx + 2
	}
	if idx := bytes.Index(buf, []byte("\r\n\r\n")); idx >= 0 {
		crlfEnd = idx + 4
	}
	switch {
	case lfEnd < 0 && crlfEnd < 0:
		return 0, false
	case lfEnd < 0:
		return crlfEnd, true
	case crlfEnd < 0:
		return lfEnd, true
	case crlfEnd <= lfEnd:
		return crlfEnd, true
	default:
		return lfEnd, true
	}
}

// settleFrameIdentity records the Responses identity and sequence a frame
// carries and reports a terminal frame that names a DIFFERENT response than the
// one the stream opened. A sequence_number is tracked so the native failure
// terminal continues the stream's sequence instead of restarting it. The caller
// holds the lock.
func (w *stagedAttemptWriter) settleFrameIdentity(frame []byte, class frameClass) (frameClass, string) {
	snapshot := responsesSnapshot(frame)
	if snapshot.id != "" {
		if w.responseID == "" {
			// The first snapshot that names a response IS the identity the
			// stream opened with (response.created / response.in_progress).
			w.responseID = snapshot.id
			w.responseModel = snapshot.model
		} else if class == frameTerminalSuccess && snapshot.id != w.responseID {
			return frameTerminalInvalid, fmt.Sprintf("upstream terminal named response %q, want the opened %q", snapshot.id, w.responseID)
		}
	}
	if snapshot.seq != nil {
		w.sawSeq = true
		if *snapshot.seq > w.lastSeqNum {
			w.lastSeqNum = *snapshot.seq
		}
	}
	if class == frameTerminalSuccess && snapshot.id == "" && w.responseID != "" {
		// The stream opened with a response identity, so a terminal that names
		// NO response cannot be proven to be this request's terminal.
		return frameTerminalInvalid, fmt.Sprintf("upstream terminal carried no response id, want the opened %q", w.responseID)
	}
	return class, ""
}

// classifyPendingLocked classifies every complete staged frame and reports
// whether the attempt must commit now. The caller holds the lock.
//
// The FIRST deciding frame sets the outcome: a semantic or terminal-success
// frame commits, a failure frame before either aborts so another member may
// serve. Frames after the decision only update the terminal record — they are
// part of the same buffer the commit write emits through the frame gate.
func (w *stagedAttemptWriter) classifyPendingLocked() bool {
	if w.protocol != stageResponsesSSE {
		// A buffered JSON body is classified by its status in Finish: error
		// statuses never commit, so the coordinator can still fall back.
		return false
	}
	commit := false
	decided := false
	offset := 0
	for {
		end, ok := nextSSEFrame(w.pending[offset:])
		if !ok {
			return commit
		}
		frame := w.pending[offset : offset+end]
		offset += end
		class, message := classifySSEFrame(frame, w.protocol)
		if refined, identityMessage := w.settleFrameIdentity(frame, class); refined != class {
			class, message = refined, identityMessage
		}
		if class == frameTerminalSuccess {
			w.sawTerminal = true
		}
		if class == frameFailure || class == frameTerminalFailure || class == frameTerminalInvalid {
			w.sawFailure = true
			w.failureMsg = message
		}
		if decided {
			continue
		}
		switch class {
		case frameFailure, frameTerminalFailure, frameTerminalInvalid:
			// Before the commit an upstream failure is the FALLBACK window: no
			// bytes reached the consumer, so a sibling member may still serve and
			// the failure must not cool this offer.
			decided = true
			w.aborted = true
			w.abortErr = fmt.Errorf("%w: upstream failure frame: %s", errStageAbort, message)
		case frameSemantic, frameTerminalSuccess:
			decided = true
			commit = true
		}
	}
}

// Commit flushes the staged status, headers and bytes, then switches to the
// post-commit frame gate. It is idempotent.
func (w *stagedAttemptWriter) Commit() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.commitLocked()
}

// commitLocked performs the one-way transition from staging to the wire.
func (w *stagedAttemptWriter) commitLocked() error {
	if w.committed {
		return nil
	}
	if err := w.collectedContextErr(); err != nil {
		return err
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
	// A rewritten or re-framed body no longer matches the upstream's declared
	// length: the writer may drop a duplicate terminal, append one, or rewrite
	// model identity. Keeping the stale value truncates or hangs the client.
	if w.transform != nil || w.protocol == stageResponsesSSE {
		w.header.Del("Content-Length")
		w.dst.Header().Del("Content-Length")
	}
	w.dst.WriteHeader(status)
	w.committed = true
	payload := w.pending
	w.pending = nil
	return w.emitLocked(payload, false)
}

// emitLocked writes bytes to the client: whole for a buffered body, and frame by
// frame through the terminal gate for an SSE stream. A trailing partial frame is
// kept for the next write (or flushed by Finish).
func (w *stagedAttemptWriter) emitLocked(p []byte, final bool) error {
	if len(p) > 0 {
		if w.protocol != stageResponsesSSE {
			if w.transform != nil {
				p = w.transform(p)
			}
			if err := w.writeRawLocked(p); err != nil {
				return err
			}
		} else {
			if w.verdictFrozen() {
				// The one terminal already reached the consumer: the rest of the body
				// is neither forwarded nor buffered. Keeping it would hold a large
				// trailing answer (or a duplicate terminal) in memory for a frame that
				// can never be delivered.
				return nil
			}
			w.post = append(w.post, p...)
			for {
				end, ok := nextSSEFrame(w.post)
				if !ok {
					break
				}
				frame := w.post[:end]
				w.post = w.post[end:]
				if len(frame) > postCommitFrameLimit {
					// A COMPLETE frame above the bound cannot be classified within bounded
					// memory either. Enforcing the bound only on the unterminated residue
					// made it depend on write boundaries: the same oversized frame was
					// forwarded whole when the upstream happened to end it inside one
					// write. Nothing of it reaches the consumer; the stream is sealed so
					// Finish closes it with ONE native failure terminal.
					w.sealFrameOverflowLocked(len(frame))
					return nil
				}
				if out, forward := w.gateFrameLocked(frame); forward {
					if err := w.writeRawLocked(out); err != nil {
						return err
					}
				}
				if w.verdictFrozen() {
					// Ignore the rest of this write as soon as the verdict freezes.
					w.post = nil
					return nil
				}
			}
			if len(w.post) > postCommitFrameLimit {
				// One frame that never ends cannot be classified within bounded
				// memory. The stream is sealed as a failure, so Finish closes it with
				// ONE native failure terminal instead of buffering the frame forever.
				w.sealFrameOverflowLocked(len(w.post))
				return nil
			}
		}
	}
	if final && len(w.post) > 0 {
		tail := w.post
		w.post = nil
		if w.upstreamBodyErr != nil {
			// The body was CUT, not ended: the missing blank line is evidence of a
			// truncation, not of an upstream that simply omitted its terminator. A
			// terminal that never reached its own frame boundary is not promoted into
			// a success here — the stream is sealed so Finish closes it with ONE native
			// failure terminal.
			w.sealTruncatedTailLocked()
			return nil
		}
		// The stream ended inside its last frame. A terminal that arrived without
		// its trailing blank line is still the terminal: it goes through the same
		// gate, so it is forwarded at most once and never followed by a second
		// (failure) terminal. The frame is DISPATCHED, though: an SSE client only
		// acts on an event when the blank line ends it, so forwarding the raw tail
		// would leave the consumer with an invisible terminal and a stream that
		// looks truncated.
		if out, forward := w.gateFrameLocked(tail); forward {
			return w.writeRawLocked(terminateSSEFrame(out))
		}
		return nil
	}
	return nil
}

// terminateSSEFrame completes a frame that arrived without its blank line,
// matching the frame's own line ending. A frame that already carries its
// terminator is returned unchanged.
func terminateSSEFrame(frame []byte) []byte {
	switch {
	case bytes.HasSuffix(frame, []byte("\r\n\r\n")), bytes.HasSuffix(frame, []byte("\n\n")):
		return frame
	case bytes.HasSuffix(frame, []byte("\r\n")):
		return append(frame, '\r', '\n')
	case bytes.HasSuffix(frame, []byte("\n")):
		return append(frame, '\n')
	default:
		return append(frame, '\n', '\n')
	}
}

// gateFrameLocked decides whether one complete post-commit frame may reach the
// client. Exactly one terminal is forwarded, and nothing follows it: a stream
// that already reported response.completed can never append response.failed, and
// a forwarded failure never gains a second failure terminal.
func (w *stagedAttemptWriter) gateFrameLocked(frame []byte) ([]byte, bool) {
	if w.verdictFrozen() {
		// The verdict is FROZEN once the one terminal reached the client (or the
		// stream was sealed as a failure). A later frame — a foreign terminal, a
		// malformed success, a duplicate, extra content — must not alter the
		// wire, the health verdict or the billing verdict: it is dropped before
		// any state is touched. (Sealing after a DELIVERED success used to flip
		// the billing verdict to "no terminal delivered", so a turn the consumer
		// received was recorded and billed as an error.)
		return nil, false
	}
	class, message := classifySSEFrame(frame, w.protocol)
	if refined, identityMessage := w.settleFrameIdentity(frame, class); refined != class {
		class, message = refined, identityMessage
	}
	if class == frameTerminalFailure {
		if snapshot := responsesSnapshot(frame); snapshot.id != "" && w.responseID != "" && snapshot.id != w.responseID {
			// It ends a DIFFERENT response than the one this stream opened:
			// forwarding it would give the consumer a terminal for someone
			// else's turn. Normalize it onto this stream's identity instead.
			class = frameFailure
			message = fmt.Sprintf("upstream failure named response %q, want the opened %q: %s",
				snapshot.id, w.responseID, messageOr(message, "upstream reported an error"))
		}
	}
	switch class {
	case frameTerminalSuccess:
		// Freeze the billing evidence ON the terminal that is about to be
		// delivered: its usage is the report the consumer's answer carries, and
		// nothing after it may change that.
		w.rememberUsageLocked(frame)
		w.sawTerminal = true
		w.terminalForwarded = true
	case frameTerminalInvalid:
		// A malformed (or foreign-protocol) success terminal is never forwarded:
		// the stream is SEALED as a failure, so no later frame can turn it back
		// into a success, and Finish closes it with the ONE native failure
		// terminal.
		w.sealed = true
		w.sawFailure = true
		w.failureMsg = message
		return nil, false
	case frameTerminalFailure:
		// A decodable native failure terminal is forwarded as the ONE failure
		// terminal: it already carries this stream's identity and the upstream's
		// error object.
		w.sawFailure = true
		w.failureWritten = true
		w.failureMsg = message
	case frameFailure:
		// An error arrived, but not in the shape a Responses client can decode (a
		// generic `error` event, or a response.failed whose payload is not a
		// typed terminal). The consumer still needs a terminal it can parse, so
		// the bridge NORMALIZES it into its own typed response.failed frame with
		// this stream's identity and sequence — never a raw foreign frame.
		w.sawFailure = true
		w.failureWritten = true
		w.failureMsg = message
		sequence := int64(-1)
		if snapshot := responsesSnapshot(frame); snapshot.seq != nil {
			// The upstream's own slot in the stream: continue its sequence
			// instead of fabricating a new one.
			sequence = *snapshot.seq
		}
		if err := w.emitFailureTerminalAtLocked(message, sequence); err != nil {
			w.writeErr = err
		}
		return nil, false
	}
	if w.transform != nil {
		frame = w.transform(frame)
	}
	return frame, true
}

// writeRawLocked writes bytes straight to the destination and records a failure.
// The bytes that ACTUALLY reached the consumer are retained: a completion verdict
// must be computed from what was delivered, never from the raw upstream copy the
// frame gate suppressed (a duplicate terminal, a foreign frame, a raw tail).
func (w *stagedAttemptWriter) writeRawLocked(p []byte) error {
	if len(p) == 0 {
		return nil
	}
	if err := w.collectedContextErr(); err != nil {
		w.writeErr = err
		return err
	}
	if err := writeWholeBody(w.dst, p); err != nil {
		w.writeErr = err
		return err
	}
	if err := w.collectedContextErr(); err != nil {
		w.writeErr = err
		return err
	}
	w.noteDeliveredUsage(p)
	w.flush()
	return nil
}

func (w *stagedAttemptWriter) collectedContextErr() error {
	if w.protocol == stageJSONBody && w.requestContext != nil {
		return w.requestContext.Err()
	}
	return nil
}

// noteDeliveredUsage records the LAST measured usage report the bytes that
// actually reached the consumer carried. Only the values are kept (a few
// integers), never the bytes: a streamed answer can be megabytes long and a
// completion needs one usage object.
func (w *stagedAttemptWriter) noteDeliveredUsage(p []byte) {
	if w.terminalForwarded || w.sealed {
		// The verdict (and its usage) is frozen at the delivered terminal.
		return
	}
	w.rememberUsageLocked(p)
}

// rememberUsageLocked refreshes the frozen usage from bytes that reached the
// consumer. The LAST measured report wins, which is the report the terminal frame
// carries on both the Responses and Chat wires.
func (w *stagedAttemptWriter) rememberUsageLocked(p []byte) {
	stream := w.protocol == stageResponsesSSE
	usage, raw, source, ok := openAIUsageFromResponse(p, stream)
	if !ok {
		return
	}
	w.deliveredUsage = stagedDeliveredUsage{Present: true, Usage: usage, Raw: raw, Source: source}
}

// DeferCompletion registers accounting for a managed attempt. Finish invokes it
// once with the delivery verdict and bounded usage evidence. Before Finish, the
// staged bytes can still be refused or fail to reach the consumer.
func (w *stagedAttemptWriter) DeferCompletion(fn func(delivered stagedDeliveredUsage)) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.completion = fn
}

// flush flushes the destination when it supports it.
func (w *stagedAttemptWriter) flush() {
	if flusher, ok := w.dst.(http.Flusher); ok {
		flusher.Flush()
	}
}

// retainedBodyBytes reports how many bytes of the forwarded body the writer is
// still holding. Completion accounting must not need the body (only the usage the
// delivered terminal carried), so this is expected to stay zero for a stream: a
// multi-megabyte answer would otherwise be retained twice — once for the trace
// capture and once for a single usage object.
func (w *stagedAttemptWriter) retainedBodyBytes() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.pending) + len(w.post)
}

// Committed reports whether anything reached the client.
func (w *stagedAttemptWriter) Committed() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.committed
}

// clientGoneOutcome classifies a rejected client write: the attempt committed
// (bytes were handed to the connection) but nothing more can be delivered, and
// a downstream disconnect must never penalize member health.
func (w *stagedAttemptWriter) clientGoneOutcome(err error) stageOutcome {
	return stageOutcome{
		Committed:  true,
		ClientGone: true,
		Failure: &attemptFailure{Kind: failureCanceled, ClientGone: true,
			Message: fmt.Sprintf("client connection failed: %v", err)},
	}
}

// Finish closes the attempt and returns its classification. A successful empty
// response and a complete 2xx JSON body are committed here. A committed stream
// that reached no terminal is closed with ONE protocol-native failure terminal.
func (w *stagedAttemptWriter) Finish() stageOutcome {
	w.mu.Lock()
	if w.finished {
		w.mu.Unlock()
		return stageOutcome{Committed: w.committed}
	}
	w.finished = true
	outcome := w.finishLocked()
	if outcome.Committed {
		if err := w.collectedContextErr(); err != nil {
			outcome = w.clientGoneOutcome(err)
		}
	}
	terminalDelivered := w.terminalDeliveredLocked(outcome)
	completion := w.completion
	w.completion = nil
	delivered := w.deliveredUsage
	// The verdict (and the usage frozen at the delivered terminal) is the
	// evidence; a turn that never delivered its terminal carries no billing.
	delivered.Delivered = terminalDelivered
	if !terminalDelivered {
		delivered.Present = false
		delivered.Usage = stats.Usage{}
		delivered.Raw = openai.Usage{}
		delivered.Source = ""
	}
	w.mu.Unlock()
	if completion != nil {
		// Outside the lock: completion accounting prices the turn and runs plugin
		// hooks, and nothing it does may re-enter this writer.
		completion(delivered)
	}
	return outcome
}

// terminalDeliveredLocked reports whether the consumer actually received a
// validated success terminal for this attempt.
func (w *stagedAttemptWriter) terminalDeliveredLocked(outcome stageOutcome) bool {
	if !outcome.Committed || outcome.Failure != nil || w.writeErr != nil {
		return false
	}
	if w.protocol != stageResponsesSSE {
		// A buffered body IS the terminal: it was committed whole.
		return true
	}
	return w.terminalForwarded && !w.sealed
}

// finishLocked closes the attempt. The caller holds the lock.
func (w *stagedAttemptWriter) finishLocked() stageOutcome {
	if w.writeErr != nil {
		return w.clientGoneOutcome(w.writeErr)
	}
	if !w.committed && w.protocol == stageResponsesSSE && len(w.pending) > 0 {
		// The stream ended inside its last frame. A terminal that arrived without
		// its trailing blank line is still the terminal, so the tail is classified
		// exactly like a complete frame: a valid success commits and is dispatched
		// (emitLocked appends the missing blank line), a failure still falls back,
		// and semantic content commits with a native failure terminal after it.
		w.classifyFinalTailLocked()
	}
	if w.writeErr != nil {
		return w.clientGoneOutcome(w.writeErr)
	}
	if w.committed {
		return w.finishCommittedLocked()
	}
	status := w.status
	if status >= 400 {
		retryAfter := w.headerRetryAfterLocked()
		if status == http.StatusTooManyRequests || status == http.StatusPaymentRequired {
			return stageOutcome{Failure: &attemptFailure{Kind: failureQuota, Status: status,
				Message: fmt.Sprintf("upstream rejected the request with HTTP %d", status), RetryAfter: retryAfter}}
		}
		return stageOutcome{Failure: &attemptFailure{Kind: classifyStatus(status), Status: status,
			Message: fmt.Sprintf("upstream returned HTTP %d", status), RetryAfter: retryAfter}}
	}
	if w.sawFailure {
		return stageOutcome{Failure: &attemptFailure{Kind: failureTransient, Status: status,
			Message: w.failureMsg, RetryAfter: w.headerRetryAfterLocked()}}
	}
	if w.aborted {
		return stageOutcome{Failure: &attemptFailure{Kind: failureTransient, Message: w.abortErr.Error()}}
	}
	if w.protocol == stageResponsesSSE && !w.sawTerminal {
		// EOF without a terminal event is a failure, even after staged
		// lifecycle output (a truncated stream must never look successful).
		message := "upstream stream ended without a terminal event"
		if len(w.pending) == 0 {
			message = "upstream stream produced no output"
		}
		if w.upstreamBodyErr != nil {
			message += ": " + w.upstreamBodyErr.Error()
		}
		return stageOutcome{Failure: &attemptFailure{Kind: failureTransient, Status: status, Message: message}}
	}
	if w.protocol == stageJSONBody && status >= 200 && status < 300 {
		// A collected body is the WHOLE answer, and it is validated before it is
		// committed: a 200 with a body the upstream never finished (a read that
		// failed, a truncated JSON object) is not a response the consumer can
		// parse. Nothing reached the client yet, so this is still the fallback
		// window — the failure is transient and a sibling member may serve.
		switch {
		case w.upstreamBodyErr != nil:
			return stageOutcome{Failure: &attemptFailure{Kind: failureTransient, Status: status,
				Message: "upstream response body was cut short: " + w.upstreamBodyErr.Error()}}
		case len(w.pending) == 0:
			return stageOutcome{Failure: &attemptFailure{Kind: failureTransient, Status: status,
				Message: "upstream returned an empty body for a collected response"}}
		case !json.Valid(w.pending):
			return stageOutcome{Failure: &attemptFailure{Kind: failureTransient, Status: status,
				Message: "upstream returned a truncated or invalid JSON body"}}
		}
		if message := validateCollectedResponsesBody(w.pending); message != "" {
			// Complete JSON is not yet a Response object. A 200 carrying an error
			// envelope, a failed status, a bare array or null committed as if it were an
			// answer, so the consumer received a "success" it cannot decode and the
			// fallback window was spent. Nothing reached the client yet: the failure is
			// transient and a sibling member may serve.
			return stageOutcome{Failure: &attemptFailure{Kind: failureTransient, Status: status,
				Message: "upstream returned HTTP 200 with " + message + " instead of a native Response object"}}
		}
	}
	if status == 0 || (status >= 200 && status < 300) {
		// A successful empty response is eligible to commit.
		if err := w.commitLocked(); err != nil {
			return w.clientGoneOutcome(err)
		}
		return stageOutcome{Committed: true}
	}
	return stageOutcome{Failure: &attemptFailure{Kind: failureTransient, Status: status,
		Message: fmt.Sprintf("upstream returned HTTP %d without a body", status)}}
}

// validateCollectedResponsesBody reports why a collected 2xx body is not the
// native Response object a Responses client can decode, or "" when it is.
//
// The collected wire has exactly one shape: a Response object with the response
// id, the "response" object type, a SUCCESSFUL terminal status, an output array
// and no error. Anything else — an `{"error":…}` envelope, `"status":"failed"`,
// a bare `[]` or `null` — is a body the consumer would have to reject, so it must
// never commit as this attempt's answer.
func validateCollectedResponsesBody(body []byte) string {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return "an empty body"
	}
	if trimmed[0] != '{' {
		return "a body that is not a JSON object"
	}
	var probe struct {
		ID     json.RawMessage `json:"id"`
		Object string          `json:"object"`
		Status string          `json:"status"`
		Output json.RawMessage `json:"output"`
		Error  json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(trimmed, &probe); err != nil {
		return "a body that is not a JSON object"
	}
	if errorText := bytes.TrimSpace(probe.Error); len(errorText) > 0 && string(errorText) != "null" {
		return "an error envelope"
	}
	if probe.Object != "response" {
		return fmt.Sprintf("object %q instead of \"response\"", probe.Object)
	}
	switch probe.Status {
	case "completed", "incomplete":
	default:
		if probe.Status == "" {
			return "a Response object with no status"
		}
		return fmt.Sprintf("status %q instead of a successful terminal", probe.Status)
	}
	var id string
	if json.Unmarshal(probe.ID, &id) != nil || strings.TrimSpace(id) == "" {
		return "a Response object with no id"
	}
	if output := bytes.TrimSpace(probe.Output); len(output) == 0 || output[0] != '[' {
		return "a Response object with no output array"
	}
	return ""
}

// sealFrameOverflowLocked marks the committed stream as a failure because one
// frame cannot be classified inside the bounded frame limit. The caller holds the
// lock.
func (w *stagedAttemptWriter) sealFrameOverflowLocked(size int) {
	w.post = nil
	w.sealed = true
	w.sawFailure = true
	w.failureMsg = fmt.Sprintf("upstream frame of %d bytes exceeds the %d-byte frame bound", size, postCommitFrameLimit)
}

// sealTruncatedTailLocked marks the stream as a failure because it ended inside a
// frame after the upstream body was cut short. The caller holds the lock.
func (w *stagedAttemptWriter) sealTruncatedTailLocked() {
	w.sealed = true
	w.sawFailure = true
	message := "upstream stream ended inside a frame after the body was cut short"
	if w.upstreamBodyErr != nil {
		message += ": " + w.upstreamBodyErr.Error()
	}
	w.failureMsg = message
}

// classifyFinalTailLocked classifies the trailing partial frame of a stream that
// ended without its blank line, and commits the attempt when the tail decides it.
// The caller holds the lock.
func (w *stagedAttemptWriter) classifyFinalTailLocked() {
	if w.aborted {
		// A failure frame already decided the attempt: the buffered lifecycle
		// frames must not be re-read as one unterminated tail.
		return
	}
	if w.upstreamBodyErr != nil {
		// A body that was CUT short cannot prove a terminal: the unterminated frame
		// IS the truncation (a terminal whose closing brace never arrived), so it is
		// never promoted into a success. Finish reports the truncated stream as the
		// transient failure it is, and the fallback window stays open.
		return
	}
	offset := 0
	for {
		end, ok := nextSSEFrame(w.pending[offset:])
		if !ok {
			break
		}
		offset += end
	}
	if offset >= len(w.pending) {
		// No partial frame: every complete frame was already classified.
		return
	}
	tail := w.pending[offset:]
	class, message := classifySSEFrame(tail, w.protocol)
	if refined, identityMessage := w.settleFrameIdentity(tail, class); refined != class {
		class, message = refined, identityMessage
	}
	switch class {
	case frameFailure, frameTerminalFailure, frameTerminalInvalid:
		if w.committed && class != frameTerminalFailure {
			// The stream already committed content: an invalid (or
			// unnormalizable) terminal seals it as a failure and can never be
			// recovered into a success.
			w.sealed = true
		}
		w.sawFailure = true
		w.failureMsg = message
	case frameTerminalSuccess, frameSemantic:
		if class == frameTerminalSuccess {
			w.sawTerminal = true
		}
		if err := w.commitLocked(); err != nil {
			w.writeErr = err
		}
	}
}

// finishCommittedLocked classifies an already-committed attempt.
func (w *stagedAttemptWriter) finishCommittedLocked() stageOutcome {
	if err := w.emitLocked(nil, true); err != nil {
		return w.clientGoneOutcome(err)
	}
	if w.protocol != stageResponsesSSE {
		return stageOutcome{Committed: true}
	}
	switch {
	case w.terminalForwarded:
		// The client received the validated success terminal. Only the frame that
		// was actually WRITTEN settles the attempt: a terminal the classifier saw
		// but the gate dropped is not evidence the consumer got one.
		return stageOutcome{Committed: true}
	case w.failureWritten:
		// The upstream failure terminal already reached the client: report the
		// committed failure without appending a second one.
		message := w.failureMsg
		if message == "" {
			message = "upstream reported an error"
		}
		return stageOutcome{Committed: true, Rendered: true,
			Failure: &attemptFailure{Kind: failureTransient, Message: message}}
	case w.sawFailure:
		// A malformed or foreign-protocol terminal sealed this stream as a
		// failure. It is never recoverable into a success — not even by a later
		// valid terminal — so the consumer is told with ONE typed failure
		// terminal instead of being left with content and no verdict.
		message := w.failureMsg
		if message == "" {
			message = "upstream produced an invalid terminal"
		}
		if err := w.emitFailureTerminalLocked(message); err != nil {
			return w.clientGoneOutcome(err)
		}
		return stageOutcome{Committed: true, Rendered: true,
			Failure: &attemptFailure{Kind: failureTransient, Message: message}}
	case w.sawTerminal:
		// A validated terminal was classified but never forwarded. The client
		// cannot be left believing the turn ended, so it is closed like any other
		// unterminated stream.
		message := "upstream terminal was classified but never delivered"
		if err := w.emitFailureTerminalLocked(message); err != nil {
			return w.clientGoneOutcome(err)
		}
		return stageOutcome{Committed: true, Rendered: true,
			Failure: &attemptFailure{Kind: failureTransient, Message: message}}
	default:
		message := "upstream stream ended without a terminal event"
		if w.upstreamBodyErr != nil {
			message += ": " + w.upstreamBodyErr.Error()
		}
		if err := w.emitFailureTerminalLocked(message); err != nil {
			return w.clientGoneOutcome(err)
		}
		return stageOutcome{Committed: true, Rendered: true,
			Failure: &attemptFailure{Kind: failureTransient, Message: message}}
	}
}

// emitFailureTerminalLocked writes the one native failure terminal of a
// committed stream whose upstream produced none. It goes through the same frame
// transform as the rest of the stream, so a public wrapper ID is preserved.
func (w *stagedAttemptWriter) emitFailureTerminalLocked(message string) error {
	sequence := int64(-1)
	if w.sawSeq {
		sequence = w.lastSeqNum + 1
		w.lastSeqNum = sequence
	}
	return w.emitFailureTerminalAtLocked(message, sequence)
}

// emitFailureTerminalAtLocked writes the native failure terminal at an explicit
// sequence (-1 for a stream that never carried one). It exists for the
// normalized case: an upstream error frame that carried a sequence number keeps
// its own slot instead of shifting the stream by one.
func (w *stagedAttemptWriter) emitFailureTerminalAtLocked(message string, sequence int64) error {
	if sequence >= 0 && sequence > w.lastSeqNum {
		w.lastSeqNum = sequence
		w.sawSeq = true
	}
	frame := []byte("event: response.failed\ndata: " +
		string(responsesFailureFrame(w.responseID, w.responseModel, sequence, message)) + "\n\n")
	if w.transform != nil {
		frame = w.transform(frame)
	}
	return w.writeRawLocked(frame)
}

// responsesFailureFrame encodes ONE protocol-native response.failed event.
//
// A Responses client parses a typed event, not a status code: an event carrying
// only `{"type":"response.failed","error":…}` is undecodable by a strict client
// and loses the identity of the response it terminates. The frame therefore
// carries the sequence_number that continues the stream, and a Response object
// with the id the stream OPENED with, the "response" object type, an EMPTY output
// array (the items that were not delivered) and the error object.
//
// sequence < 0 means the stream never carried a sequence number, so none is
// fabricated.
func responsesFailureFrame(id, model string, sequence int64, message string) []byte {
	response := map[string]any{
		"object": "response",
		"status": "failed",
		"output": []any{},
		"error": map[string]any{
			"code":    "upstream_error",
			"message": message,
		},
	}
	if id != "" {
		response["id"] = id
	}
	if model != "" {
		response["model"] = model
	}
	event := map[string]any{
		"type":     "response.failed",
		"response": response,
	}
	if sequence >= 0 {
		event["sequence_number"] = sequence
	}
	payload, err := json.Marshal(event)
	if err != nil {
		return []byte(`{"type":"response.failed","response":{"object":"response","status":"failed","output":[]}}`)
	}
	return payload
}

// headerRetryAfterLocked reads the parsed Retry-After of the staged headers.
func (w *stagedAttemptWriter) headerRetryAfterLocked() time.Duration {
	raw := w.header.Get("Retry-After")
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
	// Response is the lifecycle snapshot a Responses terminal carries. A success
	// terminal without it (or without its id/status) is not a validated success:
	// a strict client cannot decode it, and treating it as one would settle the
	// stream on a frame that proves nothing.
	Response *struct {
		ID     string `json:"id"`
		Model  string `json:"model"`
		Status string `json:"status"`
		Error  *struct {
			Message string `json:"message"`
		} `json:"error"`
	} `json:"response"`
	// SequenceNumber orders the events of one Responses stream. A native failure
	// terminal the bridge appends must continue the sequence, not restart it.
	SequenceNumber *int64 `json:"sequence_number"`
}

// classifySSEFrame classifies one complete SSE frame (including its trailing
// blank line) for the wire the writer is staging.
//
// The classifier is PROTOCOL-SPECIFIC. A managed Responses stream used to be
// classified by shape alone, so a Chat Completions finish chunk, a `[DONE]`
// marker or an Anthropic `message_stop` was accepted as a successful Responses
// terminal: the consumer received a "success" it cannot decode, and the attempt
// settled as delivered. Only the events the Responses wire itself defines can
// terminate (or carry) a Responses stream.
func classifySSEFrame(frame []byte, protocol stageProtocol) (frameClass, string) {
	switch protocol {
	case stageJSONBody:
		// A buffered body is classified by its HTTP status in Finish.
		return frameSemantic, ""
	default:
		return classifyResponsesSSEFrame(frame)
	}
}

// classifyResponsesSSEFrame classifies one frame of a Responses event stream.
func classifyResponsesSSEFrame(frame []byte) (frameClass, string) {
	payload, eventName := ssePayload(frame)
	if len(payload) == 0 {
		return frameLifecycle, ""
	}
	if string(payload) == "[DONE]" {
		// [DONE] is the CHAT COMPLETIONS end marker. The Responses wire has no
		// such event, so a Responses stream that carries one is speaking the
		// wrong protocol: settling it as a success would report a turn the
		// consumer cannot decode as complete.
		return frameTerminalInvalid, "upstream carried a Chat Completions [DONE] marker on a Responses wire"
	}

	var probe sseFrameProbe
	if err := json.Unmarshal(payload, &probe); err != nil {
		// An unparseable frame is treated as semantic: never silently drop
		// content, and never retry after forwarding it.
		return frameSemantic, ""
	}
	eventType := probe.Type
	if eventType == "" {
		// Some gateways carry the type only in the SSE `event:` line.
		eventType = eventName
	}
	// A frame whose shape belongs to another wire protocol is foreign here.
	if class, message, foreign := classifyForeignFrame(payload, &probe, eventType); foreign {
		return class, message
	}
	if eventType == "response.failed" {
		message := "upstream reported an error"
		if probe.Error != nil && probe.Error.Message != "" {
			message = probe.Error.Message
		}
		if probe.Response != nil && probe.Response.Error != nil && probe.Response.Error.Message != "" {
			message = probe.Response.Error.Message
		}
		if invalid := validateResponsesFailureTerminal(&probe); invalid != "" {
			// A response.failed a strict client cannot decode (no Response
			// object, the wrong status, no error object) is normalized below.
			return frameFailure, invalid + ": " + message
		}
		return frameTerminalFailure, message
	}
	if eventName == "error" || probe.Type == "error" {
		// The generic SSE error event is not a Responses terminal at all. It is
		// recorded as a failure so the writer can NORMALIZE it into the typed
		// response.failed frame a Responses client expects.
		message := "upstream reported an error"
		if probe.Error != nil && probe.Error.Message != "" {
			message = probe.Error.Message
		}
		return frameFailure, message
	}

	switch eventType {
	case "response.created", "response.in_progress",
		"response.output_item.added", "response.content_part.added",
		"response.reasoning_summary_part.added":
		return frameLifecycle, ""
	case "response.completed", "response.incomplete":
		if message, ok := validateResponsesTerminal(&probe, eventType); !ok {
			return frameTerminalInvalid, message
		}
		return frameTerminalSuccess, ""
	case "response.output_text.delta", "response.function_call_arguments.delta",
		"response.reasoning_summary_text.delta", "response.reasoning_text.delta":
		if deltaHasPayload(probe.Delta) {
			return frameSemantic, ""
		}
		return frameLifecycle, ""
	case "response.output_item.done", "response.content_part.done",
		"response.output_text.done", "response.function_call_arguments.done",
		"response.reasoning_summary_text.done", "response.reasoning_summary_part.done":
		return frameSemantic, ""
	case "":
		// No type at all: an unknown shape. Treat it as semantic (the client
		// already has part of the answer) rather than guessing a protocol.
		return frameSemantic, ""
	}
	// Unknown frames are semantic: forwarding them means the client already has
	// part of the response, so the attempt must commit rather than fall back.
	return frameSemantic, ""
}

// classifyForeignFrame reports whether a frame carries a shape from another wire
// protocol (Chat Completions or Anthropic Messages). Its TERMINALS are rejected:
// a foreign terminal must never settle a Responses attempt as a success. Foreign
// content frames stay semantic (the bytes are on the wire, so the attempt may
// commit but must not claim a success terminal it did not receive).
func classifyForeignFrame(payload []byte, probe *sseFrameProbe, eventType string) (frameClass, string, bool) {
	if strings.HasPrefix(eventType, "response.") {
		// A Responses event that merely nests a "choices"-looking field is not a
		// foreign frame; the protocol name decides, not a substring.
		return frameLifecycle, "", false
	}
	if strings.Contains(string(payload), `"choices"`) {
		class, message := classifyChatChunk(probe)
		if class == frameTerminalSuccess {
			return frameTerminalInvalid, "upstream carried a Chat Completions terminal on a Responses wire: " + messageOr(message, "foreign terminal"), true
		}
		return class, "", true
	}
	switch eventType {
	case "message_start", "content_block_start", "content_block_delta",
		"content_block_stop", "ping":
		// Anthropic Messages lifecycle/content: semantic, never a terminal.
		if contentBlockHasPayload(probe) || deltaHasPayload(probe.Delta) || eventType == "content_block_stop" {
			return frameSemantic, "", true
		}
		return frameLifecycle, "", true
	case "message_delta", "message_stop":
		return frameTerminalInvalid, "upstream carried an Anthropic Messages terminal (" + eventType + ") on a Responses wire", true
	}
	return frameLifecycle, "", false
}

// messageOr returns message, or fallback when it is empty.
func messageOr(message, fallback string) string {
	if strings.TrimSpace(message) == "" {
		return fallback
	}
	return message
}

// validateResponsesFailureTerminal reports why one response.failed payload is not
// the typed terminal a Responses client can decode, or "" when it is.
//
// A `{"type":"response.failed"}` event without a Response object, with a status
// other than "failed", or without an error object is undecodable as a terminal:
// forwarding it would leave the consumer with content and no usable verdict.
func validateResponsesFailureTerminal(probe *sseFrameProbe) string {
	if probe.Response == nil {
		return "upstream response.failed carried no response object"
	}
	if probe.Response.Status != "failed" {
		return fmt.Sprintf("upstream response.failed carried status %q", probe.Response.Status)
	}
	if probe.Response.Error == nil || strings.TrimSpace(probe.Response.Error.Message) == "" {
		return "upstream response.failed carried no error object"
	}
	return ""
}

// validateResponsesTerminal checks that a Responses terminal payload is the
// snapshot its event type promises. An unvalidated terminal is how a truncated
// or malformed upstream frame settles a stream as a success. The id is optional
// here because the bridge's OWN synthesized Responses stream can open with an
// empty id; terminal IDENTITY against the stream's opening snapshot is checked
// by the writer instead.
func validateResponsesTerminal(probe *sseFrameProbe, eventType string) (string, bool) {
	if probe.Response == nil {
		return "upstream terminal event carried no response object", false
	}
	if probe.Response.Error != nil && probe.Response.Error.Message != "" {
		return probe.Response.Error.Message, false
	}
	want := strings.TrimPrefix(eventType, "response.")
	if probe.Response.Status == "" {
		return fmt.Sprintf("upstream terminal %s carried no status", eventType), false
	}
	if probe.Response.Status != want {
		return fmt.Sprintf("upstream terminal %s carried status %q", eventType, probe.Response.Status), false
	}
	return "", true
}

// responsesFrameIdentity is the Responses identity one frame carries, if any.
type responsesFrameIdentity struct {
	id    string
	model string
	seq   *int64
}

// responsesSnapshot reads the response id, model and sequence_number a frame
// carries.
func responsesSnapshot(frame []byte) responsesFrameIdentity {
	payload, _ := ssePayload(frame)
	if len(payload) == 0 {
		return responsesFrameIdentity{}
	}
	var probe struct {
		Response *struct {
			ID    string `json:"id"`
			Model string `json:"model"`
		} `json:"response"`
		SequenceNumber *int64 `json:"sequence_number"`
	}
	if err := json.Unmarshal(payload, &probe); err != nil {
		return responsesFrameIdentity{}
	}
	snapshot := responsesFrameIdentity{seq: probe.SequenceNumber}
	if probe.Response != nil {
		snapshot.id = strings.TrimSpace(probe.Response.ID)
		snapshot.model = strings.TrimSpace(probe.Response.Model)
	}
	return snapshot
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
//
// SSE is parsed with the SAME splitter and payload reader the terminal gate uses
// (nextSSEFrame / ssePayload). A hand-rolled line scan disagreed with it in two
// legal shapes: `data:` does NOT require a space after the colon, and one event
// may carry its JSON across several `data:` lines. Both used to slip through
// unrewritten, leaking the upstream offer id to a consumer that asked for the
// public alias.
func rewriteModelFields(payload []byte, publicModel string) []byte {
	if len(payload) == 0 {
		return payload
	}
	if out, ok := rewriteSSEPayload(payload, publicModel); ok {
		return out
	}
	if bytes.Contains(payload, []byte(`"model"`)) {
		return rewriteModelJSON(payload, publicModel, false)
	}
	return payload
}

// rewriteSSEPayload rewrites every frame of a stream (or one frame) through the
// shared SSE reader. It reports whether the bytes ARE an SSE stream: a JSON body
// that merely contains the text "data:" somewhere is left to the JSON rewrite.
func rewriteSSEPayload(payload []byte, publicModel string) ([]byte, bool) {
	if !looksLikeSSE(payload) {
		return nil, false
	}
	var out bytes.Buffer
	rest := payload
	for {
		end, ok := nextSSEFrame(rest)
		if !ok {
			break
		}
		out.Write(rewriteSSEFrame(rest[:end], publicModel))
		rest = rest[end:]
	}
	if len(rest) > 0 {
		// A trailing partial frame (the last write before EOF) is still an
		// event's data line: rewrite it, terminator or not.
		out.Write(rewriteSSEFrame(rest, publicModel))
	}
	return out.Bytes(), true
}

// looksLikeSSE reports whether any line of payload is an SSE field line.
func looksLikeSSE(payload []byte) bool {
	for _, line := range strings.Split(string(payload), "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.HasPrefix(line, "data:") || strings.HasPrefix(line, "event:") {
			return true
		}
	}
	return false
}

// rewriteSSEFrame rewrites the data payload of one frame and rebuilds the frame,
// preserving its event/id lines and its line ending. A frame that is not JSON, or
// that carries no model identity, is returned unchanged.
func rewriteSSEFrame(frame []byte, publicModel string) []byte {
	payload, _ := ssePayload(frame)
	if len(payload) == 0 || string(payload) == "[DONE]" {
		return frame
	}
	updated, changed := rewriteModelValue(payload, publicModel, true)
	if !changed {
		return frame
	}
	return rebuildSSEFrame(frame, updated)
}

// rebuildSSEFrame replaces the frame's data lines with the single rewritten
// payload, keeping every other field line and the frame's line ending. Collapsing
// a multi-line payload into one data line is legal SSE and keeps the JSON a
// single object.
func rebuildSSEFrame(frame []byte, payload []byte) []byte {
	body := frame
	switch {
	case bytes.HasSuffix(frame, []byte("\r\n\r\n")):
		body = frame[:len(frame)-4]
	case bytes.HasSuffix(frame, []byte("\n\n")):
		body = frame[:len(frame)-2]
	}
	nl := "\n"
	if bytes.Contains(body, []byte("\r\n")) {
		nl = "\r\n"
	}
	var out bytes.Buffer
	wroteData := false
	for _, line := range strings.Split(string(body), "\n") {
		trimmed := strings.TrimRight(line, "\r")
		if strings.HasPrefix(trimmed, "data:") {
			if wroteData {
				continue
			}
			wroteData = true
			out.WriteString("data: ")
			out.Write(payload)
			out.WriteString(nl)
			continue
		}
		out.WriteString(trimmed)
		out.WriteString(nl)
	}
	// The blank line that terminates the frame: the body already ends with one
	// newline per line, so the frame terminator is exactly one more.
	out.WriteString(nl)
	return out.Bytes()
}

// rewriteModelJSON sets the model identity of one JSON object. For an SSE
// envelope the nested Response object (and an existing top-level model) is
// rewritten — the envelope itself is not a Response and gains no model field. For
// a plain non-streaming Response body the top-level model is set.
func rewriteModelJSON(payload []byte, publicModel string, envelope bool) []byte {
	updated, changed := rewriteModelValue(payload, publicModel, envelope)
	if !changed {
		return payload
	}
	return updated
}

// rewriteModelValue rewrites the model identity of one JSON object, reporting the
// encoded object and whether anything changed. A payload that is not JSON, or that
// already carries the public identity, reports changed=false so an untouched frame
// is never re-encoded.
func rewriteModelValue(payload []byte, publicModel string, envelope bool) ([]byte, bool) {
	var body map[string]any
	if err := json.Unmarshal(payload, &body); err != nil {
		return nil, false
	}
	changed := false
	if envelope {
		if existing, ok := body["model"]; ok && existing != publicModel {
			body["model"] = publicModel
			changed = true
		}
		if nested, ok := body["response"].(map[string]any); ok {
			if existing, ok := nested["model"]; !ok || existing != publicModel {
				nested["model"] = publicModel
				changed = true
			}
		}
	} else if existing, ok := body["model"]; !ok || existing != publicModel {
		body["model"] = publicModel
		changed = true
	}
	if !changed {
		return payload, false
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		return nil, false
	}
	return encoded, true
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
//
// The channel honours ctx on every send and STOPS at the first terminal: a
// consumer that returns (client gone, adapter settled) or a producer that keeps
// emitting after its terminal must not leave this goroutine blocked on a send
// nobody reads. Once the terminal is forwarded — or ctx is done — the rest of
// the upstream stream is drained in the background so the producer can finish,
// and onDone (the attempt's cancellation release) always runs.
func replayCoreEvents(ctx context.Context, staged []format.CoreStreamEvent, rest <-chan format.CoreStreamEvent, onDone func()) <-chan format.CoreStreamEvent {
	if onDone == nil {
		onDone = func() {}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	out := make(chan format.CoreStreamEvent)
	go func() {
		defer close(out)
		defer onDone()
		send := func(event format.CoreStreamEvent) bool {
			select {
			case out <- event:
				return true
			case <-ctx.Done():
				return false
			}
		}
		for _, event := range staged {
			if !send(event) {
				drainCoreEvents(rest)
				return
			}
			if isTerminalCoreEvent(event) {
				drainCoreEvents(rest)
				return
			}
		}
		sawTerminal := false
		for event := range rest {
			if !send(event) {
				drainCoreEvents(rest)
				return
			}
			if isTerminalCoreEvent(event) {
				sawTerminal = true
				drainCoreEvents(rest)
				return
			}
		}
		if !sawTerminal {
			send(format.CoreStreamEvent{
				Type:  format.CoreEventFailed,
				Error: &format.CoreError{Type: "upstream_error", Message: "upstream stream ended without a terminal event"},
			})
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

// writePostCommitFailure emits ONE typed protocol-native failure terminal for a
// committed Responses attempt whose upstream died after the commit. The event is
// typed like the Responses API (see responsesFailureFrame): a client parses the
// event, so it must carry the sequence number that continues the stream and the
// id/model of the response it terminates. sequence < 0 emits no sequence number.
func writePostCommitFailure(w http.ResponseWriter, id, model string, sequence int64, message string) {
	frame := responsesFailureFrame(id, model, sequence, message)
	_, _ = io.WriteString(w, "event: response.failed\ndata: "+string(frame)+"\n\n")
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
}
