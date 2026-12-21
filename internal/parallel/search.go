package parallel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type bearerTransport string

func (key bearerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.Header.Set("Authorization", "Bearer "+string(key))
	return http.DefaultTransport.RoundTrip(req)
}

type Result struct {
	Title    string   `json:"title"`
	URL      string   `json:"url"`
	Date     string   `json:"publish_date"`
	Excerpts []string `json:"excerpts"`
}

func Search(ctx context.Context, key, objective, query string, clean func(string) string) ([]Result, error) {
	result, err := callParallel(ctx, key, objective, query)
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("Parallel search: %w", ctx.Err())
		}
		return nil, errors.New("Parallel search failed; check connectivity, rate limits and any configured API key")
	}
	var data []byte
	if result.StructuredContent != nil && !result.IsError {
		data, err = json.Marshal(result.StructuredContent)
		if err != nil {
			return nil, fmt.Errorf("invalid Parallel search response: %w", err)
		}
	} else if len(result.Content) > 0 {
		if text, ok := result.Content[0].(*mcp.TextContent); ok {
			data = []byte(text.Text)
		}
	}
	if result.IsError {
		if clean == nil {
			return nil, errors.New("Parallel search failed")
		}
		msg := []rune(clean(string(data)))
		return nil, fmt.Errorf("Parallel search: %s", string(msg[:min(500, len(msg))]))
	}
	var response struct {
		Results []Result `json:"results"`
	}
	if json.Unmarshal(data, &response) != nil || response.Results == nil {
		return nil, errors.New("invalid Parallel search response")
	}
	return response.Results, nil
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
	return session.CallTool(ctx, &mcp.CallToolParams{Name: "web_search", Arguments: map[string]any{"objective": objective, "search_queries": []string{query}}})
}
