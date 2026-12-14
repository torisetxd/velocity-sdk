package provider

import "encoding/json"

// Leave room for tool output and text under Claude's request-size limit.
func claudeImagesFit(records []claudeTranscriptRecord, tail []map[string]any) bool {
	count, size := 0, 0
	var add func([]map[string]any)
	add = func(blocks []map[string]any) {
		for _, b := range blocks {
			switch b["type"] {
			case "image":
				count++
				source, _ := b["source"].(map[string]any)
				data, _ := source["data"].(string)
				size += len(data)
			case "tool_result":
				add(normalizeMessageParts(b["content"]))
			}
		}
	}
	add(tail)
	for _, record := range records {
		if record.Type != "user" {
			continue
		}
		var msg claudeTurn
		if json.Unmarshal(record.Message, &msg) == nil {
			add(msg.Content)
		}
	}
	return count <= 100 && size <= 24<<20
}
