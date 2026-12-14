package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
)

// DefaultACPCommand is the agent binary the ACP provider starts when no command
// is configured. Any agent that serves `acp` over stdio works.
const DefaultACPCommand = "agy"

// ACPOptions configures a provider that drives an agent over the Agent Client
// Protocol. The agent keeps its own tools and runs them itself; Velocity uses it
// as the model backend and streams what it produces.
type ACPOptions struct {
	// Command is the agent executable. Empty selects DefaultACPCommand.
	Command string
	// Args are the arguments that make the executable serve ACP over stdio.
	// Empty starts the `acp` subcommand.
	Args []string
	// Approve answers tool permission requests. Nil allows the first allow
	// option the agent offers, which is what an unattended run wants.
	Approve ACPApprover
	// OnTool observes the agent's tool calls for progress display. It must not
	// block: it is called from the connection's read loop.
	OnTool func(ACPToolCall)
}

func (o ACPOptions) command() string {
	if command := strings.TrimSpace(o.Command); command != "" {
		return command
	}
	return DefaultACPCommand
}

// args defaults to the subcommand every ACP-capable agent CLI serves, so the
// common case needs no configuration at all.
func (o ACPOptions) args() []string {
	if len(o.Args) > 0 {
		return o.Args
	}
	return []string{"acp"}
}

type acpProvider struct {
	options ACPOptions

	mu   sync.Mutex
	conn *acpConn
}

// NewACPProvider returns a provider backed by an agent that speaks ACP over
// stdio. One agent process serves every session of the provider, so concurrent
// subagent runs share it and are routed by session ID.
func NewACPProvider(options ACPOptions) Provider {
	return &acpProvider{options: options}
}

// Capabilities reports what the provider can carry. Tool calls are the agent's
// own and never reach the host's loop, so they are not advertised.
func (p *acpProvider) Capabilities() Capabilities {
	return Capabilities{HostedAgent: true, SupportsReasoning: true}
}

func (p *acpProvider) StreamChat(ctx context.Context, req ChatRequest) (ChatStream, error) {
	systemPrompt, promptText := conversationPrompt(req.Messages)
	if strings.TrimSpace(promptText) == "" && strings.TrimSpace(systemPrompt) == "" {
		return nil, fmt.Errorf("acp: prompt is empty")
	}
	conn, err := p.connection(ctx)
	if err != nil {
		return nil, err
	}
	cwd, err := os.Getwd()
	if err != nil {
		return nil, fmt.Errorf("acp: %w", err)
	}

	params := map[string]any{"cwd": cwd, "mcpServers": []any{}}
	var tools *hostToolBridge
	if bridge, ok := AgentToolBridgeFromContext(ctx); ok && bridge.Execute != nil && conn.init.AgentCapabilities.MCPCapabilities.HTTP {
		if definitions := bridge.Definitions(ctx); len(definitions) > 0 {
			tools, err = startHostToolBridge(ctx, definitions, bridge.Execute)
			if err != nil {
				return nil, err
			}
			params["mcpServers"] = []any{tools.MCPServer()}
		}
	}
	if prompt := strings.TrimSpace(systemPrompt); prompt != "" {
		if conn.init.supportsSystemPrompt() {
			params["systemPrompt"] = map[string]any{
				"mode":    "append",
				"content": []any{map[string]any{"type": "text", "text": prompt}},
			}
		} else {
			promptText = "SYSTEM INSTRUCTIONS:\n" + prompt + "\n\n" + promptText
		}
	}

	result, err := conn.call(ctx, acpMethodNewSession, params)
	if err != nil {
		tools.Close()
		return nil, err
	}
	var created acpNewSessionResult
	if err := json.Unmarshal(result, &created); err != nil {
		tools.Close()
		return nil, fmt.Errorf("acp: session/new: %w", err)
	}
	if created.SessionID == "" {
		tools.Close()
		return nil, fmt.Errorf("acp: session/new returned no session id")
	}

	if err := conn.configureSession(ctx, created, req); err != nil {
		tools.Close()
		return nil, err
	}

	streamCtx, cancel := context.WithCancel(ctx)
	stream := &acpStream{
		conn:   conn,
		id:     created.SessionID,
		ctx:    streamCtx,
		cancel: cancel,
		events: make(chan StreamEvent, 256),
		tools:  p.options.OnTool,
		bridge: tools,
	}
	conn.register(stream.id, stream)
	go stream.prompt(promptText)
	return stream, nil
}

// connection returns the live agent process, starting one when there is none.
func (p *acpProvider) connection(ctx context.Context) (*acpConn, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.conn != nil && !p.conn.died() {
		return p.conn, nil
	}
	conn, err := startACPConn(ctx, p.options)
	if err != nil {
		return nil, err
	}
	p.conn = conn
	return conn, nil
}

// configureSession applies the model and reasoning effort the request asks for,
// but only when the agent offers them as session config options. An agent that
// lists neither keeps its own defaults, so a model ID it does not know is not an
// error.
func (c *acpConn) configureSession(ctx context.Context, session acpNewSessionResult, req ChatRequest) error {
	model := strings.TrimSpace(req.Model)
	if model != "" {
		if option, ok := acpFindOption(session.ConfigOptions, "model"); ok && option.allows(model) {
			if err := c.setConfigOption(ctx, session.SessionID, option.key(), model); err != nil {
				return err
			}
		}
	}
	effort, _ := req.ExtraBody["effort"].(string)
	if effort = strings.TrimSpace(effort); effort != "" {
		if option, ok := acpFindOption(session.ConfigOptions, "thought_level"); ok && option.allows(effort) {
			if err := c.setConfigOption(ctx, session.SessionID, option.key(), effort); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c *acpConn) setConfigOption(ctx context.Context, sessionID, key, value string) error {
	_, err := c.call(ctx, acpMethodSetConfig, map[string]any{
		"sessionId": sessionID,
		"configId":  key,
		"type":      "id",
		"value":     value,
	})
	return err
}

// acpFindOption returns the session config option for a category. Agents may use
// either the v1 "id" or the later "configId" field for the key.
func acpFindOption(options []acpConfigOption, category string) (acpConfigOption, bool) {
	for _, option := range options {
		if option.Category == category {
			return option, true
		}
	}
	return acpConfigOption{}, false
}
