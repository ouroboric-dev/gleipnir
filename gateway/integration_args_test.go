//go:build sandbox

package gateway_test

import (
	"github.com/ouroboric-dev/gleipnir/claudecode"
	"github.com/ouroboric-dev/gleipnir/gateway"
)

func init() {
	gateway.ClaudeArgs = claudecode.Args
	gateway.ClaudeSession = (&claudecode.Agent{}).Run
}
