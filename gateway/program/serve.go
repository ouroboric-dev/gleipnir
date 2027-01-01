package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The limits on connections (R11 limits what a session has open; these hold also for who has no placeholder). Each
// sandbox reaches the program from an address of its own, so one sandbox that opens all it may shuts out no other.
const (
	maxFromOne     = 64              // connections from one address; a session has at most 4 requests open
	maxConnections = 1024            // and in all
	headerTime     = 5 * time.Second // for the head of a request
	headerBytes    = 8 << 10         // of the head; Go's server adds 4 KiB to it. A session's head is below 2 KiB
)

// gateway holds what the input gave and the sessions that are live.
type gateway struct {
	network   netip.Prefix
	port      uint16
	lists     map[string]*Lists // by the kind of the endpoint and the program
	endpoint  *endpoint         // set by the first line, before the program listens, as is the way to it
	transport *http.Transport
	listening bool // of the reader of the input alone

	outMu sync.Mutex
	out   io.Writer

	mu        sync.Mutex
	addresses []netip.Addr        // where the endpoint is; none when it has a socket; the slice is replaced, never changed
	live      map[string]*session // by name
	used      map[[sha256.Size]byte]bool
	given     []string // every placeholder, to take out of the names that are shown
	confirm   *confirmation
	asking    sync.Mutex // held by the small request that ygg asked for
}

// session is one try of one session.
type session struct {
	name        string
	placeholder [sha256.Size]byte // its hash, so that a comparison takes the same time whatever is given
	program     string            // the agent that runs in it
	models      []string
	ctx         context.Context // ends with the session
	cancel      context.CancelFunc
	open        map[net.Conn]bool // the connections of its open requests
	handlers    sync.WaitGroup    // "ended" waits for them

	requests int   // whose bodies are taken
	held     int64 // the bytes of those bodies
	counts   map[tally]int
	last     *answer
	spent    spent // the sum of what its answers of openai cost
	signed   bool  // an answer held signed reasoning that its program would not send back
}

func newGateway(network netip.Prefix, port uint16, lists []*Lists, out io.Writer) *gateway {
	g := &gateway{network: network, port: port, lists: map[string]*Lists{}, out: out, live: map[string]*session{}, used: map[[sha256.Size]byte]bool{}}
	for _, l := range lists {
		g.lists[l.kind+" "+l.program] = l
	}
	return g
}

// beginSession adds a session. A placeholder serves one try of one session, so none is taken twice. It says "begun"
// once a request with the placeholder is accepted: at once, or when the program starts to listen.
func (g *gateway) beginSession(name, placeholder, program string, models []string) string {
	sum := sha256.Sum256([]byte(placeholder))
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.used[sum] {
		return usedAgain
	}
	if g.live[name] != nil {
		return liveAgain
	}
	g.used[sum] = true
	g.given = append(g.given, placeholder)
	s := &session{name: name, placeholder: sum, program: program, models: models, open: map[net.Conn]bool{}, counts: map[tally]int{}}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	g.live[name] = s
	if g.listening {
		g.begun(name)
	}
	return ""
}

func (g *gateway) begun(name string) { g.report("begun", map[string]string{"name": name}) }

// endSession takes the session's placeholder and cuts its open requests. It says "ended" once they are done with: no
// request of the session is sent after that, though a dial that began before may finish. It does not wait itself: the
// input goes on.
func (g *gateway) endSession(name string) {
	g.mu.Lock()
	s := g.live[name]
	if s != nil {
		delete(g.live, name)
		s.cancel()
		for c := range s.open {
			c.Close()
		}
	}
	g.mu.Unlock()
	if s == nil {
		// Without counts and a last answer: it cannot be read as a session that had none.
		g.report("ended", map[string]any{"name": name, "unknown": true})
		return
	}
	go func() {
		s.handlers.Wait()
		g.mu.Lock()
		said := map[string]any{"name": name, "counts": s.counted(), "last": s.last}
		if g.endpoint.kind != kindClaude {
			said["spent"] = s.spent
		}
		g.mu.Unlock()
		g.report("ended", said)
	}()
}

// take returns the live session whose placeholder the authorization holds, and counts c among its open requests; nil
// for none. It compares with every live session, each time in constant time.
func (g *gateway) take(authorization []string, c net.Conn) *session {
	if len(authorization) != 1 {
		return nil
	}
	placeholder, ok := strings.CutPrefix(authorization[0], "Bearer ")
	if !ok {
		return nil
	}
	sum := sha256.Sum256([]byte(placeholder))
	g.mu.Lock()
	defer g.mu.Unlock()
	var found *session
	for _, s := range g.live {
		if subtle.ConstantTimeCompare(sum[:], s.placeholder[:]) == 1 {
			found = s
		}
	}
	if found != nil {
		found.open[c] = true
		found.handlers.Add(1)
	}
	return found
}

func (g *gateway) release(s *session, c net.Conn) {
	g.mu.Lock()
	delete(s.open, c)
	g.mu.Unlock()
	s.handlers.Done()
}

// beat starts to listen at the first beat that follows the endpoint and its addresses. A socket needs none.
func (g *gateway) beat() string {
	if g.listening || len(g.addresses) == 0 && !g.endpoint.socket {
		return ""
	}
	own, ok := ownAddress(g.network)
	if !ok {
		return noAddress
	}
	l, err := net.Listen("tcp4", net.JoinHostPort(own.String(), strconv.Itoa(int(g.port))))
	if err != nil {
		return noListener
	}
	g.listening = true
	go func() {
		g.server().Serve(&inside{Listener: l, network: g.network, from: map[netip.Addr]int{}})
		end(1, noListener)
	}()
	g.report("ready", struct{}{})
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, name := range slices.Sorted(maps.Keys(g.live)) {
		g.begun(name)
	}
	return ""
}

// ownAddress returns the address of this machine in the network, when there is exactly one.
func ownAddress(network netip.Prefix) (netip.Addr, bool) {
	addresses, err := net.InterfaceAddrs()
	if err != nil {
		return netip.Addr{}, false
	}
	var own []netip.Addr
	for _, a := range addresses {
		if n, ok := a.(*net.IPNet); ok {
			if addr, ok := netip.AddrFromSlice(n.IP); ok && network.Contains(addr.Unmap()) {
				own = append(own, addr.Unmap())
			}
		}
	}
	if len(own) != 1 {
		return netip.Addr{}, false
	}
	return own[0], true
}

// inside closes, with no answer, a connection from an address outside the network and one past a limit.
type inside struct {
	net.Listener
	network netip.Prefix

	mu   sync.Mutex
	from map[netip.Addr]int // the open connections of each address
	all  int
}

func (l *inside) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if from, err := netip.ParseAddrPort(c.RemoteAddr().String()); err == nil {
			if a := from.Addr().Unmap(); l.network.Contains(a) && l.open(a) {
				return &slot{Conn: c, closed: sync.OnceFunc(func() { l.close(a) })}, nil
			}
		}
		c.Close()
	}
}

func (l *inside) open(a netip.Addr) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.from[a] >= maxFromOne || l.all >= maxConnections {
		return false
	}
	l.from[a]++
	l.all++
	return true
}

func (l *inside) close(a netip.Addr) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.from[a]--; l.from[a] == 0 {
		delete(l.from, a)
	}
	l.all--
}

// slot gives its place back when it is closed.
type slot struct {
	net.Conn
	closed func()
}

func (c *slot) Close() error {
	c.closed()
	return c.Conn.Close()
}

// CloseWrite lets Go's server end its answer before it closes, so that a sender that is still writing gets it.
func (c *slot) CloseWrite() error {
	if w, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return w.CloseWrite()
	}
	return nil
}

type connKey struct{}

func (g *gateway) server() *http.Server {
	return &http.Server{
		Handler:                      g,
		DisableGeneralOptionsHandler: true, // OPTIONS * needs a placeholder as every request does
		ReadHeaderTimeout:            shorten(headerOverride, headerTime),
		MaxHeaderBytes:               headerBytes,
		ErrorLog:                     log.New(io.Discard, "", 0), // its lines can hold what a session sent
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			return context.WithValue(ctx, connKey{}, c)
		},
	}
}

// hasLists says whether some program has lists at a kind of endpoint.
func (g *gateway) hasLists(kind string) bool {
	for _, l := range g.lists {
		if l.kind == kind {
			return true
		}
	}
	return false
}

// listsOf returns the lists of a program at the gateway's endpoint, or nil when there are none.
func (g *gateway) listsOf(program string) *Lists { return g.lists[g.endpoint.kind+" "+program] }

// refuse answers in the form of an error that the endpoint's protocol has, and closes the connection.
func (g *gateway) refuse(w http.ResponseWriter, status int, message string) {
	kind := map[int]string{400: "invalid_request_error", 401: "authentication_error", 403: "permission_error",
		408: "timeout_error", 413: "request_too_large", 502: "api_error", 503: "overloaded_error"}[status]
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Connection", "close")
	w.WriteHeader(status)
	body := map[string]any{"error": map[string]any{"message": message, "type": kind, "param": nil, "code": nil}}
	if g.endpoint.kind == kindClaude {
		body = map[string]any{"type": "error", "error": map[string]string{"type": kind, "message": message}}
	}
	json.NewEncoder(w).Encode(body)
}
