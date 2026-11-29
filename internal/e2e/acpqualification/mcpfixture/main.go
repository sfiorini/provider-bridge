// Command mcpfixture is the runnable read-only HTTP MCP server the ACP wire
// qualification gate (TestRealAgentWires) depends on.
//
// It exists so the gate can prove a REAL tool invocation instead of a model
// echo. The tool `issue_nonce` takes no arguments and returns a secret nonce the
// FIXTURE generates at call time; the fixture records every invocation against a
// fresh id:
//
//	POST /mcp          Streamable-HTTP MCP endpoint (initialize, tools/list,
//	                   tools/call, ping; notifications get 202)
//	GET  /mcp          server-to-client SSE stream (keep-alive)
//	GET  /healthz      200 ok
//	GET  /invocations  {"invocations":[{"id","nonce","tool","at"}]} — EVIDENCE
//	                   endpoint, bearer-token authenticated, and served on a
//	                   separate listener when -evidence-addr is set so the agent
//	                   container can never reach it.
//
// The evidence endpoint is the gate's independent view of what the tool returned.
// It therefore requires its own bearer token (the gate sends it) and is NOT
// registered on the MCP listener when a dedicated evidence listener is
// configured: an agent that can reach /mcp must not be able to read or enumerate
// nonces.
//
// The qualification prompt never contains the nonce: it asks the agent to call
// the tool and report exactly what the tool returned. A nonce in the model answer
// can therefore only come from a real invocation.
//
// The fixture deliberately logs nothing about the nonce values (only the
// invocation count), so a passing gate cannot leak the secret into test output.
//
// Build/run:
//
//	go build -o /tmp/pb-mcp ./internal/e2e/acpqualification/mcpfixture
//	PB_MCP_FIXTURE_EVIDENCE_TOKEN=<secret> \
//	  /tmp/pb-mcp -addr 0.0.0.0:8931 -evidence-addr 127.0.0.1:8932
//
// Register it with the runner as an HTTP MCP server (name `nonce-tool`) reachable
// from the runner container, and point the gate at it:
//
//	PB_ACP_QUALIFY_MCP_SERVER=nonce-tool
//	PB_ACP_QUALIFY_MCP_INVOCATION_URL=http://<evidence-host>:8932/invocations
//	PB_ACP_QUALIFY_MCP_EVIDENCE_TOKEN=<secret>
//	PB_ACP_QUALIFY_MCP_PROMPT='Call the nonce-tool tool named issue_nonce and reply with exactly the string it returned.'
package main

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// nonceToolName is the single read-only tool the fixture advertises.
const nonceToolName = "issue_nonce"

// invocation is one recorded tool call. The nonce is what the tool returned.
type invocation struct {
	ID    string `json:"id"`
	Nonce string `json:"nonce"`
	Tool  string `json:"tool"`
	At    string `json:"at"`
}

// invocationLog is the bounded, concurrency-safe record of tool calls.
type invocationLog struct {
	mu      sync.Mutex
	entries []invocation
	seq     uint64
}

// record appends one invocation and returns it.
func (l *invocationLog) record(tool, nonce string) invocation {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.seq++
	entry := invocation{
		ID:    fmt.Sprintf("inv-%d", l.seq),
		Nonce: nonce,
		Tool:  tool,
		At:    time.Now().UTC().Format(time.RFC3339Nano),
	}
	l.entries = append(l.entries, entry)
	if len(l.entries) > 4096 {
		l.entries = l.entries[len(l.entries)-4096:]
	}
	return entry
}

// snapshot copies the recorded invocations.
func (l *invocationLog) snapshot() []invocation {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]invocation(nil), l.entries...)
}

// jsonRPCRequest is one JSON-RPC 2.0 request or notification.
type jsonRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// jsonRPCResponse is one JSON-RPC 2.0 response.
type jsonRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *jsonRPCError   `json:"error,omitempty"`
}

// jsonRPCError is a JSON-RPC 2.0 error object.
type jsonRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func newNonce() (string, error) {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	return "nonce-" + hex.EncodeToString(buf[:]), nil
}

// evidenceTokenEnv names the environment variable holding the evidence bearer
// token, so the secret never appears in the process arguments.
const evidenceTokenEnv = "PB_MCP_FIXTURE_EVIDENCE_TOKEN"

func main() {
	addr := flag.String("addr", "127.0.0.1:8931", "listen address for the MCP endpoint")
	evidenceAddr := flag.String("evidence-addr", "", "optional separate listen address for the evidence endpoint (recommended: a private address the agent cannot reach)")
	evidenceToken := flag.String("evidence-token-env", evidenceTokenEnv, "environment variable holding the evidence bearer token")
	serverName := flag.String("server-name", "nonce-tool", "advertised MCP server name")
	protocolVersion := flag.String("protocol-version", "2025-06-18", "advertised MCP protocol version")
	flag.Parse()

	token, err := resolveEvidenceToken(*evidenceToken)
	if err != nil {
		log.Fatalf("mcp fixture: %v", err)
	}

	logged := &invocationLog{}
	mcpHandler := newMCPHandler(logged, *serverName, *protocolVersion)
	if *evidenceAddr == "" {
		// Single listener: the evidence route is registered but still requires
		// the token.
		mcpHandler = newHandler(logged, *serverName, *protocolVersion, token)
	}
	evidenceHandler := newEvidenceHandler(logged, token)

	server := &http.Server{Addr: *addr, Handler: mcpHandler, ReadHeaderTimeout: 10 * time.Second}
	if *evidenceAddr != "" {
		evidenceServer := &http.Server{Addr: *evidenceAddr, Handler: evidenceHandler, ReadHeaderTimeout: 10 * time.Second}
		go func() {
			log.Printf("mcp fixture: evidence endpoint on %s (bearer token required, not reachable from the MCP listener)", *evidenceAddr)
			if err := evidenceServer.ListenAndServe(); err != nil {
				log.Fatalf("mcp fixture: evidence listener: %v", err)
			}
		}()
	}
	log.Printf("mcp fixture: %s MCP over HTTP on %s (tool %q, no SSE transport)", *serverName, *addr, nonceToolName)
	if err := server.ListenAndServe(); err != nil {
		log.Fatalf("mcp fixture: %v", err)
	}
}

// resolveEvidenceToken reads the evidence bearer token from the environment. The
// fixture refuses to start without one: an unauthenticated evidence endpoint
// would let the agent (or anything on its network position) read the nonces the
// gate trusts as independent proof.
func resolveEvidenceToken(envName string) (string, error) {
	token := strings.TrimSpace(os.Getenv(envName))
	if token == "" {
		return "", fmt.Errorf("%s is required: the evidence endpoint must be authenticated", envName)
	}
	if len(token) < 16 {
		return "", fmt.Errorf("%s must be at least 16 characters", envName)
	}
	return token, nil
}

// newHandler builds the single-listener fixture (MCP plus the authenticated
// evidence route). It is separate from main so the fixture's own tests exercise
// exactly the routes the qualification run uses.
func newHandler(logged *invocationLog, serverName, protocolVersion, evidenceToken string) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/invocations", newEvidenceHandler(logged, evidenceToken))
	mux.Handle("/healthz", newHealthHandler())
	mux.Handle("/mcp", newMCPHandler(logged, serverName, protocolVersion))
	return mux
}

// newHealthHandler serves the readiness probe.
func newHealthHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
}

// newEvidenceHandler serves the authenticated invocation log. It exists on the
// dedicated evidence listener and (with the same auth) on the single-listener
// variant.
func newEvidenceHandler(logged *invocationLog, evidenceToken string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", "GET")
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		presented := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
		if evidenceToken == "" || subtle.ConstantTimeCompare([]byte(presented), []byte(evidenceToken)) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte("{\"error\":\"evidence endpoint requires the bearer token\"}\n"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"invocations": logged.snapshot()})
	})
}

// newMCPHandler builds the agent-facing MCP listener: /healthz and /mcp only.
// The evidence route is deliberately absent, so an agent that can reach the MCP
// endpoint cannot enumerate the nonce log even with the MCP transport.
func newMCPHandler(logged *invocationLog, serverName, protocolVersion string) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/healthz", newHealthHandler())
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			// The Streamable-HTTP server-to-client stream. The qualification
			// profile never needs a pushed message; the stream only has to stay
			// open and keep-alive, which is what the transport contract requires.
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-cache")
			w.Header().Set("Connection", "keep-alive")
			w.WriteHeader(http.StatusOK)
			flusher, _ := w.(http.Flusher)
			if flusher != nil {
				flusher.Flush()
			}
			ticker := time.NewTicker(15 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-r.Context().Done():
					return
				case <-ticker.C:
					if _, err := w.Write([]byte(": keep-alive\n\n")); err != nil {
						return
					}
					if flusher != nil {
						flusher.Flush()
					}
				}
			}
		case http.MethodPost:
			handleRPC(w, r, logged, serverName, protocolVersion)
		case http.MethodDelete:
			// Session termination: nothing to clean up, the fixture is stateless.
			w.WriteHeader(http.StatusNoContent)
		default:
			w.Header().Set("Allow", "GET, POST, DELETE")
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	})
	return mux
}

// handleRPC serves one JSON-RPC request or notification.
func handleRPC(w http.ResponseWriter, r *http.Request, logged *invocationLog, serverName, protocolVersion string) {
	var request jsonRPCRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&request); err != nil {
		writeRPCError(w, nil, -32700, "parse error")
		return
	}
	if request.JSONRPC != "" && request.JSONRPC != "2.0" {
		writeRPCError(w, request.ID, -32600, "unsupported jsonrpc version")
		return
	}

	switch request.Method {
	case "initialize":
		writeRPCResult(w, request.ID, map[string]any{
			"protocolVersion": protocolVersion,
			"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
			"serverInfo":      map[string]any{"name": serverName, "version": "1.0.0"},
		})
	case "notifications/initialized", "notifications/cancelled":
		// Notifications carry no id and expect no body.
		w.WriteHeader(http.StatusAccepted)
	case "ping":
		writeRPCResult(w, request.ID, map[string]any{})
	case "tools/list":
		writeRPCResult(w, request.ID, map[string]any{
			"tools": []map[string]any{{
				"name": nonceToolName,
				"description": "Return a fresh unguessable secret. Read-only and side-effect free: " +
					"the qualification gate uses it to prove a real tool invocation.",
				"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false},
				"annotations": map[string]any{"readOnlyHint": true, "destructiveHint": false, "idempotentHint": false, "openWorldHint": false},
			}},
		})
	case "tools/call":
		callTool(w, request, logged)
	case "resources/list":
		writeRPCResult(w, request.ID, map[string]any{"resources": []any{}})
	case "prompts/list":
		writeRPCResult(w, request.ID, map[string]any{"prompts": []any{}})
	default:
		writeRPCError(w, request.ID, -32601, fmt.Sprintf("method %q is not supported by the qualification fixture", request.Method))
	}
}

// callTool runs one tool call. Only the read-only nonce tool exists; anything
// else is refused, so a qualification run can never exercise an unapproved tool.
func callTool(w http.ResponseWriter, request jsonRPCRequest, logged *invocationLog) {
	var params struct {
		Name string `json:"name"`
	}
	if len(request.Params) > 0 {
		if err := json.Unmarshal(request.Params, &params); err != nil {
			writeRPCError(w, request.ID, -32602, "invalid tools/call params")
			return
		}
	}
	if params.Name != nonceToolName {
		writeRPCError(w, request.ID, -32602, fmt.Sprintf("tool %q is not available on the qualification fixture", params.Name))
		return
	}
	nonce, err := newNonce()
	if err != nil {
		writeRPCError(w, request.ID, -32603, "could not generate a nonce")
		return
	}
	logged.record(params.Name, nonce)
	writeRPCResult(w, request.ID, map[string]any{
		"content": []map[string]any{{"type": "text", "text": nonce}},
		"isError": false,
	})
}

// writeRPCResult writes one JSON-RPC result.
func writeRPCResult(w http.ResponseWriter, id json.RawMessage, result any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(jsonRPCResponse{JSONRPC: "2.0", ID: id, Result: result})
}

// writeRPCError writes one JSON-RPC error.
func writeRPCError(w http.ResponseWriter, id json.RawMessage, code int, message string) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(jsonRPCResponse{
		JSONRPC: "2.0",
		ID:      id,
		Error:   &jsonRPCError{Code: code, Message: message},
	})
}
