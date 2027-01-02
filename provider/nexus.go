package provider

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
)

const DefaultNexusURL = "https://api.fireworks.ai/inference/v1/chat/completions"

type nexusProvider struct {
	*openAICompatibleProvider
}

func NewNexusProvider(apiURL, apiKey string, extraBody map[string]any, reasoningField string) (Provider, error) {
	if apiURL == "" {
		apiURL = DefaultNexusURL
	}
	apiKey = strings.TrimSpace(apiKey)
	if apiKey == "" && apiURL == DefaultNexusURL {
		apiKey = strings.TrimSpace(os.Getenv("FIREWORKS_API_KEY"))
	}
	if apiKey == "" {
		return nil, fmt.Errorf("Fireworks Nexus API key is required")
	}
	if reasoningField == "" {
		reasoningField = "reasoning_content"
	}
	return &nexusProvider{NewOpenAICompatibleProvider(apiURL, apiKey, extraBody, reasoningField)}, nil
}

type nexusPage struct {
	Data []struct {
		ID              string
		Name            string
		Usage           string `json:"usage_identifier"`
		UsageIdentifier string
		Aliases         []string
		Context         int `json:"context_length"`
		ContextLength   int
	} `json:"data"`
	Next          string `json:"next_page_token"`
	NextPageToken string
}

func (p *nexusProvider) FetchModels(ctx context.Context) ([]ModelInfo, error) {
	base := strings.TrimSuffix(p.apiURL, "/chat/completions")
	endpoint := strings.TrimSuffix(strings.TrimSuffix(base, "/v1"), "/inference") + "/v1/serverless/models?use_cases=coding"
	models := []ModelInfo{{ID: "auto", Name: "Nexus Auto"}}
	seen := map[string]bool{"auto": true}
	token := ""
	for {
		page, err := p.fetchNexusPage(ctx, endpoint, token)
		if err != nil {
			return nil, err
		}
		for _, row := range page.Data {
			ids := []string{cmp.Or(row.Name, row.ID), cmp.Or(row.UsageIdentifier, row.Usage)}
			for _, id := range append(ids, row.Aliases...) {
				id = strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(id), "accounts/fireworks/models/"), "accounts/fireworks/routers/")
				if id == "" || seen[id] {
					continue
				}
				seen[id] = true
				models = append(models, ModelInfo{ID: id, ContextLength: max(row.Context, row.ContextLength)})
			}
		}
		token = cmp.Or(page.NextPageToken, page.Next)
		if token == "" {
			return models, nil
		}
	}
}

func (p *nexusProvider) fetchNexusPage(ctx context.Context, endpoint, token string) (nexusPage, error) {
	var page nexusPage
	if token != "" {
		endpoint += "&pageToken=" + url.QueryEscape(token)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return page, err
	}
	req.Header.Set("Authorization", "Bearer "+p.apiKey)
	resp, err := p.httpClient.Do(req)
	if err != nil {
		return page, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return page, fmt.Errorf("Fireworks Nexus model catalog: %s", resp.Status)
	}
	err = json.NewDecoder(resp.Body).Decode(&page)
	return page, err
}
