package report

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/blashkar/evalwright/internal/baseline"
	"github.com/blashkar/evalwright/internal/provider"
	"github.com/blashkar/evalwright/internal/runner"
	"github.com/blashkar/evalwright/internal/stats"
)

func sampleReport() *runner.Report {
	return &runner.Report{
		Suite:    "demo",
		Duration: 1500 * time.Millisecond,
		Results: []runner.Result{
			{
				Case: "ok", Model: "mock:a", Sample: 1, Output: "Paris", Latency: 20 * time.Millisecond, Pass: true,
				Checks: []runner.CheckResult{{Assertion: `equals "Paris"`, Pass: true}},
			},
			{
				Case: "wrong", Model: "mock:a", Sample: 1, Output: "Lyon", Latency: 40 * time.Millisecond,
				Checks: []runner.CheckResult{{Assertion: `equals "Paris"`, Detail: `output "Lyon" does not equal "Paris"`}},
			},
			{Case: "down", Model: "mock:a", Sample: 1, Error: "connection refused"},
		},
	}
}

func TestTable(t *testing.T) {
	var buf bytes.Buffer
	if err := Table(&buf, sampleReport(), nil); err != nil {
		t.Fatal(err)
	}
	got := buf.String()
	for _, want := range []string{
		"Suite: demo",
		"✗ wrong · mock:a · sample 1",
		`equals "Paris": output "Lyon" does not equal "Paris"`,
		`output: "Lyon"`,
		"error: connection refused",
		"1/3",
		"33%",
		"6–79%", // the 95% interval for 1 pass out of 3
		// p50 and p95 of the 2 answered requests; the error isn't counted.
		"20ms         40ms",
		"FAIL  demo in 1.5s",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("table output missing %q\n--- output ---\n%s", want, got)
		}
	}
	if strings.Contains(got, "Passed, by case") {
		t.Errorf("one model and one sample per case needs no per-case table:\n%s", got)
	}
	if strings.Contains(got, "TRUNCATED") || strings.Contains(got, "cut off") || strings.Contains(got, "RETRIED") {
		t.Errorf("no answer was truncated or retried, so the report shouldn't mention it:\n%s", got)
	}
	// A request that got no answer has no latency, not a latency of 0s.
	for line := range strings.Lines(got) {
		if f := strings.Fields(line); len(f) == 5 && f[0] == "down" && f[4] != "-" {
			t.Errorf("error row latency = %q, want -", f[4])
		}
	}
}

func TestTableTruncated(t *testing.T) {
	rep := sampleReport()
	rep.Results[1].Truncated = true
	var buf bytes.Buffer
	if err := Table(&buf, rep, nil); err != nil {
		t.Fatal(err)
	}
	got := buf.String()
	for _, want := range []string{
		`equals "Paris": output "Lyon" does not equal "Paris"
      answer was cut off at the token limit (num_predict or the context length)`,
		"ERRORS  TRUNCATED",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("table output missing %q\n--- output ---\n%s", want, got)
		}
	}
	for line := range strings.Lines(got) {
		if f := strings.Fields(line); len(f) == 6 && f[0] == "mock:a" && f[5] != "1" {
			t.Errorf("quality row = %q, want 1 truncated answer", line)
		}
	}
}

// The JSON has a truncated field only for answers that were cut off.
func TestJSONTruncated(t *testing.T) {
	rep := sampleReport()
	rep.Results[1].Truncated = true
	var buf bytes.Buffer
	if err := JSON(&buf, []*runner.Report{rep}); err != nil {
		t.Fatal(err)
	}
	var back []struct{ Results []map[string]any }
	if err := json.Unmarshal(buf.Bytes(), &back); err != nil {
		t.Fatal(err)
	}
	for i, r := range back[0].Results {
		got, ok := r["truncated"]
		if want := i == 1; ok != want || (ok && got != true) {
			t.Errorf("result %d: truncated = %v (present %v), want present only if true", i, got, ok)
		}
	}
}

func TestJSONRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	if err := JSON(&buf, []*runner.Report{sampleReport()}); err != nil {
		t.Fatal(err)
	}
	var back []runner.Report
	if err := json.Unmarshal(buf.Bytes(), &back); err != nil {
		t.Fatalf("output is not valid JSON: %v", err)
	}
	if len(back) != 1 || len(back[0].Results) != 3 || back[0].Results[2].Error != "connection refused" {
		t.Errorf("round-tripped report = %+v", back)
	}
}

func TestExcerptTruncates(t *testing.T) {
	long := strings.Repeat("é", maxOutputExcerpt+10)
	got := excerpt(long)
	if want := maxOutputExcerpt + 1; len([]rune(got)) != want { // +1 for the ellipsis
		t.Errorf("excerpt has %d runes, want %d", len([]rune(got)), want)
	}
}

func TestTableInterrupted(t *testing.T) {
	tests := []struct {
		name string
		rep  *runner.Report
	}{
		{"before any result", &runner.Report{Suite: "demo", Interrupted: true}},
		{"after some passed", &runner.Report{Suite: "demo", Interrupted: true, Results: []runner.Result{{Case: "a", Model: "m", Sample: 1, Pass: true}}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			if err := Table(&buf, tt.rep, nil); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(buf.String(), "INTERRUPTED  demo") || strings.Contains(buf.String(), "PASS  demo") {
				t.Errorf("an interrupted run must say INTERRUPTED, never PASS:\n%s", buf.String())
			}
		})
	}
}

// twoModels has models a and b answer one case per entry of aPasses and
// bPasses, 5 samples each, passing the given number of samples.
func twoModels(aPasses, bPasses []int) *runner.Report {
	rep := &runner.Report{Suite: "cmp"}
	for _, m := range []struct {
		name   string
		passes []int
	}{{"a", aPasses}, {"b", bPasses}} {
		for c, n := range m.passes {
			for i := range 5 {
				rep.Results = append(rep.Results, runner.Result{
					Case: fmt.Sprintf("c%d", c+1), Model: m.name, Sample: i + 1, Pass: i < n,
				})
			}
		}
	}
	return rep
}

func TestTablePerCaseAndComparison(t *testing.T) {
	tests := []struct {
		name         string
		aPass, bPass []int
		want         []string
		notWant      []string
	}{
		{
			// The real llama3.2 vs qwen3 run: equal totals, opposite strengths.
			name:  "no difference",
			aPass: []int{4, 5, 5, 3, 4}, bPass: []int{1, 5, 5, 5, 5},
			want: []string{
				"c1    4/5 (38–96%)",
				"Compared with a (the first model), case by case:",
				"b: no significant difference (0 points, 95% interval -46 to +46).",
				"Only 5 cases",
			},
			// 4/5 vs 1/5 sounds decisive, but isn't (p = 0.21).
			notWant: []string{"better on", "worse on"},
		},
		{
			// 5/5 vs 0/5 is significant even after correcting for 6 cases
			// (p = 0.048); 5/5 vs 1/5 is not (p = 0.095).
			name:  "clearly better",
			aPass: []int{0, 1, 0, 0, 1, 0}, bPass: []int{5, 5, 5, 5, 5, 5},
			want: []string{
				"b passes more often: +93 points (95% interval +73 to +100).",
				"better on c1: 5/5 vs 0/5 (p = 0.048)",
				"better on c6: 5/5 vs 0/5 (p = 0.048)",
			},
			notWant: []string{"better on c2", "better on c5", "worse on"},
		},
		{
			name:  "identical",
			aPass: []int{5, 0, 5}, bPass: []int{5, 0, 5},
			want: []string{"b: same pass count on every case."},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			if err := Table(&buf, twoModels(tt.aPass, tt.bPass), nil); err != nil {
				t.Fatal(err)
			}
			got := buf.String()
			for _, want := range append(tt.want, "Passed, by case:") {
				if !strings.Contains(got, want) {
					t.Errorf("missing %q:\n%s", want, got)
				}
			}
			for _, bad := range tt.notWant {
				if strings.Contains(got, bad) {
					t.Errorf("unexpected %q:\n%s", bad, got)
				}
			}
		})
	}
}

func TestTableSampling(t *testing.T) {
	rep := &runner.Report{
		Suite: "sampling",
		Models: []runner.ModelInfo{
			{Model: "ollama:a", Sampling: map[string]runner.Setting{
				"temperature": {Value: 0.7, From: "suite"}, "top_k": {Value: 20.0, From: "model"},
			}},
			{Model: "ollama:b", Sampling: map[string]runner.Setting{"temperature": {Value: 0.7, From: "suite"}}},
		},
		Results: []runner.Result{{Case: "c", Model: "ollama:a", Sample: 1, Pass: true}},
	}
	var buf bytes.Buffer
	if err := Table(&buf, rep, nil); err != nil {
		t.Fatal(err)
	}
	got := buf.String()
	for _, want := range []string{
		"MODEL     TEMPERATURE  TOP_K\n",
		"ollama:a  0.7          20*\n",
		"ollama:b  0.7          -\n",
		"* the model's own default",
		"- set by neither",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("output missing %q:\n%s", want, got)
		}
	}

	// Nothing to show for providers that don't report settings.
	rep.Models = nil
	buf.Reset()
	if err := Table(&buf, rep, nil); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), "TEMPERATURE") {
		t.Errorf("sampling table without settings:\n%s", buf.String())
	}
}

func TestTableSpeed(t *testing.T) {
	rep := &runner.Report{
		Suite: "speed",
		Loads: []runner.ModelLoad{{Model: "ollama:m", Time: 8651 * time.Millisecond}},
		Results: []runner.Result{
			{Case: "c", Model: "ollama:m", Sample: 1, Pass: true, Latency: 595 * time.Millisecond, Metrics: provider.Metrics{
				TimeToFirstToken: 13 * time.Millisecond, OutputTokens: 56, GenerationDuration: 560 * time.Millisecond,
			}},
			{Case: "c", Model: "ollama:down", Sample: 1, Error: "connection refused"},
		},
	}
	var buf bytes.Buffer
	if err := Table(&buf, rep, nil); err != nil {
		t.Fatal(err)
	}
	var speed [][]string
	for line := range strings.Lines(buf.String()) {
		if f := strings.Fields(line); len(f) == 7 && strings.HasPrefix(f[0], "ollama:") {
			speed = append(speed, f)
		}
	}
	want := [][]string{
		{"ollama:m", "595ms", "595ms", "13ms", "56", "100", "8.651s"},
		{"ollama:down", "-", "-", "-", "-", "-", "-"}, // no answers and never loaded
	}
	if fmt.Sprint(speed) != fmt.Sprint(want) {
		t.Errorf("speed rows = %v, want %v\n%s", speed, want, buf.String())
	}
}

func TestTableBaseline(t *testing.T) {
	rep := twoModels([]int{5, 0, 5}, []int{5, 5, 5})
	gate := &Gate{
		Baseline: &baseline.Comparison{
			Suite: "cmp",
			Models: []baseline.ModelResult{
				{
					Model: "a", Diff: stats.Diff{Mean: -1.0 / 3, Lo: -0.9, Hi: 0.2, Cases: 3},
					Digest: "sha256:0123456789abcdef", BaseDigest: "sha256:fedcba9876543210",
					LatencyP50: 120 * time.Millisecond, BaseLatencyP50: 100 * time.Millisecond,
					Tested: 2, SamplesNeeded: 6,
					Runtime:         []baseline.RuntimeChange{{What: "engine", Now: "ollama 0.32.15", Base: "ollama 0.31.0"}},
					RuntimeReported: true, Reproducible: 2, Reproduced: 1,
				},
				{Model: "b", New: true},
			},
			Cases: []baseline.CaseResult{
				{Model: "a", Case: "c1", Status: baseline.Identical, Now: stats.Tally{Passed: 5, Total: 5}, Base: stats.Tally{Passed: 5, Total: 5}},
				{
					Model: "a", Case: "c2", Status: baseline.Regressed, P: 0.012, Changes: []string{"prompt", "model build"},
					Now: stats.Tally{Passed: 0, Total: 5}, Base: stats.Tally{Passed: 5, Total: 5},
				},
				{Model: "a", Case: "c3", Status: baseline.Unchanged, Now: stats.Tally{Passed: 5, Total: 5}, Base: stats.Tally{Passed: 5, Total: 5}},
				{Model: "b", Case: "c1", Status: baseline.New, Now: stats.Tally{Passed: 5, Total: 5}},
			},
			RemovedModels: []string{"old"},
		},
		Failures: []baseline.Failure{{Model: "a", Case: "c2", Message: "a regressed on c2: 0/5, was 5/5 (p = 0.012)"}},
	}
	var buf bytes.Buffer
	if err := Table(&buf, rep, gate); err != nil {
		t.Fatal(err)
	}
	got := buf.String()
	for _, want := range []string{
		"Compared with the baseline:",
		"a: no significant change (-33 points, 95% interval -90 to +20).",
		"Too few samples to flag a single case: with 2 cases changed, even a case going from all samples passing to none isn't significant. Use 6 or more samples",
		"model build changed: 0123456789ab, was fedcba987654",
		"engine changed: ollama 0.32.15, was ollama 0.31.0",
		"1 of 2 cases gave different answers with the same inputs, seeds, model build and runtime",
		"median latency 120ms, was 100ms (+20%)",
		"b: new, not in the baseline.",
		"old: in the baseline, not run this time.",
		"warning: not gated, because the baseline has no results for them:\n    models: b\n  Save a new baseline",
		"c2    a      REGRESSED (p = 0.012)  0/5  5/5       prompt, model build",
		"c3    a      unchanged              5/5  5/5       answers only",
		"c1    b      new                    5/5  -         -",
		"The other 1 gave the same answers as in the baseline.",
		"Failed because:\n  - a regressed on c2: 0/5, was 5/5 (p = 0.012)",
		"FAIL  cmp",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q:\n%s", want, got)
		}
	}

	// The same results pass when the gate finds nothing wrong, although
	// model a fails a case.
	buf.Reset()
	if err := Table(&buf, rep, &Gate{}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "PASS  cmp") {
		t.Errorf("want PASS:\n%s", buf.String())
	}
}

// New models and cases are never failed by the gate, so the report says
// they weren't gated, naming them.
func TestUngatedWarning(t *testing.T) {
	newCase := func(model, name string) baseline.CaseResult {
		return baseline.CaseResult{Model: model, Case: name, Status: baseline.New}
	}
	known := func(model, name string) baseline.CaseResult {
		return baseline.CaseResult{Model: model, Case: name, Status: baseline.Identical}
	}
	tests := []struct {
		name string
		gate Gate
		want string
	}{
		{
			name: "nothing new",
			gate: Gate{Baseline: &baseline.Comparison{
				Models: []baseline.ModelResult{{Model: "a"}},
				Cases:  []baseline.CaseResult{known("a", "c1")},
			}},
		},
		{
			name: "suite missing from the baseline",
			gate: Gate{Baseline: &baseline.Comparison{
				Missing: true,
				Models:  []baseline.ModelResult{{Model: "a", New: true}},
				Cases:   []baseline.CaseResult{newCase("a", "c1")},
			}},
		},
		{
			name: "a new model and a new case in an existing model",
			gate: Gate{Baseline: &baseline.Comparison{
				Models: []baseline.ModelResult{{Model: "a"}, {Model: "b"}, {Model: "c", New: true}},
				Cases: []baseline.CaseResult{
					known("a", "c1"), newCase("a", "c2"), newCase("a", "c3"),
					known("b", "c1"), newCase("b", "c2"),
					newCase("c", "c1"), newCase("c", "c2"), newCase("c", "c3"),
				},
			}},
			want: "\n  warning: not gated, because the baseline has no results for them:\n" +
				"    models: c\n" +
				"    cases: c2 (on a, b)\n" +
				"    cases: c3 (on a)\n" +
				"  Save a new baseline once you've reviewed their results, so that they are gated from then on.\n",
		},
		{
			name: "min_pass_rate",
			gate: Gate{MinPassRate: true, Baseline: &baseline.Comparison{
				Models: []baseline.ModelResult{{Model: "a"}},
				Cases:  []baseline.CaseResult{newCase("a", "c1")},
			}},
			want: "\n  warning: not gated, because the baseline has no results for them:\n" +
				"    cases: c1 (on a)\n" +
				"  min_pass_rate still applies to them. Save a new baseline once you've reviewed their results, so that they are gated from then on.\n",
		},
		{
			name: "long lists are cut",
			gate: Gate{Baseline: func() *baseline.Comparison {
				cmp := &baseline.Comparison{}
				for _, m := range []string{"a", "b", "c", "d"} {
					cmp.Models = append(cmp.Models, baseline.ModelResult{Model: m})
					for _, c := range []string{"n1", "n2", "n3", "n4", "n5"} {
						cmp.Cases = append(cmp.Cases, newCase(m, c))
					}
				}
				for _, m := range []string{"e", "f", "g", "h"} {
					cmp.Models = append(cmp.Models, baseline.ModelResult{Model: m, New: true})
				}
				return cmp
			}()},
			want: "\n  warning: not gated, because the baseline has no results for them:\n" +
				"    models: e, f, g, +1 more\n" +
				"    cases: n1, n2, n3, +2 more (on a, b, c, +1 more)\n" +
				"  Save a new baseline once you've reviewed their results, so that they are gated from then on.\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			writeUngated(&buf, &tt.gate)
			if buf.String() != tt.want {
				t.Errorf("got:\n%s\nwant:\n%s", buf.String(), tt.want)
			}
		})
	}
}

func TestTableMixedServedModels(t *testing.T) {
	rep := sampleReport()
	rep.Models = []runner.ModelInfo{{Model: "mock:a", ServedModels: []string{"model-a", "model-b"}}}
	var buf bytes.Buffer
	if err := Table(&buf, rep, nil); err != nil {
		t.Fatal(err)
	}
	if want := "mock:a: mixed: the server said 2 different models answered (model-a, model-b), so these results mix them."; !strings.Contains(buf.String(), want) {
		t.Errorf("table missing %q\n%s", want, buf.String())
	}

	rep.Models[0].ServedModels = []string{"model-a"}
	buf.Reset()
	if err := Table(&buf, rep, nil); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), "mixed") {
		t.Errorf("one served model isn't mixed:\n%s", buf.String())
	}
}

// Causes are named only when the provider reports what runs the model.
func TestReproductionNote(t *testing.T) {
	tests := []struct {
		m         baseline.ModelResult
		want, not string
	}{
		{baseline.ModelResult{Reproducible: 4, Reproduced: 4}, "", ""},
		{
			baseline.ModelResult{RuntimeReported: true, Reproducible: 4, Reproduced: 3},
			"1 of 4 cases gave different answers with the same inputs, seeds, model build and runtime, so they are tested too. A seed repeats an answer only if",
			"",
		},
		{
			baseline.ModelResult{Reproducible: 4, Reproduced: 3},
			"1 of 4 cases gave different answers with the same inputs and seeds, so they are tested too. The server doesn't report what runs the model",
			"--parallel",
		},
		{
			baseline.ModelResult{Reproducible: 4},
			"No case gave the same answers as in the baseline with the same inputs and seeds, so every case is tested.",
			"--parallel",
		},
	}
	for _, tt := range tests {
		got := reproductionNote(tt.m)
		if tt.want == "" && got != "" || !strings.Contains(got, tt.want) {
			t.Errorf("%+v: note = %q, want %q", tt.m, got, tt.want)
		}
		if tt.not != "" && strings.Contains(got, tt.not) {
			t.Errorf("%+v: note = %q, names %s for a provider that reports nothing", tt.m, got, tt.not)
		}
	}
}

func TestTableServedModelChanged(t *testing.T) {
	var buf bytes.Buffer
	cmp := &baseline.Comparison{Suite: "demo", Models: []baseline.ModelResult{{
		Model: "mock:a", ServedModels: []string{"model-v2"}, BaseServedModels: []string{"model-v1"},
	}}}
	if err := writeBaseline(&buf, cmp); err != nil {
		t.Fatal(err)
	}
	if want := "served model changed: model-v2, was model-v1"; !strings.Contains(buf.String(), want) {
		t.Errorf("missing %q:\n%s", want, buf.String())
	}
}

func TestTableRetried(t *testing.T) {
	rep := sampleReport()
	rep.Results[0].Attempts = 2
	var buf bytes.Buffer
	if err := Table(&buf, rep, nil); err != nil {
		t.Fatal(err)
	}
	if got := buf.String(); !strings.Contains(got, "ERRORS  RETRIED\n") || strings.Contains(got, "TRUNCATED") {
		t.Errorf("want a RETRIED column and no TRUNCATED one:\n%s", got)
	}

	// Both columns, each with its own count.
	rep.Results[1].Truncated = true
	rep.Results[2].Attempts = 5
	buf.Reset()
	if err := Table(&buf, rep, nil); err != nil {
		t.Fatal(err)
	}
	var header, row []string
	for line := range strings.Lines(buf.String()) {
		f := strings.Fields(line)
		if slices.Contains(f, "ERRORS") {
			header = f
		} else if header != nil && row == nil && len(f) > 0 {
			row = f
		}
	}
	if len(row) < 3 || !slices.Equal(header[len(header)-3:], []string{"ERRORS", "TRUNCATED", "RETRIED"}) ||
		!slices.Equal(row[len(row)-3:], []string{"1", "1", "2"}) {
		t.Errorf("header %v, row %v; want 1 error, 1 truncated, 2 retried", header, row)
	}
}

// "errors" shows that a case got no answer, not that it answered
// differently, alongside anything else that changed.
func TestChangesNamesErrors(t *testing.T) {
	for _, tt := range []struct {
		c    baseline.CaseResult
		want string
	}{
		{baseline.CaseResult{Status: baseline.Changed}, "answers only"},
		{baseline.CaseResult{Status: baseline.Unchanged, Errored: true}, "errors"},
		{baseline.CaseResult{Status: baseline.Changed, Changes: []string{"prompt"}, Errored: true}, "prompt, errors"},
		{baseline.CaseResult{Status: baseline.Changed, Changes: []string{"prompt"}}, "prompt"},
		{baseline.CaseResult{Status: baseline.New, Errored: true}, "-"},
	} {
		if got := changes(tt.c); got != tt.want {
			t.Errorf("changes(%+v) = %q, want %q", tt.c, got, tt.want)
		}
	}
}
