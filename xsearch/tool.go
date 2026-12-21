package xsearch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	vcontext "velocitylabs.cc/sdk/context"
	"velocitylabs.cc/sdk/provider"
)

const ToolName = "x_search"

var guestClient Client

type ToolOptions struct {
	Client      *Client
	TokenBudget int
	Censor      func(string) string
}

// ToolDef returns a function-tool definition for Execute.
func ToolDef() provider.ToolDef {
	return provider.ToolDef{Type: "function", Function: provider.FunctionDef{
		Name: ToolName, Description: "Search X (Twitter) for posts or people, look up a profile, read a profile timeline, or fetch a post. Signed-out keyword search uses a public web index, not a live feed.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"action": map[string]any{"type": "string", "enum": []string{"search", "profile", "timeline", "post"}, "description": "Defaults to search."},
				"query":  map[string]any{"type": "string", "description": "Search terms, a handle or profile URL for profile/timeline, or a post ID or status URL for post."},
				"mode":   map[string]any{"type": "string", "enum": []string{"top", "latest", "people"}, "description": "Search defaults to top. Timeline defaults to latest; people is for search only."},
				"count":  map[string]any{"type": "integer", "minimum": 1, "maximum": 20, "description": "Default 5. Indexed search returns at most 10."},
				"cursor": map[string]any{"type": "string", "description": "Next cursor from the same search or timeline, if available."},
			}, "required": []string{"query"},
		},
	}}
}

// Execute runs x_search. With no client it reuses a signed-out guest client.
func Execute(ctx context.Context, arguments string, opts ToolOptions) string {
	var args struct {
		Action string `json:"action"`
		Query  string `json:"query"`
		Options
	}
	if err := json.Unmarshal([]byte(arguments), &args); err != nil {
		return "tool error: " + err.Error()
	}
	c := opts.Client
	if c == nil {
		c = &guestClient
	}
	var r Results
	var err error
	switch args.Action {
	case "", "search":
		r, err = c.Search(ctx, args.Query, args.Options)
	case "timeline":
		r, err = c.Timeline(ctx, args.Query, args.Options)
	case "profile":
		var p Profile
		p, err = c.Profile(ctx, args.Query)
		r.Profiles = []Profile{p}
	case "post":
		var p Post
		p, err = c.Post(ctx, args.Query)
		r.Posts = []Post{p}
	default:
		err = errors.New("unknown x_search action")
	}
	if err != nil {
		return "tool error: " + err.Error()
	}
	text := r.text()
	if opts.Censor != nil {
		text = opts.Censor(text)
	}
	budget := opts.TokenBudget
	if budget <= 0 {
		budget = vcontext.DefaultModelTokenBudget
	}
	if len(text) > min(budget, vcontext.MaxModelTokenBudget) {
		text, _ = vcontext.TruncateText(text, budget)
	}
	return text
}

func (r Results) text() string {
	var b strings.Builder
	if r.Source == "parallel+x" {
		b.WriteString("Indexed results (Parallel), fetched from X. Coverage and recency are limited.\n\n")
	}
	if len(r.Profiles)+len(r.Posts) == 0 {
		b.WriteString("No results.\n")
	}
	for _, p := range r.Profiles {
		fmt.Fprintf(&b, "%s (@%s) · %s\n%d followers · %d following · %d posts", p.Name, p.Handle, p.URL, p.Followers, p.Following, p.Posts)
		if p.Verified {
			b.WriteString(" · verified")
		}
		if p.Protected {
			b.WriteString(" · protected")
		}
		if !p.JoinedAt.IsZero() {
			fmt.Fprintf(&b, " · joined %s", p.JoinedAt.Format(time.DateOnly))
		}
		for _, detail := range []string{p.Bio, p.Location, p.Website} {
			if detail != "" {
				fmt.Fprintf(&b, "\n%s", detail)
			}
		}
		b.WriteString("\n\n")
	}
	for _, p := range r.Posts {
		fmt.Fprintf(&b, "%s (@%s) · %s\n%s\n%s\n%d likes · %d replies · %d reposts · %d quotes", p.Author.Name, p.Author.Handle, p.CreatedAt.Format(time.RFC3339), p.URL, p.Text, p.Likes, p.Replies, p.Reposts, p.Quotes)
		if p.Views > 0 {
			fmt.Fprintf(&b, " · %d views", p.Views)
		}
		if p.ReplyToID != "" {
			fmt.Fprintf(&b, "\nReply to: %s", p.ReplyToID)
		}
		if p.QuoteID != "" {
			fmt.Fprintf(&b, "\nQuotes: %s", p.QuoteID)
		}
		if p.RepostID != "" {
			fmt.Fprintf(&b, "\nRepost of: %s", p.RepostID)
		}
		for _, m := range p.Media {
			fmt.Fprintf(&b, "\n%s: %s %s", m.Type, m.URL, m.Alt)
		}
		b.WriteString("\n\n")
	}
	if r.Cursor != "" {
		fmt.Fprintf(&b, "Next cursor: %s", r.Cursor)
	}
	return strings.TrimSpace(b.String())
}
