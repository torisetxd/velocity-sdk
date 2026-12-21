package xsearch

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/sync/errgroup"
	"velocitylabs.cc/sdk/internal/parallel"
)

// Search uses X search when signed in. For guests, a lone from:handle or a
// People query for @handle goes directly to X. Other queries use Parallel to
// discover public X URLs, then load the actual posts or profiles from X.
func (c *Client) Search(ctx context.Context, query string, opts Options) (Results, error) {
	query = strings.TrimSpace(query)
	if query == "" || utf8.RuneCountInString(query) > 512 {
		return Results{}, errors.New("xsearch: query must be 1 to 512 characters")
	}
	if err := opts.normalize(); err != nil {
		return Results{}, err
	}
	if !c.signedIn() {
		if name, ok := strings.CutPrefix(query, "from:"); ok && opts.Mode != People && handlePattern.MatchString(name) {
			return c.Timeline(ctx, name, opts)
		}
		if name, ok := strings.CutPrefix(query, "@"); ok && opts.Mode == People && handlePattern.MatchString(name) {
			p, err := c.Profile(ctx, name)
			if err != nil {
				return Results{}, err
			}
			return Results{Source: "x", Profiles: []Profile{p}}, nil
		}
		if c.DisableIndex || opts.Cursor != "" {
			return Results{}, ErrAuthRequired
		}
	}
	if opts.Mode == "" {
		opts.Mode = Top
	}
	product := map[Mode]string{Top: "Top", Latest: "Latest", People: "People"}[opts.Mode]
	if product == "" {
		return Results{}, errors.New("xsearch: mode must be top, latest or people")
	}
	key := fmt.Sprintf("search:%s:%d:%q:%s", opts.Mode, opts.Count, opts.Cursor, query)
	r, err := c.pages.get(ctx, key, c.ttl(), func() (Results, error) {
		if !c.signedIn() {
			return c.indexed(ctx, query, opts)
		}
		vars := opts.variables()
		vars["rawQuery"] = query
		vars["product"] = product
		vars["querySource"] = "typed_query"
		vars["withMediaGridTweet"] = false
		data, err := c.query(ctx, searchQuery, vars)
		if err != nil {
			return Results{}, err
		}
		return data.Search.Results.Timeline.results(opts)
	})
	return r.clone(), err
}

func (c *Client) indexed(ctx context.Context, query string, opts Options) (Results, error) {
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	op := postQuery
	objective := "Find public X posts on " + query + ". Return only x.com URLs containing /status/."
	if opts.Mode == People {
		op = profileQuery
		objective = "Find public X account profiles for " + query + ". Return only x.com account profile URLs, not post links."
	} else if opts.Mode == Latest {
		objective += " Prefer the most recently published posts."
	}
	var hits []parallel.Result
	init, work := errgroup.WithContext(ctx)
	init.Go(func() error { _, _, err := c.prepare(work, op); return err })
	init.Go(func() error {
		var err error
		hits, err = parallel.Search(work, "", objective, "site:x.com "+query, nil)
		return err
	})
	if err := init.Wait(); err != nil {
		return Results{}, err
	}

	parse := postID
	if opts.Mode == People {
		parse = handle
	}
	var ids []string
	for _, hit := range hits {
		if xPath(hit.URL) == nil {
			continue
		}
		id, err := parse(hit.URL)
		if err != nil || slices.Contains(ids, id) {
			continue
		}
		ids = append(ids, id)
		if len(ids) >= min(opts.Count, 10) {
			break
		}
	}
	out := Results{Source: "parallel+x"}
	if opts.Mode == People {
		profiles, err := loadHits(ctx, ids, c.Profile)
		if err != nil {
			return Results{}, err
		}
		out.Profiles = profiles
	} else {
		posts, err := loadHits(ctx, ids, c.Post)
		if err != nil {
			return Results{}, err
		}
		if opts.Mode == Latest {
			slices.SortStableFunc(posts, func(a, b Post) int { return b.CreatedAt.Compare(a.CreatedAt) })
		}
		out.Posts = posts
	}
	return out, nil
}

func loadHits[T any](ctx context.Context, ids []string, lookup func(context.Context, string) (T, error)) ([]T, error) {
	results := make([]T, len(ids))
	missing := make([]bool, len(ids))
	group, work := errgroup.WithContext(ctx)
	group.SetLimit(5)
	for i, id := range ids {
		group.Go(func() error {
			item, err := lookup(work, id)
			if errors.Is(err, ErrNotFound) {
				missing[i] = true
				return nil
			}
			results[i] = item
			return err
		})
	}
	if err := group.Wait(); err != nil {
		return nil, err
	}
	valid := results[:0]
	for i, v := range results {
		if !missing[i] {
			valid = append(valid, v)
		}
	}
	return valid, nil
}
