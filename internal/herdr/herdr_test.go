package herdr

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/barad-io/barad/wire"
)

func TestExtractSessionID(t *testing.T) {
	cases := map[string]string{
		"https://app.barad.io/?session=session-0123456789abcdef0123456789abcdef":            "session-0123456789abcdef0123456789abcdef",
		"https://app.barad.io/?session=session-0123456789abcdef0123456789abcdef&tool=files": "session-0123456789abcdef0123456789abcdef",
		"barad://sessions/ses_checkout":                                                     "ses_checkout",
		"barad://ses_checkout":                                                              "ses_checkout",
		"session-abcdef":                                                                    "session-abcdef",
		"  ses_123  ":                                                                       "ses_123",
	}
	for in, want := range cases {
		if got := ExtractSessionID(in); got != want {
			t.Errorf("ExtractSessionID(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDetectActiveSessionFallsBackToSiblingPaneInSameTab(t *testing.T) {
	snap := Snapshot{
		FocusedWorkspaceID: "w1",
		FocusedTabID:       "w1:t1",
		FocusedPaneID:      "w1:p2", // VM shell split
		Panes: []Pane{
			{PaneID: "w1:p1", TabID: "w1:t1", WorkspaceID: "w1", Tokens: map[string]string{"barad_session_id": "session-111"}},
			{PaneID: "w1:p2", TabID: "w1:t1", WorkspaceID: "w1", Focused: true},
		},
	}
	// Invoked from a popup over the VM shell pane w1:p2; should resolve sibling w1:p1!
	got := DetectActiveSession(snap, `{"pane_id":"w1:p2","tab_id":"w1:t1"}`, "", "")
	if got.SessionID != "session-111" || got.PaneID != "w1:p1" || got.TabID != "w1:t1" {
		t.Fatalf("DetectActiveSession = %+v, want session-111 on w1:p1", got)
	}
}

func TestOpenSessionCreatesWorkspaceReusesTabFocusesAndMoves(t *testing.T) {
	var calls [][]string
	snap := Snapshot{}
	hc := NewClientWithRunner(func(_ context.Context, args ...string) ([]byte, error) {
		calls = append(calls, slices.Clone(args))
		switch strings.Join(args[:min(2, len(args))], " ") {
		case "api snapshot":
			return json.Marshal(map[string]any{"result": map[string]any{"snapshot": snap}})
		case "workspace create":
			wsID := "w1"
			if len(snap.Workspaces) > 0 {
				wsID = "w2"
			}
			return json.Marshal(map[string]any{
				"result": WorkspaceCreated{
					Workspace: Workspace{WorkspaceID: wsID, Label: args[3]},
					Tab:       Tab{TabID: wsID + ":t1", WorkspaceID: wsID, Label: "1"},
					RootPane:  Pane{PaneID: wsID + ":p1", TabID: wsID + ":t1", WorkspaceID: wsID},
				},
			})
		default:
			return []byte(`{"result":{}}`), nil
		}
	})

	// 1. Fresh session creates a dedicated cloud VM space "☁ Fix auth" and renames its tab to the harness.
	s1 := wire.Session{SessionID: "session-1", Name: "Fix auth", ProjectID: "default", Agent: "codex"}
	if err := OpenSession(context.Background(), hc, s1, true); err != nil {
		t.Fatalf("OpenSession 1: %v", err)
	}
	joined := joinCalls(calls)
	for _, want := range []string{
		"workspace create --label ☁  Fix auth --no-focus",
		"workspace report-metadata w1 --source barad --token barad_session_id=session-1 --token barad_project_id=default",
		"tab rename w1:t1 codex",
		"pane report-metadata w1:p1 --source barad --token barad_session_id=session-1 --token barad_project_id=default",
		"pane run w1:p1 barad --single 'session-1'",
		"workspace focus w1",
		"tab focus w1:t1",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("step 1 missing %q in:\n%s", want, joined)
		}
	}

	// 2. Re-opening session-1 focuses existing VM space without creating a duplicate.
	calls = nil
	snap = Snapshot{
		Workspaces: []Workspace{{WorkspaceID: "w1", Label: "☁  Fix auth", Tokens: map[string]string{"barad_session_id": "session-1", "barad_project_id": "default"}}},
		Tabs:       []Tab{{TabID: "w1:t1", WorkspaceID: "w1", Label: "codex"}},
		Panes:      []Pane{{PaneID: "w1:p1", TabID: "w1:t1", WorkspaceID: "w1", Tokens: map[string]string{"barad_session_id": "session-1", "barad_project_id": "default"}}},
	}
	if err := OpenSession(context.Background(), hc, s1, true); err != nil {
		t.Fatalf("OpenSession 2: %v", err)
	}
	joined = joinCalls(calls)
	if strings.Contains(joined, "workspace create") || strings.Contains(joined, "pane run") {
		t.Fatalf("step 2 duplicated existing space:\n%s", joined)
	}
	if !strings.Contains(joined, "workspace focus w1") || !strings.Contains(joined, "tab focus w1:t1") {
		t.Fatalf("step 2 did not focus w1 / w1:t1:\n%s", joined)
	}

	// 3. Reconciling a renamed/moved session updates workspace label and project token in place.
	calls = nil
	s1Moved := s1
	s1Moved.Name = "Fix OAuth"
	s1Moved.ProjectID = "proj-core"
	if err := OpenSession(context.Background(), hc, s1Moved, true); err != nil {
		t.Fatalf("OpenSession 3: %v", err)
	}
	joined = joinCalls(calls)
	for _, want := range []string{
		"workspace rename w1 ☁  Fix OAuth",
		"workspace report-metadata w1 --source barad --token barad_session_id=session-1 --token barad_project_id=proj-core",
		"pane report-metadata w1:p1 --source barad --token barad_session_id=session-1 --token barad_project_id=proj-core",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("step 3 missing %q in:\n%s", want, joined)
		}
	}

	// 4. OpenShell launches a direct plugin-owned split pane (no intermediate local shell).
	calls = nil
	if err := OpenShell(context.Background(), hc, "w1:p1", "session-1", "right"); err != nil {
		t.Fatalf("OpenShell: %v", err)
	}
	joined = joinCalls(calls)
	wantShell := "plugin pane open --plugin barad.cloud --entrypoint shell --placement split --target-pane w1:p1 --direction right --focus --env BARAD_HERDR_SESSION=session-1"
	if !strings.Contains(joined, wantShell) {
		t.Fatalf("OpenShell = %q, want %q", joined, wantShell)
	}
}

func TestPaletteFilteringAndNewSessionWizard(t *testing.T) {
	authed := false
	sessions := []wire.Session{
		{SessionID: "session-a", Name: "Auth bug", ProjectID: "default", RuntimeVersion: 2, Agent: "codex", AgentAuthenticated: &authed},
		{SessionID: "session-b", Name: "Landing polish", ProjectID: "proj-web", RuntimeVersion: 2, Agent: "opencode", MachineStatus: wire.MachineStatusHydrated},
	}
	projects := []wire.Project{
		{ProjectID: "default", Name: "Default"},
		{ProjectID: "proj-web", Name: "Web"},
	}
	m := newPaletteModel(sessions, projects, nil, map[string]bool{"session-a": true}, ActivePane{PaneID: "w1:p1", TabID: "w1:t1", SessionID: "session-a"}, false)

	// Auth-required active session pins Sign in first.
	entries := m.entries()
	if len(entries) == 0 || entries[0].kind != entryLogin {
		t.Fatalf("expected entryLogin first for unauthenticated active session, got %+v", entries)
	}

	// Filtering narrows to opencode session.
	m.query = "opencode"
	filtered := m.entries()
	if len(filtered) != 1 || filtered[0].session.SessionID != "session-b" {
		t.Fatalf("filtered = %+v, want only session-b", filtered)
	}

	// Start in New Session wizard -> pick Web (down + enter) -> pick OpenCode (5x down + enter).
	wiz := newPaletteModel(sessions, projects, nil, nil, ActivePane{}, true)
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
	if wiz.outcome == nil || wiz.outcome.action != entryNew || wiz.outcome.projectID != "proj-web" || wiz.outcome.agentID != "claude" {
		t.Fatalf("unexpected wizard outcome: %+v", wiz.outcome)
	}
}

func joinCalls(calls [][]string) string {
	lines := make([]string, len(calls))
	for i, c := range calls {
		lines[i] = strings.Join(c, " ")
	}
	return strings.Join(lines, "\n")
}

// High #6 & Medium: Herdr commands must reject shell-escaping session IDs (including
// fish backslash-quote injection), reject invalid directions, and prevent flag injection.
func TestHerdrHardeningBlocksShellAndFlagInjection(t *testing.T) {
	var calls [][]string
	hc := NewClientWithRunner(func(_ context.Context, args ...string) ([]byte, error) {
		calls = append(calls, slices.Clone(args))
		return []byte(`{"result":{}}`), nil
	})

	for _, badID := range []string{
		"",
		"-flag",
		"ses\\';id #",
		"ses;id",
		"ses$(id)",
		"ses id",
		"ses\nid",
	} {
		if ValidSessionIDArg(badID) {
			t.Fatalf("ValidSessionIDArg(%q) = true, want false", badID)
		}
		if err := OpenSession(context.Background(), hc, wire.Session{SessionID: badID}, true); err == nil {
			t.Fatalf("OpenSession(%q) succeeded, want error", badID)
		}
		if err := OpenAgentLogin(context.Background(), hc, "w1:p1", badID); err == nil {
			t.Fatalf("OpenAgentLogin(%q) succeeded, want error", badID)
		}
		if err := OpenShell(context.Background(), hc, "w1:p1", badID, "right"); err == nil {
			t.Fatalf("OpenShell(%q) succeeded, want error", badID)
		}
	}
	if err := OpenShell(context.Background(), hc, "w1:p1", "session-1", "--evil"); err == nil {
		t.Fatal("OpenShell accepted invalid direction --evil")
	}
	if len(calls) != 0 {
		t.Fatalf("rejected calls still invoked herdr: %v", calls)
	}

	if got := TabLabel(wire.Session{Agent: "--inject"}); strings.HasPrefix(got, "-") || got != "inject" {
		t.Fatalf("TabLabel(--inject) = %q, want %q", got, "inject")
	}
	if err := hc.Notify(context.Background(), "--title", "--body\x1b]52;c;abc\x07"); err != nil {
		t.Fatalf("Notify: %v", err)
	}
	if len(calls) != 1 {
		t.Fatalf("expected 1 Notify call, got %v", calls)
	}
	if strings.HasPrefix(calls[0][2], "-") || strings.HasPrefix(calls[0][4], "-") || strings.Contains(calls[0][4], "\x1b") {
		t.Fatalf("Notify allowed leading dash or escape: %v", calls[0])
	}
}

func TestPalettePasteAndRenameBlankAndTrailingSpace(t *testing.T) {
	sess := wire.Session{SessionID: "ses_1", Name: ""}
	m := paletteModel{
		w:       80,
		h:       24,
		mode:    modeBrowse,
		activeS: &sess,
	}

	// Whitespace-only paste must not inject "barad".
	next, _ := m.Update(tea.PasteMsg{Content: "   \n\t"})
	m = next.(paletteModel)
	if m.query != "" {
		t.Fatalf("whitespace paste mutated query to %q, want empty", m.query)
	}

	// Renaming an unnamed session must start blank, not "barad".
	m.mode = modeRename
	m.input = ""
	view := m.View().Content
	if strings.Contains(view, "barad") {
		t.Fatalf("empty rename view rendered fallback 'barad': %q", view)
	}

	// Typing a trailing space must stay visible while editing.
	m.input = "my box "
	view = m.View().Content
	if !strings.Contains(view, "my box ") {
		t.Fatalf("rename view dropped trailing space: %q", view)
	}

	// Notify with control-only body must omit --body rather than sending "--body barad".
	var calls [][]string
	hc := NewClientWithRunner(func(_ context.Context, args ...string) ([]byte, error) {
		calls = append(calls, slices.Clone(args))
		return []byte(`{"result":{}}`), nil
	})
	if err := hc.Notify(context.Background(), "Done", "\x1b"); err != nil {
		t.Fatalf("Notify: %v", err)
	}
	if len(calls) != 1 || slices.Contains(calls[0], "--body") || slices.Contains(calls[0], "barad") {
		t.Fatalf("Notify with control-only body leaked --body/barad: %v", calls)
	}
}
