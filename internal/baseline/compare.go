package baseline

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/blashkar/evalwright/internal/runner"
	"github.com/blashkar/evalwright/internal/stats"
	"github.com/blashkar/evalwright/internal/suite"
)

// Status is how a case's results compare with the baseline.
type Status int

const (
	// Identical means the same inputs, checks and model build gave the same
	// answers: nothing changed.
	Identical Status = iota
	// Unchanged means the pass count is the same, though something differs.
	Unchanged
	// Changed means the pass count differs, but not by more than chance
	// would explain.
	Changed
	// Regressed means the case passes significantly less often.
	Regressed
	// Improved means the case passes significantly more often.
	Improved
	// New means the baseline has no results for the case.
	New
	// Removed means the baseline has results this run doesn't.
	Removed
)

func (s Status) String() string {
	return [...]string{"identical", "unchanged", "changed", "regressed", "improved", "new", "removed"}[s]
}

// CaseResult compares one model's results on one case with the baseline.
type CaseResult struct {
	Model, Case string
	Status      Status
	// Now and Base are the pass counts in this run and in the baseline.
	Now, Base stats.Tally
	// P is the Holm-adjusted one-sided p-value for Regressed and Improved:
	// the chance of a change this large if the pass rate hadn't changed.
	P float64
	// Changes names what differs from the baseline, e.g. "prompt",
	// "model build" or "engine"; it is empty if nothing evalwright records
	// differs.
	Changes []string
	// Errored is set if some of the case's samples got an error instead of
	// an answer, in this run or in the baseline. It is for display only:
	// an error isn't something about the case that changed, so it isn't
	// one of the Changes, which decide whether answers can repeat.
	Errored bool
}

// ModelResult compares one model's results with the baseline.
type ModelResult struct {
	Model string
	// New is set if the baseline has no results for the model.
	New bool
	// Diff is the pass rate now minus the baseline's, averaged over the
	// cases both ran, with its 95% interval.
	Diff stats.Diff
	// Same is set if every case both runs have has the same pass count.
	Same bool
	// Detectable is false if the run is too small for any single case to
	// be flagged as regressed: with few samples and many cases, even a case
	// that went from passing every sample to failing every one isn't
	// significant once corrected for the number of cases. SamplesNeeded is
	// then the number of samples per case that would make it detectable.
	Detectable    bool
	SamplesNeeded int
	// Tested is the number of cases tested for a change: those that differ
	// from the baseline. Identical cases can't have changed.
	Tested int
	// Reproducible is the number of cases that ran with the same inputs,
	// seeds, model build and runtime as in the baseline, and Reproduced how
	// many of them gave exactly the same answers. Fewer means something
	// evalwright doesn't record changed the answers, so those cases were
	// tested too.
	Reproducible, Reproduced int
	// Digest and BaseDigest identify the model builds, if known.
	Digest, BaseDigest string
	// ServedModels and BaseServedModels are the model IDs the server
	// reported, if it reports them.
	ServedModels, BaseServedModels []string
	// RuntimeReported is set if the provider reports what runs the model,
	// such as the engine's version or the processor. Without it, nothing
	// evalwright records can explain answers that don't repeat.
	RuntimeReported bool
	// Runtime lists the differences from the baseline in what ran the
	// model, such as the engine's version or where the model ran.
	Runtime []RuntimeChange
	// LatencyP50 and BaseLatencyP50 are the median latencies; zero if not
	// measured.
	LatencyP50, BaseLatencyP50 time.Duration
	// Errors is how many of the Samples got an error instead of an answer,
	// and BaseErrors of the BaseSamples in the baseline. BaseErrorsKnown is
	// false for a baseline saved before evalwright recorded errors.
	Errors, Samples, BaseErrors, BaseSamples int
	BaseErrorsKnown                          bool
}

// RuntimeChange is one difference from the baseline in what ran a model.
type RuntimeChange struct {
	// What is "engine", "backend", "processor", "context length" or
	// "parallel".
	What      string
	Now, Base string
}

// runtimeChanges lists what differs between the software and settings that
// ran now and base. A value missing from either, as in a baseline saved
// before evalwright recorded it, isn't counted as a change.
func runtimeChanges(now, base Model) []RuntimeChange {
	var out []RuntimeChange
	add := func(what, a, b string) {
		if a != "" && b != "" && a != b {
			out = append(out, RuntimeChange{What: what, Now: a, Base: b})
		}
	}
	num := func(n int) string {
		if n <= 0 {
			return ""
		}
		return strconv.Itoa(n)
	}
	add("engine", now.Engine, base.Engine)
	// Compared in full, shown in short: a server can rotate its backend
	// fingerprint between requests, so a run can see many.
	if len(now.Backends) > 0 && len(base.Backends) > 0 && !slices.Equal(now.Backends, base.Backends) {
		out = append(out, RuntimeChange{What: "backend", Now: ShortList(now.Backends), Base: ShortList(base.Backends)})
	}
	add("processor", now.Processor, base.Processor)
	add("context length", num(now.ContextLength), num(base.ContextLength))
	add("parallel", num(now.Parallel), num(base.Parallel))
	return out
}

// BuildChanged reports whether the model was re-downloaded as a different
// build since the baseline.
func (m ModelResult) BuildChanged() bool {
	return m.Digest != "" && m.BaseDigest != "" && m.Digest != m.BaseDigest
}

// maxListed is how many values ShortList shows.
const maxListed = 3

// ShortList joins values for display, showing at most maxListed of them.
func ShortList(values []string) string {
	if len(values) <= maxListed {
		return strings.Join(values, ", ")
	}
	return fmt.Sprintf("%s, +%d more", strings.Join(values[:maxListed], ", "), len(values)-maxListed)
}

// ServedModelChanged reports whether the server said a different model
// answered than in the baseline. A baseline saved before evalwright
// recorded it has none, which isn't a change.
func (m ModelResult) ServedModelChanged() bool {
	return len(m.ServedModels) > 0 && len(m.BaseServedModels) > 0 && !slices.Equal(m.ServedModels, m.BaseServedModels)
}

// LatencyIncrease returns how much slower the median latency is than the
// baseline's, as a fraction (0.2 is 20% slower), and false if either wasn't
// measured or is under a millisecond, too short to compare.
func (m ModelResult) LatencyIncrease() (float64, bool) {
	if m.LatencyP50 < time.Millisecond || m.BaseLatencyP50 < time.Millisecond {
		return 0, false
	}
	// The difference, not the ratio minus 1, so an increase of exactly 10%
	// is the float nearest to 0.1, as max_latency_increase 10% is.
	return float64(m.LatencyP50-m.BaseLatencyP50) / float64(m.BaseLatencyP50), true
}

// Comparison compares one suite's run with its baseline.
type Comparison struct {
	Suite string
	// Missing is set if the baseline has no results for the suite.
	Missing bool
	Models  []ModelResult
	// Cases lists every case of every model, in suite order, followed by
	// the cases only the baseline has.
	Cases []CaseResult
	// RemovedModels are models the baseline has that this run didn't run.
	RemovedModels []string
}

// ErrorCounts describes, for each model with samples that got an error
// instead of an answer in this run or in the baseline, how many: "model a
// 3 of 10 now, 0 of 10 in the baseline". It returns "" if there were
// none, or if the baseline has no results for the suite. It names models
// and counts only: an error's text can hold a URL.
func (c *Comparison) ErrorCounts() string {
	if c.Missing {
		return ""
	}
	var models []string
	for _, m := range c.Models {
		switch {
		case m.New && m.Errors > 0:
			models = append(models, fmt.Sprintf("model %s %d of %d now, not in the baseline", m.Model, m.Errors, m.Samples))
		case m.New:
		case !m.BaseErrorsKnown && m.Errors > 0:
			models = append(models, fmt.Sprintf("model %s %d of %d now; the baseline doesn't record errors", m.Model, m.Errors, m.Samples))
		case m.Errors > 0 || m.BaseErrors > 0:
			models = append(models, fmt.Sprintf("model %s %d of %d now, %d of %d in the baseline", m.Model, m.Errors, m.Samples, m.BaseErrors, m.BaseSamples))
		}
	}
	return shortJoin(models, "; ")
}

// significance is the p-value below which a change counts as real.
const significance = 0.05

// Compare compares rep with the baseline saved for its suite in base.
func Compare(base *File, rep *runner.Report) *Comparison {
	cmp := &Comparison{Suite: rep.Suite}
	saved, ok := base.Suite(rep.Suite)
	now := fromReport(rep)
	if !ok {
		cmp.Missing = true
		saved = &Suite{}
	}

	for _, m := range now.Models {
		i := slices.IndexFunc(saved.Models, func(b Model) bool { return b.Model == m.Model })
		if i < 0 {
			mr := ModelResult{Model: m.Model, New: true, Digest: m.Digest, LatencyP50: m.LatencyP50}
			mr.Errors, mr.Samples, _ = m.errorCount()
			cmp.Models = append(cmp.Models, mr)
			for _, c := range m.Cases {
				cmp.Cases = append(cmp.Cases, CaseResult{Model: m.Model, Case: c.Case, Status: New, Now: tally(c)})
			}
			continue
		}
		mr, cases := compareModel(m, saved.Models[i], rep.Interrupted)
		cmp.Models = append(cmp.Models, mr)
		cmp.Cases = append(cmp.Cases, cases...)
	}
	for _, b := range saved.Models {
		if !slices.ContainsFunc(now.Models, func(m Model) bool { return m.Model == b.Model }) {
			cmp.RemovedModels = append(cmp.RemovedModels, b.Model)
		}
	}
	return cmp
}

// compareModel compares one model's cases with the baseline's. Cases the
// run didn't reach because it was interrupted aren't reported as removed.
func compareModel(now, base Model, interrupted bool) (ModelResult, []CaseResult) {
	mr := ModelResult{
		Model:            now.Model,
		Digest:           now.Digest,
		BaseDigest:       base.Digest,
		ServedModels:     now.ServedModels,
		BaseServedModels: base.ServedModels,
		RuntimeReported:  now.Engine != "" || now.Processor != "",
		LatencyP50:       now.LatencyP50,
		BaseLatencyP50:   base.LatencyP50,
		Runtime:          runtimeChanges(now, base),
	}
	mr.Errors, mr.Samples, _ = now.errorCount()
	mr.BaseErrors, mr.BaseSamples, mr.BaseErrorsKnown = base.errorCount()
	// What changed for the whole model is a change for each of its cases.
	var modelChanges []string
	if mr.BuildChanged() {
		modelChanges = append(modelChanges, "model build")
	}
	if mr.ServedModelChanged() {
		modelChanges = append(modelChanges, "served model")
	}
	for _, c := range mr.Runtime {
		what := "runtime"
		if c.What == "engine" || c.What == "backend" {
			what = c.What
		}
		if !slices.Contains(modelChanges, what) {
			modelChanges = append(modelChanges, what)
		}
	}

	var out []CaseResult
	var nowT, baseT []stats.Tally
	// tested indexes into out the cases that differ from the baseline; only
	// they are tested and counted in the correction.
	var tested []int
	var lessP, moreP []float64
	for _, c := range now.Cases {
		i := slices.IndexFunc(base.Cases, func(b Case) bool { return b.Case == c.Case })
		if i < 0 {
			out = append(out, CaseResult{Model: now.Model, Case: c.Case, Status: New, Now: tally(c)})
			continue
		}
		b := base.Cases[i]
		r := CaseResult{Model: now.Model, Case: c.Case, Now: tally(c), Base: tally(b)}
		r.Changes = append(c.Fingerprint.Changes(b.Fingerprint), modelChanges...)
		if c.Total != b.Total {
			r.Changes = append(r.Changes, "samples")
		}
		// An error isn't an answer: samples that errored the same way twice
		// don't show that the model answered the same, so such a case is
		// never identical, and is tested. This run's errors are enough to
		// tell: equal hashes mean equal answers and errors, so without
		// errors now, the baseline had none either.
		errored := c.Errors != nil && *c.Errors > 0
		// Errors on either side, where known; a baseline saved before
		// errors were recorded doesn't say.
		r.Errored = errored || (b.Errors != nil && *b.Errors > 0)
		// Without seeds the answers aren't expected to repeat, so only seeded
		// cases count toward how well the run reproduces the baseline. Nor
		// do cases with errors on either side: an answer that differs from
		// an error says nothing about whether the model's answers repeat.
		if len(r.Changes) == 0 && len(c.Seeds) > 0 && !r.Errored {
			mr.Reproducible++
			if c.Outputs == b.Outputs {
				mr.Reproduced++
			}
		}
		switch {
		case len(r.Changes) == 0 && c.Outputs == b.Outputs && !errored:
			r.Status = Identical
		case r.Now == r.Base:
			r.Status = Unchanged
		default:
			r.Status = Changed
		}
		nowT, baseT = append(nowT, r.Now), append(baseT, r.Base)
		if r.Status != Identical {
			_, less := stats.FisherExact(r.Now, r.Base)
			_, more := stats.FisherExact(r.Base, r.Now)
			tested = append(tested, len(out))
			lessP, moreP = append(lessP, less), append(moreP, more)
		}
		out = append(out, r)
	}
	if !interrupted {
		for _, b := range base.Cases {
			if !slices.ContainsFunc(now.Cases, func(c Case) bool { return c.Case == b.Case }) {
				out = append(out, CaseResult{Model: now.Model, Case: b.Case, Status: Removed, Base: tally(b)})
			}
		}
	}

	// Each direction is its own family of tests, corrected for the number
	// of cases tested, so testing 20 cases doesn't flag a chance
	// difference. Identical cases aren't tested: they gave exactly the
	// answers they gave in the baseline, so they can't have regressed, and
	// counting them would only make the correction stricter. Editing one
	// case's prompt then tests that one case alone, if the rest reproduce.
	// A seed reproduces an answer only on the same model build, engine and
	// hardware; when something evalwright doesn't record changes, the
	// answers differ, and those cases are tested like any other.
	for j, p := range stats.Holm(lessP) {
		if r := &out[tested[j]]; p < significance && r.Status == Changed {
			r.Status, r.P = Regressed, p
		}
	}
	for j, p := range stats.Holm(moreP) {
		if r := &out[tested[j]]; p < significance && r.Status == Changed {
			r.Status, r.P = Improved, p
		}
	}
	mr.Diff = stats.PairedDiff(nowT, baseT)
	mr.Same = slices.Equal(nowT, baseT)
	mr.Tested = len(tested)
	mr.Detectable, mr.SamplesNeeded = detectable(out, tested)
	return mr, out
}

// Dropped reports whether the model passes significantly less often than
// in the baseline overall: the 95% interval of the difference is entirely
// below zero.
func (m ModelResult) Dropped() bool {
	return !m.New && m.Diff.Hi < 0
}

// detectable reports whether the strongest possible single-case regression,
// all samples passing before and none after, would be significant across
// the tested cases, and if not, how many samples per case would make it so.
func detectable(cases []CaseResult, tested []int) (bool, int) {
	if len(tested) == 0 {
		return true, 0
	}
	n := math.MaxInt
	for _, i := range tested {
		n = min(n, cases[i].Now.Total, cases[i].Base.Total)
	}
	worst := func(n int) float64 { // Holm-adjusted p of n/n falling to 0/n
		_, p := stats.FisherExact(stats.Tally{Passed: 0, Total: n}, stats.Tally{Passed: n, Total: n})
		return p * float64(len(tested))
	}
	if worst(n) < significance {
		return true, 0
	}
	need := n + 1
	for worst(need) >= significance {
		need++
	}
	return false, need
}

func tally(c Case) stats.Tally {
	return stats.Tally{Passed: c.Passed, Total: c.Total}
}

// EveryCaseMustPass reports whether the rule for the suite is that every
// case passes. Otherwise a baseline or min_pass_rate decides, and a failing
// case doesn't fail the run by itself.
func EveryCaseMustPass(s *suite.Suite, cmp *Comparison) bool {
	return s.MinPassRate == nil && (cmp == nil || cmp.Missing)
}

// Failure is one reason a run fails.
type Failure struct {
	// Model and Case are what the reason is about. Case is empty if it is
	// about the model as a whole, and both are empty if it is about the
	// whole run.
	Model, Case string
	Message     string
	// NoAnswers is set if the reason is that the model got no answers, so
	// it wasn't tested at all rather than tested and found wanting.
	NoAnswers bool
}

// NoAnswers reports whether the model had requests and every one of them
// errored. Neither one answer among many errors nor having no requests
// counts as having got no answers.
func NoAnswers(m runner.ModelSummary) bool {
	return m.Total > 0 && m.Errors == m.Total
}

func (f Failure) String() string { return f.Message }

// Failures returns the reasons rep fails, or nil if it passes. cmp is the
// comparison with the baseline, or nil if there is none.
//
// Without a baseline, every case must pass, or, if the suite sets
// min_pass_rate, every model must reach it. With a baseline, the run fails
// only if it got worse: a case regressed, a model's overall pass rate
// dropped significantly, or it broke the suite's min_pass_rate or
// max_latency_increase. Failures already in the baseline, new models and
// new cases never fail it. If the baseline has no results for the suite,
// the suite is judged as if there were no baseline, so renaming a suite
// can't switch the gate off.
func Failures(rep *runner.Report, s *suite.Suite, cmp *Comparison) []Failure {
	var out []Failure
	add := func(model, c, format string, args ...any) {
		out = append(out, Failure{Model: model, Case: c, Message: fmt.Sprintf(format, args...)})
	}
	summary := rep.Summary()
	if rep.Interrupted {
		add("", "", "the run was interrupted")
	} else {
		// Checked first and under every rule, new models included: a model
		// that got no answers was never tested, so nothing about it passed.
		// An interrupted run gets no verdict on it.
		for _, m := range summary {
			if NoAnswers(m) {
				out = append(out, Failure{
					Model: m.Model, NoAnswers: true,
					Message: fmt.Sprintf("%s got no answers: all %d requests errored, so nothing was tested", m.Model, m.Total),
				})
			}
		}
	}
	if s.MinPassRate != nil {
		for _, m := range summary {
			if m.PassRate() < float64(*s.MinPassRate) {
				add(m.Model, "", "%s passed %s of samples, below min_pass_rate %s",
					m.Model, percentBelow(m.PassRate(), float64(*s.MinPassRate)), s.MinPassRate)
			}
		}
	}

	if cmp == nil || cmp.Missing {
		if EveryCaseMustPass(s, cmp) {
			var failed, total int
			for _, m := range summary {
				failed, total = failed+m.Total-m.Passed, total+m.Total
			}
			if failed > 0 {
				msg := fmt.Sprintf("%d of %d results failed", failed, total)
				if cmp != nil {
					msg = fmt.Sprintf("the baseline has no results for suite %s, so every case must pass: %s", cmp.Suite, msg)
				}
				add("", "", "%s", msg)
			}
		}
		return out
	}

	for _, c := range cmp.Cases {
		if c.Status == Regressed {
			add(c.Model, c.Case, "%s regressed on %s: %d/%d, was %d/%d (%s)",
				c.Model, c.Case, c.Now.Passed, c.Now.Total, c.Base.Passed, c.Base.Total, stats.PValue(c.P))
		}
	}
	for _, m := range cmp.Models {
		if m.New {
			continue
		}
		if m.Dropped() {
			add(m.Model, "", "%s passes less often than in the baseline: %s points (95%% interval %s to %s)",
				m.Model, stats.Points(m.Diff.Mean), stats.Points(m.Diff.Lo), stats.Points(m.Diff.Hi))
		}
		if limit := s.MaxLatencyIncrease; limit != nil {
			if inc, ok := m.LatencyIncrease(); ok && inc > float64(*limit) {
				add(m.Model, "", "%s median latency is %s, %s slower than the baseline's %s (max_latency_increase %s)",
					m.Model, m.LatencyP50.Round(time.Millisecond), percent(inc), m.BaseLatencyP50.Round(time.Millisecond), limit)
			}
		}
	}
	return out
}

func percent(f float64) string {
	return fmt.Sprintf("%.0f%%", f*100)
}

// percentBelow formats rate, which is below limit, with as many decimals as
// it takes to show that it is: 239 of 300 against a limit of 80% is 79.7%,
// where whole percents would show 80%.
func percentBelow(rate, limit float64) string {
	// The limit as suite.Percent shows it: 0.55*100 is 55.00000000000001.
	limitShown := math.Round(limit*100*1e9) / 1e9
	for decimals := 0; ; decimals++ {
		s := strconv.FormatFloat(rate*100, 'f', decimals, 64)
		if shown, _ := strconv.ParseFloat(s, 64); shown < limitShown || decimals == 6 {
			return s + "%"
		}
	}
}
