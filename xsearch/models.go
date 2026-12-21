package xsearch

import (
	"slices"
	"strconv"
	"strings"
	"time"
)

type Profile struct {
	ID        string    `json:"id"`
	Handle    string    `json:"handle"`
	Name      string    `json:"name"`
	URL       string    `json:"url"`
	Bio       string    `json:"bio,omitempty"`
	Location  string    `json:"location,omitempty"`
	Website   string    `json:"website,omitempty"`
	AvatarURL string    `json:"avatar_url,omitempty"`
	BannerURL string    `json:"banner_url,omitempty"`
	JoinedAt  time.Time `json:"joined_at,omitzero"`
	Followers int64     `json:"followers"`
	Following int64     `json:"following"`
	Posts     int64     `json:"posts"`
	Verified  bool      `json:"verified"`
	Protected bool      `json:"protected"`
}

type Media struct {
	Type string `json:"type"`
	URL  string `json:"url"`
	Alt  string `json:"alt,omitempty"`
}

type Post struct {
	ID        string    `json:"id"`
	URL       string    `json:"url"`
	Author    Profile   `json:"author"`
	Text      string    `json:"text"`
	Language  string    `json:"language,omitempty"`
	CreatedAt time.Time `json:"created_at,omitzero"`
	Likes     int64     `json:"likes"`
	Reposts   int64     `json:"reposts"`
	Replies   int64     `json:"replies"`
	Quotes    int64     `json:"quotes"`
	Bookmarks int64     `json:"bookmarks"`
	Views     int64     `json:"views,omitempty"`
	ReplyToID string    `json:"reply_to_id,omitempty"`
	QuoteID   string    `json:"quote_id,omitempty"`
	RepostID  string    `json:"repost_id,omitempty"`
	Media     []Media   `json:"media,omitempty"`
}

type Results struct {
	Source   string    `json:"source"`
	Posts    []Post    `json:"posts,omitempty"`
	Profiles []Profile `json:"profiles,omitempty"`
	Cursor   string    `json:"cursor,omitempty"`
}

func (r Results) clone() Results {
	r.Profiles = slices.Clone(r.Profiles)
	r.Posts = slices.Clone(r.Posts)
	for i := range r.Posts {
		r.Posts[i].Media = slices.Clone(r.Posts[i].Media)
	}
	return r
}

type image struct {
	URL string `json:"image_url"`
}
type link struct {
	URL      string `json:"url"`
	Expanded string `json:"expanded_url"`
}
type links struct {
	URLs []link `json:"urls"`
}

func expand(text string, urls []link) string {
	for _, u := range urls {
		if u.URL != "" && u.Expanded != "" {
			text = strings.ReplaceAll(text, u.URL, u.Expanded)
		}
	}
	return text
}

type user struct {
	ID   string `json:"rest_id"`
	Core struct {
		Name   string `json:"name"`
		Handle string `json:"screen_name"`
		Joined int64  `json:"created_at_ms"`
	} `json:"core"`
	Bio struct {
		Description string                           `json:"description"`
		Entities    struct{ Description, URL links } `json:"entities"`
	} `json:"profile_bio"`
	Location     struct{ Location string }            `json:"location"`
	Avatar       image                                `json:"avatar"`
	Banner       image                                `json:"banner"`
	Counts       struct{ Followers, Following int64 } `json:"relationship_counts"`
	Posts        struct{ Tweets int64 }               `json:"tweet_counts"`
	Verification struct {
		Verified bool `json:"is_blue_verified"`
	} `json:"verification"`
	Privacy   struct{ Protected bool } `json:"privacy"`
	Originals timelineResult           `json:"profile_user_originals_timeline"`
}

func (u *user) profile() (Profile, bool) {
	if u == nil || u.ID == "" || !handlePattern.MatchString(u.Core.Handle) {
		return Profile{}, false
	}
	p := Profile{ID: u.ID, Handle: u.Core.Handle, Name: u.Core.Name, URL: "https://x.com/" + u.Core.Handle,
		Bio: expand(u.Bio.Description, u.Bio.Entities.Description.URLs), Location: u.Location.Location,
		AvatarURL: u.Avatar.URL, BannerURL: u.Banner.URL, Followers: u.Counts.Followers, Following: u.Counts.Following,
		Posts: u.Posts.Tweets, Verified: u.Verification.Verified, Protected: u.Privacy.Protected}
	if urls := u.Bio.Entities.URL.URLs; len(urls) > 0 {
		p.Website = urls[0].Expanded
	}
	if u.Core.Joined > 0 {
		p.JoinedAt = time.UnixMilli(u.Core.Joined).UTC()
	}
	return p, true
}

type ref struct {
	ID string `json:"rest_id"`
}
type userResult struct {
	Result *user `json:"result"`
}
type tweetResult struct {
	Result *tweet `json:"result"`
}

type tweet struct {
	ID    string `json:"rest_id"`
	Tweet *tweet `json:"tweet"`
	Core  struct {
		User userResult `json:"user_results"`
	} `json:"core"`
	Details struct {
		Text    string `json:"full_text"`
		Created int64  `json:"created_at_ms"`
	} `json:"details"`
	URLs []link `json:"url_entities"`
	Note struct {
		Results struct {
			Result struct {
				Text     string
				Entities links `json:"entity_set"`
			} `json:"result"`
		} `json:"note_tweet_results"`
	} `json:"note_tweet"`
	Legacy struct {
		Lang   string
		Repost ref `json:"retweeted_status_results"`
	} `json:"legacy"`
	Quote  ref `json:"quoted_tweet_results"`
	Reply  ref `json:"reply_to_results"`
	Counts struct {
		Likes     int64 `json:"favorite_count"`
		Reposts   int64 `json:"retweet_count"`
		Replies   int64 `json:"reply_count"`
		Quotes    int64 `json:"quote_count"`
		Bookmarks int64 `json:"bookmark_count"`
	} `json:"counts"`
	Views struct{ Count string } `json:"views"`
	Media []struct {
		Type string
		URL  string `json:"media_url_https"`
		Alt  string `json:"ext_alt_text"`
	} `json:"media_entities2"`
}

func (t *tweet) post() (Post, bool) {
	if t != nil && t.Tweet != nil {
		t = t.Tweet
	}
	if t == nil || t.ID == "" {
		return Post{}, false
	}
	author, ok := t.Core.User.Result.profile()
	if !ok {
		return Post{}, false
	}
	text, urls := t.Details.Text, t.URLs
	if note := t.Note.Results.Result; note.Text != "" {
		text, urls = note.Text, note.Entities.URLs
	}
	p := Post{ID: t.ID, URL: author.URL + "/status/" + t.ID, Author: author, Text: expand(text, urls), Language: t.Legacy.Lang,
		Likes: t.Counts.Likes, Reposts: t.Counts.Reposts, Replies: t.Counts.Replies, Quotes: t.Counts.Quotes, Bookmarks: t.Counts.Bookmarks,
		ReplyToID: t.Reply.ID, QuoteID: t.Quote.ID, RepostID: t.Legacy.Repost.ID}
	if t.Details.Created > 0 {
		p.CreatedAt = time.UnixMilli(t.Details.Created).UTC()
	}
	p.Views, _ = strconv.ParseInt(t.Views.Count, 10, 64)
	for _, m := range t.Media {
		p.Media = append(p.Media, Media{m.Type, m.URL, m.Alt})
	}
	return p, true
}
