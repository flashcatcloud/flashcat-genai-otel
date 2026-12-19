package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/tidwall/sjson"

	"github.com/flashcatcloud/flashcat-genai-otel/hook/internal/config"
	"github.com/flashcatcloud/flashcat-genai-otel/hook/internal/model"
	"github.com/flashcatcloud/flashcat-genai-otel/hook/internal/opencode"
	"github.com/flashcatcloud/flashcat-genai-otel/hook/internal/otlp"
	"github.com/flashcatcloud/flashcat-genai-otel/hook/internal/state"
)

// maxPayload bounds what is read from stdin.
const maxPayload = 32 << 20

// hookPayload holds the common fields of the tools' hook events.
type hookPayload struct {
	Event          string   `json:"hook_event_name"`
	SessionID      string   `json:"session_id"`
	ConversationID string   `json:"conversation_id"`
	TranscriptPath string   `json:"transcript_path"`
	Cwd            string   `json:"cwd"`
	WorkspaceRoots []string `json:"workspace_roots"`
	CursorVersion  *string  `json:"cursor_version"`
	// ParentAgentID is set by Cursor on a subagent's events (and on
	// subagentStart/subagentStop): the parent conversation id.
	ParentAgentID string `json:"parent_agent_id"`
	// Antigravity sends camelCase (protojson) keys.
	AgyEvent          string `json:"hookEventName"`
	AgyConversationID string `json:"conversationId"`
	AgyTranscriptPath string `json:"transcriptPath"`
}

// normalize fills the common fields from Antigravity's camelCase keys.
func (pl *hookPayload) normalize() {
	if pl.Event == "" {
		pl.Event = pl.AgyEvent
	}
	if pl.ConversationID == "" {
		pl.ConversationID = pl.AgyConversationID
	}
	if pl.TranscriptPath == "" {
		pl.TranscriptPath = pl.AgyTranscriptPath
	}
}

// replyFirst lists the tools that read a JSON reply on stdout: it is
// written before anything else, so a slow or failing hook cannot block or
// break them. Antigravity parses hook stdout strictly and logs an error for
// anything that is not a JSON object.
var replyFirst = map[string]bool{"cursor": true, "agy": true}

// cursorDraftPrefix marks the placeholder conversation Cursor reports before
// the first prompt of a new chat; nothing in it belongs to a turn.
const cursorDraftPrefix = "draft-"

// cursorConversation is the conversation a Cursor event belongs to: the
// parent's for a subagent's events, so they share the parent's state and
// spans carry the parent conversation id (CONTRACT §5.3).
func cursorConversation(pl hookPayload) string {
	switch {
	case pl.ParentAgentID != "":
		return pl.ParentAgentID
	case pl.SessionID != "":
		return pl.SessionID
	}
	return pl.ConversationID
}

// cursorReply is what Cursor must read on stdout before anything else
// (CONTRACT §3.3); invalid output would block the action.
func cursorReply(event string) string {
	switch event {
	case "beforeSubmitPrompt":
		return `{"continue":true}`
	case "subagentStart":
		return `{"permission":"allow"}`
	}
	return `{}`
}

// cmdHook handles `hook <tool>`. It always returns 0: errors only go to the
// log, so a broken hook never blocks the coding tool.
func cmdHook(args []string, stdin io.Reader, stdout io.Writer) (code int) {
	tool := ""
	if len(args) > 0 {
		tool = args[0]
	}
	var (
		pl      hookPayload
		lg      *hookLog
		replied bool
		turns   int
		note    string
		err     error
	)
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
		if replyFirst[tool] && !replied {
			fmt.Fprint(stdout, "{}")
		}
		if lg == nil {
			lg = newHookLog()
		}
		lg.summary(tool, pl.Event, turns, note, err)
		code = 0
	}()

	raw, rerr := readPayload(tool, args, stdin)
	if tool == "dsh" {
		raw = withDshHome(raw, args[1:])
		useSandboxStateDir()
	}
	plErr := json.Unmarshal(raw, &pl)
	if rerr != nil {
		plErr = rerr
	}
	pl.normalize()
	if replyFirst[tool] {
		// Reply first, before config or anything else (CONTRACT §3.3).
		reply := "{}"
		if tool == "cursor" {
			reply = cursorReply(pl.Event)
		}
		fmt.Fprint(stdout, reply)
		if f, ok := stdout.(*os.File); ok {
			_ = f.Sync()
		}
		replied = true
	}
	lg = newHookLog()

	if plErr != nil {
		err = fmt.Errorf("invalid payload: %w", plErr)
		return 0
	}
	newParser, ok := parsers[tool]
	if !ok {
		err = fmt.Errorf("unsupported tool %q", tool)
		return 0
	}
	if tool != "cursor" && pl.CursorVersion != nil {
		note = "cursor payload ignored"
		return 0
	}
	if tool == "cursor" && (strings.HasPrefix(cursorConversation(pl), cursorDraftPrefix) ||
		strings.HasPrefix(pl.ConversationID, cursorDraftPrefix)) {
		note = "draft conversation ignored"
		return 0
	}
	cfg, cerr := config.Load()
	if cerr != nil {
		err = cerr
		return 0
	}
	if !cfg.Enabled {
		note = "disabled"
		return 0
	}
	if !cfg.Configured() {
		err = errors.New("not configured: run flashcat-hook install")
		return 0
	}
	out := handleEvent(context.Background(), tool, newParser(), pl, raw, cfg, eventOpts{})
	turns, err = out.turns, out.err
	if out.sendErr == nil {
		// Delivery works (or there was nothing to send): replay events that
		// failed earlier, in any session.
		note = retryPending(cfg, state.Store{Dir: config.StateDir()}, time.Now())
	}
	return 0
}

// eventOpts distinguishes a live hook event from a replayed pending one.
type eventOpts struct {
	now         time.Time      // receive time; zero = now
	lockTimeout time.Duration  // zero = state.DefaultLockTimeout
	replay      *state.Pending // set when replaying a pending entry
}

// outcome is what handling one event did.
type outcome struct {
	turns    int
	sendErr  error // delivery was attempted and failed
	lockBusy bool  // another process holds the session; nothing was done
	err      error // anything that went wrong, for the log
}

// traceParent is the caller's trace context for the roots of the turns sent.
// CodeBuddy gives the Stop hook the context of its own request, whose spans
// never reach Flashcat, and gives SessionEnd none: a turn re-sent on
// SessionEnd would land in another trace, and every root would hang under a
// parent that never arrives. CodeBuddy turns keep their derived trace ids.
func traceParent(tool string) string {
	if tool == "codebuddy" {
		return ""
	}
	return os.Getenv("TRACEPARENT")
}

func handleEvent(ctx context.Context, tool string, p model.Parser, pl hookPayload, raw []byte, cfg config.Config, o eventOpts) outcome {
	now := o.now
	if now.IsZero() {
		now = time.Now()
	}
	pl.normalize() // replayed pending payloads come here undecoded
	ev := model.HookEvent{
		Tool:           toolOf(tool),
		Name:           pl.Event,
		SessionID:      pl.SessionID,
		TranscriptPath: expandHome(pl.TranscriptPath),
		Cwd:            pl.Cwd,
		Raw:            raw,
		Now:            now,
	}
	if ev.SessionID == "" {
		ev.SessionID = pl.ConversationID
	}
	if tool == "cursor" {
		ev.SessionID = cursorConversation(pl)
	}
	if ev.Cwd == "" && len(pl.WorkspaceRoots) > 0 {
		ev.Cwd = pl.WorkspaceRoots[0]
	}
	ev.Final = ((tool == "claude" || tool == "codebuddy") && pl.Event == "SessionEnd") || (tool == "cursor" && pl.Event == "sessionEnd")

	key := ev.SessionID
	if key == "" {
		key = ev.TranscriptPath
	}
	if key == "" {
		return outcome{err: errors.New("payload has neither session id nor transcript_path")}
	}
	store := state.Store{Dir: config.StateDir(), LockTimeout: o.lockTimeout}
	sess, err := store.Acquire(tool, key)
	if err != nil {
		return outcome{lockBusy: true, err: err}
	}
	defer sess.Close()

	// An OpenCode snapshot holds only the last turns, and the session keeps a
	// single pending entry: while delivery fails, each new snapshot takes in
	// the pending one, so turns that slid out of the window are still sent
	// once delivery works again. The state did not advance meanwhile, so the
	// turns sent before the failure are not sent twice.
	if tool == "opencode" && o.replay == nil {
		if old, _ := store.LoadPending(tool, key); old != nil {
			raw = opencode.MergeSnapshots(old.Payload, raw, maxPayload)
			ev.Raw = raw
		}
	}

	res, err := p.Collect(ev, sess.Prev())
	if err != nil {
		err = fmt.Errorf("collect: %w", err)
		if o.replay != nil {
			bumpPending(store, *o.replay)
		}
		return outcome{err: err}
	}
	var sendErr error
	if len(res.Turns) > 0 {
		id := &config.Identity{ConfigUser: cfg.User}
		resolveTurns(res.Turns, id)
		td := otlp.Build(res.Turns, resourceInfo(cfg.App), otlp.Options{
			Content:     cfg.ContentLevel(),
			TraceParent: traceParent(tool),
		})
		sendErr = newSender(cfg).Send(ctx, td)
		label := pl.Event
		if o.replay != nil {
			label += " (retry)"
		}
		rec := exportRecord{Time: time.Now().UTC(), Tool: tool, Event: label, Turns: len(res.Turns), Spans: td.SpanCount(), OK: sendErr == nil}
		if sendErr != nil {
			rec.Error = sendErr.Error()
		}
		saveExportRecord(rec)
	}
	out := outcome{turns: len(res.Turns), sendErr: sendErr}
	if err := sess.Apply(res, sendErr); err != nil {
		out.err = fmt.Errorf("save state: %w", err)
	}

	// The DeepSeek Harness parser keeps no state: a later Stop sends only its
	// own turn, so a failed Stop keeps its own pending entry (replayed by its
	// receive time) instead of the session's single one.
	pendKey := key
	switch {
	case o.replay != nil:
		pendKey = o.replay.Key
	case tool == "dsh":
		pendKey = fmt.Sprintf("%s@%d", key, now.UnixMilli())
	}

	// Pending entries change under the session lock, so a concurrent replay
	// of the same session cannot interleave.
	switch {
	case sendErr != nil && o.replay != nil:
		bumpPending(store, *o.replay)
	case sendErr != nil:
		pe := state.Pending{Tool: tool, Key: pendKey, Received: now, Attempts: 1, Payload: raw}
		if old, _ := store.LoadPending(tool, pendKey); old != nil {
			pe.Attempts = old.Attempts + 1
		}
		if err := store.SavePending(pe); err != nil {
			out.err = errors.Join(out.err, fmt.Errorf("save pending: %w", err))
		}
	case o.replay != nil || len(res.Turns) > 0:
		// Delivered, or a replay that has nothing left to send (a later event
		// of the session already delivered it).
		if err := store.RemovePending(tool, pendKey); err != nil {
			out.err = errors.Join(out.err, fmt.Errorf("remove pending: %w", err))
		}
	}
	if sendErr != nil {
		out.err = errors.Join(fmt.Errorf("send: %w", sendErr), out.err)
	}
	return out
}

// withDshHome adds the --dsh-home argument of `hook dsh` to the payload as
// dsh_home: dsh strips DSH_* variables from hook environments, so a
// non-default DSH_HOME reaches the parser this way, and pending replays of
// the payload keep it.
func withDshHome(raw []byte, args []string) []byte {
	home := ""
	for i, a := range args {
		switch {
		case a == "--dsh-home" && i+1 < len(args):
			home = args[i+1]
		case strings.HasPrefix(a, "--dsh-home="):
			home = strings.TrimPrefix(a, "--dsh-home=")
		}
	}
	if home == "" || !json.Valid(raw) {
		return raw
	}
	if out, err := sjson.SetBytes(raw, "dsh_home", expandHome(home)); err == nil {
		return out
	}
	return raw
}

// sandboxStateHome is the XDG_STATE_HOME used when the state directory is
// not writable: DeepSeek Harness runs hooks in its workspace-write sandbox,
// which only allows writes under the workspace and the temp directories.
func sandboxStateHome() string {
	return filepath.Join(os.TempDir(), fmt.Sprintf("flashcat-hook-%d", os.Getuid()))
}

// useSandboxStateDir moves state, locks, pending events and hook.log to
// the temp directory when the state directory cannot be written. The temp
// directory can be shared (/tmp on Linux), where another user could create
// ours first and plant symlinks in it, so it is used only when private.
func useSandboxStateDir() {
	if runtime.GOOS == "windows" || writableDir(config.StateDir()) {
		return
	}
	home := sandboxStateHome()
	if err := os.MkdirAll(home, 0o700); err != nil || !privateDir(home) {
		return
	}
	_ = os.Setenv("XDG_STATE_HOME", home)
}

// sandboxStateDir returns the state directory a sandboxed hook used, ""
// when there is none.
func sandboxStateDir() string {
	d := filepath.Join(sandboxStateHome(), "flashcat-hook")
	if fi, err := os.Stat(d); err == nil && fi.IsDir() && d != config.StateDir() && privateDir(sandboxStateHome()) {
		return d
	}
	return ""
}

func writableDir(dir string) bool {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return false
	}
	f, err := os.CreateTemp(dir, ".probe-*")
	if err != nil {
		return false
	}
	f.Close()
	_ = os.Remove(f.Name())
	return true
}

// expandHome turns a leading "~/" into the home directory.
func expandHome(p string) string {
	if strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		if h, err := os.UserHomeDir(); err == nil {
			return filepath.Join(h, p[2:])
		}
	}
	return p
}

// opencodeInboxDir is the directory name of the OpenCode plugin's snapshots
// (install.OpenCodeInbox); --payload only reads and deletes files in one.
const opencodeInboxDir = "opencode-inbox"

// inboxMaxAge is how long a snapshot no hook run picked up is kept.
const inboxMaxAge = 24 * time.Hour

// readPayload reads the hook event from stdin, or for OpenCode from the
// snapshot the plugin wrote (`hook opencode --payload <file>`): a file
// survives the plugin's process exiting, which a pipe would not. The file is
// deleted after reading, and old leftovers next to it are cleaned up.
func readPayload(tool string, args []string, stdin io.Reader) ([]byte, error) {
	file := ""
	for i := 1; i+1 < len(args); i++ {
		if args[i] == "--payload" {
			file = args[i+1]
		}
	}
	if tool != "opencode" || file == "" {
		return io.ReadAll(io.LimitReader(stdin, maxPayload))
	}
	file = filepath.Clean(file)
	if filepath.Base(filepath.Dir(file)) != opencodeInboxDir || filepath.Ext(file) != ".json" {
		return nil, fmt.Errorf("--payload %s: not an OpenCode snapshot", file)
	}
	f, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxPayload+1))
	f.Close()
	_ = os.Remove(file)
	cleanInbox(filepath.Dir(file), time.Now())
	if err == nil && len(raw) > maxPayload {
		// A cut snapshot is not valid JSON: say why instead.
		return nil, fmt.Errorf("--payload %s: snapshot is larger than %d MiB", file, maxPayload>>20)
	}
	return raw, err
}

func cleanInbox(dir string, now time.Time) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if filepath.Ext(e.Name()) != ".json" {
			continue
		}
		if fi, err := e.Info(); err == nil && now.Sub(fi.ModTime()) > inboxMaxAge {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}
