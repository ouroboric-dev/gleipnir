//go:build linux

package main

import (
	"bufio"
	"crypto/tls"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// A value of anthropic-beta with a space that no header takes off is not a listed one: it would go on as it came.
func TestWhatIsCheckedIsWhatIsSent(t *testing.T) {
	provider := stand(t, okay)
	g := fed(t, "")
	p := g.begin("a")
	if r := g.post(p, toMessages, good, "Anthropic-Beta", "effort-2025-11-24\u00a0"); r.status != 403 {
		t.Errorf("got %d %s", r.status, r.body)
	}
	if n := len(provider.took()); n != 0 {
		t.Errorf("the stand-in took %d requests", n)
	}
}

// The environment names no authority: the program trusts what its machine holds.
func TestTheEnvironmentNamesNoAuthority(t *testing.T) {
	folder := t.TempDir()
	file := filepath.Join(folder, "made-up.pem")
	if err := os.WriteFile(file, testAuthority.pem, 0o600); err != nil {
		t.Fatal(err)
	}
	// Linked to the stand-in's port and to no authority: it trusts the machine's.
	bin := buildLinked(t, "-X main.portOverride="+strconv.Itoa(standPort), raceBuild)
	for _, variable := range []string{"SSL_CERT_FILE=" + file, "SSL_CERT_DIR=" + folder} {
		name, _, _ := strings.Cut(variable, "=")
		t.Run(name, func(t *testing.T) {
			provider := stand(t, okay)
			port := freePort(t)
			cmd := command(bin, "127.0.0.1/32", port)
			cmd.Env = []string{variable}
			g := run(t, cmd, port)
			g.ready()
			g.beats(200 * time.Millisecond)
			if r := g.post(g.begin("a"), toMessages, good); r.status != 502 {
				t.Errorf("the authority that the environment names is trusted: %d %s", r.status, r.body)
			}
			g.next("cut")
			if n := len(provider.took()); n != 0 {
				t.Errorf("the stand-in took %d requests", n)
			}
		})
	}
}

// What Go's libraries log can hold the provider's bytes. Go's client logs what comes on a connection that waits for
// its next request, and standard error is for the reason alone.
func TestGoLogsNothing(t *testing.T) {
	const marker = "made-up-bytes-of-the-provider"
	l, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(standPort))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	cert := testAuthority.leaf("api.anthropic.com")
	sent := make(chan struct{})
	go func() {
		c, err := l.Accept()
		if err != nil {
			return
		}
		s := tls.Server(c, &tls.Config{Certificates: []tls.Certificate{cert}})
		defer s.Close()
		req, err := http.ReadRequest(bufio.NewReader(s))
		if err != nil {
			return
		}
		io.Copy(io.Discard, req.Body)
		io.WriteString(s, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")
		time.Sleep(300 * time.Millisecond)
		io.WriteString(s, marker+" with no request before it")
		close(sent)
		time.Sleep(2 * time.Second)
	}()
	g := fed(t, "")
	if r := g.post(g.begin("a"), toMessages, good); r.body != "ok" {
		t.Fatalf("got %+v", r)
	}
	<-sent
	time.Sleep(300 * time.Millisecond)
	g.in.Close()
	g.wait()
	if errs := g.stderr.String(); errs != "ygg-gateway: standard input closed\n" {
		t.Errorf("standard error = %q; want the reason alone", errs)
	}
	if strings.Contains(g.stdout.String(), marker) {
		t.Error("standard output holds the provider's bytes")
	}
	// What Go's server logs goes to a logger of its own.
	if w := (&gateway{}).server().ErrorLog; w == nil || w == log.Default() || w.Writer() != io.Discard {
		t.Error("Go's server logs somewhere")
	}
}
