package api

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	jinn "usejinn.com/go"
)

func TestFilesSessionDedupReconnectAndClose(t *testing.T) {
	hostPub, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	hostPubStr, err := jinn.FormatEd25519HostPublicKey(hostPub)
	if err != nil {
		t.Fatal(err)
	}

	var (
		mu          sync.Mutex
		ticketCount atomic.Int32
		pipeCount   atomic.Int32
		tickets     = map[string]string{}
		stored      = map[string][]byte{"/workspace/empty.txt": nil}
		dropNextReq bool
	)
	const runID = "run_0123456789abcdef01234567"

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/sessions/ses_1/files":
			var body struct {
				ClientPublicKey string `json:"client_pubkey"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			n := ticketCount.Add(1)
			tkt := fmt.Sprintf("tkt_%024d", n)
			mu.Lock()
			tickets[tkt] = body.ClientPublicKey
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"ticket":      tkt,
				"relay_url":   "ws" + strings.TrimPrefix(srv.URL, "http") + "/pipe",
				"host_pubkey": hostPubStr,
				"run":         runID,
			})
		case "/pipe":
			tkt := r.URL.Query().Get("ticket")
			mu.Lock()
			cpubStr := tickets[tkt]
			mu.Unlock()
			cPub, err := jinn.DecodeE2EPublicKey(cpubStr)
			if err != nil {
				http.Error(w, "bad ticket", http.StatusUnauthorized)
				return
			}
			ws, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer ws.CloseNow()
			pipeCount.Add(1)
			ctx := r.Context()
			hello, ch, err := jinn.GuestE2EHandshake(hostPriv, "files", runID, tkt, cPub)
			if err != nil {
				return
			}
			if err := ws.Write(ctx, websocket.MessageBinary, hello); err != nil {
				return
			}
			send := func(kind byte, reqID uint32, body []byte) {
				p := make([]byte, 4+len(body))
				binary.BigEndian.PutUint32(p[0:4], reqID)
				copy(p[4:], body)
				if wire, err := ch.Seal(kind, p); err == nil {
					_ = ws.Write(ctx, websocket.MessageBinary, wire)
				}
			}
			sendResp := func(reqID uint32, resp jinn.FileRPCResponse) {
				b, _ := json.Marshal(resp)
				send(jinn.FileFrameResp, reqID, b)
			}
			sendData := func(reqID uint32, eof bool, data []byte) {
				b := make([]byte, 1+len(data))
				if eof {
					b[0] = jinn.FileDataFlagEOF
				}
				copy(b[1:], data)
				send(jinn.FileFrameData, reqID, b)
			}
			pendingWrites := map[uint32]*struct {
				path string
				buf  bytes.Buffer
			}{}
			for {
				_, wire, err := ws.Read(ctx)
				if err != nil {
					return
				}
				kind, payload, err := ch.Open(wire)
				if err != nil || len(payload) < 4 {
					return
				}
				reqID := binary.BigEndian.Uint32(payload[0:4])
				body := payload[4:]
				if kind == jinn.FileFrameReq {
					mu.Lock()
					drop := dropNextReq
					if drop {
						dropNextReq = false
					}
					mu.Unlock()
					if drop {
						return
					}
					var req jinn.FileRPCRequest
					_ = json.Unmarshal(body, &req)
					switch req.Op {
					case "list":
						sendResp(reqID, jinn.FileRPCResponse{
							OK:      true,
							Entries: []jinn.RemoteFileEntry{{Name: "empty.txt", Type: "file", Size: 0}},
						})
					case "read":
						mu.Lock()
						data, ok := stored[req.Path]
						mu.Unlock()
						if !ok {
							sendResp(reqID, jinn.FileRPCResponse{Status: 404, Code: "not_found", Error: "missing"})
							continue
						}
						if len(data) == 0 && req.Length > 0 {
							sendResp(reqID, jinn.FileRPCResponse{Status: 416, Code: "range_not_satisfiable", Error: "eof"})
							continue
						}
						end := int64(len(data))
						if req.Length > 0 && req.Length < end {
							end = req.Length
						}
						sendResp(reqID, jinn.FileRPCResponse{OK: true, Size: int64(len(data))})
						sendData(reqID, true, data[:end])
					case "write":
						pendingWrites[reqID] = &struct {
							path string
							buf  bytes.Buffer
						}{path: req.Path}
					}
				} else if kind == jinn.FileFrameData && len(body) >= 1 {
					pw := pendingWrites[reqID]
					if pw == nil {
						continue
					}
					pw.buf.Write(body[1:])
					if body[0]&jinn.FileDataFlagEOF != 0 {
						delete(pendingWrites, reqID)
						mu.Lock()
						stored[pw.path] = append([]byte(nil), pw.buf.Bytes()...)
						mu.Unlock()
						sendResp(reqID, jinn.FileRPCResponse{OK: true, Path: pw.path, Bytes: int64(pw.buf.Len())})
					}
				}
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := &Client{
		Endpoints: Endpoints{API: srv.URL},
		HTTP:      srv.Client(),
		tokens:    Tokens{AccessToken: "tok", RefreshToken: "ref", ExpiresAt: time.Now().Add(time.Hour), ClientID: "cli", CognitoURL: srv.URL + "/cognito"},
	}

	// 1. Concurrent ListFiles calls share a single ticket + E2E pipe.
	var wg sync.WaitGroup
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			list, err := c.ListFiles(context.Background(), "ses_1", "/workspace", "")
			if err != nil {
				t.Errorf("ListFiles: %v", err)
				return
			}
			if len(list.Entries) != 1 || list.Entries[0].Name != "empty.txt" {
				t.Errorf("unexpected entries: %+v", list.Entries)
			}
		}()
	}
	wg.Wait()
	if got := ticketCount.Load(); got != 1 {
		t.Fatalf("ticketCount = %d, want 1", got)
	}

	// 2. Empty file with Range (416) returns empty stream without error.
	rc, err := c.ReadFile(context.Background(), "ses_1", "/workspace/empty.txt", 32768)
	if err != nil {
		t.Fatalf("ReadFile empty: %v", err)
	}
	data, _ := io.ReadAll(rc)
	rc.Close()
	if len(data) != 0 {
		t.Fatalf("expected empty content, got %q", data)
	}

	// 3. Pipe drop triggers transparent reconnect + body rewind on WriteFile.
	mu.Lock()
	dropNextReq = true
	mu.Unlock()
	payload := []byte("hello e2e encrypted files")
	if err := c.WriteFile(context.Background(), "ses_1", "/workspace/hello.txt", bytes.NewReader(payload), int64(len(payload)), true); err != nil {
		t.Fatalf("WriteFile with reconnect retry: %v", err)
	}
	if got := pipeCount.Load(); got != 2 {
		t.Fatalf("pipeCount = %d, want 2 after reconnect", got)
	}
	rc, err = c.ReadFile(context.Background(), "ses_1", "/workspace/hello.txt", 0)
	if err != nil {
		t.Fatalf("ReadFile written: %v", err)
	}
	gotData, _ := io.ReadAll(rc)
	rc.Close()
	if string(gotData) != string(payload) {
		t.Fatalf("ReadFile = %q, want %q", gotData, payload)
	}

	// 4. CloseFiles tears down the cached E2E pipe cleanly.
	c.CloseFiles(context.Background(), "ses_1")
}
