package deepseek

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/klauspost/compress/zstd"
)

// maxLog bounds how much of one session log is read.
const maxLog = 256 << 20

// header is the first line of a session log.
type header struct {
	Type          string `json:"type"`
	Version       int    `json:"version"`
	ID            string `json:"id"`
	CreatedAt     int64  `json:"createdAt"`
	Cwd           string `json:"cwd"`
	ParentSession string `json:"parentSession"`
	Origin        string `json:"origin"`
	IsSeeded      bool   `json:"isSeeded"`
	AgentPreset   string `json:"agentPreset"`
}

// event is one row after the header: {type, seq, time, data, ...}.
type event struct {
	Type            string            `json:"type"`
	Seq             *int64            `json:"seq"`
	TimeMs          int64             `json:"time"` // unix ms when dsh appended the row
	Data            json.RawMessage   `json:"data"`
	SourceEventSeqs []json.RawMessage `json:"sourceEventSeqs"`
	seq             int64
}

func (e event) time() time.Time { return msTime(e.TimeMs) }

func msTime(ms int64) time.Time {
	if ms <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms)
}

// sessionLog reads a session log incrementally: refresh decodes what was
// appended since the last call. Only complete zstd frames (or complete
// lines of a plain log) are consumed; a torn tail is read again later.
type sessionLog struct {
	path   string
	zstd   bool
	off    int64 // end of the last consumed frame or line
	rows   int64 // rows read after the header, the seq of rows without one
	header *header
	events []event
	dec    *zstd.Decoder
}

func openLog(path string) *sessionLog {
	return &sessionLog{path: path, zstd: strings.HasSuffix(path, ".zstd")}
}

func (l *sessionLog) close() {
	if l.dec != nil {
		l.dec.Close()
	}
}

func (l *sessionLog) refresh() error {
	f, err := os.Open(l.path)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.Seek(l.off, io.SeekStart); err != nil {
		return err
	}
	data, err := io.ReadAll(io.LimitReader(f, maxLog-l.off))
	if err != nil {
		return err
	}
	if !l.zstd {
		end := bytes.LastIndexByte(data, '\n') + 1
		l.addLines(data[:end])
		l.off += int64(end)
		return nil
	}
	if l.dec == nil {
		if l.dec, err = zstd.NewReader(nil, zstd.WithDecoderConcurrency(1)); err != nil {
			return err
		}
	}
	pos := 0
	for pos < len(data) {
		end, ok := frameEnd(data, pos)
		if !ok {
			break // torn or corrupt tail: try again on the next refresh
		}
		plain, err := l.dec.DecodeAll(data[pos:end], nil)
		if err != nil {
			break
		}
		l.addLines(plain)
		pos = end
	}
	l.off += int64(pos)
	return nil
}

// addLines parses complete JSONL lines.
func (l *sessionLog) addLines(b []byte) {
	for len(b) > 0 {
		i := bytes.IndexByte(b, '\n')
		if i < 0 {
			return
		}
		line := bytes.TrimSpace(b[:i])
		b = b[i+1:]
		if len(line) == 0 {
			continue
		}
		if l.header == nil && l.rows == 0 && bytes.Contains(line, []byte(`"session"`)) {
			var h header
			if json.Unmarshal(line, &h) == nil && h.Type == "session" {
				l.header = &h
				continue
			}
		}
		var e event
		if json.Unmarshal(line, &e) != nil {
			l.rows++
			continue
		}
		e.seq = l.rows
		if e.Seq != nil {
			e.seq = *e.Seq
		}
		l.rows++
		l.events = append(l.events, e)
	}
}

// frameEnd walks the structure of the zstd frame at pos without decoding
// it (a port of dsh's scanZstdFrames) and returns its end. ok is false when
// the data ends inside the frame or the frame is malformed.
func frameEnd(b []byte, pos int) (end int, ok bool) {
	const magic = 0xFD2FB528
	if len(b)-pos < 5 || binary.LittleEndian.Uint32(b[pos:]) != magic {
		return 0, false
	}
	off := pos + 4
	desc := b[off]
	off++
	if desc&0x18 != 0 {
		return 0, false
	}
	fcsFlag := desc >> 6
	single := desc&0x20 != 0
	checksum := desc&0x04 != 0
	dict := int(desc & 0x03)
	if dict == 3 {
		dict = 4
	}
	fcs := 0
	switch {
	case fcsFlag != 0:
		fcs = 1 << fcsFlag
	case single:
		fcs = 1
	}
	window := 1
	if single {
		window = 0
	}
	off += window + dict + fcs
	for {
		if len(b)-off < 3 {
			return 0, false
		}
		h := int(b[off]) | int(b[off+1])<<8 | int(b[off+2])<<16
		off += 3
		last := h&1 != 0
		typ := (h >> 1) & 3
		size := h >> 3
		if typ == 3 {
			return 0, false
		}
		if typ == 1 { // RLE block: one byte repeated
			size = 1
		}
		if len(b)-off < size {
			return 0, false
		}
		off += size
		if last {
			break
		}
	}
	if checksum {
		if len(b)-off < 4 {
			return 0, false
		}
		off += 4
	}
	return off, true
}

// seedCut is the seq of the last inherited session/end-seed: a fork,
// rewind or side chat starts with a copy of its parent's events, which
// belong to the parent.
func (l *sessionLog) seedCut() int64 {
	if l.header == nil || !l.header.IsSeeded {
		return -1
	}
	cut := int64(-1)
	for _, e := range l.events {
		if e.Type != "session/end-seed" {
			continue
		}
		var d struct {
			Inherited bool `json:"inherited"`
		}
		if json.Unmarshal(e.Data, &d) == nil && d.Inherited {
			cut = e.seq
		}
	}
	return cut
}

// own returns the events after the inherited prefix.
func (l *sessionLog) own() []event {
	cut := l.seedCut()
	if cut < 0 {
		return l.events
	}
	for i, e := range l.events {
		if e.seq > cut {
			return l.events[i:]
		}
	}
	return nil
}

// --- locating a session log -------------------------------------------------

// sessionsRoot is <dsh home>/sessions. The hook process does not see
// DSH_HOME (dsh strips DSH_* from hook environments), so the install
// passes it as --dsh-home when it is not the default ~/.dsh.
func sessionsRoot(home string) string {
	if home = strings.TrimSpace(home); home == "" {
		home = strings.TrimSpace(os.Getenv("DSH_HOME"))
	}
	if home == "" {
		h, _ := os.UserHomeDir()
		home = filepath.Join(h, ".dsh")
	}
	return filepath.Join(home, "sessions")
}

// findLog returns the current log of a session: it lives in
// <root>/<projectKey(cwd at creation)>/<encodeSegment(id)>/. The hook's cwd
// is the session's current directory, which may differ, so every project
// directory is scanned when the direct guess misses (as dsh itself does).
func findLog(root, id, cwd string) string {
	if id == "" {
		return ""
	}
	seg := encodeSegment(id)
	if cwd != "" {
		if p := pickGeneration(filepath.Join(root, projectKey(cwd), seg)); p != "" {
			return p
		}
	}
	entries, _ := os.ReadDir(root)
	for _, e := range entries {
		if e.IsDir() {
			if p := pickGeneration(filepath.Join(root, e.Name(), seg)); p != "" {
				return p
			}
		}
	}
	return ""
}

var generationRe = regexp.MustCompile(`^session(?:\.v([1-9][0-9]*))?\.jsonl(\.zstd)?$`)

// pickGeneration returns the highest session.vN.jsonl[.zstd] in dir.
func pickGeneration(dir string) string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	best, bestN := "", -1
	for _, e := range entries {
		m := generationRe.FindStringSubmatch(e.Name())
		if m == nil || e.IsDir() {
			continue
		}
		n := 0
		if m[1] != "" {
			n, _ = strconv.Atoi(m[1])
		}
		if n > bestN {
			best, bestN = e.Name(), n
		}
	}
	if best == "" {
		return ""
	}
	return filepath.Join(dir, best)
}

// rootOf returns <root> for a log at <root>/<project>/<session>/<file>.
func rootOf(path string) string {
	return filepath.Dir(filepath.Dir(filepath.Dir(path)))
}

func plainUnit(c uint16) bool {
	return c < 0x80 && (c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
		c == '.' || c == '_' || c == '-')
}

// encodeSegment is dsh's file name encoding of a session id: [A-Za-z0-9._-]
// stay, every other UTF-16 unit becomes ~XXXX, and "." / ".." are escaped.
func encodeSegment(id string) string {
	switch id {
	case ".":
		return "~002E"
	case "..":
		return "~002E~002E"
	}
	var sb strings.Builder
	for _, c := range utf16.Encode([]rune(id)) {
		if plainUnit(c) {
			sb.WriteByte(byte(c))
		} else {
			fmt.Fprintf(&sb, "~%04X", c)
		}
	}
	return sb.String()
}

// projectKey is dsh's directory name for a working directory: path
// separators become single dashes, other non-plain units ~XXXX, wrapped in
// "--" (e.g. /Users/me/proj -> --Users-me-proj--).
func projectKey(cwd string) string {
	var sb strings.Builder
	sep := false
	for _, c := range utf16.Encode([]rune(cwd)) {
		switch {
		case c == '/' || c == '\\' || c == ':':
			if !sep {
				sb.WriteByte('-')
				sep = true
			}
			continue
		case plainUnit(c):
			sb.WriteByte(byte(c))
		default:
			fmt.Fprintf(&sb, "~%04X", c)
		}
		sep = false
	}
	slug := strings.TrimLeft(sb.String(), "-")
	if slug == "" {
		slug = "root"
	}
	if len(slug) > 251 {
		slug = slug[:251]
	}
	return "--" + slug + "--"
}

var errNoLog = errors.New("session log not found")
