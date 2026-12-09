package provider

import (
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
)

const googleAIPlansURL = "https://one.google.com/ai"

var (
	perUserDailyMessage = regexp.MustCompile(`(?i)reached today's .*? limit`)
	perUserPerDayLimit  = regexp.MustCompile(`(?i)limit: (\d+) (?:tokens|requests) per day`)
	perUserUnsupported  = regexp.MustCompile(`(?i)not supported for per-user quota`)
	perUserScope        = regexp.MustCompile(`(?i)ACCESS_TOKEN_SCOPE_INSUFFICIENT|insufficient authentication scopes`)
	perUserBlocked      = regexp.MustCompile(`(?i)SERVICE_DISABLED|oauth client is not authorized`)
)

// classifyPerUserQuotaError turns Google AI Ultra plan failures into messages
// that say what the user can do. Per-minute 429s return nil so they keep the
// shared retry path; daily limits and models outside the plan fail at once.
func classifyPerUserQuotaError(resp *http.Response, body string) error {
	status := resp.StatusCode
	describe := func(hint string) error {
		return errors.New(strings.TrimSpace(fmt.Sprintf("%d %s %s", status, body, hint)))
	}
	switch {
	case status == http.StatusTooManyRequests:
		limit := perUserPerDayLimit.FindStringSubmatch(body)
		if limit != nil && limit[1] == "0" {
			return describe("This model is not available on the Google AI Ultra plan. Choose another model.")
		}
		if limit != nil || perUserDailyMessage.MatchString(body) {
			reset := ""
			if seconds, err := strconv.Atoi(strings.TrimSpace(resp.Header.Get("Retry-After"))); err == nil && seconds > 0 {
				minutes := (seconds + 59) / 60
				reset = fmt.Sprintf(" (resets in %dh %dm)", minutes/60, minutes%60)
			}
			return describe("Daily limit reached for this model" + reset + ": switch to another model.")
		}
	case status == http.StatusBadRequest && perUserUnsupported.MatchString(body):
		return describe("This model is not available on the Google AI Ultra plan. Choose another model.")
	case status == http.StatusUnauthorized, status == http.StatusForbidden && perUserScope.MatchString(body):
		return describe("Sign in to your Google AI Ultra plan again.")
	case status == http.StatusForbidden && perUserBlocked.MatchString(body):
		return describe("The Google AI Ultra plan is currently unavailable in this app.")
	case status == http.StatusPaymentRequired, status == http.StatusForbidden:
		return describe("Your Google account does not have an eligible Google AI Ultra plan. Upgrade at " + googleAIPlansURL + ".")
	}
	return nil
}
