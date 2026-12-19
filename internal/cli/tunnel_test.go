package cli

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/barad-io/barad/internal/fakeapi"
)

func TestTunnelCLIForwardsPort(t *testing.T) {
	f := fakeapi.New(0)
	defer f.Srv.Close()
	client := f.SignIn(t, t.TempDir())

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pr, pw := io.Pipe()
	defer pr.Close()
	done := make(chan error, 1)
	go func() {
		defer pw.Close()
		done <- Run(ctx, client, []string{"tunnel", "ses_checkout", "0:3000", "--json"}, strings.NewReader(""), pw)
	}()

	// Read the JSON object reporting the bound ephemeral local port.
	var info struct {
		SessionID string `json:"session_id"`
		Forwards  []struct {
			BindHost   string `json:"bind_host"`
			LocalPort  int    `json:"local_port"`
			RemotePort uint16 `json:"remote_port"`
		} `json:"forwards"`
	}
	if err := json.NewDecoder(pr).Decode(&info); err != nil {
		t.Fatalf("decode tunnel JSON: %v", err)
	}
	if len(info.Forwards) != 1 || info.SessionID != "ses_checkout" || info.Forwards[0].RemotePort != 3000 || info.Forwards[0].LocalPort == 0 {
		t.Fatalf("unexpected tunnel output: %+v", info)
	}

	// Send bytes through the forwarded port and verify echo from fakeapi's tunnel relay.
	conn, err := net.DialTimeout("tcp", (&net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: info.Forwards[0].LocalPort}).String(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	const want = "GET / HTTP/1.1\r\nHost: localhost\r\n\r\n"
	if _, err := io.WriteString(conn, want); err != nil {
		t.Fatal(err)
	}
	if cw, ok := conn.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
	}
	got, err := io.ReadAll(conn)
	_ = conn.Close()
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Fatalf("got %q, want %q", string(got), want)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("tunnel CLI exited with error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("tunnel CLI did not stop on cancel")
	}
}
