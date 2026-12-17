package deepseek

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/flashcatcloud/flashcat-genai-otel/hook/internal/model"
)

// fixture returns the lines of testdata/<name>.jsonl (header first).
func fixture(t *testing.T, name string) [][]byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name+".jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var out [][]byte
	for _, l := range bytes.SplitAfter(b, []byte("\n")) {
		if len(bytes.TrimSpace(l)) > 0 {
			out = append(out, l)
		}
	}
	return out
}

// frame compresses lines into one checksummed zstd frame, as dsh writes a
// durable batch.
func frame(t *testing.T, lines [][]byte) []byte {
	t.Helper()
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderCRC(true))
	if err != nil {
		t.Fatal(err)
	}
	defer enc.Close()
	return enc.EncodeAll(bytes.Join(lines, nil), nil)
}

// session lays a fixture out under home/sessions like dsh does and writes
// the header plus the first keep events (all when keep < 0) in batches of
// 4 events per frame. It returns the log path and the frames not written.
func session(t *testing.T, home, name string, keep int) (string, [][]byte) {
	t.Helper()
	lines := fixture(t, name)
	var h header
	if err := json.Unmarshal(lines[0], &h); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(home, "sessions", projectKey(h.Cwd), encodeSegment(h.ID))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	evs := lines[1:]
	if keep < 0 || keep > len(evs) {
		keep = len(evs)
	}
	data := frame(t, lines[:1])
	for i := 0; i < keep; i += 4 {
		data = append(data, frame(t, evs[i:min(i+4, keep)])...)
	}
	var rest [][]byte
	for i := keep; i < len(evs); i += 4 {
		rest = append(rest, frame(t, evs[i:min(i+4, len(evs))]))
	}
	path := filepath.Join(dir, "session.v4.jsonl.zstd")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path, rest
}

func appendFile(t *testing.T, path string, b []byte) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(b); err != nil {
		t.Fatal(err)
	}
	f.Close()
}

// eventTime is the time of the seq-th event of a fixture.
func eventTime(t *testing.T, name string, seq int) time.Time {
	t.Helper()
	var e event
	if err := json.Unmarshal(fixture(t, name)[seq+1], &e); err != nil {
		t.Fatal(err)
	}
	return msTime(e.TimeMs)
}

func stop(home, id, cwd string, now time.Time) model.HookEvent {
	raw, _ := json.Marshal(map[string]any{
		"session_id": id, "transcript_path": "", "hook_event_name": "Stop",
		"stop_hook_active": false, "cwd": cwd, "dsh_home": home,
	})
	return model.HookEvent{Tool: model.ToolDeepSeekHarness, Name: "Stop", SessionID: id, Cwd: cwd, Raw: raw, Now: now}
}

func quick() *Parser { return &Parser{} } // reads once, no waiting

func collect(t *testing.T, p *Parser, ev model.HookEvent) []model.Turn {
	t.Helper()
	res, err := p.Collect(ev, nil)
	if err != nil {
		t.Fatal(err)
	}
	return res.Turns
}

func keys(turns []model.Turn) string {
	var ks []string
	for _, t := range turns {
		ks = append(ks, t.TurnKey)
	}
	return strings.Join(ks, ",")
}

func TestBashToolTurn(t *testing.T) {
	home := t.TempDir()
	session(t, home, "bash-tool", -1)
	turns := collect(t, quick(), stop(home, "session-bash", "/work/demo", time.Time{}))
	if len(turns) != 1 {
		t.Fatalf("turns = %d", len(turns))
	}
	tr := turns[0]
	if tr.Tool != model.ToolDeepSeekHarness || tr.SessionID != "session-bash" || tr.TurnKey != "turn-1" || tr.Cwd != "/work/demo" {
		t.Errorf("turn ids: %+v", tr)
	}
	if !strings.HasPrefix(tr.Input, "Run this exact command") || tr.Output != "dsh-sdk-proof-7391" || tr.Status != model.StatusOK {
		t.Errorf("input %q output %q status %s", tr.Input, tr.Output, tr.Status)
	}
	if len(tr.Steps) != 3 {
		t.Fatalf("steps = %d", len(tr.Steps))
	}
	llm, tool, last := tr.Steps[0], tr.Steps[1], tr.Steps[2]
	if llm.Kind != model.StepLLM || tool.Kind != model.StepTool || last.Kind != model.StepLLM {
		t.Fatalf("step kinds %s %s %s", llm.Kind, tool.Kind, last.Kind)
	}
	c := llm.LLM
	if c.Provider != "deepseek" || c.RequestModel != "deepseek-v4-flash" || c.ResponseModel != "deepseek-v4-flash" {
		t.Errorf("llm ids %+v", c)
	}
	// dsh counts input without the cache; OTel input includes it.
	want := model.Usage{InputTokens: 123 + 1664, OutputTokens: 89, CacheReadTokens: 1664, ReasoningTokens: 17}
	if c.Usage != want {
		t.Errorf("usage %+v, want %+v", c.Usage, want)
	}
	if c.FinishReasons[0] != "tool_calls" || last.LLM.FinishReasons[0] != "stop" {
		t.Errorf("finish %v %v", c.FinishReasons, last.LLM.FinishReasons)
	}
	if len(c.InputMessages) != 1 || c.InputMessages[0].Parts[0].Content != tr.Input {
		t.Errorf("first call input should be the prompt only (runtime context skipped): %+v", c.InputMessages)
	}
	if got := c.OutputMessages[0].Parts; len(got) != 2 || got[1].Type != "tool_call" || got[1].Name != "bash" || !strings.Contains(got[1].Arguments, "echo dsh-sdk-proof-7391") {
		t.Errorf("output parts %+v", got)
	}
	if !llm.Start.Before(llm.End) {
		t.Errorf("llm window %v..%v", llm.Start, llm.End)
	}
	tc := tool.Tool
	if tc.Name != "bash" || tc.CallID != "call_00_Ry17evSfTr0uJnHhg3X93070" || tc.Status != model.StatusOK || tc.Result != "dsh-sdk-proof-7391\n" {
		t.Errorf("tool %+v", tc)
	}
	// The job's finishedAt is the end, not the (ordered) result commit.
	if tool.End != msTime(1793796106022) {
		t.Errorf("tool end %v", tool.End.UnixMilli())
	}
	if in := last.LLM.InputMessages; len(in) != 1 || in[0].Role != "tool" || in[0].Parts[0].Response != tc.Result {
		t.Errorf("second call input %+v", in)
	}
}

func TestStopWaitsForFlush(t *testing.T) {
	home := t.TempDir()
	// The final step, the turn's step/end and the running Stop's
	// hook/invoked are still in dsh's write buffer when the hook starts.
	path, rest := session(t, home, "turns", 40)
	now := eventTime(t, "turns", 44).Add(30 * time.Millisecond)
	go func() {
		time.Sleep(150 * time.Millisecond)
		for _, f := range rest {
			appendFile(t, path, f)
		}
	}()
	p := &Parser{wait: 3 * time.Second, poll: 10 * time.Millisecond}
	start := time.Now()
	turns := collect(t, p, stop(home, "session-turns", "/work/demo", now))
	if time.Since(start) < 100*time.Millisecond {
		t.Errorf("returned before the flush")
	}
	// Turn 3 is this Stop's; turn 2 failed and never fired Stop; turn 1 was
	// exported by its own Stop.
	if keys(turns) != "turn-2,turn-3" {
		t.Fatalf("turns %s", keys(turns))
	}
	t2, t3 := turns[0], turns[1]
	if t2.Status != model.StatusError || t2.StatusMessage != "upstream overloaded" || t2.End != eventTime(t, "turns", 31) {
		t.Errorf("turn 2: %s %q end %v", t2.Status, t2.StatusMessage, t2.End)
	}
	if t3.Status != model.StatusOK || !strings.HasPrefix(t3.Output, "## Turn 3") || t3.End != eventTime(t, "turns", 44) {
		t.Errorf("turn 3: %s output %q end %v", t3.Status, t3.Output, t3.End)
	}
	if len(t3.Steps) != 4 || t3.Steps[0].LLM.ResponseModel != "deepseek-v4-pro" {
		t.Errorf("turn 3 steps %d", len(t3.Steps))
	}
}

func TestStopGivesUpWaiting(t *testing.T) {
	home := t.TempDir()
	session(t, home, "turns", 40)
	p := &Parser{wait: 80 * time.Millisecond, poll: 10 * time.Millisecond}
	turns := collect(t, p, stop(home, "session-turns", "/work/demo", eventTime(t, "turns", 44)))
	if keys(turns) != "turn-2,turn-3" || len(turns[1].Steps) != 3 {
		t.Fatalf("turns %s", keys(turns))
	}
}

func TestReplayPicksTurnByTime(t *testing.T) {
	home := t.TempDir()
	session(t, home, "turns", -1)
	// A pending Stop of turn 1, replayed after turns 2 and 3 were written.
	p := &Parser{wait: time.Second, poll: 10 * time.Millisecond}
	start := time.Now()
	turns := collect(t, p, stop(home, "session-turns", "/work/demo", eventTime(t, "turns", 18).Add(50*time.Millisecond)))
	if keys(turns) != "turn-1" {
		t.Fatalf("turns %s", keys(turns))
	}
	if time.Since(start) > 500*time.Millisecond {
		t.Errorf("a replay must not wait")
	}
	if tr := turns[0]; len(tr.Steps) != 6 || tr.End != eventTime(t, "turns", 20) || tr.Status != model.StatusOK {
		t.Errorf("turn 1: steps %d end %v", len(tr.Steps), tr.End)
	}
}

func TestStopHookRefire(t *testing.T) {
	home := t.TempDir()
	session(t, home, "hook-stop", -1)
	turns := collect(t, quick(), stop(home, "session-stop", "/work/demo", time.Time{}))
	if len(turns) != 1 || len(turns[0].Steps) != 2 {
		t.Fatalf("turns %s", keys(turns))
	}
	tr := turns[0]
	if tr.Input != "Reply with the single word FIRST and stop." || tr.Output != "SECOND" {
		t.Errorf("input %q output %q", tr.Input, tr.Output)
	}
	// The second step answers the text a blocking Stop hook injected.
	in := tr.Steps[1].LLM.InputMessages
	if len(in) != 1 || !strings.Contains(in[0].Parts[0].Content, "SECOND") {
		t.Errorf("second step input %+v", in)
	}
}

func TestSubagentNested(t *testing.T) {
	home := t.TempDir()
	session(t, home, "subagent-parent", -1)
	session(t, home, "subagent-child", -1)
	turns := collect(t, quick(), stop(home, "session-parent", "/elsewhere", time.Time{}))
	if len(turns) != 1 {
		t.Fatalf("turns %d", len(turns))
	}
	var call *model.ToolCall
	for _, s := range turns[0].Steps {
		if s.Kind == model.StepTool {
			call = s.Tool
		}
	}
	if call == nil || call.Name != "subagent" || call.Subagent == nil {
		t.Fatalf("subagent call %+v", call)
	}
	sub := call.Subagent
	if sub.ID != "session-child" || sub.Type != "subagent" || sub.Input != "Reply with exactly: child answer 42." ||
		sub.Output != "child answer 42." || sub.Status != model.StatusOK || len(sub.Steps) != 1 {
		t.Errorf("subagent %+v", sub)
	}
	if sub.Steps[0].LLM.ResponseModel != "deepseek-v4-flash" || sub.Start.Before(eventTime(t, "subagent-parent", 15).Add(-time.Second)) {
		t.Errorf("subagent step %+v", sub.Steps[0])
	}

	// The child's own Stop is skipped: its work is already in the parent.
	if turns := collect(t, quick(), stop(home, "session-child", "/work/demo", time.Time{})); len(turns) != 0 {
		t.Errorf("child Stop exported %d turns", len(turns))
	}
}

func TestParallelSubagentsLinkByName(t *testing.T) {
	ev := func(typ, data string) event { return event{Type: typ, TimeMs: 1, Data: json.RawMessage(data)} }
	result := func(call, name string) event {
		meta := ""
		if name != "" {
			meta = `,"meta":{"kind":"activation","name":"` + name + `"}`
		}
		return ev("tool/result", `{"message":{"toolCallId":"`+call+`","content":[{"type":"text","text":"started"}]}`+meta+`}`)
	}
	events := []event{
		// Parallel calls are all logged before either child exists.
		ev("tool/call", `{"callId":"a","name":"subagent"}`),
		ev("tool/call", `{"callId":"b","name":"subagent"}`),
		ev("subagent/catalog", `{"childId":"child-a","name":"agent-1"}`),
		ev("subagent/catalog", `{"childId":"child-b","name":"agent-2"}`),
		result("a", "agent-1"),
		result("b", "agent-2"),
		// Without result meta, the catalog goes to the call logged before it.
		ev("tool/call", `{"callId":"c","name":"subagent"}`),
		ev("subagent/catalog", `{"childId":"child-c"}`),
		result("c", ""),
	}
	w := (&builder{root: t.TempDir()}).walk(events, nil, time.UnixMilli(2))
	got := map[string]string{}
	for call, c := range w.children {
		got[call] = c.ChildID
	}
	if len(got) != 3 || got["a"] != "child-a" || got["b"] != "child-b" || got["c"] != "child-c" {
		t.Errorf("children %v", got)
	}
}

func TestOnlyStop(t *testing.T) {
	home := t.TempDir()
	session(t, home, "bash-tool", -1)
	ev := stop(home, "session-bash", "/work/demo", time.Time{})
	ev.Name = "SubagentStop"
	if turns := collect(t, quick(), ev); len(turns) != 0 {
		t.Errorf("SubagentStop exported %d turns", len(turns))
	}
}

func TestMissingLog(t *testing.T) {
	_, err := quick().Collect(stop(t.TempDir(), "session-nope", "/x", time.Time{}), nil)
	if err == nil || !strings.Contains(err.Error(), "not found") {
		t.Errorf("err = %v", err)
	}
}

func TestBackfill(t *testing.T) {
	home := t.TempDir()
	path, _ := session(t, home, "turns", -1)
	p := NewBackfill()
	ev := model.HookEvent{Tool: model.ToolDeepSeekHarness, Name: "Stop", TranscriptPath: path, Now: time.Now()}
	res, err := p.Collect(ev, nil)
	if err != nil {
		t.Fatal(err)
	}
	if keys(res.Turns) != "turn-1,turn-2,turn-3" || len(res.StateOnSuccess) == 0 {
		t.Fatalf("turns %s", keys(res.Turns))
	}
	if res, _ := p.Collect(ev, res.StateOnSuccess); len(res.Turns) != 0 {
		t.Errorf("second backfill call returned %d turns", len(res.Turns))
	}
}

func TestTornTailAndIncrementalRead(t *testing.T) {
	home := t.TempDir()
	path, rest := session(t, home, "turns", 20)
	tail := bytes.Join(rest, nil)
	appendFile(t, path, tail[:len(rest[0])-3]) // the next frame, cut short

	l := openLog(path)
	defer l.close()
	if err := l.refresh(); err != nil {
		t.Fatal(err)
	}
	if l.header == nil || l.header.ID != "session-turns" || len(l.events) != 20 {
		t.Fatalf("header %+v, events %d", l.header, len(l.events))
	}
	appendFile(t, path, tail[len(rest[0])-3:])
	if err := l.refresh(); err != nil {
		t.Fatal(err)
	}
	if len(l.events) != 45 || l.events[44].Type != "hook/invoked" || l.events[44].seq != 44 {
		t.Fatalf("events %d", len(l.events))
	}
	if fi, _ := os.Stat(path); l.off != fi.Size() {
		t.Errorf("offset %d, size %d", l.off, fi.Size())
	}
}

func TestPlainLog(t *testing.T) {
	home := t.TempDir()
	lines := fixture(t, "bash-tool")
	dir := filepath.Join(home, "sessions", "--work-demo--", "session-bash")
	os.MkdirAll(dir, 0o700)
	// compression: none; the last line is still being written.
	data := append(bytes.Join(lines, nil), []byte(`{"type":"turn/st`)...)
	os.WriteFile(filepath.Join(dir, "session.v4.jsonl"), data, 0o600)
	os.WriteFile(filepath.Join(dir, "session.v3.jsonl"), []byte("{}\n"), 0o600)
	turns := collect(t, quick(), stop(home, "session-bash", "/work/demo", time.Time{}))
	if len(turns) != 1 || turns[0].Output != "dsh-sdk-proof-7391" {
		t.Fatalf("turns %s", keys(turns))
	}
}

func TestSeededLog(t *testing.T) {
	lines := fixture(t, "turns")
	var h map[string]any
	json.Unmarshal(lines[0], &h)
	h["isSeeded"] = true
	hb, _ := json.Marshal(h)
	// Everything up to the end-seed was inherited from the parent.
	seed := []byte(`{"type":"session/end-seed","seq":21,"time":1787472305100,"data":{"inherited":true}}` + "\n")
	var body [][]byte
	body = append(body, append(hb, '\n'))
	body = append(body, lines[1:22]...)
	body = append(body, seed)
	l := &sessionLog{}
	l.addLines(bytes.Join(body, nil))
	if got := splitTurns(l.own()); len(got) != 0 {
		t.Errorf("inherited turns kept: %d", len(got))
	}
}

func TestPaths(t *testing.T) {
	for in, want := range map[string]string{
		"/Users/me/proj":     "--Users-me-proj--",
		`C:\Users\me\x y`:    "--C-Users-me-x~0020y--",
		"/":                  "--root--",
		"/a//b/-c":           "--a-b--c--",
		"/tmp/项目":            "--tmp-~9879~76EE--",
		"/work/demo/~backup": "--work-demo-~007Ebackup--",
	} {
		if got := projectKey(in); got != want {
			t.Errorf("projectKey(%q) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]string{
		"session-1f2e": "session-1f2e", ".": "~002E", "..": "~002E~002E", "a/b": "a~002Fb", "😀": "~D83D~DE00",
	} {
		if got := encodeSegment(in); got != want {
			t.Errorf("encodeSegment(%q) = %q, want %q", in, got, want)
		}
	}

	root := t.TempDir()
	dir := filepath.Join(root, "--old-cwd--", "session-x")
	os.MkdirAll(dir, 0o700)
	for _, n := range []string{"session.jsonl.zstd", "session.v3.jsonl.zstd", "session.v4.jsonl.zstd", "session.v4.jsonl.zstd.0a1b2c3d4e5f.tmp", "session.lock"} {
		os.WriteFile(filepath.Join(dir, n), nil, 0o600)
	}
	// The hook's cwd is the session's current one: the lookup falls back
	// to scanning every project.
	if got := findLog(root, "session-x", "/new/cwd"); got != filepath.Join(dir, "session.v4.jsonl.zstd") {
		t.Errorf("findLog = %q", got)
	}
	t.Setenv("DSH_HOME", "/custom/dsh")
	if got := sessionsRoot(""); got != "/custom/dsh/sessions" {
		t.Errorf("sessionsRoot from env = %q", got)
	}
	if got := sessionsRoot("/flag/home"); got != "/flag/home/sessions" {
		t.Errorf("sessionsRoot from payload = %q", got)
	}
	if provider("deepseek-account") != "deepseek" || provider("team-gateway") != "team-gateway" {
		t.Error("provider mapping")
	}
}

func TestChildStopReturnsAtOnce(t *testing.T) {
	home := t.TempDir()
	session(t, home, "subagent-child", -1)
	p := &Parser{wait: 2 * time.Second, poll: 10 * time.Millisecond}
	start := time.Now()
	// The child log has no Stop hook/invoked: without the early skip this
	// would wait for one.
	if turns := collect(t, p, stop(home, "session-child", "/work/demo", time.Now())); len(turns) != 0 {
		t.Errorf("child Stop exported %d turns", len(turns))
	}
	if time.Since(start) > 500*time.Millisecond {
		t.Errorf("a subagent's Stop must not wait")
	}
}

func TestFailedAttempt(t *testing.T) {
	l := &sessionLog{}
	l.addLines([]byte(`{"type":"session","version":4,"id":"session-a","cwd":"/w"}
{"type":"turn/start","seq":0,"time":1000,"data":{"turn":1}}
{"type":"user/message","seq":1,"time":1001,"data":{"content":[{"type":"text","text":"hi"}],"source":{"kind":"user"},"role":"user"}}
{"type":"request/context","seq":2,"time":1002,"data":{"provider":"team-gateway","model":"glm-x"}}
{"type":"assistant/attempt","seq":3,"time":1500,"data":{"turn":1,"step":1,"stream":[{"type":"chunk","time":1499,"chunk":{"type":"finish","reason":{"kind":"error","failure":{"message":"boom","code":"PROVIDER_ERROR"}}}}]}}
{"type":"assistant/attempt","seq":4,"time":1600,"data":{"turn":1,"step":1,"stream":[]}}
{"type":"turn/end","seq":5,"time":1700,"data":{"turn":1,"reason":{"kind":"error","error":{"message":"boom","code":"PROVIDER_ERROR"}}}}
`))
	turns := splitTurns(l.own())
	tr, ok := (&builder{session: "session-a"}).turn(&turns[0], l)
	if !ok || len(tr.Steps) != 2 {
		t.Fatalf("turn %+v", tr)
	}
	c := tr.Steps[0].LLM
	if c.Provider != "team-gateway" || c.RequestModel != "glm-x" || c.FinishReasons[0] != "error" || tr.Steps[1].LLM.FinishReasons[0] != "error" {
		t.Errorf("attempts %+v / %+v", c, tr.Steps[1].LLM)
	}
	if tr.Steps[0].Start != msTime(1002) || tr.Status != model.StatusError || tr.StatusMessage != "boom" {
		t.Errorf("start %v status %s %q", tr.Steps[0].Start.UnixMilli(), tr.Status, tr.StatusMessage)
	}
}
