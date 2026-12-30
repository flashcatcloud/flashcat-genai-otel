package flashcatgenai

import (
	"context"
	"net/http"
	"slices"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

// defaultPropagator stands in for the global propagator when the process has none, which OTel Go treats as a no-op.
var defaultPropagator = propagation.NewCompositeTextMapPropagator(propagation.TraceContext{}, propagation.Baggage{})

// HTTPMiddleware continues the caller's trace context and baggage in each request's context, so spans started from
// r.Context() join the caller's trace and see its baggage (contract §11.8). It is for servers without an OpenTelemetry
// HTTP server instrumentation such as otelhttp.
//
//	http.ListenAndServe(addr, flashcatgenai.HTTPMiddleware(mux))
//
// It reads the headers with the global propagator, or with W3C Trace Context and Baggage when the process has set none.
// It creates no span and writes no attributes: whether experiment marks in the baggage are used is decided by
// FLASHCAT_ACCEPT_EXPERIMENT alone. Requests without these headers pass through unchanged. It can be created before Init.
func HTTPMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if ctx := incomingContext(r); ctx != nil {
			r = r.WithContext(ctx)
		}
		next.ServeHTTP(w, r)
	})
}

// incomingContext returns r's context extended with the trace context and baggage in its headers, or nil when there is
// nothing to add.
func incomingContext(r *http.Request) (ctx context.Context) {
	defer func() {
		if recover() != nil { // Keep SDK failures from affecting application code.
			ctx = nil
		}
	}()
	p := otel.GetTextMapPropagator()
	if isGlobalDefault(p, "textMapPropagator") {
		p = defaultPropagator
	}
	if !slices.ContainsFunc(p.Fields(), func(name string) bool { return r.Header.Get(name) != "" }) {
		return nil
	}
	current := r.Context()
	ctx = p.Extract(current, propagation.HeaderCarrier(r.Header))
	// An active span means something else already continued the trace, such as otelhttp. Keep it as the parent.
	if span := trace.SpanFromContext(current); span.SpanContext().IsValid() {
		ctx = trace.ContextWithSpan(ctx, span)
	}
	return ctx
}
