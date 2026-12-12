package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ouroboric-dev/gleipnir/submit"
	"github.com/ouroboric-dev/gungnir/schema"
)

// The scenarios (ygg.scenarios/v1, change binding-contract-and-scenarios, CS-T09): ygg-submit holds its own port of
// gungnir's reader of the subset of Gherkin and of the step patterns, and these tests hold the two together on
// gungnir's corpus (schema/testdata/scenarios), read through the module at the pinned version.

// scenarioFixture is one fixture of the corpus: its label (ok/sign-up, answer/bad/unknown-step), its feature files in
// the order of their names, and the binding contract it is read with: its own contract.yaml, or answer/contract.yaml.
type scenarioFixture struct {
	label    string
	files    []schema.FeatureFile
	contract string
}

func (f scenarioFixture) doc() schema.Scenarios { return schema.Scenarios{Files: f.files} }

// scenariosCorpus returns gungnir's schema/testdata/scenarios.
func scenariosCorpus(t *testing.T) string {
	t.Helper()
	return filepath.Join(filepath.Dir(gungnirTestdata(t)), "scenarios")
}

func readText(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// scenarioFixtures reads every fixture of the corpus, of the reader (ok/, bad/) and of the answer check (answer/ok/,
// answer/bad/), as gungnir's own tests read them.
func scenarioFixtures(t *testing.T) []scenarioFixture {
	t.Helper()
	corpus := scenariosCorpus(t)
	answerContract := readText(t, filepath.Join(corpus, "answer", "contract.yaml"))
	var out []scenarioFixture
	for _, group := range []string{"ok", "bad", "answer/ok", "answer/bad"} {
		dirs, err := filepath.Glob(filepath.Join(corpus, filepath.FromSlash(group), "*"))
		if err != nil || len(dirs) == 0 {
			t.Fatalf("the corpus has no fixture in %s: %v", group, err)
		}
		for _, dir := range dirs {
			names, err := filepath.Glob(filepath.Join(dir, "*.feature"))
			if err != nil || len(names) == 0 {
				t.Fatalf("%s holds no feature file: %v", dir, err)
			}
			slices.Sort(names)
			f := scenarioFixture{label: group + "/" + filepath.Base(dir), contract: answerContract}
			for _, n := range names {
				f.files = append(f.files, schema.FeatureFile{Name: filepath.Base(n), Text: readText(t, n)})
			}
			// The corpus's rule: a fixture's own contract.yaml replaces answer/contract.yaml.
			if own, err := os.ReadFile(filepath.Join(dir, "contract.yaml")); err == nil {
				f.contract = string(own)
			} else if !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
			out = append(out, f)
		}
	}
	return out
}

// corpusSteps is the text of the corpus's step patterns, and the patterns as gungnir reads them.
func corpusSteps(t *testing.T) (string, []schema.StepPattern) {
	t.Helper()
	text := readText(t, filepath.Join(scenariosCorpus(t), "steps.txt"))
	ps, err := schema.ParseStepPatterns(text)
	if err != nil {
		t.Fatalf("steps.txt: %v", err)
	}
	return text, ps
}

// operationIDs is the binding contract's operation ids, as gungnir reads them (APIContract.Operations), in order.
func operationIDs(t *testing.T, text string) []string {
	t.Helper()
	ops, err := schema.APIContract{OpenAPI: text}.Operations()
	if err != nil {
		t.Fatalf("the contract: %v", err)
	}
	var ids []string
	for _, o := range ops {
		ids = append(ids, o.ID)
	}
	return ids
}

// gungnirReads is what gungnir's ReadAgainst says of the files, given the patterns and the operations or not: the
// scenarios as JSON, or the problems.
func gungnirReads(t *testing.T, s schema.Scenarios, steps []schema.StepPattern, ops []string) (scenarios []byte, problems []string) {
	t.Helper()
	got, err := s.ReadAgainst(steps, ops)
	if err != nil {
		var ve *schema.ValidationError
		if !errors.As(err, &ve) || ve.Contract != schema.ContractScenarios {
			t.Fatalf("ReadAgainst() = %v; want a *ValidationError of %s", err, schema.ContractScenarios)
		}
		return nil, ve.Errors
	}
	b, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	return b, nil
}

// readerSection is the part of ygg-submit.mjs that ports gungnir's reader. It is self-contained, so the test runs the
// image's own text alone, and asks it what it read, which the tool itself never says.
func readerSection(t *testing.T) string {
	t.Helper()
	const begin, end = "// ---- ygg.scenarios/v1: ", "// ---- end of ygg.scenarios/v1's reader ----"
	i, j := strings.Index(submitScript, begin), strings.Index(submitScript, end)
	if i < 0 || j < i {
		t.Fatal("ygg-submit.mjs has no section of the scenarios' reader")
	}
	return submitScript[i:j]
}

// readerHarness runs the section on the cases of its input (a file named by its first argument) and prints the
// results: of each read, the port's ReadAgainst; of each patterns file, ParseStepPatterns; of each expression, the
// pattern's NewStepPattern and Match.
const readerHarness = `
const input = JSON.parse(require('node:fs').readFileSync(process.argv[2], 'utf8'));
const reads = input.reads.map((c) => {
  let steps = null;
  if (c.steps !== null) {
    const [ps, problem] = parseStepPatterns(c.steps);
    if (problem) return { pattern_error: problem };
    steps = ps;
  }
  return readScenarios(c.files, steps, c.operations);
});
const patterns = input.patterns.map((text) => {
  const [ps, problem] = parseStepPatterns(text);
  return problem ? { error: problem } : { sources: ps.map((p) => p.source) };
});
const expressions = input.expressions.map((e) => {
  const [p, problem] = newStepPattern(e.pattern);
  return problem ? { error: problem } : { args: stepMatch(p, e.text) };
});
process.stdout.write(JSON.stringify({ reads, patterns, expressions }));
`

// readerCase is one read of the port: the files, the text of the step patterns (nil: not given) and the operations
// (nil: not given).
type readerCase struct {
	Files      []schema.FeatureFile `json:"files"`
	Steps      *string              `json:"steps"`
	Operations []string             `json:"operations"`
}

type expressionCase struct {
	Pattern string `json:"pattern"`
	Text    string `json:"text"`
}

type readerResults struct {
	Reads []struct {
		Scenarios    []schema.Scenario `json:"scenarios"`
		Problems     []string          `json:"problems"`
		PatternError string            `json:"pattern_error"`
	} `json:"reads"`
	Patterns []struct {
		Error   string   `json:"error"`
		Sources []string `json:"sources"`
	} `json:"patterns"`
	Expressions []struct {
		Error string    `json:"error"`
		Args  *[]string `json:"args"`
	} `json:"expressions"`
}

// runReader runs the port's section on the cases under node.
func runReader(t *testing.T, reads []readerCase, patterns []string, expressions []expressionCase) readerResults {
	t.Helper()
	if _, err := exec.LookPath("node"); err != nil {
		t.Fatal("node is needed for the sandbox tools' tests")
	}
	dir := t.TempDir()
	script, input := filepath.Join(dir, "reader.cjs"), filepath.Join(dir, "input.json")
	if err := os.WriteFile(script, []byte(readerSection(t)+readerHarness), 0o644); err != nil {
		t.Fatal(err)
	}
	in, err := json.Marshal(map[string]any{"reads": reads, "patterns": patterns, "expressions": expressions})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(input, in, 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "node", script, input)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("the reader's section: %v\n%s", err, stderr.String())
	}
	var res readerResults
	if err := json.Unmarshal(out, &res); err != nil {
		t.Fatalf("the reader's section printed %.200q: %v", out, err)
	}
	if len(res.Reads) != len(reads) || len(res.Patterns) != len(patterns) || len(res.Expressions) != len(expressions) {
		t.Fatalf("the reader's section answered %d, %d and %d cases; want %d, %d and %d",
			len(res.Reads), len(res.Patterns), len(res.Expressions), len(reads), len(patterns), len(expressions))
	}
	return res
}

// readConfigs are the four ways the scenarios step's check reads: with the step patterns or not, and with the binding
// contract's operations or not.
var readConfigs = []struct {
	name            string
	patterns, calls bool
}{
	{"neither", false, false},
	{"patterns", true, false},
	{"contract", false, true},
	{"both", true, true},
}

// moreScenarioCases are the reader's cases beyond the corpus, each a list of texts, one per file, named a.feature,
// b.feature and so on: what does not end the reading of a file and what does, problems listed across files, the most
// problems listed, and characters and lines the corpus does not hold.
func moreScenarioCases() [][]string {
	const one = "Feature: A\n  @api @S01\n  Scenario: One\n    When I call \"getVersion\"\n    Then the answer is 200\n"
	var many strings.Builder
	many.WriteString("Feature: Many\n")
	for i := range 60 {
		fmt.Fprintf(&many, "  @api\n  Scenario: Case %d\n    When I wave\n", i)
	}
	var calls strings.Builder
	calls.WriteString("Feature: Calls\n  Background:\n    Given I call \"getStatus\"\n")
	for i := range 3 {
		fmt.Fprintf(&calls, "  @api @S%d\n  Scenario: Call %d\n    When I call \"getVersion\"\n    And I call 'getPhoto%d'\n    And I call \"getVersion\" with:\n      \"\"\"\n      {}\n      \"\"\"\n", i+1, i, i)
	}
	return [][]string{
		{one},
		{one, one},
		{one, strings.Replace(one, "S01", "S02", 1)},
		{many.String()},
		{calls.String()},
		{"Feature: A\n  @api\n  Scenario: One\n    When I open the home page\n", "Feature: B\n  @api @S01\n  Scenario: One\n    When I wave\n    Then I wave\n"},
		{"Feature: A\n  @api @S01 @S02 @browser\n  Scenario: Two of each\n    When I wave\n  @x\n  Scenario: None\n    When I wave\n  @S01 @api\n  Scenario:\n    Then I wave\n"},
		{"Feature: A\r\n  @api @S01\r\n  Scenario: Windows\r\n    When I call \"getVersion\" with:\r\n      \"\"\"\r\n      {\"a\":\r\n        1}\r\n      \"\"\"\r\n"},
		{"Feature: A\n  @api @S01\n  Scenario: A carriage return inside\n    When I call \"x\"\r\r\n"},
		{"Feature: A\n  @api @S01\n  Scenario: Nel\n    When I wave\u0085\n"},
		{"Feature: A\n  @api @S01\n  Scenario: Ideographic\n    When I wave\u3000\n"},
		{"Feature: A\n  @api @S01\n  Scenario: Ogham\n    When I wave\u1680\n"},
		{"\ufeffFeature: A\n"},
		{"Feature: A\n  @api @S01\n  Scenario: Tab\n\tWhen\tI wave\n"},
		{"Feature: A\n  @api @S01\n  Scenario: Upper\n    WHEN I wave\n"},
		{"Feature: A\n  @api @S01\n  Scenario: After\n    When I wave\n    when I wave\n"},
		{"Feature: A\n  @api @S01\n  Scenario: Bare\n    When\n"},
		{"Feature: A\n  @api @S01\n  Scenario: Spaces\n    When   \n"},
		{"Feature: A\n  Background:\n    Given I open the home page\n  @browser @S01\n  Scenario: Empty\n  @browser @S02\n  Scenario: Full\n    Then the page says \"Hi\"\n"},
		{"Feature: A\n  @api @S01\n  Scenario: Less indented\n    When I call \"addNote\" with:\n        \"\"\"\n      a\n\t\tb\n          c\n        \"\"\"\n"},
		{"Feature: A\n  @api @S01\n  Scenario: Escapes\n    When I call \"addNote\" with:\n      \"\"\"\n      \\\"\\\"\\\"\\\"\\\" and \\\"\"\"\n      \"\"\"\n"},
		{"Feature: A\n  @api @S01\n  Scenario: Fence after a blank\n    When I call \"addNote\" with:\n\n      \"\"\"\n      x\n      \"\"\"\n"},
		{"Feature: A\n  @api @S01\n  Scenario: Two\n    When I call \"addNote\" with:\n      \"\"\"\n      x\n      \"\"\"\n      \"\"\"\n      y\n      \"\"\"\n"},
		{"Feature: A\n  Description\n  @api @S01\n\n  Scenario: Blank between\n    When I wave\n"},
		{"Feature: A\n  @api @S01\n  # a comment\n  Scenario: Comment between\n    When I wave\n"},
		{"Feature: A\n  @api @S01\n  @browser\n  Scenario: Two lines of tags\n    When I wave\n"},
		{"Feature: A\n  @api @S01\n"},
		{"Feature: A\n  @api @S01\n  Scenario: With at the end\n    When I call \"x\" with:"},
		{"# language: en\nFeature: A\n"},
		{"#language:en-US \nFeature: A\n"},
		{"Feature: A\n  @api @S01\n  Scenario: x\n    When I choose 'it\\'s' and \"\"\n    Then \"Email\" still holds 'a\\\"b'\n    And the answer is -12 'x'\n"},
		{"Feature: A\n  Scenario Outline: x\n"},
		{"Feature: A\n  @api @S01\n  Scenario: x\n    * I wave\n"},
		{"Feature: A\n  @api @S01\n  Scenario: x\n    *I wave\n"},
		{"Feature: A\n  @api @S01\n  Scenario: x\n    When I wave\n    | a |\n"},
		{"Feature: A\n  Background: x\n    Given I wave\n  Background: y\n"},
		{"Feature: A\n  @api @S01\n  Scenario: x\n    When I wave\n  Background:\n"},
		{"Feature: A\n  @api @S01\n  Scenario: x\n    When I wave\n  Feature: B\n"},
		{"Feature: A\n  @api @S01\n  Scenario: x\n    When I wave\n  @api @S02\n  Feature: B\n"},
		{"Feature: A\n  @api @S01\n  Scenario: x\n    When I wave\n  @api @S02\n  Background:\n"},
		{"Feature: A\n  @a@b\n  Scenario: x\n    When I wave\n"},
		{"Feature: A\n  @api @S01\n  Scenario: x\n    When I call \"x\" with:\n      \"\"\" json\n      {}\n      \"\"\"\n"},
		{"Feature: A\n  @api @S01\n  Scenario: x\n    When I call \"x\" with:\n      \"\"\"\n      {}\n      \"\"\" x\n"},
		{"Feature: A\n  @api @S01\n  Scenario: x\n    When I call \"x\"\n      \"\"\"\n      {}\n      \"\"\"\n"},
		{"", "Feature: B\n"},
		{"Feature: A\n" + strings.Repeat("# é\n", 22000)},
		{"Feature: A\n\x00\n"},
	}
}

// generatedScenarioCases are feature files made at random from lines of the subset and lines outside it, so that both
// readers meet orders of lines no one wrote by hand. The seed is fixed: a failure is the same at each run.
func generatedScenarioCases(n int) [][]string {
	lines := []string{
		"Feature: A", "Feature: B", "  A free line of description", "Background:", "  Background: the API answers",
		"  @api @S01", "  @browser @S02", "@api @S03", "@S04 @api", "@api", "@S05", "@api @browser @S06", "@x-y_z",
		"@api,@S07", "  Scenario: One", "Scenario:", "  Scenario:   Two  ", "Scenario:Three",
		"    Given I call \"getVersion\"", "    When I call \"getStatus\"", "    Then the answer is 200",
		"    And I call \"signIn\" with:", "    But I wave", "    And the answer is 409 \"taken\"",
		"    Given I open the home page", "    Then the page says \"Version {v}\"", "    When I choose 'Sign up'",
		"    And I keep \"id\" as \"galleryId\"", "    When I call 'getHealth' with:", "      \"\"\"", "        \"\"\"",
		"      {\"a\": 1}", "      \\\"\\\"\\\" x", "  \\\"\\\"\\\" \\\"\\\"\\\"", "      \"\"\" json", "      \"\"\" x",
		"  # a comment", "# language: fr", "", "   ", "\t", "Scenario Outline: x", "  Examples:", "    | a |", "    ```",
		"    * I wave", "    when I wave", "    When\tI wave", "    When", "    Given ", "  Rule: x", "  Example: x",
		"Ability: x", "Business Need: x", "  I wave", "\u00a0When x", "    When I call \"a\"\r", "x\u0085", "Scenarios:",
		"Scenario Template: x", "    And I enter \"a\" in \"b\"", "    Then \"Email\" still holds \"a\"",
	}
	rng := rand.New(rand.NewPCG(9, 36))
	var out [][]string
	for range n {
		var files []string
		for range 1 + rng.IntN(2) {
			var b strings.Builder
			if rng.IntN(4) > 0 {
				b.WriteString("Feature: F\n")
			}
			sep := "\n"
			if rng.IntN(8) == 0 {
				sep = "\r\n"
			}
			for range rng.IntN(25) {
				l := lines[rng.IntN(len(lines))]
				if strings.HasPrefix(strings.TrimSpace(l), "@") && rng.IntN(2) == 0 {
					l += sep + "  Scenario: Tagged"
				}
				b.WriteString(l + sep)
			}
			files = append(files, b.String())
		}
		out = append(out, files)
	}
	return out
}

// shapedScenarioCases are feature files of the subset's shape, made at random, most of them then changed at one or two
// lines: a line left out, said twice, or replaced by another, a step no pattern matches, a call of an operation the
// contract lacks, and an id used twice. So most are read far, and many are taken or refused for a problem that does not
// end the reading. The seed is fixed.
func shapedScenarioCases(n int) [][]string {
	steps := []string{
		`I open the home page`, `I choose "Sign up"`, `I enter "ana+{run}@example.com" in "Email"`, `the page says "Version {v}"`,
		`"Email" still holds 'ana'`, `I call "getVersion"`, `I call "getHealth"`, `the answer is 200`, `the answer is 409 "taken"`,
		`I keep "version" as "v"`, `I call 'getStatus'`, `I wave`, `I call "getVersion" with:`, `I call "signIn" with:`,
	}
	keywords := []string{"Given", "When", "Then", "And", "But"}
	bodies := [][]string{{`{"a": 1}`}, {`{`, `  "b": [1, 2]`, `}`}, {`\"\"\" kept`}, {``}, {`x`, ``, `y`}}
	rng := rand.New(rand.NewPCG(27, 12))
	writeSteps := func(lines []string, indent string, count int) []string {
		for range count {
			st := steps[rng.IntN(len(steps))]
			lines = append(lines, indent+keywords[rng.IntN(len(keywords))]+" "+st)
			if strings.HasSuffix(st, "with:") {
				fence := indent + strings.Repeat(" ", rng.IntN(4))
				lines = append(lines, fence+`"""`)
				for _, b := range bodies[rng.IntN(len(bodies))] {
					lines = append(lines, fence+strings.Repeat(" ", rng.IntN(3))+b)
				}
				lines = append(lines, fence+`"""`)
			}
		}
		return lines
	}
	var out [][]string
	id := 0
	for c := range n {
		if c%3 == 0 {
			id = 0
		}
		var files []string
		for range 1 + rng.IntN(2) {
			lines := []string{"# The " + strconv.Itoa(c) + "th case", "Feature: Case " + strconv.Itoa(c)}
			if rng.IntN(2) == 0 {
				lines = append(lines, "  A photographer opens Example Studio.", "")
			}
			if rng.IntN(3) == 0 {
				lines = append(lines, "  Background: the API answers")
				lines = writeSteps(lines, "    ", 1+rng.IntN(2))
				lines = append(lines, "")
			}
			for range 1 + rng.IntN(3) {
				id++
				level := []string{"@api", "@browser"}[rng.IntN(2)]
				tags := level + " @S" + fmt.Sprintf("%02d", id)
				if rng.IntN(5) == 0 {
					tags = "@S" + fmt.Sprintf("%02d", id) + " " + level + " @slow"
				}
				lines = append(lines, "  "+tags, "  Scenario: Case "+strconv.Itoa(id))
				lines = writeSteps(lines, "    ", 1+rng.IntN(4))
				lines = append(lines, "")
			}
			for range rng.IntN(3) {
				i := rng.IntN(len(lines))
				switch rng.IntN(5) {
				case 0:
					lines = slices.Delete(lines, i, i+1)
				case 1:
					lines = slices.Insert(lines, i, lines[i])
				case 2:
					lines[i] = lines[rng.IntN(len(lines))]
				case 3:
					lines = slices.Insert(lines, i, "    When I call \"getPhotos\"")
				case 4:
					lines = slices.Insert(lines, i, "  @api @S01", "  Scenario: Again", "    Then I dance")
				}
			}
			sep := "\n"
			if rng.IntN(10) == 0 {
				sep = "\r\n"
			}
			files = append(files, strings.Join(lines, sep)+sep)
		}
		out = append(out, files)
	}
	return out
}

// asFiles names the texts a.feature, b.feature and so on, and the second file named like the first when twice is set.
func asFiles(texts []string, twice bool) []schema.FeatureFile {
	var files []schema.FeatureFile
	for i, text := range texts {
		name := string(rune('a'+i)) + ".feature"
		if twice && i == 1 {
			name = "a.feature"
		}
		files = append(files, schema.FeatureFile{Name: name, Text: text})
	}
	return files
}

// TestSubmitReadsTheScenariosAsGungnirDoes holds ygg-submit's port of the reader to gungnir's, read for read: every
// fixture of gungnir's corpus, the cases above and the generated ones, in each of the four ways, give the same
// scenarios (the pickles, the ids, the levels and the operations) or the same problems, in the same order; the step
// patterns of expressions.json give the same arguments or the same refusal; and a patterns file is read alike.
func TestSubmitReadsTheScenariosAsGungnirDoes(t *testing.T) {
	stepsText, steps := corpusSteps(t)
	fixtures := scenarioFixtures(t)
	answerOps := operationIDs(t, readText(t, filepath.Join(scenariosCorpus(t), "answer", "contract.yaml")))
	type read struct {
		label string
		doc   schema.Scenarios
		ops   []string
	}
	var docs []read
	for _, f := range fixtures {
		docs = append(docs, read{f.label, f.doc(), operationIDs(t, f.contract)})
	}
	for i, texts := range moreScenarioCases() {
		docs = append(docs, read{fmt.Sprintf("more/%d", i), schema.Scenarios{Files: asFiles(texts, false)}, answerOps})
	}
	generated := append(generatedScenarioCases(4000), shapedScenarioCases(4000)...)
	for i, texts := range generated {
		docs = append(docs, read{fmt.Sprintf("generated/%d", i), schema.Scenarios{Files: asFiles(texts, i%50 == 0)}, answerOps})
	}
	var cases []readerCase
	var want []struct {
		label     string
		scenarios []byte
		problems  []string
	}
	for _, d := range docs {
		for _, c := range readConfigs {
			rc := readerCase{Files: d.doc.Files}
			var ps []schema.StepPattern
			var ops []string
			if c.patterns {
				rc.Steps, ps = &stepsText, steps
			}
			if c.calls {
				rc.Operations, ops = d.ops, d.ops
			}
			cases = append(cases, rc)
			sc, problems := gungnirReads(t, d.doc, ps, ops)
			want = append(want, struct {
				label     string
				scenarios []byte
				problems  []string
			}{d.label + " (" + c.name + ")", sc, problems})
		}
	}

	// The patterns files: the corpus's, and the cases of gungnir's own tests and more.
	patterns := []string{
		stepsText, "# a comment\n\n  I open the home page  \nI choose {string}\n", "I open the home page\nI choose (the) {string}\n",
		"# nothing\n", "", "\n \t\r\n", "\r\n# x\r\n  I wave\t\r\n", "I wave\n{int}}\n", "a\n\nb {float}\n", "#x\n#\n  #y\n",
	}
	// The expressions: the corpus's expressions.json, and more.
	var corpusExpressions struct {
		Matches []struct{ Pattern, Text string }
		Refused []struct{ Pattern, Reason string }
	}
	if err := json.Unmarshal([]byte(readText(t, filepath.Join(scenariosCorpus(t), "expressions.json"))), &corpusExpressions); err != nil {
		t.Fatal(err)
	}
	var expressions []expressionCase
	for _, m := range corpusExpressions.Matches {
		expressions = append(expressions, expressionCase{m.Pattern, m.Text})
	}
	for _, r := range corpusExpressions.Refused {
		expressions = append(expressions, expressionCase{r.Pattern, ""})
	}
	for _, e := range [][2]string{
		{"I choose {string}", "I choose \"a\\\\\"b\""}, {"I choose {string}", "I choose \"a\nb\""}, {"I choose {string}", "I choose \"a\\\nb\""},
		{"I choose {string}", "I choose \"a\\\u2028b\""}, {"I choose {string}", "I choose 'a\"b'"}, {"{string}{string}", "\"a\"'b'"},
		{"{int}{int}", "123"}, {"{int} {string} {int}", "-0 \"x\" 007"}, {"I see é and 日本", "I see é and 日本"},
		{"a{{string}", ""}, {"a{string", ""}, {"a}b{", ""}, {"{string}}", "\"x\"}"}, {"I.see", "Ixsee"}, {"I|see", "I|see"},
		{"a{string}b{int}c", "a'x\\'y'b-3c"}, {"the answer is {int}", "the answer is 99999999999999999999"},
	} {
		expressions = append(expressions, expressionCase{e[0], e[1]})
	}

	got := runReader(t, cases, patterns, expressions)
	accepted := 0
	for i, w := range want {
		g := got.Reads[i]
		if g.PatternError != "" {
			t.Fatalf("%s: the port refuses steps.txt: %s", w.label, g.PatternError)
		}
		if w.problems != nil {
			if g.Scenarios != nil || !slices.Equal(g.Problems, w.problems) {
				t.Errorf("%s: the problems differ.\ngungnir:    %q\nygg-submit: %q (scenarios %v)", w.label, w.problems, g.Problems, g.Scenarios != nil)
			}
			continue
		}
		accepted++
		b, err := json.Marshal(g.Scenarios)
		if err != nil {
			t.Fatal(err)
		}
		if len(g.Problems) != 0 || !bytes.Equal(b, w.scenarios) {
			t.Errorf("%s: the scenarios differ.\ngungnir:    %s\nygg-submit: %s (problems %q)", w.label, w.scenarios, b, g.Problems)
		}
	}
	for i, text := range patterns {
		ps, err := schema.ParseStepPatterns(text)
		g := got.Patterns[i]
		var sources []string
		for _, p := range ps {
			sources = append(sources, p.String())
		}
		if err != nil && g.Error != err.Error() || err == nil && (g.Error != "" || !slices.Equal(g.Sources, sources)) {
			t.Errorf("the patterns file %q: gungnir %q, %v; ygg-submit %q, %q", text, sources, err, g.Sources, g.Error)
		}
	}
	for i, e := range expressions {
		p, err := schema.NewStepPattern(e.Pattern)
		g := got.Expressions[i]
		if err != nil {
			if g.Error != err.Error() {
				t.Errorf("the pattern %q: gungnir refuses it with %q; ygg-submit says %q", e.Pattern, err, g.Error)
			}
			continue
		}
		args, ok := p.Match(e.Text)
		if g.Error != "" || ok != (g.Args != nil) || ok && !slices.Equal(*g.Args, args) {
			t.Errorf("%q on %q: gungnir %q, %v; ygg-submit %+v", e.Pattern, e.Text, args, ok, g)
		}
	}
	t.Logf("read %d corpus fixtures, %d more cases and %d generated ones, each four ways (%d reads, %d accepted); %d patterns files; %d expressions",
		len(fixtures), len(moreScenarioCases()), len(generated), len(want), accepted, len(patterns), len(expressions))
}

// maxListedOperations is gungnir's maxListedOperations, and ygg-submit's MAX_LISTED_OPERATIONS: the most operation ids
// a problem lists before "and N more".
const maxListedOperations = 30

// corpusReasons reads a reasons.json of the corpus: for each bad fixture, by its label, the problem its error holds.
func corpusReasons(t *testing.T, name string) map[string]string {
	t.Helper()
	var reasons map[string]string
	if err := json.Unmarshal([]byte(readText(t, name)), &reasons); err != nil || len(reasons) == 0 {
		t.Fatalf("%s: %v, %d reasons", name, err, len(reasons))
	}
	return reasons
}

// TestTheScenarioFixturesGiveTheirReasons holds scenarioFixtures to the corpus's own reasons, as gungnir's tests read
// them, so that the fixtures the other tests compare are the corpus's: each answer/bad fixture, read with the step
// patterns and the operations of its contract, its own contract.yaml or answer/contract.yaml, gives exactly its reason
// of answer/reasons.json, and each bad fixture, read with the step patterns, gives its reason of reasons.json, in
// gungnir and in the port alike. Both readers read the same fixture, so only the corpus's reasons tell a wrong
// contract. unknown-operation-of-many's own contract has more operations than a problem lists, so its reason holds
// the "and N more" of the list.
func TestTheScenarioFixturesGiveTheirReasons(t *testing.T) {
	stepsText, steps := corpusSteps(t)
	corpus := scenariosCorpus(t)
	answerReasons := corpusReasons(t, filepath.Join(corpus, "answer", "reasons.json"))
	readerReasons := corpusReasons(t, filepath.Join(corpus, "reasons.json"))
	type expected struct {
		label, reason string
		exact         bool // the reason is the only problem, not one of them
	}
	var cases []readerCase
	var want []expected
	seen := map[string]bool{}
	for _, f := range scenarioFixtures(t) {
		group, name := path.Split(f.label)
		var w expected
		var ops []string
		switch group {
		case "answer/bad/":
			w = expected{f.label, answerReasons[name], true}
			ops = operationIDs(t, f.contract)
			if name == "unknown-operation-of-many" && len(ops) <= maxListedOperations {
				t.Errorf("%s is read with a contract of %d operations; its own has more than %d", f.label, len(ops), maxListedOperations)
			}
		case "bad/":
			w = expected{f.label, readerReasons[name], false}
		default:
			continue
		}
		if w.reason == "" {
			t.Errorf("%s: the corpus gives no reason for the fixture", f.label)
			continue
		}
		seen[f.label] = true
		_, problems := gungnirReads(t, f.doc(), steps, ops)
		if w.exact && !slices.Equal(problems, []string{w.reason}) || !w.exact && !slices.Contains(problems, w.reason) {
			t.Errorf("%s: gungnir's problems are %q; want the reason %q (only it: %v)", f.label, problems, w.reason, w.exact)
		}
		cases = append(cases, readerCase{Files: f.files, Steps: &stepsText, Operations: ops})
		want = append(want, w)
	}
	for group, reasons := range map[string]map[string]string{"answer/bad/": answerReasons, "bad/": readerReasons} {
		for name := range reasons {
			if !seen[group+name] {
				t.Errorf("the corpus gives a reason for %s%s, which is no fixture read", group, name)
			}
		}
	}
	got := runReader(t, cases, []string{}, []expressionCase{})
	for i, w := range want {
		g := got.Reads[i]
		if g.PatternError != "" {
			t.Fatalf("%s: the port refuses steps.txt: %s", w.label, g.PatternError)
		}
		if w.exact && !slices.Equal(g.Problems, []string{w.reason}) || !w.exact && !slices.Contains(g.Problems, w.reason) {
			t.Errorf("%s: the port's problems are %q; want the reason %q (only it: %v)", w.label, g.Problems, w.reason, w.exact)
		}
	}
}

// scenarioWorkspace makes a scenarios session's workspace: the step patterns and the binding contract where the
// step's inputs put them, each when it is not nil, and out/.
func scenarioWorkspace(t *testing.T, steps, contract *string) string {
	t.Helper()
	dir := t.TempDir()
	for _, f := range []struct {
		name string
		body *string
	}{{submit.ScenarioStepsFile, steps}, {submit.BoundContractFile, contract}} {
		if f.body == nil {
			continue
		}
		p := filepath.Join(dir, filepath.FromSlash(f.name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(*f.body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(dir, "out"), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

// writeFeatures writes the files in the folder rel of dir, made for them.
func writeFeatures(t *testing.T, dir, rel string, files []schema.FeatureFile) {
	t.Helper()
	p := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(p, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if err := os.WriteFile(filepath.Join(p, f.Name), []byte(f.Text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// TestSubmitChecksTheScenariosCorpusAsGungnirDoes runs every fixture of gungnir's corpus through ygg-submit itself, as
// a scenarios session hands it in: the feature files in a folder, checked with features_dir, in a workspace that holds
// the step patterns, the binding contract, both or neither. ygg-submit refuses what gungnir's ReadAgainst refuses,
// given the same lists, with the same problems in the same order, and takes the rest; a list it does not have is named
// in its note.
func TestSubmitChecksTheScenariosCorpusAsGungnirDoes(t *testing.T) {
	submitLayout(t)
	stepsText, steps := corpusSteps(t)
	fixtures := scenarioFixtures(t)
	for _, f := range fixtures {
		if err := schema.Validate(schema.ContractScenarios, mustJSON(t, f.doc())); err != nil {
			t.Fatalf("%s: the schema refuses the fixture, so the rules are not compared: %v", f.label, err)
		}
	}
	const contract = string(schema.ContractScenarios)
	compared := 0
	for _, c := range readConfigs {
		// One workspace for each binding contract the fixtures are read with.
		byContract := map[string][]scenarioFixture{}
		for _, f := range fixtures {
			key := ""
			if c.calls {
				key = f.contract
			}
			byContract[key] = append(byContract[key], f)
		}
		for text, group := range byContract {
			var stepsFile, contractFile *string
			if c.patterns {
				stepsFile = &stepsText
			}
			if c.calls {
				contractFile = &text
			}
			dir := scenarioWorkspace(t, stepsFile, contractFile)
			var calls []map[string]any
			for i, f := range group {
				rel := fmt.Sprintf("out/f%d", i)
				writeFeatures(t, dir, rel, f.files)
				calls = append(calls, call(i, "check", map[string]any{"features_dir": rel}))
			}
			got := serve(t, dir, contract, calls...)
			for i, f := range group {
				label := f.label + " (" + c.name + ")"
				var ps []schema.StepPattern
				var ops []string
				if c.patterns {
					ps = steps
				}
				if c.calls {
					ops = operationIDs(t, f.contract)
				}
				_, problems := gungnirReads(t, f.doc(), ps, ops)
				r := toolOf(t, got[i])
				compared++
				if problems == nil {
					if r.IsError || !strings.HasPrefix(r.text(), "accepted: the document is a valid "+contract) {
						t.Errorf("%s: gungnir takes it; ygg-submit says %q", label, r.text())
					}
				} else if !r.IsError || !slices.Equal(reasonsOf(r.text()), problems) {
					t.Errorf("%s: the problems differ.\ngungnir:    %q\nygg-submit: %q", label, problems, r.text())
				}
				for _, missing := range []struct {
					file  string
					given bool
				}{{submit.ScenarioStepsFile, c.patterns}, {submit.BoundContractFile, c.calls}} {
					if named := strings.Contains(r.text(), missing.file); named == missing.given {
						t.Errorf("%s: the answer names %s %v, and the file is there %v: %q", label, missing.file, named, missing.given, r.text())
					}
				}
			}
		}
	}
	t.Logf("checked %d corpus fixtures in four workspaces each (%d checks)", len(fixtures), compared)
}

const goodFeature = "Feature: The version\n  @api @S01\n  Scenario: The API names its version\n    When I call \"getVersion\"\n    Then the answer is 200\n"

// TestSubmitFeaturesDirTakesOnlyRegularFeatureFiles: features_dir names the folder the scenarios step writes; every
// regular .feature file in it, in the order of their names, is a file of the answer, named by its file name, and every
// other entry is refused by name, never skipped, as an empty folder is.
func TestSubmitFeaturesDirTakesOnlyRegularFeatureFiles(t *testing.T) {
	submitLayout(t)
	dir := scenarioWorkspace(t, nil, nil)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	second := strings.Replace(goodFeature, "  @api @S01\n", "\n\n  @api @S01\n", 1) // its S01 at line 5
	writeFeatures(t, dir, "out/scenarios", []schema.FeatureFile{{Name: "b-version.feature", Text: second}, {Name: "a-version.feature", Text: goodFeature}})
	writeFeatures(t, dir, "out/ok", []schema.FeatureFile{{Name: "version.feature", Text: goodFeature}})
	writeFeatures(t, dir, "out/folder", []schema.FeatureFile{{Name: "version.feature", Text: goodFeature}})
	must(os.Mkdir(filepath.Join(dir, "out", "folder", "more.feature"), 0o755))
	writeFeatures(t, dir, "out/link", []schema.FeatureFile{{Name: "version.feature", Text: goodFeature}})
	must(os.Symlink("version.feature", filepath.Join(dir, "out", "link", "again.feature")))
	writeFeatures(t, dir, "out/case", []schema.FeatureFile{{Name: "version.feature", Text: goodFeature}, {Name: "Notes.Feature", Text: goodFeature}})
	writeFeatures(t, dir, "out/other", []schema.FeatureFile{{Name: "version.feature", Text: goodFeature}, {Name: "notes.txt", Text: "notes"}})
	writeFeatures(t, dir, "out/hidden", []schema.FeatureFile{{Name: "version.feature", Text: goodFeature}, {Name: ".notes", Text: "notes"}})
	writeFeatures(t, dir, "out/fifo", []schema.FeatureFile{{Name: "version.feature", Text: goodFeature}})
	must(syscall.Mkfifo(filepath.Join(dir, "out", "fifo", "pipe.feature"), 0o644))
	writeFeatures(t, dir, "out/latin1", []schema.FeatureFile{{Name: "version.feature", Text: goodFeature + "# caf\xe9\n"}})
	must(os.MkdirAll(filepath.Join(dir, "out", "empty"), 0o755))
	must(os.Symlink("ok", filepath.Join(dir, "out", "linked")))
	const contract = string(schema.ContractScenarios)
	got := serve(t, dir, contract,
		call(1, "check", map[string]any{"features_dir": "out/scenarios"}),
		call(2, "submit", map[string]any{"features_dir": "out/ok/"}),
		call(3, "check", map[string]any{"features_dir": "out/folder"}),
		call(4, "check", map[string]any{"features_dir": "out/link"}),
		call(5, "check", map[string]any{"features_dir": "out/case"}),
		call(6, "check", map[string]any{"features_dir": "out/other"}),
		call(7, "check", map[string]any{"features_dir": "out/hidden"}),
		call(8, "check", map[string]any{"features_dir": "out/fifo"}),
		call(9, "check", map[string]any{"features_dir": "out/empty"}),
		call(10, "check", map[string]any{"features_dir": "out/missing"}),
		call(11, "check", map[string]any{"features_dir": "out/ok/version.feature"}),
		call(12, "check", map[string]any{"features_dir": "out/linked"}),
		call(13, "check", map[string]any{"features_dir": "../out/ok"}),
		call(14, "check", map[string]any{"features_dir": "out"}),
		call(15, "check", map[string]any{"features_dir": "out/latin1"}),
		call(16, "submit", map[string]any{"features_dir": "out/ok", "file": "out/ok/version.feature"}),
		call(17, "check", map[string]any{"features_dir": []string{"out/ok"}}),
	)
	// The files are read in the order of their names: b-version.feature is the second, and its id the one used twice.
	const twice = "/files/1/text: line 5: the scenario id S01 is used twice: give each scenario its own id"
	if r := toolOf(t, got[1]); !r.IsError || !slices.Equal(reasonsOf(r.text()), []string{twice}) {
		t.Errorf("two files: %q; want only %q", r.text(), twice)
	}
	if r := toolOf(t, got[2]); r.IsError || !strings.HasPrefix(r.text(), "accepted: the document is a valid "+contract) {
		t.Errorf("a folder of one file, with a slash at its end: %q; want accepted", r.text())
	}
	for id, want := range map[int]string{
		3:  "out/folder/more.feature is a folder",
		4:  "out/link/again.feature is a symbolic link",
		5:  "out/case/Notes.Feature does not end in .feature",
		6:  "out/other/notes.txt is not a .feature file",
		7:  "out/hidden/.notes is not a .feature file",
		8:  "out/fifo/pipe.feature is not a regular file",
		9:  "out/empty holds no .feature file",
		10: "out/missing does not exist",
		11: "out/ok/version.feature is not a folder",
		12: "out/linked goes through a symbolic link",
		13: "may not hold a .. segment",
		14: "must be a folder under out/",
		15: "out/latin1/version.feature is not UTF-8 text",
		16: "submit takes one of output, file and features_dir",
		17: "features_dir must be the path of a folder under out/",
	} {
		if r := toolOf(t, got[id]); !r.IsError || !strings.Contains(r.text(), want) {
			t.Errorf("call %d: %q; want a refusal that says %q", id, r.text(), want)
		}
	}
	// Each wrong entry is named, never one for all: the folder of a link and a case beside a good file names only them.
	if r := toolOf(t, got[5]); strings.Contains(r.text(), "out/case/version.feature") {
		t.Errorf("a good file is named among the wrong ones: %q", r.text())
	}
	// Another contract has no files to put the folder in.
	other := serve(t, dir, "ygg.plan/v1", call(1, "submit", map[string]any{"features_dir": "out/ok"}))
	if r := toolOf(t, other[1]); !r.IsError || !strings.Contains(r.text(), "features_dir is for ygg.scenarios/v1") {
		t.Errorf("features_dir in a plan session: %q; want a refusal", r.text())
	}
}

// TestSubmitTellsAPathsLastSegmentByItsPlace: the walk of a path tells its last segment by its place, not its name, so a
// feature file named as its folder is read, as submit.Features reads it, and so is a draft named as its folder; a file
// on the way to the last segment makes a path that does not exist.
func TestSubmitTellsAPathsLastSegmentByItsPlace(t *testing.T) {
	submitLayout(t)
	dir := scenarioWorkspace(t, nil, nil)
	home := []schema.FeatureFile{{Name: "home.feature", Text: goodFeature}}
	writeFeatures(t, dir, "out/home.feature", home)
	if err := os.Mkdir(filepath.Join(dir, "out", "d.json"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "out", "d.json", "d.json"), mustJSON(t, schema.Scenarios{Files: home}), 0o644); err != nil {
		t.Fatal(err)
	}
	const contract = string(schema.ContractScenarios)
	got := serve(t, dir, contract,
		call(1, "check", map[string]any{"features_dir": "out/home.feature"}),
		call(2, "check", map[string]any{"file": "out/d.json/d.json"}),
		call(3, "check", map[string]any{"features_dir": "out/home.feature/home.feature/home.feature"}),
	)
	for id, what := range map[int]string{1: "a feature file named as its folder", 2: "a draft named as its folder"} {
		if r := toolOf(t, got[id]); r.IsError || !strings.HasPrefix(r.text(), "accepted: the document is a valid "+contract) {
			t.Errorf("%s: %q; want accepted", what, r.text())
		}
	}
	const gone = "out/home.feature/home.feature/home.feature does not exist"
	if r := toolOf(t, got[3]); !r.IsError || !strings.Contains(r.text(), gone) {
		t.Errorf("a file on the way to the folder: %q; want a refusal that says %q", r.text(), gone)
	}
}

// TestSubmitShowsFeaturesDirOnlyToAScenariosSession: a session of another contract is not told of features_dir, in a
// tool's schema or its description, as openapi_file is shown only to a contract session.
func TestSubmitShowsFeaturesDirOnlyToAScenariosSession(t *testing.T) {
	for _, c := range []schema.Contract{schema.ContractScenarios, schema.ContractAPI, schema.ContractReview} {
		got := serve(t, t.TempDir(), string(c), map[string]any{"id": 1, "method": "tools/list"})
		var list struct {
			Tools []struct {
				Name        string `json:"name"`
				Description string `json:"description"`
				InputSchema struct {
					Properties map[string]any `json:"properties"`
				} `json:"inputSchema"`
			} `json:"tools"`
		}
		if err := json.Unmarshal(got[1].Result, &list); err != nil || len(list.Tools) != 2 {
			t.Fatalf("%s: tools/list = %s, %v", c, got[1].Result, err)
		}
		for _, tool := range list.Tools {
			_, shown := tool.InputSchema.Properties["features_dir"]
			told := strings.Contains(tool.Description, "features_dir")
			if want := c == schema.ContractScenarios; shown != want || told != want {
				t.Errorf("%s: %s shows features_dir in its schema %v and its description %v; want %v", c, tool.Name, shown, told, want)
			}
		}
	}
}

// TestSubmitReadsThePatternsAndTheContractFromTheWorkspace: the scenarios' rules read the step patterns and the binding
// contract where the step's inputs scenario_steps and contract put them. A file that is not there skips its rule, and
// the answer's note names it (Odin's own check is the authority); a patterns file that is there and holds no pattern,
// or a contract that does not hold, is an error, not a skip.
func TestSubmitReadsThePatternsAndTheContractFromTheWorkspace(t *testing.T) {
	submitLayout(t)
	stepsText, _ := corpusSteps(t)
	contractText := readText(t, filepath.Join(scenariosCorpus(t), "answer", "contract.yaml"))
	const feature = "Feature: The version\n  @api @S01\n  Scenario: The API names its version\n    When I call \"getVersions\"\n    Then the version is shown\n"
	const stepProblem = `/files/0/text: line 5: the step "the version is shown" matches no step pattern`
	const callProblem = "/files/0/text: line 4: the step calls the operation getVersions, which is not in the binding contract: call one of getHealth, getVersion"
	comments, badPattern, noHealth := "# no pattern\n\n", "I wave\nI choose (the) {string}\n", strings.ReplaceAll(contractText, "/api/healthz:", "/api/health:")
	blocked := `{"blocked": {"reason": "The spec names no behaviour."}}`
	cases := []struct {
		name            string
		steps, contract *string
		doc             string // a document to submit inline; the feature above in out/scenarios when empty
		problems        []string
		refusal         string // a refusal of the check itself
		notes           []string
	}{
		{name: "both", steps: &stepsText, contract: &contractText, problems: []string{callProblem, stepProblem}},
		{name: "no patterns", contract: &contractText, problems: []string{callProblem}, notes: []string{submit.ScenarioStepsFile}},
		{name: "no contract", steps: &stepsText, problems: []string{stepProblem}, notes: []string{submit.BoundContractFile}},
		{name: "neither", notes: []string{submit.ScenarioStepsFile, submit.BoundContractFile}},
		{name: "a patterns file of comments", steps: &comments, contract: &contractText, refusal: submit.ScenarioStepsFile + ": the file holds no step pattern"},
		{name: "a pattern outside the subset", steps: &badPattern, refusal: submit.ScenarioStepsFile + ": line 2: the step pattern I choose (the) {string}: ( ) optional text is outside the step pattern subset"},
		{name: "a contract that does not hold", steps: &stepsText, contract: &noHealth, refusal: submit.BoundContractFile + ": /openapi/paths: the operation GET /api/healthz is missing"},
		{name: "blocked", steps: &comments, contract: &noHealth, doc: blocked},
	}
	const contract = string(schema.ContractScenarios)
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := scenarioWorkspace(t, c.steps, c.contract)
			args := map[string]any{"features_dir": "out/scenarios"}
			if c.doc != "" {
				var doc any
				if err := json.Unmarshal([]byte(c.doc), &doc); err != nil {
					t.Fatal(err)
				}
				args = map[string]any{"output": doc}
			} else {
				writeFeatures(t, dir, "out/scenarios", []schema.FeatureFile{{Name: "version.feature", Text: feature}})
			}
			r := toolOf(t, serve(t, dir, contract, call(1, "submit", args))[1])
			switch {
			case c.refusal != "":
				if !r.IsError || !strings.Contains(r.text(), c.refusal) {
					t.Errorf("%q; want a refusal that says %q", r.text(), c.refusal)
				}
			case c.problems != nil:
				if !r.IsError || !slices.Equal(reasonsOf(r.text()), c.problems) {
					t.Errorf("%q; want the problems %q", r.text(), c.problems)
				}
			default:
				if r.IsError || !strings.HasPrefix(r.text(), "accepted: the document is a valid "+contract) {
					t.Errorf("%q; want accepted", r.text())
				}
			}
			for _, f := range []string{submit.ScenarioStepsFile, submit.BoundContractFile} {
				if c.refusal != "" || c.doc != "" {
					break
				}
				if want := slices.Contains(c.notes, f); strings.Contains(r.text(), "it found no "+f) != want {
					t.Errorf("%q; want its note to name %s: %v", r.text(), f, want)
				}
			}
			if c.doc != "" && r.text() != "accepted: the document is a valid "+contract {
				t.Errorf("a blocked answer: %q; want accepted, with nothing read", r.text())
			}
		})
	}
}
