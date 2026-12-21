// Package websearch searches the web through Parallel's hosted MCP service.
package websearch

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	vcontext "velocitylabs.cc/sdk/context"
	"velocitylabs.cc/sdk/internal/parallel"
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
	clean := func(text string) string {
		if key != "" {
			text = strings.ReplaceAll(text, key, "[redacted]")
		}
		if opts.Censor != nil {
			text = opts.Censor(text)
		}
		return text
	}
	hits, err := parallel.Search(ctx, key, objective, query, clean)
	if err != nil {
		return "", err
	}
	count := opts.Count
	if count <= 0 || count > 10 {
		count = 5
	}
	budget := opts.TokenBudget
	if budget <= 0 {
		budget = vcontext.DefaultModelTokenBudget
	}
	if len(hits) == 0 {
		return "No search results found.", nil
	}
	results := hits[:min(count, len(hits))]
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
