package provider

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// hostToolServerName is the MCP server name the bridged tools are published
// under, so a call reaches the agent as mcp__host__<tool>.
const hostToolServerName = "host"

// AgentToolBridge connects a provider that runs an external agent harness to the
// host's tool implementations. Definitions is called once per run to decide
// which tools the harness may call; Execute runs a single call and returns its
// result, which is sent back to the model as tool output.
type AgentToolBridge struct {
	Definitions func(ctx context.Context) []ToolDef
	// Steer drains content blocks for a new user prompt, separate from tool output.
	Steer     func(ctx context.Context) []map[string]any
	Delivered func() []ChatMessage
	// BindRapidSteer installs a live prompt wakeup while supported, then clears it with nil.
	BindRapidSteer func(func(context.Context) bool)
	Execute        func(ctx context.Context, call ToolCall) any
}

type agentToolBridgeKey struct{}

// WithAgentToolBridge attaches a tool bridge to a run context.
func WithAgentToolBridge(ctx context.Context, bridge AgentToolBridge) context.Context {
	return context.WithValue(ctx, agentToolBridgeKey{}, bridge)
}

// AgentToolBridgeFromContext returns the tool bridge attached to ctx.
func AgentToolBridgeFromContext(ctx context.Context) (AgentToolBridge, bool) {
	bridge, ok := ctx.Value(agentToolBridgeKey{}).(AgentToolBridge)
	return bridge, ok
}

type steerSignal chan chan struct{}

// Wait for the prompt loop to drain the queue before the caller resumes.
func (signal steerSignal) notify(ctx context.Context, done <-chan struct{}) bool {
	ack := make(chan struct{})
	select {
	case signal <- ack:
	case <-ctx.Done():
		return false
	case <-done:
		return false
	}
	select {
	case <-ack:
		return true
	case <-ctx.Done():
	case <-done:
	}
	return false
}

// hostToolBridge serves the host's tools to a hosted agent over a loopback MCP
// endpoint. Only the active turn may execute calls. Every hosted provider reaches the
// host's tools this way.
type hostToolBridge struct {
	running atomic.Int32
	mu      sync.Mutex
	calls   sync.WaitGroup
	ready   chan struct{}
	listed  sync.Once

	ctx      context.Context
	defs     []ToolDef
	byName   map[string]ToolDef
	execute  func(context.Context, ToolCall) any
	boundary steerSignal
	server   *http.Server
	listener net.Listener
	token    string
	url      string
}

func startHostToolBridge(defs []ToolDef) (*hostToolBridge, error) {
	byName := make(map[string]ToolDef, len(defs))
	unique := make([]ToolDef, 0, len(defs))
	for _, def := range defs {
		name := strings.TrimSpace(def.Function.Name)
		if name == "" {
			continue
		}
		if _, exists := byName[name]; exists {
			continue
		}
		byName[name] = def
		unique = append(unique, def)
	}
	if len(unique) == 0 {
		return nil, nil
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("host tools: start bridge: %w", err)
	}
	token, err := hostToolToken()
	if err != nil {
		_ = listener.Close()
		return nil, fmt.Errorf("host tools: %w", err)
	}

	tools := &hostToolBridge{
		ready:    make(chan struct{}),
		defs:     unique,
		byName:   byName,
		listener: listener,
		token:    token,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/mcp", tools.handle)
	tools.server = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	tools.url = "http://" + listener.Addr().String() + "/mcp"
	go func() { _ = tools.server.Serve(listener) }()
	return tools, nil
}

func hostToolToken() (string, error) {
	var buf [32]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf[:]), nil
}

// ToolName is the name the agent sees for a host tool, namespaced so a call
// cannot collide with one of its own.
func (t *hostToolBridge) ToolName(name string) string {
	return "mcp__" + hostToolServerName + "__" + name
}

// Config renders the --mcp-config payload that points the Claude Code CLI at
// this bridge.
func (t *hostToolBridge) Config() (string, error) {
	payload := map[string]any{
		"mcpServers": map[string]any{
			hostToolServerName: map[string]any{
				"type":    "http",
				"url":     t.url,
				"headers": map[string]any{"Authorization": "Bearer " + t.token},
			},
		},
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("host tools: encode bridge config: %w", err)
	}
	return string(encoded), nil
}

// MCPServer advertises the loopback HTTP transport for this ACP session.
func (t *hostToolBridge) MCPServer() map[string]any {
	return map[string]any{
		"type":    "http",
		"name":    hostToolServerName,
		"url":     t.url,
		"headers": []any{map[string]any{"name": "Authorization", "value": "Bearer " + t.token}},
	}
}

func (t *hostToolBridge) Close() error {
	if t == nil || t.server == nil {
		return nil
	}
	t.server.Close()
	return nil
}

type hostToolRPC struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

func (t *hostToolBridge) handle(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	authorization := r.Header.Get("Authorization")
	if subtle.ConstantTimeCompare([]byte(authorization), []byte("Bearer "+t.token)) != 1 {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	var request hostToolRPC
	if err := json.Unmarshal(body, &request); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if len(request.ID) == 0 {
		w.WriteHeader(http.StatusAccepted)
		return
	}

	switch request.Method {
	case "initialize":
		t.writeResult(w, request.ID, t.initializeResult(request.Params))
	case "tools/list":
		t.writeResult(w, request.ID, t.listResult())
		t.listed.Do(func() { close(t.ready) })
	case "tools/call":
		t.writeResult(w, request.ID, t.callResult(request.Params))
	case "ping":
		t.writeResult(w, request.ID, map[string]any{})
	default:
		t.writeError(w, request.ID, -32601, "method not found: "+request.Method)
	}
}

func (t *hostToolBridge) initializeResult(params json.RawMessage) map[string]any {
	version := "2025-06-18"
	var payload struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	if err := json.Unmarshal(params, &payload); err == nil {
		switch payload.ProtocolVersion {
		case "2025-11-25", "2025-06-18", "2025-03-26", "2024-11-05":
			version = payload.ProtocolVersion
		}
	}
	return map[string]any{
		"protocolVersion": version,
		"capabilities":    map[string]any{"tools": map[string]any{}},
		"serverInfo":      map[string]any{"name": hostToolServerName, "version": "1.0.0"},
	}
}

func (t *hostToolBridge) listResult() map[string]any {
	listed := make([]map[string]any, 0, len(t.defs))
	for _, def := range t.defs {
		entry := map[string]any{"name": def.Function.Name}
		if description := strings.TrimSpace(def.Function.Description); description != "" {
			entry["description"] = description
		}
		if def.Function.Parameters != nil {
			entry["inputSchema"] = def.Function.Parameters
		} else {
			entry["inputSchema"] = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		listed = append(listed, entry)
	}
	return map[string]any{"tools": listed}
}

func (t *hostToolBridge) callResult(params json.RawMessage) map[string]any {
	var payload struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(params, &payload); err != nil {
		return claudeAgentToolText("tool error: invalid tool call payload", true)
	}
	def, ok := t.byName[payload.Name]
	if !ok {
		return claudeAgentToolText("tool error: unknown tool "+payload.Name, true)
	}
	arguments := strings.TrimSpace(string(payload.Arguments))
	if arguments == "" || arguments == "null" {
		arguments = "{}"
	}
	result := t.run(def.Function.Name, arguments)
	if content := mcpImageContent(result); content != nil {
		return map[string]any{"content": content}
	}
	output := claudeAgentToolOutput(result)
	return claudeAgentToolText(output, strings.HasPrefix(strings.TrimSpace(output), "tool error:"))
}

func (t *hostToolBridge) bind(ctx context.Context, execute func(context.Context, ToolCall) any, boundary steerSignal) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.ctx, t.execute, t.boundary = ctx, execute, boundary
}

func (t *hostToolBridge) unbind() {
	t.bind(nil, nil, nil)
	t.calls.Wait()
}

func (t *hostToolBridge) run(name, arguments string) (output any) {
	t.mu.Lock()
	ctx, execute, boundary := t.ctx, t.execute, t.boundary
	if ctx == nil || ctx.Err() != nil || execute == nil {
		t.mu.Unlock()
		return "tool error: no active Velocity turn"
	}
	t.running.Add(1)
	t.calls.Add(1)
	t.mu.Unlock()
	defer t.calls.Done()
	defer func() {
		if t.running.Add(-1) == 0 && boundary != nil && ctx.Err() == nil {
			// Hold the last MCP response until the harness has queued any new input.
			boundary.notify(ctx, nil)
		}
	}()
	defer func() {
		if recovered := recover(); recovered != nil {
			output = fmt.Sprintf("tool error: %s panicked: %v", name, recovered)
		}
	}()
	return execute(ctx, ToolCall{
		ID:   "claude-agent-" + name,
		Type: "function",
		Function: ToolFunction{
			Name:      name,
			Arguments: arguments,
		},
	})
}

func mcpImageContent(result any) []map[string]any {
	switch result.(type) {
	case []map[string]any, []any:
	default:
		return nil
	}
	parts := normalizeMessageParts(result)
	hasImage := false
	for i, part := range parts {
		switch part["type"] {
		case "text":
			continue
		case "image_url", "image", "input_image":
			source := claudeImageSource(part)
			if source["type"] != "base64" {
				parts[i] = claudeText("[image unavailable: expected inline image data]")
			} else {
				parts[i] = map[string]any{"type": "image", "mimeType": source["media_type"], "data": source["data"]}
			}
			hasImage = true
		default:
			parts[i] = claudeText(claudeAgentToolOutput(part))
		}
	}
	if !hasImage {
		return nil
	}
	return parts
}

func claudeAgentToolOutput(result any) string {
	switch value := result.(type) {
	case nil:
		return ""
	case string:
		return value
	default:
		encoded, err := json.Marshal(value)
		if err != nil {
			return fmt.Sprint(value)
		}
		return string(encoded)
	}
}

func claudeAgentToolText(text string, isError bool) map[string]any {
	result := map[string]any{
		"content": []any{map[string]any{"type": "text", "text": text}},
	}
	if isError {
		result["isError"] = true
	}
	return result
}

func (t *hostToolBridge) writeResult(w http.ResponseWriter, id json.RawMessage, result any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}

func (t *hostToolBridge) writeError(w http.ResponseWriter, id json.RawMessage, code int, message string) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"error":   map[string]any{"code": code, "message": message},
	})
}
