package experiments

import (
	"fmt"
	"sort"
	"strings"
)

func (r *run) printSummary(rows []Row, status string, failedReports int, waited float64, unevaluated int) {
	fmt.Fprintln(summaryOut, formatSummary(r.exp.name, r.id, r.url, rows, r.evals, status, failedReports, r.deferred, waited, unevaluated))
}

// formatSummary is the summary printed at the end of a run: per evaluator the pass rate with numerator and
// denominator, the average of numeric results, label counts, errors, skipped and pending results; then the wait for
// deferred evaluators and the experiment URL.
func formatSummary(name string, id int64, url string, rows []Row, evals []evalSpec, status string, failedReports int,
	deferred bool, waited float64, unevaluated int) string {
	errs := 0
	for _, r := range rows {
		if r.Error != "" {
			errs++
		}
	}
	lines := []string{fmt.Sprintf("Experiment %q #%d %s: %d record(s), %d task error(s)", name, id, status, len(rows), errs)}
	for _, ev := range evals {
		var passed, judged, failed, skipped, pending, nums int
		var sum float64
		labels := map[string]int{}
		for _, row := range rows {
			if row.Error != "" {
				continue
			}
			x, ok := row.Evaluations[ev.name]
			if !ok {
				continue
			}
			switch x.Status {
			case "error":
				failed++
				continue
			case "skipped":
				skipped++
				continue
			case statusPending:
				pending++
				continue
			}
			switch x.Assessment {
			case "pass":
				passed++
				judged++
			case "fail":
				judged++
			}
			if x.DataType == "numeric" && x.Value != nil {
				sum += *x.Value
				nums++
			}
			if x.DataType == "categorical" && x.Label != "" {
				labels[x.Label]++
			}
		}
		var parts []string
		if judged > 0 {
			parts = append(parts, fmt.Sprintf("pass %d/%d (%.1f%%)", passed, judged, 100*float64(passed)/float64(judged)))
		}
		if nums > 0 {
			parts = append(parts, fmt.Sprintf("avg %.4g over %d", sum/float64(nums), nums))
		}
		if len(labels) > 0 {
			keys := make([]string, 0, len(labels))
			for k := range labels {
				keys = append(keys, k)
			}
			sort.Slice(keys, func(i, j int) bool {
				if labels[keys[i]] != labels[keys[j]] {
					return labels[keys[i]] > labels[keys[j]]
				}
				return keys[i] < keys[j]
			})
			var ls []string
			for _, k := range keys[:min(5, len(keys))] {
				ls = append(ls, fmt.Sprintf("%s=%d", k, labels[k]))
			}
			parts = append(parts, "labels "+strings.Join(ls, ", "))
		}
		if len(parts) == 0 {
			parts = append(parts, "no results")
		}
		parts = append(parts, fmt.Sprintf("errors %d", failed))
		if skipped > 0 {
			parts = append(parts, fmt.Sprintf("skipped %d", skipped))
		}
		if pending > 0 {
			parts = append(parts, fmt.Sprintf("pending %d", pending))
		}
		kind := ev.kind
		if ev.mode == modeDeferred {
			kind = "platform, deferred"
		}
		lines = append(lines, fmt.Sprintf("  %s (%s): %s", ev.name, kind, strings.Join(parts, ", ")))
	}
	if deferred {
		lines = append(lines, fmt.Sprintf("  deferred evaluators: waited %.1fs, %d result(s) not evaluated in time (the platform keeps evaluating them)",
			waited, unevaluated))
	}
	if failedReports > 0 {
		lines = append(lines, fmt.Sprintf("  %d record(s) could not be reported to the platform", failedReports))
	}
	if url != "" {
		lines = append(lines, "  "+url)
	}
	return strings.Join(lines, "\n")
}
