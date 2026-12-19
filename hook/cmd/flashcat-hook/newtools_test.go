package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/flashcatcloud/flashcat-genai-otel/hook/internal/install"
	"github.com/flashcatcloud/flashcat-genai-otel/hook/internal/model"
	"github.com/flashcatcloud/flashcat-genai-otel/hook/internal/otlp"
)

func installTool(t *testing.T, tool, url string) string {
	t.Helper()
	code, out, errs := exec(t, "", "install", tool, "--endpoint", url+"/v1/traces", "--key", "kid_t:secret", "--app", "coding-test", "--user", "dev@example.com")
	if code != 0 {
		t.Fatalf("install %s exit %d\n%s\n%s", tool, code, out, errs)
	}
	return out
}

// openCodeSnapshot is what the plugin writes at the end of an execution.
func openCodeSnapshot(t *testing.T) []byte {
	t.Helper()
	const t0 = 1797162333000
	pl := map[string]any{
		"hook_event_name": "session.execution.succeeded", "session_id": "ses_p", "cwd": "/repo", "opencode_version": "2.5.1",
		"session": map[string]any{"id": "ses_p", "location": map[string]any{"directory": "/repo"}},
		"messages": []any{
			map[string]any{"id": "msg_u", "type": "user", "time": map[string]any{"created": t0}, "text": "hi"},
			map[string]any{
				"id": "msg_a", "type": "assistant", "model": map[string]any{"id": "deepseek-flash", "providerID": "deepseek"}, "finish": "stop",
				"tokens": map[string]any{"input": 10, "output": 5, "reasoning": 0, "cache": map[string]any{"read": 100, "write": 0}},
				"time":   map[string]any{"created": t0 + 10, "completed": t0 + 500}, "content": []any{map[string]any{"type": "text", "text": "hello"}},
			},
			map[string]any{"id": "msg_i", "type": "idle", "time": map[string]any{"created": t0 + 510}, "outcome": "succeeded"},
		},
	}
	b, err := json.Marshal(pl)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func writeSnapshot(t *testing.T, name string, b []byte) string {
	t.Helper()
	dir := install.OpenCodeInbox()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestEndToEndOpenCode(t *testing.T) {
	home := sandbox(t)
	t.Setenv("OPENCODE_CONFIG_DIR", "")
	c, srv := newCollector(t)
	out := installTool(t, "opencode", srv.URL)
	plugin := filepath.Join(home, ".config", "opencode", "plugins", "flashcat-hook", "server.js")
	if b, err := os.ReadFile(plugin); err != nil || !strings.Contains(string(b), "flashcat-hook hook opencode") {
		t.Fatalf("plugin not written: %v", err)
	}
	if !strings.Contains(out, "OpenCode 插件") || c.requests() != 1 {
		t.Fatalf("install output %q, requests %d", out, c.requests())
	}

	snap := openCodeSnapshot(t)
	file := writeSnapshot(t, "ses_p-evt1.json", snap)
	if code, _, _ := exec(t, "", "hook", "opencode", "--payload", file); code != 0 {
		t.Fatal("hook exit code")
	}
	if c.requests() != 2 || c.names[1] != "invoke_agent opencode" {
		t.Fatalf("turn not sent: %v", c.names)
	}
	root := c.lastSpans()[0]
	if spanAttr(root, "gen_ai.agent.name") != "opencode" || spanAttr(root, "gen_ai.conversation.id") != "ses_p" {
		t.Errorf("root attributes: %v", root.Attributes().AsRaw())
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Errorf("snapshot not deleted: %v", err)
	}
	// The next execution's snapshot without a new turn sends nothing.
	exec(t, "", "hook", "opencode", "--payload", writeSnapshot(t, "ses_p-evt2.json", snap))
	if c.requests() != 2 {
		t.Errorf("unchanged turn re-sent")
	}

	// Without --payload the event is read from stdin.
	exec(t, string(snap), "hook", "opencode")
	if c.requests() != 2 {
		t.Errorf("stdin payload re-sent the turn")
	}

	_, st, _ := exec(t, "", "status", "--json")
	var r statusReport
	if json.Unmarshal([]byte(st), &r) != nil || !r.Tools["opencode"].Registered || r.Tools["opencode"].File != plugin {
		t.Errorf("status: %s", st)
	}
	if code, out, _ := exec(t, "", "uninstall", "opencode"); code != 0 || !strings.Contains(out, "已删除 flashcat-hook 插件") {
		t.Errorf("uninstall: %d %s", code, out)
	}
	if _, err := os.Stat(plugin); !os.IsNotExist(err) {
		t.Errorf("plugin kept: %v", err)
	}
}

func TestOpenCodePayloadOutsideInbox(t *testing.T) {
	home := sandbox(t)
	t.Setenv("OPENCODE_CONFIG_DIR", "")
	c, srv := newCollector(t)
	installTool(t, "opencode", srv.URL)
	other := filepath.Join(home, "notes.json")
	if err := os.WriteFile(other, openCodeSnapshot(t), 0o600); err != nil {
		t.Fatal(err)
	}
	exec(t, "", "hook", "opencode", "--payload", other)
	if _, err := os.Stat(other); err != nil {
		t.Errorf("file outside the inbox was deleted: %v", err)
	}
	if c.requests() != 1 {
		t.Errorf("sent from a file outside the inbox")
	}
}

// openCodeWindow is a snapshot as the plugin writes it after turn last:
// turns from..last, each a prompt, a reply and an idle.
func openCodeWindow(t *testing.T, from, last int) []byte {
	t.Helper()
	const t0 = 1797162333000
	var msgs []any
	for n := from; n <= last; n++ {
		at := int64(t0 + n*1000)
		msgs = append(msgs,
			map[string]any{"id": fmt.Sprintf("msg_u%02d", n), "type": "user", "time": map[string]any{"created": at}, "text": fmt.Sprint("q", n)},
			map[string]any{
				"id": fmt.Sprintf("msg_a%02d", n), "type": "assistant", "model": map[string]any{"id": "deepseek-flash", "providerID": "deepseek"}, "finish": "stop",
				"tokens": map[string]any{"input": 10, "output": 5, "reasoning": 0, "cache": map[string]any{"read": 0, "write": 0}},
				"time":   map[string]any{"created": at + 10, "completed": at + 500}, "content": []any{map[string]any{"type": "text", "text": "ok"}},
			},
			map[string]any{"id": fmt.Sprintf("msg_i%02d", n), "type": "idle", "time": map[string]any{"created": at + 510}, "outcome": "succeeded"},
		)
	}
	b, err := json.Marshal(map[string]any{
		"hook_event_name": "session.execution.succeeded", "session_id": "ses_p", "cwd": "/repo", "opencode_version": "2.5.1",
		"session": map[string]any{"id": "ses_p"}, "messages": msgs,
	})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// While delivery fails, turns slide out of the plugin's 10-turn window; they
// are still sent once it works again, and none twice.
func TestOpenCodeOutageLongerThanTheWindow(t *testing.T) {
	sandbox(t)
	t.Setenv("OPENCODE_CONFIG_DIR", "")
	c, srv := newCollector(t)
	installTool(t, "opencode", srv.URL)
	probe := c.requests() // the connectivity test of install
	hook := func(last int) {
		t.Helper()
		from := max(1, last-9)
		file := writeSnapshot(t, fmt.Sprintf("ses_p-evt%02d.json", last), openCodeWindow(t, from, last))
		if code, _, _ := exec(t, "", "hook", "opencode", "--payload", file); code != 0 {
			t.Fatal("hook exit code")
		}
	}
	hook(1)
	c.status.Store(503)
	for last := 2; last <= 12; last++ {
		hook(last)
	}
	c.status.Store(200)
	hook(13)

	traces := map[string]int{}
	c.mu.Lock()
	for i, td := range c.traces {
		if i < probe || !c.ok[i] {
			continue
		}
		for a := 0; a < td.ResourceSpans().Len(); a++ {
			ss := td.ResourceSpans().At(a).ScopeSpans()
			for b := 0; b < ss.Len(); b++ {
				for k := 0; k < ss.At(b).Spans().Len(); k++ {
					if sp := ss.At(b).Spans().At(k); sp.ParentSpanID().IsEmpty() {
						traces[sp.TraceID().String()]++
					}
				}
			}
		}
	}
	c.mu.Unlock()
	if len(traces) != 13 {
		t.Fatalf("%d turns delivered, want 13", len(traces))
	}
	for id, n := range traces {
		if n != 1 {
			t.Errorf("turn %s delivered %d times", id, n)
		}
	}
}

func TestOpenCodePayloadTooLarge(t *testing.T) {
	sandbox(t)
	t.Setenv("OPENCODE_CONFIG_DIR", "")
	c, srv := newCollector(t)
	installTool(t, "opencode", srv.URL)
	big := append(openCodeSnapshot(t), bytes.Repeat([]byte(" "), maxPayload)...)
	file := writeSnapshot(t, "ses_p-big.json", big)
	exec(t, "", "hook", "opencode", "--payload", file)
	if c.requests() != 1 {
		t.Errorf("sent from a cut snapshot")
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Errorf("snapshot kept: %v", err)
	}
	if b, _ := os.ReadFile(logPath()); !strings.Contains(string(b), "larger than 32 MiB") {
		t.Errorf("log does not say why: %s", b)
	}
}

func TestTraceParentNotUsedForCodeBuddy(t *testing.T) {
	const tp = "00-5267d7cf15a7a6f8e918a35d5e32f745-8e02b9023bbe5c83-01"
	t.Setenv("TRACEPARENT", tp)
	if got := traceParent("claude"); got != tp {
		t.Errorf("claude: TRACEPARENT %q, want the caller's", got)
	}
	if got := traceParent("codebuddy"); got != "" {
		t.Errorf("codebuddy: TRACEPARENT %q, want none", got)
	}
}

func TestEndToEndCodeBuddy(t *testing.T) {
	home := sandbox(t)
	t.Setenv("CODEBUDDY_CONFIG_DIR", filepath.Join(home, ".codebuddy"))
	c, srv := newCollector(t)
	installTool(t, "codebuddy", srv.URL)
	b, _ := os.ReadFile(filepath.Join(home, ".codebuddy", "settings.json"))
	if !strings.Contains(string(b), `"Stop"`) || !strings.Contains(string(b), `"SessionEnd"`) || !strings.Contains(string(b), " hook codebuddy") {
		t.Fatalf("settings.json: %s", b)
	}

	const t0 = 1765000000000
	lines := []map[string]any{
		{"id": "u1", "type": "message", "role": "user", "timestamp": t0, "sessionId": "cb1", "cwd": "/repo",
			"content": []any{map[string]any{"type": "input_text", "text": "hi"}}, "providerData": map[string]any{"startsNewUserRequest": true, "conversationRequestId": "req-1"}},
		{"id": "a1", "type": "message", "role": "assistant", "status": "completed", "timestamp": t0 + 900, "sessionId": "cb1",
			"content":      []any{map[string]any{"type": "output_text", "text": "hello"}},
			"providerData": map[string]any{"messageId": "m1", "model": "glm-5.3", "conversationRequestId": "req-1"},
			"message":      map[string]any{"usage": map[string]any{"input_tokens": 100, "output_tokens": 3}}},
	}
	var sb strings.Builder
	for _, l := range lines {
		j, _ := json.Marshal(l)
		sb.Write(j)
		sb.WriteByte('\n')
	}
	path := filepath.Join(home, ".codebuddy", "projects", "repo", "cb1.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(sb.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	stop, _ := json.Marshal(map[string]any{
		"hook_event_name": "Stop", "session_id": "cb1", "transcript_path": path, "cwd": "/repo",
		"generation_id": "req-1", "version": "2.191.3", "client": "CLI",
	})
	// CodeBuddy gives Stop the context of its own request; SessionEnd gets
	// none. The turn keeps its derived trace id and has no parent either way.
	t.Setenv("TRACEPARENT", "00-5267d7cf15a7a6f8e918a35d5e32f745-8e02b9023bbe5c83-01")
	if code, _, _ := exec(t, string(stop), "hook", "codebuddy"); code != 0 {
		t.Fatal("hook exit code")
	}
	if c.requests() != 2 || c.names[1] != "invoke_agent codebuddy" {
		t.Fatalf("turn not sent: %v", c.names)
	}
	want := otlp.TraceID(string(model.ToolCodeBuddy), "cb1", "req-1")
	var llm bool
	for _, sp := range c.lastSpans() {
		if sp.TraceID() != want {
			t.Errorf("%s: trace %s, want the derived %s", sp.Name(), sp.TraceID(), want)
		}
		if sp.Name() == "invoke_agent codebuddy" && !sp.ParentSpanID().IsEmpty() {
			t.Errorf("root has parent %s", sp.ParentSpanID())
		}
		if spanAttr(sp, "gen_ai.operation.name") == "chat" {
			llm = true
			if spanAttr(sp, "gen_ai.provider.name") != "zhipu" || spanAttr(sp, "gen_ai.request.model") != "glm-5.3" {
				t.Errorf("chat span: %v", sp.Attributes().AsRaw())
			}
		}
	}
	if !llm {
		t.Error("no chat span")
	}
	rs := c.traces[1].ResourceSpans().At(0).Resource().Attributes()
	if v, _ := rs.Get("service.version"); v.AsString() != "2.191.3" {
		t.Errorf("service.version = %q", v.AsString())
	}
	if v, _ := rs.Get("flashcat.tag.coding_tool"); v.AsString() != "codebuddy" {
		t.Errorf("coding_tool = %q", v.AsString())
	}
}
