package main

import (
	"encoding/json"
	"testing"
)

func TestBuildReply(t *testing.T) {
	raw := `{"conversation":{"id":"c1","title":"t","entry_sequence":5},
	"entries":[
	 {"type":"user","content":"old"},
	 {"type":"user","content":"hi"},
	 {"type":"assistant","message":{"content":[{"reasoning_id":"r","summary":"x"},{"text":"Looking."},{"id":"t1","name":"bash","arguments":{}}]}},
	 {"type":"tool_result","content":"out"},
	 {"type":"assistant","content":"fallback","message":{"content":[{"text":"Done."}]}}],
	"chain":{"run_id":"r"},
	"approvals":[{"id":"a1","tool":"bash","summary":"rm","state":"pending"},{"id":"a2","tool":"x","state":"decided"}]}`
	var s snapshot
	if err := json.Unmarshal([]byte(raw), &s); err != nil {
		t.Fatal(err)
	}
	r := buildReply(s, 1)
	if !r.Busy || r.Sequence != 5 || r.Tools != 1 || len(r.Approvals) != 1 {
		t.Fatalf("reply %+v", r)
	}
	if len(r.Messages) != 3 || r.Messages[0].Text != "hi" || r.Messages[0].Seq != 2 || r.Messages[1].Text != "Looking." || r.Messages[2].Text != "Done." {
		t.Fatalf("messages %+v", r.Messages)
	}
	s.Chain = nil
	if buildReply(s, 5).Busy || len(buildReply(s, 5).Messages) != 0 {
		t.Fatal("idle after cursor")
	}
}
