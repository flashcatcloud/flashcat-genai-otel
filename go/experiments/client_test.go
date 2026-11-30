package experiments

import (
	"context"
	"errors"
	"go/parser"
	"go/token"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func testClient(t *testing.T, fp *fakePlatform) *client {
	t.Helper()
	usePlatform(t, fp)
	c, err := newClientFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// HTTP rules: token header, retries on too_many_requests / backend_error / 5xx, no retry otherwise.
func TestClientRetriesOnlyRetryableErrors(t *testing.T) {
	clearEnv(t)
	fast(t)
	fp := newFakePlatform(t)
	t.Setenv(envUserTokenHeader, "X-Custom-Token")
	c := testClient(t, fp)
	ctx := context.Background()

	fp.queueError("experiment/finish", map[string]any{"code": "too_many_requests", "message": "slow down"})
	fp.queue("experiment/finish", 503, nil, "")
	var dat struct {
		Experiment map[string]any `json:"experiment"`
	}
	if err := c.call(ctx, "experiment/finish", map[string]any{"experiment_id": 12, "status": "finished"}, &dat, callOpts{}); err != nil ||
		dat.Experiment["status"] != "finished" {
		t.Fatalf("err %v dat %v", err, dat)
	}
	reqs := fp.reqs()
	if len(reqs) != 3 || reqs[0].Header.Get("X-Custom-Token") != testToken || reqs[0].Header.Get("X-User-Token") != "" {
		t.Fatalf("requests %d headers %v", len(reqs), reqs[0].Header)
	}

	fp.clearRequests()
	fp.queueError("experiment/finish", map[string]any{"code": "forbidden", "message": "no write permission", "hint": "ask an admin"})
	err := c.call(ctx, "experiment/finish", map[string]any{}, nil, callOpts{})
	var e *Error
	if !errors.As(err, &e) || e.Code != "forbidden" || e.Message != "no write permission" || e.Hint != "ask an admin" ||
		err.Error() != "forbidden: no write permission (hint: ask an admin)" || len(fp.reqs()) != 1 {
		t.Fatalf("err %v requests %d", err, len(fp.reqs()))
	}

	fp.clearRequests()
	fp.queue("experiment/finish", 200, nil, "license expired")
	if err := c.call(ctx, "experiment/finish", map[string]any{}, nil, callOpts{}); err == nil || !strings.Contains(err.Error(), "license expired") {
		t.Fatalf("err %v", err)
	}
	fp.queue("experiment/finish", 401, nil, "unauthorized")
	err = c.call(ctx, "experiment/finish", map[string]any{}, nil, callOpts{})
	if !errors.As(err, &e) || e.Code != "http_401" || strings.Contains(err.Error(), testToken) || len(fp.reqs()) != 2 {
		t.Fatalf("err %v requests %d", err, len(fp.reqs()))
	}

	fp.clearRequests()
	for i := 0; i < 4; i++ {
		fp.queueError("experiment/evaluate", map[string]any{"code": "backend_error", "message": "model failed"})
	}
	err = c.call(ctx, "experiment/evaluate", map[string]any{}, nil, callOpts{})
	if !errors.As(err, &e) || e.Code != "backend_error" || len(fp.reqs()) != 4 {
		t.Fatalf("err %v requests %d", err, len(fp.reqs()))
	}

	fp.clearRequests()
	fp.queueError("experiment/eval/list", map[string]any{"code": "backend_error", "message": "busy"})
	if err := c.call(ctx, "experiment/eval/list", map[string]any{}, nil, callOpts{noRetry: true}); err == nil || len(fp.reqs()) != 1 {
		t.Fatalf("noRetry: err %v requests %d", err, len(fp.reqs()))
	}
}

func TestClientRetriesNetworkErrors(t *testing.T) {
	clearEnv(t)
	fast(t)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close() // Nothing listens on the port: connection refused.
	var mu sync.Mutex
	attempts := 0
	c := &client{base: "http://" + addr, token: testToken, header: defaultTokenHeader, http: &http.Client{Transport: roundTripFunc(
		func(r *http.Request) (*http.Response, error) {
			mu.Lock()
			attempts++
			mu.Unlock()
			return http.DefaultTransport.RoundTrip(r)
		})}}
	err = c.call(context.Background(), "dataset/pull", map[string]any{}, nil, callOpts{})
	var e *Error
	if !errors.As(err, &e) || e.Code != "network_error" || attempts != 4 || strings.Contains(err.Error(), testToken) {
		t.Fatalf("err %v attempts %d", err, attempts)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// experiment/evaluate waits longer than the platform's maximum evaluate timeout (300 s); other calls wait 30 s.
func TestEvaluateWaitsLongerThanThePlatformTimeout(t *testing.T) {
	useTracing(t)
	captureOutput(t)
	fp := newFakePlatform(t)
	usePlatform(t, fp)
	var mu sync.Mutex
	timeouts := map[string]time.Duration{}
	prev := http.DefaultTransport
	http.DefaultTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if d, ok := r.Context().Deadline(); ok {
			mu.Lock()
			timeouts[strings.TrimPrefix(r.URL.Path, apiPrefix)] = time.Until(d)
			mu.Unlock()
		}
		return prev.RoundTrip(r)
	})
	t.Cleanup(func() { http.DefaultTransport = prev })
	exp, _ := New("x", answerTask, localDataset(), WithEvaluators(RemoteEvaluator("answer_relevance")))
	if _, err := exp.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if d := timeouts["experiment/evaluate"]; d < 300*time.Second || d > 310*time.Second {
		t.Fatalf("evaluate timeout %v", d)
	}
	if d := timeouts["experiment/create"]; d < 20*time.Second || d > 30*time.Second {
		t.Fatalf("create timeout %v", d)
	}
}

// The runner uses only the standard library, the SDK and the OpenTelemetry API it already depends on.
func TestRunnerImportsOnlyTheStandardLibraryAndTheSDK(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		af, err := parser.ParseFile(token.NewFileSet(), f, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range af.Imports {
			p, _ := strconv.Unquote(imp.Path.Value)
			first, _, _ := strings.Cut(p, "/")
			switch {
			case !strings.Contains(first, "."): // Standard library.
			case p == "github.com/flashcatcloud/flashcat-genai-otel/go", p == "github.com/flashcatcloud/flashcat-genai-otel/go/internal/expctx":
			case strings.HasPrefix(p, "go.opentelemetry.io/otel"):
			default:
				t.Errorf("%s imports %s", f, p)
			}
		}
	}
	// The SDK package must not import the runner (it cannot: that would be an import cycle).
	sdkFiles, _ := filepath.Glob(filepath.Join("..", "*.go"))
	for _, f := range sdkFiles {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), `"github.com/flashcatcloud/flashcat-genai-otel/go/experiments"`) {
			t.Errorf("%s imports the runner", f)
		}
	}
}
