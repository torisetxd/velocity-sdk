package xsearch

import (
	"context"
	"errors"
	"fmt"
)

type Mode string

const (
	Top    Mode = "top"
	Latest Mode = "latest"
	People Mode = "people"
)

type Options struct {
	Mode   Mode   `json:"mode,omitempty"`
	Count  int    `json:"count,omitempty"`
	Cursor string `json:"cursor,omitempty"`
}

func (o *Options) normalize() error {
	if o.Count == 0 {
		o.Count = 5
	}
	if o.Count < 1 || o.Count > 20 {
		return errors.New("xsearch: count must be between 1 and 20")
	}
	if len(o.Cursor) > 2048 {
		return errors.New("xsearch: invalid cursor")
	}
	return nil
}

func (o Options) variables() map[string]any {
	vars := map[string]any{"count": o.Count, "cursor": nil}
	if o.Cursor != "" {
		vars["cursor"] = o.Cursor
	}
	return vars
}

type timelineResult struct {
	Timeline *timeline `json:"timeline"`
}
type timeline struct {
	Instructions []struct {
		Entry   *timelineEntry  `json:"entry"`
		Entries []timelineEntry `json:"entries"`
	} `json:"instructions"`
}
type timelineEntry struct {
	Content struct {
		Cursor string       `json:"cursor_type"`
		Value  string       `json:"value"`
		Item   timelineItem `json:"itemContent"`
		Items  []struct {
			Item struct {
				Content timelineItem `json:"itemContent"`
			}
		} `json:"items"`
	} `json:"content"`
}
type timelineItem struct {
	Tweet    tweetResult `json:"tweet_results"`
	User     userResult  `json:"user_results"`
	Promoted *struct{}   `json:"promoted_metadata"`
}

func (t *timeline) results(o Options) (Results, error) {
	if t == nil || t.Instructions == nil {
		return Results{}, ErrNotFound
	}
	r := Results{Source: "x"}
	seen := make(map[string]bool)
	add := func(item timelineItem) {
		if item.Promoted != nil || len(seen) >= o.Count {
			return
		}
		if o.Mode == People {
			if p, ok := item.User.Result.profile(); ok && !seen[p.ID] {
				r.Profiles = append(r.Profiles, p)
				seen[p.ID] = true
			}
		} else if p, ok := item.Tweet.Result.post(); ok && !seen[p.ID] {
			r.Posts = append(r.Posts, p)
			seen[p.ID] = true
		}
	}
	visit := func(e timelineEntry) {
		if e.Content.Cursor == "Bottom" {
			r.Cursor = e.Content.Value
		}
		add(e.Content.Item)
		for _, m := range e.Content.Items {
			add(m.Item.Content)
		}
	}
	for _, ins := range t.Instructions {
		if ins.Entry != nil {
			visit(*ins.Entry)
		}
		for _, e := range ins.Entries {
			visit(e)
		}
	}
	return r, nil
}

// Timeline reads a profile's posts in one request. X may limit guest timelines
// to a pinned post and a handful of recent posts, without a next cursor.
func (c *Client) Timeline(ctx context.Context, input string, opts Options) (Results, error) {
	name, err := handle(input)
	if err != nil {
		return Results{}, err
	}
	if err := opts.normalize(); err != nil {
		return Results{}, err
	}
	if opts.Mode == "" {
		opts.Mode = Latest
	}
	if opts.Mode != Latest && opts.Mode != Top {
		return Results{}, errors.New("xsearch: timeline mode must be latest or top")
	}
	key := fmt.Sprintf("timeline:%s:%s:%d:%s", name, opts.Mode, opts.Count, opts.Cursor)
	r, err := c.pages.get(ctx, key, c.ttl(), func() (Results, error) {
		vars := opts.variables()
		vars["screenName"] = name
		vars["sortByMostLiked"] = opts.Mode == Top
		data, err := c.query(ctx, timelineQuery, vars)
		if err != nil {
			return Results{}, err
		}
		if data.User.Result == nil {
			return Results{}, ErrNotFound
		}
		return data.User.Result.Originals.Timeline.results(opts)
	})
	return r.clone(), err
}
