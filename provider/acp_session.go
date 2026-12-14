package provider

import (
	"encoding/json"
	"os"
	"strings"
)

type acpBookmark struct {
	ID      string `json:"sessionId"`
	Scope   string `json:"scope"`
	History string `json:"history"`
}

func (l *hostedLease) acpPath() string { return l.path + ".acp.json" }

func (l *hostedLease) acpState(prior []claudeTurn) acpBookmark {
	if l.path == "" || len(prior) == 0 {
		return acpBookmark{}
	}
	raw, err := os.ReadFile(l.acpPath())
	var state acpBookmark
	if err != nil || json.Unmarshal(raw, &state) != nil || state.Scope != l.scope || state.History != claudeMessagesDigest(prior) {
		return acpBookmark{}
	}
	return state
}

func (l *hostedLease) saveACP(id string, prior []claudeTurn, tail []map[string]any, reply string) error {
	if l.path == "" {
		return nil
	}
	state := acpBookmark{ID: id, Scope: l.scope, History: l.historyAfter(prior, tail, reply)}
	raw, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return writeHostedFile(l.acpPath(), raw)
}

func missingACPSession(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "session not found") || strings.Contains(msg, "unknown session") || strings.Contains(msg, "no such session")
}
