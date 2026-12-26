package provider

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"velocitylabs.cc/sdk/internal/debugtrace"
)

const defaultResponsesAPIURL = "https://api.openai.com/v1/responses"

type responsesProvider struct {
	httpClient  *http.Client
	apiURL      string
	apiKey      string
	tokenSource TokenSource
	extraBody   map[string]any
}

func NewResponsesProvider(apiURL, apiKey string, extraBody map[string]any) *responsesProvider {
	url := strings.TrimSpace(apiURL)
	if url == "" {
		url = defaultResponsesAPIURL
	}
	httpClient := defaultHTTPClient()
	preconnectHTTPClient(httpClient, url, apiKey)

	return &responsesProvider{
		httpClient: httpClient,
		apiURL:     url,
		apiKey:     apiKey,
		extraBody:  CopyMapAny(extraBody),
	}
}

func (p *responsesProvider) SetTokenSource(ts TokenSource) {
	p.tokenSource = ts
}

func (p *responsesProvider) resolveToken(ctx context.Context) (string, error) {
	if p.tokenSource != nil {
		return p.tokenSource(ctx)
	}
	return p.apiKey, nil
}

func (p *responsesProvider) Capabilities() Capabilities {
	return Capabilities{
		SupportsReasoning:        true,
		SupportsReasoningDetails: false,
		SupportsImages:           true,
		SupportsToolCalls:        true,
		SupportsPromptCache:      true,
	}
}

func (p *responsesProvider) FetchModels(ctx context.Context) ([]ModelInfo, error) {
	token, err := p.resolveToken(ctx)
	if err != nil {
		return nil, err
	}
	return FetchModelsFromEndpoint(ctx, token, p.apiURL, nil)
}

type responsesRequest struct {
	Model      string             `json:"model"`
	Input      []any              `json:"input"`
	Tools      []responsesToolDef `json:"tools,omitempty"`
	ToolChoice string             `json:"tool_choice,omitempty"`
	Stream     bool               `json:"stream"`
	Truncation string             `json:"truncation,omitempty"`
}

type responsesToolDef struct {
	Format      map[string]any `json:"format,omitempty"`
	Type        string         `json:"type"`
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Parameters  interface{}    `json:"parameters,omitempty"`
	Strict      bool           `json:"strict,omitempty"`
}

type inputItem struct {
	Input     *string     `json:"input,omitempty"`
	Role      string      `json:"role,omitempty"`
	Type      string      `json:"type,omitempty"`
	ID        string      `json:"id,omitempty"`
	Content   interface{} `json:"content,omitempty"`
	CallID    string      `json:"call_id,omitempty"`
	Output    interface{} `json:"output,omitempty"`
	Name      string      `json:"name,omitempty"`
	Arguments string      `json:"arguments,omitempty"`
}

func BuildResponsesBody(req ChatRequest, opts OpenAIRequestOptions) ([]byte, error) {
	messages, mergedExtra := effortConfiguration(req.Messages, req.Model, "responses", MergeMaps(opts.ProviderExtraBody, opts.RequestExtraBody), opts.ProviderExtraBody)
	input := convertMessagesToResponseInput(messages, opts.ResponsesOutputMetaKey, req.Tools)
	tools := convertToolsToResponsesFormat(req.Tools)

	payload := responsesRequest{
		Model:      req.Model,
		Input:      input,
		Tools:      tools,
		ToolChoice: strings.TrimSpace(req.ToolChoice),
		Stream:     true,
		Truncation: "disabled",
	}

	b, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}

	if req.PromptCacheKey != "" {
		if mergedExtra == nil {
			mergedExtra = map[string]any{}
		}
		mergedExtra["prompt_cache_key"] = req.PromptCacheKey
	}
	if len(mergedExtra) == 0 {
		return b, nil
	}

	var asMap map[string]any
	if err := json.Unmarshal(b, &asMap); err != nil {
		return nil, fmt.Errorf("decode request payload: %w", err)
	}
	for key, value := range mergedExtra {
		asMap[key] = value
	}
	return json.Marshal(asMap)
}

func convertToolsToResponsesFormat(tools []ToolDef) []responsesToolDef {
	if len(tools) == 0 {
		return nil
	}

	result := make([]responsesToolDef, 0, len(tools))
	for _, tool := range tools {
		rt := responsesToolDef{
			Type:        "function",
			Name:        tool.Function.Name,
			Description: tool.Function.Description,
			Parameters:  tool.Function.Parameters,
		}
		if tool.Custom != nil {
			rt.Type, rt.Parameters, rt.Format = "custom", nil, tool.Custom.Format
		}
		result = append(result, rt)
	}
	return result
}

func customTools(tools []ToolDef) map[string]*CustomTool {
	result := make(map[string]*CustomTool)
	for _, tool := range tools {
		if tool.Custom != nil {
			result[tool.Function.Name] = tool.Custom
		}
	}
	return result
}

func convertMessagesToResponseInput(messages []ChatMessage, outputMetaKey string, tools []ToolDef) []any {
	custom := customTools(tools)
	customCalls := make(map[string]bool)
	items := make([]any, 0, len(messages))

	for _, msg := range messages {
		role := strings.TrimSpace(msg.Role)
		if role == "" {
			continue
		}

		switch role {
		case "configuration":
			if msg.Configuration != nil {
				items = append(items, map[string]any{"type": "configuration_update", "reasoning": msg.Configuration.ExtraBody["reasoning"]})
			}
		case "system", "developer":
			items = append(items, inputItem{
				Type:    "message",
				Role:    role,
				Content: normalizeContentForInput(msg.Content),
			})
		case "user":
			items = append(items, inputItem{
				Type:    "message",
				Role:    "user",
				Content: normalizeContentForInput(msg.Content),
			})
		case "assistant":
			if output := responseOutputItems(msg.ProviderMeta, outputMetaKey); len(output) > 0 {
				for _, value := range output {
					item, _ := value.(map[string]any)
					if item["type"] == "custom_tool_call" {
						if id, ok := item["call_id"].(string); ok {
							customCalls[id] = true
						}
					}
				}
				items = append(items, output...)
				continue
			}
			if content := normalizeContentForInput(msg.Content); content != nil {
				items = append(items, inputItem{
					Type:    "message",
					Role:    "assistant",
					Content: content,
				})
			}
			for _, toolCall := range msg.ToolCalls {
				callID := strings.TrimSpace(toolCall.ID)
				if callID == "" {
					callID = "call_" + generateShortID()
				}
				if spec := custom[toolCall.Function.Name]; spec != nil {
					input := toolCall.Function.Arguments
					if spec.EncodeInput != nil {
						input = spec.EncodeInput(input)
					}
					customCalls[callID] = true
					items = append(items, inputItem{Type: "custom_tool_call", CallID: callID, Name: toolCall.Function.Name, Input: &input})
					continue
				}
				items = append(items, inputItem{
					Type:      "function_call",
					CallID:    callID,
					Name:      toolCall.Function.Name,
					Arguments: toolCall.Function.Arguments,
				})
			}
		case "tool":
			callID := strings.TrimSpace(msg.ToolCallID)
			if callID == "" {
				callID = "call_" + generateShortID()
			}
			kind := "function_call_output"
			if customCalls[callID] {
				kind = "custom_tool_call_output"
			}
			items = append(items, inputItem{
				Type:   kind,
				CallID: callID,
				Output: normalizeToolOutput(msg.Content),
			})
		}
	}

	return items
}

func responseOutputItems(meta map[string]any, key string) []any {
	if len(meta) == 0 || strings.TrimSpace(key) == "" {
		return nil
	}
	raw, ok := meta[key]
	if !ok {
		return nil
	}
	var values []any
	switch output := raw.(type) {
	case []any:
		values = output
	case []map[string]any:
		values = make([]any, len(output))
		for i := range output {
			values[i] = output[i]
		}
	default:
		return nil
	}
	items := make([]any, 0, len(values))
	for _, value := range values {
		item, ok := value.(map[string]any)
		if !ok || strings.TrimSpace(fmt.Sprint(item["type"])) == "" {
			continue
		}
		items = append(items, CopyMapAny(item))
	}
	return items
}

func normalizeContentForInput(content any) interface{} {
	switch c := content.(type) {
	case nil:
		return nil
	case string:
		text := strings.TrimSpace(c)
		if text == "" {
			return nil
		}
		return text
	case []map[string]any:
		if len(c) == 0 {
			return nil
		}
		parts := make([]map[string]any, 0, len(c))
		for _, part := range c {
			normalized := normalizeContentPartForInput(part)
			if normalized != nil {
				parts = append(parts, normalized)
			}
		}
		return parts
	case []any:
		if len(c) == 0 {
			return nil
		}
		parts := make([]map[string]any, 0, len(c))
		for _, rawPart := range c {
			if partMap, ok := rawPart.(map[string]any); ok {
				normalized := normalizeContentPartForInput(partMap)
				if normalized != nil {
					parts = append(parts, normalized)
				}
			} else {
				text := strings.TrimSpace(fmt.Sprint(rawPart))
				if text != "" {
					parts = append(parts, map[string]any{
						"type": "input_text",
						"text": text,
					})
				}
			}
		}
		return parts
	default:
		text := strings.TrimSpace(fmt.Sprint(c))
		if text == "" {
			return nil
		}
		return text
	}
}

func normalizeContentPartForInput(part map[string]any) map[string]any {
	if len(part) == 0 {
		return nil
	}

	partType, _ := part["type"].(string)
	text, _ := part["text"].(string)

	if partType == "text" || partType == "input_text" || partType == "output_text" {
		text = strings.TrimSpace(text)
		if text == "" {
			return nil
		}
		return map[string]any{
			"type": "input_text",
			"text": text,
		}
	}

	if partType == "function_call" {
		return CopyMapAny(part)
	}

	if partType == "image_url" {
		imageURL := part["image_url"]
		switch v := imageURL.(type) {
		case string:
			return map[string]any{
				"type":      "input_image",
				"image_url": v,
			}
		case map[string]any:
			url, _ := v["url"].(string)
			detail, _ := v["detail"].(string)
			if url != "" {
				result := map[string]any{
					"type":      "input_image",
					"image_url": url,
				}
				if detail != "" {
					result["detail"] = detail
				}
				return result
			}
		}
		return nil
	}

	if partType == "input_image" {
		return CopyMapAny(part)
	}

	if partType == "input_file" {
		return CopyMapAny(part)
	}

	text = strings.TrimSpace(fmt.Sprint(part))
	if text != "" && text != "map[]" {
		return map[string]any{
			"type": "input_text",
			"text": text,
		}
	}

	return nil
}

func normalizeToolOutput(content any) any {
	switch c := content.(type) {
	case nil:
		return EmptyToolResponse
	case string:
		return NormalizeToolResponse(c)
	case []map[string]any:
		if len(c) == 0 {
			return EmptyToolResponse
		}
		parts := make([]map[string]any, 0, len(c))
		for _, part := range c {
			if normalized := normalizeContentPartForInput(part); normalized != nil {
				parts = append(parts, normalized)
			}
		}
		if len(parts) > 0 {
			return parts
		}
		return EmptyToolResponse
	default:
		b, err := json.Marshal(c)
		if err == nil {
			return string(b)
		}
		return fmt.Sprint(c)
	}
}

var idCounter int

func generateShortID() string {
	idCounter++
	return fmt.Sprintf("%d", idCounter)
}

// responsesObserver lets a caller inspect response metadata. The API-key path
// passes nil and keeps the previous behaviour.
type responsesObserver struct {
	latency *codexLatency
	// Headers receives the response headers before the body is streamed.
	Headers func(streamID string, header http.Header)
	// Complete receives the prompt_cache_key echoed by the response together
	// with the normalized usage of the completed response.
	Complete func(echoedPromptCacheKey string, usage *TokenUsage)
}

type responsesStream struct {
	ctx               context.Context
	resp              *http.Response
	lineCh            chan sseLine
	closeOnce         sync.Once
	readerDone        chan struct{}
	stopCh            chan struct{}
	outputMetaKey     string
	outputItems       []map[string]any
	reasoningStreamed bool
	streamID          string
	requireCompletion bool
	completed         bool
	accessToken       string
	observer          *responsesObserver

	customTools  map[string]*CustomTool
	toolCallArgs map[string]string
	toolCallInfo map[string]struct {
		Index int
		Name  string
		ID    string
	}
}

func streamResponses(
	ctx context.Context,
	httpClient *http.Client,
	apiURL string,
	apiKey string,
	body []byte,
	extraHeaders map[string]string,
	outputMetaKey string,
	observer *responsesObserver,
	tools []ToolDef,
) (ChatStream, error) {
	endpoint := ProviderEndpoint(apiURL, "responses")
	streamID := debugtrace.NextID()
	if debugtrace.Enabled() {
		debugtrace.Log("provider.request", map[string]any{
			"protocol":     "responses",
			"stream_id":    streamID,
			"body_bytes":   len(body),
			"body_sha256":  debugtrace.DigestBytes(body),
			"header_count": len(extraHeaders),
		})
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		debugtrace.Log("provider.request_error", map[string]any{
			"protocol":  "responses",
			"stream_id": streamID,
			"error":     err.Error(),
		})
		return nil, err
	}

	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	if apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	}
	for key, value := range extraHeaders {
		if strings.TrimSpace(key) != "" && strings.TrimSpace(value) != "" {
			httpReq.Header.Set(key, value)
		}
	}

	if observer != nil && observer.latency != nil {
		httpReq = observer.latency.trace(httpReq)
	}
	resp, err := doStreamRequest(httpClient, httpReq)
	if err != nil {
		debugtrace.Log("provider.request_error", map[string]any{
			"protocol":  "responses",
			"stream_id": streamID,
			"error":     err.Error(),
		})
		return nil, err
	}
	debugtrace.Log("provider.response", map[string]any{
		"protocol":     "responses",
		"stream_id":    streamID,
		"status":       resp.StatusCode,
		"content_type": resp.Header.Get("Content-Type"),
		"request_id":   resp.Header.Get("X-Request-ID"),
	})
	if observer != nil && observer.Headers != nil {
		observer.Headers(streamID, resp.Header)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		defer resp.Body.Close()
		rawBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		debugtrace.Log("provider.http_error", map[string]any{
			"protocol":    "responses",
			"stream_id":   streamID,
			"status":      resp.StatusCode,
			"body_bytes":  len(rawBody),
			"body_sha256": debugtrace.Digest(string(rawBody)),
		})

		if resp.StatusCode == http.StatusTooManyRequests {
			return nil, httpRateLimitError(resp.Header, rawBody)
		}

		if resp.StatusCode >= 500 {
			return nil, &ServerError{
				StatusCode: resp.StatusCode,
				Message:    fmt.Sprintf("server error (%d): %s", resp.StatusCode, strings.TrimSpace(string(rawBody))),
			}
		}

		return nil, formatStreamError(resp.Status, body, rawBody)
	}

	s := &responsesStream{
		ctx:           ctx,
		resp:          resp,
		lineCh:        make(chan sseLine, 64),
		readerDone:    make(chan struct{}),
		stopCh:        make(chan struct{}),
		outputMetaKey: outputMetaKey,
		streamID:      streamID,
		accessToken:   apiKey,
		observer:      observer,
		customTools:   customTools(tools),
		toolCallArgs:  make(map[string]string),
		toolCallInfo: make(map[string]struct {
			Index int
			Name  string
			ID    string
		}),
	}

	go s.readLoop()
	return s, nil
}

func (s *responsesStream) readLoop() {
	defer close(s.readerDone)
	defer close(s.lineCh)
	reader := bufio.NewReaderSize(s.resp.Body, 64*1024)
	for {
		lineRaw, err := reader.ReadString('\n')
		if err != nil {
			select {
			case s.lineCh <- sseLine{line: lineRaw, err: err}:
			case <-s.stopCh:
			}
			return
		}
		select {
		case s.lineCh <- sseLine{line: lineRaw}:
		case <-s.stopCh:
			return
		}
		if isSSEDoneLine(lineRaw) {
			return
		}
	}
}

func (s *responsesStream) Close() error {
	s.closeOnce.Do(func() {
		close(s.stopCh)
		if s.resp != nil && s.resp.Body != nil {
			_ = s.resp.Body.Close()
		}
	})
	select {
	case <-s.readerDone:
	case <-time.After(streamCloseGrace):
	}
	return nil
}

func (s *responsesStream) Recv() (StreamEvent, error) {
	for {
		if s.completed {
			return s.handleFinalEvent()
		}
		payload, err := s.readSSEPayload()
		if err != nil {
			if errors.Is(err, io.EOF) {
				debugtrace.Log("provider.stream_end", map[string]any{
					"protocol":  "responses",
					"stream_id": s.streamID,
					"reason":    "eof",
				})
				return s.handleFinalEvent()
			}
			debugtrace.Log("provider.stream_error", map[string]any{
				"protocol":  "responses",
				"stream_id": s.streamID,
				"error":     err.Error(),
			})
			return StreamEvent{}, err
		}

		var received time.Time
		if s.observer != nil && s.observer.latency != nil {
			received = time.Now()
		}
		payload = strings.TrimSpace(payload)
		if s.requireCompletion && s.accessToken != "" {
			payload = strings.ReplaceAll(payload, s.accessToken, "[REDACTED]")
		}
		if debugtrace.Enabled() {
			debugtrace.Log("provider.sse_payload", map[string]any{
				"protocol":       "responses",
				"stream_id":      s.streamID,
				"payload_bytes":  len(payload),
				"payload_sha256": debugtrace.Digest(payload),
			})
		}
		if !s.requireCompletion && debugtrace.RawEnabled() {
			debugtrace.Raw("provider.sse_payload", map[string]any{
				"protocol":  "responses",
				"stream_id": s.streamID,
			}, payload)
		}
		if payload == "" {
			continue
		}
		if payload == "[DONE]" {
			debugtrace.Log("provider.stream_end", map[string]any{
				"protocol":  "responses",
				"stream_id": s.streamID,
				"reason":    "done_marker",
			})
			return s.handleFinalEvent()
		}

		if streamErr, isErrorEvent := parseResponsesStreamError(payload, s.resp.Header); isErrorEvent {
			debugtrace.Log("provider.responses_stream_error", map[string]any{
				"protocol":  "responses",
				"stream_id": s.streamID,
				"error":     streamErr.Error(),
			})
			return StreamEvent{}, streamErr
		}

		ev := s.parseEvent(payload, received)
		if ev == nil {
			continue
		}
		if len(ev.ToolCallDeltas) > 0 && s.observer != nil && s.observer.latency != nil {
			s.observer.latency.toolReady()
		}

		return *ev, nil
	}
}

func (s *responsesStream) readSSEPayload() (string, error) {
	dataLines := make([]string, 0, 1)

	for {
		select {
		case <-s.ctx.Done():
			s.closeOnce.Do(func() {
				close(s.stopCh)
				if s.resp != nil && s.resp.Body != nil {
					_ = s.resp.Body.Close()
				}
			})
			return "", s.ctx.Err()
		case <-s.stopCh:
			return "", io.EOF
		case sl, ok := <-s.lineCh:
			if !ok {
				return "", io.EOF
			}
			if sl.err != nil {
				if errors.Is(sl.err, io.EOF) {
					if strings.HasPrefix(sl.line, "data:") {
						dataLines = append(dataLines, strings.TrimPrefix(strings.TrimPrefix(strings.TrimRight(sl.line, "\r\n"), "data:"), " "))
					}
					if len(dataLines) > 0 {
						return strings.Join(dataLines, "\n"), nil
					}
					return "", io.EOF
				}
				return "", sl.err
			}

			line := strings.TrimRight(sl.line, "\r\n")

			switch {
			case line == "":
				if len(dataLines) > 0 {
					return strings.Join(dataLines, "\n"), nil
				}
			case strings.HasPrefix(line, ":"):
			case strings.HasPrefix(line, "data:"):
				data := strings.TrimPrefix(line, "data:")
				data = strings.TrimPrefix(data, " ")
				dataLines = append(dataLines, data)
			}
		}
	}
}

func (s *responsesStream) handleFinalEvent() (StreamEvent, error) {
	if s.requireCompletion && !s.completed {
		statusCode := http.StatusInternalServerError
		if s.resp != nil {
			statusCode = s.resp.StatusCode
		}
		return StreamEvent{}, &ServerError{
			StatusCode: statusCode,
			Message:    fmt.Sprintf("Responses inference interrupted without response.completed (HTTP %d)", statusCode),
		}
	}
	return StreamEvent{}, io.EOF
}

func (s *responsesStream) parseEvent(payload string, received time.Time) *StreamEvent {
	var raw struct {
		Type string `json:"type"`
	}

	if err := json.Unmarshal([]byte(payload), &raw); err != nil {
		debugtrace.Log("provider.parse_error", map[string]any{
			"protocol":      "responses",
			"stream_id":     s.streamID,
			"payload_bytes": len(payload),
			"error":         err.Error(),
		})
		return nil
	}
	if s.observer != nil && s.observer.latency != nil {
		s.observer.latency.observe(raw.Type, received)
	}
	debugtrace.Log("provider.responses_event", map[string]any{
		"protocol":  "responses",
		"stream_id": s.streamID,
		"type":      raw.Type,
	})

	switch raw.Type {
	case "response.output_text.delta":
		return s.parseOutputTextDelta(payload)
	case "response.output_text.done":
		return nil

	case "response.custom_tool_call_input.done":
		var input struct {
			ItemID string `json:"item_id"`
			Input  string `json:"input"`
		}
		if json.Unmarshal([]byte(payload), &input) != nil {
			return nil
		}
		return s.finishToolCall(input.ItemID, input.Input, true)
	case "response.function_call_arguments.delta":
		return s.parseFunctionCallArgsDelta(payload)
	case "response.function_call_arguments.done":
		return s.parseFunctionCallArgsDone(payload)

	case "response.output_item.added":
		return s.parseOutputItemAdded(payload)

	case "response.refusal.delta":
		return s.parseRefusalDelta(payload)

	case "response.reasoning.delta", "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
		return s.parseReasoningDelta(payload)

	case "response.completed", "response.incomplete":
		return s.parseCompletedEvent(payload, raw.Type)

	case "response.output_item.done":
		return s.parseOutputItemDone(payload)

	default:
		return nil
	}
}

func (s *responsesStream) parseOutputTextDelta(payload string) *StreamEvent {
	var raw struct {
		Delta string `json:"delta"`
	}
	if err := json.Unmarshal([]byte(payload), &raw); err != nil {
		return nil
	}
	return &StreamEvent{Content: raw.Delta}
}

func (s *responsesStream) parseRefusalDelta(payload string) *StreamEvent {
	var raw struct {
		Delta string `json:"delta"`
	}
	if err := json.Unmarshal([]byte(payload), &raw); err != nil {
		return nil
	}
	return &StreamEvent{Content: raw.Delta}
}

func (s *responsesStream) parseReasoningDelta(payload string) *StreamEvent {
	var raw struct {
		Delta string `json:"delta"`
	}
	if err := json.Unmarshal([]byte(payload), &raw); err != nil {
		return nil
	}
	if raw.Delta != "" {
		s.reasoningStreamed = true
	}
	return &StreamEvent{Reasoning: raw.Delta}
}

func (s *responsesStream) parseOutputItemAdded(payload string) *StreamEvent {
	var raw struct {
		OutputIndex int `json:"output_index"`
		Item        struct {
			Type   string `json:"type"`
			ID     string `json:"id"`
			CallID string `json:"call_id"`
			Name   string `json:"name"`
		} `json:"item"`
	}
	if err := json.Unmarshal([]byte(payload), &raw); err != nil {
		return nil
	}

	if raw.Item.Type == "function_call" || raw.Item.Type == "custom_tool_call" {
		s.toolCallInfo[raw.Item.ID] = struct {
			Index int
			Name  string
			ID    string
		}{
			Index: raw.OutputIndex,
			Name:  raw.Item.Name,
			ID:    raw.Item.CallID,
		}
	}

	return nil
}

func (s *responsesStream) parseOutputItemDone(payload string) *StreamEvent {
	var raw struct {
		Item map[string]any `json:"item"`
	}
	if err := json.Unmarshal([]byte(payload), &raw); err != nil || len(raw.Item) == 0 {
		return nil
	}
	if s.outputMetaKey != "" {
		s.outputItems = append(s.outputItems, CopyMapAny(raw.Item))
	}

	event := &StreamEvent{}
	if raw.Item["type"] == "custom_tool_call" && raw.Item["status"] != "incomplete" {
		id, _ := raw.Item["id"].(string)
		if input, ok := raw.Item["input"].(string); ok {
			if call := s.finishToolCall(id, input, true); call != nil {
				event = call
			}
		}
	}
	if itemType, _ := raw.Item["type"].(string); itemType == "reasoning" {
		if s.reasoningStreamed {
			return s.outputMetadataEvent(event)
		}
		if summary, ok := raw.Item["summary"]; ok {
			if encoded, err := json.Marshal(summary); err == nil {
				event.Reasoning = parseReasoning(encoded)
			}
		}
		if event.Reasoning == "" {
			if content, ok := raw.Item["content"]; ok {
				if encoded, err := json.Marshal(content); err == nil {
					event.Reasoning = parseReasoning(encoded)
				}
			}
		}
	}

	return s.outputMetadataEvent(event)
}

func (s *responsesStream) outputMetadataEvent(event *StreamEvent) *StreamEvent {
	if event == nil {
		event = &StreamEvent{}
	}
	if s.outputMetaKey != "" && len(s.outputItems) > 0 {
		event.ProviderMeta = map[string]any{s.outputMetaKey: CopyReasoningDetails(s.outputItems)}
	}
	if len(event.ToolCallDeltas) > 0 || event.Reasoning != "" || len(event.ProviderMeta) > 0 {
		return event
	}
	return nil
}

func (s *responsesStream) parseFunctionCallArgsDelta(payload string) *StreamEvent {
	var raw struct {
		ItemID string `json:"item_id"`
		Delta  string `json:"delta"`
	}
	if err := json.Unmarshal([]byte(payload), &raw); err != nil {
		return nil
	}

	accumulated := raw.Delta
	if existing, ok := s.toolCallArgs[raw.ItemID]; ok {
		accumulated = existing + raw.Delta
	}
	s.toolCallArgs[raw.ItemID] = accumulated
	return nil
}

func (s *responsesStream) parseFunctionCallArgsDone(payload string) *StreamEvent {
	var raw struct {
		ItemID    string `json:"item_id"`
		Arguments string `json:"arguments"`
	}
	if err := json.Unmarshal([]byte(payload), &raw); err != nil {
		return nil
	}

	args := raw.Arguments
	if accumulated, hasAccumulated := s.toolCallArgs[raw.ItemID]; hasAccumulated && accumulated != "" {
		args = accumulated
		delete(s.toolCallArgs, raw.ItemID)
	}

	return s.finishToolCall(raw.ItemID, args, false)
}

func (s *responsesStream) finishToolCall(id, args string, custom bool) *StreamEvent {
	info, ok := s.toolCallInfo[id]
	if !ok {
		return nil
	}
	delete(s.toolCallInfo, id)
	kind := "function"
	if custom {
		kind = "custom"
		if spec := s.customTools[info.Name]; spec != nil && spec.DecodeInput != nil {
			args = spec.DecodeInput(args)
		}
	}

	return &StreamEvent{
		ToolCallDeltas: []ToolCallDelta{{
			Index:             info.Index,
			ID:                info.ID,
			Type:              kind,
			FunctionName:      info.Name,
			FunctionArguments: args,
		}},
	}
}

func (s *responsesStream) parseCompletedEvent(payload, kind string) *StreamEvent {
	var raw struct {
		Response struct {
			Output         []map[string]any  `json:"output"`
			VQEngine       map[string]any    `json:"vqengine"`
			Usage          tokenUsagePayload `json:"usage"`
			PromptCacheKey string            `json:"prompt_cache_key"`
		} `json:"response"`
	}
	if err := json.Unmarshal([]byte(payload), &raw); err != nil {
		return nil
	}

	if kind == "response.incomplete" && len(raw.Response.VQEngine) == 0 {
		return nil
	}
	usage := raw.Response.Usage.normalized()
	s.completed = true
	if s.observer != nil && s.observer.Complete != nil {
		s.observer.Complete(raw.Response.PromptCacheKey, usage)
	}
	event := &StreamEvent{Usage: usage}
	if usage != nil {
		event.TotalTokens = usage.TotalTokens
	}
	if s.outputMetaKey != "" {
		output := raw.Response.Output
		if len(output) == 0 {
			output = s.outputItems
		}
		if len(output) > 0 {
			event.ProviderMeta = map[string]any{s.outputMetaKey: CopyReasoningDetails(output)}
		}
	}
	event.setVQEngineTelemetry(raw.Response.VQEngine)
	if s.observer != nil && s.observer.latency != nil {
		if event.ProviderMeta == nil {
			event.ProviderMeta = make(map[string]any)
		}
		event.ProviderMeta["codex_latency"] = s.observer.latency.finish(s.resp.Proto)
	}
	if event.Usage != nil || len(event.ProviderMeta) > 0 {
		return event
	}
	return nil
}

func (p *responsesProvider) StreamChat(ctx context.Context, req ChatRequest) (ChatStream, error) {
	token, err := p.resolveToken(ctx)
	if err != nil {
		return nil, err
	}
	body, err := BuildResponsesBody(req, OpenAIRequestOptions{
		ForceStream:       true,
		IncludeUsage:      true,
		ProviderExtraBody: p.extraBody,
		RequestExtraBody:  req.ExtraBody,
	})
	if err != nil {
		return nil, err
	}

	return streamResponses(
		ctx,
		p.httpClient,
		p.apiURL,
		token,
		body,
		nil,
		"",
		nil,
		req.Tools,
	)
}
