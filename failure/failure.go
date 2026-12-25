// Package failure decides how a failed model session failed (spec §12), from what the provider or
// the tool reported. The answer decides what happens next: a transient failure is retried with a
// backoff, a used-up quota pauses the run, anything else is an agent failure that counts as a loop
// attempt. What this package can't tell is an agent failure: the loop is bounded, so the safe reading
// of an unknown failure is the one that counts against the attempts.
package failure

import (
	"fmt"
	"regexp"

	"github.com/ouroboric-dev/gungnir"
)

// quota matches the words providers use when a quota, a credit balance or a plan's usage limit is
// used up. A plain rate limit is not here: it clears in seconds, and is transient. So the limits a message says
// were hit are named one by one: Claude Code ends with "You've hit your session limit", or Opus or Sonnet limit.
var quota = regexp.MustCompile(`(?i)usage limit|(?:key|credit|spend|monthly|daily|weekly) limit|limit reached|reached (?:your|the) (?:\w+ )?limit|hit your (?:(?:session|opus|sonnet) )?limit|quota|insufficient (?:credits|funds)|out of credits|credit balance|billing|payment required`)

// notCause matches the parts of a message whose words are no cause: a limit the message says was not the one, as in
// Claude Code's "(not your usage limit)" for a busy server, and the path of a request it names.
var notCause = regexp.MustCompile(`(?i:\bnot (?:your|the|an?) (?:[\w-]+ )?(?:limit|quota)\b)|\b(?:GET|HEAD|POST|PUT|PATCH|DELETE) /\S*`)

// transient matches the words of a network or capacity failure that reports no status.
var transient = regexp.MustCompile(`(?i)overloaded|rate.?limit|too many requests|temporarily unavailable|ECONNRESET|ECONNREFUSED|ETIMEDOUT|EHOSTUNREACH|no route to host|EAI_AGAIN|ENOTFOUND|socket hang up|fetch failed|connection (?:reset|refused|closed)|service unavailable|bad gateway|gateway time-?out`)

// Classify returns how a session failed, given the HTTP status the provider returned (0 when none was
// reported) and the message the tool printed. Quota wins over every status, since providers report a
// used-up quota with a 429.
func Classify(status int, message string) gungnir.FailureKind {
	message = notCause.ReplaceAllString(message, "…")
	switch {
	case status == 402 || quota.MatchString(message):
		return gungnir.FailureQuota
	case status == 408 || status == 429 || status >= 500:
		return gungnir.FailureTransient
	case status == 0 && transient.MatchString(message):
		return gungnir.FailureTransient
	}
	return gungnir.FailureAgent
}

// TurnLimit is r as a session that reached its turn cap of n turns without handing back its output: failed, of kind
// turn-limit, with a summary that names the cap. Its Output, the session's last text, stays as its notes, for the
// session that asks once more (spec §5).
func TurnLimit(r gungnir.Result, n int) gungnir.Result {
	r.Status, r.Failure = gungnir.StatusFailed, gungnir.FailureTurnLimit
	r.Summary = fmt.Sprintf("the session reached its turn cap (%d turns) without handing back its output", n)
	return r
}
