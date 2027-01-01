package tui

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/barad-io/barad/wire"
)

func TestOSC7501SessionIDAndSwitchClear(t *testing.T) {
	if got := programStatusID("ses_checkout"); got != "ses_checkout" {
		t.Fatalf("short ID = %q, want ses_checkout", got)
	}
	longID := "session-0123456789abcdef0123456789abcdef"
	gotLong := programStatusID(longID)
	if gotLong != "session-/0123456789abcdef0123456789abcdef" {
		t.Fatalf("long ID = %q", gotLong)
	}
	if strings.ReplaceAll(gotLong, "/", "") != longID {
		t.Fatalf("stripped ID mismatch")
	}

	var st statusTracker
	c1 := newConversation(wire.Session{SessionID: longID, Name: "Checkout", Agent: "claude", RuntimeVersion: 2, CurrentTurnID: "t1"})
	ps1 := st.compute(c1)
	if ps1.ID != gotLong {
		t.Fatalf("compute ID = %q, want %q", ps1.ID, gotLong)
	}
	seq1 := ansi.SetProgramStatus(ps1)
	if !strings.Contains(seq1, "id="+gotLong) {
		t.Fatalf("OSC 7501 omitted id: %q", seq1)
	}
	if st.emit(c1) == nil {
		t.Fatal("expected initial emit cmd")
	}

	// Switching to a second session clears the previous record before reporting the new one.
	c2 := newConversation(wire.Session{SessionID: "ses_sdk", Name: "SDK", Agent: "codex", RuntimeVersion: 2})
	if cmd := st.emit(c2); cmd == nil {
		t.Fatal("expected emit cmd on session switch")
	}
	if st.lastID != "ses_sdk" {
		t.Fatalf("lastID = %q, want ses_sdk", st.lastID)
	}
}

func TestOSC7577ResumeProtocolEncodingAndMAC(t *testing.T) {
	// Without OSC7577_TOKEN, report and clear are strict no-ops.
	rtEmpty := resumeTracker{tokenLoaded: true, token: ""}
	if seq := rtEmpty.report("ses_checkout"); seq != "" {
		t.Fatalf("expected empty without token, got %q", seq)
	}

	// Verify exact MAC against the spec's worked example:
	// pid=74877:time=1795543200:clear=1 with token "dummy-token-replace-me"
	fixedTime := time.Unix(1795543200, 0)
	rt := resumeTracker{
		tokenLoaded: true,
		token:       "dummy-token-replace-me",
		pid:         74877,
		program:     "/usr/local/bin/barad",
		now:         func() time.Time { return fixedTime },
	}

	seq := rt.report("session-0123456789abcdef0123456789abcdef")
	if !strings.HasPrefix(seq, "\x1b]7577;") || !strings.HasSuffix(seq, "\x1b\\") {
		t.Fatalf("malformed OSC 7577 framing: %q", seq)
	}
	inner := strings.TrimSuffix(strings.TrimPrefix(seq, "\x1b]7577;"), "\x1b\\")
	idx := strings.LastIndex(inner, ":mac=")
	if idx < 0 {
		t.Fatalf("missing :mac= suffix: %q", inner)
	}
	body, gotMAC := inner[:idx], inner[idx+5:]
	wantSum := sha256.Sum256([]byte(body + ":dummy-token-replace-me"))
	if gotMAC != hex.EncodeToString(wantSum[:]) {
		t.Fatalf("mac = %s, want %s", gotMAC, hex.EncodeToString(wantSum[:]))
	}
	wantArgv := base64.StdEncoding.EncodeToString([]byte("/usr/local/bin/barad")) + "," +
		base64.StdEncoding.EncodeToString([]byte("session-0123456789abcdef0123456789abcdef"))
	if body != "pid=74877:time=1795543200:argv="+wantArgv {
		t.Fatalf("unexpected body: %q", body)
	}

	// Duplicate report for same session is a no-op.
	if dup := rt.report("session-0123456789abcdef0123456789abcdef"); dup != "" {
		t.Fatalf("expected deduplicated no-op, got %q", dup)
	}

	// Clear produces the exact spec body + MAC.
	clr := rt.clearSeq()
	clrInner := strings.TrimSuffix(strings.TrimPrefix(clr, "\x1b]7577;"), "\x1b\\")
	clrBody := "pid=74877:time=1795543200:clear=1"
	clrSum := sha256.Sum256([]byte(clrBody + ":dummy-token-replace-me"))
	wantClr := clrBody + ":mac=" + hex.EncodeToString(clrSum[:])
	if clrInner != wantClr {
		t.Fatalf("clear = %q, want %q", clrInner, wantClr)
	}

	// Second clear is a no-op.
	if clr2 := rt.clearSeq(); clr2 != "" {
		t.Fatalf("expected empty second clear, got %q", clr2)
	}
}

func TestOSC7577ResumeProtocolSingleSession(t *testing.T) {
	fixedTime := time.Unix(1795543200, 0)
	rt := resumeTracker{
		tokenLoaded:   true,
		token:         "dummy-token-replace-me",
		pid:           74877,
		program:       "barad",
		singleSession: true,
		now:           func() time.Time { return fixedTime },
	}
	seq := rt.report("session-0123456789abcdef0123456789abcdef")
	inner := strings.TrimSuffix(strings.TrimPrefix(seq, "\x1b]7577;"), "\x1b\\")
	idx := strings.LastIndex(inner, ":mac=")
	if idx < 0 {
		t.Fatalf("missing :mac= suffix: %q", inner)
	}
	body, gotMAC := inner[:idx], inner[idx+5:]
	wantSum := sha256.Sum256([]byte(body + ":dummy-token-replace-me"))
	if gotMAC != hex.EncodeToString(wantSum[:]) {
		t.Fatalf("mac = %s, want %s", gotMAC, hex.EncodeToString(wantSum[:]))
	}
	wantArgv := base64.StdEncoding.EncodeToString([]byte("barad")) + "," +
		base64.StdEncoding.EncodeToString([]byte("--single")) + "," +
		base64.StdEncoding.EncodeToString([]byte("session-0123456789abcdef0123456789abcdef"))
	if body != "pid=74877:time=1795543200:argv="+wantArgv {
		t.Fatalf("unexpected single-session body: %q", body)
	}
}

func TestRexChromeSyncAndSanitize(t *testing.T) {
	if got := sanitizeRexLabel("  hello\t\n\x1b[31mworld\x1b[0m  "); got != "hello world" {
		t.Fatalf("sanitizeRexLabel = %q, want %q", got, "hello world")
	}
	if got := sanitizeRexLabel("ok\x1b]52;c;cHduZWQ=\x07title"); got != "oktitle" {
		t.Fatalf("sanitizeRexLabel(OSC52) = %q, want %q", got, "oktitle")
	}
	if got := sanitizeRexLabel("   \n\t "); got != "barad" {
		t.Fatalf("empty sanitizeRexLabel = %q, want barad", got)
	}
	longUTF8 := strings.Repeat("é", 100) // 200 bytes
	gotLong := sanitizeRexLabel(longUTF8)
	if len(gotLong) > maxRexLabelBytes {
		t.Fatalf("sanitized len = %d > %d", len(gotLong), maxRexLabelBytes)
	}
	if gotLong != strings.Repeat("é", maxRexLabelBytes/2) {
		t.Fatalf("unexpected UTF-8 truncation: len=%d", len(gotLong))
	}

	var calls []string
	var moves []string
	rc := rexChrome{
		enabled: true,
		run: func(title string) error {
			calls = append(calls, title)
			return nil
		},
		move: func(sessionID string) error {
			moves = append(moves, sessionID)
			return nil
		},
	}
	c := newConversation(wire.Session{SessionID: "ses_1", Name: "Initial Title", ProjectID: "proj_a"})
	cmd := rc.sync(c)
	if cmd == nil {
		t.Fatal("expected initial chrome sync cmd")
	}
	cmd()
	if len(calls) != 1 || calls[0] != "Initial Title" {
		t.Fatalf("calls = %v, want [Initial Title]", calls)
	}
	if len(moves) != 0 {
		t.Fatalf("expected no move on initial attach, got %v", moves)
	}
	if dup := rc.sync(c); dup != nil {
		t.Fatal("expected duplicate title+project sync to be a no-op")
	}
	c.session.Name = "Renamed Title"
	cmd2 := rc.sync(c)
	if cmd2 == nil {
		t.Fatal("expected chrome sync cmd after rename")
	}
	cmd2()
	if len(calls) != 2 || calls[1] != "Renamed Title" {
		t.Fatalf("calls = %v, want [Initial Title Renamed Title]", calls)
	}
	if len(moves) != 0 {
		t.Fatalf("expected no move on rename-only change, got %v", moves)
	}
	c.session.ProjectID = "proj_b"
	cmd3 := rc.sync(c)
	if cmd3 == nil {
		t.Fatal("expected chrome sync cmd after project change")
	}
	cmd3()
	if len(moves) != 1 || moves[0] != "ses_1" {
		t.Fatalf("moves = %v, want [ses_1]", moves)
	}
	if dup2 := rc.sync(c); dup2 != nil {
		t.Fatal("expected duplicate post-move sync to be a no-op")
	}
}

func TestSingleSessionModeBehavior(t *testing.T) {
	a, _ := setupApp(t, Options{SessionQuery: "ses_checkout", SingleSession: true})
	var renamed []string
	a.chrome = rexChrome{
		enabled: true,
		run: func(title string) error {
			renamed = append(renamed, title)
			return nil
		},
	}

	// Ctrl+P is a no-op in single-session mode.
	if cmd := a.handleKey(press("ctrl+p")); cmd != nil || a.topModal() != nil {
		t.Fatalf("expected ctrl+p no-op in single-session mode, modal=%T", a.topModal())
	}

	// Slash autocomplete hides /sessions and /new.
	for _, m := range slashMatches("/", true) {
		if m.name == "/sessions" || m.name == "/new" {
			t.Fatalf("single-session slashMatches should hide %s", m.name)
		}
	}

	// Explicitly running /sessions or /new shows toast and does not open overlays.
	if _, ok := a.runSlash("/sessions"); !ok || a.topModal() != nil || !strings.Contains(a.toast, "Single-session") {
		t.Fatalf("expected /sessions rejection toast, modal=%T toast=%q", a.topModal(), a.toast)
	}
	if _, ok := a.runSlash("/new"); !ok || a.topModal() != nil || !strings.Contains(a.toast, "Single-session") {
		t.Fatalf("expected /new rejection toast, modal=%T toast=%q", a.topModal(), a.toast)
	}

	// Composer placeholder omits Ctrl+P sessions.
	var compText strings.Builder
	for _, l := range a.renderComposer(100) {
		compText.WriteString(ansi.Strip(l.Paint(nil, 0)))
	}
	if strings.Contains(compText.String(), "Ctrl+P") {
		t.Fatalf("single-session composer should omit Ctrl+P hint: %q", compText.String())
	}

	// Right-side cross-session badge is hidden even when other sessions are active/unread.
	a.sessions = append(a.sessions, wire.Session{
		SessionID:                "ses_other",
		Name:                     "Other",
		CurrentTurnID:            "turn_running",
		LatestTerminalTurnID:     "turn_done",
		LatestTerminalTurnStatus: wire.TurnStatusCompleted,
	})
	if badge := a.otherSessionsBadge(120); len(badge) != 0 {
		t.Fatalf("expected nil otherSessionsBadge in single-session mode, got %d segs", len(badge))
	}

	// Session rename via sessionMutatedMsg triggers rexChrome sync.
	updated := a.conv.session
	updated.Name = "Checkout v2"
	_, cmd := a.Update(sessionMutatedMsg{session: &updated})
	runTeaCmd(cmd)
	if len(renamed) != 1 || renamed[0] != "Checkout v2" {
		t.Fatalf("renamed = %v, want [Checkout v2]", renamed)
	}

	// Deleting (sessionDeletedMsg) exits cleanly without opening pickerOverlay.
	_, detachCmd := a.Update(sessionDeletedMsg{sessionID: a.conv.id})
	if a.topModal() != nil {
		t.Fatalf("expected no pickerOverlay on single-session detach, got %T", a.topModal())
	}
	if detachCmd == nil {
		t.Fatal("expected quit cmd on single-session detach")
	}

	// Missing session on startup in single-session mode sets exit error instead of pickerOverlay.
	a2 := newApp(a.api, Options{SessionQuery: "ses_missing", SingleSession: true})
	_, missCmd := a2.Update(sessionsMsg{sessions: a.sessions})
	if a2.topModal() != nil {
		t.Fatalf("expected no pickerOverlay when single-session target missing, got %T", a2.topModal())
	}
	if a2.exit == nil || missCmd == nil {
		t.Fatalf("expected exit error and quit cmd, exit=%v", a2.exit)
	}
}

func runTeaCmd(cmd tea.Cmd) {
	if cmd == nil {
		return
	}
	msg := cmd()
	if m, ok := msg.(tea.BatchMsg); ok {
		for _, c := range m {
			runTeaCmd(c)
		}
	}
}

func TestWrapIndivisibleInlineCodeAndMaxWidth(t *testing.T) {
	md := "The full build and test suite passed (`paradematch.jai`, `tools/replay.jai`, `tools/level_hashes.jai`, all 2,000 levels + 48 replays in `board_test`, and `meta_test`).\n\n" +
		"- TestFlight: Merry Match build `10103` (`VALID`, `IN_BETA_TESTING` for internal testers)\n" +
		"- Waiting on Mobile Builds run 103 — I'll check `origin/ci-results` as soon as the 4-minute timer fires."

	for _, w := range []int{78, 80, 120, 200} {
		lines := Markdown(md, w)
		var joined []string
		for _, l := range lines {
			plain := ansi.Strip(l.Paint(nil, 0))
			if gotW := ansi.StringWidth(plain); gotW > w {
				t.Fatalf("width %d: line exceeded max width (%d): %q", w, gotW, plain)
			}
			trimmed := strings.TrimRight(plain, " ")
			if strings.HasSuffix(trimmed, " `") || strings.HasSuffix(trimmed, "(`") {
				t.Fatalf("width %d: orphaned opening backtick at end of line: %q", w, plain)
			}
			joined = append(joined, strings.TrimSpace(plain))
		}
		all := strings.Join(joined, " ")
		for _, want := range []string{"`tools/level_hashes.jai`", "`origin/ci-results`", "internal testers", "as soon as the"} {
			if !strings.Contains(all, want) {
				t.Fatalf("width %d: missing %q in wrapped output: %q", w, want, all)
			}
		}
	}
}

func TestWindowSizeReflowsFlushedScrollback(t *testing.T) {
	a, _ := setupApp(t, Options{SessionQuery: "ses_checkout", SingleSession: true})
	a.w, a.h = 80, 24
	a.sb = newScrollbackState()

	// Flush at narrow 80-col width -> transcriptWidth = 78.
	if cmd := a.reconcileScrollback(); cmd == nil {
		t.Fatal("expected initial flush cmd")
	}
	if a.sb.flushedWidth != 78 {
		t.Fatalf("flushedWidth = %d, want 78", a.sb.flushedWidth)
	}

	// Height-only change should not schedule reflow.
	_, hCmd := a.Update(tea.WindowSizeMsg{Width: 80, Height: 36})
	if hCmd != nil {
		t.Fatal("expected no reflow on height-only resize")
	}

	// Width change (80 -> 200) schedules debounced reflow.
	_, wCmd := a.Update(tea.WindowSizeMsg{Width: 200, Height: 36})
	if wCmd == nil {
		t.Fatal("expected debounce cmd on width resize")
	}
	if a.w != 200 || a.h != 36 {
		t.Fatalf("size = %dx%d, want 200x36", a.w, a.h)
	}

	// Firing resizeReflowMsg clears scrollback and resets flushed state.
	_, resetCmd := a.Update(resizeReflowMsg{gen: a.resizeGen})
	if resetCmd == nil {
		t.Fatal("expected scheduleReset cmd from resizeReflowMsg")
	}
	if !a.sb.isClearing() || a.sb.flushedWidth != 0 || len(a.sb.committed) != 0 {
		t.Fatalf("expected clearing state after resizeReflowMsg, phase=%v flushedWidth=%d committed=%d", a.sb.phase, a.sb.flushedWidth, len(a.sb.committed))
	}

	// Completing scrollback clear immediately re-flushes at 198 cols (200 - 2).
	_, reflushedCmd := a.Update(sbSettleMsg{gen: a.sb.gen})
	if reflushedCmd == nil {
		t.Fatal("expected re-flush cmd after sbSettleMsg")
	}
	if a.sb.flushedWidth != 198 {
		t.Fatalf("reflushedWidth = %d, want 198", a.sb.flushedWidth)
	}
}

func TestTranscriptPagerUsesTranscriptWidthMargin(t *testing.T) {
	a, _ := setupApp(t, Options{SessionQuery: "ses_checkout", SingleSession: true})
	a.w, a.h = 254, 24

	// Inject an ordered list whose items would land on column 254 if wrapped at
	// full terminal width (254) instead of transcriptWidth() (252).
	text := "1. **No shipped plugin API yet.** T3 Code has two open, unmerged proposals—`#34534` (host extensions in Node) and `#40222` (`DO NOT MERGE` experimental plugin kernel)—and closed `#14793` (external sandbox broker). Nothing like Rex's plugin surface is live on `main` today.\n" +
		"2. **Product-layer overlap with Barad.** T3 Code already *is* a multi-harness agent control plane (Claude Code, Codex, Grok, Antigravity, Pi, OpenCode, ACP) with its own server, threads, diffs, terminal, preview browser, and mobile app. Driving **Barad** *inside* T3 Code creates double-orchestration."
	a.conv.merge([]wire.TranscriptItem{{
		Sequence: 99,
		Kind:     wire.ItemKindAssistant,
		TurnID:   "turn_pager",
		Payload:  []byte(`{"text":` + `"` + strings.ReplaceAll(strings.ReplaceAll(text, `\`, `\\`), "\n", `\n`) + `"}`),
	}})
	a.conv.changed()

	p := &transcriptPager{}
	lines := p.lines(a)
	if p.cacheW != 252 {
		t.Fatalf("pager cacheW = %d, want 252 (a.w - 2)", p.cacheW)
	}
	var joined []string
	for i, l := range lines {
		plain := ansi.Strip(l)
		if gotW := ansi.StringWidth(plain); gotW > 252 {
			t.Fatalf("pager line %d exceeded transcriptWidth 252 (%d): %q", i, gotW, plain)
		}
		joined = append(joined, strings.TrimSpace(plain))
	}
	all := strings.Join(joined, " ")
	for _, want := range []string{"live on `main` today.", "Driving Barad inside T3 Code"} {
		if !strings.Contains(all, want) {
			t.Fatalf("pager output missing %q: %q", want, all)
		}
	}
}
