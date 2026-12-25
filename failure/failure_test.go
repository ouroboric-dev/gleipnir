package failure

import (
	"testing"

	"github.com/ouroboric-dev/gungnir"
)

func TestClassify(t *testing.T) {
	const (
		agent     = gungnir.FailureAgent
		transient = gungnir.FailureTransient
		quota     = gungnir.FailureQuota
	)
	cases := []struct {
		name    string
		status  int
		message string
		want    gungnir.FailureKind
	}{
		{"a rate limit", 429, "Rate limit exceeded, retry in 20s", transient},
		{"overloaded", 529, "Overloaded", transient},
		{"a server error", 502, "Bad Gateway", transient},
		{"a request timeout", 408, "Request Timeout", transient},
		{"a network error with no status", 0, "fetch failed: ECONNRESET", transient},
		{"a rate limit with no status", 0, "too many requests", transient},
		{"credits used up", 402, "Insufficient credits", quota},
		{"credits used up, reported as a 429", 429, "You have insufficient credits for this request", quota},
		{"a plan's usage limit", 0, "Claude usage limit reached. Your limit will reset at 3pm", quota},
		{"a plan's usage limit, reported as a 429", 429, "5-hour limit reached, resets 3pm", quota},
		{"a key over its credit limit", 403, "Key limit exceeded (monthly limit)", quota},
		{"a quota", 429, "You exceeded your current quota", quota},
		{"a bad request", 400, "invalid request", agent},
		{"an unauthorised key", 401, "invalid api key", agent},
		{"a not found model", 404, "model not found", agent},
		{"no status and no known words", 0, "the agent gave up", agent},
		{"nothing at all", 0, "", agent},
		{"an agent that talks about a network", 0, "I could not finish: the tests need network access and a timeout", agent},

		// What Claude Code 2.1.284 ended with, word for word, against a stand-in provider.
		{"claude-code: the five-hour quota", 429, "You've hit your session limit · resets 1:51pm (UTC)", quota},
		{"claude-code: the weekly quota", 429, "You've hit your weekly limit · resets Dec 27, 11:51pm (UTC)", quota},
		{"claude-code: the weekly Opus quota", 429, "You've hit your Opus limit · resets Dec 27, 11:51pm (UTC)", quota},
		{"claude-code: the weekly Sonnet quota", 429, "You've hit your Sonnet limit · resets Dec 27, 11:55pm (UTC)", quota},
		{"claude-code: a busy server", 429, "API Error: Server is temporarily limiting requests (not your usage limit) · Number of concurrent requests has exceeded your rate limit. Please try again later.", transient},
		{"claude-code: an overloaded server", 529, "API Error: 529 Overloaded. This is a server-side issue, usually temporary — try again in a moment. If it persists, check your inference gateway (oj-standin-provider:8106).", transient},
		{"claude-code: a connection lost", 0, "API Error: Connection to the API was lost (ECONNRESET). This is usually temporary — try again.", transient},
		{"claude-code: a connection refused", 0, "API Error: Connection refused — a firewall or proxy may be blocking it (ECONNREFUSED)", transient},
		{"no route to the host", 0, "connect: No route to host", transient},
		{"no route to the host, as a code", 0, "API Error: connect EHOSTUNREACH 10.89.0.3:8443", transient},
		{"a host's name that is not found", 0, "API Error: getaddrinfo ENOTFOUND gateway", transient},
		{"a file that is not found", 0, "ENOENT: no such file or directory", agent},
		{"no route in a refusal", 403, "No route to host", agent},
		{"claude-code: a rejected token", 401, "Failed to authenticate. API Error: 401 Invalid bearer token", agent},
		{"claude-code: no permission", 403, "Failed to authenticate. API Error: 403 Your account does not have permission to use this resource.", agent},
		{"claude-code: a path the gateway refused", 403, "Failed to authenticate. API Error: 403 ygg-gateway refused POST /v1/messages/batches, which is not on the list for Claude Code 2.1.284", agent},
		{"claude-code: a refused path that says quota", 403, "Failed to authenticate. API Error: 403 ygg-gateway refused GET /v1/organizations/quota, which is not on the list for Claude Code 2.1.284", agent},

		// A limit that is named as not the cause does not count, and what the rest of the message says does.
		{"not a quota", 429, "Too many requests. This is not a quota error.", transient},
		{"not a rate limit, with no status", 0, "This is not a rate limit.", agent},
		{"not a rate limit but the credits", 429, "This is not a rate limit: your credit balance is too low", quota},
		{"no quota at all", 429, "Your project does not have quota for this model", quota},
		{"a quota as an error code", 429, "insufficient_quota", quota},
		{"a quota beside a request path", 429, "POST /v1/messages: quota exceeded", quota},

		// Only the words of the plan's own limits count: another limit that was hit is no used-up quota.
		{"a rate limit that was hit", 429, "You've hit your rate limit", transient},
		{"an agent that talks about a session limit", 0, "I could not finish: the login test found no session limit", agent},
	}
	for _, c := range cases {
		if got := Classify(c.status, c.message); got != c.want {
			t.Errorf("%s: Classify(%d, %q) = %q, want %q", c.name, c.status, c.message, got, c.want)
		}
	}
}
