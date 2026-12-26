package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/blashkar/evalwright/internal/provider"
	"github.com/blashkar/evalwright/internal/suite"
)

func mustParse(t *testing.T, src string) *suite.Suite {
	t.Helper()
	s, err := suite.Parse(strings.NewReader(src), "test.yaml")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	return s
}

const twoModelSuite = `
name: capitals
models: [mock:good, mock:bad]
prompt: "Capital of {{.country}}?"
samples: 2
cases:
  - name: france
    vars: { country: France }
    assert:
      - equals: Paris
`

// capitals answers correctly for model "good" and wrongly for anything else.
func capitals(req provider.Request) (string, error) {
	if req.Model == "good" {
		return "Paris", nil
	}
	return "Lyon", nil
}

func TestRun(t *testing.T) {
	r := Runner{Providers: provider.Registry{"mock": &provider.Mock{Reply: capitals}}}
	rep, err := r.Run(context.Background(), mustParse(t, twoModelSuite))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	if got := len(rep.Results); got != 4 { // 2 models × 1 case × 2 samples
		t.Fatalf("got %d results, want 4", got)
	}
	if rep.Passed() {
		t.Error("Passed() = true, want false because mock:bad fails")
	}

	sum := rep.Summary()
	if len(sum) != 2 {
		t.Fatalf("got %d model summaries, want 2", len(sum))
	}
	if sum[0].Model != "mock:good" || sum[0].Passed != 2 || sum[0].Total != 2 {
		t.Errorf("summary[0] = %+v, want mock:good 2/2", sum[0])
	}
	if sum[1].Model != "mock:bad" || sum[1].Passed != 0 || sum[1].PassRate() != 0 {
		t.Errorf("summary[1] = %+v, want mock:bad 0/2", sum[1])
	}
	if d := rep.Results[2].Checks[0].Detail; !strings.Contains(d, `"Lyon"`) {
		t.Errorf("failure detail = %q, want it to mention the wrong answer", d)
	}
}

func TestRunProviderErrorFailsCase(t *testing.T) {
	failing := &provider.Mock{Reply: func(provider.Request) (string, error) {
		return "", errors.New("connection refused")
	}}
	r := Runner{Providers: provider.Registry{"mock": failing}}
	rep, err := r.Run(context.Background(), mustParse(t, twoModelSuite))
	if err != nil {
		t.Fatalf("Run: %v (a provider error should fail the case, not the run)", err)
	}
	if res := rep.Results[0]; res.Pass || res.Error != "connection refused" {
		t.Errorf("result = %+v, want failed with provider error", res)
	}
}

func TestRunValidatesBeforeCallingModels(t *testing.T) {
	calls := 0
	m := &provider.Mock{Reply: func(provider.Request) (string, error) {
		calls++
		return "", nil
	}}
	r := Runner{Providers: provider.Registry{"mock": m}}

	s := mustParse(t, `
name: broken
models: [mock:a, ollama:missing]
prompt: hi
cases:
  - assert:
      - regex: "("
      - has_text: typo
`)
	_, err := r.Run(context.Background(), s)
	if err == nil {
		t.Fatal("Run succeeded, want error")
	}
	for _, want := range []string{`unknown provider "ollama"`, "regex", `unknown assertion "has_text"`} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
	if calls != 0 {
		t.Errorf("model was called %d times before validation failed, want 0", calls)
	}
}

func TestRunCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	m := &provider.Mock{Reply: func(provider.Request) (string, error) {
		calls++
		if calls == 2 {
			cancel() // simulate Ctrl-C cutting the second request short
			return "", context.Canceled
		}
		return "Paris", nil
	}}
	r := Runner{Providers: provider.Registry{"mock": m}}

	rep, err := r.Run(ctx, mustParse(t, twoModelSuite))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Run error = %v, want context.Canceled", err)
	}
	// The cut-short request says nothing about the model, so it is dropped.
	if rep == nil || len(rep.Results) != 1 || rep.Results[0].Error != "" {
		t.Fatalf("want only the 1 finished result, got %+v", rep)
	}
	if !rep.Interrupted || rep.Passed() {
		t.Errorf("Interrupted = %v, Passed = %v; want an interrupted run that doesn't pass", rep.Interrupted, rep.Passed())
	}
}

func TestRunCancelledKeepsAnswerThatFinished(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	m := &provider.Mock{Reply: func(provider.Request) (string, error) {
		calls++
		if calls == 2 {
			cancel() // Ctrl-C arrives, but this answer is already complete
		}
		return "Paris", nil
	}}
	r := Runner{Providers: provider.Registry{"mock": m}}

	rep, err := r.Run(ctx, mustParse(t, twoModelSuite))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Run error = %v, want context.Canceled", err)
	}
	if rep == nil || len(rep.Results) != 2 || !rep.Results[1].Pass {
		t.Fatalf("want both finished answers kept, got %+v", rep)
	}
	if !rep.Interrupted {
		t.Error("Interrupted = false, want true")
	}
}

func TestRunParallelKeepsOrderAndLimit(t *testing.T) {
	const parallel = 3
	var mu sync.Mutex
	inFlight, maxInFlight := 0, 0

	m := &provider.Mock{Reply: func(req provider.Request) (string, error) {
		mu.Lock()
		inFlight++
		maxInFlight = max(maxInFlight, inFlight)
		mu.Unlock()

		// Earlier cases take longer, so they finish last.
		n, _ := strconv.Atoi(req.Prompt)
		time.Sleep(time.Duration(10-n) * 10 * time.Millisecond)

		mu.Lock()
		inFlight--
		mu.Unlock()
		return req.Prompt, nil
	}}

	var src strings.Builder
	src.WriteString("name: order\nmodels: [mock:a]\nprompt: \"{{.n}}\"\ncases:\n")
	for i := range 8 {
		fmt.Fprintf(&src, "  - {name: c%d, vars: {n: %d}, assert: [{equals: \"%d\"}]}\n", i, i, i)
	}

	var reported []string
	r := Runner{
		Providers: provider.Registry{"mock": m},
		Parallel:  parallel,
		OnResult:  func(res Result) { reported = append(reported, res.Case) },
	}
	rep, err := r.Run(context.Background(), mustParse(t, src.String()))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	if maxInFlight > parallel {
		t.Errorf("%d requests ran at once, limit is %d", maxInFlight, parallel)
	}
	if maxInFlight < 2 {
		t.Errorf("requests never overlapped (max in flight %d); runner is not concurrent", maxInFlight)
	}
	for i, res := range rep.Results {
		if want := fmt.Sprintf("c%d", i); res.Case != want || !res.Pass {
			t.Errorf("result %d = %s (pass %v), want %s passing; results must stay in suite order", i, res.Case, res.Pass, want)
		}
	}
	if len(reported) != 8 {
		t.Errorf("OnResult called %d times, want 8", len(reported))
	}
}

func TestRunPassesOptionsAndSystem(t *testing.T) {
	var got provider.Request
	m := &provider.Mock{Reply: func(req provider.Request) (string, error) {
		got = req
		return "ok", nil
	}}
	s := mustParse(t, `
name: opts
models: [mock:m1]
options: {temperature: 0, seed: 42}
system: Be brief.
prompt: hi
cases: [{assert: [{equals: ok}]}]
`)
	r := Runner{Providers: provider.Registry{"mock": m}}
	if _, err := r.Run(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	if got.Model != "m1" || got.System != "Be brief." || got.Options["seed"] != int64(42) {
		t.Errorf("request = %+v", got)
	}
}

// lifecycleProvider records Prepare and Warm calls and can fail them.
type lifecycleProvider struct {
	provider.Mock
	events      []string
	missing     string // model Prepare reports as missing
	cannotLoad  string // model Warm fails to load
	slowLoad    bool   // Warm blocks until ctx is done
	warmOptions map[string]any
	generations int
}

func (p *lifecycleProvider) Prepare(_ context.Context, model string, _ map[string]any) (provider.ModelInfo, error) {
	p.events = append(p.events, "prepare "+model)
	if model == p.missing {
		return provider.ModelInfo{}, errors.New("not installed")
	}
	return provider.ModelInfo{Digest: "digest-of-" + model, Defaults: map[string]any{"temperature": 1.0, "top_k": 64.0, "num_ctx": 2048.0}}, nil
}

func (p *lifecycleProvider) Warm(ctx context.Context, model string, options map[string]any) (provider.LoadInfo, error) {
	p.events = append(p.events, "warm "+model)
	p.warmOptions = options
	if model == p.cannotLoad {
		return provider.LoadInfo{}, errors.New("out of memory")
	}
	if p.slowLoad {
		<-ctx.Done()
		return provider.LoadInfo{}, ctx.Err()
	}
	return provider.LoadInfo{Processor: "100% GPU", ContextLength: 4096}, nil
}

func (p *lifecycleProvider) Generate(ctx context.Context, req provider.Request) (provider.Response, error) {
	p.generations++
	resp, err := p.Mock.Generate(ctx, req)
	resp.Metrics = provider.Metrics{OutputTokens: 7}
	return resp, err
}

func TestRunPreparesAllModelsFirstThenWarmsEach(t *testing.T) {
	p := &lifecycleProvider{}
	var started []string
	r := Runner{Providers: provider.Registry{"x": p}, OnModel: func(m string) { started = append(started, m) }}

	s := mustParse(t, "name: s\nmodels: [x:a, x:b]\nprompt: hi\ncases: [{assert: [{contains: hi}]}]\n")
	rep, err := r.Run(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	// Each model's build is recorded, so results can be traced to it.
	if len(rep.Models) != 2 || rep.Models[0].Model != "x:a" || rep.Models[1].Digest != "digest-of-b" {
		t.Errorf("Models = %+v", rep.Models)
	}
	// So is how each was loaded, and the parallelism, since both can change
	// the answers a seed gives.
	if len(rep.Loads) != 2 || rep.Loads[1].Processor != "100% GPU" || rep.Loads[1].ContextLength != 4096 {
		t.Errorf("Loads = %+v", rep.Loads)
	}
	if rep.Parallel != 1 {
		t.Errorf("Parallel = %d, want 1", rep.Parallel)
	}
	want := []string{"prepare a", "prepare b", "warm a", "warm b"}
	if !slices.Equal(p.events, want) {
		t.Errorf("events = %v, want %v", p.events, want)
	}
	if !slices.Equal(started, []string{"x:a", "x:b"}) {
		t.Errorf("OnModel calls = %v", started)
	}
}

func TestRunRecordsSampling(t *testing.T) {
	r := Runner{Providers: provider.Registry{"x": &lifecycleProvider{}}}
	s := mustParse(t, "name: s\nmodels: [x:a]\noptions: {temperature: 0.7, seed: 1}\nprompt: hi\ncases: [{assert: [{contains: hi}]}]\n")
	rep, err := r.Run(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	// The suite's temperature wins over the model's; top_k is the model's
	// own. Options that aren't about sampling, like seed and num_ctx, are
	// recorded elsewhere.
	want := map[string]Setting{"temperature": {Value: 0.7, From: "suite"}, "top_k": {Value: 64.0, From: "model"}}
	if got := rep.Models[0].Sampling; !reflect.DeepEqual(got, want) {
		t.Errorf("Sampling = %v, want %v", got, want)
	}
}

// retrying takes as many attempts per request as its model's name says,
// and fails after them if the prompt is "fail".
type retrying struct{}

func (retrying) Generate(_ context.Context, req provider.Request) (provider.Response, error) {
	n, _ := strconv.Atoi(req.Model)
	if req.Prompt == "fail" {
		return provider.Response{Attempts: n}, errors.New("gave up")
	}
	return provider.Response{Text: req.Prompt, Attempts: n}, nil
}

func TestRunRecordsAttempts(t *testing.T) {
	r := Runner{Providers: provider.Registry{"r": retrying{}}}
	s := mustParse(t, "name: s\nmodels: [r:1, r:3]\nprompt: \"{{.q}}\"\ncases:\n"+
		"  - {vars: {q: hi}, assert: [{contains: hi}]}\n  - {vars: {q: fail}, assert: [{contains: hi}]}\n")
	rep, err := r.Run(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	// Results are per model, then per case; a failed request keeps its count.
	for i, want := range []int{0, 0, 3, 3} {
		if got := rep.Results[i].Attempts; got != want {
			t.Errorf("result %d: Attempts = %d, want %d", i, got, want)
		}
	}
	if sum := rep.Summary(); sum[0].Retried != 0 || sum[1].Retried != 2 {
		t.Errorf("Retried = %d, %d; want 0, 2", sum[0].Retried, sum[1].Retried)
	}
	// The JSON mentions attempts only where there was more than one.
	for i, want := range []bool{false, false, true, true} {
		b, err := json.Marshal(rep.Results[i])
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(string(b), `"attempts":3`); got != want || !want && strings.Contains(string(b), "attempts") {
			t.Errorf("result %d JSON = %s, want attempts: %v", i, b, want)
		}
	}
}

// serving reports which model answered: model-a for the first sample,
// model-b for the rest, as an endpoint that routes requests might.
type serving struct{ provider.Mock }

func (serving) Prepare(context.Context, string, map[string]any) (provider.ModelInfo, error) {
	return provider.ModelInfo{}, nil
}

func (p *serving) Generate(ctx context.Context, req provider.Request) (provider.Response, error) {
	resp, err := p.Mock.Generate(ctx, req)
	resp.ServedModel, resp.Backend = "model-b", "fp-1"
	if req.Options["seed"] == int64(7) {
		resp.ServedModel = "model-a"
	}
	return resp, err
}

func TestRunRecordsServedModels(t *testing.T) {
	r := Runner{Providers: provider.Registry{"s": &serving{}, "mock": &provider.Mock{}}}
	s := mustParse(t, "name: s\nmodels: [s:x, mock:y]\noptions: {seed: 7}\nsamples: 3\nprompt: hi\ncases: [{assert: [{contains: hi}]}]\n")
	rep, err := r.Run(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	if got := rep.Results[0]; got.ServedModel != "model-a" || got.Backend != "fp-1" {
		t.Errorf("result = %+v, want the served model and backend", got)
	}
	m := rep.Models[0]
	if !slices.Equal(m.ServedModels, []string{"model-a", "model-b"}) || !slices.Equal(m.Backends, []string{"fp-1"}) {
		t.Errorf("model info = %+v, want both served models and the backend, sorted", m)
	}
	// They are the server's word, not a digest or an engine version.
	if m.Digest != "" || m.Engine != "" {
		t.Errorf("Digest = %q, Engine = %q; want both empty", m.Digest, m.Engine)
	}

	// A provider that reports neither leaves them out of the JSON.
	b, err := json.Marshal(rep.Results[len(rep.Results)-1])
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "served_model") || strings.Contains(string(b), "backend") {
		t.Errorf("JSON = %s, want no served_model or backend", b)
	}
}

// checking is a provider that can't send top_k.
type checking struct {
	provider.Mock
	checks, prepares int
}

func (p *checking) Check(options map[string]any) error {
	p.checks++
	if _, ok := options["top_k"]; ok {
		return errors.New("options.top_k: can't be sent")
	}
	return nil
}

func (p *checking) Prepare(context.Context, string, map[string]any) (provider.ModelInfo, error) {
	p.prepares++
	return provider.ModelInfo{}, nil
}

// A provider's Check runs once for all its models, when the suite is
// checked, and a failure stops the run before any model is prepared.
func TestCheckAsksProvidersOnce(t *testing.T) {
	p := &checking{}
	r := Runner{Providers: provider.Registry{"c": p, "mock": &provider.Mock{}}}
	ok := mustParse(t, "name: s\nmodels: [c:a, c:b, mock:x]\nprompt: hi\ncases: [{assert: [{contains: hi}]}]\n")
	if err := r.Check(ok); err != nil || p.checks != 1 {
		t.Errorf("Check = %v after %d checks, want nil after 1", err, p.checks)
	}

	bad := mustParse(t, "name: s\nmodels: [c:a, c:b]\noptions: {top_k: 20}\nprompt: hi\ncases: [{assert: [{contains: hi}]}]\n")
	if err := r.Check(bad); err == nil || !strings.Contains(err.Error(), `model "c:a": options.top_k: can't be sent`) {
		t.Errorf("Check error = %v", err)
	}
	if _, err := r.Run(context.Background(), bad); err == nil || p.prepares != 0 {
		t.Errorf("Run error = %v after %d prepares, want an error before any", err, p.prepares)
	}
}

func TestRunMissingModelFailsBeforeAnyCase(t *testing.T) {
	p := &lifecycleProvider{missing: "b"}
	r := Runner{Providers: provider.Registry{"x": p}}
	s := mustParse(t, "name: s\nmodels: [x:a, x:b]\nprompt: hi\ncases: [{assert: [{contains: hi}]}]\n")

	_, err := r.Run(context.Background(), s)
	if err == nil || !strings.Contains(err.Error(), `model "x:b": not installed`) {
		t.Fatalf("error = %v, want missing model error", err)
	}
	if p.generations != 0 {
		t.Errorf("%d cases ran before the missing model was reported", p.generations)
	}
}

func TestRunModelThatCannotLoadFailsOnlyItsCases(t *testing.T) {
	p := &lifecycleProvider{cannotLoad: "a"}
	r := Runner{Providers: provider.Registry{"x": p}}
	s := mustParse(t, "name: s\nmodels: [x:a, x:b]\nprompt: hi\nsamples: 2\ncases: [{assert: [{contains: hi}]}]\n")

	rep, err := r.Run(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	sum := rep.Summary()
	if sum[0].Passed != 0 || sum[0].Total != 2 || sum[1].Passed != 2 {
		t.Errorf("summary = %+v, want x:a 0/2 and x:b 2/2", sum)
	}
	if e := rep.Results[0].Error; e != "loading model: out of memory" {
		t.Errorf("error = %q", e)
	}
}

func TestRunWarmsWithSuiteOptions(t *testing.T) {
	p := &lifecycleProvider{}
	r := Runner{Providers: provider.Registry{"x": p}}
	s := mustParse(t, "name: s\nmodels: [x:a]\noptions: {num_ctx: 8192}\nprompt: hi\ncases: [{assert: [{contains: hi}]}]\n")
	if _, err := r.Run(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	if p.warmOptions["num_ctx"] != 8192 {
		t.Errorf("Warm options = %v, want the suite's num_ctx", p.warmOptions)
	}
}

func TestRunLoadTimeoutFailsOnlyThatModel(t *testing.T) {
	p := &lifecycleProvider{slowLoad: true}
	r := Runner{Providers: provider.Registry{"x": p}, CaseTimeout: 10 * time.Millisecond}
	s := mustParse(t, "name: s\nmodels: [x:a]\nprompt: hi\ncases: [{assert: [{contains: hi}]}]\n")

	rep, err := r.Run(context.Background(), s)
	if err != nil {
		t.Fatalf("Run: %v (a load timeout should fail the model's cases, not the run)", err)
	}
	if e := rep.Results[0].Error; e != "loading model: timed out after 10ms" {
		t.Errorf("error = %q", e)
	}
	if p.generations != 0 {
		t.Errorf("%d cases were sent to a model that never loaded", p.generations)
	}
}

func TestRunCaseTimeout(t *testing.T) {
	slow := &provider.Mock{Reply: func(provider.Request) (string, error) {
		time.Sleep(50 * time.Millisecond)
		return "late", nil
	}}
	// Mock only checks ctx before replying, so wrap it to honor the deadline mid-request.
	r := Runner{Providers: provider.Registry{"mock": ctxAware{slow}}, CaseTimeout: 10 * time.Millisecond}
	s := mustParse(t, "name: s\nmodels: [mock:a]\nprompt: hi\ncases: [{assert: [{contains: late}]}]\n")

	rep, err := r.Run(context.Background(), s)
	if err != nil {
		t.Fatalf("Run: %v (a timeout should fail the case, not the run)", err)
	}
	if res := rep.Results[0]; res.Pass || res.Error != "timed out after 10ms" {
		t.Errorf("result = %+v, want timeout error", res)
	}
}

// ctxAware runs a provider in the background and returns as soon as ctx is done,
// the way a real streaming provider does.
type ctxAware struct{ p provider.Provider }

func (c ctxAware) Generate(ctx context.Context, req provider.Request) (provider.Response, error) {
	type out struct {
		resp provider.Response
		err  error
	}
	ch := make(chan out, 1)
	go func() {
		resp, err := c.p.Generate(context.WithoutCancel(ctx), req)
		ch <- out{resp, err}
	}()
	select {
	case o := <-ch:
		return o.resp, o.err
	case <-ctx.Done():
		return provider.Response{}, ctx.Err()
	}
}

func TestRunDerivesSeedPerSample(t *testing.T) {
	var mu sync.Mutex
	seen := map[int]any{} // sample prompt index -> seed sent
	m := &provider.Mock{Reply: func(req provider.Request) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		seen[len(seen)] = req.Options["seed"]
		return "ok", nil
	}}
	s := mustParse(t, `
name: seeds
models: [mock:a]
options: {temperature: 0.7, seed: 7}
samples: 3
prompt: hi
cases: [{assert: [{equals: ok}]}]
`)
	r := Runner{Providers: provider.Registry{"mock": m}, Parallel: 3}
	rep, err := r.Run(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}

	for i, res := range rep.Results {
		if want := int64(7 + i); res.Seed == nil || *res.Seed != want {
			t.Errorf("sample %d recorded seed %v, want %d", res.Sample, res.Seed, want)
		}
	}
	var sent []int64
	for _, v := range seen {
		sent = append(sent, v.(int64))
	}
	slices.Sort(sent)
	if !slices.Equal(sent, []int64{7, 8, 9}) {
		t.Errorf("seeds sent to the model = %v, want [7 8 9]", sent)
	}
	if s.Options["seed"] != 7 {
		t.Errorf("suite options were modified: seed = %v", s.Options["seed"])
	}
}

func TestRunWithoutSeedSendsNone(t *testing.T) {
	var got provider.Request
	m := &provider.Mock{Reply: func(req provider.Request) (string, error) {
		got = req
		return "ok", nil
	}}
	s := mustParse(t, "name: s\nmodels: [mock:a]\noptions: {temperature: 0.7}\nprompt: hi\ncases: [{assert: [{equals: ok}]}]\n")
	rep, err := (&Runner{Providers: provider.Registry{"mock": m}}).Run(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got.Options["seed"]; ok || rep.Results[0].Seed != nil {
		t.Errorf("a seed was invented: options %v, recorded %v", got.Options, rep.Results[0].Seed)
	}
}

func TestSummaryTimingsIgnoreErrors(t *testing.T) {
	rep := &Report{Results: []Result{
		{Model: "m", Latency: 100 * time.Millisecond, Pass: true},
		{Model: "m", Latency: 300 * time.Millisecond},
		{Model: "m", Error: "timed out after 1s"}, // no answer, so no latency
		{Model: "down", Error: "connection refused"},
	}}
	sum := rep.Summary()
	if m := sum[0]; m.LatencyP50 != 100*time.Millisecond || m.LatencyP95 != 300*time.Millisecond || m.Errors != 1 || m.Total != 3 || m.Answered() != 2 {
		t.Errorf("summary = %+v, want p50 100ms and p95 300ms over the 2 answered requests, and 1 error", m)
	}
	if d := sum[1]; d.LatencyP50 != 0 || d.Errors != 1 || d.Answered() != 0 {
		t.Errorf("summary for a model with no answers = %+v", d)
	}
}

func TestSummarySpeedMetrics(t *testing.T) {
	ms := time.Millisecond
	rep := &Report{
		Loads: []ModelLoad{{Model: "m", Time: 2 * time.Second}},
		Results: []Result{
			{Model: "m", Metrics: provider.Metrics{TimeToFirstToken: 30 * ms, OutputTokens: 10, GenerationDuration: 100 * ms}},
			{Model: "m", Metrics: provider.Metrics{TimeToFirstToken: 10 * ms, OutputTokens: 90, GenerationDuration: 900 * ms}},
			{Model: "m", Metrics: provider.Metrics{TimeToFirstToken: 20 * ms, OutputTokens: 40, GenerationDuration: 200 * ms}},
			{Model: "m", Error: "timed out", Metrics: provider.Metrics{OutputTokens: 999, GenerationDuration: ms}},
			{Model: "mock"}, // a provider that reports no metrics
		},
	}
	sum := rep.Summary()
	m := sum[0]
	if m.FirstTokenP50 != 20*ms || m.OutputTokensP50 != 40 {
		t.Errorf("FirstTokenP50 = %s, OutputTokensP50 = %d; want 20ms and 40", m.FirstTokenP50, m.OutputTokensP50)
	}
	// 140 tokens in 1.2s overall. Averaging the per-request rates (100, 100
	// and 200 tokens/s) would let the short answer count as much as the long one.
	if math.Abs(m.TokensPerSecond-140/1.2) > 0.01 {
		t.Errorf("TokensPerSecond = %v, want %v", m.TokensPerSecond, 140/1.2)
	}
	if !m.Loaded || m.Load != 2*time.Second {
		t.Errorf("Load = %s, %v; want 2s", m.Load, m.Loaded)
	}
	if u := sum[1]; u.FirstTokenP50 != 0 || u.OutputTokensP50 != 0 || u.TokensPerSecond != 0 || u.Loaded {
		t.Errorf("unmeasured metrics should stay zero: %+v", u)
	}
}

// truncating answers every request with a cut-off answer.
type truncating struct{}

func (truncating) Generate(context.Context, provider.Request) (provider.Response, error) {
	return provider.Response{Text: "The three reasons are: first,", Truncated: true}, nil
}

func TestRunRecordsTruncatedAnswers(t *testing.T) {
	r := Runner{Providers: provider.Registry{"cut": truncating{}, "mock": &provider.Mock{}}}
	s := mustParse(t, "name: s\nmodels: [cut:a, mock:b]\nprompt: hi\ncases: [{assert: [{contains: third}]}]\n")
	rep, err := r.Run(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Results[0].Truncated || rep.Results[1].Truncated {
		t.Errorf("Truncated = %v, %v; want only the cut-off answer marked", rep.Results[0].Truncated, rep.Results[1].Truncated)
	}
	// Truncation is recorded, not judged: the checks alone decide.
	if rep.Results[0].Pass {
		t.Error("a truncated answer that fails its check passed")
	}
	if sum := rep.Summary(); sum[0].Truncated != 1 || sum[1].Truncated != 0 {
		t.Errorf("summary Truncated = %d, %d; want 1, 0", sum[0].Truncated, sum[1].Truncated)
	}
}

func TestCaseSummaries(t *testing.T) {
	rep := &Report{Results: []Result{
		{Case: "a", Model: "x", Pass: true},
		{Case: "a", Model: "x"},
		{Case: "b", Model: "x", Pass: true},
		{Case: "a", Model: "y", Pass: true},
	}}
	got := rep.CaseSummaries()
	if len(got) != 2 || got[0].Case != "a" || got[1].Case != "b" {
		t.Fatalf("cases = %+v, want a then b", got)
	}
	if got[0].Passed["x"] != 1 || got[0].Total["x"] != 2 || got[0].Passed["y"] != 1 || got[0].Total["y"] != 1 {
		t.Errorf("case a = %+v", got[0])
	}
	if got[1].Total["y"] != 0 {
		t.Errorf("case b has no results for y, got %+v", got[1])
	}
}

func TestRunRecordsMetricsAndLoadTime(t *testing.T) {
	p := &lifecycleProvider{}
	r := Runner{Providers: provider.Registry{"x": p, "mock": &provider.Mock{}}}
	s := mustParse(t, "name: s\nmodels: [x:a, mock:b]\nprompt: hi\ncases: [{assert: [{contains: hi}]}]\n")
	rep, err := r.Run(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	// Only providers that load models have a load time to report.
	if len(rep.Loads) != 1 || rep.Loads[0].Model != "x:a" {
		t.Errorf("Loads = %+v, want one load, for x:a", rep.Loads)
	}
	if got := rep.Results[0].Metrics; got.OutputTokens != 7 {
		t.Errorf("result metrics = %+v, want the provider's metrics", got)
	}
}

// Fingerprints hash the suite as written, before a provider translates any
// option, so a suite's fingerprints, and the baselines saved with them, stay
// the same when a provider changes how it sends options. The values are
// pinned: a change here would make every saved baseline report "options"
// as changed.
func TestFingerprintsArePinned(t *testing.T) {
	src := `
name: fp
models: [mock:echo]
options: {temperature: 0.7, top_k: 20, num_ctx: 4096, num_predict: 256, seed: 7}
system: Be brief.
prompt: "Capital of {{.country}}?"
cases:
  - {name: france, vars: {country: France}, assert: [{contains: Paris}, {max_length: 100}]}
`
	r := Runner{Providers: provider.Registry{"mock": &provider.Mock{}}}
	rep, err := r.Run(context.Background(), mustParse(t, src))
	if err != nil {
		t.Fatal(err)
	}
	want := Fingerprint{System: "213c22ed7234eb11", Prompt: "221acfeb028204b9", Options: "5fcaf2a99c579a0e", Checks: "511cfaf3af366080"}
	if got := rep.Cases[0].Fingerprint; got != want {
		t.Errorf("fingerprint = %+v, want %+v", got, want)
	}
}

func TestRunRecordsFingerprints(t *testing.T) {
	src := `
name: fp
models: [mock:echo]
system: Be brief.
prompt: "Capital of {{.country}}?"
cases:
  - {name: france, vars: {country: France}, assert: [{contains: Paris}]}
  - {name: spain, vars: {country: Spain}, assert: [{contains: Madrid}]}
`
	r := Runner{Providers: provider.Registry{"mock": &provider.Mock{}}}
	rep, err := r.Run(context.Background(), mustParse(t, src))
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Cases) != 2 || rep.Cases[0].Name != "france" || rep.Cases[1].Name != "spain" {
		t.Fatalf("cases = %+v", rep.Cases)
	}
	if got := rep.Cases[0].Fingerprint.Changes(rep.Cases[1].Fingerprint); !slices.Equal(got, []string{"prompt", "checks"}) {
		t.Errorf("changes between the cases = %v, want prompt and checks", got)
	}

	// The same suite gives the same fingerprints; a new system prompt changes them.
	again, err := r.Run(context.Background(), mustParse(t, strings.Replace(src, "Be brief.", "Be kind.", 1)))
	if err != nil {
		t.Fatal(err)
	}
	if got := again.Cases[0].Fingerprint.Changes(rep.Cases[0].Fingerprint); !slices.Equal(got, []string{"system prompt"}) {
		t.Errorf("changes = %v, want only the system prompt", got)
	}
}

// preparing counts the models it prepares, and fails the one named
// "missing".
type preparing struct {
	provider.Mock
	calls int
}

func (p *preparing) Prepare(_ context.Context, model string, _ map[string]any) (provider.ModelInfo, error) {
	p.calls++
	if model == "missing" {
		return provider.ModelInfo{}, errors.New("not installed")
	}
	return provider.ModelInfo{Digest: "digest-of-" + model}, nil
}

// With a cache, a model is prepared once for each set of options, however
// many suites use it, and a failure is remembered too. Without one, Run
// prepares every time.
func TestPrepareCache(t *testing.T) {
	src := "name: %s\nmodels: [p:a]\n%sprompt: hi\ncases: [{assert: [{contains: hi}]}]\n"
	one := mustParse(t, fmt.Sprintf(src, "one", "options: {temperature: 0.5, seed: 1}\n"))
	same := mustParse(t, fmt.Sprintf(src, "same", "options: {seed: 1, temperature: 0.5}\n"))
	other := mustParse(t, fmt.Sprintf(src, "other", "options: {temperature: 0.9}\n"))

	p := &preparing{}
	r := Runner{Providers: provider.Registry{"p": p}}
	var cache PrepareCache
	for _, s := range []*suite.Suite{one, same, other} {
		prepared, err := r.Prepare(context.Background(), s, &cache)
		if err != nil {
			t.Fatal(err)
		}
		if rep, err := r.RunPrepared(context.Background(), s, prepared); err != nil || rep.Models[0].Digest != "digest-of-a" {
			t.Fatalf("report = %+v, %v", rep, err)
		}
	}
	if p.calls != 2 {
		t.Errorf("prepared %d times, want 2: once for the same options in two suites, once for the other", p.calls)
	}

	p.calls = 0
	for _, name := range []string{"m1", "m2"} {
		missing := mustParse(t, "name: "+name+"\nmodels: [p:missing]\nprompt: hi\ncases: [{assert: [{contains: hi}]}]\n")
		_, err := r.Prepare(context.Background(), missing, &cache)
		var modelErr *ModelError
		if !errors.As(err, &modelErr) || modelErr.Model != "p:missing" || err.Error() != `model "p:missing": not installed` {
			t.Errorf("%s: error = %v, want the model's error", name, err)
		}
	}
	if p.calls != 1 {
		t.Errorf("prepared the missing model %d times, want 1", p.calls)
	}

	p.calls = 0
	for range 2 {
		if _, err := r.Run(context.Background(), one); err != nil {
			t.Fatal(err)
		}
	}
	if p.calls != 2 {
		t.Errorf("Run prepared %d times, want every time", p.calls)
	}
}

// Options that JSON can't hold, such as NaN, don't stop a suite whose
// provider can take them, here the mock.
func TestOptionsJSONCantHold(t *testing.T) {
	s := mustParse(t, "name: s\nmodels: [p:a]\noptions: {top_p: .nan}\nprompt: hi\ncases: [{assert: [{contains: hi}]}]\n")
	r := Runner{Providers: provider.Registry{"p": &preparing{}}}
	rep, err := r.Run(context.Background(), s)
	if err != nil || len(rep.Results) != 1 || !rep.Results[0].Pass {
		t.Errorf("Run = %+v, %v; want the case run", rep, err)
	}
}
