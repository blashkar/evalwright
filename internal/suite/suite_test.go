package suite

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const validSuite = `
name: support
models: [mock:echo]
prompt: "Q: {{.question}}"
cases:
  - vars: { question: "hi" }
    assert:
      - contains: "hi"
  - name: named
    vars: { question: "bye" }
    assert:
      - regex: "b.e"
`

func TestParseValid(t *testing.T) {
	s, err := Parse(strings.NewReader(validSuite), "test.yaml")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if s.Samples != 1 {
		t.Errorf("Samples = %d, want default 1", s.Samples)
	}
	if got := s.Cases[0].Name; got != "case-1" {
		t.Errorf("unnamed case got name %q, want case-1", got)
	}
	if got := s.Cases[1].Name; got != "named" {
		t.Errorf("named case got name %q, want named", got)
	}

	a := s.Cases[0].Assert[0]
	var v string
	if err := a.Decode(&v); err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if a.Type != "contains" || v != "hi" {
		t.Errorf("assertion = %s %q, want contains \"hi\"", a.Type, v)
	}

	got, err := s.Render(s.Cases[1])
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	if got != "Q: bye" {
		t.Errorf("Render = %q, want %q", got, "Q: bye")
	}
}

func TestParseErrors(t *testing.T) {
	tests := []struct {
		name    string
		yaml    string
		wantErr string
	}{
		{"empty file", "", "suite file is empty"},
		{"unknown field", "name: x\npromt: typo\n", "field promt not found"},
		{
			"missing everything",
			"name: \"\"\n",
			"name is required",
		},
		{
			"both prompts",
			"name: x\nmodels: [m:a]\nprompt: a\nprompt_file: b\ncases: [{assert: [{contains: a}]}]\n",
			"cannot both be set",
		},
		{
			"negative samples",
			"name: x\nmodels: [m:a]\nprompt: a\nsamples: -1\ncases: [{assert: [{contains: a}]}]\n",
			"samples must be at least 1",
		},
		{
			"case without assertions",
			"name: x\nmodels: [m:a]\nprompt: a\ncases: [{name: c1}]\n",
			`case "c1": at least one assertion`,
		},
		{
			"assertion with two keys",
			"name: x\nmodels: [m:a]\nprompt: a\ncases: [{assert: [{contains: a, regex: b}]}]\n",
			"exactly one key",
		},
		{
			"duplicate case names",
			"name: x\nmodels: [m:a]\nprompt: a\ncases: [{name: c, assert: [{contains: a}]}, {name: c, assert: [{contains: a}]}]\n",
			`case name "c" is used more than once`,
		},
		{
			"case name clashes with a default name",
			"name: x\nmodels: [m:a]\nprompt: a\ncases: [{name: case-2, assert: [{contains: a}]}, {assert: [{contains: a}]}]\n",
			`case name "case-2" is used more than once`,
		},
		{
			"duplicate models",
			"name: x\nmodels: [m:a, m:b, m:a]\nprompt: a\ncases: [{assert: [{contains: a}]}]\n",
			`model "m:a" is listed more than once`,
		},
		{
			"second document",
			"name: x\nmodels: [m:a]\nprompt: a\ncases: [{assert: [{contains: a}]}]\n---\nname: y\n",
			`more after a "---" line`,
		},
		{
			"second document after an empty one",
			"name: x\nmodels: [m:a]\nprompt: a\ncases: [{assert: [{contains: a}]}]\n---\n---\nname: y\n",
			`more after a "---" line`,
		},
		{
			"null var",
			"name: x\nmodels: [m:a]\nprompt: \"{{.q}}\"\ncases: [{name: c, vars: {q: }, assert: [{contains: a}]}]\n",
			`case "c": var q has no value; write "" for an empty one`,
		},
		{
			"null nested var",
			"name: x\nmodels: [m:a]\nprompt: \"{{.user.name}}\"\ncases: [{name: c, vars: {user: {name: }}, assert: [{contains: a}]}]\n",
			`case "c": var user.name has no value`,
		},
		{
			"null var in a map with a key that isn't a string",
			"name: x\nmodels: [m:a]\nprompt: \"{{.a.b}}\"\ncases: [{name: c, vars: {a: {1: x, b: ~}}, assert: [{contains: a}]}]\n",
			`case "c": var a.b has no value`,
		},
		{
			"null var in a list",
			"name: x\nmodels: [m:a]\nprompt: \"{{range .items}}{{.}}{{end}}\"\ncases: [{name: c, vars: {items: [a, null]}, assert: [{contains: a}]}]\n",
			`case "c": var items[1] has no value`,
		},
		{
			"bad template",
			"name: x\nmodels: [m:a]\nprompt: \"{{.oops\"\ncases: [{assert: [{contains: a}]}]\n",
			"parsing prompt template",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse(strings.NewReader(tt.yaml), "test.yaml")
			if err == nil {
				t.Fatal("Parse succeeded, want error")
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("error = %q, want it to contain %q", err, tt.wantErr)
			}
		})
	}
}

// Empty documents, such as a "---" at the end of the file, are harmless,
// and an empty string is a value.
func TestParseAllowsEmptyDocumentAndEmptyVar(t *testing.T) {
	src := "name: x\nmodels: [m:a]\nprompt: \"[{{.q}}]\"\ncases: [{vars: {q: \"\"}, assert: [{contains: a}]}]\n---\n# nothing here\n"
	s, err := Parse(strings.NewReader(src), "test.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := s.Render(s.Cases[0]); err != nil || got != "[]" {
		t.Errorf("Render = %q, %v; want []", got, err)
	}
}

func TestRenderMissingVar(t *testing.T) {
	s, err := Parse(strings.NewReader(validSuite), "test.yaml")
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.Render(Case{Name: "c", Vars: map[string]any{"other": 1}})
	if err == nil || !strings.Contains(err.Error(), "question") {
		t.Errorf("Render error = %v, want missing key error mentioning question", err)
	}
}

func TestLoadPromptFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "p.txt"), []byte("Hello {{.who}}"), 0o644); err != nil {
		t.Fatal(err)
	}
	suitePath := filepath.Join(dir, "s.yaml")
	src := "name: x\nmodels: [m:a]\nprompt_file: p.txt\ncases: [{vars: {who: Go}, assert: [{contains: Go}]}]\n"
	if err := os.WriteFile(suitePath, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}

	s, err := Load(suitePath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	got, err := s.Render(s.Cases[0])
	if err != nil {
		t.Fatal(err)
	}
	if got != "Hello Go" {
		t.Errorf("Render = %q, want %q", got, "Hello Go")
	}

	// An absolute prompt_file is used as it is, not joined to the suite's folder.
	elsewhere := t.TempDir()
	if err := os.WriteFile(suitePath, []byte(strings.Replace(src, "p.txt", filepath.Join(dir, "p.txt"), 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	moved := filepath.Join(elsewhere, "s.yaml")
	if err := os.Rename(suitePath, moved); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(moved); err != nil {
		t.Errorf("Load with an absolute prompt_file: %v", err)
	}
}

func TestSampleSeed(t *testing.T) {
	tests := []struct {
		name    string
		options string
		want    []int64 // seeds for samples 1..3; nil means no seed
	}{
		{"no seed", "{temperature: 0.7}", nil},
		{"int seed", "{seed: 7}", []int64{7, 8, 9}},
		{"zero seed", "{seed: 0}", []int64{0, 1, 2}},
		{"largest seeds", "{seed: 4294967293}", []int64{4294967293, 4294967294, 4294967295}},
		{"whole float seed", "{seed: 42.0}", []int64{42, 43, 44}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			src := "name: x\nmodels: [m:a]\nprompt: p\nsamples: 3\noptions: " + tt.options + "\ncases: [{assert: [{contains: a}]}]\n"
			s, err := Parse(strings.NewReader(src), "test.yaml")
			if err != nil {
				t.Fatal(err)
			}
			for n := 1; n <= 3; n++ {
				got, ok := s.SampleSeed(n)
				if tt.want == nil {
					if ok {
						t.Errorf("SampleSeed(%d) = %d, want no seed", n, got)
					}
					continue
				}
				if !ok || got != tt.want[n-1] {
					t.Errorf("SampleSeed(%d) = %d, %v; want %d", n, got, ok, tt.want[n-1])
				}
			}
		})
	}
}

func TestOptionsValidation(t *testing.T) {
	tests := []struct {
		options, wantErr string
	}{
		{"{seed: 4.5}", "options.seed must be a whole number, got 4.5"},
		{`{seed: "abc"}`, "options.seed must be a whole number"},
		{`{temperature: hot}`, "options.temperature must be a number"},
		// -1 means "random seed" to Ollama, so the run couldn't be reproduced.
		{"{seed: -1}", "options.seed must be 0 or more, got -1"},
		// Models use 32-bit seeds; larger ones would repeat smaller ones.
		{"{seed: 4294967294}", "samples would use seeds 4294967294 to 4294967296"},
		// One limit under two names: which one applies would depend on the provider.
		{"{max_tokens: 10, num_predict: 20}", "options.max_tokens and options.num_predict set the same token limit"},
		{"{max_tokens: 10, max_completion_tokens: 10}", "options.max_tokens and options.max_completion_tokens set the same token limit"},
		{"{max_completion_tokens: 10, num_predict: 10}", "options.max_completion_tokens and options.num_predict set the same token limit"},
		{"{stop: 5}", "options.stop must be a string or a list of strings, got 5"},
		{"{stop: [a, 1]}", "options.stop must be a string or a list of strings"},
	}
	for _, tt := range tests {
		t.Run(tt.options, func(t *testing.T) {
			src := "name: x\nmodels: [m:a]\nprompt: p\nsamples: 3\noptions: " + tt.options + "\ncases: [{assert: [{contains: a}]}]\n"
			_, err := Parse(strings.NewReader(src), "test.yaml")
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("error = %v, want it to contain %q", err, tt.wantErr)
			}
		})
	}
}

func TestOptionsValid(t *testing.T) {
	for _, options := range []string{
		"{max_tokens: 10}",
		"{max_completion_tokens: 10}",
		"{num_predict: 10, num_ctx: 4096, top_k: 20}", // Ollama's own names, as before
		`{stop: "\n"}`,
		"{stop: [END, STOP]}",
	} {
		src := "name: x\nmodels: [m:a]\nprompt: p\noptions: " + options + "\ncases: [{assert: [{contains: a}]}]\n"
		if _, err := Parse(strings.NewReader(src), "test.yaml"); err != nil {
			t.Errorf("%s: %v", options, err)
		}
	}
}

func TestWarnings(t *testing.T) {
	tests := []struct {
		name     string
		models   string
		samples  int
		options  string
		wantWarn bool
	}{
		{"greedy decoding with samples", "[m:a]", 3, "{temperature: 0}", true},
		{"greedy decoding with samples (float)", "[m:a]", 3, "{temperature: 0.0}", true},
		{"greedy decoding single sample", "[m:a]", 1, "{temperature: 0}", false},
		{"sampling temperature", "[m:a]", 3, "{temperature: 0.7}", false},
		{"no temperature, samples", "[m:a]", 3, "{}", true},
		{"no temperature, several models", "[m:a, m:b]", 1, "{}", true},
		{"no temperature, one answer", "[m:a]", 1, "{}", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			src := fmt.Sprintf("name: x\nmodels: %s\nprompt: p\nsamples: %d\noptions: %s\ncases: [{assert: [{contains: a}]}]\n", tt.models, tt.samples, tt.options)
			s, err := Parse(strings.NewReader(src), "test.yaml")
			if err != nil {
				t.Fatal(err)
			}
			if got := len(s.Warnings()) > 0; got != tt.wantWarn {
				t.Errorf("warnings = %v, want warning: %v", s.Warnings(), tt.wantWarn)
			}
		})
	}
}

func TestLimits(t *testing.T) {
	src := "name: x\nmodels: [m:a]\nprompt: p\ncases: [{assert: [{contains: a}]}]\n"
	s, err := Parse(strings.NewReader(src+"min_pass_rate: 80%\nmax_latency_increase: 12.5 %\n"), "test.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if *s.MinPassRate != 0.8 || *s.MaxLatencyIncrease != 0.125 || s.MinPassRate.String() != "80%" {
		t.Errorf("limits = %v, %v", *s.MinPassRate, *s.MaxLatencyIncrease)
	}
	for in, want := range map[string]string{"55%": "55%", "12.5%": "12.5%", "0.1%": "0.1%", "100%": "100%", "33.3333%": "33.3333%"} {
		s, err := Parse(strings.NewReader(src+"min_pass_rate: "+in+"\n"), "test.yaml")
		if err != nil {
			t.Fatal(err)
		}
		if got := s.MinPassRate.String(); got != want {
			t.Errorf("min_pass_rate %s shows as %s, want %s", in, got, want)
		}
	}

	for limits, wantErr := range map[string]string{
		"min_pass_rate: 0.8":         `want a percentage like "80%", got "0.8"`,
		"min_pass_rate: lots%":       `got "lots%"`,
		"min_pass_rate: [80%]":       "want a percentage",
		"min_pass_rate: 120%":        "min_pass_rate must be between 0% and 100%, got 120%",
		"max_latency_increase: -10%": "max_latency_increase must be 0% or more, got -10%",
	} {
		if _, err := Parse(strings.NewReader(src+limits+"\n"), "test.yaml"); err == nil || !strings.Contains(err.Error(), wantErr) {
			t.Errorf("%s: error = %v, want it to contain %q", limits, err, wantErr)
		}
	}
}

// A check's canonical form ignores how it is written, so reformatting a
// suite doesn't look like a change to its checks.
func TestAssertCanonical(t *testing.T) {
	parse := func(asserts string) []string {
		t.Helper()
		s, err := Parse(strings.NewReader("name: x\nmodels: [m:a]\nprompt: p\ncases:\n  - assert:\n"+asserts), "test.yaml")
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, a := range s.Cases[0].Assert {
			out = append(out, a.Canonical())
		}
		return out
	}
	a := parse("      - contains: \"30 days\"\n      - max_length: 500\n")
	b := parse("      # a comment\n      - contains: 30 days   # and another\n\n      - max_length: 0x1F4\n")
	if fmt.Sprint(a) != fmt.Sprint(b) || a[0] != `contains: "30 days"` {
		t.Errorf("canonical forms differ:\n%q\n%q", a, b)
	}
	if c := parse("      - contains: \"14 days\"\n      - max_length: 500\n"); c[0] == a[0] {
		t.Error("a changed check has the same canonical form")
	}
}

// A percentage is the float nearest to the fraction it writes, so 99.9% is
// exactly what 999 of 1000 is, not one step above it.
func TestPercentIsExact(t *testing.T) {
	src := "name: x\nmodels: [m:a]\nprompt: p\ncases: [{assert: [{contains: a}]}]\nmin_pass_rate: "
	for i := 1; i < 1000; i++ {
		limit := fmt.Sprintf("%d.%d%%", i/10, i%10)
		s, err := Parse(strings.NewReader(src+limit+"\n"), "test.yaml")
		if err != nil {
			t.Fatal(err)
		}
		if got, want := float64(*s.MinPassRate), float64(i)/1000; got != want {
			t.Errorf("%s = %v, want %v", limit, got, want)
		}
	}
	// Written with an exponent, a percentage is still read.
	s, err := Parse(strings.NewReader(src+"5e1%\n"), "test.yaml")
	if err != nil || *s.MinPassRate != 0.5 {
		t.Errorf("5e1%% = %v, %v; want 0.5", s, err)
	}
}
