// Package adapters is the list of agent adapters, in the order the schema names them (agent adapters spec §3.3).
package adapters

import (
	"github.com/ouroboric-dev/gleipnir/claudecode"
	"github.com/ouroboric-dev/gleipnir/opencode"
	"github.com/ouroboric-dev/gleipnir/pi"
	"github.com/ouroboric-dev/gleipnir/scripted"
	"github.com/ouroboric-dev/gungnir/agent"
)

// All is every adapter this build holds.
var All = agent.Registry{claudecode.Spec(), opencode.Spec(), pi.Spec(), scripted.Spec()}
