// Command ygg-gateway is the gateway of one endpoint, where a run's models are served (changes
// credential-gateway-claude-code and model-endpoints). It runs outside the sandbox, holds the endpoint's credential and
// checks what a session sends. It uses the standard library only: its source is what the image is built from.
//
//	ygg-gateway -network <the run's internal network, such as 10.89.3.0/24> -port <port> -lists <a file of lists>...
//
// There is one file of lists for Claude Code, and one for each other program at each kind of endpoint.
//
// It is fed over standard input and answers over standard output, one JSON object a line (feed.go). The first
// line names the endpoint and holds its credential (endpoint.go), which comes there and nowhere else. A request of a
// live session whose body is on the lists goes to the endpoint with the credential (pass.go).
package main

import (
	"flag"
	"fmt"
	"io"
	"log"
	"net/netip"
	"os"
	"slices"
	"sync"
	"time"
)

// The reasons for which the program ends. Standard error holds one of them, and no other text of the program's: who
// starts it shows a reason only when it is one of these. None of them quotes anything that the program was given.
const (
	badArguments = "the arguments are wrong: they are -network, an IPv4 network, -port and -lists"
	badLists     = "the lists cannot be loaded"
	openMemory   = "its memory cannot be closed to other processes"
	badFirst     = "the first line is not an endpoint"
	badToken     = "the endpoint's credential is not one: it needs at least 20 printable ASCII characters and no space"
	badAddress   = "the endpoint's address is not in its one form"
	knownAddress = "an address for an endpoint that the program knows"
	plainAddress = "an address without https, for a credential or in a strict run"
	secondFirst  = "a second endpoint"
	noKind       = "it has no lists for this kind of endpoint, so no session could send anything"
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

// These are empty in every build of the image. A test sets them at link time (-X main.silenceOverride=700ms), and no
// flag, variable or line can. The times can only be made shorter. A stand-in takes the place of a known
// endpoint with another port, and of any with an authority of its own, a certificate in base64, or with another socket.
var silenceOverride, bodyOverride, checkOverride, headerOverride, portOverride, authorityOverride, socketOverride,
	smallOverride, againOverride, askOverride string

func shorten(override string, d time.Duration) time.Duration {
	if o, err := time.ParseDuration(override); err == nil && o > 0 && o < d {
		return o
	}
	return d
}

func silenceFor(override string) time.Duration { return shorten(override, silence) }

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

// clearEnvironment takes away what of the environment changes how Go's TLS and HTTP work: the files and folders of
// the authorities that are trusted, and the settings of GODEBUG, which Go takes again when it changes. No proxy of the
// environment is used in any case (pass.go).
func clearEnvironment() {
	for _, name := range []string{"SSL_CERT_FILE", "SSL_CERT_DIR", "GODEBUG"} {
		os.Unsetenv(name)
	}
}

func main() {
	clearEnvironment() // before anything can read the authorities
	// Before anything is read: what comes on standard input is in this memory afterwards.
	if err := closeMemory(); err != nil {
		end(1, openMemory)
	}
	log.SetOutput(io.Discard) // what Go's libraries would log can hold the provider's bytes; standard error is for the reason
	network, port, files, ok := arguments(os.Args[1:])
	if !ok {
		end(2, badArguments)
	}
	var lists []*Lists
	for _, file := range files {
		b, err := os.ReadFile(file)
		if err != nil {
			end(1, badLists)
		}
		l, err := Load(b)
		if err != nil || slices.ContainsFunc(lists, func(o *Lists) bool { return o.kind == l.kind && o.program == l.program }) {
			end(1, badLists)
		}
		lists = append(lists, l)
	}
	g := newGateway(network, port, lists, os.Stdout)
	code, reason := g.feed(os.Stdin, silenceFor(silenceOverride))
	end(code, reason)
}

func arguments(args []string) (netip.Prefix, uint16, []string, bool) {
	flags := flag.NewFlagSet("ygg-gateway", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	cidr := flags.String("network", "", "")
	port := flags.Uint("port", 0, "")
	var lists []string
	flags.Func("lists", "", func(file string) error { lists = append(lists, file); return nil })
	if flags.Parse(args) != nil || flags.NArg() != 0 || *port < 1 || *port > 65535 || len(lists) == 0 {
		return netip.Prefix{}, 0, nil, false
	}
	network, err := netip.ParsePrefix(*cidr)
	if err != nil || !network.Addr().Is4() {
		return netip.Prefix{}, 0, nil, false
	}
	return network.Masked(), uint16(*port), lists, true
}
