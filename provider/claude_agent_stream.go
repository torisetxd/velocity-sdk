package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

type claudeAgentUsage struct {
	CacheCreation struct {
		Short int `json:"ephemeral_5m_input_tokens"`
		Long  int `json:"ephemeral_1h_input_tokens"`
	} `json:"cache_creation"`
	InputTokens              int `json:"input_tokens"`
	OutputTokens             int `json:"output_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
}

func (u *claudeAgentUsage) toTokenUsage(cost float64) *TokenUsage {
	if u == nil {
		return nil
	}
	input := u.InputTokens + u.CacheReadInputTokens + u.CacheCreationInputTokens
	return &TokenUsage{
		InputTokens:      input,
		OutputTokens:     u.OutputTokens,
		TotalTokens:      input + u.OutputTokens,
		CachedTokens:     u.CacheReadInputTokens,
		CacheWriteTokens: u.CacheCreationInputTokens,
		Cost:             cost,
	}
}

type claudeAgentEnvelope struct {
	Error     json.RawMessage `json:"error"`
	Type      string          `json:"type"`
	Subtype   string          `json:"subtype"`
	Event     json.RawMessage `json:"event"`
	Message   json.RawMessage `json:"message"`
	UUID      string          `json:"uuid"`
	Timestamp string          `json:"timestamp"`
	SessionID string          `json:"session_id"`
	Cwd       string          `json:"cwd"`
	Version   string          `json:"claude_code_version"`
}

type claudeAgentStreamEvent struct {
	Type  string `json:"type"`
	Delta struct {
		Type     string `json:"type"`
		Text     string `json:"text"`
		Thinking string `json:"thinking"`
	} `json:"delta"`
	Usage json.RawMessage `json:"usage"`
}

type claudeAgentMessage struct {
	Usage   *claudeAgentUsage `json:"usage"`
	Role    string            `json:"role"`
	Error   string            `json:"error"`
	Content []struct {
		Type     string `json:"type"`
		Text     string `json:"text"`
		Thinking string `json:"thinking"`
	} `json:"content"`
}

type claudeAgentDenial struct {
	ToolName  string `json:"tool_name"`
	ToolUseID string `json:"tool_use_id"`
}

type claudeAgentResult struct {
	IsError        bool                `json:"is_error"`
	Result         string              `json:"result"`
	Subtype        string              `json:"subtype"`
	APIError       string              `json:"api_error"`
	APIErrorStatus int                 `json:"api_error_status"`
	PermissionMode string              `json:"permission_mode"`
	NumTurns       int                 `json:"num_turns"`
	TotalCostUSD   float64             `json:"total_cost_usd"`
	Usage          *claudeAgentUsage   `json:"usage"`
	Denials        []claudeAgentDenial `json:"permission_denials"`
}

type claudeAgentRateLimit struct {
	Status   string `json:"status"`
	Type     string `json:"rateLimitType"`
	ResetsAt int64  `json:"resetsAt"`
	Overage  string `json:"overageStatus"`
}

type claudeAgentDecoder struct {
	stream         *claudeAgentStream
	transcript     *claudeTranscript
	steer          []map[string]any
	ctx            context.Context
	sawResult      bool
	sawDelta       bool
	sawThinking    bool
	reply          strings.Builder
	started        time.Time
	latest         *TokenUsage
	expires        time.Time
	emitted        bool
	rateLimit      *claudeAgentRateLimit
	assistantError string
}

func (d *claudeAgentDecoder) emit(event StreamEvent) bool {
	select {
	case d.stream.events <- event:
		d.reply.WriteString(event.Content)
		return true
	case <-d.ctx.Done():
		return false
	}
}

func (d *claudeAgentDecoder) decodeLine(raw []byte) {
	line := strings.TrimSpace(string(raw))
	if line == "" || !strings.HasPrefix(line, "{") {
		return
	}
	var envelope claudeAgentEnvelope
	if err := json.Unmarshal([]byte(line), &envelope); err != nil {
		return
	}
	switch envelope.Type {
	case "stream_event":
		d.decodeStreamEvent(envelope.Event)
	case "system":
		d.decodeSession(envelope)
	case "user", "assistant":
		// A synthetic error message is not assistant output. Emitting it would
		// mark the turn unsafe to retry before the result carries its error.
		if envelope.Type == "assistant" {
			d.assistantError = ""
			_ = json.Unmarshal(envelope.Error, &d.assistantError)
			if d.assistantError != "" || d.rejected() {
				return
			}
		}
		d.record(envelope)
		if envelope.Type == "assistant" {
			d.decodeAssistant(envelope.Message)
		}
	case "rate_limit_event":
		d.decodeRateLimit(envelope.Message, raw)
	case "result":
		d.decodeResult(raw)
	}
}

// decodeSession captures the identifiers the transcript records need.
func (d *claudeAgentDecoder) decodeSession(envelope claudeAgentEnvelope) {
	if d.transcript == nil || envelope.Subtype != "init" {
		return
	}
	d.transcript.cwd = envelope.Cwd
	d.transcript.version = envelope.Version
	if envelope.SessionID != "" && !d.transcript.resumed {
		d.transcript.session = envelope.SessionID
	}
}

// record appends the full user and assistant messages to the transcript, so the
// next run can resume this conversation with its thinking blocks intact.
func (d *claudeAgentDecoder) record(envelope claudeAgentEnvelope) {
	transcript := d.transcript
	if transcript == nil || transcript.session == "" || len(envelope.Message) == 0 {
		return
	}
	// The host already recorded the prompt; a plain text user echo would double it.
	if envelope.Type == "user" && !claudeMessageHasToolResult(envelope.Message) {
		return
	}
	if transcript.seen(envelope.UUID) {
		return
	}
	// Steers are written before the last MCP response. Keep them behind the
	// tool results even if the earlier assistant message is still buffered.
	if envelope.Type == "user" {
		transcript.pendingPrompt = append(transcript.pendingPrompt, d.steer...)
		d.steer = nil
	} else if err := transcript.commitPrompt(); err != nil {
		d.stream.setError(err)
		return
	}
	transcript.append(envelope.Type, envelope.Message, envelope.UUID, envelope.Timestamp)
}

func (d *claudeAgentDecoder) decodeStreamEvent(raw json.RawMessage) {
	if len(raw) == 0 {
		return
	}
	var event claudeAgentStreamEvent
	if err := json.Unmarshal(raw, &event); err != nil {
		return
	}
	switch event.Type {
	case "content_block_delta":
		switch event.Delta.Type {
		case "text_delta":
			if event.Delta.Text == "" {
				return
			}
			d.sawDelta = true
			d.emitted = true
			d.emit(StreamEvent{Content: event.Delta.Text})
		case "thinking_delta":
			if event.Delta.Thinking == "" {
				return
			}
			d.sawThinking = true
			d.emit(StreamEvent{Reasoning: event.Delta.Thinking})
		}
	case "message_delta":
		var usage claudeAgentUsage
		if d.latest != nil && json.Unmarshal(event.Usage, &usage) == nil {
			d.latest.OutputTokens = usage.OutputTokens
			d.latest.TotalTokens = d.latest.InputTokens + d.latest.OutputTokens
			d.emit(StreamEvent{TotalTokens: d.latest.TotalTokens})
		}
	case "message_start":
		d.sawDelta, d.sawThinking = false, false
		d.started = time.Now()
		var payload struct {
			Message struct {
				Usage *claudeAgentUsage `json:"usage"`
			} `json:"message"`
		}
		if err := json.Unmarshal(raw, &payload); err == nil && payload.Message.Usage != nil {
			d.latest = payload.Message.Usage.toTokenUsage(0)
			d.observeCache(payload.Message.Usage)
			d.emit(StreamEvent{TotalTokens: d.latest.TotalTokens})
		}
	}
}

func (d *claudeAgentDecoder) decodeAssistant(raw json.RawMessage) {
	if len(raw) == 0 {
		return
	}
	var message claudeAgentMessage
	if err := json.Unmarshal(raw, &message); err != nil {
		return
	}
	if message.Error != "" {
		return
	}
	if usage := message.Usage.toTokenUsage(0); usage != nil && usage.InputTokens > 0 {
		d.latest = usage
		d.observeCache(message.Usage)
	}
	for _, block := range message.Content {
		switch block.Type {
		case "text":
			if !d.sawDelta && block.Text != "" {
				d.emitted = true
				d.emit(StreamEvent{Content: block.Text})
			}
		case "thinking":
			if !d.sawThinking && block.Thinking != "" {
				d.emit(StreamEvent{Reasoning: block.Thinking})
			}
		}
	}
}

func (d *claudeAgentDecoder) decodeRateLimit(_ json.RawMessage, raw []byte) {
	var payload struct {
		RateLimitInfo *claudeAgentRateLimit `json:"rate_limit_info"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return
	}
	d.rateLimit = payload.RateLimitInfo
}

func (d *claudeAgentDecoder) observeCache(usage *claudeAgentUsage) {
	if usage == nil {
		return
	}
	switch {
	case usage.CacheCreation.Long > 0:
		d.expires = d.started.Add(time.Hour)
	case usage.CacheCreation.Short > 0:
		d.expires = d.started.Add(5 * time.Minute)
	}
}

func (d *claudeAgentDecoder) decodeResult(raw []byte) {
	var result claudeAgentResult
	if err := json.Unmarshal(raw, &result); err != nil {
		return
	}
	d.sawResult = true

	// The result sums multiple tool rounds. It is the billed usage, not the context size.
	usage := result.Usage.toTokenUsage(result.TotalCostUSD)
	if usage == nil {
		usage = d.latest
	}
	if usage != nil {
		total := 0
		if d.latest != nil {
			total = d.latest.TotalTokens
		} else if result.NumTurns == 1 {
			total = usage.TotalTokens
		}
		event := StreamEvent{Usage: usage, TotalTokens: total}
		if d.expires.IsZero() {
			d.observeCache(result.Usage)
		}
		if !d.expires.IsZero() {
			event.ProviderMeta = map[string]any{"claude_cache_expires_at": d.expires.UTC().Format(time.RFC3339)}
		}
		d.emit(event)
	}

	text := strings.TrimSpace(result.Result)
	if text != "" && !d.emitted && !result.IsError {
		d.emitted = true
		d.emit(StreamEvent{Content: text})
	}

	if len(result.Denials) > 0 {
		names := make([]string, 0, len(result.Denials))
		for _, denial := range result.Denials {
			if name := strings.TrimSpace(denial.ToolName); name != "" {
				names = append(names, name)
			}
		}
		if len(names) > 0 {
			d.stream.setError(fmt.Errorf("claude agent: Claude Code refused to run bridged tools: %s", strings.Join(names, ", ")))
			return
		}
	}

	if !result.IsError {
		return
	}
	if result.APIError == "" {
		result.APIError = d.assistantError
	}
	message := text
	if message == "" {
		message = result.APIError
	}
	if message == "" {
		message = "run failed (" + result.Subtype + ")"
	}
	if note := d.resetNote(); note != "" {
		message += " (" + note + ")"
	}
	d.stream.setError(d.failure(message, result))
}

// Keep typed provider failures for callers without replaying a hosted turn.
func (d *claudeAgentDecoder) failure(message string, result claudeAgentResult) error {
	lower := strings.ToLower(message + " " + result.APIError)
	switch {
	case result.APIErrorStatus == http.StatusTooManyRequests,
		result.APIError == "usage_limit_reached", result.APIError == "rate_limit_error", result.APIError == "rate_limit",
		d.rejected(),
		strings.Contains(lower, "rate limit"),
		strings.Contains(lower, "usage limit"),
		strings.Contains(lower, "hit your limit"):
		return &RateLimitError{
			StatusCode: http.StatusTooManyRequests,
			RetryAfter: d.retryAfter(),
			Message:    "claude agent: " + message,
		}
	case result.APIErrorStatus >= http.StatusInternalServerError,
		result.APIError == "server_error",
		strings.Contains(lower, "overloaded"),
		strings.Contains(lower, "server error"),
		strings.Contains(lower, "internal error"):
		status := result.APIErrorStatus
		if status < http.StatusInternalServerError {
			status = http.StatusServiceUnavailable
		}
		return &ServerError{StatusCode: status, Message: "claude agent: " + message}
	default:
		return fmt.Errorf("claude agent: %s", message)
	}
}

func (d *claudeAgentDecoder) rejected() bool {
	return d.rateLimit != nil && d.rateLimit.Status == "rejected"
}

// retryAfter reports how long the reported limit still lasts, in seconds.
func (d *claudeAgentDecoder) retryAfter() int {
	if d.rateLimit == nil || (d.rateLimit.Status != "" && !d.rejected()) {
		return 0
	}
	return retrySeconds(time.Until(time.Unix(d.rateLimit.ResetsAt, 0)).Seconds())
}

func (d *claudeAgentDecoder) resetNote() string {
	if d.rateLimit == nil || d.rateLimit.ResetsAt == 0 {
		return ""
	}
	reset := time.Unix(d.rateLimit.ResetsAt, 0).Local()
	window := strings.TrimSpace(d.rateLimit.Type)
	if window == "" {
		return "resets " + reset.Format("2 Jan 15:04")
	}
	return window + " limit resets " + reset.Format("2 Jan 15:04")
}
