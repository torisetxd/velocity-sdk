package xsearch

import (
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"

	"golang.org/x/sync/errgroup"
)

const (
	webAssets     = "https://abs.twimg.com/x-web/x-web/"
	profileQuery  = "UserByScreenName"
	timelineQuery = "UserOriginalsTimeline"
	postQuery     = "TweetResultByRestId"
	searchQuery   = "SearchByRawQuery"
)

type webSession struct {
	bearer, guest string
	profile       operation
	routes        map[string]string
	operations    cache[operation]
}

type operation struct {
	id    string
	flags []string
}

var (
	entryScript   = regexp.MustCompile(`entry-client-logged-out-[\w-]+\.js`)
	startupScript = regexp.MustCompile(`assets/startup-\w+\.js`)
	routesScript  = regexp.MustCompile(`assets/startup-dynamic-[\w-]+\.js`)
	appBearer     = regexp.MustCompile(`Bearer (AAAAA[\w%+-]{50,})`)
	lazyImport    = regexp.MustCompile("import\\([`\"']\\./([\\w-]+\\.js)")
	moduleImport  = regexp.MustCompile("from[\"']\\./([\\w-]+\\.js)")
	relayQuery    = regexp.MustCompile("params:\\{id:`([\\w-]+)`,metadata:\\{[^}]*\\},name:`(\\w+)`,operationKind:`query`,text:null,providedVariables:\\{([^}]*)\\}")
	relayFlag     = regexp.MustCompile(`__relay_internal__pv__\w+`)
)

func parseOperation(js []byte, name string) (operation, error) {
	for _, match := range relayQuery.FindAllSubmatch(js, -1) {
		if string(match[2]) == name {
			return operation{string(match[1]), relayFlag.FindAllString(string(match[3]), -1)}, nil
		}
	}
	return operation{}, errWebClient
}

func routeModules(js string) map[string]string {
	modules := make(map[string]string)
	// X declares a component import and a loader import immediately before each route.
	for name, route := range map[string]string{timelineQuery: "/$username/_profile/", searchQuery: "/search"} {
		before, _, ok := strings.Cut(js, "(`"+route+"`)")
		if !ok {
			continue
		}
		imports := lazyImport.FindAllStringSubmatch(before[max(0, len(before)-1024):], -1)
		if len(imports) >= 2 {
			i := len(imports) - 1
			if name == timelineQuery {
				i--
			}
			modules[name] = strings.Clone(imports[i][1])
		}
	}
	if _, after, ok := strings.Cut(js, "tweetResultByRestIdQuery:"); ok {
		if m := lazyImport.FindStringSubmatch(after[:min(len(after), 512)]); m != nil {
			modules[postQuery] = strings.Clone(m[1])
		}
	}
	return modules
}

func (c *Client) asset(ctx context.Context, path string) ([]byte, error) {
	if path == "" {
		return nil, errWebClient
	}
	return c.request(ctx, http.MethodGet, webAssets+path, nil)
}

func (c *Client) bootstrap(ctx context.Context) (*webSession, error) {
	page, err := c.request(ctx, http.MethodGet, "https://x.com/", nil)
	if err != nil {
		return nil, err
	}
	entry, err := c.asset(ctx, string(entryScript.Find(page)))
	if err != nil {
		return nil, err
	}
	session := new(webSession)
	group, ctx := errgroup.WithContext(ctx)
	group.Go(func() error {
		js, err := c.asset(ctx, string(routesScript.Find(entry)))
		if err != nil {
			return err
		}
		session.routes = routeModules(string(js))
		return nil
	})
	group.Go(func() error {
		js, err := c.asset(ctx, string(startupScript.Find(entry)))
		if err != nil {
			return err
		}
		match := appBearer.FindSubmatch(js)
		if match == nil {
			return errWebClient
		}
		session.bearer = string(match[1])
		session.profile, err = parseOperation(js, profileQuery)
		if err != nil || c.signedIn() {
			return err
		}
		raw, err := c.request(ctx, http.MethodPost, "https://api.x.com/1.1/guest/activate.json", session)
		if err != nil {
			return err
		}
		var reply struct {
			Token string `json:"guest_token"`
		}
		if json.Unmarshal(raw, &reply) != nil || reply.Token == "" {
			return errWebClient
		}
		session.guest = reply.Token
		return nil
	})
	if err := group.Wait(); err != nil {
		return nil, err
	}
	return session, nil
}

func (c *Client) operation(ctx context.Context, session *webSession, name string) (operation, error) {
	if name == profileQuery {
		return session.profile, nil
	}
	path := session.routes[name]
	if path == "" {
		return operation{}, errWebClient
	}
	js, err := c.asset(ctx, "assets/"+path)
	if err != nil {
		return operation{}, err
	}
	if op, err := parseOperation(js, name); err == nil {
		return op, nil
	}
	imports := moduleImport.FindAllSubmatch(js, -1)
	if len(imports) == 0 {
		return operation{}, errWebClient
	}
	js, err = c.asset(ctx, "assets/"+string(imports[len(imports)-1][1]))
	if err != nil {
		return operation{}, err
	}
	return parseOperation(js, name)
}
