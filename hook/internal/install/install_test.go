package install

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tidwall/gjson"
)

var now = time.Date(2026, 11, 17, 9, 30, 0, 0, time.UTC)

const bin = "/Users/a/.flashcat/bin/flashcat-hook"

// sandbox points HOME and the tools' config variables at a temp dir.
func sandbox(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))
	t.Setenv("CODEX_HOME", filepath.Join(home, ".codex"))
	t.Setenv("DSH_HOME", "")
	t.Setenv("CODEBUDDY_CONFIG_DIR", "")
	t.Setenv("OPENCODE_CONFIG_DIR", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, ".state"))
	return home
}

// jsonTools are the tools whose hooks live in a JSON configuration file
// (OpenCode gets a plugin file instead).
func jsonTools() []string {
	var out []string
	for _, tool := range Tools {
		if tool != OpenCode {
			out = append(out, tool)
		}
	}
	return out
}

func target(t *testing.T, tool string) Target {
	t.Helper()
	tg, err := TargetFor(tool)
	if err != nil {
		t.Fatal(err)
	}
	return tg
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// rootOf is the object holding a tool's event arrays.
func rootOf(tool string) string {
	if tool == Agy {
		return AgyHookName
	}
	return "hooks"
}

// entryCommand is the command of one event-array entry.
func entryCommand(tool string, e gjson.Result) string {
	if tool == Cursor || tool == Agy {
		return e.Get("command").String()
	}
	return e.Get("hooks.0.command").String()
}

func backups(t *testing.T, file string) []string {
	m, _ := filepath.Glob(file + ".bak-*")
	return m
}

// Existing user configuration, formatted by hand, with user hooks on the
// events we use and on others.
var existing = map[string]string{
	Claude: `{
  "model": "opus",
  "permissions": { "allow": ["Bash(ls:*)"] },
  "hooks": {
    "PreToolUse": [
      { "matcher": "Bash", "hooks": [ { "type": "command", "command": "~/bin/guard.sh" } ] }
    ],
    "Stop": [
      { "hooks": [ { "type": "command", "command": "afplay done.aiff" } ] },
      { "matcher": "", "hooks": [ { "type": "command", "command": "other-hook hook claude" } ] }
    ]
  },
  "env": { "A": "1" }
}
`,
	Codex: `{
  "hooks": {
    "Stop": [
      {
        "hooks": [
          {
            "type": "command",
            "command": "notify-send codex"
          }
        ]
      }
    ]
  }
}`,
	CodeBuddy: `{
  "model": "glm-5.3",
  "hooks": {
    "PreToolUse": [
      { "matcher": "Bash", "hooks": [ { "type": "command", "command": "~/bin/guard.sh" } ] }
    ],
    "Stop": [ { "hooks": [ { "type": "command", "command": "afplay done.aiff" } ] } ]
  }
}
`,
	Cursor: `{
  "version": 1,
  "hooks": {
    "stop": [ { "command": "./audit.sh" } ],
    "afterFileEdit": [ { "command": "prettier --write" } ]
  }
}
`,
	Agy: `{
  "cc-history": {
    "Stop": [
      {
        "type": "command",
        "command": "bash ~/cc-history/save.sh",
        "timeout": 10
      }
    ]
  },
  "flashcat": {
    "enabled": true
  }
}
`,
	Dsh: `{
  "hooks": {
    "PreToolUse": [
      { "matcher": "bash", "hooks": [ { "type": "command", "command": "~/bin/guard.sh" } ] }
    ],
    "Stop": [
      { "hooks": [ { "type": "command", "command": "say done" } ] }
    ]
  }
}
`,
}

func TestInstallMissingFile(t *testing.T) {
	for _, tool := range jsonTools() {
		t.Run(tool, func(t *testing.T) {
			sandbox(t)
			tg := target(t, tool)
			res, err := Install(tg, Command(bin, tool), now)
			if err != nil {
				t.Fatal(err)
			}
			if res.Action != Created || res.Backup != "" {
				t.Fatalf("result %+v", res)
			}
			b := readFile(t, tg.File)
			if !gjson.Valid(b) {
				t.Fatalf("invalid JSON: %s", b)
			}
			for _, ev := range tg.Events {
				arr := gjson.Get(b, rootOf(tool)+"."+ev).Array()
				if len(arr) != 1 {
					t.Fatalf("%s: %d entries", ev, len(arr))
				}
				cmd := entryCommand(tool, arr[0])
				switch tool {
				case Cursor:
				case Agy:
					if arr[0].Get("type").String() != "command" || arr[0].Get("timeout").Int() != agyTimeout {
						t.Errorf("%s: entry %s", ev, arr[0].Raw)
					}
				default:
					if arr[0].Get("hooks.0.type").String() != "command" {
						t.Errorf("%s: type not command", ev)
					}
					if timeout := arr[0].Get("hooks.0.timeout"); (tool == Dsh) != timeout.Exists() || (tool == Dsh && timeout.Int() != dshTimeout) {
						t.Errorf("%s: timeout %s", ev, timeout.Raw)
					}
				}
				if cmd != bin+" hook "+tool {
					t.Errorf("%s: command %q", ev, cmd)
				}
			}
			if tool == Cursor && gjson.Get(b, "version").Int() != 1 {
				t.Error("cursor file without version 1")
			}
			if n := len(gjson.Get(b, rootOf(tool)).Map()); n != len(tg.Events) {
				t.Errorf("events = %d, want %d", n, len(tg.Events))
			}
			evs, _ := Registered(tg)
			if len(evs) != len(tg.Events) {
				t.Errorf("registered %v", evs)
			}
		})
	}
}

func TestInstallPreservesExistingAndUninstallRestores(t *testing.T) {
	for _, tool := range jsonTools() {
		t.Run(tool, func(t *testing.T) {
			sandbox(t)
			tg := target(t, tool)
			orig := existing[tool]
			writeFile(t, tg.File, orig)
			before := map[string][]string{}
			for _, ev := range tg.Events {
				for _, e := range gjson.Get(orig, rootOf(tool)+"."+ev).Array() {
					before[ev] = append(before[ev], e.Raw)
				}
			}

			res, err := Install(tg, Command(bin, tool), now)
			if err != nil {
				t.Fatal(err)
			}
			if res.Action != Updated {
				t.Fatalf("action %s", res.Action)
			}
			if bk := backups(t, tg.File); len(bk) != 1 || readFile(t, bk[0]) != orig || !strings.HasSuffix(bk[0], ".bak-20261117093000") {
				t.Fatalf("backup %v", bk)
			}
			b := readFile(t, tg.File)
			if !gjson.Valid(b) {
				t.Fatalf("invalid JSON after install:\n%s", b)
			}
			// Untouched parts are byte-identical, in order.
			for _, key := range []string{"model", "permissions", "env", "hooks.PreToolUse", "hooks.afterFileEdit", "version", "cc-history", "flashcat.enabled"} {
				if a, z := gjson.Get(orig, key).Raw, gjson.Get(b, key).Raw; a != z {
					t.Errorf("%s changed: %q -> %q", key, a, z)
				}
			}
			for _, ev := range tg.Events {
				arr := gjson.Get(b, rootOf(tool)+"."+ev).Array()
				if len(arr) != len(before[ev])+1 {
					t.Fatalf("%s: %d entries, want %d", ev, len(arr), len(before[ev])+1)
				}
				for i, raw := range before[ev] {
					if arr[i].Raw != raw {
						t.Errorf("%s[%d] changed: %q -> %q", ev, i, raw, arr[i].Raw)
					}
				}
				last := arr[len(arr)-1]
				cmd := entryCommand(tool, last)
				if cmd != bin+" hook "+tool {
					t.Errorf("%s: our entry is not last: %s", ev, last.Raw)
				}
			}
			if !strings.HasSuffix(b, "}\n") && strings.HasSuffix(orig, "\n") {
				t.Error("trailing newline lost")
			}

			// Idempotent: no change, no new backup.
			res2, err := Install(tg, Command(bin, tool), now.Add(time.Second))
			if err != nil || res2.Action != Unchanged || readFile(t, tg.File) != b || len(backups(t, tg.File)) != 1 {
				t.Fatalf("re-install: %+v %v", res2, err)
			}

			// Uninstall restores the original bytes (our entries were last).
			res3, err := Uninstall(tg, now.Add(2*time.Second))
			if err != nil || res3.Action != Updated {
				t.Fatalf("uninstall: %+v %v", res3, err)
			}
			if got := readFile(t, tg.File); got != orig {
				t.Fatalf("uninstall did not restore the original:\n--- got\n%s\n--- want\n%s", got, orig)
			}
			if evs, _ := Registered(tg); len(evs) != 0 {
				t.Errorf("still registered: %v", evs)
			}
			res4, _ := Uninstall(tg, now.Add(3*time.Second))
			if res4.Action != Unchanged {
				t.Error("second uninstall changed the file")
			}
		})
	}
}

func TestUninstallRestoresFileWithoutHooksKey(t *testing.T) {
	sandbox(t)
	tg := target(t, Claude)
	orig := "{\n  \"model\": \"opus\"\n}\n"
	writeFile(t, tg.File, orig)
	if _, err := Install(tg, Command(bin, Claude), now); err != nil {
		t.Fatal(err)
	}
	if _, err := Uninstall(tg, now); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, tg.File); got != orig {
		t.Fatalf("got %q, want %q", got, orig)
	}
}

func TestUninstallKeepsUserHooksInSharedGroup(t *testing.T) {
	sandbox(t)
	tg := target(t, Claude)
	cmd := Command(bin, Claude)
	writeFile(t, tg.File, `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"echo a"},{"type":"command","command":"`+cmd+`"}]}],"SessionEnd":[{"hooks":[{"type":"command","command":"`+cmd+`"}]}]}}`)
	if _, err := Uninstall(tg, now); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, tg.File); got != `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"echo a"}]}]}}` {
		t.Fatalf("got %s", got)
	}
}

func TestUninstallOnlyOwnTool(t *testing.T) {
	sandbox(t)
	tg := target(t, Claude)
	// Claude Code settings that also carry a codex entry by mistake: only the
	// claude entry is ours to remove.
	writeFile(t, tg.File, `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"/x/flashcat-hook hook codex"}]},{"hooks":[{"type":"command","command":"/x/flashcat-hook hook claude"}]}]}}`)
	if _, err := Uninstall(tg, now); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, tg.File); got != `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"/x/flashcat-hook hook codex"}]}]}}` {
		t.Fatalf("got %s", got)
	}
}

func TestInstallUpdatesMovedBinaryInPlace(t *testing.T) {
	sandbox(t)
	tg := target(t, Codex)
	writeFile(t, tg.File, `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"/old/flashcat-hook hook codex"}]},{"hooks":[{"type":"command","command":"echo after"}]}]}}`)
	res, err := Install(tg, Command(bin, Codex), now)
	if err != nil || res.Action != Updated {
		t.Fatalf("%+v %v", res, err)
	}
	b := readFile(t, tg.File)
	arr := gjson.Get(b, "hooks.Stop").Array()
	if len(arr) != 2 || arr[0].Get("hooks.0.command").String() != bin+" hook codex" || arr[1].Get("hooks.0.command").String() != "echo after" {
		t.Fatalf("got %s", b)
	}
}

// An entry an earlier version added to subagentStart (a blocking permission
// hook) is removed on reinstall and on uninstall; other subagentStart
// entries stay.
func TestCursorLegacySubagentStart(t *testing.T) {
	sandbox(t)
	tg := target(t, Cursor)
	cmd := Command(bin, Cursor)
	legacy := `{"version":1,"hooks":{"subagentStart":[{"command":"./gate.sh"},{"command":"` + cmd + `"}],"stop":[{"command":"` + cmd + `"}]}}`
	writeFile(t, tg.File, legacy)
	if _, err := Install(tg, cmd, now); err != nil {
		t.Fatal(err)
	}
	b := readFile(t, tg.File)
	if arr := gjson.Get(b, "hooks.subagentStart").Array(); len(arr) != 1 || arr[0].Get("command").String() != "./gate.sh" {
		t.Fatalf("legacy entry kept on install: %s", b)
	}
	if evs, _ := Registered(tg); len(evs) != len(CursorEvents) {
		t.Fatalf("registered %v", evs)
	}

	writeFile(t, tg.File, `{"version":1,"hooks":{"subagentStart":[{"command":"`+cmd+`"}]}}`)
	if _, err := Uninstall(tg, now); err != nil {
		t.Fatal(err)
	}
	if b := readFile(t, tg.File); strings.Contains(b, "flashcat-hook") || gjson.Get(b, "hooks").Exists() {
		t.Fatalf("legacy entry kept on uninstall: %s", b)
	}
}

func TestCursorAddsVersionToExistingFile(t *testing.T) {
	sandbox(t)
	tg := target(t, Cursor)
	writeFile(t, tg.File, `{"hooks":{}}`)
	if _, err := Install(tg, Command(bin, Cursor), now); err != nil {
		t.Fatal(err)
	}
	b := readFile(t, tg.File)
	if gjson.Get(b, "version").Int() != 1 || len(gjson.Get(b, "hooks").Map()) != len(CursorEvents) {
		t.Fatalf("got %s", b)
	}
}

func TestInvalidJSONUntouched(t *testing.T) {
	sandbox(t)
	tg := target(t, Claude)
	writeFile(t, tg.File, `{"hooks": {`)
	if _, err := Install(tg, Command(bin, Claude), now); err == nil {
		t.Fatal("want error")
	}
	if readFile(t, tg.File) != `{"hooks": {` || len(backups(t, tg.File)) != 0 {
		t.Fatal("invalid file was modified")
	}
	writeFile(t, tg.File, `{"hooks": []}`)
	if _, err := Install(tg, Command(bin, Claude), now); err == nil {
		t.Fatal("want error for non-object hooks")
	}
}

func TestSymlinkKept(t *testing.T) {
	home := sandbox(t)
	tg := target(t, Claude)
	real := filepath.Join(home, "dotfiles", "settings.json")
	writeFile(t, real, `{"model":"opus"}`)
	if err := os.MkdirAll(filepath.Dir(tg.File), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, tg.File); err != nil {
		t.Fatal(err)
	}
	if _, err := Install(tg, Command(bin, Claude), now); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(tg.File); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatal("symlink replaced by a regular file")
	}
	if !strings.Contains(readFile(t, real), "flashcat-hook hook claude") {
		t.Fatal("link target not updated")
	}
}

func TestCommandAndIsOurs(t *testing.T) {
	if got := Command("/Users/a b/.flashcat/bin/flashcat-hook", "claude"); got != `"/Users/a b/.flashcat/bin/flashcat-hook" hook claude` {
		t.Errorf("quoted command %s", got)
	}
	if got := Command(bin, "codex"); got != bin+" hook codex" {
		t.Errorf("command %s", got)
	}
	yes := []string{
		bin + " hook claude",
		`"/Users/a b/.flashcat/bin/flashcat-hook" hook claude`,
		`C:\Users\a\.flashcat\bin\flashcat-hook.exe hook claude`,
		`"C:\Program Files\flashcat-hook.exe" hook claude`,
		"flashcat-hook hook claude --debug",
	}
	for _, c := range yes {
		if !IsOurs(c, "claude") {
			t.Errorf("IsOurs(%q) = false", c)
		}
	}
	no := []string{"flashcat-hook hook codex", "other-hook hook claude", "flashcat-hook hook claudex", "echo flashcat-hook", ""}
	for _, c := range no {
		if IsOurs(c, "claude") {
			t.Errorf("IsOurs(%q) = true", c)
		}
	}
}

func TestTargets(t *testing.T) {
	home := sandbox(t)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CODEX_HOME", "")
	if tg := target(t, Claude); tg.File != filepath.Join(home, ".claude", "settings.json") || strings.Join(tg.Events, ",") != "Stop,SessionEnd" {
		t.Errorf("claude target %+v", tg)
	}
	if tg := target(t, Codex); tg.File != filepath.Join(home, ".codex", "hooks.json") || strings.Join(tg.Events, ",") != "Stop" {
		t.Errorf("codex target %+v", tg)
	}
	if tg := target(t, Cursor); tg.File != filepath.Join(home, ".cursor", "hooks.json") ||
		strings.Join(tg.Events, ",") != "beforeSubmitPrompt,afterAgentResponse,postToolUse,postToolUseFailure,subagentStop,stop,sessionEnd" {
		t.Errorf("cursor target %+v", tg)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", "/custom/claude")
	if tg := target(t, Claude); tg.File != filepath.Join("/custom/claude", "settings.json") {
		t.Errorf("CLAUDE_CONFIG_DIR ignored: %s", tg.File)
	}
	if _, err := TargetFor("vim"); err == nil {
		t.Error("unknown tool accepted")
	}
}

func TestAgyNamedHook(t *testing.T) {
	home := sandbox(t)
	tg := target(t, Agy)
	if tg.File != filepath.Join(home, ".gemini", "config", "hooks.json") || strings.Join(tg.Events, ",") != "Stop" {
		t.Fatalf("target %+v", tg)
	}
	writeFile(t, tg.File, existing[Agy])
	old := Command("/old/place/flashcat-hook", Agy)
	if _, err := Install(tg, old, now); err != nil {
		t.Fatal(err)
	}
	// Reinstalling from another path updates our entry in place.
	if _, err := Install(tg, Command(bin, Agy), now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	b := readFile(t, tg.File)
	arr := gjson.Get(b, "flashcat.Stop").Array()
	if len(arr) != 1 || arr[0].Get("command").String() != bin+" hook agy" || arr[0].Get("timeout").Int() != agyTimeout {
		t.Fatalf("flashcat.Stop = %s", gjson.Get(b, "flashcat.Stop").Raw)
	}
	if gjson.Get(b, "cc-history").Raw != gjson.Get(existing[Agy], "cc-history").Raw {
		t.Error("other named hook changed")
	}
	// Our command under another hook name is not ours to manage.
	if IsOurs("bash ~/cc-history/save.sh", Agy) || !IsOurs(bin+" hook agy", Agy) || IsOurs(bin+" hook agyx", Agy) {
		t.Error("IsOurs")
	}

	if _, err := Uninstall(tg, now.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	b = readFile(t, tg.File)
	if gjson.Get(b, "flashcat.Stop").Exists() || !gjson.Get(b, "flashcat.enabled").Bool() || !gjson.Get(b, "cc-history.Stop").Exists() {
		t.Errorf("after uninstall: %s", b)
	}

	// Only our entries: uninstall drops the whole named hook.
	writeFile(t, tg.File, "{}\n")
	if _, err := Install(tg, Command(bin, Agy), now.Add(3*time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := Uninstall(tg, now.Add(4*time.Second)); err != nil {
		t.Fatal(err)
	}
	if b := strings.TrimSpace(readFile(t, tg.File)); b != "{}" {
		t.Errorf("after uninstall: %s", b)
	}

	writeFile(t, tg.File, `{"flashcat": "x"}`)
	if _, err := Install(tg, Command(bin, Agy), now.Add(5*time.Second)); err == nil || !strings.Contains(err.Error(), `"flashcat" is not an object`) {
		t.Errorf("non-object flashcat: %v", err)
	}
}

func TestDshTarget(t *testing.T) {
	home := sandbox(t)
	tg := target(t, Dsh)
	if tg.File != filepath.Join(home, ".dsh", "hooks.json") || strings.Join(tg.Events, ",") != "Stop" || tg.Command(bin) != bin+" hook dsh" {
		t.Fatalf("default target %+v, command %q", tg, tg.Command(bin))
	}
	// dsh strips DSH_* from hook environments: a custom DSH_HOME is passed
	// on the command line.
	custom := filepath.Join(home, "dsh home")
	t.Setenv("DSH_HOME", custom)
	tg = target(t, Dsh)
	want := bin + ` hook dsh --dsh-home "` + custom + `"`
	if tg.File != filepath.Join(custom, "hooks.json") || tg.Command(bin) != want {
		t.Fatalf("custom target %s, command %q", tg.File, tg.Command(bin))
	}
	if !IsOurs(want, Dsh) {
		t.Error("IsOurs with --dsh-home")
	}
	if _, err := Install(tg, tg.Command(bin), now); err != nil {
		t.Fatal(err)
	}
	b := readFile(t, tg.File)
	if got := gjson.Get(b, "hooks.Stop.0.hooks.0"); got.Get("command").String() != want || got.Get("timeout").Int() != dshTimeout {
		t.Errorf("entry %s", got.Raw)
	}
	evs, _ := Registered(tg)
	if strings.Join(evs, ",") != "Stop" {
		t.Errorf("registered %v", evs)
	}
}

func TestCodeBuddyTarget(t *testing.T) {
	home := sandbox(t)
	if tg := target(t, CodeBuddy); tg.File != filepath.Join(home, ".codebuddy", "settings.json") || strings.Join(tg.Events, ",") != "Stop,SessionEnd" {
		t.Errorf("target %+v", tg)
	}
	t.Setenv("CODEBUDDY_CONFIG_DIR", filepath.Join(home, "cb"))
	if tg := target(t, CodeBuddy); tg.File != filepath.Join(home, "cb", "settings.json") {
		t.Errorf("CODEBUDDY_CONFIG_DIR ignored: %s", tg.File)
	}
}

func TestOpenCodePlugin(t *testing.T) {
	home := sandbox(t)
	tg := target(t, OpenCode)
	want := filepath.Join(home, ".config", "opencode", "plugins", "flashcat-hook", "server.js")
	if tg.File != want {
		t.Fatalf("file %s, want %s", tg.File, want)
	}
	if evs, err := Registered(tg); err != nil || len(evs) != 0 {
		t.Fatalf("registered before install: %v %v", evs, err)
	}
	cmd := Command(bin, OpenCode)
	res, err := Install(tg, cmd, now)
	if err != nil || res.Action != Created || res.Backup != "" {
		t.Fatalf("install %+v %v", res, err)
	}
	src := readFile(t, tg.File)
	inbox := filepath.Join(home, ".state", "flashcat-hook", "opencode-inbox")
	for _, s := range []string{
		"// Runs: " + bin + " hook opencode",
		`const BIN = "` + bin + `"`,
		`const INBOX = "` + inbox + `"`,
		`spawn(BIN, ["hook", "opencode", "--payload", file]`,
		"export default {",
	} {
		if !strings.Contains(src, s) {
			t.Errorf("plugin lacks %q", s)
		}
	}
	if strings.Contains(src, "@BIN@") || strings.Contains(src, "@INBOX@") || strings.Contains(src, "@COMMAND@") {
		t.Error("placeholders left in the plugin")
	}
	if evs, _ := Registered(tg); strings.Join(evs, ",") != strings.Join(OpenCodeEvents, ",") {
		t.Errorf("registered %v", evs)
	}
	if res, _ := Install(tg, cmd, now); res.Action != Unchanged {
		t.Errorf("reinstall action %s", res.Action)
	}
	// A new binary path rewrites the plugin in place, without a backup.
	if res, err := Install(tg, Command("/opt/flashcat hook/flashcat-hook", OpenCode), now); err != nil || res.Action != Updated || res.Backup != "" {
		t.Fatalf("update %+v %v", res, err)
	}
	if src := readFile(t, tg.File); !strings.Contains(src, `const BIN = "/opt/flashcat hook/flashcat-hook"`) {
		t.Errorf("quoted path not unquoted: %s", src[:300])
	}
	if res, err := Uninstall(tg, now); err != nil || res.Action != Removed {
		t.Fatalf("uninstall %+v %v", res, err)
	}
	if _, err := os.Stat(filepath.Dir(tg.File)); !os.IsNotExist(err) {
		t.Errorf("plugin directory kept: %v", err)
	}
	if res, _ := Uninstall(tg, now); res.Action != Unchanged {
		t.Errorf("second uninstall %s", res.Action)
	}

	// Someone else's file at our path is left alone.
	writeFile(t, tg.File, "export default { id: 'mine', setup() {} }\n")
	if _, err := Install(tg, cmd, now); err == nil {
		t.Error("overwrote a foreign plugin")
	}
	if res, _ := Uninstall(tg, now); res.Action != Unchanged || readFile(t, tg.File) == "" {
		t.Error("removed a foreign plugin")
	}

	t.Setenv("OPENCODE_CONFIG_DIR", filepath.Join(home, "oc"))
	if tg := target(t, OpenCode); tg.File != filepath.Join(home, "oc", "plugins", "flashcat-hook", "server.js") {
		t.Errorf("OPENCODE_CONFIG_DIR ignored: %s", tg.File)
	}
}
