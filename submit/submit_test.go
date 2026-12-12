package submit

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ouroboric-dev/gungnir"
)

const contract = "ygg.review/v1"

func TestOnlyAnExactAcceptanceCounts(t *testing.T) {
	tr := NewTracker(contract)
	tr.Call("a", json.RawMessage(`{"output":{"n":1}}`))
	tr.Result("a", "ygg.review/v1: the document breaks its contract.\n/findings: is required", true)
	tr.Call("b", json.RawMessage(`{"output":{"n":2}}`))
	tr.Result("b", "accepted: the document is a valid ygg.plan/v1", false) // another contract's acceptance
	tr.Call("c", json.RawMessage(`{"output":{"n":3}}`))
	tr.Result("c", "accepted: the document is a valid ygg.review/v1", true) // isError wins
	if got := tr.Last(); got != nil {
		t.Fatalf("Last() = %s, want none", got)
	}
	tr.Call("d", json.RawMessage(`{"output":{"n":4}}`))
	tr.Result("d", "accepted: the document is a valid ygg.review/v1\n", false)
	tr.Result("unknown", "accepted: the document is a valid ygg.review/v1", false) // a result with no call
	if got := string(tr.Last()); got != `{"output":{"n":4}}` {
		t.Errorf("Last() = %s", got)
	}
}

func TestAnAcceptanceMayCarryANote(t *testing.T) {
	const ok = "accepted: the document is a valid ygg.review/v1"
	for text, want := range map[string]bool{
		ok + " (this check reads the markup of a prototype only (a note, with parentheses), so the join may refuse)": true,
		ok + " (a note)\n":           true,
		ok + " (":                    false,
		ok + " (a note) and more":    false,
		ok + " (a note\nthe errors)": false,
		ok + "x (a note)":            false,
		ok + "\n(a note)":            false,
		"accepted: the document is a valid ygg.plan/v1 (a note)":                false,
		"ygg.review/v1: the document breaks its contract.\n" + ok + " (a note)": false,
	} {
		tr := NewTracker(contract)
		tr.Call("a", json.RawMessage(`{"output":{}}`))
		tr.Result("a", text, false)
		if got := tr.Last() != nil; got != want {
			t.Errorf("%q: accepted = %v, want %v", text, got, want)
		}
	}
}

type reader struct {
	out  string
	exit int
	got  []gungnir.Cmd
}

func (r *reader) Run(_ context.Context, c gungnir.Cmd) (gungnir.ExecResult, error) {
	r.got = append(r.got, c)
	io.WriteString(c.Stdout, r.out)
	return gungnir.ExecResult{ExitCode: r.exit}, nil
}

func TestADocumentIsTheOutputWholeOrTheDraftFile(t *testing.T) {
	doc, err := Document(context.Background(), nil, json.RawMessage(`{"output":{"a": [1, 2]}}`))
	if err != nil || string(doc) != `{"a": [1, 2]}` {
		t.Errorf("inline: %q, %v", doc, err)
	}
	r := &reader{out: `{"tasks":[]}`}
	doc, err = Document(context.Background(), r, json.RawMessage(`{"file":"./out//plan.json"}`))
	if err != nil || string(doc) != `{"tasks":[]}` {
		t.Fatalf("file: %q, %v", doc, err)
	}
	if len(r.got) != 1 || !isGuardedRead(r.got[0].Argv, "out/plan.json") || r.got[0].Dir != "" {
		t.Errorf("the read = %+v", r.got)
	}
}

// An openapi_file is the text of an API contract (ygg.contract/v1): the document is {"openapi": the file's bytes},
// read under the rules of a draft, which must be UTF-8 and are kept as they are, a byte-order mark too.
func TestAnOpenAPIFileIsTheTextOfTheContract(t *testing.T) {
	const text = "\ufeffopenapi: 3.1.0\ninfo: {title: \"A \\\\ API\", version: 0.1.0}\npaths: {}\n"
	r := &reader{out: text}
	doc, err := Document(context.Background(), r, json.RawMessage(`{"openapi_file":"./out/openapi.yaml"}`))
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]string
	if err := json.Unmarshal(doc, &got); err != nil || len(got) != 1 || got["openapi"] != text {
		t.Errorf("the document = %s, %v; want {\"openapi\": the file's text}", doc, err)
	}
	if len(r.got) != 1 || !isGuardedRead(r.got[0].Argv, "out/openapi.yaml") {
		t.Errorf("the read = %+v", r.got)
	}
	for name, c := range map[string]struct {
		r     *reader
		input string
	}{
		"not UTF-8":      {&reader{out: "openapi: caf\xe9\n"}, `{"openapi_file":"out/openapi.yaml"}`},
		"outside out/":   {&reader{out: text}, `{"openapi_file":"../openapi.yaml"}`},
		"with a file":    {&reader{out: text}, `{"openapi_file":"out/openapi.yaml","file":"out/c.json"}`},
		"not a string":   {&reader{out: text}, `{"openapi_file":["out/openapi.yaml"]}`},
		"an empty file":  {&reader{}, `{"openapi_file":"out/openapi.yaml"}`},
		"over the limit": {&reader{out: strings.Repeat("x", MaxFile+1)}, `{"openapi_file":"out/openapi.yaml"}`},
	} {
		if doc, err := Document(context.Background(), c.r, json.RawMessage(c.input)); err == nil {
			t.Errorf("%s: %s; want an error", name, doc)
		}
	}
}

func TestADraftPathFollowsTheServersRules(t *testing.T) {
	for _, file := range []string{"", "/out/a.json", "../out/a.json", "out/../a.json", "out/a/../../b", "a.json", "out", "out/", "outer/a.json", "out/a\x00.json", "-c/out/a"} {
		r := &reader{out: "{}"}
		if _, err := Document(context.Background(), r, mustJSON(map[string]string{"file": file})); err == nil || len(r.got) != 0 {
			t.Errorf("file %q: err %v, ran %v; want a refusal that runs nothing", file, err, r.got)
		}
	}
}

func TestADraftThatCannotBeReadIsAnErrorWithItsReason(t *testing.T) {
	big := &reader{out: strings.Repeat("x", MaxFile+1)}
	if _, err := Document(context.Background(), big, json.RawMessage(`{"file":"out/a.json"}`)); err == nil || !strings.Contains(err.Error(), "over the limit") {
		t.Errorf("over 4 MiB: %v", err)
	}
	gone := &reader{exit: 1}
	if _, err := Document(context.Background(), gone, json.RawMessage(`{"file":"out/a.json"}`)); err == nil || !strings.Contains(err.Error(), "out/a.json") {
		t.Errorf("exit 1: %v", err)
	}
	if _, err := Document(context.Background(), &reader{}, json.RawMessage(`{"file":"out/a.json"}`)); err == nil {
		t.Error("an empty file is no document")
	}
	if _, err := Document(context.Background(), &reader{out: "{}"}, json.RawMessage(`{"file":"out/a.json","output":{}}`)); err == nil {
		t.Error("both forms")
	}
	if _, err := Document(context.Background(), nil, json.RawMessage(`{"output":[1]}`)); err == nil {
		t.Error("an output that is not an object")
	}
}

func mustJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

// isGuardedRead tells the guarded read of p: a shell script that gets the path as $1, never in the script text.
func isGuardedRead(argv []string, p string) bool {
	return len(argv) == 5 && argv[0] == "sh" && argv[1] == "-c" && strings.Contains(argv[2], "realpath") &&
		strings.Contains(argv[2], "test -f") && strings.Contains(argv[2], "head -c 4194305") && !strings.Contains(argv[2], p) &&
		argv[3] == "sh" && argv[4] == p
}

// local runs the command on this machine, in dir: the guard is a shell script, so its test runs it.
type local struct{ dir string }

func (l local) Run(ctx context.Context, c gungnir.Cmd) (gungnir.ExecResult, error) {
	cmd := exec.CommandContext(ctx, c.Argv[0], c.Argv[1:]...)
	cmd.Dir, cmd.Stdout = l.dir, c.Stdout
	err := cmd.Run()
	if ee, ok := err.(*exec.ExitError); ok {
		return gungnir.ExecResult{ExitCode: ee.ExitCode()}, nil
	}
	return gungnir.ExecResult{}, err
}

func TestTheDraftReadRefusesSymlinksAndFIFOsAndReadsAFile(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(t.TempDir(), "secret.json")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.Mkdir(filepath.Join(root, "out"), 0o755))
	must(os.WriteFile(outside, []byte(`{"secret":true}`), 0o644))
	must(os.WriteFile(filepath.Join(root, "out", "ok.json"), []byte(`{"ok":true}`), 0o644))
	must(os.Symlink(outside, filepath.Join(root, "out", "link.json")))
	must(os.Symlink(filepath.Join(root, "out", "ok.json"), filepath.Join(root, "out", "inside.json")))
	must(syscall.Mkfifo(filepath.Join(root, "out", "pipe.json"), 0o644))
	must(os.Mkdir(filepath.Join(root, "out", "sub"), 0o755))
	must(os.Symlink(t.TempDir(), filepath.Join(root, "out", "dir")))
	r := local{dir: root}
	read := func(name string) ([]byte, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return Document(ctx, r, mustJSON(map[string]string{"file": name}))
	}
	if doc, err := read("out/ok.json"); err != nil || !bytes.Equal(doc, []byte(`{"ok":true}`)) {
		t.Errorf("a plain file: %q, %v", doc, err)
	}
	if doc, err := read("out/inside.json"); err != nil || !bytes.Equal(doc, []byte(`{"ok":true}`)) {
		t.Errorf("a symlink that stays under out/: %q, %v", doc, err)
	}
	for _, name := range []string{"out/link.json", "out/pipe.json", "out/sub", "out/missing.json"} {
		if doc, err := read(name); err == nil {
			t.Errorf("%s was read: %q", name, doc)
		}
	}
	if doc, err := read("out/dir/x.json"); err == nil {
		t.Errorf("a path through a symlinked folder was read: %q", doc)
	}
}

func TestAnOutputGivenAsAJSONStringIsTheObjectItHolds(t *testing.T) {
	doc, err := Document(context.Background(), nil, mustJSON(map[string]string{"output": ` {"a": [1, 2]} `}))
	if err != nil || string(doc) != `{"a": [1, 2]}` {
		t.Errorf("Document = %q, %v; want the object the string held", doc, err)
	}
	for _, s := range []string{`not json`, `[1]`, `null`, `"{}"`, `{} {}`, `{}x`, ``} {
		if _, err := Document(context.Background(), nil, mustJSON(map[string]string{"output": s})); err == nil {
			t.Errorf("an output string %q is no one JSON object, and was taken", s)
		}
	}
}

// A features_dir is the scenarios step's folder of feature files (ygg.scenarios/v1): the document is {"files": [...]},
// every regular .feature file of the folder, in the order of their names, each named by its file name, its bytes as
// they are, which must be UTF-8. Any other entry, and an empty folder, is refused by name, as ygg-submit refuses it.
func TestAFeaturesDirIsTheFeatureFilesOfTheFolder(t *testing.T) {
	root := t.TempDir()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	write := func(rel, body string) {
		t.Helper()
		p := filepath.Join(root, filepath.FromSlash(rel))
		must(os.MkdirAll(filepath.Dir(p), 0o755))
		must(os.WriteFile(p, []byte(body), 0o644))
	}
	const a, b = "\ufeffFeature: A\r\n", "Feature: B\n  @api @S01\n"
	write("out/scenarios/b-version.feature", b)
	write("out/scenarios/a-home.feature", a)
	write("out/folder/a.feature", a)
	must(os.Mkdir(filepath.Join(root, "out", "folder", "sub.feature"), 0o755))
	write("out/link/a.feature", a)
	must(os.Symlink("a.feature", filepath.Join(root, "out", "link", "b.feature")))
	write("out/case/a.feature", a)
	write("out/case/Notes.Feature", a)
	write("out/other/a.feature", a)
	write("out/other/notes.txt", a)
	write("out/hidden/.notes", a)
	write("out/fifo/a.feature", a)
	must(syscall.Mkfifo(filepath.Join(root, "out", "fifo", "pipe.feature"), 0o644))
	write("out/latin1/a.feature", "Feature: caf\xe9\n")
	must(os.MkdirAll(filepath.Join(root, "out", "empty"), 0o755))
	r := local{dir: root}
	read := func(input string) ([]byte, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return Document(ctx, r, json.RawMessage(input))
	}
	doc, err := read(`{"features_dir":"./out//scenarios/"}`)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Files []struct{ Name, Text string }
	}
	if err := json.Unmarshal(doc, &got); err != nil || len(got.Files) != 2 ||
		got.Files[0].Name != "a-home.feature" || got.Files[0].Text != a || got.Files[1].Name != "b-version.feature" || got.Files[1].Text != b {
		t.Errorf("the document = %s, %v; want the two files in the order of their names", doc, err)
	}
	for input, want := range map[string]string{
		`{"features_dir":"out/folder"}`:                        "out/folder/sub.feature is a folder",
		`{"features_dir":"out/link"}`:                          "out/link/b.feature is a symbolic link",
		`{"features_dir":"out/case"}`:                          "out/case/Notes.Feature does not end in .feature",
		`{"features_dir":"out/other"}`:                         "out/other/notes.txt is not a .feature file",
		`{"features_dir":"out/hidden"}`:                        "out/hidden/.notes is not a .feature file",
		`{"features_dir":"out/fifo"}`:                          "out/fifo/pipe.feature is not a regular file",
		`{"features_dir":"out/latin1"}`:                        "out/latin1/a.feature is not UTF-8 text",
		`{"features_dir":"out/empty"}`:                         "out/empty holds no .feature file",
		`{"features_dir":"out/missing"}`:                       "out/missing",
		`{"features_dir":"../out/scenarios"}`:                  ".. segment",
		`{"features_dir":"out"}`:                               "not a folder under out/",
		`{"features_dir":["out/scenarios"]}`:                   "not a string",
		`{"features_dir":"out/scenarios","file":"out/a.json"}`: "exactly one of",
	} {
		if doc, err := read(input); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %s, %v; want an error that says %q", input, doc, err, want)
		}
	}
	if doc, err := read(`{"features_dir":"out/case"}`); err == nil || strings.Contains(err.Error(), "out/case/a.feature") {
		t.Errorf("a good file is named among the wrong ones: %s, %v", doc, err)
	}
	// A feature file named as its folder is read, as ygg-submit reads it.
	write("out/home.feature/home.feature", b)
	if doc, err := read(`{"features_dir":"out/home.feature"}`); err != nil || !strings.Contains(string(doc), `"name":"home.feature"`) {
		t.Errorf("a feature file named as its folder: %s, %v; want it read", doc, err)
	}
}

// A features_dir is read within two bounds: at most maxFeatureFiles files (the schema's maxItems), and MaxFile bytes
// in all. Each bound takes what is at it and refuses what is one over it.
func TestAFeaturesDirIsBounded(t *testing.T) {
	root := t.TempDir()
	write := func(rel string, body []byte) {
		t.Helper()
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, body, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 51 {
		name := fmt.Sprintf("f%02d.feature", i)
		write("out/many/"+name, []byte("Feature: A\n"))
		if i < 50 {
			write("out/fifty/"+name, []byte("Feature: A\n"))
		}
	}
	half := bytes.Repeat([]byte("#"), MaxFile/2)
	write("out/full/a.feature", half)
	write("out/full/b.feature", half)
	write("out/over/a.feature", half)
	write("out/over/b.feature", append(half, '#'))
	r := local{dir: root}
	read := func(dir string) ([]byte, error) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		return Document(ctx, r, mustJSON(map[string]string{"features_dir": dir}))
	}
	for dir, n := range map[string]int{"out/fifty": 50, "out/full": 2} {
		var got struct{ Files []struct{ Name, Text string } }
		doc, err := read(dir)
		if err == nil {
			err = json.Unmarshal(doc, &got)
		}
		if err != nil || len(got.Files) != n {
			t.Errorf("%s: %d files, %v; want its %d files read", dir, len(got.Files), err, n)
		}
	}
	for dir, want := range map[string]string{
		"out/many": "out/many holds 51 .feature files; the most is 50",
		"out/over": "the .feature files of out/over are over the limit of 4194304 bytes in all",
	} {
		if doc, err := read(dir); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %.80s, %v; want an error that says %q", dir, doc, err, want)
		}
	}
}
