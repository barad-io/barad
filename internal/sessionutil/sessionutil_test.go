package sessionutil

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/barad-io/barad/wire"
)

func TestWorkspaceAbsPath(t *testing.T) {
	cases := map[string]string{
		"":              "/workspace",
		".":             "/workspace",
		"src/main.go":   "/workspace/src/main.go",
		"a/../b/c.txt":  "/workspace/b/c.txt",
		"/etc/hosts":    "/etc/hosts",
		"/workspace/a/": "/workspace/a",
	}
	for in, want := range cases {
		if got := WorkspaceAbsPath(in); got != want {
			t.Errorf("WorkspaceAbsPath(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestResolvedDefaultModel(t *testing.T) {
	ag := wire.AgentSpec{
		ID:           "claude",
		DefaultModel: "default",
		Models: []wire.AgentModelSpec{
			{ID: "default", Label: "CLI Default"},
			{ID: "opus", Label: "Opus"},
			{ID: "claude-opus-4-6", Label: "Claude Opus 4.6"},
		},
	}
	if got := ResolvedDefaultModel(ag); got != "Claude Opus 4.6" {
		t.Fatalf("ResolvedDefaultModel = %q, want %q", got, "Claude Opus 4.6")
	}
	ag.DefaultModel = "claude-sonnet-4-6"
	if got := ResolvedDefaultModel(ag); got != "claude-sonnet-4-6" {
		t.Fatalf("ResolvedDefaultModel explicit = %q, want %q", got, "claude-sonnet-4-6")
	}
}

func TestValidateAttachmentsTotalCap(t *testing.T) {
	half := make([]byte, wire.PromptMediaMaximumTotalBytes/2+1)
	err := ValidateAttachments([]Attachment{
		{Name: "a.png", MediaType: "image/png", Data: half},
		{Name: "b.png", MediaType: "image/png", Data: half},
	})
	if err == nil {
		t.Fatal("expected error exceeding total attachment byte limit")
	}

	dir := t.TempDir()
	txt := filepath.Join(dir, "note.txt")
	if err := os.WriteFile(txt, []byte("hello world"), 0o600); err != nil {
		t.Fatal(err)
	}
	at, err := ReadAttachment(txt)
	if err != nil {
		t.Fatal(err)
	}
	if at.MediaType != wire.PromptTextType || at.Name != "note.txt" {
		t.Fatalf("unexpected attachment: %+v", at)
	}
	if err := ValidateAttachments([]Attachment{at}); err != nil {
		t.Fatalf("ValidateAttachments valid = %v", err)
	}
}

func TestSanitizePrimitivesAndMatchSession(t *testing.T) {
	if got := SanitizeLine("   \t\n\x1b", 64); got != "" {
		t.Fatalf("SanitizeLine(blank) = %q, want empty", got)
	}
	if got := SanitizeLabel("   ", "bad\x1b]52;c;abc\x07fallback", 64); got != "badfallback" {
		t.Fatalf("SanitizeLabel(OSC52 fallback) = %q, want %q", got, "badfallback")
	}
	if got := SanitizeText("hello\x1b]52;c;cHduZWQ=\x07\u009b31mworld\r\n\t!"); got != "helloworld\n\t!" {
		t.Fatalf("SanitizeText = %q", got)
	}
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
