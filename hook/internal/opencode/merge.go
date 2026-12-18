package opencode

import "encoding/json"

// MergeSnapshots joins the snapshot of a failed delivery (prev) with a newer
// one of the same session (cur). A snapshot holds only the last turns, so
// while delivery fails turns slide out of the window; the merged snapshot
// keeps the messages of prev that cur no longer has, in front of cur's, and
// the child sessions of both (cur's win). The rest of the payload is cur's.
// It returns cur when the two are not of one session or the result would
// exceed limit bytes.
func MergeSnapshots(prev, cur []byte, limit int) []byte {
	var p, c map[string]json.RawMessage
	if json.Unmarshal(prev, &p) != nil || json.Unmarshal(cur, &c) != nil {
		return cur
	}
	var ps, cs string
	if json.Unmarshal(p["session_id"], &ps) != nil || json.Unmarshal(c["session_id"], &cs) != nil || ps == "" || ps != cs {
		return cur
	}
	var pm, cm []json.RawMessage
	if json.Unmarshal(c["messages"], &cm) != nil {
		return cur
	}
	_ = json.Unmarshal(p["messages"], &pm)
	have := make(map[string]bool, len(cm))
	for _, m := range cm {
		if id := messageID(m); id != "" {
			have[id] = true
		}
	}
	var msgs []json.RawMessage
	for _, m := range pm {
		if id := messageID(m); id != "" && !have[id] {
			msgs = append(msgs, m)
		}
	}
	if len(msgs) == 0 {
		return cur
	}
	msgs = append(msgs, cm...)

	children := map[string]json.RawMessage{}
	_ = json.Unmarshal(p["children"], &children)
	var cc map[string]json.RawMessage
	_ = json.Unmarshal(c["children"], &cc)
	for id, v := range cc {
		children[id] = v
	}

	var err error
	if c["messages"], err = json.Marshal(msgs); err != nil {
		return cur
	}
	if c["children"], err = json.Marshal(children); err != nil {
		return cur
	}
	out, err := json.Marshal(c)
	if err != nil || len(out) > limit {
		return cur
	}
	return out
}

func messageID(raw json.RawMessage) string {
	var m struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(raw, &m)
	return m.ID
}
