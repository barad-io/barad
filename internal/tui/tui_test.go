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
	"github.com/barad-io/barad/internal/sessionutil"
	"github.com/barad-io/barad/wire"
)

func setupApp(t *testing.T, opts Options) (*app, *fakeapi.API) {
	t.Helper()
	f := fakeapi.New(0)
	t.Cleanup(f.Srv.Close)
	open := sessionutil.OpenURL
	sessionutil.OpenURL = func(string) error { return nil }
	t.Cleanup(func() { sessionutil.OpenURL = open })
	c := f.SignIn(t, t.TempDir())
	a := newApp(c, opts)
	a.w, a.h = 100, 32
	// Drive initial commands synchronously.
	runCmd(a, a.list())
	for a.conv != nil && a.sb.phase != sbReady {
		_, next := a.Update(sbSettleMsg{gen: a.sb.gen})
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

func TestPickerSpaceFilterAndCtrlRReadToggle(t *testing.T) {
	a, _ := setupApp(t, Options{})

	// Pressing Space types a space into the filter box (does NOT toggle read/unread).
	p := a.topModal().(*pickerOverlay)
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

	// Ctrl+R toggles read/unread on the highlighted session.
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
	// Mark all unread sessions read via the mark-all-read action row.
	rows = p.filtered(a)
	p.sel = len(rows) + 1
	_, _ = a.Update(press("enter"))
	for _, s := range rows {
		if api.Unread(s, a.prefs.Reviewed[s.SessionID]) {
			t.Fatalf("expected mark-all-read to mark %s read", s.SessionID)
		}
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
	pager, ok := a.topModal().(*transcriptPager)
	if !ok {
		t.Fatal("expected PgUp to open transcript pager")
	}
	v := a.View()
	if !v.AltScreen {
		t.Fatal("expected transcript pager to render on AltScreen so primary scrollback stays clean")
	}
	if v.MouseMode != tea.MouseModeNone {
		t.Fatalf("expected MouseModeNone in transcript pager, got %v", v.MouseMode)
	}

	// Scroll up to top with Home, then down to bottom with End.
	_, _ = a.Update(press("home"))
	if pager.scroll != 0 {
		t.Fatalf("expected Home to jump to top (0), got %d", pager.scroll)
	}
	_, _ = a.Update(press("down"))
	if pager.scroll != 1 {
		t.Fatalf("expected Down to scroll to line 1, got %d", pager.scroll)
	}
	_, _ = a.Update(press("end"))
	if pager.scroll == 0 {
		t.Fatal("expected End to scroll down to bottom of multi-page transcript")
	}

	// Pressing PgDn when already at the bottom exits cleanly back to primary buffer.
	_, _ = a.Update(press("pgdown"))
	if a.topModal() != nil {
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
	if _, ok := a.topModal().(*transcriptPager); !ok {
		t.Fatal("expected second PgUp to open transcript pager")
	}
	_, _ = a.Update(press("esc"))
	if a.topModal() != nil {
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
	// Switching to a different session must gate reconcileScrollback until ClearScreen
	// flushes, then flush cleanly once sbSettleMsg arrives.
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
		t.Fatal("reconcileScrollback must wait until sbSettleMsg arrives")
	}
	// Once sbSettleMsg arrives, clearing finishes and header prints.
	_, next := a.Update(sbSettleMsg{gen: a.sb.gen})
	if a.sb.isClearing() {
		t.Fatal("expected sbSettleMsg to finish clearing")
	}
	if !a.sb.headerPrinted || next == nil {
		t.Fatalf("expected reconcileScrollback to print new session header after clear (headerPrinted=%v, next=%v)", a.sb.headerPrinted, next != nil)
	}

	// Re-selecting the ALREADY-attached session in the picker must NOT reset
	// headerPrinted/committed or duplicate scrollback.
	if a.sb.phase != sbReady {
		_, _ = a.Update(sbSettleMsg{gen: a.sb.gen})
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

func TestCtrlDQuitsAndCtrlCDoesNotQuit(t *testing.T) {
	a, _ := setupApp(t, Options{SessionQuery: "checkout"})

	containsQuit := func(cmd tea.Cmd) bool {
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
		walk(cmd)
		return sawQuit
	}

	// Ctrl+C clears composer input first, and on empty input flashes hint instead of quitting.
	typeStr(a, "draft")
	_, cmd := a.Update(press("ctrl+c"))
	if a.comp.Value() != "" {
		t.Fatalf("expected Ctrl+C to clear input, got %q", a.comp.Value())
	}
	if containsQuit(cmd) {
		t.Fatal("Ctrl+C on non-empty input must not return quit cmd")
	}
	_, cmd = a.Update(press("ctrl+c"))
	if containsQuit(cmd) {
		t.Fatal("Ctrl+C on empty input must not quit barad")
	}

	// Ctrl+D returns tea.Quit (wrapped in batch with status clear).
	_, quitCmd := a.Update(press("ctrl+d"))
	if quitCmd == nil {
		t.Fatal("expected Ctrl+D to return quit command")
	}
	if !containsQuit(quitCmd) {
		t.Fatal("expected Ctrl+D command to emit tea.QuitMsg")
	}
}

func TestDeferredFlushAfterTallLiveView(t *testing.T) {
	a, _ := setupApp(t, Options{SessionQuery: "checkout"})
	_ = a.View()
	idleChromeLines := a.sb.lastViewLines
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
	if a.sb.lastViewLines <= idleChromeLines {
		t.Fatalf("expected tall live view (>chrome %d lines), got %d", idleChromeLines, a.sb.lastViewLines)
	}

	// Turn finishes: reconcileScrollback must enter sbShrinking without marking
	// the turn committed yet, so View() shrinks to 1 line before raw CRLF writes.
	a.conv.session.CurrentTurnID = ""
	a.conv.applySync(&api.Sync{
		Session: a.conv.session,
		Turns:   []wire.Turn{{TurnID: "t_live", Status: wire.TurnStatusCompleted, CreatedAt: now, CompletedAt: now}},
		Items: []wire.TranscriptItem{
			{Sequence: 91, TurnID: "t_live", Kind: wire.ItemKindAssistant, Payload: json.RawMessage(`{"text":"line 1\nline 2\nline 3\nline 4\nline 5\nline 6\nline 7\nline 8"}`), Streaming: false, CreatedAt: now},
		},
		TranscriptNextCursor: 91,
	})
	_ = a.reconcileScrollback()
	if a.sb.committed["turn:t_live"] || a.sb.phase != sbShrinking {
		t.Fatalf("expected settled turn to defer commit and enter sbShrinking (committed=%v phase=%v)", a.sb.committed["turn:t_live"], a.sb.phase)
	}
	// While sbShrinking, View() collapses to a single-line status footer so
	// Bubble Tea parks the relative cursor at y == 0 without flashing a blank void.
	if got := a.View().Content; got == "" || strings.Contains(got, "\n") {
		t.Fatalf("expected single-line footer View() during sbShrinking, got %q", got)
	}
	// sbSettleMsg commits and writes with raw CRLF (no CSI IL) and restores normal View().
	_, drainCmd := a.Update(sbSettleMsg{gen: a.sb.gen})
	if !a.sb.committed["turn:t_live"] || drainCmd == nil || a.sb.phase != sbReady {
		t.Fatalf("expected sbSettleMsg to commit turn and return to sbReady (committed=%v, cmd=%v, phase=%v)", a.sb.committed["turn:t_live"], drainCmd != nil, a.sb.phase)
	}
	_ = a.View()
	if a.sb.lastViewLines != idleChromeLines {
		t.Fatalf("expected idle View() == chrome (%d lines) after drain, got %d", idleChromeLines, a.sb.lastViewLines)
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
	if a.sb.phase != sbReady || a.sb.needsClear || !a.sb.headerPrinted {
		t.Fatalf("expected immediate atomic flush on fresh launch (phase=%v needsClear=%v header=%v)",
			a.sb.phase, a.sb.needsClear, a.sb.headerPrinted)
	}

	// 2. Subsequent reset (e.g. Ctrl+T / resize reflow) clears once in scheduleReset and
	// does NOT leave needsClear=true (avoiding a duplicate CSI 2J/3J on re-flush).
	if cmd := a.sb.scheduleReset(false); cmd == nil {
		t.Fatal("expected scheduleReset cmd")
	}
	if !a.sb.isClearing() || a.sb.needsClear {
		t.Fatalf("expected scheduleReset to enter sbClearing with needsClear=false (phase=%v needsClear=%v)", a.sb.phase, a.sb.needsClear)
	}
	// During sbClearing on an already-initialized session, View() shows single-line footer (not "Loading conversation…").
	if got := ansi.Strip(a.View().Content); got == "" || strings.Contains(got, "\n") || strings.Contains(got, "Loading conversation") {
		t.Fatalf("expected 1-line footer during in-place sbClearing, got %q", got)
	}
	_, flushCmd := a.Update(sbSettleMsg{gen: a.sb.gen})
	if flushCmd == nil || a.sb.phase != sbReady || a.sb.needsClear {
		t.Fatalf("expected immediate re-flush after sbSettleMsg (cmd=%v phase=%v needsClear=%v)",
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
	_ = a.reconcileScrollback()
	if a.sb.phase == sbShrinking {
		_, _ = a.Update(sbSettleMsg{gen: a.sb.gen})
	}
	if !a.sb.committed["user:500"] {
		t.Fatalf("expected immutable user prompt user:500 to commit cleanly, got %v", a.sb.committed)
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
	_ = a.reconcileScrollback()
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
	_ = a.reconcileScrollback()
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
	_ = a.reconcileScrollback()
	if a.sb.phase == sbShrinking {
		_, _ = a.Update(sbSettleMsg{gen: a.sb.gen})
	}
	if !a.sb.committed["turn:turn_web_links"] || !a.sb.committed["user:503"] {
		t.Fatalf("expected turn:turn_web_links and user:503 committed in order, got %v", a.sb.committed)
	}
}

func TestBackgroundTasksStandingNewerSessionAndRegatePrune(t *testing.T) {
	a, _ := setupApp(t, Options{SessionQuery: "ses_checkout"})
	now := time.Now()

	a.conv.session.CurrentTurnID = ""
	a.conv.session.MachineStatus = wire.MachineStatusHydrated
	a.conv.session.ActiveBackgroundTasks = 2
	a.conv.session.BackgroundTasks = []string{"Run integration tests", "Research auth"}
	a.conv.changed()
	st := api.StandingOf(a.conv.session, "", false)
	if st.Word != "running" || st.Group != api.Running {
		t.Fatalf("expected StandingOf with active_background_tasks=2 to be running/Running, got %+v", st)
	}
	if osc := a.status.compute(a.conv); osc.State != ansi.ProgramStateWorking {
		t.Fatalf("expected OSC 7501 working for background tasks, got %+v", osc)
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

	// Re-gated zero-output auth_required turn prunes the reverted user item + empty turn.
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
	_ = a.reconcileScrollback()
	if a.sb.phase == sbShrinking {
		_, _ = a.Update(sbSettleMsg{gen: a.sb.gen})
	}
	// Initial prompt commits immediately, while pre-steer segment, steers, and post-steer segment stay live in order.
	if !a.sb.committed["user:900"] {
		t.Fatal("expected initial user prompt user:900 to commit")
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
	a.openModal(p)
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
	_ = p.Update(a, tea.KeyPressMsg{Code: tea.KeyDown}) // move highlight from ses_newer -> ses_older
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
	// Once sbSettleMsg lands, reconcileScrollback re-draws all settled blocks immediately.
	_, flushCmd := a.Update(sbSettleMsg{gen: a.sb.gen})
	if !a.sb.headerPrinted || len(a.sb.committed) == 0 || flushCmd == nil {
		t.Fatalf("expected session to re-draw after sbSettleMsg (header=%v, committed=%d, cmd=%v)", a.sb.headerPrinted, len(a.sb.committed), flushCmd != nil)
	}

	// 2. Toggling tool verbosity inside /account (alt screen) defers redraw until exiting alt screen.
	_ = a.openAccountOverlay()
	_ = a.cycleWork()
	if !a.sb.clearAfterAlt {
		t.Fatal("expected cycleWork inside alt-screen overlay to set clearAfterAlt=true")
	}
	// Closing overlay exits alt screen -> sbSettleMsg triggers clear -> sbSettleMsg re-draws.
	_, exitCmd := a.Update(press("esc"))
	if exitCmd == nil || a.sb.phase != sbExitingAlt {
		t.Fatalf("expected closing overlay to enter sbExitingAlt (phase=%v, cmd=%v)", a.sb.phase, exitCmd != nil)
	}
	_, clearCmd := a.Update(sbSettleMsg{gen: a.sb.gen})
	if clearCmd == nil || !a.sb.isClearing() {
		t.Fatalf("expected sbSettleMsg after alt exit to trigger scrollback clear (phase=%v, cmd=%v)", a.sb.phase, clearCmd != nil)
	}
	_, redrawCmd := a.Update(sbSettleMsg{gen: a.sb.gen})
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

	// 1. Completely idle online session stops ticking (zero idle wakeups on live WS).
	if got := a.desiredTickInterval(); got != 0 {
		t.Fatalf("expected 0 tick interval when completely idle, got %v", got)
	}
	a.tickInterval = 0

	// 2. Open picker -> slow 5s tick so relative ago() timestamps stay fresh.
	a.openModal(&pickerOverlay{})
	if got := a.desiredTickInterval(); got != slowTickEvery {
		t.Fatalf("expected slowTickEvery (%v) with open picker, got %v", slowTickEvery, got)
	}
	a.closeModals()

	// 3. Another active session stays at 0 (WS pushes updates; no fallback list poll).
	a.sessions = append(a.sessions, wire.Session{SessionID: "ses_other", CurrentTurnID: "turn_other", MachineStatus: wire.MachineStatusHydrated})
	if got := a.desiredTickInterval(); got != 0 {
		t.Fatalf("expected 0 tick interval when another session is running on WS, got %v", got)
	}
	a.sessions = a.sessions[:len(a.sessions)-1]

	// 4. Starting a turn immediately starts fastTickEvery (100ms) via ensureTick().
	a.conv.session.CurrentTurnID = "turn_active"
	if got := a.desiredTickInterval(); got != fastTickEvery {
		t.Fatalf("expected fastTickEvery (%v) during active turn, got %v", fastTickEvery, got)
	}
	if cmd := a.ensureTick(); cmd == nil || a.tickInterval != fastTickEvery {
		t.Fatalf("expected ensureTick to immediately start fastTickEvery, got interval=%v cmd=%v", a.tickInterval, cmd != nil)
	}
	a.conv.session.CurrentTurnID = ""

	// 5. Toast keeps fast tick alive until 5s expiry, then auto-clears and stops ticking.
	a.flash("Saved", false)
	if got := a.desiredTickInterval(); got != fastTickEvery {
		t.Fatalf("expected fastTickEvery while toast active, got %v", got)
	}
	_, _ = a.Update(tickMsg{at: a.toastAt.Add(6 * time.Second), gen: a.tickGen})
	if a.toast != "" {
		t.Fatalf("expected expired toast to auto-clear, got %q", a.toast)
	}
	if got := a.desiredTickInterval(); got != 0 {
		t.Fatalf("expected 0 tick interval after toast auto-clears, got %v", got)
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
	pager := a.topModal().(*transcriptPager)
	pager.scroll = 0
	upCmd := pager.Update(a, tea.KeyPressMsg{Code: tea.KeyUp})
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
