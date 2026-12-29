package experiments

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Records per record/add call (the platform accepts up to its record_batch_max setting, 100 by default) and the
// longest a finished record waits before it is sent, so the experiment page shows progress. Variables for tests.
var (
	recordBatch    = 20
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

type recordIn struct {
	ItemKey     string       `json:"item_key"`
	RunIndex    int          `json:"run_index"`
	TraceID     string       `json:"trace_id"`
	SpanID      string       `json:"span_id"`
	Status      string       `json:"status"`
	Error       string       `json:"error"`
	DurationMs  int64        `json:"duration_ms"`
	Evaluations []recordEval `json:"evaluations"`
}

// reporter collects finished records on the goroutine that runs the experiment and sends them in batches with
// experiment/record/add. Evaluations hold local evaluators only; the platform writes the platform evaluators' results.
type reporter struct {
	c       *client
	id      int64
	local   []string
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
	rec := recordIn{ItemKey: row.ItemKey, RunIndex: row.RunIndex, TraceID: row.TraceID, SpanID: row.SpanID, Status: "ok",
		Error: row.Error, DurationMs: row.DurationMs, Evaluations: []recordEval{}}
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

func (rp *reporter) flush(ctx context.Context) {
	for len(rp.pending) > 0 {
		n := min(rp.batch, len(rp.pending))
		chunk := append([]recordIn(nil), rp.pending[:n]...)
		rp.pending = rp.pending[n:]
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
		for _, r := range dat.Rejected {
			rp.failed++
			rp.warn("rejected:"+stringOf(r["code"]), fmt.Sprintf("record rejected: %s: %s", stringOf(r["code"]), stringOf(r["message"])))
		}
		for _, r := range dat.ScoresRejected {
			rp.warn("score:"+stringOf(r["code"]), fmt.Sprintf("evaluation result rejected: %v", r))
		}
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
