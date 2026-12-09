package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"velocitylabs.cc/sdk/internal/debugtrace"
)

const (
	defaultGeminiInteractionsURL = "https://generativelanguage.googleapis.com/v1beta"
	defaultVertexLocation        = "global"

	// InteractionsThoughtsMetaKey holds the signed thought steps of an assistant
	// turn. Gemini 3+ validates them when the turn is replayed with tool calls.
	InteractionsThoughtsMetaKey = "interactions_thoughts"
	// InteractionsIDMetaKey holds the id of the stored interaction that produced
	// an assistant turn.
	InteractionsIDMetaKey = "interactions_id"
)

// PerUserQuotaModels is the fixed model list of the Google AI Ultra plan; the
// plan exposes no model listing endpoint.
var PerUserQuotaModels = []ModelInfo{
	{ID: "gemini-4-hydrogen", Name: "Gemini 4 Hydrogen", ContextLength: 1048576},
	{ID: "gemini-4-neon", Name: "Gemini 4 Neon", ContextLength: 1048576},
	{ID: "gemini-4-carbon", Name: "Gemini 4 Carbon", ContextLength: 1048576},
	{ID: "gemini-3.5-flash-lite", Name: "Gemini 3.5 Flash-Lite", ContextLength: 1048576},
}

var interactionsFallbackModels = []ModelInfo{
	{ID: "gemini-4-argon", Name: "Gemini 4 Argon", ContextLength: 1048576},
	{ID: "gemini-3.8-flash", Name: "Gemini 3.8 Flash", ContextLength: 1048576},
	{ID: "gemini-3.6-flash", Name: "Gemini 3.6 Flash", ContextLength: 1048576},
	{ID: "gemini-3.1-pro-preview", Name: "Gemini 3.1 Pro Preview", ContextLength: 1048576},
}

// InteractionsConfig configures a provider for Google's Interactions API.
//
// With Project set it targets Vertex AI, authenticating with an OAuth bearer
// token (APIKey or TokenSource). Otherwise it targets the Gemini Developer API
// and APIKey is sent as x-goog-api-key.
type InteractionsConfig struct {
	APIURL      string
	APIKey      string
	Project     string
	Location    string
	ExtraBody   map[string]any
	TokenSource TokenSource
	// PerUserQuota targets the Google AI Ultra plan endpoint
	// (interactions:createPerUserQuota) on the Gemini Developer API host. It
	// authenticates with the TokenSource's OAuth bearer token and runs every
	// interaction stateless (store=false).
	PerUserQuota bool
	// UserAgent identifies the app to Google, as "<app>/<version>".
	UserAgent string
}

type interactionsProvider struct {
	httpClient   *http.Client
	baseURL      string
	createURL    string
	itemBase     string
	vertex       bool
	perUserQuota bool
	userAgent    string
	apiKey       string
	tokenSource  TokenSource
	extraBody    map[string]any
}

func NewInteractionsProvider(cfg InteractionsConfig) *interactionsProvider {
	p := &interactionsProvider{
		httpClient:  defaultHTTPClient(),
		apiKey:      strings.TrimSpace(cfg.APIKey),
		tokenSource: cfg.TokenSource,
		extraBody:   CopyMapAny(cfg.ExtraBody),
	}

	base := strings.TrimRight(strings.TrimSpace(cfg.APIURL), "/")
	base = strings.TrimSuffix(base, "/interactions")
	project := strings.TrimSpace(cfg.Project)

	if project == "" {
		if base == "" {
			base = defaultGeminiInteractionsURL
		}
		p.baseURL = base
		p.createURL = base + "/interactions"
		p.itemBase = p.createURL
		if cfg.PerUserQuota {
			p.perUserQuota = true
			p.userAgent = strings.TrimSpace(cfg.UserAgent)
			p.createURL = base + "/interactions:createPerUserQuota"
			p.extraBody = MergeMaps(p.extraBody, map[string]any{"store": false, "background": false})
		}
		return p
	}

	location := strings.TrimSpace(cfg.Location)
	if location == "" {
		location = defaultVertexLocation
	}
	if base == "" {
		host := location + "-aiplatform.googleapis.com"
		if location == defaultVertexLocation {
			host = "aiplatform.googleapis.com"
		}
		base = "https://" + host + "/v1beta1"
	}
	p.vertex = true
	p.baseURL = base
	p.createURL = fmt.Sprintf("%s/projects/%s/locations/%s/interactions", base, url.PathEscape(project), url.PathEscape(location))
	p.itemBase = p.createURL
	return p
}

func (p *interactionsProvider) Capabilities() Capabilities {
	return Capabilities{
		SupportsReasoning:        true,
		SupportsReasoningDetails: false,
		SupportsImages:           true,
		SupportsToolCalls:        true,
	}
}

func (p *interactionsProvider) interactionURL(id string) string {
	return p.itemBase + "/" + url.PathEscape(id)
}

func (p *interactionsProvider) setAuth(ctx context.Context, req *http.Request) error {
	token := p.apiKey
	if p.tokenSource != nil {
		fresh, err := p.tokenSource(ctx)
		if err != nil {
			return err
		}
		token = fresh
	}
	if token == "" {
		return nil
	}
	if p.vertex || p.perUserQuota {
		req.Header.Set("Authorization", "Bearer "+token)
	} else {
		req.Header.Set("x-goog-api-key", token)
	}
	return nil
}

func (p *interactionsProvider) StreamChat(ctx context.Context, req ChatRequest) (ChatStream, error) {
	payload, err := buildInteractionsPayload(req, p.extraBody)
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}

	background, _ := payload["background"].(bool)
	input, _ := payload["input"].([]map[string]any)
	s := newInteractionsStream(ctx, p, background, len(input))
	if err := s.open(http.MethodPost, p.createURL, body); err != nil {
		return nil, err
	}
	return s, nil
}

// BuildInteractionsBody builds the create-interaction payload. Provider and
// request extra bodies are deep-merged over it, so generation_config,
// background, store and the like can be set from configuration.
//
// Interactions run in the background by default, with the stream attached to
// it. A foreground interaction is cancelled by the server as soon as its
// connection drops, while a background one keeps running and can be resumed.
// Background execution also unlocks output above 64K tokens ("long decode") and
// requires a stored interaction, which is the API default anyway. Setting
// store to false (or background to false) opts out.
func BuildInteractionsBody(req ChatRequest, providerExtra map[string]any) ([]byte, error) {
	payload, err := buildInteractionsPayload(req, providerExtra)
	if err != nil {
		return nil, err
	}
	return json.Marshal(payload)
}

func buildInteractionsPayload(req ChatRequest, providerExtra map[string]any) (map[string]any, error) {
	system, input := convertMessagesToInteractionsInput(req.Messages)
	if len(input) == 0 {
		return nil, fmt.Errorf("interactions request has no input")
	}

	body := map[string]any{
		"model":  req.Model,
		"input":  input,
		"stream": true,
		"generation_config": map[string]any{
			"thinking_summaries": "auto",
		},
	}
	if system != "" {
		body["system_instruction"] = system
	}
	if tools := convertToolsToInteractions(req.Tools); len(tools) > 0 {
		body["tools"] = tools
	}
	if choice := interactionsToolChoice(req.ToolChoice); choice != "" {
		body["generation_config"].(map[string]any)["tool_choice"] = choice
	}

	body = MergeMaps(body, MergeMaps(providerExtra, req.ExtraBody))
	body["model"] = req.Model
	body["input"] = input
	body["stream"] = true

	if _, set := body["background"]; !set {
		if store, _ := body["store"].(bool); store || body["store"] == nil {
			body["background"] = true
		}
	}
	if background, _ := body["background"].(bool); background {
		if _, set := body["store"]; !set {
			body["store"] = true
		}
	}
	return body, nil
}

func interactionsToolChoice(choice string) string {
	switch strings.ToLower(strings.TrimSpace(choice)) {
	case "auto":
		return "auto"
	case "none":
		return "none"
	case "required", "any":
		return "any"
	}
	return ""
}

func convertToolsToInteractions(tools []ToolDef) []map[string]any {
	out := make([]map[string]any, 0, len(tools))
	for _, tool := range tools {
		if tool.Function.Name == "" {
			continue
		}
		decl := map[string]any{
			"type": "function",
			"name": tool.Function.Name,
		}
		if tool.Function.Description != "" {
			decl["description"] = tool.Function.Description
		}
		if tool.Function.Parameters != nil {
			decl["parameters"] = tool.Function.Parameters
		}
		out = append(out, decl)
	}
	return out
}

// open issues a create (POST) or resume (GET) request and attaches the
// response to the stream. Failures are classified so the agent loop can retry.
func (s *interactionsStream) open(method, target string, body []byte) error {
	connCtx, cancel := context.WithCancel(s.ctx)

	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	httpReq, err := http.NewRequestWithContext(connCtx, method, target, reader)
	if err != nil {
		cancel()
		return err
	}
	httpReq.Header.Set("Accept", "text/event-stream")
	if s.p.userAgent != "" {
		httpReq.Header.Set("User-Agent", s.p.userAgent)
	}
	if body != nil {
		httpReq.Header.Set("Content-Type", "application/json")
	}
	if err := s.p.setAuth(s.ctx, httpReq); err != nil {
		cancel()
		return err
	}

	debugtrace.Log("provider.request", map[string]any{
		"protocol":    "interactions",
		"stream_id":   s.streamID,
		"method":      method,
		"body_bytes":  len(body),
		"body_sha256": debugtrace.Digest(string(body)),
	})

	resp, err := s.p.httpClient.Do(httpReq)
	if err != nil {
		cancel()
		return err
	}
	debugtrace.Log("provider.response", map[string]any{
		"protocol":  "interactions",
		"stream_id": s.streamID,
		"status":    resp.StatusCode,
	})

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		defer cancel()
		defer resp.Body.Close()
		rawBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		return classifyInteractionsHTTPError(resp, body, rawBody, s.p.perUserQuota)
	}

	idle := interactionsIdleTimeout
	if s.background {
		idle = interactionsBackgroundIdleTimeout
	}
	s.attach(resp.Body, cancel, idle)
	return nil
}

func classifyInteractionsHTTPError(resp *http.Response, requestBody, rawBody []byte, perUserQuota bool) error {
	message := strings.TrimSpace(string(rawBody))
	if perUserQuota {
		if err := classifyPerUserQuotaError(resp, message); err != nil {
			return err
		}
	}
	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		retryAfter := 0
		if ra := resp.Header.Get("Retry-After"); ra != "" {
			fmt.Sscanf(ra, "%d", &retryAfter)
		}
		return &RateLimitError{
			StatusCode: resp.StatusCode,
			RetryAfter: retryAfter,
			Message:    fmt.Sprintf("rate limit exceeded (429): %s", message),
		}
	case resp.StatusCode >= 500:
		return &ServerError{
			StatusCode: resp.StatusCode,
			Message:    fmt.Sprintf("server error (%d): %s", resp.StatusCode, message),
		}
	}
	return formatStreamError(resp.Status, requestBody, rawBody)
}

func (p *interactionsProvider) getJSON(ctx context.Context, target string, out any) error {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	if p.userAgent != "" {
		req.Header.Set("User-Agent", p.userAgent)
	}
	if err := p.setAuth(ctx, req); err != nil {
		return err
	}
	resp, err := p.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 256<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return classifyInteractionsHTTPError(resp, nil, raw, p.perUserQuota)
	}
	return json.Unmarshal(raw, out)
}

func (p *interactionsProvider) FetchModels(ctx context.Context) ([]ModelInfo, error) {
	var models []ModelInfo
	var err error
	if p.perUserQuota {
		return copyModelInfos(PerUserQuotaModels), nil
	}
	if p.vertex {
		models, err = p.fetchVertexModels(ctx)
	} else {
		models, err = p.fetchGeminiModels(ctx)
	}
	if err != nil || len(models) == 0 {
		return copyModelInfos(interactionsFallbackModels), nil
	}
	return models, nil
}

func (p *interactionsProvider) fetchGeminiModels(ctx context.Context) ([]ModelInfo, error) {
	var listing struct {
		Models []struct {
			Name             string   `json:"name"`
			DisplayName      string   `json:"displayName"`
			Description      string   `json:"description"`
			InputTokenLimit  int      `json:"inputTokenLimit"`
			SupportedMethods []string `json:"supportedGenerationMethods"`
		} `json:"models"`
	}
	if err := p.getJSON(ctx, p.baseURL+"/models?pageSize=1000", &listing); err != nil {
		return nil, err
	}
	models := make([]ModelInfo, 0, len(listing.Models))
	for _, m := range listing.Models {
		id := strings.TrimPrefix(m.Name, "models/")
		if !interactionsSupportsModel(id) {
			continue
		}
		models = append(models, ModelInfo{ID: id, Name: m.DisplayName, Description: m.Description, ContextLength: m.InputTokenLimit})
	}
	return models, nil
}

func (p *interactionsProvider) fetchVertexModels(ctx context.Context) ([]ModelInfo, error) {
	seen := map[string]bool{}
	var models []ModelInfo
	pageToken := ""
	for page := 0; page < 10; page++ {
		var listing struct {
			PublisherModels []struct {
				Name string `json:"name"`
			} `json:"publisherModels"`
			NextPageToken string `json:"nextPageToken"`
		}
		target := p.baseURL + "/publishers/google/models?pageSize=300"
		if pageToken != "" {
			target += "&pageToken=" + url.QueryEscape(pageToken)
		}
		if err := p.getJSON(ctx, target, &listing); err != nil {
			return nil, err
		}
		for _, m := range listing.PublisherModels {
			id := m.Name[strings.LastIndex(m.Name, "/")+1:]
			if !interactionsSupportsModel(id) || seen[id] {
				continue
			}
			seen[id] = true
			models = append(models, ModelInfo{ID: id})
		}
		if pageToken = listing.NextPageToken; pageToken == "" {
			break
		}
	}
	return models, nil
}

// interactionsSupportsModel reports whether id is a Gemini 3+ text model, the
// generations the Interactions API serves.
func interactionsSupportsModel(id string) bool {
	rest, ok := strings.CutPrefix(id, "gemini-")
	if !ok {
		return false
	}
	for _, other := range []string{"image", "transcribe", "live", "tts", "embedding", "translate"} {
		if strings.Contains(rest, other) {
			return false
		}
	}
	major, _, _ := strings.Cut(rest, ".")
	major, _, _ = strings.Cut(major, "-")
	n, err := strconv.Atoi(major)
	return err == nil && n >= 3
}
