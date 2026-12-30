package flashcatgenai

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/baggage"
	"go.opentelemetry.io/otel/trace"
)

const (
	testTraceID     = "0af7651916cd43dd8448eb211c80319c"
	testTraceparent = "00-" + testTraceID + "-b7ad6b7169203331-01"
)

func incoming(headers ...string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/chat", nil)
	for i := 0; i < len(headers); i += 2 {
		r.Header.Add(headers[i], headers[i+1])
	}
	return r
}

func TestHTTPMiddlewareContinuesTraceAndBaggage(t *testing.T) {
	rec := useProcessor(t, false, sessionProcessor{acceptExperiment: true})
	h := HTTPMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := baggage.FromContext(r.Context()).Member("tenant").Value(); got != "a" {
			t.Errorf("tenant = %q", got)
		}
		_ = Agent(r.Context(), "kefu", func(ctx context.Context) error {
			return Tool(ctx, "search_kb", func(context.Context) error { return nil })
		})
		w.WriteHeader(http.StatusNoContent)
	}))
	w := httptest.NewRecorder()
	// A repeated baggage header is one list.
	h.ServeHTTP(w, incoming("traceparent", testTraceparent, "baggage", "tenant=a",
		"baggage", "flashcat.experiment.id=12,flashcat.dataset.item_id="+testItem+",flashcat.experiment.exec=2.1"))
	if w.Code != http.StatusNoContent {
		t.Fatalf("status %d", w.Code)
	}
	for _, name := range []string{"invoke_agent kefu", "execute_tool search_kb"} {
		s := spanByName(t, rec, name)
		if s.SpanContext().TraceID().String() != testTraceID {
			t.Fatalf("%s is not in the caller's trace: %s", name, s.SpanContext().TraceID())
		}
		wantMarks(t, s, "12", testItem, "2.1")
	}
	if p := spanByName(t, rec, "invoke_agent kefu").Parent(); !p.IsRemote() || p.SpanID().String() != "b7ad6b7169203331" {
		t.Fatalf("parent: %v", p)
	}
}

func TestHTTPMiddlewareDoesNotMarkWithTheSwitchOff(t *testing.T) {
	rec := useRecorder(t, false)
	HTTPMiddleware(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { startEnd(r.Context(), "s") })).ServeHTTP(httptest.NewRecorder(),
		incoming("traceparent", testTraceparent, "baggage", "flashcat.experiment.id=12,flashcat.dataset.item_id="+testItem))
	s := spanByName(t, rec, "s")
	wantMarks(t, s, "", "", "")
	if s.SpanContext().TraceID().String() != testTraceID {
		t.Fatal("the trace context must be continued whatever the switch says")
	}
}

func TestHTTPMiddlewarePassesOtherRequestsThrough(t *testing.T) {
	r := incoming("X-Request-Id", "r-1")
	var got *http.Request
	HTTPMiddleware(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got = r })).ServeHTTP(httptest.NewRecorder(), r)
	if got != r {
		t.Fatal("a request without trace headers must reach the handler unchanged")
	}
}

func TestHTTPMiddlewareKeepsAnActiveSpan(t *testing.T) {
	_ = useRecorder(t, false)
	ctx, server := otel.Tracer("otelhttp").Start(context.Background(), "POST /chat")
	defer server.End()
	r := incoming("traceparent", testTraceparent, "baggage", "tenant=a").WithContext(ctx)
	HTTPMiddleware(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if got := trace.SpanContextFromContext(r.Context()); !got.Equal(server.SpanContext()) {
			t.Errorf("the server span is no longer the parent: %v", got)
		}
		if baggage.FromContext(r.Context()).Member("tenant").Value() != "a" {
			t.Error("baggage missing")
		}
	})).ServeHTTP(httptest.NewRecorder(), r)
}
