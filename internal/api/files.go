package api

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"sync/atomic"

	"github.com/barad-io/barad/wire"
	jinn "usejinn.com/go"
)

// End-to-end encrypted workspace file access over Jinn's blind /pipe relay:
// mint a single-use ticket via POST /sessions/{id}/files with an ephemeral P-256
// client_pubkey, verify the VM's Ed25519 ServerHello, and multiplex AES-256-GCM
// file RPC frames over one persistent pipe per session.

type filePending struct {
	respCh chan jinn.FileRPCResponse
	pipeW  *io.PipeWriter
	stream bool
}

type filesConn struct {
	pipe   *jinn.E2EPipe
	nextID atomic.Uint32

	mu      sync.Mutex
	pending map[uint32]*filePending
	closed  bool
	err     error
}

func newFilesConn(pipe *jinn.E2EPipe) *filesConn {
	fc := &filesConn{pipe: pipe, pending: map[uint32]*filePending{}}
	go fc.readLoop()
	return fc
}

func (fc *filesConn) readLoop() {
	for {
		kind, payload, err := fc.pipe.Recv()
		if err != nil {
			fc.failAll(err)
			return
		}
		if len(payload) < 4 {
			continue
		}
		reqID := binary.BigEndian.Uint32(payload[0:4])
		body := payload[4:]
		switch kind {
		case jinn.FileFrameResp:
			var resp jinn.FileRPCResponse
			if json.Unmarshal(body, &resp) != nil {
				continue
			}
			fc.mu.Lock()
			p := fc.pending[reqID]
			if p != nil && (!p.stream || !resp.OK) {
				delete(fc.pending, reqID)
			}
			fc.mu.Unlock()
			if p != nil {
				select {
				case p.respCh <- resp:
				default:
				}
				if p.stream && !resp.OK && p.pipeW != nil {
					_ = p.pipeW.CloseWithError(fileRPCError(resp))
				}
			}
		case jinn.FileFrameData:
			if len(body) < 1 {
				continue
			}
			flags := body[0]
			chunk := body[1:]
			fc.mu.Lock()
			p := fc.pending[reqID]
			if p != nil && (flags&jinn.FileDataFlagEOF) != 0 {
				delete(fc.pending, reqID)
			}
			fc.mu.Unlock()
			if p == nil || p.pipeW == nil {
				continue
			}
			if len(chunk) > 0 {
				if _, werr := p.pipeW.Write(chunk); werr != nil {
					fc.mu.Lock()
					delete(fc.pending, reqID)
					fc.mu.Unlock()
					continue
				}
			}
			if (flags & jinn.FileDataFlagEOF) != 0 {
				_ = p.pipeW.Close()
			}
		}
	}
}

func (fc *filesConn) failAll(err error) {
	if err == nil {
		err = io.EOF
	}
	fc.mu.Lock()
	if fc.closed {
		fc.mu.Unlock()
		return
	}
	fc.closed = true
	fc.err = err
	all := fc.pending
	fc.pending = map[uint32]*filePending{}
	fc.mu.Unlock()
	for _, p := range all {
		close(p.respCh)
		if p.pipeW != nil {
			_ = p.pipeW.CloseWithError(err)
		}
	}
}

func (fc *filesConn) isClosed() bool {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	return fc.closed
}

func (fc *filesConn) close() {
	fc.failAll(errors.New("files session closed"))
	_ = fc.pipe.Close()
}

func (fc *filesConn) startReq(req jinn.FileRPCRequest, stream bool) (uint32, *filePending, *io.PipeReader, error) {
	id := fc.nextID.Add(1)
	var pr *io.PipeReader
	var pw *io.PipeWriter
	if stream {
		pr, pw = io.Pipe()
	}
	p := &filePending{respCh: make(chan jinn.FileRPCResponse, 1), pipeW: pw, stream: stream}
	fc.mu.Lock()
	if fc.closed {
		err := fc.err
		fc.mu.Unlock()
		if pr != nil {
			_ = pr.Close()
			_ = pw.Close()
		}
		return 0, nil, nil, err
	}
	fc.pending[id] = p
	fc.mu.Unlock()

	raw, err := json.Marshal(req)
	if err != nil {
		fc.removePending(id)
		return 0, nil, nil, err
	}
	frame := make([]byte, 4+len(raw))
	binary.BigEndian.PutUint32(frame[0:4], id)
	copy(frame[4:], raw)
	if err := fc.pipe.Send(jinn.FileFrameReq, frame); err != nil {
		fc.removePending(id)
		fc.failAll(err)
		if pr != nil {
			_ = pr.Close()
		}
		return 0, nil, nil, err
	}
	return id, p, pr, nil
}

func (fc *filesConn) removePending(id uint32) {
	fc.mu.Lock()
	delete(fc.pending, id)
	fc.mu.Unlock()
}

func (fc *filesConn) sendData(reqID uint32, eof bool, chunk []byte) error {
	frame := make([]byte, 5+len(chunk))
	binary.BigEndian.PutUint32(frame[0:4], reqID)
	if eof {
		frame[4] = jinn.FileDataFlagEOF
	}
	copy(frame[5:], chunk)
	return fc.pipe.Send(jinn.FileFrameData, frame)
}

func fileRPCError(resp jinn.FileRPCResponse) error {
	status := resp.Status
	if status == 0 {
		status = http.StatusInternalServerError
	}
	msg := resp.Error
	if msg == "" {
		msg = resp.Code
	}
	if msg == "" {
		msg = fmt.Sprintf("HTTP %d", status)
	}
	return &Error{Status: status, Code: resp.Code, Message: msg}
}

type filesSession struct {
	mu   sync.Mutex
	conn *filesConn
}

// OpenFiles mints a single-use E2E ticket for a hydrated session's files pipe.
func (c *Client) OpenFiles(ctx context.Context, sessionID, clientPubKey string) (*wire.FilesTicket, error) {
	var out wire.FilesTicket
	err := c.Do(ctx, http.MethodPost, "/sessions/"+escape(sessionID)+"/files", map[string]any{
		"client_pubkey": clientPubKey,
	}, &out)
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

func (c *Client) ensureFilesConn(ctx context.Context, sessionID string, stale *filesConn) (*filesConn, error) {
	s := c.filesSessionFor(sessionID)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conn != nil && s.conn != stale && !s.conn.isClosed() {
		return s.conn, nil
	}
	if s.conn != nil {
		s.conn.close()
		s.conn = nil
	}
	priv, pub, err := jinn.NewE2EKeyPair()
	if err != nil {
		return nil, err
	}
	ticket, err := c.OpenFiles(ctx, sessionID, pub)
	if err != nil {
		return nil, err
	}
	pipe, err := jinn.DialE2E(ctx, ticket.RelayURL, "files", ticket.Run, ticket.Ticket, ticket.HostPublicKey, priv)
	if err != nil {
		return nil, err
	}
	s.conn = newFilesConn(pipe)
	return s.conn, nil
}

// CloseFiles closes any cached E2E files pipe for sessionID, releasing the VM lease.
func (c *Client) CloseFiles(_ context.Context, sessionID string) {
	c.filesMu.Lock()
	s := c.files[sessionID]
	c.filesMu.Unlock()
	if s == nil {
		return
	}
	s.mu.Lock()
	conn := s.conn
	s.conn = nil
	s.mu.Unlock()
	if conn != nil {
		conn.close()
	}
}

// CloseAllFiles closes all cached E2E files pipes.
func (c *Client) CloseAllFiles(ctx context.Context) {
	c.filesMu.Lock()
	ids := make([]string, 0, len(c.files))
	for id := range c.files {
		ids = append(ids, id)
	}
	c.filesMu.Unlock()
	for _, id := range ids {
		c.CloseFiles(ctx, id)
	}
}

// ListFiles lists one page of entries in absDir on the session's VM.
func (c *Client) ListFiles(ctx context.Context, sessionID, absDir, cursor string) (*wire.FileList, error) {
	var stale *filesConn
	for attempt := range 2 {
		fc, err := c.ensureFilesConn(ctx, sessionID, stale)
		if err != nil {
			return nil, err
		}
		id, p, _, err := fc.startReq(jinn.FileRPCRequest{Op: "list", Path: absDir, Cursor: cursor}, false)
		if err != nil {
			if attempt == 0 {
				stale = fc
				continue
			}
			return nil, err
		}
		select {
		case resp, ok := <-p.respCh:
			if !ok {
				if attempt == 0 {
					stale = fc
					continue
				}
				return nil, errors.New("files pipe closed")
			}
			if !resp.OK {
				return nil, fileRPCError(resp)
			}
			entries := make([]wire.FileEntry, len(resp.Entries))
			for i, e := range resp.Entries {
				entries[i] = wire.FileEntry{Name: e.Name, Type: e.Type, Size: e.Size, Target: e.Target}
			}
			return &wire.FileList{Entries: entries, NextCursor: resp.NextCursor}, nil
		case <-ctx.Done():
			fc.removePending(id)
			return nil, ctx.Err()
		}
	}
	return nil, errors.New("files pipe closed")
}

// ReadFile opens an E2E decrypted stream for absPath on the session's VM.
func (c *Client) ReadFile(ctx context.Context, sessionID, absPath string, maxBytes int64) (io.ReadCloser, error) {
	var stale *filesConn
	for attempt := range 2 {
		fc, err := c.ensureFilesConn(ctx, sessionID, stale)
		if err != nil {
			return nil, err
		}
		id, p, pr, err := fc.startReq(jinn.FileRPCRequest{Op: "read", Path: absPath, Length: maxBytes}, true)
		if err != nil {
			if attempt == 0 {
				stale = fc
				continue
			}
			return nil, err
		}
		select {
		case resp, ok := <-p.respCh:
			if !ok {
				_ = pr.Close()
				if attempt == 0 {
					stale = fc
					continue
				}
				return nil, errors.New("files pipe closed")
			}
			if !resp.OK {
				_ = pr.Close()
				if resp.Status == http.StatusRequestedRangeNotSatisfiable && maxBytes > 0 {
					return io.NopCloser(bytes.NewReader(nil)), nil
				}
				return nil, fileRPCError(resp)
			}
			return pr, nil
		case <-ctx.Done():
			fc.removePending(id)
			_ = pr.Close()
			return nil, ctx.Err()
		}
	}
	return nil, errors.New("files pipe closed")
}

// WriteFile streams size bytes from body to absPath on the session's VM over E2E /pipe.
func (c *Client) WriteFile(ctx context.Context, sessionID, absPath string, body io.ReadSeeker, _ int64, overwrite bool) error {
	var stale *filesConn
	for attempt := range 2 {
		if attempt > 0 {
			if _, err := body.Seek(0, io.SeekStart); err != nil {
				return err
			}
		}
		fc, err := c.ensureFilesConn(ctx, sessionID, stale)
		if err != nil {
			return err
		}
		id, p, _, err := fc.startReq(jinn.FileRPCRequest{Op: "write", Path: absPath, Overwrite: overwrite}, false)
		if err != nil {
			if attempt == 0 {
				stale = fc
				continue
			}
			return err
		}
		buf := make([]byte, 32<<10)
		var sendErr error
		earlyResp := false
		for {
			select {
			case resp, ok := <-p.respCh:
				earlyResp = true
				if !ok {
					sendErr = errors.New("files pipe closed")
				} else if !resp.OK {
					return fileRPCError(resp)
				} else {
					return nil
				}
			case <-ctx.Done():
				fc.removePending(id)
				return ctx.Err()
			default:
			}
			if earlyResp {
				break
			}
			n, rerr := body.Read(buf)
			if n > 0 {
				eof := errors.Is(rerr, io.EOF)
				if serr := fc.sendData(id, eof, buf[:n]); serr != nil {
					sendErr = serr
					fc.failAll(serr)
					break
				}
				if eof {
					break
				}
			}
			if rerr != nil {
				if errors.Is(rerr, io.EOF) {
					if serr := fc.sendData(id, true, nil); serr != nil {
						sendErr = serr
						fc.failAll(serr)
					}
					break
				}
				fc.removePending(id)
				return rerr
			}
		}
		if sendErr != nil {
			if attempt == 0 {
				stale = fc
				continue
			}
			return sendErr
		}
		select {
		case resp, ok := <-p.respCh:
			if !ok {
				if attempt == 0 {
					stale = fc
					continue
				}
				return errors.New("files pipe closed")
			}
			if !resp.OK {
				return fileRPCError(resp)
			}
			return nil
		case <-ctx.Done():
			fc.removePending(id)
			return ctx.Err()
		}
	}
	return errors.New("files pipe closed")
}
