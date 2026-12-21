package provider

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

type acpTask struct {
	call                       ACPToolCall
	host, daemon, internalRead bool
}
type acpActivity map[string]acpTask

var agyInternalRead = regexp.MustCompile(`(?:^|/)antigravity-cli/(?:mcp/host/(?:[^/]+\.json|instructions\.md)|brain/[^/]+/\.system_generated/steps/[0-9]+/media_[0-9]+\.[^/]+)$`)

func (a acpActivity) awaitingWake() bool {
	for _, task := range a {
		if task.host || task.daemon {
			continue
		}
		if task.call.Kind == "execute" || task.call.Title == "Run schedule" || task.call.Title == "Running schedule" {
			return true
		}
	}
	return false
}

func (s *acpStream) canSteer() bool {
	if s.lease.bridge.Steer == nil || !s.conn.init.antigravity() {
		return false
	}
	var major, minor int
	_, _ = fmt.Sscanf(strings.TrimPrefix(s.conn.init.AgentInfo.Version, "v"), "%d.%d", &major, &minor)
	return major > 1 || major == 1 && minor >= 5
}

func (a acpActivity) observe(s *acpStream, u acpUpdate) bool {
	id := u.ToolCallID
	if id == "" {
		return false
	}
	task, seen := a[id]
	task.call.ID = id
	if u.Title != "" {
		task.call.Title = u.Title
	}
	if u.Kind != "" {
		task.call.Kind = u.Kind
	}
	if u.Status != "" {
		task.call.Status = u.Status
	}
	var args struct {
		IsDaemon   bool
		ServerName string
	}
	if json.Unmarshal(u.RawInput, &args) == nil {
		task.daemon = task.daemon || args.IsDaemon
	}
	if s.lease.tools != nil && (strings.HasPrefix(task.call.Title, "Run mcp_host_") || args.ServerName == hostToolServerName) {
		task.host = true
	}
	if task.call.Kind == "read" && s.conn.init.antigravity() {
		title := strings.TrimPrefix(task.call.Title, "File ")
		task.internalRead = task.internalRead || agyInternalRead.MatchString(strings.ReplaceAll(title, `\`, "/"))
	}
	done := u.Status == "completed" || u.Status == "failed" || u.Status == "cancelled"
	if done {
		delete(a, id)
	} else {
		a[id] = task
	}
	if s.tools != nil {
		s.tools(task.call)
	}
	if !task.host && (!task.internalRead || task.call.Status == "failed" || task.call.Status == "cancelled") {
		s.push(StreamEvent{ACPTool: &task.call})
	}
	return done && seen && !task.host && len(a) == 0
}
