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
)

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

type TabCreated struct {
	Tab      Tab  `json:"tab"`
	RootPane Pane `json:"root_pane"`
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

func (c *Client) CreateWorkspace(ctx context.Context, label, projectID string) (WorkspaceCreated, error) {
	raw, err := c.run(ctx, "workspace", "create", "--label", label, "--no-focus")
	if err != nil {
		return WorkspaceCreated{}, err
	}
	var env struct {
		Result WorkspaceCreated `json:"result"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return WorkspaceCreated{}, fmt.Errorf("parse herdr workspace create: %w", err)
	}
	if env.Result.Workspace.WorkspaceID != "" && projectID != "" {
		_ = c.TagWorkspace(ctx, env.Result.Workspace.WorkspaceID, projectID)
	}
	return env.Result, nil
}

func (c *Client) TagWorkspace(ctx context.Context, wsID, projectID string) error {
	_, err := c.run(ctx, "workspace", "report-metadata", wsID, "--source", "barad", "--token", "barad_project_id="+projectID, "--seq", c.nextSeq())
	return err
}

func (c *Client) CreateTab(ctx context.Context, wsID, label string) (TabCreated, error) {
	raw, err := c.run(ctx, "tab", "create", "--workspace", wsID, "--label", label, "--no-focus")
	if err != nil {
		return TabCreated{}, err
	}
	var env struct {
		Result TabCreated `json:"result"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return TabCreated{}, fmt.Errorf("parse herdr tab create: %w", err)
	}
	return env.Result, nil
}

func (c *Client) RenameTab(ctx context.Context, tabID, label string) error {
	_, err := c.run(ctx, "tab", "rename", tabID, label)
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

func (c *Client) CloseTab(ctx context.Context, tabID string) error {
	_, err := c.run(ctx, "tab", "close", tabID)
	return err
}

func (c *Client) MovePaneToNewTab(ctx context.Context, paneID, wsID, label string, focus bool) error {
	args := []string{"pane", "move", paneID, "--new-tab", "--workspace", wsID, "--label", label}
	if focus {
		args = append(args, "--focus")
	} else {
		args = append(args, "--no-focus")
	}
	_, err := c.run(ctx, args...)
	return err
}

func (c *Client) SplitPane(ctx context.Context, paneID, direction string) (Pane, error) {
	if direction == "" {
		direction = "right"
	}
	raw, err := c.run(ctx, "pane", "split", paneID, "--direction", direction, "--focus")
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
	args := []string{"pane", "report-metadata", paneID, "--source", "barad", "--token", "barad_session_id=" + sessionID}
	if projectID != "" {
		args = append(args, "--token", "barad_project_id="+projectID)
	}
	args = append(args, "--seq", c.nextSeq())
	_, err := c.run(ctx, args...)
	return err
}

func (c *Client) Notify(ctx context.Context, title, body string) error {
	args := []string{"notification", "show", title}
	if strings.TrimSpace(body) != "" {
		args = append(args, "--body", body)
	}
	_, err := c.run(ctx, args...)
	return err
}

func (c *Client) OpenPluginPane(ctx context.Context, pluginID, entrypoint string) error {
	_, err := c.run(ctx, "plugin", "pane", "open", "--plugin", pluginID, "--entrypoint", entrypoint)
	return err
}
