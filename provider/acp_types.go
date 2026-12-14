package provider

import (
	"context"
	"encoding/json"
)

// The Agent Client Protocol is JSON-RPC 2.0 over stdio between a client and an
// agent process. Only what Velocity drives is modelled here.

const (
	acpProtocolVersion = 1

	acpMethodInitialize = "initialize"
	acpMethodNewSession = "session/new"
	acpMethodPrompt     = "session/prompt"
	acpMethodCancel     = "session/cancel"
	acpMethodSetConfig  = "session/set_config_option"
	acpMethodUpdate     = "session/update"
	acpMethodPermission = "session/request_permission"
	acpCodeAuthRequired = -32000

	acpUpdateAgentMessage  = "agent_message_chunk"
	acpUpdateAgentThought  = "agent_thought_chunk"
	acpUpdateToolCall      = "tool_call"
	acpUpdateToolCallState = "tool_call_update"
	acpUpdateUsage         = "usage_update"

	acpStopEndTurn     = "end_turn"
	acpStopMaxTokens   = "max_tokens"
	acpStopMaxRequests = "max_turn_requests"
	acpStopRefusal     = "refusal"
	acpStopCancelled   = "cancelled"
)

type acpMessage struct {
	JSONRPC string           `json:"jsonrpc"`
	ID      *json.RawMessage `json:"id,omitempty"`
	Method  string           `json:"method,omitempty"`
	Params  json.RawMessage  `json:"params,omitempty"`
	Result  json.RawMessage  `json:"result,omitempty"`
	Error   *acpWireError    `json:"error,omitempty"`
}

type acpWireError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *acpWireError) Error() string {
	if e.Message == "" {
		return "agent error"
	}
	return e.Message
}

// ACPToolCall is one tool the agent reported while working on a turn. The agent
// runs these itself; Velocity only reports them so the host can show progress.
type ACPToolCall struct {
	ID     string `json:"id,omitempty"`
	Title  string `json:"title,omitempty"`
	Kind   string `json:"kind,omitempty"`
	Status string `json:"status,omitempty"`
}

// ACPPermissionOption is one answer an agent offers for a permission request.
type ACPPermissionOption struct {
	ID   string
	Name string
	Kind string
}

// ACPApprover answers a permission request, returning the option ID to select or
// an empty string to reject. It may block: the agent waits for the answer.
type ACPApprover func(ctx context.Context, call ACPToolCall, options []ACPPermissionOption) string

type acpInitializeResult struct {
	ProtocolVersion   int `json:"protocolVersion"`
	AgentCapabilities struct {
		LoadSession        bool `json:"loadSession"`
		PromptCapabilities struct {
			Image           bool `json:"image"`
			EmbeddedContext bool `json:"embeddedContext"`
		} `json:"promptCapabilities"`
		SessionCapabilities struct {
			SystemPrompt *struct {
				Mode map[string]json.RawMessage `json:"mode"`
			} `json:"systemPrompt"`
		} `json:"sessionCapabilities"`
		MCPCapabilities struct {
			HTTP bool `json:"http"`
			SSE  bool `json:"sse"`
		} `json:"mcpCapabilities"`
	} `json:"agentCapabilities"`
	// Meta carries vendor extensions. Antigravity advertises its system prompt
	// support here rather than in the standard capability block.
	Meta struct {
		Antigravity struct {
			SystemPrompt struct {
				Append bool `json:"append"`
			} `json:"systemPrompt"`
		} `json:"antigravity"`
	} `json:"_meta"`
	AuthMethods []struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"authMethods"`
}

// supportsSystemPrompt reports whether the agent accepts session-level
// instructions, which is where Velocity's own prompt has to go.
func (r acpInitializeResult) supportsSystemPrompt() bool {
	if r.Meta.Antigravity.SystemPrompt.Append {
		return true
	}
	prompt := r.AgentCapabilities.SessionCapabilities.SystemPrompt
	if prompt == nil {
		return false
	}
	_, ok := prompt.Mode["append"]
	return ok
}

type acpConfigOption struct {
	ID           string `json:"id"`
	ConfigID     string `json:"configId"`
	Name         string `json:"name"`
	Category     string `json:"category"`
	Type         string `json:"type"`
	CurrentValue any    `json:"currentValue"`
	Options      []struct {
		Value string `json:"value"`
		Name  string `json:"name"`
	} `json:"options"`
}

func (o acpConfigOption) key() string {
	if o.ConfigID != "" {
		return o.ConfigID
	}
	return o.ID
}

func (o acpConfigOption) allows(value string) bool {
	for _, option := range o.Options {
		if option.Value == value {
			return true
		}
	}
	return false
}

type acpNewSessionResult struct {
	SessionID     string            `json:"sessionId"`
	ConfigOptions []acpConfigOption `json:"configOptions"`
}

type acpSessionUpdate struct {
	SessionID string    `json:"sessionId"`
	Update    acpUpdate `json:"update"`
}

type acpUpdate struct {
	SessionUpdate string          `json:"sessionUpdate"`
	Content       json.RawMessage `json:"content"`
	Used          int             `json:"used"`
	Size          int             `json:"size"`
	Cost          *acpCost        `json:"cost"`
	ToolCallID    string          `json:"toolCallId"`
	Title         string          `json:"title"`
	Kind          string          `json:"kind"`
	Status        string          `json:"status"`
}

type acpTextBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type acpCost struct {
	Amount   float64 `json:"amount"`
	Currency string  `json:"currency"`
}

type acpPromptResult struct {
	StopReason string `json:"stopReason"`
}

type acpPermissionParams struct {
	SessionID string `json:"sessionId"`
	ToolCall  struct {
		ToolCallID string          `json:"toolCallId"`
		Title      string          `json:"title"`
		Kind       string          `json:"kind"`
		RawInput   json.RawMessage `json:"rawInput"`
	} `json:"toolCall"`
	Options []struct {
		OptionID string `json:"optionId"`
		Name     string `json:"name"`
		Kind     string `json:"kind"`
	} `json:"options"`
}

// acpPermissionOutcome is the client's answer: either a selected option or an
// explicit cancellation when the turn is already going away.
type acpPermissionOutcome struct {
	Outcome  string `json:"outcome"`
	OptionID string `json:"optionId,omitempty"`
}
