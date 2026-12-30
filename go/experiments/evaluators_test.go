package experiments

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestReturnValueMapping(t *testing.T) {
	type got struct {
		dataType, label, assessment, status, err string
		value                                    any
	}
	m := func(v any) got {
		r := toResult(v)
		g := got{r.DataType, r.Label, r.Assessment, r.Status, r.Error, nil}
		if r.Value != nil {
			g.value = *r.Value
		}
		return g
	}
	cases := []struct {
		in   any
		want got
	}{
		{true, got{"boolean", "", "pass", "ok", "", 1.0}},
		{false, got{"boolean", "", "fail", "ok", "", 0.0}},
		{3, got{"numeric", "", "", "ok", "", 3.0}},
		{int64(-2), got{"numeric", "", "", "ok", "", -2.0}},
		{float32(0.5), got{"numeric", "", "", "ok", "", 0.5}},
		{0.25, got{"numeric", "", "", "ok", "", 0.25}},
		{json.Number("7"), got{"numeric", "", "", "ok", "", 7.0}},
		{"polite", got{"categorical", "polite", "", "ok", "", nil}},
		{map[string]any{"value": 0.9, "assessment": "pass", "explanation": "close"}, got{"numeric", "", "pass", "ok", "", 0.9}},
		{map[string]any{"value": true}, got{"boolean", "", "pass", "ok", "", 1.0}},
		{map[string]any{"value": false, "assessment": "pass"}, got{"boolean", "", "pass", "ok", "", 0.0}},
		{map[string]any{"label": "partial", "assessment": "fail"}, got{"categorical", "partial", "fail", "ok", "", nil}},
		{map[string]any{"assessment": "pass"}, got{"boolean", "", "pass", "ok", "", 1.0}},
		{map[string]any{"assessment": "FAIL"}, got{"boolean", "", "fail", "ok", "", 0.0}},
		{EvaluationResult{Assessment: "pass", Value: f64(2)}, got{"numeric", "", "pass", "ok", "", 2.0}},
		{&EvaluationResult{Label: "x"}, got{"categorical", "x", "", "ok", "", nil}},
		{nil, got{"", "", "", "error", "unsupported return type", nil}},
		{struct{}{}, got{"", "", "", "error", "unsupported return type", nil}},
		{[]int{1}, got{"", "", "", "error", "unsupported return type", nil}},
		{(*EvaluationResult)(nil), got{"", "", "", "error", "unsupported return type", nil}},
		{math.NaN(), got{"", "", "", "error", "non-finite value", nil}},
		{math.Inf(1), got{"", "", "", "error", "non-finite value", nil}},
		{map[string]any{"explanation": "only text"}, got{"", "", "", "error", "no value, label or assessment", nil}},
		{map[string]any{"error": "judge failed"}, got{"", "", "", "error", "judge failed", nil}},
		{map[string]any{"value": "high"}, got{"", "", "", "error", "value must be a finite number or a bool", nil}},
	}
	for _, c := range cases {
		if g := m(c.in); g != c.want {
			t.Errorf("%#v: got %+v want %+v", c.in, g, c.want)
		}
	}
	if r := toResult(map[string]any{"assessment": "maybe"}); r.Status != "error" || !strings.Contains(r.Error, "maybe") {
		t.Fatalf("invalid assessment: %+v", r)
	}
	if r := toResult(map[string]any{"value": 0.9, "explanation": "close"}); r.Explanation != "close" {
		t.Fatalf("explanation: %+v", r)
	}
	b, _ := json.Marshal(map[string]any{"b": toResult(true).recordValue(), "n": toResult(2).recordValue(), "c": toResult("x").recordValue()})
	if string(b) != `{"b":true,"c":null,"n":2}` {
		t.Fatalf("record values %s", b)
	}
}

func TestPlatformResults(t *testing.T) {
	var s platformScore
	_ = json.Unmarshal([]byte(`{"data_type": "boolean", "value": true, "label": "true", "assessment": "pass", "status": "ok"}`), &s)
	if r := s.result(); *r.Value != 1 || r.Status != "ok" || r.Error != "" {
		t.Fatalf("%+v", r)
	}
	_ = json.Unmarshal([]byte(`{"status": "error", "status_reason": "missing_var", "value": null}`), &s)
	if r := s.result(); r.Value != nil || r.Status != "error" || r.Error != "missing_var" {
		t.Fatalf("%+v", r)
	}
	s = platformScore{Status: "pending"}
	if r := s.result(); r.Status != "pending" || r.Error != "" {
		t.Fatalf("%+v", r)
	}
}

func TestEvaluatorNames(t *testing.T) {
	for in, want := range map[string]string{"Exact Match-2": "exact_match_2", "_9check": "check", strings.Repeat("a", 80): strings.Repeat("a", 64),
		"答案 ok": "ok", "Tool_Selection_": "tool_selection"} {
		if got, err := normalizeName(in); err != nil || got != want {
			t.Errorf("%q: %q %v", in, got, err)
		}
	}
	for _, in := range []string{"__1", "", "答案"} {
		if _, err := normalizeName(in); err == nil {
			t.Errorf("%q accepted", in)
		}
	}
	fn := func(context.Context, any, any, any) (any, error) { return true, nil }
	if e := NewEvaluator("Answer Matches", fn); e.Name() != "answer_matches" || e.err != nil {
		t.Fatalf("%+v", e)
	}
	if e := RemoteEvaluator(" Answer Relevance "); e.Name() != "Answer Relevance" || !e.remote {
		t.Fatalf("remote names are the platform's, only trimmed: %+v", e)
	}
	if e := NewSummaryEvaluator("Overall Score", func(context.Context, []Row) (any, error) { return 1, nil }); e.Name() != "overall_score" {
		t.Fatalf("%+v", e)
	}
}

func TestSmallerBatch(t *testing.T) {
	tooLarge := func(details map[string]any) error {
		return &Error{Code: "batch_too_large", Message: "too many", Details: details}
	}
	for _, c := range []struct {
		err  error
		size int
		want int
	}{
		{tooLarge(map[string]any{"code": "batch_too_large", "max": 2.0}), 5, 2},
		{tooLarge(map[string]any{"code": "batch_too_large"}), 5, 2},
		{tooLarge(map[string]any{"code": "batch_too_large", "max": 9.0}), 5, 2},
		{tooLarge(nil), 1, 0},
		{&Error{Code: "forbidden"}, 5, 0},
	} {
		if got := smallerBatch(c.err, c.size); got != c.want {
			t.Errorf("%v size %d: %d want %d", c.err, c.size, got, c.want)
		}
	}
}

func TestRecordBatchesSplitOnBatchTooLarge(t *testing.T) {
	clearEnv(t)
	fast(t)
	captureOutput(t)
	fp := newFakePlatform(t)
	c := testClient(t, fp)
	row := func(i int) Row {
		return Row{ItemKey: "it_" + strings.Repeat("0", 11) + string(rune('0'+i)), RunIndex: 1, TraceID: strings.Repeat("1", 32),
			SpanID: strings.Repeat("1", 16), Evaluations: map[string]EvaluationResult{"exact_match": toResult(true)}}
	}
	warn := func(string, string) {}
	rep := newReporter(c, 12, []string{"exact_match"}, warn)
	fp.queueError("experiment/record/add", map[string]any{"code": "batch_too_large", "message": "at most 2", "max": 2})
	ctx := context.Background()
	for i := 1; i <= 5; i++ {
		rep.add(ctx, row(i))
	}
	rep.flush(ctx)
	var sizes []int
	var sent []string
	for i, b := range fp.bodies("experiment/record/add") {
		recs := b["records"].([]any)
		sizes = append(sizes, len(recs))
		if i > 0 {
			for _, r := range recs {
				sent = append(sent, r.(map[string]any)["item_key"].(string)[14:])
			}
		}
	}
	if len(sizes) != 4 || sizes[0] != 5 || sizes[1] != 2 || sizes[2] != 2 || sizes[3] != 1 || strings.Join(sent, "") != "12345" || rep.failed != 0 {
		t.Fatalf("sizes %v sent %v failed %d", sizes, sent, rep.failed)
	}
	for i := 6; i <= 8; i++ { // Later batches keep the smaller size.
		rep.add(ctx, row(i))
	}
	rep.flush(ctx)
	bodies := fp.bodies("experiment/record/add")
	if len(bodies) != 6 || len(bodies[4]["records"].([]any)) != 2 || len(bodies[5]["records"].([]any)) != 1 {
		t.Fatalf("later batches: %d", len(bodies))
	}

	fp.clearRequests()
	rep2 := newReporter(c, 12, nil, warn)
	fp.queueError("experiment/record/add", map[string]any{"code": "batch_too_large", "message": "too many"}) // No max: halve.
	for i := 1; i <= 4; i++ {
		rep2.add(ctx, row(i))
	}
	rep2.flush(ctx)
	sizes = nil
	for _, b := range fp.bodies("experiment/record/add") {
		sizes = append(sizes, len(b["records"].([]any)))
	}
	if len(sizes) != 3 || sizes[0] != 4 || sizes[1] != 2 || sizes[2] != 2 {
		t.Fatalf("halved sizes %v", sizes)
	}
}

func TestRecordBatchesSplitOnBodySize(t *testing.T) {
	clearEnv(t)
	fast(t)
	captureOutput(t)
	fp := newFakePlatform(t)
	c := testClient(t, fp)
	prev := maxBodyBytes
	t.Cleanup(func() { maxBodyBytes = prev })
	// report sends n records and returns how many went out in each batch and the size of the largest body.
	report := func(n int, byMark bool, output string) (sizes []int, largest int) {
		t.Helper()
		fp.clearRequests()
		rep := newReporter(c, 12, nil, func(string, string) {})
		rep.byMark = byMark
		for i := range n {
			rep.add(context.Background(), Row{ItemKey: fmt.Sprintf("it_%012x", i), RunIndex: 1, TraceID: strings.Repeat("1", 32),
				SpanID: strings.Repeat("1", 16), Output: output})
		}
		rep.flush(context.Background())
		sent := 0
		for _, b := range fp.bodies("experiment/record/add") {
			recs := b["records"].([]any)
			sizes = append(sizes, len(recs))
			for _, r := range recs {
				if r.(map[string]any)["item_key"] != fmt.Sprintf("it_%012x", sent) {
					t.Fatalf("record %d: %v", sent, r.(map[string]any)["item_key"])
				}
				sent++
			}
			raw, _ := marshalJSON(b)
			largest = max(largest, len(raw))
		}
		if sent != n || rep.failed != 0 {
			t.Fatalf("sent %d of %d, failed %d", sent, n, rep.failed)
		}
		return sizes, largest
	}
	long := strings.Repeat("中", 40000) // Reported as 32768 characters, about 96 KiB.
	if sizes, largest := report(12, true, long); !slices.Equal(sizes, []int{5, 5, 2}) || largest > 512*1024 {
		t.Fatalf("long outputs: %v, largest body %d", sizes, largest)
	}
	if sizes, _ := report(20, true, "short"); !slices.Equal(sizes, []int{20}) {
		t.Fatalf("short outputs: %v", sizes)
	}
	if sizes, _ := report(20, false, long); !slices.Equal(sizes, []int{20}) { // In-process records have no output.
		t.Fatalf("in-process records: %v", sizes)
	}
	maxBodyBytes = 1000
	if sizes, largest := report(3, true, long); !slices.Equal(sizes, []int{1, 1, 1}) || largest <= 1000 { // Still sent, alone.
		t.Fatalf("records over the limit: %v, largest body %d", sizes, largest)
	}
}

func TestRecordsAreSentAtLeastEveryInterval(t *testing.T) {
	clearEnv(t)
	fast(t)
	captureOutput(t)
	fp := newFakePlatform(t)
	c := testClient(t, fp)
	reportInterval = 30 * time.Millisecond
	rep := newReporter(c, 12, nil, func(string, string) {})
	rep.add(context.Background(), Row{ItemKey: "it_000000000001", RunIndex: 1})
	if len(fp.bodies("experiment/record/add")) != 0 {
		t.Fatal("sent before the interval")
	}
	time.Sleep(40 * time.Millisecond)
	rep.add(context.Background(), Row{ItemKey: "it_000000000002", RunIndex: 1})
	if b := fp.bodies("experiment/record/add"); len(b) != 1 || len(b[0]["records"].([]any)) != 2 {
		t.Fatalf("bodies %v", b)
	}
}

func TestContentAttrs(t *testing.T) {
	a := contentAttrs("plain", false)
	if len(a) != 1 || a[0].Value.AsString() != `[{"role":"user","parts":[{"type":"text","content":"plain"}]}]` {
		t.Fatalf("%v", a)
	}
	a = contentAttrs(strings.Repeat("中", maxContentChars+1), true)
	if len(a) != 3 || string(a[1].Key) != "flashcat.content.output_chars" || a[1].Value.AsInt64() != maxContentChars+1 {
		t.Fatalf("%v", a[1:])
	}
	if got := valueText(map[string]any{"b": 1, "a": "<x>"}); got != `{"a":"<x>","b":1}` {
		t.Fatalf("%s", got)
	}
	if got := valueText(make(chan int)); !strings.HasPrefix(got, "0x") {
		t.Fatalf("%s", got)
	}
}
