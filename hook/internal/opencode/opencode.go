// Package opencode turns the session snapshots the flashcat OpenCode plugin
// sends into model.Turns (CONTRACT.md §5.6). OpenCode 2.x has no command
// hooks: the plugin, running in the OpenCode service, writes the session's
// recent messages (and its subagent sessions) to a file at the end of every
// execution and runs `flashcat-hook hook opencode`. The parser only reads the
// payload; state goes back to the core through model.CollectResult.
package opencode

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/flashcatcloud/flashcat-genai-otel/hook/internal/model"
)

const (
	stateVersion = 1
	// maxSubagentDepth bounds nested subagent sessions.
	maxSubagentDepth = 4
)

// Parser implements model.Parser for OpenCode.
type Parser struct{ backfill bool }

// New returns an OpenCode parser. The first Collect of a session emits only
// the most recent completed turn (CONTRACT §5.0).
func New() model.Parser { return &Parser{} }

// NewBackfill emits every completed turn of the snapshot on the first
// Collect too. Used by the `export` developer command.
func NewBackfill() model.Parser { return &Parser{backfill: true} }

// state remembers what was sent per turn, keyed by TurnKey: a signature of
// the turn's messages, so an unchanged turn is not sent again and a grown one
// (a subagent woke the parent up) is re-sent with the same IDs.
type state struct {
	V       int               `json:"v"`
	Emitted map[string]string `json:"emitted,omitempty"`
}

// Collect implements model.Parser.
func (p *Parser) Collect(ev model.HookEvent, prev []byte) (model.CollectResult, error) {
	keep := model.CollectResult{StateOnSuccess: prev}
	var pl payload
	if err := json.Unmarshal(ev.Raw, &pl); err != nil {
		return keep, fmt.Errorf("opencode: %w", err)
	}
	if pl.Session.ParentID != "" {
		return keep, nil // a subagent session: sent with its parent
	}
	if pl.SessionID == "" {
		pl.SessionID = pl.Session.ID
	}
	if pl.SessionID == "" {
		return keep, errors.New("opencode: payload has no session id")
	}
	st := state{V: stateVersion}
	first := len(prev) == 0
	if !first {
		if err := json.Unmarshal(prev, &st); err != nil || st.V != stateVersion {
			st, first = state{V: stateVersion}, true
		}
	}

	turns := group(pl.Messages)
	markComplete(turns, pl.Children)
	skipBefore := 0
	if first && !p.backfill {
		skipBefore = latestCompleted(turns)
	}
	next := state{V: stateVersion, Emitted: map[string]string{}}
	var out []model.Turn
	for i, t := range turns {
		if !t.complete {
			break
		}
		sig := t.signature(pl.Children)
		if i >= skipBefore && st.Emitted[t.key] != sig {
			if mt := buildTurn(t, pl); len(mt.Steps) > 0 {
				out = append(out, mt)
			}
		}
		next.Emitted[t.key] = sig
	}
	if len(next.Emitted) == 0 {
		next.Emitted = nil
	}
	b, _ := json.Marshal(next)
	res := model.CollectResult{Turns: out, StateOnSuccess: b}
	if first && !p.backfill && len(out) > 0 {
		// A failed first delivery retries the emitted turn on the next event,
		// still treating the earlier ones as sent.
		fail := state{V: stateVersion, Emitted: map[string]string{}}
		for i, t := range turns {
			if i < skipBefore && t.complete {
				fail.Emitted[t.key] = t.signature(pl.Children)
			}
		}
		res.StateOnFailure, _ = json.Marshal(fail)
	}
	return res, nil
}

// turn is a user prompt and everything up to the idle that ends it,
// including later wake-ups (a subagent finished in the background) that the
// parent answers before the next prompt.
type turn struct {
	key      string
	msgs     []message
	complete bool
}

// group splits messages into turns. A user message after an idle starts a
// turn; one sent while the agent is busy joins the running turn. Messages
// before the first prompt (the window starts after a compaction) form a turn
// keyed by their first message.
func group(msgs []message) []*turn {
	var turns []*turn
	var cur *turn
	for _, m := range msgs {
		if !turnTypes[m.Type] {
			continue // system notes, shell commands, agent/model/location switches
		}
		switch {
		case m.Type == "user" && (cur == nil || cur.idle()):
			cur = &turn{key: m.ID}
			turns = append(turns, cur)
		case cur == nil:
			if m.Type != "assistant" {
				continue
			}
			cur = &turn{key: "c:" + m.ID}
			turns = append(turns, cur)
		}
		cur.msgs = append(cur.msgs, m)
	}
	return turns
}

// turnTypes are the message types that make up a turn.
var turnTypes = map[string]bool{"user": true, "synthetic": true, "assistant": true, "compaction": true, "idle": true}

// idle reports whether the turn's last message is an idle.
func (t *turn) idle() bool {
	return len(t.msgs) > 0 && t.msgs[len(t.msgs)-1].Type == "idle"
}

func (t *turn) lastIdle() *message {
	for i := len(t.msgs) - 1; i >= 0; i-- {
		if t.msgs[i].Type == "idle" {
			return &t.msgs[i]
		}
	}
	return nil
}

// markComplete: a turn followed by another is complete. The newest is
// complete once it is idle and no subagent it started is still due to wake
// it up: one still running, or one that finished after the turn's last idle
// (the parent will run again). An interrupted turn is not woken up.
func markComplete(turns []*turn, children map[string]childEntry) {
	for i, t := range turns {
		if i < len(turns)-1 {
			t.complete = true
			continue
		}
		last := t.lastIdle()
		if !t.idle() || last == nil {
			return
		}
		t.complete = last.Outcome == "interrupted" || !t.awaitsSubagent(last.Time.Created.Time, children)
	}
}

func (t *turn) awaitsSubagent(idleAt time.Time, children map[string]childEntry) bool {
	for _, id := range subagentIDs(t.msgs) {
		c, ok := children[id]
		if !ok {
			continue
		}
		n := len(c.Messages)
		if n == 0 || c.Messages[n-1].Type != "idle" {
			return true // still running
		}
		if c.Messages[n-1].Time.Created.After(idleAt) {
			return true // finished after the parent went idle: a wake-up follows
		}
	}
	return false
}

// subagentIDs are the child sessions started by tool calls in msgs.
func subagentIDs(msgs []message) []string {
	var ids []string
	for _, m := range msgs {
		for _, c := range m.Content {
			if c.Type == "tool" && c.State != nil {
				if id := metaString(c.State.Metadata, "sessionID"); id != "" {
					ids = append(ids, id)
				}
			}
		}
	}
	return ids
}

// signature changes when the turn or one of its subagent sessions grows.
func (t *turn) signature(children map[string]childEntry) string {
	n := 0
	var walk func(ids []string, depth int)
	walk = func(ids []string, depth int) {
		if depth >= maxSubagentDepth {
			return
		}
		for _, id := range ids {
			if c, ok := children[id]; ok {
				n += len(c.Messages)
				walk(subagentIDs(c.Messages), depth+1)
			}
		}
	}
	walk(subagentIDs(t.msgs), 0)
	last := ""
	if len(t.msgs) > 0 {
		last = t.msgs[len(t.msgs)-1].ID
	}
	return fmt.Sprintf("%d/%s/%d", len(t.msgs), last, n)
}

// latestCompleted is the index of the newest complete turn with a model
// call; turns before it are skipped on a session's first Collect.
func latestCompleted(turns []*turn) int {
	idx := len(turns)
	for i, t := range turns {
		if !t.complete {
			break
		}
		for _, m := range t.msgs {
			if m.Type == "assistant" {
				idx = i
				break
			}
		}
	}
	return idx
}

func buildTurn(t *turn, pl payload) model.Turn {
	u := newRun(pl.Children)
	for _, m := range t.msgs {
		u.add(m, 0)
	}
	status, msg := model.StatusAborted, "aborted" // closed by the next prompt before it went idle
	if last := t.lastIdle(); last != nil && t.idle() {
		status, msg = outcome(*last, u.lastError)
	}
	cwd := pl.Cwd
	if pl.Session.Location != nil && pl.Session.Location.Directory != "" {
		cwd = pl.Session.Location.Directory
	}
	return model.Turn{
		Tool:          model.ToolOpenCode,
		SessionID:     pl.SessionID,
		TurnKey:       t.key,
		ToolVersion:   pl.Version,
		Cwd:           cwd,
		Start:         u.start,
		End:           u.end,
		Input:         u.input,
		Output:        u.output,
		Status:        status,
		StatusMessage: msg,
		Steps:         u.steps,
	}
}

// outcome maps an idle message to a status.
func outcome(idle message, lastError string) (model.Status, string) {
	switch idle.Outcome {
	case "failed":
		m := lastError
		if idle.Error != nil && idle.Error.Message != "" {
			m = idle.Error.Message
		}
		if m == "" {
			m = "failed"
		}
		return model.StatusError, firstLine(m)
	case "interrupted":
		return model.StatusAborted, "aborted"
	}
	return model.StatusOK, ""
}

// run accumulates the steps of one session's messages: a turn of the parent
// or a whole subagent session.
type run struct {
	children     map[string]childEntry
	steps        []model.Step
	pendingInput []model.Message
	input        string
	output       string
	start, end   time.Time
	lastError    string
}

func newRun(children map[string]childEntry) *run { return &run{children: children} }

func (u *run) touch(ts ...time.Time) {
	for _, t := range ts {
		if t.IsZero() {
			continue
		}
		if u.start.IsZero() || t.Before(u.start) {
			u.start = t
		}
		if t.After(u.end) {
			u.end = t
		}
	}
}

func (u *run) add(m message, depth int) {
	switch m.Type {
	case "user", "synthetic":
		u.touch(m.Time.Created.Time)
		if m.Type == "user" && u.input == "" {
			u.input = m.Text
		}
		if m.Text != "" {
			u.pendingInput = append(u.pendingInput, model.Message{Role: "user", Parts: []model.Part{{Type: "text", Content: m.Text}}})
		}
	case "assistant":
		u.addAssistant(m, depth)
	case "compaction":
		// Billed like a model call when OpenCode reports its tokens.
		if m.Tokens != nil && m.Model != nil {
			u.addAssistant(m, depth)
		}
	case "idle":
		u.touch(m.Time.Created.Time)
	}
}

func (u *run) addAssistant(m message, depth int) {
	start := m.Time.Created.Time
	end := first(m.Time.Completed, m.Time.Streamed, m.Time.FirstToken, m.Time.Created)
	u.touch(start, end)
	call := &model.LLMCall{Provider: "opencode", ResponseID: m.ID, InputMessages: u.pendingInput}
	u.pendingInput = nil
	if m.Model != nil {
		call.RequestModel, call.ResponseModel = m.Model.ID, m.Model.ID
		if m.Model.ProviderID != "" {
			call.Provider = m.Model.ProviderID
		}
	}
	if m.Finish != "" {
		call.FinishReasons = []string{m.Finish}
	}
	if m.Tokens != nil {
		tk := m.Tokens
		call.Usage = model.Usage{
			InputTokens:      tk.Input + tk.Cache.Read + tk.Cache.Write,
			OutputTokens:     tk.Output + tk.Reasoning,
			CacheReadTokens:  tk.Cache.Read,
			CacheWriteTokens: tk.Cache.Write,
			ReasoningTokens:  tk.Reasoning,
		}
	}
	if m.Cost > 0 {
		call.ReportedCostUSD = m.Cost
	}
	if m.Error != nil && m.Error.Message != "" {
		u.lastError = m.Error.Message
	}
	u.steps = append(u.steps, model.Step{Kind: model.StepLLM, Key: m.ID, Start: start, End: end, LLM: call})
	var out model.Message
	var text []string
	var results []model.Part
	for _, c := range m.Content {
		switch c.Type {
		case "text":
			if c.Text != "" {
				text = append(text, c.Text)
				out.Parts = append(out.Parts, model.Part{Type: "text", Content: c.Text})
			}
		case "reasoning":
			if c.Text != "" {
				out.Parts = append(out.Parts, model.Part{Type: "reasoning", Content: c.Text})
			}
		case "tool":
			step := u.toolStep(c, end, depth)
			out.Parts = append(out.Parts, model.Part{Type: "tool_call", ID: c.ID, Name: c.Name, Arguments: step.Tool.Arguments})
			results = append(results, model.Part{Type: "tool_call_response", ID: c.ID, Response: step.Tool.Result})
			u.touch(step.Start, step.End)
			u.steps = append(u.steps, step)
		}
	}
	if len(out.Parts) > 0 {
		out.Role = "assistant"
		call.OutputMessages = []model.Message{out}
	}
	if len(text) > 0 {
		u.output = strings.Join(text, "\n")
	}
	if len(results) > 0 {
		u.pendingInput = append(u.pendingInput, model.Message{Role: "tool", Parts: results})
	}
}

// toolStep converts a tool part. A subagent call returns at once while the
// child session works in the background; its span is stretched over the
// child's run so the subagent subtree nests under it.
func (u *run) toolStep(c content, callEnd time.Time, depth int) model.Step {
	st := c.State
	if st == nil {
		st = &toolState{}
	}
	tc := &model.ToolCall{Name: c.Name, CallID: c.ID, Arguments: st.input(), Result: st.text(), Status: model.StatusOK}
	start := first(c.Time.Ran, c.Time.Created)
	end := c.Time.Completed.Time
	switch st.Status {
	case "completed":
		if st.Metadata["interrupted"] == true {
			tc.Status, tc.ErrorMessage = model.StatusAborted, "aborted"
		} else if code, ok := metaExit(st.Metadata); ok && code != 0 {
			tc.Status, tc.ErrorMessage = model.StatusError, fmt.Sprintf("exit %d", code)
		}
	case "error":
		switch {
		case st.Metadata["interrupted"] == true || (st.Error != nil && st.Error.Type == "aborted"):
			tc.Status, tc.ErrorMessage = model.StatusAborted, "aborted"
		case st.Error != nil && st.Error.Message != "":
			tc.Status, tc.ErrorMessage = model.StatusError, firstLine(st.Error.Message)
		default:
			tc.Status, tc.ErrorMessage = model.StatusError, "error"
		}
	default: // streaming / running when the execution ended
		tc.Status, tc.ErrorMessage = model.StatusAborted, "aborted"
	}
	if end.IsZero() {
		end = callEnd
	}
	if id := metaString(st.Metadata, "sessionID"); id != "" && depth < maxSubagentDepth {
		if sa := u.subagent(id, st, depth+1); sa != nil {
			tc.Subagent = sa
			if sa.End.After(end) {
				end = sa.End
			}
			if !sa.Start.IsZero() && (start.IsZero() || sa.Start.Before(start)) {
				start = sa.Start
			}
		}
	}
	return model.Step{Kind: model.StepTool, Key: c.ID, Start: start, End: end, Tool: tc}
}

func (u *run) subagent(id string, st *toolState, depth int) *model.Subagent {
	c, ok := u.children[id]
	if !ok || len(c.Messages) == 0 {
		return nil
	}
	sub := newRun(u.children)
	for _, m := range c.Messages {
		sub.add(m, depth)
	}
	if len(sub.steps) == 0 {
		return nil
	}
	typ := st.inputString("agent")
	if typ == "" {
		for _, m := range c.Messages {
			if m.Type == "assistant" && m.Agent != "" {
				typ = m.Agent
				break
			}
		}
	}
	if typ == "" {
		typ = "subagent"
	}
	input := st.inputString("prompt")
	if input == "" {
		input = sub.input
	}
	status, msg := model.StatusAborted, "aborted"
	if n := len(c.Messages); c.Messages[n-1].Type == "idle" {
		status, msg = outcome(c.Messages[n-1], sub.lastError)
	}
	return &model.Subagent{
		Type:          typ,
		ID:            id,
		Start:         sub.start,
		End:           sub.end,
		Input:         input,
		Output:        sub.output,
		Status:        status,
		StatusMessage: msg,
		Steps:         sub.steps,
	}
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
