package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"github.com/barad-io/barad/wire"
)

// Direct workspace file access over Jinn's SFTP relay: mint a single-use ticket
// via POST /sessions/{id}/files, exchange it for a bearer session token on the
// relay, and reuse that session across concurrent file operations.

type filesSession struct {
	mu       sync.Mutex
	relayURL string
	token    string
}

// OpenFiles mints a single-use ticket for a hydrated session's direct files relay.
func (c *Client) OpenFiles(ctx context.Context, sessionID string) (*wire.FilesTicket, error) {
	var out wire.FilesTicket
	err := c.Do(ctx, http.MethodPost, "/sessions/"+escape(sessionID)+"/files", map[string]any{}, &out)
	return &out, err
}

func (c *Client) filesSessionFor(sessionID string) *filesSession {
	c.filesMu.Lock()
	defer c.filesMu.Unlock()
	if c.files == nil {
		c.files = map[string]*filesSession{}
	}
	s := c.files[sessionID]
	if s == nil {
		s = &filesSession{}
		c.files[sessionID] = s
	}
	return s
}

func (c *Client) ensureFilesSession(ctx context.Context, sessionID, staleToken string) (string, string, error) {
	s := c.filesSessionFor(sessionID)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.token != "" && s.token != staleToken {
		return s.relayURL, s.token, nil
	}
	ticket, err := c.OpenFiles(ctx, sessionID)
	if err != nil {
		return "", "", err
	}
	base := strings.TrimRight(ticket.RelayURL, "/")
	body, _ := json.Marshal(map[string]string{"ticket": ticket.Ticket})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/sessions", bytes.NewReader(body))
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return "", "", parseRelayError(resp)
	}
	var out struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", "", err
	}
	if out.Token == "" {
		return "", "", fmt.Errorf("files relay returned no session token")
	}
	s.relayURL = base
	s.token = out.Token
	return s.relayURL, s.token, nil
}

// CloseFiles closes any cached files relay session for sessionID, releasing the VM lease.
func (c *Client) CloseFiles(ctx context.Context, sessionID string) {
	c.filesMu.Lock()
	s := c.files[sessionID]
	c.filesMu.Unlock()
	if s == nil {
		return
	}
	c.closeFilesSession(ctx, s)
}

// CloseAllFiles closes all cached files relay sessions.
func (c *Client) CloseAllFiles(ctx context.Context) {
	c.filesMu.Lock()
	sessions := make([]*filesSession, 0, len(c.files))
	for _, s := range c.files {
		sessions = append(sessions, s)
	}
	c.filesMu.Unlock()
	for _, s := range sessions {
		c.closeFilesSession(ctx, s)
	}
}

func (c *Client) closeFilesSession(ctx context.Context, s *filesSession) {
	s.mu.Lock()
	base, token := s.relayURL, s.token
	s.relayURL, s.token = "", ""
	s.mu.Unlock()
	if base == "" || token == "" {
		return
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, base+"/sessions", nil)
	if err != nil {
		return
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := c.HTTP.Do(req)
	if err == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
}

// ListFiles lists one page of entries in absDir on the session's VM.
func (c *Client) ListFiles(ctx context.Context, sessionID, absDir, cursor string) (*wire.FileList, error) {
	q := url.Values{"path": {absDir}}
	if cursor != "" {
		q.Set("cursor", cursor)
	}
	var stale string
	for attempt := range 2 {
		base, token, err := c.ensureFilesSession(ctx, sessionID, stale)
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/list?"+q.Encode(), nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := c.HTTP.Do(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			stale = token
			continue
		}
		defer resp.Body.Close()
		if resp.StatusCode >= 300 {
			return nil, parseRelayError(resp)
		}
		var out wire.FileList
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			return nil, err
		}
		return &out, nil
	}
	return nil, &Error{Status: http.StatusUnauthorized, Code: "session_expired", Message: "files session expired"}
}

// ReadFile opens a stream for absPath on the session's VM. If maxBytes > 0, at
// most maxBytes are requested via HTTP Range.
func (c *Client) ReadFile(ctx context.Context, sessionID, absPath string, maxBytes int64) (io.ReadCloser, error) {
	q := url.Values{"path": {absPath}}
	client := &http.Client{} // no timeout: a file may be large; ctx ends it
	var stale string
	for attempt := range 2 {
		base, token, err := c.ensureFilesSession(ctx, sessionID, stale)
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/raw?"+q.Encode(), nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		if maxBytes > 0 {
			req.Header.Set("Range", fmt.Sprintf("bytes=0-%d", maxBytes-1))
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			stale = token
			continue
		}
		if resp.StatusCode == http.StatusRequestedRangeNotSatisfiable && maxBytes > 0 {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			return io.NopCloser(bytes.NewReader(nil)), nil
		}
		if resp.StatusCode >= 300 {
			err := parseRelayError(resp)
			resp.Body.Close()
			return nil, err
		}
		return resp.Body, nil
	}
	return nil, &Error{Status: http.StatusUnauthorized, Code: "session_expired", Message: "files session expired"}
}

// WriteFile streams size bytes from body to absPath on the session's VM.
func (c *Client) WriteFile(ctx context.Context, sessionID, absPath string, body io.ReadSeeker, size int64, overwrite bool) error {
	q := url.Values{"path": {absPath}}
	if overwrite {
		q.Set("overwrite", "1")
	}
	client := &http.Client{} // no timeout: a file may be large; ctx ends it
	var stale string
	for attempt := range 2 {
		if attempt > 0 {
			if _, err := body.Seek(0, io.SeekStart); err != nil {
				return err
			}
		}
		base, token, err := c.ensureFilesSession(ctx, sessionID, stale)
		if err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, base+"/raw?"+q.Encode(), body)
		if err != nil {
			return err
		}
		req.ContentLength = size
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := client.Do(req)
		if err != nil {
			return err
		}
		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			stale = token
			continue
		}
		if resp.StatusCode >= 300 {
			err := parseRelayError(resp)
			resp.Body.Close()
			return err
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		return nil
	}
	return &Error{Status: http.StatusUnauthorized, Code: "session_expired", Message: "files session expired"}
}

func parseRelayError(resp *http.Response) error {
	var e struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if json.Unmarshal(raw, &e) == nil && (e.Error.Code != "" || e.Error.Message != "") {
		return &Error{Status: resp.StatusCode, Code: e.Error.Code, Message: e.Error.Message}
	}
	msg := strings.TrimSpace(string(raw))
	if msg == "" {
		msg = fmt.Sprintf("HTTP %d", resp.StatusCode)
	}
	return &Error{Status: resp.StatusCode, Message: msg}
}
