package experiments

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"
)

// Deferred platform evaluators (contract §11.7): the platform evaluates them once the run is stored; the runner polls
// experiment/eval/list after the last record. Variables for tests.
var (
	pollInterval = 2 * time.Second
	evalListPage = 500
)

const maxPagesPerPoll = 1000

type pairKey struct {
	itemKey  string
	runIndex int
	name     string
}

type evalItem struct {
	ID        int64  `json:"id"`
	ItemKey   string `json:"item_key"`
	RunIndex  int    `json:"run_index"`
	Evaluator string `json:"evaluator"`
	platformScore
}

type evalListDat struct {
	Items   []evalItem       `json:"items"`
	Counts  map[string]int64 `json:"counts"`
	HasMore bool             `json:"has_more"`
}

func terminal(status string) bool { return status == "ok" || status == "error" || status == "skipped" }

// waitDeferred merges deferred results into rows until all arrived or the wait timeout passed, then marks the rest
// pending with status reason wait_timeout. It returns the seconds waited and how many results are still missing.
func (r *run) waitDeferred(base context.Context, rows []Row, timeout time.Duration) (float64, int) {
	pending := map[pairKey]int{}
	for i, row := range rows {
		if row.Error != "" {
			continue // Failed records have no deferred tasks; their evaluators are skipped (task_error).
		}
		for _, ev := range r.evals {
			if ev.mode == modeDeferred && row.Evaluations[ev.name].Status == statusPending {
				pending[pairKey{row.ItemKey, row.RunIndex, ev.name}] = i
			}
		}
	}
	if len(pending) == 0 {
		return 0, 0
	}
	start := time.Now()
	if timeout > 0 {
		deadline := start.Add(timeout)
		var cursor int64
		quick := false
		for {
			p := r.pollDeferred(base, deadline, &cursor, pending, rows)
			if p.stop || len(pending) == 0 {
				break
			}
			if p.platformPending == 0 && !p.sawUnfinished {
				break // The platform has nothing left for this experiment.
			}
			if p.platformPending == 0 && !quick {
				quick = true // An item finished between the page and the counts: fetch once more right away.
				continue
			}
			quick = false
			now := time.Now()
			if !now.Before(deadline) {
				break
			}
			if sleepCtx(base, min(pollInterval, deadline.Sub(now))) != nil {
				break
			}
		}
	}
	waited := roundSeconds(time.Since(start).Seconds())
	for k, i := range pending {
		rows[i].Evaluations[k.name] = EvaluationResult{Status: statusPending, StatusReason: reasonWaitTimeout}
	}
	return waited, len(pending)
}

type pollResult struct {
	stop            bool  // Stop waiting: the platform cannot report deferred results.
	platformPending int64 // pending + queued for the experiment, -1 when unknown.
	sawUnfinished   bool  // An item of this poll was not finished yet (or the poll failed and should be repeated).
}

// pollDeferred reads experiment/eval/list once, from just after the last id below which every task is finished. Tasks
// finish out of id order, so the next poll starts again at the first unfinished one rather than after the last id
// returned; a filter on finished tasks would skip a task that finishes after a later one was returned.
func (r *run) pollDeferred(base context.Context, deadline time.Time, cursor *int64, pending map[pairKey]int, rows []Row) pollResult {
	res := pollResult{platformPending: -1}
	afterID, prefix, unfinished := *cursor, *cursor, false
	for page := 0; page < maxPagesPerPoll; page++ {
		timeout := min(defaultTimeout, max(time.Until(deadline), 2*time.Second))
		var dat evalListDat
		err := r.c.call(base, "experiment/eval/list", map[string]any{"experiment_id": r.id, "after_id": afterID,
			"limit": evalListPage, "status": ""}, &dat, callOpts{timeout: timeout, noRetry: true})
		if err != nil {
			var e *Error
			switch {
			case base.Err() != nil:
				res.stop = true
			case errors.As(err, &e) && (e.Code == "" || e.Code == "http_404"):
				slog.Warn(fmt.Sprintf("flashcat experiments: the platform does not report deferred results "+
					"(experiment/eval/list: %v); deferred evaluators stay pending and show up on the experiment page", err))
				res.stop = true
			case retryableError(err) || errors.Is(err, context.DeadlineExceeded):
				r.warnOnce("eval_list:retry", fmt.Sprintf("experiment/eval/list failed: %v; trying again until the wait timeout", err))
				res.sawUnfinished = true
			default:
				slog.Warn(fmt.Sprintf("flashcat experiments: experiment/eval/list failed: %v; not waiting for deferred evaluators", err))
				res.stop = true
			}
			break
		}
		for _, it := range dat.Items {
			if terminal(it.Status) {
				k := pairKey{it.ItemKey, it.RunIndex, it.Evaluator}
				if i, ok := pending[k]; ok {
					rows[i].Evaluations[k.name] = it.result()
					delete(pending, k)
				}
				if !unfinished && it.ID > prefix {
					prefix = it.ID
				}
			} else {
				unfinished = true
				res.sawUnfinished = true
			}
			afterID = max(afterID, it.ID)
		}
		if dat.Counts != nil {
			res.platformPending = dat.Counts["pending"] + dat.Counts["queued"]
		}
		if !dat.HasMore || len(dat.Items) == 0 {
			break
		}
	}
	*cursor = prefix
	return res
}
