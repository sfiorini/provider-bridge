// Package chat: upstream stream END tests for the Chat Completions HTTP reader.
//
// A closed channel used to be the ONLY signal a stream had ended, so three very
// different endings were indistinguishable: the upstream's own `data: [DONE]`,
// a body that simply stopped, and a read that failed. The adapter therefore had
// to guess, and the guess was "the upstream finished": a cut-off generation was
// reported (and billed) as a completed turn. The reader now publishes the ending
// explicitly on one end-marker chunk.
package chat

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
)

// failingReader serves its payload and then fails like a truncated chunked body.
type failingReader struct {
	payload string
	read    bool
}

// Read implements io.Reader.
func (r *failingReader) Read(p []byte) (int, error) {
	if !r.read && len(r.payload) > 0 {
		r.read = true
		n := copy(p, r.payload)
		return n, nil
	}
	return 0, errors.New("unexpected EOF: chunked body truncated")
}

// Close implements io.Closer.
func (r *failingReader) Close() error { return nil }

// drainReadStream runs the reader over body and returns every chunk it emitted.
func drainReadStream(t *testing.T, body io.ReadCloser) []ChatStreamChunk {
	t.Helper()
	client := NewClient(ClientConfig{BaseURL: "http://unused.test"})
	ch := make(chan ChatStreamChunk, 16)
	client.readStream(context.Background(), body, ch)
	var chunks []ChatStreamChunk
	for chunk := range ch {
		chunks = append(chunks, chunk)
	}
	return chunks
}

// endMarker returns the ONE end marker of a stream, failing when it is missing.
func endMarker(t *testing.T, chunks []ChatStreamChunk) ChatStreamChunk {
	t.Helper()
	var markers []ChatStreamChunk
	content := 0
	for _, chunk := range chunks {
		if chunk.IsEndMarker() {
			markers = append(markers, chunk)
			continue
		}
		content++
	}
	if len(markers) != 1 {
		t.Fatalf("stream emitted %d end markers, want exactly 1: %+v", len(markers), chunks)
	}
	if markers[0].End == StreamEndError && markers[0].EndError == "" {
		t.Fatal("an error end marker carried no reason")
	}
	if markers[0].End != StreamEndError && markers[0].EndError != "" {
		t.Fatalf("a non-error end marker carried a reason: %+v", markers[0])
	}
	return markers[0]
}

// TestReadStreamPublishesTheDoneTerminal proves the upstream's own [DONE] is
// reported as such, and that no data line is invented for it.
func TestReadStreamPublishesTheDoneTerminal(t *testing.T) {
	body := io.NopCloser(strings.NewReader(
		`data: {"id":"x","choices":[{"index":0,"delta":{"content":"hi"}}]}` + "\n" +
			"data: [DONE]\n"))
	chunks := drainReadStream(t, body)
	if len(chunks) != 2 {
		t.Fatalf("chunks = %d, want one content chunk and one marker: %+v", len(chunks), chunks)
	}
	if got := endMarker(t, chunks).End; got != StreamEndDone {
		t.Fatalf("end = %q, want %q", got, StreamEndDone)
	}
}

// TestReadStreamPublishesEOFWithoutDone proves a body that ends without [DONE]
// is distinguishable from one that carried it.
func TestReadStreamPublishesEOFWithoutDone(t *testing.T) {
	body := io.NopCloser(strings.NewReader(
		`data: {"id":"x","choices":[{"index":0,"delta":{"content":"cut off"}}]}` + "\n"))
	chunks := drainReadStream(t, body)
	if got := endMarker(t, chunks).End; got != StreamEndEOF {
		t.Fatalf("end = %q, want %q", got, StreamEndEOF)
	}
}

// TestReadStreamPublishesAReadError proves a failed read is reported as an
// ERROR — never as an end of body, which the adapter would accept as a clean
// end when a finish_reason had already arrived.
func TestReadStreamPublishesAReadError(t *testing.T) {
	body := &failingReader{payload: `data: {"id":"x","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n"}
	chunks := drainReadStream(t, body)
	marker := endMarker(t, chunks)
	if marker.End != StreamEndError {
		t.Fatalf("end = %q, want %q", marker.End, StreamEndError)
	}
	if !strings.Contains(marker.EndError, "truncated") {
		t.Fatalf("end error = %q, want the reader's failure text", marker.EndError)
	}
}

// TestReadStreamPublishesATerminalEvenForAnEmptyBody proves the marker is always
// emitted: an empty body is an EOF, not an absence of evidence.
func TestReadStreamPublishesATerminalEvenForAnEmptyBody(t *testing.T) {
	for _, tc := range []struct {
		name string
		body io.ReadCloser
		want StreamEndKind
	}{
		{name: "empty body", body: io.NopCloser(strings.NewReader("")), want: StreamEndEOF},
		{name: "comments only", body: io.NopCloser(strings.NewReader(": ping\n\n")), want: StreamEndEOF},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			if got := endMarker(t, drainReadStream(t, tc.body)).End; got != tc.want {
				t.Fatalf("end = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestReadStreamEndMarkerIsNeverSerialized proves the marker is transport
// metadata: a wire writer that serializes it cannot leak reader fields into a
// consumer chunk, and the marker type is recognisable so it can be skipped.
func TestReadStreamEndMarkerIsNeverSerialized(t *testing.T) {
	marker := ChatStreamChunk{End: StreamEndError, EndError: "boom"}
	encoded, err := json.Marshal(marker)
	if err != nil {
		t.Fatalf("marshal marker: %v", err)
	}
	for _, forbidden := range []string{"boom", `"end"`, "EndError"} {
		if strings.Contains(string(encoded), forbidden) {
			t.Fatalf("marker wire = %s, want no reader metadata", encoded)
		}
	}
	if !marker.IsEndMarker() {
		t.Fatal("IsEndMarker did not recognise an end marker")
	}
	if (ChatStreamChunk{}).IsEndMarker() {
		t.Fatal("an upstream chunk was mistaken for an end marker")
	}
}
