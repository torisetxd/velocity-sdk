package inference

import (
	"fmt"
	"strings"
	"sync"

	"velocitylabs.cc/sdk/provider"
)

const (
	TypeOpenAICompatible = "openai-compatible"
	TypeOpenRouter       = "openrouter"
	TypeResponses        = "responses"
	TypeCopilot          = "copilot"
	TypeCopilotResponses = "copilot-responses"
	TypeCodex            = "codex"
	TypeChatGPT          = "chatgpt"
	TypeXAI              = "xai"
	TypeCrof             = "crof"
	TypeZen              = "zen"
	TypeCline            = "cline"
	TypeNexus            = "nexus"
	TypeKimi             = "kimi"
	TypeMistral          = "mistral"
	TypeQwenTokenPlan    = "qwen-token-plan"
	TypeGemini           = "gemini"
	TypeVertex           = "vertex"
	TypeClaudeAgent      = "claude-agent"
	TypeACP              = "acp"
	TypeAnthropic        = "anthropic"

	DefaultOpenAICompatibleURL = "http://localhost:8787/chat/completions"
	DefaultOpenRouterURL       = "https://openrouter.ai/api/v1/chat/completions"
	DefaultResponsesURL        = "https://api.openai.com/v1/responses"
	DefaultXAIURL              = "https://api.x.ai/v1/responses"
	DefaultCrofURL             = "https://crof.ai/v1/chat/completions"
	DefaultZenURL              = "https://opencode.ai/zen/v1/chat/completions"
	DefaultClineURL            = "https://api.cline.bot/api/v1/chat/completions"
	DefaultNexusURL            = provider.DefaultNexusURL
	DefaultKimiURL             = "https://api.kimi.com/coding/v1/chat/completions"
	DefaultMistralURL          = provider.DefaultMistralChatURL
	DefaultQwenTokenPlanURL    = provider.DefaultQwenTokenPlanURL
	DefaultGeminiURL           = "https://generativelanguage.googleapis.com/v1beta"
	DefaultAnthropicURL        = provider.DefaultAnthropicURL
)

var (
	builtInRegistryOnce sync.Once
	builtInRegistry     *Registry
)

func NewDefaultRegistry() *Registry {
	registry := NewRegistry()
	registerBuiltins(registry)
	return registry
}

func NewProvider(config Config) (Client, error) {
	return defaultRegistry().New(config)
}

func CanonicalType(raw string) string {
	normalized := normalizeType(raw)
	if canonical := defaultRegistry().CanonicalType(normalized); canonical != "" {
		return canonical
	}
	return normalized
}

// DetectType resolves an explicit provider type or infers it from the URL when
// rawType is empty or "auto".
func DetectType(rawType, apiURL string) string {
	trimmed := normalizeType(rawType)
	if trimmed != "" && trimmed != "auto" {
		return CanonicalType(trimmed)
	}
	lowerURL := strings.ToLower(strings.TrimSpace(apiURL))
	switch {
	case strings.Contains(lowerURL, "openrouter.ai"):
		return TypeOpenRouter
	case strings.Contains(lowerURL, "crof.ai"):
		return TypeCrof
	case strings.Contains(lowerURL, "api.x.ai"):
		return TypeXAI
	case strings.Contains(lowerURL, "opencode.ai/zen"):
		return TypeZen
	case strings.Contains(lowerURL, "api.cline.bot"):
		return TypeCline
	case strings.Contains(lowerURL, "api.kimi.com/coding"), strings.Contains(lowerURL, "api.kimi.ai/coding"):
		return TypeKimi
	case strings.Contains(lowerURL, "api.mistral.ai"):
		return TypeMistral
	case strings.Contains(lowerURL, "qwencloudapi.com"), strings.Contains(lowerURL, "qwencloud.com"):
		return TypeQwenTokenPlan
	case strings.Contains(lowerURL, "generativelanguage.googleapis.com"):
		return TypeGemini
	case strings.Contains(lowerURL, "aiplatform.googleapis.com"):
		return TypeVertex
	case strings.Contains(lowerURL, "api.anthropic.com"):
		return TypeAnthropic
	case strings.HasSuffix(strings.TrimRight(lowerURL, "/"), "/responses"):
		return TypeResponses
	default:
		return TypeOpenAICompatible
	}
}

func DefaultURLForType(providerType string) string {
	switch CanonicalType(providerType) {
	case TypeOpenRouter:
		return DefaultOpenRouterURL
	case TypeCodex:
		return provider.DefaultCodexURL
	case TypeResponses, TypeChatGPT:
		return DefaultResponsesURL
	case TypeXAI:
		return DefaultXAIURL
	case TypeCrof:
		return DefaultCrofURL
	case TypeZen:
		return DefaultZenURL
	case TypeCline:
		return DefaultClineURL
	case TypeNexus:
		return DefaultNexusURL
	case TypeKimi:
		return DefaultKimiURL
	case TypeMistral:
		return DefaultMistralURL
	case TypeQwenTokenPlan:
		return DefaultQwenTokenPlanURL
	case TypeGemini:
		return DefaultGeminiURL
	case TypeAnthropic:
		return DefaultAnthropicURL
	case TypeVertex:
		// derived from the project's location, see provider.InteractionsConfig
		return ""
	default:
		return DefaultOpenAICompatibleURL
	}
}

func defaultRegistry() *Registry {
	builtInRegistryOnce.Do(func() {
		builtInRegistry = NewDefaultRegistry()
	})
	return builtInRegistry
}

func registerBuiltins(registry *Registry) {
	mustRegister(registry, TypeOpenRouter, func(config Config) (Client, error) {
		if config.APIURL == "" {
			config.APIURL = DefaultOpenRouterURL
		}
		return provider.NewOpenRouterProvider(config.APIURL, config.APIKey, config.UseExplicitCacheMarkers, config.ExtraBody), nil
	})
	mustRegister(registry, TypeOpenAICompatible, func(config Config) (Client, error) {
		if config.APIURL == "" {
			config.APIURL = DefaultOpenAICompatibleURL
		}
		p := provider.NewOpenAICompatibleProvider(config.APIURL, config.APIKey, config.ExtraBody, config.ReasoningField)
		if config.TokenSource != nil {
			p.SetTokenSource(config.TokenSource)
		}
		return p, nil
	}, "openai", "openai_compatible", "llmui")
	mustRegister(registry, TypeResponses, func(config Config) (Client, error) {
		p := provider.NewResponsesProvider(config.APIURL, config.APIKey, config.ExtraBody)
		if config.TokenSource != nil {
			p.SetTokenSource(config.TokenSource)
		}
		return p, nil
	}, "openai-responses")
	mustRegister(registry, TypeCopilot, func(config Config) (Client, error) {
		if config.APIURL == "" {
			config.APIURL = DefaultOpenAICompatibleURL
		}
		return provider.NewCopilotCompatibleProvider(config.APIURL, config.APIKey, config.ExtraBody, config.ReasoningField), nil
	}, "github-copilot")
	mustRegister(registry, TypeCopilotResponses, func(config Config) (Client, error) {
		return provider.NewCopilotResponsesProvider(config.APIURL, config.APIKey, config.ExtraBody), nil
	}, "copilot_responses")
	mustRegister(registry, TypeCodex, func(config Config) (Client, error) {
		return provider.NewCodexProvider(config.APIURL, config.APIKey, config.ExtraBody, config.TokenSource), nil
	})
	mustRegister(registry, TypeChatGPT, func(config Config) (Client, error) {
		return provider.NewChatGPTProvider(config.APIURL, config.APIKey, config.ExtraBody, config.TokenSource), nil
	})
	mustRegister(registry, TypeXAI, func(config Config) (Client, error) {
		return provider.NewXAIProvider(config.APIURL, config.APIKey, config.ExtraBody, config.TokenSource), nil
	}, "grok")
	mustRegister(registry, TypeCrof, func(config Config) (Client, error) {
		if config.APIURL == "" {
			config.APIURL = DefaultCrofURL
		}
		return provider.NewCrofProvider(config.APIURL, config.APIKey, config.ExtraBody, config.ReasoningField), nil
	})
	mustRegister(registry, TypeZen, func(config Config) (Client, error) {
		if config.APIURL == "" {
			config.APIURL = DefaultZenURL
		}
		return provider.NewZenProvider(config.APIURL, config.APIKey, config.ExtraBody, config.ReasoningField), nil
	})
	mustRegister(registry, TypeCline, func(config Config) (Client, error) {
		if config.APIURL == "" {
			config.APIURL = DefaultClineURL
		}
		return provider.NewClineProvider(config.APIURL, config.APIKey, config.ExtraBody, config.ReasoningField), nil
	})
	mustRegister(registry, TypeNexus, func(config Config) (Client, error) {
		return provider.NewNexusProvider(config.APIURL, config.APIKey, config.ExtraBody, config.ReasoningField)
	}, "fireworks-nexus")
	mustRegister(registry, TypeKimi, func(config Config) (Client, error) {
		if config.APIURL == "" {
			config.APIURL = DefaultKimiURL
		}
		return provider.NewKimiProvider(config.APIURL, config.APIKey, config.ExtraBody, config.ReasoningField), nil
	}, "kimi-code")
	mustRegister(registry, TypeMistral, func(config Config) (Client, error) {
		return provider.NewMistralProvider(config.APIURL, config.APIKey, config.ExtraBody, config.ReasoningField), nil
	}, "mistral-vibe", "mistral-code")
	mustRegister(registry, TypeQwenTokenPlan, func(config Config) (Client, error) {
		if config.APIURL == "" {
			config.APIURL = DefaultQwenTokenPlanURL
		}
		return provider.NewQwenTokenPlanProvider(config.APIURL, config.APIKey, config.ExtraBody, config.ReasoningField)
	})
	mustRegister(registry, TypeGemini, func(config Config) (Client, error) {
		return provider.NewInteractionsProvider(provider.InteractionsConfig{
			APIURL:      config.APIURL,
			APIKey:      config.APIKey,
			ExtraBody:   config.ExtraBody,
			TokenSource: config.TokenSource,
		}), nil
	}, "gemini-interactions", "google")
	mustRegister(registry, TypeVertex, func(config Config) (Client, error) {
		if config.Project == "" {
			return nil, fmt.Errorf("vertex provider requires a project")
		}
		tokenSource, apiKey := config.TokenSource, config.APIKey
		if tokenSource == nil && (config.Credentials != "" || strings.HasPrefix(apiKey, "{") || apiKey == "") {
			credentials := config.Credentials
			if credentials == "" {
				credentials = apiKey
			}
			source, err := provider.GoogleTokenSource(credentials)
			if err != nil {
				return nil, err
			}
			tokenSource, apiKey = source, ""
		}
		return provider.NewInteractionsProvider(provider.InteractionsConfig{
			APIURL:      config.APIURL,
			APIKey:      apiKey,
			Project:     config.Project,
			Location:    config.Location,
			ExtraBody:   config.ExtraBody,
			TokenSource: tokenSource,
		}), nil
	}, "vertex-ai", "vertex-interactions")
	mustRegister(registry, TypeAnthropic, func(config Config) (Client, error) {
		return provider.NewAnthropicProvider(provider.AnthropicConfig{
			APIURL:      config.APIURL,
			APIKey:      config.APIKey,
			ExtraBody:   config.ExtraBody,
			TokenSource: config.TokenSource,
		}), nil
	}, "anthropic-messages")
	mustRegister(registry, TypeClaudeAgent, func(config Config) (Client, error) {
		return provider.NewClaudeAgentProvider(provider.ClaudeAgentOptions{Command: config.Command}), nil
	}, "claude")
	mustRegister(registry, TypeACP, func(config Config) (Client, error) {
		return provider.NewACPProvider(provider.ACPOptions{Command: config.Command}), nil
	}, "agy-acp", "agy")
}

func mustRegister(registry *Registry, providerType string, factory Factory, aliases ...string) {
	if err := registry.Register(providerType, factory, aliases...); err != nil {
		panic(err)
	}
}
