package provider

import (
	"fmt"
	"strings"
)

func (r acpInitializeResult) addSystemPrompt(params map[string]any, text string) string {
	if strings.TrimSpace(text) == "" {
		return ""
	}
	switch {
	case r.usesAppendMeta():
		params["_meta"] = map[string]any{"antigravity": map[string]any{"systemPrompt": map[string]string{"append": text}}}
	case r.supportsSystemPrompt():
		params["systemPrompt"] = map[string]any{"mode": "append", "content": []any{claudeText(text)}}
	default:
		return "SYSTEM INSTRUCTIONS:\n" + text + "\n\n"
	}
	return ""
}

func (r acpInitializeResult) promptBlocks(prefix string, prior []claudeTurn, tail []map[string]any) ([]map[string]any, error) {
	var text strings.Builder
	text.WriteString(prefix)
	var blocks []map[string]any
	flush := func() {
		if text.Len() > 0 {
			blocks = append(blocks, claudeText(text.String()))
			text.Reset()
		}
	}
	agy := r.antigravity()
	bytes := 0
	for _, b := range replayClaudeTurns(prior, tail) {
		if b["type"] != "image" {
			text.WriteString(contentBlockText(b))
			continue
		}
		if !r.AgentCapabilities.PromptCapabilities.Image {
			return nil, fmt.Errorf("acp: agent does not accept image prompts")
		}
		source, _ := b["source"].(map[string]any)
		data, _ := source["data"].(string)
		mime, _ := source["media_type"].(string)
		if data == "" || !strings.HasPrefix(mime, "image/") {
			return nil, fmt.Errorf("acp: attach a local image, not a remote URL")
		}
		if !agy {
			flush()
		}
		bytes += len(data) * 3 / 4
		blocks = append(blocks, map[string]any{"type": "image", "data": data, "mimeType": mime})
	}
	// Keep the request and trailing attachment notes in one AGY text block.
	if agy && text.Len() > 0 {
		blocks = append([]map[string]any{claudeText(text.String())}, blocks...)
	} else {
		flush()
	}
	for _, block := range blocks {
		if s, ok := block["text"].(string); ok {
			bytes += len(s)
		}
	}
	if bytes > 50<<20 {
		return nil, fmt.Errorf("acp: prompt exceeds 50 MiB; compact history or reduce attachments")
	}
	return blocks, nil
}
