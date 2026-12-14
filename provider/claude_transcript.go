package provider

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
)

// The Claude Agent provider keeps a Claude Code transcript on disk so a run can
// resume the earlier turns of a conversation, including the thinking blocks and
// their signatures. The file is a derived cache: it is seeded from the host's
// history whenever it does not match, and losing it only costs fidelity.
const claudeTranscriptMetaSuffix = ".meta.json"

type claudeTranscriptKey struct{}

// WithClaudeTranscript tells a provider that runs an agent harness where to keep
// the conversation transcript for this run. The host owns the path and its
// lifetime; the provider owns the file's contents and its validity.
func WithClaudeTranscript(ctx context.Context, path string) context.Context {
	return context.WithValue(ctx, claudeTranscriptKey{}, strings.TrimSpace(path))
}

func claudeTranscriptFromContext(ctx context.Context) string {
	path, _ := ctx.Value(claudeTranscriptKey{}).(string)
	return strings.TrimSpace(path)
}

type claudeCheckpoint struct {
	History string `json:"history"`
	Count   int    `json:"count"`
}

type claudeTranscriptMeta struct {
	Scope       string             `json:"scope"`
	Digest      string             `json:"digest"`
	Checkpoints []claudeCheckpoint `json:"checkpoints"`
}

type claudeTranscriptRecord struct {
	ParentUUID  *string         `json:"parentUuid"`
	IsSidechain bool            `json:"isSidechain"`
	Type        string          `json:"type"`
	Message     json.RawMessage `json:"message"`
	UUID        string          `json:"uuid"`
	Timestamp   string          `json:"timestamp"`
	UserType    string          `json:"userType"`
	Cwd         string          `json:"cwd"`
	SessionID   string          `json:"sessionId"`
	Version     string          `json:"version"`
}

// claudeTranscript owns one transcript file for the lifetime of a run.
type claudeTranscript struct {
	path     string
	metaPath string
	records  []claudeTranscriptRecord
	uuids    map[string]bool
	lastUUID string
	session  string
	cwd      string
	version  string
	resumed  bool
	meta     claudeTranscriptMeta

	pendingPrompt []map[string]any
}

// Only a committed prefix can be resumed. Failed and interrupted turns never
// replace the last known-good checkpoint, including on a rewind.
func openClaudeTranscript(l *hostedLease, prior []claudeTurn, tail []map[string]any) (*claudeTranscript, error) {
	if l.path == "" {
		return nil, nil
	}
	fresh := &claudeTranscript{path: l.path, metaPath: l.path + claudeTranscriptMetaSuffix, session: uuid.NewString(), uuids: map[string]bool{}, meta: claudeTranscriptMeta{Scope: l.scope}}
	if len(prior) == 0 {
		return fresh, nil
	}
	var meta claudeTranscriptMeta
	raw, err := os.ReadFile(fresh.metaPath)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	if json.Unmarshal(raw, &meta) != nil || meta.Scope != l.scope {
		return fresh, nil
	}
	history := claudeMessagesDigest(prior)
	for i := len(meta.Checkpoints) - 1; i >= 0; i-- {
		checkpoint := meta.Checkpoints[i]
		if checkpoint.History != history || checkpoint.Count <= 0 {
			continue
		}
		data, err := os.ReadFile(l.path)
		if os.IsNotExist(err) {
			return fresh, nil
		}
		if err != nil {
			return nil, err
		}
		if fmt.Sprintf("%x", sha256.Sum256(data)) != meta.Digest {
			return fresh, nil
		}
		lines := bytes.Split(bytes.TrimSpace(data), []byte{'\n'})
		if checkpoint.Count > len(lines) {
			return fresh, nil
		}
		t := *fresh
		t.meta = meta
		t.meta.Checkpoints = meta.Checkpoints[:i+1]
		t.uuids = map[string]bool{}
		for _, line := range lines[:checkpoint.Count] {
			var record claudeTranscriptRecord
			if json.Unmarshal(line, &record) != nil || record.UUID == "" || record.SessionID == "" {
				return fresh, nil
			}
			t.records = append(t.records, record)
			t.uuids[record.UUID] = true
			t.session = record.SessionID
			t.lastUUID = record.UUID
			t.cwd = record.Cwd
			t.version = record.Version
		}
		if !claudeImagesFit(t.records, tail) {
			return fresh, nil
		}
		t.resumed = true
		return &t, nil
	}
	return fresh, nil
}

func (t *claudeTranscript) encode() ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	for _, record := range t.records {
		if err := enc.Encode(record); err != nil {
			return nil, err
		}
	}
	return buf.Bytes(), nil
}

// commitPrompt writes the noted prompt, if any, ahead of the run's own records.
func (t *claudeTranscript) commitPrompt() error {
	prompt := t.pendingPrompt
	t.pendingPrompt = nil
	if len(prompt) == 0 {
		return nil
	}
	payload, err := json.Marshal(claudeTurn{Role: "user", Content: prompt})
	if err != nil {
		return fmt.Errorf("claude agent: %w", err)
	}
	t.append("user", payload, "", "")
	return nil
}

// append records one stream message, filling in the fields Claude Code expects
// but does not send on the stream. A uuid from the stream is kept so a run that
// also appends its own copy stays deduplicable.
func (t *claudeTranscript) append(kind string, message json.RawMessage, id, timestamp string) {
	id = strings.TrimSpace(id)
	if id == "" {
		id = uuid.NewString()
	}
	timestamp = strings.TrimSpace(timestamp)
	if timestamp == "" {
		timestamp = time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	}
	record := claudeTranscriptRecord{
		IsSidechain: false,
		Type:        kind,
		Message:     message,
		UUID:        id,
		Timestamp:   timestamp,
		UserType:    "external",
		Cwd:         t.cwd,
		SessionID:   t.session,
		Version:     t.version,
	}
	if t.lastUUID != "" {
		parent := t.lastUUID
		record.ParentUUID = &parent
	}
	t.records = append(t.records, record)
	t.uuids[record.UUID] = true
	t.lastUUID = record.UUID
}

func (t *claudeTranscript) seen(id string) bool {
	return id != "" && t.uuids[id]
}

func (t *claudeTranscript) flush(history string) error {
	if len(t.records) == 0 || t.records[len(t.records)-1].Type != "assistant" {
		return nil
	}
	data, err := t.encode()
	if err != nil {
		return err
	}
	if err := writeHostedFile(t.path, data); err != nil {
		return err
	}
	t.meta.Digest = fmt.Sprintf("%x", sha256.Sum256(data))
	t.meta.Checkpoints = append(t.meta.Checkpoints, claudeCheckpoint{History: history, Count: len(t.records)})
	encoded, err := json.Marshal(t.meta)
	if err != nil {
		return err
	}
	return writeHostedFile(t.metaPath, encoded)
}

// claudeMessagesDigest fingerprints the conversation the host replayed, so a
// transcript is only resumed when it still describes the same history.
func claudeMessagesDigest(messages []claudeTurn) string {
	parts := make([]string, 0, len(messages))
	for _, message := range messages {
		role := strings.ToLower(strings.TrimSpace(message.Role))
		if role != "user" && role != "assistant" {
			continue
		}
		text := claudeContentDigest(message.Content)
		if text == "" {
			continue
		}
		if role == "user" && len(parts) > 0 && strings.HasPrefix(parts[len(parts)-1], "user:") {
			parts[len(parts)-1] += " " + text
		} else {
			parts = append(parts, role+":"+text)
		}
	}
	return claudeDigest(parts)
}

func claudeContentDigest(blocks []map[string]any) string {
	var parts []string
	for _, block := range blocks {
		switch block["type"] {
		case "text", "input_text", "output_text":
			text, _ := block["text"].(string)
			parts = append(parts, text)
		case "image":
			source, _ := json.Marshal(block["source"])
			parts = append(parts, fmt.Sprintf("[image:%x]", sha256.Sum256(source)))
		}
	}
	return claudeDigestText(strings.Join(parts, " "))
}

func decodeClaudeContent(raw json.RawMessage) any {
	if len(raw) == 0 {
		return nil
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return text
	}
	var blocks []any
	if err := json.Unmarshal(raw, &blocks); err == nil {
		return blocks
	}
	return nil
}

// claudeMessageHasToolResult reports whether a user message carries tool output
// rather than a typed prompt, which decides whether it is recorded.
func claudeMessageHasToolResult(message json.RawMessage) bool {
	var payload struct {
		Content json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(message, &payload); err != nil {
		return false
	}
	blocks, ok := decodeClaudeContent(payload.Content).([]any)
	if !ok {
		return false
	}
	for _, block := range blocks {
		fields, ok := block.(map[string]any)
		if !ok {
			continue
		}
		if kind, _ := fields["type"].(string); kind == "tool_result" {
			return true
		}
	}
	return false
}

func claudeDigestText(text string) string {
	return strings.Join(strings.Fields(text), " ")
}

func claudeDigest(parts []string) string {
	sum := sha256.New()
	for _, part := range parts {
		sum.Write([]byte(part))
		sum.Write([]byte{0})
	}
	return hex.EncodeToString(sum.Sum(nil))
}
