package sessionutil

import (
	"os"
	"path/filepath"
	"testing"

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

func TestCleanLabelAndSanitizeInput(t *testing.T) {
	if got := CleanLabel("   \t\n\x1b", 64); got != "" {
		t.Fatalf("CleanLabel(blank) = %q, want empty", got)
	}
	if got := SanitizeInput("", 64); got != "" {
		t.Fatalf("SanitizeInput(empty) = %q, want empty", got)
	}
	if got := SanitizeInput("my box ", 64); got != "my box " {
		t.Fatalf("SanitizeInput trailing space = %q, want %q", got, "my box ")
	}
	if got := SanitizeInput("a\x1bb\nc", 64); got != "ab c" {
		t.Fatalf("SanitizeInput controls = %q, want %q", got, "ab c")
	}
}
