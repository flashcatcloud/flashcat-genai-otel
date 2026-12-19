package codebuddy

import (
	"encoding/json"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/flashcatcloud/flashcat-genai-otel/hook/internal/model"
)

// run accumulates the steps of one agent run: a main-transcript turn or a
// whole subagent file. Items are fed in file order.
type run struct {
	steps   []model.Step
	llmIdx  map[string]int // providerData.messageId → index in steps
	toolIdx map[string]int // callId → index in steps

	pendingInput []model.Message // inputs of the next model call

	input   string // first prompt of the run
	output  string // text of the last assistant message
	start   time.Time
	end     time.Time
	cwd     string
	session string

	apiError string // providerData.error of the last model response
	// lastKind is the type of the last turn item: a run that ends on a tool
	// call or result instead of an assistant message did not finish.
	lastKind string

	// lastRelevant is the end offset of the last turn item; used to tell
	// whether an emitted turn grew afterwards.
	lastRelevant int64
	// lastInput is the time of the latest tool result; a model call cannot
	// start before it.
	lastInput time.Time
	// background holds the callIds of Agent calls whose subagent runs in the
	// background (mode "background"): their own end is not known here.
	background map[string]bool
}

func newRun() *run {
	return &run{llmIdx: map[string]int{}, toolIdx: map[string]int{}, background: map[string]bool{}}
}

func (u *run) touch(t time.Time) {
	if t.IsZero() {
		return
	}
	if u.start.IsZero() || t.Before(u.start) {
		u.start = t
	}
	if t.After(u.end) {
		u.end = t
	}
}

// add feeds one item.
func (u *run) add(it *item) {
	if it.Cwd != "" {
		u.cwd = it.Cwd
	}
	if it.SessionID != "" && u.session == "" {
		u.session = it.SessionID
	}
	switch it.Type {
	case "message":
		if it.Role == "user" {
			u.addUser(it)
			return
		}
		if it.Role == "assistant" {
			u.addModelItem(it)
		}
	case "reasoning", "function_call":
		u.addModelItem(it)
	case "function_call_result":
		u.addToolResult(it)
	}
}

func (u *run) addUser(it *item) {
	// A skipRun user message is no work of the turn: /exit appends one with
	// the finished turn's request id. It neither stretches the turn to the
	// exit time nor makes it count as grown and be sent again.
	if !it.ProviderData.SkipRun {
		u.lastRelevant = it.end
		u.touch(it.ts)
	}
	text := contentText(it.Content)
	if u.input == "" && it.isTurnStart() {
		u.input = text
	}
	if text != "" {
		u.pendingInput = append(u.pendingInput, model.Message{Role: "user", Parts: []model.Part{{Type: "text", Content: text}}})
	}
}

// addModelItem adds a reasoning, assistant message or function_call item to
// the model call it came from: all output items of one response share
// providerData.messageId, and the last one carries the usage.
func (u *run) addModelItem(it *item) {
	if it.ProviderData.IsReferenceRead {
		return
	}
	u.lastRelevant = it.end
	u.lastKind = it.Type
	u.touch(it.ts)
	pd := &it.ProviderData
	key := pd.MessageID
	if key == "" {
		key = it.ID
	}
	idx, ok := u.llmIdx[key]
	if !ok {
		m := pd.Model
		if m == "" {
			m = pd.RequestModelID
		}
		step := model.Step{
			Kind:  model.StepLLM,
			Key:   key,
			Start: u.llmStart(it.ts),
			End:   it.ts,
			LLM: &model.LLMCall{
				Provider:      provider(m),
				RequestModel:  firstNonEmpty(pd.RequestModelID, m),
				ResponseModel: m,
				ResponseID:    pd.MessageID,
				InputMessages: u.pendingInput,
			},
		}
		u.pendingInput = nil
		u.steps = append(u.steps, step)
		idx = len(u.steps) - 1
		u.llmIdx[key] = idx
	}
	step := &u.steps[idx]
	if !it.ts.IsZero() {
		if step.Start.IsZero() {
			step.Start = it.ts
		}
		step.End = it.ts
	}
	call := step.LLM
	if call.ResponseModel == "" && pd.Model != "" {
		call.ResponseModel, call.Provider = pd.Model, provider(pd.Model)
	}
	if us, ok := it.usage(); ok {
		call.Usage = us
	}
	if e := errorText(pd.Error); e != "" {
		u.apiError = e
		call.FinishReasons = []string{"error"}
	} else if it.Type == "message" {
		u.apiError = ""
	}
	switch it.Type {
	case "reasoning":
		if text := contentText(it.Content); text != "" {
			appendPart(call, model.Part{Type: "reasoning", Content: text})
		}
	case "message":
		text := contentText(it.Content)
		appendPart(call, model.Part{Type: "text", Content: text})
		if text != "" {
			u.output = text
		}
		if it.Status != "" && it.Status != "completed" {
			call.FinishReasons = []string{it.Status}
		} else if len(call.FinishReasons) == 0 {
			call.FinishReasons = []string{"stop"}
		}
	case "function_call":
		args := it.arguments()
		appendPart(call, model.Part{Type: "tool_call", ID: it.CallID, Name: it.Name, Arguments: args})
		call.FinishReasons = []string{"tool_calls"}
		if _, dup := u.toolIdx[it.CallID]; dup || it.CallID == "" {
			return
		}
		u.steps = append(u.steps, model.Step{
			Kind:  model.StepTool,
			Key:   it.CallID,
			Start: it.ts,
			Tool: &model.ToolCall{
				Name:      it.Name,
				CallID:    it.CallID,
				Arguments: args,
				Status:    model.StatusOK,
			},
		})
		u.toolIdx[it.CallID] = len(u.steps) - 1
	}
}

// usage reads the response usage from message.usage, falling back to
// providerData.usage. input_tokens already includes cache reads (OpenAI
// semantics, as CodeBuddy's own context accounting uses it); cache tokens are
// added only when they exceed it, like Cursor's (CONTRACT §5.3).
func (it *item) usage() (model.Usage, bool) {
	var sdk sdkUsage
	hasSDK := len(it.ProviderData.Usage) > 0 && json.Unmarshal(it.ProviderData.Usage, &sdk) == nil
	var out model.Usage
	switch {
	case it.Message != nil && it.Message.Usage != nil:
		m := it.Message.Usage
		out = model.Usage{InputTokens: m.InputTokens, OutputTokens: m.OutputTokens, CacheReadTokens: m.CacheRead, CacheWriteTokens: m.CacheCreation}
	case hasSDK:
		out = model.Usage{
			InputTokens:     sdk.InputTokens,
			OutputTokens:    sdk.OutputTokens,
			CacheReadTokens: details(sdk.InputTokensDetails, "cached_tokens", "cache_read_input_tokens"),
		}
	default:
		return model.Usage{}, false
	}
	if hasSDK {
		out.ReasoningTokens = details(sdk.OutputTokensDetails, "reasoning_tokens", "thought_tokens")
	}
	if c := out.CacheReadTokens + out.CacheWriteTokens; c > out.InputTokens {
		out.InputTokens += c
	}
	if out.InputTokens == 0 && out.OutputTokens == 0 {
		return model.Usage{}, false
	}
	return out, true
}

func (u *run) addToolResult(it *item) {
	if it.ProviderData.IsReferenceRead {
		return // UI notice with a fresh callId, not a tool call
	}
	u.lastRelevant = it.end
	u.lastKind = it.Type
	u.touch(it.ts)
	if it.ts.After(u.lastInput) {
		u.lastInput = it.ts
	}
	text := contentText(it.Output)
	u.pendingInput = append(u.pendingInput, model.Message{Role: "tool", Parts: []model.Part{{Type: "tool_call_response", ID: it.CallID, Response: text}}})
	idx, ok := u.toolIdx[it.CallID]
	if !ok {
		return
	}
	step := &u.steps[idx]
	step.End = it.ts
	tc := step.Tool
	tc.Result = text
	tr := it.toolResult()
	switch {
	case tr.IsError || errorText(tr.Error) != "":
		tc.Status, tc.ErrorMessage = model.StatusError, firstLine(firstNonEmpty(errorText(tr.Error), text))
	case it.Status != "" && it.Status != "completed":
		tc.Status, tc.ErrorMessage = model.StatusError, it.Status
	}
	if sa := tr.SubAgent; sa != nil && sa.SessionID != "" {
		// Placeholder carrying the child session; replaced by the parsed
		// subagent file when one is found.
		tc.Subagent = &model.Subagent{ID: sa.SessionID, Type: sa.Role}
		if sa.Mode == "background" {
			u.background[it.CallID] = true
		}
	}
}

// llmStart is when a model call whose first item was written at first
// started: the latest end of the earlier steps of this run (the run start for
// the first one), but not before the latest tool result and never after its
// own first item.
func (u *run) llmStart(first time.Time) time.Time {
	start := u.start
	for _, s := range u.steps {
		if s.End.After(start) {
			start = s.End
		}
	}
	if u.lastInput.After(start) {
		start = u.lastInput
	}
	if start.IsZero() || (!first.IsZero() && start.After(first)) {
		return first
	}
	return start
}

// appendPart adds a part to the call's single assistant output message,
// merging consecutive text parts.
func appendPart(call *model.LLMCall, p model.Part) {
	if p.Type == "text" && p.Content == "" {
		return
	}
	if len(call.OutputMessages) == 0 {
		call.OutputMessages = []model.Message{{Role: "assistant"}}
	}
	msg := &call.OutputMessages[0]
	if p.Type == "text" {
		if n := len(msg.Parts); n > 0 && msg.Parts[n-1].Type == "text" {
			msg.Parts[n-1].Content += "\n" + p.Content
			return
		}
	}
	msg.Parts = append(msg.Parts, p)
}

// status of the run: an API error, a run that stopped on a tool call or
// result (interrupted), or OK.
func (u *run) status() (model.Status, string) {
	switch {
	case u.apiError != "":
		return model.StatusError, u.apiError
	case u.lastKind == "function_call" || u.lastKind == "function_call_result":
		return model.StatusAborted, "aborted"
	}
	return model.StatusOK, ""
}

// provider maps a CodeBuddy model id to gen_ai.provider.name. CodeBuddy calls
// its own gateway for every vendor, so the vendor is read from the model name;
// aliases (default-model, fast-model…) and custom models fall back to
// codebuddy. Names follow the Flashcat price table's provider aliases.
func provider(m string) string {
	s := strings.ToLower(strings.TrimSpace(m))
	if i := strings.LastIndexByte(s, '/'); i >= 0 {
		s = s[i+1:] // vendor/model ids of custom models
	}
	switch {
	case strings.HasPrefix(s, "claude"):
		return "anthropic"
	case strings.HasPrefix(s, "gpt"), strings.HasPrefix(s, "o1"), strings.HasPrefix(s, "o3"),
		strings.HasPrefix(s, "o4"), strings.HasPrefix(s, "codex"):
		return "openai"
	case strings.HasPrefix(s, "gemini"):
		return "google"
	case strings.HasPrefix(s, "grok"):
		return "xai"
	case strings.HasPrefix(s, "deepseek"):
		return "deepseek"
	case strings.HasPrefix(s, "glm"):
		return "zhipu"
	case strings.HasPrefix(s, "kimi"), strings.HasPrefix(s, "moonshot"):
		return "moonshot_ai"
	case strings.HasPrefix(s, "hunyuan"), strings.HasPrefix(s, "hy"):
		return "tencent"
	case strings.HasPrefix(s, "minimax"):
		return "minimax"
	case strings.HasPrefix(s, "qwen"):
		return "dashscope"
	case strings.HasPrefix(s, "doubao"):
		return "volcengine"
	}
	return "codebuddy"
}

func firstNonEmpty(vs ...string) string {
	for _, v := range vs {
		if v != "" {
			return v
		}
	}
	return ""
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 512 {
		cut := 512
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		s = s[:cut]
	}
	return s
}
