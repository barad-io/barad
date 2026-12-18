package herdr

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"unicode/utf8"

	"github.com/barad-io/barad/wire"
)

const (
	defaultProjectID = "default"
	maxLabelBytes    = 128
)

// PluginContext captures the subset of HERDR_PLUGIN_CONTEXT_JSON we consume.
type PluginContext struct {
	WorkspaceID string `json:"workspace_id"`
	TabID       string `json:"tab_id"`
	PaneID      string `json:"pane_id"`
	ClickedURL  string `json:"clicked_url"`
	Workspace   *struct {
		WorkspaceID string `json:"workspace_id"`
	} `json:"workspace"`
	Tab *struct {
		TabID string `json:"tab_id"`
	} `json:"tab"`
	Pane *struct {
		PaneID string `json:"pane_id"`
	} `json:"pane"`
}

// ActivePane identifies the Barad session (if any) running in the user's current
// Herdr pane or sibling pane in the same tab.
type ActivePane struct {
	WorkspaceID string
	TabID       string
	PaneID      string
	SessionID   string
}

// ParsePluginContext parses HERDR_PLUGIN_CONTEXT_JSON best-effort.
func ParsePluginContext(raw string) PluginContext {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return PluginContext{}
	}
	var pc PluginContext
	_ = json.Unmarshal([]byte(raw), &pc)
	if pc.WorkspaceID == "" && pc.Workspace != nil {
		pc.WorkspaceID = pc.Workspace.WorkspaceID
	}
	if pc.TabID == "" && pc.Tab != nil {
		pc.TabID = pc.Tab.TabID
	}
	if pc.PaneID == "" && pc.Pane != nil {
		pc.PaneID = pc.Pane.PaneID
	}
	return pc
}

// DetectActiveSession resolves the Barad session associated with the invoking
// Herdr pane (or a sibling Barad pane in the same tab, e.g. when invoked from a
// VM shell split beside a Barad tab).
func DetectActiveSession(snap Snapshot, envContextJSON, envPaneID, envTabID string) ActivePane {
	pc := ParsePluginContext(envContextJSON)
	paneID := firstNonEmpty(pc.PaneID, strings.TrimSpace(envPaneID), snap.FocusedPaneID)
	tabID := firstNonEmpty(pc.TabID, strings.TrimSpace(envTabID), snap.FocusedTabID)

	if paneID != "" {
		for _, p := range snap.Panes {
			if p.PaneID == paneID {
				if tabID == "" {
					tabID = p.TabID
				}
				if sid := strings.TrimSpace(p.Tokens["barad_session_id"]); sid != "" {
					return ActivePane{WorkspaceID: p.WorkspaceID, TabID: p.TabID, PaneID: p.PaneID, SessionID: sid}
				}
				break
			}
		}
	}
	if tabID != "" {
		for _, p := range snap.Panes {
			if p.TabID == tabID {
				if sid := strings.TrimSpace(p.Tokens["barad_session_id"]); sid != "" {
					return ActivePane{WorkspaceID: p.WorkspaceID, TabID: p.TabID, PaneID: p.PaneID, SessionID: sid}
				}
			}
		}
	}
	return ActivePane{WorkspaceID: firstNonEmpty(pc.WorkspaceID, snap.FocusedWorkspaceID), TabID: tabID, PaneID: paneID}
}

// ExtractSessionID extracts a Barad session ID from an app.barad.io URL,
// a barad:// URL, or a raw session ID/query.
func ExtractSessionID(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if strings.Contains(s, "://") {
		u, err := url.Parse(s)
		if err == nil {
			parts := strings.Split(strings.Trim(u.Path, "/"), "/")
			for i, part := range parts {
				if part == "sessions" && i+1 < len(parts) && parts[i+1] != "" {
					return parts[i+1]
				}
			}
			if u.Scheme == "barad" {
				if u.Host != "" && u.Host != "sessions" {
					return u.Host
				}
				if len(parts) > 0 && parts[0] != "" {
					return parts[0]
				}
			}
		}
	}
	return s
}

func projectIDOf(s wire.Session) string {
	if p := strings.TrimSpace(s.ProjectID); p != "" {
		return p
	}
	return defaultProjectID
}

func projectNameOf(projectID string, projects []wire.Project) string {
	if projectID == "" {
		projectID = defaultProjectID
	}
	for _, p := range projects {
		if p.ProjectID == projectID && strings.TrimSpace(p.Name) != "" {
			return sanitizeLabel(p.Name, "Default")
		}
	}
	if projectID == defaultProjectID {
		return "Default"
	}
	return sanitizeLabel(projectID, "Default")
}

func sessionLabel(s wire.Session) string {
	if n := strings.TrimSpace(s.Name); n != "" {
		return sanitizeLabel(n, s.SessionID)
	}
	return sanitizeLabel(s.SessionID, "Barad")
}

func sanitizeLabel(raw, fallback string) string {
	var b strings.Builder
	for _, r := range raw {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			b.WriteByte(' ')
			continue
		}
		b.WriteRune(r)
	}
	clean := strings.Join(strings.Fields(b.String()), " ")
	if clean == "" {
		clean = strings.TrimSpace(fallback)
	}
	if clean == "" {
		return "Barad"
	}
	if len(clean) <= maxLabelBytes {
		return clean
	}
	n := 0
	for i := range clean {
		_, sz := utf8.DecodeRuneInString(clean[i:])
		if i+sz > maxLabelBytes {
			break
		}
		n = i + sz
	}
	if n == 0 {
		return "Barad"
	}
	return strings.TrimSpace(clean[:n])
}

func findProjectWorkspace(snap Snapshot, projectID, projectName string) (Workspace, bool) {
	for _, w := range snap.Workspaces {
		if strings.TrimSpace(w.Tokens["barad_project_id"]) == projectID {
			return w, true
		}
	}
	for _, w := range snap.Workspaces {
		if strings.EqualFold(strings.TrimSpace(w.Label), projectName) {
			return w, true
		}
	}
	return Workspace{}, false
}

func findSessionPane(snap Snapshot, sessionID string) (Pane, bool) {
	for _, p := range snap.Panes {
		if strings.TrimSpace(p.Tokens["barad_session_id"]) == sessionID {
			return p, true
		}
	}
	return Pane{}, false
}

// OpenSession focuses an already-open Barad session pane in Herdr (reconciling
// its tab label and project workspace if changed), or creates a tab in the
// session's project workspace and runs `barad --single <sessionID>`.
func OpenSession(ctx context.Context, hc *Client, sess wire.Session, projects []wire.Project, focus bool) error {
	snap, err := hc.Snapshot(ctx)
	if err != nil {
		return err
	}
	pid := projectIDOf(sess)
	pname := projectNameOf(pid, projects)
	title := sessionLabel(sess)

	// 1. Existing open pane for this session -> focus + reconcile label/project.
	if existing, ok := findSessionPane(snap, sess.SessionID); ok {
		ws, hasTarget := findProjectWorkspace(snap, pid, pname)
		if !hasTarget {
			created, err := hc.CreateWorkspace(ctx, pname, pid)
			if err != nil {
				return err
			}
			ws = created.Workspace
			// Close the unused initial tab once we move the existing pane into this workspace.
			if err := hc.MovePaneToNewTab(ctx, existing.PaneID, ws.WorkspaceID, title, focus); err != nil {
				return err
			}
			if created.Tab.TabID != "" {
				_ = hc.CloseTab(ctx, created.Tab.TabID)
			}
			_ = hc.TagPane(ctx, existing.PaneID, sess.SessionID, pid)
			return nil
		}
		if ws.WorkspaceID != existing.WorkspaceID {
			if err := hc.MovePaneToNewTab(ctx, existing.PaneID, ws.WorkspaceID, title, focus); err != nil {
				return err
			}
			_ = hc.TagPane(ctx, existing.PaneID, sess.SessionID, pid)
			return nil
		}
		_ = hc.RenameTab(ctx, existing.TabID, title)
		if focus {
			if err := hc.FocusWorkspace(ctx, existing.WorkspaceID); err != nil {
				return err
			}
			return hc.FocusTab(ctx, existing.TabID)
		}
		return nil
	}

	// 2. Not open yet -> reuse or create project workspace, launch `barad --single <id>`.
	var targetWS, targetTab, targetPane string
	if ws, ok := findProjectWorkspace(snap, pid, pname); ok {
		targetWS = ws.WorkspaceID
		if strings.TrimSpace(ws.Tokens["barad_project_id"]) != pid {
			_ = hc.TagWorkspace(ctx, ws.WorkspaceID, pid)
		}
		created, err := hc.CreateTab(ctx, targetWS, title)
		if err != nil {
			return err
		}
		targetTab = created.Tab.TabID
		targetPane = created.RootPane.PaneID
	} else {
		created, err := hc.CreateWorkspace(ctx, pname, pid)
		if err != nil {
			return err
		}
		targetWS = created.Workspace.WorkspaceID
		targetTab = created.Tab.TabID
		targetPane = created.RootPane.PaneID
		_ = hc.RenameTab(ctx, targetTab, title)
	}

	if targetPane == "" {
		return fmt.Errorf("herdr did not return a pane id for %s", sess.SessionID)
	}
	_ = hc.TagPane(ctx, targetPane, sess.SessionID, pid)
	cmd := fmt.Sprintf("barad --single %s", shellQuote(sess.SessionID))
	if err := hc.RunInPane(ctx, targetPane, cmd); err != nil {
		return err
	}
	if focus {
		if err := hc.FocusWorkspace(ctx, targetWS); err != nil {
			return err
		}
		return hc.FocusTab(ctx, targetTab)
	}
	return nil
}

// OpenShell splits the target pane right and launches `barad shell <sessionID>`.
func OpenShell(ctx context.Context, hc *Client, paneID, sessionID, direction string) error {
	splitPane, err := hc.SplitPane(ctx, paneID, direction)
	if err != nil {
		return err
	}
	cmd := fmt.Sprintf("barad shell %s", shellQuote(sessionID))
	return hc.RunInPane(ctx, splitPane.PaneID, cmd)
}

// OpenAgentLogin splits the target pane right and runs `barad login-agent <sessionID>`.
func OpenAgentLogin(ctx context.Context, hc *Client, paneID, sessionID string) error {
	splitPane, err := hc.SplitPane(ctx, paneID, "right")
	if err != nil {
		return err
	}
	cmd := fmt.Sprintf("barad login-agent %s", shellQuote(sessionID))
	return hc.RunInPane(ctx, splitPane.PaneID, cmd)
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
