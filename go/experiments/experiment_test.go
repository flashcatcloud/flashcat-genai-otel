package experiments

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"

	flashcatgenai "github.com/flashcatcloud/flashcat-genai-otel/go"
)

func attrs(s sdktrace.ReadOnlySpan) map[string]attribute.Value {
	m := map[string]attribute.Value{}
	for _, kv := range s.Attributes() {
		m[string(kv.Key)] = kv.Value
	}
	return m
}

func experimentSpans(rec *tracetest.SpanRecorder) []sdktrace.ReadOnlySpan {
	var out []sdktrace.ReadOnlySpan
	for _, s := range rec.Ended() {
		if attrs(s)["flashcat.span.kind"].AsString() == "experiment" {
			out = append(out, s)
		}
	}
	return out
}

func firstText(t *testing.T, messages string) string {
	t.Helper()
	var msgs []struct {
		Role  string `json:"role"`
		Parts []struct {
			Type    string `json:"type"`
			Content string `json:"content"`
		} `json:"parts"`
	}
	if err := json.Unmarshal([]byte(messages), &msgs); err != nil || len(msgs) != 1 || len(msgs[0].Parts) != 1 {
		t.Fatalf("messages %q: %v", messages, err)
	}
	return msgs[0].Parts[0].Content
}

func exactMatch() Evaluator {
	return NewEvaluator("exact_match", func(ctx context.Context, input, output, expected any) (any, error) {
		return output == expected, nil
	})
}

func answerTask(ctx context.Context, input any, config map[string]any) (any, error) {
	q := input.(map[string]any)["question"].(string)
	if q == "q3" {
		return "wrong", nil
	}
	return "a" + q[1:], nil
}

// Protocol: order of calls and the fields of every request.
func TestProtocolOrderAndFields(t *testing.T) {
	rec := useTracing(t)
	logs, summary := captureOutput(t)
	fp := newFakePlatform(t)
	usePlatform(t, fp)
	fp.pageCap = 2 // Two pull pages; the second must pin the version the first returned.
	fp.hints = []string{"this app also has production traffic under exp-test"}
	recordBatch = 4
	ctx := context.Background()

	ds, err := PullDataset(ctx, "order-regression")
	if err != nil {
		t.Fatal(err)
	}
	overall := NewSummaryEvaluator("overall", func(ctx context.Context, rows []Row) (any, error) {
		if len(rows) != 6 || rows[0].Evaluations["exact_match"].Status != "ok" {
			return nil, fmt.Errorf("rows: %d", len(rows))
		}
		return 0.5, nil
	})
	exp, err := New("retry-fix", answerTask, ds, WithEvaluators(exactMatch(), RemoteEvaluator("answer_relevance")),
		WithSummaryEvaluators(overall), WithConfig(map[string]any{"prompt": "v2"}))
	if err != nil {
		t.Fatal(err)
	}
	// The caller's span and session must not leak into the experiment traces.
	callerCtx := flashcatgenai.WithSession(ctx, flashcatgenai.Session{ConversationID: "c-outer"})
	callerCtx, caller := otel.Tracer("app").Start(callerCtx, "caller")
	res, err := exp.Run(callerCtx, WithRuns(2))
	caller.End()
	if err != nil {
		t.Fatal(err)
	}

	ev, recAdd := "experiment/evaluate", "experiment/record/add"
	wantPaths := []string{"dataset/pull", "dataset/pull", "experiment/create", ev, ev, ev, ev, recAdd, ev, ev, recAdd, "experiment/finish"}
	if got := fp.paths(); strings.Join(got, ",") != strings.Join(wantPaths, ",") {
		t.Fatalf("paths:\n%v\nwant\n%v", got, wantPaths)
	}
	for _, r := range fp.reqs() {
		if r.Header.Get("X-User-Token") != testToken || r.Header.Get("Content-Type") != "application/json" ||
			!strings.HasPrefix(r.Header.Get("User-Agent"), "flashcat-genai-otel-go/") {
			t.Fatalf("headers of %s: %v", r.Path, r.Header)
		}
	}
	pulls := fp.bodies("dataset/pull")
	jsonEq(t, pulls[0], `{"app": "order-ops-agent", "name": "order-regression", "version": 0, "page": 1, "limit": 500}`)
	jsonEq(t, pulls[1], `{"app": "order-ops-agent", "name": "order-regression", "version": 3, "page": 2, "limit": 500}`)
	if ds.ID != 3 || ds.Version != 3 || len(ds.Records) != 3 || ds.Description != "d" {
		t.Fatalf("dataset: %+v", ds)
	}

	create := fp.bodies("experiment/create")[0]
	if _, ok := create["code_ref"].(string); !ok {
		t.Fatalf("code_ref: %v", create["code_ref"])
	}
	delete(create, "code_ref")
	jsonEq(t, create, `{"app": "order-ops-agent", "env": "exp-test", "dataset_id": 3, "dataset_version": 3, "name": "retry-fix",
		"description": "", "config": {"prompt": "v2"}, "sdk": "go/`+flashcatgenai.Version+`", "runs": 2, "items": 3,
		"evaluators": [{"name": "exact_match", "kind": "local"}, {"name": "answer_relevance", "kind": "platform"}]}`)

	// Records run in dataset order, each sample `runs` times, and every record is a new trace rooted at the experiment span.
	spans := experimentSpans(rec)
	if len(spans) != 6 {
		t.Fatalf("experiment spans: %d", len(spans))
	}
	traces := map[string]bool{}
	byKey := map[string]sdktrace.ReadOnlySpan{}
	for _, s := range spans {
		if s.Parent().IsValid() {
			t.Fatalf("experiment span has a parent: %v", s.Parent())
		}
		traces[s.SpanContext().TraceID().String()] = true
		a := attrs(s)
		byKey[fmt.Sprintf("%s/%d", a["flashcat.dataset.item_id"].AsString(), a["flashcat.experiment.run_index"].AsInt64())] = s
	}
	if len(traces) != 6 {
		t.Fatalf("traces: %d", len(traces))
	}
	if len(res.Rows) != 6 {
		t.Fatalf("rows: %d", len(res.Rows))
	}
	for i, r := range res.Rows {
		wantKey := fmt.Sprintf("it_%012x", i/2+1)
		if r.ItemKey != wantKey || r.RunIndex != i%2+1 {
			t.Fatalf("row %d: %s/%d", i, r.ItemKey, r.RunIndex)
		}
		s := byKey[fmt.Sprintf("%s/%d", r.ItemKey, r.RunIndex)]
		if s == nil || r.TraceID != s.SpanContext().TraceID().String() || r.SpanID != s.SpanContext().SpanID().String() {
			t.Fatalf("row %d ids do not match its span", i)
		}
		a := attrs(s)
		if a["flashcat.experiment.id"].AsString() != "12" || a["flashcat.experiment.name"].AsString() != "retry-fix" ||
			a["flashcat.dataset.name"].AsString() != "order-regression" || !a["flashcat.genai.root"].AsBool() ||
			s.Name() != "experiment retry-fix" || s.InstrumentationScope().Name != "flashcat.genai.experiments" {
			t.Fatalf("span attrs: %v", a)
		}
		if _, leaked := a["gen_ai.conversation.id"]; leaked {
			t.Fatal("the caller's session leaked into the experiment span")
		}
		if got := firstText(t, a["gen_ai.input.messages"].AsString()); got != `{"question":"q`+wantKey[len(wantKey)-1:]+`"}` {
			t.Fatalf("input content %q", got)
		}
		if got := firstText(t, a["gen_ai.output.messages"].AsString()); got != r.Output {
			t.Fatalf("output content %q vs %v", got, r.Output)
		}
		if r.Evaluations["answer_relevance"].Label != "relevant" || r.Evaluations["answer_relevance"].Status != "ok" {
			t.Fatalf("remote result: %+v", r.Evaluations["answer_relevance"])
		}
	}

	for i, b := range fp.bodies(ev) {
		r := res.Rows[i]
		jsonEq(t, b, fmt.Sprintf(`{"experiment_id": 12, "item_key": %q, "run_index": %d, "trace_id": %q, "span_id": %q,
			"evaluator": "answer_relevance", "input": {"question": "q%s"}, "output": %q}`, r.ItemKey, r.RunIndex, r.TraceID,
			r.SpanID, r.ItemKey[len(r.ItemKey)-1:], r.Output))
	}

	batches := fp.bodies(recAdd)
	if len(batches) != 2 {
		t.Fatalf("record batches: %d", len(batches))
	}
	var records []any
	for _, b := range batches {
		if num64(b["experiment_id"]) != 12 {
			t.Fatalf("batch: %v", b)
		}
		records = append(records, b["records"].([]any)...)
	}
	if len(batches[0]["records"].([]any)) != 4 || len(records) != 6 {
		t.Fatalf("batch sizes: %d, %d", len(batches[0]["records"].([]any)), len(records))
	}
	for i, x := range records {
		m := x.(map[string]any)
		r := res.Rows[i]
		if d, ok := m["duration_ms"].(float64); !ok || d < 0 {
			t.Fatalf("duration_ms: %v", m["duration_ms"])
		}
		delete(m, "duration_ms")
		passed := r.Output != "wrong"
		assessment := map[bool]string{true: "pass", false: "fail"}[passed]
		// Local results only: the platform writes the remote ones itself.
		jsonEq(t, m, fmt.Sprintf(`{"item_key": %q, "run_index": %d, "trace_id": %q, "span_id": %q, "status": "ok", "error": "",
			"evaluations": [{"name": "exact_match", "data_type": "boolean", "value": %v, "label": "", "assessment": %q,
			"explanation": "", "error": ""}]}`, r.ItemKey, r.RunIndex, r.TraceID, r.SpanID, passed, assessment))
	}

	fin := fp.bodies("experiment/finish")
	if len(fin) != 1 {
		t.Fatalf("finish calls: %d", len(fin))
	}
	// No deferred evaluator: the finish body has no wait_seconds and unevaluated.
	jsonEq(t, fin[0], `{"experiment_id": 12, "status": "finished", "error": "",
		"summary_evaluations": [{"name": "overall", "value": 0.5, "label": "", "assessment": "", "explanation": ""}]}`)
	if res.URL != testURL || exp.URL() != testURL || res.ExperimentID != 12 || exp.ID() != 12 {
		t.Fatalf("url/id: %s %s %d %d", res.URL, exp.URL(), res.ExperimentID, exp.ID())
	}
	if num64(res.Summary["records"].(map[string]any)["total"]) != 6 || *res.SummaryEvaluations["overall"].Value != 0.5 {
		t.Fatalf("summary: %v %v", res.Summary, res.SummaryEvaluations)
	}
	if res.WaitSeconds != 0 || res.Unevaluated != 0 {
		t.Fatalf("wait: %v %d", res.WaitSeconds, res.Unevaluated)
	}
	l, s := logs.String(), summary.String()
	for _, want := range []string{"this app also has production traffic under exp-test", "content capture is off"} {
		if !strings.Contains(l, want) {
			t.Fatalf("log misses %q:\n%s", want, l)
		}
	}
	for _, want := range []string{`Experiment "retry-fix" #12 finished: 6 record(s), 0 task error(s)`,
		"exact_match (local): pass 4/6 (66.7%), errors 0", "answer_relevance (platform): pass 6/6 (100.0%), labels relevant=6, errors 0", testURL} {
		if !strings.Contains(s, want) {
			t.Fatalf("summary misses %q:\n%s", want, s)
		}
	}
	if strings.Contains(l+s, testToken) || strings.Contains(s, "deferred") {
		t.Fatalf("unexpected output:\n%s\n%s", l, s)
	}
}

// With several goroutines, every span carries only its own record's marks.
func TestMarksStayWithTheirRecordConcurrently(t *testing.T) {
	rec := useTracing(t)
	captureOutput(t)
	fp := newFakePlatform(t)
	usePlatform(t, fp)
	fp.items = append(fp.items, map[string]any{"item_key": "it_000000000004", "input": map[string]any{"question": "q4"}, "expected_output": nil})
	tr := otel.Tracer("app")
	barrier := func(n int) func() {
		var wg sync.WaitGroup
		wg.Add(n)
		return func() {
			wg.Done()
			done := make(chan struct{})
			go func() { wg.Wait(); close(done) }()
			select {
			case <-done:
			case <-time.After(20 * time.Second):
				panic("records did not run concurrently")
			}
		}
	}
	// All four records have open spans at the same time, at two depths.
	waitStep, waitDB := barrier(4), barrier(4)
	task := func(ctx context.Context, input any, config map[string]any) (any, error) {
		var out any
		err := flashcatgenai.Agent(ctx, "kefu", func(ctx context.Context) error {
			sctx, step := tr.Start(ctx, "app-step")
			defer step.End()
			waitStep()
			return flashcatgenai.Tool(sctx, "lookup", func(ctx context.Context) error {
				_, db := tr.Start(ctx, "db")
				defer db.End()
				waitDB()
				out = input.(map[string]any)["question"]
				return nil
			})
		})
		return out, err
	}
	ds, err := PullDataset(context.Background(), "order-regression")
	if err != nil {
		t.Fatal(err)
	}
	exp, err := New("concurrency", task, ds)
	if err != nil {
		t.Fatal(err)
	}
	callerCtx := flashcatgenai.WithSession(context.Background(), flashcatgenai.Session{ConversationID: "c-outer"})
	callerCtx, caller := tr.Start(callerCtx, "caller")
	res, err := exp.Run(callerCtx, WithMaxConcurrency(4))
	caller.End()
	_, after := tr.Start(context.Background(), "after")
	after.End()
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range res.Rows {
		if r.Error != "" {
			t.Fatalf("row error: %s", r.Error)
		}
	}
	byTrace := map[string][]sdktrace.ReadOnlySpan{}
	for _, s := range rec.Ended() {
		byTrace[s.SpanContext().TraceID().String()] = append(byTrace[s.SpanContext().TraceID().String()], s)
	}
	seen := map[string]bool{}
	var others []string
	for _, ss := range byTrace {
		var root sdktrace.ReadOnlySpan
		for _, s := range ss {
			if attrs(s)["flashcat.span.kind"].AsString() == "experiment" {
				root = s
			}
		}
		if root == nil {
			for _, s := range ss {
				others = append(others, s.Name())
				if a := attrs(s); a["flashcat.experiment.id"].Emit() != "" || a["flashcat.dataset.item_id"].Emit() != "" {
					t.Fatalf("span %s outside the run has marks: %v", s.Name(), a)
				}
			}
			continue
		}
		if root.Parent().IsValid() {
			t.Fatal("the caller's span became the parent of the experiment span")
		}
		item := attrs(root)["flashcat.dataset.item_id"].AsString()
		seen[item] = true
		var names []string
		for _, s := range ss {
			names = append(names, s.Name())
			a := attrs(s)
			if a["flashcat.experiment.id"].AsString() != "12" || a["flashcat.dataset.item_id"].AsString() != item {
				t.Fatalf("span %s of %s: %v", s.Name(), item, a)
			}
			if _, leaked := a["gen_ai.conversation.id"]; leaked {
				t.Fatalf("session leaked into %s", s.Name())
			}
			if s != root {
				if _, ok := a["flashcat.experiment.run_index"]; ok || a["flashcat.span.kind"].AsString() == "experiment" {
					t.Fatalf("experiment-span attributes on %s", s.Name())
				}
			}
		}
		if len(names) != 5 {
			t.Fatalf("trace of %s has %v", item, names)
		}
	}
	if len(seen) != 4 || strings.Join(sortedStrings(others), ",") != "after,caller" {
		t.Fatalf("records %v, other spans %v", seen, others)
	}
}

// Records of an in-process experiment are found by trace ID: their spans carry two marks and no execution number, whatever
// marks the caller's context has and with FLASHCAT_ACCEPT_EXPERIMENT on.
func TestRunnerSpansCarryNoExecutionNumber(t *testing.T) {
	t.Setenv("FLASHCAT_ACCEPT_EXPERIMENT", "true") // Before useTracing creates the span processor.
	rec := useTracing(t)
	captureOutput(t)
	fp := newFakePlatform(t)
	usePlatform(t, fp)
	ds, err := PullDataset(context.Background(), "order-regression")
	if err != nil {
		t.Fatal(err)
	}
	exp, err := New("no-exec", func(ctx context.Context, _ any, _ map[string]any) (any, error) {
		_, step := otel.Tracer("app").Start(ctx, "step")
		step.End()
		return "ok", nil
	}, ds)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := exp.Run(flashcatgenai.WithExperimentMark(context.Background(), "99", "it_caller", "3.1")); err != nil {
		t.Fatal(err)
	}
	spans := rec.Ended()
	if len(spans) != 6 { // Three samples, each with an experiment span and a step.
		t.Fatalf("got %d spans", len(spans))
	}
	for _, s := range spans {
		a := attrs(s)
		if a["flashcat.experiment.id"].AsString() != "12" || !strings.HasPrefix(a["flashcat.dataset.item_id"].AsString(), "it_00000000000") {
			t.Fatalf("%s: %v", s.Name(), a)
		}
		if v, ok := a["flashcat.experiment.exec"]; ok {
			t.Fatalf("%s carries execution number %s", s.Name(), v.Emit())
		}
	}
}

func sortedStrings(s []string) []string {
	out := append([]string(nil), s...)
	for i := range out {
		for j := i + 1; j < len(out); j++ {
			if out[j] < out[i] {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	return out
}

// A task error marks the record and the run goes on; a panic counts as a task error.
func TestTaskErrorIsRecordedAndTheRunGoesOn(t *testing.T) {
	rec := useTracing(t)
	_, summary := captureOutput(t)
	fp := newFakePlatform(t)
	usePlatform(t, fp)
	var mu sync.Mutex
	var calls []string
	exact := NewEvaluator("exact_match", func(ctx context.Context, input, output, expected any) (any, error) {
		mu.Lock()
		calls = append(calls, input.(map[string]any)["question"].(string))
		mu.Unlock()
		return output == expected, nil
	})
	task := func(ctx context.Context, input any, config map[string]any) (any, error) {
		switch q := input.(map[string]any)["question"].(string); q {
		case "q2":
			return nil, errors.New("boom")
		case "q3":
			panic("kaput")
		default:
			return "a" + q[1:], nil
		}
	}
	ds, _ := PullDataset(context.Background(), "order-regression")
	exp, _ := New("errs", task, ds, WithEvaluators(exact, RemoteEvaluator("answer_relevance")))
	res, err := exp.Run(context.Background(), WithMaxConcurrency(2))
	if err != nil {
		t.Fatal(err)
	}
	rows := map[string]Row{}
	for _, r := range res.Rows {
		rows[r.ItemKey] = r
	}
	bad := rows["it_000000000002"]
	if bad.Error != "boom" || bad.Output != nil || bad.Evaluations["exact_match"].Status != "skipped" ||
		bad.Evaluations["exact_match"].StatusReason != "task_error" || bad.Evaluations["answer_relevance"].Status != "skipped" {
		t.Fatalf("bad row: %+v", bad)
	}
	if p := rows["it_000000000003"]; p.Error != "panic: kaput" {
		t.Fatalf("panic row: %+v", p)
	}
	if len(calls) != 1 || calls[0] != "q1" {
		t.Fatalf("evaluator calls: %v", calls) // Evaluators do not run on a failed record.
	}
	for _, b := range fp.bodies("experiment/evaluate") {
		if b["item_key"] != "it_000000000001" {
			t.Fatalf("evaluate called for a failed record: %v", b)
		}
	}
	records := map[string]map[string]any{}
	for _, b := range fp.bodies("experiment/record/add") {
		for _, x := range b["records"].([]any) {
			m := x.(map[string]any)
			records[m["item_key"].(string)] = m
		}
	}
	r2 := records["it_000000000002"]
	if len(records) != 3 || r2["status"] != "error" || r2["error"] != "boom" || len(r2["evaluations"].([]any)) != 0 ||
		records["it_000000000001"]["status"] != "ok" {
		t.Fatalf("records: %v", records)
	}
	if fp.bodies("experiment/finish")[0]["status"] != "finished" {
		t.Fatal("finish status")
	}
	var span sdktrace.ReadOnlySpan
	for _, s := range experimentSpans(rec) {
		if attrs(s)["flashcat.dataset.item_id"].AsString() == "it_000000000002" {
			span = s
		}
	}
	a := attrs(span)
	if span.Status().Code != codes.Error || len(span.Events()) == 0 || span.Events()[0].Name != "exception" {
		t.Fatalf("span status %v events %v", span.Status(), span.Events())
	}
	if _, ok := a["gen_ai.output.messages"]; ok {
		t.Fatal("a failed record has output")
	}
	if _, ok := a["gen_ai.input.messages"]; !ok {
		t.Fatal("input missing")
	}
	if s := summary.String(); !strings.Contains(s, "3 record(s), 2 task error(s)") || !strings.Contains(s, "exact_match (local): pass 1/1") {
		t.Fatalf("summary:\n%s", s)
	}
}

func TestAbortOnErrorFinishesFailed(t *testing.T) {
	rec := useTracing(t)
	captureOutput(t)
	fp := newFakePlatform(t)
	usePlatform(t, fp)
	boom := errors.New("boom")
	var ran []string
	task := func(ctx context.Context, input any, config map[string]any) (any, error) {
		q := input.(map[string]any)["question"].(string)
		ran = append(ran, q)
		if q == "q2" {
			return nil, boom
		}
		return "ok", nil
	}
	ds, _ := PullDataset(context.Background(), "order-regression")
	exp, _ := New("abort", task, ds)
	res, err := exp.Run(context.Background(), WithAbortOnError(true))
	if !errors.Is(err, boom) || res == nil || len(res.Rows) != 2 {
		t.Fatalf("err %v res %+v", err, res)
	}
	if strings.Join(ran, ",") != "q1,q2" {
		t.Fatalf("ran %v", ran)
	}
	var got []string
	for _, b := range fp.bodies("experiment/record/add") {
		for _, x := range b["records"].([]any) {
			m := x.(map[string]any)
			got = append(got, m["item_key"].(string)+":"+m["status"].(string))
		}
	}
	if strings.Join(got, ",") != "it_000000000001:ok,it_000000000002:error" {
		t.Fatalf("records %v", got)
	}
	fin := fp.bodies("experiment/finish")
	if len(fin) != 1 || fin[0]["status"] != "failed" || !strings.Contains(fin[0]["error"].(string), "boom") {
		t.Fatalf("finish %v", fin)
	}
	if len(experimentSpans(rec)) != 2 {
		t.Fatal("spans")
	}
}

// Cancelling ctx stops the run and finishes the experiment as failed.
func TestCancelledContextFinishesFailed(t *testing.T) {
	useTracing(t)
	captureOutput(t)
	fp := newFakePlatform(t)
	usePlatform(t, fp)
	ctx, cancel := context.WithCancel(context.Background())
	task := func(tctx context.Context, input any, config map[string]any) (any, error) {
		cancel()
		<-tctx.Done() // The task's context is cancelled with the caller's.
		return nil, tctx.Err()
	}
	exp, _ := New("cancel", task, localDataset())
	res, err := exp.Run(ctx)
	if !errors.Is(err, context.Canceled) || res != nil {
		t.Fatalf("err %v res %v", err, res)
	}
	fin := fp.bodies("experiment/finish")
	if len(fin) != 1 || fin[0]["status"] != "failed" || !strings.Contains(fin[0]["error"].(string), "runner stopped") {
		t.Fatalf("finish %v", fin)
	}
}

// Missing platform address or token: nothing is sent and the task never runs.
func TestMissingEnvSendsNothing(t *testing.T) {
	useTracing(t)
	captureOutput(t)
	fp := newFakePlatform(t)
	for _, missing := range []string{envUserToken, envPlatformURL} {
		usePlatform(t, fp)
		t.Setenv(missing, "")
		called := false
		exp, _ := New("x", func(ctx context.Context, input any, config map[string]any) (any, error) {
			called = true
			return nil, nil
		}, localDataset())
		_, err := exp.Run(context.Background())
		var e *Error
		if !errors.As(err, &e) || e.Code != "missing_config" || !strings.Contains(e.Message, missing) {
			t.Fatalf("%s: %v", missing, err)
		}
		if _, err := PullDataset(context.Background(), "order-regression", WithApp("order-ops-agent")); !errors.As(err, &e) {
			t.Fatalf("pull: %v", err)
		}
		if _, err := CreateDataset(context.Background(), "x", []Record{{Input: "q"}}, WithApp("order-ops-agent")); !errors.As(err, &e) {
			t.Fatalf("create: %v", err)
		}
		if called || exp.ID() != 0 || len(fp.paths()) != 0 {
			t.Fatalf("%s: called %v id %d requests %v", missing, called, exp.ID(), fp.paths())
		}
	}
}

// A platform refusal at create returns before the first record runs.
func TestCreateRefusedBeforeTheFirstRecord(t *testing.T) {
	rec := useTracing(t)
	captureOutput(t)
	fp := newFakePlatform(t)
	usePlatform(t, fp)
	fp.queueError("experiment/create", map[string]any{"code": "evaluator_not_supported", "hint": "",
		"message": "evaluator tool_selection is span level"})
	called := false
	exp, _ := New("x", func(ctx context.Context, input any, config map[string]any) (any, error) {
		called = true
		return nil, nil
	},
		localDataset(), WithEvaluators(RemoteEvaluator("tool_selection")))
	_, err := exp.Run(context.Background())
	var e *Error
	if !errors.As(err, &e) || e.Code != "evaluator_not_supported" || e.Message != "evaluator tool_selection is span level" ||
		!strings.Contains(err.Error(), "evaluator_not_supported") {
		t.Fatalf("err %v", err)
	}
	if called || strings.Join(fp.paths(), ",") != "experiment/create" || len(experimentSpans(rec)) != 0 {
		t.Fatalf("called %v paths %v", called, fp.paths())
	}
}

// Deferred evaluators: never sent to evaluate, collected from eval/list after the last record, out of id order and
// across pages.
func TestDeferredEvaluatorsArePolledNotEvaluated(t *testing.T) {
	useTracing(t)
	_, summary := captureOutput(t)
	fp := newFakePlatform(t)
	usePlatform(t, fp)
	fp.deferred["tool_selection"] = true
	fp.items = append(fp.items, map[string]any{"item_key": "it_000000000004", "input": map[string]any{"question": "q4"}},
		map[string]any{"item_key": "it_000000000005", "input": map[string]any{"question": "q5"}})
	evalListPage = 2
	// Tasks 1 to 4 belong to q1, q2, q4, q5 (q3 fails, so it has none). Request n is the n-th eval/list call.
	fp.onEvalList = func(fp *fakePlatform, n int) {
		switch n {
		case 1: // First poll: 1 and 3 finish; the cursor can move past 1 only.
			fp.finishTasks("ok", 1, 3)
		case 3: // Second poll: 4 finishes, 2 is still running.
			fp.finishTasks("skipped", 4)
		case 5: // Third poll: 2 finishes last although its id is low.
			fp.finishTasks("ok", 2)
		}
	}
	var seenBySummary []string
	overall := NewSummaryEvaluator("overall", func(ctx context.Context, rows []Row) (any, error) {
		for _, r := range rows {
			seenBySummary = append(seenBySummary, r.Evaluations["tool_selection"].Status)
		}
		return true, nil
	})
	task := func(ctx context.Context, input any, config map[string]any) (any, error) {
		if input.(map[string]any)["question"] == "q3" {
			return nil, errors.New("boom")
		}
		return "ok", nil
	}
	ds, _ := PullDataset(context.Background(), "order-regression")
	exp, _ := New("deferred", task, ds, WithEvaluators(exactMatch(), RemoteEvaluator("answer_relevance"),
		RemoteEvaluator("tool_selection")), WithSummaryEvaluators(overall))
	res, err := exp.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range fp.bodies("experiment/evaluate") {
		if b["evaluator"] != "answer_relevance" {
			t.Fatalf("deferred evaluator sent to evaluate: %v", b)
		}
	}
	if len(fp.bodies("experiment/evaluate")) != 4 {
		t.Fatalf("evaluate calls: %d", len(fp.bodies("experiment/evaluate")))
	}
	var afterIDs []int64
	for _, b := range fp.bodies("experiment/eval/list") {
		if num64(b["experiment_id"]) != 12 || num64(b["limit"]) != 2 || b["status"] != "" {
			t.Fatalf("eval/list body: %v", b)
		}
		afterIDs = append(afterIDs, num64(b["after_id"]))
	}
	if fmt.Sprint(afterIDs) != "[0 2 1 3 1 3]" {
		t.Fatalf("after_id sequence %v", afterIDs)
	}
	paths := fp.paths()
	if paths[len(paths)-1] != "experiment/finish" || paths[len(paths)-2] != "experiment/eval/list" {
		t.Fatalf("eval/list must come between the records and finish: %v", paths)
	}
	want := map[string]string{"it_000000000001": "ok", "it_000000000002": "ok", "it_000000000003": "skipped",
		"it_000000000004": "ok", "it_000000000005": "skipped"}
	for _, r := range res.Rows {
		got := r.Evaluations["tool_selection"]
		if got.Status != want[r.ItemKey] {
			t.Fatalf("%s: %+v", r.ItemKey, got)
		}
		switch r.ItemKey {
		case "it_000000000003":
			if got.StatusReason != "task_error" {
				t.Fatalf("failed record: %+v", got)
			}
		case "it_000000000005":
			if got.StatusReason != "experiment_only_span" {
				t.Fatalf("skipped: %+v", got)
			}
		default:
			if got.Assessment != "pass" || got.DataType != "boolean" || got.Value == nil || *got.Value != 1 || got.Explanation != "right tool" {
				t.Fatalf("%s: %+v", r.ItemKey, got)
			}
		}
	}
	if strings.Join(seenBySummary, ",") != "ok,ok,skipped,ok,skipped" {
		t.Fatalf("summary evaluators must see the deferred results: %v", seenBySummary)
	}
	fin := fp.bodies("experiment/finish")[0]
	if w, ok := fin["wait_seconds"].(float64); !ok || w < 0 || num64(fin["unevaluated"]) != 0 {
		t.Fatalf("finish: %v", fin)
	}
	if res.Unevaluated != 0 {
		t.Fatalf("unevaluated %d", res.Unevaluated)
	}
	if s := summary.String(); !strings.Contains(s, "tool_selection (platform, deferred): pass 3/3 (100.0%), errors 0, skipped 1") ||
		!strings.Contains(s, "deferred evaluators: waited") || !strings.Contains(s, "0 result(s) not evaluated in time") {
		t.Fatalf("summary:\n%s", s)
	}
}

// Results still missing at the wait timeout are pending (wait_timeout) and counted, not failures.
func TestDeferredWaitTimeoutLeavesPending(t *testing.T) {
	useTracing(t)
	_, summary := captureOutput(t)
	fp := newFakePlatform(t)
	usePlatform(t, fp)
	fp.deferred["tool_selection"] = true
	pollInterval = 20 * time.Millisecond
	ds, _ := PullDataset(context.Background(), "order-regression")
	exp, _ := New("slow", answerTask, ds, WithEvaluators(RemoteEvaluator("tool_selection")))
	started := time.Now()
	res, err := exp.Run(context.Background(), WithWaitTimeout(150*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	if time.Since(started) < 150*time.Millisecond || len(fp.bodies("experiment/eval/list")) < 3 {
		t.Fatalf("did not wait: %v, %d polls", time.Since(started), len(fp.bodies("experiment/eval/list")))
	}
	for _, r := range res.Rows {
		if got := r.Evaluations["tool_selection"]; got.Status != "pending" || got.StatusReason != "wait_timeout" || got.Error != "" {
			t.Fatalf("%s: %+v", r.ItemKey, got)
		}
	}
	fin := fp.bodies("experiment/finish")[0]
	if res.Unevaluated != 3 || num64(fin["unevaluated"]) != 3 || fin["wait_seconds"].(float64) < 0.1 || res.WaitSeconds < 0.1 ||
		fin["status"] != "finished" {
		t.Fatalf("res %+v finish %v", res, fin)
	}
	if s := summary.String(); !strings.Contains(s, "no results, errors 0, pending 3") || !strings.Contains(s, "3 result(s) not evaluated in time") {
		t.Fatalf("summary:\n%s", s)
	}
}

func TestDeferredWithZeroWaitTimeoutDoesNotPoll(t *testing.T) {
	useTracing(t)
	captureOutput(t)
	fp := newFakePlatform(t)
	usePlatform(t, fp)
	fp.deferred["tool_selection"] = true
	ds, _ := PullDataset(context.Background(), "order-regression")
	exp, _ := New("nowait", answerTask, ds, WithEvaluators(RemoteEvaluator("tool_selection")))
	res, err := exp.Run(context.Background(), WithWaitTimeout(0))
	if err != nil {
		t.Fatal(err)
	}
	if len(fp.bodies("experiment/eval/list")) != 0 || res.Unevaluated != 3 || num64(fp.bodies("experiment/finish")[0]["unevaluated"]) != 3 {
		t.Fatalf("polls %d res %+v", len(fp.bodies("experiment/eval/list")), res)
	}
}

// A platform without experiment/eval/list: one warning, no more waiting, results stay pending.
func TestDeferredOnAPlatformWithoutEvalList(t *testing.T) {
	useTracing(t)
	logs, _ := captureOutput(t)
	fp := newFakePlatform(t)
	usePlatform(t, fp)
	fp.deferred["tool_selection"] = true
	fp.evalListStatus = 404
	ds, _ := PullDataset(context.Background(), "order-regression")
	exp, _ := New("old", answerTask, ds, WithEvaluators(RemoteEvaluator("tool_selection")))
	started := time.Now()
	res, err := exp.Run(context.Background(), WithWaitTimeout(30*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if time.Since(started) > 10*time.Second || len(fp.bodies("experiment/eval/list")) != 1 {
		t.Fatalf("kept waiting: %v, %d polls", time.Since(started), len(fp.bodies("experiment/eval/list")))
	}
	if res.Unevaluated != 3 || res.Rows[0].Evaluations["tool_selection"].Status != "pending" {
		t.Fatalf("res %+v", res)
	}
	if !strings.Contains(logs.String(), "does not report deferred results") {
		t.Fatalf("logs:\n%s", logs.String())
	}
}

// Transient eval/list errors are retried by the polling itself until the results arrive.
func TestDeferredPollingSurvivesTransientErrors(t *testing.T) {
	useTracing(t)
	captureOutput(t)
	fp := newFakePlatform(t)
	usePlatform(t, fp)
	fp.deferred["tool_selection"] = true
	fp.queue("experiment/eval/list", 503, nil, "")
	fp.queueError("experiment/eval/list", map[string]any{"code": "too_many_requests", "message": "slow down"})
	fp.onEvalList = func(fp *fakePlatform, n int) { fp.finishTasks("ok", 1, 2, 3) }
	ds, _ := PullDataset(context.Background(), "order-regression")
	exp, _ := New("flaky", answerTask, ds, WithEvaluators(RemoteEvaluator("tool_selection")))
	res, err := exp.Run(context.Background(), WithWaitTimeout(10*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if n := len(fp.bodies("experiment/eval/list")); n != 3 || res.Unevaluated != 0 || res.Rows[2].Evaluations["tool_selection"].Status != "ok" {
		t.Fatalf("polls %d res %+v", n, res)
	}
}

// Content on the experiment span: written with capture off, truncated at 32768 characters with the original length.
func TestExperimentSpanContent(t *testing.T) {
	rec := useTracing(t)
	captureOutput(t)
	fp := newFakePlatform(t)
	usePlatform(t, fp)
	long := strings.Repeat("y", 40000)
	fp.items = []map[string]any{{"item_key": "it_000000000001", "input": map[string]any{"question": "<b>&"}, "expected_output": "x"},
		{"item_key": "it_000000000002", "input": long, "expected_output": nil}}
	task := func(ctx context.Context, input any, config map[string]any) (any, error) {
		var out any = map[string]any{"answer": "mail a@b.com"}
		err := flashcatgenai.Workflow(ctx, "inner", func(ctx context.Context) error { return nil })
		return out, err
	}
	ds, _ := PullDataset(context.Background(), "order-regression")
	exp, _ := New("content", task, ds)
	if _, err := exp.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	spans := map[string]map[string]attribute.Value{}
	for _, s := range experimentSpans(rec) {
		a := attrs(s)
		spans[a["flashcat.dataset.item_id"].AsString()] = a
	}
	first := spans["it_000000000001"]
	if got := firstText(t, first["gen_ai.input.messages"].AsString()); got != `{"question":"<b>&"}` {
		t.Fatalf("input %q", got)
	}
	if got := firstText(t, first["gen_ai.output.messages"].AsString()); got != `{"answer":"mail a@b.com"}` {
		t.Fatalf("output %q", got)
	}
	if _, ok := first["flashcat.content_truncated"]; ok {
		t.Fatal("short content marked truncated")
	}
	l := spans["it_000000000002"]
	text := firstText(t, l["gen_ai.input.messages"].AsString())
	if text != strings.Repeat("y", 32768)+"…[truncated]" || l["flashcat.content.input_chars"].AsInt64() != 40000 ||
		!l["flashcat.content_truncated"].AsBool() {
		t.Fatalf("truncation: len %d chars %v", len(text), l["flashcat.content.input_chars"])
	}
	inner := 0
	for _, s := range rec.Ended() {
		if attrs(s)["gen_ai.operation.name"].AsString() == "invoke_workflow" {
			inner++
			a := attrs(s)
			if _, ok := a["gen_ai.input.messages"]; ok {
				t.Fatal("spans inside the task must follow the content switch")
			}
			if a["flashcat.experiment.id"].AsString() != "12" {
				t.Fatalf("inner span marks: %v", a)
			}
		}
	}
	if inner != 2 {
		t.Fatalf("inner spans: %d", inner)
	}
}

// Local and summary evaluators: errors and panics are recorded, not raised; they run under the experiment marks.
func TestEvaluatorErrorsAndMarks(t *testing.T) {
	rec := useTracing(t)
	logs, _ := captureOutput(t)
	fp := newFakePlatform(t)
	usePlatform(t, fp)
	tr := otel.Tracer("judge")
	failing := NewEvaluator("failing", func(ctx context.Context, input, output, expected any) (any, error) {
		return nil, errors.New("judge down")
	})
	panicking := NewEvaluator("panicking", func(ctx context.Context, input, output, expected any) (any, error) { panic("oops") })
	judged := NewEvaluator("judged", func(ctx context.Context, input, output, expected any) (any, error) {
		_, s := tr.Start(ctx, "judge-call")
		s.End()
		return map[string]any{"value": 0.75, "assessment": "pass", "explanation": "close"}, nil
	})
	sum := NewSummaryEvaluator("bad_summary", func(ctx context.Context, rows []Row) (any, error) { return nil, nil })
	exp, _ := New("evals", answerTask, localDataset(), WithEvaluators(failing, panicking, judged), WithSummaryEvaluators(sum))
	res, err := exp.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ev := res.Rows[0].Evaluations
	if ev["failing"].Status != "error" || ev["failing"].Error != "judge down" || ev["panicking"].Error != "panic: oops" ||
		ev["judged"].DataType != "numeric" || *ev["judged"].Value != 0.75 || ev["judged"].Assessment != "pass" {
		t.Fatalf("evaluations: %+v", ev)
	}
	recs := fp.bodies("experiment/record/add")[0]["records"].([]any)
	jsonEq(t, recs[0].(map[string]any)["evaluations"], `[
		{"name": "failing", "data_type": "", "value": null, "label": "", "assessment": "", "explanation": "", "error": "judge down"},
		{"name": "panicking", "data_type": "", "value": null, "label": "", "assessment": "", "explanation": "", "error": "panic: oops"},
		{"name": "judged", "data_type": "numeric", "value": 0.75, "label": "", "assessment": "pass", "explanation": "close", "error": ""}]`)
	if res.SummaryEvaluations["bad_summary"].Error != "unsupported return type" ||
		len(fp.bodies("experiment/finish")[0]["summary_evaluations"].([]any)) != 0 {
		t.Fatalf("summary: %+v", res.SummaryEvaluations)
	}
	if !strings.Contains(logs.String(), "summary evaluator bad_summary failed") {
		t.Fatalf("logs:\n%s", logs.String())
	}
	for _, s := range rec.Ended() {
		if s.Name() == "judge-call" {
			a := attrs(s)
			// A separate trace with the experiment's marks, so it stays out of production views.
			if s.Parent().IsValid() || a["flashcat.experiment.id"].AsString() != "12" || a["flashcat.dataset.item_id"].AsString() != "it_000000000001" {
				t.Fatalf("judge span: parent %v attrs %v", s.Parent(), a)
			}
			return
		}
	}
	t.Fatal("judge span missing")
}

func TestRunAndNewValidation(t *testing.T) {
	useTracing(t)
	captureOutput(t)
	ds := localDataset()
	task := func(ctx context.Context, input any, config map[string]any) (any, error) { return input, nil }
	exp, err := New("x", task, ds)
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range []Option{WithRuns(21), WithRuns(0), WithMaxConcurrency(0), WithSampleSize(-1), WithWaitTimeout(-time.Second)} {
		if _, err := exp.Run(context.Background(), o); err == nil {
			t.Fatal("invalid run option accepted")
		}
	}
	cases := []struct {
		name string
		task Task
		ds   *Dataset
		opts []Option
		want string
	}{
		{strings.Repeat("x", 129), task, ds, nil, "128"},
		{"x", nil, ds, nil, "task"},
		{"x", task, &Dataset{Name: "local"}, nil, "PullDataset"},
		{"x", task, ds, []Option{WithConfig(map[string]any{"k": strings.Repeat("v", 17000)})}, "16384"},
		{"x", task, ds, []Option{WithConfig(map[string]any{"ch": make(chan int)})}, "JSON"},
		{"x", task, ds, []Option{WithEvaluators(exactMatch(), NewEvaluator("Exact Match", func(context.Context, any, any, any) (any, error) { return true, nil }))}, "exact_match"},
		{"x", task, ds, []Option{WithEvaluators(exactMatch(), RemoteEvaluator("exact_match"))}, "exact_match"},
		{"x", task, ds, []Option{WithEvaluators(RemoteEvaluator(" "))}, "RemoteEvaluator"},
		{"x", task, ds, []Option{WithEvaluators(NewEvaluator("__1", func(context.Context, any, any, any) (any, error) { return true, nil }))}, "no letters"},
		{"x", task, ds, []Option{WithEvaluators(Evaluator{})}, "evaluators take"},
		{"x", task, ds, []Option{WithSummaryEvaluators(NewSummaryEvaluator("s", nil))}, "no function"},
		{"x", task, ds, []Option{WithMode("linked")}, "WithMode"},
		{"x", task, ds, []Option{WithEvaluators(RemoteEvaluator("answer_relevance").WithSpec(EvaluatorSpec{DataType: "numeric"}))}, "WithSpec"},
	}
	for _, c := range cases {
		if _, err := New(c.name, c.task, c.ds, c.opts...); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("New(%q…): %v, want %q", c.name[:1], err, c.want)
		}
	}
}

// ---- Scenarios with fresh global OTel state ----

func init() {
	scenarios["disabled"] = func() any {
		called := false
		exp, _ := New("x", func(ctx context.Context, input any, config map[string]any) (any, error) {
			called = true
			return nil, nil
		}, localDataset())
		_, err := exp.Run(context.Background())
		var e *Error
		errors.As(err, &e)
		code := ""
		if e != nil {
			code = e.Code
		}
		return map[string]any{"code": code, "err": fmt.Sprint(err), "called": called}
	}
	scenarios["no_sdk_provider"] = func() any {
		otel.SetTracerProvider(noop.NewTracerProvider())
		exp, _ := New("x", func(ctx context.Context, input any, config map[string]any) (any, error) { return nil, nil }, localDataset())
		_, err := exp.Run(context.Background())
		var e *Error
		errors.As(err, &e)
		code := ""
		if e != nil {
			code = e.Code
		}
		return map[string]any{"code": code}
	}
	scenarios["runner_initializes"] = func() any {
		summaryOut = &syncBuffer{}
		var spanCtx trace.SpanContext
		exp, _ := New("x", func(ctx context.Context, input any, config map[string]any) (any, error) {
			spanCtx = trace.SpanContextFromContext(ctx)
			return "ok", nil
		}, localDataset())
		res, err := exp.Run(context.Background(), WithWaitTimeout(0))
		d := flashcatgenai.GetDiagnostics()
		out := map[string]any{"err": fmt.Sprint(err), "valid": spanCtx.IsValid(), "service": d.ServiceName, "problems": d.Problems}
		if res != nil {
			out["trace_id"] = res.Rows[0].TraceID
		}
		return out
	}
}

func TestDisabledSDKCreatesNothing(t *testing.T) {
	fp := newFakePlatform(t)
	for _, k := range []string{"FLASHCAT_DISABLED", "OTEL_SDK_DISABLED"} {
		out := runScenario(t, "disabled", map[string]string{envPlatformURL: fp.url(), envUserToken: testToken, k: "true",
			"FLASHCAT_SERVICE_NAME": "order-ops-agent"})
		if out["code"] != "sdk_disabled" || out["called"] != false || !strings.Contains(out["err"].(string), "disabled") {
			t.Fatalf("%s: %v", k, out)
		}
	}
	if len(fp.paths()) != 0 {
		t.Fatalf("requests: %v", fp.paths())
	}
}

func TestNoSDKTracerProviderCreatesNothing(t *testing.T) {
	fp := newFakePlatform(t)
	out := runScenario(t, "no_sdk_provider", map[string]string{envPlatformURL: fp.url(), envUserToken: testToken,
		"FLASHCAT_SERVICE_NAME": "order-ops-agent"})
	if out["code"] != "no_tracing" || len(fp.paths()) != 0 {
		t.Fatalf("out %v requests %v", out, fp.paths())
	}
}

func TestRunnerInitializesTheSDK(t *testing.T) {
	fp := newFakePlatform(t)
	out := runScenario(t, "runner_initializes", map[string]string{envPlatformURL: fp.url(), envUserToken: testToken,
		"FLASHCAT_SERVICE_NAME": "order-ops-agent", "FLASHCAT_ENVIRONMENT": "exp-test"})
	if out["err"] != "<nil>" || out["valid"] != true || out["service"] != "order-ops-agent" {
		t.Fatalf("out %v", out)
	}
	if tid, _ := out["trace_id"].(string); len(tid) != 32 || tid == strings.Repeat("0", 32) {
		t.Fatalf("trace id %v", out["trace_id"])
	}
	for _, p := range out["problems"].([]any) {
		if strings.Contains(p.(string), "init") {
			t.Fatalf("SDK not initialized: %v", out["problems"])
		}
	}
	if strings.Join(fp.paths(), ",") != "experiment/create,experiment/record/add,experiment/finish" {
		t.Fatalf("paths %v", fp.paths())
	}
}
