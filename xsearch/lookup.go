package xsearch

import (
	"context"
	"errors"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

var (
	handlePattern = regexp.MustCompile(`^[A-Za-z0-9_]{1,15}$`)
	idPattern     = regexp.MustCompile(`^[1-9][0-9]{0,19}$`)
)

func xPath(input string) []string {
	u, err := url.Parse(input)
	if err != nil || u.User != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return nil
	}
	switch strings.ToLower(u.Host) {
	case "x.com", "www.x.com", "mobile.x.com", "twitter.com", "www.twitter.com", "mobile.twitter.com":
		return strings.Split(strings.Trim(u.Path, "/"), "/")
	}
	return nil
}

func handle(input string) (string, error) {
	s := strings.TrimSpace(input)
	if parts := xPath(s); len(parts) == 1 {
		s = parts[0]
	}
	s = strings.TrimPrefix(s, "@")
	if !handlePattern.MatchString(s) {
		return "", errors.New("xsearch: expected an X handle or profile URL")
	}
	return strings.ToLower(s), nil
}

func postID(input string) (string, error) {
	s := strings.TrimSpace(input)
	if parts := xPath(s); len(parts) >= 3 {
		if parts[0] == "i" && parts[1] == "web" {
			parts = parts[1:]
		}
		if len(parts) >= 3 && handlePattern.MatchString(parts[0]) && parts[1] == "status" {
			s = parts[2]
		}
	}
	if !idPattern.MatchString(s) {
		return "", errors.New("xsearch: expected a numeric post ID or X status URL")
	}
	return s, nil
}

// Profile accepts a handle, @handle, or X profile URL.
func (c *Client) Profile(ctx context.Context, input string) (Profile, error) {
	name, err := handle(input)
	if err != nil {
		return Profile{}, err
	}
	return c.profiles.get(ctx, name, c.ttl(), func() (Profile, error) {
		data, err := c.query(ctx, profileQuery, map[string]any{"screenName": name, "withIdentity": true})
		if err != nil {
			return Profile{}, err
		}
		p, ok := data.User.Result.profile()
		if !ok {
			return Profile{}, ErrNotFound
		}
		return p, nil
	})
}

// Post accepts a decimal post ID or an x.com or twitter.com status link.
func (c *Client) Post(ctx context.Context, input string) (Post, error) {
	id, err := postID(input)
	if err != nil {
		return Post{}, err
	}
	p, err := c.posts.get(ctx, id, c.ttl(), func() (Post, error) {
		data, err := c.query(ctx, postQuery, map[string]any{"restId": id, "withFocalTweet": true})
		if err != nil {
			return Post{}, err
		}
		p, ok := data.Tweet.Result.post()
		if !ok {
			return Post{}, ErrNotFound
		}
		return p, nil
	})
	p.Media = slices.Clone(p.Media)
	return p, err
}
