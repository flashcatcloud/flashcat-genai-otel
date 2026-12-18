package opencode

import (
	"encoding/json"
	"strings"
	"testing"
)

func snapshot(t *testing.T, session string, children obj, msgs ...obj) []byte {
	t.Helper()
	b, err := json.Marshal(obj{"hook_event_name": "session.execution.succeeded", "session_id": session, "session": obj{"id": session}, "messages": msgs, "children": children})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestMergeSnapshots(t *testing.T) {
	prev := snapshot(t, "ses_p", obj{"ses_c1": obj{"messages": []any{}}}, user("u1", "a", 0), idle("i1", "succeeded", 10), user("u2", "b", 20), idle("i2", "succeeded", 30))
	cur := snapshot(t, "ses_p", obj{"ses_c2": obj{"messages": []any{}}}, user("u2", "b", 20), idle("i2", "succeeded", 30), user("u3", "c", 40), idle("i3", "succeeded", 50))

	var got struct {
		Event    string `json:"hook_event_name"`
		Messages []struct {
			ID string `json:"id"`
		} `json:"messages"`
		Children map[string]any `json:"children"`
	}
	if err := json.Unmarshal(MergeSnapshots(prev, cur, 1<<20), &got); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, m := range got.Messages {
		ids = append(ids, m.ID)
	}
	if want := "u1 i1 u2 i2 u3 i3"; strings.Join(ids, " ") != want || len(got.Children) != 2 || got.Event != "session.execution.succeeded" {
		t.Fatalf("merged: %v %v", ids, got.Children)
	}

	// Another session, nothing older, or past the limit: cur unchanged.
	other := snapshot(t, "ses_x", nil, user("u0", "z", 0))
	for name, b := range map[string][]byte{
		"other session": MergeSnapshots(other, cur, 1<<20),
		"no new":        MergeSnapshots(cur, cur, 1<<20),
		"limit":         MergeSnapshots(prev, cur, len(cur)),
		"bad prev":      MergeSnapshots([]byte("{"), cur, 1<<20),
	} {
		if string(b) != string(cur) {
			t.Errorf("%s: changed the snapshot", name)
		}
	}
}
