package experiments

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Records per record/add call (the platform accepts up to its record_batch_max setting, 100 by default), the size of its
// body (proxies in front of the platform often stop at 1 MB, nginx's default) and the longest a finished record waits
// before it is sent, so the experiment page shows progress. Variables for tests.
var (
	recordBatch    = 20
	maxBodyBytes   = 512 * 1024
	reportInterval = 2 * time.Second
)

type recordEval struct {
	Name        string `json:"name"`
	DataType    string `json:"data_type"`
	Value       any    `json:"value"`
	Label       string `json:"label"`
	Assessment  string `json:"assessment"`
	Explanation string `json:"explanation"`
	Error       string `json:"error"`
}

// recordIn is a record as experiment/record/add takes it. Its run is named by TraceID and SpanID, or by Attempt and Link
// when the platform finds it by the marks; only then does it carry the output.
type recordIn struct {
	ItemKey     string          `json:"item_key"`
	RunIndex    int             `json:"run_index"`
	Attempt     int             `json:"attempt,omitempty"`
	Link        string          `json:"link,omitempty"`
	TraceID     string          `json:"trace_id,omitempty"`
	SpanID      string          `json:"span_id,omitempty"`
	Status      string          `json:"status"`
	Error       string          `json:"error"`
	Output      json.RawMessage `json:"output,omitempty"`
	DurationMs  int64           `json:"duration_ms"`
	Evaluations []recordEval    `json:"evaluations"`
}

// reporter collects finished records on the goroutine that runs the experiment and sends them in batches with
// experiment/record/add. Evaluations hold local evaluators only; the platform writes the platform evaluators' results.
type reporter struct {
	c       *client
	id      int64
	local   []string
	byMark  bool // The application is a running service: records are linked by the marks.
	pending []recordIn
	last    time.Time
	batch   int // Lowered when the platform answers batch_too_large with its record_batch_max.
	failed  int
	warn    func(key, msg string)
}

func newReporter(c *client, id int64, local []string, warn func(key, msg string)) *reporter {
	return &reporter{c: c, id: id, local: local, last: time.Now(), batch: recordBatch, warn: warn}
}

func (rp *reporter) add(ctx context.Context, row Row) {
	rec := recordIn{ItemKey: row.ItemKey, RunIndex: row.RunIndex, Status: "ok", Error: row.Error, DurationMs: row.DurationMs,
		Evaluations: []recordEval{}}
	if rp.byMark {
		// The attempt is explicit, so that a resent batch never becomes the rerun of a record voided in the meantime.
		rec.Attempt, rec.Link = runnerAttempt, "mark"
		// The output is what the caller got; the record's runs may each have another one.
		if rec.Output = json.RawMessage("null"); row.Error == "" {
			rec.Output = reportedOutput(row.Output)
		}
	} else {
		rec.TraceID, rec.SpanID = row.TraceID, row.SpanID
	}
	if row.Error != "" {
		rec.Status = "error"
	} else {
		for _, n := range rp.local {
			if r, ok := row.Evaluations[n]; ok {
				rec.Evaluations = append(rec.Evaluations, recordEval{Name: n, DataType: r.DataType, Value: r.recordValue(),
					Label: r.Label, Assessment: r.Assessment, Explanation: r.Explanation, Error: r.Error})
			}
		}
	}
	rp.pending = append(rp.pending, rec)
	if len(rp.pending) >= rp.batch || time.Since(rp.last) >= reportInterval {
		rp.flush(ctx)
	}
}

// nextBatch takes the records of the next call: as many as the batch size and maxBodyBytes allow, and always at least one.
func (rp *reporter) nextBatch() []recordIn {
	size, n := 64, 0 // 64 bytes for the rest of the body.
	for _, rec := range rp.pending[:min(rp.batch, len(rp.pending))] {
		b, _ := marshalJSON(rec)
		if size += len(b) + 1; n > 0 && size > maxBodyBytes {
			break
		}
		n++
	}
	chunk := append([]recordIn(nil), rp.pending[:n]...)
	rp.pending = rp.pending[n:]
	return chunk
}

func (rp *reporter) flush(ctx context.Context) {
	for len(rp.pending) > 0 {
		chunk := rp.nextBatch()
		var dat struct {
			Rejected       []map[string]any `json:"rejected"`
			ScoresRejected []map[string]any `json:"scores_rejected"`
		}
		err := rp.c.call(ctx, "experiment/record/add", map[string]any{"experiment_id": rp.id, "records": chunk}, &dat, callOpts{})
		rp.last = time.Now()
		if err != nil {
			if smaller := smallerBatch(err, len(chunk)); smaller > 0 {
				rp.batch = smaller
				rp.pending = append(chunk, rp.pending...) // Send the same records again in smaller batches.
				continue
			}
			rp.failed += len(chunk)
			if ctx.Err() == nil {
				code := ""
				var e *Error
				if errors.As(err, &e) {
					code = e.Code
				}
				rp.warn("call:"+code, fmt.Sprintf("%d record(s) not reported: %v", len(chunk), err))
			}
			continue
		}
		var again []recordIn
		for _, r := range dat.Rejected {
			if i, ok := number(r["index"]); ok && r["code"] == "output_too_large" && i >= 0 && int(i) < len(chunk) {
				rec := chunk[int(i)]
				if rec.Output, ok = shorterOutput(rec.Output); ok {
					again = append(again, rec)
					continue
				}
			}
			rp.failed++
			rp.warn("rejected:"+stringOf(r["code"]), fmt.Sprintf("record rejected: %s: %s", stringOf(r["code"]), stringOf(r["message"])))
		}
		for _, r := range dat.ScoresRejected {
			rp.warn("score:"+stringOf(r["code"]), fmt.Sprintf("evaluation result rejected: %v", r))
		}
		rp.pending = append(again, rp.pending...)
	}
}

// smallerBatch returns, for batch_too_large, the batch size to retry with: the platform's max when it gives one, else
// half. 0 means give up.
func smallerBatch(err error, size int) int {
	var e *Error
	if !errors.As(err, &e) || e.Code != "batch_too_large" || size <= 1 {
		return 0
	}
	if m, ok := number(e.Details["max"]); ok && m >= 1 && int(m) < size && m == float64(int(m)) {
		return int(m)
	}
	return max(1, size/2)
}
