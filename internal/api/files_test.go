package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestFilesSessionDedupReconnectAndClose(t *testing.T) {
	var (
		mu             sync.Mutex
		ticketCount    atomic.Int32
		sessionCount   atomic.Int32
		deleteCount    atomic.Int32
		activeToken    string
		stored         = map[string][]byte{"/workspace/empty.txt": nil}
		expireNextCall bool
	)
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/sessions/ses_1/files":
			n := ticketCount.Add(1)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"ticket":    fmt.Sprintf("tkt_%d", n),
				"relay_url": srv.URL + "/files-relay",
			})
		case "/files-relay/sessions":
			if r.Method == http.MethodPost {
				n := sessionCount.Add(1)
				tok := fmt.Sprintf("fs_%d", n)
				mu.Lock()
				activeToken = tok
				mu.Unlock()
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(map[string]any{"token": tok, "idle_seconds": 300})
				return
			}
			if r.Method == http.MethodDelete {
				deleteCount.Add(1)
				mu.Lock()
				activeToken = ""
				mu.Unlock()
				w.WriteHeader(http.StatusNoContent)
				return
			}
		case "/files-relay/list", "/files-relay/raw":
			mu.Lock()
			tok := activeToken
			forceExpire := expireNextCall
			if forceExpire {
				expireNextCall = false
			}
			mu.Unlock()
			if forceExpire || r.Header.Get("Authorization") != "Bearer "+tok {
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": "session_expired", "message": "files session expired"}})
				return
			}
			if r.URL.Path == "/files-relay/list" {
				_ = json.NewEncoder(w).Encode(map[string]any{"entries": []map[string]any{{"name": "empty.txt", "type": "file", "size": 0}}})
				return
			}
			p := r.URL.Query().Get("path")
			if r.Method == http.MethodPut {
				data, _ := io.ReadAll(r.Body)
				mu.Lock()
				stored[p] = data
				mu.Unlock()
				w.WriteHeader(http.StatusNoContent)
				return
			}
			mu.Lock()
			data, ok := stored[p]
			mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			http.ServeContent(w, r, "f", time.Time{}, bytes.NewReader(data))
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

	// 1. Concurrent ListFiles calls share a single ticket + relay session.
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

	// 3. 401 session_expired triggers transparent reconnect + body rewind on WriteFile.
	mu.Lock()
	expireNextCall = true
	mu.Unlock()
	payload := []byte("hello direct sftp")
	if err := c.WriteFile(context.Background(), "ses_1", "/workspace/hello.txt", bytes.NewReader(payload), int64(len(payload)), true); err != nil {
		t.Fatalf("WriteFile with 401 retry: %v", err)
	}
	if got := sessionCount.Load(); got != 2 {
		t.Fatalf("sessionCount = %d, want 2 after 401 reconnect", got)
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

	// 4. CloseFiles sends DELETE /sessions.
	c.CloseFiles(context.Background(), "ses_1")
	if got := deleteCount.Load(); got != 1 {
		t.Fatalf("deleteCount = %d, want 1", got)
	}
}
