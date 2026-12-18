package codebuddy

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	"github.com/flashcatcloud/flashcat-genai-otel/hook/internal/model"
)

const maxSubagentDepth = 4

// subagentIndex maps a spawning Agent callId, and a child session id
// (agent-<id>), to the child's transcript under <dir>.
type subagentIndex struct {
	byCall    map[string]string
	bySession map[string]bool
}

// subagentMeta is agent-<id>.meta.json, or the meta of its session-meta
// line: the persisted session meta, which names the spawning call.
type subagentMeta struct {
	ParentToolCallID string `json:"parentToolCallId"`
	Meta             *struct {
		ParentToolCallID string `json:"parentToolCallId"`
	} `json:"meta"`
}

func (m subagentMeta) callID() string {
	if m.ParentToolCallID != "" {
		return m.ParentToolCallID
	}
	if m.Meta != nil {
		return m.Meta.ParentToolCallID
	}
	return ""
}

func loadSubagentIndex(dir string) subagentIndex {
	idx := subagentIndex{byCall: map[string]string{}, bySession: map[string]bool{}}
	if dir == "" {
		return idx
	}
	matches, _ := filepath.Glob(filepath.Join(dir, "agent-*.jsonl"))
	for _, m := range matches {
		id := strings.TrimSuffix(filepath.Base(m), ".jsonl")
		idx.bySession[id] = true
		var meta subagentMeta
		if b, err := os.ReadFile(filepath.Join(dir, id+".meta.json")); err == nil {
			_ = json.Unmarshal(b, &meta)
		}
		if c := meta.callID(); c != "" {
			idx.byCall[c] = id
		}
	}
	return idx
}

// sessionFile resolves the child session of an Agent call: the subAgent
// descriptor in its result first (sessionId, with or without the agent-
// prefix), then a meta file naming the call.
func (idx subagentIndex) sessionFile(tc *model.ToolCall) (string, bool) {
	if tc.Subagent != nil && tc.Subagent.ID != "" {
		for _, id := range []string{tc.Subagent.ID, "agent-" + tc.Subagent.ID} {
			if idx.bySession[id] {
				return id, true
			}
		}
	}
	id, ok := idx.byCall[tc.CallID]
	return id, ok
}

// attachSubagents replaces the Subagent of Agent tool steps with the parsed
// child transcript. Nested agents are attached recursively.
func attachSubagents(steps []model.Step, idx subagentIndex, dir string, depth int) {
	if depth >= maxSubagentDepth {
		return
	}
	for i := range steps {
		tc := steps[i].Tool
		if steps[i].Kind != model.StepTool || tc == nil {
			continue
		}
		id, ok := idx.sessionFile(tc)
		var sa *model.Subagent
		if ok {
			typ := ""
			if tc.Subagent != nil {
				typ = tc.Subagent.Type
			}
			if typ == "" {
				typ = argString(tc.Arguments, "subagent_type")
			}
			sa = parseSubagentFile(filepath.Join(dir, id+".jsonl"), id, typ)
		}
		if sa == nil {
			if tc.Subagent != nil && len(tc.Subagent.Steps) == 0 {
				tc.Subagent = nil // descriptor but no file: keep the plain tool span
			}
			continue
		}
		if tc.Status == model.StatusError && sa.Status == model.StatusOK {
			sa.Status, sa.StatusMessage = model.StatusError, tc.ErrorMessage
		}
		attachSubagents(sa.Steps, idx, dir, depth+1)
		tc.Subagent = sa
	}
}

// parseSubagentFile parses a whole child transcript as one run.
func parseSubagentFile(path, id, typ string) *model.Subagent {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	if len(data) > 0 && data[len(data)-1] != '\n' {
		data = append(data, '\n') // the agent may still be writing; take what is there
	}
	items, _ := parseLines(data, 0)
	u := newRun()
	for _, it := range items {
		u.add(it)
		if u.input == "" && it.Type == "message" && it.Role == "user" {
			u.input = contentText(it.Content) // the task: not a new-request prompt
		}
	}
	if len(u.steps) == 0 {
		return nil
	}
	status, msg := u.status()
	if typ == "" {
		typ = "general-purpose"
	}
	return &model.Subagent{
		Type:          typ,
		ID:            id,
		Start:         u.start,
		End:           u.end,
		Input:         u.input,
		Output:        u.output,
		Status:        status,
		StatusMessage: msg,
		Steps:         u.steps,
	}
}

// argString reads a string field of a tool call's JSON arguments.
func argString(args, key string) string {
	var m map[string]any
	if json.Unmarshal([]byte(args), &m) != nil {
		return ""
	}
	s, _ := m[key].(string)
	return s
}
