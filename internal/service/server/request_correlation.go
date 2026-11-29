// Package server serves the Provider Bridge inbound wire protocols.
//
// This file carries the request correlation id: a bounded, caller-supplied (or
// bridge-generated) identifier that ties one consumer request to everything it
// caused — the ACP turn the bridge dispatched, the runner's acknowledgement of
// that turn, and the turn's terminal outcome.
//
// It exists for operational forensics and for the live qualification gate: a
// per-request id proves which requests started a turn (and therefore that a
// rejected or HTTP-served request started none), instead of inferring turn
// counts from aggregate timings.
package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"os"
	"strings"
)

const (
	// requestCorrelationHeader lets a caller supply its own correlation id. The
	// bridge never trusts it for authorization or routing; it only labels logs,
	// and it is bounded and sanitized so a caller cannot forge log structure.
	requestCorrelationHeader = "X-Provider-Bridge-Request-Id"
	// requestCorrelationLimit bounds an accepted correlation id.
	requestCorrelationLimit = 128
)

// requestCorrelationKey is the context key of the correlation id.
type requestCorrelationKey struct{}

// withRequestCorrelation attaches the request's correlation id to the context.
// A caller-supplied id is sanitized and bounded; anything unusable is replaced
// with a fresh bridge-generated id, so a log line always carries one.
func withRequestCorrelation(ctx context.Context, r *http.Request) context.Context {
	id := ""
	if r != nil {
		id = sanitizeCorrelation(r.Header.Get(requestCorrelationHeader))
	}
	if id == "" {
		id = newRequestCorrelation()
	}
	return context.WithValue(ctx, requestCorrelationKey{}, id)
}

// requestCorrelationFrom returns the correlation id of the request this context
// belongs to, or "" when the context carries none (a non-HTTP call path).
func requestCorrelationFrom(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	id, _ := ctx.Value(requestCorrelationKey{}).(string)
	return id
}

// sanitizeCorrelation keeps a caller-supplied id printable, bounded and free of
// log-breaking characters. An id that loses anything is rejected rather than
// silently rewritten, so a caller can tell its own id was not accepted.
func sanitizeCorrelation(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > requestCorrelationLimit {
		return ""
	}
	for _, r := range raw {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '-', r == '_', r == '.', r == ':':
		default:
			return ""
		}
	}
	return raw
}

// newRequestCorrelation generates a fresh opaque correlation id.
func newRequestCorrelation() string {
	var buf [12]byte
	if _, err := rand.Read(buf[:]); err != nil {
		// A correlation id must never fail a request. The pid keeps it unique
		// enough for forensics when the entropy source is unavailable.
		return "req-pid-" + hex.EncodeToString([]byte{byte(os.Getpid())})
	}
	return "req-" + hex.EncodeToString(buf[:])
}
