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

const maxBody = 32 << 20 // 32 MiB

// gateway holds what the input gave and the sessions that are live. The fields up to mu belong to the reader of the
// input alone.
type gateway struct {
	network   netip.Prefix
	port      uint16
	out       io.Writer
	token     string
	addresses []netip.Addr // where the provider is
	listening bool

	mu   sync.Mutex
	live map[string]*session // by name
	used map[[sha256.Size]byte]bool
}

// session is one try of one session.
type session struct {
	placeholder [sha256.Size]byte // its hash, so that a comparison takes the same time whatever is given
	models      []string
	open        map[net.Conn]bool // the connections of its open requests
}

func newGateway(network netip.Prefix, port uint16, out io.Writer) *gateway {
	return &gateway{network: network, port: port, out: out, live: map[string]*session{}, used: map[[sha256.Size]byte]bool{}}
}

// beginSession adds a session. A placeholder serves one try of one session, so none is taken twice. It says "begun"
// once a request with the placeholder is accepted: at once, or when the program starts to listen.
func (g *gateway) beginSession(name, placeholder string, models []string) string {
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
	g.live[name] = &session{placeholder: sum, models: models, open: map[net.Conn]bool{}}
	if g.listening {
		g.begun(name)
	}
	return ""
}

func (g *gateway) begun(name string) { g.report("begun", map[string]string{"name": name}) }

// endSession takes the session's placeholder and cuts its open requests, and then says so.
func (g *gateway) endSession(name string) {
	g.mu.Lock()
	if s := g.live[name]; s != nil {
		delete(g.live, name)
		for c := range s.open {
			c.Close()
		}
	}
	g.mu.Unlock()
	g.report("ended", map[string]string{"name": name})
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
	}
	return found
}

func (g *gateway) release(s *session, c net.Conn) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(s.open, c)
}

// beat starts to listen at the first beat that follows the token and addresses.
func (g *gateway) beat() string {
	if g.listening || len(g.addresses) == 0 {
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
		g.server().Serve(&inside{l, g.network})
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

// inside closes a connection from an address outside the network, with no answer.
type inside struct {
	net.Listener
	network netip.Prefix
}

func (l *inside) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if from, err := netip.ParseAddrPort(c.RemoteAddr().String()); err == nil && l.network.Contains(from.Addr().Unmap()) {
			return c, nil
		}
		c.Close()
	}
}

type connKey struct{}

func (g *gateway) server() *http.Server {
	return &http.Server{
		Handler:                      g,
		DisableGeneralOptionsHandler: true, // OPTIONS * needs a placeholder as every request does
		ReadHeaderTimeout:            30 * time.Second,
		MaxHeaderBytes:               64 << 10,
		ErrorLog:                     log.New(io.Discard, "", 0), // its lines can hold what a session sent
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			return context.WithValue(ctx, connKey{}, c)
		},
	}
}

func (g *gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c := r.Context().Value(connKey{}).(net.Conn)
	s := g.take(r.Header.Values("Authorization"), c)
	if s == nil {
		// Nothing of the body is read, also not to throw it away before the connection closes.
		http.NewResponseController(w).SetReadDeadline(time.Unix(1, 0))
		refuse(w, http.StatusUnauthorized, "authentication_error", "ygg-gateway refused the authorization of this request")
		return
	}
	defer g.release(s, c)
	// This build passes no request.
	io.Copy(io.Discard, http.MaxBytesReader(w, r.Body, maxBody))
	refuse(w, http.StatusServiceUnavailable, "api_error", "ygg-gateway passes no request in this build")
}

// refuse answers in the provider's form of an error, and closes the connection. message holds nothing of the request.
func refuse(w http.ResponseWriter, status int, kind, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Connection", "close")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]any{"type": "error", "error": map[string]string{"type": kind, "message": message}})
}
