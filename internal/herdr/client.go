// Package herdr integrates Barad with the Herdr terminal workspace manager:
// session-to-workspace/tab routing, context-aware VM shell splits, link
// opening, and a floating Bubble Tea popup palette invoked from Herdr plugins.
package herdr

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/barad-io/barad/internal/sessionutil"
)

func safeFlagArg(s, fallback string, maxBytes int) string {
	clean := sessionutil.SanitizeLabel(s, fallback, maxBytes)
	if strings.HasPrefix(clean, "-") {
		clean = "· " + clean
	}
	return clean
}

// Runner executes one herdr CLI invocation and returns stdout bytes.
type Runner func(ctx context.Context, args ...string) ([]byte, error)

// Client calls the local Herdr CLI (`HERDR_BIN_PATH` or `herdr` on PATH).
type Client struct {
	run Runner
	seq atomic.Int64
}

// NewClient constructs a Client bound to the active Herdr binary.
func NewClient() (*Client, error) {
	bin := FindBinary()
	if bin == "" {
		return nil, errors.New("herdr binary not found (set HERDR_BIN_PATH or install herdr on PATH)")
	}
	return NewClientWithRunner(func(ctx context.Context, args ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, bin, args...)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			msg := strings.TrimSpace(stderr.String())
			if msg == "" {
				msg = strings.TrimSpace(stdout.String())
			}
			if msg != "" {
				return nil, fmt.Errorf("herdr %s: %s", strings.Join(args, " "), msg)
			}
			return nil, fmt.Errorf("herdr %s: %w", strings.Join(args, " "), err)
		}
		return stdout.Bytes(), nil
	}), nil
}

// NewClientWithRunner constructs a Client backed by a custom Runner (for tests).
func NewClientWithRunner(run Runner) *Client {
	c := &Client{run: run}
	c.seq.Store(time.Now().UnixMicro())
	return c
}

// FindBinary locates the active Herdr binary via HERDR_BIN_PATH or PATH.
func FindBinary() string {
	if p := strings.TrimSpace(os.Getenv("HERDR_BIN_PATH")); p != "" {
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			return p
		}
	}
	bin, err := exec.LookPath("herdr")
	if err != nil {
		return ""
	}
	return bin
}

func (c *Client) nextSeq() string {
	return strconv.FormatInt(c.seq.Add(1), 10)
}

type Workspace struct {
	WorkspaceID string            `json:"workspace_id"`
	Label       string            `json:"label"`
	ActiveTabID string            `json:"active_tab_id"`
	Focused     bool              `json:"focused"`
	TabCount    int               `json:"tab_count"`
	PaneCount   int               `json:"pane_count"`
	Tokens      map[string]string `json:"tokens"`
}

type Tab struct {
	TabID       string `json:"tab_id"`
	WorkspaceID string `json:"workspace_id"`
	Label       string `json:"label"`
	Focused     bool   `json:"focused"`
	PaneCount   int    `json:"pane_count"`
}

type Pane struct {
	PaneID      string            `json:"pane_id"`
	TabID       string            `json:"tab_id"`
	WorkspaceID string            `json:"workspace_id"`
	Label       string            `json:"label"`
	Agent       string            `json:"agent"`
	AgentStatus string            `json:"agent_status"`
	Focused     bool              `json:"focused"`
	Tokens      map[string]string `json:"tokens"`
}

type Snapshot struct {
	FocusedWorkspaceID string      `json:"focused_workspace_id"`
	FocusedTabID       string      `json:"focused_tab_id"`
	FocusedPaneID      string      `json:"focused_pane_id"`
	Workspaces         []Workspace `json:"workspaces"`
	Tabs               []Tab       `json:"tabs"`
	Panes              []Pane      `json:"panes"`
}

type WorkspaceCreated struct {
	Workspace Workspace `json:"workspace"`
	Tab       Tab       `json:"tab"`
	RootPane  Pane      `json:"root_pane"`
}

type PaneInfo struct {
	Pane Pane `json:"pane"`
}

func (c *Client) Snapshot(ctx context.Context) (Snapshot, error) {
	raw, err := c.run(ctx, "api", "snapshot")
	if err != nil {
		return Snapshot{}, err
	}
	var env struct {
		Result struct {
			Snapshot Snapshot `json:"snapshot"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return Snapshot{}, fmt.Errorf("parse herdr snapshot: %w", err)
	}
	return env.Result.Snapshot, nil
}

func (c *Client) CreateWorkspace(ctx context.Context, label, sessionID, projectID string) (WorkspaceCreated, error) {
	raw, err := c.run(ctx, "workspace", "create", "--label", safeFlagArg(label, "Barad", 128), "--no-focus")
	if err != nil {
		return WorkspaceCreated{}, err
	}
	var env struct {
		Result WorkspaceCreated `json:"result"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return WorkspaceCreated{}, fmt.Errorf("parse herdr workspace create: %w", err)
	}
	if env.Result.Workspace.WorkspaceID != "" && (sessionID != "" || projectID != "") {
		_ = c.TagWorkspace(ctx, env.Result.Workspace.WorkspaceID, sessionID, projectID)
	}
	return env.Result, nil
}

func (c *Client) TagWorkspace(ctx context.Context, wsID, sessionID, projectID string) error {
	args := []string{"workspace", "report-metadata", wsID, "--source", "barad"}
	if sid := sessionutil.SanitizeLine(sessionID, 128); sid != "" {
		args = append(args, "--token", "barad_session_id="+sid)
	}
	if pid := sessionutil.SanitizeLine(projectID, 128); pid != "" {
		args = append(args, "--token", "barad_project_id="+pid)
	}
	args = append(args, "--seq", c.nextSeq())
	_, err := c.run(ctx, args...)
	return err
}

func (c *Client) RenameWorkspace(ctx context.Context, wsID, label string) error {
	_, err := c.run(ctx, "workspace", "rename", wsID, safeFlagArg(label, "Barad", 128))
	return err
}

func (c *Client) CloseWorkspace(ctx context.Context, wsID string) error {
	_, err := c.run(ctx, "workspace", "close", wsID)
	return err
}

func (c *Client) RenameTab(ctx context.Context, tabID, label string) error {
	_, err := c.run(ctx, "tab", "rename", tabID, safeFlagArg(label, "barad", 64))
	return err
}

func (c *Client) FocusWorkspace(ctx context.Context, wsID string) error {
	_, err := c.run(ctx, "workspace", "focus", wsID)
	return err
}

func (c *Client) FocusTab(ctx context.Context, tabID string) error {
	_, err := c.run(ctx, "tab", "focus", tabID)
	return err
}

func (c *Client) SplitPane(ctx context.Context, paneID, direction string) (Pane, error) {
	dir, err := validDirection(direction)
	if err != nil {
		return Pane{}, err
	}
	raw, err := c.run(ctx, "pane", "split", paneID, "--direction", dir, "--focus")
	if err != nil {
		return Pane{}, err
	}
	var env struct {
		Result PaneInfo `json:"result"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return Pane{}, fmt.Errorf("parse herdr pane split: %w", err)
	}
	return env.Result.Pane, nil
}

func (c *Client) RunInPane(ctx context.Context, paneID, command string) error {
	_, err := c.run(ctx, "pane", "run", paneID, command)
	return err
}

func (c *Client) TagPane(ctx context.Context, paneID, sessionID, projectID string) error {
	return c.ReportPaneMetadata(ctx, paneID, sessionID, projectID, "")
}

func (c *Client) ReportPaneMetadata(ctx context.Context, paneID, sessionID, projectID, displayAgent string) error {
	args := []string{"pane", "report-metadata", paneID, "--source", "barad"}
	if displayAgent != "" {
		args = append(args, "--display-agent", safeFlagArg(displayAgent, "barad", 64))
	}
	args = append(args, "--token", "barad_session_id="+sessionutil.SanitizeLine(sessionID, 128))
	if pid := sessionutil.SanitizeLine(projectID, 128); pid != "" {
		args = append(args, "--token", "barad_project_id="+pid)
	}
	args = append(args, "--seq", c.nextSeq())
	_, err := c.run(ctx, args...)
	return err
}

func (c *Client) ClearPaneMetadata(ctx context.Context, paneID string) error {
	_, err := c.run(ctx, "pane", "report-metadata", paneID, "--source", "barad",
		"--clear-display-agent", "--clear-token", "barad_session_id", "--clear-token", "barad_project_id",
		"--seq", c.nextSeq())
	return err
}

func (c *Client) ReportAgent(ctx context.Context, paneID, agent, state, sessionID, message string, resumeArgs []string) error {
	args := []string{
		"pane", "report-agent", paneID,
		"--source", "barad",
		"--agent", safeFlagArg(agent, "barad", 64),
		"--state", state,
		"--seq", c.nextSeq(),
		"--agent-session-id", sessionID,
	}
	if message != "" {
		args = append(args, "--message", safeFlagArg(message, "Barad", 256))
	}
	if len(resumeArgs) > 0 {
		args = append(args, "--")
		args = append(args, resumeArgs...)
	}
	_, err := c.run(ctx, args...)
	return err
}

func (c *Client) ReleaseAgent(ctx context.Context, paneID, agent string) error {
	_, err := c.run(ctx, "pane", "release-agent", paneID, "--source", "barad", "--agent", safeFlagArg(agent, "barad", 64), "--seq", c.nextSeq())
	return err
}

func (c *Client) Notify(ctx context.Context, title, body string) error {
	args := []string{"notification", "show", safeFlagArg(title, "Barad", 128)}
	if clean := strings.TrimLeft(sessionutil.SanitizeLine(body, 256), "- \t"); clean != "" {
		args = append(args, "--body", clean)
	}
	_, err := c.run(ctx, args...)
	return err
}

func (c *Client) OpenPluginPane(ctx context.Context, pluginID, entrypoint string) error {
	_, err := c.run(ctx, "plugin", "pane", "open", "--plugin", pluginID, "--entrypoint", entrypoint)
	return err
}

func (c *Client) OpenSplitPluginPane(ctx context.Context, pluginID, entrypoint, targetPane, direction string, env []string) error {
	dir, err := validDirection(direction)
	if err != nil {
		return err
	}
	args := []string{
		"plugin", "pane", "open",
		"--plugin", pluginID,
		"--entrypoint", entrypoint,
		"--placement", "split",
		"--target-pane", targetPane,
		"--direction", dir,
		"--focus",
	}
	for _, kv := range env {
		args = append(args, "--env", kv)
	}
	_, err = c.run(ctx, args...)
	return err
}
