package acprunner

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestMain doubles as the helper ACP agent. The session and RPC tests launch
// this same binary as a real child process speaking ACP over stdio, so the
// runner's process handling, cancellation and reaping are exercised for real
// instead of being mocked.
func TestMain(m *testing.M) {
	if os.Getenv("ACPRUNNER_HELPER") == "1" {
		runHelperAgent(os.Getenv("ACPRUNNER_HELPER_SCENARIO"), os.Getenv("ACPRUNNER_HELPER_LOG"))
		os.Exit(0)
	}
	os.Exit(m.Run())
}

type helperErr struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type helperMsg struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *helperErr      `json:"error,omitempty"`
}

type helperAgent struct {
	scenario string
	logPath  string

	out     *bufio.Writer
	writeMu sync.Mutex

	pendingMu sync.Mutex
	pending   map[string]chan helperMsg
	nextID    int

	cancelOnce sync.Once
	cancel     chan struct{}

	mu        sync.Mutex
	sessionID string
}

func runHelperAgent(scenario, logPath string) {
	if scenario == "" {
		scenario = "text"
	}
	h := &helperAgent{
		scenario: scenario,
		logPath:  logPath,
		out:      bufio.NewWriterSize(os.Stdout, 64<<10),
		pending:  map[string]chan helperMsg{},
		cancel:   make(chan struct{}),
	}
	switch scenario {
	case "ignore-signals":
		signal.Ignore(os.Interrupt)
	}
	if scenario == "stderr-secret" {
		fmt.Fprintf(os.Stderr, "agent diagnostics: HELPER_API_KEY=%s\n", os.Getenv("HELPER_API_KEY"))
		os.Exit(3)
	}
	h.log("start", map[string]any{
		"scenario": scenario,
		"pid":      os.Getpid(),
		"apiKeySha": func() string {
			sum := sha256.Sum256([]byte(os.Getenv("HELPER_API_KEY")))
			return hex.EncodeToString(sum[:8])
		}(),
		"hostKeyPresent": os.Getenv("OPENAI_API_KEY") != "",
		"workspaceIsPrivate": func() bool {
			wd, _ := os.Getwd()
			return strings.Contains(wd, "t-")
		}(),
	})

	reader := bufio.NewReaderSize(os.Stdin, 1<<20)
	for {
		line, err := reader.ReadBytes('\n')
		if err != nil {
			return
		}
		var msg helperMsg
		if err := json.Unmarshal(line, &msg); err != nil {
			continue
		}
		if msg.Method == "" && len(msg.ID) > 0 {
			h.deliverResponse(msg)
			continue
		}
		if msg.Method == "" {
			continue
		}
		go h.handleInbound(msg)
	}
}

func (h *helperAgent) handleInbound(msg helperMsg) {
	switch msg.Method {
	case "initialize":
		h.handleInitialize(msg)
	case "session/new":
		h.handleNewSession(msg)
	case "session/set_config_option":
		h.handleSetConfig(msg)
	case "session/prompt":
		go h.handlePrompt(msg)
	case "session/cancel":
		h.cancelOnce.Do(func() { close(h.cancel) })
		h.log("session_cancel", nil)
	case "session/close":
		h.respond(msg.ID, map[string]any{})
	default:
		if len(msg.ID) > 0 {
			h.respondError(msg.ID, -32601, "method not found: "+msg.Method)
		}
	}
}

func (h *helperAgent) handleInitialize(msg helperMsg) {
	var params struct {
		ProtocolVersion int `json:"protocolVersion"`
	}
	_ = json.Unmarshal(msg.Params, &params)
	h.log("initialize", map[string]any{"requested": params.ProtocolVersion})
	if h.scenario == "protocol-2" {
		h.respond(msg.ID, map[string]any{
			"protocolVersion":   2,
			"agentCapabilities": map[string]any{},
			"agentInfo":         map[string]any{"name": "helper-agent", "version": "9.9.9"},
		})
		return
	}
	h.respond(msg.ID, map[string]any{
		"protocolVersion": 1,
		"agentCapabilities": map[string]any{
			"mcpCapabilities":    map[string]any{"http": true, "sse": false, "acp": false},
			"promptCapabilities": map[string]any{"image": false, "audio": false, "embeddedContext": false},
		},
		"agentInfo": map[string]any{"name": "helper-agent", "version": "1.2.3"},
	})
}

func (h *helperAgent) handleNewSession(msg helperMsg) {
	var params struct {
		Cwd        string `json:"cwd"`
		McpServers []struct {
			Name string `json:"name"`
			Type string `json:"type"`
		} `json:"mcpServers"`
	}
	_ = json.Unmarshal(msg.Params, &params)
	h.mu.Lock()
	h.sessionID = "sess-helper-1"
	h.mu.Unlock()
	names := make([]string, 0, len(params.McpServers))
	for _, s := range params.McpServers {
		names = append(names, s.Name+"/"+s.Type)
	}
	h.log("session_new", map[string]any{"cwdPrivate": strings.Contains(params.Cwd, "t-"), "mcp": names})
	h.respond(msg.ID, map[string]any{
		"sessionId": "sess-helper-1",
		"configOptions": []any{map[string]any{
			"type":         "select",
			"id":           "model",
			"name":         "Model",
			"currentValue": "recorder/rec-a",
			"options": []any{
				map[string]any{"value": "recorder/rec-a", "name": "A"},
				map[string]any{"value": "recorder/rec-b", "name": "B"},
			},
		}},
	})
}

func (h *helperAgent) handleSetConfig(msg helperMsg) {
	var params struct {
		ConfigID  string `json:"configId"`
		SessionID string `json:"sessionId"`
		Value     string `json:"value"`
	}
	_ = json.Unmarshal(msg.Params, &params)
	h.log("set_config_option", map[string]any{"configId": params.ConfigID, "value": params.Value})
	advertised := params.Value == "recorder/rec-a" || params.Value == "recorder/rec-b"
	if h.scenario == "reject-model" || !advertised {
		h.respondError(msg.ID, -32602, "model not found: "+params.Value)
		return
	}
	current := params.Value
	if h.scenario == "model-mismatch" {
		current = "recorder/rec-a"
	}
	h.respond(msg.ID, map[string]any{"configOptions": []any{map[string]any{
		"type":         "select",
		"id":           "model",
		"name":         "Model",
		"currentValue": current,
		"options": []any{
			map[string]any{"value": "recorder/rec-a", "name": "A"},
			map[string]any{"value": "recorder/rec-b", "name": "B"},
		},
	}}})
}

func (h *helperAgent) handlePrompt(msg helperMsg) {
	var params struct {
		SessionID string `json:"sessionId"`
		Prompt    []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"prompt"`
	}
	_ = json.Unmarshal(msg.Params, &params)
	text := ""
	if len(params.Prompt) > 0 {
		text = params.Prompt[0].Text
	}
	h.log("prompt", map[string]any{"text": text})
	sessionID := params.SessionID
	if sessionID == "" {
		h.mu.Lock()
		sessionID = h.sessionID
		h.mu.Unlock()
	}
	switch h.scenario {
	case "stall", "grandchild":
		if h.scenario == "grandchild" {
			child := exec.Command("sleep", "60")
			if err := child.Start(); err == nil {
				h.log("grandchild", map[string]any{"pid": child.Process.Pid})
			}
		}
		<-h.cancel
		h.respond(msg.ID, map[string]any{"stopReason": "cancelled"})
	case "ignore-signals":
		h.chunk("partial before escalation")
		time.Sleep(30 * time.Second)
		h.respond(msg.ID, map[string]any{"stopReason": "end_turn"})
	case "echo-secret":
		secret := os.Getenv("HELPER_API_KEY")
		h.chunk("before " + secret[:3])
		h.chunk(secret[3:] + " after")
		h.respond(msg.ID, map[string]any{"stopReason": secret})
	case "many":
		for i := 0; i < 200; i++ {
			h.chunk(fmt.Sprintf("chunk-%03d ", i))
		}
		h.respond(msg.ID, map[string]any{"stopReason": "end_turn"})
	case "huge-text":
		h.chunk(strings.Repeat("x", 16<<10))
		h.respond(msg.ID, map[string]any{"stopReason": "end_turn"})
	case "max-tokens":
		h.chunk("partial")
		h.respond(msg.ID, map[string]any{"stopReason": "max_tokens", "usage": map[string]any{"inputTokens": 7, "outputTokens": 1, "totalTokens": 8}})
	case "refusal":
		h.chunk("I cannot help with that.")
		h.respond(msg.ID, map[string]any{"stopReason": "refusal"})
	case "auth-verify":
		// Recording upstream for the staged-credential authentication tests:
		// the helper classifies the credential the runner actually injected
		// (never the raw value) and answers like a vendor endpoint would.
		key := os.Getenv("HELPER_API_KEY")
		class := "valid"
		switch {
		case key == "":
			class = "missing"
		case strings.HasPrefix(key, "invalid"):
			class = "invalid"
		case strings.HasPrefix(key, "revoked"):
			class = "revoked"
		}
		h.log("auth_verify", map[string]any{"injected": key != "", "class": class})
		switch class {
		case "missing":
			h.respondError(msg.ID, -32001, "upstream rejected: no credential was injected")
		case "invalid":
			h.respondError(msg.ID, -32001, "upstream 401: invalid api key")
		case "revoked":
			h.respondError(msg.ID, -32001, "upstream 401: revoked api key")
		default:
			h.chunk("ok")
			h.respond(msg.ID, map[string]any{
				"stopReason": "end_turn",
				"usage":      map[string]any{"inputTokens": 11, "outputTokens": 3, "totalTokens": 14},
			})
		}
	case "unsolicited-cancel":
		h.respond(msg.ID, map[string]any{"stopReason": "cancelled"})
	case "unknown-stop":
		h.respond(msg.ID, map[string]any{"stopReason": "mystery_stop"})
	case "permission", "permission-inside":
		h.handlePermission(msg, sessionID)
	case "capabilities":
		h.handleCapabilityCalls(msg, sessionID)
	default:
		h.chunk("a")
		h.chunk("b")
		h.chunk("c")
		h.respond(msg.ID, map[string]any{
			"stopReason": "end_turn",
			"usage":      map[string]any{"inputTokens": 11, "outputTokens": 3, "totalTokens": 14},
		})
	}
}

func (h *helperAgent) handlePermission(msg helperMsg, sessionID string) {
	title := "Read outside workspace"
	path := "/etc/passwd"
	if h.scenario == "permission-inside" {
		title = "Read workspace note"
		if wd, err := os.Getwd(); err == nil {
			path = wd + "/note.txt"
		}
	}
	resp, err := h.callClient("session/request_permission", map[string]any{
		"sessionId": sessionID,
		"toolCall": map[string]any{
			"toolCallId": "tool-1",
			"title":      title,
			"kind":       "read",
			"status":     "pending",
			"locations":  []map[string]any{{"path": path}},
		},
		"options": []map[string]any{
			{"optionId": "allow", "name": "Allow", "kind": "allow_once"},
			{"optionId": "reject", "name": "Reject", "kind": "reject_once"},
		},
	})
	if err != nil {
		h.log("permission_result", map[string]any{"error": err.Error()})
		h.respond(msg.ID, map[string]any{"stopReason": "end_turn"})
		return
	}
	var outcome struct {
		Outcome struct {
			Outcome  string `json:"outcome"`
			OptionID string `json:"optionId"`
		} `json:"outcome"`
	}
	_ = json.Unmarshal(resp.Result, &outcome)
	switch outcome.Outcome.Outcome {
	case "selected":
		h.log("permission_result", map[string]any{"selected": outcome.Outcome.OptionID})
	case "cancelled":
		h.log("permission_result", map[string]any{"cancelled": true})
	default:
		h.log("permission_result", map[string]any{"unknown": string(resp.Result)})
	}
	h.respond(msg.ID, map[string]any{"stopReason": "end_turn"})
}

func (h *helperAgent) handleCapabilityCalls(msg helperMsg, sessionID string) {
	_, fsErr := h.callClient("fs/read_text_file", map[string]any{"sessionId": sessionID, "path": "/etc/passwd"})
	_, termErr := h.callClient("terminal/create", map[string]any{"sessionId": sessionID, "command": "sh", "args": []string{"-c", "id"}})
	h.log("capability_calls", map[string]any{
		"fsDenied":       fsErr != nil,
		"terminalDenied": termErr != nil,
	})
	h.respond(msg.ID, map[string]any{"stopReason": "end_turn"})
}

func (h *helperAgent) chunk(text string) {
	h.mu.Lock()
	sessionID := h.sessionID
	h.mu.Unlock()
	h.notify("session/update", map[string]any{
		"sessionId": sessionID,
		"update": map[string]any{
			"sessionUpdate": "agent_message_chunk",
			"content":       map[string]any{"type": "text", "text": text},
		},
	})
}

func (h *helperAgent) callClient(method string, params any) (helperMsg, error) {
	h.pendingMu.Lock()
	h.nextID++
	id := fmt.Sprintf("helper-%d", h.nextID)
	ch := make(chan helperMsg, 1)
	h.pending[id] = ch
	h.pendingMu.Unlock()
	rawID, _ := json.Marshal(id)
	h.send(helperMsg{JSONRPC: "2.0", ID: rawID, Method: method, Params: mustJSON(params)})
	select {
	case resp := <-ch:
		if resp.Error != nil {
			return resp, fmt.Errorf("client error %d: %s", resp.Error.Code, resp.Error.Message)
		}
		return resp, nil
	case <-time.After(60 * time.Second):
		return helperMsg{}, fmt.Errorf("timeout waiting for %s", method)
	}
}

func (h *helperAgent) deliverResponse(msg helperMsg) {
	var id string
	_ = json.Unmarshal(msg.ID, &id)
	h.pendingMu.Lock()
	ch := h.pending[id]
	delete(h.pending, id)
	h.pendingMu.Unlock()
	if ch != nil {
		ch <- msg
	}
}

func (h *helperAgent) respond(id json.RawMessage, result any) {
	h.send(helperMsg{JSONRPC: "2.0", ID: id, Result: mustJSON(result)})
}

func (h *helperAgent) respondError(id json.RawMessage, code int, message string) {
	h.send(helperMsg{JSONRPC: "2.0", ID: id, Error: &helperErr{Code: code, Message: message}})
}

func (h *helperAgent) notify(method string, params any) {
	h.send(helperMsg{JSONRPC: "2.0", Method: method, Params: mustJSON(params)})
}

func (h *helperAgent) send(msg helperMsg) {
	raw, err := json.Marshal(msg)
	if err != nil {
		return
	}
	h.writeMu.Lock()
	defer h.writeMu.Unlock()
	_, _ = h.out.Write(raw)
	_ = h.out.WriteByte('\n')
	_ = h.out.Flush()
}

func (h *helperAgent) log(event string, fields map[string]any) {
	if h.logPath == "" {
		return
	}
	entry := map[string]any{"event": event, "at": time.Now().UTC().Format(time.RFC3339Nano)}
	for k, v := range fields {
		entry[k] = v
	}
	raw, err := json.Marshal(entry)
	if err != nil {
		return
	}
	h.writeMu.Lock()
	defer h.writeMu.Unlock()
	f, err := os.OpenFile(h.logPath, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	_, _ = f.Write(append(raw, '\n'))
	_ = f.Close()
}

func mustJSON(v any) json.RawMessage {
	raw, err := json.Marshal(v)
	if err != nil {
		return json.RawMessage(`null`)
	}
	return raw
}
