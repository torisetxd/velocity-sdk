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
	"path/filepath"
	"strings"
	"time"
)

type claudeProcess struct {
	cmd      *exec.Cmd
	stdin    io.WriteCloser
	lines    chan []byte
	stop     chan struct{}
	stderr   boundedWriter
	dir      string
	lastUUID string
	digest   string
	err      error
}

func startClaude(command string, req ChatRequest, system string, l *hostedLease, t *claudeTranscript) (*claudeProcess, error) {
	args, systemFile, err := claudeAgentArgs(req, system, l.tools, l.definitions, t)
	p := &claudeProcess{lines: make(chan []byte, 64), stop: make(chan struct{}), stderr: boundedWriter{limit: 8 << 10}}
	if systemFile != "" {
		p.dir = filepath.Dir(systemFile)
	}
	started := false
	defer func() {
		if !started {
			p.close()
		}
	}()
	if err != nil {
		return nil, err
	}
	if t != nil && t.resumed {
		// Give Claude a private snapshot; it can append to a --resume path.
		if p.dir == "" {
			p.dir, err = os.MkdirTemp("", "velocity-claude-")
			if err != nil {
				return nil, err
			}
		}
		data, err := t.encode()
		if err != nil {
			return nil, err
		}
		path := filepath.Join(p.dir, "conversation.jsonl")
		if err := os.WriteFile(path, data, 0600); err != nil {
			return nil, err
		}
		args = append(args, "--resume", path)
	}
	p.cmd = exec.Command(command, args...)
	p.cmd.Env = hostedAgentEnv()
	p.cmd.Stderr = &p.stderr
	p.stdin, err = p.cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := p.cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := p.cmd.Start(); err != nil {
		return nil, fmt.Errorf("claude agent: start %s: %w", command, err)
	}
	started = true
	go p.read(stdout)
	return p, nil
}

func (p *claudeProcess) matches(t *claudeTranscript) bool {
	if t == nil || !t.resumed || t.lastUUID != p.lastUUID || t.meta.Digest != p.digest {
		return false
	}
	select {
	case <-p.lines:
		return false
	default:
		return true
	}
}

func (p *claudeProcess) read(stdout io.Reader) {
	defer close(p.lines)
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 64<<10), 64<<20)
	for scanner.Scan() {
		select {
		case p.lines <- append([]byte(nil), scanner.Bytes()...):
		case <-p.stop:
			_ = p.cmd.Wait()
			return
		}
	}
	if err := scanner.Err(); err != nil {
		p.err = err
		_ = p.cmd.Process.Kill()
	}
	if err := p.cmd.Wait(); p.err == nil {
		p.err = err
	}
}

func (p *claudeProcess) close() {
	close(p.stop)
	if p.cmd != nil && p.cmd.Process != nil {
		_ = p.cmd.Process.Kill()
	}
	if p.stdin != nil {
		_ = p.stdin.Close()
	}
	if p.dir != "" {
		_ = os.RemoveAll(p.dir)
	}
}

func (p *claudeProcess) sendPrompt(blocks []map[string]any, closeInput bool) <-chan error {
	sent := make(chan error, 1)
	go func() {
		err := json.NewEncoder(p.stdin).Encode(map[string]any{
			"type": "user", "session_id": "", "parent_tool_use_id": nil,
			"message": claudeTurn{Role: "user", Content: blocks},
		})
		if closeInput {
			_ = p.stdin.Close()
		}
		sent <- err
	}()
	return sent
}

type claudeAgentStream struct {
	events chan StreamEvent
	done   chan struct{}
	cancel context.CancelFunc
	err    error
}

func (s *claudeAgentStream) Recv() (StreamEvent, error) {
	event, ok := <-s.events
	if ok {
		return event, nil
	}
	if s.err != nil {
		return StreamEvent{}, s.err
	}
	return StreamEvent{}, io.EOF
}

func (s *claudeAgentStream) Close() error { s.cancel(); <-s.done; return nil }
func (s *claudeAgentStream) setError(err error) {
	if s.err == nil {
		s.err = err
	}
}

func (s *claudeAgentStream) pump(ctx context.Context, p *claudeProcess, l *hostedLease, t *claudeTranscript, prompt []map[string]any, prior []claudeTurn, tail []map[string]any) {
	defer close(s.done)
	defer close(s.events)
	reuse := false
	defer func() { s.cancel(); l.release(reuse) }()
	if ctx.Err() != nil {
		s.err = ctx.Err()
		return
	}
	var boundary, ready steerSignal
	if l.tools != nil {
		if l.bridge.Steer != nil {
			boundary = make(steerSignal)
		}
		l.tools.bind(ctx, l.bridge.Execute, boundary)
	}
	var ack chan struct{}
	sent := p.sendPrompt(prompt, t == nil && boundary == nil)
	decoder := claudeAgentDecoder{stream: s, ctx: ctx, transcript: t, started: time.Now()}
	const silence = 15 * time.Minute
	timer := time.NewTimer(silence)
	defer timer.Stop()
	for !decoder.sawResult {
		select {
		case <-ctx.Done():
			s.err = ctx.Err()
			return
		case <-timer.C:
			if l.tools != nil && l.tools.running.Load() > 0 {
				timer.Reset(silence)
				continue
			}
			s.err = errors.New("claude agent: no progress for 15 minutes; turn not retried")
			return
		case err := <-sent:
			if err != nil {
				s.err = fmt.Errorf("claude agent: send prompt: %w", err)
				return
			}
			if ack != nil {
				close(ack)
			}
			sent = nil
			ready = boundary
		case ack = <-ready:
			blocks := claudeBlocks(l.bridge.Steer(ctx))
			if len(blocks) == 0 {
				close(ack)
				continue
			}
			if !claudeImagesFit(nil, blocks) {
				s.err = errors.New("claude agent: too many or too large images; reduce current attachments")
				return
			}
			if t != nil {
				decoder.steer = append(decoder.steer, blocks...)
			}
			ready = nil
			sent = p.sendPrompt(blocks, false)
		case line, ok := <-p.lines:
			if !ok {
				if detail := strings.TrimSpace(p.stderr.String()); detail != "" {
					s.err = fmt.Errorf("claude agent: %s", detail)
				} else if p.err != nil {
					s.err = fmt.Errorf("claude agent: %w", p.err)
				} else {
					s.err = errors.New("claude agent: process exited without a result")
				}
				return
			}
			timer.Reset(silence)
			decoder.decodeLine(line)
		}
	}
	if l.tools != nil {
		l.tools.bind(nil, nil, nil)
	}
	if s.err != nil || ctx.Err() != nil || t == nil || !decoder.emitted {
		return
	}
	if len(decoder.steer) != 0 || len(t.records) == 0 || t.records[len(t.records)-1].Type != "assistant" {
		return
	}
	if err := t.flush(l.historyAfter(prior, tail, decoder.reply.String())); err != nil {
		s.err = err
		return
	}
	p.lastUUID, p.digest = t.lastUUID, t.meta.Digest
	reuse = true
}
