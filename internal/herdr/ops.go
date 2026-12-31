package herdr

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/barad-io/barad/internal/sessionutil"
	"github.com/barad-io/barad/wire"
)

const (
	defaultProjectID = wire.DefaultProjectID
	maxLabelBytes    = 128
)

// sessionIDArgRe restricts session IDs passed to Herdr panes, shell commands,
// and resume args to safe identifier characters across POSIX, fish, nushell,
// PowerShell, and cmd.exe (no quotes, backslashes, whitespace, or leading '-').
var sessionIDArgRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)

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
			if sid := strings.TrimSpace(u.Query().Get("session")); sid != "" {
				return sid
			}
			if u.Scheme == "barad" {
				parts := strings.Split(strings.Trim(u.Path, "/"), "/")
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
	if strings.TrimSpace(fallback) == "" {
		fallback = "Barad"
	}
	return sessionutil.SanitizeLabel(raw, fallback, maxLabelBytes)
}

// SpaceLabel returns the Herdr workspace label for a Barad session.
func SpaceLabel(s wire.Session) string {
	return "☁  " + sessionLabel(s)
}

// TabLabel returns the Herdr tab label for a Barad session.
func TabLabel(s wire.Session) string {
	if h := strings.TrimSpace(s.HarnessID()); h != "" {
		clean := strings.TrimLeft(sanitizeLabel(h, "barad"), "-")
		clean = strings.TrimSpace(clean)
		if clean != "" {
			return clean
		}
	}
	return "barad"
}

func findSessionPane(snap Snapshot, sessionID string) (Pane, bool) {
	for _, p := range snap.Panes {
		if strings.TrimSpace(p.Tokens["barad_session_id"]) == sessionID {
			return p, true
		}
	}
	return Pane{}, false
}

// ValidSessionIDArg reports whether s is a safe Barad session identifier that
// cannot inject flags or shell metacharacters in any host shell (including fish).
func ValidSessionIDArg(s string) bool {
	return sessionIDArgRe.MatchString(s)
}

func validDirection(dir string) (string, error) {
	dir = strings.ToLower(strings.TrimSpace(dir))
	if dir == "" {
		return "right", nil
	}
	switch dir {
	case "left", "right", "up", "down":
		return dir, nil
	default:
		return "", fmt.Errorf("invalid split direction %q (must be left, right, up, or down)", dir)
	}
}

// OpenSession maps each Barad cloud VM session 1:1 to its own Herdr workspace
// (space), mirroring Herdr's per-worktree isolation model. If the session is
// already open, it reconciles the space/tab labels and focuses it; otherwise
// it creates a dedicated space labeled "☁ <session>" and runs `barad --single`.
func OpenSession(ctx context.Context, hc *Client, sess wire.Session, focus bool) error {
	if !ValidSessionIDArg(sess.SessionID) {
		return fmt.Errorf("invalid Barad session id %q", sess.SessionID)
	}
	snap, err := hc.Snapshot(ctx)
	if err != nil {
		return err
	}
	pid := sessionutil.ProjectOf(sess)
	wsLabel := SpaceLabel(sess)
	tLabel := TabLabel(sess)

	// 1. Existing open pane for this session -> reconcile labels & focus.
	if existing, ok := findSessionPane(snap, sess.SessionID); ok {
		_ = hc.RenameWorkspace(ctx, existing.WorkspaceID, wsLabel)
		_ = hc.TagWorkspace(ctx, existing.WorkspaceID, sess.SessionID, pid)
		_ = hc.RenameTab(ctx, existing.TabID, tLabel)
		_ = hc.TagPane(ctx, existing.PaneID, sess.SessionID, pid)
		if focus {
			if err := hc.FocusWorkspace(ctx, existing.WorkspaceID); err != nil {
				return err
			}
			return hc.FocusTab(ctx, existing.TabID)
		}
		return nil
	}

	// 2. Not open yet -> create a dedicated cloud VM space and launch `barad --single <id>`.
	created, err := hc.CreateWorkspace(ctx, wsLabel, sess.SessionID, pid)
	if err != nil {
		return err
	}
	targetWS := created.Workspace.WorkspaceID
	targetTab := created.Tab.TabID
	targetPane := created.RootPane.PaneID
	if targetPane == "" {
		return fmt.Errorf("herdr did not return a pane id for %s", sess.SessionID)
	}
	_ = hc.RenameTab(ctx, targetTab, tLabel)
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

// OpenShell opens a direct plugin-owned split pane running `barad herdr run-shell`
// (no intermediate local shell process), scoped to the target session's cloud VM.
func OpenShell(ctx context.Context, hc *Client, paneID, sessionID, direction string) error {
	if !ValidSessionIDArg(sessionID) {
		return fmt.Errorf("invalid Barad session id %q", sessionID)
	}
	dir, err := validDirection(direction)
	if err != nil {
		return err
	}
	return hc.OpenSplitPluginPane(ctx, "barad.cloud", "shell", paneID, dir, []string{"BARAD_HERDR_SESSION=" + sessionID})
}

// OpenAgentLogin splits the target pane right and runs `barad login-agent <sessionID>`.
func OpenAgentLogin(ctx context.Context, hc *Client, paneID, sessionID string) error {
	if !ValidSessionIDArg(sessionID) {
		return fmt.Errorf("invalid Barad session id %q", sessionID)
	}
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
