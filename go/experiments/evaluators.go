package experiments

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
)

// EvaluationResult is one evaluator's result for one record.
//
// A local evaluator can return one (or a map[string]any with the keys assessment, value, label, explanation, error) to
// give an assessment together with a value or label and an explanation. Status is "ok" or "error" for local results;
// platform evaluators also give "skipped", and "pending" marks a deferred evaluator whose result has not arrived
// (StatusReason wait_timeout once the run stopped waiting). For boolean results Value is 1 (true) or 0 (false).
type EvaluationResult struct {
	Assessment   string   `json:"assessment"`
	Value        *float64 `json:"value"`
	Label        string   `json:"label"`
	Explanation  string   `json:"explanation"`
	Error        string   `json:"error"`
	DataType     string   `json:"data_type"`
	Status       string   `json:"status"`
	StatusReason string   `json:"status_reason"`
}

// EvaluatorFunc is a local evaluator. It returns a bool (pass / fail), a number, a string (a label), a map[string]any
// or an EvaluationResult; a returned error, a panic or any other type records an evaluator error.
type EvaluatorFunc func(ctx context.Context, input, output, expected any) (any, error)

// Evaluator is a local evaluator (NewEvaluator) or a platform evaluator (RemoteEvaluator).
type Evaluator struct {
	name   string
	fn     EvaluatorFunc
	remote bool
	spec   EvaluatorSpec
	err    error
}

// NewEvaluator names a local evaluator. The name is normalized to ^[a-z][a-z0-9_]{0,63}$ (lower case, other characters
// become _, leading non-letters and trailing underscores dropped); a name without letters makes New return an error.
func NewEvaluator(name string, fn EvaluatorFunc) Evaluator {
	n, err := normalizeName(name)
	if err == nil && fn == nil {
		err = fmt.Errorf("experiments: evaluator %q has no function", name)
	}
	return Evaluator{name: n, fn: fn, err: err}
}

// EvaluatorSpec declares what a local evaluator's results mean, so the platform can tell better from worse when it compares
// two experiments (contract §11.5). Every field may be left out. It does not change how return values are read.
type EvaluatorSpec struct {
	DataType string `json:"data_type,omitempty"` // "boolean", "numeric" or "categorical".
	// HigherIsBetter is the direction of a numeric result. nil leaves it to the platform: the score definition of the same
	// name, else true.
	HigherIsBetter *bool   `json:"higher_is_better,omitempty"`
	Labels         []Label `json:"labels,omitempty"`      // The labels of a categorical result, from worst to best.
	MinDelta       float64 `json:"min_delta,omitempty"`   // Differences up to this size count as no change.
	Revision       string  `json:"revision,omitempty"`    // Version of the scoring criteria; different ones are not comparable.
	JudgeModel     string  `json:"judge_model,omitempty"` // The model that judges, when one does.
}

// Label is one label of a categorical evaluator. Pass says whether it counts as passing; nil leaves that open.
type Label struct {
	Key  string `json:"key"`
	Pass *bool  `json:"pass,omitempty"`
}

// Bool returns a pointer to b, for EvaluatorSpec.HigherIsBetter and Label.Pass.
func Bool(b bool) *bool { return &b }

// WithSpec returns the local evaluator with its results declared. The platform keeps a platform evaluator's own type, so
// New returns an error for one with a spec.
func (e Evaluator) WithSpec(spec EvaluatorSpec) Evaluator {
	if e.remote && e.err == nil {
		e.err = fmt.Errorf("experiments: WithSpec is for local evaluators, %q is a platform evaluator", e.name)
	}
	e.spec = spec
	return e
}

// RemoteEvaluator references a platform evaluator by its name in the application's business group. The platform runs
// it: right away when it only reads the input, output and expected output, after the run is stored when it reads the
// run's steps (deferred).
func RemoteEvaluator(name string) Evaluator {
	n := strings.TrimSpace(name)
	var err error
	if n == "" {
		err = errors.New("experiments: RemoteEvaluator needs the evaluator name")
	}
	return Evaluator{name: n, remote: true, err: err}
}

// Name returns the evaluator's (normalized) name.
func (e Evaluator) Name() string { return e.name }

// SummaryEvaluatorFunc runs once over all rows, after deferred results arrived; it returns the same types as
// EvaluatorFunc.
type SummaryEvaluatorFunc func(ctx context.Context, rows []Row) (any, error)

// SummaryEvaluator is an evaluator over the whole experiment.
type SummaryEvaluator struct {
	name string
	fn   SummaryEvaluatorFunc
	err  error
}

// NewSummaryEvaluator names a summary evaluator; the name is normalized like NewEvaluator's.
func NewSummaryEvaluator(name string, fn SummaryEvaluatorFunc) SummaryEvaluator {
	n, err := normalizeName(name)
	if err == nil && fn == nil {
		err = fmt.Errorf("experiments: summary evaluator %q has no function", name)
	}
	return SummaryEvaluator{name: n, fn: fn, err: err}
}

// Name returns the summary evaluator's (normalized) name.
func (e SummaryEvaluator) Name() string { return e.name }

// normalizeName maps a name to a score name: lower case, characters other than a-z, 0-9 and _ become _, leading
// underscores and digits and trailing underscores are dropped, and the result is cut at 64 characters.
func normalizeName(name string) (string, error) {
	var b strings.Builder
	for _, r := range strings.ToLower(name) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	s := strings.TrimRight(strings.TrimLeft(b.String(), "_0123456789"), "_")
	if len(s) > 64 {
		s = s[:64]
	}
	if s == "" {
		return "", fmt.Errorf("experiments: evaluator name %q has no letters", name)
	}
	return s, nil
}

func errorResult(msg string) EvaluationResult {
	return EvaluationResult{Error: truncRunes(msg, 1024), Status: "error"}
}

func f64(v float64) *float64 { return &v }

// toResult maps a local evaluator's return value to a result (contract §11.5): bool -> boolean with pass / fail,
// a number -> numeric, a string -> categorical label, a map or EvaluationResult -> numeric with a value (boolean when
// the value is a bool), else categorical with a label, else boolean with only an assessment (value 1 / 0). Anything
// else, including nil, is an error.
func toResult(ret any) EvaluationResult {
	switch x := ret.(type) {
	case bool:
		r := EvaluationResult{Assessment: "fail", Value: f64(0), DataType: "boolean", Status: "ok"}
		if x {
			r.Assessment, r.Value = "pass", f64(1)
		}
		return r
	case string:
		return EvaluationResult{Label: x, DataType: "categorical", Status: "ok"}
	case EvaluationResult:
		return fromFields(map[string]any{"assessment": x.Assessment, "value": valueOrNil(x.Value), "label": x.Label,
			"explanation": x.Explanation, "error": x.Error})
	case *EvaluationResult:
		if x == nil {
			return errorResult("unsupported return type")
		}
		return toResult(*x)
	case map[string]any:
		return fromFields(x)
	}
	if f, ok := number(ret); ok {
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return errorResult("non-finite value")
		}
		return EvaluationResult{Value: f64(f), DataType: "numeric", Status: "ok"}
	}
	return errorResult("unsupported return type")
}

func valueOrNil(v *float64) any {
	if v == nil {
		return nil
	}
	return *v
}

// number converts Go's numeric types (not bool) to float64.
func number(v any) (float64, bool) {
	switch x := v.(type) {
	case int:
		return float64(x), true
	case int8:
		return float64(x), true
	case int16:
		return float64(x), true
	case int32:
		return float64(x), true
	case int64:
		return float64(x), true
	case uint:
		return float64(x), true
	case uint8:
		return float64(x), true
	case uint16:
		return float64(x), true
	case uint32:
		return float64(x), true
	case uint64:
		return float64(x), true
	case float32:
		return float64(x), true
	case float64:
		return x, true
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	}
	return 0, false
}

func fromFields(f map[string]any) EvaluationResult {
	explanation := stringOf(f["explanation"])
	if e := stringOf(f["error"]); e != "" {
		r := errorResult(e)
		r.Explanation = explanation
		return r
	}
	rawAssessment := f["assessment"]
	assessment := strings.ToLower(strings.TrimSpace(stringOf(rawAssessment)))
	if assessment != "" && assessment != "pass" && assessment != "fail" {
		return errorResult(fmt.Sprintf("invalid assessment %q: use pass, fail or leave it empty", stringOf(rawAssessment)))
	}
	label := stringOf(f["label"])
	out := EvaluationResult{Assessment: assessment, Label: label, Explanation: explanation, Status: "ok"}
	switch v := f["value"].(type) {
	case nil:
		switch {
		case label != "":
			out.DataType = "categorical"
		case assessment != "":
			out.DataType = "boolean"
			out.Value = f64(0)
			if assessment == "pass" {
				out.Value = f64(1)
			}
		default:
			return errorResult("no value, label or assessment")
		}
	case bool:
		out.DataType = "boolean"
		out.Value = f64(0)
		if v {
			out.Value = f64(1)
		}
		if out.Assessment == "" {
			out.Assessment = map[bool]string{true: "pass", false: "fail"}[v]
		}
	default:
		n, ok := number(v)
		if !ok || math.IsNaN(n) || math.IsInf(n, 0) {
			return errorResult("value must be a finite number or a bool")
		}
		out.Value, out.DataType = f64(n), "numeric"
	}
	return out
}

// recordValue is the value sent to record/add and finish: a bool for boolean results, a number for numeric ones.
func (r EvaluationResult) recordValue() any {
	if r.Value == nil {
		return nil
	}
	if r.DataType == "boolean" {
		return *r.Value != 0
	}
	return *r.Value
}

// platformScore is a result as the platform reports it (experiment/evaluate's score, experiment/eval/list's items).
type platformScore struct {
	DataType     string          `json:"data_type"`
	Value        json.RawMessage `json:"value"`
	Label        string          `json:"label"`
	Assessment   string          `json:"assessment"`
	Explanation  string          `json:"explanation"`
	Status       string          `json:"status"`
	StatusReason string          `json:"status_reason"`
}

func (s platformScore) result() EvaluationResult {
	status := s.Status
	if status == "" {
		status = "ok"
	}
	r := EvaluationResult{Assessment: s.Assessment, Value: rawValue(s.Value), Label: s.Label, Explanation: s.Explanation,
		DataType: s.DataType, Status: status, StatusReason: s.StatusReason}
	if status == "error" {
		r.Error = s.StatusReason
	}
	return r
}

// rawValue reads a JSON number or bool (true = 1); anything else is nil.
func rawValue(raw json.RawMessage) *float64 {
	switch s := string(bytes.TrimSpace(raw)); s {
	case "", "null":
		return nil
	case "true":
		return f64(1)
	case "false":
		return f64(0)
	}
	var f float64
	if json.Unmarshal(raw, &f) != nil {
		return nil
	}
	return &f
}
