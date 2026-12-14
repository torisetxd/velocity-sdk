package provider

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// AGY can return end_turn even after an upstream failure. Only inspect the last
// step added since this prompt, never existing errors or another session's data.
type agyLog struct {
	path     string
	identity os.FileInfo
	start    int64
}

var agySessionID = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)

func watchAGY(ctx context.Context, id string) []agyLog {
	home, err := os.UserHomeDir()
	if err != nil || !agySessionID.MatchString(id) {
		return nil
	}
	var logs []agyLog
	for _, profile := range []string{"antigravity-acp", "antigravity-cli"} {
		path := filepath.Join(home, ".gemini", profile, "conversations", id+".db")
		log := agyLog{path: path, start: -1}
		info, err := os.Lstat(path)
		if err == nil {
			log.identity = info
			if !log.read(ctx, `SELECT coalesce(max(idx),-1) FROM steps`, nil, &log.start) {
				continue
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			continue
		}
		logs = append(logs, log)
	}
	return logs
}

func (l agyLog) read(ctx context.Context, query string, args []any, dest ...any) bool {
	real, err := filepath.EvalSymlinks(l.path)
	if err != nil || real != l.path {
		return false
	}
	info, err := os.Lstat(real)
	if err != nil || !info.Mode().IsRegular() || l.identity != nil && !os.SameFile(info, l.identity) {
		return false
	}
	path := filepath.ToSlash(real)
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	uri := url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro&_pragma=trusted_schema(0)&_pragma=query_only(1)&_pragma=busy_timeout(100)"}
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return false
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	return db.QueryRowContext(ctx, query, args...).Scan(dest...) == nil
}

func agyFailure(ctx context.Context, logs []agyLog) error {
	for _, log := range logs {
		var payload []byte
		// Native trajectory step 17 is CORTEX_STEP_TYPE_ERROR_MESSAGE.
		if log.read(ctx, `SELECT substr(step_payload,1,16384) FROM steps WHERE idx=(SELECT max(idx) FROM steps) AND idx>? AND step_type=17`, []any{log.start}, &payload) {
			return agyError(string(payload))
		}
	}
	return nil
}

var agyReset = regexp.MustCompile(`(?i)(?:quotaResetDelay|retryDelay|resets in)[" :\t]+([0-9.hmsµu]+)`)
var agyResetAt = regexp.MustCompile(`(?i)quotaResetTimeStamp[" :\t]+([0-9T:Z.+-]+)`)

func agyError(text string) error {
	lower := strings.ToLower(text)
	switch {
	case strings.Contains(lower, "quota_exhausted"), strings.Contains(lower, "resource_exhausted"), strings.Contains(lower, "error 429"), strings.Contains(lower, "code 429"):
		var delay time.Duration
		if match := agyReset.FindStringSubmatch(text); match != nil {
			delay, _ = time.ParseDuration(match[1])
		}
		if match := agyResetAt.FindStringSubmatch(text); match != nil {
			if at, err := time.Parse(time.RFC3339, match[1]); err == nil {
				delay = time.Until(at)
			}
		}
		msg := "acp: Antigravity quota or rate limit reached"
		if delay > 0 {
			msg += fmt.Sprintf("; resets in %s", delay.Round(time.Second))
		}
		return &RateLimitError{StatusCode: 429, RetryAfter: max(0, int(math.Ceil(delay.Seconds()))), Message: msg}
	case strings.Contains(lower, "thinking.signature"), strings.Contains(lower, "signature` in `thinking"):
		return errors.New("acp: invalid thinking signature; discarded the native session, send again to start fresh")
	case strings.Contains(lower, "validation_required"), strings.Contains(lower, "permission_denied"):
		return errors.New("acp: Antigravity denied access; verify the account with agy login")
	case strings.Contains(lower, "stream idle timeout"), strings.Contains(lower, "network issue"), strings.Contains(lower, "connection reset"), strings.Contains(lower, "unexpected eof"):
		return errors.New("acp: Antigravity connection interrupted; not replaying the turn")
	default:
		return errors.New("acp: Antigravity recorded an upstream error despite ending the turn; check the native session")
	}
}
