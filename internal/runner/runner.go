// Package runner executes a suite's cases against its models and collects the results.
package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/blashkar/evalwright/internal/assert"
	"github.com/blashkar/evalwright/internal/provider"
	"github.com/blashkar/evalwright/internal/suite"
)

// CheckResult is the outcome of one assertion on one output.
type CheckResult struct {
	Assertion string `json:"assertion"`
	Pass      bool   `json:"pass"`
	Detail    string `json:"detail,omitempty"`
}

// Result is one model's answer to one case, for one sample.
type Result struct {
	Case    string        `json:"case"`
	Model   string        `json:"model"`
	Sample  int           `json:"sample"`
	Output  string        `json:"output"`
	Latency time.Duration `json:"latency_ns"`
	// Truncated is set if the model hit its token limit, so Output is cut
	// off. A check that fails on such an answer may be failing on what's
	// missing rather than on what the model said.
	Truncated bool `json:"truncated,omitempty"`
	// Attempts is how many requests it took when the server turned some
	// away and the provider retried; it is left out when the first one
	// answered. Latency and Metrics are the answered request's alone.
	Attempts int `json:"attempts,omitempty"`
	// ServedModel and Backend are the model ID and backend fingerprint the
	// server reported for this answer, if it reports them.
	ServedModel string `json:"served_model,omitempty"`
	Backend     string `json:"backend,omitempty"`
	// Seed is the seed this sample was generated with, if the suite sets one,
	// so a surprising answer can be reproduced exactly.
	Seed *int64 `json:"seed,omitempty"`
	// Metrics are token counts and timings, for providers that report them.
	Metrics provider.Metrics `json:"metrics"`
	Error   string           `json:"error,omitempty"`
	Checks  []CheckResult    `json:"checks,omitempty"`
	Pass    bool             `json:"pass"`
}

// Report holds every result from one suite run.
type Report struct {
	Suite    string        `json:"suite"`
	Started  time.Time     `json:"started"`
	Duration time.Duration `json:"duration_ns"`
	// Interrupted is set when the run was cancelled before every case ran.
	Interrupted bool `json:"interrupted,omitempty"`
	// Error is why the run stopped at this suite, unless it was interrupted.
	Error string `json:"error,omitempty"`
	// NotRun is set for a suite that never started because the run stopped
	// at an earlier one.
	NotRun bool `json:"not_run,omitempty"`
	// Parallel is the most requests that were sent to one model at a time.
	// Above 1, a server may batch requests together, and a batched answer
	// isn't always exactly the answer the same request gets on its own.
	Parallel int `json:"parallel,omitempty"`
	// Models records which build of each model ran, for providers that
	// report it.
	Models []ModelInfo `json:"models,omitempty"`
	// Loads records how long each model took to load before its cases ran,
	// and how it was loaded, for providers that load models.
	Loads []ModelLoad `json:"loads,omitempty"`
	// Cases records what each case sent and checked, in suite order.
	Cases   []CaseInfo `json:"cases,omitempty"`
	Results []Result   `json:"results"`
}

// ModelInfo identifies the exact build of a model the suite ran.
type ModelInfo struct {
	Model string `json:"model"`
	provider.ModelInfo
	// Sampling is the sampling settings the model used, from the suite's
	// options or, where the suite doesn't set one, the model's defaults. A
	// setting neither sets is left out: the engine's built-in default
	// applied, which depends on the engine's version.
	Sampling map[string]Setting `json:"sampling,omitempty"`
	// ServedModels and Backends are the distinct model IDs and backend
	// fingerprints the server reported in this model's answers, sorted.
	// More than one served model means the answers came from different
	// models, for example an endpoint that routes requests.
	ServedModels []string `json:"served_models,omitempty"`
	Backends     []string `json:"backends,omitempty"`
}

// Setting is the value of one sampling setting, and where it came from.
type Setting struct {
	Value any `json:"value"`
	// From is "suite" if the suite set it, or "model" if it is the model's
	// own default.
	From string `json:"from"`
}

// SamplingOptions are the options that decide how a model picks each
// token, in the order reports list them.
var SamplingOptions = []string{
	"temperature", "top_k", "top_p", "min_p", "typical_p",
	"repeat_penalty", "repeat_last_n", "presence_penalty", "frequency_penalty",
}

// sampling returns the sampling settings a model with the given defaults
// uses when sent options.
func sampling(options, defaults map[string]any) map[string]Setting {
	out := map[string]Setting{}
	for _, name := range SamplingOptions {
		if v, ok := options[name]; ok {
			out[name] = Setting{Value: v, From: "suite"}
		} else if v, ok := defaults[name]; ok {
			out[name] = Setting{Value: v, From: "model"}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// ModelLoad is how one model was loaded into memory, and how long it took.
// The time is close to zero if the model was already loaded.
type ModelLoad struct {
	Model string        `json:"model"`
	Time  time.Duration `json:"time_ns"`
	provider.LoadInfo
}

// Runner runs suites using the providers in its registry.
type Runner struct {
	Providers provider.Registry

	// Parallel is the maximum number of requests sent to one model at a time.
	// Values below 1 mean 1. Keep it at or below what the server can actually
	// run in parallel (OLLAMA_NUM_PARALLEL): extra requests wait in the
	// server's queue, and that wait would be measured as model latency.
	Parallel int

	// CaseTimeout limits each model request, and loading each model.
	// Zero means no limit.
	CaseTimeout time.Duration

	// OnModel, if set, is called when the runner starts on a model.
	OnModel func(model string)

	// OnResult, if set, is called after each result. Calls never overlap, so
	// it doesn't need to be safe for concurrent use.
	OnResult func(Result)
}

type target struct {
	spec  string // as written in the suite, e.g. "ollama:qwen3:30b"
	model string // as the provider knows it, e.g. "qwen3:30b"
	p     provider.Provider
}

type preparedCase struct {
	suite.Case
	prompt  string
	asserts []assert.Assertion
}

// job is one request: a case, for one sample.
type job struct {
	c      *preparedCase
	sample int
}

// Run executes every case against every model in s: Prepare, then
// RunPrepared.
//
// Model names, prompts and assertions are all checked, and every model is
// prepared (e.g. confirmed to be downloaded), before any case runs, so a typo
// or missing model fails in seconds instead of halfway through a long run.
// If ctx is cancelled, Run returns the results finished so far along with ctx's error.
func (r *Runner) Run(ctx context.Context, s *suite.Suite) (*Report, error) {
	p, err := r.Prepare(ctx, s, nil)
	if err != nil {
		return nil, err
	}
	return r.RunPrepared(ctx, s, p)
}

// Prepared is a suite whose prompts and assertions are built and whose
// models are prepared, ready for RunPrepared.
type Prepared struct {
	targets []target
	cases   []preparedCase
	models  []ModelInfo
}

// RunPrepared executes every case of s, which Prepare has prepared as p.
// If ctx is cancelled, it returns the results finished so far along with
// ctx's error.
func (r *Runner) RunPrepared(ctx context.Context, s *suite.Suite, p *Prepared) (*Report, error) {
	targets, cases := p.targets, p.cases
	// Copied, since the report fills in what each model's answers say.
	models := slices.Clone(p.models)

	rep := &Report{Suite: s.Name, Started: time.Now(), Models: models, Parallel: max(r.Parallel, 1)}
	for i := range cases {
		rep.Cases = append(rep.Cases, CaseInfo{Name: cases[i].Name, Fingerprint: fingerprint(s, &cases[i])})
	}
	defer func() { rep.Duration = time.Since(rep.Started) }()

	// Models are the outer loop so each local model is loaded into memory once,
	// rather than being swapped in and out for every case.
	for _, t := range targets {
		if r.OnModel != nil {
			r.OnModel(t.spec)
		}
		results, load, err := r.runModel(ctx, t, s, cases)
		if load != nil {
			rep.Loads = append(rep.Loads, *load)
		}
		rep.Results = append(rep.Results, results...)
		if i := slices.IndexFunc(rep.Models, func(m ModelInfo) bool { return m.Model == t.spec }); i >= 0 {
			rep.Models[i].ServedModels = distinct(results, func(r Result) string { return r.ServedModel })
			rep.Models[i].Backends = distinct(results, func(r Result) string { return r.Backend })
		}
		if err != nil {
			rep.Interrupted = true
			return rep, err
		}
	}
	return rep, nil
}

// distinct returns the sorted, distinct non-empty values of field in results.
func distinct(results []Result, field func(Result) string) []string {
	var out []string
	for _, r := range results {
		if v := field(r); v != "" && !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	slices.Sort(out)
	return out
}

// Check reports the problems in s that can be found without contacting a
// model: unknown providers, options a provider can't send, prompts that
// don't render and invalid assertions. Run does the same checks, but
// calling Check on every suite first finds a mistake in the last suite
// before the others run.
func (r *Runner) Check(s *suite.Suite) error {
	_, _, err := r.compile(s)
	return err
}

// ModelError is a model that couldn't be prepared.
type ModelError struct {
	Model string // as written in the suite
	Err   error
}

func (e *ModelError) Error() string { return fmt.Sprintf("model %q: %v", e.Model, e.Err) }

func (e *ModelError) Unwrap() error { return e.Err }

// PrepareCache remembers what preparing each model with each set of options
// gave, so that a model several suites use with the same options is
// prepared once: one check, one download. A failure is remembered too. The
// zero value is ready to use.
type PrepareCache struct {
	prepared map[prepareKey]prepareResult
}

type prepareKey struct {
	model   string // as written in the suite, with its provider
	options string // the suite's options, as JSON with sorted keys
}

type prepareResult struct {
	info provider.ModelInfo
	err  error
}

// Prepare builds s's prompts and assertions and prepares each of its
// models: for example, it checks that a model is installed, downloading it
// if the provider is set to. A model that can't be prepared is a
// *ModelError in the error returned, one for each such model. cache may be
// nil, so that every model is prepared.
func (r *Runner) Prepare(ctx context.Context, s *suite.Suite, cache *PrepareCache) (*Prepared, error) {
	targets, cases, err := r.compile(s)
	if err != nil {
		return nil, err
	}
	options, err := json.Marshal(s.Options) // sorts map keys
	if err != nil {
		// A value JSON can't hold, such as NaN, is keyed as Go prints it,
		// as fingerprint does; the provider decides whether it can send it.
		options = fmt.Appendf(nil, "%v", s.Options)
	}

	// Only contact providers once the suite itself is known to be valid.
	var errs []error
	var models []ModelInfo
	for _, t := range targets {
		p, ok := t.p.(provider.Preparer)
		if !ok {
			continue
		}
		key := prepareKey{t.spec, string(options)}
		res, ok := cache.lookup(key)
		if !ok {
			res.info, res.err = p.Prepare(ctx, t.model, s.Options)
			// An interruption isn't the model's result, so it isn't kept.
			if ctx.Err() == nil {
				cache.store(key, res)
			}
		}
		if res.err != nil {
			errs = append(errs, &ModelError{Model: t.spec, Err: res.err})
			continue
		}
		models = append(models, ModelInfo{Model: t.spec, ModelInfo: res.info, Sampling: sampling(s.Options, res.info.Defaults)})
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return &Prepared{targets: targets, cases: cases, models: models}, nil
}

func (c *PrepareCache) lookup(key prepareKey) (prepareResult, bool) {
	if c == nil {
		return prepareResult{}, false
	}
	res, ok := c.prepared[key]
	return res, ok
}

func (c *PrepareCache) store(key prepareKey, res prepareResult) {
	if c == nil {
		return
	}
	if c.prepared == nil {
		c.prepared = map[prepareKey]prepareResult{}
	}
	c.prepared[key] = res
}

// compile resolves s's models and builds its prompts and assertions.
func (r *Runner) compile(s *suite.Suite) ([]target, []preparedCase, error) {
	var errs []error

	targets := make([]target, 0, len(s.Models))
	checked := map[string]bool{} // provider names
	for _, spec := range s.Models {
		p, model, err := r.Providers.Resolve(spec)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		targets = append(targets, target{spec: spec, model: model, p: p})
		// Once per provider: the options are the suite's, the same for
		// each of its models.
		name, _, _ := strings.Cut(spec, ":")
		if c, ok := p.(provider.Checker); ok && !checked[name] {
			checked[name] = true
			if err := c.Check(s.Options); err != nil {
				errs = append(errs, fmt.Errorf("model %q: %w", spec, err))
			}
		}
	}

	cases := make([]preparedCase, 0, len(s.Cases))
	for _, c := range s.Cases {
		prompt, err := s.Render(c)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		pc := preparedCase{Case: c, prompt: prompt}
		for _, spec := range c.Assert {
			a, err := assert.Build(spec.Type, spec.Decode)
			if err != nil {
				errs = append(errs, fmt.Errorf("case %q, line %d: %s: %w", c.Name, spec.Line, spec.Type, err))
				continue
			}
			pc.asserts = append(pc.asserts, a)
		}
		cases = append(cases, pc)
	}

	if err := errors.Join(errs...); err != nil {
		return nil, nil, err
	}
	return targets, cases, nil
}

// runModel runs every case and sample against one model, up to r.Parallel at
// a time, and returns the finished results in suite order, and how long the
// model took to load if its provider loads models.
func (r *Runner) runModel(ctx context.Context, t target, s *suite.Suite, cases []preparedCase) ([]Result, *ModelLoad, error) {
	var jobs []job
	for i := range cases {
		for n := range s.Samples {
			jobs = append(jobs, job{c: &cases[i], sample: n + 1})
		}
	}

	var load *ModelLoad
	if _, ok := t.p.(provider.Warmer); ok {
		start := time.Now()
		info, err := r.warm(ctx, t, s)
		if err != nil {
			if ctx.Err() != nil {
				return nil, nil, ctx.Err()
			}
			return r.failAll(t, jobs, "loading model: "+err.Error()), nil, nil
		}
		load = &ModelLoad{Model: t.spec, Time: time.Since(start), LoadInfo: info}
	}

	// Each goroutine writes only its own index, so the slices need no lock,
	// and results come out in suite order however the requests interleave.
	results := make([]Result, len(jobs))
	finished := make([]bool, len(jobs))
	sem := make(chan struct{}, max(r.Parallel, 1))
	var wg sync.WaitGroup
	var reportMu sync.Mutex

	for i, j := range jobs {
		sem <- struct{}{} // wait for a free slot
		if ctx.Err() != nil {
			<-sem
			break
		}
		wg.Go(func() {
			defer func() { <-sem }()
			res := r.runOne(ctx, t, s, j)
			if res.Error != "" && ctx.Err() != nil {
				// Probably cut short by cancellation, which says nothing about
				// the model. An answer that finished before it is still kept.
				return
			}
			results[i], finished[i] = res, true
			reportMu.Lock()
			r.report(res)
			reportMu.Unlock()
		})
	}
	wg.Wait()

	out := make([]Result, 0, len(jobs))
	for i, ok := range finished {
		if ok {
			out = append(out, results[i])
		}
	}
	return out, load, ctx.Err()
}

// failAll fails every job with msg. A model that can't load (e.g. not enough
// memory) fails all of its cases, but the other models in the suite still run.
func (r *Runner) failAll(t target, jobs []job, msg string) []Result {
	out := make([]Result, len(jobs))
	for i, j := range jobs {
		out[i] = Result{Case: j.c.Name, Model: t.spec, Sample: j.sample, Error: msg}
		r.report(out[i])
	}
	return out
}

// warm loads t's model, so the load time isn't counted as the first case's
// latency. It has the same time limit as a request, so a model that never
// finishes loading can't hang the run. t's provider must be a Warmer.
func (r *Runner) warm(ctx context.Context, t target, s *suite.Suite) (provider.LoadInfo, error) {
	w := t.p.(provider.Warmer)
	if r.CaseTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, r.CaseTimeout)
		defer cancel()
	}
	info, err := w.Warm(ctx, t.model, s.Options)
	if r.CaseTimeout > 0 && errors.Is(err, context.DeadlineExceeded) && ctx.Err() != nil {
		return info, fmt.Errorf("timed out after %s", r.CaseTimeout)
	}
	return info, err
}

func (r *Runner) report(res Result) {
	if r.OnResult != nil {
		r.OnResult(res)
	}
}

func (r *Runner) runOne(ctx context.Context, t target, s *suite.Suite, j job) Result {
	res := Result{Case: j.c.Name, Model: t.spec, Sample: j.sample}

	opts := s.Options
	if seed, ok := s.SampleSeed(j.sample); ok {
		// Copy rather than modify: every goroutine shares s.Options.
		opts = maps.Clone(s.Options)
		opts["seed"] = seed
		res.Seed = &seed
	}

	reqCtx := ctx
	if r.CaseTimeout > 0 {
		var cancel context.CancelFunc
		reqCtx, cancel = context.WithTimeout(ctx, r.CaseTimeout)
		defer cancel()
	}

	req := provider.Request{Model: t.model, System: s.System, Prompt: j.c.prompt, Options: opts}
	resp, err := t.p.Generate(reqCtx, req)
	if resp.Attempts > 1 {
		res.Attempts = resp.Attempts
	}
	if err != nil {
		// A failed request is a failed case, not a fatal error: one slow or
		// flaky request shouldn't throw away the rest of the run.
		res.Error = err.Error()
		if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			res.Error = fmt.Sprintf("timed out after %s", r.CaseTimeout)
		}
		return res
	}
	res.Output = resp.Text
	res.Latency = resp.Latency
	res.Truncated = resp.Truncated
	res.ServedModel, res.Backend = resp.ServedModel, resp.Backend
	res.Metrics = resp.Metrics

	out := assert.Output{Text: resp.Text, Latency: resp.Latency}
	res.Pass = true
	for _, a := range j.c.asserts {
		cr := a.Check(ctx, out)
		res.Checks = append(res.Checks, CheckResult{Assertion: a.Name(), Pass: cr.Pass, Detail: cr.Detail})
		res.Pass = res.Pass && cr.Pass
	}
	return res
}
