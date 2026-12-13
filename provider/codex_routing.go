package provider

import (
	"encoding/json"
	"fmt"
	"strings"
)

const codexInstallationHeader = "x-codex-installation-id"

func prepareCodexMetadata(req *ChatRequest, payload map[string]any, affinity string) {
	if req.CodexWindowID == "" {
		req.CodexWindowID = fmt.Sprintf("%s:%d", affinity, max(1, req.CodexWindowNumber))
	}
	client, _ := payload["client_metadata"].(map[string]any)
	if client == nil {
		client = make(map[string]any)
	}
	client["session_id"], client["thread_id"] = affinity, affinity
	client[chatGPTWindowIDHeader] = req.CodexWindowID
	if req.TurnID != "" {
		client["turn_id"] = req.TurnID
	}
	if req.CodexParentThreadID != "" {
		client[chatGPTParentThreadHeader] = req.CodexParentThreadID
		client["x-openai-subagent"] = "collab_spawn"
	}
	if strings.TrimSpace(req.CodexTurnMetadata) == "" {
		metadata := map[string]any{"session_id": affinity, "thread_id": affinity, "window_id": req.CodexWindowID}
		if req.CodexWindowNumber > 0 {
			metadata["window_number"] = req.CodexWindowNumber
		}
		if req.TurnID != "" {
			metadata["turn_id"] = req.TurnID
		}
		if req.CodexParentThreadID != "" {
			metadata["parent_thread_id"] = req.CodexParentThreadID
		}
		if id, ok := client[codexInstallationHeader].(string); ok && id != "" {
			metadata["installation_id"] = id
		}
		data, _ := json.Marshal(metadata)
		req.CodexTurnMetadata = string(data)
	}
	client[chatGPTTurnMetadataHeader] = req.CodexTurnMetadata
	payload["client_metadata"] = client
}

func addCodexRouting(headers map[string]string, payload map[string]any, req ChatRequest, trusted bool) {
	if req.CodexAccountID != "" {
		headers["chatgpt-account-id"] = req.CodexAccountID
	}
	if req.CodexDataResidency != "" {
		headers["x-openai-internal-codex-residency"] = req.CodexDataResidency
	}
	if !trusted {
		return
	}
	client, _ := payload["client_metadata"].(map[string]any)
	if id, _ := client[codexInstallationHeader].(string); id != "" {
		headers[codexInstallationHeader] = id
	}
	if req.CodexParentThreadID != "" {
		headers["x-openai-subagent"] = "collab_spawn"
	}
	if model, _ := payload["model"].(string); model != "" {
		hint := "model=" + model
		if tier, _ := payload["service_tier"].(string); tier != "" {
			hint += ";tier=" + tier
		}
		headers["x-codex-routing-hint"] = hint
	}
	headers["x-codex-exclude"] = "tools,usage.attribution"
	headers["x-codex-exclude-stream-fields"] = "delta.sequence_number,reasoning.added.encrypted_content"
}
