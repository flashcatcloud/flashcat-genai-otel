package flashcatgenai

import (
	"context"
	"log/slog"
	"regexp"

	"go.opentelemetry.io/otel/baggage"

	"github.com/flashcatcloud/flashcat-genai-otel/go/internal/expctx"
)

// Formats of the experiment marks (contract §11.8).
var (
	experimentIDPattern = regexp.MustCompile(`^[1-9][0-9]{0,18}$`)
	itemKeyPattern      = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	execPattern         = regexp.MustCompile(`^[1-9][0-9]{0,3}\.[1-9][0-9]{0,3}$`) // <run_index>.<attempt>, both from 1.
)

// WithExperimentMark returns a context that marks every span started from it as part of one experiment record
// (contract §11.8). Use it in services that get the marks in their own way, such as a field of a chat message or a queue
// job.
//
// experimentID is the platform's experiment ID in decimal, itemKey the sample's item key, and exec the execution number
// "<run_index>.<attempt>", for example "2.1". The call is explicit, so FLASHCAT_ACCEPT_EXPERIMENT does not apply. It takes
// precedence over marks already in ctx and in baggage.
//
// With an invalid argument, ctx is returned unchanged and one warning per argument is logged.
func WithExperimentMark(ctx context.Context, experimentID, itemKey, exec string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	ok := true
	for _, arg := range []struct {
		name, value, rule string
		pattern           *regexp.Regexp
	}{
		{"experimentID", experimentID, "必须是平台的实验 ID（十进制正整数）", experimentIDPattern},
		{"itemKey", itemKey, "必须是样例的 item_key（最长 64 个字母、数字、下划线或短横线）", itemKeyPattern},
		{"exec", exec, `必须是 <run_index>.<attempt>（两个 1 到 9999 的整数，例如 "2.1"）`, execPattern},
	} {
		if arg.pattern.MatchString(arg.value) {
			continue
		}
		ok = false
		// Once per argument: a service may pass bad marks on every message.
		if _, warned := global.markWarned.LoadOrStore(arg.name, true); !warned {
			slog.Warn("flashcat-genai-otel: WithExperimentMark 的 "+arg.name+" "+arg.rule+"；不写实验标记", "value", clip(arg.value, 80))
		}
	}
	if !ok {
		return ctx
	}
	return expctx.WithExec(ctx, experimentID, itemKey, exec)
}

func clip(s string, limit int) string {
	if r := []rune(s); len(r) > limit {
		return string(r[:limit]) + "…"
	}
	return s
}

// baggageMarks reads the experiment marks from baggage. The experiment ID and the item key count only together. A
// malformed execution number is dropped and the other two are kept.
func baggageMarks(ctx context.Context) (experimentID, itemKey, exec string) {
	bag := baggage.FromContext(ctx)
	experimentID, itemKey = bag.Member(expctx.AttrExperimentID).Value(), bag.Member(expctx.AttrItemID).Value()
	if !experimentIDPattern.MatchString(experimentID) || !itemKeyPattern.MatchString(itemKey) {
		return "", "", ""
	}
	if exec = bag.Member(expctx.AttrExec).Value(); !execPattern.MatchString(exec) {
		exec = ""
	}
	return experimentID, itemKey, exec
}
