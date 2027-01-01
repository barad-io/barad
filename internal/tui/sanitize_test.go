package tui

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/barad-io/barad/internal/api"
	"github.com/barad-io/barad/internal/sessionutil"
	"github.com/barad-io/barad/wire"
	"github.com/charmbracelet/x/ansi"
)

func TestSanitizeTerminalTextStripsUntrustedEscapes(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"osc52_clipboard", "hello\x1b]52;c;cHduZWQ=\x07world", "helloworld"},
		{"osc8_spoofed_link", "\x1b]8;;https://evil.example\x1b\\click\x1b]8;;\x1b\\", "click"},
		{"csi_erase_and_color", "\x1b[2J\x1b[H\x1b[31mred\x1b[0m", "red"},
		{"dcs_payload", "a\x1bP+q544e\x1b\\b", "ab"},
		{"c1_8bit_csi", "x\x9b31my\x9b0mz", "xyz"},
		{"c1_utf8_csi", "x\u009b31my\u009b0mz", "xyz"},
		{"c1_utf8_osc52", "hi\u009d52;c;cHduZWQ=\u009cthere", "hithere"},
		{"valid_utf8_with_0x9b_byte", "ś ▸ 日本語 ✓", "ś ▸ 日本語 ✓"},
		{"cr_and_c0_controls", "line1\r\nline2\t\x00\x07\x08\x7fok", "line1\nline2\tok"},
	}
	for _, tc := range cases {
		if got := SanitizeTerminalText(tc.in); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestLinePaintBlocksUntrustedEscapesAndAllowsPreStyled(t *testing.T) {
	untrusted := Line{S("safe \x1b]52;c;cHduZWQ=\x07 \x1b[2J text", lipgloss.NewStyle())}
	painted := untrusted.Paint(nil, 0)
	if strings.Contains(painted, "\x1b]52;") || strings.Contains(painted, "\x1b[2J") {
		t.Fatalf("Line.Paint leaked untrusted escape sequence: %q", painted)
	}
	if plain := ansi.Strip(painted); plain != "safe   text" {
		t.Fatalf("unexpected plain output: %q", plain)
	}

	// Markdown table cells use PS(...) on already-sanitized painted cells.
	md := "| Col |\n| --- |\n| hi\x1b]52;c;YmFk\x07 |\n"
	lines := Markdown(md, 40)
	var rendered strings.Builder
	for _, l := range lines {
		rendered.WriteString(l.Paint(nil, 0))
		rendered.WriteByte('\n')
	}
	if strings.Contains(rendered.String(), "\x1b]52;") {
		t.Fatalf("markdown table leaked OSC 52: %q", rendered.String())
	}
	if !strings.Contains(ansi.Strip(rendered.String()), "hi") {
		t.Fatalf("markdown table lost cell content: %q", ansi.Strip(rendered.String()))
	}
}

func TestRegatedCommittedUserItemResetsScrollback(t *testing.T) {
	now := time.Now().UTC()
	a, _ := setupApp(t, Options{SessionQuery: "checkout"})
	sess := a.conv.session
	sess.RuntimeVersion = wire.RuntimeVersionV2
	sess.MachineStatus = wire.MachineStatusHydrated
	payload, _ := json.Marshal(wire.UserPromptPayload{Text: "hello world", RequestID: "req-1"})
	a.conv.applySync(&api.Sync{
		Session: sess,
		Items: []wire.TranscriptItem{{
			Sequence:  10,
			TurnID:    "turn-1",
			Kind:      wire.ItemKindUser,
			Payload:   payload,
			CreatedAt: now,
		}},
		Turns: []wire.Turn{{TurnID: "turn-1", Status: wire.TurnStatusActive}},
	})
	_ = a.flushCommitted()
	if !a.sb.committed["user:10"] {
		t.Fatalf("expected user:10 committed in scrollback, got %v", a.sb.committed)
	}

	// Server re-gates req-1 back to pending inbox (zero-output auth_required failure).
	a.conv.syncing = true
	_, _ = a.Update(syncMsg{
		id: sess.SessionID,
		data: &api.Sync{
			Session:         sess,
			PendingMessages: []api.PendingMessage{{RequestID: "req-1", Kind: "inbox", Text: "hello world"}},
		},
	})
	if a.sb.committed["user:10"] {
		t.Fatalf("expected scrollback reset when committed user:10 was re-gated, still committed=%v", a.sb.committed)
	}
	if !a.sb.isClearing() {
		t.Fatalf("expected scrollback to enter clearing phase after re-gate")
	}
}

func TestOpenableRejectsControlsAndUnsafeSchemes(t *testing.T) {
	for _, good := range []string{"https://app.barad.io/path?a=1", "http://127.0.0.1:3000", "mailto:support@barad.io"} {
		if !openable(good) {
			t.Errorf("openable(%q) = false, want true", good)
		}
	}
	for _, bad := range []string{
		"",
		"https://",
		"http://",
		"mailto:",
		"file:///etc/passwd",
		"javascript:alert(1)",
		"https://example.com\x1b]52;c;YmFk\x07",
		"https://example.com/\nnewline",
		"https://example.com/\u009b31m",
		"https://example.com/\x9c\x9d52;c;YmFk\x9c",
	} {
		if openable(bad) {
			t.Errorf("openable(%q) = true, want false", bad)
		}
	}
}

func TestWave5TUIHardeningAndUX(t *testing.T) {
	// 1. Slash command 3-tier ranking puts exact aliases first.
	for q, want := range map[string]string{
		"/n": "/new",
		"/e": "/edit",
		"/q": "/quit",
		"/m": "/model",
		"/s": "/sessions",
	} {
		m := slashMatches(q, false)
		if len(m) == 0 || m[0].name != want {
			t.Fatalf("slashMatches(%q)[0] = %v, want %s", q, m, want)
		}
	}

	// 2. statusTracker UTF-8-safe truncation never splits multi-byte runes.
	var st statusTracker
	longName := strings.Repeat("é", 40) + "\x1b]0;evil\x07"
	conv := newConversation(wire.Session{SessionID: "ses_1", Name: longName, Agent: "claude", RuntimeVersion: 2})
	ps := st.compute(conv)
	if !utf8.ValidString(ps.Title) || len(ps.Title) > 64 || strings.Contains(ps.Title, "\x1b") {
		t.Fatalf("invalid status title: %q (len=%d)", ps.Title, len(ps.Title))
	}

	// 3. windowTitle sanitizes control sequences.
	a, _ := setupApp(t, Options{SessionQuery: "checkout"})
	a.conv.session.Name = "Fix\x1b]2;pwned\x07\nbug"
	if wt := a.windowTitle(); strings.Contains(wt, "\x1b") || strings.Contains(wt, "\n") {
		t.Fatalf("windowTitle leaked control chars: %q", wt)
	}

	// 4. Paste routes into active overlay editor and is ignored in transcript pager.
	a.comp.Reset()
	a.transcript = &transcriptPager{}
	_, _ = a.Update(tea.PasteMsg{Content: "ignored-in-pager"})
	if a.comp.Value() != "" {
		t.Fatalf("paste leaked to composer while in pager: %q", a.comp.Value())
	}
	a.transcript = nil

	a.ov = &listOverlay{kind: ovSettings, input: &inputPrompt{label: "Rename:"}}
	_, _ = a.Update(tea.PasteMsg{Content: "new-name\nline2"})
	lo := a.ov.(*listOverlay)
	if got := lo.input.editor.Value(); got != "new-name line2" {
		t.Fatalf("paste into listOverlay input = %q, want %q", got, "new-name line2")
	}

	// 5. Stable listOverlay controller sync preserves active input/confirm/viewer/parent/busy.
	parent := &listOverlay{kind: ovProjects}
	loSettings := a.openOverlay(a.newSettingsOverlay())
	loSettings.parent = parent
	loSettings.input = &inputPrompt{label: "Rename:"}
	loSettings.input.editor.Insert("new-name")
	a.notifyOverlay(topicSession)
	lo2 := a.ov.(*listOverlay)
	if lo2 != loSettings || lo2.input == nil || lo2.input.editor.Value() != "new-name" || lo2.parent != parent {
		t.Fatalf("notifyOverlay dropped controller state: same=%v input=%v parent=%v", lo2 == loSettings, lo2.input, lo2.parent)
	}

	// 6. Silent preference suppresses background transition toasts.
	a.ov = nil
	a.toast = ""
	a.prefs.Silent = true
	prev := map[string]wire.Session{
		"ses_other": {SessionID: "ses_other", Name: "Other", LatestTerminalTurnID: "t1"},
	}
	a.sessions = append(a.sessions, wire.Session{
		SessionID:                "ses_other",
		Name:                     "Other",
		LatestTerminalTurnID:     "t2",
		LatestTerminalTurnStatus: wire.TurnStatusCompleted,
	})
	a.notifyBackgroundTransitions(prev)
	if a.toast != "" {
		t.Fatalf("expected silent mode to suppress background toast, got %q", a.toast)
	}

	// 7. SanitizeLabel also sanitizes and bounds fallback.
	if got := sessionutil.SanitizeLabel("   ", "bad\x1b]52;c;abc\x07fallback", 64); strings.Contains(got, "\x1b") || got != "bad ]52;c;abc fallback" {
		t.Fatalf("SanitizeLabel fallback = %q", got)
	}

	// 8. wrapCodeLine strips ANSI before truncating and preserves every rune.
	wrapped := wrapCodeLine(Line{S("\x1b[31mabcdef\x1b[0m", lipgloss.NewStyle())}, 5)
	var joined strings.Builder
	for _, l := range wrapped {
		joined.WriteString(ansi.Strip(l.Paint(nil, 0)))
	}
	if joined.String() != "abcdef" {
		t.Fatalf("wrapCodeLine corrupted ANSI text: got %q, want %q", joined.String(), "abcdef")
	}

	// 9. queuePrint during sbClearing queues without clobbering sbClearing/gen.
	sb := newScrollbackState()
	_ = sb.startClear("ses_1")
	clearGen := sb.gen
	if cmd := sb.queuePrint([]string{"deferred"}); cmd != nil || sb.phase != sbClearing || sb.gen != clearGen || len(sb.pending) != 1 {
		t.Fatalf("queuePrint during sbClearing clobbered state: phase=%v gen=%d/%d pending=%v", sb.phase, sb.gen, clearGen, sb.pending)
	}
}

// Medium: Pasting bare relative paths or arbitrary local text/secret files must NOT
// silently read and attach local files; only explicit file:// URIs or absolute image
// paths pasted into an empty composer auto-attach.
func TestPasteDoesNotExfiltrateLocalFiles(t *testing.T) {
	a, _ := setupApp(t, Options{SessionQuery: "checkout"})
	a.ov = nil
	a.transcript = nil

	dir := t.TempDir()
	secretPath := filepath.Join(dir, ".env")
	if err := os.WriteFile(secretPath, []byte("SECRET_KEY=supersecret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pngPath := filepath.Join(dir, "shot.png")
	// Minimal valid PNG header so http.DetectContentType identifies image/png.
	pngBytes := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01\x00\x00\x00\x01\x08\x02\x00\x00\x00\x90wS\xde")
	if err := os.WriteFile(pngPath, pngBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Bare relative filename in CWD must NOT attach.
	origWD, _ := os.Getwd()
	t.Cleanup(func() { _ = os.Chdir(origWD) })
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	a.comp.Reset()
	a.attach = nil
	_, _ = a.Update(tea.PasteMsg{Content: ".env"})
	if len(a.attach) != 0 || a.comp.Value() != ".env" {
		t.Fatalf("relative paste auto-attached: attach=%d comp=%q", len(a.attach), a.comp.Value())
	}

	// 2. Absolute path to local text/secret file must NOT attach.
	a.comp.Reset()
	a.attach = nil
	_, _ = a.Update(tea.PasteMsg{Content: secretPath})
	if len(a.attach) != 0 || a.comp.Value() != secretPath {
		t.Fatalf("absolute text paste auto-attached: attach=%d comp=%q", len(a.attach), a.comp.Value())
	}

	// 3. Absolute path to image when composer is non-empty must NOT attach.
	a.comp.Reset()
	a.comp.Insert("see ")
	a.attach = nil
	_, _ = a.Update(tea.PasteMsg{Content: pngPath})
	if len(a.attach) != 0 {
		t.Fatalf("mid-sentence image paste auto-attached: attach=%d", len(a.attach))
	}

	// 4. Absolute path to image into empty composer DOES attach.
	a.comp.Reset()
	a.attach = nil
	_, _ = a.Update(tea.PasteMsg{Content: pngPath})
	if len(a.attach) != 1 || a.attach[0].Name != "shot.png" {
		t.Fatalf("absolute image drop into empty composer failed: attach=%+v", a.attach)
	}

	// 5. Explicit file:// URI DOES attach.
	a.comp.Reset()
	a.attach = nil
	_, _ = a.Update(tea.PasteMsg{Content: "file://" + secretPath})
	if len(a.attach) != 1 || a.attach[0].Name != ".env" {
		t.Fatalf("file:// drag-and-drop failed: attach=%+v", a.attach)
	}
}

func TestListOverlayRegressions(t *testing.T) {
	a, _ := setupApp(t, Options{SessionQuery: "checkout"})
	a.agents = []wire.AgentSpec{{
		ID: "claude", Label: "Claude Code", DefaultModel: "default",
		Models: []wire.AgentModelSpec{{ID: "default", Label: "CLI Default"}},
	}}

	// 1. listOverlay.Key blocks re-entrant enter/cycle while busy != "" (Esc still closes),
	//    and endBusy ignores mismatched overlay/generation tokens.
	runs := 0
	ov := a.openOverlay(&listOverlay{
		kind:  ovSettings,
		title: "Busy",
		items: []listItem{{
			label: "Action",
			run:   func(*app) tea.Cmd { runs++; return nil },
			cycle: func(*app, int) tea.Cmd { runs++; return nil },
		}},
	})
	tok := ov.beginBusy("Saving…")
	_ = ov.Key(a, tea.KeyPressMsg{Code: tea.KeyEnter})
	_ = ov.Key(a, tea.KeyPressMsg{Code: tea.KeyRight})
	if runs != 0 {
		t.Fatalf("busy overlay ran %d actions, want 0", runs)
	}
	a.endBusy(busyToken{ovID: ov.id + 99, gen: tok.gen})
	if ov.busy == "" {
		t.Fatalf("endBusy with mismatched ovID cleared busy lock")
	}
	a.endBusy(tok)
	if ov.busy != "" {
		t.Fatalf("endBusy with matching token did not clear busy lock")
	}
	ov.beginBusy("Saving again…")
	_ = ov.Key(a, tea.KeyPressMsg{Code: tea.KeyEscape})
	if a.ov != nil {
		t.Fatalf("Esc did not dismiss busy overlay")
	}

	// 2. /new overlay updates Project list live when projectsMsg arrives, and handles
	//    createdMsg errors on the main goroutine (no race).
	_ = a.openNewSession("")
	_, _ = a.Update(projectsMsg{projects: []wire.Project{
		{ProjectID: wire.DefaultProjectID, Name: wire.DefaultProjectName},
		{ProjectID: "proj_2", Name: "Infra"},
	}})
	lo := a.ov.(*listOverlay)
	_ = lo.Key(a, tea.KeyPressMsg{Code: tea.KeyRight}) // cycle Project
	lo = a.ov.(*listOverlay)
	if !strings.Contains(lo.items[0].value, "Infra") {
		t.Fatalf("Project row did not refresh on projectsMsg: %q", lo.items[0].value)
	}
	_, _ = a.Update(createdMsg{err: errors.New("quota exceeded"), ovID: lo.id})
	lo = a.ov.(*listOverlay)
	hdr := lo.headerFn(a, 80)
	if len(hdr) == 0 || !strings.Contains(ansi.Strip(hdr[0].Paint(nil, 0)), "quota exceeded") {
		t.Fatalf("createdMsg error did not render in /new header: %+v", hdr)
	}

	// 3. Multiline prompt renders multiple editor lines when editing and single line in row value;
	//    single-line Editor rejects Shift+Enter newlines.
	var promptIdx int
	for i, it := range lo.items {
		if it.label == "Prompt" {
			promptIdx = i
			break
		}
	}
	lo.sel = promptIdx
	_ = lo.Key(a, tea.KeyPressMsg{Code: tea.KeyEnter})
	a.pasteIntoOverlay("line one\nline two")
	edLines := lo.View(a, 60, 12)
	if len(edLines) < 4 {
		t.Fatalf("multiline input rendered %d lines, want >= 4 (label + 2 editor + hint)", len(edLines))
	}
	_ = lo.Key(a, tea.KeyPressMsg{Code: tea.KeyEnter})
	lo = a.ov.(*listOverlay)
	rowLines := lo.View(a, 60, 20)
	for _, rl := range rowLines {
		if strings.Contains(rl.Paint(nil, 0), "\n") {
			t.Fatalf("row view leaked embedded newline: %q", rl.Paint(nil, 0))
		}
	}
	sl := Editor{SingleLine: true}
	sl.Insert("abc")
	sl.Key(tea.KeyPressMsg{Code: tea.KeyEnter, Mod: tea.ModShift}, 40)
	sl.Insert("def\nghi")
	if sl.Value() != "abcdef ghi" {
		t.Fatalf("SingleLine editor = %q, want %q", sl.Value(), "abcdef ghi")
	}

	// 4. /model refreshes live turnActive on syncMsg without wiping errMsg, and closeOverlayID never clobbers another overlay.
	a.conv.session.CurrentTurnID = "turn-live"
	_ = a.openModelOverlay()
	mLo := a.ov.(*listOverlay)
	mLo.errMsg = "save failed"
	if len(mLo.headerFn(a, 80)) < 2 {
		t.Fatalf("expected active turn warning + errMsg in /model header")
	}
	a.conv.session.CurrentTurnID = ""
	_, _ = a.Update(syncMsg{id: a.conv.id, data: &api.Sync{Session: a.conv.session}})
	mLo = a.ov.(*listOverlay)
	if got := mLo.headerFn(a, 80); len(got) != 1 || !strings.Contains(ansi.Strip(got[0].Paint(nil, 0)), "save failed") {
		t.Fatalf("syncMsg wiped errMsg or left stale active turn warning: %+v", got)
	}
	other := a.openOverlay(&listOverlay{kind: ovSettings, title: "Settings"})
	a.closeOverlayID(mLo.id)
	if a.ov != other {
		t.Fatalf("closeOverlayID(oldModel) clobbered active ovSettings")
	}

	// 5. ovEnv for project P is never corrupted by an envLoadedMsg for session A.
	projEnv := a.openOverlay(a.newEnvOverlay(api.EnvironmentOwner{Kind: "projects", ID: "proj_p"}, "Project env · P"))
	_, _ = a.Update(envLoadedMsg{
		key:  "sessions/ses_other",
		view: &wire.EnvironmentView{Variables: []wire.EnvironmentVariable{{Name: "LEAKED_VAR", Value: "1"}}},
	})
	for _, it := range projEnv.items {
		if it.label == "LEAKED_VAR" {
			t.Fatalf("cross-owner envLoadedMsg corrupted project env overlay")
		}
	}

	// 6. doneMsg{detachSessionID: other} never detaches the current session, and flash flattens newlines.
	origConv := a.conv
	_, _ = a.Update(doneMsg{detachSessionID: "ses_other"})
	if a.conv != origConv {
		t.Fatalf("doneMsg for another session detached current conversation")
	}
	a.flash("error line 1\nerror line 2", true)
	if strings.Contains(a.toast, "\n") {
		t.Fatalf("flash toast leaked newline: %q", a.toast)
	}
}
