package tui

import (
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/barad-io/barad/internal/api"
	"github.com/barad-io/barad/internal/fakeapi"
	"github.com/barad-io/barad/internal/prefs"
	"github.com/barad-io/barad/wire"
)

func setupApp(t *testing.T, opts Options) (*app, *fakeapi.API) {
	t.Helper()
	f := fakeapi.New(0)
	t.Cleanup(f.Srv.Close)
	open := OpenURL
	OpenURL = func(string) error { return nil }
	t.Cleanup(func() { OpenURL = open })
	c := f.SignIn(t, t.TempDir())
	a := newApp(c, opts)
	a.w, a.h = 100, 32
	// Drive initial commands synchronously.
	runCmd(a, a.list())
	if a.conv != nil && a.sb.isClearing() {
		_, next := a.Update(scrollbackClearedMsg{id: a.conv.id, gen: a.sb.gen})
		runCmd(a, next)
	}
	if a.sb.phase == sbShrinking {
		_, next := a.Update(flushPendingMsg{gen: a.sb.gen})
		runCmd(a, next)
	}
	runCmd(a, a.loadAgents())
	runCmd(a, a.loadProjects())
	return a, f
}

func runCmd(a *app, cmd tea.Cmd) []tea.Msg {
	if cmd == nil {
		return nil
	}
	msg := cmd()
	if msg == nil {
		return nil
	}
	if batch, ok := msg.(tea.BatchMsg); ok {
		var out []tea.Msg
		for _, c := range batch {
			out = append(out, runCmd(a, c)...)
		}
		return out
	}
	_, next := a.Update(msg)
	out := []tea.Msg{msg}
	if next != nil {
		// Avoid infinite tick loops.
		if _, isTick := msg.(tickMsg); !isTick {
			out = append(out, runCmd(a, next)...)
		}
	}
	return out
}

func press(s string) tea.KeyPressMsg {
	switch s {
	case "enter":
		return tea.KeyPressMsg{Code: tea.KeyEnter}
	case "esc":
		return tea.KeyPressMsg{Code: tea.KeyEscape}
	case "tab":
		return tea.KeyPressMsg{Code: tea.KeyTab}
	case "up":
		return tea.KeyPressMsg{Code: tea.KeyUp}
	case "down":
		return tea.KeyPressMsg{Code: tea.KeyDown}
	case "left":
		return tea.KeyPressMsg{Code: tea.KeyLeft}
	case "right":
		return tea.KeyPressMsg{Code: tea.KeyRight}
	case "pgup":
		return tea.KeyPressMsg{Code: tea.KeyPgUp}
	case "pgdown":
		return tea.KeyPressMsg{Code: tea.KeyPgDown}
	case "home":
		return tea.KeyPressMsg{Code: tea.KeyHome}
	case "end":
		return tea.KeyPressMsg{Code: tea.KeyEnd}
	case "space":
		return tea.KeyPressMsg{Code: tea.KeySpace, Text: " "}
	case "backspace":
		return tea.KeyPressMsg{Code: tea.KeyBackspace}
	case "ctrl+p":
		return tea.KeyPressMsg{Code: 'p', Mod: tea.ModCtrl}
	case "ctrl+t":
		return tea.KeyPressMsg{Code: 't', Mod: tea.ModCtrl}
	case "ctrl+n":
		return tea.KeyPressMsg{Code: 'n', Mod: tea.ModCtrl}
	case "ctrl+r":
		return tea.KeyPressMsg{Code: 'r', Mod: tea.ModCtrl}
	case "ctrl+c":
		return tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl}
	case "ctrl+d":
		return tea.KeyPressMsg{Code: 'd', Mod: tea.ModCtrl}
	}
	r := []rune(s)
	return tea.KeyPressMsg{Code: r[0], Text: s}
}

func typeStr(a *app, s string) {
	for _, r := range s {
		_, cmd := a.Update(press(string(r)))
		runCmd(a, cmd)
	}
}

func TestPrimaryBufferInlineAndNoMouseCapture(t *testing.T) {
	a, _ := setupApp(t, Options{SessionQuery: "checkout"})
	if a.conv == nil || a.conv.id != "ses_checkout" {
		t.Fatalf("expected direct attach to ses_checkout, got %+v", a.conv)
	}
	v := a.View()
	if v.AltScreen {
		t.Fatal("TUI must run in primary buffer (AltScreen=false), not alternate screen")
	}
	if v.MouseMode != tea.MouseModeNone {
		t.Fatalf("TUI must not capture mouse (got %v)", v.MouseMode)
	}
	if !strings.Contains(v.WindowTitle, "Fix the flaky checkout test") {
		t.Fatalf("unexpected window title: %q", v.WindowTitle)
	}
	plain := ansi.Strip(v.Content)
	if !strings.Contains(plain, "Fix the flaky checkout test") || !strings.Contains(plain, "claude/claude-opus-5/high") || !strings.Contains(plain, "ctx 30%") || !strings.Contains(plain, "idle") {
		t.Fatalf("footer missing expected metadata:\n%s", plain)
	}
	// Settled blocks should have been committed cleanly to primary scrollback.
	if len(a.sb.committed) == 0 {
		t.Fatal("expected settled blocks to be committed via tea.Println")
	}
}

func TestV2InPlaceStreamingMergeAndFileChange(t *testing.T) {
	c := newConversation(wire.Session{
		SessionID: "ses_1", Agent: "codex", RuntimeVersion: 2, Model: "gpt-5.5", CurrentTurnID: "t1",
	})
	// First sync: streaming text item at seq 2 + file_change array tool call at seq 3.
	c.applySync(&api.Sync{
		Session: c.session,
		Items: []wire.TranscriptItem{
			{Sequence: 1, Kind: wire.ItemKindUser, Payload: json.RawMessage(`{"text":"Fix bug"}`), CreatedAt: time.Now()},
			{Sequence: 2, TurnID: "t1", Kind: wire.ItemKindAssistant, Payload: json.RawMessage(`{"text":"Hello"}`), Streaming: true, CreatedAt: time.Now()},
			{Sequence: 3, TurnID: "t1", Kind: wire.ItemKindToolCall, ToolCallID: "tc1", Payload: json.RawMessage(`{"kind":"file_change","arguments":[{"path":"main.go","kind":"update"}]}`), CreatedAt: time.Now()},
			{Sequence: 4, TurnID: "t1", Kind: wire.ItemKindToolResult, ToolCallID: "tc1", Payload: json.RawMessage(`{"result":{"outcome":"success","output":"@@ -1 +1 @@\n-old\n+new"}}`), CreatedAt: time.Now()},
		},
		TranscriptNextCursor: 1,
	})
	blks := c.blocks()
	if len(blks) != 2 || blks[0].moving || !blks[1].moving {
		t.Fatalf("expected 1 settled user block + 1 live moving turn block, got %+v", blks)
	}
	// Second sync: SAME sequence 2 updated in place with more streamed text, then settled.
	c.session.CurrentTurnID = ""
	c.applySync(&api.Sync{
		Session: c.session,
		Turns:   []wire.Turn{{TurnID: "t1", Status: wire.TurnStatusCompleted, CompletedAt: time.Now()}},
		Items: []wire.TranscriptItem{
			{Sequence: 2, TurnID: "t1", Kind: wire.ItemKindAssistant, Payload: json.RawMessage(`{"text":"Hello world, all fixed!"}`), Streaming: false, CreatedAt: time.Now()},
		},
		TranscriptNextCursor: 4,
	})
	blks = c.blocks()
	if blks[1].moving {
		t.Fatal("expected settled turn block to stop moving")
	}
	rendered := ansi.Strip(strings.Join(renderExchange(c, blks[1].ex, 90, prefs.WorkFull, 0, time.Now(), ""), "\n"))
	if !strings.Contains(rendered, "Hello world, all fixed!") {
		t.Fatalf("in-place streaming update at seq 2 was dropped:\n%s", rendered)
	}
	if !strings.Contains(rendered, "file_change main.go (update)") || !strings.Contains(rendered, "+new") {
		t.Fatalf("expected file_change array args + patch diff:\n%s", rendered)
	}
}

func TestOSC7501PerPaneStatusLifecycle(t *testing.T) {
	var st statusTracker
	// Working
	c := newConversation(wire.Session{SessionID: "s1", Name: "API work", Agent: "claude", RuntimeVersion: 2, CurrentTurnID: "t1"})
	ps := st.compute(c)
	if ps.State != ansi.ProgramStateWorking || ps.App != "barad" || ps.Title != "API work" {
		t.Fatalf("working status = %+v", ps)
	}
	// Auth Gate -> blocked:auth
	unauth := false
	c.session.CurrentTurnID = ""
	c.session.AgentAuthenticated = &unauth
	ps = st.compute(c)
	if ps.State != ansi.ProgramStateBlocked || ps.Kind != ansi.ProgramStatusKindAuth {
		t.Fatalf("auth blocked status = %+v", ps)
	}
	// Completed -> done, then ackUserInput -> idle
	auth := true
	c.session.AgentAuthenticated = &auth
	c.session.LatestTerminalTurnID = "t1"
	c.session.LatestTerminalTurnStatus = wire.TurnStatusCompleted
	st.markTurnCompleted("t1")
	if ps = st.compute(c); ps.State != ansi.ProgramStateDone {
		t.Fatalf("done status = %+v", ps)
	}
	st.ackUserInput()
	if ps = st.compute(c); ps.State != ansi.ProgramStateIdle {
		t.Fatalf("idle status after ack = %+v", ps)
	}
	// Failed -> error
	c.session.LatestTerminalTurnStatus = wire.TurnStatusFailed
	if ps = st.compute(c); ps.State != ansi.ProgramStateError {
		t.Fatalf("error status = %+v", ps)
	}
}

func TestSlashCommandsAndOverlays(t *testing.T) {
	a, _ := setupApp(t, Options{})
	// Default launch opens fuzzy session picker.
	if _, ok := a.ov.(*pickerOverlay); !ok {
		t.Fatalf("expected pickerOverlay on default launch, got %T", a.ov)
	}
	pickerView := ansi.Strip(a.View().Content)
	if !strings.Contains(pickerView, "Fix the flaky checkout test") || !strings.Contains(pickerView, "+ New session") {
		t.Fatalf("picker missing sessions or + New session:\n%s", pickerView)
	}
	// Filter and attach to Codex session ("Upgrade the payments SDK").
	typeStr(a, "payments")
	_, cmd := a.Update(press("enter"))
	runCmd(a, cmd)
	if a.conv == nil || a.conv.id != "ses_sdk" {
		t.Fatalf("expected attach to ses_sdk, got %+v", a.conv)
	}

	// Open /model overlay and verify Codex fast_mode + custom model ID appear.
	typeStr(a, "/model")
	_, cmd = a.Update(press("enter"))
	runCmd(a, cmd)
	modelView := ansi.Strip(a.View().Content)
	if !strings.Contains(modelView, "Model & Reasoning") || !strings.Contains(modelView, "Codex fast mode") || !strings.Contains(modelView, "Custom model ID") {
		t.Fatalf("/model overlay missing expected options:\n%s", modelView)
	}
	_, _ = a.Update(press("esc"))

	// Open /new modal and verify harnesses (and that machine size picker is removed).
	typeStr(a, "/new")
	_, cmd = a.Update(press("enter"))
	runCmd(a, cmd)
	newView := ansi.Strip(a.View().Content)
	if !strings.Contains(newView, "New session") || !strings.Contains(newView, "Harness") || strings.Contains(newView, "Size") {
		t.Fatalf("/new overlay unexpected fields:\n%s", newView)
	}
	_, _ = a.Update(press("esc"))

	// Test /settings, /tools, /projects, /usage, /billing, /account, /files.
	for _, slash := range []string{"/settings", "/tools", "/projects", "/usage", "/billing", "/account", "/files"} {
		typeStr(a, slash)
		_, cmd = a.Update(press("enter"))
		runCmd(a, cmd)
		if a.ov == nil {
			t.Fatalf("%s did not open overlay", slash)
		}
		// Render at narrow Rex split width (34 cols) to verify zero panics & graceful truncation.
		a.w = 34
		_ = a.View()
		a.w = 100
		_, _ = a.Update(press("esc"))
	}
}

func TestAuthGateBannerAndQueuedPrompt(t *testing.T) {
	a, _ := setupApp(t, Options{SessionQuery: "checkout"})
	unauth := false
	a.conv.session.AgentAuthenticated = &unauth
	a.conv.session.CurrentTurnID = ""
	a.conv.pending = []api.PendingMessage{{RequestID: "r1", Text: "Run tests after login", Kind: "inbox"}}
	plain := ansi.Strip(a.View().Content)
	if !strings.Contains(plain, "Sign-in required") || !strings.Contains(plain, "/login") {
		t.Fatalf("expected Auth Gate banner:\n%s", plain)
	}
	if !strings.Contains(plain, "Waiting for sign-in · will run automatically") {
		t.Fatalf("expected queued prompt banner:\n%s", plain)
	}
	if !strings.Contains(plain, "sign-in") {
		t.Fatalf("expected footer sign-in required state:\n%s", plain)
	}
}

func TestPickerGroupsCtrlRReadToggleAndDefaultModelDisplay(t *testing.T) {
	a, _ := setupApp(t, Options{})
	// Inject a discovered model on agy ("gemini-4-neon") with DefaultModel="default".
	a.agents = append(a.agents[:3], wire.AgentSpec{
		ID: "agy", Label: "Antigravity", DefaultModel: "default",
		Models: []wire.AgentModelSpec{
			{ID: "default", Label: "CLI Default", SupportsReasoningEffort: true, Efforts: []wire.ReasoningEffort{"low", "high"}, DefaultEffort: "high"},
			{ID: "gemini-4-neon", Label: "Gemini 4 Neon", SupportsReasoningEffort: true, Efforts: []wire.ReasoningEffort{"low", "high"}, DefaultEffort: "high"},
		},
	})

	// 1. Picker shows explicit group headers so sort order is obvious.
	pickerView := ansi.Strip(a.View().Content)
	if !strings.Contains(pickerView, "NEEDS YOU") || !strings.Contains(pickerView, "RUNNING") || !strings.Contains(pickerView, "RESTING") {
		t.Fatalf("picker missing explicit group headers:\n%s", pickerView)
	}

	// 2. Pressing Space types a space into the filter box (does NOT toggle read/unread).
	p := a.ov.(*pickerOverlay)
	rows := p.filtered(a)
	p.sel = len(rows) - 1 // pick a RESTING session with a finished turn
	target := rows[p.sel]
	if api.Unread(target, a.prefs.Reviewed[target.SessionID]) {
		t.Fatalf("expected %s to start read", target.SessionID)
	}
	_, _ = a.Update(press("space"))
	if p.filter.Value() != " " {
		t.Fatalf("expected Space to insert into filter, got %q", p.filter.Value())
	}
	if api.Unread(target, a.prefs.Reviewed[target.SessionID]) {
		t.Fatalf("Space must not toggle read/unread on %s", target.SessionID)
	}
	_, _ = a.Update(press("backspace"))

	// 3. Ctrl+R toggles read/unread on the highlighted session (and works while filtering too).
	rows = p.filtered(a)
	for i, s := range rows {
		if s.SessionID == target.SessionID {
			p.sel = i
			break
		}
	}
	_, _ = a.Update(press("ctrl+r"))
	if !api.Unread(target, a.prefs.Reviewed[target.SessionID]) {
		t.Fatalf("expected Ctrl+R to mark %s unread", target.SessionID)
	}
	// Mark-all-read row appears when unread sessions exist and marks them read on Enter.
	pickerView = ansi.Strip(a.View().Content)
	if !strings.Contains(pickerView, "✓ Mark all read") {
		t.Fatalf("expected '✓ Mark all read' action row when unread sessions exist:\n%s", pickerView)
	}
	// Toggle it back read with Ctrl+R.
	rows = p.filtered(a)
	for i, s := range rows {
		if s.SessionID == target.SessionID {
			p.sel = i
			break
		}
	}
	_, _ = a.Update(press("ctrl+r"))
	if api.Unread(target, a.prefs.Reviewed[target.SessionID]) {
		t.Fatalf("expected second Ctrl+R to mark %s read again", target.SessionID)
	}
	// Mark all unread sessions read via the "✓ Mark all read" row.
	rows = p.filtered(a)
	p.sel = len(rows) + 1 // "+ New session" is len(rows), "✓ Mark all read" is len(rows)+1
	_, _ = a.Update(press("enter"))
	for _, s := range rows {
		if api.Unread(s, a.prefs.Reviewed[s.SessionID]) {
			t.Fatalf("expected '✓ Mark all read' to mark %s read", s.SessionID)
		}
	}

	// 4. Default model displays actual resolved model name in parentheses.
	a.ov = nil
	a.toast = ""
	a.conv = newConversation(wire.Session{
		SessionID: "ses_agy", Name: "Agy test", Agent: "agy", RuntimeVersion: 2, Model: "default", ReasoningEffort: "high", MachineStatus: wire.MachineStatusHydrated,
	})
	a.conv.initialized = true
	footer := ansi.Strip(a.View().Content)
	if !strings.Contains(footer, "agy/default (Gemini 4 Neon)/high") {
		t.Fatalf("footer did not show resolved default model:\n%s", footer)
	}
	// Verify clean 5-line inline chrome (no artificial bottom padding):
	// empty spacer, composer divider, composer prompt, empty line, status bar.
	lines := strings.Split(footer, "\n")
	if len(lines) != 5 || lines[0] != "" || !strings.HasPrefix(lines[1], "────") || lines[3] != "" {
		t.Fatalf("expected 5-line inline View() with single empty line above divider and between composer and status bar, got lines=%q", lines)
	}
	// Verify /model shows "CLI Default (Gemini 4 Neon)".
	a.openModelOverlay()
	modelView := ansi.Strip(a.View().Content)
	if !strings.Contains(modelView, "CLI Default (Gemini 4 Neon)") {
		t.Fatalf("/model did not show resolved default model in parens:\n%s", modelView)
	}
}

func TestLoadingIndicators(t *testing.T) {
	a, _ := setupApp(t, Options{SessionQuery: "checkout"})

	// 1. /new repo picker shows loading indicator while repos are fetching (NOT "No GitHub repositories connected").
	_ = a.openNewSession("")
	ns := a.ov.(*listOverlay)
	if !a.reposLoading {
		t.Fatal("expected openNewSession to start reposLoading")
	}
	for _, it := range ns.items {
		if it.label == "Repos" {
			_ = it.run(a)
			break
		}
	}
	repoView := ansi.Strip(a.View().Content)
	if !strings.Contains(repoView, "Loading GitHub repositories…") {
		t.Fatalf("expected repo loading indicator in /new:\n%s", repoView)
	}
	if strings.Contains(repoView, "No GitHub repositories connected") {
		t.Fatalf("must not show empty-repos message while still loading:\n%s", repoView)
	}

	// 2. /settings -> Git repositories shows loading indicator while fetching.
	_ = a.openSettingsOverlay()
	settingsView := ansi.Strip(a.View().Content)
	if !strings.Contains(settingsView, "loading…") {
		t.Fatalf("expected loading indicator in /settings while repos/env load:\n%s", settingsView)
	}
	a.openOverlay(a.newReposOverlay(a.conv.id))
	settingsRepoView := ansi.Strip(a.View().Content)
	if !strings.Contains(settingsRepoView, "Loading GitHub repositories…") {
		t.Fatalf("expected repo loading indicator in /settings -> Git repositories:\n%s", settingsRepoView)
	}

	// 3. /files shows animated loading message while fetching (NOT "(empty)").
	_ = a.openFilesOverlay(".")
	filesView := ansi.Strip(a.View().Content)
	if !strings.Contains(filesView, "Loading /workspace…") {
		t.Fatalf("expected /files loading indicator:\n%s", filesView)
	}
	if strings.Contains(filesView, "(empty)") {
		t.Fatalf("/files must not show (empty) while loading:\n%s", filesView)
	}

	// 4. /model shows loading indicator when agents are still loading and when saving.
	a.agents = nil
	a.agentsLoading = true
	_ = a.openModelOverlay()
	modelLoadingView := ansi.Strip(a.View().Content)
	if !strings.Contains(modelLoadingView, "Loading models…") {
		t.Fatalf("expected /model loading indicator:\n%s", modelLoadingView)
	}
	a.agentsLoading = false
	_ = a.openModelOverlay()
	mo := a.ov.(*listOverlay)
	mo.loading = "Saving model settings…"
	modelSavingView := ansi.Strip(a.View().Content)
	if !strings.Contains(modelSavingView, "Saving model settings…") {
		t.Fatalf("expected /model saving indicator:\n%s", modelSavingView)
	}

	// 5. Initial session sync shows "Loading conversation…" before first sync completes.
	a.ov = nil
	a.conv.initialized = false
	syncView := ansi.Strip(a.View().Content)
	if !strings.Contains(syncView, "Loading conversation…") {
		t.Fatalf("expected initial conversation loading indicator:\n%s", syncView)
	}
}

func TestTranscriptPgUpPgDnNavigation(t *testing.T) {
	a, _ := setupApp(t, Options{SessionQuery: "checkout"})
	a.h = 14 // compact height so transcript spans multiple pages

	// Build a multi-page transcript in memory.
	var items []wire.TranscriptItem
	for i := 1; i <= 12; i++ {
		seq := int64(i * 2)
		items = append(items,
			wire.TranscriptItem{Sequence: seq - 1, Kind: wire.ItemKindUser, Payload: json.RawMessage(`{"text":"Question line"}`), CreatedAt: time.Now()},
			wire.TranscriptItem{Sequence: seq, TurnID: "t_hist", Kind: wire.ItemKindAssistant, Payload: json.RawMessage(`{"text":"Answer paragraph\nwith multiple\nlines of detail."}`), CreatedAt: time.Now()},
		)
	}
	a.conv.applySync(&api.Sync{
		Session:              a.conv.session,
		Items:                items,
		TranscriptNextCursor: 24,
	})
	// Type a draft into the composer to verify PgUp/PgDn preserves it.
	typeStr(a, "keep my draft")

	// Normal mode is primary-buffer inline (AltScreen=false).
	if a.View().AltScreen {
		t.Fatal("expected primary buffer before PgUp")
	}

	// Press PgUp -> enters on-demand transcript pager (AltScreen=true, MouseModeNone).
	_, _ = a.Update(press("pgup"))
	if a.transcript == nil {
		t.Fatal("expected PgUp to open transcript pager")
	}
	v := a.View()
	if !v.AltScreen {
		t.Fatal("expected transcript pager to render on AltScreen so primary scrollback stays clean")
	}
	if v.MouseMode != tea.MouseModeNone {
		t.Fatalf("expected MouseModeNone in transcript pager, got %v", v.MouseMode)
	}
	plain := ansi.Strip(v.Content)
	if !strings.Contains(plain, "Transcript") || !strings.Contains(plain, "PgUp/PgDn") {
		t.Fatalf("expected transcript pager chrome:\n%s", plain)
	}

	// Scroll up to top with Home, then down to bottom with End.
	_, _ = a.Update(press("home"))
	if a.transcript.scroll != 0 {
		t.Fatalf("expected Home to jump to top (0), got %d", a.transcript.scroll)
	}
	_, _ = a.Update(press("down"))
	if a.transcript.scroll != 1 {
		t.Fatalf("expected Down to scroll to line 1, got %d", a.transcript.scroll)
	}
	_, _ = a.Update(press("end"))
	if a.transcript.scroll == 0 {
		t.Fatal("expected End to scroll down to bottom of multi-page transcript")
	}

	// Pressing PgDn when already at the bottom exits cleanly back to primary buffer.
	_, _ = a.Update(press("pgdown"))
	if a.transcript != nil {
		t.Fatal("expected PgDn at bottom to exit transcript pager")
	}
	if a.View().AltScreen {
		t.Fatal("expected AltScreen=false after exiting transcript pager")
	}
	if a.comp.Value() != "keep my draft" {
		t.Fatalf("composer draft was lost across transcript pager: got %q", a.comp.Value())
	}

	// Re-open with PgUp and exit with Esc.
	_, _ = a.Update(press("pgup"))
	if a.transcript == nil {
		t.Fatal("expected second PgUp to open transcript pager")
	}
	_, _ = a.Update(press("esc"))
	if a.transcript != nil {
		t.Fatal("expected Esc to exit transcript pager")
	}
}

func TestSessionSwitchClearsScrollback(t *testing.T) {
	a, _ := setupApp(t, Options{SessionQuery: "checkout"})
	if a.conv == nil || a.conv.id != "ses_checkout" {
		t.Fatalf("expected initial attach to ses_checkout, got %+v", a.conv)
	}
	if a.sb.isClearing() {
		t.Fatal("expected initial scrollback clear to have finished in setupApp")
	}
	// Switching to a different session must gate flushCommitted until ClearScreen
	// flushes, then flush cleanly once scrollbackClearedMsg arrives.
	var other wire.Session
	for _, s := range a.sessions {
		if s.SessionID != a.conv.id {
			other = s
			break
		}
	}
	if other.SessionID == "" {
		t.Fatal("expected a second session in fakeapi")
	}
	cmd := a.attachSession(other)
	if !a.sb.isClearing() {
		t.Fatal("expected scrollback phase to be clearing while switching sessions")
	}
	// Drive sync while clearing is still active -> header must wait.
	runCmd(a, cmd)
	if a.sb.headerPrinted {
		t.Fatal("flushCommitted must wait until scrollbackClearedMsg arrives")
	}
	// Once scrollbackClearedMsg arrives, clearing finishes and header prints.
	_, next := a.Update(scrollbackClearedMsg{id: other.SessionID, gen: a.sb.gen})
	if a.sb.isClearing() {
		t.Fatal("expected scrollbackClearedMsg to finish clearing")
	}
	if !a.sb.headerPrinted || next == nil {
		t.Fatalf("expected flushCommitted to print new session header after clear (headerPrinted=%v, next=%v)", a.sb.headerPrinted, next != nil)
	}

	// Re-selecting the ALREADY-attached session in the picker must NOT reset
	// headerPrinted/committed or duplicate scrollback.
	if len(a.sb.pending) > 0 {
		_, _ = a.Update(flushPendingMsg{gen: a.sb.gen})
	}
	prevCommitted := len(a.sb.committed)
	a.comp.Insert("keep my draft")
	sameCmd := a.attachSession(other)
	runCmd(a, sameCmd)
	if !a.sb.headerPrinted {
		t.Fatal("re-selecting the same session must not reset headerPrinted")
	}
	if len(a.sb.committed) != prevCommitted {
		t.Fatalf("re-selecting the same session must preserve committed count %d, got %d", prevCommitted, len(a.sb.committed))
	}
	if a.comp.Value() != "keep my draft" {
		t.Fatalf("re-selecting the same session must preserve composer text, got %q", a.comp.Value())
	}
}

func TestBackgroundSessionNotifications(t *testing.T) {
	a, _ := setupApp(t, Options{SessionQuery: "checkout"})
	if a.conv == nil || a.conv.id != "ses_checkout" {
		t.Fatalf("expected attach to ses_checkout, got %+v", a.conv)
	}
	// Mark all sessions read initially so we start from a clean baseline.
	a.prefs, _ = prefs.Update(func(p *prefs.Prefs) { p.Read(a.sessions) })
	// Simulate another session ("ses_bg") actively running.
	bg := wire.Session{
		SessionID:      "ses_bg",
		Name:           "Refactor billing API",
		Agent:          "codex",
		RuntimeVersion: 2,
		Model:          "gpt-5.5",
		CurrentTurnID:  "turn_bg_1",
		MachineStatus:  wire.MachineStatusHydrated,
	}
	all := append(append([]wire.Session{}, a.sessions...), bg)
	_, _ = a.Update(sessionsMsg{sessions: all})
	a.toast = "" // ignore any unrelated toast

	// Footer should show running background session count.
	footer := ansi.Strip(a.renderFooter(110).Paint(nil, 0))
	if !strings.Contains(footer, "running") {
		t.Fatalf("expected running background indicator in footer, got:\n%s", footer)
	}

	// Now "ses_bg" finishes its turn in the background.
	bgDone := bg
	bgDone.CurrentTurnID = ""
	bgDone.LatestTerminalTurnID = "turn_bg_1"
	bgDone.LatestTerminalTurnStatus = wire.TurnStatusCompleted
	allDone := append(append([]wire.Session{}, a.sessions[:len(a.sessions)-1]...), bgDone)
	_, _ = a.Update(sessionsMsg{sessions: allDone})

	// 1. Immediate toast notifies which session finished.
	toastFooter := ansi.Strip(a.renderFooter(110).Paint(nil, 0))
	if !strings.Contains(toastFooter, "Refactor billing API finished") {
		t.Fatalf("expected completion toast in footer, got:\n%s", toastFooter)
	}

	// 2. Once toast fades, persistent unread badge remains on the right side of the status bar,
	// while this session's state ("idle") sits on the left with the session metadata.
	a.toast = ""
	persistedFooter := ansi.Strip(a.renderFooter(110).Paint(nil, 0))
	if !strings.Contains(persistedFooter, "1 unread") {
		t.Fatalf("expected persistent unread badge in footer, got:\n%s", persistedFooter)
	}
	if !strings.HasPrefix(persistedFooter, "idle · ") {
		t.Fatalf("expected VM/session state 'idle' at the leftmost edge of the status bar:\n%s", persistedFooter)
	}
	if strings.Index(persistedFooter, "idle") > strings.Index(persistedFooter, "1 unread") {
		t.Fatalf("expected session state 'idle' on the left and Barad-wide '1 unread' on the right:\n%s", persistedFooter)
	}
	// Compact width still displays compact badge.
	narrowFooter := ansi.Strip(a.renderFooter(48).Paint(nil, 0))
	if !strings.Contains(narrowFooter, "●1") {
		t.Fatalf("expected compact unread badge on narrow footer, got:\n%s", narrowFooter)
	}

	// 3. Another session hitting Auth Gate triggers a sign-in alert toast + alert badge.
	unauth := false
	bgAuth := bgDone
	bgAuth.SessionID = "ses_auth_bg"
	bgAuth.Name = "Auth check"
	bgAuth.AgentAuthenticated = &unauth
	allAuth := append(append([]wire.Session{}, allDone...), bgAuth)
	_, _ = a.Update(sessionsMsg{sessions: allAuth})
	authToast := ansi.Strip(a.renderFooter(110).Paint(nil, 0))
	if !strings.Contains(authToast, "Auth check needs sign-in") {
		t.Fatalf("expected sign-in alert toast, got:\n%s", authToast)
	}

	// 4. Marking background sessions read removes unread badge for completed session.
	a.toast = ""
	a.prefs, _ = prefs.Update(func(p *prefs.Prefs) { p.Read([]wire.Session{bgDone}) })
	afterRead := ansi.Strip(a.renderFooter(110).Paint(nil, 0))
	if !strings.Contains(afterRead, "1 alert") {
		t.Fatalf("expected remaining auth alert badge after reading bgDone, got:\n%s", afterRead)
	}
}

func TestOverlaysUseAltScreenAndCompletionsKeepConstantHeight(t *testing.T) {
	a, _ := setupApp(t, Options{SessionQuery: "checkout"})
	baseView := a.View()
	if baseView.AltScreen {
		t.Fatal("normal conversation mode must stay on primary buffer (AltScreen=false)")
	}
	baseLines := len(strings.Split(baseView.Content, "\n"))

	// Typing "/" opens the 1-line completion strip in the spacer slot -> ZERO height change!
	typeStr(a, "/m")
	compView := a.View()
	if compView.AltScreen {
		t.Fatal("inline completion must stay on primary buffer")
	}
	compPlain := ansi.Strip(compView.Content)
	if !strings.Contains(compPlain, "/model") {
		t.Fatalf("expected /model completion candidate:\n%s", compPlain)
	}
	if got := len(strings.Split(compView.Content, "\n")); got != baseLines {
		t.Fatalf("opening completion changed viewport height from %d to %d lines", baseLines, got)
	}
	_, _ = a.Update(press("esc"))

	// Opening Ctrl+P picker switches cleanly to AltScreen (preserving primary screen & composer position).
	_, _ = a.Update(press("ctrl+p"))
	ovView := a.View()
	if !ovView.AltScreen || ovView.MouseMode != tea.MouseModeNone {
		t.Fatalf("expected AltScreen=true and MouseModeNone for overlay, got alt=%v mouse=%v", ovView.AltScreen, ovView.MouseMode)
	}
	if lines := strings.Split(ovView.Content, "\n"); len(lines) != a.h {
		t.Fatalf("expected overlay to pin footer at exact height %d, got %d lines", a.h, len(lines))
	}

	// Closing overlay via Esc returns to primary buffer (AltScreen=false).
	_, _ = a.Update(press("esc"))
	if a.View().AltScreen {
		t.Fatal("expected Esc to return to primary buffer (AltScreen=false)")
	}
}

func TestToolSummariesAndLiveTurnProgress(t *testing.T) {
	now := time.Now()
	c := newConversation(wire.Session{
		SessionID: "ses_agy", Agent: "agy", RuntimeVersion: 2, Model: "default", CurrentTurnID: "t1",
	})
	// Active turn with Antigravity PascalCase tool payloads (read, edit, in-flight bash).
	c.applySync(&api.Sync{
		Session: c.session,
		Turns:   []wire.Turn{{TurnID: "t1", Status: wire.TurnStatusActive, CreatedAt: now.Add(-12 * time.Second)}},
		Items: []wire.TranscriptItem{
			{Sequence: 1, Kind: wire.ItemKindUser, Payload: json.RawMessage(`{"text":"Fix the bug"}`), CreatedAt: now.Add(-12 * time.Second)},
			{Sequence: 2, TurnID: "t1", Kind: wire.ItemKindToolCall, ToolCallID: "tc1", Payload: json.RawMessage(`{"kind":"read","arguments":{"Path":"/workspace/barad-cli/internal/tui/app.go","StartLine":10,"EndLine":50}}`), CreatedAt: now.Add(-10 * time.Second)},
			{Sequence: 3, TurnID: "t1", Kind: wire.ItemKindToolResult, ToolCallID: "tc1", Payload: json.RawMessage(`{"status":"completed","result":"package tui\n"}`), CreatedAt: now.Add(-9 * time.Second)},
			{Sequence: 4, TurnID: "t1", Kind: wire.ItemKindToolCall, ToolCallID: "tc2", Payload: json.RawMessage(`{"kind":"edit","arguments":{"Path":"/workspace/barad-cli/internal/tui/app.go","Target":"oldLine\n","Replacement":"newLine1\nnewLine2\n"}}`), CreatedAt: now.Add(-8 * time.Second)},
			{Sequence: 5, TurnID: "t1", Kind: wire.ItemKindToolResult, ToolCallID: "tc2", Payload: json.RawMessage(`{"status":"completed","result":"ok"}`), CreatedAt: now.Add(-7 * time.Second)},
			{Sequence: 6, TurnID: "t1", Kind: wire.ItemKindToolCall, ToolCallID: "tc3", Payload: json.RawMessage(`{"kind":"bash","arguments":{"CommandLine":"go test ./...","toolSummary":"Unit test execution"}}`), CreatedAt: now.Add(-4 * time.Second)},
		},
		TranscriptNextCursor: 6,
	})

	blks := c.blocks()
	if len(blks) != 2 || blks[0].moving || !blks[1].moving {
		t.Fatalf("expected 1 settled user block + 1 moving turn block, got %+v", blks)
	}

	// 1. Live compact view collapses completed steps into an informative summary,
	// shows the active tool with its summary, and shows "Running bash" in working line.
	liveCompact := ansi.Strip(strings.Join(renderExchange(c, blks[1].ex, 100, prefs.WorkFolded, 0, now, ""), "\n"))
	if !strings.Contains(liveCompact, "2 steps: read app.go, edited app.go") {
		t.Fatalf("expected informative completed-step summary during active turn:\n%s", liveCompact)
	}
	if !strings.Contains(liveCompact, "bash Unit test execution") {
		t.Fatalf("expected active agy bash toolSummary during active turn:\n%s", liveCompact)
	}
	if !strings.Contains(liveCompact, "Running bash") {
		t.Fatalf("expected phase-aware working line 'Running bash':\n%s", liveCompact)
	}

	// 2. Expanded view renders agy PascalCase read range, edit +2/-1 diff, and bash summary.
	liveFull := ansi.Strip(strings.Join(renderExchange(c, blks[1].ex, 100, prefs.WorkFull, 0, now, ""), "\n"))
	if !strings.Contains(liveFull, "barad-cli/internal/tui/app.go:10–50") {
		t.Fatalf("expected agy read Path + line range in expanded view:\n%s", liveFull)
	}
	if !strings.Contains(liveFull, "+2 −1") || !strings.Contains(liveFull, "- oldLine") || !strings.Contains(liveFull, "+ newLine2") {
		t.Fatalf("expected agy Target/Replacement edit diff & counts:\n%s", liveFull)
	}

	// 3. Finished turn with <= 4 steps STILL collapses cleanly into 1 informative line in WorkFolded!
	c.session.CurrentTurnID = ""
	c.applySync(&api.Sync{
		Session: c.session,
		Turns:   []wire.Turn{{TurnID: "t1", Status: wire.TurnStatusCompleted, CreatedAt: now.Add(-12 * time.Second), CompletedAt: now}},
		Items: []wire.TranscriptItem{
			{Sequence: 7, TurnID: "t1", Kind: wire.ItemKindToolResult, ToolCallID: "tc3", Payload: json.RawMessage(`{"status":"completed","result":"ok"}`), CreatedAt: now.Add(-1 * time.Second)},
			{Sequence: 8, TurnID: "t1", Kind: wire.ItemKindAssistant, Payload: json.RawMessage(`{"text":"All fixed!"}`), CreatedAt: now},
		},
		TranscriptNextCursor: 8,
	})
	doneCompact := ansi.Strip(strings.Join(renderExchange(c, c.blocks()[1].ex, 100, prefs.WorkFolded, 0, now, ""), "\n"))
	if !strings.Contains(doneCompact, "▸ 3 steps: read app.go, edited app.go, ran 1 command") {
		t.Fatalf("expected finished 3-step turn to collapse cleanly into informative summary:\n%s", doneCompact)
	}
}

func TestCtrlDQuitsAndCtrlCDoesNotQuit(t *testing.T) {
	a, _ := setupApp(t, Options{SessionQuery: "checkout"})

	// Ctrl+C clears composer input first, and on empty input flashes hint instead of quitting.
	typeStr(a, "draft")
	_, cmd := a.Update(press("ctrl+c"))
	if a.comp.Value() != "" {
		t.Fatalf("expected Ctrl+C to clear input, got %q", a.comp.Value())
	}
	if cmd != nil {
		t.Fatal("Ctrl+C on non-empty input must not return quit cmd")
	}
	_, cmd = a.Update(press("ctrl+c"))
	if cmd != nil {
		t.Fatal("Ctrl+C on empty input must not quit barad")
	}
	if !strings.Contains(a.toast, "Ctrl+D") {
		t.Fatalf("expected Ctrl+C hint to mention Ctrl+D, got %q", a.toast)
	}

	// Ctrl+D returns tea.Quit (wrapped in batch with status clear).
	_, quitCmd := a.Update(press("ctrl+d"))
	if quitCmd == nil {
		t.Fatal("expected Ctrl+D to return quit command")
	}
	var sawQuit bool
	var walk func(tea.Cmd)
	walk = func(c tea.Cmd) {
		if c == nil {
			return
		}
		m := c()
		if _, ok := m.(tea.QuitMsg); ok {
			sawQuit = true
			return
		}
		rv := reflect.ValueOf(m)
		if rv.IsValid() && rv.Kind() == reflect.Slice && rv.Type().Elem() == reflect.TypeOf((tea.Cmd)(nil)) {
			for i := 0; i < rv.Len(); i++ {
				if sub, ok := rv.Index(i).Interface().(tea.Cmd); ok {
					walk(sub)
				}
			}
		}
	}
	walk(quitCmd)
	if !sawQuit {
		t.Fatal("expected Ctrl+D command to emit tea.QuitMsg")
	}
}

func TestDeferredFlushAfterTallLiveView(t *testing.T) {
	a, _ := setupApp(t, Options{SessionQuery: "checkout"})
	// Simulate a tall streaming turn currently rendered in the live primary View().
	now := time.Now()
	a.conv.session.CurrentTurnID = "t_live"
	a.conv.applySync(&api.Sync{
		Session: a.conv.session,
		Turns:   []wire.Turn{{TurnID: "t_live", Status: wire.TurnStatusActive, CreatedAt: now}},
		Items: []wire.TranscriptItem{
			{Sequence: 90, Kind: wire.ItemKindUser, Payload: json.RawMessage(`{"text":"Write a long response"}`), CreatedAt: now},
			{Sequence: 91, TurnID: "t_live", Kind: wire.ItemKindAssistant, Payload: json.RawMessage(`{"text":"line 1\nline 2\nline 3\nline 4\nline 5\nline 6\nline 7\nline 8"}`), Streaming: true, CreatedAt: now},
		},
		TranscriptNextCursor: 91,
	})
	_ = a.View()
	if a.sb.lastViewLines <= a.sb.lastChromeLines {
		t.Fatalf("expected tall live view (>chrome %d lines), got %d", a.sb.lastChromeLines, a.sb.lastViewLines)
	}

	// Turn finishes: flushCommitted must defer Println into sb.pending so
	// View() shrinks to idle chrome before insertAbove runs (preventing blank rows below status bar).
	a.conv.session.CurrentTurnID = ""
	a.conv.applySync(&api.Sync{
		Session: a.conv.session,
		Turns:   []wire.Turn{{TurnID: "t_live", Status: wire.TurnStatusCompleted, CreatedAt: now, CompletedAt: now}},
		Items: []wire.TranscriptItem{
			{Sequence: 91, TurnID: "t_live", Kind: wire.ItemKindAssistant, Payload: json.RawMessage(`{"text":"line 1\nline 2\nline 3\nline 4\nline 5\nline 6\nline 7\nline 8"}`), Streaming: false, CreatedAt: now},
		},
		TranscriptNextCursor: 91,
	})
	_ = a.flushCommitted()
	if len(a.sb.pending) == 0 || a.sb.phase != sbShrinking {
		t.Fatalf("expected settled turn to stage lines in sb.pending and enter sbShrinking (pending=%d phase=%v)", len(a.sb.pending), a.sb.phase)
	}
	// While sbShrinking, View() collapses to a single-line status footer so
	// Bubble Tea parks the relative cursor at y == 0 without flashing a blank void.
	if got := a.View().Content; got == "" || strings.Contains(got, "\n") {
		t.Fatalf("expected single-line footer View() during sbShrinking, got %q", got)
	}
	// flushPendingMsg drains sb.pending with raw CRLF (no CSI IL) and restores normal View().
	_, drainCmd := a.Update(flushPendingMsg{gen: a.sb.gen})
	if len(a.sb.pending) != 0 || drainCmd == nil || a.sb.phase != sbReady {
		t.Fatalf("expected flushPendingMsg to drain sb.pending and return to sbReady (rem=%d, cmd=%v, phase=%v)", len(a.sb.pending), drainCmd != nil, a.sb.phase)
	}
	_ = a.View()
	if a.sb.lastViewLines != a.sb.lastChromeLines {
		t.Fatalf("expected idle View() == chrome (%d lines) after drain, got %d", a.sb.lastChromeLines, a.sb.lastViewLines)
	}
}

func TestFreshLaunchAtomicFlushAndResetNoDoubleClear(t *testing.T) {
	f := fakeapi.New(0)
	t.Cleanup(f.Srv.Close)
	c := f.SignIn(t, t.TempDir())
	a := newApp(c, Options{SessionQuery: "checkout"})
	a.w, a.h = 100, 32

	// 1. Fresh direct launch: attachSession skips premature sbClearing and marks needsClear.
	listMsg := a.list()().(sessionsMsg)
	_, attachCmd := a.Update(listMsg)
	if a.conv == nil {
		t.Fatal("expected direct session attach")
	}
	if a.sb.isClearing() || !a.sb.needsClear {
		t.Fatalf("expected fresh launch to defer clear to atomic flush (phase=%v needsClear=%v)", a.sb.phase, a.sb.needsClear)
	}
	// Loading view stays 1 line tall so cursor y == 0 and first flush streams immediately.
	if got := a.View().Content; got == "" || strings.Contains(got, "\n") || a.sb.lastViewLines != 1 {
		t.Fatalf("expected 1-line loading View() on fresh launch, got lines=%d content=%q", a.sb.lastViewLines, got)
	}
	// Running initial sync flushes immediately without entering sbShrinking and clears needsClear.
	runCmd(a, attachCmd)
	if a.sb.phase != sbReady || len(a.sb.pending) != 0 || a.sb.needsClear || !a.sb.headerPrinted {
		t.Fatalf("expected immediate atomic flush on fresh launch (phase=%v pending=%d needsClear=%v header=%v)",
			a.sb.phase, len(a.sb.pending), a.sb.needsClear, a.sb.headerPrinted)
	}

	// 2. Subsequent reset (e.g. Ctrl+T / resize reflow) clears once in scheduleReset and
	// does NOT leave needsClear=true (avoiding a duplicate CSI 2J/3J on re-flush).
	if cmd := a.sb.scheduleReset(a.conv.id, false); cmd == nil {
		t.Fatal("expected scheduleReset cmd")
	}
	if !a.sb.isClearing() || a.sb.needsClear {
		t.Fatalf("expected scheduleReset to enter sbClearing with needsClear=false (phase=%v needsClear=%v)", a.sb.phase, a.sb.needsClear)
	}
	// During sbClearing on an already-initialized session, View() shows single-line footer (not "Loading conversation…").
	if got := ansi.Strip(a.View().Content); got == "" || strings.Contains(got, "\n") || strings.Contains(got, "Loading conversation") {
		t.Fatalf("expected 1-line footer during in-place sbClearing, got %q", got)
	}
	_, flushCmd := a.Update(scrollbackClearedMsg{id: a.conv.id, gen: a.sb.gen})
	if flushCmd == nil || a.sb.phase != sbReady || a.sb.needsClear {
		t.Fatalf("expected immediate re-flush after scrollbackClearedMsg (cmd=%v phase=%v needsClear=%v)",
			flushCmd != nil, a.sb.phase, a.sb.needsClear)
	}

	// 3. Returning from /shell (execDoneMsg) schedules a clean scrollback redraw so
	// Bubble Tea's closed inline composer is never duplicated above the resumed view.
	_, execCmd := a.Update(execDoneMsg{kind: "shell"})
	if execCmd == nil || !a.sb.isClearing() || len(a.sb.committed) != 0 {
		t.Fatalf("expected execDoneMsg to schedule clean scrollback reset (cmd=%v phase=%v committed=%d)",
			execCmd != nil, a.sb.phase, len(a.sb.committed))
	}
}

func TestActiveTurnCollapsesParallelToolsAndCommitsOnce(t *testing.T) {
	a, _ := setupApp(t, Options{SessionQuery: "checkout"})
	now := time.Now()
	a.conv.session.CurrentTurnID = "t_burst"

	// 1. Burst of 4 parallel active tools collapses to 1 active-tool line ("+3 more running").
	a.conv.applySync(&api.Sync{
		Session: a.conv.session,
		Turns:   []wire.Turn{{TurnID: "t_burst", Status: wire.TurnStatusActive, CreatedAt: now}},
		Items: []wire.TranscriptItem{
			{Sequence: 100, Kind: wire.ItemKindUser, Payload: json.RawMessage(`{"text":"Inspect files"}`), CreatedAt: now},
			{Sequence: 101, TurnID: "t_burst", Kind: wire.ItemKindToolCall, ToolCallID: "b1", Payload: json.RawMessage(`{"kind":"read","arguments":{"Path":"/workspace/a.go"}}`), CreatedAt: now},
			{Sequence: 102, TurnID: "t_burst", Kind: wire.ItemKindToolCall, ToolCallID: "b2", Payload: json.RawMessage(`{"kind":"read","arguments":{"Path":"/workspace/b.go"}}`), CreatedAt: now},
			{Sequence: 103, TurnID: "t_burst", Kind: wire.ItemKindToolCall, ToolCallID: "b3", Payload: json.RawMessage(`{"kind":"read","arguments":{"Path":"/workspace/c.go"}}`), CreatedAt: now},
			{Sequence: 104, TurnID: "t_burst", Kind: wire.ItemKindToolCall, ToolCallID: "b4", Payload: json.RawMessage(`{"kind":"read","arguments":{"Path":"/workspace/d.go"}}`), CreatedAt: now},
		},
		TranscriptNextCursor: 104,
	})
	v1 := ansi.Strip(a.View().Content)
	if !strings.Contains(v1, "+3 more running") {
		t.Fatalf("expected 4 parallel tools to render in 1 compact line with '+3 more running':\n%s", v1)
	}
	// While turn is active, flushCommitted commits user:100 but keeps turn:t_burst live.
	_ = a.flushCommitted()
	if !a.sb.committed["user:100"] || a.sb.committed["turn:t_burst"] {
		t.Fatalf("expected user:100 committed and turn:t_burst live, got committed=%v", a.sb.committed)
	}

	// 2. Turn finishes -> flushCommitted commits turn:t_burst cleanly once.
	a.conv.session.CurrentTurnID = ""
	a.conv.applySync(&api.Sync{
		Session: a.conv.session,
		Turns:   []wire.Turn{{TurnID: "t_burst", Status: wire.TurnStatusCompleted, CreatedAt: now, CompletedAt: now}},
		Items: []wire.TranscriptItem{
			{Sequence: 105, TurnID: "t_burst", Kind: wire.ItemKindToolResult, ToolCallID: "b1", Payload: json.RawMessage(`{"status":"completed","result":"ok"}`), CreatedAt: now},
			{Sequence: 106, TurnID: "t_burst", Kind: wire.ItemKindToolResult, ToolCallID: "b2", Payload: json.RawMessage(`{"status":"completed","result":"ok"}`), CreatedAt: now},
			{Sequence: 107, TurnID: "t_burst", Kind: wire.ItemKindToolResult, ToolCallID: "b3", Payload: json.RawMessage(`{"status":"completed","result":"ok"}`), CreatedAt: now},
			{Sequence: 108, TurnID: "t_burst", Kind: wire.ItemKindToolResult, ToolCallID: "b4", Payload: json.RawMessage(`{"status":"completed","result":"ok"}`), CreatedAt: now},
			{Sequence: 109, TurnID: "t_burst", Kind: wire.ItemKindAssistant, Payload: json.RawMessage(`{"text":"Done."}`), CreatedAt: now},
		},
		TranscriptNextCursor: 109,
	})
	_ = a.flushCommitted()
	if !a.sb.committed["turn:t_burst"] {
		t.Fatalf("expected turn:t_burst committed after completion, got %v", a.sb.committed)
	}
}

func TestMarkdownWrapsCodeBlocksQuotesAndTables(t *testing.T) {
	src := strings.Join([]string{
		"```markdown",
		"We want to evolve Barad v2 harness execution from one-shot processes to hydration-scoped duplex workers END_MARKER_CODE.",
		"    indented line preserved cleanly",
		"```",
		"",
		"> Quoted paragraph that is deliberately much longer than forty terminal columns so it wraps completely END_MARKER_QUOTE.",
		"",
		"| Col A | Col B |",
		"|---|---|",
		"| short | A very long table cell value that should wrap across rows rather than truncating END_MARKER_TABLE |",
	}, "\n")

	lines := Markdown(src, 44)
	var rendered []string
	for _, l := range lines {
		plain := ansi.Strip(l.Paint(nil, 0))
		if ansi.StringWidth(plain) > 44 {
			t.Fatalf("markdown line exceeded width 44 (%d cols): %q", ansi.StringWidth(plain), plain)
		}
		rendered = append(rendered, plain)
	}
	full := strings.Join(rendered, "\n")
	for _, want := range []string{"END_MARKER_CODE", "    indented line", "END_MARKER_QUOTE", "END_MARKER_TABLE"} {
		if !strings.Contains(full, want) {
			t.Fatalf("expected wrapped markdown to preserve %q without truncation:\n%s", want, full)
		}
	}
}

func TestMarkdownFileLinksRenderCleanPaths(t *testing.T) {
	cases := []struct {
		name    string
		md      string
		want    string
		notWant []string
	}{
		{
			name:    "agy file URL with basename label",
			md:      "Updated [composer.go](file:///workspace/barad-cli/internal/tui/composer.go).",
			want:    "Updated barad-cli/internal/tui/composer.go.",
			notWant: []string{"file://", "/workspace/"},
		},
		{
			name:    "agy file URL with line range fragment",
			md:      "See [markdown.go](file:///workspace/barad-cli/internal/tui/markdown.go#L10-L20).",
			want:    "See barad-cli/internal/tui/markdown.go:10-20.",
			notWant: []string{"file://", "#L10"},
		},
		{
			name:    "agy file URL with line-only label",
			md:      "Check [L959](file:///workspace/barad-cli/internal/tui/transcript.go#L959).",
			want:    "Check barad-cli/internal/tui/transcript.go:959.",
			notWant: []string{"file://", "L959"},
		},
		{
			name:    "agy file URL with code-span relative label",
			md:      "Edited [`web/styles.css`](file:///workspace/barad/web/styles.css).",
			want:    "Edited barad/web/styles.css.",
			notWant: []string{"file://", "(barad/"},
		},
		{
			name:    "agy file URL with descriptive prose label",
			md:      "Look at [the markdown renderer](file:///workspace/barad-cli/internal/tui/markdown.go#L263).",
			want:    "Look at the markdown renderer (barad-cli/internal/tui/markdown.go:263).",
			notWant: []string{"file://", "/workspace/"},
		},
		{
			name:    "non-workspace file URL strips scheme",
			md:      "Read [environment.md](file:///etc/barad/environment.md).",
			want:    "Read /etc/barad/environment.md.",
			notWant: []string{"file://"},
		},
		{
			name:    "file localhost and vscode file URLs",
			md:      "Both [a.md](file://localhost/workspace/a.md) and [app.go](vscode://file/workspace/app.go:12).",
			want:    "Both a.md and app.go:12.",
			notWant: []string{"file://", "vscode://"},
		},
		{
			name:    "autolink file URL",
			md:      "Path: <file:///workspace/barad/web/app.js#L42>",
			want:    "Path: barad/web/app.js:42",
			notWant: []string{"file://"},
		},
		{
			name:    "codex workspace path with line suffix",
			md:      "See [app.js](/workspace/barad/web/app.js:12:3).",
			want:    "See barad/web/app.js:12:3.",
			notWant: []string{"/workspace/"},
		},
		{
			name:    "percent encoded colon stays part of filename",
			md:      "Open [report:12](file:///workspace/report%3A12).",
			want:    "Open report:12.",
			notWant: []string{"file://", "%3A"},
		},
		{
			name:    "normal web link preserved",
			md:      "Docs at [Barad](https://barad.io/docs).",
			want:    "Docs at Barad (https://barad.io/docs).",
			notWant: nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			lines := Markdown(tc.md, 120)
			var out []string
			for _, l := range lines {
				out = append(out, ansi.Strip(l.Paint(nil, 0)))
			}
			got := strings.Join(out, "\n")
			if got != tc.want {
				t.Fatalf("Markdown(%q) =\n  %q\nwant:\n  %q", tc.md, got, tc.want)
			}
			for _, bad := range tc.notWant {
				if strings.Contains(got, bad) {
					t.Fatalf("Markdown(%q) unexpectedly contained %q: %q", tc.md, bad, got)
				}
			}
		})
	}
}

func TestComposerDraftsAreSessionSpecificAndPersist(t *testing.T) {
	a, _ := setupApp(t, Options{SessionQuery: "ses_checkout"})
	if a.conv == nil || a.conv.id != "ses_checkout" {
		t.Fatalf("expected ses_checkout attached, got %+v", a.conv)
	}

	var sdkSession wire.Session
	for _, s := range a.sessions {
		if s.SessionID == "ses_sdk" {
			sdkSession = s
			break
		}
	}
	if sdkSession.SessionID == "" {
		t.Fatal("missing ses_sdk fixture session")
	}

	// Draft text, non-end cursor position, and an attachment in ses_checkout.
	a.comp.Insert("investigate retry bug")
	a.comp.Pos = 11
	a.attach = []attachment{{Name: "trace.png", MediaType: "image/png", Data: []byte("png")}}

	// Switch to ses_sdk: composer must be clean and NOT carry ses_checkout's draft.
	runCmd(a, a.attachSession(sdkSession))
	if a.conv.id != "ses_sdk" {
		t.Fatalf("expected ses_sdk attached, got %s", a.conv.id)
	}
	if a.comp.Value() != "" || len(a.attach) != 0 {
		t.Fatalf("expected clean composer after switching sessions, got text=%q attach=%d", a.comp.Value(), len(a.attach))
	}

	// Verify /sessions picker shows the draft badge for ses_checkout.
	picker := &pickerOverlay{}
	var pickerText strings.Builder
	for _, l := range picker.View(a, 100, 20) {
		pickerText.WriteString(ansi.Strip(l.Paint(nil, 0)))
		pickerText.WriteByte('\n')
	}
	if !strings.Contains(pickerText.String(), "draft") {
		t.Fatalf("expected picker to display draft indicator:\n%s", pickerText.String())
	}

	// Write a separate draft in ses_sdk.
	a.comp.Insert("bump sdk version")
	a.comp.Pos = 4

	// Switch back to ses_checkout: exact text, cursor position, and attachments return.
	var checkoutSession wire.Session
	for _, s := range a.sessions {
		if s.SessionID == "ses_checkout" {
			checkoutSession = s
			break
		}
	}
	runCmd(a, a.attachSession(checkoutSession))
	if a.comp.Value() != "investigate retry bug" {
		t.Fatalf("expected ses_checkout draft restored, got %q", a.comp.Value())
	}
	if a.comp.Pos != 11 {
		t.Fatalf("expected cursor pos 11 restored, got %d", a.comp.Pos)
	}
	if len(a.attach) != 1 || a.attach[0].Name != "trace.png" {
		t.Fatalf("expected attachment restored, got %+v", a.attach)
	}

	// Failed send for another session stores failed prompt in that session's draft
	// without overwriting the active session's composer.
	a.Update(sentMsg{
		id:        "ses_other",
		requestID: "req_1",
		text:      "failed prompt text",
		attach:    []attachment{{Name: "shot.png", MediaType: "image/png", Data: []byte("x")}},
		err:       errors.New("network error"),
	})
	if a.comp.Value() != "investigate retry bug" {
		t.Fatalf("foreign send failure clobbered active composer: %q", a.comp.Value())
	}
	if d := a.drafts["ses_other"]; d.text != "failed prompt text" || len(d.attach) != 1 {
		t.Fatalf("expected foreign failed send saved to its session draft, got %+v", d)
	}

	// Sending ses_checkout's message clears only ses_checkout's draft; ses_sdk remains.
	a.attach = nil
	runCmd(a, a.sendMessage())
	if a.hasDraft("ses_checkout") {
		t.Fatal("expected ses_checkout draft cleared after send")
	}
	if !a.hasDraft("ses_sdk") {
		t.Fatal("expected ses_sdk draft preserved after sending in ses_checkout")
	}

	// Persist current draft on quit and verify a fresh app reloads persisted drafts.
	runCmd(a, a.attachSession(sdkSession))
	a.comp.Insert("!")
	_ = a.quit()

	reloaded := newApp(a.api, Options{SessionQuery: "ses_sdk"})
	runCmd(reloaded, reloaded.list())
	if reloaded.conv == nil || reloaded.conv.id != "ses_sdk" {
		t.Fatalf("expected reloaded app on ses_sdk, got %+v", reloaded.conv)
	}
	if reloaded.comp.Value() != "bump! sdk version" {
		t.Fatalf("expected persisted draft on reload, got %q", reloaded.comp.Value())
	}
}

func TestUserPromptBeforeTurnStartsNeverSwallowsActiveTurn(t *testing.T) {
	a, _ := setupApp(t, Options{SessionQuery: "ses_checkout"})
	if len(a.sb.pending) > 0 {
		_, _ = a.Update(flushPendingMsg{gen: a.sb.gen})
	}
	now := time.Now()

	// 1. User prompt arrives in /sync BEFORE session.CurrentTurnID is set.
	//    It commits cleanly on its own immutable key ("user:500") without
	//    coupling to or swallowing the turn that starts right afterward.
	a.conv.session.CurrentTurnID = ""
	a.conv.applySync(&api.Sync{
		Session: a.conv.session,
		Items: []wire.TranscriptItem{
			{Sequence: 500, Kind: wire.ItemKindUser, Payload: json.RawMessage(`{"text":"for the file:// thing, make links work on web"}`), CreatedAt: now},
		},
		TranscriptNextCursor: 500,
	})
	_ = a.flushCommitted()
	if !a.sb.committed["user:500"] {
		t.Fatalf("expected immutable user prompt user:500 to commit cleanly, got %v", a.sb.committed)
	}
	if a.sb.phase == sbShrinking {
		_, _ = a.Update(flushPendingMsg{gen: a.sb.gen})
	}

	// 2. Turn starts and streams reasoning + tool calls: because turns have their
	//    own key ("turn:turn_web_links"), View() MUST render them live!
	a.conv.session.CurrentTurnID = "turn_web_links"
	a.conv.applySync(&api.Sync{
		Session: a.conv.session,
		Turns:   []wire.Turn{{TurnID: "turn_web_links", Status: wire.TurnStatusActive, CreatedAt: now}},
		Items: []wire.TranscriptItem{
			{Sequence: 501, TurnID: "turn_web_links", Kind: wire.ItemKindReasoning, Payload: json.RawMessage(`{"text":"Checking openReviewWorkspaceFile in web/app.js"}`), Streaming: true, CreatedAt: now},
			{Sequence: 502, TurnID: "turn_web_links", Kind: wire.ItemKindToolCall, ToolCallID: "tc_1", Payload: json.RawMessage(`{"kind":"bash","arguments":{"CommandLine":"grep openReviewWorkspaceFile web/app.js"}}`), CreatedAt: now},
		},
		TranscriptNextCursor: 502,
	})
	_ = a.flushCommitted()
	if a.sb.committed["turn:turn_web_links"] {
		t.Fatal("active turn must not commit while still running")
	}
	view := ansi.Strip(a.View().Content)
	for _, want := range []string{"grep openReviewWorkspaceFile", "running"} {
		if !strings.Contains(view, want) {
			t.Fatalf("expected live View() to display active turn details (%q), got:\n%s", want, view)
		}
	}

	// 3. A steered/follow-up user item arriving while turn_web_links is still active
	//    must NOT jump ahead of the active turn in scrollback.
	a.conv.applySync(&api.Sync{
		Session: a.conv.session,
		Items: []wire.TranscriptItem{
			{Sequence: 503, Kind: wire.ItemKindUser, Payload: json.RawMessage(`{"text":"also check mobile"}`), CreatedAt: now},
		},
		TranscriptNextCursor: 503,
	})
	_ = a.flushCommitted()
	if a.sb.committed["user:503"] {
		t.Fatal("subsequent user item must wait in View() until prior moving turn commits so order stays chronological")
	}

	// 4. Turn completes -> turn_web_links and then user:503 commit in exact order.
	a.conv.session.CurrentTurnID = ""
	a.conv.applySync(&api.Sync{
		Session: a.conv.session,
		Turns:   []wire.Turn{{TurnID: "turn_web_links", Status: wire.TurnStatusCompleted, CreatedAt: now, CompletedAt: now.Add(time.Second)}},
		Items: []wire.TranscriptItem{
			{Sequence: 504, TurnID: "turn_web_links", Kind: wire.ItemKindToolResult, ToolCallID: "tc_1", Payload: json.RawMessage(`{"status":"completed","result":{"output":"ok"}}`), CreatedAt: now},
			{Sequence: 505, TurnID: "turn_web_links", Kind: wire.ItemKindAssistant, Payload: json.RawMessage(`{"text":"Done — file:// links open in Files sidebar."}`), CreatedAt: now},
		},
		TranscriptNextCursor: 505,
	})
	_ = a.flushCommitted()
	if !a.sb.committed["turn:turn_web_links"] || !a.sb.committed["user:503"] {
		t.Fatalf("expected turn:turn_web_links and user:503 committed in order, got %v", a.sb.committed)
	}
}

func TestAutonomousTurnRendersLiveAfterCompletedExchange(t *testing.T) {
	a, _ := setupApp(t, Options{SessionQuery: "ses_checkout"})
	if len(a.sb.pending) > 0 {
		_, _ = a.Update(flushPendingMsg{gen: a.sb.gen})
	}
	now := time.Now()

	// Autonomous turn starts with no new ItemKindUser after prior turn completed.
	a.conv.session.CurrentTurnID = "turn_auto"
	a.conv.applySync(&api.Sync{
		Session: a.conv.session,
		Turns:   []wire.Turn{{TurnID: "turn_auto", Status: wire.TurnStatusActive, CreatedAt: now}},
		Items: []wire.TranscriptItem{
			{Sequence: 600, TurnID: "turn_auto", Kind: wire.ItemKindToolCall, ToolCallID: "tc_auto", Payload: json.RawMessage(`{"kind":"bash","arguments":{"CommandLine":"go test ./..."}}`), CreatedAt: now},
		},
		TranscriptNextCursor: 600,
	})
	_ = a.flushCommitted()
	if a.sb.committed["turn:turn_auto"] {
		t.Fatal("active autonomous turn must remain live in View()")
	}
	view := ansi.Strip(a.View().Content)
	if !strings.Contains(view, "go test ./...") {
		t.Fatalf("expected autonomous turn tool call in live View(), got:\n%s", view)
	}
}

func TestDuplexBackgroundTasksSteeringAutonomousAndRegate(t *testing.T) {
	a, _ := setupApp(t, Options{SessionQuery: "ses_checkout"})
	if len(a.sb.pending) > 0 {
		_, _ = a.Update(flushPendingMsg{gen: a.sb.gen})
	}
	now := time.Now()

	// 1. Background tasks running with no foreground turn: live banner with labels,
	//    footer, StandingOf, OSC 7501 working state, and normal composer placeholder.
	a.conv.session.CurrentTurnID = ""
	a.conv.session.MachineStatus = wire.MachineStatusHydrated
	a.conv.session.ActiveBackgroundTasks = 2
	a.conv.session.BackgroundTasks = []string{"Run integration tests", "Research auth"}
	a.conv.changed()
	view := ansi.Strip(a.View().Content)
	for _, want := range []string{"2 background tasks running", "Run integration tests, Research auth", "2 bg tasks", "Message agent…"} {
		if !strings.Contains(view, want) {
			t.Fatalf("expected background-task view to contain %q:\n%s", want, view)
		}
	}
	st := api.StandingOf(a.conv.session, "", false)
	if st.Word != "running" || st.Group != api.Running {
		t.Fatalf("expected StandingOf with active_background_tasks=2 to be running/Running, got %+v", st)
	}
	osc := a.status.compute(a.conv)
	if osc.State != ansi.ProgramStateWorking || osc.Message != "2 background tasks running · Run integration tests, Research auth" {
		t.Fatalf("expected OSC 7501 working with labels for background tasks, got %+v", osc)
	}
	// Other sessions with active background tasks count as running in status bar badge.
	a.sessions = append(a.sessions, wire.Session{
		SessionID:             "ses_bg_worker",
		Name:                  "Subagent worker",
		Agent:                 "claude",
		RuntimeVersion:        2,
		MachineStatus:         wire.MachineStatusHydrated,
		ActiveBackgroundTasks: 1,
	})
	_, _, running := a.otherSessionsSummary()
	if running < 1 {
		t.Fatalf("expected background-task session counted as running, got running=%d", running)
	}

	// Dehydrated session with stale active_background_tasks must NOT appear working.
	staleAsleep := a.conv.session
	staleAsleep.MachineStatus = wire.MachineStatusDehydrated
	if st := api.StandingOf(staleAsleep, staleAsleep.LatestTerminalTurnID, false); st.Word != "asleep" || st.Group != api.Resting {
		t.Fatalf("expected dehydrated session with stale bg tasks to be asleep/Resting, got %+v", st)
	}

	// Stale /sessions snapshot (older UpdatedAt with active_background_tasks=1) must NOT overwrite fresher state.
	fresh := a.conv.session
	fresh.ActiveBackgroundTasks = 0
	fresh.BackgroundTasks = nil
	fresh.UpdatedAt = now.Add(10 * time.Second)
	a.conv.session = fresh
	stale := fresh
	stale.ActiveBackgroundTasks = 1
	stale.UpdatedAt = now
	if got := wire.NewerSession(a.conv.session, stale); got.ActiveBackgroundTasks != 0 {
		t.Fatalf("expected NewerSession to reject older snapshot with stale bg task, got %+v", got)
	}

	// 2. Autonomous turn running shows "Working in background" (matching Web, active turn
	//    working line does not append spurious bg task count during a running turn).
	a.conv.session.ActiveBackgroundTasks = 2
	a.conv.session.CurrentTurnID = "turn_auto_1"
	a.conv.session.UpdatedAt = now.Add(20 * time.Second)
	a.conv.applySync(&api.Sync{
		Session: a.conv.session,
		Turns:   []wire.Turn{{TurnID: "turn_auto_1", Origin: wire.TurnOriginAutonomous, Status: wire.TurnStatusActive, CreatedAt: now}},
		Items:   nil,
	})
	autoView := ansi.Strip(a.View().Content)
	if !strings.Contains(autoView, "Working in background") {
		t.Fatalf("expected autonomous turn view to contain %q:\n%s", "Working in background", autoView)
	}
	if strings.Contains(autoView, "2 bg tasks") {
		t.Fatalf("active turn working line should not show bg task count (matches web):\n%s", autoView)
	}
	if osc := a.status.compute(a.conv); osc.Message != "Working in background" {
		t.Fatalf("expected OSC 7501 message 'Working in background', got %+v", osc)
	}
	// Completed autonomous turn annotates "(background)" on turn-end divider.
	endLine := ansi.Strip(renderTurnEnd(wire.Turn{
		TurnID:      "turn_auto_1",
		Origin:      wire.TurnOriginAutonomous,
		Status:      wire.TurnStatusCompleted,
		CreatedAt:   now,
		CompletedAt: now.Add(5 * time.Second),
	}, 80, now).Paint(nil, 0))
	if !strings.Contains(endLine, "done (background)") {
		t.Fatalf("expected autonomous turn end to include 'done (background)', got %q", endLine)
	}

	// 3. Capability-gated Steering vs Queued composer placeholder and pending banner.
	a.conv.session.ActiveBackgroundTasks = 0
	a.conv.session.SupportsSteering = true
	a.conv.pending = []api.PendingMessage{{RequestID: "req_s", Text: "focus on tests", Kind: "inbox", DeliveryMode: wire.DeliveryModeSteer}}
	steerView := ansi.Strip(a.View().Content)
	for _, want := range []string{"Steer the running turn…", "Steering · sending to active turn:", "focus on tests"} {
		if !strings.Contains(steerView, want) {
			t.Fatalf("expected steering view to contain %q:\n%s", want, steerView)
		}
	}
	a.conv.session.SupportsSteering = false
	a.conv.pending = []api.PendingMessage{{RequestID: "req_q", Text: "next step", Kind: "inbox", DeliveryMode: wire.DeliveryModeQueue}}
	queueView := ansi.Strip(a.View().Content)
	for _, want := range []string{"Queue follow-up message", "Queued · runs after current turn:", "next step"} {
		if !strings.Contains(queueView, want) {
			t.Fatalf("expected queued view to contain %q:\n%s", want, queueView)
		}
	}

	// 4. Re-gated zero-output auth_required turn prunes the reverted user item + empty turn.
	unauth := false
	a.conv.session.CurrentTurnID = ""
	a.conv.session.AgentAuthenticated = &unauth
	a.conv.applySync(&api.Sync{
		Session: a.conv.session,
		Turns:   []wire.Turn{{TurnID: "turn_expired", Status: wire.TurnStatusActive, CreatedAt: now}},
		Items: []wire.TranscriptItem{
			{Sequence: 700, TurnID: "turn_expired", Kind: wire.ItemKindUser, Payload: json.RawMessage(`{"request_id":"req_regate","text":"retry me"}`), CreatedAt: now},
		},
		TranscriptNextCursor: 700,
	})
	a.conv.applySync(&api.Sync{
		Session: a.conv.session,
		PendingMessages: []api.PendingMessage{
			{RequestID: "req_regate", Text: "retry me", Kind: "inbox"},
		},
		TranscriptNextCursor: 700,
	})
	for _, it := range a.conv.items {
		if it.Sequence == 700 {
			t.Fatal("expected re-gated user item seq 700 to be pruned from conversation items")
		}
	}
	if _, exists := a.conv.turns["turn_expired"]; exists {
		t.Fatal("expected re-gated empty turn_expired to be pruned from conversation turns")
	}
}

func TestSteeredTurnPreservesChronologicalUserAndAssistantOrder(t *testing.T) {
	a, _ := setupApp(t, Options{SessionQuery: "ses_checkout"})
	if len(a.sb.pending) > 0 {
		_, _ = a.Update(flushPendingMsg{gen: a.sb.gen})
	}
	now := time.Now()
	sess := a.conv.session
	sess.CurrentTurnID = "t_steer"
	sess.MachineStatus = wire.MachineStatusHydrated
	sess.UpdatedAt = now.Add(time.Minute)

	// 1. Live steered turn: initial prompt -> pre-steer reply -> steer 1 -> steer 2 -> post-steer reply.
	a.conv.applySync(&api.Sync{
		Session: sess,
		Turns:   []wire.Turn{{TurnID: "t_steer", Status: wire.TurnStatusActive, CreatedAt: now}},
		Items: []wire.TranscriptItem{
			{Sequence: 900, TurnID: "t_steer", Kind: wire.ItemKindUser, Payload: json.RawMessage(`{"text":"initial question"}`), CreatedAt: now},
			{Sequence: 901, TurnID: "t_steer", Kind: wire.ItemKindAssistant, Payload: json.RawMessage(`{"text":"pre-steer investigation"}`), CreatedAt: now.Add(time.Second)},
			{Sequence: 902, TurnID: "t_steer", Kind: wire.ItemKindUser, Payload: json.RawMessage(`{"text":"steer one: rogue icon"}`), CreatedAt: now.Add(2 * time.Second)},
			{Sequence: 903, TurnID: "t_steer", Kind: wire.ItemKindUser, Payload: json.RawMessage(`{"text":"steer two: legendary slot"}`), CreatedAt: now.Add(3 * time.Second)},
			{Sequence: 904, TurnID: "t_steer", Kind: wire.ItemKindAssistant, Payload: json.RawMessage(`{"text":"post-steer answer about rogue icon"}`), CreatedAt: now.Add(4 * time.Second)},
		},
		TranscriptNextCursor: 904,
	})
	_ = a.flushCommitted()
	// Initial prompt commits immediately, while pre-steer segment, steers, and post-steer segment stay live in order.
	if !a.sb.committed["user:900"] {
		t.Fatal("expected initial user prompt user:900 to commit")
	}
	if a.sb.phase == sbShrinking {
		_, _ = a.Update(flushPendingMsg{gen: a.sb.gen})
	}
	if a.sb.committed["turn:t_steer"] || a.sb.committed["user:902"] || a.sb.committed["user:903"] || a.sb.committed["turn:t_steer:904"] {
		t.Fatalf("expected active steered turn segments to wait until settled, committed=%v", a.sb.committed)
	}
	liveView := ansi.Strip(a.View().Content)
	iPre := strings.Index(liveView, "pre-steer investigation")
	iS1 := strings.Index(liveView, "steer one: rogue icon")
	iS2 := strings.Index(liveView, "steer two: legendary slot")
	iPost := strings.Index(liveView, "post-steer answer about rogue icon")
	if !(0 <= iPre && iPre < iS1 && iS1 < iS2 && iS2 < iPost) {
		t.Fatalf("expected live steered turn in exact chronological order, indices=(%d,%d,%d,%d):\n%s", iPre, iS1, iS2, iPost, liveView)
	}

	// 2. Turn completes: ✓ done must land AFTER the steers and post-steer reply, never before them.
	sess.CurrentTurnID = ""
	sess.LatestTerminalTurnID = "t_steer"
	sess.LatestTerminalTurnStatus = wire.TurnStatusCompleted
	sess.UpdatedAt = now.Add(2 * time.Minute)
	a.conv.applySync(&api.Sync{
		Session:              sess,
		Turns:                []wire.Turn{{TurnID: "t_steer", Status: wire.TurnStatusCompleted, CreatedAt: now, CompletedAt: now.Add(10 * time.Second)}},
		TranscriptNextCursor: 904,
	})
	blks := a.conv.blocks()
	var keys []string
	var rendered []string
	for _, b := range blks {
		if b.key == "user:900" || strings.HasPrefix(b.key, "turn:t_steer") || b.key == "user:902" || b.key == "user:903" {
			keys = append(keys, b.key)
			rendered = append(rendered, renderExchange(a.conv, b.ex, 100, a.prefs.Work, a.frame, a.now, "")...)
		}
	}
	wantKeys := []string{"user:900", "turn:t_steer", "user:902", "user:903", "turn:t_steer:904"}
	if strings.Join(keys, ",") != strings.Join(wantKeys, ",") {
		t.Fatalf("unexpected block order: got %v, want %v", keys, wantKeys)
	}
	full := ansi.Strip(strings.Join(rendered, "\n"))
	iInit := strings.Index(full, "initial question")
	iPre = strings.Index(full, "pre-steer investigation")
	iS1 = strings.Index(full, "steer one: rogue icon")
	iS2 = strings.Index(full, "steer two: legendary slot")
	iPost = strings.Index(full, "post-steer answer about rogue icon")
	iDone := strings.Index(full, "✓ done")
	if !(0 <= iInit && iInit < iPre && iPre < iS1 && iS1 < iS2 && iS2 < iPost && iPost < iDone) {
		t.Fatalf("expected settled transcript order init < pre < s1 < s2 < post < done, got (%d,%d,%d,%d,%d,%d):\n%s",
			iInit, iPre, iS1, iS2, iPost, iDone, full)
	}

	// 3. Late steer with no further reply before cancel places "■ stopped" AFTER the steer.
	sess.LatestTerminalTurnID = "t_late"
	sess.LatestTerminalTurnStatus = wire.TurnStatusCancelled
	sess.UpdatedAt = now.Add(3 * time.Minute)
	a.conv.applySync(&api.Sync{
		Session: sess,
		Turns:   []wire.Turn{{TurnID: "t_late", Status: wire.TurnStatusCancelled, CreatedAt: now.Add(20 * time.Second), CompletedAt: now.Add(25 * time.Second)}},
		Items: []wire.TranscriptItem{
			{Sequence: 910, TurnID: "t_late", Kind: wire.ItemKindUser, Payload: json.RawMessage(`{"text":"second task"}`), CreatedAt: now.Add(20 * time.Second)},
			{Sequence: 911, TurnID: "t_late", Kind: wire.ItemKindAssistant, Payload: json.RawMessage(`{"text":"starting second task"}`), CreatedAt: now.Add(21 * time.Second)},
			{Sequence: 912, TurnID: "t_late", Kind: wire.ItemKindUser, Payload: json.RawMessage(`{"text":"nevermind stop"}`), CreatedAt: now.Add(22 * time.Second)},
		},
		TranscriptNextCursor: 912,
	})
	var lateKeys []string
	for _, b := range a.conv.blocks() {
		if b.key == "user:910" || b.key == "user:912" || strings.HasPrefix(b.key, "turn:t_late") {
			lateKeys = append(lateKeys, b.key)
		}
	}
	wantLate := []string{"user:910", "turn:t_late", "user:912", "turn:t_late:end"}
	if strings.Join(lateKeys, ",") != strings.Join(wantLate, ",") {
		t.Fatalf("unexpected late-steer block order: got %v, want %v", lateKeys, wantLate)
	}
}

func TestPickerHighlightsFullRowIncludingRightMeta(t *testing.T) {
	a, _ := setupApp(t, Options{})
	p, ok := a.ov.(*pickerOverlay)
	if !ok {
		t.Fatalf("expected pickerOverlay, got %T", a.ov)
	}
	lines := p.View(a, 140, 20)
	var selectedRow, unselectedRow Line
	for _, l := range lines {
		plain := ansi.Strip(l.Paint(nil, 0))
		if strings.HasPrefix(plain, "▸ ") && !strings.Contains(plain, "+ New session") {
			selectedRow = l
		} else if strings.HasPrefix(plain, "  ") && strings.Contains(plain, " · ") && !strings.Contains(plain, "NEEDS YOU") && !strings.Contains(plain, "RUNNING") && !strings.Contains(plain, "RESTING") && !strings.Contains(plain, "Enter attach") {
			if len(unselectedRow) == 0 {
				unselectedRow = l
			}
		}
	}
	if len(selectedRow) == 0 {
		t.Fatal("expected to find a selected session row")
	}
	if selectedRow.Width() < 140 {
		t.Fatalf("expected selected row to span full width 140, got %d", selectedRow.Width())
	}
	for i, seg := range selectedRow {
		if seg.Style.GetBackground() != SelBg {
			t.Fatalf("expected selected row segment %d (%q) to have SelBg background", i, seg.Text)
		}
	}
	lastSeg := selectedRow[len(selectedRow)-1]
	if !lastSeg.Style.GetBold() {
		t.Fatalf("expected selected row right-hand metadata (%q) to be bold", lastSeg.Text)
	}
	if len(unselectedRow) > 0 {
		for i, seg := range unselectedRow {
			if seg.Style.GetBackground() == SelBg {
				t.Fatalf("expected unselected row segment %d (%q) not to have SelBg", i, seg.Text)
			}
		}
	}
}

func TestPickerOrderingStabilityAndSelectionAnchor(t *testing.T) {
	a, _ := setupApp(t, Options{})
	base := time.Date(2026, 11, 29, 20, 0, 0, 0, time.UTC)
	sNew := wire.Session{
		SessionID:          "ses_newer",
		Name:               "Newer chat",
		Agent:              "claude",
		RuntimeVersion:     2,
		MachineStatus:      wire.MachineStatusDehydrated,
		CreatedAt:          base.Add(-2 * time.Hour),
		LatestUserPromptAt: base.Add(-10 * time.Minute),
		UpdatedAt:          base.Add(-10 * time.Minute),
	}
	sOld := wire.Session{
		SessionID:          "ses_older",
		Name:               "Older chat",
		Agent:              "codex",
		RuntimeVersion:     2,
		MachineStatus:      wire.MachineStatusDehydrated,
		CreatedAt:          base.Add(-3 * time.Hour),
		LatestUserPromptAt: base.Add(-1 * time.Hour),
		// Simulate internal heartbeat/dehydrate write bumping UpdatedAt to now.
		UpdatedAt: base.Add(5 * time.Minute),
	}
	sTieA := wire.Session{
		SessionID:      "ses_tie_a",
		Name:           "Tie A",
		Agent:          "claude",
		RuntimeVersion: 2,
		MachineStatus:  wire.MachineStatusDehydrated,
		CreatedAt:      base.Add(-4 * time.Hour),
	}
	sTieB := wire.Session{
		SessionID:      "ses_tie_b",
		Name:           "Tie B",
		Agent:          "claude",
		RuntimeVersion: 2,
		MachineStatus:  wire.MachineStatusDehydrated,
		CreatedAt:      base.Add(-4 * time.Hour),
	}

	// 1. UpdatedAt bumps never reorder sessions; equal timestamps break ties deterministically.
	a.sessions = []wire.Session{sTieB, sOld, sTieA, sNew}
	p := &pickerOverlay{}
	a.ov = p
	rows := p.filtered(a)
	got := []string{rows[0].SessionID, rows[1].SessionID, rows[2].SessionID, rows[3].SessionID}
	want := []string{"ses_newer", "ses_older", "ses_tie_a", "ses_tie_b"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("expected stable activity order ignoring UpdatedAt, got %v, want %v", got, want)
	}
	// Reversing server response order must produce the exact same picker order.
	a.sessions = []wire.Session{sNew, sTieA, sOld, sTieB}
	rows2 := p.filtered(a)
	got2 := []string{rows2[0].SessionID, rows2[1].SessionID, rows2[2].SessionID, rows2[3].SessionID}
	if strings.Join(got2, ",") != strings.Join(want, ",") {
		t.Fatalf("expected deterministic tie-breaking independent of API order, got %v, want %v", got2, want)
	}

	// 2. Cursor stays anchored to the same session when another session jumps to a higher group above it.
	_ = p.View(a, 120, 20)
	_ = p.Key(a, tea.KeyPressMsg{Code: tea.KeyDown}) // move highlight from ses_newer -> ses_older
	if p.selID != "ses_older" {
		t.Fatalf("expected selID=ses_older after down key, got %q (sel=%d)", p.selID, p.sel)
	}
	// Now ses_tie_b starts a turn and jumps into RUNNING above ses_newer and ses_older!
	for i := range a.sessions {
		if a.sessions[i].SessionID == "ses_tie_b" {
			a.sessions[i].CurrentTurnID = "turn_live"
			a.sessions[i].MachineStatus = wire.MachineStatusHydrated
		}
	}
	_ = p.View(a, 120, 20)
	after := p.filtered(a)
	if after[p.sel].SessionID != "ses_older" {
		t.Fatalf("expected selection to remain anchored on ses_older after refresh, got %q (sel=%d, order=%v)",
			after[p.sel].SessionID, p.sel, []string{after[0].SessionID, after[1].SessionID, after[2].SessionID, after[3].SessionID})
	}
}

func TestComposerErgonomicsHistoryEditorDeepAtAndPopQueue(t *testing.T) {
	a, fake := setupApp(t, Options{SessionQuery: "ses_checkout"})
	if len(a.sb.pending) > 0 {
		_, _ = a.Update(flushPendingMsg{gen: a.sb.gen})
	}
	now := time.Now()

	// 1. Prompt history (Up/Down) recalls previous session prompts and restores unsent draft.
	a.conv.applySync(&api.Sync{
		Session: a.conv.session,
		Items: []wire.TranscriptItem{
			{Sequence: 950, TurnID: "t_h1", Kind: wire.ItemKindUser, Payload: json.RawMessage(`{"text":"first historical prompt"}`), CreatedAt: now},
			{Sequence: 951, TurnID: "t_h2", Kind: wire.ItemKindUser, Payload: json.RawMessage(`{"text":"second historical prompt"}`), CreatedAt: now.Add(time.Second)},
		},
		TranscriptNextCursor: 951,
	})
	a.comp.Set("draft in progress")
	// Up on single-line draft enters history at newest entry, saving draft.
	_, _ = a.Update(tea.KeyPressMsg{Code: tea.KeyUp})
	if a.comp.Value() != "second historical prompt" {
		t.Fatalf("expected newest history entry, got %q", a.comp.Value())
	}
	_, _ = a.Update(tea.KeyPressMsg{Code: tea.KeyUp})
	if a.comp.Value() != "first historical prompt" {
		t.Fatalf("expected older history entry, got %q", a.comp.Value())
	}
	_, _ = a.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	if a.comp.Value() != "second historical prompt" {
		t.Fatalf("expected step forward to second entry, got %q", a.comp.Value())
	}
	_, _ = a.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	if a.comp.Value() != "draft in progress" {
		t.Fatalf("expected unsent draft restored when stepping past newest history, got %q", a.comp.Value())
	}

	// 2. External $EDITOR result loads edited text cleanly (trimming single trailing newline) and cleans up temp file.
	tmpFile, err := os.CreateTemp(t.TempDir(), "prompt-*.md")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = tmpFile.WriteString("line one\nline two\n")
	_ = tmpFile.Close()
	_, _ = a.Update(editorDoneMsg{path: tmpFile.Name()})
	if a.comp.Value() != "line one\nline two" {
		t.Fatalf("expected edited prompt loaded without trailing newline, got %q", a.comp.Value())
	}
	if _, err := os.Stat(tmpFile.Name()); !os.IsNotExist(err) {
		t.Fatalf("expected temp editor file to be removed, err=%v", err)
	}

	// 3. Deep @file completion: transcript-touched nested files + directory drilling without trailing space.
	a.conv.applySync(&api.Sync{
		Session: a.conv.session,
		Items: []wire.TranscriptItem{
			{Sequence: 952, TurnID: "t_h2", Kind: wire.ItemKindToolCall, ToolCallID: "tc_1", Payload: json.RawMessage(`{"kind":"edit","arguments":{"path":"/workspace/internal/tui/composer_ext.go"}}`), CreatedAt: now.Add(2 * time.Second)},
		},
		TranscriptNextCursor: 952,
	})
	// Root + subdir fs_list merge.
	subdirs := a.mergeWorkspaceEntries(a.conv.id, ".", []wire.FileEntry{
		{Name: "internal", Type: "directory"},
		{Name: ".git", Type: "directory"},
		{Name: "README.md", Type: "file"},
	})
	if len(subdirs) != 1 || subdirs[0] != "internal" {
		t.Fatalf("expected non-ignored top-level subdir 'internal', got %v", subdirs)
	}
	_ = a.mergeWorkspaceEntries(a.conv.id, "internal", []wire.FileEntry{
		{Name: "tui", Type: "directory"},
	})
	// Typing "@comp" matches nested transcript file internal/tui/composer_ext.go immediately.
	a.comp.Set("check @comp")
	matches := a.atMatches("comp")
	if len(matches) == 0 || matches[0] != "internal/tui/composer_ext.go" {
		t.Fatalf("expected nested transcript file match first, got %v", matches)
	}
	// Tab-completing a directory inserts "@internal/" with NO trailing space so drilling continues.
	a.comp.Set("check @int")
	comps := a.completions()
	var dirComp *completionItem
	for i := range comps {
		if comps[i].label == "@internal/" {
			dirComp = &comps[i]
			break
		}
	}
	if dirComp == nil {
		t.Fatalf("expected @internal/ directory completion, got %+v", comps)
	}
	_ = dirComp.apply(a)
	if a.comp.Value() != "check @internal/" {
		t.Fatalf("expected directory completion without trailing space, got %q", a.comp.Value())
	}

	// 4. Queued prompt pop/cancel (Alt+Up / /pop) calls DELETE /sessions/{id}/messages/{req} and pulls text back to composer.
	a.comp.Reset()
	fake.Mu.Lock()
	var fs *fakeapi.Session
	for _, cand := range fake.List {
		if cand.S.SessionID == a.conv.id {
			fs = cand
			break
		}
	}
	fs.Pending = append(fs.Pending, api.PendingMessage{
		RequestID: "req_pop_1",
		Text:      "queued follow-up to revise",
		Kind:      "inbox",
		CreatedAt: now,
	})
	fs.S.PendingTurn = true
	fake.Mu.Unlock()
	a.conv.pending = []api.PendingMessage{{
		RequestID: "req_pop_1",
		Text:      "queued follow-up to revise",
		Kind:      "inbox",
		CreatedAt: now,
	}}
	popCmd := a.handleKey(tea.KeyPressMsg{Code: tea.KeyUp, Mod: tea.ModAlt})
	if popCmd == nil {
		t.Fatal("expected Alt+Up with pending message to return cancel command")
	}
	msg := popCmd()
	_, _ = a.Update(msg)
	if a.comp.Value() != "queued follow-up to revise" {
		t.Fatalf("expected popped queued prompt loaded into composer, got %q", a.comp.Value())
	}
	if len(a.conv.pending) != 0 {
		t.Fatalf("expected pending queue cleared after pop, got %+v", a.conv.pending)
	}
}

func TestCycleWorkRedrawsAlreadyCommittedSession(t *testing.T) {
	a, _ := setupApp(t, Options{SessionQuery: "ses_checkout"})
	if len(a.sb.pending) > 0 {
		_, _ = a.Update(flushPendingMsg{gen: a.sb.gen})
	}
	if !a.sb.headerPrinted || len(a.sb.committed) == 0 {
		t.Fatalf("expected session already drawn before Ctrl+T (header=%v, committed=%d)", a.sb.headerPrinted, len(a.sb.committed))
	}
	prevWork := a.prefs.Work

	// 1. Ctrl+T on primary buffer clears committed state and schedules immediate redraw.
	_, cmd := a.Update(press("ctrl+t"))
	if a.prefs.Work == prevWork {
		t.Fatal("expected Ctrl+T to advance tool output verbosity")
	}
	if cmd == nil || !a.sb.isClearing() {
		t.Fatalf("expected Ctrl+T to schedule scrollback redraw (cmd=%v, phase=%v)", cmd != nil, a.sb.phase)
	}
	if a.sb.headerPrinted || len(a.sb.committed) != 0 {
		t.Fatalf("expected Ctrl+T to reset committed state before redraw (header=%v, committed=%d)", a.sb.headerPrinted, len(a.sb.committed))
	}
	// Once scrollbackClearedMsg lands, flushCommitted re-draws all settled blocks immediately.
	_, flushCmd := a.Update(scrollbackClearedMsg{id: a.conv.id, gen: a.sb.gen})
	if !a.sb.headerPrinted || len(a.sb.committed) == 0 || flushCmd == nil {
		t.Fatalf("expected session to re-draw after scrollbackClearedMsg (header=%v, committed=%d, cmd=%v)", a.sb.headerPrinted, len(a.sb.committed), flushCmd != nil)
	}

	// 2. Toggling tool verbosity inside /account (alt screen) defers redraw until exiting alt screen.
	_ = a.openAccountOverlay()
	_ = a.cycleWork()
	if !a.sb.clearAfterAlt {
		t.Fatal("expected cycleWork inside alt-screen overlay to set clearAfterAlt=true")
	}
	// Closing overlay exits alt screen -> altExitedMsg triggers clear -> scrollbackClearedMsg re-draws.
	_, exitCmd := a.Update(press("esc"))
	if exitCmd == nil || a.sb.phase != sbExitingAlt {
		t.Fatalf("expected closing overlay to enter sbExitingAlt (phase=%v, cmd=%v)", a.sb.phase, exitCmd != nil)
	}
	_, clearCmd := a.Update(altExitedMsg{gen: a.sb.gen, sessionID: a.conv.id, clearScrollback: true})
	if clearCmd == nil || !a.sb.isClearing() {
		t.Fatalf("expected altExitedMsg to trigger scrollback clear (phase=%v, cmd=%v)", a.sb.phase, clearCmd != nil)
	}
	_, redrawCmd := a.Update(scrollbackClearedMsg{id: a.conv.id, gen: a.sb.gen})
	if !a.sb.headerPrinted || len(a.sb.committed) == 0 || redrawCmd == nil {
		t.Fatalf("expected primary scrollback redraw after closing /account (header=%v, committed=%d, cmd=%v)", a.sb.headerPrinted, len(a.sb.committed), redrawCmd != nil)
	}
}

func TestAdaptiveTickZeroStaleContent(t *testing.T) {
	a, _ := setupApp(t, Options{SessionQuery: "ses_checkout"})
	a.online = true
	a.toast = ""
	for i := range a.sessions {
		a.sessions[i].CurrentTurnID = ""
		a.sessions[i].ActiveBackgroundTasks = 0
		a.sessions[i].MachineStatus = wire.MachineStatusDehydrated
	}
	a.conv.session.CurrentTurnID = ""
	a.conv.session.ActiveBackgroundTasks = 0
	a.conv.session.MachineStatus = wire.MachineStatusHydrated
	a.conv.session.PendingTurn = false
	a.conv.pending = nil
	a.conv.sending = nil

	// 1. Completely idle online session drops to 60s idle heartbeat (zero idle CPU churn).
	if got := a.desiredTickInterval(); got != idleTickEvery {
		t.Fatalf("expected idleTickEvery (%v) when completely idle, got %v", idleTickEvery, got)
	}
	a.tickInterval = idleTickEvery

	// 2. Open picker -> slow 5s tick so relative ago() timestamps stay fresh.
	a.ov = &pickerOverlay{}
	if got := a.desiredTickInterval(); got != slowTickEvery {
		t.Fatalf("expected slowTickEvery (%v) with open picker, got %v", slowTickEvery, got)
	}
	a.ov = nil

	// 3. Another active session -> slow 5s tick for fallback list refresh.
	a.sessions = append(a.sessions, wire.Session{SessionID: "ses_other", CurrentTurnID: "turn_other", MachineStatus: wire.MachineStatusHydrated})
	if got := a.desiredTickInterval(); got != slowTickEvery {
		t.Fatalf("expected slowTickEvery (%v) when another session is running, got %v", slowTickEvery, got)
	}
	a.sessions = a.sessions[:len(a.sessions)-1]

	// 4. Starting a turn immediately upgrades tickInterval from 60s -> 100ms via ensureTick().
	a.conv.session.CurrentTurnID = "turn_active"
	if got := a.desiredTickInterval(); got != fastTickEvery {
		t.Fatalf("expected fastTickEvery (%v) during active turn, got %v", fastTickEvery, got)
	}
	if cmd := a.ensureTick(); cmd == nil || a.tickInterval != fastTickEvery {
		t.Fatalf("expected ensureTick to immediately upgrade to fastTickEvery, got interval=%v cmd=%v", a.tickInterval, cmd != nil)
	}
	a.conv.session.CurrentTurnID = ""

	// 5. Toast keeps fast tick alive until 5s expiry, then auto-clears and drops to idle.
	a.flash("Saved", false)
	if got := a.desiredTickInterval(); got != fastTickEvery {
		t.Fatalf("expected fastTickEvery while toast active, got %v", got)
	}
	_, _ = a.Update(tickMsg{at: a.toastAt.Add(6 * time.Second), gen: a.tickGen})
	if a.toast != "" {
		t.Fatalf("expected expired toast to auto-clear, got %q", a.toast)
	}
	if got := a.desiredTickInterval(); got != idleTickEvery {
		t.Fatalf("expected idleTickEvery after toast auto-clears, got %v", got)
	}
}

func TestCodexWebSearchAndFullFSFilesOverlay(t *testing.T) {
	// 1. Codex web_search with empty call args and query/action in result renders clearly.
	resItem := &wire.TranscriptItem{
		Kind:    wire.ItemKindToolResult,
		Payload: json.RawMessage(`{"status":"completed","result":{"action":"search","query":"jinn sftp relay","queries":["jinn sftp relay","barad files"]}}`),
	}
	st := &step{kind: "web_search", args: map[string]any{}, result: resItem}
	if got := toolSummary(st); got != "jinn sftp relay" {
		t.Fatalf("toolSummary(codex web_search) = %q, want %q", got, "jinn sftp relay")
	}
	lines := renderStep(st, false, 90, prefs.WorkFull, 0)
	var rendered strings.Builder
	for _, l := range lines {
		rendered.WriteString(ansi.Strip(l.Paint(nil, 0)))
		rendered.WriteByte('\n')
	}
	if !strings.Contains(rendered.String(), "jinn sftp relay") || !strings.Contains(rendered.String(), "action: search") {
		t.Fatalf("expected Codex web_search details in rendered step:\n%s", rendered.String())
	}

	// 2. Full-FS /files overlay shows "../" at /workspace (leading to "/") and hides it at "/".
	fake := fakeapi.New(0)
	defer fake.Srv.Close()
	c := fake.SignIn(t, t.TempDir())
	a := newApp(c, Options{})
	ovWS := &listOverlay{kind: ovFiles}
	a.populateFilesOverlay(ovWS, "ses_checkout", "/workspace", []wire.FileEntry{{Name: "notes.txt", Type: "file", Size: 18}})
	if len(ovWS.items) < 2 || ovWS.items[0].label != "../" || ovWS.items[0].value != "/" {
		t.Fatalf("expected ../ -> / at /workspace, got %+v", ovWS.items)
	}
	ovRoot := &listOverlay{kind: ovFiles}
	a.populateFilesOverlay(ovRoot, "ses_checkout", "/", []wire.FileEntry{{Name: "workspace", Type: "directory"}})
	if len(ovRoot.items) != 1 || ovRoot.items[0].label == "../" {
		t.Fatalf("expected no ../ at /, got %+v", ovRoot.items)
	}
}

func TestScrollbackAutoBackfillAndPagerSync(t *testing.T) {
	a, _ := setupApp(t, Options{SessionQuery: "checkout"})
	// 1. Simulate a short initial /sync page with hasOlder=true: auto-backfill
	//    holds the initial scrollback flush until older history loads, then
	//    commits both older and newer blocks in chronological order.
	now := time.Now()
	s := a.conv.session
	a.conv = newConversation(s)
	a.sb = newScrollbackState()
	a.h = 40

	_, cmd := a.Update(syncMsg{
		id: s.SessionID,
		data: &api.Sync{
			Session:                s,
			Turns:                  []wire.Turn{{TurnID: "t2", Status: wire.TurnStatusCompleted, CreatedAt: now}},
			Items:                  []wire.TranscriptItem{{Sequence: 20, TurnID: "t2", Kind: wire.ItemKindUser, Payload: json.RawMessage(`{"text":"latest prompt"}`), CreatedAt: now}},
			TranscriptNextCursor:   20,
			TranscriptBeforeCursor: 20,
			TranscriptHasOlder:     true,
		},
	})
	if !a.conv.backfilling || a.conv.backfillPages != 1 || cmd == nil {
		t.Fatalf("expected auto-backfill to start on underfilled initial sync (backfilling=%v pages=%d cmd=%v)", a.conv.backfilling, a.conv.backfillPages, cmd != nil)
	}
	if a.sb.headerPrinted {
		t.Fatal("initial scrollback flush must wait until auto-backfill completes")
	}

	// Deliver older page with HasOlder=false -> backfill completes and flushes chronologically.
	_, flushCmd := a.Update(olderMsg{
		id: s.SessionID,
		data: &api.Older{
			Turns:        []wire.Turn{{TurnID: "t1", Status: wire.TurnStatusCompleted, CreatedAt: now.Add(-time.Minute)}},
			Items:        []wire.TranscriptItem{{Sequence: 10, TurnID: "t1", Kind: wire.ItemKindUser, Payload: json.RawMessage(`{"text":"earlier prompt"}`), CreatedAt: now.Add(-time.Minute)}},
			BeforeCursor: 10,
			HasOlder:     false,
		},
	})
	if a.conv.backfilling {
		t.Fatal("expected backfilling to finish when HasOlder becomes false")
	}
	if !a.sb.headerPrinted || flushCmd == nil {
		t.Fatalf("expected initial scrollback flush after backfill (headerPrinted=%v cmd=%v)", a.sb.headerPrinted, flushCmd != nil)
	}
	if !a.sb.committed["user:10"] || !a.sb.committed["user:20"] {
		t.Fatalf("expected both earlier and latest blocks committed, got %+v", a.sb.committed)
	}

	// 2. Loading older history inside PgUp pager schedules a clean primary-scrollback
	//    redraw on pager exit, and pressing Up at scroll==0 triggers loadOlder().
	a.conv.hasOlder = true
	a.conv.before = 10
	openCmd := a.openTranscriptPager()
	if openCmd == nil || !a.conv.loadingOlder {
		t.Fatalf("expected openTranscriptPager on short transcript to trigger loadOlder (cmd=%v loading=%v)", openCmd != nil, a.conv.loadingOlder)
	}
	a.conv.loadingOlder = false
	a.transcript.scroll = 0
	upCmd := a.transcript.Key(a, tea.KeyPressMsg{Code: tea.KeyUp})
	if upCmd == nil || !a.conv.loadingOlder {
		t.Fatalf("expected Up at top of pager to trigger loadOlder (cmd=%v loading=%v)", upCmd != nil, a.conv.loadingOlder)
	}
	_, _ = a.Update(olderMsg{
		id: s.SessionID,
		data: &api.Older{
			Turns:        []wire.Turn{{TurnID: "t0", Status: wire.TurnStatusCompleted, CreatedAt: now.Add(-2 * time.Minute)}},
			Items:        []wire.TranscriptItem{{Sequence: 5, TurnID: "t0", Kind: wire.ItemKindUser, Payload: json.RawMessage(`{"text":"oldest prompt"}`), CreatedAt: now.Add(-2 * time.Minute)}},
			BeforeCursor: 5,
			HasOlder:     false,
		},
	})
	if !a.sb.clearAfterAlt {
		t.Fatal("expected olderMsg loaded inside PgUp pager to schedule primary-scrollback redraw on exit")
	}
}

func TestUpdateAvailableNotice(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	f := fakeapi.New(0)
	t.Cleanup(f.Srv.Close)
	c := f.SignIn(t, t.TempDir())

	// Dev builds never ping or show an update banner.
	devApp := newApp(c, Options{Version: "dev"})
	if cmd := devApp.checkUpdate(); cmd != nil {
		t.Fatal("expected dev build to skip update check")
	}

	// Released build with recent cached newer version notifies immediately without network I/O.
	a := newApp(c, Options{Version: "v0.9.0"})
	a.online = true
	a.prefs.Latest = "v0.9.1"
	a.prefs.LatestCheckedAt = time.Now()
	cmd := a.checkUpdate()
	if cmd == nil {
		t.Fatal("expected cached newer version to emit updateCheckedMsg")
	}
	msg := cmd()
	_, _ = a.Update(msg)
	if a.updateVersion != "v0.9.1" {
		t.Fatalf("updateVersion = %q, want v0.9.1", a.updateVersion)
	}
	if !strings.Contains(a.toast, "barad v0.9.1 available") || !strings.Contains(a.toast, "barad update") {
		t.Fatalf("toast = %q, want update notice", a.toast)
	}

	// Once toast expires, footer shows subtle right-side update hint when idle and wide enough.
	a.toast = ""
	footer := ansi.Strip(a.renderFooter(110).Paint(nil, 0))
	if !strings.Contains(footer, "↑ v0.9.1 · barad update") {
		t.Fatalf("footer = %q, want subtle update hint", footer)
	}

	// Already up-to-date cached check returns nil.
	upToDate := newApp(c, Options{Version: "v0.9.1"})
	upToDate.prefs.Latest = "v0.9.1"
	upToDate.prefs.LatestCheckedAt = time.Now()
	if cmd := upToDate.checkUpdate(); cmd != nil {
		t.Fatal("expected up-to-date cached version to return nil")
	}
}

func TestSubagentStepsRenderLiveAndExpanded(t *testing.T) {
	now := time.Date(2026, 12, 30, 17, 10, 0, 0, time.UTC)
	c := newConversation(wire.Session{
		SessionID:     "sess-sub",
		CurrentTurnID: "turn-1",
		MachineStatus: wire.MachineStatusHydrated,
	})
	c.turns["turn-1"] = wire.Turn{TurnID: "turn-1", Status: wire.TurnStatusActive, CreatedAt: now.Add(-15 * time.Second)}
	c.merge([]wire.TranscriptItem{
		{
			Sequence:   10,
			TurnID:     "turn-1",
			Kind:       wire.ItemKindToolCall,
			ToolCallID: "toolu_agent_1",
			Streaming:  true,
			CreatedAt:  now.Add(-12 * time.Second),
			Payload: json.RawMessage(`{
				"kind":"agent",
				"name":"Agent",
				"arguments":{"description":"Finish offer: Voyage Charter"},
				"subagent_step_count":3,
				"subagent_last_activity_at":"2026-12-30T17:09:58Z",
				"subagent_steps":[
					{"id":"c1","kind":"tool","tool":"read","summary":"voyage/heavy.sh","status":"completed","started_at":"2026-12-30T17:09:49Z","ended_at":"2026-12-30T17:09:50Z"},
					{"id":"c2","kind":"tool","tool":"bash","summary":"bash heavy.sh","status":"failed","error":"exit status 1","started_at":"2026-12-30T17:09:51Z","ended_at":"2026-12-30T17:09:53Z"},
					{"id":"c3","kind":"tool","tool":"bash","summary":"bash heavy.sh --headless","status":"running","started_at":"2026-12-30T17:09:58Z"}
				]
			}`),
		},
	})
	c.changed()

	exchanges := c.exchanges()
	if len(exchanges) != 1 {
		t.Fatalf("got %d exchanges, want 1", len(exchanges))
	}

	folded := strings.Join(renderExchange(c, exchanges[0], 110, prefs.WorkFolded, 0, now, ""), "\n")
	plainFolded := ansi.Strip(folded)
	if !strings.Contains(plainFolded, "3 steps") || !strings.Contains(plainFolded, "heavy.sh --headless") {
		t.Fatalf("folded live view missing subagent progress:\n%s", plainFolded)
	}
	if !strings.Contains(plainFolded, "Running agent (3 steps)") {
		t.Fatalf("working line missing subagent step count:\n%s", plainFolded)
	}

	shown := strings.Join(renderExchange(c, exchanges[0], 110, prefs.WorkShown, 0, now, ""), "\n")
	plainShown := ansi.Strip(shown)
	for _, want := range []string{"voyage/heavy.sh", "exit status 1", "bash heavy.sh --headless"} {
		if !strings.Contains(plainShown, want) {
			t.Fatalf("expanded view missing %q:\n%s", want, plainShown)
		}
	}

	// Parallel running agents collapse cleanly into a single live line with total step count.
	c.merge([]wire.TranscriptItem{
		{
			Sequence:   11,
			TurnID:     "turn-1",
			Kind:       wire.ItemKindToolCall,
			ToolCallID: "toolu_agent_2",
			Streaming:  true,
			CreatedAt:  now.Add(-11 * time.Second),
			Payload: json.RawMessage(`{
				"kind":"agent",
				"name":"Agent",
				"arguments":{"description":"Finish offer: Bunkering"},
				"subagent_step_count":5,
				"subagent_last_activity_at":"2026-12-30T17:09:59Z",
				"subagent_steps":[
					{"id":"b1","kind":"tool","tool":"grep","summary":"bunkering in offers/","status":"running","started_at":"2026-12-30T17:09:59Z"}
				]
			}`),
		},
	})
	c.changed()
	parallelFolded := ansi.Strip(strings.Join(renderExchange(c, c.exchanges()[0], 110, prefs.WorkFolded, 0, now, ""), "\n"))
	if !strings.Contains(parallelFolded, "8 steps") || !strings.Contains(parallelFolded, "+1 more running") || !strings.Contains(parallelFolded, "bunkering in offers/") {
		t.Fatalf("parallel folded summary missing aggregate subagent progress:\n%s", parallelFolded)
	}
}
