package deepseek

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/flashcatcloud/flashcat-genai-otel/hook/internal/model"
)

// maxDepth bounds nested subagent logs.
const maxDepth = 4

// builder turns the events of one session into model.Turns.
type builder struct {
	root    string // <dsh home>/sessions, where subagent logs are looked up
	session string
	cwd     string
	depth   int
}

// failure is dsh's LlmFailure.
type failure struct {
	Message string `json:"message"`
	Code    string `json:"code"`
}

func (f *failure) text() string {
	if f == nil {
		return ""
	}
	return firstNonEmpty(f.Message, f.Code)
}

type usage struct {
	InputTokens      int64 `json:"inputTokens"`
	OutputTokens     int64 `json:"outputTokens"`
	CacheReadTokens  int64 `json:"cacheReadTokens"`
	CacheWriteTokens int64 `json:"cacheWriteTokens"`
	ReasoningTokens  int64 `json:"reasoningTokens"`
}

// toModel converts dsh's disjoint counts (inputTokens excludes the cache)
// to OTel semantics, where input includes cache reads and writes.
func (u *usage) toModel() model.Usage {
	if u == nil {
		return model.Usage{}
	}
	return model.Usage{
		InputTokens:      u.InputTokens + u.CacheReadTokens + u.CacheWriteTokens,
		OutputTokens:     u.OutputTokens,
		CacheReadTokens:  u.CacheReadTokens,
		CacheWriteTokens: u.CacheWriteTokens,
		ReasoningTokens:  u.ReasoningTokens,
	}
}

type block struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

type finishReason struct {
	Kind    string   `json:"kind"`
	Failure *failure `json:"failure"`
}

type streamRecord struct {
	Type  string  `json:"type"`
	Time  int64   `json:"time"`
	Time0 int64   `json:"time0"`
	Dt    []int64 `json:"dt"`
	Chunk *struct {
		Type   string        `json:"type"`
		Reason *finishReason `json:"reason"`
		Usage  *usage        `json:"usage"`
	} `json:"chunk"`
}

type assistantData struct {
	Message *struct {
		Content []block `json:"content"`
		Source  struct {
			Provider string `json:"provider"`
			Model    string `json:"model"`
		} `json:"source"`
		ID string `json:"id"`
	} `json:"message"`
	Stream      []streamRecord `json:"stream"`
	Usage       *usage         `json:"usage"`
	Interrupted bool           `json:"interrupted"`
}

// span returns the first and last stream times and the finish reason.
func (d *assistantData) span() (first, last int64, fin *finishReason, u *usage) {
	for _, r := range d.Stream {
		t := r.Time
		if t == 0 {
			t = r.Time0
			for _, dt := range r.Dt {
				t += dt
			}
		}
		start := r.Time
		if start == 0 {
			start = r.Time0
		}
		if start > 0 && (first == 0 || start < first) {
			first = start
		}
		if t > last {
			last = t
		}
		if r.Chunk != nil {
			if r.Chunk.Reason != nil && r.Chunk.Type == "finish" {
				fin = r.Chunk.Reason
			}
			if r.Chunk.Usage != nil {
				u = r.Chunk.Usage
			}
		}
	}
	return first, last, fin, u
}

type messageData struct {
	Content []block `json:"content"`
	Source  struct {
		Kind string `json:"kind"`
	} `json:"source"`
}

type toolCallData struct {
	CallID    string `json:"callId"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type toolResultData struct {
	Message *struct {
		ToolCallID string  `json:"toolCallId"`
		Content    []block `json:"content"`
		IsError    bool    `json:"isError"`
	} `json:"message"`
	Error *struct {
		Name   string `json:"name"`
		Code   string `json:"code"`
		Reason string `json:"reason"`
	} `json:"error"`
	// Meta of a subagent call's result: {kind: "activation", name}, the same
	// name as the child's subagent/catalog.
	Meta *struct {
		Kind string `json:"kind"`
		Name string `json:"name"`
	} `json:"meta"`
}

type jobData struct {
	StartedAt  int64 `json:"startedAt"`
	FinishedAt int64 `json:"finishedAt"`
	ToolCall   struct {
		CallID string `json:"callId"`
	} `json:"toolCall"`
}

type catalogData struct {
	ChildID string `json:"childId"`
	Name    string `json:"name"`
	Label   string `json:"label"`
}

type compactionData struct {
	CompactionID string `json:"compactionId"`
	Provider     string `json:"provider"`
	Model        string `json:"model"`
	Usage        *usage `json:"usage"`
}

type requestData struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
	Header   *struct {
		Config struct {
			Provider string `json:"provider"`
			Model    string `json:"model"`
		} `json:"config"`
	} `json:"header"`
}

// turn builds one model.Turn. ok is false when the turn made no model call
// (a local command).
func (b *builder) turn(te *turnEvents, l *sessionLog) (model.Turn, bool) {
	if len(te.events) == 0 {
		return model.Turn{}, false
	}
	jobs := jobWindows(l.events)
	end := te.events[len(te.events)-1].time()
	switch {
	case te.end != nil:
		end = te.end.time()
	case len(te.stops) > 0:
		end = te.stops[len(te.stops)-1].time()
	}
	w := b.walk(te.events, jobs, end)
	if len(w.steps) == 0 {
		return model.Turn{}, false
	}
	t := model.Turn{
		Tool:      model.ToolDeepSeekHarness,
		SessionID: b.session,
		TurnKey:   fmt.Sprintf("turn-%d", te.n),
		Cwd:       b.cwd,
		Start:     te.events[0].time(),
		End:       end,
		Input:     w.prompt,
		Output:    w.output,
		Status:    model.StatusOK,
		Steps:     w.steps,
	}
	for _, s := range w.steps {
		if s.End.After(t.End) {
			t.End = s.End
		}
	}
	r := te.reason()
	switch r.Kind {
	case "aborted":
		t.Status, t.StatusMessage = model.StatusAborted, "aborted"
		if r.Reason != nil && r.Reason.Kind != "" && r.Reason.Kind != "user" {
			t.StatusMessage = "aborted (" + r.Reason.Kind + ")"
		}
	case "interrupted":
		t.Status, t.StatusMessage = model.StatusAborted, "interrupted"
	case "error":
		t.Status, t.StatusMessage = model.StatusError, firstNonEmpty(r.Error.text(), "error")
	case "max-tokens", "blocked":
		t.Status, t.StatusMessage = model.StatusError, r.Kind
	}
	return t, true
}

// jobWindows maps a tool call id to its background job's run time, the
// most accurate execution window dsh records.
func jobWindows(events []event) map[string][2]int64 {
	out := map[string][2]int64{}
	for _, e := range events {
		if e.Type != "job/settled" {
			continue
		}
		var d jobData
		if json.Unmarshal(e.Data, &d) == nil && d.ToolCall.CallID != "" && d.StartedAt > 0 && d.FinishedAt >= d.StartedAt {
			out[d.ToolCall.CallID] = [2]int64{d.StartedAt, d.FinishedAt}
		}
	}
	return out
}

// walker accumulates the steps of a run of events.
type walker struct {
	b        *builder
	jobs     map[string][2]int64
	steps    []model.Step
	tools    map[string]int // call id -> index in steps
	children map[string]catalogData
	catalogs []catalogLink     // subagent/catalog rows, in log order
	agents   map[string]string // agent name -> call id whose result named it
	lastCall string
	input    []model.Message // new since the last model call
	reqAt    time.Time       // when the next request was assembled
	provider string
	model    string
	prompt   string
	output   string
	compact  map[string]*compaction
	failed   string // last turn or child failure, for subagents
}

type compaction struct {
	start time.Time
	data  compactionData
}

// catalogLink is a subagent/catalog row and the tool/call logged before it.
type catalogLink struct {
	data  catalogData
	after string
}

func (b *builder) walk(events []event, jobs map[string][2]int64, end time.Time) *walker {
	w := &walker{b: b, jobs: jobs, tools: map[string]int{}, children: map[string]catalogData{}, agents: map[string]string{}, compact: map[string]*compaction{}}
	for _, e := range events {
		w.event(e)
	}
	w.subagents(end)
	return w
}

func (w *walker) event(e event) {
	at := e.time()
	switch e.Type {
	case "step/start", "system/message", "developer/message", "llm/retry-started":
		w.reqAt = at
	case "request/header", "request/context", "model/selection":
		w.reqAt = at
		var d requestData
		if json.Unmarshal(e.Data, &d) != nil {
			return
		}
		if d.Header != nil {
			d.Provider, d.Model = d.Header.Config.Provider, d.Header.Config.Model
		}
		if d.Provider != "" {
			w.provider = d.Provider
		}
		if d.Model != "" {
			w.model = d.Model
		}
	case "user/message":
		w.reqAt = at
		var d messageData
		if json.Unmarshal(e.Data, &d) != nil {
			return
		}
		switch d.Source.Kind {
		case "runtime-context", "skill-catalog":
			return // injected system context, not conversation
		case "user":
			if w.prompt == "" {
				w.prompt = joinText(d.Content)
			}
		}
		if txt := joinText(d.Content); txt != "" {
			w.input = append(w.input, model.Message{Role: "user", Parts: []model.Part{{Type: "text", Content: txt}}})
		}
	case "assistant/message", "assistant/attempt":
		w.assistant(e)
	case "tool/call":
		var d toolCallData
		if json.Unmarshal(e.Data, &d) != nil || d.CallID == "" {
			return
		}
		w.tools[d.CallID] = len(w.steps)
		w.lastCall = d.CallID
		w.steps = append(w.steps, model.Step{
			Kind: model.StepTool, Key: "tool-" + d.CallID, Start: at, End: at,
			Tool: &model.ToolCall{Name: d.Name, CallID: d.CallID, Arguments: d.Arguments,
				Status: model.StatusAborted, ErrorMessage: "no result"},
		})
	case "subagent/catalog":
		var d catalogData
		if json.Unmarshal(e.Data, &d) == nil && d.ChildID != "" {
			w.catalogs = append(w.catalogs, catalogLink{data: d, after: w.lastCall})
		}
	case "tool/result":
		w.toolResult(e)
	case "compaction/start", "compaction/summary", "compaction/end":
		w.compaction(e)
	case "turn/start":
		w.failed = ""
	case "turn/end":
		var d struct {
			Reason turnReason `json:"reason"`
		}
		if json.Unmarshal(e.Data, &d) == nil {
			switch d.Reason.Kind {
			case "error":
				w.failed = firstNonEmpty(d.Reason.Error.text(), "error")
			case "aborted", "interrupted":
				w.failed = d.Reason.Kind
			}
		}
	}
}

func (w *walker) assistant(e event) {
	var d assistantData
	if json.Unmarshal(e.Data, &d) != nil {
		return
	}
	first, last, fin, streamUsage := d.span()
	start := w.reqAt
	if start.IsZero() || (first > 0 && msTime(first).Before(start)) {
		start = msTime(first)
	}
	end := e.time()
	if end.IsZero() {
		end = msTime(last)
	}
	if start.IsZero() || start.After(end) {
		start = end
	}
	call := &model.LLMCall{
		Provider:      provider(w.provider),
		RequestModel:  w.model,
		InputMessages: append([]model.Message(nil), w.input...),
	}
	if d.Message != nil {
		if d.Message.Source.Provider != "" {
			call.Provider = provider(d.Message.Source.Provider)
		}
		call.ResponseModel = d.Message.Source.Model
		if call.RequestModel == "" {
			call.RequestModel = call.ResponseModel
		}
		u := d.Usage
		if u == nil {
			u = streamUsage
		}
		call.Usage = u.toModel()
		var parts []model.Part
		calls := false
		for _, c := range d.Message.Content {
			switch c.Type {
			case "text":
				if c.Text != "" {
					parts = append(parts, model.Part{Type: "text", Content: c.Text})
					w.output = c.Text
				}
			case "reasoning":
				if c.Text != "" {
					parts = append(parts, model.Part{Type: "reasoning", Content: c.Text})
				}
			case "tool-call":
				calls = true
				parts = append(parts, model.Part{Type: "tool_call", ID: c.ID, Name: c.Name, Arguments: rawString(c.Arguments)})
			}
		}
		if len(parts) > 0 {
			call.OutputMessages = []model.Message{{Role: "assistant", Parts: parts}}
		}
		w.input = nil
		call.FinishReasons = []string{finish(fin, calls, d.Interrupted)}
	} else { // a failed or aborted attempt
		reason := "error"
		if fin != nil {
			reason = finish(fin, false, false)
		}
		call.FinishReasons = []string{reason}
	}
	w.steps = append(w.steps, model.Step{Kind: model.StepLLM, Key: fmt.Sprintf("llm-%d", e.seq), Start: start, End: end, LLM: call})
	w.reqAt = end
}

// finish maps dsh's finish reason to gen_ai.response.finish_reasons.
func finish(f *finishReason, calls, interrupted bool) string {
	if f != nil {
		switch f.Kind {
		case "stop":
			return "stop"
		case "tool-calls":
			return "tool_calls"
		case "max-tokens":
			return "length"
		case "aborted":
			return "cancelled"
		case "error":
			return "error"
		}
	}
	switch {
	case interrupted:
		return "cancelled"
	case calls:
		return "tool_calls"
	}
	return "stop"
}

func (w *walker) toolResult(e event) {
	var d toolResultData
	if json.Unmarshal(e.Data, &d) != nil {
		return
	}
	id := ""
	if d.Message != nil {
		id = d.Message.ToolCallID
	}
	i, ok := w.tools[id]
	if !ok {
		return // no matching call (e.g. TOOL_NOT_STARTED)
	}
	if d.Meta != nil && d.Meta.Kind == "activation" && d.Meta.Name != "" {
		if _, dup := w.agents[d.Meta.Name]; !dup {
			w.agents[d.Meta.Name] = id
		}
	}
	s := &w.steps[i]
	s.End = e.time()
	if j, ok := w.jobs[id]; ok && !msTime(j[1]).Before(s.Start) {
		s.End = msTime(j[1])
	}
	if s.End.Before(s.Start) {
		s.End = s.Start
	}
	tc := s.Tool
	tc.Status, tc.ErrorMessage = model.StatusOK, ""
	if d.Message != nil {
		tc.Result = joinText(d.Message.Content)
		if d.Message.IsError {
			tc.Status, tc.ErrorMessage = model.StatusError, "error"
		}
	}
	if d.Error != nil {
		msg := firstNonEmpty(d.Error.Code, d.Error.Name, "error")
		if r := strings.TrimSpace(d.Error.Reason); r != "" {
			msg += ": " + r
		}
		tc.Status, tc.ErrorMessage = model.StatusError, msg
		if strings.HasPrefix(d.Error.Code, "ABORTED") {
			tc.Status = model.StatusAborted
		}
	}
	w.input = append(w.input, model.Message{Role: "tool", Parts: []model.Part{{Type: "tool_call_response", ID: id, Response: tc.Result}}})
}

func (w *walker) compaction(e event) {
	var d compactionData
	if json.Unmarshal(e.Data, &d) != nil {
		return
	}
	c := w.compact[d.CompactionID]
	if c == nil {
		c = &compaction{start: e.time()}
		w.compact[d.CompactionID] = c
	}
	switch e.Type {
	case "compaction/summary":
		c.data = d
	case "compaction/end":
		if c.data.Usage == nil && c.data.Model == "" {
			return // no model call recorded (pruning only)
		}
		end := e.time()
		if c.start.IsZero() || c.start.After(end) {
			c.start = end
		}
		m := firstNonEmpty(c.data.Model, w.model)
		w.steps = append(w.steps, model.Step{
			Kind: model.StepLLM, Key: fmt.Sprintf("compact-%d", e.seq), Start: c.start, End: end,
			LLM: &model.LLMCall{
				Provider: provider(firstNonEmpty(c.data.Provider, w.provider)), RequestModel: m, ResponseModel: m,
				Usage: c.data.Usage.toModel(), FinishReasons: []string{"stop"},
			},
		})
		w.reqAt = end
	}
}

// subagents nests the work of the subagents started in this run under the
// tool calls that started them: the child's events from the call's start
// to end. Subagents run in the background; work after end is not included.
func (w *walker) subagents(end time.Time) {
	if w.b.depth >= maxDepth {
		return
	}
	w.linkChildren()
	for callID, cat := range w.children {
		s := &w.steps[w.tools[callID]]
		path := findLog(w.b.root, cat.ChildID, "")
		if path == "" {
			continue
		}
		cl := openLog(path)
		err := cl.refresh()
		cl.close()
		if err != nil {
			continue
		}
		from, to := s.Start.Add(-time.Second), end
		var evs []event
		for _, e := range cl.own() {
			if t := e.time(); t.IsZero() || (!t.Before(from) && !t.After(to)) {
				evs = append(evs, e)
			}
		}
		child := &builder{root: w.b.root, session: cat.ChildID, cwd: w.b.cwd, depth: w.b.depth + 1}
		cw := child.walk(evs, jobWindows(cl.events), to)
		if len(cw.steps) == 0 {
			continue
		}
		var args struct {
			Prompt string `json:"prompt"`
		}
		_ = json.Unmarshal([]byte(s.Tool.Arguments), &args)
		sub := &model.Subagent{
			Type:   "subagent",
			ID:     cat.ChildID,
			Start:  cw.steps[0].Start,
			End:    cw.steps[0].End,
			Input:  firstNonEmpty(args.Prompt, cw.prompt),
			Output: cw.output,
			Status: model.StatusOK,
			Steps:  cw.steps,
		}
		if cl.header != nil && cl.header.AgentPreset != "" {
			sub.Type = cl.header.AgentPreset
		}
		for _, st := range cw.steps {
			if st.Start.Before(sub.Start) {
				sub.Start = st.Start
			}
			if st.End.After(sub.End) {
				sub.End = st.End
			}
		}
		switch cw.failed {
		case "":
		case "aborted", "interrupted":
			sub.Status, sub.StatusMessage = model.StatusAborted, cw.failed
		default:
			sub.Status, sub.StatusMessage = model.StatusError, cw.failed
		}
		s.Tool.Subagent = sub
		if sub.End.After(s.End) {
			s.End = sub.End
		}
	}
}

// linkChildren pairs each subagent/catalog with the call that started it:
// the call whose result names the same agent, else the tool/call logged
// right before the catalog. Parallel calls are all logged before any child
// exists, so a catalog can follow a later call than its own.
func (w *walker) linkChildren() {
	var rest []catalogLink
	for _, c := range w.catalogs {
		id, ok := w.agents[c.data.Name]
		if !ok {
			rest = append(rest, c)
			continue
		}
		if _, seen := w.children[id]; !seen {
			w.children[id] = c.data
		}
	}
	for _, c := range rest {
		if _, seen := w.children[c.after]; c.after != "" && !seen {
			w.children[c.after] = c.data
		}
	}
}

// provider maps dsh's provider route to gen_ai.provider.name: the DeepSeek
// routes are "deepseek"; other routes (named in the user's config) pass
// through.
func provider(p string) string {
	switch p {
	case "", "deepseek-official", "deepseek-account":
		return "deepseek"
	}
	return p
}

func joinText(bs []block) string {
	var parts []string
	for _, b := range bs {
		if b.Type == "text" && b.Text != "" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// rawString returns a JSON string's value, or the raw JSON otherwise.
func rawString(r json.RawMessage) string {
	var s string
	if json.Unmarshal(r, &s) == nil {
		return s
	}
	return string(r)
}
