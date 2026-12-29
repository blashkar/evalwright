// Package baseline saves a run's results and compares later runs with them,
// so a change that makes a model's answers worse fails the run, while
// failures that were already there don't.
//
// A baseline stores, for each model and case, the pass count, the seeds,
// a fingerprint of what the case sent and checked, and a hash of the
// answers. It stores hashes rather than prompts and answers, so it is small
// and can be committed next to the suite without copying its contents.
package baseline

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/blashkar/evalwright/internal/runner"
	"github.com/blashkar/evalwright/internal/safefile"
)

// formatVersion changes when the file format does, so an old evalwright
// doesn't misread a newer baseline.
const formatVersion = 1

// File is a saved baseline: the results of one run of one or more suites.
type File struct {
	Version int     `json:"version"`
	Suites  []Suite `json:"suites"`
}

// Suite is one suite's results.
type Suite struct {
	Name   string  `json:"name"`
	Models []Model `json:"models"`
}

// Model is one model's results on a suite.
type Model struct {
	Model string `json:"model"`
	// Digest identifies the exact build of the model, if the provider
	// reports it.
	Digest string `json:"digest,omitempty"`
	// Engine, Processor, ContextLength and Parallel record what ran the
	// model, if known: the server's version, whether the model ran on the
	// GPU or the CPU, its context window, and how many requests ran at
	// once. A seed reproduces an answer only if they stay the same.
	Engine        string `json:"engine,omitempty"`
	Processor     string `json:"processor,omitempty"`
	ContextLength int    `json:"context_length,omitempty"`
	Parallel      int    `json:"parallel,omitempty"`
	// ServedModels and Backends are the model IDs and backend fingerprints
	// the server reported, for providers that report them. They are kept
	// apart from Digest and Engine: they are the server's word, not a
	// hash of the model or a version evalwright looked up.
	ServedModels []string `json:"served_models,omitempty"`
	Backends     []string `json:"backends,omitempty"`
	// Sampling records the sampling settings the model used, for the
	// record. A change shows up elsewhere: in the suite's options, or as a
	// new model build if the model's defaults changed.
	Sampling        map[string]runner.Setting `json:"sampling,omitempty"`
	LatencyP50      time.Duration             `json:"latency_p50_ns,omitempty"`
	TokensPerSecond float64                   `json:"tokens_per_second,omitempty"`
	Cases           []Case                    `json:"cases"`
}

// Case is one model's results on one case.
type Case struct {
	Case        string             `json:"case"`
	Passed      int                `json:"passed"`
	Total       int                `json:"total"`
	Seeds       []int64            `json:"seeds,omitempty"`
	Fingerprint runner.Fingerprint `json:"fingerprint"`
	// Outputs is a hash of every sample's answer (or error), in sample order.
	Outputs string `json:"outputs"`
	// Errors is how many samples got an error instead of an answer. It is
	// nil in a baseline saved before evalwright recorded it, where it is
	// unknown; older versions ignore it, so the format stays the same.
	Errors *int `json:"errors"`
}

// FromReports returns a baseline of reps. A baseline must be complete, so an
// interrupted run is an error.
func FromReports(reps []*runner.Report) (*File, error) {
	f := &File{Version: formatVersion}
	for _, rep := range reps {
		if rep.Interrupted {
			return nil, fmt.Errorf("suite %q was interrupted; a baseline needs a complete run", rep.Suite)
		}
		f.Suites = append(f.Suites, fromReport(rep))
	}
	return f, nil
}

// Suite returns the results saved for the suite called name.
func (f *File) Suite(name string) (*Suite, bool) {
	for i := range f.Suites {
		if f.Suites[i].Name == name {
			return &f.Suites[i], true
		}
	}
	return nil, false
}

// ErrorCounts returns, for each suite of f that has samples with errors,
// a description of how many each model got, such as "suite s: model a 3
// of 10 samples, model b 10 of 10". It names models and counts only: an
// error's text can hold a URL.
func (f *File) ErrorCounts() []string {
	var out []string
	for _, s := range f.Suites {
		var models []string
		for _, m := range s.Models {
			if errors, samples, _ := m.errorCount(); errors > 0 {
				models = append(models, fmt.Sprintf("model %s %d of %d samples", m.Model, errors, samples))
			}
		}
		if len(models) > 0 {
			out = append(out, fmt.Sprintf("suite %s: %s", s.Name, shortJoin(models, ", ")))
		}
	}
	return out
}

// errorCount returns how many of m's samples got an error, how many
// samples there were, and whether the errors are known: a baseline saved
// before evalwright recorded them doesn't say.
func (m Model) errorCount() (errors, samples int, known bool) {
	known = true
	for _, c := range m.Cases {
		samples += c.Total
		if c.Errors == nil {
			known = false
			continue
		}
		errors += *c.Errors
	}
	return errors, samples, known
}

// shortJoin joins items with sep, showing at most maxListed of them.
func shortJoin(items []string, sep string) string {
	if len(items) <= maxListed {
		return strings.Join(items, sep)
	}
	return fmt.Sprintf("%s%s+%d more", strings.Join(items[:maxListed], sep), sep, len(items)-maxListed)
}

// Save writes f to path as indented JSON. A write that fails part-way
// leaves an earlier baseline at path as it was, not cut off.
func (f *File) Save(path string) error {
	b, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	return safefile.Write(path, func(w io.Writer) error {
		_, err := w.Write(append(b, '\n'))
		return err
	})
}

// Load reads a baseline saved with Save.
func Load(path string) (*File, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var f File
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("%s: not a baseline file: %w", path, err)
	}
	switch {
	case f.Version == 0:
		return nil, fmt.Errorf("%s: not a baseline file (no version)", path)
	case f.Version < 0:
		return nil, fmt.Errorf("%s: not a baseline file (version %d)", path, f.Version)
	case f.Version > formatVersion:
		return nil, fmt.Errorf("%s: baseline format %d is newer than this evalwright supports (%d); upgrade evalwright", path, f.Version, formatVersion)
	}
	if len(f.Suites) == 0 {
		return nil, errors.New(path + ": baseline has no suites")
	}
	// A baseline is a file users commit and may edit or merge by hand, so
	// check the counts and names a comparison relies on. Counts outside
	// their range would give pass rates above 100% or below 0% and skew
	// every statistic built on them, and models and cases are looked up
	// by name, so a repeated name would silently shadow the later entry,
	// as with the repeated suite names rejected below.
	for _, s := range f.Suites {
		for i, m := range s.Models {
			if slices.ContainsFunc(s.Models[i+1:], func(o Model) bool { return o.Model == m.Model }) {
				return nil, fmt.Errorf("%s: baseline suite %q has more than one model named %q, so only the first was ever compared with; save a new baseline", path, s.Name, m.Model)
			}
			for j, c := range m.Cases {
				if slices.ContainsFunc(m.Cases[j+1:], func(o Case) bool { return o.Case == c.Case }) {
					return nil, fmt.Errorf("%s: baseline suite %q, model %q has more than one case named %q, so only the first was ever compared with; save a new baseline", path, s.Name, m.Model, c.Case)
				}
				if c.Total < 0 || c.Passed < 0 || c.Passed > c.Total {
					return nil, fmt.Errorf("%s: baseline suite %q, model %q, case %q passed %d of %d samples, which can't be; save a new baseline", path, s.Name, m.Model, c.Case, c.Passed, c.Total)
				}
				if c.Errors != nil && (*c.Errors < 0 || *c.Errors > c.Total) {
					return nil, fmt.Errorf("%s: baseline suite %q, model %q, case %q has %d errors in %d samples, which can't be; save a new baseline", path, s.Name, m.Model, c.Case, *c.Errors, c.Total)
				}
			}
		}
	}
	// A model that got no answers when the baseline was saved has nothing
	// to compare with, and judging it as new instead would leave it
	// ungated for as long as the file is kept. Known only where the counts
	// were recorded; an older baseline doesn't say.
	for _, s := range f.Suites {
		for _, m := range s.Models {
			if errors, samples, known := m.errorCount(); known && samples > 0 && errors == samples {
				return nil, fmt.Errorf("%s: model %q got no answers in suite %q when this baseline was saved, so the baseline can't be used, whichever models a run uses; save a new baseline", path, m.Model, s.Name)
			}
		}
	}
	// Suites are looked up by name, so a second suite with the same name
	// would never be compared with.
	for i, s := range f.Suites {
		if slices.ContainsFunc(f.Suites[i+1:], func(o Suite) bool { return o.Name == s.Name }) {
			return nil, fmt.Errorf("%s: baseline has more than one suite named %q, so only the first was ever compared with; give each suite its own name and save a new baseline", path, s.Name)
		}
	}
	return &f, nil
}

// fromReport collects rep's results per model and case, in suite order.
func fromReport(rep *runner.Report) Suite {
	fingerprints := map[string]runner.Fingerprint{}
	for _, c := range rep.Cases {
		fingerprints[c.Name] = c.Fingerprint
	}
	infos := map[string]runner.ModelInfo{}
	for _, m := range rep.Models {
		infos[m.Model] = m
	}
	loads := map[string]runner.ModelLoad{}
	for _, l := range rep.Loads {
		loads[l.Model] = l
	}

	type key struct{ model, c string }
	outputs := map[key]hash.Hash{}
	seeds := map[key][]int64{}
	errored := map[key]int{}
	for _, r := range rep.Results {
		k := key{r.Model, r.Case}
		h, ok := outputs[k]
		if !ok {
			h = sha256.New()
			outputs[k] = h
		}
		// Results are in sample order, so equal hashes mean equal answers
		// sample for sample.
		fmt.Fprintf(h, "%d\x00%s\x00%s\x00", r.Sample, r.Output, r.Error)
		if r.Seed != nil {
			seeds[k] = append(seeds[k], *r.Seed)
		}
		if r.Error != "" {
			errored[k]++
		}
	}

	s := Suite{Name: rep.Suite}
	cases := rep.CaseSummaries()
	for _, ms := range rep.Summary() {
		m := Model{
			Model:           ms.Model,
			Digest:          infos[ms.Model].Digest,
			Engine:          infos[ms.Model].Engine,
			Processor:       loads[ms.Model].Processor,
			ContextLength:   loads[ms.Model].ContextLength,
			Parallel:        rep.Parallel,
			ServedModels:    infos[ms.Model].ServedModels,
			Backends:        infos[ms.Model].Backends,
			Sampling:        infos[ms.Model].Sampling,
			LatencyP50:      ms.LatencyP50,
			TokensPerSecond: ms.TokensPerSecond,
		}
		for _, c := range cases {
			t, ok := c.Tally(ms.Model)
			if !ok {
				continue
			}
			k := key{ms.Model, c.Case}
			m.Cases = append(m.Cases, Case{
				Case:        c.Case,
				Passed:      t.Passed,
				Total:       t.Total,
				Seeds:       seeds[k],
				Fingerprint: fingerprints[c.Case],
				Outputs:     hex.EncodeToString(outputs[k].Sum(nil)[:8]),
				Errors:      new(errored[k]),
			})
		}
		s.Models = append(s.Models, m)
	}
	return s
}
