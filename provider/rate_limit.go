package provider

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

func httpRateLimitError(header http.Header, body []byte) *RateLimitError {
	return &RateLimitError{
		StatusCode: http.StatusTooManyRequests,
		RetryAfter: rateLimitRetryAfter(header, body),
		Message:    fmt.Sprintf("rate limit exceeded (429): %s", strings.TrimSpace(string(body))),
	}
}

func retrySeconds(seconds float64) int {
	const maxSeconds = min(math.MaxInt, math.MaxInt64/int64(time.Second))
	if math.IsNaN(seconds) || seconds <= 0 || seconds > float64(maxSeconds) {
		return 0
	}
	return int(math.Ceil(seconds))
}

func relativeSeconds(value string, unit time.Duration) int {
	n, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
	if err != nil {
		return 0
	}
	return retrySeconds(n * unit.Seconds())
}

func resetSeconds(value string, now time.Time) int {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	if at, err := strconv.ParseInt(value, 10, 64); err == nil {
		if at >= 1e12 {
			return retrySeconds(time.UnixMilli(at).Sub(now).Seconds())
		}
		return retrySeconds(time.Unix(at, 0).Sub(now).Seconds())
	}
	if at, err := time.Parse(time.RFC3339, value); err == nil {
		return retrySeconds(at.Sub(now).Seconds())
	}
	d, _ := time.ParseDuration(value)
	return retrySeconds(d.Seconds())
}

func rateLimitRetryAfter(h http.Header, body []byte) int {
	now := time.Now()
	if date, err := http.ParseTime(h.Get("Date")); err == nil {
		now = date
	}
	value := strings.TrimSpace(h.Get("Retry-After"))
	if seconds := relativeSeconds(value, time.Second); seconds > 0 {
		return seconds
	}
	if at, err := http.ParseTime(value); err == nil {
		if seconds := retrySeconds(at.Sub(now).Seconds()); seconds > 0 {
			return seconds
		}
	}
	for _, key := range []string{"Retry-After-Ms", "X-Ms-Retry-After-Ms"} {
		if seconds := relativeSeconds(h.Get(key), time.Millisecond); seconds > 0 {
			return seconds
		}
	}
	if seconds := bodyRetryAfter(body, now); seconds > 0 {
		return seconds
	}
	return windowRetryAfter(h, now)
}

// Codex reports plan resets inside error on HTTP 429 or response.error on SSE failures.
func bodyRetryAfter(body []byte, now time.Time) int {
	type timing struct {
		RetryAfter        json.Number `json:"retry_after"`
		RetryAfterSeconds json.Number `json:"retry_after_seconds"`
		ResetsInSeconds   json.Number `json:"resets_in_seconds"`
		ResetsAt          json.Number `json:"resets_at"`
	}
	var payload struct {
		timing
		Error    timing `json:"error"`
		Response struct {
			Error timing `json:"error"`
		} `json:"response"`
	}
	if json.Unmarshal(body, &payload) != nil {
		return 0
	}
	for _, t := range []timing{payload.Error, payload.Response.Error, payload.timing} {
		for _, n := range []json.Number{t.RetryAfter, t.RetryAfterSeconds, t.ResetsInSeconds} {
			if seconds := relativeSeconds(n.String(), time.Second); seconds > 0 {
				return seconds
			}
		}
		if seconds := resetSeconds(t.ResetsAt.String(), now); seconds > 0 {
			return seconds
		}
	}
	return 0
}

// Plans advertise multiple windows even when only one is exhausted. Wait for
// all exhausted windows, but don't wait for an unrelated weekly reset.
func windowRetryAfter(h http.Header, now time.Time) int {
	var delay, fallback int
	addWindow := func(seconds int, remaining string) {
		if remaining == "0" {
			delay = max(delay, seconds)
		} else if remaining == "" && seconds > 0 && (fallback == 0 || seconds < fallback) {
			fallback = seconds
		}
	}
	for _, prefix := range []string{"X-Codex-Primary", "X-Codex-Secondary"} {
		used := h.Get(prefix + "-Used-Percent")
		seconds := resetSeconds(h.Get(prefix+"-Reset-At"), now)
		if seconds == 0 {
			seconds = relativeSeconds(h.Get(prefix+"-Reset-After-Seconds"), time.Second)
		}
		if used == "" {
			addWindow(seconds, "")
		} else if percent, err := strconv.ParseFloat(used, 64); err == nil && percent >= 100 {
			delay = max(delay, seconds)
		}
	}
	const unified = "Anthropic-Ratelimit-Unified"
	if status := h.Get(unified + "-Status"); status == "" || status == "rejected" {
		delay = max(delay, resetSeconds(h.Get(unified+"-Reset"), now))
	}
	for _, window := range []string{"-5h", "-7d"} {
		prefix := unified + window
		utilization, _ := strconv.ParseFloat(h.Get(prefix+"-Utilization"), 64)
		if utilization >= 1 || h.Get(prefix+"-Status") == "rejected" {
			delay = max(delay, resetSeconds(h.Get(prefix+"-Reset"), now))
		}
	}
	for _, resource := range []string{"requests", "tokens", "input-tokens", "output-tokens"} {
		prefix := "Anthropic-Ratelimit-" + resource
		addWindow(resetSeconds(h.Get(prefix+"-Reset"), now), h.Get(prefix+"-Remaining"))
		addWindow(resetSeconds(h.Get("X-Ratelimit-Reset-"+resource), now), h.Get("X-Ratelimit-Remaining-"+resource))
	}
	delay = max(delay, resetSeconds(h.Get("X-Ratelimit-Reset"), now), relativeSeconds(h.Get("RateLimit-Reset"), time.Second))
	if delay == 0 {
		return fallback
	}
	return delay
}
