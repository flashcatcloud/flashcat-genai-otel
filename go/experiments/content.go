package experiments

import (
	"fmt"
	"unicode/utf8"

	"go.opentelemetry.io/otel/attribute"
)

// Content on the experiment span (contract §11.1): one text message holding the JSON text of the value (strings as
// they are), cut at the main package's limit of 32768 characters. The runner writes it whatever the content capture
// switch says; the export pipeline masks it like content.
const (
	maxContentChars = 32 * 1024
	truncatedMark   = "…[truncated]"

	attrInputMessages  = "gen_ai.input.messages"
	attrOutputMessages = "gen_ai.output.messages"
	attrInputChars     = "flashcat.content.input_chars"
	attrOutputChars    = "flashcat.content.output_chars"
	attrTruncated      = "flashcat.content_truncated"
)

// valueText is the text of a value: a string as it is, anything else as JSON (fmt's %v when it cannot be encoded).
func valueText(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case []byte:
		return string(x)
	}
	b, err := marshalJSON(v)
	if err != nil {
		return fmt.Sprintf("%v", v)
	}
	return string(b)
}

type contentPart struct {
	Type    string `json:"type"`
	Content string `json:"content"`
}

type contentMessage struct {
	Role  string        `json:"role"`
	Parts []contentPart `json:"parts"`
}

// contentAttrs returns gen_ai.input.messages (or gen_ai.output.messages) for v, plus the length before truncation and
// flashcat.content_truncated when the text was cut.
func contentAttrs(v any, output bool) []attribute.KeyValue {
	key, role, charsKey := attrInputMessages, "user", attrInputChars
	if output {
		key, role, charsKey = attrOutputMessages, "assistant", attrOutputChars
	}
	text := valueText(v)
	n := utf8.RuneCountInString(text)
	cut := n > maxContentChars
	if cut {
		text = truncRunes(text, maxContentChars) + truncatedMark
	}
	b, err := marshalJSON([]contentMessage{{Role: role, Parts: []contentPart{{Type: "text", Content: text}}}})
	if err != nil {
		return nil
	}
	attrs := []attribute.KeyValue{attribute.String(key, string(b))}
	if cut {
		attrs = append(attrs, attribute.Int(charsKey, n), attribute.Bool(attrTruncated, true))
	}
	return attrs
}

// jsonable returns v when it can be encoded as JSON, else its fmt text, so one odd value never fails a request.
func jsonable(v any) any {
	if _, err := marshalJSON(v); err != nil {
		return fmt.Sprintf("%v", v)
	}
	return v
}
