package flashcatgenai

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/baggage"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/flashcatcloud/flashcat-genai-otel/go/internal/expctx"
)

const testItem = "it_000000000001"

// wantMarks checks the three experiment marks on a span. An empty string means the attribute must be absent.
func wantMarks(t *testing.T, s sdktrace.ReadOnlySpan, experimentID, itemKey, exec string) {
	t.Helper()
	m := attrMap(s)
	for _, kv := range [][2]string{{expctx.AttrExperimentID, experimentID}, {expctx.AttrItemID, itemKey}, {expctx.AttrExec, exec}} {
		got, present := m[kv[0]]
		if got.AsString() != kv[1] || present != (kv[1] != "") {
			t.Fatalf("%s: %s = %q (present %v), want %q", s.Name(), kv[0], got.AsString(), present, kv[1])
		}
	}
}

func markBaggage(t *testing.T, ctx context.Context, kv ...string) context.Context {
	t.Helper()
	bag := baggage.FromContext(ctx)
	for i := 0; i < len(kv); i += 2 {
		m, err := baggage.NewMemberRaw(kv[i], kv[i+1])
		if err != nil {
			t.Fatal(err)
		}
		if bag, err = bag.SetMember(m); err != nil {
			t.Fatal(err)
		}
	}
	return baggage.ContextWithBaggage(ctx, bag)
}

func startEnd(ctx context.Context, name string, attrs ...attribute.KeyValue) {
	_, s := otel.Tracer("other.lib").Start(ctx, name, trace.WithAttributes(attrs...))
	s.End()
}

func TestBaggageMarksIgnoredByDefault(t *testing.T) {
	rec := useRecorder(t, false)
	startEnd(markBaggage(t, context.Background(), expctx.AttrExperimentID, "12", expctx.AttrItemID, testItem, expctx.AttrExec, "2.1"), "s")
	wantMarks(t, spanByName(t, rec, "s"), "", "", "")
}

func TestBaggageMarksAccepted(t *testing.T) {
	long := strings.Repeat("a", 65)
	for _, tc := range []struct {
		name                          string
		baggage                       []string
		experimentID, itemKey, execNo string
	}{
		{"all three", []string{expctx.AttrExperimentID, "12", expctx.AttrItemID, testItem, expctx.AttrExec, "2.1"}, "12", testItem, "2.1"},
		{"no execution number", []string{expctx.AttrExperimentID, "12", expctx.AttrItemID, testItem}, "12", testItem, ""},
		{"exec from 0", []string{expctx.AttrExperimentID, "12", expctx.AttrItemID, testItem, expctx.AttrExec, "0.1"}, "12", testItem, ""},
		{"exec leading zero", []string{expctx.AttrExperimentID, "12", expctx.AttrItemID, testItem, expctx.AttrExec, "1.01"}, "12", testItem, ""},
		{"exec too long", []string{expctx.AttrExperimentID, "12", expctx.AttrItemID, testItem, expctx.AttrExec, "10000.1"}, "12", testItem, ""},
		{"exec one part", []string{expctx.AttrExperimentID, "12", expctx.AttrItemID, testItem, expctx.AttrExec, "2"}, "12", testItem, ""},
		{"no item key", []string{expctx.AttrExperimentID, "12", expctx.AttrExec, "2.1"}, "", "", ""},
		{"no experiment ID", []string{expctx.AttrItemID, testItem, expctx.AttrExec, "2.1"}, "", "", ""},
		{"experiment ID not a number", []string{expctx.AttrExperimentID, "exp-1", expctx.AttrItemID, testItem}, "", "", ""},
		{"item key too long", []string{expctx.AttrExperimentID, "12", expctx.AttrItemID, long}, "", "", ""},
		{"unrelated baggage", []string{"user.id", "u-1"}, "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := useProcessor(t, false, sessionProcessor{acceptExperiment: true})
			ctx, root := otel.Tracer("other.lib").Start(markBaggage(t, context.Background(), tc.baggage...), "root")
			startEnd(ctx, "child")
			root.End()
			for _, name := range []string{"root", "child"} {
				wantMarks(t, spanByName(t, rec, name), tc.experimentID, tc.itemKey, tc.execNo)
			}
		})
	}
}

func TestExistingMarksWinOverBaggage(t *testing.T) {
	rec := useProcessor(t, false, sessionProcessor{acceptExperiment: true})
	other := markBaggage(t, context.Background(), expctx.AttrExperimentID, "99", expctx.AttrItemID, "it_other", expctx.AttrExec, "9.9")

	startEnd(WithExperimentMark(other, "12", testItem, "2.1"), "explicit")
	// The runner's marks have no execution number and must not get one from baggage. Neither must its summary scope.
	startEnd(expctx.With(other, "12", testItem), "runner")
	startEnd(expctx.With(other, "12", ""), "summary")
	// Marks inherited from an in-process parent win too, also when that parent has no execution number.
	_, parent := otel.Tracer("other.lib").Start(context.Background(), "parent",
		trace.WithAttributes(attribute.String(expctx.AttrExperimentID, "7"), attribute.String(expctx.AttrItemID, "it_x")))
	startEnd(trace.ContextWithSpan(other, parent), "inherited")
	parent.End()
	// A span that starts with its own mark is not completed from baggage.
	startEnd(other, "own", attribute.String(expctx.AttrExperimentID, "5"))

	wantMarks(t, spanByName(t, rec, "explicit"), "12", testItem, "2.1")
	wantMarks(t, spanByName(t, rec, "runner"), "12", testItem, "")
	wantMarks(t, spanByName(t, rec, "summary"), "12", "", "")
	wantMarks(t, spanByName(t, rec, "inherited"), "7", "it_x", "")
	wantMarks(t, spanByName(t, rec, "own"), "5", "", "")
}

func TestExecutionNumberInheritedWithItsMarks(t *testing.T) {
	rec := useRecorder(t, false)
	_, parent := otel.Tracer("other.lib").Start(WithExperimentMark(context.Background(), "12", testItem, "2.1"), "parent")
	bare := trace.ContextWithSpan(context.Background(), parent)
	startEnd(bare, "child")
	startEnd(expctx.With(bare, "13", "it_x"), "runner") // Not mixed with the parent's execution number.
	parent.End()
	wantMarks(t, spanByName(t, rec, "parent"), "12", testItem, "2.1")
	wantMarks(t, spanByName(t, rec, "child"), "12", testItem, "2.1")
	wantMarks(t, spanByName(t, rec, "runner"), "13", "it_x", "")
}

func TestWithExperimentMark(t *testing.T) {
	rec := useRecorder(t, false) // Works with FLASHCAT_ACCEPT_EXPERIMENT off.
	ctx := WithSession(context.Background(), Session{ConversationID: "c-1"})
	marked := WithExperimentMark(ctx, "12", testItem, "1.1")
	startEnd(marked, "marked")
	startEnd(WithExperimentMark(marked, "12", testItem, "1.2"), "nested")
	startEnd(ctx, "outside")
	wantMarks(t, spanByName(t, rec, "marked"), "12", testItem, "1.1")
	wantMarks(t, spanByName(t, rec, "nested"), "12", testItem, "1.2")
	wantMarks(t, spanByName(t, rec, "outside"), "", "", "")
	if got := attrMap(spanByName(t, rec, "marked"))[attrConversationID].AsString(); got != "c-1" {
		t.Fatalf("the session around the mark was lost: %q", got)
	}
}

func TestWithExperimentMarkRejectsInvalidArguments(t *testing.T) {
	rec := useRecorder(t, false)
	global.markWarned.Clear()
	t.Cleanup(global.markWarned.Clear)
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	for _, a := range [][3]string{
		{"", testItem, "1.1"}, {"0", testItem, "1.1"}, {"exp-1", testItem, "1.1"}, {"12\n", testItem, "1.1"},
		{"12", "", "1.1"}, {"12", "a b", "1.1"},
		{"12", testItem, ""}, {"12", testItem, "1"}, {"12", testItem, "1.0"}, {"12", testItem, "1.1.1"},
	} {
		startEnd(WithExperimentMark(context.Background(), a[0], a[1], a[2]), "invalid")
	}
	for _, s := range rec.Ended() {
		wantMarks(t, s, "", "", "")
	}
	// Invalid arguments leave the marks around the call in place.
	startEnd(WithExperimentMark(WithExperimentMark(context.Background(), "12", testItem, "1.1"), "12", testItem, "bad"), "kept")
	wantMarks(t, spanByName(t, rec, "kept"), "12", testItem, "1.1")
	if n := strings.Count(logs.String(), "WithExperimentMark"); n != 3 {
		t.Fatalf("want one warning per argument, got %d:\n%s", n, logs.String())
	}
}

func init() {
	marks := func(proc func(rec *tracetest.SpanRecorder)) any {
		rec := tracetest.NewSpanRecorder()
		proc(rec)
		bag, _ := baggage.Parse(expctx.AttrExperimentID + "=12," + expctx.AttrItemID + "=" + testItem + "," + expctx.AttrExec + "=2.1")
		startEnd(baggage.ContextWithBaggage(context.Background(), bag), "s")
		exec := attrMap(rec.Ended()[0])[expctx.AttrExec].AsString()
		return map[string]any{"exec": exec, "diag": GetDiagnostics()}
	}
	scenarios["accept_experiment_init"] = func() any {
		return marks(func(rec *tracetest.SpanRecorder) {
			sdk, _ := Init(context.Background(), WithServiceName("x"), WithExporter(ExporterNone))
			sdk.tracerProvider.RegisterSpanProcessor(rec)
		})
	}
	scenarios["accept_experiment_processor"] = func() any {
		return marks(func(rec *tracetest.SpanRecorder) {
			otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(NewSpanProcessor(WithServiceName("x"))),
				sdktrace.WithSpanProcessor(rec)))
			_, _ = Init(context.Background(), WithServiceName("x"))
		})
	}
}

func TestAcceptExperimentSwitch(t *testing.T) {
	for _, scenario := range []string{"accept_experiment_init", "accept_experiment_processor"} {
		for _, tc := range []struct {
			value   string
			on      bool
			problem bool
		}{{"", false, false}, {"false", false, false}, {"true", true, false}, {"ON", true, false}, {"1", true, false}, {"maybe", false, true}} {
			t.Run(scenario+"/"+tc.value, func(t *testing.T) {
				env := map[string]string{}
				if tc.value != "" {
					env["FLASHCAT_ACCEPT_EXPERIMENT"] = tc.value
				}
				out := runScenario(t, scenario, env)
				want := ""
				if tc.on {
					want = "2.1"
				}
				if out["exec"] != want || path(out, "diag", "accept_experiment") != tc.on {
					t.Fatalf("exec = %v, accept_experiment = %v, want %q, %v", out["exec"], path(out, "diag", "accept_experiment"), want, tc.on)
				}
				problems, _ := path(out, "diag", "problems").([]any)
				reported := false
				for _, p := range problems {
					s, _ := p.(string)
					reported = reported || strings.Contains(s, "FLASHCAT_ACCEPT_EXPERIMENT")
				}
				if reported != tc.problem {
					t.Fatalf("problems: %v", problems)
				}
			})
		}
	}
}
