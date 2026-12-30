package experiments

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"

	flashcatgenai "github.com/flashcatcloud/flashcat-genai-otel/go"
	"github.com/flashcatcloud/flashcat-genai-otel/go/internal/expctx"
)

// Attributes of the experiment span (contract §11.1).
const (
	scopeName           = "flashcat.genai.experiments"
	attrKind            = "flashcat.span.kind"
	attrRunIndex        = "flashcat.experiment.run_index"
	attrExperimentName  = "flashcat.experiment.name"
	attrDatasetName     = "flashcat.dataset.name"
	maxRuns             = 20
	maxConfigBytes      = 16 * 1024
	maxErrorChars       = 1024
	flushTimeout        = 10 * time.Second
	modeDeferred        = "deferred"
	statusPending       = "pending"
	reasonWaitTimeout   = "wait_timeout"
	reasonTaskError     = "task_error"
	noTracingMessage    = "tracing is not active, so experiment records would have no trace IDs: initialize the SDK with flashcatgenai.Init and keep it enabled (unset FLASHCAT_DISABLED / OTEL_SDK_DISABLED), with an OpenTelemetry SDK TracerProvider"
	disabledSDKMessage  = "the SDK is disabled (FLASHCAT_DISABLED / OTEL_SDK_DISABLED): experiments need tracing to give every record its own trace"
	contentOffWarning   = "content capture is off (FLASHCAT_CAPTURE_CONTENT); the experiment span keeps the sample input and the task output, but model and tool spans inside the task have no content. Set FLASHCAT_CAPTURE_CONTENT=span to see every step"
	deferredCaptureNote = "; deferred platform evaluators cannot read tool arguments and results either"
)

// Where the application runs (WithMode).
const (
	ModeInproc = "inproc" // In the task itself, in this process. The default.
	ModeLocal  = "local"  // As a service started for the experiment.
	ModeRemote = "remote" // As a service that is already online.
)

// summaryOut receives the summary printed at the end of a run. A variable for tests.
var summaryOut io.Writer = os.Stderr

// Task runs the application on one sample. Pass ctx down to the application: spans started from it join the
// experiment run and carry its marks; spans started from another context do not. A returned error (or a panic) marks
// the record as failed. config is the experiment's WithConfig map; treat it as read-only.
type Task func(ctx context.Context, input any, config map[string]any) (any, error)

// Row is one record: one sample run once.
type Row struct {
	ItemKey        string
	RunIndex       int
	TraceID        string
	SpanID         string
	Input          any
	Output         any
	ExpectedOutput any
	Evaluations    map[string]EvaluationResult
	Error          string
	DurationMs     int64
}

// Results is what Run returns.
type Results struct {
	ExperimentID int64
	URL          string
	Rows         []Row
	// Summary is the platform's summary returned by experiment/finish.
	Summary            map[string]any
	SummaryEvaluations map[string]EvaluationResult
	// WaitSeconds is how long the run waited for deferred evaluators; Unevaluated counts the deferred results still
	// missing when it stopped waiting (pending, status reason wait_timeout). The platform keeps evaluating them.
	WaitSeconds float64
	Unevaluated int
}

// Experiment is an experiment definition. Run creates the experiment on the platform, runs it and returns the results.
type Experiment struct {
	name        string
	description string
	task        Task
	dataset     *Dataset
	config      map[string]any
	evaluators  []Evaluator
	summary     []SummaryEvaluator
	// byMark is true when the application is a running service: the platform finds a record's runs by the marks, not by the
	// experiment span's trace.
	byMark       bool
	registration map[string]any // Fields sent with experiment/create only when an option gave them.

	mu  sync.Mutex
	id  int64
	url string
}

// New defines an experiment over a dataset from PullDataset, CreateDataset or CreateDatasetFromCSV. Options:
// WithEvaluators, WithSummaryEvaluators, WithConfig, WithDescription, WithMode, WithBatch, WithBaseline, WithDeclared,
// WithRule. Nothing is sent to the platform until Run.
func New(name string, task Task, ds *Dataset, opts ...Option) (*Experiment, error) {
	o := resolveOptions(opts)
	name = strings.TrimSpace(name)
	if n := utf8.RuneCountInString(name); n < 1 || n > 128 {
		return nil, errors.New("experiments: experiment name must be 1 to 128 characters")
	}
	if task == nil {
		return nil, errors.New("experiments: task is nil")
	}
	if ds == nil || ds.ID == 0 {
		return nil, errors.New("experiments: the dataset must come from PullDataset, CreateDataset or CreateDatasetFromCSV")
	}
	cfg := map[string]any{}
	maps.Copy(cfg, o.config)
	b, err := marshalJSON(cfg)
	if err != nil {
		return nil, fmt.Errorf("experiments: config must be JSON-serializable: %w", err)
	}
	if len(b) > maxConfigBytes {
		return nil, fmt.Errorf("experiments: config is %d bytes; the platform keeps at most %d", len(b), maxConfigBytes)
	}
	switch o.mode {
	case "", ModeInproc, ModeLocal, ModeRemote:
	default:
		return nil, fmt.Errorf("experiments: WithMode takes %s, %s or %s, not %q", ModeInproc, ModeLocal, ModeRemote, o.mode)
	}
	seen := map[string]bool{}
	var dupes []string
	for _, ev := range o.evaluators {
		if ev.err != nil {
			return nil, ev.err
		}
		if ev.name == "" {
			return nil, errors.New("experiments: evaluators take NewEvaluator and RemoteEvaluator values")
		}
		if seen[ev.name] {
			dupes = append(dupes, ev.name)
		}
		seen[ev.name] = true
	}
	if len(dupes) > 0 {
		return nil, fmt.Errorf("experiments: evaluator names must be unique, repeated: %s", strings.Join(dupes, ", "))
	}
	sseen := map[string]bool{}
	for _, ev := range o.summary {
		if ev.err != nil {
			return nil, ev.err
		}
		if ev.name == "" || ev.fn == nil {
			return nil, errors.New("experiments: summary evaluators take NewSummaryEvaluator values")
		}
		if sseen[ev.name] {
			return nil, fmt.Errorf("experiments: summary evaluator names must be unique, repeated: %s", ev.name)
		}
		sseen[ev.name] = true
	}
	return &Experiment{name: name, description: o.description, task: task, dataset: ds, config: cfg,
		evaluators: append([]Evaluator(nil), o.evaluators...), summary: append([]SummaryEvaluator(nil), o.summary...),
		byMark: o.mode == ModeLocal || o.mode == ModeRemote, registration: registration(o)}, nil
}

// registration returns the experiment/create fields that the options gave. The platform has the defaults of the others and
// checks the values.
func registration(o *options) map[string]any {
	out := map[string]any{}
	if o.mode != "" {
		out["mode"] = o.mode
	}
	if o.batch != "" {
		out["batch"] = o.batch
	}
	if o.baseline {
		out["baseline"] = true
	}
	if o.declared != (Declared{}) {
		out["declared"] = o.declared
	}
	if o.rule != "" {
		out["rule"] = o.rule
	}
	return out
}

// createEvaluator is an evaluator as experiment/create takes it.
type createEvaluator struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
	EvaluatorSpec
}

// ID returns the platform's experiment ID once Run created the experiment, else 0.
func (e *Experiment) ID() int64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.id
}

// URL returns the experiment page once Run created the experiment, else "".
func (e *Experiment) URL() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.url
}

// evalSpec is an evaluator as the platform pinned it at create.
type evalSpec struct {
	name string
	kind string // "local", "platform"
	mode string // "local", "sync", "deferred"
	fn   EvaluatorFunc
}

// run holds the state of one Run call.
type run struct {
	exp      *Experiment
	c        *client
	sdk      *flashcatgenai.SDK
	id       int64
	idText   string
	url      string
	evals    []evalSpec
	tracer   trace.Tracer
	warnMu   sync.Mutex
	warned   map[string]bool
	deferred bool
}

func (r *run) warnOnce(key, msg string) {
	r.warnMu.Lock()
	seen := r.warned[key]
	r.warned[key] = true
	r.warnMu.Unlock()
	if !seen {
		slog.Warn("flashcat experiments: " + msg)
	}
}

func truthy(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// checkTracing fails before the experiment is created when spans cannot get real trace IDs: with the SDK disabled, or
// without an OpenTelemetry SDK TracerProvider, every span is a no-op with all-zero IDs, and the platform keys records
// and scores by trace ID, so all records would overwrite each other. A missing ingest endpoint is fine: IDs are still
// real, only the export is off.
func checkTracing() error {
	if truthy(os.Getenv("FLASHCAT_DISABLED")) || truthy(os.Getenv("OTEL_SDK_DISABLED")) {
		return &Error{Code: "sdk_disabled", Message: disabledSDKMessage}
	}
	if _, ok := otel.GetTracerProvider().(*sdktrace.TracerProvider); !ok {
		return &Error{Code: "no_tracing", Message: noTracingMessage}
	}
	return nil
}

func codeRef(ctx context.Context) string {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "git", "rev-parse", "--short", "HEAD").Output()
	if err != nil {
		return ""
	}
	return truncRunes(strings.TrimSpace(string(out)), 128)
}

// detach returns a context without the caller's values (no parent span, no session) that is cancelled when ctx is
// done and keeps ctx's deadline.
func detach(ctx context.Context) (context.Context, context.CancelFunc) {
	base, cancel := context.WithCancelCause(context.Background())
	stop := context.AfterFunc(ctx, func() { cancel(context.Cause(ctx)) })
	cancelDeadline := context.CancelFunc(func() {})
	if d, ok := ctx.Deadline(); ok {
		base, cancelDeadline = context.WithDeadline(base, d)
	}
	return base, func() {
		stop()
		cancelDeadline()
		cancel(nil)
	}
}

type createdExperiment struct {
	Experiment map[string]json.RawMessage `json:"experiment"`
	URL        string                     `json:"url"`
	Evaluators []struct {
		Name string `json:"name"`
		Kind string `json:"kind"`
		Mode string `json:"mode"`
	} `json:"evaluators"`
	Hints []any `json:"hints"`
}

func experimentID(raw json.RawMessage) (int64, bool) {
	var n int64
	if json.Unmarshal(raw, &n) == nil && n > 0 {
		return n, true
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		if n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64); err == nil && n > 0 {
			return n, true
		}
	}
	return 0, false
}

// Run runs the task on every sample (WithRuns times each) with WithMaxConcurrency goroutines and returns the results.
//
// Order (contract §11.4): check FLASHCAT_PLATFORM_URL and FLASHCAT_USER_TOKEN, initialize the SDK if the program has
// not, refuse a disabled SDK; create the experiment (a refusal returns before the first record runs); run each record in
// its own trace and evaluate it; report records in batches; flush the spans; wait up to WithWaitTimeout for deferred
// platform evaluators; run the summary evaluators; finish the experiment; print a summary to stderr.
//
// A task error marks that record and the run goes on; with WithAbortOnError(true) the run stops, the experiment is
// finished as failed and Run returns the results so far together with the error. When the runner itself fails or ctx
// is cancelled, the experiment is finished as failed before Run returns the error. Run calls on one Experiment must not
// overlap; each call creates a new experiment.
func (e *Experiment) Run(ctx context.Context, opts ...Option) (*Results, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	o := resolveOptions(opts)
	switch {
	case o.concurrency < 1:
		return nil, errors.New("experiments: WithMaxConcurrency needs n >= 1")
	case o.runs < 1 || o.runs > maxRuns:
		return nil, fmt.Errorf("experiments: WithRuns needs 1 to %d", maxRuns)
	case o.sampleSize < 0:
		return nil, errors.New("experiments: WithSampleSize needs n >= 0 (0 runs every sample)")
	case o.waitTimeout < 0:
		return nil, errors.New("experiments: WithWaitTimeout needs a duration >= 0")
	}
	c, err := newClientFromEnv() // Fails before any request when the platform URL or the token is missing.
	if err != nil {
		return nil, err
	}
	sdk, err := currentSDK(ctx)
	if err != nil {
		return nil, err
	}
	if err := checkTracing(); err != nil {
		return nil, err
	}
	diag := sdk.Diagnostics()
	env := diag.Environment
	if env == "" {
		env = "prod"
	}
	records := e.dataset.Records
	if o.sampleSize > 0 && o.sampleSize < len(records) {
		records = records[:o.sampleSize]
	}
	if len(records) == 0 {
		return nil, &Error{Code: "empty_dataset", Message: fmt.Sprintf("dataset %q has no records", e.dataset.Name)}
	}

	reqEvals := make([]createEvaluator, 0, len(e.evaluators))
	for _, ev := range e.evaluators {
		kind := "local"
		if ev.remote {
			kind = "platform"
		}
		reqEvals = append(reqEvals, createEvaluator{Kind: kind, Name: ev.name, EvaluatorSpec: ev.spec})
	}
	body := map[string]any{
		"app": e.dataset.App, "env": env, "dataset_id": e.dataset.ID, "dataset_version": e.dataset.Version,
		"name": e.name, "description": e.description, "config": e.config, "code_ref": codeRef(ctx),
		"sdk": "go/" + flashcatgenai.Version, "runs": o.runs, "items": len(records), "evaluators": reqEvals,
	}
	maps.Copy(body, e.registration)
	if len(records) < max(e.dataset.Total, len(e.dataset.Records)) {
		// Only part of the version runs: name the samples, so the platform can tell which records are missing.
		keys := make([]string, 0, len(records))
		for _, r := range records {
			keys = append(keys, r.ItemKey)
		}
		body["item_keys"] = keys
	}
	var created createdExperiment
	if err := c.call(ctx, "experiment/create", body, &created, callOpts{}); err != nil {
		return nil, err
	}
	id, ok := experimentID(created.Experiment["id"])
	if !ok {
		return nil, &Error{Code: "bad_response", Message: "experiment/create returned no experiment id"}
	}
	e.mu.Lock()
	e.id, e.url = id, created.URL
	e.mu.Unlock()

	r := &run{exp: e, c: c, sdk: sdk, id: id, idText: strconv.FormatInt(id, 10), url: created.URL, warned: map[string]bool{},
		tracer: otel.Tracer(scopeName, trace.WithInstrumentationVersion(flashcatgenai.Version))}
	modes := map[string]string{}
	for _, pe := range created.Evaluators {
		modes[pe.Name] = pe.Mode
	}
	for _, ev := range e.evaluators {
		spec := evalSpec{name: ev.name, kind: "local", mode: "local", fn: ev.fn}
		if ev.remote {
			spec.kind, spec.mode = "platform", "sync"
			if modes[ev.name] == modeDeferred {
				spec.mode = modeDeferred
				r.deferred = true
			}
		}
		r.evals = append(r.evals, spec)
	}
	r.warnSetup(created.Hints, diag, env)
	return r.execute(ctx, records, o)
}

func (r *run) warnSetup(hints []any, diag flashcatgenai.Diagnostics, env string) {
	for _, h := range hints {
		slog.Warn("flashcat experiments: " + stringOf(h))
	}
	// These two are about the application's own spans, which another process sends unless the mode is inproc.
	if !r.exp.byMark && !flashcatgenai.ContentCaptureEnabled() {
		msg := contentOffWarning
		if r.deferred {
			msg += deferredCaptureNote
		}
		slog.Warn("flashcat experiments: " + msg)
	}
	if !r.exp.byMark && env == "prod" {
		slog.Warn("flashcat experiments: the environment is prod (FLASHCAT_ENVIRONMENT); spans the experiment marks cannot " +
			"reach (code that does not pass the task's ctx down) would count as production traffic. Use a non-production " +
			"environment name for experiments")
	}
	if !diag.Enabled {
		missing := "no traces"
		if r.exp.byMark {
			missing = "no experiment spans, only the service's own"
		}
		slog.Warn("flashcat experiments: span export is not enabled (check FLASHCAT_ENDPOINT and FLASHCAT_API_KEY); the " +
			"experiment page will have results but " + missing)
	}
	if diag.ServiceName != "" && diag.ServiceName != r.exp.dataset.App {
		slog.Warn(fmt.Sprintf("flashcat experiments: the dataset belongs to %q but spans are sent as %q", r.exp.dataset.App, diag.ServiceName))
	}
}

func (r *run) execute(ctx context.Context, records []Record, o *options) (res *Results, err error) {
	base, stop := detach(ctx)
	defer stop()
	finished := false
	defer func() {
		if p := recover(); p != nil {
			if !finished {
				r.finish(ctx, "failed", fmt.Sprintf("runner stopped: panic: %v", p), nil, 0, 0)
			}
			panic(p)
		}
	}()
	fail := func(cause error) (*Results, error) {
		finished = true
		r.finish(ctx, "failed", truncRunes("runner stopped: "+cause.Error(), 900), nil, 0, 0)
		return nil, cause
	}

	rows, aborted, failedReports, fatal := r.runRecords(base, records, o)
	if fatal != nil {
		return fail(fatal)
	}
	if base.Err() != nil {
		return fail(context.Cause(base))
	}
	fctx, cancel := context.WithTimeout(base, flushTimeout)
	_ = r.sdk.Flush(fctx) // Send the spans before waiting and finishing, so the platform finds the runs.
	cancel()
	waited, unevaluated := r.waitDeferred(base, rows, o.waitTimeout)
	if base.Err() != nil {
		return fail(context.Cause(base))
	}
	summary := r.runSummary(base, rows)
	status, errText := "finished", ""
	if aborted != nil {
		status, errText = "failed", truncRunes("aborted on a task error: "+aborted.Error(), 900)
	}
	var summaryEvals []map[string]any
	for _, s := range r.exp.summary {
		if v := summary[s.name]; v.Status == "ok" {
			summaryEvals = append(summaryEvals, map[string]any{"name": s.name, "value": v.recordValue(), "label": v.Label,
				"assessment": v.Assessment, "explanation": v.Explanation})
		}
	}
	finished = true
	fin := r.finish(ctx, status, errText, summaryEvals, waited, unevaluated)
	res = &Results{ExperimentID: r.id, URL: r.url, Rows: rows, Summary: fin, SummaryEvaluations: summary,
		WaitSeconds: waited, Unevaluated: unevaluated}
	r.printSummary(rows, status, failedReports, waited, unevaluated)
	if aborted != nil {
		return res, fmt.Errorf("experiments: run aborted on a task error: %w", aborted)
	}
	return res, nil
}

type unit struct {
	idx      int
	rec      Record
	runIndex int
}

type unitResult struct {
	idx     int
	row     Row
	taskErr error
	fatal   error
}

// runRecords runs every record and reports it. It returns the rows in dataset order, the task error that stopped the
// run (WithAbortOnError), the number of records that could not be reported, and an error that stopped the runner.
func (r *run) runRecords(base context.Context, records []Record, o *options) ([]Row, error, int, error) {
	var units []unit
	for _, rec := range records {
		for i := 1; i <= o.runs; i++ {
			units = append(units, unit{idx: len(units), rec: rec, runIndex: i})
		}
	}
	rows := make([]*Row, len(units))
	local := make([]string, 0, len(r.evals))
	for _, ev := range r.evals {
		if ev.kind == "local" {
			local = append(local, ev.name)
		}
	}
	rep := newReporter(r.c, r.id, local, r.warnOnce)
	rep.byMark = r.exp.byMark
	var aborted, fatal error
	done := func(res unitResult) {
		if res.fatal != nil {
			if fatal == nil {
				fatal = res.fatal
			}
			return
		}
		row := res.row
		rows[res.idx] = &row
		rep.add(base, row)
		if res.taskErr != nil && o.abortOnError && aborted == nil {
			aborted = res.taskErr
		}
	}
	if o.concurrency == 1 {
		for _, u := range units {
			if base.Err() != nil {
				break
			}
			done(r.runUnit(base, u))
			if fatal != nil || aborted != nil {
				break
			}
		}
	} else {
		dispatch, stopDispatch := context.WithCancel(base)
		defer stopDispatch()
		jobs := make(chan unit)
		results := make(chan unitResult)
		var wg sync.WaitGroup
		for i := 0; i < min(o.concurrency, len(units)); i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for u := range jobs {
					results <- r.runUnit(base, u)
				}
			}()
		}
		go func() {
			defer close(jobs)
			for _, u := range units {
				select {
				case jobs <- u:
				case <-dispatch.Done():
					return
				}
			}
		}()
		go func() {
			wg.Wait()
			close(results)
		}()
		// Records already running when the run stops still finish and are reported.
		for res := range results {
			done(res)
			if fatal != nil || aborted != nil {
				stopDispatch()
			}
		}
	}
	if base.Err() == nil {
		rep.flush(base)
	}
	out := make([]Row, 0, len(rows))
	for _, row := range rows {
		if row != nil {
			out = append(out, *row)
		}
	}
	return out, aborted, rep.failed, fatal
}

// runUnit runs one record in its own trace and evaluates it, on the calling goroutine.
func (r *run) runUnit(base context.Context, u unit) (res unitResult) {
	res.idx = u.idx
	defer func() {
		if p := recover(); p != nil {
			res = unitResult{idx: u.idx, fatal: fmt.Errorf("experiments: runner panic: %v", p)}
		}
	}()
	e := r.exp
	// The marks travel in a context derived from context.Background(): the experiment span is the root of a new trace
	// and nothing from the caller's context (its span, a session) leaks in.
	markCtx := expctx.With(base, r.idText, u.rec.ItemKey)
	attrs := []attribute.KeyValue{
		attribute.String(attrKind, "experiment"),
		attribute.String(expctx.AttrExperimentID, r.idText),
		attribute.String(expctx.AttrItemID, u.rec.ItemKey),
		attribute.Int(attrRunIndex, u.runIndex),
		attribute.String(attrExperimentName, e.name),
		attribute.String(attrDatasetName, e.dataset.Name),
	}
	mark := newMark(r.idText, u.rec.ItemKey, u.runIndex)
	if e.byMark {
		attrs = append(attrs, attribute.String(expctx.AttrExec, mark.Exec))
	}
	attrs = append(attrs, contentAttrs(u.rec.Input, false)...)
	spanCtx, span := r.tracer.Start(markCtx, "experiment "+e.name, trace.WithAttributes(attrs...),
		trace.WithSpanKind(trace.SpanKindInternal))
	sc := span.SpanContext()
	if !sc.IsValid() { // A no-op tracer: the record would have no trace to attach its results to.
		span.End()
		res.fatal = &Error{Code: "no_tracing", Message: noTracingMessage}
		return res
	}
	cfg := maps.Clone(e.config)
	taskCtx := taskContext(spanCtx, mark, e.byMark)
	started := time.Now()
	out, taskErr := callTask(taskCtx, e.task, u.rec.Input, cfg)
	row := Row{ItemKey: u.rec.ItemKey, RunIndex: u.runIndex, TraceID: sc.TraceID().String(), SpanID: sc.SpanID().String(),
		Input: u.rec.Input, ExpectedOutput: u.rec.ExpectedOutput, DurationMs: time.Since(started).Milliseconds()}
	if taskErr != nil {
		msg := taskErr.Error()
		if msg == "" {
			msg = fmt.Sprintf("%T", taskErr)
		}
		row.Error = truncRunes(msg, maxErrorChars)
		span.RecordError(taskErr)
		span.SetStatus(codes.Error, row.Error)
	} else {
		row.Output = out
		span.SetAttributes(contentAttrs(out, true)...)
	}
	span.End()
	// Evaluators run after the experiment span ends, still under the marks: a span they start (a model call made by an
	// evaluator) is a separate trace that stays out of production views. It has no execution number in any mode, so its
	// cost is never counted as the tested run's.
	if taskErr != nil {
		row.Evaluations = make(map[string]EvaluationResult, len(r.evals))
		for _, ev := range r.evals {
			row.Evaluations[ev.name] = EvaluationResult{Status: "skipped", StatusReason: reasonTaskError}
		}
	} else {
		row.Evaluations = r.evaluate(markCtx, row)
	}
	res.row, res.taskErr = row, taskErr
	return res
}

func callTask(ctx context.Context, t Task, input any, cfg map[string]any) (out any, err error) {
	defer func() {
		if p := recover(); p != nil {
			out, err = nil, fmt.Errorf("panic: %v", p)
		}
	}()
	return t(ctx, input, cfg)
}

func callEvaluator(ctx context.Context, fn EvaluatorFunc, row Row) (res EvaluationResult) {
	defer func() {
		if p := recover(); p != nil {
			res = errorResult(fmt.Sprintf("panic: %v", p))
		}
	}()
	v, err := fn(ctx, row.Input, row.Output, row.ExpectedOutput)
	if err != nil {
		return errorResult(err.Error())
	}
	return toResult(v)
}

func (r *run) evaluate(ctx context.Context, row Row) map[string]EvaluationResult {
	out := make(map[string]EvaluationResult, len(r.evals))
	for _, ev := range r.evals {
		switch ev.mode {
		case "local":
			out[ev.name] = callEvaluator(ctx, ev.fn, row)
		case modeDeferred:
			// The platform evaluates it after the run is stored; waitDeferred collects the result.
			out[ev.name] = EvaluationResult{Status: statusPending}
		default:
			var dat struct {
				Score platformScore `json:"score"`
			}
			body := map[string]any{"experiment_id": r.id, "item_key": row.ItemKey, "run_index": row.RunIndex,
				"evaluator": ev.name, "input": jsonable(row.Input), "output": jsonable(row.Output)}
			if r.exp.byMark {
				body["attempt"] = runnerAttempt
			} else {
				body["trace_id"], body["span_id"] = row.TraceID, row.SpanID
			}
			err := r.c.call(ctx, "experiment/evaluate", body, &dat, callOpts{timeout: evaluateTimeout})
			if err != nil {
				code := ""
				var pe *Error
				if errors.As(err, &pe) {
					code = pe.Code
				}
				r.warnOnce("evaluate:"+ev.name+":"+code, fmt.Sprintf("platform evaluator %s failed: %v", ev.name, err))
				out[ev.name] = EvaluationResult{Error: truncRunes(err.Error(), maxErrorChars), Status: "error", StatusReason: code}
				continue
			}
			out[ev.name] = dat.Score.result()
		}
	}
	return out
}

func (r *run) runSummary(base context.Context, rows []Row) map[string]EvaluationResult {
	out := map[string]EvaluationResult{}
	if len(r.exp.summary) == 0 {
		return out
	}
	ctx := expctx.With(base, r.idText, "")
	for _, s := range r.exp.summary {
		res := func() (res EvaluationResult) {
			defer func() {
				if p := recover(); p != nil {
					res = errorResult(fmt.Sprintf("panic: %v", p))
				}
			}()
			v, err := s.fn(ctx, rows)
			if err != nil {
				return errorResult(err.Error())
			}
			return toResult(v)
		}()
		out[s.name] = res
		if res.Status == "error" {
			slog.Warn(fmt.Sprintf("flashcat experiments: summary evaluator %s failed: %s", s.name, res.Error))
		}
	}
	return out
}

// finish closes the experiment. It runs even when ctx is cancelled (without waiting for retries then) and returns
// the platform's summary, or an empty map when the call failed.
func (r *run) finish(ctx context.Context, status, errText string, summaryEvals []map[string]any, waited float64, unevaluated int) map[string]any {
	if summaryEvals == nil {
		summaryEvals = []map[string]any{}
	}
	body := map[string]any{"experiment_id": r.id, "status": status, "error": errText, "summary_evaluations": summaryEvals}
	if r.deferred {
		body["wait_seconds"] = waited
		body["unevaluated"] = unevaluated
	}
	var dat struct {
		Summary map[string]any `json:"summary"`
	}
	err := r.c.call(context.WithoutCancel(ctx), "experiment/finish", body, &dat, callOpts{noRetry: ctx.Err() != nil})
	if err != nil {
		slog.Warn(fmt.Sprintf("flashcat experiments: could not finish experiment %d: %v (the platform closes it after a "+
			"period without records)", r.id, err))
		return map[string]any{}
	}
	if dat.Summary == nil {
		return map[string]any{}
	}
	return dat.Summary
}

func roundSeconds(s float64) float64 { return math.Round(s*10) / 10 }
