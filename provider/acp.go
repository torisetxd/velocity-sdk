package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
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
	// block: it is called from the prompt stream.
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
}

// NewACPProvider runs an independent ACP process for each active conversation.
func NewACPProvider(options ACPOptions) Provider {
	return &acpProvider{options: options}
}

// Capabilities reports what the provider can carry. Tool calls are the agent's
// own and never reach the host's loop, so they are not advertised.
func (p *acpProvider) Capabilities() Capabilities {
	return Capabilities{HostedAgent: true, SupportsReasoning: true, SupportsImages: true}
}

func (p *acpProvider) StreamChat(ctx context.Context, req ChatRequest) (ChatStream, error) {
	systemPrompt, prior, tail := splitConversation(req.Messages)
	if len(tail) == 0 {
		return nil, fmt.Errorf("acp: prompt is empty")
	}
	lease, err := acquireHosted(ctx, "acp", append([]string{p.options.command()}, p.options.args()...), req, systemPrompt)
	if err != nil {
		return nil, err
	}
	streamCtx, cancel := context.WithCancel(ctx)
	ready := false
	defer func() {
		if !ready {
			cancel()
			lease.release(false)
		}
	}()
	setup, stop := context.WithTimeout(streamCtx, 60*time.Second)
	defer stop()
	state := lease.acpState(prior)
	conn, _ := lease.runtime.(*acpConn)
	live := conn != nil && !conn.died() && state.ID != "" && state.ID == conn.sessionID
	if !live {
		lease.reset()
		conn, err = startACPConn(setup, p.options)
		if err != nil {
			return nil, err
		}
		lease.runtime = conn
	}
	if len(lease.definitions) > 0 {
		if conn.init.AgentCapabilities.MCPCapabilities.HTTP {
			if err := lease.prepareTools(); err != nil {
				return nil, err
			}
		} else if conn.init.antigravity() {
			return nil, fmt.Errorf("acp: Antigravity does not support Velocity's HTTP MCP bridge; upgrade agy")
		}
	}
	prefix := ""
	if !live {
		cwd, err := os.Getwd()
		if err != nil {
			return nil, err
		}
		params := map[string]any{"cwd": cwd, "mcpServers": []any{}}
		if lease.tools != nil {
			params["mcpServers"] = []any{lease.tools.MCPServer()}
		}
		prefix = conn.init.addSystemPrompt(params, systemPrompt)
		resumed, err := conn.activate(setup, req, params, state.ID)
		if err != nil {
			return nil, err
		}
		live = resumed
		if lease.tools != nil && conn.init.antigravity() {
			timer := time.NewTimer(10 * time.Second)
			defer timer.Stop()
			select {
			case <-lease.tools.ready:
			case <-setup.Done():
				return nil, setup.Err()
			case <-conn.dead:
				return nil, conn.failure()
			case <-timer.C:
				return nil, fmt.Errorf("acp: Antigravity did not discover Velocity's MCP tools within 10 seconds; prompt not sent")
			}
		}
	}
	replay := prior
	if live {
		replay = nil
		prefix = ""
	}
	blocks, err := conn.init.promptBlocks(prefix, replay, tail)
	if err != nil {
		return nil, err
	}
	stream := &acpStream{conn: conn, id: conn.sessionID, ctx: streamCtx, cancel: cancel, events: make(chan StreamEvent, 256), updates: make(chan acpUpdate), done: make(chan struct{}), tools: p.options.OnTool, approve: p.options.Approve, lease: lease}
	stream.steering = stream.bindSteering()
	defer func() {
		if !ready {
			stream.steering.close()
			close(stream.done)
		}
	}()
	if err := streamCtx.Err(); err != nil {
		return nil, err
	}
	if lease.path != "" {
		if err := os.Remove(lease.acpPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	conn.register(stream.id, stream)
	ready = true
	go stream.prompt(blocks, prior, tail)
	return stream, nil
}

func (c *acpConn) activate(ctx context.Context, req ChatRequest, params map[string]any, saved string) (bool, error) {
	method := acpMethodNewSession
	if saved != "" && c.init.AgentCapabilities.SessionCapabilities.Resume != nil {
		method = acpMethodResume
		params["sessionId"] = saved
	}
	result, err := c.call(ctx, method, params)
	if err != nil {
		if method == acpMethodResume && missingACPSession(err) {
			delete(params, "sessionId")
			return c.activate(ctx, req, params, "")
		}
		return false, err
	}
	var session acpNewSessionResult
	if err := json.Unmarshal(result, &session); err != nil {
		return false, fmt.Errorf("acp: %s: %w", method, err)
	}
	if method == acpMethodResume {
		if session.SessionID != "" && session.SessionID != saved {
			return false, fmt.Errorf("acp: unexpected resumed session")
		}
		session.SessionID = saved
	}
	if session.SessionID == "" {
		return false, fmt.Errorf("acp: %s returned no session id", method)
	}
	if err := c.configureSession(ctx, session, req); err != nil {
		return false, err
	}
	c.sessionID = session.SessionID
	return method == acpMethodResume, nil
}
