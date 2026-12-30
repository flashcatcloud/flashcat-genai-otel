package experiments

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"go.opentelemetry.io/otel/attribute"

	"github.com/flashcatcloud/flashcat-genai-otel/go/internal/expctx"
)

// Content on the experiment span (contract §11.1): one text message holding the JSON text of the value (strings as
// they are), cut at the main package's limit of 32768 characters. The runner writes it whatever the content capture
// switch says; the export pipeline masks it like content.
const (
	maxContentChars = 32 * 1024
	truncatedMark   = "…[truncated]"
	minOutputChars  = 100 // Always below the platform's size limit, whose lowest setting is 1024 bytes.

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

// contentText is valueText cut at maxContentChars, plus its length before the cut.
func contentText(v any) (text string, n int, cut bool) {
	text = valueText(v)
	n = utf8.RuneCountInString(text)
	if cut = n > maxContentChars; cut {
		text = truncRunes(text, maxContentChars) + truncatedMark
	}
	return text, n, cut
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
	text, n, cut := contentText(v)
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

// reportedOutput is the task's return value as it goes to the platform with the record: the text the experiment span
// records, cut and masked by the same rules (contract §6), and a JSON value again when that text still is one.
func reportedOutput(v any) json.RawMessage {
	text, _, cut := contentText(v)
	text, short := expctx.Mask(text)
	if short {
		text += truncatedMark
	}
	switch v.(type) {
	case string, []byte:
	default:
		if !cut && !short && json.Valid([]byte(text)) {
			return json.RawMessage(text)
		}
	}
	return textJSON(text)
}

// shorterOutput is half of a reported output, for a platform whose size limit is lower than the runner's. It reports false
// when nothing is left to cut.
func shorterOutput(output json.RawMessage) (json.RawMessage, bool) {
	var text string
	if json.Unmarshal(output, &text) != nil {
		text = string(output)
	}
	text = strings.TrimSuffix(text, truncatedMark)
	n := utf8.RuneCountInString(text)
	if n <= minOutputChars {
		return nil, false
	}
	return textJSON(truncRunes(text, n/2) + truncatedMark), true
}

func textJSON(text string) json.RawMessage {
	b, _ := marshalJSON(text) // A string always encodes.
	return b
}

// jsonable returns v when it can be encoded as JSON, else its fmt text, so one odd value never fails a request.
func jsonable(v any) any {
	if _, err := marshalJSON(v); err != nil {
		return fmt.Sprintf("%v", v)
	}
	return v
}
