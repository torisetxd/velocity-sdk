package agent

import (
	"encoding/json"
	"strings"

	"velocitylabs.cc/sdk/provider"
)

// Native ACP calls are display-only: the external agent already executes them.
type acpProgress map[string]string

func (p *acpProgress) update(r Runner, call provider.ACPToolCall) {
	if call.ID == "" {
		return
	}
	if *p == nil {
		*p = make(acpProgress)
	}
	id := "acp-" + call.ID
	previous, seen := (*p)[id]
	if !seen {
		name := "acp"
		if kind := strings.TrimSpace(call.Kind); kind != "" {
			name += "." + kind
		}
		args, _ := json.Marshal(map[string]string{"title": call.Title})
		r.emitToolCall(ToolCall{ID: id, Name: name, Arguments: string(args)})
	}
	if seen && (previous == call.Status || acpFinished(previous)) {
		return
	}
	(*p)[id] = call.Status
	if call.Status != "" {
		r.emitToolOutput(ToolOutput{ToolCallID: id, Text: call.Status + "\n", Done: acpFinished(call.Status)})
	}
}

func acpFinished(status string) bool {
	return status == "completed" || status == "failed" || status == "cancelled"
}

func (p acpProgress) finish(r Runner) {
	for id, status := range p {
		if !acpFinished(status) {
			r.emitToolOutput(ToolOutput{ToolCallID: id, Done: true})
		}
	}
}
