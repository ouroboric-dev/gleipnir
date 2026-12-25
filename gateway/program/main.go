// Command ygg-gateway is the gateway of Claude Code (change credential-gateway-claude-code). It runs outside the
// sandbox, holds the token and checks what a session sends. It uses the standard library only: its source is what
// the image is built from.
//
//	ygg-gateway -network <the run's internal network, such as 10.89.3.0/24> -port <port>
//
// It is fed over standard input and answers over standard output, one JSON object a line (feed.go). The token comes
// there and nowhere else. This build passes no request yet.
package main

import (
	"flag"
	"fmt"
	"io"
	"net/netip"
	"os"
	"sync"
	"time"
)

// The reasons for which the program ends. Standard error holds one of them, and no other text of the program's: who
// starts it shows a reason only when it is one of these. None of them quotes anything that the program was given.
const (
	badArguments = "the arguments are wrong: they are -network, an IPv4 network, and -port"
	openMemory   = "its memory cannot be closed to other processes"
	badFirst     = "the first line is not the token"
	badToken     = "credentials.claude is not a token: it needs at least 20 printable ASCII characters and no space"
	secondToken  = "a second token"
	badLine      = "a line that is not one of the protocol's"
	usedAgain    = "a placeholder that was used"
	liveAgain    = "a session that is there already"
	noAddress    = "the machine has no one address in the network"
	noListener   = "it cannot listen, or stopped listening"
	silent       = "no line for too long"
	inputClosed  = "standard input closed"
)

// silence is how long the program waits for a line before it ends.
const silence = 8 * time.Second

// silenceOverride is empty in every build of the image. A test sets it at link time (-X main.silenceOverride=700ms)
// to wait less; it can only shorten the time, and no flag, variable or line can set it.
var silenceOverride string

func silenceFor(override string) time.Duration {
	if d, err := time.ParseDuration(override); err == nil && d > 0 && d < silence {
		return d
	}
	return silence
}

var ending sync.Once

// end writes the reason and ends the process, which cuts every open request. It ends after a second also when nobody
// takes the reason: a write to a full pipe waits for its reader.
func end(code int, reason string) {
	ending.Do(func() {
		written := make(chan struct{})
		go func() {
			fmt.Fprintln(os.Stderr, "ygg-gateway: "+reason)
			close(written)
		}()
		select {
		case <-written:
		case <-time.After(time.Second):
		}
		os.Exit(code)
	})
}

func main() {
	// Before anything is read: what comes on standard input is in this memory afterwards.
	if err := closeMemory(); err != nil {
		end(1, openMemory)
	}
	network, port, ok := arguments(os.Args[1:])
	if !ok {
		end(2, badArguments)
	}
	code, reason := newGateway(network, port, os.Stdout).feed(os.Stdin, silenceFor(silenceOverride))
	end(code, reason)
}

func arguments(args []string) (netip.Prefix, uint16, bool) {
	flags := flag.NewFlagSet("ygg-gateway", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	cidr := flags.String("network", "", "")
	port := flags.Uint("port", 0, "")
	if flags.Parse(args) != nil || flags.NArg() != 0 || *port < 1 || *port > 65535 {
		return netip.Prefix{}, 0, false
	}
	network, err := netip.ParsePrefix(*cidr)
	if err != nil || !network.Addr().Is4() {
		return netip.Prefix{}, 0, false
	}
	return network.Masked(), uint16(*port), true
}
