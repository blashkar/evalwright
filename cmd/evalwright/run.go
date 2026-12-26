package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/blashkar/evalwright/internal/baseline"
	"github.com/blashkar/evalwright/internal/ollama"
	"github.com/blashkar/evalwright/internal/openai"
	"github.com/blashkar/evalwright/internal/provider"
	"github.com/blashkar/evalwright/internal/report"
	"github.com/blashkar/evalwright/internal/runner"
	"github.com/blashkar/evalwright/internal/suite"
)

type runOptions struct {
	outPath  string
	junit    string
	parallel int
	timeout  time.Duration
	pull     bool
	quiet    bool
	models   []string
	samples  int
	// baseline and saveBaseline are the paths of --baseline and --save-baseline.
	baseline, saveBaseline string
}

func newRunCmd() *cobra.Command {
	var opts runOptions
	cmd := &cobra.Command{
		Use:   "run SUITE...",
		Short: "Run suites and exit non-zero if any case fails, or with --baseline, if results got worse",
		Example: `  evalwright run evalwright.yaml
  evalwright run evals/*.yaml --pull -o results.json
  evalwright run suite.yaml --parallel 4   # if OLLAMA_NUM_PARALLEL=4
  evalwright run suite.yaml --models ollama:llama3.2:3b,ollama:qwen2.5:7b
  evalwright run suite.yaml --save-baseline baseline.json   # record today's results
  evalwright run suite.yaml --baseline baseline.json        # fail only if they got worse`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if cmd.Flags().Changed("models") && len(opts.models) == 0 {
				// Otherwise --models "" would quietly run the suite's models.
				return errors.New("--models is empty")
			}
			if cmd.Flags().Changed("samples") && opts.samples < 1 {
				return fmt.Errorf("--samples must be at least 1, got %d", opts.samples)
			}
			return runSuites(cmd.Context(), cmd.OutOrStdout(), cmd.ErrOrStderr(), args, opts)
		},
	}
	f := cmd.Flags()
	f.StringVarP(&opts.outPath, "output", "o", "", "also write results as JSON to this file")
	f.StringVar(&opts.junit, "junit", "", "also write results as JUnit XML to this file, for CI test reports")
	f.IntVarP(&opts.parallel, "parallel", "p", 1, "requests to run at once per model; match OLLAMA_NUM_PARALLEL")
	f.DurationVar(&opts.timeout, "timeout", 5*time.Minute, "time limit for each model request and model load (0 for none)")
	f.BoolVar(&opts.pull, "pull", false, "download models that aren't installed")
	f.BoolVarP(&opts.quiet, "quiet", "q", false, "don't print progress while running")
	f.StringSliceVarP(&opts.models, "models", "m", nil,
		"run these models instead of the suite's, comma-separated; the first is the one the others are compared with")
	f.IntVar(&opts.samples, "samples", 0, "run each case this many times instead of the suite's samples")
	f.StringVar(&opts.baseline, "baseline", "",
		"compare with this saved baseline, and fail only if results got significantly worse")
	f.StringVar(&opts.saveBaseline, "save-baseline", "", "save this run's results as a baseline to this file")
	return cmd
}

// runSuites writes reports to out and progress to errOut, so the final
// table can be piped or redirected without the progress lines.
func runSuites(ctx context.Context, out, errOut io.Writer, paths []string, opts runOptions) error {
	if opts.parallel < 1 {
		return fmt.Errorf("--parallel must be at least 1, got %d", opts.parallel)
	}
	models, err := cleanModels(opts.models)
	if err != nil {
		return err
	}
	if err := checkPaths(opts, paths); err != nil {
		return err
	}
	var base *baseline.File
	if opts.baseline != "" {
		if base, err = baseline.Load(opts.baseline); err != nil {
			return err
		}
	}
	progress := errOut
	if opts.quiet {
		progress = io.Discard
	}

	providers, err := newProviders(opts.pull, opts.timeout, progress, errOut)
	if err != nil {
		return err
	}
	r := runner.Runner{
		Providers:   providers,
		Parallel:    opts.parallel,
		CaseTimeout: opts.timeout,
		OnModel: func(model string) {
			fmt.Fprintf(progress, "▶ %s\n", model)
		},
		OnResult: func(res runner.Result) {
			mark := "✓"
			if !res.Pass {
				mark = "✗"
			}
			fmt.Fprintf(progress, "  %s %s #%d (%s)\n", mark, res.Case, res.Sample, res.Latency.Round(10*time.Millisecond))
		},
	}

	// Load and check every suite before running any, so a mistake in the
	// last suite is reported in seconds rather than after the others have run.
	suites := make([]*suite.Suite, 0, len(paths))
	var loadErrs []error
	named := map[string]string{} // suite name → the file that has it
	for _, path := range paths {
		s, err := suite.Load(path)
		if err != nil {
			loadErrs = append(loadErrs, err)
			continue
		}
		// Results and baselines are kept by suite name, so a second suite
		// with the same name would be compared with the first one's baseline.
		if other, ok := named[s.Name]; ok {
			loadErrs = append(loadErrs, fmt.Errorf("%s: suite name %q is also used by %s; give each suite its own name", path, s.Name, other))
			continue
		}
		named[s.Name] = path
		if len(models) > 0 {
			s.Models = models
		}
		if opts.samples > 0 {
			if err := s.SetSamples(opts.samples); err != nil {
				loadErrs = append(loadErrs, fmt.Errorf("%s: %w", path, err))
				continue
			}
		}
		if err := r.Check(s); err != nil {
			loadErrs = append(loadErrs, fmt.Errorf("%s: %w", path, err))
			continue
		}
		// Known only once the suite has loaded, so checked here, still
		// before anything runs.
		if p := s.PromptPath(); p != "" {
			if err := checkNotWritten(opts, p, "the prompt_file "+p+" of "+path); err != nil {
				loadErrs = append(loadErrs, err)
				continue
			}
		}
		suites = append(suites, s)
		// Warnings point at likely mistakes, so they are shown even with --quiet.
		for _, w := range s.Warnings() {
			fmt.Fprintf(errOut, "warning: %s: %s\n", path, w)
		}
	}
	if err := errors.Join(loadErrs...); err != nil {
		return err
	}
	if opts.parallel > 1 && (opts.baseline != "" || opts.saveBaseline != "") {
		fmt.Fprintf(errOut, "warning: --parallel %d with a baseline: a server running requests at the same time may batch them, "+
			"and a batched answer isn't always the one the same seed gives alone. Cases whose answers don't repeat are all tested, "+
			"which makes the gate less sensitive; use --parallel 1 for runs you compare.\n", opts.parallel)
	}

	var reports []*runner.Report
	var runs []report.SuiteRun // for --junit
	failed := false
	// Prepare every suite before running any, so a model that is missing
	// from the last suite is found in seconds rather than after the others
	// have run. With --pull, every download happens now too.
	prepared, prepareErrs := prepareAll(ctx, &r, suites)
	runErr := joinPrepareErrors(prepareErrs, paths)
	if runErr != nil {
		reports, runs = notStarted(suites, prepareErrs)
	}
	for i, s := range suites {
		if runErr != nil {
			break
		}
		if i > 0 {
			fmt.Fprintln(out)
		}
		var rep *runner.Report
		rep, runErr = r.RunPrepared(ctx, s, prepared[i])
		gate := &report.Gate{}
		if rep != nil {
			if base != nil {
				gate.Baseline = baseline.Compare(base, rep)
				// Shown even with --quiet: errored requests count as failed
				// samples, which the report's verdict doesn't say.
				if counts := gate.Baseline.ErrorCounts(); counts != "" {
					fmt.Fprintf(errOut, "warning: suite %s: requests errored, which count as failed samples: %s\n", s.Name, counts)
				}
			}
			gate.Failures = baseline.Failures(rep, s, gate.Baseline)
			gate.EveryCase = baseline.EveryCaseMustPass(s, gate.Baseline)
			gate.MinPassRate = s.MinPassRate != nil
			// Print partial results even if the run was interrupted.
			fmt.Fprintln(progress)
			if err := report.Table(out, rep, gate); err != nil {
				return err
			}
			reports = append(reports, rep)
			failed = failed || len(gate.Failures) > 0
		}
		run := report.SuiteRun{Suite: s.Name, Report: rep, Gate: gate}
		if runErr != nil {
			run.Stopped, run.Detail = whyStopped(runErr, suites[i+1:])
			reports = markStopped(reports, rep, s, runErr, suites[i+1:])
		}
		runs = append(runs, run)
		if runErr != nil {
			break
		}
	}

	// Save results even after Ctrl-C: a partial run can take a long time to repeat.
	// The results file is written even if no suite ran, so a file from an
	// earlier run isn't left in its place.
	// One file that can't be written doesn't cost the user the other.
	var writeErrs []error
	if opts.outPath != "" {
		writeErrs = append(writeErrs, writeFile(opts.outPath, func(w io.Writer) error { return report.JSON(w, reports) }))
	}
	if opts.junit != "" {
		writeErrs = append(writeErrs, writeFile(opts.junit, func(w io.Writer) error { return report.JUnit(w, runs) }))
	}
	if err := errors.Join(writeErrs...); err != nil {
		return errors.Join(runErr, err)
	}
	if runErr != nil {
		return runErr
	}
	if opts.saveBaseline != "" {
		// A model that got no answers would leave nothing to compare with, and
		// a baseline that holds one can't be loaded. Refused after -o and
		// --junit are written, and before the file at the path is touched.
		for _, rep := range reports {
			for _, m := range rep.Summary() {
				if baseline.NoAnswers(m) {
					return fmt.Errorf("not saving the baseline: %s got no answers in suite %s, so it would record nothing to compare with", m.Model, rep.Suite)
				}
			}
		}
		// Saved even if cases failed: known failures are part of the baseline.
		b, err := baseline.FromReports(reports)
		if err == nil {
			err = b.Save(opts.saveBaseline)
		}
		if err != nil {
			return fmt.Errorf("saving baseline: %w", err)
		}
		fmt.Fprintf(errOut, "Saved baseline to %s\n", opts.saveBaseline)
		for _, counts := range b.ErrorCounts() {
			fmt.Fprintf(errOut, "warning: the baseline holds requests that errored, in %s. Each counts as a failed sample, and an error isn't an answer.\n", counts)
		}
	}
	if failed {
		return errSuiteFailed
	}
	return nil
}

// cleanModels trims spaces from a --models list, so "a, b" works, and
// rejects an empty or repeated entry, the same mistakes a suite's model list
// is checked for.
func cleanModels(models []string) ([]string, error) {
	out := make([]string, 0, len(models))
	seen := map[string]bool{}
	for _, m := range models {
		m = strings.TrimSpace(m)
		switch {
		case m == "":
			return nil, errors.New("--models has an empty entry")
		case seen[m]:
			return nil, fmt.Errorf("--models lists %q twice", m)
		}
		seen[m] = true
		out = append(out, m)
	}
	return out, nil
}

// sameFile reports whether paths a and b name the same file: the same
// path, or the same file reached another way, such as through a symbolic
// link or, on a file system that ignores case, with different case.
func sameFile(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if fa, err := os.Stat(a); err == nil {
		if fb, err := os.Stat(b); err == nil {
			return os.SameFile(fa, fb)
		}
	}
	// Files that don't exist yet are the same if their folders are.
	if filepath.Base(a) == filepath.Base(b) {
		da, errA := os.Stat(filepath.Dir(a))
		db, errB := os.Stat(filepath.Dir(b))
		if errA == nil && errB == nil {
			return os.SameFile(da, db)
		}
	}
	absA, errA := filepath.Abs(a)
	absB, errB := filepath.Abs(b)
	return errA == nil && errB == nil && absA == absB
}

// newProviders returns every provider a suite can use. Creating them makes no
// network calls; a server is only contacted if a suite uses it. timeout is
// --timeout, for providers whose checks before a run are requests that
// may not be answered. Progress goes to log; warnings, which are shown
// even with --quiet, to warn.
func newProviders(pull bool, timeout time.Duration, log, warn io.Writer) (provider.Registry, error) {
	client, err := ollama.FromEnv()
	if err != nil {
		return nil, err
	}
	server, err := openai.FromEnv()
	if err != nil {
		return nil, err
	}
	return provider.Registry{
		"mock":   &provider.Mock{},
		"ollama": &provider.Ollama{Client: client, AutoPull: pull, Log: log, Timeout: timeout},
		"openai": &provider.OpenAI{Client: server, Warn: warn, Timeout: timeout},
	}, nil
}

// fileFlag is one of run's flags that name a file.
type fileFlag struct {
	flag, path string
	writes     bool // whether evalwright writes the file
}

// fileFlags returns run's file flags, whether set or not.
func fileFlags(opts runOptions) []fileFlag {
	return []fileFlag{
		{"--junit", opts.junit, true},
		{"--output", opts.outPath, true},
		{"--save-baseline", opts.saveBaseline, true},
		{"--baseline", opts.baseline, false},
	}
}

// checkPaths finds file flags that can't work, before a run that may take
// an hour: two that name the same file, so that one file would overwrite
// the other; a file to write that is one of the suites, which it would
// overwrite with results; or a file to write in a folder that doesn't exist.
func checkPaths(opts runOptions, suites []string) error {
	files := fileFlags(opts)
	for i, a := range files {
		for _, b := range files[i+1:] {
			if !sameFile(a.path, b.path) {
				continue
			}
			if a.flag == "--save-baseline" && b.flag == "--baseline" {
				// Overwriting the baseline on every run would accept each
				// regression as the new normal.
				return errors.New("--baseline and --save-baseline name the same file; save a new baseline in a separate run once you've reviewed the results")
			}
			return fmt.Errorf("%s and %s name the same file", a.flag, b.flag)
		}
	}
	for _, s := range suites {
		if err := checkNotWritten(opts, s, "the suite file "+s); err != nil {
			return err
		}
	}
	for _, f := range files {
		if !f.writes || f.path == "" {
			continue
		}
		// Found now, not when the file is written after the whole run.
		if fi, err := os.Stat(f.path); err == nil && fi.IsDir() {
			return fmt.Errorf("%s names a folder, not a file: %s", f.flag, f.path)
		}
		if fi, err := os.Stat(filepath.Dir(f.path)); err != nil || !fi.IsDir() {
			return fmt.Errorf("%s: folder %s doesn't exist", f.flag, filepath.Dir(f.path))
		}
	}
	return nil
}

// checkNotWritten returns an error if a file evalwright writes is the file
// at path, which it would overwrite. what describes that file.
func checkNotWritten(opts runOptions, path, what string) error {
	for _, f := range fileFlags(opts) {
		if f.writes && sameFile(f.path, path) {
			return fmt.Errorf("%s names %s", f.flag, what)
		}
	}
	return nil
}

// whyStopped explains, for --junit, an error that ended the run, and names
// the suites that didn't run because of it.
func whyStopped(err error, notRun []*suite.Suite) (message, detail string) {
	message, detail = "the suite could not run", err.Error()
	if errors.Is(err, context.Canceled) {
		message, detail = "the run was interrupted", ""
	}
	if len(notRun) > 0 {
		names := make([]string, len(notRun))
		for i, s := range notRun {
			names[i] = s.Name
		}
		message += "; suites not run: " + strings.Join(names, ", ")
	}
	return message, detail
}

// prepareAll prepares every suite, in order, preparing each model once for
// each set of options. errs[i] is suite i's error, or nil. If ctx is
// cancelled, it stops, and the suite it was preparing has ctx's error.
//
// What a provider reports when a model is prepared, such as its digest or
// the engine's version, is then from before the earlier suites ran. It
// could in theory change during a long run; that isn't detected.
func prepareAll(ctx context.Context, r *runner.Runner, suites []*suite.Suite) (prepared []*runner.Prepared, errs []error) {
	var cache runner.PrepareCache
	prepared, errs = make([]*runner.Prepared, len(suites)), make([]error, len(suites))
	for i, s := range suites {
		prepared[i], errs[i] = r.Prepare(ctx, s, &cache)
		if err := ctx.Err(); err != nil {
			errs[i] = err
			break
		}
	}
	return prepared, errs
}

// joinPrepareErrors joins the errors from preparing the suites at paths,
// each after the files of the suites it is about. A model that failed the
// same way in several suites is one error, naming all their files. An
// interruption is returned as it is.
func joinPrepareErrors(errs []error, paths []string) error {
	type problem struct {
		message string
		files   []string
	}
	var problems []*problem
	for i, err := range errs {
		if err == nil {
			continue
		}
		if errors.Is(err, context.Canceled) {
			return err
		}
		parts := []error{err}
		if joined, ok := err.(interface{ Unwrap() []error }); ok {
			parts = joined.Unwrap()
		}
		for _, part := range parts {
			msg := part.Error()
			if j := slices.IndexFunc(problems, func(p *problem) bool { return p.message == msg }); j >= 0 {
				problems[j].files = append(problems[j].files, paths[i])
				continue
			}
			problems = append(problems, &problem{message: msg, files: []string{paths[i]}})
		}
	}
	out := make([]error, len(problems))
	for i, p := range problems {
		out[i] = fmt.Errorf("%s: %s", strings.Join(p.files, ", "), p.message)
	}
	return errors.Join(out...)
}

// notStarted records, for -o and --junit, a run in which no suite ran
// because preparing them failed or was interrupted: a suite whose
// preparation failed has its error, the one being prepared when the run
// was interrupted is marked so, and every other suite is not run.
func notStarted(suites []*suite.Suite, errs []error) (reports []*runner.Report, runs []report.SuiteRun) {
	var notRun []*suite.Suite
	for i, s := range suites {
		entry := &runner.Report{Suite: s.Name, Results: []runner.Result{}}
		switch err := errs[i]; {
		case err == nil:
			entry.NotRun = true
			notRun = append(notRun, s)
		case errors.Is(err, context.Canceled):
			entry.Interrupted = true
		default:
			entry.Error = err.Error()
		}
		reports = append(reports, entry)
	}
	var lastErr error
	for i, s := range suites {
		if errs[i] == nil {
			continue
		}
		run := report.SuiteRun{Suite: s.Name, Gate: &report.Gate{}}
		run.Stopped, run.Detail = whyStopped(errs[i], nil)
		runs = append(runs, run)
		lastErr = errs[i]
	}
	// The last suite that didn't start names those that weren't run.
	last := &runs[len(runs)-1]
	last.Stopped, last.Detail = whyStopped(lastErr, notRun)
	return reports, runs
}

// markStopped records, for -o, why the run stopped at suite s and which
// suites it never started, so that the file alone shows the run is
// incomplete. rep is s's report, already in reports, or nil if s stopped
// before any case ran. Added entries have every field a report has, so
// readers that expect them can still read the file.
func markStopped(reports []*runner.Report, rep *runner.Report, s *suite.Suite, err error, notRun []*suite.Suite) []*runner.Report {
	if rep == nil {
		rep = &runner.Report{Suite: s.Name}
		reports = append(reports, rep)
	}
	if rep.Results == nil {
		rep.Results = []runner.Result{} // [], not null
	}
	if errors.Is(err, context.Canceled) {
		rep.Interrupted = true
	} else {
		rep.Error = err.Error()
	}
	for _, s := range notRun {
		reports = append(reports, &runner.Report{Suite: s.Name, NotRun: true, Results: []runner.Result{}})
	}
	return reports
}

// writeFile creates the file at path and fills it with write.
func writeFile(path string, write func(io.Writer) error) (err error) {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	// Close can report a failed write (e.g. disk full), so don't drop its error.
	defer func() { err = errors.Join(err, f.Close()) }()
	return write(f)
}
