package websearch

import (
	"context"
	"encoding/json"

	"velocitylabs.cc/sdk/provider"
)

const ToolName = "web_search"

// ToolDef returns a function-tool definition for Execute.
func ToolDef() provider.ToolDef {
	return provider.ToolDef{Type: "function", Function: provider.FunctionDef{
		Name: ToolName, Description: "Search the web for ranked results with titles, URLs and excerpts.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query":     map[string]any{"type": "string", "description": "The search query."},
				"count":     map[string]any{"type": "integer", "minimum": 1, "maximum": 10},
				"freshness": map[string]any{"type": "string", "description": "Prefer recent sources: day, week, month or year."},
			}, "required": []string{"query"},
		}}}
}

// Execute runs web_search from JSON arguments and returns model-facing text.
func Execute(ctx context.Context, arguments string, opts Options) string {
	var args struct {
		Query     string `json:"query"`
		Count     int    `json:"count"`
		Freshness string `json:"freshness"`
	}
	if err := json.Unmarshal([]byte(arguments), &args); err != nil {
		return "tool error: " + err.Error()
	}
	if args.Count != 0 {
		opts.Count = args.Count
	}
	if args.Freshness != "" {
		opts.Freshness = args.Freshness
	}
	out, err := Search(ctx, args.Query, opts)
	if err != nil {
		return "tool error: " + err.Error()
	}
	return out
}
