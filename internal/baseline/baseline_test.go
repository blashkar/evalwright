package baseline

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/blashkar/evalwright/internal/provider"
	"github.com/blashkar/evalwright/internal/runner"
	"github.com/blashkar/evalwright/internal/stats"
	"github.com/blashkar/evalwright/internal/suite"
)

// run describes one model's results: the number of passing samples (out
// of 5) for each case, by case name.
type run map[string]int

// report builds a report in which each model answers its cases 5 times.
// Every case has the same fingerprint, and a passing sample answers "yes".
func report(models map[string]run, order ...string) *runner.Report {
	rep := &runner.Report{Suite: "s"}
	seen := map[string]bool{}
	for _, m := range order {
		for _, c := range sortedKeys(models[m]) {
			if !seen[c] {
				seen[c] = true
				rep.Cases = append(rep.Cases, runner.CaseInfo{Name: c, Fingerprint: runner.Fingerprint{Prompt: "p-" + c}})
			}
			for i := range 5 {
				pass := i < models[m][c]
				out := "no"
				if pass {
					out = "yes"
				}
				seed := int64(7 + i)
				rep.Results = append(rep.Results, runner.Result{
					Case: c, Model: m, Sample: i + 1, Output: out, Pass: pass, Seed: &seed,
					Latency: 100 * time.Millisecond,
				})
			}
		}
		rep.Models = append(rep.Models, runner.ModelInfo{Model: m})
	}
	return rep
}

func sortedKeys(r run) []string {
	var keys []string
	for k := range r {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// renamed returns a copy of rep for a suite with another name.
func renamed(rep *runner.Report, name string) *runner.Report {
	c := *rep
	c.Suite = name
	return &c
}

func baselineOf(t *testing.T, rep *runner.Report) *File {
	t.Helper()
	f, err := FromReports([]*runner.Report{rep})
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func statuses(cmp *Comparison) map[string]Status {
	out := map[string]Status{}
	for _, c := range cmp.Cases {
		out[c.Model+"/"+c.Case] = c.Status
	}
	return out
}

func TestSaveAndLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "base.json")
	f := baselineOf(t, report(map[string]run{"m": {"a": 5, "b": 2}}, "m"))
	if err := f.Save(path); err != nil {
		t.Fatal(err)
	}
	got, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	s, ok := got.Suite("s")
	if !ok || len(s.Models) != 1 || len(s.Models[0].Cases) != 2 {
		t.Fatalf("loaded %+v", got)
	}
	c := s.Models[0].Cases[1]
	if c.Case != "b" || c.Passed != 2 || c.Total != 5 || !slices.Equal(c.Seeds, []int64{7, 8, 9, 10, 11}) || c.Outputs == "" {
		t.Errorf("case b = %+v", c)
	}
	if s.Models[0].LatencyP50 != 100*time.Millisecond {
		t.Errorf("latency = %s", s.Models[0].LatencyP50)
	}
}

func TestLoadRejectsBadFiles(t *testing.T) {
	dir := t.TempDir()
	files := 0
	for name, content := range map[string]string{
		"not a baseline file":    `[1, 2]`,
		"no version":             `{"suites": []}`,
		"newer than this":        `{"version": 99, "suites": [{"name": "s"}]}`,
		"baseline has no suites": `{"version": 1}`,
		"baseline has more than one suite named \"s\", so only the first was ever compared with; give each suite its own name and save a new baseline": `{"version": 1, "suites": [{"name": "s"}, {"name": "t"}, {"name": "s"}]}`,
		"not a baseline file (version -1)": `{"version": -1, "suites": [{"name": "s"}]}`,
		"more than one model named \"m\"":  `{"version": 1, "suites": [{"name": "s", "models": [{"model": "m"}, {"model": "m"}]}]}`,
		"more than one case named \"a\"":   `{"version": 1, "suites": [{"name": "s", "models": [{"model": "m", "cases": [{"case": "a", "passed": 1, "total": 1}, {"case": "a", "passed": 0, "total": 1}]}]}]}`,
		"passed 5 of 1 samples":            `{"version": 1, "suites": [{"name": "s", "models": [{"model": "m", "cases": [{"case": "a", "passed": 5, "total": 1}]}]}]}`,
		"passed 0 of -3 samples":           `{"version": 1, "suites": [{"name": "s", "models": [{"model": "m", "cases": [{"case": "a", "passed": 0, "total": -3}]}]}]}`,
		"passed -1 of 1 samples":           `{"version": 1, "suites": [{"name": "s", "models": [{"model": "m", "cases": [{"case": "a", "passed": -1, "total": 1}]}]}]}`,
		"has 9 errors in 1 samples":        `{"version": 1, "suites": [{"name": "s", "models": [{"model": "m", "cases": [{"case": "a", "passed": 0, "total": 1, "errors": 9}]}]}]}`,
		"has -1 errors in 1 samples":       `{"version": 1, "suites": [{"name": "s", "models": [{"model": "m", "cases": [{"case": "a", "passed": 0, "total": 1, "errors": -1}]}]}]}`,
	} {
		files++
		path := filepath.Join(dir, fmt.Sprintf("file%d", files))
		if content != "" {
			if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := Load(path); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s: error = %v", name, err)
		}
	}
	// The system's own words for a missing file differ, so check its kind.
	if _, err := Load(filepath.Join(dir, "missing")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing file: error = %v, want one that it doesn't exist", err)
	}
}

func TestFromReportsRejectsInterruptedRun(t *testing.T) {
	rep := report(map[string]run{"m": {"a": 5}}, "m")
	rep.Interrupted = true
	if _, err := FromReports([]*runner.Report{rep}); err == nil || !strings.Contains(err.Error(), "interrupted") {
		t.Errorf("error = %v", err)
	}
}

func TestCompare(t *testing.T) {
	base := baselineOf(t, report(map[string]run{
		"m":   {"same": 5, "fails": 0, "drop": 5, "rise": 0, "wobble": 4, "gone": 5},
		"old": {"same": 5},
	}, "m", "old"))

	now := report(map[string]run{
		"m":   {"same": 5, "fails": 0, "drop": 0, "rise": 5, "wobble": 3, "added": 1},
		"new": {"same": 5},
	}, "m", "new")
	cmp := Compare(base, now)

	want := map[string]Status{
		"m/same":   Identical,
		"m/fails":  Identical, // a known failure that didn't change
		"m/drop":   Regressed,
		"m/rise":   Improved,
		"m/wobble": Changed, // 4/5 to 3/5 is noise
		"m/added":  New,
		"m/gone":   Removed,
		"new/same": New,
	}
	if got := statuses(cmp); !mapsEqual(got, want) {
		t.Errorf("statuses = %v\nwant       %v", got, want)
	}
	if !slices.Equal(cmp.RemovedModels, []string{"old"}) {
		t.Errorf("removed models = %v", cmp.RemovedModels)
	}
	if len(cmp.Models) != 2 || cmp.Models[0].New || !cmp.Models[1].New {
		t.Errorf("models = %+v", cmp.Models)
	}
	for _, c := range cmp.Cases {
		if c.Case == "drop" && (c.P < 0.01 || c.P >= 0.05) {
			// one-sided 0/5 vs 5/5 is 0.004, times 5 shared cases (Holm)
			t.Errorf("drop p = %v, want about 0.02", c.P)
		}
	}
}

func mapsEqual(a, b map[string]Status) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func TestCompareSaysWhatChanged(t *testing.T) {
	base := baselineOf(t, report(map[string]run{"m": {"a": 5, "b": 5}}, "m"))
	base.Suites[0].Models[0].Digest = "sha256:old"

	now := report(map[string]run{"m": {"a": 5, "b": 5}}, "m")
	now.Models[0].Digest = "sha256:new"
	now.Cases[0].Fingerprint.Prompt = "edited"
	now.Results[len(now.Results)-1].Output = "yes, differently"

	cmp := Compare(base, now)
	if !cmp.Models[0].BuildChanged() || !cmp.Models[0].Same {
		t.Errorf("model = %+v, want a changed build and the same pass counts", cmp.Models[0])
	}
	got := map[string][]string{}
	for _, c := range cmp.Cases {
		if c.Status != Unchanged {
			t.Errorf("%s: status %s, want unchanged: same pass count, different inputs", c.Case, c.Status)
		}
		got[c.Case] = c.Changes
	}
	if !slices.Equal(got["a"], []string{"prompt", "model build"}) || !slices.Equal(got["b"], []string{"model build"}) {
		t.Errorf("changes = %v", got)
	}
}

func TestCompareTestsOnlyChangedCases(t *testing.T) {
	// 21 cases at 5 samples. Corrected for all 21, even 5/5 falling to 0/5
	// isn't significant (21 × 0.004 = 0.083). But only one case was edited,
	// and the other 20 reproduced exactly, so only it is tested.
	baseRun, nowRun := run{}, run{}
	for i := range 21 {
		c := fmt.Sprintf("c%02d", i)
		baseRun[c], nowRun[c] = 5, 5
	}
	nowRun["c00"] = 0
	base := baselineOf(t, report(map[string]run{"m": baseRun}, "m"))
	now := report(map[string]run{"m": nowRun}, "m")
	now.Cases[0].Fingerprint.Prompt = "edited"

	cmp := Compare(base, now)
	c := cmp.Cases[0]
	if c.Case != "c00" || c.Status != Regressed || math.Abs(c.P-1/252.0) > 1e-9 {
		t.Errorf("edited case = %s %s (p = %v), want regressed, p = 1/252", c.Case, c.Status, c.P)
	}
	for _, c := range cmp.Cases[1:] {
		if c.Status != Identical {
			t.Errorf("%s: %s, want identical", c.Case, c.Status)
		}
	}
	if m := cmp.Models[0]; !m.Detectable {
		t.Errorf("model = %+v, want detectable: one case tested", m)
	}

	// Edit every case's system prompt instead: now all 21 are tested, and
	// the same drop is no longer significant.
	now = report(map[string]run{"m": nowRun}, "m")
	for i := range now.Cases {
		now.Cases[i].Fingerprint.System = "edited"
	}
	cmp = Compare(base, now)
	if c := cmp.Cases[0]; c.Status != Changed {
		t.Errorf("edited system prompt: c00 = %s, want changed (not significant across 21 cases)", c.Status)
	}
	if m := cmp.Models[0]; m.Detectable || m.SamplesNeeded != 6 {
		t.Errorf("model = %+v, want not detectable, 6 samples needed", m)
	}
}

func TestCompareSameInputsDifferentAnswers(t *testing.T) {
	base := baselineOf(t, report(map[string]run{"m": {"a": 5}}, "m"))
	now := report(map[string]run{"m": {"a": 5}}, "m")
	now.Results[0].Output = "yes!"
	cmp := Compare(base, now)
	if c := cmp.Cases[0]; c.Status != Unchanged || len(c.Changes) != 0 {
		t.Errorf("case = %+v, want unchanged with no input changes", c)
	}
	// Nothing recorded changed, yet the seeded answers did: the run didn't
	// reproduce the baseline, and the report should say so.
	if m := cmp.Models[0]; m.Reproducible != 1 || m.Reproduced != 0 {
		t.Errorf("reproduced %d of %d, want 0 of 1", m.Reproduced, m.Reproducible)
	}
}

func TestCompareRuntime(t *testing.T) {
	rep := report(map[string]run{"m": {"a": 5, "b": 5}}, "m")
	rep.Models[0].Engine = "ollama 0.31.0"
	rep.Models[0].Sampling = map[string]runner.Setting{"temperature": {Value: 0.7, From: "suite"}}
	rep.Loads = []runner.ModelLoad{{Model: "m", LoadInfo: provider.LoadInfo{Processor: "100% GPU", ContextLength: 4096}}}
	rep.Parallel = 1
	base := baselineOf(t, rep)
	if m := base.Suites[0].Models[0]; m.Engine != "ollama 0.31.0" || m.Processor != "100% GPU" || m.ContextLength != 4096 || m.Parallel != 1 ||
		m.Sampling["temperature"].Value != 0.7 {
		t.Fatalf("baseline model = %+v, want the runtime recorded", m)
	}

	t.Run("same", func(t *testing.T) {
		m := Compare(base, rep).Models[0]
		if len(m.Runtime) != 0 || m.Reproducible != 2 || m.Reproduced != 2 {
			t.Errorf("model = %+v, want no runtime changes and both cases reproduced", m)
		}
	})

	t.Run("changed", func(t *testing.T) {
		now := report(map[string]run{"m": {"a": 5, "b": 5}}, "m")
		now.Models[0].Engine = "ollama 0.32.15"
		now.Loads = []runner.ModelLoad{{Model: "m", LoadInfo: provider.LoadInfo{Processor: "100% CPU", ContextLength: 4096}}}
		now.Parallel = 2
		cmp := Compare(base, now)

		want := []RuntimeChange{
			{What: "engine", Now: "ollama 0.32.15", Base: "ollama 0.31.0"},
			{What: "processor", Now: "100% CPU", Base: "100% GPU"},
			{What: "parallel", Now: "2", Base: "1"},
		}
		m := cmp.Models[0]
		if !slices.Equal(m.Runtime, want) {
			t.Errorf("runtime = %+v, want %+v", m.Runtime, want)
		}
		// Every case ran on a different runtime, so none can count as a
		// repeat of the baseline, even with the same answers.
		if m.Reproducible != 0 {
			t.Errorf("reproducible = %d, want 0", m.Reproducible)
		}
		for _, c := range cmp.Cases {
			if c.Status != Unchanged || !slices.Equal(c.Changes, []string{"engine", "runtime"}) {
				t.Errorf("%s: %s, changes %v; want unchanged, changes [engine runtime]", c.Case, c.Status, c.Changes)
			}
		}
	})

	t.Run("not recorded", func(t *testing.T) {
		// A baseline from before evalwright recorded the runtime has none,
		// which isn't a change.
		old := baselineOf(t, report(map[string]run{"m": {"a": 5, "b": 5}}, "m"))
		old.Suites[0].Models[0].Parallel = 0
		if m := Compare(old, rep).Models[0]; len(m.Runtime) != 0 {
			t.Errorf("runtime = %+v, want none", m.Runtime)
		}
	})
}

func TestCompareWithoutSeeds(t *testing.T) {
	// Without seeds answers aren't expected to repeat, so they don't count
	// toward reproduction.
	rep := report(map[string]run{"m": {"a": 5}}, "m")
	for i := range rep.Results {
		rep.Results[i].Seed = nil
	}
	if m := Compare(baselineOf(t, rep), rep).Models[0]; m.Reproducible != 0 {
		t.Errorf("reproducible = %d, want 0", m.Reproducible)
	}
}

func TestCompareMissingSuiteAndInterruptedRun(t *testing.T) {
	base := baselineOf(t, report(map[string]run{"m": {"a": 5, "b": 5}}, "m"))

	other := report(map[string]run{"m": {"a": 5}}, "m")
	other.Suite = "other"
	if cmp := Compare(base, other); !cmp.Missing || cmp.Cases[0].Status != New {
		t.Errorf("missing suite: %+v", cmp)
	}

	// An interrupted run didn't reach b; it wasn't removed from the suite.
	cut := report(map[string]run{"m": {"a": 5}}, "m")
	cut.Interrupted = true
	if got := statuses(Compare(base, cut)); len(got) != 1 {
		t.Errorf("interrupted run statuses = %v, want only a", got)
	}
}

func TestFailures(t *testing.T) {
	pct := func(p float64) *suite.Percent { v := suite.Percent(p); return &v }
	passing := report(map[string]run{"m": {"a": 5, "b": 5}}, "m")
	mixed := report(map[string]run{"m": {"a": 5, "b": 3}}, "m")

	tests := []struct {
		name  string
		rep   *runner.Report
		suite suite.Suite
		cmp   *Comparison
		want  []string // substrings, one per failure
	}{
		{name: "all pass", rep: passing},
		{name: "default rule", rep: mixed, want: []string{"2 of 10 results failed"}},
		{name: "min pass rate met", rep: mixed, suite: suite.Suite{MinPassRate: pct(0.8)}},
		{
			name: "min pass rate missed", rep: mixed, suite: suite.Suite{MinPassRate: pct(0.9)},
			want: []string{"m passed 80% of samples, below min_pass_rate 90%"},
		},
		{
			name: "known failure with baseline", rep: mixed,
			cmp: Compare(baselineOf(t, mixed), mixed),
		},
		{
			// A baseline saved for another suite excuses no failures.
			name: "suite missing from baseline", rep: renamed(mixed, "other"),
			cmp:  Compare(baselineOf(t, mixed), renamed(mixed, "other")),
			want: []string{"the baseline has no results for suite other, so every case must pass: 2 of 10 results failed"},
		},
		{
			name: "suite missing from baseline, all pass", rep: renamed(passing, "other"),
			cmp: Compare(baselineOf(t, mixed), renamed(passing, "other")),
		},
		{
			name: "suite missing from baseline, min pass rate missed", rep: renamed(mixed, "other"),
			suite: suite.Suite{MinPassRate: pct(0.9)},
			cmp:   Compare(baselineOf(t, mixed), renamed(mixed, "other")),
			want:  []string{"m passed 80% of samples, below min_pass_rate 90%"},
		},
		{
			name: "regression", rep: report(map[string]run{"m": {"a": 0, "b": 5}}, "m"),
			cmp:  Compare(baselineOf(t, passing), report(map[string]run{"m": {"a": 0, "b": 5}}, "m")),
			want: []string{"m regressed on a: 0/5, was 5/5"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Failures(tt.rep, &tt.suite, tt.cmp)
			if len(got) != len(tt.want) {
				t.Fatalf("failures = %q, want %d matching %q", got, len(tt.want), tt.want)
			}
			for i, w := range tt.want {
				if !strings.Contains(got[i].Message, w) {
					t.Errorf("failure %d = %q, want it to contain %q", i, got[i], w)
				}
			}
		})
	}
}

// A drop spread over many cases is a regression even when no single case
// is significant on its own.
func TestFailuresOverallDrop(t *testing.T) {
	before, after := run{}, run{}
	for _, c := range strings.Split("abcdefghijklmnopqrst", "") {
		before[c], after[c] = 5, 3
	}
	base := baselineOf(t, report(map[string]run{"m": before}, "m"))
	now := report(map[string]run{"m": after}, "m")
	got := Failures(now, &suite.Suite{}, Compare(base, now))
	if len(got) != 1 || got[0].Model != "m" || got[0].Case != "" || !strings.Contains(got[0].Message, "m passes less often than in the baseline: -40 points") {
		t.Errorf("failures = %q", got)
	}
}

func TestFailuresLatency(t *testing.T) {
	limit := suite.Percent(0.2)
	base := baselineOf(t, report(map[string]run{"m": {"a": 5}}, "m"))
	now := report(map[string]run{"m": {"a": 5}}, "m")
	for i := range now.Results {
		now.Results[i].Latency = 130 * time.Millisecond
	}
	cmp := Compare(base, now)
	if got := Failures(now, &suite.Suite{}, cmp); len(got) != 0 {
		t.Errorf("without max_latency_increase, latency never fails: %q", got)
	}
	got := Failures(now, &suite.Suite{MaxLatencyIncrease: &limit}, cmp)
	if len(got) != 1 || got[0].Model != "m" || got[0].Case != "" || !strings.Contains(got[0].Message, "m median latency is 130ms, 30% slower than the baseline's 100ms (max_latency_increase 20%)") {
		t.Errorf("failures = %q", got)
	}
}

func TestDetectable(t *testing.T) {
	// k tested cases of n samples, after an identical one that isn't
	// tested and has fewer samples, so it mustn't count.
	cases := func(k, n int) ([]CaseResult, []int) {
		out := []CaseResult{{Status: Identical, Now: stats.Tally{Total: 1}, Base: stats.Tally{Total: 1}}}
		var tested []int
		for range k {
			tested = append(tested, len(out))
			out = append(out, CaseResult{Status: Changed, Now: stats.Tally{Passed: n, Total: n}, Base: stats.Tally{Passed: n, Total: n}})
		}
		return out, tested
	}
	for _, tt := range []struct {
		k, n int
		ok   bool
		need int
	}{
		{5, 5, true, 0},    // 5 × 0.004 = 0.02
		{21, 5, false, 6},  // 21 × 0.004 = 0.083; 21 × 0.0011 = 0.023
		{21, 10, true, 0},  // 21 × 0.0000054
		{200, 3, false, 8}, // 200/C(14,7) = 0.058, 200/C(16,8) = 0.016
		{0, 0, true, 0},    // nothing tested
	} {
		ok, need := detectable(cases(tt.k, tt.n))
		if ok != tt.ok || (!ok && need != tt.need) {
			t.Errorf("%d cases × %d samples: detectable = %v, need %d; want %v, %d", tt.k, tt.n, ok, need, tt.ok, tt.need)
		}
	}
}

// withServed returns a copy of rep whose model m reported the given
// served models and backends.
func withServed(rep *runner.Report, served, backends []string) *runner.Report {
	c := *rep
	c.Models = []runner.ModelInfo{{Model: "m", ServedModels: served, Backends: backends}}
	return &c
}

func TestCompareServedModelAndBackend(t *testing.T) {
	rep := report(map[string]run{"m": {"a": 5, "b": 3}}, "m")
	base := baselineOf(t, withServed(rep, []string{"model-v1"}, []string{"fp-1"}))

	cmp := Compare(base, withServed(rep, []string{"model-v2"}, []string{"fp-2"}))
	m := cmp.Models[0]
	if !m.ServedModelChanged() || !slices.Equal(m.ServedModels, []string{"model-v2"}) || !slices.Equal(m.BaseServedModels, []string{"model-v1"}) {
		t.Errorf("model result = %+v, want the served model change", m)
	}
	if len(m.Runtime) != 1 || m.Runtime[0] != (RuntimeChange{What: "backend", Now: "fp-2", Base: "fp-1"}) {
		t.Errorf("runtime changes = %+v, want the backend", m.Runtime)
	}
	// Same answers, but a different model answered: not identical.
	for _, c := range cmp.Cases {
		if c.Status == Identical || !slices.Equal(c.Changes, []string{"served model", "backend"}) {
			t.Errorf("%s: status %s, changes %v; want served model and backend", c.Case, c.Status, c.Changes)
		}
	}

	// The same served model and backend change nothing.
	if got := statuses(Compare(base, withServed(rep, []string{"model-v1"}, []string{"fp-1"}))); got["m/a"] != Identical {
		t.Errorf("statuses = %v, want identical", got)
	}
}

// servingEcho is the mock provider, answering with the prompt, from a
// server that reports which model answered.
type servingEcho struct{ provider.Mock }

func (servingEcho) Prepare(context.Context, string, map[string]any) (provider.ModelInfo, error) {
	return provider.ModelInfo{}, nil
}

func (p *servingEcho) Generate(ctx context.Context, req provider.Request) (provider.Response, error) {
	resp, err := p.Mock.Generate(ctx, req)
	resp.ServedModel, resp.Backend = "echo-1", "fp-1"
	return resp, err
}

// A baseline saved before evalwright recorded served models and backends
// still loads, and their absence isn't reported as a change: the cases
// that repeated their answers are identical.
func TestCompareBaselineFromBefore(t *testing.T) {
	base, err := Load(filepath.Join("testdata", "baseline-before-served-models.json"))
	if err != nil {
		t.Fatal(err)
	}
	s, err := suite.Load(filepath.Join("testdata", "served.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	r := runner.Runner{Providers: provider.Registry{"mock": &servingEcho{}}}
	rep, err := r.Run(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	if got := rep.Models[0].ServedModels; !slices.Equal(got, []string{"echo-1"}) {
		t.Fatalf("served models = %v, want the run to record them", got)
	}

	cmp := Compare(base, rep)
	if m := cmp.Models[0]; m.ServedModelChanged() || len(m.Runtime) != 0 || m.Reproduced != 2 {
		t.Errorf("model result = %+v, want no changes and both cases reproduced", m)
	}
	for _, c := range cmp.Cases {
		if c.Status != Identical {
			t.Errorf("%s: %s with changes %v, want identical", c.Case, c.Status, c.Changes)
		}
	}
}

func TestShortList(t *testing.T) {
	for _, tt := range []struct {
		in   []string
		want string
	}{
		{nil, ""},
		{[]string{"a", "b", "c"}, "a, b, c"},
		{[]string{"a", "b", "c", "d", "e"}, "a, b, c, +2 more"},
	} {
		if got := ShortList(tt.in); got != tt.want {
			t.Errorf("ShortList(%v) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

// A pass rate below min_pass_rate never shows as equal to it.
func TestPercentBelow(t *testing.T) {
	for _, tt := range []struct {
		rate, limit float64
		want        string
	}{
		{0.5, 0.8, "50%"},
		{239.0 / 300, 0.8, "79.7%"},
		{0.7999, 0.8, "79.99%"},
		{0.5499, 0.55, "54.99%"},
		{0.54999999, 0.55, "54.999999%"},
	} {
		if got := percentBelow(tt.rate, tt.limit); got != tt.want {
			t.Errorf("percentBelow(%v, %v) = %s, want %s", tt.rate, tt.limit, got, tt.want)
		}
	}
}

// A limit met exactly passes and one sample or millisecond past it fails,
// for every limit with one decimal.
func TestLimitsMetExactly(t *testing.T) {
	const total = 1000
	for i := 1; i < total; i++ {
		limit := fmt.Sprintf("%d.%d%%", i/10, i%10)
		s, err := suite.Parse(strings.NewReader(
			"name: s\nmodels: [m:a]\nprompt: p\ncases: [{assert: [{contains: a}]}]\nmin_pass_rate: "+limit+"\nmax_latency_increase: "+limit+"\n"),
			"test.yaml")
		if err != nil {
			t.Fatal(err)
		}
		for _, passed := range []int{i, i - 1} {
			rep := &runner.Report{Suite: "s"}
			for n := range total {
				rep.Results = append(rep.Results, runner.Result{Model: "m:a", Case: "c", Sample: n + 1, Pass: n < passed})
			}
			if failed := len(Failures(rep, s, nil)) > 0; failed != (passed < i) {
				t.Errorf("min_pass_rate %s with %d of %d passed: failed = %v", limit, passed, total, failed)
			}
		}

		base := time.Second
		for _, extra := range []time.Duration{time.Duration(i) * time.Millisecond, time.Duration(i+1) * time.Millisecond} {
			m := ModelResult{LatencyP50: base + extra, BaseLatencyP50: base}
			inc, _ := m.LatencyIncrease()
			if over := inc > float64(*s.MaxLatencyIncrease); over != (extra > time.Duration(i)*time.Millisecond) {
				t.Errorf("max_latency_increase %s with %s more: over = %v", limit, extra, over)
			}
		}
	}
}

// runErrored runs testdata/errored.yaml, whose case "down" errors on every
// sample unless healthy is set.
func runErrored(t *testing.T, healthy bool) *runner.Report {
	t.Helper()
	s, err := suite.Load(filepath.Join("testdata", "errored.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	mock := &provider.Mock{Reply: func(req provider.Request) (string, error) {
		if !healthy && strings.Contains(req.Prompt, "Nowhere") {
			return "", errors.New("the server at http://user:s3cret@host refused the request")
		}
		return req.Prompt, nil
	}}
	rep, err := (&runner.Runner{Providers: provider.Registry{"mock": mock}}).Run(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	return rep
}

// Samples that errored the same way in the baseline and now aren't answers
// that repeated: the case is tested, not taken as identical.
func TestErroredSamplesAreNeverIdentical(t *testing.T) {
	base, err := FromReports([]*runner.Report{runErrored(t, false)})
	if err != nil {
		t.Fatal(err)
	}
	errs := map[string]int{}
	for _, c := range base.Suites[0].Models[0].Cases {
		errs[c.Case] = *c.Errors
	}
	if errs["france"] != 0 || errs["down"] != 2 {
		t.Errorf("recorded errors = %v", errs)
	}
	if got := base.ErrorCounts(); !slices.Equal(got, []string{"suite errored: model mock:echo 2 of 4 samples"}) {
		t.Errorf("baseline error counts = %q", got)
	}

	cmp := Compare(base, runErrored(t, false))
	if got := statuses(cmp); got["mock:echo/france"] != Identical || got["mock:echo/down"] != Unchanged {
		t.Errorf("statuses = %v, want france identical and down tested", got)
	}
	if m := cmp.Models[0]; m.Reproducible != 1 || m.Reproduced != 1 || m.Tested != 1 {
		t.Errorf("model = %+v, want only france reproduced and down tested", m)
	}
	if got, want := cmp.ErrorCounts(), "model mock:echo 2 of 4 now, 2 of 4 in the baseline"; got != want {
		t.Errorf("error counts = %q, want %q", got, want)
	}

	// The baseline had errors and this run has none: different answers, tested.
	cmp = Compare(base, runErrored(t, true))
	if got := statuses(cmp); got["mock:echo/france"] != Identical || got["mock:echo/down"] != Changed {
		t.Errorf("statuses = %v, want down changed", got)
	}
	if got, want := cmp.ErrorCounts(), "model mock:echo 0 of 4 now, 2 of 4 in the baseline"; got != want {
		t.Errorf("error counts = %q, want %q", got, want)
	}

	// Neither side errored: nothing to say.
	healthy, err := FromReports([]*runner.Report{runErrored(t, true)})
	if err != nil {
		t.Fatal(err)
	}
	if got := Compare(healthy, runErrored(t, true)).ErrorCounts(); got != "" || len(healthy.ErrorCounts()) != 0 {
		t.Errorf("error counts = %q, %q; want none", got, healthy.ErrorCounts())
	}
}

// A baseline saved before evalwright recorded errors still loads and
// compares as before, except that a case that errors now is tested, and
// the counts say the baseline doesn't record errors.
func TestCompareBaselineBeforeErrorCounts(t *testing.T) {
	base, err := Load(filepath.Join("testdata", "baseline-before-error-counts.json"))
	if err != nil {
		t.Fatal(err)
	}
	if base.Suites[0].Models[0].Cases[1].Errors != nil {
		t.Fatal("the old baseline has error counts")
	}
	cmp := Compare(base, runErrored(t, false))
	if got := statuses(cmp); got["mock:echo/france"] != Identical || got["mock:echo/down"] != Unchanged {
		t.Errorf("statuses = %v, want france identical, as before, and down tested", got)
	}
	if got, want := cmp.ErrorCounts(), "model mock:echo 2 of 4 now; the baseline doesn't record errors"; got != want {
		t.Errorf("error counts = %q, want %q", got, want)
	}
	if got := base.ErrorCounts(); len(got) != 0 {
		t.Errorf("old baseline error counts = %q, want none known", got)
	}
}

// A case whose requests errored, now or in the baseline, is marked for
// the WHAT CHANGED column, without changing its status.
func TestErroredMarksCases(t *testing.T) {
	errored, err := FromReports([]*runner.Report{runErrored(t, false)})
	if err != nil {
		t.Fatal(err)
	}
	healthy, err := FromReports([]*runner.Report{runErrored(t, true)})
	if err != nil {
		t.Fatal(err)
	}
	old, err := Load(filepath.Join("testdata", "baseline-before-error-counts.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name       string
		base       *File
		nowHealthy bool
		want       Status
		wantMarked bool
	}{
		{"both sides errored", errored, false, Unchanged, true},
		{"only now", healthy, false, Changed, true},
		{"only in the baseline", errored, true, Changed, true},
		{"neither", healthy, true, Identical, false},
		{"old baseline, errors now", old, false, Unchanged, true},
		// The old baseline's errors are unknown, so only this run's count.
		{"old baseline, none now", old, true, Changed, false},
	} {
		cmp := Compare(tt.base, runErrored(t, tt.nowHealthy))
		for _, c := range cmp.Cases {
			if c.Case != "down" {
				if c.Errored {
					t.Errorf("%s: %s is marked as errored", tt.name, c.Case)
				}
				continue
			}
			if c.Status != tt.want || c.Errored != tt.wantMarked || len(c.Changes) != 0 {
				t.Errorf("%s: down = %s, errored %v, changes %v; want %s, errored %v, no changes",
					tt.name, c.Status, c.Errored, c.Changes, tt.want, tt.wantMarked)
			}
		}
	}
}

// A model has no answers only if it had requests and every one errored.
func TestNoAnswers(t *testing.T) {
	for _, tt := range []struct {
		m    runner.ModelSummary
		want bool
	}{
		{runner.ModelSummary{Total: 4, Errors: 4}, true},
		{runner.ModelSummary{Total: 4, Errors: 3}, false}, // one answer
		{runner.ModelSummary{Total: 4}, false},
		{runner.ModelSummary{}, false}, // no requests
	} {
		if got := NoAnswers(tt.m); got != tt.want {
			t.Errorf("NoAnswers(%+v) = %v, want %v", tt.m, got, tt.want)
		}
	}
}

// A model that got no answers fails the run, first among the reasons;
// an interrupted run gets no verdict on it.
func TestFailuresModelWithoutAnswers(t *testing.T) {
	s, err := suite.Load(filepath.Join("testdata", "errored.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	rep := &runner.Report{Suite: "errored"}
	for i := range 2 {
		rep.Results = append(rep.Results, runner.Result{Model: "mock:echo", Case: "down", Sample: i + 1, Error: "refused"})
	}
	got := Failures(rep, s, nil)
	if len(got) == 0 || !got[0].NoAnswers || got[0].Message != "mock:echo got no answers: all 2 requests errored, so nothing was tested" {
		t.Errorf("failures = %+v, want no answers first", got)
	}
	rep.Interrupted = true
	for _, f := range Failures(rep, s, nil) {
		if f.NoAnswers {
			t.Errorf("interrupted run: failures = %+v, want no verdict on answers", f)
		}
	}
}

// A baseline in which a model's recorded errors add up to its samples is
// refused; one with an answer, or without recorded errors, loads.
func TestLoadRefusesModelWithoutAnswers(t *testing.T) {
	dir := t.TempDir()
	write := func(name, cases string) string {
		path := filepath.Join(dir, name)
		src := `{"version": 1, "suites": [{"name": "s", "models": [
			{"model": "ok", "cases": [{"case": "a", "passed": 2, "total": 2, "fingerprint": {}, "outputs": "x", "errors": 0}]},
			{"model": "m", "cases": [` + cases + `]}]}]}`
		if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	dead := write("dead.json", `{"case": "a", "passed": 0, "total": 2, "fingerprint": {}, "outputs": "x", "errors": 2},
		{"case": "b", "passed": 0, "total": 1, "fingerprint": {}, "outputs": "y", "errors": 1}`)
	if _, err := Load(dead); err == nil || err.Error() != dead+`: model "m" got no answers in suite "s" when this baseline was saved, so the baseline can't be used, whichever models a run uses; save a new baseline` {
		t.Errorf("error = %v, want the baseline refused", err)
	}
	oneAnswer := write("one.json", `{"case": "a", "passed": 0, "total": 2, "fingerprint": {}, "outputs": "x", "errors": 2},
		{"case": "b", "passed": 1, "total": 1, "fingerprint": {}, "outputs": "y", "errors": 0}`)
	if _, err := Load(oneAnswer); err != nil {
		t.Errorf("one answer: %v", err)
	}
	// A count missing from one case: the errors aren't all known.
	partlyKnown := write("partly.json", `{"case": "a", "passed": 0, "total": 2, "fingerprint": {}, "outputs": "x", "errors": 2},
		{"case": "b", "passed": 0, "total": 1, "fingerprint": {}, "outputs": "y"}`)
	if _, err := Load(partlyKnown); err != nil {
		t.Errorf("counts partly unknown: %v", err)
	}
	if _, err := Load(filepath.Join("testdata", "baseline-before-error-counts.json")); err != nil {
		t.Errorf("old baseline: %v", err)
	}
}

// When only the baseline had errors, the case doesn't count toward how
// well the run reproduced the baseline, so no note about answers that
// didn't repeat is made for it.
func TestBaselineErrorsAreNotReproducible(t *testing.T) {
	base, err := FromReports([]*runner.Report{runErrored(t, false)})
	if err != nil {
		t.Fatal(err)
	}
	m := Compare(base, runErrored(t, true)).Models[0]
	if m.Reproducible != 1 || m.Reproduced != 1 {
		t.Errorf("reproducible %d, reproduced %d; want only the healthy case, which repeated", m.Reproducible, m.Reproduced)
	}
}
