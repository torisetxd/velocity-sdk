package provider

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/gofrs/flock"
)

type hostedKey struct{}

type hostedIdentity struct{ path, provider string }

// WithHostedSession scopes a native harness to one conversation and provider account.
func WithHostedSession(ctx context.Context, path, provider string) context.Context {
	return context.WithValue(ctx, hostedKey{}, hostedIdentity{path, provider})
}

// A compression request must never advance a live conversation or run its tools.
func WithoutHostedSession(ctx context.Context) context.Context {
	ctx = WithHostedSession(ctx, "", "")
	ctx = WithClaudeTranscript(ctx, "")
	return WithAgentToolBridge(ctx, AgentToolBridge{})
}

type hostedRuntime interface{ close() }

type hostedProcess struct {
	runtime   hostedRuntime
	tools     *hostToolBridge
	signature string
	timer     *time.Timer
	idleSince time.Time
}

func (p *hostedProcess) close() {
	if p.runtime != nil {
		p.runtime.close()
	}
	p.tools.Close()
}

// Providers can be rebuilt between requests. Only an idle process may be checked out.
var idleHosted = struct {
	sync.Mutex
	byPath map[string]*hostedProcess
}{byPath: make(map[string]*hostedProcess)}

type hostedLease struct {
	*hostedProcess
	path        string
	lock        *flock.Flock
	scope       string
	definitions []ToolDef
	bridge      AgentToolBridge
}

func hostedHash(v any) string {
	h := sha256.New()
	if err := json.NewEncoder(h).Encode(v); err != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}

func acquireHosted(ctx context.Context, kind string, command []string, req ChatRequest, system string) (*hostedLease, error) {
	id, _ := ctx.Value(hostedKey{}).(hostedIdentity)
	if id.path == "" && kind == "claude" {
		id.path = claudeTranscriptFromContext(ctx)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	bridge, _ := AgentToolBridgeFromContext(ctx)
	l := &hostedLease{hostedProcess: &hostedProcess{}, bridge: bridge, path: id.path}
	if bridge.Execute != nil && bridge.Definitions != nil {
		l.definitions = bridge.Definitions(ctx)
	}
	l.scope = hostedHash([]any{kind, id.provider, cwd, command, req.Model, system})
	l.signature = hostedHash([]any{l.scope, req.ExtraBody, l.definitions})
	if l.signature == "" {
		return nil, fmt.Errorf("%s: invalid session configuration", kind)
	}
	if l.path == "" {
		return l, nil
	}
	if err := os.MkdirAll(filepath.Dir(l.path), 0700); err != nil {
		return nil, err
	}
	l.lock = flock.New(l.path + ".lock")
	locked, err := l.lock.TryLock()
	if err != nil {
		return nil, err
	}
	if !locked {
		return nil, fmt.Errorf("%s: another turn is using this conversation", kind)
	}
	idleHosted.Lock()
	p := idleHosted.byPath[l.path]
	delete(idleHosted.byPath, l.path)
	idleHosted.Unlock()
	if p != nil {
		p.timer.Stop()
		if p.signature == l.signature {
			l.runtime, l.tools = p.runtime, p.tools
		} else {
			p.close()
		}
	}
	return l, nil
}

func (l *hostedLease) reset() {
	l.hostedProcess.close()
	l.hostedProcess = &hostedProcess{signature: l.signature}
}

func (l *hostedLease) prepareTools() error {
	if len(l.definitions) == 0 {
		return nil
	}
	if l.tools != nil {
		return nil
	}
	var err error
	l.tools, err = startHostToolBridge(l.definitions)
	return err
}

func (l *hostedLease) release(reuse bool) {
	if l.lock != nil {
		defer l.lock.Unlock()
	}
	p := l.hostedProcess
	if p.tools != nil {
		p.tools.unbind()
	}
	if !reuse || l.path == "" || p.runtime == nil {
		p.close()
		return
	}
	path := l.path
	idleHosted.Lock()
	var evicted *hostedProcess
	if len(idleHosted.byPath) >= 4 {
		var key string
		for k, v := range idleHosted.byPath {
			if evicted == nil || v.idleSince.Before(evicted.idleSince) {
				key, evicted = k, v
			}
		}
		delete(idleHosted.byPath, key)
		evicted.timer.Stop()
	}
	p.idleSince = time.Now()
	idleHosted.byPath[path] = p
	p.timer = time.AfterFunc(10*time.Minute, func() {
		idleHosted.Lock()
		if idleHosted.byPath[path] != p {
			idleHosted.Unlock()
			return
		}
		delete(idleHosted.byPath, path)
		idleHosted.Unlock()
		p.close()
	})
	idleHosted.Unlock()
	if evicted != nil {
		evicted.close()
	}
}

// CloseIdleHostedSessions drops warm harnesses without disturbing active turns.
func CloseIdleHostedSessions() {
	idleHosted.Lock()
	idle := idleHosted.byPath
	idleHosted.byPath = make(map[string]*hostedProcess)
	idleHosted.Unlock()
	for _, p := range idle {
		p.timer.Stop()
		p.close()
	}
}

func (l *hostedLease) historyAfter(prior []claudeTurn, tail []map[string]any, reply string) string {
	turns := append(prior, claudeTurn{Role: "user", Content: tail})
	if l.bridge.Delivered != nil {
		for _, message := range l.bridge.Delivered() {
			turns = append(turns, claudeTurn{Role: "user", Content: claudeBlocks(message.Content)})
		}
	}
	turns = append(turns, claudeTurn{Role: "assistant", Content: []map[string]any{claudeText(reply)}})
	return claudeMessagesDigest(turns)
}

func writeHostedFile(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".hosted-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(data)
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
