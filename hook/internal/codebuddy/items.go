package codebuddy

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"
	"time"
)

// item is one transcript line: an OpenAI Agents SDK input item (message,
// function_call, function_call_result, reasoning) or a CodeBuddy custom item
// (session-meta, turn-metrics, …) as LocalJsonlSessionStore appends it.
type item struct {
	ID        string          `json:"id"`
	Type      string          `json:"type"`
	Role      string          `json:"role"`
	Timestamp json.RawMessage `json:"timestamp"` // epoch ms; ISO strings are accepted too
	SessionID string          `json:"sessionId"`
	Cwd       string          `json:"cwd"`
	Status    string          `json:"status"`
	Content   json.RawMessage `json:"content"`

	// function_call / function_call_result
	CallID    string          `json:"callId"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"` // a JSON string holding the arguments
	Output    json.RawMessage `json:"output"`

	ProviderData providerData `json:"providerData"`
	// Message.Usage is the normalised usage CodeBuddy writes next to
	// providerData.usage on the last item of a model response.
	Message *struct {
		Usage *usage `json:"usage"`
	} `json:"message"`

	ts         time.Time
	start, end int64 // byte offsets of the line
}

type providerData struct {
	StartsNewUserRequest  *bool  `json:"startsNewUserRequest"`
	ConversationRequestID string `json:"conversationRequestId"`
	IsMeta                bool   `json:"isMeta"`
	IsAdditionalData      bool   `json:"isAdditionalData"`
	IsCompactInternal     bool   `json:"isCompactInternal"`
	IsCompacted           bool   `json:"isCompacted"`
	IsSummary             bool   `json:"isSummary"`
	IsReferenceRead       bool   `json:"isReferenceRead"`
	Agent                 string `json:"agent"`
	// SkipRun marks items written without an agent run of their own: local
	// command records (the one /exit appends), background task notices,
	// injected reminders, and the interrupt / rejection items of a run.
	SkipRun bool `json:"skipRun"`

	MessageID      string          `json:"messageId"`
	Model          string          `json:"model"`
	RequestModelID string          `json:"requestModelId"`
	Usage          json.RawMessage `json:"usage"`
	Error          json.RawMessage `json:"error"`
	ToolResult     json.RawMessage `json:"toolResult"`
}

// usage is message.usage (snake_case, written by normalizeUsageFormat).
// input_tokens is the request's prompt tokens and already includes cache reads.
type usage struct {
	InputTokens   int64 `json:"input_tokens"`
	OutputTokens  int64 `json:"output_tokens"`
	CacheRead     int64 `json:"cache_read_input_tokens"`
	CacheCreation int64 `json:"cache_creation_input_tokens"`
}

// sdkUsage is providerData.usage (the Agents SDK Usage object), used when
// message.usage is missing and for reasoning tokens.
type sdkUsage struct {
	InputTokens         int64           `json:"inputTokens"`
	OutputTokens        int64           `json:"outputTokens"`
	InputTokensDetails  json.RawMessage `json:"inputTokensDetails"`
	OutputTokensDetails json.RawMessage `json:"outputTokensDetails"`
}

// subAgentRef is function_call_result.providerData.toolResult.subAgent of an
// Agent call: the child session and how it ran.
type subAgentRef struct {
	SessionID        string `json:"sessionId"`
	ParentToolCallID string `json:"parentToolCallId"`
	Role             string `json:"role"` // agent type, general-purpose by default
	Mode             string `json:"mode"` // attached / background
	Status           string `json:"status"`
}

type toolResult struct {
	IsError  bool            `json:"isError"`
	Error    json.RawMessage `json:"error"`
	SubAgent *subAgentRef    `json:"subAgent"`
}

// knownTypes are the item types that take part in a turn.
var knownTypes = map[string]bool{
	"message": true, "function_call": true, "function_call_result": true, "reasoning": true,
}

// customTypes are CodeBuddy's own items (never sent to the model), skipped
// without logging. Other unknown types are counted in the log.
var customTypes = map[string]bool{
	"session-meta": true, "turn-metrics": true, "turn-stats": true, "acp-terminal-state": true,
	"model-usage": true, "credit-usage": true, "context-usage": true, "file-history-snapshot": true,
	"summary": true, "topic": true, "ai-title": true, "custom-title": true, "request-recovery": true,
	"checkpoint-restore": true, "resend-fork-notice": true,
}

func decodeItem(line []byte) (*item, bool) {
	var it item
	if err := json.Unmarshal(line, &it); err != nil {
		return nil, false
	}
	it.ts = parseTime(it.Timestamp)
	return &it, true
}

// parseTime reads epoch milliseconds (number or numeric string) or RFC 3339.
func parseTime(raw json.RawMessage) time.Time {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return time.Time{}
	}
	s := string(raw)
	if raw[0] == '"' {
		if err := json.Unmarshal(raw, &s); err != nil {
			return time.Time{}
		}
		if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
			return t
		}
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil && f > 0 {
		return time.UnixMilli(int64(f))
	}
	return time.Time{}
}

// isTurnStart mirrors InputItemUtils.isExternalUserPromptItem: a user message
// that starts a new request. Internal continuations carry isMeta with
// startsNewUserRequest false; skipRun records, compaction summaries and
// additional context are never prompts.
func (it *item) isTurnStart() bool {
	if it.Type != "message" || it.Role != "user" {
		return false
	}
	pd := &it.ProviderData
	if pd.SkipRun || pd.IsAdditionalData || pd.IsCompactInternal || pd.IsCompacted || pd.IsSummary || pd.Agent == "compact" {
		return false
	}
	if pd.StartsNewUserRequest != nil {
		return *pd.StartsNewUserRequest
	}
	return !pd.IsMeta
}

// turnKey is the request id CodeBuddy also sends as the Stop generation_id.
func (it *item) turnKey() string {
	if it.ProviderData.ConversationRequestID != "" {
		return it.ProviderData.ConversationRequestID
	}
	return it.ID
}

// part is one content entry: input_text / output_text / text / refusal /
// reasoning_text / input_image.
type part struct {
	Type    string `json:"type"`
	Text    string `json:"text"`
	Refusal string `json:"refusal"`
}

// contentText joins the text of a content field (a string or a part list).
func contentText(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	switch raw[0] {
	case '"':
		var s string
		_ = json.Unmarshal(raw, &s)
		return s
	case '[':
		var parts []part
		if json.Unmarshal(raw, &parts) != nil {
			return ""
		}
		var out []string
		for _, p := range parts {
			if t := p.text(); t != "" {
				out = append(out, t)
			}
		}
		return strings.Join(out, "\n")
	case '{':
		// A single part, as function_call_result.output is: an empty text
		// part is an empty result, not its JSON.
		var p part
		if json.Unmarshal(raw, &p) == nil && p.isPart() {
			return p.text()
		}
	}
	return string(raw)
}

func (p part) text() string {
	switch {
	case p.Text != "":
		return p.Text
	case p.Refusal != "":
		return p.Refusal
	case strings.Contains(p.Type, "image"):
		return "[image]"
	}
	return ""
}

// isPart reports whether an object is a content part rather than some other
// tool output that happens to be an object.
func (p part) isPart() bool {
	return p.Text != "" || p.Refusal != "" || p.Type == "text" || p.Type == "refusal" ||
		strings.HasSuffix(p.Type, "_text") || strings.Contains(p.Type, "image")
}

// arguments returns function_call.arguments as raw JSON text.
func (it *item) arguments() string {
	raw := bytes.TrimSpace(it.Arguments)
	if len(raw) > 0 && raw[0] == '"' {
		var s string
		if json.Unmarshal(raw, &s) == nil {
			return s
		}
	}
	return string(raw)
}

func (it *item) toolResult() toolResult {
	var tr toolResult
	if len(it.ProviderData.ToolResult) > 0 {
		_ = json.Unmarshal(it.ProviderData.ToolResult, &tr)
	}
	return tr
}

// errorText is providerData.error as text: a string, or an object's message.
func errorText(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" || string(raw) == "false" || string(raw) == `""` {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var o struct {
		Message string `json:"message"`
		Code    any    `json:"code"`
	}
	if json.Unmarshal(raw, &o) == nil && o.Message != "" {
		return o.Message
	}
	return "error"
}

// details reads a token detail (cached_tokens, reasoning_tokens) from an
// object or a list of objects, summing list entries.
func details(raw json.RawMessage, keys ...string) int64 {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return 0
	}
	var list []map[string]any
	if raw[0] == '{' {
		var m map[string]any
		if json.Unmarshal(raw, &m) != nil {
			return 0
		}
		list = []map[string]any{m}
	} else if json.Unmarshal(raw, &list) != nil {
		return 0
	}
	var n int64
	for _, m := range list {
		for _, k := range keys {
			if v, ok := m[k].(float64); ok {
				n += int64(v)
				break
			}
		}
	}
	return n
}
