// Package deepseek parses DeepSeek Harness (dsh) session logs into
// model.Turns (CONTRACT §5.5).
//
// dsh runs Claude Code style hooks through its experimental
// @deepseek-ai/dsh-hooks-claude-code plugin. The Stop payload carries
// session_id and cwd but no transcript path, so the log is looked up under
// <dsh home>/sessions/<project key>/<session id>/session.vN.jsonl.zstd: a
// header line, then one event per line ({type, seq, time, data}), written
// as one checksummed zstd frame per durable batch.
//
// Stop fires before the turn's last events are flushed (dsh batches writes
// for 200 ms), so Collect re-reads the log until the hook/invoked event of
// this Stop is on disk. Turns that end in an error or an abort never fire
// Stop; they are exported with the next turn that does. No state is kept
// between hooks: dsh runs hooks in its workspace-write sandbox, where the
// state directory may not be writable, and turns keep the same ids when
// they are sent again.
package deepseek

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/flashcatcloud/flashcat-genai-otel/hook/internal/model"
)

// New returns the DeepSeek Harness parser.
func New() model.Parser {
	return &Parser{wait: 2 * time.Second, poll: 50 * time.Millisecond}
}

// NewBackfill returns a parser that exports every turn of the log (the
// export command).
func NewBackfill() model.Parser { return &Parser{backfill: true} }

// Parser implements model.Parser for DeepSeek Harness.
type Parser struct {
	backfill bool
	wait     time.Duration // how long a Stop waits for its events to be flushed
	poll     time.Duration
}

// hookPayload is the Claude Code style Stop payload of hooks-claude-code;
// dsh_home is added by `flashcat-hook hook dsh --dsh-home <dir>`.
type hookPayload struct {
	SessionID string `json:"session_id"`
	Event     string `json:"hook_event_name"`
	Cwd       string `json:"cwd"`
	DshHome   string `json:"dsh_home"`
}

// maxCatchUp bounds the earlier turns without a Stop sent with one Stop.
const maxCatchUp = 10

// Collect implements model.Parser.
func (p *Parser) Collect(ev model.HookEvent, prev []byte) (model.CollectResult, error) {
	var hp hookPayload
	if len(ev.Raw) > 0 {
		_ = json.Unmarshal(ev.Raw, &hp)
	}
	if p.backfill && len(prev) > 0 {
		return model.CollectResult{StateOnSuccess: prev}, nil
	}
	if !p.backfill && !strings.EqualFold(firstNonEmpty(ev.Name, hp.Event), "Stop") {
		return model.CollectResult{}, nil
	}
	sessionID := firstNonEmpty(hp.SessionID, ev.SessionID)
	path := ev.TranscriptPath
	if path == "" {
		root := sessionsRoot(hp.DshHome)
		if path = findLog(root, sessionID, firstNonEmpty(ev.Cwd, hp.Cwd)); path == "" {
			return model.CollectResult{}, fmt.Errorf("deepseek: %w: session %q under %s", errNoLog, sessionID, root)
		}
	}
	l := openLog(path)
	defer l.close()
	if err := l.refresh(); err != nil {
		return model.CollectResult{}, fmt.Errorf("deepseek: read %s: %w", path, err)
	}
	if l.header != nil && l.header.ParentSession != "" && !p.backfill {
		// A subagent's turns are nested under the parent's subagent call;
		// exporting them here as well would count their tokens twice.
		return model.CollectResult{}, nil
	}
	if err := p.wait4Stop(l, ev.Now); err != nil {
		return model.CollectResult{}, fmt.Errorf("deepseek: read %s: %w", path, err)
	}

	b := &builder{root: rootOf(path), cwd: firstNonEmpty(ev.Cwd, hp.Cwd)}
	b.session = sessionID
	if l.header != nil {
		b.session = firstNonEmpty(l.header.ID, sessionID)
		b.cwd = firstNonEmpty(l.header.Cwd, b.cwd)
	}
	turns := splitTurns(l.own())
	var pick []*turnEvents
	if p.backfill {
		for i := range turns {
			pick = append(pick, &turns[i])
		}
	} else {
		pick = selectTurns(turns, ev.Now)
	}
	var out []model.Turn
	for _, te := range pick {
		if t, ok := b.turn(te, l); ok {
			out = append(out, t)
		}
	}
	res := model.CollectResult{Turns: out}
	if p.backfill {
		res.StateOnSuccess = []byte(`{"done":true}`)
	}
	return res, nil
}

// wait4Stop re-reads the log until the hook/invoked event of the running
// Stop hook is durable (or the log has moved past the hook's time, as for a
// replayed event), for at most p.wait.
func (p *Parser) wait4Stop(l *sessionLog, now time.Time) error {
	if p.backfill || p.wait <= 0 {
		return nil
	}
	deadline := time.Now().Add(p.wait)
	for !stopFlushed(l.events, now) && time.Now().Before(deadline) {
		time.Sleep(p.poll)
		if err := l.refresh(); err != nil {
			return err
		}
	}
	return nil
}

type hookData struct {
	Turn      int    `json:"turn"`
	Point     string `json:"point"`
	HandlerID string `json:"handlerId"`
}

// stopFlushed reports whether the log holds a Stop hook/invoked that has no
// hook/result yet (this hook is running), or any event after now.
func stopFlushed(events []event, now time.Time) bool {
	done := map[string]bool{}
	for i := len(events) - 1; i >= 0; i-- {
		e := events[i]
		if !now.IsZero() && e.TimeMs > now.UnixMilli() {
			return true
		}
		switch e.Type {
		case "hook/result":
			var d hookData
			if json.Unmarshal(e.Data, &d) == nil {
				done[d.HandlerID] = true
			}
		case "hook/invoked":
			var d hookData
			if json.Unmarshal(e.Data, &d) == nil && d.Point == "Stop" && !done[d.HandlerID] {
				return true
			}
		case "turn/start":
			return false // only the latest turn can hold the running Stop
		}
	}
	return false
}

// selectTurns picks the turn this Stop ended, the latest one that started
// before the hook ran (a replayed event is older than the turns after it),
// and the turns right before it that ended without a Stop: errors and
// aborts skip Stop hooks.
func selectTurns(turns []turnEvents, now time.Time) []*turnEvents {
	target := len(turns) - 1
	for !now.IsZero() && target > 0 && turns[target].events[0].TimeMs > now.UnixMilli() {
		target--
	}
	if target < 0 {
		return nil
	}
	first := target
	for i := target - 1; i >= 0 && target-i <= maxCatchUp; i-- {
		t := turns[i]
		if len(t.stops) > 0 || t.end == nil || t.reason().Kind == "completed" {
			break // exported by its own Stop, or the hook was not installed then
		}
		first = i
	}
	out := make([]*turnEvents, 0, target-first+1)
	for i := first; i <= target; i++ {
		out = append(out, &turns[i])
	}
	return out
}

// turnEvents is the events of one turn, turn/start to turn/end.
type turnEvents struct {
	n      int
	events []event
	stops  []event // Stop hook/invoked events
	end    *event  // turn/end, nil while the turn runs
}

type turnReason struct {
	Kind   string `json:"kind"`
	Reason *struct {
		Kind string `json:"kind"`
	} `json:"reason"`
	Error *failure `json:"error"`
}

func (t *turnEvents) reason() turnReason {
	var d struct {
		Reason turnReason `json:"reason"`
	}
	if t.end != nil {
		_ = json.Unmarshal(t.end.Data, &d)
	}
	return d.Reason
}

// splitTurns groups events by turn: from turn/start up to its turn/end.
// Events between turns (queued prompts, background job notices) belong to
// none.
func splitTurns(events []event) []turnEvents {
	var out []turnEvents
	open := false
	for _, e := range events {
		switch e.Type {
		case "turn/start":
			var d struct {
				Turn int `json:"turn"`
			}
			_ = json.Unmarshal(e.Data, &d)
			out = append(out, turnEvents{n: d.Turn})
			open = true
		case "turn/end":
			if open {
				t := &out[len(out)-1]
				t.events = append(t.events, e)
				ev := e
				t.end = &ev
				open = false
			}
			continue
		case "hook/invoked":
			if open {
				var d hookData
				if json.Unmarshal(e.Data, &d) == nil && d.Point == "Stop" {
					t := &out[len(out)-1]
					t.stops = append(t.stops, e)
				}
			}
		}
		if open {
			t := &out[len(out)-1]
			t.events = append(t.events, e)
		}
	}
	return out
}

func firstNonEmpty(vs ...string) string {
	for _, v := range vs {
		if v != "" {
			return v
		}
	}
	return ""
}
