package codebuddy

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/flashcatcloud/flashcat-genai-otel/hook/internal/model"
)

// The fixtures built here follow the item shapes of @tencent-ai/codebuddy-code
// 2.191.3 (LocalJsonlSessionStore.transformItemForSaveAsync and the Agents SDK
// AgentInputItem types). testdata/ holds recorded sessions (see its README).

const t0 = int64(1765000000000) // epoch ms

func line(t *testing.T, v map[string]any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b) + "\n"
}

func userPrompt(t *testing.T, id, req, text string, ms int64) string {
	return line(t, map[string]any{
		"id": id, "type": "message", "role": "user", "timestamp": t0 + ms, "sessionId": "s1", "cwd": "/repo",
		"content":      []map[string]any{{"type": "input_text", "text": text}},
		"providerData": map[string]any{"startsNewUserRequest": true, "conversationRequestId": req},
	})
}

func funcCall(t *testing.T, msgID, req, callID, name, args string, ms int64, usage map[string]any) string {
	v := map[string]any{
		"id": "fc-" + callID, "type": "function_call", "callId": callID, "name": name, "arguments": args, "status": "completed",
		"timestamp": t0 + ms, "sessionId": "s1", "cwd": "/repo",
		"providerData": map[string]any{"messageId": msgID, "model": "glm-5.3", "requestModelId": "glm-5.3", "conversationRequestId": req},
	}
	if usage != nil {
		v["message"] = map[string]any{"usage": usage}
	}
	return line(t, v)
}

func funcResult(t *testing.T, callID, name, out, status string, ms int64, toolResult map[string]any) string {
	pd := map[string]any{}
	if toolResult != nil {
		pd["toolResult"] = toolResult
	}
	return line(t, map[string]any{
		"id": "fr-" + callID, "type": "function_call_result", "callId": callID, "name": name, "status": status,
		"output": map[string]any{"type": "text", "text": out}, "timestamp": t0 + ms, "sessionId": "s1", "providerData": pd,
	})
}

func assistant(t *testing.T, msgID, req, model, text string, ms int64, usage map[string]any) string {
	v := map[string]any{
		"id": "a-" + msgID, "type": "message", "role": "assistant", "status": "completed", "timestamp": t0 + ms, "sessionId": "s1",
		"content":      []map[string]any{{"type": "output_text", "text": text}},
		"providerData": map[string]any{"messageId": msgID, "model": model, "conversationRequestId": req},
	}
	if usage != nil {
		v["message"] = map[string]any{"usage": usage}
	}
	return line(t, v)
}

func reasoning(t *testing.T, msgID, req, text string, ms int64) string {
	return line(t, map[string]any{
		"id": "r-" + msgID, "type": "reasoning", "timestamp": t0 + ms, "sessionId": "s1",
		"content":      []map[string]any{{"type": "reasoning_text", "text": text}},
		"providerData": map[string]any{"messageId": msgID, "model": "glm-5.3", "conversationRequestId": req},
	})
}

func custom(t *testing.T, typ string, ms int64) string {
	return line(t, map[string]any{"id": typ + "-1", "type": typ, "timestamp": t0 + ms, "sessionId": "s1"})
}

// turnOne: reasoning + Bash call, then the reply.
func turnOne(t *testing.T) string {
	return userPrompt(t, "u1", "req-1", "list files", 0) +
		custom(t, "file-history-snapshot", 10) +
		reasoning(t, "m1", "req-1", "I should run ls", 1500) +
		funcCall(t, "m1", "req-1", "call-1", "Bash", `{"command":"ls"}`, 2000,
			map[string]any{"input_tokens": 1200, "output_tokens": 80, "cache_read_input_tokens": 1000}) +
		funcResult(t, "call-1", "Bash", "a.go\nb.go", "completed", 2600, nil) +
		assistant(t, "m2", "req-1", "glm-5.3", "Two files: a.go and b.go", 4000,
			map[string]any{"input_tokens": 1400, "output_tokens": 20, "cache_read_input_tokens": 1200}) +
		custom(t, "turn-metrics", 4100)
}

func turnTwo(t *testing.T) string {
	return userPrompt(t, "u2", "req-2", "thanks", 10000) +
		assistant(t, "m3", "req-2", "deepseek-v4.1-flash", "You're welcome", 11000,
			map[string]any{"input_tokens": 1500, "output_tokens": 5})
}

func writeTranscript(t *testing.T, dir, body string) string {
	t.Helper()
	p := filepath.Join(dir, "s1.jsonl")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func stop(path, gen string) model.HookEvent {
	raw, _ := json.Marshal(map[string]any{
		"hook_event_name": "Stop", "session_id": "s1", "transcript_path": path, "generation_id": gen,
		"version": "2.191.3", "client": "CLI", "last_assistant_message": "fallback reply",
	})
	return model.HookEvent{Tool: model.ToolCodeBuddy, Name: "Stop", SessionID: "s1", TranscriptPath: path, Raw: raw, Now: time.Now()}
}

func collect(t *testing.T, p model.Parser, ev model.HookEvent, prev []byte) model.CollectResult {
	t.Helper()
	res, err := p.Collect(ev, prev)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestStopExportsTurn(t *testing.T) {
	path := writeTranscript(t, t.TempDir(), turnOne(t))
	res := collect(t, New(), stop(path, "req-1"), nil)
	if len(res.Turns) != 1 {
		t.Fatalf("turns = %d, want 1", len(res.Turns))
	}
	tr := res.Turns[0]
	if tr.Tool != model.ToolCodeBuddy || tr.SessionID != "s1" || tr.TurnKey != "req-1" || tr.ToolVersion != "2.191.3" || tr.Cwd != "/repo" {
		t.Errorf("turn header = %+v", tr)
	}
	if tr.Input != "list files" || tr.Output != "Two files: a.go and b.go" || tr.Status != model.StatusOK {
		t.Errorf("input %q output %q status %q", tr.Input, tr.Output, tr.Status)
	}
	if !tr.Start.Equal(time.UnixMilli(t0)) || !tr.End.Equal(time.UnixMilli(t0+4000)) {
		t.Errorf("window %v – %v", tr.Start, tr.End)
	}
	if len(tr.Steps) != 3 {
		t.Fatalf("steps = %d, want llm, tool, llm", len(tr.Steps))
	}
	l1, tool, l2 := tr.Steps[0], tr.Steps[1], tr.Steps[2]
	if l1.Kind != model.StepLLM || l1.Key != "m1" || l1.LLM.Provider != "zhipu" || l1.LLM.ResponseModel != "glm-5.3" {
		t.Errorf("first call = %+v %+v", l1, l1.LLM)
	}
	// input_tokens already includes the cache read: not added again.
	if u := l1.LLM.Usage; u.InputTokens != 1200 || u.OutputTokens != 80 || u.CacheReadTokens != 1000 {
		t.Errorf("first usage = %+v", u)
	}
	if !l1.Start.Equal(time.UnixMilli(t0)) || !l1.End.Equal(time.UnixMilli(t0+2000)) {
		t.Errorf("first call window %v – %v", l1.Start, l1.End)
	}
	if parts := l1.LLM.OutputMessages[0].Parts; len(parts) != 2 || parts[0].Type != "reasoning" || parts[1].Type != "tool_call" || parts[1].Arguments != `{"command":"ls"}` {
		t.Errorf("first call output = %+v", parts)
	}
	if got := l1.LLM.InputMessages; len(got) != 1 || got[0].Parts[0].Content != "list files" {
		t.Errorf("first call input = %+v", got)
	}
	if tool.Kind != model.StepTool || tool.Tool.Name != "Bash" || tool.Tool.Result != "a.go\nb.go" || tool.Tool.Status != model.StatusOK {
		t.Errorf("tool = %+v", tool.Tool)
	}
	if !tool.Start.Equal(time.UnixMilli(t0+2000)) || !tool.End.Equal(time.UnixMilli(t0+2600)) {
		t.Errorf("tool window %v – %v", tool.Start, tool.End)
	}
	if !l2.Start.Equal(time.UnixMilli(t0+2600)) || l2.LLM.Usage.InputTokens != 1400 {
		t.Errorf("second call start %v usage %+v", l2.Start, l2.LLM.Usage)
	}
	if got := l2.LLM.InputMessages; len(got) != 1 || got[0].Role != "tool" || got[0].Parts[0].ID != "call-1" {
		t.Errorf("second call input = %+v", got)
	}

	// The same Stop again: the turn is unchanged and not re-sent.
	again := collect(t, New(), stop(path, "req-1"), res.StateOnSuccess)
	if len(again.Turns) != 0 {
		t.Errorf("unchanged turn re-sent: %d", len(again.Turns))
	}
}

func TestFirstCollectSkipsHistory(t *testing.T) {
	path := writeTranscript(t, t.TempDir(), turnOne(t)+turnTwo(t))
	res := collect(t, New(), stop(path, "req-2"), nil)
	if len(res.Turns) != 1 || res.Turns[0].TurnKey != "req-2" {
		t.Fatalf("turns = %+v, want only req-2", res.Turns)
	}
	if res.Turns[0].Steps[0].LLM.Provider != "deepseek" {
		t.Errorf("provider = %q", res.Turns[0].Steps[0].LLM.Provider)
	}
	if res.StateOnFailure == nil {
		t.Error("first delivery needs StateOnFailure")
	}
	all := collect(t, NewBackfill(), stop(path, "req-2"), nil)
	if len(all.Turns) != 2 {
		t.Errorf("backfill turns = %d, want 2", len(all.Turns))
	}
}

func TestStopForOtherRequestWaits(t *testing.T) {
	dir := t.TempDir()
	path := writeTranscript(t, dir, turnOne(t)+turnTwo(t))
	st := collect(t, New(), stop(path, "req-1"), nil) // req-1 and req-2 seen; req-2 is the newest
	// A Stop naming an earlier turn leaves the newest one open.
	res := collect(t, NewBackfill(), stop(path, "req-1"), nil)
	for _, tr := range res.Turns {
		if tr.TurnKey == "req-2" {
			t.Errorf("req-2 exported on a Stop for req-1")
		}
	}
	// A Stop naming a request we cannot see still ends the newest turn.
	res = collect(t, NewBackfill(), stop(path, "req-unknown"), nil)
	if n := len(res.Turns); n != 2 {
		t.Errorf("turns = %d, want 2", n)
	}
	_ = st
}

func TestGrownTurnResent(t *testing.T) {
	dir := t.TempDir()
	partial := userPrompt(t, "u1", "req-1", "list files", 0) +
		funcCall(t, "m1", "req-1", "call-1", "Bash", `{"command":"ls"}`, 2000, map[string]any{"input_tokens": 1200, "output_tokens": 80})
	path := writeTranscript(t, dir, partial)
	res := collect(t, New(), stop(path, "req-1"), nil)
	if len(res.Turns) != 1 || res.Turns[0].Status != model.StatusAborted || res.Turns[0].Output != "fallback reply" {
		t.Fatalf("partial turn = %+v", res.Turns)
	}
	writeTranscript(t, dir, turnOne(t))
	res = collect(t, New(), stop(path, "req-1"), res.StateOnSuccess)
	if len(res.Turns) != 1 || len(res.Turns[0].Steps) != 3 || res.Turns[0].Status != model.StatusOK {
		t.Fatalf("grown turn = %+v", res.Turns)
	}
}

func TestSessionEndFlushes(t *testing.T) {
	path := writeTranscript(t, t.TempDir(), turnOne(t)+turnTwo(t))
	ev := stop(path, "")
	ev.Name, ev.Final = "SessionEnd", true
	res := collect(t, NewBackfill(), ev, nil)
	if len(res.Turns) != 2 {
		t.Errorf("turns = %d, want 2", len(res.Turns))
	}
	// Other events are ignored.
	ev = stop(path, "")
	ev.Name = "PostToolUse"
	if res := collect(t, New(), ev, []byte(`{"v":1}`)); len(res.Turns) != 0 || string(res.StateOnSuccess) != `{"v":1}` {
		t.Errorf("non-terminal event changed state: %+v", res)
	}
}

func TestToolErrorAndAPIError(t *testing.T) {
	body := userPrompt(t, "u1", "req-1", "build", 0) +
		funcCall(t, "m1", "req-1", "call-1", "Bash", `{"command":"make"}`, 1000, nil) +
		funcResult(t, "call-1", "Bash", "make: *** [all] Error 2", "incomplete", 2000, map[string]any{"isError": true}) +
		line(t, map[string]any{
			"id": "a-m2", "type": "message", "role": "assistant", "status": "incomplete", "timestamp": t0 + 3000,
			"content":      []map[string]any{{"type": "output_text", "text": ""}},
			"providerData": map[string]any{"messageId": "m2", "model": "gpt-5.5", "error": map[string]any{"message": "quota exceeded"}},
		})
	path := writeTranscript(t, t.TempDir(), body)
	tr := collect(t, New(), stop(path, "req-1"), nil).Turns[0]
	if tc := tr.Steps[1].Tool; tc.Status != model.StatusError || tc.ErrorMessage != "make: *** [all] Error 2" {
		t.Errorf("tool = %+v", tc)
	}
	if tr.Status != model.StatusError || tr.StatusMessage != "quota exceeded" || tr.Steps[2].LLM.Provider != "openai" {
		t.Errorf("turn status %q %q, provider %q", tr.Status, tr.StatusMessage, tr.Steps[2].LLM.Provider)
	}
}

func TestSubagentAttached(t *testing.T) {
	dir := t.TempDir()
	body := userPrompt(t, "u1", "req-1", "review the diff", 0) +
		funcCall(t, "m1", "req-1", "call-agent", "Agent", `{"subagent_type":"code-reviewer","prompt":"review"}`, 1000, nil) +
		funcResult(t, "call-agent", "Agent", "looks good", "completed", 9000, map[string]any{
			"subAgent": map[string]any{"version": 1, "sessionId": "agent-0a1b2c3d", "parentToolCallId": "call-agent", "role": "code-reviewer", "mode": "attached"},
		}) +
		assistant(t, "m2", "req-1", "glm-5.3", "The reviewer found nothing.", 10000, nil)
	path := writeTranscript(t, dir, body)
	sub := filepath.Join(dir, "s1", "subagents")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	child := line(t, map[string]any{"id": "sm", "type": "session-meta", "sessionId": "agent-0a1b2c3d", "meta": map[string]any{"parentToolCallId": "call-agent"}}) +
		line(t, map[string]any{
			"id": "cu", "type": "message", "role": "user", "timestamp": t0 + 1100, "content": "review",
			"providerData": map[string]any{"isMeta": true, "startsNewUserRequest": false},
		}) +
		funcCall(t, "c1", "req-1", "call-git", "Bash", `{"command":"git diff"}`, 3000, map[string]any{"input_tokens": 500, "output_tokens": 10}) +
		funcResult(t, "call-git", "Bash", "diff", "completed", 3500, nil) +
		assistant(t, "c2", "req-1", "glm-5.3", "looks good", 8000, map[string]any{"input_tokens": 600, "output_tokens": 4})
	if err := os.WriteFile(filepath.Join(sub, "agent-0a1b2c3d.jsonl"), []byte(child), 0o600); err != nil {
		t.Fatal(err)
	}
	tr := collect(t, New(), stop(path, "req-1"), nil).Turns[0]
	sa := tr.Steps[1].Tool.Subagent
	if sa == nil {
		t.Fatal("subagent not attached")
	}
	if sa.Type != "code-reviewer" || sa.ID != "agent-0a1b2c3d" || sa.Input != "review" || sa.Output != "looks good" || len(sa.Steps) != 3 {
		t.Errorf("subagent = %+v", sa)
	}

	// Without the descriptor, the meta file names the call.
	body = strings.Replace(body, `"subAgent"`, `"other"`, 1)
	writeTranscript(t, dir, body)
	if err := os.WriteFile(filepath.Join(sub, "agent-0a1b2c3d.meta.json"), []byte(`{"parentToolCallId":"call-agent"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	tr = collect(t, New(), stop(path, "req-1"), nil).Turns[0]
	if sa := tr.Steps[1].Tool.Subagent; sa == nil || sa.Type != "code-reviewer" {
		t.Errorf("subagent by meta = %+v", sa)
	}
}

func TestContinuationStaysInTurn(t *testing.T) {
	// An internal continuation (isMeta, startsNewUserRequest false) and a
	// compaction summary do not start turns.
	body := userPrompt(t, "u1", "req-1", "go", 0) +
		assistant(t, "m1", "req-1", "glm-5.3", "step one", 1000, nil) +
		line(t, map[string]any{
			"id": "u-meta", "type": "message", "role": "user", "timestamp": t0 + 1100, "content": "continue",
			"providerData": map[string]any{"isMeta": true, "startsNewUserRequest": false, "conversationRequestId": "req-1"},
		}) +
		line(t, map[string]any{
			"id": "u-sum", "type": "message", "role": "user", "timestamp": t0 + 1200, "content": "summary",
			"providerData": map[string]any{"isCompactInternal": true},
		}) +
		assistant(t, "m2", "req-1", "glm-5.3", "done", 2000, nil)
	path := writeTranscript(t, t.TempDir(), body)
	res := collect(t, New(), stop(path, "req-1"), nil)
	if len(res.Turns) != 1 || len(res.Turns[0].Steps) != 2 || res.Turns[0].Input != "go" || res.Turns[0].Output != "done" {
		t.Fatalf("turns = %+v", res.Turns)
	}
}

// recorded returns the lines of testdata/<name>.jsonl.
func recorded(t *testing.T, name string) []string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name+".jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	return strings.SplitAfter(strings.TrimSuffix(string(b), "\n"), "\n")
}

func sessionEnd(path string) model.HookEvent {
	ev := stop(path, "")
	ev.Name, ev.Final = "SessionEnd", true
	return ev
}

// stopThenExit runs a Stop on the first n lines of a recorded session, then a
// SessionEnd on all of it, as the hooks saw the file.
func stopThenExit(t *testing.T, name, req string, n int) (atStop, atExit model.CollectResult) {
	t.Helper()
	lines := recorded(t, name)
	dir := t.TempDir()
	path := writeTranscript(t, dir, strings.Join(lines[:n], ""))
	atStop = collect(t, New(), stop(path, req), nil)
	writeTranscript(t, dir, strings.Join(lines, ""))
	atExit = collect(t, New(), sessionEnd(path), atStop.StateOnSuccess)
	return atStop, atExit
}

func TestExitRecordNotResent(t *testing.T) {
	// /exit appends a skipRun user message with the finished turn's request
	// id. It is not a prompt and no part of the turn: the turn is neither
	// sent again nor stretched to the exit time.
	const req = "01a28c5a98047ba6bd0e7077c426f488"
	atStop, atExit := stopThenExit(t, "exit-after-reply", req, 4)
	if len(atStop.Turns) != 1 || atStop.Turns[0].Output != "SIX" {
		t.Fatalf("Stop turns = %+v", atStop.Turns)
	}
	if len(atExit.Turns) != 0 {
		t.Errorf("SessionEnd re-sent the turn: %d", len(atExit.Turns))
	}

	path := writeTranscript(t, t.TempDir(), strings.Join(recorded(t, "exit-after-reply"), ""))
	all := collect(t, NewBackfill(), sessionEnd(path), nil)
	if len(all.Turns) != 1 {
		t.Fatalf("turns = %d, want 1", len(all.Turns))
	}
	if tr := all.Turns[0]; tr.TurnKey != req || tr.Input != "Reply only: SIX" || tr.End.Sub(tr.Start) != 418*time.Millisecond {
		t.Errorf("turn %q input %q lasted %v, want 418ms", tr.TurnKey, tr.Input, tr.End.Sub(tr.Start))
	}
}

func TestLateReplySentOnExit(t *testing.T) {
	// The Stop came before the reply was written: SessionEnd still sends the
	// grown turn, ending at the reply rather than at /exit.
	const req = "01a28c5b4581728bab77465c025bdf37"
	atStop, atExit := stopThenExit(t, "exit-late-reply", req, 5)
	if len(atStop.Turns) != 1 {
		t.Fatalf("Stop turns = %d, want 1", len(atStop.Turns))
	}
	if len(atExit.Turns) != 1 {
		t.Fatalf("SessionEnd turns = %d, want the grown turn", len(atExit.Turns))
	}
	tr := atExit.Turns[0]
	if tr.TurnKey != req || tr.Output != "CHECK" || tr.Status != model.StatusOK || tr.End.Sub(tr.Start) != 994*time.Millisecond {
		t.Errorf("turn %q output %q status %q lasted %v, want 994ms", tr.TurnKey, tr.Output, tr.Status, tr.End.Sub(tr.Start))
	}
	if u := tr.Steps[0].LLM.Usage; u.InputTokens != 7311 || u.OutputTokens != 18 {
		t.Errorf("usage = %+v", u)
	}

	// A Stop that saw the reply leaves nothing for SessionEnd.
	if _, atExit = stopThenExit(t, "exit-late-reply", req, 8); len(atExit.Turns) != 0 {
		t.Errorf("SessionEnd re-sent the turn: %d", len(atExit.Turns))
	}
}

func TestLocalCommandBetweenTurns(t *testing.T) {
	// /cost between two turns appends three skipRun user messages with the
	// first turn's request id. The second Stop sends only the second turn,
	// and /exit then sends nothing.
	const req1, req2 = "01a28da4c33372b6a6d658998b58d7f7", "01a28da5171e7ee6b38559dff21dfc41"
	lines := recorded(t, "cost-between-turns")
	dir := t.TempDir()
	path := writeTranscript(t, dir, strings.Join(lines[:7], ""))
	first := collect(t, New(), stop(path, req1), nil)
	if len(first.Turns) != 1 || first.Turns[0].TurnKey != req1 || first.Turns[0].Output != "ONE" {
		t.Fatalf("first Stop turns = %+v", first.Turns)
	}
	writeTranscript(t, dir, strings.Join(lines[:14], ""))
	second := collect(t, New(), stop(path, req2), first.StateOnSuccess)
	if len(second.Turns) != 1 {
		t.Fatalf("second Stop sent %d turns, want only the second", len(second.Turns))
	}
	if tr := second.Turns[0]; tr.TurnKey != req2 || tr.Output != "TWO" || tr.End.Sub(tr.Start) != 844*time.Millisecond {
		t.Errorf("turn %q output %q lasted %v, want 844ms", tr.TurnKey, tr.Output, tr.End.Sub(tr.Start))
	}
	writeTranscript(t, dir, strings.Join(lines, ""))
	if exit := collect(t, New(), sessionEnd(path), second.StateOnSuccess); len(exit.Turns) != 0 {
		t.Errorf("SessionEnd re-sent %d turns", len(exit.Turns))
	}
}

func TestProvider(t *testing.T) {
	for m, want := range map[string]string{
		"claude-sonnet-5": "anthropic", "gpt-5.6-mini": "openai", "gemini-3.5-flash": "google", "deepseek-v4.1-flash": "deepseek",
		"glm-5.3": "zhipu", "kimi-k3": "moonshot_ai", "hy3": "tencent", "hunyuan-chat": "tencent", "minimax-m2.7": "minimax",
		"default-model": "codebuddy", "": "codebuddy", "openrouter/qwen3-coder": "dashscope",
	} {
		if got := provider(m); got != want {
			t.Errorf("provider(%q) = %q, want %q", m, got, want)
		}
	}
}

func TestParseTime(t *testing.T) {
	want := time.UnixMilli(t0)
	for _, raw := range []string{"1765000000000", `"1765000000000"`, `"` + want.UTC().Format(time.RFC3339Nano) + `"`} {
		if got := parseTime(json.RawMessage(raw)); !got.Equal(want) {
			t.Errorf("parseTime(%s) = %v", raw, got)
		}
	}
	if !parseTime(nil).IsZero() || !parseTime(json.RawMessage("null")).IsZero() {
		t.Error("empty timestamp should be zero")
	}
}

func TestContentText(t *testing.T) {
	for raw, want := range map[string]string{
		`"plain"`: "plain",
		`[{"type":"output_text","text":"a"},{"type":"input_image","image_url":"data:image/png;base64,AAAA"},{"type":"refusal","refusal":"no"}]`: "a\n[image]\nno",
		`{"type":"text","text":"out"}`: "out",
		// A command with no output: an empty text part, not its JSON.
		`{"type":"text","text":""}`:                                       "",
		`{"type":"input_image","image_url":"data:image/png;base64,AAAA"}`: "[image]",
		// Not a content part: kept as is.
		`{"exitCode":1}`: `{"exitCode":1}`,
		`null`:           "",
	} {
		if got := contentText(json.RawMessage(raw)); got != want {
			t.Errorf("contentText(%s) = %q, want %q", raw, got, want)
		}
	}
}
