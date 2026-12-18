// Package websearch searches the web through Parallel's hosted MCP service.
package websearch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	vcontext "velocitylabs.cc/sdk/context"
)

type Options struct {
	// Leave APIKey empty for free, rate-limited searches.
	APIKey string
	// Count defaults to five and accepts values from one to ten.
	Count int
	// Freshness prefers sources from the past day, week, month or year.
	Freshness   string
	TokenBudget int
	Censor      func(string) string
}

type bearerTransport string

func (key bearerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.Header.Set("Authorization", "Bearer "+string(key))
	return http.DefaultTransport.RoundTrip(req)
}

// Search returns numbered results with URLs, publication dates and excerpts.
func Search(ctx context.Context, query string, opts Options) (string, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return "", errors.New("query is required")
	}
	objective := query
	periods := map[string]string{"pd": "day", "pw": "week", "pm": "month", "py": "year"}
	period := strings.ToLower(strings.TrimSpace(opts.Freshness))
	if alias := periods[period]; alias != "" {
		period = alias
	}
	switch period {
	case "day", "week", "month", "year":
		objective += "\nPrefer sources published in the past " + period + "."
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	key := strings.TrimSpace(opts.APIKey)
	result, err := callParallel(ctx, key, objective, query)
	if err != nil {
		if ctx.Err() != nil {
			return "", fmt.Errorf("Parallel search: %w", ctx.Err())
		}
		return "", errors.New("Parallel search failed; check connectivity, rate limits and any configured API key")
	}
	clean := func(text string) string {
		if key != "" {
			text = strings.ReplaceAll(text, key, "[redacted]")
		}
		if opts.Censor != nil {
			text = opts.Censor(text)
		}
		return text
	}
	var data []byte
	if result.StructuredContent != nil && !result.IsError {
		data, err = json.Marshal(result.StructuredContent)
		if err != nil {
			return "", fmt.Errorf("invalid Parallel search response: %w", err)
		}
	} else if len(result.Content) > 0 {
		if text, ok := result.Content[0].(*mcp.TextContent); ok {
			data = []byte(text.Text)
		}
	}
	if result.IsError {
		msg := []rune(clean(string(data)))
		return "", fmt.Errorf("Parallel search: %s", string(msg[:min(500, len(msg))]))
	}
	count := opts.Count
	if count <= 0 || count > 10 {
		count = 5
	}
	budget := opts.TokenBudget
	if budget <= 0 {
		budget = vcontext.DefaultModelTokenBudget
	}
	var response struct {
		Results []struct {
			Title    string   `json:"title"`
			URL      string   `json:"url"`
			Date     string   `json:"publish_date"`
			Excerpts []string `json:"excerpts"`
		} `json:"results"`
	}
	if json.Unmarshal(data, &response) != nil || response.Results == nil {
		return "", errors.New("invalid Parallel search response")
	}
	if len(response.Results) == 0 {
		return "No search results found.", nil
	}
	results := response.Results[:min(count, len(response.Results))]
	var b strings.Builder
	for i, r := range results {
		fmt.Fprintf(&b, "%d. %s\n   URL: %s\n", i+1, r.Title, r.URL)
		if r.Date != "" {
			fmt.Fprintf(&b, "   Published: %s\n", r.Date)
		}
		excerpt, _ := vcontext.TruncateText(strings.Join(r.Excerpts, "\n...\n"), max(1, budget/len(results)))
		b.WriteString(excerpt + "\n\n")
	}
	return clean(strings.TrimSpace(b.String())), nil
}

func callParallel(ctx context.Context, key, objective, query string) (*mcp.CallToolResult, error) {
	httpClient := &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if key != "" {
		httpClient.Transport = bearerTransport(key)
	}
	transport := &mcp.StreamableClientTransport{
		Endpoint: "https://mcp.parallel.ai/mcp", HTTPClient: httpClient, MaxRetries: -1, DisableStandaloneSSE: true,
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "velocity-sdk", Version: "1"}, nil)
	session, err := client.Connect(ctx, transport, nil)
	if err != nil {
		return nil, err
	}
	defer session.Close()
	return session.CallTool(ctx, &mcp.CallToolParams{Name: ToolName, Arguments: map[string]any{"objective": objective, "search_queries": []string{query}}})
}
