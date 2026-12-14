package provider

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
)

// acpConn is one agent process speaking ACP over stdio. It multiplexes sessions:
// the agent may serve several at once, and every session/update names the session
// it belongs to.
type acpConn struct {
	cmd       *exec.Cmd
	stdin     io.WriteCloser
	stderr    *boundedWriter
	init      acpInitializeResult
	sessionID string

	writeMu sync.Mutex

	pendingMu sync.Mutex
	nextID    int
	pending   map[string]chan acpMessage

	routesMu sync.Mutex
	routes   map[string]*acpStream

	dead     chan struct{}
	deadOnce sync.Once
	errMu    sync.Mutex
	err      error
}

func startACPConn(ctx context.Context, options ACPOptions) (*acpConn, error) {
	cmd := exec.Command(options.command(), options.args()...)
	cmd.Dir, _ = os.Getwd()
	cmd.Env = hostedAgentEnv()
	stderr := &boundedWriter{limit: 8 << 10}
	cmd.Stderr = stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("acp: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("acp: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("acp: start %s: %w", options.command(), err)
	}
	conn := &acpConn{
		cmd:     cmd,
		stdin:   stdin,
		stderr:  stderr,
		pending: make(map[string]chan acpMessage),
		routes:  make(map[string]*acpStream),
		dead:    make(chan struct{}),
	}
	// Read before asking anything: the agent answers on stdout, and the call
	// below waits for a reply that only this loop can deliver.
	go conn.readLoop(stdout)
	if err := conn.initialize(ctx); err != nil {
		conn.close()
		return nil, err
	}
	return conn, nil
}

// initialize negotiates the protocol version and records what the agent supports.
// The client advertises no file system or terminal capabilities: the agent works
// with its own tools, and Velocity never proxies file or process access for it.
func (c *acpConn) initialize(ctx context.Context) error {
	result, err := c.call(ctx, acpMethodInitialize, map[string]any{
		"protocolVersion": acpProtocolVersion,
		"clientCapabilities": map[string]any{
			"fs":       map[string]any{"readTextFile": false, "writeTextFile": false},
			"terminal": false,
		},
		"clientInfo": map[string]any{"name": "velocity", "version": "1"},
	})
	if err != nil {
		return err
	}
	if err := json.Unmarshal(result, &c.init); err != nil {
		return fmt.Errorf("acp: initialize: %w", err)
	}
	return nil
}

func (c *acpConn) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	id, reply, err := c.send(method, params)
	if err != nil {
		return nil, err
	}
	select {
	case message := <-reply:
		c.forget(id)
		if message.Error != nil {
			return nil, acpCallError(method, message.Error)
		}
		return message.Result, nil
	case <-c.dead:
		c.forget(id)
		return nil, c.failure()
	case <-ctx.Done():
		c.forget(id)
		return nil, ctx.Err()
	}
}

func (c *acpConn) notify(method string, params any) error {
	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
		"params":  params,
	})
	if err != nil {
		return err
	}
	return c.write(payload)
}

// send writes a request and leaves its reply channel pending, so the caller can
// wait for it alongside cancellation and process death.
func (c *acpConn) send(method string, params any) (string, chan acpMessage, error) {
	c.pendingMu.Lock()
	c.nextID++
	id := fmt.Sprintf("velocity-%d", c.nextID)
	reply := make(chan acpMessage, 1)
	c.pending[id] = reply
	c.pendingMu.Unlock()

	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  params,
	})
	if err != nil {
		c.forget(id)
		return "", nil, err
	}
	if err := c.write(payload); err != nil {
		c.forget(id)
		return "", nil, err
	}
	return id, reply, nil
}

func (c *acpConn) write(payload []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	select {
	case <-c.dead:
		return c.failure()
	default:
	}
	if _, err := c.stdin.Write(append(payload, '\n')); err != nil {
		return fmt.Errorf("acp: write: %w", err)
	}
	return nil
}

func (c *acpConn) forget(id string) {
	c.pendingMu.Lock()
	delete(c.pending, id)
	c.pendingMu.Unlock()
}

// readLoop routes every incoming message: replies wake the call waiting for them,
// notifications go to the session they name, and requests are answered here.
func (c *acpConn) readLoop(stdout io.Reader) {
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64<<10), 16<<20)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || !strings.HasPrefix(line, "{") {
			continue
		}
		var message acpMessage
		if err := json.Unmarshal([]byte(line), &message); err != nil {
			continue
		}
		switch {
		case message.Method == "":
			c.deliver(message)
		case message.ID != nil:
			go c.answer(message)
		default:
			c.dispatch(message)
		}
	}
	err := scanner.Err()
	if err != nil {
		_ = c.cmd.Process.Kill()
	}
	if waitErr := c.cmd.Wait(); err == nil {
		err = waitErr
	}
	if detail := strings.TrimSpace(c.stderr.String()); detail != "" && err != nil {
		err = fmt.Errorf("acp: %s", detail)
	}
	c.markDead(err)
}

func (c *acpConn) deliver(message acpMessage) {
	if message.ID == nil {
		return
	}
	id := ""
	if err := json.Unmarshal(*message.ID, &id); err != nil {
		return
	}
	c.pendingMu.Lock()
	reply := c.pending[id]
	c.pendingMu.Unlock()
	if reply == nil {
		return
	}
	select {
	case reply <- message:
	default:
	}
}

func (c *acpConn) dispatch(message acpMessage) {
	if message.Method != acpMethodUpdate {
		return
	}
	var params acpSessionUpdate
	if err := json.Unmarshal(message.Params, &params); err != nil {
		return
	}
	c.routesMu.Lock()
	stream := c.routes[params.SessionID]
	c.routesMu.Unlock()
	if stream != nil {
		select {
		case stream.updates <- params.Update:
		case <-stream.ctx.Done():
		}
	}
}

// answer replies to an agent request. Permission requests are the only ones that
// arrive, because Velocity advertises no other client capability.
func (c *acpConn) answer(message acpMessage) {
	outcome := acpPermissionOutcome{Outcome: "cancelled"}
	if message.Method == acpMethodPermission {
		var params acpPermissionParams
		if err := json.Unmarshal(message.Params, &params); err == nil {
			outcome = c.permission(params)
		}
	}
	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      message.ID,
		"result":  map[string]any{"outcome": outcome},
	})
	if err != nil {
		return
	}
	_ = c.write(payload)
}

func (c *acpConn) permission(params acpPermissionParams) acpPermissionOutcome {
	call := ACPToolCall{
		ID:    params.ToolCall.ToolCallID,
		Title: params.ToolCall.Title,
		Kind:  params.ToolCall.Kind,
	}
	options := make([]ACPPermissionOption, 0, len(params.Options))
	for _, option := range params.Options {
		options = append(options, ACPPermissionOption{ID: option.OptionID, Name: option.Name, Kind: option.Kind})
	}

	c.routesMu.Lock()
	stream := c.routes[params.SessionID]
	c.routesMu.Unlock()
	if stream == nil || stream.ctx.Err() != nil {
		return acpPermissionOutcome{Outcome: "cancelled"}
	}
	stream.approvals.Add(1)
	defer stream.approvals.Add(-1)
	ctx := stream.ctx
	selected := ""
	if stream.approve != nil {
		selected = stream.approve(ctx, call, options)
	} else {
		selected = acpDefaultOption(options)
	}
	if selected == "" || ctx.Err() != nil {
		return acpPermissionOutcome{Outcome: "cancelled"}
	}
	return acpPermissionOutcome{Outcome: "selected", OptionID: selected}
}

// acpDefaultOption picks the answer an unattended run should give: allow once if
// the agent offers it, otherwise the first allow option, otherwise nothing.
func acpDefaultOption(options []ACPPermissionOption) string {
	for _, option := range options {
		if option.Kind == "allow_once" {
			return option.ID
		}
	}
	for _, option := range options {
		if strings.HasPrefix(option.Kind, "allow") {
			return option.ID
		}
	}
	return ""
}

func (c *acpConn) register(sessionID string, stream *acpStream) {
	c.routesMu.Lock()
	c.routes[sessionID] = stream
	c.routesMu.Unlock()
}

func (c *acpConn) unregister(sessionID string) {
	c.routesMu.Lock()
	delete(c.routes, sessionID)
	c.routesMu.Unlock()
}

func (c *acpConn) markDead(err error) {
	c.deadOnce.Do(func() {
		if err == nil {
			err = errors.New("acp: the agent exited")
		}
		c.errMu.Lock()
		if c.err == nil {
			c.err = err
		}
		c.errMu.Unlock()
		close(c.dead)
	})
}

func (c *acpConn) failure() error {
	c.errMu.Lock()
	defer c.errMu.Unlock()
	if c.err != nil {
		return c.err
	}
	return errors.New("acp: connection closed")
}

func (c *acpConn) died() bool {
	select {
	case <-c.dead:
		return true
	default:
		return false
	}
}

func (c *acpConn) close() {
	c.markDead(nil)
	_ = c.stdin.Close()
	if c.cmd.Process != nil {
		_ = c.cmd.Process.Kill()
	}
}

// acpCallError maps a JSON-RPC error onto the error types hosts already retry on.
func acpCallError(method string, err *acpWireError) error {
	message := strings.ToLower(err.Message)
	switch {
	case err.Code == acpCodeAuthRequired || strings.Contains(message, "authentication required"):
		return fmt.Errorf("acp: %s needs a login: sign the agent in, then retry", method)
	case strings.Contains(message, "rate limit"), strings.Contains(message, "quota"), strings.Contains(message, "resource exhausted"):
		return &RateLimitError{Message: "acp: " + err.Message}
	case strings.Contains(message, "overloaded"), strings.Contains(message, "unavailable"), strings.Contains(message, "internal"):
		return &ServerError{StatusCode: 503, Message: "acp: " + err.Message}
	default:
		return fmt.Errorf("acp: %s: %w", method, err)
	}
}
