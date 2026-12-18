package opencode

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/flashcatcloud/flashcat-genai-otel/hook/internal/model"
)

// Fixtures follow OpenCode 2.5.1 session.context output (SessionMessage.Info
// with assistant content parts); field shapes were checked against the
// session_message / session_part rows of a local opencode.db.

const t0 = int64(1797162333000) // unix ms

type obj = map[string]any

func user(id, text string, at int64) obj {
	return obj{"id": id, "type": "user", "time": obj{"created": t0 + at}, "text": text, "files": []any{}}
}

func idle(id, outcome string, at int64) obj {
	return obj{"id": id, "type": "idle", "time": obj{"created": t0 + at}, "outcome": outcome}
}

func assistant(id string, at, done int64, finish string, content ...obj) obj {
	return obj{
		"id": id, "type": "assistant", "agent": "build", "model": obj{"id": "deepseek-flash", "providerID": "deepseek", "variant": "default"},
		"finish": finish, "cost": 0.000182, "content": content,
		"tokens": obj{"input": 236, "output": 193, "reasoning": 40, "cache": obj{"read": 10368, "write": 0}},
		"time":   obj{"created": t0 + at, "firstToken": t0 + at + 300, "streamed": t0 + done - 2, "completed": t0 + done},
	}
}

func text(s string) obj { return obj{"type": "text", "text": s} }

func shell(id, cmd string, ran, done int64, exit int, out string) obj {
	return obj{
		"type": "tool", "id": id, "name": "shell", "executed": false,
		"time": obj{"created": t0 + ran - 100, "ran": t0 + ran, "completed": t0 + done},
		"state": obj{"status": "completed", "input": obj{"command": cmd}, "content": []obj{text(out)},
			"metadata": obj{"status": "completed", "truncated": false, "exit": exit}},
	}
}

func subagentCall(id, child string, ran int64) obj {
	return obj{
		"type": "tool", "id": id, "name": "subagent",
		"time": obj{"created": t0 + ran - 100, "ran": t0 + ran, "completed": t0 + ran + 4},
		"state": obj{"status": "completed", "input": obj{"agent": "explore", "description": "find tests", "prompt": "find the tests"},
			"content": []obj{text("The subagent is working in the background.")}, "metadata": obj{"sessionID": child, "status": "running"}},
	}
}

func event(t *testing.T, pl obj) model.HookEvent {
	t.Helper()
	if _, ok := pl["session_id"]; !ok {
		pl["session_id"] = "ses_parent"
	}
	if _, ok := pl["session"]; !ok {
		pl["session"] = obj{"id": "ses_parent", "location": obj{"directory": "/repo"}}
	}
	pl["hook_event_name"] = "session.execution.succeeded"
	pl["opencode_version"] = "2.5.1"
	raw, err := json.Marshal(pl)
	if err != nil {
		t.Fatal(err)
	}
	return model.HookEvent{Tool: model.ToolOpenCode, Name: "session.execution.succeeded", SessionID: "ses_parent", Raw: raw, Now: time.Now()}
}

func collect(t *testing.T, p model.Parser, ev model.HookEvent, prev []byte) model.CollectResult {
	t.Helper()
	res, err := p.Collect(ev, prev)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func turnOne() []any {
	return []any{
		user("msg_u1", "count the lines", 0),
		assistant("msg_a1", 10, 1500, "tool-calls", obj{"type": "reasoning", "text": "use wc"}, shell("call_1", "wc -l a.go", 1600, 1650, 0, "12 a.go")),
		assistant("msg_a2", 1700, 2500, "stop", text("a.go has 12 lines")),
		idle("msg_i1", "succeeded", 2510),
	}
}

func TestTurn(t *testing.T) {
	res := collect(t, New(), event(t, obj{"messages": turnOne()}), nil)
	if len(res.Turns) != 1 {
		t.Fatalf("turns = %d", len(res.Turns))
	}
	tr := res.Turns[0]
	if tr.Tool != model.ToolOpenCode || tr.SessionID != "ses_parent" || tr.TurnKey != "msg_u1" || tr.ToolVersion != "2.5.1" || tr.Cwd != "/repo" {
		t.Errorf("header = %+v", tr)
	}
	if tr.Input != "count the lines" || tr.Output != "a.go has 12 lines" || tr.Status != model.StatusOK {
		t.Errorf("input %q output %q status %q", tr.Input, tr.Output, tr.Status)
	}
	if !tr.Start.Equal(time.UnixMilli(t0)) || !tr.End.Equal(time.UnixMilli(t0+2510)) {
		t.Errorf("window %v – %v", tr.Start, tr.End)
	}
	if len(tr.Steps) != 3 {
		t.Fatalf("steps = %d, want llm, tool, llm", len(tr.Steps))
	}
	l1, tool, l2 := tr.Steps[0], tr.Steps[1], tr.Steps[2]
	c := l1.LLM
	if l1.Key != "msg_a1" || c.Provider != "deepseek" || c.ResponseModel != "deepseek-flash" || c.FinishReasons[0] != "tool-calls" || c.ReportedCostUSD != 0.000182 {
		t.Errorf("call = %+v", c)
	}
	// Disjoint OpenCode counts → OTel: input includes cache, output includes reasoning.
	if u := c.Usage; u.InputTokens != 236+10368 || u.OutputTokens != 193+40 || u.CacheReadTokens != 10368 || u.ReasoningTokens != 40 {
		t.Errorf("usage = %+v", u)
	}
	if !l1.Start.Equal(time.UnixMilli(t0+10)) || !l1.End.Equal(time.UnixMilli(t0+1500)) {
		t.Errorf("call window %v – %v", l1.Start, l1.End)
	}
	if got := c.InputMessages; len(got) != 1 || got[0].Parts[0].Content != "count the lines" {
		t.Errorf("call input = %+v", got)
	}
	if parts := c.OutputMessages[0].Parts; len(parts) != 2 || parts[0].Type != "reasoning" || parts[1].Type != "tool_call" || parts[1].Arguments != `{"command":"wc -l a.go"}` {
		t.Errorf("call output = %+v", parts)
	}
	if tool.Key != "call_1" || tool.Tool.Name != "shell" || tool.Tool.Result != "12 a.go" || tool.Tool.Status != model.StatusOK ||
		!tool.Start.Equal(time.UnixMilli(t0+1600)) || !tool.End.Equal(time.UnixMilli(t0+1650)) {
		t.Errorf("tool = %+v %+v", tool, tool.Tool)
	}
	if got := l2.LLM.InputMessages; len(got) != 1 || got[0].Role != "tool" || got[0].Parts[0].Response != "12 a.go" {
		t.Errorf("second call input = %+v", got)
	}

	// The next event with the same messages sends nothing.
	again := collect(t, New(), event(t, obj{"messages": turnOne()}), res.StateOnSuccess)
	if len(again.Turns) != 0 {
		t.Errorf("unchanged turn re-sent")
	}
}

func TestFirstCollectSkipsHistory(t *testing.T) {
	msgs := append(turnOne(),
		user("msg_u2", "thanks", 5000),
		assistant("msg_a3", 5010, 5600, "stop", text("welcome")),
		idle("msg_i2", "succeeded", 5610))
	res := collect(t, New(), event(t, obj{"messages": msgs}), nil)
	if len(res.Turns) != 1 || res.Turns[0].TurnKey != "msg_u2" {
		t.Fatalf("turns = %+v", res.Turns)
	}
	var fail state
	if err := json.Unmarshal(res.StateOnFailure, &fail); err != nil || fail.Emitted["msg_u1"] == "" || fail.Emitted["msg_u2"] != "" {
		t.Errorf("StateOnFailure = %s", res.StateOnFailure)
	}
	if all := collect(t, NewBackfill(), event(t, obj{"messages": msgs}), nil); len(all.Turns) != 2 {
		t.Errorf("backfill turns = %d", len(all.Turns))
	}
	// After turn one was sent, the next execution sends only turn two.
	st := collect(t, New(), event(t, obj{"messages": turnOne()}), nil).StateOnSuccess
	if next := collect(t, New(), event(t, obj{"messages": msgs}), st); len(next.Turns) != 1 || next.Turns[0].TurnKey != "msg_u2" {
		t.Errorf("next turns = %+v", next.Turns)
	}
}

func TestBackgroundSubagentDefersTurn(t *testing.T) {
	parent := []any{
		user("msg_u1", "find the tests", 0),
		assistant("msg_a1", 10, 400, "tool-calls", subagentCall("call_sub", "ses_child", 450)),
		assistant("msg_a2", 460, 1400, "stop", text("Started a subagent.")),
		idle("msg_i1", "succeeded", 1410),
	}
	running := []any{
		user("msg_cu", "find the tests", 455),
		assistant("msg_ca1", 460, 2000, "tool-calls", shell("call_c1", "rg -l _test", 2100, 2300, 0, "a_test.go")),
	}
	ev := event(t, obj{"messages": parent, "children": obj{"ses_child": obj{"session": obj{"id": "ses_child", "parentID": "ses_parent"}, "messages": running}}})
	if res := collect(t, New(), ev, nil); len(res.Turns) != 0 {
		t.Fatalf("turn sent while its subagent runs: %+v", res.Turns)
	}
	done := append(running, assistant("msg_ca2", 2400, 2800, "stop", text("found a_test.go")), idle("msg_ci", "succeeded", 2810))
	// The child finished after the parent went idle: wait for the wake-up.
	ev = event(t, obj{"messages": parent, "children": obj{"ses_child": obj{"messages": done}}})
	if res := collect(t, New(), ev, nil); len(res.Turns) != 0 {
		t.Fatalf("turn sent before the wake-up: %+v", res.Turns)
	}
	woken := append(parent,
		obj{"id": "msg_s1", "type": "synthetic", "time": obj{"created": t0 + 2820}, "text": "Subagent explore completed"},
		assistant("msg_a3", 2830, 3400, "stop", text("The tests are in a_test.go")),
		idle("msg_i2", "succeeded", 3410))
	ev = event(t, obj{"messages": woken, "children": obj{"ses_child": obj{"messages": done}}})
	res := collect(t, New(), ev, nil)
	if len(res.Turns) != 1 {
		t.Fatalf("turns = %d", len(res.Turns))
	}
	tr := res.Turns[0]
	if tr.Output != "The tests are in a_test.go" || len(tr.Steps) != 4 || !tr.End.Equal(time.UnixMilli(t0+3410)) {
		t.Errorf("turn = %+v", tr)
	}
	call := tr.Steps[1]
	sa := call.Tool.Subagent
	if sa == nil || sa.Type != "explore" || sa.ID != "ses_child" || sa.Input != "find the tests" || sa.Output != "found a_test.go" || len(sa.Steps) != 3 || sa.Status != model.StatusOK {
		t.Fatalf("subagent = %+v", sa)
	}
	// The call returned at once; its span covers the child's run.
	if !call.End.Equal(time.UnixMilli(t0 + 2810)) {
		t.Errorf("subagent call ends %v", call.End)
	}
	if got := tr.Steps[3].LLM.InputMessages; len(got) != 1 || got[0].Parts[0].Content != "Subagent explore completed" {
		t.Errorf("wake-up input = %+v", got)
	}
}

func TestOutcomesAndToolErrors(t *testing.T) {
	interruptedShell := obj{
		"type": "tool", "id": "call_x", "name": "shell", "time": obj{"created": t0 + 100, "ran": t0 + 200, "completed": t0 + 900},
		"state": obj{"status": "error", "input": obj{"command": "sleep 100"}, "error": obj{"type": "tool.execution", "message": "Command interrupted"},
			"metadata": obj{"interrupted": true}},
	}
	failedRead := obj{
		"type": "tool", "id": "call_r", "name": "read", "time": obj{"created": t0 + 100, "completed": t0 + 150},
		"state": obj{"status": "error", "input": obj{"path": "/nope"}, "error": obj{"type": "tool.execution", "message": "ENOENT: no such file\nat read"}},
	}
	msgs := []any{
		user("msg_u1", "run it", 0),
		assistant("msg_a1", 10, 90, "tool-calls", interruptedShell, failedRead, shell("call_e", "false", 300, 310, 1, "")),
		idle("msg_i1", "interrupted", 1000),
	}
	tr := collect(t, New(), event(t, obj{"messages": msgs}), nil).Turns[0]
	if tr.Status != model.StatusAborted {
		t.Errorf("status = %q", tr.Status)
	}
	got := map[string]*model.ToolCall{}
	for _, s := range tr.Steps {
		if s.Tool != nil {
			got[s.Key] = s.Tool
		}
	}
	if tc := got["call_x"]; tc.Status != model.StatusAborted {
		t.Errorf("interrupted shell = %+v", tc)
	}
	if tc := got["call_r"]; tc.Status != model.StatusError || tc.ErrorMessage != "ENOENT: no such file" {
		t.Errorf("failed read = %+v", tc)
	}
	if tc := got["call_e"]; tc.Status != model.StatusError || tc.ErrorMessage != "exit 1" {
		t.Errorf("nonzero exit = %+v", tc)
	}

	failed := []any{
		user("msg_u1", "hi", 0),
		obj{"id": "msg_a1", "type": "assistant", "model": obj{"id": "claude-x", "providerID": "anthropic"}, "time": obj{"created": t0 + 10},
			"error": obj{"type": "provider.auth", "message": "invalid api key"}, "content": []any{}},
		idle("msg_i1", "failed", 50),
	}
	tr = collect(t, New(), event(t, obj{"messages": failed}), nil).Turns[0]
	if tr.Status != model.StatusError || tr.StatusMessage != "invalid api key" || tr.Steps[0].LLM.Provider != "anthropic" {
		t.Errorf("failed turn = %+v", tr)
	}
}

func TestGrouping(t *testing.T) {
	msgs := []any{
		// Leading messages after a compaction, without their prompt.
		assistant("msg_a0", 0, 100, "stop", text("continuing")),
		idle("msg_i0", "succeeded", 110),
		user("msg_u1", "first", 200),
		// A prompt queued while busy joins the running turn.
		user("msg_u1b", "also this", 300),
		assistant("msg_a1", 210, 400, "stop", text("done both")),
		obj{"id": "msg_m", "type": "model-switched", "time": obj{"created": t0 + 450}},
		idle("msg_i1", "succeeded", 410),
		obj{"id": "msg_sw", "type": "agent-switched", "time": obj{"created": t0 + 500}},
		user("msg_u2", "second", 600),
		assistant("msg_a2", 610, 700, "stop", text("ok")),
	}
	turns := group(decode(t, msgs))
	if len(turns) != 3 || turns[0].key != "c:msg_a0" || turns[1].key != "msg_u1" || turns[2].key != "msg_u2" || len(turns[1].msgs) != 4 {
		for _, tr := range turns {
			t.Logf("%s %d", tr.key, len(tr.msgs))
		}
		t.Fatalf("grouping wrong")
	}
	res := collect(t, NewBackfill(), event(t, obj{"messages": msgs}), nil)
	// The newest turn has no idle yet: not sent.
	if len(res.Turns) != 2 || res.Turns[1].Input != "first" {
		t.Fatalf("turns = %+v", res.Turns)
	}
}

func TestChildSessionIgnored(t *testing.T) {
	ev := event(t, obj{"session_id": "ses_child", "session": obj{"id": "ses_child", "parentID": "ses_parent"}, "messages": turnOne()})
	res := collect(t, New(), ev, []byte(`{"v":1}`))
	if len(res.Turns) != 0 || string(res.StateOnSuccess) != `{"v":1}` {
		t.Errorf("child session collected: %+v", res)
	}
}

func decode(t *testing.T, msgs []any) []message {
	t.Helper()
	b, _ := json.Marshal(msgs)
	var out []message
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}
