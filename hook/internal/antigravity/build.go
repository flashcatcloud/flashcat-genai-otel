package antigravity

import (
	"encoding/json"
	"fmt"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/flashcatcloud/flashcat-genai-otel/hook/internal/model"
)

// Step types and statuses as written in the transcript.
const (
	typeUserInput     = "USER_INPUT"
	typePlanner       = "PLANNER_RESPONSE"
	typeGeneric       = "GENERIC" // a tool result
	typeSystemMessage = "SYSTEM_MESSAGE"
	typeErrorMessage  = "ERROR_MESSAGE"
	typeCheckpoint    = "CHECKPOINT" // compaction: a summarization model call

	statusDone     = "DONE"
	statusError    = "ERROR"
	statusCanceled = "CANCELED"
	statusRunning  = "RUNNING" // a tool moved to a background task
)

// record is one transcript line.
type record struct {
	StepIndex       int        `json:"step_index"`
	Source          string     `json:"source"`
	Type            string     `json:"type"`
	Status          string     `json:"status"`
	CreatedAt       stamp      `json:"created_at"`
	Content         string     `json:"content"`
	Error           string     `json:"error"`
	ExitCode        *int       `json:"exit_code"`
	Model           string     `json:"model"`
	InputTokens     int64      `json:"input_tokens"`
	CacheReadTokens int64      `json:"cache_read_tokens"`
	OutputTokens    int64      `json:"output_tokens"`
	Thinking        string     `json:"thinking"`
	ToolCalls       []toolCall `json:"tool_calls"`
}

type toolCall struct {
	Name string          `json:"name"`
	Args json.RawMessage `json:"args"`
}

// stamp is an RFC 3339 time that decodes to zero instead of failing.
type stamp struct{ time.Time }

func (s *stamp) UnmarshalJSON(b []byte) error {
	var v string
	if json.Unmarshal(b, &v) != nil {
		return nil
	}
	if t, err := time.Parse(time.RFC3339Nano, v); err == nil {
		s.Time = t
	}
	return nil
}

// builder turns groups of records into Turns.
type builder struct {
	transcript string
	session    string
	cwd        string
	version    string
	depth      int // subagent nesting level
}

// stopReason is the Stop payload of the turn the hook ends.
type stopReason struct {
	name string // terminationReason
	err  string
}

// maxDepth bounds subagent nesting.
const maxDepth = 4

func (b *builder) turn(g group, windowEnd time.Time, live bool, reason *stopReason) (model.Turn, bool) {
	r := b.walk(g.recs, windowEnd)
	if len(r.steps) == 0 {
		return model.Turn{}, false // nothing ran, e.g. a slash command
	}
	t := model.Turn{
		Tool:        model.ToolAntigravity,
		SessionID:   b.session,
		TurnKey:     g.key,
		ToolVersion: b.version,
		Cwd:         b.cwd,
		Start:       g.firstTime(),
		End:         g.lastTime(),
		Input:       r.input,
		Output:      r.output,
		Steps:       r.steps,
	}
	if live && windowEnd.After(t.End) {
		t.End = windowEnd
	}
	t.Status, t.StatusMessage = r.status()
	if reason != nil {
		switch reason.name {
		case "USER_CANCELED":
			t.Status, t.StatusMessage = model.StatusAborted, "aborted"
		case "ERROR":
			t.Status, t.StatusMessage = model.StatusError, firstNonEmpty(reason.err, r.lastErr, "error")
		case "MAX_INVOCATIONS", "MAX_FORCED_INVOCATIONS", "MAX_TOKEN_BUDGET_EXCEEDED":
			t.Status, t.StatusMessage = model.StatusError, strings.ToLower(reason.name)
		case "":
		default: // NO_TOOL_CALL, TERMINAL_STEP_TYPE, TERMINAL_CUSTOM_HOOK, INJECTED_RESPONSE
			t.Status, t.StatusMessage = model.StatusOK, ""
		}
	}
	if r.unknown > 0 {
		log.Printf("antigravity: %s %s: skipped %d unmatched or unknown steps", b.session, g.key, r.unknown)
	}
	return t, true
}

// walked is what walk found in a run of records.
type walked struct {
	steps    []model.Step
	input    string
	output   string
	lastErr  string
	failed   bool // the run ended on an API error
	canceled bool // the run ended on a canceled step
	unknown  int
}

func (w *walked) status() (model.Status, string) {
	switch {
	case w.failed:
		return model.StatusError, firstNonEmpty(w.lastErr, "error")
	case w.canceled:
		return model.StatusAborted, "aborted"
	}
	return model.StatusOK, ""
}

// walk builds the model and tool calls of recs. end is when the last record
// stopped running.
func (b *builder) walk(recs []record, end time.Time) walked {
	var (
		w       walked
		pending []model.Message // inputs of the next model call
		queue   []int           // tool steps waiting for their result, in call order
		mdl     string          // latest model, for compaction calls
	)
	nextTime := func(i int) time.Time {
		for j := i + 1; j < len(recs); j++ {
			if !recs[j].CreatedAt.IsZero() {
				return recs[j].CreatedAt.Time
			}
		}
		return end
	}
	for i, r := range recs {
		at := r.CreatedAt.Time
		switch r.Type {
		case typeUserInput:
			text := userText(r.Content)
			if w.input == "" {
				w.input = text
			}
			pending = append(pending, textMessage("user", text))
			queue = nil
			w.failed, w.canceled = false, false
		case typeSystemMessage:
			text := systemText(r.Content)
			if w.input == "" && i == 0 {
				w.input = text
			}
			pending = append(pending, textMessage("system", text))
		case typePlanner:
			queue = nil
			if r.Model != "" {
				mdl = r.Model
			}
			call := &model.LLMCall{
				Provider:      provider(r.Model),
				RequestModel:  r.Model,
				ResponseModel: r.Model,
				Usage:         usage(r),
				InputMessages: pending,
			}
			pending = nil
			out := model.Message{Role: "assistant"}
			if s := strings.TrimSpace(r.Thinking); s != "" {
				out.Parts = append(out.Parts, model.Part{Type: "reasoning", Content: s})
			}
			if s := strings.TrimSpace(r.Content); s != "" {
				out.Parts = append(out.Parts, model.Part{Type: "text", Content: s})
				w.output = s
			}
			llmEnd := nextTime(i)
			step := model.Step{Kind: model.StepLLM, Key: fmt.Sprintf("llm-%d", r.StepIndex), Start: at, End: llmEnd, LLM: call}
			var tools []model.Step
			for k, tc := range r.ToolCalls {
				id := fmt.Sprintf("%d-%d", r.StepIndex, k)
				args := strings.TrimSpace(string(tc.Args))
				out.Parts = append(out.Parts, model.Part{Type: "tool_call", ID: id, Name: tc.Name, Arguments: args})
				tools = append(tools, model.Step{Kind: model.StepTool, Key: "tool-" + id, Start: llmEnd,
					Tool: &model.ToolCall{Name: tc.Name, CallID: id, Arguments: args, Status: model.StatusAborted, ErrorMessage: "no result"}})
			}
			switch {
			case r.Status == statusError:
				call.FinishReasons = []string{"error"}
				w.failed, w.lastErr = true, r.Error
			case r.Status == statusCanceled:
				call.FinishReasons = []string{"cancelled"}
				w.canceled = true
			case len(tools) > 0:
				call.FinishReasons = []string{"tool_calls"}
				w.failed, w.canceled = false, false
			default:
				call.FinishReasons = []string{"stop"}
				w.failed, w.canceled = false, false
			}
			if len(out.Parts) > 0 {
				call.OutputMessages = []model.Message{out}
			}
			w.steps = append(w.steps, step)
			for _, t := range tools {
				queue = append(queue, len(w.steps))
				w.steps = append(w.steps, t)
			}
		case typeGeneric:
			if len(queue) == 0 {
				w.unknown++
				continue
			}
			s := &w.steps[queue[0]]
			queue = queue[1:]
			tc := s.Tool
			s.Start = at
			s.End = completedAt(r.Content, at)
			if s.End.IsZero() {
				s.End = nextTime(i)
			}
			tc.Result = toolResult(r)
			tc.Status, tc.ErrorMessage = model.StatusOK, ""
			switch r.Status {
			case statusError, "INVALID":
				tc.Status, tc.ErrorMessage = model.StatusError, "error"
			case statusCanceled:
				tc.Status, tc.ErrorMessage = model.StatusAborted, "canceled"
				w.canceled = true
			case statusDone, statusRunning:
				if r.ExitCode != nil && *r.ExitCode != 0 {
					tc.Status, tc.ErrorMessage = model.StatusError, fmt.Sprintf("exit code %d", *r.ExitCode)
				}
			}
			pending = append(pending, model.Message{Role: "tool", Parts: []model.Part{
				{Type: "tool_call_response", ID: tc.CallID, Response: tc.Result},
			}})
			if tc.Name == "invoke_subagent" && tc.Status == model.StatusOK && b.depth < maxDepth {
				tc.Subagent = b.subagent(tc, r.Content, at, end)
			}
		case typeCheckpoint:
			// The summary was produced before the step was written.
			w.steps = append(w.steps, model.Step{Kind: model.StepLLM, Key: fmt.Sprintf("compact-%d", r.StepIndex), End: at,
				LLM: &model.LLMCall{Provider: provider(mdl), RequestModel: mdl, ResponseModel: mdl, Usage: usage(r), FinishReasons: []string{"stop"}}})
		case typeErrorMessage:
			w.failed, w.lastErr = true, r.Error
		default:
			w.unknown++
		}
	}
	return w
}

// usage maps step token counts to OTel semantics: input_tokens excludes
// cache reads in the transcript, OTel's input includes them.
func usage(r record) model.Usage {
	return model.Usage{
		InputTokens:     r.InputTokens + r.CacheReadTokens,
		OutputTokens:    r.OutputTokens,
		CacheReadTokens: r.CacheReadTokens,
	}
}

// provider maps a model name to gen_ai.provider.name (CONTRACT §4.7); the
// Gemini family and unknown names are Google's.
func provider(m string) string {
	m = strings.ToLower(m)
	switch {
	case strings.HasPrefix(m, "claude"):
		return "anthropic"
	case strings.HasPrefix(m, "gpt"), strings.HasPrefix(m, "o1"), strings.HasPrefix(m, "o3"), strings.HasPrefix(m, "o4"):
		return "openai"
	}
	return "google"
}

var (
	userRequestRe = regexp.MustCompile(`(?s)<USER_REQUEST>\s*(.*?)\s*</USER_REQUEST>`)
	systemMsgRe   = regexp.MustCompile(`(?s)<SYSTEM_MESSAGE>\r?\n(.*?)(?:\r?\n</SYSTEM_MESSAGE>|$)`)
	messageBodyRe = regexp.MustCompile(`(?s)^\[Message\][^\n]*?\bcontent=(.*)$`)
	createdAtRe   = regexp.MustCompile(`(?m)^Created At: (\S+)\r?\n?`)
	completedAtRe = regexp.MustCompile(`(?m)^Completed At: (\S+)\r?\n?`)
	subagentIDRe  = regexp.MustCompile(`"conversationId":\s*"([^"]+)"`)
	subagentLogRe = regexp.MustCompile(`"logAbsoluteUri":\s*"([^"]+)"`)
)

// userText is the prompt without the metadata Antigravity wraps around it.
func userText(s string) string {
	if m := userRequestRe.FindStringSubmatch(s); m != nil {
		return m[1]
	}
	return strings.TrimSpace(s)
}

// systemText is the message inside <SYSTEM_MESSAGE>, without the
// "[Message] timestamp=… sender=… content=" header of agent messages.
func systemText(s string) string {
	if m := systemMsgRe.FindStringSubmatch(s); m != nil {
		s = m[1]
	}
	if m := messageBodyRe.FindStringSubmatch(s); m != nil {
		s = m[1]
	}
	return strings.TrimSpace(s)
}

// completedAt is the "Completed At:" time of a tool result (zero if absent
// or earlier than start).
func completedAt(content string, start time.Time) time.Time {
	m := completedAtRe.FindStringSubmatch(content)
	if m == nil {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339Nano, m[1])
	if err != nil || t.Before(start) {
		return time.Time{}
	}
	return t
}

// toolResult is the result text without the timing header lines.
func toolResult(r record) string {
	s := createdAtRe.ReplaceAllString(r.Content, "")
	s = completedAtRe.ReplaceAllString(s, "")
	s = strings.TrimSpace(s)
	if s == "" {
		s = r.Error
	}
	return s
}

func textMessage(role, text string) model.Message {
	return model.Message{Role: role, Parts: []model.Part{{Type: "text", Content: text}}}
}

// maxSubagentFile bounds how much of a subagent transcript is read.
const maxSubagentFile = 64 << 20

// subagent nests the conversation an invoke_subagent call created: the
// steps it ran from the call until end (the end of the parent turn).
// Subagents run asynchronously; steps after end are not exported.
func (b *builder) subagent(tc *model.ToolCall, result string, start, end time.Time) *model.Subagent {
	m := subagentIDRe.FindStringSubmatch(result)
	if m == nil {
		return nil
	}
	id := m[1]
	path := b.subagentPath(id, result)
	if path == "" {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		log.Printf("antigravity: subagent %s: %v", id, err)
		return nil
	}
	defer f.Close()
	lines, _, err := readLines(f, 0)
	if err != nil {
		log.Printf("antigravity: subagent %s: %v", id, err)
	}
	from := start.Add(-time.Second) // created_at has second precision
	var recs []record
	for _, l := range lines {
		if !l.ok || l.start >= maxSubagentFile {
			continue
		}
		t := l.rec.CreatedAt.Time
		if t.IsZero() || (t.Before(from) || t.After(end)) {
			continue
		}
		recs = append(recs, l.rec)
	}
	if len(recs) == 0 {
		return nil
	}
	var args struct {
		Prompt   string `json:"Prompt"`
		Role     string `json:"Role"`
		TypeName string `json:"TypeName"`
	}
	_ = json.Unmarshal([]byte(tc.Arguments), &args)
	sub := &builder{transcript: path, session: b.session, cwd: b.cwd, version: b.version, depth: b.depth + 1}
	subEnd := recs[len(recs)-1].CreatedAt.Time
	w := sub.walk(recs, subEnd)
	sa := &model.Subagent{
		Type:   firstNonEmpty(args.TypeName, args.Role, "subagent"),
		ID:     id,
		Start:  recs[0].CreatedAt.Time,
		End:    subEnd,
		Input:  firstNonEmpty(args.Prompt, w.input),
		Output: w.output,
		Steps:  w.steps,
	}
	sa.Status, sa.StatusMessage = w.status()
	return sa
}

// subagentPath finds a subagent's transcript: the logAbsoluteUri of the
// invoke_subagent result, else brain/<id>/ next to the parent's.
func (b *builder) subagentPath(id, result string) string {
	if m := subagentLogRe.FindStringSubmatch(result); m != nil {
		if u, err := url.Parse(m[1]); err == nil && u.Scheme == "file" && u.Path != "" {
			p := fullTranscript(filepath.FromSlash(u.Path))
			if _, err := os.Stat(p); err == nil {
				return p
			}
		}
	}
	if strings.ContainsAny(id, `/\`) || id == "." || id == ".." {
		return ""
	}
	dir := appDir(b.transcript)
	if dir == "" {
		return ""
	}
	p := fullTranscript(filepath.Join(dir, "brain", id, ".system_generated", "logs", "transcript.jsonl"))
	if _, err := os.Stat(p); err != nil {
		return ""
	}
	return p
}
