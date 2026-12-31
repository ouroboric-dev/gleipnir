package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"
)

// What a session reads when the endpoint gave no answer that may pass. None of them says where the endpoint is.
const (
	aBreak      = "the connection to the endpoint broke"
	aCompressed = "the endpoint sent a compressed answer, for which nobody asked"
	aLeak       = "the endpoint's answer held the credential"
	noText      = "the endpoint's answer was no text"
	notWhole    = "the endpoint's answer was not whole"
	aLargeReply = "the endpoint's answer was too large"
)

const (
	// maxAnswer is the most of an answer that is no stream, and of what is held of a stream. JSON can take 35 times its
	// size in memory, which the program has little of for each session.
	maxAnswer = 4 << 20
	afterDone = time.Second
)

// closedHeaders name an address, which can be the host's, so that no session gets them.
var closedHeaders = []string{"Location", "Content-Location", "Refresh", "Alt-Svc"}

// badHeader says why nothing of an answer with these headers may pass, or "".
func badHeader(secret string, h http.Header) string {
	for name, values := range h {
		// A name comes here in letters of another case than the endpoint wrote.
		if secret != "" && strings.Contains(strings.ToLower(name), strings.ToLower(secret)) {
			return aLeak
		}
		// The lines of one header are read as one, and a folded line without the space that Go puts there. No space is
		// ever in the secret.
		if found, _ := seek(secret, strings.Join(strings.Fields(strings.Join(values, "")), "")); found {
			return aLeak
		}
	}
	for _, v := range h.Values("Content-Encoding") {
		if v = strings.TrimSpace(v); v != "" && !strings.EqualFold(v, "identity") {
			return aCompressed
		}
	}
	return ""
}

// seek looks for the secret in text, plain or as JSON may write it, also JSON inside JSON. When it is not there, from is
// where a part of it begins with which text ends, or the end of text.
func seek(secret, text string) (found bool, from int) {
	from = len(text)
	if secret == "" {
		return false, from
	}
	for i := range len(text) {
		if text[i] != secret[0] && text[i] != '\\' {
			continue
		}
		whole, open := begins(secret, text[i:])
		if whole {
			return true, i
		}
		if open && from == len(text) {
			from = i
		}
	}
	return false, from
}

// searchable says whether b is a text in which seek finds the secret. One that is compressed or in UTF-16 is none.
func searchable(secret string, b []byte) bool {
	return secret == "" || utf8.Valid(b) && !bytes.ContainsRune(b, 0)
}

// maxEscapes is how many backslashes may stand before one sign: JSON inside JSON inside JSON has seven.
const maxEscapes = 8

// begins says whether text begins with the secret, or ends inside of it.
func begins(secret, text string) (whole, open bool) {
	at := []int{0} // where the next sign can be: a backslash can be a sign or stand before one
	for k := range len(secret) {
		c := secret[k]
		var next []int
		add := func(p int) {
			for _, n := range next {
				if n == p {
					return
				}
			}
			next = append(next, p)
		}
		for _, p := range at {
			for n := 0; n <= maxEscapes; n++ {
				q := p + n
				if q >= len(text) {
					open = true
					break
				}
				if text[q] == c {
					add(q + 1)
				}
				if n > 0 && text[q] == 'u' {
					code := fmt.Sprintf("%04x", c)
					digits := strings.ToLower(text[q+1 : min(q+5, len(text))])
					switch {
					case digits == code:
						add(q + 5)
					case len(digits) < 4 && strings.HasPrefix(code, digits):
						open = true
					}
				}
				if text[q] != '\\' {
					break
				}
			}
		}
		if at = next; len(at) == 0 {
			return false, open
		}
	}
	return true, false
}

// events takes a stream apart into its events, and lets no event pass that holds the secret or a part of it that later
// events make whole. So an event waits until its texts went on for as long as the secret is, or ended. It waits so
// whatever it holds: if only the beginning of the secret waited, a session could have guesses written and see by the
// wait which one is right.
type events struct {
	secret string
	part   []byte // of an event that has not ended
	inLine bool
	cr     bool // the last byte was a CR, so an LF after it ends no other line
	ahead  bool // the last event passed before those that wait
	held   []waiting
	size   int               // of what is held
	tails  map[string]string // by the place of a text, its end that may be the beginning of the secret
}

type waiting struct {
	raw  []byte
	open map[string]int // the texts that may go on, and how much of each came since
}

// split takes the next bytes of the stream, and returns the events that they end. An event ends at the CR of its empty
// line, since no LF may follow: one that does comes alone, as any further empty line does.
func (e *events) split(b []byte) [][]byte {
	var out [][]byte
	for _, c := range b {
		e.part = append(e.part, c)
		if c == '\n' && e.cr {
			if e.cr = false; len(e.part) == 1 {
				out = append(out, e.part)
				e.part = nil
			}
			continue
		}
		e.cr = c == '\r'
		if c != '\n' && c != '\r' {
			e.inLine = true
			continue
		}
		if !e.inLine {
			out = append(out, e.part)
			e.part = nil
		}
		e.inLine = false
	}
	return out
}

// take takes one event, and returns the bytes that may pass now. It is false when the secret is there.
func (e *events) take(raw []byte) ([]byte, bool) {
	if e.secret == "" {
		return raw, true
	}
	if found, _ := seek(e.secret, string(raw)); found {
		return nil, false
	}
	if last := len(e.held) - 1; string(raw) == "\n" || string(raw) == "\r" { // it stays behind the event before it
		if e.ahead || last < 0 {
			return raw, true
		}
		e.held[last].raw = append(e.held[last].raw, raw...)
		e.size += len(raw)
		return nil, true
	}
	if e.ahead = isSignOfLife(raw); e.ahead {
		return raw, true // it says nothing of a guess, and a silent model may leave a text waiting for long
	}
	said := map[string]string{}
	if v, ok := readObject([]byte(data(raw))); ok {
		textsOf(v, "", said)
	}
	goesOn := false // a text of the answer is there
	for place, text := range said {
		if e.tails == nil {
			e.tails = map[string]string{}
		}
		text = e.tails[place] + text
		found, from := seek(e.secret, text)
		if found {
			return nil, false
		}
		if delete(e.tails, place); from < len(text) {
			e.tails[place] = text[from:]
		}
		goesOn = goesOn || ofAnswer(place)
	}
	open := map[string]int{}
	for place := range said {
		if ofAnswer(place) {
			open[place] = 0
		}
	}
	for _, w := range e.held {
		for place := range w.open {
			w.open[place] += len(said[place])
			if w.open[place] >= len(e.secret) || goesOn && said[place] == "" {
				delete(w.open, place)
			}
		}
	}
	e.held = append(e.held, waiting{raw, open})
	e.size += len(raw)
	var pass []byte
	for len(e.held) > 0 && len(e.held[0].open) == 0 {
		pass = append(pass, e.held[0].raw...)
		e.size -= len(e.held[0].raw)
		e.held = e.held[1:]
	}
	return pass, true
}

// isSignOfLife says whether a whole event holds nothing but comments, or is a ping of claude with nothing else in it.
func isSignOfLife(raw []byte) bool {
	text, whole := strings.CutSuffix(lineEnds.Replace(string(raw)), "\n\n")
	if !whole {
		return false
	}
	for _, line := range strings.Split(text, "\n") {
		switch name, value, _ := strings.Cut(line, ":"); name {
		case "": // a comment
		case "event":
			if strings.TrimSpace(value) != "ping" {
				return false
			}
		case "data":
			if v, _ := readObject([]byte(value)); len(v) != 1 || v["type"] != "ping" {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// rest returns what still waits, once the stream has ended.
func (e *events) rest() []byte {
	var out []byte
	for _, w := range e.held {
		out = append(out, w.raw...)
	}
	e.held, e.size = nil, 0
	return out
}

var lineEnds = strings.NewReplacer("\r\n", "\n", "\r", "\n")

// data returns the data of an event.
func data(raw []byte) string {
	var lines []string
	for _, line := range strings.Split(strings.TrimPrefix(lineEnds.Replace(string(raw)), "\ufeff"), "\n") {
		if name, value, _ := strings.Cut(line, ":"); name == "data" {
			lines = append(lines, strings.TrimPrefix(value, " "))
		}
	}
	return strings.Join(lines, "\n")
}

// readObject reads one JSON object and nothing more. Maps, and not structs, which would take a key in any letter case.
func readObject(b []byte) (map[string]any, bool) {
	if !json.Valid(b) {
		return nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var v any
	if dec.Decode(&v) != nil {
		return nil, false
	}
	m, ok := v.(map[string]any)
	return m, ok
}

// textsOf adds the texts in v to out, by their place. Parts of one text have the same place in each event: an object of
// a list is known by its own index, when it has one.
func textsOf(v any, place string, out map[string]string) {
	switch v := v.(type) {
	case string:
		if v != "" {
			out[place] += v
		}
	case []any:
		for i, item := range v {
			at := fmt.Sprintf("%s[%d]", place, i)
			if m, ok := item.(map[string]any); ok && m["index"] != nil {
				at = place + "[]" // its index comes with it
			}
			textsOf(item, at, out)
		}
	case map[string]any:
		if n, ok := v["index"].(json.Number); ok {
			place += "#" + n.String()
		}
		for name, item := range v {
			textsOf(item, place+"."+name, out)
		}
	}
}

// ofAnswer says whether the text at place is one that a model writes, piece by piece.
func ofAnswer(place string) bool {
	name := place[strings.LastIndexByte(place, '.')+1:]
	return strings.Contains(place, ".delta.") && name != "role" && name != "type" && name != "id" && name != "format"
}

func isStream(h http.Header) bool {
	kind, _, _ := mime.ParseMediaType(h.Get("Content-Type"))
	return kind == "text/event-stream"
}

// relay passes the body of an answer to send. It returns why the answer may not pass as whole, or "", and whether its
// end came. a reads an answer of openai, and is nil for claude. strictly says that only a whole answer of openai is one
// (R18). What is no stream is read to its end before a byte of it passes.
func (g *gateway) relay(res *http.Response, a *account, strictly bool, send func([]byte) error) (why string, ended bool) {
	secret := g.endpoint.credential
	if !isStream(res.Header) {
		b, err := io.ReadAll(io.LimitReader(res.Body, maxAnswer+1))
		if err != nil {
			return aBreak, false
		}
		if len(b) > maxAnswer {
			return aLargeReply, false
		}
		if !searchable(secret, b) {
			return noText, false
		}
		if found, _ := seek(secret, string(b)); found {
			return aLeak, false
		}
		if a != nil {
			v, ok := readObject(b)
			if strictly && !ok {
				return notWhole, false
			}
			a.read(v)
		}
		send(b)
		return "", true
	}
	stream := &events{secret: secret}
	piece := make([]byte, 32<<10)
	for {
		n, err := res.Body.Read(piece)
		ready := stream.split(piece[:n])
		if err == io.EOF && len(stream.part) > 0 { // the last event may lack its empty line
			ready = append(ready, stream.part)
			if text := strings.TrimSpace(data(stream.part)); strictly && text != "" && text != isDone {
				if _, ok := readObject([]byte(text)); !ok {
					return notWhole, false
				}
			}
			stream.part = nil
		}
		var pass []byte
		done, open := false, false // open says that the next byte tells whether the last event has ended
		for i, raw := range ready {
			if !searchable(secret, raw) {
				return noText, false
			}
			now, ok := stream.take(raw)
			if !ok {
				return aLeak, false
			}
			pass = append(pass, now...)
			if a == nil {
				continue
			}
			text := data(raw)
			if done = strings.TrimSpace(text) == isDone; done {
				if next := append(ready[i+1:], stream.part); raw[len(raw)-1] == '\r' { // an LF may belong to it
					if string(next[0]) == "\n" {
						pass = append(append(pass, stream.rest()...), '\n')
					}
					open = len(next[0]) == 0
				}
				break
			}
			v, _ := readObject([]byte(text))
			a.read(v)
		}
		if done || err == io.EOF {
			if strictly && !done && !a.reason {
				return notWhole, false
			}
			if send(append(pass, stream.rest()...)) == nil && done {
				// The end of the body is close, and the connection then serves the next request. Nobody waits for it for long.
				defer time.AfterFunc(afterDone, func() { res.Body.Close() }).Stop()
				if one := make([]byte, 1); open {
					if n, _ := io.ReadFull(res.Body, one); n == 1 && one[0] == '\n' {
						send(one)
					}
				}
				io.CopyN(io.Discard, res.Body, errorBytes)
			}
			return "", true
		}
		if len(pass) > 0 && send(pass) != nil {
			return "", false
		}
		if err != nil {
			return aBreak, false
		}
		if len(stream.part)+stream.size > maxAnswer {
			return aLargeReply, false
		}
	}
}

// isDone is the data of the last event of a stream of openai.
const isDone = "[DONE]"
