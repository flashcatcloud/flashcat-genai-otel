package opencode

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"
	"time"
)

// payload is what the flashcat plugin sends at the end of each OpenCode 2.x
// execution (CONTRACT §3.5): the session, its recent messages as
// session.context returns them, and the same for every subagent session
// those messages started.
type payload struct {
	Event     string                `json:"hook_event_name"`
	SessionID string                `json:"session_id"`
	Cwd       string                `json:"cwd"`
	Version   string                `json:"opencode_version"`
	Session   sessionInfo           `json:"session"`
	Messages  []message             `json:"messages"`
	Children  map[string]childEntry `json:"children"`
}

type childEntry struct {
	Session  sessionInfo `json:"session"`
	Messages []message   `json:"messages"`
}

// sessionInfo is Session.Info.
type sessionInfo struct {
	ID       string `json:"id"`
	ParentID string `json:"parentID"`
	Location *struct {
		Directory string `json:"directory"`
	} `json:"location"`
}

// message is SessionMessage.Info: user / synthetic / system / assistant /
// idle / compaction / shell / … . Unused types are skipped.
type message struct {
	ID       string         `json:"id"`
	Type     string         `json:"type"`
	Time     msgTime        `json:"time"`
	Text     string         `json:"text"`
	Agent    string         `json:"agent"`
	Model    *modelRef      `json:"model"`
	Content  []content      `json:"content"`
	Finish   string         `json:"finish"`
	Cost     float64        `json:"cost"`
	Tokens   *tokens        `json:"tokens"`
	Error    *errInfo       `json:"error"`
	Outcome  string         `json:"outcome"` // idle: succeeded / failed / interrupted
	Metadata map[string]any `json:"metadata"`
}

type msgTime struct {
	Created    ms `json:"created"`
	FirstToken ms `json:"firstToken"`
	Streamed   ms `json:"streamed"`
	Completed  ms `json:"completed"`
}

type modelRef struct {
	ID         string `json:"id"`
	ProviderID string `json:"providerID"`
}

// tokens is TokenUsage.Info. The counts are disjoint: input excludes cache
// reads and writes, output excludes reasoning.
type tokens struct {
	Input     int64 `json:"input"`
	Output    int64 `json:"output"`
	Reasoning int64 `json:"reasoning"`
	Cache     struct {
		Read  int64 `json:"read"`
		Write int64 `json:"write"`
	} `json:"cache"`
}

type errInfo struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

// content is an assistant content part: text, reasoning or tool.
type content struct {
	Type string `json:"type"`
	Text string `json:"text"`
	ID   string `json:"id"` // tool call id
	Name string `json:"name"`
	Time struct {
		Created   ms `json:"created"`
		Ran       ms `json:"ran"`
		Completed ms `json:"completed"`
	} `json:"time"`
	State *toolState `json:"state"`
}

type toolState struct {
	Status   string          `json:"status"` // streaming / running / completed / error
	Input    json.RawMessage `json:"input"`
	Content  json.RawMessage `json:"content"`
	Error    *errInfo        `json:"error"`
	Metadata map[string]any  `json:"metadata"`
}

// ms is a time in unix milliseconds; RFC 3339 strings are accepted too.
type ms struct{ time.Time }

func (t *ms) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) == 0 || string(b) == "null" {
		return nil
	}
	s := string(b)
	if b[0] == '"' {
		if err := json.Unmarshal(b, &s); err != nil {
			return nil
		}
		if v, err := time.Parse(time.RFC3339Nano, s); err == nil {
			t.Time = v
			return nil
		}
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil && f > 0 {
		t.Time = time.UnixMilli(int64(f))
	}
	return nil
}

// first returns the first non-zero time.
func first(ts ...ms) time.Time {
	for _, t := range ts {
		if !t.IsZero() {
			return t.Time
		}
	}
	return time.Time{}
}

// text joins the text entries of a tool result content list.
func (s *toolState) text() string {
	raw := bytes.TrimSpace(s.Content)
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	if raw[0] == '"' {
		var v string
		_ = json.Unmarshal(raw, &v)
		return v
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
		Name string `json:"filename"`
	}
	if json.Unmarshal(raw, &parts) != nil {
		return string(raw)
	}
	var out []string
	for _, p := range parts {
		switch {
		case p.Text != "":
			out = append(out, p.Text)
		case p.Type == "file":
			out = append(out, "[file "+p.Name+"]")
		}
	}
	return strings.Join(out, "\n")
}

// input is the tool arguments as JSON text (a string while still streaming).
func (s *toolState) input() string {
	raw := bytes.TrimSpace(s.Input)
	if len(raw) > 0 && raw[0] == '"' {
		var v string
		if json.Unmarshal(raw, &v) == nil {
			return v
		}
	}
	if string(raw) == "null" {
		return ""
	}
	return string(raw)
}

func (s *toolState) inputString(key string) string {
	var m map[string]any
	if json.Unmarshal([]byte(s.input()), &m) != nil {
		return ""
	}
	v, _ := m[key].(string)
	return v
}

func metaString(m map[string]any, key string) string {
	v, _ := m[key].(string)
	return v
}

// metaExit is metadata.exit of a shell tool; ok is false when absent.
func metaExit(m map[string]any) (int64, bool) {
	switch v := m["exit"].(type) {
	case float64:
		return int64(v), true
	case string:
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			return n, true
		}
	}
	return 0, false
}
