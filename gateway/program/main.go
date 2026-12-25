// Command ygg-gateway is the gateway of Claude Code (change credential-gateway-claude-code). It runs outside the
// sandbox, holds the token and checks what a session sends. It uses the standard library only: its source is what
// the image is built from.
package main

import (
	"fmt"
	"os"
)

// main refuses to run: the program has its lists and its check, and takes no token and passes no request yet.
func main() {
	fmt.Fprintln(os.Stderr, "ygg-gateway: this build passes no request")
	os.Exit(2)
}
