// Package antigravity parses Google Antigravity conversation transcripts
// (agy CLI, Antigravity app and IDE) into model.Turns (CONTRACT §5.4).
//
// Antigravity runs the Stop hooks of ~/.gemini/config/hooks.json when its
// execution loop terminates and passes transcriptPath, which points to
// <app dir>/brain/<conversation id>/.system_generated/logs/transcript.jsonl.
// The sibling transcript_full.jsonl has the same steps without truncated
// content and is read instead when present. Every line is one step
// ({step_index, source, type, status, created_at, ...}).
//
// A turn starts at a USER_INPUT step and runs until the next one. The loop
// also restarts without user input (a background task or subagent reporting
// back), so the latest turn can grow after its Stop: the parser keeps it in
// the read window and resends it, with the same ids, when it has grown.
package antigravity

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/flashcatcloud/flashcat-genai-otel/hook/internal/model"
)

// New returns the Antigravity parser.
func New() model.Parser { return &Parser{} }

// NewBackfill returns a parser whose first Collect exports every turn of the
// transcript instead of only the latest one (the export command).
func NewBackfill() model.Parser { return &Parser{backfill: true} }

// Parser implements model.Parser for Antigravity.
type Parser struct {
	backfill bool
}

// hookPayload is the camelCase (protojson) hook input of Antigravity.
type hookPayload struct {
	ConversationID     string   `json:"conversationId"`
	RootConversationID string   `json:"rootConversationId"`
	TranscriptPath     string   `json:"transcriptPath"`
	Cwd                string   `json:"cwd"`
	WorkspacePaths     []string `json:"workspacePaths"`
	HookEventName      string   `json:"hookEventName"`
	TerminationReason  string   `json:"terminationReason"`
	Error              string   `json:"error"`
}

const stateVersion = 1

// state is the opaque blob the core stores per conversation.
type state struct {
	V    int    `json:"v"`
	Path string `json:"path"`
	// Resume is the offset of the first line of the latest turn: every
	// Collect reads from there, so that turn is rebuilt when it grows.
	Resume int64 `json:"resume"`
	// Scanned is the end of the last complete line read; a shorter file was
	// rewritten (/rewind) and is read again from the start.
	Scanned int64 `json:"scanned"`
	// LastKey and LastEnd identify the turn at Resume and its end offset
	// when it was last exported; it is resent only when it has grown.
	LastKey string `json:"last_key,omitempty"`
	LastEnd int64  `json:"last_end,omitempty"`
}

func decodeState(b []byte) *state {
	st := &state{}
	if len(b) > 0 && json.Unmarshal(b, st) == nil && st.V == stateVersion {
		return st
	}
	return nil
}

func encodeState(st *state) []byte {
	b, _ := json.Marshal(st)
	return b
}

// maxFile bounds how much of one transcript is read in a Collect.
const maxFile = 256 << 20

// Collect implements model.Parser.
func (p *Parser) Collect(ev model.HookEvent, prev []byte) (model.CollectResult, error) {
	unchanged := model.CollectResult{StateOnSuccess: prev}
	if len(prev) == 0 {
		unchanged.StateOnSuccess = encodeState(&state{V: stateVersion})
	}

	var hp hookPayload
	if len(ev.Raw) > 0 {
		_ = json.Unmarshal(ev.Raw, &hp)
	}
	// A subagent is its own conversation with its own Stop hook. Its steps
	// are nested under the parent's invoke_subagent call; exporting them here
	// as well would count their tokens twice.
	if hp.RootConversationID != "" && hp.ConversationID != "" && hp.RootConversationID != hp.ConversationID {
		return unchanged, nil
	}
	path := ev.TranscriptPath
	if path == "" {
		path = hp.TranscriptPath
	}
	if path == "" {
		return unchanged, nil
	}
	path = fullTranscript(path)

	f, err := os.Open(path)
	if err != nil {
		return unchanged, fmt.Errorf("antigravity: open transcript: %w", err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return unchanged, fmt.Errorf("antigravity: stat transcript: %w", err)
	}

	st := decodeState(prev)
	// First Collect for this conversation (hook installed mid-conversation):
	// export only the turn this Stop ends, so a long backlog cannot overflow
	// one request.
	first := st == nil || st.Path != path || info.Size() < st.Scanned
	if first {
		st = &state{V: stateVersion, Path: path}
	}
	if st.Resume == 0 && isSubagentTranscript(f) {
		return unchanged, nil
	}

	lines, end, err := readLines(f, st.Resume)
	if err != nil {
		return unchanged, fmt.Errorf("antigravity: read transcript: %w", err)
	}
	groups := splitTurns(lines)
	next := *st
	next.Scanned = max(st.Scanned, end)
	if len(groups) == 0 {
		return model.CollectResult{StateOnSuccess: encodeState(&next)}, nil
	}

	stop := strings.EqualFold(firstNonEmpty(ev.Name, hp.HookEventName), "Stop") && !p.backfill
	b := &builder{
		transcript: path,
		session:    firstNonEmpty(hp.ConversationID, conversationOf(path), ev.SessionID),
		cwd:        firstNonEmpty(ev.Cwd, hp.Cwd, firstOf(hp.WorkspacePaths)),
		version:    toolVersion(path),
	}
	last := len(groups) - 1
	var turns []model.Turn
	for i, g := range groups {
		if first && !p.backfill && i != last {
			continue
		}
		if !first && i == 0 && g.key == st.LastKey && g.end <= st.LastEnd {
			continue // exported before and unchanged since
		}
		live := stop && i == last
		windowEnd := g.lastTime()
		switch {
		case live && ev.Now.After(windowEnd):
			windowEnd = ev.Now
		case i < last && !groups[i+1].firstTime().IsZero():
			windowEnd = groups[i+1].firstTime()
		}
		var reason *stopReason
		if live {
			reason = &stopReason{name: hp.TerminationReason, err: hp.Error}
		}
		if t, ok := b.turn(g, windowEnd, live, reason); ok {
			turns = append(turns, t)
		}
	}

	lg := groups[last]
	next.Resume, next.LastKey, next.LastEnd = lg.start, lg.key, lg.end
	out := model.CollectResult{Turns: turns, StateOnSuccess: encodeState(&next)}
	if first && len(turns) > 0 {
		// A failed first export must not fall back to "no state" (the next
		// Collect would be a first one again): resume at the latest turn and
		// forget that it was sent, so the next Collect produces it again.
		fail := next
		fail.LastKey, fail.LastEnd = "", 0
		out.StateOnFailure = encodeState(&fail)
	}
	return out, nil
}

// fullTranscript prefers transcript_full.jsonl, which holds the same steps
// as transcript.jsonl without truncated content.
func fullTranscript(path string) string {
	if filepath.Base(path) != "transcript.jsonl" {
		return path
	}
	full := filepath.Join(filepath.Dir(path), "transcript_full.jsonl")
	if _, err := os.Stat(full); err == nil {
		return full
	}
	return path
}

// conversationOf returns the conversation id in a .../brain/<id>/... path.
func conversationOf(path string) string {
	parts := strings.Split(filepath.ToSlash(path), "/")
	for i := len(parts) - 2; i >= 0; i-- {
		if parts[i] == "brain" {
			return parts[i+1]
		}
	}
	return ""
}

// appDir returns <app dir> of <app dir>/brain/<id>/... ("" when not found).
func appDir(path string) string {
	parts := strings.Split(filepath.ToSlash(path), "/")
	for i := len(parts) - 2; i > 0; i-- {
		if parts[i] == "brain" {
			return filepath.FromSlash(strings.Join(parts[:i], "/"))
		}
	}
	return ""
}

var versionRe = regexp.MustCompile(`Language server version: (\S+)`)

// toolVersion reads the version the CLI writes near the top of cli.log.
// Best effort: other products keep no such log and return "".
func toolVersion(transcript string) string {
	dir := appDir(transcript)
	if dir == "" {
		return ""
	}
	f, err := os.Open(filepath.Join(dir, "cli.log"))
	if err != nil {
		return ""
	}
	defer f.Close()
	head := make([]byte, 8<<10)
	n, _ := io.ReadFull(f, head)
	if m := versionRe.FindSubmatch(head[:n]); m != nil {
		return string(m[1])
	}
	return ""
}

var subagentSenderRe = regexp.MustCompile(`\bsender=[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\s`)

// isSubagentTranscript reports whether a transcript was started by another
// conversation: a subagent's first step is the parent's message, a root
// conversation starts with user input.
func isSubagentTranscript(f *os.File) bool {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return false
	}
	line, err := bufio.NewReaderSize(f, 64<<10).ReadBytes('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return false
	}
	var r record
	if json.Unmarshal(line, &r) != nil {
		return false
	}
	return r.Type == typeSystemMessage && subagentSenderRe.MatchString(r.Content)
}

// line is one complete transcript line and its byte range.
type line struct {
	start, end int64
	rec        record
	ok         bool // false: not valid JSON, skipped
}

// readLines reads complete lines from offset on. An unterminated last line
// is left for the next read.
func readLines(f *os.File, from int64) ([]line, int64, error) {
	if _, err := f.Seek(from, io.SeekStart); err != nil {
		return nil, from, err
	}
	r := bufio.NewReaderSize(io.LimitReader(f, maxFile), 256<<10)
	var out []line
	off := from
	for {
		b, err := r.ReadBytes('\n')
		if len(b) > 0 && b[len(b)-1] == '\n' {
			l := line{start: off, end: off + int64(len(b))}
			if t := bytes.TrimSpace(b); len(t) > 0 {
				l.ok = json.Unmarshal(t, &l.rec) == nil
				out = append(out, l)
			}
			off = l.end
		}
		if errors.Is(err, io.EOF) {
			return out, off, nil
		}
		if err != nil {
			return out, off, err
		}
	}
}

// group is the lines of one turn.
type group struct {
	key        string
	start, end int64
	recs       []record
}

func (g group) firstTime() time.Time {
	for _, r := range g.recs {
		if !r.CreatedAt.IsZero() {
			return r.CreatedAt.Time
		}
	}
	return time.Time{}
}

func (g group) lastTime() time.Time {
	for i := len(g.recs) - 1; i >= 0; i-- {
		if !g.recs[i].CreatedAt.IsZero() {
			return g.recs[i].CreatedAt.Time
		}
	}
	return time.Time{}
}

// splitTurns groups lines into turns: each USER_INPUT starts one; steps
// before the first USER_INPUT of the file form a turn of their own.
func splitTurns(lines []line) []group {
	var out []group
	for _, l := range lines {
		if !l.ok {
			continue
		}
		if len(out) == 0 || l.rec.Type == typeUserInput {
			out = append(out, group{key: fmt.Sprintf("step-%d", l.rec.StepIndex), start: l.start})
		}
		g := &out[len(out)-1]
		g.recs = append(g.recs, l.rec)
		g.end = l.end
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

func firstOf(vs []string) string {
	if len(vs) > 0 {
		return vs[0]
	}
	return ""
}
