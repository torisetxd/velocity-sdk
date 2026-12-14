package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
)

// acpStream is one prompt turn of one ACP session. The agent streams its output
// as session/update notifications, which arrive here until the prompt request
// answers with a stop reason.
type acpStream struct {
	conn   *acpConn
	id     string
	ctx    context.Context
	cancel context.CancelFunc
	events chan StreamEvent
	tools  func(ACPToolCall)
	bridge *hostToolBridge

	closeOnce sync.Once
	closed    bool
	finished  bool
	mu        sync.Mutex
	err       error
}

func (s *acpStream) Recv() (StreamEvent, error) {
	event, ok := <-s.events
	if !ok {
		return StreamEvent{}, s.failure()
	}
	return event, nil
}

// Close asks the agent to stop the turn. The prompt goroutine finishes on its own
// once the agent answers, so nothing is closed here, and a turn that already
// finished is not cancelled again.
func (s *acpStream) Close() error {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		finished := s.finished
		s.closed = true
		s.mu.Unlock()
		if !finished {
			_ = s.conn.notify(acpMethodCancel, map[string]any{"sessionId": s.id})
		}
		s.cancel()
	})
	return nil
}

func (s *acpStream) prompt(text string) {
	defer func() {
		s.mu.Lock()
		s.finished = true
		s.mu.Unlock()
	}()
	defer close(s.events)
	defer s.conn.unregister(s.id)
	defer s.cancel()
	// The bridge lives exactly as long as the turn that advertises it.
	defer s.bridge.Close()

	result, err := s.conn.call(s.ctx, acpMethodPrompt, map[string]any{
		"sessionId": s.id,
		"prompt":    []any{map[string]any{"type": "text", "text": text}},
	})
	if err != nil {
		if s.isClosed() || errors.Is(err, context.Canceled) {
			return
		}
		s.setError(err)
		return
	}
	var stopped acpPromptResult
	if err := json.Unmarshal(result, &stopped); err != nil {
		s.setError(fmt.Errorf("acp: session/prompt: %w", err))
		return
	}
	if stopped.StopReason == acpStopRefusal {
		s.setError(errors.New("acp: the agent refused the request"))
	}
}

// update maps one session/update onto a stream event. Tool calls belong to the
// agent, so they go to the progress hook instead of the host's tool loop.
func (s *acpStream) update(update acpUpdate) {
	switch update.SessionUpdate {
	case acpUpdateAgentMessage, acpUpdateAgentThought:
		var block acpTextBlock
		if json.Unmarshal(update.Content, &block) != nil || block.Text == "" {
			return
		}
		text := block.Text
		if update.SessionUpdate == acpUpdateAgentThought {
			s.push(StreamEvent{Reasoning: text})
			return
		}
		s.push(StreamEvent{Content: text})
	case acpUpdateUsage:
		s.push(StreamEvent{Usage: acpUsage(update), TotalTokens: update.Used})
	case acpUpdateToolCall, acpUpdateToolCallState:
		call := ACPToolCall{
			ID:     update.ToolCallID,
			Title:  update.Title,
			Kind:   update.Kind,
			Status: update.Status,
		}
		if s.tools != nil {
			s.tools(call)
		}
		s.push(StreamEvent{ACPTool: &call})
	}
}

// acpUsage reports the session's context size. Agents report it cumulatively, and
// each turn here is a fresh session, so it describes the current prompt.
func acpUsage(update acpUpdate) *TokenUsage {
	usage := &TokenUsage{InputTokens: update.Used, TotalTokens: update.Used}
	if update.Cost != nil && strings.EqualFold(update.Cost.Currency, "USD") {
		usage.Cost = update.Cost.Amount
	}
	return usage
}

func (s *acpStream) push(event StreamEvent) {
	select {
	case s.events <- event:
	case <-s.ctx.Done():
	}
}

func (s *acpStream) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

func (s *acpStream) setError(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err == nil {
		s.err = err
	}
}

func (s *acpStream) failure() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return s.err
	}
	return io.EOF
}
