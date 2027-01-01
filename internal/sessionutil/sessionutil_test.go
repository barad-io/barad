package sessionutil

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/barad-io/barad/wire"
)

func TestMatchSession(t *testing.T) {
	sessions := []wire.Session{
		{SessionID: "ses_live", Name: "Auth fix"},
		{SessionID: "ses_arch", Name: "Auth fix", MachineStatus: wire.MachineStatusArchived},
		{SessionID: "ses_del", Name: "Deleting", MachineStatus: wire.MachineStatusDeleting},
	}
	if s, _, ok := MatchSession(sessions, "auth fix"); !ok || s.SessionID != "ses_live" {
		t.Fatalf("MatchSession live preferred = %+v ok=%v", s, ok)
	}
	if s, _, ok := MatchSession(sessions, "ses_arch"); !ok || s.SessionID != "ses_arch" {
		t.Fatalf("MatchSession archived by ID = %+v ok=%v", s, ok)
	}
	if _, _, ok := MatchSession(sessions, "Deleting"); ok {
		t.Fatal("MatchSession should skip deleting sessions")
	}
}

func TestPlainBackfillsAgentTimestampAcrossCompaction(t *testing.T) {
	doneAt := time.Date(2026, 12, 31, 10, 5, 0, 0, time.UTC)
	items := []wire.TranscriptItem{
		{Sequence: 1, TurnID: "t1", Kind: wire.ItemKindUser, Payload: json.RawMessage(`{"text":"hi"}`), CreatedAt: doneAt.Add(-time.Minute)},
		{Sequence: 2, TurnID: "t1", Kind: wire.ItemKindAssistant, Payload: json.RawMessage(`{"text":"reply"}`)},
		{Sequence: 3, TurnID: "t1", Kind: wire.ItemKindContextCompaction, Payload: json.RawMessage(`{"status":"completed"}`)},
	}
	turns := []wire.Turn{{TurnID: "t1", Status: wire.TurnStatusCompleted, CreatedAt: doneAt.Add(-time.Minute), CompletedAt: doneAt}}
	msgs := Plain(wire.Session{}, items, turns)
	if len(msgs) != 3 {
		t.Fatalf("len(msgs) = %d, want 3: %+v", len(msgs), msgs)
	}
	if msgs[1].From != "agent" || !msgs[1].At.Equal(doneAt) {
		t.Fatalf("agent message timestamp lost across compaction: %+v", msgs[1])
	}
}
