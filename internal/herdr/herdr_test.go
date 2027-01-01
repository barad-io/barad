package herdr

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/barad-io/barad/wire"
)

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
	// Invoked from a popup over the VM shell pane w1:p2; should resolve sibling w1:p1.
	got := DetectActiveSession(snap, `{"pane_id":"w1:p2","tab_id":"w1:t1"}`, "", "")
	if got.SessionID != "session-111" || got.PaneID != "w1:p1" || got.TabID != "w1:t1" {
		t.Fatalf("DetectActiveSession = %+v, want session-111 on w1:p1", got)
	}
}

func TestOpenSessionCreatesOrReusesWorkspace(t *testing.T) {
	var calls [][]string
	snap := Snapshot{}
	hc := NewClientWithRunner(func(_ context.Context, args ...string) ([]byte, error) {
		calls = append(calls, slices.Clone(args))
		switch strings.Join(args[:min(2, len(args))], " ") {
		case "api snapshot":
			return json.Marshal(map[string]any{"result": map[string]any{"snapshot": snap}})
		case "workspace create":
			return json.Marshal(map[string]any{
				"result": WorkspaceCreated{
					Workspace: Workspace{WorkspaceID: "w1", Label: args[3]},
					Tab:       Tab{TabID: "w1:t1", WorkspaceID: "w1", Label: "1"},
					RootPane:  Pane{PaneID: "w1:p1", TabID: "w1:t1", WorkspaceID: "w1"},
				},
			})
		default:
			return []byte(`{"result":{}}`), nil
		}
	})
	hasPrefix := func(a, b string) bool {
		return slices.ContainsFunc(calls, func(c []string) bool { return len(c) >= 2 && c[0] == a && c[1] == b })
	}

	// Fresh session creates workspace and launches pane.
	s1 := wire.Session{SessionID: "session-1", Name: "Fix auth", ProjectID: "default", Agent: "codex"}
	if err := OpenSession(context.Background(), hc, s1, true); err != nil {
		t.Fatalf("OpenSession 1: %v", err)
	}
	if !hasPrefix("workspace", "create") || !hasPrefix("pane", "run") {
		t.Fatalf("step 1 expected workspace create and pane run, got %v", calls)
	}

	// Re-opening session-1 focuses existing VM space without creating a duplicate.
	calls = nil
	snap = Snapshot{
		Workspaces: []Workspace{{WorkspaceID: "w1", Label: "☁ Fix auth", Tokens: map[string]string{"barad_session_id": "session-1", "barad_project_id": "default"}}},
		Tabs:       []Tab{{TabID: "w1:t1", WorkspaceID: "w1", Label: "codex"}},
		Panes:      []Pane{{PaneID: "w1:p1", TabID: "w1:t1", WorkspaceID: "w1", Tokens: map[string]string{"barad_session_id": "session-1", "barad_project_id": "default"}}},
	}
	if err := OpenSession(context.Background(), hc, s1, true); err != nil {
		t.Fatalf("OpenSession 2: %v", err)
	}
	if hasPrefix("workspace", "create") || hasPrefix("pane", "run") {
		t.Fatalf("step 2 duplicated existing space: %v", calls)
	}
	if !hasPrefix("workspace", "focus") || !hasPrefix("tab", "focus") {
		t.Fatalf("step 2 did not focus existing space: %v", calls)
	}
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
	if got := TabLabel(wire.Session{Agent: "- --evil"}); strings.HasPrefix(got, "-") || got != "evil" {
		t.Fatalf("TabLabel(- --evil) = %q, want %q", got, "evil")
	}
	if err := hc.Notify(context.Background(), "--title", "- --body\x1b]52;c;abc\x07"); err != nil {
		t.Fatalf("Notify: %v", err)
	}
	if len(calls) != 1 {
		t.Fatalf("expected 1 Notify call, got %v", calls)
	}
	if strings.HasPrefix(calls[0][2], "-") || strings.HasPrefix(calls[0][4], "-") || strings.Contains(calls[0][4], "\x1b") {
		t.Fatalf("Notify allowed leading dash or escape: %v", calls[0])
	}
	calls = nil
	if err := hc.ReportAgent(context.Background(), "w1:p1", "--evil", "working", "s1", "hi", nil); err != nil {
		t.Fatalf("ReportAgent: %v", err)
	}
	if err := hc.ReleaseAgent(context.Background(), "w1:p1", "--evil"); err != nil {
		t.Fatalf("ReleaseAgent: %v", err)
	}
	for _, args := range calls {
		for i, a := range args {
			if a == "--agent" && i+1 < len(args) && strings.HasPrefix(args[i+1], "-") {
				t.Fatalf("agent value allowed leading dash: %v", args)
			}
		}
	}

	// Notify with control-only body must omit --body rather than sending "--body barad".
	calls = nil
	if err := hc.Notify(context.Background(), "Done", "\x1b"); err != nil {
		t.Fatalf("Notify: %v", err)
	}
	if len(calls) != 1 || slices.Contains(calls[0], "--body") || slices.Contains(calls[0], "barad") {
		t.Fatalf("Notify with control-only body leaked --body/barad: %v", calls)
	}
}
