// Package expctx is the private link between the SDK and its experiment runner (package experiments).
//
// The runner puts the experiment ID and the sample's item key into the context with With; the SDK's span processor
// reads them with From at span start and writes flashcat.experiment.id and flashcat.dataset.item_id on the span
// (contract §11.1). The package also lets the runner reach the process's SDK handle without a public API.
package expctx

import "context"

// Attribute keys of the two experiment marks.
const (
	AttrExperimentID = "flashcat.experiment.id"
	AttrItemID       = "flashcat.dataset.item_id"
)

type key struct{}

type marks struct {
	experimentID string
	itemKey      string
}

// With returns a context carrying the experiment marks. An empty itemKey marks spans with the experiment ID only.
func With(ctx context.Context, experimentID, itemKey string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, key{}, marks{experimentID: experimentID, itemKey: itemKey})
}

// From returns the marks stored by With, or empty strings.
func From(ctx context.Context) (experimentID, itemKey string) {
	if ctx == nil {
		return "", ""
	}
	m, _ := ctx.Value(key{}).(marks)
	return m.experimentID, m.itemKey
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
