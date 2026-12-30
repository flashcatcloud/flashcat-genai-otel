package experiments

import (
	"context"
	"net/http"
	"strconv"
	"strings"

	"go.opentelemetry.io/otel/baggage"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"github.com/flashcatcloud/flashcat-genai-otel/go/internal/expctx"
)

// runnerAttempt is the attempt of every record: the runner runs each repetition once. Voiding a record and running it
// again happens outside the runner.
const runnerAttempt = 1

// Mark identifies the execution a task is running. The first three values are what the service writes on its spans; pass
// them to flashcatgenai.WithExperimentMark there.
type Mark struct {
	ExperimentID string // Decimal digits, as on the spans.
	ItemKey      string
	Exec         string // The execution number, "<run_index>.<attempt>".
	RunIndex     int    // Which repetition of the sample, from 1.
}

func newMark(experimentID, itemKey string, runIndex int) Mark {
	return Mark{ExperimentID: experimentID, ItemKey: itemKey, RunIndex: runIndex,
		Exec: strconv.Itoa(runIndex) + "." + strconv.Itoa(runnerAttempt)}
}

type taskKey struct{}

type taskValue struct {
	mark Mark
	span trace.SpanContext // The experiment span.
}

// taskContext is the context the task receives: ctx, which carries the experiment span, plus the mark. With markSpans,
// spans started from it also carry the execution number. Evaluators never get it: they run in the same process but are not
// part of the tested run.
func taskContext(ctx context.Context, mark Mark, markSpans bool) context.Context {
	ctx = context.WithValue(ctx, taskKey{}, taskValue{mark: mark, span: trace.SpanContextFromContext(ctx)})
	if markSpans {
		ctx = expctx.WithExec(ctx, mark.ExperimentID, mark.ItemKey, mark.Exec)
	}
	return ctx
}

func taskFrom(ctx context.Context) (taskValue, bool) {
	if ctx == nil {
		return taskValue{}, false
	}
	v, ok := ctx.Value(taskKey{}).(taskValue)
	return v, ok
}

// MarkFromContext returns the marks of the record a task is running, for a service that takes them in its own way, such
// as a field of the request that creates a chat session. It reports false for a context that does not come from the
// task's ctx.
func MarkFromContext(ctx context.Context) (Mark, bool) {
	v, ok := taskFrom(ctx)
	return v.mark, ok
}

// InjectHeaders sets the request headers that make the called service's spans part of the record a task is running: the
// marks as baggage, and the experiment span as traceparent. Other baggage in header is kept. It does nothing where
// MarkFromContext reports false. Use it only on requests to the service under test.
func InjectHeaders(ctx context.Context, header http.Header) {
	v, ok := taskFrom(ctx)
	if !ok || header == nil {
		return
	}
	var members []string
	for _, m := range strings.Split(strings.Join(header.Values("baggage"), ","), ",") {
		key, _, _ := strings.Cut(m, "=")
		switch strings.TrimSpace(key) {
		case "", expctx.AttrExperimentID, expctx.AttrItemID, expctx.AttrExec:
		default:
			members = append(members, strings.TrimSpace(m))
		}
	}
	for _, kv := range [][2]string{{expctx.AttrExperimentID, v.mark.ExperimentID}, {expctx.AttrItemID, v.mark.ItemKey},
		{expctx.AttrExec, v.mark.Exec}} {
		if m, err := baggage.NewMemberRaw(kv[0], kv[1]); err == nil {
			members = append(members, m.String())
		}
	}
	header.Set("baggage", strings.Join(members, ","))
	// W3C whatever the global propagator is: the service reads the marks from W3C baggage.
	propagation.TraceContext{}.Inject(trace.ContextWithSpanContext(context.Background(), v.span), propagation.HeaderCarrier(header))
}
