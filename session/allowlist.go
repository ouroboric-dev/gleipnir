package session

import "strings"

// NeverPassed says whether a variable is one that no adapter passes to a session, whatever the task's list names: the
// key of OpenRouter, which only the gateway holds, and a proxy's variable, in either case.
func NeverPassed(name string) bool {
	switch strings.ToUpper(name) {
	case "OPENROUTER_API_KEY", "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY":
		return true
	}
	return false
}
