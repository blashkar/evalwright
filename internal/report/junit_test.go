package report

import (
	"bytes"
	"encoding/xml"
	"strings"
	"testing"
	"time"

	"github.com/blashkar/evalwright/internal/baseline"
	"github.com/blashkar/evalwright/internal/runner"
)

// writeJUnit returns runs as JUnit XML, as text and parsed back.
func writeJUnit(t *testing.T, runs ...SuiteRun) (string, junitSuites) {
	t.Helper()
	var buf bytes.Buffer
	if err := JUnit(&buf, runs); err != nil {
		t.Fatal(err)
	}
	var got junitSuites
	if err := xml.Unmarshal(buf.Bytes(), &got); err != nil {
		t.Fatalf("invalid XML: %v\n%s", err, buf.String())
	}
	return buf.String(), got
}

func failedCheck(name string, sample int, output string) runner.Result {
	return runner.Result{
		Case: name, Model: "m", Sample: sample, Output: output, Latency: 1500 * time.Millisecond,
		Checks: []runner.CheckResult{{Assertion: "contains", Detail: "output does not contain it"}},
	}
}

func TestJUnitCases(t *testing.T) {
	rep := &runner.Report{
		Suite:   "s",
		Started: time.Date(2026, 12, 20, 1, 30, 0, 0, time.FixedZone("", -6*3600)),
		Results: []runner.Result{
			{Case: "ok", Model: "m", Sample: 1, Pass: true, Latency: 250 * time.Millisecond},
			{Case: "ok", Model: "m", Sample: 2, Pass: true, Latency: 500 * time.Millisecond},
			failedCheck("wrong", 1, "no"),
			{Case: "wrong", Model: "m", Sample: 2, Error: "timed out after 5m"},
			{Case: "down", Model: "m", Sample: 1, Pass: true},
			{Case: "down", Model: "m", Sample: 2, Error: "connection refused"},
			{Case: "ok", Model: "other", Sample: 1, Pass: true},
		},
	}

	text, got := writeJUnit(t, SuiteRun{Suite: "s", Report: rep, Gate: &Gate{EveryCase: true}})
	if len(got.Suites) != 2 || got.Tests != 4 || got.Failures != 1 || got.Errors != 1 || got.Time != "2.250" {
		t.Fatalf("totals = %+v in %d suites\n%s", got.junitCounts, len(got.Suites), text)
	}
	s := got.Suites[0]
	if s.Name != "s · m" || s.Tests != 3 || s.Timestamp != "2026-12-20T07:30:00Z" {
		t.Errorf("suite = %+v, want a UTC timestamp", s)
	}
	ok, wrong, down := s.Cases[0], s.Cases[1], s.Cases[2]
	if ok.Class != "s.m" || ok.Name != "ok" || ok.Time != "0.750" || ok.Failure != nil || ok.Error != nil || ok.Out != "2 of 2 samples passed" {
		t.Errorf("passing case = %+v, want its samples' latencies added up", ok)
	}
	// One sample got an answer that failed a check, so it's a failure.
	want := "sample 1\n  contains: output does not contain it\n  output: \"no\"\nsample 2\n  error: timed out after 5m"
	if wrong.Failure == nil || wrong.Error != nil || wrong.Failure.Message != "2 of 2 samples failed" || wrong.Failure.Text != want {
		t.Errorf("failing case = %+v", wrong.Failure)
	}
	// No failed sample got an answer, so it's an error.
	if down.Error == nil || down.Failure != nil || down.Error.Message != "1 of 2 samples failed" {
		t.Errorf("unanswered case: failure %+v, error %+v", down.Failure, down.Error)
	}
}

// With a gate, only what the gate fails is red. Failures it accepts pass,
// including requests that got no answer, and say so in their output.
func TestJUnitGate(t *testing.T) {
	rep := &runner.Report{Suite: "s", Results: []runner.Result{
		failedCheck("known", 1, "no"),
		{Case: "down", Model: "m", Sample: 1, Error: "connection refused"},
		failedCheck("worse", 1, "no"),
	}}
	_, got := writeJUnit(t, SuiteRun{Suite: "s", Report: rep, Gate: &Gate{Failures: []baseline.Failure{
		{Model: "m", Case: "worse", Message: "m regressed on worse: 0/1, was 1/1"},
		{Model: "m", Message: "m median latency is 2s"},
		{Model: "m", Message: "m passed 0% of samples"},
		{Model: "other", Message: "not about m"},
	}}})
	cases := got.Suites[0].Cases
	if got.Failures != 2 || got.Errors != 0 || len(cases) != 4 {
		t.Fatalf("totals = %+v, %d cases; want only the regression and the overall case red", got.junitCounts, len(cases))
	}
	for i, detail := range []string{"output does not contain it", "connection refused"} {
		if out := cases[i].Out; !strings.HasPrefix(out, "0 of 1 samples passed; the gate accepts this\n") || !strings.Contains(out, detail) {
			t.Errorf("%s: output = %q", cases[i].Name, out)
		}
	}
	if f := cases[2].Failure; f == nil || f.Message != "m regressed on worse: 0/1, was 1/1" || !strings.Contains(f.Text, "output does not contain it") {
		t.Errorf("regressed case = %+v", f)
	}
	overall := cases[3]
	if overall.Name != overallCase || overall.Time != "0.000" || overall.Failure == nil ||
		overall.Failure.Text != "m median latency is 2s\nm passed 0% of samples" {
		t.Errorf("overall case = %+v, %+v", overall, overall.Failure)
	}
}

// A case the baseline has no results for passes, failing or not, and its
// output says it wasn't gated.
func TestJUnitUngated(t *testing.T) {
	rep := &runner.Report{Suite: "s", Results: []runner.Result{
		failedCheck("known", 1, "no"),
		failedCheck("added", 1, "no"),
		{Case: "added2", Model: "m", Sample: 1, Pass: true},
	}}
	cmp := &baseline.Comparison{Suite: "s", Models: []baseline.ModelResult{{Model: "m"}}, Cases: []baseline.CaseResult{
		{Model: "m", Case: "known", Status: baseline.Unchanged},
		{Model: "m", Case: "added", Status: baseline.New},
		{Model: "m", Case: "added2", Status: baseline.New},
	}}
	_, got := writeJUnit(t, SuiteRun{Suite: "s", Report: rep, Gate: &Gate{Baseline: cmp}})
	cases := got.Suites[0].Cases
	if got.Failures != 0 || got.Errors != 0 {
		t.Fatalf("totals = %+v, want every case to pass", got.junitCounts)
	}
	for i, want := range []string{
		"0 of 1 samples passed; the gate accepts this\n",
		"0 of 1 samples passed; not in the baseline, so not gated\n",
		"1 of 1 samples passed; not in the baseline, so not gated",
	} {
		if out := cases[i].Out; !strings.HasPrefix(out, want) || (i == 1 && !strings.Contains(out, "output does not contain it")) {
			t.Errorf("%s: output = %q, want it to start with %q", cases[i].Name, out, want)
		}
	}

	// When the suite is missing from the baseline, every case is gated.
	cmp.Missing = true
	_, got = writeJUnit(t, SuiteRun{Suite: "s", Report: rep, Gate: &Gate{Baseline: cmp, EveryCase: true}})
	for _, c := range got.Suites[0].Cases {
		if strings.Contains(c.Out, "not gated") {
			t.Errorf("%s: output = %q", c.Name, c.Out)
		}
	}
}

func TestJUnitStopped(t *testing.T) {
	rep := &runner.Report{Suite: "s", Interrupted: true, Results: []runner.Result{
		{Case: "ok", Model: "a", Sample: 1, Pass: true}, {Case: "ok", Model: "b", Sample: 1, Pass: true},
	}}
	_, got := writeJUnit(t,
		SuiteRun{Suite: "s", Report: rep, Stopped: "interrupted", Gate: &Gate{
			Failures: []baseline.Failure{{Message: "the run was interrupted"}, {Model: "b", Message: "b is below min_pass_rate"}},
		}},
		SuiteRun{Suite: "never started", Stopped: "the suite could not run", Detail: "no such model"},
	)
	if got.Errors != 2 || got.Failures != 0 || len(got.Suites) != 3 {
		t.Fatalf("totals = %+v in %d suites, want one error per stop", got.junitCounts, len(got.Suites))
	}
	if a := got.Suites[0].Cases[1]; a.Name != overallCase || a.Error != nil {
		t.Errorf("model a = %+v, want it not blamed for the stop", a)
	}
	if b := got.Suites[1].Cases[1]; b.Error == nil || b.Error.Message != "interrupted" || b.Error.Text != "b is below min_pass_rate" {
		t.Errorf("model b = %+v, want the stop and the broken rule", b.Error)
	}
	if n := got.Suites[2]; n.Name != "never started" || n.Cases[0].Name != overallCase || n.Cases[0].Error.Text != "no such model" {
		t.Errorf("suite that never started = %+v", n)
	}
}

// A model can output anything, and the file must stay valid XML.
func TestJUnitHostileText(t *testing.T) {
	hostile := "a\x00\x1b[31m\xff\uFFFE]]><b>&\"'\r\n" + strings.Repeat("é", 3000)
	res := failedCheck(hostile, 1, hostile)
	res.Checks[0].Detail = hostile
	rep := &runner.Report{Suite: hostile, Results: []runner.Result{res}}
	for _, gate := range []*Gate{{EveryCase: true}, {}} { // in a failure, and in system-out
		text, got := writeJUnit(t, SuiteRun{Suite: hostile, Report: rep, Gate: gate, Stopped: hostile, Detail: hostile})
		if strings.ContainsAny(text, "\x00\x1b\uFFFE") {
			t.Error("the file has characters XML doesn't allow")
		}
		c := got.Suites[0].Cases[0]
		body := c.Out
		if c.Failure != nil {
			body = c.Failure.Text
		}
		if n := len([]rune(body)); n < maxJUnitLine || n > 2*maxJUnitLine || !strings.Contains(body, "]]><b>&") {
			t.Errorf("details are %d characters, want long lines cut and markup kept as text", n)
		}
	}
}
