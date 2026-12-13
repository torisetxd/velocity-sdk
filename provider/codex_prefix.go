package provider

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"sync"

	"velocitylabs.cc/sdk/internal/debugtrace"
)

type codexPrefixHistory struct {
	mu   sync.Mutex
	last *codexPrefix
}

type codexPrefix struct {
	model, window string
	config        [32]byte
	items         [][16]byte
	inputTokens   int
}

func fingerprintCodexPrefix(payload map[string]any, window string) *codexPrefix {
	model, _ := payload["model"].(string)
	config, _ := json.Marshal([]any{payload["instructions"], payload["tools"], payload["tool_choice"], payload["text"]})
	input, _ := payload["input"].([]any)
	p := &codexPrefix{model: model, window: window, config: sha256.Sum256(config), items: make([][16]byte, len(input))}
	for i, item := range input {
		data, _ := json.Marshal(item)
		sum := sha256.Sum256(data)
		copy(p.items[i][:], sum[:16])
	}
	return p
}

func (p *codexPrefix) compare(prev *codexPrefix) (string, int) {
	switch {
	case prev == nil:
		return "first", 0
	case p.model != prev.model:
		return "model_changed", 0
	case p.window != prev.window:
		return "window_changed", 0
	case p.config != prev.config:
		return "configuration_changed", 0
	}
	for i, hash := range prev.items {
		if i >= len(p.items) || p.items[i] != hash {
			return "input_changed", i
		}
	}
	return "prefix_preserved", len(prev.items)
}

func (h *codexPrefixHistory) record(key string, p *codexPrefix, usage *TokenUsage) {
	h.mu.Lock()
	prev := h.last
	p.inputTokens = usage.InputTokens
	h.last = p
	h.mu.Unlock()
	status, common := p.compare(prev)
	previous, priorTokens := 0, 0
	if prev != nil {
		previous, priorTokens = len(prev.items), prev.inputTokens
	}
	session := debugtrace.Digest(key)[:16]
	debugtrace.Log("provider.codex_prefix", map[string]any{
		"session_hash": session, "status": status, "common_items": common, "previous_items": previous, "input_items": len(p.items),
		"previous_input_tokens": priorTokens, "input_tokens": usage.InputTokens, "cached_tokens": usage.CachedTokens,
	})
	if cacheDebugEnabled() {
		fmt.Fprintf(os.Stderr, "codex-prefix session_hash=%s status=%s common_items=%d previous_items=%d input_items=%d previous_input_tokens=%d input_tokens=%d cached_tokens=%d\n", session, status, common, previous, len(p.items), priorTokens, usage.InputTokens, usage.CachedTokens)
	}
}
