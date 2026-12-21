package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync/atomic"
	"time"
)

type acpStream struct {
	conn      *acpConn
	id        string
	ctx       context.Context
	cancel    context.CancelFunc
	events    chan StreamEvent
	updates   chan acpUpdate
	done      chan struct{}
	tools     func(ACPToolCall)
	approve   ACPApprover
	approvals atomic.Int32
	lease     *hostedLease
	steering  *acpSteering
	reply     strings.Builder
	err       error
}

func (s *acpStream) Recv() (StreamEvent, error) {
	event, ok := <-s.events
	if ok {
		return event, nil
	}
	if s.err != nil {
		return StreamEvent{}, s.err
	}
	return StreamEvent{}, io.EOF
}

func (s *acpStream) Close() error {
	s.cancel()
	<-s.done
	return nil
}

func (s *acpStream) prompt(blocks []map[string]any, prior []claudeTurn, tail []map[string]any) {
	defer close(s.done)
	defer close(s.events)
	var logs []agyLog
	if s.conn.init.antigravity() {
		logs = watchAGY(s.ctx, s.id)
	}
	defer s.steering.close()
	if s.steering.wake != nil {
		s.steering.bindTools()
	} else if s.lease.tools != nil {
		s.lease.tools.bind(s.ctx, s.lease.bridge.Execute, nil)
	}
	s.err = s.run(blocks, logs)
	if s.lease.tools != nil {
		s.lease.tools.bind(nil, nil, nil)
	}
	if s.ctx.Err() == nil {
		if err := agyFailure(s.ctx, logs); err != nil {
			s.err = err
		}
	}
	if s.ctx.Err() != nil {
		s.err = s.ctx.Err()
	}
	if s.err != nil && !s.conn.died() {
		notified := make(chan struct{})
		go func() {
			defer close(notified)
			_ = s.conn.notify(acpMethodCancel, map[string]any{"sessionId": s.id})
		}()
		select {
		case <-notified:
		case <-time.After(250 * time.Millisecond):
		}
	}
	s.cancel()
	s.conn.unregister(s.id)
	if s.err == nil && strings.TrimSpace(s.reply.String()) != "" {
		s.err = s.lease.saveACP(s.id, prior, tail, s.reply.String())
	}
	s.lease.release(s.err == nil && strings.TrimSpace(s.reply.String()) != "")
}

func (s *acpStream) request(blocks []map[string]any, answers chan<- error) {
	result, err := s.conn.call(s.ctx, acpMethodPrompt, map[string]any{"sessionId": s.id, "prompt": blocks})
	if err == nil {
		err = s.stopReason(result)
	}
	select {
	case answers <- err:
	case <-s.ctx.Done():
	}
}

func (s *acpStream) stopReason(raw json.RawMessage) error {
	var stopped acpPromptResult
	if err := json.Unmarshal(raw, &stopped); err != nil {
		return fmt.Errorf("acp: session/prompt: %w", err)
	}
	switch stopped.StopReason {
	case acpStopEndTurn:
		return nil
	case acpStopRefusal:
		if s.conn.init.antigravity() {
			return &RateLimitError{StatusCode: 429, Message: "acp: Antigravity quota exhausted"}
		}
		return errors.New("acp: the agent refused the request")
	case acpStopMaxTokens:
		return errors.New("acp: output token limit reached")
	case acpStopMaxRequests:
		return errors.New("acp: turn request limit reached")
	case acpStopCancelled:
		return errors.New("acp: agent cancelled the turn")
	default:
		return fmt.Errorf("acp: unexpected stop reason %q", stopped.StopReason)
	}
}

func (s *acpStream) run(blocks []map[string]any, logs []agyLog) error {
	steering := s.steering
	var rapid <-chan chan struct{}
	answers := make(chan error)
	pending := 1
	go s.request(blocks, answers)
	const inactivity = 15 * time.Minute
	timer := time.NewTimer(inactivity)
	defer timer.Stop()
	active := make(acpActivity)
	agy := s.conn.init.antigravity()
	var verify <-chan time.Time
	var wake <-chan time.Time
	var hold <-chan time.Time
	for {
		select {
		case <-s.ctx.Done():
			return s.ctx.Err()
		case <-s.conn.dead:
			return s.conn.failure()
		case <-hold:
			return errors.New("acp: timed out waiting for background work")
		case <-verify:
			if err := agyFailure(s.ctx, logs); err != nil {
				return err
			}
		case <-wake:
			return nil
		case <-timer.C:
			if s.approvals.Load() > 0 || (s.lease.tools != nil && s.lease.tools.running.Load() > 0) || (pending == 0 && active.awaitingWake()) {
				timer.Reset(inactivity)
				continue
			}
			return errors.New("acp: no progress for 15 minutes; stopped the agent without retrying")
		case err := <-answers:
			if err != nil {
				return err
			}
			pending--
			if pending != 0 {
				continue
			}
			if !agy || !active.awaitingWake() {
				return nil
			}
			hold = time.After(30 * time.Minute)
		case ack := <-rapid:
			steer, err := steering.prompt(true)
			close(ack)
			if err != nil {
				return err
			}
			if len(steer) > 0 {
				pending++
				wake, hold = nil, nil
				timer.Reset(inactivity)
				go s.request(steer, answers)
			}
		case u := <-s.updates:
			// AGY can reorder concurrent prompts until it starts work on the first.
			switch u.SessionUpdate {
			case acpUpdateAgentMessage, acpUpdateAgentThought, acpUpdateToolCall, acpUpdateToolCallState:
				rapid = steering.wake
			}
			timer.Reset(inactivity)
			switch u.SessionUpdate {
			case acpUpdateAgentMessage, acpUpdateAgentThought:
				var block acpTextBlock
				if json.Unmarshal(u.Content, &block) != nil || block.Text == "" {
					continue
				}
				if u.SessionUpdate == acpUpdateAgentThought {
					s.push(StreamEvent{Reasoning: block.Text})
				} else {
					s.reply.WriteString(block.Text)
					s.push(StreamEvent{Content: block.Text})
				}
			case acpUpdateUsage:
				if len(logs) > 0 {
					verify = time.After(10 * time.Second)
				}
				s.push(StreamEvent{Usage: acpUsage(u), TotalTokens: u.Used})
				if pending == 0 && !active.awaitingWake() {
					return nil
				}
			case acpUpdateToolCall, acpUpdateToolCallState:
				boundary := active.observe(s, u)
				if pending > 0 && boundary && s.canSteer() {
					steer, err := steering.prompt(false)
					if err != nil {
						return err
					}
					if len(steer) > 0 {
						pending++
						go s.request(steer, answers)
					}
				}
			}
			if pending == 0 {
				wake = nil
				if !active.awaitingWake() {
					wake = time.After(10 * time.Second)
				}
			}
		}
	}
}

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
