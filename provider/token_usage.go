package provider

import "cmp"

const (
	UsageMetadataKey         = "usage"
	ContextTokensMetadataKey = "context_tokens"
)

type TokenUsage struct {
	InputTokens      int `json:"input_tokens,omitempty"`
	OutputTokens     int `json:"output_tokens,omitempty"`
	TotalTokens      int `json:"total_tokens,omitempty"`
	CachedTokens     int `json:"cached_tokens,omitempty"`
	CacheWriteTokens int `json:"cache_write_tokens,omitempty"`
	// ReasoningTokens is included in OutputTokens. Nil means the provider did not report it.
	ReasoningTokens *int `json:"reasoning_tokens,omitempty"`
	// Cost is the provider-reported charge in USD (OpenRouter's usage.cost).
	// Zero means the provider did not report one.
	Cost float64 `json:"cost,omitempty"`
}

type tokenUsageDetails struct {
	ReasoningTokens  *int `json:"reasoning_tokens"`
	CachedTokens     int  `json:"cached_tokens"`
	CacheReadTokens  int  `json:"cache_read_tokens"`
	CacheWriteTokens int  `json:"cache_write_tokens"`
}

type tokenUsagePayload struct {
	OutputTokensDetails      tokenUsageDetails `json:"output_tokens_details"`
	CompletionTokensDetails  tokenUsageDetails `json:"completion_tokens_details"`
	ReasoningTokens          *int              `json:"reasoning_tokens"`
	ReasoningOutputTokens    *int              `json:"reasoning_output_tokens"`
	PromptCacheHitTokens     int               `json:"prompt_cache_hit_tokens"`
	PromptTokens             int               `json:"prompt_tokens"`
	CompletionTokens         int               `json:"completion_tokens"`
	InputTokens              int               `json:"input_tokens"`
	OutputTokens             int               `json:"output_tokens"`
	TotalTokens              int               `json:"total_tokens"`
	CacheReadInputTokens     int               `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int               `json:"cache_creation_input_tokens"`
	PromptTokensDetails      tokenUsageDetails `json:"prompt_tokens_details"`
	InputTokensDetails       tokenUsageDetails `json:"input_tokens_details"`
	Cost                     float64           `json:"cost"`
}

func (u tokenUsagePayload) normalized() *TokenUsage {
	usage := TokenUsage{
		ReasoningTokens:  cmp.Or(u.OutputTokensDetails.ReasoningTokens, u.CompletionTokensDetails.ReasoningTokens, u.ReasoningTokens, u.ReasoningOutputTokens),
		InputTokens:      firstPositive(u.InputTokens, u.PromptTokens),
		OutputTokens:     firstPositive(u.OutputTokens, u.CompletionTokens),
		TotalTokens:      u.TotalTokens,
		CachedTokens:     firstPositive(u.PromptTokensDetails.CachedTokens, u.InputTokensDetails.CachedTokens, u.PromptTokensDetails.CacheReadTokens, u.InputTokensDetails.CacheReadTokens, u.CacheReadInputTokens, u.PromptCacheHitTokens),
		CacheWriteTokens: firstPositive(u.PromptTokensDetails.CacheWriteTokens, u.InputTokensDetails.CacheWriteTokens, u.CacheCreationInputTokens),
		Cost:             max(u.Cost, 0),
	}
	if usage.TotalTokens == 0 {
		usage.TotalTokens = usage.InputTokens + usage.OutputTokens
	}
	if usage == (TokenUsage{}) {
		return nil
	}
	return &usage
}

func TokenUsageMetadata(usage *TokenUsage) map[string]any {
	if usage == nil {
		return nil
	}
	values := map[string]any{}
	if usage.InputTokens > 0 {
		values["input_tokens"] = usage.InputTokens
	}
	if usage.OutputTokens > 0 {
		values["output_tokens"] = usage.OutputTokens
	}
	if usage.ReasoningTokens != nil && *usage.ReasoningTokens >= 0 {
		values["reasoning_tokens"] = *usage.ReasoningTokens
	}
	if usage.TotalTokens > 0 {
		values["total_tokens"] = usage.TotalTokens
	}
	if usage.CachedTokens > 0 {
		values["cached_tokens"] = usage.CachedTokens
	}
	if usage.CacheWriteTokens > 0 {
		values["cache_write_tokens"] = usage.CacheWriteTokens
	}
	if usage.Cost > 0 {
		values["cost"] = usage.Cost
	}
	if len(values) == 0 {
		return nil
	}
	return map[string]any{UsageMetadataKey: values}
}

func firstPositive(values ...int) int {
	for _, value := range values {
		if value > 0 {
			return value
		}
	}
	return 0
}

func (ev *StreamEvent) setVQEngineTelemetry(metrics map[string]any) {
	if len(metrics) == 0 {
		return
	}
	if ev.ProviderMeta == nil {
		ev.ProviderMeta = make(map[string]any)
	}
	ev.ProviderMeta["vqengine"] = metrics
}
