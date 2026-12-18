// Package codebuddy parses Tencent CodeBuddy Code transcripts into
// model.Turns (CONTRACT.md §5.5). CodeBuddy's hooks and transcript layout
// follow Claude Code's, but each transcript line is an OpenAI Agents SDK item
// (message / function_call / function_call_result / reasoning) instead of a
// Claude Code record. It only reads files; state goes back to the core
// through model.CollectResult.
package codebuddy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/flashcatcloud/flashcat-genai-otel/hook/internal/model"
)

const (
	stateVersion = 1
	// maxTurnsPerCollect bounds the work of one event when many turns piled
	// up; the rest follows on later events. Final (SessionEnd) ignores it.
	maxTurnsPerCollect = 50
)

// Parser implements model.Parser for CodeBuddy Code.
type Parser struct {
	maxTurns int
	backfill bool
}

// New returns a CodeBuddy parser. Like the Claude Code parser, the first
// Collect of a session emits only the most recent completed turn (CONTRACT §5.0).
func New() model.Parser { return &Parser{maxTurns: maxTurnsPerCollect} }

// NewBackfill returns a parser that emits every turn on the first Collect
// too. Used by the `export` developer command.
func NewBackfill() model.Parser { return &Parser{maxTurns: maxTurnsPerCollect, backfill: true} }

// state is the parser's opaque per-session state (same scheme as Claude Code).
type state struct {
	V      int    `json:"v"`
	Path   string `json:"path,omitempty"`
	Offset int64  `json:"offset"`
	// Emitted maps turn keys emitted at or after Offset to the end offset of
	// their last item at emission time, so an unchanged turn is not sent again
	// and a grown one is re-sent with the same IDs.
	Emitted map[string]int64 `json:"emitted,omitempty"`
}

// payload holds the CodeBuddy-specific hook fields.
type payload struct {
	// GenerationID is the request id of the turn that just ended
	// (providerData.conversationRequestId of its items).
	GenerationID         string `json:"generation_id"`
	Version              string `json:"version"`
	LastAssistantMessage string `json:"last_assistant_message"`
}

// Collect implements model.Parser.
func (p *Parser) Collect(ev model.HookEvent, prev []byte) (model.CollectResult, error) {
	keep := model.CollectResult{StateOnSuccess: prev}
	final := ev.Final || ev.Name == "SessionEnd"
	if ev.Name != "Stop" && !final {
		return keep, nil
	}
	var pl payload
	if len(ev.Raw) > 0 {
		_ = json.Unmarshal(ev.Raw, &pl)
	}
	if ev.TranscriptPath == "" {
		return keep, errors.New("codebuddy: payload has no transcript_path")
	}

	st := state{V: stateVersion}
	first := len(prev) == 0
	if !first {
		if err := json.Unmarshal(prev, &st); err != nil || st.V != stateVersion {
			st = state{V: stateVersion}
			first = true
		}
	}
	if st.Path != "" && st.Path != ev.TranscriptPath {
		st = state{V: stateVersion}
	}
	st.Path = ev.TranscriptPath

	data, base, err := readFrom(ev.TranscriptPath, st.Offset)
	if err != nil {
		return keep, err
	}
	if base == 0 && st.Offset != 0 {
		st.Offset, st.Emitted = 0, nil // the file shrank: rotated
	}
	items, consumed := parseLines(data, base)
	turns := group(items, ev, pl, final)
	sessionDir := subagentDir(ev.TranscriptPath, ev.SessionID)

	var out []model.Turn
	next := state{V: stateVersion, Path: st.Path, Offset: base + consumed, Emitted: map[string]int64{}}
	limit := p.maxTurns
	if final || limit <= 0 {
		limit = int(^uint(0) >> 1)
	}
	var firstEmittedStart int64
	skipBefore := 0
	if first && !p.backfill {
		skipBefore = latestCompleted(turns)
	}
	for i, t := range turns {
		last := i == len(turns)-1
		if !t.complete || len(out) >= limit {
			next.Offset = t.startOffset
			break
		}
		prevEnd, emitted := st.Emitted[t.key]
		changed := !emitted || t.run.lastRelevant > prevEnd
		if i < skipBefore {
			changed = false // first sight of the session: history counts as sent
		}
		if changed && len(t.run.steps) > 0 {
			if len(out) == 0 {
				firstEmittedStart = t.startOffset
			}
			out = append(out, buildTurn(t, ev, pl, sessionDir))
		}
		if last && !final {
			// The last turn can still grow (a truncation retry or late items
			// after the Stop): keep it in the window and remember what was sent.
			next.Offset = t.startOffset
			next.Emitted[t.key] = t.run.lastRelevant
		}
	}
	if len(next.Emitted) == 0 {
		next.Emitted = nil
	}
	b, _ := json.Marshal(next)
	res := model.CollectResult{Turns: out, StateOnSuccess: b}
	if first && !p.backfill && len(out) > 0 {
		// A failed first delivery retries from the emitted turn, still
		// skipping everything before it.
		fb, _ := json.Marshal(state{V: stateVersion, Path: st.Path, Offset: firstEmittedStart})
		res.StateOnFailure = fb
	}
	return res, nil
}

// pendingTurn is a turn being grouped.
type pendingTurn struct {
	key         string
	startOffset int64
	run         *run
	complete    bool
}

// group splits items into turns: each starts at a user prompt that starts a
// new request; items with the prompt's request id stay in its turn. Earlier
// turns are complete (the next prompt closed them); the newest is complete on
// SessionEnd, or on a Stop for its request id. A Stop whose generation_id
// matches no turn in the window still ends the newest one.
func group(items []*item, ev model.HookEvent, pl payload, final bool) []*pendingTurn {
	var turns []*pendingTurn
	var cur *pendingTurn
	for _, it := range items {
		if it.isTurnStart() {
			if cur != nil && it.turnKey() == cur.key {
				cur.run.add(it) // same request: a queued or retried prompt
				continue
			}
			if cur != nil {
				cur.complete = true
				turns = append(turns, cur)
			}
			cur = &pendingTurn{key: it.turnKey(), startOffset: it.start, run: newRun()}
			cur.run.add(it)
			continue
		}
		if cur != nil {
			cur.run.add(it)
		}
	}
	if cur == nil {
		return turns
	}
	switch {
	case final:
		cur.complete = true
	case ev.Name == "Stop":
		cur.complete = pl.GenerationID == "" || pl.GenerationID == cur.key
		if !cur.complete {
			known := false
			for _, t := range turns {
				known = known || t.key == pl.GenerationID
			}
			cur.complete = !known
		}
	}
	return append(turns, cur)
}

// latestCompleted is the index of the most recent complete turn with steps;
// turns before it are skipped on a session's first Collect.
func latestCompleted(turns []*pendingTurn) int {
	idx := len(turns)
	for i, t := range turns {
		if !t.complete {
			break
		}
		if len(t.run.steps) > 0 {
			idx = i
		}
	}
	return idx
}

// buildTurn converts a grouped turn into a model.Turn, attaching subagents.
func buildTurn(t *pendingTurn, ev model.HookEvent, pl payload, dir string) model.Turn {
	u := t.run
	sid := ev.SessionID
	if sid == "" {
		sid = u.session
	}
	if dir == "" && sid != "" {
		dir = subagentDir(ev.TranscriptPath, sid)
	}
	attachSubagents(u.steps, loadSubagentIndex(dir), dir, 0)
	status, msg := u.status()
	output := u.output
	if output == "" && t.key == pl.GenerationID {
		output = pl.LastAssistantMessage
	}
	cwd := u.cwd
	if cwd == "" {
		cwd = ev.Cwd
	}
	return model.Turn{
		Tool:          model.ToolCodeBuddy,
		SessionID:     sid,
		TurnKey:       t.key,
		ToolVersion:   pl.Version,
		Cwd:           cwd,
		Start:         u.start,
		End:           u.end,
		Input:         u.input,
		Output:        output,
		Status:        status,
		StatusMessage: msg,
		Steps:         u.steps,
	}
}

// readFrom returns the bytes from offset to EOF. When the file is shorter
// than offset it reads from 0 and returns base 0.
func readFrom(path string, offset int64) ([]byte, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, 0, err
	}
	if fi.Size() < offset {
		offset = 0
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return nil, 0, err
	}
	data, err := io.ReadAll(f)
	return data, offset, err
}

// parseLines decodes complete lines; a trailing line without '\n' is left
// for the next call. consumed is the number of bytes of complete lines.
func parseLines(data []byte, base int64) ([]*item, int64) {
	var out []*item
	unknown := map[string]int{}
	malformed := 0
	pos := 0
	for {
		nl := bytes.IndexByte(data[pos:], '\n')
		if nl < 0 {
			break
		}
		line := bytes.TrimSpace(data[pos : pos+nl])
		start := int64(pos)
		pos += nl + 1
		if len(line) == 0 {
			continue
		}
		it, ok := decodeItem(line)
		if !ok {
			malformed++
			continue
		}
		if !knownTypes[it.Type] {
			if !customTypes[it.Type] && !strings.HasPrefix(it.Type, "goal-") {
				unknown[it.Type]++
			}
			continue
		}
		it.start, it.end = base+start, base+int64(pos)
		out = append(out, it)
	}
	if malformed > 0 {
		log.Printf("codebuddy: skipped malformed lines %d", malformed)
	}
	if len(unknown) > 0 {
		keys := make([]string, 0, len(unknown))
		for k := range unknown {
			keys = append(keys, fmt.Sprintf("%s=%d", k, unknown[k]))
		}
		sort.Strings(keys)
		log.Printf("codebuddy: skipped unknown item types [%s]", strings.Join(keys, " "))
	}
	return out, int64(pos)
}

// subagentDir is <transcript dir>/<sessionId>/subagents.
func subagentDir(transcript, sessionID string) string {
	if sessionID == "" {
		sessionID = strings.TrimSuffix(filepath.Base(transcript), filepath.Ext(transcript))
	}
	if sessionID == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(transcript), sessionID, "subagents")
}
