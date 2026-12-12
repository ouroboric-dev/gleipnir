// Package submit is what both agent adapters share of the typed output channel (change typed-boundaries, design
// section 3): the one MCP server a session may start, how a stream's tool results say a submit was accepted, and how
// the document of the last accepted submit is read. The server itself is ygg-submit, in the work image.
package submit

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/ouroboric-dev/gleipnir/bounded"
	"github.com/ouroboric-dev/gungnir"
)

const (
	// Server is the name of the one MCP server a session may use, and Command is the program the managed settings
	// allow it to run, with no arguments: the contract goes in the environment.
	Server  = "ygg"
	Command = "/opt/ygg/bin/ygg-submit"
	// ContractVar is the variable that tells the server which contract to check.
	ContractVar = "YGG_OUTPUT_CONTRACT"
	// MaxFile is the most bytes of a draft file that ygg-submit accepts and the adapter reads, and of the feature files
	// of a features_dir in all.
	MaxFile = 4 << 20
)

// The files of a scenarios step's workspace (ygg.scenarios/v1) that ygg-submit's rules of the scenarios read, relative
// to the session's working directory: the step patterns of its input scenario_steps (the web realm's file, one
// Cucumber Expression per line) and the OpenAPI text of its input contract. The step is a scratch node, and Odin
// keeps a scratch session's input files under inputs/ (change binding-contract-and-scenarios, CS-T16 writes them). A
// file that is not there skips its rule, with a note that names it.
const (
	ScenarioStepsFile = "inputs/scenario_steps.txt"
	BoundContractFile = "inputs/contract.yaml"
)

// accepted is what ygg-submit answers for a valid output (sandbox/assets/ygg-submit.mjs, verdict).
func accepted(contract string) string { return "accepted: the document is a valid " + contract }

// Tracker follows the submit calls of one session's stream and keeps the input of the last accepted one. A call is
// accepted when its tool result is not an error and its text is ygg-submit's acceptance of the session's contract,
// alone or followed by a note in one pair of parentheses on the same line (the prototype check adds one); anything
// else, the errors to fix included, is a refusal.
type Tracker struct {
	want    string
	pending map[string]json.RawMessage
	last    json.RawMessage
}

// NewTracker returns a tracker for a session that returns contract.
func NewTracker(contract string) *Tracker {
	return &Tracker{want: accepted(contract), pending: map[string]json.RawMessage{}}
}

// Call notes a call of the submit tool and its input, as the stream printed it.
func (t *Tracker) Call(id string, input json.RawMessage) { t.pending[id] = input }

// Result notes the tool result of the call with this id. A result of no known call changes nothing.
func (t *Tracker) Result(id, text string, isError bool) {
	input, ok := t.pending[id]
	if !ok {
		return
	}
	delete(t.pending, id)
	if !isError && t.isAcceptance(text) {
		t.last = input
	}
}

// isAcceptance tells whether text is the acceptance of the contract: exactly it, or it and " (note)" on one line.
func (t *Tracker) isAcceptance(text string) bool {
	text = strings.TrimSpace(text)
	if text == t.want {
		return true
	}
	note, ok := strings.CutPrefix(text, t.want+" (")
	return ok && strings.HasSuffix(note, ")") && !strings.Contains(note, "\n")
}

// Last is the input of the last accepted call, or nil when no call was accepted.
func (t *Tracker) Last() json.RawMessage { return t.last }

// Document is the output document of an accepted submit whose input was input: the value of its "output", byte for
// byte as the stream printed it (or, when the output is a string, the one JSON object it holds), or the bytes of the
// draft file it named, read through r, or, for an "openapi_file" (ygg.contract/v1), {"openapi": the file's text}, its
// bytes as they are, which must be UTF-8, or, for a "features_dir" (ygg.scenarios/v1), {"files": [...]}, the folder's
// feature files (Features). A file is read under the rules ygg-submit applies (relative, under out/, no .. segment, no
// NUL) and at most MaxFile bytes of it.
func Document(ctx context.Context, r gungnir.Runner, input json.RawMessage) ([]byte, error) {
	var in map[string]json.RawMessage
	if err := json.Unmarshal(input, &in); err != nil {
		return nil, fmt.Errorf("the accepted submit's input is not an object: %w", err)
	}
	out, hasOut := in["output"]
	file, hasFile := in["file"]
	openapi, hasOpenAPI := in["openapi_file"]
	features, hasFeatures := in["features_dir"]
	switch {
	case len(in) != 1 || !hasOut && !hasFile && !hasOpenAPI && !hasFeatures:
		return nil, errors.New("the accepted submit's input does not hold exactly one of output, file, openapi_file and features_dir")
	case hasFeatures:
		var dir string
		if err := json.Unmarshal(features, &dir); err != nil {
			return nil, fmt.Errorf("the accepted submit's features_dir is not a string: %w", err)
		}
		return Features(ctx, r, dir)
	case hasOpenAPI:
		text, err := readNamed(ctx, r, openapi)
		if err != nil {
			return nil, err
		}
		if !utf8.Valid(text) {
			return nil, errors.New("the submitted OpenAPI file is not UTF-8 text")
		}
		return json.Marshal(map[string]string{"openapi": string(text)})
	case hasOut:
		// A model may pass the object as a JSON string; the document is then the object the string holds.
		if s := bytes.TrimSpace(out); len(s) > 0 && s[0] == '"' {
			var str string
			if err := json.Unmarshal(s, &str); err != nil {
				return nil, fmt.Errorf("the accepted submit's output is not a JSON string: %w", err)
			}
			out = bytes.TrimSpace([]byte(str))
			if len(out) == 0 || out[0] != '{' || !json.Valid(out) {
				return nil, errors.New("the accepted submit's output is a string that does not hold one JSON object")
			}
			return out, nil
		}
		if doc := bytes.TrimSpace(out); len(doc) == 0 || doc[0] != '{' {
			return nil, errors.New("the accepted submit's output is not an object")
		}
		return out, nil
	}
	return readNamed(ctx, r, file)
}

// readNamed reads the draft that the JSON string name names.
func readNamed(ctx context.Context, r gungnir.Runner, name json.RawMessage) ([]byte, error) {
	var file string
	if err := json.Unmarshal(name, &file); err != nil {
		return nil, fmt.Errorf("the accepted submit's file is not a string: %w", err)
	}
	p, err := Path(file)
	if err != nil {
		return nil, err
	}
	return read(ctx, r, p)
}

// maxFeatureFiles is the most feature files of a features_dir that are read, one command each: the most files of
// ygg.scenarios/v1 (its schema's maxItems).
const maxFeatureFiles = 50

// Features is the document of the folder dir of feature files, as ygg-submit reads a features_dir: {"files": [...]},
// each regular .feature file of the folder, in the order of their names, named by its file name, its text its bytes as
// they are, which must be UTF-8. The folder is a path under out/, as a draft's is, and holds those files alone: a
// folder, a link, a name that ends in .feature in another case, and any other entry are each refused by name, and so is
// a folder with no file. The files hold at most MaxFile bytes in all.
func Features(ctx context.Context, r gungnir.Runner, dir string) ([]byte, error) {
	p, err := folderPath(dir)
	if err != nil {
		return nil, err
	}
	entries, err := listFolder(ctx, r, p)
	if err != nil {
		return nil, err
	}
	var wrong []string
	var names []string
	for _, e := range entries {
		switch {
		case e.kind == "link":
			wrong = append(wrong, p+"/"+e.name+" is a symbolic link")
		case e.kind == "folder":
			wrong = append(wrong, p+"/"+e.name+" is a folder")
		case !strings.HasSuffix(e.name, featureSuffix) && strings.HasSuffix(strings.ToLower(e.name), featureSuffix):
			wrong = append(wrong, p+"/"+e.name+" does not end in "+featureSuffix+", in lower case")
		case !strings.HasSuffix(e.name, featureSuffix):
			wrong = append(wrong, p+"/"+e.name+" is not a "+featureSuffix+" file")
		case e.kind != "file":
			wrong = append(wrong, p+"/"+e.name+" is not a regular file")
		default:
			names = append(names, e.name)
		}
	}
	switch {
	case len(wrong) > 0:
		return nil, fmt.Errorf("the submitted folder %s holds what is not a regular %s file: %s", p, featureSuffix, strings.Join(wrong, "; "))
	case len(names) == 0:
		return nil, fmt.Errorf("the submitted folder %s holds no %s file", p, featureSuffix)
	case len(names) > maxFeatureFiles:
		return nil, fmt.Errorf("the submitted folder %s holds %d %s files; the most is %d", p, len(names), featureSuffix, maxFeatureFiles)
	}
	type featureFile struct {
		Name string `json:"name"`
		Text string `json:"text"`
	}
	var doc struct {
		Files []featureFile `json:"files"`
	}
	total := 0
	for _, name := range names {
		text, err := read(ctx, r, p+"/"+name)
		if err != nil {
			return nil, err
		}
		if total += len(text); total > MaxFile {
			return nil, fmt.Errorf("the %s files of %s are over the limit of %d bytes in all", featureSuffix, p, MaxFile)
		}
		if !utf8.Valid(text) {
			return nil, fmt.Errorf("the submitted file %s/%s is not UTF-8 text", p, name)
		}
		doc.Files = append(doc.Files, featureFile{name, string(text)})
	}
	return json.Marshal(doc)
}

const featureSuffix = ".feature"

// folderEntry is an entry of a folder: its name and its kind, file, folder, link or other.
type folderEntry struct{ name, kind string }

// listFolder lists the folder p in the session's sandbox with guardedList, and returns its entries in the order of the
// bytes of their names.
func listFolder(ctx context.Context, r gungnir.Runner, p string) ([]folderEntry, error) {
	if r == nil {
		return nil, fmt.Errorf("the submitted folder %s can't be read: the session has no sandbox", p)
	}
	buf := bounded.NewBuffer(maxListing + 1)
	res, err := r.Run(ctx, gungnir.Cmd{Argv: []string{"sh", "-c", guardedList, "sh", p}, Stdout: buf})
	switch {
	case err != nil:
		return nil, fmt.Errorf("the submitted folder %s can't be read: %w", p, err)
	case res.ExitCode != 0:
		return nil, fmt.Errorf("the submitted folder %s can't be read: the listing exited %d", p, res.ExitCode)
	case len(buf.Bytes()) > maxListing:
		return nil, fmt.Errorf("the submitted folder %s holds too many entries to list", p)
	}
	var out []folderEntry
	for _, rec := range strings.Split(string(buf.Bytes()), "\x00") {
		if rec == "" {
			continue
		}
		kind, name, ok := strings.Cut(rec, " ")
		if !ok || name == "" {
			return nil, fmt.Errorf("the submitted folder %s can't be read: its listing holds %q, which is no entry", p, rec)
		}
		out = append(out, folderEntry{name, kind})
	}
	slices.SortFunc(out, func(a, b folderEntry) int { return strings.Compare(a.name, b.name) })
	return out, nil
}

// maxListing is the most bytes of a folder's listing: room for a thousand entries of long names.
const maxListing = 1 << 20

// guardedList is the script of the listing: the path (its $1) must resolve to a folder under out/ of the working
// directory, and each entry of it, hidden ones too, is written as its kind (file, folder, link or other), a space, its
// name and a NUL. A link is a link, never followed. A pattern that matches nothing stays as it is written, and is no
// entry.
var guardedList = `r=$(realpath -e -- "$1") && b=$(realpath .) && case "$r" in "$b"/out/*) ;; *) exit 3;; esac && ` +
	`test -d "$r" && cd "$r" || exit 3; ` +
	`for f in * .[!.]* ..?*; do ` +
	`if [ -L "$f" ]; then k=link; elif [ ! -e "$f" ]; then continue; elif [ -d "$f" ]; then k=folder; ` +
	`elif [ -f "$f" ]; then k=file; else k=other; fi; printf '%s %s\0' "$k" "$f"; done`

// folderPath cleans the path of a features_dir the way ygg-submit does, and refuses what it refuses: a draft's path,
// which may end in a slash.
func folderPath(dir string) (string, error) {
	if trimmed := strings.TrimRight(dir, "/"); trimmed != "" {
		dir = trimmed
	}
	p, err := Path(dir)
	if err != nil {
		return "", fmt.Errorf("the features_dir is not a folder under out/: %w", err)
	}
	return p, nil
}

// Path cleans the draft path of a submit the way ygg-submit does and refuses what it refuses.
func Path(file string) (string, error) {
	switch {
	case file == "":
		return "", errors.New("the draft path is empty")
	case strings.ContainsRune(file, 0) || strings.HasPrefix(file, "/"):
		return "", fmt.Errorf("the draft %q is not relative to the working directory", file)
	case strings.HasSuffix(file, "/"):
		return "", fmt.Errorf("the draft %q names no file", file)
	}
	var segs []string
	for _, s := range strings.Split(file, "/") {
		if s == ".." {
			return "", fmt.Errorf("the draft %q holds a .. segment", file)
		}
		if s != "" && s != "." {
			segs = append(segs, s)
		}
	}
	if len(segs) < 2 || segs[0] != "out" {
		return "", fmt.Errorf("the draft %q is not a file under out/", file)
	}
	return path.Join(segs...), nil
}

// guardedRead is the script of the read: the path (its $1) must resolve to a regular file under out/ of the working
// directory, so a symlink out of out/ is not followed and a FIFO or a device is not opened. The read itself is bounded
// at one byte more than the limit, to tell a file at the limit from one over it.
var guardedRead = `r=$(realpath -e -- "$1") && b=$(realpath .) && case "$r" in "$b"/out/*) ;; *) exit 3;; esac && ` +
	`test -f "$r" && exec head -c ` + strconv.Itoa(MaxFile+1) + ` -- "$r"`

// read runs the guarded, bounded read of the file in the session's sandbox.
func read(ctx context.Context, r gungnir.Runner, p string) ([]byte, error) {
	if r == nil {
		return nil, fmt.Errorf("the submitted draft %s can't be read: the session has no sandbox", p)
	}
	buf := bounded.NewBuffer(MaxFile + 1)
	res, err := r.Run(ctx, gungnir.Cmd{Argv: []string{"sh", "-c", guardedRead, "sh", p}, Stdout: buf})
	switch {
	case err != nil:
		return nil, fmt.Errorf("the submitted draft %s can't be read: %w", p, err)
	case res.ExitCode != 0:
		return nil, fmt.Errorf("the submitted draft %s can't be read: head exited %d", p, res.ExitCode)
	case len(buf.Bytes()) > MaxFile:
		return nil, fmt.Errorf("the submitted draft %s is over the limit of %d bytes", p, MaxFile)
	case len(buf.Bytes()) == 0:
		return nil, fmt.Errorf("the submitted draft %s is empty", p)
	}
	return buf.Bytes(), nil
}
