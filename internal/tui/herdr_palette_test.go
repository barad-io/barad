package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/barad-io/barad/internal/herdr"
	"github.com/barad-io/barad/wire"
)

func TestPaletteFilteringAndNewSessionWizard(t *testing.T) {
	applyTheme("night")
	authed := false
	sessions := []wire.Session{
		{SessionID: "session-a", Name: "Auth bug", ProjectID: "default", RuntimeVersion: 2, Agent: "codex", AgentAuthenticated: &authed},
		{SessionID: "session-b", Name: "Landing polish", ProjectID: "proj-web", RuntimeVersion: 2, Agent: "opencode", MachineStatus: wire.MachineStatusHydrated},
	}
	projects := []wire.Project{
		{ProjectID: "default", Name: "Default"},
		{ProjectID: "proj-web", Name: "Web"},
	}
	agents := []wire.AgentSpec{
		{ID: "claude", Label: "Claude Code"},
		{ID: "codex", Label: "Codex"},
		{ID: "opencode", Label: "OpenCode"},
	}
	m := newPaletteModel(sessions, projects, agents, map[string]bool{"session-a": true}, herdr.ActivePane{PaneID: "w1:p1", TabID: "w1:t1", SessionID: "session-a"}, false)

	// Auth-required active session pins Sign in first.
	entries := m.entries()
	if len(entries) == 0 || entries[0].action != palActionLogin {
		t.Fatalf("expected palActionLogin first for unauthenticated active session, got %+v", entries)
	}

	// Filtering narrows to opencode session.
	m.queryEd.Set("opencode")
	filtered := m.entries()
	if len(filtered) != 1 || filtered[0].session.SessionID != "session-b" {
		t.Fatalf("filtered = %+v, want only session-b", filtered)
	}

	// Start in New Session wizard -> pick Web (down + enter) -> pick first agent (enter).
	wiz := newPaletteModel(sessions, projects, agents, nil, herdr.ActivePane{}, true)
	if wiz.mode != modeNewProject {
		t.Fatalf("expected modeNewProject, got %v", wiz.mode)
	}
	var mod tea.Model = wiz
	mod, _ = mod.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	mod, _ = mod.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	wiz = mod.(paletteModel)
	if wiz.mode != modeNewAgent || wiz.newProjID != "proj-web" {
		t.Fatalf("expected modeNewAgent with proj-web, got mode=%v proj=%q", wiz.mode, wiz.newProjID)
	}
	mod, _ = mod.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	wiz = mod.(paletteModel)
	if wiz.outcome == nil || wiz.outcome.action != palActionNew || wiz.outcome.projectID != "proj-web" || wiz.outcome.agentID != "claude" {
		t.Fatalf("unexpected wizard outcome: %+v", wiz.outcome)
	}
}

func TestPalettePasteAndRenameBlankAndTrailingSpace(t *testing.T) {
	applyTheme("night")
	sess := wire.Session{SessionID: "ses_1", Name: ""}
	m := paletteModel{
		w:        80,
		h:        24,
		mode:     modeBrowse,
		queryEd:  Editor{SingleLine: true},
		renameEd: Editor{SingleLine: true},
		activeS:  &sess,
	}

	// Whitespace-only paste must not inject "barad".
	next, _ := m.Update(tea.PasteMsg{Content: "   \n\t"})
	m = next.(paletteModel)
	if m.queryEd.Value() != "" {
		t.Fatalf("whitespace paste mutated query to %q, want empty", m.queryEd.Value())
	}

	// Renaming an unnamed session must start blank, not "barad".
	m.mode = modeRename
	m.renameEd.Reset()
	view := m.View().Content
	if strings.Contains(view, "barad") {
		t.Fatalf("empty rename view rendered fallback 'barad': %q", view)
	}

	// Typing a trailing space must stay visible while editing.
	m.renameEd.Set("my box ")
	view = m.View().Content
	if !strings.Contains(view, "my box ") {
		t.Fatalf("rename view dropped trailing space: %q", view)
	}

	// Moving cursor left in browse query renders via Editor.Lines (not pinned to end).
	m.mode = modeBrowse
	m.queryEd.Set("abc")
	next, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyLeft})
	m = next.(paletteModel)
	if m.queryEd.Pos != 2 {
		t.Fatalf("queryEd.Pos = %d, want 2", m.queryEd.Pos)
	}
	if !strings.Contains(m.View().Content, "ab") {
		t.Fatalf("browse view missing query text: %q", m.View().Content)
	}
}
