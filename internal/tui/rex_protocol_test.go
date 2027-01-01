package tui

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"strings"
	"testing"
	"time"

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

	// Status lifecycle: working -> blocked:auth -> done -> idle (after ack) -> error.
	var lc statusTracker
	c := newConversation(wire.Session{SessionID: "s1", Name: "API work", Agent: "claude", RuntimeVersion: 2, CurrentTurnID: "t1"})
	if ps := lc.compute(c); ps.State != ansi.ProgramStateWorking || ps.App != "barad" || ps.Title != "API work" {
		t.Fatalf("working status = %+v", ps)
	}
	unauth := false
	c.session.CurrentTurnID = ""
	c.session.AgentAuthenticated = &unauth
	if ps := lc.compute(c); ps.State != ansi.ProgramStateBlocked || ps.Kind != ansi.ProgramStatusKindAuth {
		t.Fatalf("auth blocked status = %+v", ps)
	}
	auth := true
	c.session.AgentAuthenticated = &auth
	c.session.LatestTerminalTurnID = "t1"
	c.session.LatestTerminalTurnStatus = wire.TurnStatusCompleted
	lc.markTurnCompleted("t1")
	if ps := lc.compute(c); ps.State != ansi.ProgramStateDone {
		t.Fatalf("done status = %+v", ps)
	}
	lc.ackUserInput()
	if ps := lc.compute(c); ps.State != ansi.ProgramStateIdle {
		t.Fatalf("idle status after ack = %+v", ps)
	}
	c.session.LatestTerminalTurnStatus = wire.TurnStatusFailed
	if ps := lc.compute(c); ps.State != ansi.ProgramStateError {
		t.Fatalf("error status = %+v", ps)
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
