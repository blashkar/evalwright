package report

import (
	"encoding/xml"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/blashkar/evalwright/internal/baseline"
	"github.com/blashkar/evalwright/internal/runner"
)

// SuiteRun is how one suite's run ended, for JUnit.
type SuiteRun struct {
	Suite string
	// Report is nil if the suite couldn't start.
	Report *runner.Report
	Gate   *Gate
	// Stopped says why the run ended during this suite, before every suite
	// had finished; it is empty if this suite finished. Detail is the full
	// error, if there is more to say.
	Stopped, Detail string
}

// overallCase is the test case for what isn't about a single case: a
// model's overall results, or a run that stopped early.
const overallCase = "(overall)"

// maxJUnitLine limits each line of failure detail. It is longer than an
// output excerpt so that an error keeps its end, which often says most.
const maxJUnitLine = 1000

// The types below are written without CDATA: encoding/xml replaces
// characters XML doesn't allow in ordinary text, but not in CDATA, and a
// model's output can contain any.
type junitSuites struct {
	XMLName xml.Name `xml:"testsuites"`
	junitCounts
	Suites []junitSuite `xml:"testsuite"`
}

type junitCounts struct {
	Tests    int    `xml:"tests,attr"`
	Failures int    `xml:"failures,attr"`
	Errors   int    `xml:"errors,attr"`
	Time     string `xml:"time,attr"`

	elapsed time.Duration
}

type junitSuite struct {
	Name string `xml:"name,attr"`
	junitCounts
	Timestamp string      `xml:"timestamp,attr,omitempty"`
	Cases     []junitCase `xml:"testcase"`
}

type junitCase struct {
	Class   string        `xml:"classname,attr"`
	Name    string        `xml:"name,attr"`
	Time    string        `xml:"time,attr"`
	Failure *junitProblem `xml:"failure"`
	Error   *junitProblem `xml:"error"`
	Out     string        `xml:"system-out,omitempty"`

	elapsed time.Duration
}

type junitProblem struct {
	Message string `xml:"message,attr"`
	Text    string `xml:",chardata"`
}

// JUnit writes runs as JUnit XML, with a test suite for each suite and
// model and a test case for each case. It has a failure or an error
// exactly when the runs make evalwright exit non-zero, so a case that
// failed but that the gate accepts, such as a known failure in the
// baseline, passes, with the details in its output.
func JUnit(w io.Writer, runs []SuiteRun) error {
	var out junitSuites
	for _, r := range runs {
		out.Suites = append(out.Suites, junitRun(r)...)
	}
	for i := range out.Suites {
		s := &out.Suites[i]
		for j := range s.Cases {
			c := &s.Cases[j]
			c.Time = seconds(c.elapsed)
			s.Tests++
			s.elapsed += c.elapsed
			if c.Failure != nil {
				s.Failures++
			}
			if c.Error != nil {
				s.Errors++
			}
		}
		s.Time = seconds(s.elapsed)
		out.Tests += s.Tests
		out.Failures += s.Failures
		out.Errors += s.Errors
		out.elapsed += s.elapsed
	}
	out.Time = seconds(out.elapsed)

	if _, err := io.WriteString(w, xml.Header); err != nil {
		return err
	}
	enc := xml.NewEncoder(w)
	enc.Indent("", "  ")
	if err := enc.Encode(out); err != nil {
		return err
	}
	_, err := io.WriteString(w, "\n")
	return err
}

// junitRun returns a test suite for each model r has results for.
func junitRun(r SuiteRun) []junitSuite {
	var out []junitSuite
	if r.Report != nil {
		for _, m := range r.Report.Summary() {
			out = append(out, junitModel(r, m.Model))
		}
	}
	if r.Stopped == "" {
		return out
	}

	if len(out) == 0 {
		out = []junitSuite{{Name: r.Suite, Cases: []junitCase{{Class: r.Suite, Name: overallCase}}}}
	}
	// A run that stopped is an error of the model it stopped at. JUnit
	// allows a case one result, so a broken rule moves into its text.
	cases := out[len(out)-1].Cases
	c := &cases[len(cases)-1]
	stopped := &junitProblem{Message: r.Stopped, Text: r.Detail}
	if c.Failure != nil {
		stopped.Text = strings.TrimPrefix(stopped.Text+"\n"+c.Failure.Text, "\n")
	}
	c.Failure, c.Error = nil, stopped
	return out
}

// junitModel returns the test suite for one model's results. Its last
// case is the overall one, if the gate has a rule for the model as a
// whole or the run stopped early.
func junitModel(r SuiteRun, model string) junitSuite {
	s := junitSuite{
		Name: r.Suite + " · " + model,
		// UTC, so the file doesn't record the user's time zone.
		Timestamp: r.Report.Started.UTC().Format(time.RFC3339),
	}
	class := r.Suite + "." + model

	var names []string
	samples := map[string][]runner.Result{}
	for _, res := range r.Report.Results {
		if res.Model != model {
			continue
		}
		if _, ok := samples[res.Case]; !ok {
			names = append(names, res.Case)
		}
		samples[res.Case] = append(samples[res.Case], res)
	}
	for _, name := range names {
		c := junitResult(samples[name], r.Gate, model)
		c.Class, c.Name = class, name
		s.Cases = append(s.Cases, c)
	}

	noAnswers := slices.ContainsFunc(r.Gate.Failures, func(f baseline.Failure) bool { return f.Model == model && f.NoAnswers })
	if !r.Gate.EveryCase || r.Stopped != "" || noAnswers {
		c := junitCase{Class: class, Name: overallCase}
		if reasons := reasonsFor(r.Gate.Failures, model, ""); len(reasons) > 0 {
			problem := &junitProblem{Message: reasons[0], Text: strings.Join(reasons, "\n")}
			// A model that got no answers wasn't tested: an error, not a
			// failed check.
			if noAnswers {
				c.Error = problem
			} else {
				c.Failure = problem
			}
		}
		s.Cases = append(s.Cases, c)
	}
	return s
}

// junitResult returns the test case for one case's samples.
func junitResult(samples []runner.Result, gate *Gate, model string) junitCase {
	var c junitCase
	var failed, noAnswer int
	var details []string
	for _, res := range samples {
		c.elapsed += res.Latency
		if res.Pass {
			continue
		}
		failed++
		if res.Error != "" {
			noAnswer++
		}
		details = append(details, fmt.Sprintf("sample %d", res.Sample))
		for _, line := range failureLines(res) {
			details = append(details, "  "+cut(line, maxJUnitLine))
		}
	}
	c.Out = fmt.Sprintf("%d of %d samples passed", len(samples)-failed, len(samples))
	isNew := ungated(gate, model, samples[0].Case)
	if isNew {
		c.Out += "; not in the baseline, so not gated"
	}
	if failed == 0 {
		return c
	}

	text := strings.Join(details, "\n")
	var message string
	if gate.EveryCase {
		message = fmt.Sprintf("%d of %d samples failed", failed, len(samples))
	} else if reasons := reasonsFor(gate.Failures, model, samples[0].Case); len(reasons) > 0 {
		message = reasons[0]
	} else {
		if !isNew {
			c.Out += "; the gate accepts this"
		}
		c.Out += "\n" + text
		return c
	}
	problem := &junitProblem{Message: message, Text: text}
	if noAnswer == failed {
		// Nothing is known about the model's answers: not a failed check.
		c.Error = problem
	} else {
		c.Failure = problem
	}
	return c
}

// ungated reports whether the baseline has no results for the case, which
// the gate therefore never fails.
func ungated(gate *Gate, model, name string) bool {
	cmp := gate.Baseline
	return cmp != nil && !cmp.Missing && slices.ContainsFunc(cmp.Cases, func(c baseline.CaseResult) bool {
		return c.Model == model && c.Case == name && c.Status == baseline.New
	})
}

// reasonsFor returns the messages of the failures about a model and case.
func reasonsFor(failures []baseline.Failure, model, name string) []string {
	var out []string
	for _, f := range failures {
		if f.Model == model && f.Case == name {
			out = append(out, f.Message)
		}
	}
	return out
}

// seconds formats d as JUnit does, in seconds with three decimals.
func seconds(d time.Duration) string {
	return fmt.Sprintf("%.3f", d.Seconds())
}
