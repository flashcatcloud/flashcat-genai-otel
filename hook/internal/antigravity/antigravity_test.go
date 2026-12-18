package antigravity

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/flashcatcloud/flashcat-genai-otel/hook/internal/model"
)

// Fixtures are sanitized real agy 1.5.x transcripts, see testdata/README.md.
const (
	convMulti  = "dfbb38c6-5f00-43f0-a48d-c48166fadd57" // 4 turns, background task, API errors
	convParent = "82ba2d72-7550-4e7d-ba4b-587f8a5b05ca" // 1 turn with invoke_subagent
	convChild  = "b688ac8c-dd9b-49d2-adfc-052e2dfb48da" // the subagent conversation
)

func fxPath(conv string) string {
	return filepath.Join("testdata", "brain", conv, ".system_generated", "logs", "transcript_full.jsonl")
}

func fxLines(t *testing.T, conv string) [][]byte {
	t.Helper()
	b, err := os.ReadFile(fxPath(conv))
	if err != nil {
		t.Fatal(err)
	}
	return bytes.SplitAfter(bytes.TrimRight(b, "\n"), []byte("\n"))
}

// copyConv writes the first n lines of a fixture conversation (all when
// n < 0) to a brain directory under dir and returns the transcript.jsonl
// path a hook payload would carry.
func copyConv(t *testing.T, dir, conv string, n int) string {
	t.Helper()
	lines := fxLines(t, conv)
	if n >= 0 && n < len(lines) {
		lines = lines[:n]
	}
	logs := filepath.Join(dir, "brain", conv, ".system_generated", "logs")
	if err := os.MkdirAll(logs, 0o755); err != nil {
		t.Fatal(err)
	}
	data := bytes.Join(lines, nil)
	if len(data) > 0 && data[len(data)-1] != '\n' {
		data = append(data, '\n')
	}
	if err := os.WriteFile(filepath.Join(logs, "transcript_full.jsonl"), data, 0o644); err != nil {
		t.Fatal(err)
	}
	// transcript.jsonl exists too; the parser must prefer the full one.
	if err := os.WriteFile(filepath.Join(logs, "transcript.jsonl"), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(logs, "transcript.jsonl")
}

// linesUntil returns how many lines precede the first line with the step index.
func linesUntil(t *testing.T, conv string, step int) int {
	t.Helper()
	for i, l := range fxLines(t, conv) {
		var r record
		if json.Unmarshal(l, &r) == nil && r.StepIndex == step {
			return i
		}
	}
	t.Fatalf("%s: no step %d", conv, step)
	return 0
}

// promptOf is the sanitized prompt of a USER_INPUT step.
func promptOf(t *testing.T, conv string, step int) string {
	t.Helper()
	var r record
	if err := json.Unmarshal(fxLines(t, conv)[linesUntil(t, conv, step)], &r); err != nil {
		t.Fatal(err)
	}
	return userText(r.Content)
}

func stopEvent(t *testing.T, transcript, conv, root, reason string, now time.Time) model.HookEvent {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{
		"conversationId": conv, "rootConversationId": root, "transcriptPath": transcript,
		"cwd": "/tmp/redacted/project", "hookEventName": "Stop", "terminationReason": reason,
		"modelName": "auto", "fullyIdle": true,
	})
	return model.HookEvent{Tool: model.ToolAntigravity, Name: "Stop", SessionID: conv, TranscriptPath: transcript,
		Cwd: "/tmp/redacted/project", Raw: raw, Now: now}
}

func collect(t *testing.T, p model.Parser, ev model.HookEvent, prev []byte) model.CollectResult {
	t.Helper()
	res, err := p.Collect(ev, prev)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func keys(turns []model.Turn) []string {
	var out []string
	for _, t := range turns {
		out = append(out, t.TurnKey)
	}
	return out
}

func count(steps []model.Step, kind model.StepKind) int {
	n := 0
	for _, s := range steps {
		if s.Kind == kind {
			n++
		}
	}
	return n
}

var stopAt = time.Date(2026, 12, 12, 13, 30, 0, 0, time.UTC)

func TestFirstCollectExportsOnlyLatestTurn(t *testing.T) {
	path := copyConv(t, t.TempDir(), convMulti, -1)
	res := collect(t, New(), stopEvent(t, path, convMulti, convMulti, "NO_TOOL_CALL", stopAt), nil)
	if got := keys(res.Turns); len(got) != 1 || got[0] != "step-88" {
		t.Fatalf("turns %v, want [step-88]", got)
	}
	tr := res.Turns[0]
	if tr.Tool != model.ToolAntigravity || tr.SessionID != convMulti || tr.Cwd != "/tmp/redacted/project" {
		t.Errorf("turn identity %+v", tr)
	}
	if tr.Status != model.StatusOK || tr.Input != promptOf(t, convMulti, 88) {
		t.Errorf("status %s %q input %q", tr.Status, tr.StatusMessage, tr.Input)
	}
	if !tr.End.Equal(stopAt) {
		t.Errorf("end %v, want the Stop time", tr.End)
	}
	if count(tr.Steps, model.StepLLM) == 0 || count(tr.Steps, model.StepTool) == 0 {
		t.Fatalf("steps llm=%d tool=%d", count(tr.Steps, model.StepLLM), count(tr.Steps, model.StepTool))
	}
	if res.StateOnFailure == nil {
		t.Error("first export must have a failure state")
	}
	// The failure state resends the same turn.
	again := collect(t, New(), stopEvent(t, path, convMulti, convMulti, "NO_TOOL_CALL", stopAt), res.StateOnFailure)
	if got := keys(again.Turns); len(got) != 1 || got[0] != "step-88" {
		t.Fatalf("after failure: turns %v", got)
	}
}

func TestIncrementalResendsGrownTurn(t *testing.T) {
	dir := t.TempDir()
	p := New()
	// Stop while a background task is running (the agent waits after step 54).
	n1 := linesUntil(t, convMulti, 55)
	path := copyConv(t, dir, convMulti, n1)
	t1 := time.Date(2026, 12, 12, 11, 49, 10, 0, time.UTC)
	r1 := collect(t, p, stopEvent(t, path, convMulti, convMulti, "NO_TOOL_CALL", t1), nil)
	if got := keys(r1.Turns); len(got) != 1 || got[0] != "step-29" {
		t.Fatalf("first: %v", got)
	}
	tools1 := count(r1.Turns[0].Steps, model.StepTool)

	// Same transcript, another Stop: nothing new.
	r1b := collect(t, p, stopEvent(t, path, convMulti, convMulti, "NO_TOOL_CALL", t1), r1.StateOnSuccess)
	if len(r1b.Turns) != 0 {
		t.Fatalf("unchanged transcript exported %v", keys(r1b.Turns))
	}

	// The task reports back and the agent continues the same turn.
	n2 := linesUntil(t, convMulti, 67)
	copyConv(t, dir, convMulti, n2)
	var last record
	if err := json.Unmarshal(fxLines(t, convMulti)[n2-1], &last); err != nil {
		t.Fatal(err)
	}
	t2 := last.CreatedAt.Add(5 * time.Second)
	r2 := collect(t, p, stopEvent(t, path, convMulti, convMulti, "NO_TOOL_CALL", t2), r1b.StateOnSuccess)
	if got := keys(r2.Turns); len(got) != 1 || got[0] != "step-29" {
		t.Fatalf("continuation: %v", got)
	}
	if count(r2.Turns[0].Steps, model.StepTool) <= tools1 || !r2.Turns[0].End.Equal(t2) {
		t.Errorf("continuation not merged: tools %d -> %d, end %v", tools1, count(r2.Turns[0].Steps, model.StepTool), r2.Turns[0].End)
	}

	// Two more prompts: the first ends on API errors, the second is live.
	copyConv(t, dir, convMulti, -1)
	r3 := collect(t, p, stopEvent(t, path, convMulti, convMulti, "NO_TOOL_CALL", stopAt), r2.StateOnSuccess)
	if got := strings.Join(keys(r3.Turns), ","); got != "step-67,step-88" {
		t.Fatalf("later turns: %s", got)
	}
	if tr := r3.Turns[0]; tr.Status != model.StatusError || !strings.HasPrefix(tr.StatusMessage, "[error:") {
		t.Errorf("turn ending on API errors: %s %q", tr.Status, tr.StatusMessage)
	}
	if r3.StateOnFailure != nil {
		t.Error("only the first export has a failure state")
	}
}

func TestStepsAndUsage(t *testing.T) {
	path := copyConv(t, t.TempDir(), convMulti, linesUntil(t, convMulti, 29))
	res := collect(t, New(), stopEvent(t, path, convMulti, convMulti, "NO_TOOL_CALL", stopAt), nil)
	if len(res.Turns) != 1 {
		t.Fatalf("turns %v", keys(res.Turns))
	}
	steps := res.Turns[0].Steps
	if steps[0].Kind != model.StepLLM || steps[0].Key != "llm-1" {
		t.Fatalf("first step %+v", steps[0])
	}
	var raw record
	for _, l := range fxLines(t, convMulti) {
		if json.Unmarshal(l, &raw) == nil && raw.StepIndex == 1 {
			break
		}
	}
	c := steps[0].LLM
	if c.Provider != "google" || c.RequestModel != raw.Model || c.Usage.InputTokens != raw.InputTokens+raw.CacheReadTokens ||
		c.Usage.OutputTokens != raw.OutputTokens || c.Usage.CacheReadTokens != raw.CacheReadTokens {
		t.Errorf("llm %+v usage %+v, raw %+v", c, c.Usage, raw)
	}
	if len(c.InputMessages) != 1 || c.InputMessages[0].Role != "user" || len(c.OutputMessages) != 1 {
		t.Errorf("messages in=%+v out=%+v", c.InputMessages, c.OutputMessages)
	}
	// Tool calls follow their model call in order, ids derived from the step.
	tool := steps[1]
	if tool.Kind != model.StepTool || tool.Tool.CallID != "1-0" || tool.Tool.Name != raw.ToolCalls[0].Name {
		t.Fatalf("tool step %+v %+v", tool, tool.Tool)
	}
	if tool.Tool.Status != model.StatusOK || strings.HasPrefix(tool.Tool.Result, "Created At") || tool.End.Before(tool.Start) {
		t.Errorf("tool %+v", tool.Tool)
	}
	// The second model call gets the tool results as input.
	var second *model.Step
	for i := 1; i < len(steps); i++ {
		if steps[i].Kind == model.StepLLM {
			second = &steps[i]
			break
		}
	}
	if second == nil || len(second.LLM.InputMessages) == 0 || second.LLM.InputMessages[0].Role != "tool" ||
		second.LLM.InputMessages[0].Parts[0].ID != "1-0" {
		t.Errorf("second call input %+v", second)
	}
}

func TestToolFailures(t *testing.T) {
	path := copyConv(t, t.TempDir(), convParent, -1)
	res := collect(t, New(), stopEvent(t, path, convParent, convParent, "NO_TOOL_CALL", stopAt), nil)
	if len(res.Turns) != 1 {
		t.Fatalf("turns %v", keys(res.Turns))
	}
	var failed int
	for _, s := range res.Turns[0].Steps {
		if s.Tool != nil && s.Tool.Status == model.StatusError {
			failed++
			if s.Tool.ErrorMessage != "error" || s.Tool.Result == "" {
				t.Errorf("failed tool %+v", s.Tool)
			}
		}
	}
	if failed == 0 {
		t.Error("no failed tool calls")
	}
}

func TestSubagentNested(t *testing.T) {
	dir := t.TempDir()
	path := copyConv(t, dir, convParent, -1)
	copyConv(t, dir, convChild, -1)
	res := collect(t, New(), stopEvent(t, path, convParent, convParent, "NO_TOOL_CALL", stopAt), nil)
	if len(res.Turns) != 1 {
		t.Fatalf("turns %v", keys(res.Turns))
	}
	var sa *model.Subagent
	for _, s := range res.Turns[0].Steps {
		if s.Tool != nil && s.Tool.Name == "invoke_subagent" {
			sa = s.Tool.Subagent
		}
	}
	if sa == nil {
		t.Fatal("invoke_subagent has no subagent")
	}
	if sa.ID != convChild || sa.Type != "research" || !strings.HasPrefix(sa.Input, "[arg:") {
		t.Errorf("subagent %s %s %q", sa.ID, sa.Type, sa.Input)
	}
	if count(sa.Steps, model.StepLLM) == 0 || count(sa.Steps, model.StepTool) == 0 {
		t.Errorf("subagent steps llm=%d tool=%d", count(sa.Steps, model.StepLLM), count(sa.Steps, model.StepTool))
	}
	// The child's last model call was canceled.
	if sa.Status != model.StatusAborted {
		t.Errorf("subagent status %s", sa.Status)
	}
}

func TestSubagentStopSkipped(t *testing.T) {
	dir := t.TempDir()
	path := copyConv(t, dir, convChild, -1)
	for _, root := range []string{convParent, ""} {
		res := collect(t, New(), stopEvent(t, path, convChild, root, "NO_TOOL_CALL", stopAt), nil)
		if len(res.Turns) != 0 {
			t.Errorf("root %q: subagent exported %v", root, keys(res.Turns))
		}
	}
}

func TestTerminationReason(t *testing.T) {
	for reason, want := range map[string]model.Status{
		"USER_CANCELED":   model.StatusAborted,
		"ERROR":           model.StatusError,
		"MAX_INVOCATIONS": model.StatusError,
		"NO_TOOL_CALL":    model.StatusOK,
	} {
		path := copyConv(t, t.TempDir(), convMulti, linesUntil(t, convMulti, 29))
		res := collect(t, New(), stopEvent(t, path, convMulti, convMulti, reason, stopAt), nil)
		if len(res.Turns) != 1 || res.Turns[0].Status != want {
			t.Errorf("%s: %+v", reason, res.Turns)
		}
	}
}

func TestRewindRestarts(t *testing.T) {
	dir := t.TempDir()
	path := copyConv(t, dir, convMulti, -1)
	r1 := collect(t, New(), stopEvent(t, path, convMulti, convMulti, "NO_TOOL_CALL", stopAt), nil)
	// /rewind rewrites the transcript shorter: treated like a first Collect.
	copyConv(t, dir, convMulti, linesUntil(t, convMulti, 67))
	r2 := collect(t, New(), stopEvent(t, path, convMulti, convMulti, "NO_TOOL_CALL", stopAt), r1.StateOnSuccess)
	if got := keys(r2.Turns); len(got) != 1 || got[0] != "step-29" {
		t.Fatalf("after rewind: %v", got)
	}
}

func TestBackfillExportsAll(t *testing.T) {
	path := copyConv(t, t.TempDir(), convMulti, -1)
	ev := stopEvent(t, path, convMulti, convMulti, "", stopAt)
	ev.Name = "Stop"
	res := collect(t, NewBackfill(), ev, nil)
	if got := strings.Join(keys(res.Turns), ","); got != "step-0,step-29,step-67,step-88" {
		t.Fatalf("backfill: %s", got)
	}
}

func TestPartialLastLine(t *testing.T) {
	dir := t.TempDir()
	path := copyConv(t, dir, convMulti, linesUntil(t, convMulti, 29))
	full := filepath.Join(filepath.Dir(path), "transcript_full.jsonl")
	f, err := os.OpenFile(full, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString(`{"step_index":29,"type":"USER_IN`)
	f.Close()
	res := collect(t, New(), stopEvent(t, path, convMulti, convMulti, "NO_TOOL_CALL", stopAt), nil)
	if got := keys(res.Turns); len(got) != 1 || got[0] != "step-0" {
		t.Fatalf("turns %v", got)
	}
}

func TestHelpers(t *testing.T) {
	if got := userText("<USER_REQUEST>\nfix it\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\nx\n</ADDITIONAL_METADATA>"); got != "fix it" {
		t.Errorf("userText %q", got)
	}
	msg := "The following is a <SYSTEM_MESSAGE> not actually sent by the user.\n\n<SYSTEM_MESSAGE>\n[Message] timestamp=2026-12-08T03:06:00Z sender=82ba2d72-7550-4e7d-ba4b-587f8a5b05ca priority=MESSAGE_PRIORITY_HIGH content=do it\n</SYSTEM_MESSAGE>"
	if got := systemText(msg); got != "do it" {
		t.Errorf("systemText %q", got)
	}
	if !subagentSenderRe.MatchString(msg) || subagentSenderRe.MatchString("sender=82ba2d72-7550-4e7d-ba4b-587f8a5b05ca/task-53 priority") {
		t.Error("subagent sender detection")
	}
	start := time.Date(2026, 12, 12, 11, 39, 16, 0, time.UTC)
	if got := completedAt("Created At: 2026-12-12T19:39:16+08:00\nCompleted At: 2026-12-12T19:39:17+08:00\nok", start); !got.Equal(start.Add(time.Second)) {
		t.Errorf("completedAt %v", got)
	}
	for m, want := range map[string]string{"gemini-4-neon-xhigh": "google", "claude-sonnet-4-5": "anthropic", "gpt-oss-120b": "openai", "": "google"} {
		if got := provider(m); got != want {
			t.Errorf("provider(%q) = %s", m, got)
		}
	}
	if conversationOf("/a/antigravity-cli/brain/abc/.system_generated/logs/transcript.jsonl") != "abc" {
		t.Error("conversationOf")
	}
}
