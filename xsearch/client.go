// Package xsearch reads profiles, timelines and posts from X's web client.
package xsearch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

var (
	ErrNotFound     = errors.New("xsearch: not found or unavailable")
	ErrRateLimited  = errors.New("xsearch: X rate limit exceeded")
	ErrAuthRequired = errors.New("xsearch: a valid X session is required")
	errWebClient    = errors.New("xsearch: unrecognized X web client")
)

// Client is safe for concurrent use. The zero value uses public guest access.
// Configure it once, before use, and keep a separate client for each session.
type Client struct {
	// HTTPClient is used only for X and its static assets. Redirects and cookie jars are disabled.
	HTTPClient *http.Client
	// AuthToken and CSRFToken are optional caller-supplied auth_token and ct0 cookies.
	AuthToken string `json:"-"`
	CSRFToken string `json:"-"`
	// CacheTTL defaults to 30 seconds. A negative value disables result caching.
	CacheTTL time.Duration
	// DisableIndex prevents signed-out keyword searches from contacting Parallel.
	DisableIndex bool

	sessions cache[*webSession]
	profiles cache[Profile]
	posts    cache[Post]
	pages    cache[Results]
}

type cache[T any] struct {
	mu    sync.Mutex
	items map[string]entry[T]
	group singleflight.Group
}

type entry[T any] struct {
	value   T
	expires time.Time
}

func (c *cache[T]) lookup(key string) (T, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.items[key]
	return e.value, ok && time.Now().Before(e.expires)
}

var errLoadCanceled = errors.New("xsearch: shared request owner canceled")

func (c *cache[T]) get(ctx context.Context, key string, ttl time.Duration, load func() (T, error)) (T, error) {
	var zero T
	fetch := func() (any, error) {
		if v, ok := c.lookup(key); ok {
			return v, nil
		}
		v, err := load()
		if err != nil && ctx.Err() != nil {
			return nil, errLoadCanceled
		}
		if err == nil && ttl > 0 {
			c.store(key, v, ttl)
		}
		return v, err
	}
	for {
		if err := ctx.Err(); err != nil {
			return zero, err
		}
		if v, ok := c.lookup(key); ok {
			return v, nil
		}
		select {
		case <-ctx.Done():
			return zero, ctx.Err()
		case result := <-c.group.DoChan(key, fetch):
			// A shorter-lived caller may have owned the shared HTTP request.
			if result.Err == errLoadCanceled {
				continue
			}
			if result.Err != nil {
				return zero, result.Err
			}
			return result.Val.(T), nil
		}
	}
}

func (c *cache[T]) store(key string, v T, ttl time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.items == nil {
		c.items = make(map[string]entry[T])
	}
	if _, replacing := c.items[key]; !replacing && len(c.items) >= 128 {
		var oldest string
		for k, item := range c.items {
			if oldest == "" || item.expires.Before(c.items[oldest].expires) {
				oldest = k
			}
		}
		delete(c.items, oldest)
	}
	c.items[key] = entry[T]{v, time.Now().Add(ttl)}
}

func (c *Client) ttl() time.Duration {
	if c.CacheTTL == 0 {
		return 30 * time.Second
	}
	return c.CacheTTL
}

func (c *Client) signedIn() bool { return c.AuthToken != "" || c.CSRFToken != "" }

func (c *Client) request(ctx context.Context, method, target string, session *webSession) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, target, nil)
	if err != nil {
		return nil, errWebClient
	}
	if session != nil {
		req.Header.Set("Origin", "https://x.com")
		req.Header.Set("Referer", "https://x.com/")
		req.Header.Set("Authorization", "Bearer "+session.bearer)
		if c.signedIn() {
			for k, v := range map[string]string{"auth_token": c.AuthToken, "ct0": c.CSRFToken} {
				cookie := &http.Cookie{Name: k, Value: v}
				if v == "" || cookie.Valid() != nil {
					return nil, ErrAuthRequired
				}
				req.AddCookie(cookie)
			}
			req.Header.Set("x-csrf-token", c.CSRFToken)
			req.Header.Set("x-twitter-auth-type", "OAuth2Session")
		} else if session.guest != "" {
			req.Header.Set("x-guest-token", session.guest)
		}
	}
	var client http.Client
	if c.HTTPClient != nil {
		client = *c.HTTPClient
	}
	client.Jar = nil
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("xsearch: request to " + req.URL.Host + " failed")
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusTooManyRequests:
		return nil, ErrRateLimited
	case http.StatusUnauthorized, http.StatusForbidden:
		return nil, ErrAuthRequired
	case http.StatusNotFound, http.StatusUnprocessableEntity:
		return nil, errWebClient
	default:
		return nil, fmt.Errorf("xsearch: %s returned HTTP %d", req.URL.Host, resp.StatusCode)
	}
	const maxBody = 4 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxBody {
		return nil, errors.New("xsearch: response too large")
	}
	return body, nil
}

func (c *Client) discardSession(session *webSession) {
	c.sessions.mu.Lock()
	defer c.sessions.mu.Unlock()
	if c.sessions.items["web"].value == session {
		delete(c.sessions.items, "web")
	}
}

func (c *Client) prepare(ctx context.Context, name string) (*webSession, operation, error) {
	// A deployment can retire lazy modules before the cached import map expires.
	cached, _ := c.sessions.lookup("web")
	for {
		session, err := c.sessions.get(ctx, "web", 2*time.Hour, func() (*webSession, error) { return c.bootstrap(ctx) })
		if err != nil {
			return nil, operation{}, err
		}
		op, err := session.operations.get(ctx, name, 2*time.Hour, func() (operation, error) {
			return c.operation(ctx, session, name)
		})
		if err != errWebClient || session != cached {
			return session, op, err
		}
		c.discardSession(session)
		cached = nil
	}
}

type queryData struct {
	User   userResult  `json:"user_result_by_screen_name"`
	Tweet  tweetResult `json:"tweet_result_by_rest_id"`
	Search struct {
		Results timelineResult `json:"search_timeline"`
	} `json:"search_by_raw_query"`
}

func (c *Client) query(ctx context.Context, name string, vars map[string]any) (*queryData, error) {
	session, op, err := c.prepare(ctx, name)
	if err != nil {
		return nil, err
	}
	for _, flag := range op.flags {
		vars[flag] = c.signedIn() && flag == "__relay_internal__pv__xclientsfeaturesappviewerisloggedinrelayprovider"
	}
	data, err := json.Marshal(vars)
	if err != nil {
		return nil, err
	}
	target := "https://api.x.com/graphql/" + op.id + "/" + name + "?variables=" + url.QueryEscape(string(data))
	raw, err := c.request(ctx, http.MethodGet, target, session)
	if err != nil {
		if err == errWebClient || (err == ErrAuthRequired && !c.signedIn()) {
			c.discardSession(session)
		}
		return nil, err
	}
	var response struct {
		Data *queryData `json:"data"`
	}
	if json.Unmarshal(raw, &response) != nil || response.Data == nil {
		return nil, errors.New("xsearch: invalid X response")
	}
	return response.Data, nil
}
