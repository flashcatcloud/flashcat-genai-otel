package experiments

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/baggage"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"

	"github.com/flashcatcloud/flashcat-genai-otel/go/internal/expctx"
)

const attrExec = "flashcat.experiment.exec"

// keys returns the sorted keys of m that are not in omit, joined with commas.
func keys[V any](m map[string]V, omit ...string) string {
	var out []string
	for k := range m {
		if !slices.Contains(omit, k) {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return strings.Join(out, ",")
}

// What each mode reports: an experiment without a mode is reported as before the modes existed, and so is an explicit
// in-process one apart from the mode itself. The other two are linked by the marks.
func TestWhatEachModeReports(t *testing.T) {
	const (
		createKeys   = "app,code_ref,config,dataset_id,dataset_version,description,env,evaluators,items,name,runs,sdk"
		recordKeys   = "duration_ms,error,evaluations,item_key,run_index,status"
		evaluateKeys = "evaluator,experiment_id,input,item_key,output,run_index"
		spanKeys     = "flashcat.dataset.item_id,flashcat.dataset.name,flashcat.experiment.id,flashcat.experiment.name," +
			"flashcat.experiment.run_index,flashcat.genai.root,flashcat.span.kind,gen_ai.input.messages"
	)
	for _, mode := range []string{"", ModeInproc, ModeLocal, ModeRemote} {
		t.Run("mode="+mode, func(t *testing.T) {
			rec := useTracing(t)
			logs, _ := captureOutput(t)
			fp := newFakePlatform(t)
			usePlatform(t, fp)
			fp.deferred["tool_selection"] = true
			fp.onEvalList = func(fp *fakePlatform, _ int) { fp.finishTasks("ok", 1, 2, 3, 4) }
			byMark := mode == ModeLocal || mode == ModeRemote

			ds, err := PullDataset(context.Background(), "order-regression")
			if err != nil {
				t.Fatal(err)
			}
			task := func(ctx context.Context, input any, _ map[string]any) (any, error) {
				_, call := otel.Tracer("app").Start(ctx, "call-service")
				defer call.End()
				if input.(map[string]any)["question"] == "q3" {
					return nil, errors.New("boom")
				}
				return "ok", nil
			}
			judge := NewEvaluator("judge", func(ctx context.Context, _, _, _ any) (any, error) {
				_, s := otel.Tracer("app").Start(ctx, "judge-call")
				s.End()
				return true, nil
			})
			opts := []Option{WithEvaluators(judge, RemoteEvaluator("answer_relevance"), RemoteEvaluator("tool_selection"))}
			if mode != "" {
				opts = append(opts, WithMode(mode))
			}
			exp, err := New("modes", task, ds, opts...)
			if err != nil {
				t.Fatal(err)
			}
			res, err := exp.Run(context.Background(), WithRuns(2), WithMaxConcurrency(2))
			if err != nil {
				t.Fatal(err)
			}

			create := fp.bodies("experiment/create")[0]
			if got := keys(create, "mode"); got != createKeys {
				t.Fatalf("create: %s", got)
			}
			if got, given := create["mode"]; given != (mode != "") || given && got != mode {
				t.Fatalf("mode: %v", got)
			}
			jsonEq(t, create["evaluators"], `[{"name": "judge", "kind": "local"}, {"name": "answer_relevance", "kind": "platform"},
				{"name": "tool_selection", "kind": "platform"}]`)

			records := 0
			for _, b := range fp.bodies("experiment/record/add") {
				for _, x := range b["records"].([]any) {
					records++
					m := x.(map[string]any)
					if got := keys(m, "attempt", "link", "output", "trace_id", "span_id"); got != recordKeys {
						t.Fatalf("record: %s", got)
					}
					if byMark {
						if m["attempt"] != 1.0 || m["link"] != "mark" || m["trace_id"] != nil || m["span_id"] != nil {
							t.Fatalf("record linked by the marks: %v", m)
						}
						want := any("ok")
						if m["status"] == "error" {
							want = nil
						}
						if output, ok := m["output"]; !ok || output != want {
							t.Fatalf("output: %v", m)
						}
					} else if keys(m, "trace_id", "span_id") != recordKeys || m["trace_id"] == nil || m["span_id"] == nil {
						t.Fatalf("record linked by trace: %v", m)
					}
				}
			}
			evaluates := fp.bodies("experiment/evaluate")
			if records != 6 || len(evaluates) != 4 {
				t.Fatalf("%d records, %d evaluate calls", records, len(evaluates))
			}
			for _, b := range evaluates {
				if byMark {
					if keys(b, "attempt") != evaluateKeys || b["attempt"] != 1.0 {
						t.Fatalf("evaluate by the marks: %v", b)
					}
				} else if keys(b, "trace_id", "span_id") != evaluateKeys || b["trace_id"] == nil || b["span_id"] == nil {
					t.Fatalf("evaluate by trace: %v", b)
				}
			}

			roots := map[string]sdktrace.ReadOnlySpan{}
			for _, s := range experimentSpans(rec) {
				roots[s.SpanContext().TraceID().String()] = s
				a := attrs(s)
				if got := keys(a, "gen_ai.output.messages", attrExec); got != spanKeys {
					t.Fatalf("experiment span: %s", got)
				}
				want := ""
				if byMark {
					want = fmt.Sprintf("%d.1", a["flashcat.experiment.run_index"].AsInt64())
				}
				if v, ok := a[attrExec]; ok != byMark || v.AsString() != want {
					t.Fatalf("execution number %q, want %q", v.AsString(), want)
				}
			}
			if len(roots) != 6 || len(res.Rows) != 6 {
				t.Fatalf("%d experiment spans, %d rows", len(roots), len(res.Rows))
			}
			for _, r := range res.Rows { // Rows keep the experiment span's IDs, and deferred evaluators work in every mode.
				if roots[r.TraceID] == nil || r.Error == "" && r.Evaluations["tool_selection"].Status != "ok" {
					t.Fatalf("row: %+v", r)
				}
			}
			const marks = "flashcat.dataset.item_id,flashcat.experiment.id"
			calls, judges := 0, 0
			for _, s := range rec.Ended() {
				a, root := attrs(s), roots[s.SpanContext().TraceID().String()]
				switch s.Name() {
				case "call-service":
					calls++
					if keys(a, attrExec) != marks || a[attrExec].Emit() != attrs(root)[attrExec].Emit() ||
						a["flashcat.dataset.item_id"] != attrs(root)["flashcat.dataset.item_id"] {
						t.Fatalf("span of the task: %v", a)
					}
				case "judge-call": // In every mode: marked, but not as part of the tested run.
					judges++
					if root != nil || keys(a) != marks {
						t.Fatalf("span of an evaluator: %v", a)
					}
				}
			}
			if calls != 6 || judges != 4 {
				t.Fatalf("%d task spans, %d evaluator spans", calls, judges)
			}
			// The warning about the application's own spans applies only when it runs in this process.
			if strings.Contains(logs.String(), "content capture is off") == byMark {
				t.Fatalf("logs:\n%s", logs.String())
			}
		})
	}
}

func TestMarksInsideAndOutsideTheTask(t *testing.T) {
	for _, mode := range []string{ModeInproc, ModeRemote} {
		t.Run(mode, func(t *testing.T) {
			rec := useTracing(t)
			captureOutput(t)
			fp := newFakePlatform(t)
			usePlatform(t, fp)

			type look struct {
				mark   Mark
				ok     bool
				header http.Header
				trace  string
			}
			var mu sync.Mutex
			var inside, outside []look
			see := func(to *[]look, ctx context.Context) {
				l := look{header: http.Header{}, trace: trace.SpanContextFromContext(ctx).TraceID().String()}
				l.mark, l.ok = MarkFromContext(ctx)
				InjectHeaders(ctx, l.header)
				mu.Lock()
				defer mu.Unlock()
				*to = append(*to, l)
			}

			ds, err := PullDataset(context.Background(), "order-regression")
			if err != nil {
				t.Fatal(err)
			}
			task := func(ctx context.Context, _ any, _ map[string]any) (any, error) {
				ctx, nested := otel.Tracer("app").Start(ctx, "nested") // The headers name the experiment span, whatever span is current.
				defer nested.End()
				done := make(chan struct{})
				go func() {
					defer close(done)
					see(&inside, ctx)
				}()
				<-done
				see(&outside, context.Background())
				return "ok", nil
			}
			judge := NewEvaluator("judge", func(ctx context.Context, _, _, _ any) (any, error) {
				see(&outside, ctx)
				return true, nil
			})
			overall := NewSummaryEvaluator("overall", func(ctx context.Context, _ []Row) (any, error) {
				see(&outside, ctx)
				return true, nil
			})
			exp, err := New("marks", task, ds, WithEvaluators(judge), WithSummaryEvaluators(overall), WithMode(mode))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := exp.Run(context.Background(), WithRuns(2), WithMaxConcurrency(4)); err != nil {
				t.Fatal(err)
			}

			if len(inside) != 6 || len(outside) != 13 { // Outside: 6 in tasks without their ctx, 6 in evaluators, 1 in the summary evaluator.
				t.Fatalf("%d inside, %d outside", len(inside), len(outside))
			}
			for _, l := range outside {
				if l.ok || l.mark != (Mark{}) || len(l.header) != 0 {
					t.Fatalf("outside the task: %+v", l)
				}
			}
			roots := map[string]sdktrace.ReadOnlySpan{}
			for _, s := range experimentSpans(rec) {
				roots[s.SpanContext().TraceID().String()] = s
			}
			for _, l := range inside {
				s := roots[l.trace]
				if s == nil {
					t.Fatalf("no experiment span for %+v", l)
				}
				item, run := attrs(s)["flashcat.dataset.item_id"].AsString(), int(attrs(s)["flashcat.experiment.run_index"].AsInt64())
				if want := (Mark{ExperimentID: "12", ItemKey: item, Exec: fmt.Sprintf("%d.1", run), RunIndex: run}); !l.ok || l.mark != want {
					t.Fatalf("mark %+v, want %+v", l.mark, want)
				}
				// The same baggage value as `flashcat_exp.py mark --format baggage` prints.
				want := fmt.Sprintf("flashcat.experiment.id=12,flashcat.dataset.item_id=%s,flashcat.experiment.exec=%d.1", item, run)
				parent := fmt.Sprintf("00-%s-%s-", l.trace, s.SpanContext().SpanID())
				if len(l.header) != 2 || l.header.Get("baggage") != want || !strings.HasPrefix(l.header.Get("traceparent"), parent) {
					t.Fatalf("headers %v, want baggage %q and traceparent %q", l.header, want, parent)
				}
			}
		})
	}
}

func TestInjectHeadersKeepsOtherBaggage(t *testing.T) {
	sc := trace.NewSpanContext(trace.SpanContextConfig{TraceID: trace.TraceID{1}, SpanID: trace.SpanID{2}, TraceFlags: trace.FlagsSampled})
	ctx := taskContext(trace.ContextWithSpanContext(context.Background(), sc), newMark("12", "it_000000000001", 2), true)
	h := http.Header{}
	h.Add("baggage", "tenant=a, flashcat.experiment.id=99")
	h.Add("baggage", "region=cn;p=1")
	for range 2 { // The second call repeats nothing.
		InjectHeaders(ctx, h)
	}
	want := "tenant=a,region=cn;p=1,flashcat.experiment.id=12,flashcat.dataset.item_id=it_000000000001,flashcat.experiment.exec=2.1"
	if got := h.Values("baggage"); len(got) != 1 || got[0] != want {
		t.Fatalf("baggage %q, want %q", got, want)
	}
	InjectHeaders(ctx, nil) // Nothing to set: no panic.

	// The service reads the same marks and continues the experiment span's trace.
	got := propagation.NewCompositeTextMapPropagator(propagation.TraceContext{}, propagation.Baggage{}).
		Extract(context.Background(), propagation.HeaderCarrier(h))
	bag := baggage.FromContext(got)
	if bag.Member("flashcat.experiment.id").Value() != "12" || bag.Member("flashcat.dataset.item_id").Value() != "it_000000000001" ||
		bag.Member(attrExec).Value() != "2.1" || bag.Member("tenant").Value() != "a" {
		t.Fatalf("extracted baggage: %s", bag)
	}
	if p := trace.SpanContextFromContext(got); p.TraceID() != sc.TraceID() || p.SpanID() != sc.SpanID() || !p.IsSampled() || !p.IsRemote() {
		t.Fatalf("extracted parent: %+v", p)
	}
}

func TestRegistrationAndEvaluatorSpecsGoToCreate(t *testing.T) {
	useTracing(t)
	captureOutput(t)
	fp := newFakePlatform(t)
	usePlatform(t, fp)
	task := func(context.Context, any, map[string]any) (any, error) { return "x", nil }
	rootCause := NewEvaluator("Root Cause", func(context.Context, any, any, any) (any, error) { return "correct", nil }).
		WithSpec(EvaluatorSpec{DataType: "categorical", Revision: "r1", JudgeModel: "judge-1",
			Labels: []Label{{Key: "wrong", Pass: Bool(false)}, {Key: "partial"}, {Key: "correct", Pass: Bool(true)}}})
	steps := NewEvaluator("steps", func(context.Context, any, any, any) (any, error) { return 3, nil }).
		WithSpec(EvaluatorSpec{DataType: "numeric", HigherIsBetter: Bool(false), MinDelta: 0.05})
	exp, err := New("prompt-v2", task, localDataset(), WithEvaluators(rootCause, steps, exactMatch()), WithMode(ModeRemote),
		WithBatch("1230-prompt-v2"), WithBaseline(true), WithDeclared(Declared{PromptVersion: "triage@v2", Model: "m1"}),
		WithRule("correct up, no regressions"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := exp.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	create := fp.bodies("experiment/create")[0]
	jsonEq(t, map[string]any{"mode": create["mode"], "batch": create["batch"], "baseline": create["baseline"],
		"declared": create["declared"], "rule": create["rule"], "evaluators": create["evaluators"]}, `{"mode": "remote",
		"batch": "1230-prompt-v2", "baseline": true, "declared": {"prompt_version": "triage@v2", "model": "m1"},
		"rule": "correct up, no regressions", "evaluators": [
			{"name": "root_cause", "kind": "local", "data_type": "categorical", "revision": "r1", "judge_model": "judge-1",
			 "labels": [{"key": "wrong", "pass": false}, {"key": "partial"}, {"key": "correct", "pass": true}]},
			{"name": "steps", "kind": "local", "data_type": "numeric", "higher_is_better": false, "min_delta": 0.05},
			{"name": "exact_match", "kind": "local"}]}`)
	// Specs do not change how results are reported.
	record := fp.bodies("experiment/record/add")[0]["records"].([]any)[0].(map[string]any)
	jsonEq(t, record["evaluations"], `[
		{"name": "root_cause", "data_type": "categorical", "value": null, "label": "correct", "assessment": "", "explanation": "", "error": ""},
		{"name": "steps", "data_type": "numeric", "value": 3, "label": "", "assessment": "", "explanation": "", "error": ""},
		{"name": "exact_match", "data_type": "boolean", "value": false, "label": "", "assessment": "fail", "explanation": "", "error": ""}]`)
}

// The output of a record goes through the experiment span's serialization, truncation and masking, and stays valid JSON.
func TestReportedOutput(t *testing.T) {
	useTracing(t) // Initializes the SDK, whose masking rules apply.
	long := strings.Repeat("中", 40000)
	for _, c := range []struct {
		value any
		want  string
	}{
		{nil, `null`},
		{5, `5`},
		{false, `false`},
		{map[string]any{"answer": "mail a@b.com", "steps": 3}, `{"answer":"mail [REDACTED:email]","steps":3}`},
		{json.RawMessage(`{"id":6222021234567890}`), `{"id":[REDACTED:bank_card]}`}, // Masking broke the JSON: the text goes out.
		{`{"a": 1}`, `{"a": 1}`},
		{"call 13800138000", `call [REDACTED:phone]`},
		{long, strings.Repeat("中", 32768) + truncatedMark},
		{[]string{long}, `["` + strings.Repeat("中", 32766) + truncatedMark},
	} {
		got := reportedOutput(c.value)
		if !json.Valid(got) {
			t.Fatalf("not JSON: %.80s", got)
		}
		text := string(got)
		_ = json.Unmarshal(got, &text) // A string is compared by its text.
		if text != c.want {
			t.Fatalf("%.40v: got %.80s, want %.80s", c.value, text, c.want)
		}
		// The span has the same text before the export pipeline masks it.
		span := firstText(t, contentAttrs(c.value, true)[0].Value.AsString())
		if masked, _ := expctx.Mask(span); masked != text {
			t.Fatalf("%.40v: span %.80s, record %.80s", c.value, masked, text)
		}
	}
	if got := string(reportedOutput(`{"a": 1}`)); got != `"{\"a\": 1}"` {
		t.Fatalf("a string stays a string: %s", got)
	}

	if got, ok := shorterOutput(textJSON(strings.Repeat("x", 400) + truncatedMark)); !ok || string(got) != `"`+strings.Repeat("x", 200)+truncatedMark+`"` {
		t.Fatalf("shorter: %s", got)
	}
	for _, raw := range []json.RawMessage{nil, json.RawMessage("null"), textJSON(strings.Repeat("x", 100))} {
		if got, ok := shorterOutput(raw); ok {
			t.Fatalf("nothing left to cut in %s, got %s", raw, got)
		}
	}
}

func TestAnOutputOverThePlatformLimitIsCutNotLost(t *testing.T) {
	useTracing(t)
	logs, summary := captureOutput(t)
	fp := newFakePlatform(t)
	usePlatform(t, fp)
	fp.maxOutput = 1024
	ds, err := PullDataset(context.Background(), "order-regression")
	if err != nil {
		t.Fatal(err)
	}
	answers := map[string]any{"q1": "short", "q2": strings.Repeat("中", 5000), "q3": map[string]any{"k": strings.Repeat("y", 3000)}}
	exp, err := New("limits", func(_ context.Context, input any, _ map[string]any) (any, error) {
		return answers[input.(map[string]any)["question"].(string)], nil
	}, ds, WithMode(ModeLocal))
	if err != nil {
		t.Fatal(err)
	}
	res, err := exp.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	sent, final := map[string]int{}, map[string]any{}
	for _, b := range fp.bodies("experiment/record/add") {
		for _, x := range b["records"].([]any) {
			m := x.(map[string]any)
			key := m["item_key"].(string)
			sent[key]++
			final[key] = m["output"]
		}
	}
	if final["it_000000000001"] != "short" || sent["it_000000000001"] != 1 { // Only the rejected ones are sent again.
		t.Fatalf("%v, sent %v", final["it_000000000001"], sent)
	}
	for key, head := range map[string]string{"it_000000000002": "中", "it_000000000003": `{"k":"yyy`} {
		output, _ := final[key].(string)
		b, _ := marshalJSON(output)
		if !strings.HasPrefix(output, head) || !strings.HasSuffix(output, truncatedMark) || strings.Count(output, "[truncated]") != 1 ||
			!utf8.ValidString(output) || len(b) > 1024 || len(b) <= 512 {
			t.Fatalf("%s: %d bytes, %.60s", key, len(b), output)
		}
	}
	if out := logs.String() + summary.String(); strings.Contains(out, "rejected") || strings.Contains(out, "could not be reported") {
		t.Fatal(out)
	}
	if res.Rows[1].Output != answers["q2"] { // Rows keep the task's return value.
		t.Fatalf("row output: %.60v", res.Rows[1].Output)
	}
}

func TestAPartialRunNamesItsSamples(t *testing.T) {
	for _, mode := range []string{"", ModeInproc, ModeRemote} {
		t.Run("mode="+mode, func(t *testing.T) {
			useTracing(t)
			captureOutput(t)
			fp := newFakePlatform(t)
			usePlatform(t, fp)
			pullDataset := func() *Dataset {
				ds, err := PullDataset(context.Background(), "order-regression")
				if err != nil {
					t.Fatal(err)
				}
				return ds
			}
			// create runs ds and returns the body of its experiment/create.
			create := func(ds *Dataset, opts ...Option) map[string]any {
				task := func(context.Context, any, map[string]any) (any, error) { return "x", nil }
				var defs []Option
				if mode != "" {
					defs = append(defs, WithMode(mode))
				}
				exp, err := New("part", task, ds, defs...)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := exp.Run(context.Background(), opts...); err != nil {
					t.Fatal(err)
				}
				bodies := fp.bodies("experiment/create")
				return bodies[len(bodies)-1]
			}
			ds := pullDataset()
			for _, n := range []int{0, 3, 4} {
				if b := create(ds, WithSampleSize(n)); b["items"] != 3.0 || b["item_keys"] != nil {
					t.Fatalf("full run, sample size %d: %v", n, b)
				}
			}
			b := create(ds, WithSampleSize(2))
			jsonEq(t, []any{b["items"], b["item_keys"]}, `[2, ["it_000000000001", "it_000000000002"]]`)
			ds.Records = ds.Records[1:]
			b = create(ds)
			jsonEq(t, []any{b["items"], b["item_keys"]}, `[2, ["it_000000000002", "it_000000000003"]]`)

			fp.skipped = 1 // The platform left a sample out of the pull: a full run of what was pulled is partial too.
			b = create(pullDataset())
			jsonEq(t, []any{b["items"], b["item_keys"]}, `[3, ["it_000000000001", "it_000000000002", "it_000000000003"]]`)
		})
	}
}
