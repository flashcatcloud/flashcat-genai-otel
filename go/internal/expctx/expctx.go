// Package expctx is the private link between the SDK and its experiment runner (package experiments).
//
// The runner puts the experiment ID and the sample's item key into the context with With. WithExec adds the execution
// number: for WithExperimentMark in the SDK, and for the task of an experiment on a running service. The SDK's span processor reads them with From at span start and writes
// flashcat.experiment.id, flashcat.dataset.item_id and flashcat.experiment.exec on the span (contract §11.1).
// The package also lets the runner reach the process's SDK handle and its masking rules without a public API.
package expctx

import "context"

// Attribute keys of the experiment marks. The baggage keys have the same names (contract §11.8).
const (
	AttrExperimentID = "flashcat.experiment.id"
	AttrItemID       = "flashcat.dataset.item_id"
	AttrExec         = "flashcat.experiment.exec"
)

type key struct{}

type marks struct {
	experimentID string
	itemKey      string
	exec         string
}

// With returns a context carrying the marks of an experiment without an execution number: the runner's own spans, and
// in-process runs, which are found by trace ID. An empty itemKey marks spans with the experiment ID only.
func With(ctx context.Context, experimentID, itemKey string) context.Context {
	return WithExec(ctx, experimentID, itemKey, "")
}

// WithExec is With plus the execution number, "<run_index>.<attempt>".
func WithExec(ctx context.Context, experimentID, itemKey, exec string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, key{}, marks{experimentID: experimentID, itemKey: itemKey, exec: exec})
}

// From returns the marks stored by With or WithExec, or empty strings.
func From(ctx context.Context) (experimentID, itemKey, exec string) {
	if ctx == nil {
		return "", "", ""
	}
	m, _ := ctx.Value(key{}).(marks)
	return m.experimentID, m.itemKey, m.exec
}

var sdkFunc func() any

// SetSDKFunc is called once by the SDK package's init to register how the current SDK handle is read.
func SetSDKFunc(f func() any) { sdkFunc = f }

// SDK returns the SDK handle created by Init (a *flashcatgenai.SDK), or nil before Init.
func SDK() any {
	if sdkFunc == nil {
		return nil
	}
	return sdkFunc()
}

var maskFunc func(string) (string, bool)

// SetMaskFunc is called once by the SDK package's init to register how content is masked.
func SetMaskFunc(f func(string) (string, bool)) { maskFunc = f }

// Mask applies the content rules and the size limit of the SDK's masking configuration (contract §6, L2 and L3), and
// reports whether the size limit cut the value.
func Mask(content string) (string, bool) {
	if maskFunc == nil {
		return content, false
	}
	return maskFunc(content)
}
