// Package main tests the qualification MCP fixture: the gate trusts this
// server's invocation log as INDEPENDENT evidence that a tool really ran, so the
// fixture's own contract is pinned here.
package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// rpc performs one JSON-RPC call against the fixture.
func rpc(t *testing.T, server *httptest.Server, method string, params any, id int) map[string]any {
	t.Helper()
	payload := map[string]any{"jsonrpc": "2.0", "method": method}
	if id > 0 {
		payload["id"] = id
	}
	if params != nil {
		payload["params"] = params
	}
	encoded, _ := json.Marshal(payload)
	response, err := http.Post(server.URL+"/mcp", "application/json", bytes.NewReader(encoded))
	if err != nil {
		t.Fatalf("POST %s: %v", method, err)
	}
	defer response.Body.Close()
	if id == 0 {
		if response.StatusCode != http.StatusAccepted {
			t.Fatalf("%s notification status = %d, want 202", method, response.StatusCode)
		}
		return nil
	}
	var decoded map[string]any
	if err := json.NewDecoder(response.Body).Decode(&decoded); err != nil {
		t.Fatalf("decode %s: %v", method, err)
	}
	return decoded
}

// evidenceToken is the fixture's evidence bearer token in tests.
const evidenceToken = "test-evidence-token-0123456789"

// newServer starts the single-listener fixture (MCP + authenticated evidence).
func newServer(t *testing.T) (*httptest.Server, *invocationLog) {
	t.Helper()
	logged := &invocationLog{}
	server := httptest.NewServer(newHandler(logged, "nonce-tool", "2025-06-18", evidenceToken))
	t.Cleanup(server.Close)
	return server, logged
}

// getEvidence reads the invocation log with the evidence bearer token.
func getEvidence(t *testing.T, url, token string) (*http.Response, map[string]any) {
	t.Helper()
	request, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatalf("build evidence request: %v", err)
	}
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	if response.StatusCode != http.StatusOK {
		return response, nil
	}
	var decoded map[string]any
	if err := json.NewDecoder(response.Body).Decode(&decoded); err != nil {
		t.Fatalf("decode evidence: %v", err)
	}
	return response, decoded
}

func TestFixtureAdvertisesOnlyTheReadOnlyNonceTool(t *testing.T) {
	server, _ := newServer(t)
	initialize := rpc(t, server, "initialize", map[string]any{"protocolVersion": "2025-06-18"}, 1)
	result, _ := initialize["result"].(map[string]any)
	if result == nil {
		t.Fatalf("initialize result = %v", initialize)
	}
	capabilities, _ := result["capabilities"].(map[string]any)
	if _, ok := capabilities["tools"]; !ok {
		t.Fatalf("initialize advertises no tools capability: %v", result)
	}
	serverInfo, _ := result["serverInfo"].(map[string]any)
	if serverInfo["name"] != "nonce-tool" {
		t.Fatalf("serverInfo.name = %v, want nonce-tool", serverInfo["name"])
	}

	rpc(t, server, "notifications/initialized", nil, 0)

	listed := rpc(t, server, "tools/list", nil, 2)
	listResult, _ := listed["result"].(map[string]any)
	tools, _ := listResult["tools"].([]any)
	if len(tools) != 1 {
		t.Fatalf("tools = %v, want exactly the nonce tool", tools)
	}
	tool, _ := tools[0].(map[string]any)
	if tool["name"] != nonceToolName {
		t.Fatalf("tool name = %v, want %q", tool["name"], nonceToolName)
	}
	annotations, _ := tool["annotations"].(map[string]any)
	if annotations["readOnlyHint"] != true {
		t.Fatalf("tool is not advertised read-only: %v", annotations)
	}
}

func TestFixtureReturnsFreshSecretPerInvocation(t *testing.T) {
	server, logged := newServer(t)
	seen := map[string]struct{}{}
	for index := 0; index < 3; index++ {
		response := rpc(t, server, "tools/call", map[string]any{"name": nonceToolName, "arguments": map[string]any{}}, 10+index)
		result, _ := response["result"].(map[string]any)
		content, _ := result["content"].([]any)
		if len(content) != 1 {
			t.Fatalf("tools/call result = %v, want one content entry", response)
		}
		entry, _ := content[0].(map[string]any)
		nonce, _ := entry["text"].(string)
		if !strings.HasPrefix(nonce, "nonce-") || len(nonce) < 20 {
			t.Fatalf("tool returned %q, want a generated secret nonce", nonce)
		}
		if _, reused := seen[nonce]; reused {
			t.Fatalf("the fixture repeated nonce %q", nonce)
		}
		seen[nonce] = struct{}{}
	}

	entries := logged.snapshot()
	if len(entries) != 3 {
		t.Fatalf("recorded invocations = %d, want 3", len(entries))
	}
	ids := map[string]struct{}{}
	for _, entry := range entries {
		if entry.ID == "" || entry.Nonce == "" || entry.Tool != nonceToolName || entry.At == "" {
			t.Fatalf("incomplete invocation record: %+v", entry)
		}
		if _, duplicate := ids[entry.ID]; duplicate {
			t.Fatalf("duplicate invocation id %q", entry.ID)
		}
		ids[entry.ID] = struct{}{}
	}
}

func TestFixtureRefusesUnapprovedTools(t *testing.T) {
	server, logged := newServer(t)
	response := rpc(t, server, "tools/call", map[string]any{"name": "shell", "arguments": map[string]any{"cmd": "id"}}, 20)
	errorObject, _ := response["error"].(map[string]any)
	if errorObject == nil {
		t.Fatalf("tools/call for an unapproved tool returned %v, want a JSON-RPC error", response)
	}
	if code, _ := errorObject["code"].(float64); code != -32602 {
		t.Fatalf("error code = %v, want -32602", errorObject["code"])
	}
	if entries := logged.snapshot(); len(entries) != 0 {
		t.Fatalf("an unapproved tool was recorded: %+v", entries)
	}
}

func TestFixtureInvocationLogRequiresTheEvidenceToken(t *testing.T) {
	server, _ := newServer(t)
	rpc(t, server, "tools/call", map[string]any{"name": nonceToolName}, 30)

	// Without the token the evidence endpoint refuses: an agent on the same
	// network position must not be able to read or enumerate nonces.
	response, decoded := getEvidence(t, server.URL+"/invocations", "")
	response.Body.Close()
	if response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated /invocations status = %d, want 401", response.StatusCode)
	}
	if decoded != nil {
		t.Fatalf("unauthenticated /invocations returned a body: %v", decoded)
	}

	// A wrong token is refused too.
	response, _ = getEvidence(t, server.URL+"/invocations", "not-the-token-0123456789")
	response.Body.Close()
	if response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong-token /invocations status = %d, want 401", response.StatusCode)
	}

	// The right token reads the log.
	response, decoded = getEvidence(t, server.URL+"/invocations", evidenceToken)
	defer response.Body.Close()
	encoded, err := json.Marshal(decoded["invocations"])
	if err != nil {
		t.Fatalf("re-encode invocations: %v", err)
	}
	var invocations []invocation
	if err := json.Unmarshal(encoded, &invocations); err != nil {
		t.Fatalf("decode invocations: %v", err)
	}
	if len(invocations) != 1 || invocations[0].Nonce == "" {
		t.Fatalf("invocations = %+v, want one recorded nonce", invocations)
	}
}

func TestFixtureMCPListenerDoesNotExposeTheEvidenceRoute(t *testing.T) {
	logged := &invocationLog{}
	mcpServer := httptest.NewServer(newMCPHandler(logged, "nonce-tool", "2025-06-18"))
	t.Cleanup(mcpServer.Close)

	// The agent-facing listener has no evidence route at all: isolation does not
	// depend on the agent respecting the token.
	response, err := http.Get(mcpServer.URL + "/invocations")
	if err != nil {
		t.Fatalf("GET /invocations on the MCP listener: %v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusNotFound {
		t.Fatalf("MCP listener /invocations status = %d, want 404 (the evidence route must be isolated)", response.StatusCode)
	}

	// The dedicated evidence listener requires the token as well.
	evidenceServer := httptest.NewServer(newEvidenceHandler(logged, evidenceToken))
	t.Cleanup(evidenceServer.Close)
	response, _ = getEvidence(t, evidenceServer.URL, "")
	response.Body.Close()
	if response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("dedicated evidence listener without token status = %d, want 401", response.StatusCode)
	}
}

func TestFixtureRefusesToStartWithoutAnEvidenceToken(t *testing.T) {
	t.Setenv(evidenceTokenEnv, "")
	if _, err := resolveEvidenceToken(evidenceTokenEnv); err == nil {
		t.Fatal("the fixture started without an evidence token: the evidence endpoint must be authenticated")
	}
	t.Setenv(evidenceTokenEnv, "short")
	if _, err := resolveEvidenceToken(evidenceTokenEnv); err == nil {
		t.Fatal("the fixture accepted a trivially short evidence token")
	}
	t.Setenv(evidenceTokenEnv, evidenceToken)
	if token, err := resolveEvidenceToken(evidenceTokenEnv); err != nil || token != evidenceToken {
		t.Fatalf("resolveEvidenceToken() = %q, %v", token, err)
	}
}

func TestFixtureServerToClientStreamStaysOpen(t *testing.T) {
	server, _ := newServer(t)
	request, _ := http.NewRequest(http.MethodGet, server.URL+"/mcp", nil)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatalf("GET /mcp: %v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("GET /mcp status = %d, want 200", response.StatusCode)
	}
	if got := response.Header.Get("Content-Type"); !strings.HasPrefix(got, "text/event-stream") {
		t.Fatalf("GET /mcp content-type = %q, want text/event-stream", got)
	}
}
