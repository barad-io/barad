package tui

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"charm.land/lipgloss/v2"
	"github.com/barad-io/barad/internal/api"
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
