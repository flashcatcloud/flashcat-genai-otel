package experiments

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	flashcatgenai "github.com/flashcatcloud/flashcat-genai-otel/go"
)

const (
	testToken = "fct_test_token_value"
	testURL   = "https://platform.example/agentobs/experiments/12"
)

// ---- A fake platform that answers the experiment API and records every request ----

type fakeRequest struct {
	Path   string
	Header http.Header
	Body   map[string]any
}

type fakeReply struct {
	status int
	body   any
}

type fakeTask struct {
	ID        int64
	ItemKey   string
	RunIndex  int
	Evaluator string
	Status    string
}

type fakePlatform struct {
	mu             sync.Mutex
	srv            *httptest.Server
	requests       []fakeRequest
	queued         map[string][]fakeReply
	items          []map[string]any
	created        map[string][]map[string]any
	pageCap        int
	hints          []string
	deferred       map[string]bool // Platform evaluators that come back with mode deferred.
	tasks          []*fakeTask     // Deferred tasks created by record/add.
	evalListCalls  int
	onEvalList     func(fp *fakePlatform, n int) // Runs under the lock before the n-th (1-based) eval/list answer.
	evalListStatus int                           // Non-zero: eval/list answers with this HTTP status.
	skipped        int                           // Samples of the version that dataset/pull leaves out, such as expired ones.
	maxOutput      int                           // max_item_bytes: record/add rejects a longer output.
}

func newFakePlatform(t *testing.T) *fakePlatform {
	fp := &fakePlatform{queued: map[string][]fakeReply{}, created: map[string][]map[string]any{}, pageCap: 1000,
		deferred: map[string]bool{}, maxOutput: 262144}
	for i := 1; i <= 3; i++ {
		fp.items = append(fp.items, map[string]any{"item_key": fmt.Sprintf("it_%012x", i), "input": map[string]any{"question": fmt.Sprintf("q%d", i)},
			"expected_output": fmt.Sprintf("a%d", i), "expected_from": "", "expected_reviewed": true,
			"metadata": map[string]any{"tags": []any{}, "note": ""}, "version_added": 1})
	}
	fp.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		path := strings.TrimPrefix(r.URL.Path, apiPrefix)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		fp.mu.Lock()
		fp.requests = append(fp.requests, fakeRequest{Path: path, Header: r.Header.Clone(), Body: body})
		status, reply := fp.handle(path, body)
		fp.mu.Unlock()
		b, _ := json.Marshal(reply)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write(b)
	}))
	t.Cleanup(fp.srv.Close)
	return fp
}

func (fp *fakePlatform) url() string { return fp.srv.URL }

// queue makes the next call to path answer with a business error (error != nil), a response-level err, or a status.
func (fp *fakePlatform) queue(path string, status int, dat any, err string) {
	fp.mu.Lock()
	defer fp.mu.Unlock()
	fp.queued[path] = append(fp.queued[path], fakeReply{status: status, body: map[string]any{"dat": dat, "err": err}})
}

func (fp *fakePlatform) queueError(path string, e map[string]any) {
	fp.queue(path, 200, map[string]any{"error": e}, "")
}

func (fp *fakePlatform) paths() []string {
	fp.mu.Lock()
	defer fp.mu.Unlock()
	var out []string
	for _, r := range fp.requests {
		out = append(out, r.Path)
	}
	return out
}

func (fp *fakePlatform) bodies(path string) []map[string]any {
	fp.mu.Lock()
	defer fp.mu.Unlock()
	var out []map[string]any
	for _, r := range fp.requests {
		if r.Path == path {
			out = append(out, r.Body)
		}
	}
	return out
}

func (fp *fakePlatform) reqs() []fakeRequest {
	fp.mu.Lock()
	defer fp.mu.Unlock()
	return append([]fakeRequest(nil), fp.requests...)
}

func (fp *fakePlatform) clearRequests() {
	fp.mu.Lock()
	defer fp.mu.Unlock()
	fp.requests = nil
}

func ok(dat any) (int, any) { return 200, map[string]any{"dat": dat, "err": ""} }

func num64(v any) int64 {
	f, _ := v.(float64)
	return int64(f)
}

func (fp *fakePlatform) handle(path string, body map[string]any) (int, any) {
	if q := fp.queued[path]; len(q) > 0 {
		fp.queued[path] = q[1:]
		return q[0].status, q[0].body
	}
	switch path {
	case "dataset/pull":
		name, _ := body["name"].(string)
		items, created := fp.created[name]
		if !created {
			items = fp.items
		}
		version, id := 3, 3
		if created {
			version, id = 1, 9
		}
		if v := num64(body["version"]); v != 0 && v != int64(version) {
			return ok(map[string]any{"error": map[string]any{"code": "version_not_found", "message": "no such version"}})
		}
		limit := min(int(num64(body["limit"])), fp.pageCap)
		start := (int(num64(body["page"])) - 1) * limit
		end := min(start+limit, len(items))
		if start > len(items) {
			start = len(items)
		}
		return ok(map[string]any{"dataset": map[string]any{"id": id, "app": body["app"], "name": name, "unit": "run",
			"version": version, "items": len(items) + fp.skipped, "description": "d"}, "items": items[start:end], "total": len(items),
			"has_more": end < len(items)})
	case "dataset/create":
		name, _ := body["name"].(string)
		var items []map[string]any
		in, _ := body["items"].([]any)
		for i, it := range in {
			m, _ := it.(map[string]any)
			row := map[string]any{"item_key": fmt.Sprintf("it_%012x", 0xa00+i)}
			for k, v := range m {
				row[k] = v
			}
			items = append(items, row)
		}
		fp.created[name] = items
		return ok(map[string]any{"dataset": map[string]any{"id": 9, "app": body["app"], "name": name, "unit": body["unit"],
			"version": 1, "items": len(items), "description": body["description"]}, "added": len(items),
			"skipped_duplicate": 0, "skipped_too_large": 0})
	case "experiment/create":
		var evs []map[string]any
		in, _ := body["evaluators"].([]any)
		for _, e := range in {
			m, _ := e.(map[string]any)
			name, kind := m["name"].(string), m["kind"].(string)
			ev := map[string]any{"name": name, "kind": kind, "evaluator_id": 0, "version": 0, "mode": "local", "data_type": ""}
			if kind == "platform" {
				ev["evaluator_id"], ev["version"], ev["mode"] = 7, 3, "sync"
				if fp.deferred[name] {
					ev["mode"] = "deferred"
				}
			}
			evs = append(evs, ev)
		}
		return ok(map[string]any{"experiment": map[string]any{"id": 12, "status": "running", "app": body["app"]}, "url": testURL,
			"evaluators": evs, "hints": fp.hints})
	case "experiment/evaluate":
		return ok(map[string]any{"score": map[string]any{"name": body["evaluator"], "evaluator_id": 7, "version": 3,
			"data_type": "categorical", "value": nil, "label": "relevant", "assessment": "pass", "explanation": "on topic",
			"status": "ok", "status_reason": "", "score_id": "s1"}})
	case "experiment/record/add":
		recs, _ := body["records"].([]any)
		scores, created := 0, 0
		rejected := []any{}
		for i, r := range recs {
			m, _ := r.(map[string]any)
			if b, _ := marshalJSON(m["output"]); len(b) > fp.maxOutput {
				rejected = append(rejected, map[string]any{"index": i, "code": "output_too_large", "message": "output too large"})
				continue
			}
			evs, _ := m["evaluations"].([]any)
			scores += len(evs)
			if m["status"] != "ok" {
				continue
			}
			names := make([]string, 0, len(fp.deferred))
			for n := range fp.deferred {
				names = append(names, n)
			}
			sort.Strings(names)
			for _, n := range names {
				fp.tasks = append(fp.tasks, &fakeTask{ID: int64(len(fp.tasks) + 1), ItemKey: m["item_key"].(string),
					RunIndex: int(num64(m["run_index"])), Evaluator: n, Status: "pending"})
				created++
			}
		}
		return ok(map[string]any{"accepted": len(recs) - len(rejected), "duplicates": 0, "rejected": rejected, "scores_accepted": scores,
			"scores_rejected": []any{}, "deferred_created": created})
	case "experiment/eval/list":
		fp.evalListCalls++
		if fp.onEvalList != nil {
			fp.onEvalList(fp, fp.evalListCalls)
		}
		if fp.evalListStatus != 0 {
			return fp.evalListStatus, map[string]any{"dat": nil, "err": "not found"}
		}
		after, limit := num64(body["after_id"]), int(num64(body["limit"]))
		var out []map[string]any
		counts := map[string]int{"pending": 0, "queued": 0, "ok": 0, "error": 0, "skipped": 0}
		for _, tk := range fp.tasks {
			counts[tk.Status]++
		}
		more := false
		for _, tk := range fp.tasks {
			if tk.ID <= after || (body["status"] == "done" && !terminal(tk.Status)) {
				continue
			}
			if len(out) == limit {
				more = true
				break
			}
			item := map[string]any{"id": tk.ID, "item_key": tk.ItemKey, "run_index": tk.RunIndex, "trace_id": "",
				"evaluator": tk.Evaluator, "evaluator_id": 9, "version": 2, "status": tk.Status, "status_reason": "",
				"data_type": "", "value": nil, "label": "", "assessment": "", "explanation": "", "score_id": "", "done_at": 0}
			if tk.Status == "ok" {
				item["data_type"], item["value"], item["label"], item["assessment"], item["explanation"] = "boolean", 1, "true", "pass", "right tool"
			}
			if tk.Status == "skipped" {
				item["status_reason"] = "experiment_only_span"
			}
			out = append(out, item)
		}
		return ok(map[string]any{"items": out, "counts": counts, "has_more": more, "server_time": 1764400035})
	case "experiment/finish":
		return ok(map[string]any{"experiment": map[string]any{"id": 12, "status": body["status"]},
			"summary": map[string]any{"computed_at": 1, "final": false, "records": map[string]any{"total": 6}}})
	}
	return 404, map[string]any{"dat": nil, "err": "not found"}
}

// finishTasks sets the status of the tasks with the given ids.
func (fp *fakePlatform) finishTasks(status string, ids ...int64) {
	for _, tk := range fp.tasks {
		for _, id := range ids {
			if tk.ID == id {
				tk.Status = status
			}
		}
	}
}

// ---- Environment, tracing and logs ----

// clearEnv blanks the SDK and runner variables inherited from the environment.
func clearEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{"FLASHCAT_ENDPOINT", "FLASHCAT_API_KEY", "FLASHCAT_DISABLED", "OTEL_SDK_DISABLED",
		"FLASHCAT_CAPTURE_CONTENT", "OTEL_INSTRUMENTATION_GENAI_CAPTURE_MESSAGE_CONTENT", "OTEL_EXPORTER_OTLP_ENDPOINT",
		"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "FLASHCAT_USER_TOKEN_HEADER", "FLASHCAT_SERVICE_NAME", "OTEL_SERVICE_NAME",
		"FLASHCAT_ENVIRONMENT", "OTEL_RESOURCE_ATTRIBUTES"} {
		t.Setenv(k, "")
	}
}

func usePlatform(t *testing.T, fp *fakePlatform) {
	t.Helper()
	t.Setenv(envPlatformURL, fp.url())
	t.Setenv(envUserToken, testToken)
}

var initOnce sync.Once

// useTracing installs a TracerProvider with the SDK's span processor (session processing and experiment marks, no
// export) and an in-memory recorder, initializes the SDK once per test process, and speeds up the runner's timers.
func useTracing(t *testing.T) *tracetest.SpanRecorder {
	t.Helper()
	clearEnv(t)
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(flashcatgenai.NewSpanProcessor()), sdktrace.WithSpanProcessor(rec))
	otel.SetTracerProvider(tp)
	initOnce.Do(func() {
		_, _ = flashcatgenai.Init(context.Background(), flashcatgenai.WithServiceName("order-ops-agent"),
			flashcatgenai.WithEnvironment("exp-test"), flashcatgenai.WithMetrics(false))
	})
	fast(t)
	return rec
}

// fast shortens backoff and polling, and keeps records until the batch is full or the run ends.
func fast(t *testing.T) {
	t.Helper()
	prevBackoff, prevInterval, prevPoll, prevBatch, prevPage := backoff, reportInterval, pollInterval, recordBatch, evalListPage
	backoff = []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}
	reportInterval = time.Hour
	pollInterval = 10 * time.Millisecond
	t.Cleanup(func() {
		backoff, reportInterval, pollInterval, recordBatch, evalListPage = prevBackoff, prevInterval, prevPoll, prevBatch, prevPage
	})
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// captureOutput sends slog and the run summary to buffers for the duration of the test.
func captureOutput(t *testing.T) (logs, summary *syncBuffer) {
	t.Helper()
	logs, summary = &syncBuffer{}, &syncBuffer{}
	prevLog, prevOut := slog.Default(), summaryOut
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	summaryOut = summary
	t.Cleanup(func() {
		slog.SetDefault(prevLog)
		summaryOut = prevOut
	})
	return logs, summary
}

func localDataset() *Dataset {
	return &Dataset{ID: 3, App: "order-ops-agent", Name: "order-regression", Unit: "run", Version: 3,
		Records: []Record{{ItemKey: "it_000000000001", Input: map[string]any{"question": "q1"}}}}
}

// jsonEq compares got with the JSON text want after decoding both.
func jsonEq(t *testing.T, got any, want string) {
	t.Helper()
	b, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	var g, w any
	_ = json.Unmarshal(b, &g)
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatalf("bad want: %v", err)
	}
	if !reflect.DeepEqual(g, w) {
		t.Fatalf("got  %s\nwant %s", b, want)
	}
}

// ---- Scenarios that need fresh global OTel state run in a re-executed test binary ----

const scenarioEnv = "FLASHCAT_EXPERIMENTS_TEST_SCENARIO"

var scenarios = map[string]func() any{}

func TestMain(m *testing.M) {
	if name := os.Getenv(scenarioEnv); name != "" {
		fn, ok := scenarios[name]
		if !ok {
			fmt.Fprintf(os.Stderr, "unknown scenario %q\n", name)
			os.Exit(2)
		}
		b, err := json.Marshal(fn())
		if err != nil {
			fmt.Fprintf(os.Stderr, "marshal: %v\n", err)
			os.Exit(3)
		}
		fmt.Println("RESULT:" + string(b))
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func runScenario(t *testing.T, name string, env map[string]string) map[string]any {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	var envv []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		up := strings.ToUpper(k)
		if strings.HasPrefix(up, "OTEL_") || strings.HasPrefix(up, "FLASHCAT_") || strings.Contains(strings.ToLower(k), "proxy") {
			continue
		}
		envv = append(envv, kv)
	}
	envv = append(envv, scenarioEnv+"="+name)
	for k, v := range env {
		envv = append(envv, k+"="+v)
	}
	cmd.Env = envv
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("scenario %s failed: %v\nSTDOUT:%s\nSTDERR:%s", name, err, stdout.String(), stderr.String())
	}
	var last string
	for _, line := range strings.Split(stdout.String(), "\n") {
		if strings.HasPrefix(line, "RESULT:") {
			last = strings.TrimPrefix(line, "RESULT:")
		}
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(last), &out); err != nil {
		t.Fatalf("scenario %s: bad RESULT %q\nSTDERR:%s", name, last, stderr.String())
	}
	out["_stderr"] = stderr.String()
	return out
}
