package main

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/blashkar/evalwright/internal/runner"
	"github.com/blashkar/evalwright/internal/suite"
)

// execute runs the CLI with args and returns stdout and stderr.
func execute(t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	return executeContext(context.Background(), t, args...)
}

func executeContext(ctx context.Context, t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	var out, errOut bytes.Buffer
	cmd := newRootCmd()
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetArgs(args)
	err = cmd.ExecuteContext(ctx)
	return out.String(), errOut.String(), err
}

func writeSuite(t *testing.T, src string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "suite.yaml")
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestInitWritesValidSuiteOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "evalwright.yaml")

	if _, _, err := execute(t, "init", path); err != nil {
		t.Fatalf("init: %v", err)
	}
	if _, err := suite.Load(path); err != nil {
		t.Errorf("init wrote an invalid suite: %v", err)
	}
	if _, _, err := execute(t, "init", path); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Errorf("second init error = %v, want refusal to overwrite", err)
	}
}

func TestRunOfflineExample(t *testing.T) {
	resultsPath := filepath.Join(t.TempDir(), "results.json")
	stdout, stderr, err := execute(t, "run", "../../examples/offline.yaml", "-o", resultsPath, "--parallel", "2")
	if err != nil {
		t.Fatalf("run: %v\n%s", err, stdout)
	}
	if !strings.Contains(stdout, "PASS  offline") {
		t.Errorf("stdout missing PASS verdict:\n%s", stdout)
	}
	// Progress goes to stderr so stdout stays clean for piping.
	if !strings.Contains(stderr, "▶ mock:echo") || !strings.Contains(stderr, "✓ password-reset #1") {
		t.Errorf("stderr missing progress:\n%s", stderr)
	}
	if strings.Contains(stdout, "▶") {
		t.Errorf("progress leaked into stdout:\n%s", stdout)
	}

	b, err := os.ReadFile(resultsPath)
	if err != nil {
		t.Fatal(err)
	}
	if !json.Valid(b) {
		t.Errorf("results file is not valid JSON:\n%s", b)
	}
}

func TestRunQuiet(t *testing.T) {
	_, stderr, err := execute(t, "run", "../../examples/offline.yaml", "-q")
	if err != nil {
		t.Fatal(err)
	}
	if stderr != "" {
		t.Errorf("--quiet still printed progress:\n%s", stderr)
	}
}

func TestRunFailingSuiteReturnsErrSuiteFailed(t *testing.T) {
	path := writeSuite(t, "name: x\nmodels: [mock:echo]\nprompt: hello\ncases: [{assert: [{contains: goodbye}]}]\n")
	stdout, _, err := execute(t, "run", path)
	if !errors.Is(err, errSuiteFailed) {
		t.Fatalf("run error = %v, want errSuiteFailed", err)
	}
	if !strings.Contains(stdout, `output does not contain "goodbye"`) {
		t.Errorf("output missing failure detail:\n%s", stdout)
	}
}

func TestRunOllamaUnreachable(t *testing.T) {
	t.Setenv("OLLAMA_HOST", "127.0.0.1:1") // nothing listens on port 1
	path := writeSuite(t, "name: x\nmodels: [ollama:llama3.2:3b]\nprompt: hi\ncases: [{assert: [{contains: hi}]}]\n")

	_, _, err := execute(t, "run", path)
	if err == nil || errors.Is(err, errSuiteFailed) || !strings.Contains(err.Error(), "is it running?") {
		t.Errorf("error = %v, want a configuration error telling the user to start Ollama", err)
	}
}

func TestRunRejectsBadParallel(t *testing.T) {
	_, _, err := execute(t, "run", "../../examples/offline.yaml", "--parallel", "0")
	if err == nil || !strings.Contains(err.Error(), "--parallel must be at least 1") {
		t.Errorf("error = %v", err)
	}
}

func TestRunModelsOverridesSuite(t *testing.T) {
	stdout, stderr, err := execute(t, "run", "../../examples/offline.yaml", "--models", "mock:first, mock:second")
	if err != nil {
		t.Fatalf("run: %v\n%s", err, stdout)
	}
	if strings.Contains(stderr, "mock:echo") || !strings.Contains(stderr, "▶ mock:first") || !strings.Contains(stderr, "▶ mock:second") {
		t.Errorf("progress shows the wrong models:\n%s", stderr)
	}
	if !strings.Contains(stdout, "Compared with mock:first (the first model)") {
		t.Errorf("the first --models entry should be the reference:\n%s", stdout)
	}
}

func TestRunModelsRejectsBadList(t *testing.T) {
	for _, list := range []string{"mock:a,mock:a", "mock:a, mock:a", "mock:a,,mock:b", "mock:a, ,mock:b", "", " "} {
		_, _, err := execute(t, "run", "../../examples/offline.yaml", "--models", list)
		if err == nil || !strings.Contains(err.Error(), "--models") {
			t.Errorf("--models %s: error = %v, want a --models error", list, err)
		}
	}
}

func TestRunPrintsSuiteWarningsEvenWhenQuiet(t *testing.T) {
	path := writeSuite(t, "name: x\nmodels: [mock:echo]\noptions: {temperature: 0}\nsamples: 3\nprompt: hi\ncases: [{assert: [{contains: hi}]}]\n")
	_, stderr, err := execute(t, "run", path, "-q")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stderr, "warning: ") || !strings.Contains(stderr, "every sample gives the same answer") {
		t.Errorf("stderr missing temperature warning:\n%s", stderr)
	}
}

func TestRunWarnsAboutParallelWithBaseline(t *testing.T) {
	saved := filepath.Join(t.TempDir(), "base.json")
	_, stderr, err := execute(t, "run", "../../examples/offline.yaml", "-q", "--parallel", "2", "--save-baseline", saved)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stderr, "warning: --parallel 2 with a baseline") {
		t.Errorf("stderr missing --parallel warning:\n%s", stderr)
	}
	// Without a baseline nothing is compared, so there is nothing to warn about.
	if _, stderr, _ := execute(t, "run", "../../examples/offline.yaml", "-q", "--parallel", "2"); strings.Contains(stderr, "warning") {
		t.Errorf("unexpected warning without a baseline:\n%s", stderr)
	}
}

func TestRunChecksEverySuiteBeforeRunningAny(t *testing.T) {
	bad := writeSuite(t, "name: x\nmodels: [mock:echo]\nprompt: hi\ncases: [{assert: [{contans: hi}]}]\n")
	resultsPath := filepath.Join(t.TempDir(), "results.json")

	stdout, _, err := execute(t, "run", "../../examples/offline.yaml", bad, "-o", resultsPath)
	if err == nil || !strings.Contains(err.Error(), bad) {
		t.Fatalf("error = %v, want one naming %s", err, bad)
	}
	if stdout != "" {
		t.Errorf("a suite ran before the broken one was reported:\n%s", stdout)
	}
	if _, err := os.Stat(resultsPath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("results file written for a run that never started: %v", err)
	}
}

// junitFile is what the tests read back from a --junit file.
type junitFile struct {
	Failures int `xml:"failures,attr"`
	Errors   int `xml:"errors,attr"`
	Suites   []struct {
		Name  string `xml:"name,attr"`
		Cases []struct {
			Name  string `xml:"name,attr"`
			Error struct {
				Message string `xml:"message,attr"`
			} `xml:"error"`
		} `xml:"testcase"`
	} `xml:"testsuite"`
}

func readJUnit(t *testing.T, path string) junitFile {
	t.Helper()
	var out junitFile
	if err := xml.Unmarshal([]byte(readFile(t, path)), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// The JUnit file is red exactly when the suites' outcome makes evalwright
// exit non-zero, whichever rule decides it.
func TestRunJUnitAgreesWithExitCode(t *testing.T) {
	dir := t.TempDir()
	base := filepath.Join(dir, "base.json")
	// src returns a suite with one failing case, and ten more of which the
	// first broken fail.
	src := func(name string, broken int, rules string) string {
		var b strings.Builder
		fmt.Fprintf(&b, "name: %s\nmodels: [mock:a, mock:b]\nprompt: \"{{.q}}\"\n%s\ncases:\n", name, rules)
		b.WriteString("  - {name: known, vars: {q: x}, assert: [{contains: good}]}\n")
		for i := range 10 {
			q := "good"
			if i < broken {
				q = "bad"
			}
			fmt.Fprintf(&b, "  - {name: c%d, vars: {q: %s}, assert: [{contains: good}]}\n", i, q)
		}
		return b.String()
	}
	if _, _, err := execute(t, "run", writeSuite(t, src("s", 0, "samples: 6")), "-q", "--save-baseline", base); !errors.Is(err, errSuiteFailed) {
		t.Fatal(err)
	}
	passing := "name: p\nmodels: [mock:a]\nprompt: hi\ncases: [{assert: [{contains: hi}]}]\n"

	for _, tt := range []struct {
		name     string
		suite    string
		baseline bool
		wantRed  int
	}{
		{"every case passes", passing, false, 0},
		{"cases fail", src("s", 0, ""), false, 2},
		{"min_pass_rate met", src("s", 0, "min_pass_rate: 80%"), false, 0},
		{"min_pass_rate broken", src("s", 5, "min_pass_rate: 80%"), false, 2},
		{"known failure", src("s", 0, "samples: 6"), true, 0},
		{"regression", src("s", 1, "samples: 6"), true, 2},
		{"overall drop, no single case", src("s", 7, "samples: 1"), true, 2},
		{"known failure, min_pass_rate broken", src("s", 0, "samples: 6\nmin_pass_rate: 95%"), true, 2},
		{"suite missing from the baseline", src("renamed", 0, ""), true, 2},
		{"missing from the baseline, min_pass_rate met", src("renamed", 0, "min_pass_rate: 80%"), true, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			junit := filepath.Join(t.TempDir(), "junit.xml")
			args := []string{"run", writeSuite(t, tt.suite), "-q", "--junit", junit}
			if tt.baseline {
				args = append(args, "--baseline", base)
			}
			stdout, _, err := execute(t, args...)
			if err != nil && !errors.Is(err, errSuiteFailed) {
				t.Fatal(err)
			}
			got := readJUnit(t, junit)
			if red := got.Failures + got.Errors; red != tt.wantRed || (red > 0) != (err != nil) {
				t.Errorf("%d red test cases, want %d; err = %v\n%s\n%s", red, tt.wantRed, err, readFile(t, junit), stdout)
			}
		})
	}
}

// When a suite can't start, because its model can't be prepared, no suite
// runs: the file is red, and names the suites that never ran.
func TestRunJUnitSuiteThatCannotStart(t *testing.T) {
	down := httptest.NewServer(http.NotFoundHandler())
	down.Close()
	t.Setenv("EVALWRIGHT_OPENAI_BASE_URL", down.URL+"/v1")
	suite := "name: %s\nmodels: [%s]\nprompt: hi\ncases: [{assert: [{contains: hi}]}]\n"
	junit := filepath.Join(t.TempDir(), "junit.xml")
	_, _, err := execute(t, "run", "-q", "--junit", junit,
		writeSuite(t, fmt.Sprintf(suite, "first", "mock:a")),
		writeSuite(t, fmt.Sprintf(suite, "second", "openai:m")),
		writeSuite(t, fmt.Sprintf(suite, "third", "mock:a")))
	if err == nil || errors.Is(err, errSuiteFailed) {
		t.Fatalf("err = %v, want one that exits with 2", err)
	}
	got := readJUnit(t, junit)
	if got.Errors != 1 || len(got.Suites) != 1 || got.Suites[0].Name != "second" ||
		got.Suites[0].Cases[0].Error.Message != "the suite could not run; suites not run: first, third" {
		t.Errorf("junit = %+v", got)
	}
}

// When a suite can't start, no suite runs, and the results file must say
// so and name the suites that never ran, as the JUnit file does.
func TestRunOutputSuiteThatCannotStart(t *testing.T) {
	down := httptest.NewServer(http.NotFoundHandler())
	down.Close()
	t.Setenv("EVALWRIGHT_OPENAI_BASE_URL", down.URL+"/v1")
	suite := func(name, model string) string {
		return writeSuite(t, fmt.Sprintf("name: %s\nmodels: [%s]\nprompt: hi\ncases: [{assert: [{contains: hi}]}]\n", name, model))
	}
	first, second, third := suite("first", "mock:a"), suite("second", "openai:m"), suite("third", "mock:a")

	for _, tt := range []struct {
		name   string
		suites []string
		want   string // suite: ran, error or not run
	}{
		{"a later suite", []string{first, second, third}, "first:not run second:error third:not run"},
		{"the first suite", []string{second, third}, "second:error third:not run"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			results, junit := filepath.Join(dir, "results.json"), filepath.Join(dir, "junit.xml")
			// A file from an earlier run, which must not survive.
			if err := os.WriteFile(results, []byte(`[{"suite":"old","results":[]}]`), 0o644); err != nil {
				t.Fatal(err)
			}
			args := append([]string{"run", "-q", "-o", results, "--junit", junit}, tt.suites...)
			if _, _, err := execute(t, args...); err == nil || errors.Is(err, errSuiteFailed) {
				t.Fatalf("err = %v, want one that exits with 2", err)
			}

			b := readFile(t, results)
			var reps []runner.Report
			if err := json.Unmarshal([]byte(b), &reps); err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, r := range reps {
				state := "ran"
				switch {
				case r.NotRun:
					state = "not run"
				case r.Error != "":
					state = "error"
				}
				got = append(got, r.Suite+":"+state)
			}
			if strings.Join(got, " ") != tt.want {
				t.Errorf("results file says %v, want %s\n%s", got, tt.want, b)
			}
			// Added entries keep every field, so strict readers can still read them.
			var raw []map[string]any
			if err := json.Unmarshal([]byte(b), &raw); err != nil {
				t.Fatal(err)
			}
			for _, r := range raw {
				for _, key := range []string{"suite", "started", "duration_ns", "results"} {
					if _, ok := r[key]; !ok {
						t.Errorf("entry %v has no %q", r["suite"], key)
					}
				}
				if r["results"] == nil {
					t.Errorf("entry %v has null results, want []", r["suite"])
				}
			}

			// The JUnit file agrees about which suites ran and which didn't.
			var ran []string
			for _, s := range readJUnit(t, junit).Suites {
				ran = append(ran, strings.SplitN(s.Name, " · ", 2)[0])
			}
			var wantRan []string
			for _, r := range reps {
				if !r.NotRun {
					wantRan = append(wantRan, r.Suite)
				}
			}
			if strings.Join(ran, " ") != strings.Join(wantRan, " ") {
				t.Errorf("JUnit file has suites %v, results file ran %v", ran, wantRan)
			}
		})
	}
}

// A suite file that doesn't load stops evalwright before anything runs, so
// a results file already at the path is left as it is.
func TestRunOutputKeptWhenSuitesDontLoad(t *testing.T) {
	results := filepath.Join(t.TempDir(), "results.json")
	old := `[{"suite":"old","results":[]}]`
	if err := os.WriteFile(results, []byte(old), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := execute(t, "run", "-q", "-o", results, writeSuite(t, "name: x\n")); err == nil {
		t.Fatal("want an error for a suite with no models or cases")
	}
	if got := readFile(t, results); got != old {
		t.Errorf("results file = %s, want it unchanged", got)
	}
}

// A path that can't be written doesn't cost the user the other file.
func TestRunJUnitWrittenWhenOutputFails(t *testing.T) {
	dir := t.TempDir()
	junit := filepath.Join(dir, "junit.xml")
	// A folder that can't be written to is found only when the file is
	// created, unlike a missing folder or a folder in the file's place.
	if runtime.GOOS == "windows" {
		t.Skip("a read-only folder can still be written to on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root can write to a read-only folder")
	}
	readOnly := filepath.Join(dir, "read-only")
	if err := os.Mkdir(readOnly, 0o555); err != nil {
		t.Fatal(err)
	}
	_, _, err := execute(t, "run", "../../examples/offline.yaml", "-q", "--junit", junit, "-o", filepath.Join(readOnly, "r.json"))
	if err == nil || errors.Is(err, errSuiteFailed) {
		t.Errorf("err = %v, want the failed write", err)
	}
	if got := readJUnit(t, junit); len(got.Suites) == 0 || got.Failures+got.Errors != 0 {
		t.Errorf("junit = %+v, want the suites' passing results", got)
	}
}

// symlink makes link point to target. It returns an error where the
// system doesn't let this user make links, as Windows doesn't without
// developer mode or administrator rights; tests that need the link skip
// then, and the others still run.
func symlink(t *testing.T, target, link string) error {
	t.Helper()
	return os.Symlink(target, link)
}

// Paths that can't work are reported before anything runs: one file would
// overwrite another, for example the baseline with results, or a folder
// to write in doesn't exist.
func TestRunBadPaths(t *testing.T) {
	dir := t.TempDir()
	same := filepath.Join(dir, "same")
	// An existing baseline, and another name for it.
	base, link := filepath.Join(dir, "base.json"), filepath.Join(dir, "link.json")
	if err := os.WriteFile(base, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	linkErr := symlink(t, base, link)
	// A folder reached through a link, for files that don't exist yet.
	sub, subLink := filepath.Join(dir, "sub"), filepath.Join(dir, "sublink")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	linkErr = errors.Join(linkErr, symlink(t, sub, subLink))
	// A suite, and another name for it.
	suitePath := filepath.Join(dir, "s.yaml")
	suiteSrc := "name: s\nmodels: [mock:a]\nprompt: hi\ncases: [{assert: [{contains: hi}]}]\n"
	if err := os.WriteFile(suitePath, []byte(suiteSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	// A suite whose prompt is in another file.
	promptPath, promptSuite := filepath.Join(dir, "prompt.txt"), filepath.Join(dir, "p.yaml")
	if err := os.WriteFile(promptPath, []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(promptSuite, []byte("name: p\nmodels: [mock:a]\nprompt_file: prompt.txt\ncases: [{assert: [{contains: hi}]}]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	suiteLink := filepath.Join(dir, "s-link.yaml")
	linkErr = errors.Join(linkErr, symlink(t, suitePath, suiteLink))
	for _, tt := range []struct {
		args  []string
		want  string
		links bool // the row uses a symbolic link
	}{
		{[]string{"-o", suitePath}, "--output names the suite file " + suitePath, false},
		{[]string{"--junit", suitePath}, "--junit names the suite file " + suitePath, false},
		{[]string{"--save-baseline", suiteLink}, "--save-baseline names the suite file " + suitePath, true},
		{[]string{"-o", promptPath}, "--output names the prompt_file " + promptPath + " of " + promptSuite, false},
		{[]string{"-o", sub}, "--output names a folder, not a file: " + sub, false},
		{[]string{"--junit", sub}, "--junit names a folder, not a file: " + sub, false},
		{[]string{"--save-baseline", sub}, "--save-baseline names a folder, not a file: " + sub, false},
		{[]string{"--junit", filepath.Join(dir, "nope", "j.xml")}, "--junit: folder", false},
		{[]string{"-o", filepath.Join(dir, "nope", "r.json")}, "--output: folder", false},
		{[]string{"--save-baseline", filepath.Join(dir, "nope", "b.json")}, "--save-baseline: folder", false},
		{[]string{"--junit", same, "-o", same}, "--junit and --output name the same file", false},
		{[]string{"--junit", same, "--baseline", same}, "--junit and --baseline name the same file", false},
		{[]string{"--junit", same, "--save-baseline", same}, "--junit and --save-baseline name the same file", false},
		{[]string{"-o", same, "--baseline", same}, "--output and --baseline name the same file", false},
		{[]string{"-o", same, "--save-baseline", same}, "--output and --save-baseline name the same file", false},
		{[]string{"--save-baseline", same, "--baseline", same}, "--baseline and --save-baseline name the same file", false},
		{[]string{"-o", link, "--baseline", base}, "--output and --baseline name the same file", true},
		{[]string{"-o", filepath.Join(subLink, "r.json"), "--junit", filepath.Join(sub, "r.json")}, "--junit and --output name the same file", true},
	} {
		t.Run(strings.Join(tt.args, " "), func(t *testing.T) {
			if tt.links && linkErr != nil {
				t.Skipf("can't make a symbolic link here: %v", linkErr)
			}
			_, stderr, err := execute(t, append([]string{"run", "../../examples/offline.yaml", suitePath, promptSuite}, tt.args...)...)
			if err == nil || !strings.Contains(err.Error(), tt.want) || strings.Contains(stderr, "▶") {
				t.Errorf("err = %v, want %q before anything runs", err, tt.want)
			}
		})
	}
	if got := readFile(t, base); got != "{}" {
		t.Errorf("baseline = %q, want it untouched", got)
	}
	if got := readFile(t, suitePath); got != suiteSrc {
		t.Errorf("suite = %q, want it untouched", got)
	}
	if got := readFile(t, promptPath); got != "hi" {
		t.Errorf("prompt_file = %q, want it untouched", got)
	}
}

// Results and baselines are kept by suite name, so two suites with one
// name in a run would be compared with each other's baseline.
func TestRunRejectsRepeatedSuiteName(t *testing.T) {
	src := "name: same\nmodels: [mock:a]\nprompt: hi\ncases: [{assert: [{contains: hi}]}]\n"
	first, second := writeSuite(t, src), writeSuite(t, src)
	_, stderr, err := execute(t, "run", first, second)
	if err == nil || !strings.Contains(err.Error(), `suite name "same" is also used by `+first) || strings.Contains(stderr, "▶") {
		t.Errorf("err = %v, want the repeated name, before anything runs", err)
	}
}

func TestRunInterruptedStillWritesResults(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// A fake Ollama that answers the first case, then gets Ctrl-C during the second.
	var mu sync.Mutex
	chats := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/show" {
			fmt.Fprint(w, `{}`)
			return
		}
		var body struct{ Messages []any }
		_ = json.NewDecoder(r.Body).Decode(&body)
		if len(body.Messages) == 0 { // warm-up
			fmt.Fprint(w, `{"done":true}`)
			return
		}
		mu.Lock()
		chats++
		n := chats
		mu.Unlock()
		if n == 1 {
			fmt.Fprint(w, `{"message":{"role":"assistant","content":"hi"},"done":true}`)
			return
		}
		cancel()
		<-r.Context().Done()
	}))
	defer srv.Close()
	t.Setenv("OLLAMA_HOST", srv.URL)

	path := writeSuite(t, "name: x\nmodels: [ollama:m]\nprompt: hi\ncases: [{assert: [{contains: hi}]}, {assert: [{contains: hi}]}]\n")
	next := writeSuite(t, "name: next\nmodels: [mock:a]\nprompt: hi\ncases: [{assert: [{contains: hi}]}]\n")
	resultsPath, junit := filepath.Join(t.TempDir(), "results.json"), filepath.Join(t.TempDir(), "junit.xml")
	_, _, err := executeContext(ctx, t, "run", path, next, "-o", resultsPath, "--junit", junit)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}

	b, err := os.ReadFile(resultsPath)
	if err != nil {
		t.Fatalf("partial results were not saved: %v", err)
	}
	var reps []runner.Report
	if err := json.Unmarshal(b, &reps); err != nil {
		t.Fatal(err)
	}
	if len(reps) != 2 || !reps[0].Interrupted || reps[0].Error != "" || len(reps[0].Results) != 1 || !reps[0].Results[0].Pass ||
		reps[1].Suite != "next" || !reps[1].NotRun {
		t.Errorf("saved results = %s, want 1 interrupted report with the 1 finished case, then next not run", b)
	}
	j := readJUnit(t, junit)
	if j.Errors != 1 || len(j.Suites) != 1 || len(j.Suites[0].Cases) != 2 ||
		j.Suites[0].Cases[1].Error.Message != "the run was interrupted; suites not run: next" {
		t.Errorf("junit = %+v, want the finished case and the interruption", j)
	}
}

func TestRunBaselineGate(t *testing.T) {
	dir := t.TempDir()
	base := filepath.Join(dir, "base.json")
	// The mock echoes the prompt; "refunds" always fails, a known failure.
	suiteSrc := `name: gate
models: [mock:echo]
prompt: "Returns are accepted within 30 days ({{.q}})"
samples: 5
cases:
  - {name: window, vars: {q: a}, assert: [{contains: "30 days"}]}
  - {name: again, vars: {q: b}, assert: [{contains: "30 days"}]}
  - {name: refunds, vars: {q: c}, assert: [{contains: "refund"}]}
`
	path := writeSuite(t, suiteSrc)

	// Saving works even though a case fails; the run itself still fails.
	_, stderr, err := execute(t, "run", path, "-q", "--save-baseline", base)
	if !errors.Is(err, errSuiteFailed) || !strings.Contains(stderr, "Saved baseline to "+base) {
		t.Fatalf("save: err = %v, stderr = %q", err, stderr)
	}

	// Unchanged: the known failure doesn't fail the gate.
	stdout, _, err := execute(t, "run", path, "-q", "--baseline", base)
	if err != nil || !strings.Contains(stdout, "Every case (3) gave the same answers as in the baseline.") || !strings.Contains(stdout, "PASS  gate") {
		t.Errorf("unchanged run: err = %v\n%s", err, stdout)
	}

	// A prompt edit that breaks two cases is a regression.
	edited := writeSuite(t, strings.Replace(suiteSrc, "within 30 days", "within 14 days", 1))
	stdout, _, err = execute(t, "run", edited, "-q", "--baseline", base)
	if !errors.Is(err, errSuiteFailed) || !strings.Contains(stdout, "mock:echo regressed on window: 0/5, was 5/5") ||
		!strings.Contains(stdout, "FAIL  gate") {
		t.Errorf("edited run: err = %v\n%s", err, stdout)
	}

	// A new model is reported, never failed.
	stdout, _, err = execute(t, "run", path, "-q", "--baseline", base, "--models", "mock:echo,mock:other")
	if err != nil || !strings.Contains(stdout, "mock:other: new, not in the baseline.") {
		t.Errorf("new model: err = %v\n%s", err, stdout)
	}
}

// A baseline without results for the suite, here because the suite was
// renamed, can't excuse failures: every case must pass, as without one.
// New models and cases pass the gate, as before, and the report names them
// as not gated.
func TestRunBaselineWarnsAboutUngated(t *testing.T) {
	base := filepath.Join(t.TempDir(), "base.json")
	old := "name: s\nmodels: [mock:a]\nprompt: \"{{.q}}\"\n%scases: [{name: c1, vars: {q: hi}, assert: [{contains: hi}]}]\n"
	if _, _, err := execute(t, "run", "-q", writeSuite(t, fmt.Sprintf(old, "")), "--save-baseline", base); err != nil {
		t.Fatal(err)
	}
	grown := "name: %s\nmodels: [mock:a, mock:b]\nprompt: \"{{.q}}\"\n%scases:\n" +
		"  - {name: c1, vars: {q: hi}, assert: [{contains: hi}]}\n" +
		"  - {name: c2, vars: {q: no}, assert: [{contains: hi}]}\n"
	for _, tt := range []struct {
		name, suite string
		want        []string
	}{
		{"new model and case", fmt.Sprintf(grown, "s", ""), []string{
			"warning: not gated, because the baseline has no results for them:\n    models: mock:b\n    cases: c2 (on mock:a)\n  Save a new baseline",
		}},
		{"min_pass_rate", fmt.Sprintf(grown, "s", "min_pass_rate: 50%\n"), []string{
			"    cases: c2 (on mock:a)\n  min_pass_rate still applies to them. Save a new baseline",
		}},
		{"suite missing from the baseline", fmt.Sprintf(grown, "renamed", "min_pass_rate: 50%\n"), nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			stdout, _, err := execute(t, "run", "-q", writeSuite(t, tt.suite), "--baseline", base)
			if err != nil {
				t.Fatalf("err = %v, want a pass: new models and cases aren't gated\n%s", err, stdout)
			}
			for _, want := range tt.want {
				if !strings.Contains(stdout, want) {
					t.Errorf("missing %q:\n%s", want, stdout)
				}
			}
			if tt.want == nil && strings.Contains(stdout, "not gated") {
				t.Errorf("a suite missing from the baseline is gated in full:\n%s", stdout)
			}
		})
	}
}

func TestRunBaselineMissingSuite(t *testing.T) {
	base := filepath.Join(t.TempDir(), "base.json")
	suiteSrc := "name: %s\nmodels: [mock:echo]\nprompt: hello\ncases: [{assert: [{contains: %s}]}]\n"
	if _, _, err := execute(t, "run", writeSuite(t, fmt.Sprintf(suiteSrc, "before", "hello")), "-q", "--save-baseline", base); err != nil {
		t.Fatalf("save: %v", err)
	}

	stdout, _, err := execute(t, "run", writeSuite(t, fmt.Sprintf(suiteSrc, "after", "goodbye")), "-q", "--baseline", base)
	if !errors.Is(err, errSuiteFailed) ||
		!strings.Contains(stdout, "the baseline has no results for suite after, so every case must pass: 1 of 1 results failed") {
		t.Errorf("failing run: err = %v, want errSuiteFailed\n%s", err, stdout)
	}

	stdout, _, err = execute(t, "run", writeSuite(t, fmt.Sprintf(suiteSrc, "after", "hello")), "-q", "--baseline", base)
	if err != nil || !strings.Contains(stdout, "The baseline has no results for suite after") {
		t.Errorf("passing run: err = %v\n%s", err, stdout)
	}
}

const testKey = "sk-test-0123456789abcdef"

// fakeOpenAI starts an OpenAI-compatible server whose model repeats the
// prompt, like the mock provider, and points evalwright at it. A prompt
// containing "fail" gets an error that repeats the request's Authorization
// header. It returns the number of chat requests the server received.
func fakeOpenAI(t *testing.T, key string) *int {
	t.Helper()
	var mu sync.Mutex
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct{ Content string }
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		requests++
		mu.Unlock()
		prompt := body.Messages[len(body.Messages)-1].Content
		if strings.Contains(prompt, "fail") {
			w.WriteHeader(http.StatusUnprocessableEntity) // not retried, so the test doesn't wait
			fmt.Fprintf(w, `{"error":{"message":"upstream failed for %s"}}`, r.Header.Get("Authorization"))
			return
		}
		content, _ := json.Marshal(prompt)
		// Like the llama.cpp server without --alias, report the model by
		// the path of its file.
		fmt.Fprintf(w, "data: {\"model\":\"/home/someone/models/m.gguf\",\"choices\":[{\"delta\":{\"content\":%s},\"finish_reason\":\"stop\"}]}\n\n", content)
		fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":3}}\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)
	t.Setenv("EVALWRIGHT_OPENAI_BASE_URL", srv.URL+"/v1")
	t.Setenv("EVALWRIGHT_OPENAI_API_KEY", key)
	return &requests
}

func TestRunOpenAI(t *testing.T) {
	fakeOpenAI(t, "")
	path := writeSuite(t, "name: x\nmodels: [openai:org/model:7b]\noptions: {temperature: 0.7, max_tokens: 64}\nprompt: \"Paris is the capital.\"\ncases: [{assert: [{contains: Paris}]}]\n")
	stdout, _, err := execute(t, "run", path, "-q")
	if err != nil || !strings.Contains(stdout, "PASS  x") {
		t.Errorf("err = %v\n%s", err, stdout)
	}
}

func TestRunOpenAIChecksBeforeContactingServer(t *testing.T) {
	requests := fakeOpenAI(t, "")
	path := writeSuite(t, "name: x\nmodels: [openai:m]\noptions: {top_k: 20}\nprompt: hi\ncases: [{assert: [{contains: hi}]}]\n")
	_, _, err := execute(t, "run", path, "-q")
	if err == nil || errors.Is(err, errSuiteFailed) || !strings.Contains(err.Error(), "options.top_k") || *requests != 0 {
		t.Errorf("err = %v after %d requests, want an error naming top_k before any request", err, *requests)
	}

	t.Setenv("EVALWRIGHT_OPENAI_BASE_URL", "")
	path = writeSuite(t, "name: x\nmodels: [openai:m]\nprompt: hi\ncases: [{assert: [{contains: hi}]}]\n")
	if _, _, err := execute(t, "run", path, "-q"); err == nil || !strings.Contains(err.Error(), "set EVALWRIGHT_OPENAI_BASE_URL") {
		t.Errorf("unconfigured: err = %v", err)
	}
}

// A server that never answers the check before the run fails the run once
// --timeout passes, instead of hanging it.
func TestRunOpenAITimeoutBeforeRun(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		// Read the body so the server notices when the client gives up.
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)
	t.Setenv("EVALWRIGHT_OPENAI_BASE_URL", srv.URL+"/v1")
	path := writeSuite(t, "name: x\nmodels: [openai:m]\nprompt: hi\ncases: [{assert: [{contains: hi}]}]\n")

	done := make(chan error, 1)
	go func() {
		_, _, err := execute(t, "run", path, "-q", "--timeout", "200ms")
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || errors.Is(err, errSuiteFailed) || !strings.Contains(err.Error(), "timed out after 200ms") {
			t.Errorf("err = %v, want a timeout before any case", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the run hung")
	}
}

// The API key appears nowhere evalwright writes, even when the server
// repeats it in an error: not the report, progress, warnings, -o results,
// the JUnit file or the baseline.
func TestRunOpenAINeverShowsKey(t *testing.T) {
	fakeOpenAI(t, testKey)
	dir := t.TempDir()
	results, base, junit := filepath.Join(dir, "results.json"), filepath.Join(dir, "base.json"), filepath.Join(dir, "junit.xml")
	path := writeSuite(t, `name: x
models: [openai:m]
prompt: "{{.q}}"
cases:
  - {name: ok, vars: {q: Paris}, assert: [{contains: Paris}]}
  - {name: broken, vars: {q: please fail}, assert: [{contains: Paris}]}
`)
	stdout, stderr, err := execute(t, "run", path, "-o", results, "--save-baseline", base, "--junit", junit)
	if !errors.Is(err, errSuiteFailed) || !strings.Contains(stdout, "[redacted]") || !strings.Contains(readFile(t, junit), "[redacted]") {
		t.Fatalf("err = %v, want a failed run whose error shows the redacted key\n%s", err, stdout)
	}
	for name, text := range map[string]string{"stdout": stdout, "stderr": stderr, "results": readFile(t, results), "baseline": readFile(t, base), "junit": readFile(t, junit)} {
		if strings.Contains(text, testKey) {
			t.Errorf("%s contains the API key:\n%s", name, text)
		}
	}
}

// A server that names its model by a file path has only the file name
// recorded: no user name or directory reaches the results or a baseline,
// which users commit.
func TestRunOpenAIServedModelPathNotRecorded(t *testing.T) {
	fakeOpenAI(t, "")
	dir := t.TempDir()
	results, base := filepath.Join(dir, "results.json"), filepath.Join(dir, "base.json")
	path := writeSuite(t, "name: x\nmodels: [openai:m]\nprompt: Paris\ncases: [{assert: [{contains: Paris}]}]\n")
	stdout, _, err := execute(t, "run", path, "-o", results, "--save-baseline", base)
	if err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{"report": stdout, "results": readFile(t, results), "baseline": readFile(t, base)} {
		if strings.Contains(text, "someone") || strings.Contains(text, "/models/") {
			t.Errorf("%s records the model's path:\n%s", name, text)
		}
	}
	if b := readFile(t, base); !strings.Contains(b, `"m.gguf"`) {
		t.Errorf("baseline doesn't record the file name:\n%s", b)
	}
}

// models lists the endpoint's models even when Ollama can't be reached.
func TestModelsListsOpenAI(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"object":"list","data":[{"id":"tiny-model"},{"id":"org/model:7b"}]}`)
	}))
	t.Cleanup(srv.Close)
	down := httptest.NewServer(http.NotFoundHandler())
	down.Close()
	t.Setenv("OLLAMA_HOST", down.URL)
	t.Setenv("EVALWRIGHT_OPENAI_BASE_URL", srv.URL+"/v1")

	stdout, stderr, err := execute(t, "models")
	if err != nil || !strings.Contains(stdout, "openai:org/model:7b\nopenai:tiny-model\n") || !strings.Contains(stderr, "warning: listing Ollama's models") {
		t.Errorf("err = %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestRunBaselineErrors(t *testing.T) {
	dir := t.TempDir()
	base := filepath.Join(dir, "base.json")
	for _, tt := range []struct {
		args    []string
		wantErr string
	}{
		{[]string{"--baseline", base, "--save-baseline", filepath.Join(dir, ".", "base.json")}, "name the same file"},
		{[]string{"--save-baseline", filepath.Join(dir, "nope", "base.json")}, "--save-baseline: folder"},
	} {
		_, _, err := execute(t, append([]string{"run", "../../examples/offline.yaml", "-q"}, tt.args...)...)
		if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
			t.Errorf("%v: error = %v, want %q", tt.args, err, tt.wantErr)
		}
	}
	// The system's own words for a missing file differ, so check its kind.
	missing := filepath.Join(dir, "missing.json")
	if _, _, err := execute(t, "run", "../../examples/offline.yaml", "-q", "--baseline", missing); !errors.Is(err, fs.ErrNotExist) || !strings.Contains(err.Error(), "missing.json") {
		t.Errorf("missing baseline: error = %v, want one naming the file that doesn't exist", err)
	}
}

func TestRunSamplesOverridesSuite(t *testing.T) {
	stdout, _, err := execute(t, "run", "../../examples/offline.yaml", "-q", "--samples", "3")
	if err != nil || !strings.Contains(stdout, "6/6") {
		t.Errorf("err = %v, want 2 cases × 3 samples:\n%s", err, stdout)
	}
	for _, n := range []string{"0", "-1"} {
		if _, _, err := execute(t, "run", "../../examples/offline.yaml", "--samples", n); err == nil || !strings.Contains(err.Error(), "--samples must be at least 1") {
			t.Errorf("--samples %s: error = %v", n, err)
		}
	}
	// Each sample's seed must still be valid with more samples.
	path := writeSuite(t, "name: x\nmodels: [mock:echo]\noptions: {seed: 4294967294}\nprompt: hi\ncases: [{assert: [{contains: hi}]}]\n")
	if _, _, err := execute(t, "run", path, "--samples", "5"); err == nil || !strings.Contains(err.Error(), "options.seed is too large") {
		t.Errorf("error = %v, want a seed range error", err)
	}
}

// A version set with -ldflags wins; otherwise go install's module version
// is shown, but never the "(devel)" of a local build.
func TestVersionOf(t *testing.T) {
	built := func(v string) func() (*debug.BuildInfo, bool) {
		return func() (*debug.BuildInfo, bool) { return &debug.BuildInfo{Main: debug.Module{Version: v}}, true }
	}
	noInfo := func() (*debug.BuildInfo, bool) { return nil, false }
	for _, tt := range []struct {
		name, set string
		buildInfo func() (*debug.BuildInfo, bool)
		want      string
	}{
		{"ldflags win", "v0.1.0", built("v0.0.9"), "v0.1.0"},
		{"go install", "dev", built("v0.1.0"), "v0.1.0"},
		{"local build", "dev", built("(devel)"), "dev"},
		{"no module version", "dev", built(""), "dev"},
		{"no build info", "dev", noInfo, "dev"},
	} {
		if got := versionOf(tt.set, tt.buildInfo); got != tt.want {
			t.Errorf("%s: versionOf(%q) = %q, want %q", tt.name, tt.set, got, tt.want)
		}
	}
}

// hangingServer accepts connections and never answers.
func hangingServer(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body) // or Close waits for the request
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// An Ollama server that never answers fails the checks before the run
// within --timeout, and the model list within its own --timeout.
func TestOllamaThatNeverAnswers(t *testing.T) {
	t.Setenv("OLLAMA_HOST", hangingServer(t))
	t.Setenv("EVALWRIGHT_OPENAI_BASE_URL", "")
	path := writeSuite(t, "name: x\nmodels: [ollama:m]\nprompt: hi\ncases: [{assert: [{contains: hi}]}]\n")

	start := time.Now()
	_, _, err := execute(t, "run", "-q", path, "--timeout", "200ms")
	if err == nil || !strings.Contains(err.Error(), "the check before the run timed out after 200ms") {
		t.Errorf("run: err = %v, want a timeout", err)
	}
	_, _, err = execute(t, "models", "--timeout", "200ms")
	if err == nil || err.Error() != "listing Ollama's models timed out after 200ms" {
		t.Errorf("models: err = %v, want a timeout", err)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("took %s", d)
	}
}

// A password in OLLAMA_HOST appears in no error and no file.
func TestOllamaPasswordNotShown(t *testing.T) {
	down := httptest.NewServer(http.NotFoundHandler())
	down.Close()
	t.Setenv("OLLAMA_HOST", "http://user:s3cret@"+strings.TrimPrefix(down.URL, "http://"))
	path := writeSuite(t, "name: x\nmodels: [ollama:m]\nprompt: hi\ncases: [{assert: [{contains: hi}]}]\n")
	junit := filepath.Join(t.TempDir(), "junit.xml")
	stdout, stderr, err := execute(t, "run", path, "--junit", junit)
	if err == nil || !strings.Contains(err.Error(), "is it running?") {
		t.Fatalf("err = %v, want Ollama unreachable", err)
	}
	for name, text := range map[string]string{"error": err.Error(), "stdout": stdout, "stderr": stderr, "junit": readFile(t, junit)} {
		if strings.Contains(text, "s3cret") {
			t.Errorf("%s shows the password:\n%s", name, text)
		}
	}
	_, _, err = execute(t, "models")
	if err == nil || strings.Contains(err.Error(), "s3cret") {
		t.Errorf("models: err = %v, want one without the password", err)
	}
}

// A password in EVALWRIGHT_OPENAI_BASE_URL is refused before anything
// runs, and appears in no message and no file.
func TestOpenAIBaseURLPasswordNotShown(t *testing.T) {
	t.Setenv("EVALWRIGHT_OPENAI_BASE_URL", "http://user:s3cret@127.0.0.1:9/v1")
	path := writeSuite(t, "name: x\nmodels: [openai:m]\nprompt: hi\ncases: [{assert: [{contains: hi}]}]\n")
	dir := t.TempDir()
	results, junit := filepath.Join(dir, "results.json"), filepath.Join(dir, "junit.xml")
	stdout, stderr, err := execute(t, "run", path, "-o", results, "--junit", junit)
	if err == nil || !strings.Contains(err.Error(), "it contains credentials") {
		t.Fatalf("err = %v, want the URL refused", err)
	}
	for name, text := range map[string]string{"error": err.Error(), "stdout": stdout, "stderr": stderr} {
		if strings.Contains(text, "s3cret") {
			t.Errorf("%s shows the password:\n%s", name, text)
		}
	}
	// Refused before anything runs, so neither file is written.
	for _, f := range []string{results, junit} {
		if _, err := os.Stat(f); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: stat error = %v, want no file", f, err)
		}
	}
	if _, _, err := execute(t, "models"); err == nil || strings.Contains(err.Error(), "s3cret") {
		t.Errorf("models: err = %v, want the URL refused without the password", err)
	}
}

// models --timeout 0 means no limit, as it does for run.
func TestModelsTimeoutZeroMeansNoLimit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"models":[{"name":"m:latest"}]}`)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("OLLAMA_HOST", srv.URL)
	t.Setenv("EVALWRIGHT_OPENAI_BASE_URL", "")
	stdout, _, err := execute(t, "models", "--timeout", "0")
	if err != nil || !strings.Contains(stdout, "ollama:m:latest") {
		t.Errorf("err = %v, stdout = %q; want the list", err, stdout)
	}
}

// Requests that errored are named in a warning, even with -q, when a
// baseline is saved or compared with, by model and count, never by their
// text. Pass/fail and exit codes don't change.
func TestRunWarnsAboutErroredRequests(t *testing.T) {
	fakeOpenAI(t, "sk-test")
	path := writeSuite(t, "name: s\nmodels: [openai:m]\nprompt: \"{{.q}}\"\ncases:\n"+
		"  - {name: ok, vars: {q: hi}, assert: [{contains: hi}]}\n"+
		"  - {name: down, vars: {q: fail}, assert: [{contains: fail}]}\n")
	base := filepath.Join(t.TempDir(), "base.json")

	_, stderr, err := execute(t, "run", "-q", path, "--save-baseline", base)
	if !errors.Is(err, errSuiteFailed) {
		t.Fatalf("saving: err = %v, want exit 1 as before: a case failed", err)
	}
	if want := "warning: the baseline holds requests that errored, in suite s: model openai:m 1 of 2 samples. Each counts as a failed sample, and an error isn't an answer."; !strings.Contains(stderr, want) {
		t.Errorf("saving: stderr missing %q:\n%s", want, stderr)
	}

	stdout, stderr, err := execute(t, "run", "-q", path, "--baseline", base)
	if err != nil {
		t.Fatalf("comparing: err = %v, want a pass as before: a known failure", err)
	}
	if want := "warning: suite s: requests errored, which count as failed samples: model openai:m 1 of 2 now, 1 of 2 in the baseline"; !strings.Contains(stderr, want) {
		t.Errorf("comparing: stderr missing %q:\n%s", want, stderr)
	}
	// The errored case is tested, not taken as having repeated its answers.
	if strings.Contains(stdout, "Every case (2) gave the same answers") {
		t.Errorf("errors were taken as answers that repeated:\n%s", stdout)
	}
	if strings.Contains(stderr, "upstream failed") || strings.Contains(stderr, "sk-test") {
		t.Errorf("a warning shows an error's text:\n%s", stderr)
	}

	// A suite without errors gets no warning.
	healthy := writeSuite(t, "name: h\nmodels: [openai:m]\nprompt: hi\ncases: [{assert: [{contains: hi}]}]\n")
	healthyBase := filepath.Join(t.TempDir(), "base.json")
	if _, stderr, err := execute(t, "run", "-q", healthy, "--save-baseline", healthyBase); err != nil || strings.Contains(stderr, "errored") {
		t.Errorf("healthy save: err = %v, stderr = %s", err, stderr)
	}
	if _, stderr, err := execute(t, "run", "-q", healthy, "--baseline", healthyBase); err != nil || strings.Contains(stderr, "errored") {
		t.Errorf("healthy compare: err = %v, stderr = %s", err, stderr)
	}
}

// deadServer is an OpenAI-compatible server on which models named "dead…"
// answer the check before the run but error on every case, unless its
// prompt says "alive" or dead is false. It returns dead, set to true.
func deadServer(t *testing.T) *atomic.Bool {
	t.Helper()
	dead := new(atomic.Bool)
	dead.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model    string
			Messages []struct{ Content string }
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		prompt := body.Messages[len(body.Messages)-1].Content
		if dead.Load() && strings.HasPrefix(body.Model, "dead") && prompt != "Say OK." && !strings.Contains(prompt, "alive") {
			w.WriteHeader(http.StatusUnprocessableEntity) // not retried
			fmt.Fprint(w, `{"error":{"message":"model is broken"}}`)
			return
		}
		content, _ := json.Marshal(prompt)
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%s},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", content)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("EVALWRIGHT_OPENAI_BASE_URL", srv.URL+"/v1")
	t.Setenv("EVALWRIGHT_OPENAI_API_KEY", "")
	return dead
}

func twoModelSuite(t *testing.T, name, rules string) string {
	t.Helper()
	return writeSuite(t, fmt.Sprintf("name: %s\nmodels: [openai:ok, openai:dead]\nprompt: \"{{.q}}\"\n%scases:\n"+
		"  - {name: a, vars: {q: hi}, assert: [{contains: hi}]}\n"+
		"  - {name: b, vars: {q: hello}, assert: [{contains: hello}]}\n", name, rules))
}

// A model that got no answers fails the run under every rule, new models
// included, and the JUnit file agrees with the exit code.
func TestRunFailsModelWithoutAnswers(t *testing.T) {
	dead := deadServer(t)
	base := filepath.Join(t.TempDir(), "base.json")
	dead.Store(false)
	if _, _, err := execute(t, "run", "-q", twoModelSuite(t, "s", "samples: 2\n"), "--save-baseline", base); err != nil {
		t.Fatal(err)
	}
	onlyOK := filepath.Join(t.TempDir(), "only-ok.json")
	if _, _, err := execute(t, "run", "-q", writeSuite(t, "name: s\nmodels: [openai:ok]\nprompt: \"{{.q}}\"\nsamples: 2\ncases:\n"+
		"  - {name: a, vars: {q: hi}, assert: [{contains: hi}]}\n  - {name: b, vars: {q: hello}, assert: [{contains: hello}]}\n"), "--save-baseline", onlyOK); err != nil {
		t.Fatal(err)
	}
	dead.Store(true)

	for _, tt := range []struct {
		name  string
		rules string
		args  []string
	}{
		{"no rule", "samples: 2\n", nil},
		{"min_pass_rate", "samples: 2\nmin_pass_rate: 50%\n", nil},
		{"min_pass_rate 0%", "samples: 2\nmin_pass_rate: 0%\n", nil},
		{"baseline", "samples: 2\n", []string{"--baseline", base}},
		{"baseline, new model", "samples: 2\n", []string{"--baseline", onlyOK}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			junit := filepath.Join(t.TempDir(), "junit.xml")
			args := append([]string{"run", "-q", twoModelSuite(t, "s", tt.rules), "--junit", junit}, tt.args...)
			stdout, _, err := execute(t, args...)
			if !errors.Is(err, errSuiteFailed) {
				t.Fatalf("err = %v, want exit 1\n%s", err, stdout)
			}
			if want := "Failed because:\n  - openai:dead got no answers: all 4 requests errored, so nothing was tested"; !strings.Contains(stdout, want) {
				t.Errorf("stdout missing %q first:\n%s", want, stdout)
			}
			if strings.Contains(stdout, "openai:ok got no answers") {
				t.Errorf("the healthy model is named:\n%s", stdout)
			}
			j := readJUnit(t, junit)
			var overall string
			for _, s := range j.Suites {
				for _, c := range s.Cases {
					if strings.HasSuffix(s.Name, "openai:dead") && c.Name == "(overall)" {
						overall = c.Error.Message
					}
				}
			}
			if j.Errors == 0 || !strings.HasPrefix(overall, "openai:dead got no answers") {
				t.Errorf("junit = %+v, want an error on openai:dead's overall case", j)
			}
		})
	}
}

// One answer among many errors is an answer: the errors are failed
// samples, as before.
func TestRunOneAnswerIsNotNoAnswers(t *testing.T) {
	deadServer(t)
	path := writeSuite(t, "name: s\nmodels: [openai:dead]\nprompt: \"{{.q}}\"\nmin_pass_rate: 0%\ncases:\n"+
		"  - {name: a, vars: {q: alive}, assert: [{contains: alive}]}\n"+
		"  - {name: b, vars: {q: hi}, assert: [{contains: hi}]}\n"+
		"  - {name: c, vars: {q: hello}, assert: [{contains: hello}]}\n")
	if stdout, _, err := execute(t, "run", "-q", path); err != nil || strings.Contains(stdout, "no answers") {
		t.Errorf("err = %v, want a pass with min_pass_rate 0%%\n%s", err, stdout)
	}
}

// --save-baseline refuses a run in which a model got no answers, even in
// a later suite, with exit 2; the file at the path is left as it was, and
// -o and --junit are still written.
func TestRunRefusesToSaveBaselineWithoutAnswers(t *testing.T) {
	deadServer(t)
	dir := t.TempDir()
	base, results, junit := filepath.Join(dir, "base.json"), filepath.Join(dir, "results.json"), filepath.Join(dir, "junit.xml")
	old := []byte(`{"version": 1, "suites": [{"name": "old", "models": []}]}`)
	if err := os.WriteFile(base, old, 0o644); err != nil {
		t.Fatal(err)
	}
	healthy := writeSuite(t, "name: first\nmodels: [openai:ok]\nprompt: hi\ncases: [{assert: [{contains: hi}]}]\n")
	_, _, err := execute(t, "run", "-q", healthy, twoModelSuite(t, "second", ""), "--save-baseline", base, "-o", results, "--junit", junit)
	if err == nil || errors.Is(err, errSuiteFailed) || err.Error() != "not saving the baseline: openai:dead got no answers in suite second, so it would record nothing to compare with" {
		t.Fatalf("err = %v, want the save refused with exit 2", err)
	}
	if got, _ := os.ReadFile(base); !bytes.Equal(got, old) {
		t.Errorf("baseline = %s, want it untouched", got)
	}
	for _, f := range []string{results, junit} {
		if fi, err := os.Stat(f); err != nil || fi.Size() == 0 {
			t.Errorf("%s: %v, want it written", f, err)
		}
	}
}

// A baseline in which a model got no answers is refused before anything
// runs, even when the run uses only other models.
func TestRunRefusesBaselineWithoutAnswers(t *testing.T) {
	deadServer(t)
	base := filepath.Join(t.TempDir(), "base.json")
	if err := os.WriteFile(base, []byte(`{"version": 1, "suites": [{"name": "s", "models": [
		{"model": "openai:dead", "cases": [{"case": "a", "passed": 0, "total": 2, "fingerprint": {}, "outputs": "x", "errors": 2}]}]}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	_, stderr, err := execute(t, "run", twoModelSuite(t, "s", ""), "-m", "openai:ok", "--baseline", base)
	if err == nil || errors.Is(err, errSuiteFailed) || !strings.Contains(err.Error(), `model "openai:dead" got no answers in suite "s" when this baseline was saved, so the baseline can't be used, whichever models a run uses; save a new baseline`) || strings.Contains(stderr, "▶") {
		t.Errorf("err = %v, want the baseline refused before anything runs", err)
	}
}

// An interrupted run gets no verdict on models without answers: it exits
// 130, even if no request had finished.
func TestRunInterruptedBeforeAnyAnswer(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Messages []struct{ Content string } }
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Messages[len(body.Messages)-1].Content == "Say OK." {
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"OK\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
			return
		}
		cancel()
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)
	t.Setenv("EVALWRIGHT_OPENAI_BASE_URL", srv.URL+"/v1")
	stdout, _, err := executeContext(ctx, t, "run", "-q", writeSuite(t, "name: s\nmodels: [openai:m]\nprompt: hi\nmin_pass_rate: 0%\ncases: [{assert: [{contains: hi}]}]\n"))
	if !errors.Is(err, context.Canceled) || strings.Contains(stdout, "no answers") {
		t.Errorf("err = %v, want an interruption and no verdict\n%s", err, stdout)
	}
}

// Every suite's models are prepared before any suite runs: a model missing
// from the last suite stops the run before the first suite's cases.
// Problems from several suites are reported together, and a model missing
// from several suites is one error naming all their files.
func TestRunPreparesEverySuiteFirst(t *testing.T) {
	down := httptest.NewServer(http.NotFoundHandler())
	down.Close()
	t.Setenv("EVALWRIGHT_OPENAI_BASE_URL", down.URL+"/v1")
	suite := func(name, model string) string {
		return writeSuite(t, fmt.Sprintf("name: %s\nmodels: [%s]\nprompt: hi\ncases: [{assert: [{contains: hi}]}]\n", name, model))
	}
	ok, m1, m2, m1Again := suite("ok", "mock:a"), suite("one", "openai:m1"), suite("two", "openai:m2"), suite("again", "openai:m1")

	stdout, stderr, err := execute(t, "run", ok, m1, m2, m1Again)
	if err == nil || errors.Is(err, errSuiteFailed) {
		t.Fatalf("err = %v, want exit 2", err)
	}
	if strings.Contains(stderr, "▶") || strings.Contains(stdout, "Suite:") {
		t.Errorf("a suite ran:\n%s%s", stderr, stdout)
	}
	msg := err.Error()
	for _, want := range []string{
		m1 + ", " + m1Again + `: model "openai:m1": cannot reach the server`,
		m2 + `: model "openai:m2": cannot reach the server`,
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("error missing %q:\n%s", want, msg)
		}
	}
	if n := strings.Count(msg, `model "openai:m1"`); n != 1 {
		t.Errorf("openai:m1's error appears %d times, want once:\n%s", n, msg)
	}
}

// Ctrl-C while a later suite's models are being prepared: no suite has
// run, the one being prepared is interrupted, and the others weren't run,
// in -o and in --junit.
func TestRunInterruptedWhilePreparing(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Model string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Model == "slow" {
			cancel()
			<-r.Context().Done()
			return
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)
	t.Setenv("EVALWRIGHT_OPENAI_BASE_URL", srv.URL+"/v1")
	first := writeSuite(t, "name: first\nmodels: [openai:ok]\nprompt: hi\ncases: [{assert: [{contains: hi}]}]\n")
	second := writeSuite(t, "name: second\nmodels: [openai:slow]\nprompt: hi\ncases: [{assert: [{contains: hi}]}]\n")
	dir := t.TempDir()
	results, junit := filepath.Join(dir, "results.json"), filepath.Join(dir, "junit.xml")

	_, stderr, err := executeContext(ctx, t, "run", first, second, "-o", results, "--junit", junit)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want an interruption", err)
	}
	if strings.Contains(stderr, "▶") {
		t.Errorf("a suite ran:\n%s", stderr)
	}
	var reps []runner.Report
	if err := json.Unmarshal([]byte(readFile(t, results)), &reps); err != nil {
		t.Fatal(err)
	}
	if len(reps) != 2 || !reps[0].NotRun || !reps[1].Interrupted || reps[1].Error != "" {
		t.Errorf("results = %+v, want first not run and second interrupted", reps)
	}
	j := readJUnit(t, junit)
	if j.Errors != 1 || len(j.Suites) != 1 || j.Suites[0].Name != "second" ||
		j.Suites[0].Cases[0].Error.Message != "the run was interrupted; suites not run: first" {
		t.Errorf("junit = %+v, want second interrupted, naming first as not run", j)
	}
}
