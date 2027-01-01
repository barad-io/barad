package tui

import (
	"encoding/json"
	"errors"
	"os"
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

	// 2. Returning from /shell (execDoneMsg) schedules a clean scrollback redraw so
	// Bubble Tea's closed inline composer is never duplicated above the resumed view.
	_, execCmd := a.Update(execDoneMsg{kind: "shell"})
	if execCmd == nil || !a.sb.isClearing() || len(a.sb.committed) != 0 {
		t.Fatalf("expected execDoneMsg to schedule clean scrollback reset (cmd=%v phase=%v committed=%d)",
			execCmd != nil, a.sb.phase, len(a.sb.committed))
	}
}

func TestComposerDraftsAreSessionSpecificAndPersist(t *testing.T) {
	a, f := setupApp(t, Options{SessionQuery: "ses_checkout"})
	if a.conv == nil || a.conv.id != "ses_checkout" {
		t.Fatalf("expected ses_checkout attached, got %+v", a.conv)
	}
	sdkSession := f.Find("ses_sdk").S
	checkoutSession := f.Find("ses_checkout").S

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

func TestTurnAndSteeredBlockOrdering(t *testing.T) {
	a, _ := setupApp(t, Options{SessionQuery: "ses_checkout"})
	now := time.Now()

	// 1. User prompt arriving before CurrentTurnID commits cleanly without swallowing the next turn.
	a.conv.session.CurrentTurnID = ""
	a.conv.applySync(&api.Sync{
		Session: a.conv.session,
		Items: []wire.TranscriptItem{
			{Sequence: 500, Kind: wire.ItemKindUser, Payload: json.RawMessage(`{"text":"make links work"}`), CreatedAt: now},
		},
		TranscriptNextCursor: 500,
	})
	_ = a.reconcileScrollback()
	if a.sb.phase == sbShrinking {
		_, _ = a.Update(sbSettleMsg{gen: a.sb.gen})
	}
	if !a.sb.committed["user:500"] {
		t.Fatalf("expected user:500 committed, got %v", a.sb.committed)
	}
	a.conv.session.CurrentTurnID = "turn_web_links"
	a.conv.applySync(&api.Sync{
		Session: a.conv.session,
		Turns:   []wire.Turn{{TurnID: "turn_web_links", Status: wire.TurnStatusActive, CreatedAt: now}},
		Items: []wire.TranscriptItem{
			{Sequence: 501, TurnID: "turn_web_links", Kind: wire.ItemKindReasoning, Payload: json.RawMessage(`{"text":"checking"}`), Streaming: true, CreatedAt: now},
		},
		TranscriptNextCursor: 501,
	})
	_ = a.reconcileScrollback()
	if a.sb.committed["turn:turn_web_links"] {
		t.Fatal("active turn must not commit while still running")
	}

	// 2. Active steered turn: initial prompt commits, while pre-steer/steers/post-steer stay live until settled.
	sess := a.conv.session
	sess.CurrentTurnID = "t_steer"
	sess.MachineStatus = wire.MachineStatusHydrated
	sess.UpdatedAt = now.Add(time.Minute)
	a.conv.applySync(&api.Sync{
		Session: sess,
		Turns: []wire.Turn{
			{TurnID: "turn_web_links", Status: wire.TurnStatusCompleted, CreatedAt: now, CompletedAt: now.Add(time.Second)},
			{TurnID: "t_steer", Status: wire.TurnStatusActive, CreatedAt: now.Add(2 * time.Second)},
		},
		Items: []wire.TranscriptItem{
			{Sequence: 900, TurnID: "t_steer", Kind: wire.ItemKindUser, Payload: json.RawMessage(`{"text":"initial question"}`), CreatedAt: now},
			{Sequence: 901, TurnID: "t_steer", Kind: wire.ItemKindAssistant, Payload: json.RawMessage(`{"text":"pre-steer"}`), CreatedAt: now.Add(time.Second)},
			{Sequence: 902, TurnID: "t_steer", Kind: wire.ItemKindUser, Payload: json.RawMessage(`{"text":"steer one"}`), CreatedAt: now.Add(2 * time.Second)},
			{Sequence: 903, TurnID: "t_steer", Kind: wire.ItemKindUser, Payload: json.RawMessage(`{"text":"steer two"}`), CreatedAt: now.Add(3 * time.Second)},
			{Sequence: 904, TurnID: "t_steer", Kind: wire.ItemKindAssistant, Payload: json.RawMessage(`{"text":"post-steer"}`), CreatedAt: now.Add(4 * time.Second)},
		},
		TranscriptNextCursor: 904,
	})
	_ = a.reconcileScrollback()
	if a.sb.phase == sbShrinking {
		_, _ = a.Update(sbSettleMsg{gen: a.sb.gen})
	}
	if !a.sb.committed["turn:turn_web_links"] || !a.sb.committed["user:900"] {
		t.Fatalf("expected completed prior turn and user:900 committed, got %v", a.sb.committed)
	}
	if a.sb.committed["turn:t_steer"] || a.sb.committed["user:902"] || a.sb.committed["user:903"] || a.sb.committed["turn:t_steer:904"] {
		t.Fatalf("expected active steered turn segments to wait until settled, committed=%v", a.sb.committed)
	}

	// 3. Settled steered turn splits chronologically across user steers.
	sess.CurrentTurnID = ""
	sess.LatestTerminalTurnID = "t_steer"
	sess.LatestTerminalTurnStatus = wire.TurnStatusCompleted
	sess.UpdatedAt = now.Add(2 * time.Minute)
	a.conv.applySync(&api.Sync{
		Session:              sess,
		Turns:                []wire.Turn{{TurnID: "t_steer", Status: wire.TurnStatusCompleted, CreatedAt: now, CompletedAt: now.Add(10 * time.Second)}},
		TranscriptNextCursor: 904,
	})
	var keys []string
	for _, b := range a.conv.blocks() {
		if b.key == "user:900" || strings.HasPrefix(b.key, "turn:t_steer") || b.key == "user:902" || b.key == "user:903" {
			keys = append(keys, b.key)
		}
	}
	wantKeys := []string{"user:900", "turn:t_steer", "user:902", "user:903", "turn:t_steer:904"}
	if strings.Join(keys, ",") != strings.Join(wantKeys, ",") {
		t.Fatalf("unexpected block order: got %v, want %v", keys, wantKeys)
	}

	// 4. Late steer with no further reply before cancel places trailing turn end after steer.
	sess.LatestTerminalTurnID = "t_late"
	sess.LatestTerminalTurnStatus = wire.TurnStatusCancelled
	sess.UpdatedAt = now.Add(3 * time.Minute)
	a.conv.applySync(&api.Sync{
		Session: sess,
		Turns:   []wire.Turn{{TurnID: "t_late", Status: wire.TurnStatusCancelled, CreatedAt: now.Add(20 * time.Second), CompletedAt: now.Add(25 * time.Second)}},
		Items: []wire.TranscriptItem{
			{Sequence: 910, TurnID: "t_late", Kind: wire.ItemKindUser, Payload: json.RawMessage(`{"text":"second task"}`), CreatedAt: now.Add(20 * time.Second)},
			{Sequence: 911, TurnID: "t_late", Kind: wire.ItemKindAssistant, Payload: json.RawMessage(`{"text":"starting"}`), CreatedAt: now.Add(21 * time.Second)},
			{Sequence: 912, TurnID: "t_late", Kind: wire.ItemKindUser, Payload: json.RawMessage(`{"text":"stop"}`), CreatedAt: now.Add(22 * time.Second)},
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

	// Re-gated zero-output auth_required turn prunes the reverted user item, empty turn,
	// and clears scrollback when that user item was already committed.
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
	_ = a.reconcileScrollback()
	if a.sb.phase == sbShrinking {
		_, _ = a.Update(sbSettleMsg{gen: a.sb.gen})
	}
	if !a.sb.committed["user:700"] {
		t.Fatalf("expected user:700 committed before re-gate, got %v", a.sb.committed)
	}
	a.conv.syncing = true
	_, _ = a.Update(syncMsg{
		id: a.conv.session.SessionID,
		data: &api.Sync{
			Session: a.conv.session,
			PendingMessages: []api.PendingMessage{
				{RequestID: "req_regate", Text: "retry me", Kind: "inbox"},
			},
			TranscriptNextCursor: 700,
		},
	})
	for _, it := range a.conv.items {
		if it.Sequence == 700 {
			t.Fatal("expected re-gated user item seq 700 to be pruned from conversation items")
		}
	}
	if _, exists := a.conv.turns["turn_expired"]; exists {
		t.Fatal("expected re-gated empty turn_expired to be pruned from conversation turns")
	}
	if a.sb.committed["user:700"] || !a.sb.isClearing() {
		t.Fatalf("expected re-gate of committed user:700 to reset scrollback (committed=%v phase=%v)", a.sb.committed["user:700"], a.sb.phase)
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

	// 3. Queued prompt pop/cancel (Alt+Up / /pop) calls DELETE /sessions/{id}/messages/{req} and pulls text back to composer.
	a.comp.Reset()
	fake.Mu.Lock()
	fs := fake.Find(a.conv.id)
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
	// Closing pager transitions sbExitingAlt -> sbClearing -> sbReady and redraws all blocks.
	_, exitCmd := a.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	if exitCmd == nil || a.sb.phase != sbExitingAlt {
		t.Fatalf("expected closing pager to enter sbExitingAlt (phase=%v cmd=%v)", a.sb.phase, exitCmd != nil)
	}
	_, clearCmd := a.Update(sbSettleMsg{gen: a.sb.gen})
	if clearCmd == nil || !a.sb.isClearing() {
		t.Fatalf("expected alt exit settle to clear scrollback (phase=%v cmd=%v)", a.sb.phase, clearCmd != nil)
	}
	_, redrawCmd := a.Update(sbSettleMsg{gen: a.sb.gen})
	if !a.sb.headerPrinted || !a.sb.committed["user:5"] || redrawCmd == nil {
		t.Fatalf("expected primary scrollback redraw after pager exit (header=%v committed=%v cmd=%v)", a.sb.headerPrinted, a.sb.committed, redrawCmd != nil)
	}
}
