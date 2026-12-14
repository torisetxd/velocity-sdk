package provider

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// DefaultClaudeCommand is the Claude Code binary the Claude Agent provider runs
// when no command is configured.
const DefaultClaudeCommand = "claude"

// ClaudeAgentOptions configures a provider that runs the unmodified Claude Code
// binary in print mode and treats it as the model backend. Authentication is
// whatever that binary is signed into, so the host never sees Claude
// credentials.
type ClaudeAgentOptions struct {
	// Command is the Claude Code executable to run. Empty selects
	// DefaultClaudeCommand from PATH.
	Command string
}

type claudeAgentProvider struct {
	command string
}

// NewClaudeAgentProvider returns a provider backed by the Claude Code CLI.
func NewClaudeAgentProvider(options ClaudeAgentOptions) Provider {
	command := strings.TrimSpace(options.Command)
	if command == "" {
		command = DefaultClaudeCommand
	}
	return &claudeAgentProvider{command: command}
}

func (p *claudeAgentProvider) Capabilities() Capabilities {
	return Capabilities{HostedAgent: true, SupportsReasoning: true, SupportsToolCalls: true, SupportsImages: true}
}

func (p *claudeAgentProvider) StreamChat(ctx context.Context, req ChatRequest) (ChatStream, error) {
	systemPrompt, prior, tail := splitConversation(req.Messages)
	if len(tail) == 0 {
		return nil, fmt.Errorf("claude agent: prompt is empty")
	}
	if !claudeImagesFit(nil, tail) {
		return nil, fmt.Errorf("claude agent: too many or too large images; reduce current attachments")
	}
	l, err := acquireHosted(ctx, "claude", []string{p.command}, req, systemPrompt)
	if err != nil {
		return nil, err
	}
	ready := false
	defer func() {
		if !ready {
			l.release(false)
		}
	}()
	t, err := openClaudeTranscript(l, prior, tail)
	if err != nil {
		return nil, err
	}
	process, _ := l.runtime.(*claudeProcess)
	if process != nil && !process.matches(t) {
		l.reset()
		process = nil
	}
	prompt := tail
	if t == nil || !t.resumed {
		prompt = replayClaudeTurns(prior, tail)
	}
	if t != nil {
		t.pendingPrompt = prompt
	}
	if err := l.prepareTools(); err != nil {
		return nil, err
	}
	if process == nil {
		process, err = startClaude(p.command, req, systemPrompt, l, t)
		if err != nil {
			return nil, err
		}
		l.runtime = process
	}
	runCtx, cancel := context.WithCancel(ctx)
	stream := &claudeAgentStream{events: make(chan StreamEvent, 64), cancel: cancel, done: make(chan struct{})}
	ready = true
	go stream.pump(runCtx, process, l, t, prompt, prior, tail)
	return stream, nil
}

// claudeAgentArgs builds the print-mode invocation. Built-in Claude Code tools,
// settings, hooks and foreign MCP servers are all switched off, so the only
// tools the model can reach are the host's, served over the local MCP bridge.
func claudeAgentArgs(req ChatRequest, systemPrompt string, tools *hostToolBridge, definitions []ToolDef, transcript *claudeTranscript) ([]string, string, error) {
	args := []string{
		"--print",
		"--input-format", "stream-json",
		"--output-format", "stream-json",
		"--verbose",
		"--include-partial-messages",
		"--setting-sources", "",
		"--tools", "",
		"--strict-mcp-config",
	}
	if transcript == nil {
		args = append(args, "--no-session-persistence")
	}
	if model := strings.TrimSpace(req.Model); model != "" {
		args = append(args, "--model", model)
	}
	if effort := claudeAgentEffort(req.ExtraBody); effort != "" {
		args = append(args, "--effort", effort)
	}
	args = append(args, "--thinking-display", claudeAgentThinkingDisplay(req.ExtraBody))

	systemFile := ""
	if strings.TrimSpace(systemPrompt) != "" {
		dir, err := os.MkdirTemp("", "velocity-claude-")
		if err != nil {
			return nil, "", fmt.Errorf("claude agent: %w", err)
		}
		systemFile = filepath.Join(dir, "system-prompt.txt")
		if err := os.WriteFile(systemFile, []byte(systemPrompt), 0o600); err != nil {
			_ = os.RemoveAll(dir)
			return nil, "", fmt.Errorf("claude agent: %w", err)
		}
		args = append(args, "--system-prompt-file", systemFile)
	}

	if tools != nil {
		config, err := tools.Config()
		if err != nil {
			return nil, systemFile, err
		}
		args = append(args, "--mcp-config", config)
		allowed := make([]string, 0, len(definitions))
		for _, def := range definitions {
			allowed = append(allowed, tools.ToolName(def.Function.Name))
		}
		if len(allowed) > 0 {
			args = append(args, "--allowedTools", strings.Join(allowed, ","))
		}
	}
	return args, systemFile, nil
}

func claudeAgentEffort(extraBody map[string]any) string {
	effort, _ := extraBody["effort"].(string)
	return strings.TrimSpace(effort)
}

// claudeAgentThinkingDisplay picks how Claude Code returns thinking. Without it
// the API sends signed thinking blocks with no text, so there is nothing to
// show; "summarized" asks for a short readable summary. A host can override it
// with thinking_display in the request body.
func claudeAgentThinkingDisplay(extraBody map[string]any) string {
	if display, _ := extraBody["thinking_display"].(string); strings.TrimSpace(display) != "" {
		return strings.TrimSpace(display)
	}
	return "summarized"
}

// hostedAgentEnv drops the variables a hosted agent CLI uses to detect that it
// is already running inside another session of itself.
func hostedAgentEnv() []string {
	blocked := map[string]bool{
		"CLAUDECODE":               true,
		"CLAUDE_CODE_ENTRYPOINT":   true,
		"CLAUDE_CODE_SSE_PORT":     true,
		"CLAUDE_CODE_SESSION_ID":   true,
		"CLAUDE_CODE_PARENT_AGENT": true,
	}
	environ := os.Environ()
	out := make([]string, 0, len(environ))
	for _, entry := range environ {
		name, _, _ := strings.Cut(entry, "=")
		if blocked[name] {
			continue
		}
		out = append(out, entry)
	}
	return out
}

type boundedWriter struct {
	mu    sync.Mutex
	limit int
	data  []byte
}

func (w *boundedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if remaining := w.limit - len(w.data); remaining > 0 {
		if len(p) < remaining {
			remaining = len(p)
		}
		w.data = append(w.data, p[:remaining]...)
	}
	return len(p), nil
}

func (w *boundedWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return string(w.data)
}
