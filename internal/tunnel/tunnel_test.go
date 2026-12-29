package tunnel

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	jinn "usejinn.com/go"
)

func TestParseSpec(t *testing.T) {
	cases := []struct {
		raw, def string
		want     Spec
		wantErr  bool
	}{
		{"3000", "127.0.0.1", Spec{BindHost: "127.0.0.1", LocalPort: 3000, RemotePort: 3000}, false},
		{"8080:3000", "127.0.0.1", Spec{BindHost: "127.0.0.1", LocalPort: 8080, RemotePort: 3000}, false},
		{"0:5173", "", Spec{BindHost: "127.0.0.1", LocalPort: 0, RemotePort: 5173}, false},
		{"0.0.0.0:8080:3000", "127.0.0.1", Spec{BindHost: "0.0.0.0", LocalPort: 8080, RemotePort: 3000}, false},
		{"0", "127.0.0.1", Spec{}, true},
		{"3000:0", "127.0.0.1", Spec{}, true},
		{"abc", "127.0.0.1", Spec{}, true},
	}
	for _, tc := range cases {
		got, err := ParseSpec(tc.raw, tc.def)
		if tc.wantErr {
			if err == nil {
				t.Fatalf("ParseSpec(%q): want error, got %+v", tc.raw, got)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Fatalf("ParseSpec(%q) = %+v, %v; want %+v", tc.raw, got, err, tc.want)
		}
	}
}

func TestSessionDynamicForwardsAndFlowControl(t *testing.T) {
	hostPub, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	hostPubStr, err := jinn.FormatEd25519HostPublicKey(hostPub)
	if err != nil {
		t.Fatal(err)
	}
	cPriv, cPubB64, err := jinn.NewE2EKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	cPubKey, err := jinn.DecodeE2EPublicKey(cPubB64)
	if err != nil {
		t.Fatal(err)
	}
	const runID = "run_0123456789abcdef01234567"
	const ticketID = "tkt_0123456789abcdef01234567"

	// Mock E2E tunnel guest that echoes bytes per stream and grants window credit back.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer ws.CloseNow()
		ws.SetReadLimit(128 << 10)
		ctx := r.Context()
		hello, ch, err := jinn.GuestE2EHandshake(hostPriv, "tunnel", runID, ticketID, cPubKey)
		if err != nil {
			return
		}
		if err := ws.Write(ctx, websocket.MessageBinary, hello); err != nil {
			return
		}
		var writeMu sync.Mutex
		send := func(kind byte, body []byte) error {
			writeMu.Lock()
			defer writeMu.Unlock()
			wire, err := ch.Seal(kind, body)
			if err != nil {
				return err
			}
			return ws.Write(ctx, websocket.MessageBinary, wire)
		}
		credits := map[uint32]uint32{}
		for {
			_, wire, err := ws.Read(ctx)
			if err != nil {
				return
			}
			kind, body, err := ch.Open(wire)
			if err != nil {
				return
			}
			sid, payload, err := jinn.DecodeTunnelPayload(body)
			if err != nil {
				return
			}
			switch kind {
			case FrameOpen:
				_ = send(FrameOpenOK, jinn.EncodeTunnelPayload(sid, nil))
			case FrameData:
				_ = send(FrameData, jinn.EncodeTunnelPayload(sid, payload))
				credits[sid] += uint32(len(payload))
				if credits[sid] >= WindowStep {
					_ = send(FrameWindow, jinn.EncodeTunnelWindowPayload(sid, credits[sid]))
					credits[sid] = 0
				}
			case FrameCloseWrite:
				_ = send(FrameCloseWrite, jinn.EncodeTunnelPayload(sid, nil))
			}
		}
	}))
	defer srv.Close()

	sess, err := Dial(context.Background(), Ticket{
		Ticket:        ticketID,
		RelayURL:      "ws" + strings.TrimPrefix(srv.URL, "http") + "/pipe",
		HostPublicKey: hostPubStr,
		Run:           runID,
	}, cPriv, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	f1, err := sess.Add(Spec{BindHost: "127.0.0.1", LocalPort: 0, RemotePort: 3000})
	if err != nil {
		t.Fatal(err)
	}
	f2, err := sess.Add(Spec{BindHost: "127.0.0.1", LocalPort: 0, RemotePort: 5173})
	if err != nil {
		t.Fatal(err)
	}
	if len(sess.Forwards()) != 2 {
		t.Fatalf("forwards = %d, want 2", len(sess.Forwards()))
	}

	// Send 350 KiB (> InitialWindow) over f1 to verify window credit flow control over AES-256-GCM.
	conn, err := net.DialTimeout("tcp", f1.LocalAddr(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	want := bytes.Repeat([]byte("barad-tunnel-payload-"), 17000)
	writeDone := make(chan error, 1)
	go func() {
		_, werr := conn.Write(want)
		if cw, ok := conn.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		}
		writeDone <- werr
	}()
	got, err := io.ReadAll(conn)
	_ = conn.Close()
	if err != nil {
		t.Fatal(err)
	}
	if werr := <-writeDone; werr != nil {
		t.Fatal(werr)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("echoed %d bytes, want %d bytes", len(got), len(want))
	}

	if !sess.Remove(f2.LocalPort) {
		t.Fatal("Remove(f2) returned false")
	}
	if len(sess.Forwards()) != 1 {
		t.Fatalf("forwards after remove = %d, want 1", len(sess.Forwards()))
	}
}
