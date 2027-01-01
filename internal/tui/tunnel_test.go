package tui

import (
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/barad-io/barad/internal/fakeapi"
)

func TestSlashTunnelStartBadgeOverlayAndStop(t *testing.T) {
	f := fakeapi.New(0)
	defer f.Srv.Close()
	client := f.SignIn(t, t.TempDir())
	a := newApp(client, Options{})
	defer a.closeAllTunnels()

	// Attach to hydrated session ses_checkout.
	a.attachSession(f.Find("ses_checkout").S)

	// Run `/tunnel 0:3000` (ephemeral local port -> remote 3000).
	cmd, ok := a.runSlash("/tunnel 0:3000")
	if !ok || cmd == nil {
		t.Fatalf("runSlash(/tunnel 0:3000): ok=%v cmd=%v", ok, cmd)
	}
	msg := cmd()
	m, _ := a.Update(msg)
	a = m.(*app)

	at := a.tunnels["ses_checkout"]
	if at == nil {
		t.Fatalf("expected active tunnel for ses_checkout; toast=%q", a.toast)
	}
	fwds := at.sess.Forwards()
	if len(fwds) != 1 || fwds[0].RemotePort != 3000 || fwds[0].LocalPort == 0 {
		t.Fatalf("forwards = %+v", fwds)
	}

	// Footer badge renders the active tunnel.
	badge := a.tunnelBadge()
	if !strings.HasPrefix(badge, "⇄ :") {
		t.Fatalf("tunnelBadge = %q, want ⇄ :…", badge)
	}

	// Verify real TCP echo through the TUI-managed background tunnel.
	conn, err := net.DialTimeout("tcp", fwds[0].LocalAddr(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(conn, "ping-tui"); err != nil {
		t.Fatal(err)
	}
	if cw, ok := conn.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
	}
	got, err := io.ReadAll(conn)
	_ = conn.Close()
	if err != nil || string(got) != "ping-tui" {
		t.Fatalf("echo = %q, err=%v", string(got), err)
	}

	// `/tunnel` with no args opens the Tunnels overlay listing the active forward.
	_, ok = a.runSlash("/tunnel")
	if _, isTM := a.topModal().(*tunnelModal); !ok || !isTM {
		t.Fatalf("expected tunnelModal, got %T", a.topModal())
	}

	// `/tunnel stop` closes the session's tunnel cleanly.
	_, ok = a.runSlash("/tunnel stop")
	if !ok {
		t.Fatal("expected /tunnel stop to be handled")
	}
	if len(a.tunnels) != 0 || a.tunnelBadge() != "" {
		t.Fatalf("expected all tunnels stopped, remaining=%d badge=%q", len(a.tunnels), a.tunnelBadge())
	}
}
