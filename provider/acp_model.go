package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

func (c *acpConn) configureSession(ctx context.Context, session acpNewSessionResult, req ChatRequest) error {
	model := strings.TrimSpace(req.Model)
	effort, _ := req.ExtraBody["effort"].(string)
	effort = strings.TrimSpace(effort)
	option, offered := acpFindOption(session.ConfigOptions, "model")
	if model != "" && model != "default" {
		switch {
		case offered:
			if !option.allows(model) {
				base, level, found := acpModelFamily(option, model)
				switch {
				case c.init.antigravity() && found:
					model = base
					if effort == "" {
						effort = level
					}
				case effort != "" && option.allows(model+"-"+effort):
					model, effort = model+"-"+effort, ""
				default:
					return fmt.Errorf("acp: model %q is unavailable; refresh the provider's model list", model)
				}
			}
			if c.init.antigravity() || option.CurrentValue != model {
				updated, err := c.setConfigOption(ctx, session.SessionID, option.key(), model)
				if err != nil {
					return err
				}
				if len(updated) > 0 {
					session.ConfigOptions = updated
				}
			}
		case session.Models != nil:
			if session.Models.Current != model {
				available := false
				for _, m := range session.Models.Available {
					if m.ID == model {
						available = true
						break
					}
				}
				if !available {
					return fmt.Errorf("acp: unavailable model %q", model)
				}
				if _, err := c.call(ctx, "session/set_model", map[string]any{"sessionId": session.SessionID, "modelId": model}); err != nil {
					return err
				}
			}
		case c.init.antigravity():
			return fmt.Errorf("acp: Antigravity did not advertise models; cannot confirm %q", model)
		}
	}
	if effort != "" {
		option, ok := acpFindOption(session.ConfigOptions, "thought_level")
		if !ok && !c.init.antigravity() {
			return nil
		}
		if !ok || !option.allows(effort) {
			return fmt.Errorf("acp: model %q does not offer reasoning effort %q", model, effort)
		}
		if option.CurrentValue != effort {
			_, err := c.setConfigOption(ctx, session.SessionID, option.key(), effort)
			return err
		}
	}
	return nil
}

func acpModelFamily(option acpConfigOption, model string) (string, string, bool) {
	for _, level := range []string{"none", "low", "medium", "high", "xhigh", "max"} {
		if base, ok := strings.CutSuffix(model, "-"+level); ok && option.allows(base) {
			return base, level, true
		}
	}
	return "", "", false
}

func (c *acpConn) setConfigOption(ctx context.Context, sessionID, key, value string) ([]acpConfigOption, error) {
	result, err := c.call(ctx, acpMethodSetConfig, map[string]any{
		"sessionId": sessionID, "configId": key, "type": "id", "value": value,
	})
	if err != nil {
		return nil, err
	}
	var updated acpNewSessionResult
	if err := json.Unmarshal(result, &updated); err != nil {
		return nil, fmt.Errorf("acp: set %s: %w", key, err)
	}
	for _, option := range updated.ConfigOptions {
		if current, ok := option.CurrentValue.(string); ok && option.key() == key && current != "" && current != value {
			return nil, fmt.Errorf("acp: requested %s %q but the agent selected %q", key, value, current)
		}
	}
	return updated.ConfigOptions, nil
}

// acpFindOption returns the session config option for a category. Agents may use
// either the v1 "id" or the later "configId" field for the key.
func acpFindOption(options []acpConfigOption, category string) (acpConfigOption, bool) {
	for _, option := range options {
		if option.Category == category || option.key() == category {
			return option, true
		}
	}
	return acpConfigOption{}, false
}
