package provider

import "strings"

type claudeTurn struct {
	Role    string           `json:"role"`
	Content []map[string]any `json:"content"`
}

func claudeText(text string) map[string]any {
	return map[string]any{"type": "text", "text": text}
}

func claudeImageSource(part map[string]any) map[string]any {
	if source, ok := part["source"].(map[string]any); ok {
		return source
	}
	raw := part["image_url"]
	if nested, ok := raw.(map[string]any); ok {
		raw = nested["url"]
	}
	url, _ := raw.(string)
	source, _ := anthropicImage(url)["source"].(map[string]any)
	return source
}

func claudeBlocks(content any) []map[string]any {
	var blocks []map[string]any
	for _, part := range normalizeMessageParts(content) {
		switch part["type"] {
		case "image", "image_url", "input_image":
			if source := claudeImageSource(part); source != nil {
				blocks = append(blocks, map[string]any{"type": "image", "source": source})
			} else {
				blocks = append(blocks, claudeText("[image unavailable]"))
			}
		default:
			if text := contentBlockText(part); strings.TrimSpace(text) != "" {
				blocks = append(blocks, claudeText(text))
			}
		}
	}
	return blocks
}

// Keep adjacent notices with the user's prompt, including any attachments.
func splitConversation(messages []ChatMessage) (string, []claudeTurn, []map[string]any) {
	var system []string
	var turns []claudeTurn
	for _, msg := range messages {
		role := strings.ToLower(strings.TrimSpace(msg.Role))
		if role == "system" || role == "developer" {
			if text := strings.TrimSpace(plainBlockText(normalizeMessageParts(msg.Content))); text != "" {
				system = append(system, text)
			}
			continue
		}
		blocks := claudeBlocks(msg.Content)
		if len(blocks) == 0 {
			continue
		}
		if n := len(turns); n > 0 && turns[n-1].Role == role && (role == "user" || role == "assistant") {
			last := &turns[n-1]
			if text, ok := blocks[0]["text"].(string); ok {
				blocks[0] = claudeText("\n\n" + text)
			}
			last.Content = append(last.Content, blocks...)
			continue
		}
		turns = append(turns, claudeTurn{Role: role, Content: blocks})
	}
	var tail []map[string]any
	if n := len(turns); n > 0 && turns[n-1].Role == "user" {
		tail = turns[n-1].Content
		turns = turns[:n-1]
	}
	return strings.Join(system, "\n\n"), turns, tail
}

func replayClaudeTurns(prior []claudeTurn, tail []map[string]any) []map[string]any {
	if len(prior) == 0 {
		return tail
	}
	blocks := []map[string]any{claudeText("Conversation so far:")}
	for _, turn := range prior {
		blocks = append(blocks, claudeText("\n\n"+strings.ToUpper(turn.Role)+":\n"))
		for _, block := range turn.Content {
			if block["type"] == "image" {
				block = claudeText("[previous image omitted]")
			}
			blocks = append(blocks, block)
		}
	}
	if len(tail) > 0 {
		blocks = append(blocks, claudeText("\n\nUSER:\n"))
		blocks = append(blocks, tail...)
	}
	return blocks
}

func conversationPrompt(messages []ChatMessage) (string, string) {
	system, prior, tail := splitConversation(messages)
	return system, plainBlockText(replayClaudeTurns(prior, tail))
}

func plainBlockText(blocks []map[string]any) string {
	var text strings.Builder
	for _, block := range blocks {
		text.WriteString(contentBlockText(block))
	}
	return text.String()
}

func contentBlockText(fields map[string]any) string {
	kind, _ := fields["type"].(string)
	switch kind {
	case "", "text", "input_text", "output_text":
		text, _ := fields["text"].(string)
		return text
	case "image", "image_url", "input_image":
		return "[image attached]"
	default:
		return "[" + kind + " omitted]"
	}
}
