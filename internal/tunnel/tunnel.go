// Package tunnel multiplexes local TCP port forwards over a single Barad/Jinn
// tunnel WebSocket (wss://ssh.usejinn.com/tunnel?ticket=…).
package tunnel

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	jinn "usejinn.com/go"
)

// Binary tunnel frame kinds ([kind:1][streamID:4 big-endian][payload...]).
const (
	FrameOpen       = byte(1) // client -> relay: [remotePort:2 big-endian]
	FrameOpenOK     = byte(2) // relay -> client: stream connected
	FrameOpenErr    = byte(3) // relay -> client: UTF-8 error detail
	FrameData       = byte(4) // bidirectional: raw TCP stream bytes
	FrameCloseWrite = byte(5) // bidirectional: TCP half-close (EOF)
	FrameClose      = byte(6) // bidirectional: full stream teardown
	FrameWindow     = byte(7) // bidirectional: [delta:4 big-endian] receive window credit
)

const (
	FrameHeaderBytes = 5
	MaxChunk         = 32 << 10
	InitialWindow    = 256 << 10
	WindowStep       = 64 << 10
	maxRecvBuf       = 2 * InitialWindow
)

// Spec describes one local-to-remote loopback TCP port forward.
type Spec struct {
	BindHost   string `json:"bind_host"`
	LocalPort  int    `json:"local_port"` // 0 asks the OS for an ephemeral local port
	RemotePort uint16 `json:"remote_port"`
}

// Forward is an active local TCP listener bound by a Session.
type Forward struct {
	BindHost    string `json:"bind_host"`
	LocalPort   int    `json:"local_port"`
	RemotePort  uint16 `json:"remote_port"`
	ActiveConns int    `json:"active_connections"`
}

// LocalAddr returns host:port for this forward.
func (f Forward) LocalAddr() string {
	return net.JoinHostPort(f.BindHost, strconv.Itoa(f.LocalPort))
}

// ParseSpec parses PORT, LOCAL:REMOTE, or HOST:LOCAL:REMOTE.
func ParseSpec(raw, defaultHost string) (Spec, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return Spec{}, errors.New("empty port specification")
	}
	if defaultHost == "" {
		defaultHost = "127.0.0.1"
	}
	parts := strings.Split(raw, ":")
	switch len(parts) {
	case 1:
		p, err := parsePort(parts[0], false)
		if err != nil {
			return Spec{}, fmt.Errorf("invalid port %q: %w", raw, err)
		}
		return Spec{BindHost: defaultHost, LocalPort: p, RemotePort: uint16(p)}, nil
	case 2:
		lp, err := parsePort(parts[0], true)
		if err != nil {
			return Spec{}, fmt.Errorf("invalid local port in %q: %w", raw, err)
		}
		rp, err := parsePort(parts[1], false)
		if err != nil {
			return Spec{}, fmt.Errorf("invalid remote port in %q: %w", raw, err)
		}
		return Spec{BindHost: defaultHost, LocalPort: lp, RemotePort: uint16(rp)}, nil
	case 3:
		host := strings.TrimSpace(parts[0])
		if host == "" {
			host = defaultHost
		}
		lp, err := parsePort(parts[1], true)
		if err != nil {
			return Spec{}, fmt.Errorf("invalid local port in %q: %w", raw, err)
		}
		rp, err := parsePort(parts[2], false)
		if err != nil {
			return Spec{}, fmt.Errorf("invalid remote port in %q: %w", raw, err)
		}
		return Spec{BindHost: host, LocalPort: lp, RemotePort: uint16(rp)}, nil
	default:
		return Spec{}, fmt.Errorf("invalid port spec %q (expected PORT or LOCAL:REMOTE)", raw)
	}
}

func parsePort(s string, allowZero bool) (int, error) {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil {
		return 0, errors.New("must be an integer")
	}
	minPort := 1
	if allowZero {
		minPort = 0
	}
	if n < minPort || n > 65535 {
		return 0, fmt.Errorf("must be %d..65535", minPort)
	}
	return n, nil
}

// EncodeFrame encodes one binary tunnel frame.
func EncodeFrame(kind byte, streamID uint32, data []byte) []byte {
	f := make([]byte, FrameHeaderBytes+len(data))
	f[0] = kind
	binary.BigEndian.PutUint32(f[1:5], streamID)
	copy(f[5:], data)
	return f
}

// DecodeFrame splits a binary tunnel frame into kind, streamID, and payload.
func DecodeFrame(frame []byte) (kind byte, streamID uint32, data []byte, err error) {
	if len(frame) < FrameHeaderBytes {
		return 0, 0, nil, errors.New("tunnel: short frame")
	}
	return frame[0], binary.BigEndian.Uint32(frame[1:5]), frame[5:], nil
}

// EncodeOpen encodes a FrameOpen targeting remotePort.
func EncodeOpen(streamID uint32, remotePort uint16) []byte {
	var p [2]byte
	binary.BigEndian.PutUint16(p[:], remotePort)
	return EncodeFrame(FrameOpen, streamID, p[:])
}

// EncodeWindow encodes a FrameWindow credit update.
func EncodeWindow(streamID uint32, delta uint32) []byte {
	var p [4]byte
	binary.BigEndian.PutUint32(p[:], delta)
	return EncodeFrame(FrameWindow, streamID, p[:])
}

// DecodeWindow parses a 4-byte FrameWindow credit payload.
func DecodeWindow(payload []byte) (uint32, error) {
	if len(payload) != 4 {
		return 0, fmt.Errorf("tunnel: invalid window length %d", len(payload))
	}
	d := binary.BigEndian.Uint32(payload)
	if d == 0 {
		return 0, errors.New("tunnel: zero window delta")
	}
	return d, nil
}

// Options configures a tunnel Session.
type Options struct {
	// OnStreamError is called when opening a remote port fails (e.g. connection refused).
	OnStreamError func(remotePort uint16, err error)
}

// Session owns one E2E encrypted tunnel pipe and any number of local TCP port forwards
// multiplexed across it.
type Session struct {
	ctx    context.Context
	cancel context.CancelFunc
	pipe   *jinn.E2EPipe
	opts   Options

	nextID atomic.Uint32

	mu       sync.Mutex
	forwards map[int]*boundForward // keyed by LocalPort
	streams  map[uint32]*stream
	closed   bool
	err      error
	done     chan struct{}
	wg       sync.WaitGroup
}

type boundForward struct {
	spec   Spec
	ln     net.Listener
	active atomic.Int32
}

// Ticket holds the single-use E2E tunnel ticket returned by POST /sessions/{id}/tunnel.
type Ticket struct {
	Ticket        string
	RelayURL      string
	HostPublicKey string
	Run           string
}

// Dial connects to Jinn's blind /pipe relay, verifies the VM's Ed25519 host key,
// and starts its encrypted multiplex loop.
func Dial(ctx context.Context, ticket Ticket, priv *ecdh.PrivateKey, opts Options) (*Session, error) {
	dialCtx, cancelDial := context.WithTimeout(ctx, 15*time.Second)
	pipe, err := jinn.DialE2E(dialCtx, ticket.RelayURL, "tunnel", ticket.Run, ticket.Ticket, ticket.HostPublicKey, priv)
	cancelDial()
	if err != nil {
		return nil, fmt.Errorf("could not reach the tunnel relay: %w", err)
	}
	sctx, cancel := context.WithCancel(context.Background())
	s := &Session{
		ctx:      sctx,
		cancel:   cancel,
		pipe:     pipe,
		opts:     opts,
		forwards: map[int]*boundForward{},
		streams:  map[uint32]*stream{},
		done:     make(chan struct{}),
	}
	go s.readLoop()
	return s, nil
}

// Done closes when the tunnel WebSocket disconnects or Close is called.
func (s *Session) Done() <-chan struct{} { return s.done }

// Err returns the disconnect reason once Done has closed (nil if closed locally).
func (s *Session) Err() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

// Add binds a local TCP listener for sp and forwards accepted connections to
// sp.RemotePort over this Session's WebSocket.
func (s *Session) Add(sp Spec) (Forward, error) {
	if sp.BindHost == "" {
		sp.BindHost = "127.0.0.1"
	}
	if sp.RemotePort == 0 {
		return Forward{}, errors.New("remote port must be 1..65535")
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return Forward{}, errors.New("tunnel is closed")
	}
	if sp.LocalPort != 0 {
		if existing, ok := s.forwards[sp.LocalPort]; ok {
			s.mu.Unlock()
			if existing.spec.RemotePort == sp.RemotePort && existing.spec.BindHost == sp.BindHost {
				return Forward{
					BindHost:    existing.spec.BindHost,
					LocalPort:   existing.spec.LocalPort,
					RemotePort:  existing.spec.RemotePort,
					ActiveConns: int(existing.active.Load()),
				}, nil
			}
			return Forward{}, fmt.Errorf("local port %d is already forwarding to vm:%d", sp.LocalPort, existing.spec.RemotePort)
		}
	}
	s.mu.Unlock()

	addr := net.JoinHostPort(sp.BindHost, strconv.Itoa(sp.LocalPort))
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return Forward{}, fmt.Errorf("listen %s: %w", addr, err)
	}
	if tcpAddr, ok := ln.Addr().(*net.TCPAddr); ok {
		sp.LocalPort = tcpAddr.Port
	}
	bf := &boundForward{spec: sp, ln: ln}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = ln.Close()
		return Forward{}, errors.New("tunnel is closed")
	}
	s.forwards[sp.LocalPort] = bf
	s.wg.Add(1)
	s.mu.Unlock()

	go func() {
		defer s.wg.Done()
		for {
			conn, err := bf.ln.Accept()
			if err != nil {
				return
			}
			go s.handleLocalConn(conn, bf)
		}
	}()

	return Forward{
		BindHost:   sp.BindHost,
		LocalPort:  sp.LocalPort,
		RemotePort: sp.RemotePort,
	}, nil
}

// Remove stops listening on localPort. Existing in-flight TCP connections finish
// or close when the session closes.
func (s *Session) Remove(localPort int) bool {
	s.mu.Lock()
	bf, ok := s.forwards[localPort]
	if ok {
		delete(s.forwards, localPort)
	}
	s.mu.Unlock()
	if ok {
		_ = bf.ln.Close()
	}
	return ok
}

// Forwards returns a sorted snapshot of active local port forwards.
func (s *Session) Forwards() []Forward {
	s.mu.Lock()
	out := make([]Forward, 0, len(s.forwards))
	for _, bf := range s.forwards {
		out = append(out, Forward{
			BindHost:    bf.spec.BindHost,
			LocalPort:   bf.spec.LocalPort,
			RemotePort:  bf.spec.RemotePort,
			ActiveConns: int(bf.active.Load()),
		})
	}
	s.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].LocalPort < out[j].LocalPort })
	return out
}

// Close shuts down all listeners, active streams, and the WebSocket cleanly.
func (s *Session) Close() {
	s.shutdown(nil)
	<-s.done
}

func (s *Session) shutdown(disconnectErr error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	if disconnectErr != nil {
		s.err = disconnectErr
	}
	fwds := make([]*boundForward, 0, len(s.forwards))
	for k, bf := range s.forwards {
		fwds = append(fwds, bf)
		delete(s.forwards, k)
	}
	streams := make([]*stream, 0, len(s.streams))
	for k, st := range s.streams {
		streams = append(streams, st)
		delete(s.streams, k)
	}
	s.mu.Unlock()

	s.cancel()
	for _, bf := range fwds {
		_ = bf.ln.Close()
	}
	for _, st := range streams {
		st.closeLocal()
	}
	_ = s.pipe.Close()
}

func (s *Session) send(kind byte, streamID uint32, data []byte) error {
	return s.pipe.Send(kind, jinn.EncodeTunnelPayload(streamID, data))
}

func (s *Session) sendOpen(streamID uint32, remotePort uint16) error {
	return s.pipe.Send(FrameOpen, jinn.EncodeTunnelOpenPayload(streamID, remotePort))
}

func (s *Session) sendWindow(streamID uint32, delta uint32) error {
	return s.pipe.Send(FrameWindow, jinn.EncodeTunnelWindowPayload(streamID, delta))
}

func (s *Session) readLoop() {
	defer func() {
		s.shutdown(nil)
		s.wg.Wait()
		close(s.done)
	}()
	for {
		kind, body, err := s.pipe.Recv()
		if err != nil {
			if s.ctx.Err() == nil {
				s.shutdown(errors.New("tunnel disconnected"))
			}
			return
		}
		id, payload, err := jinn.DecodeTunnelPayload(body)
		if err != nil || id == 0 {
			continue
		}
		st := s.getStream(id)
		if st == nil {
			continue
		}
		switch kind {
		case FrameOpenOK:
			st.signalOpen(nil)
		case FrameOpenErr:
			detail := strings.TrimSpace(string(payload))
			if detail == "" {
				detail = "connection refused"
			}
			st.signalOpen(errors.New(detail))
		case FrameData:
			if len(payload) == 0 {
				continue
			}
			if !st.pushRecv(payload) {
				s.abortStream(id, st, true)
			}
		case FrameCloseWrite:
			st.markRemoteEOF()
		case FrameClose:
			s.abortStream(id, st, false)
		case FrameWindow:
			if delta, err := DecodeWindow(payload); err == nil {
				st.addSendWindow(delta)
			}
		}
	}
}

func (s *Session) handleLocalConn(conn net.Conn, bf *boundForward) {
	id := s.nextID.Add(1)
	sctx, scancel := context.WithCancel(s.ctx)
	st := &stream{
		id:         id,
		sess:       s,
		conn:       conn,
		ctx:        sctx,
		cancel:     scancel,
		openCh:     make(chan error, 1),
		sendWindow: InitialWindow,
		winNotify:  make(chan struct{}, 1),
		recvNotify: make(chan struct{}, 1),
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		scancel()
		_ = conn.Close()
		return
	}
	s.streams[id] = st
	s.wg.Add(1)
	s.mu.Unlock()
	bf.active.Add(1)
	defer func() {
		bf.active.Add(-1)
		s.wg.Done()
	}()

	if err := s.sendOpen(id, bf.spec.RemotePort); err != nil {
		s.removeStream(id, st)
		return
	}
	select {
	case err := <-st.openCh:
		if err != nil {
			if s.opts.OnStreamError != nil {
				s.opts.OnStreamError(bf.spec.RemotePort, err)
			}
			s.removeStream(id, st)
			return
		}
	case <-sctx.Done():
		s.removeStream(id, st)
		return
	}

	var ioWG sync.WaitGroup
	ioWG.Add(2)
	go func() {
		defer ioWG.Done()
		st.pumpToLocal()
	}()
	go func() {
		defer ioWG.Done()
		st.pumpFromLocal()
	}()
	ioWG.Wait()
	s.removeStream(id, st)
}

func (s *Session) getStream(id uint32) *stream {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.streams[id]
}

func (s *Session) removeStream(id uint32, st *stream) {
	s.mu.Lock()
	if s.streams[id] == st {
		delete(s.streams, id)
	}
	s.mu.Unlock()
	st.closeLocal()
}

func (s *Session) abortStream(id uint32, st *stream, notifyPeer bool) {
	was := st.closeLocal()
	s.mu.Lock()
	if s.streams[id] == st {
		delete(s.streams, id)
	}
	s.mu.Unlock()
	if notifyPeer && !was {
		_ = s.send(FrameClose, id, nil)
	}
}

type stream struct {
	id     uint32
	sess   *Session
	conn   net.Conn
	ctx    context.Context
	cancel context.CancelFunc
	openCh chan error

	openOnce   sync.Once
	mu         sync.Mutex
	closed     bool
	sendWindow int64
	recvBuf    bytes.Buffer
	remoteEOF  bool
	winNotify  chan struct{}
	recvNotify chan struct{}
}

func (st *stream) signalOpen(err error) {
	st.openOnce.Do(func() { st.openCh <- err })
}

func (st *stream) closeLocal() bool {
	st.mu.Lock()
	was := st.closed
	st.closed = true
	st.mu.Unlock()
	st.signalOpen(errors.New("tunnel closed"))
	st.cancel()
	select {
	case st.winNotify <- struct{}{}:
	default:
	}
	select {
	case st.recvNotify <- struct{}{}:
	default:
	}
	_ = st.conn.Close()
	return was
}

func (st *stream) pushRecv(data []byte) bool {
	st.mu.Lock()
	if st.closed || st.remoteEOF {
		st.mu.Unlock()
		return true
	}
	if st.recvBuf.Len()+len(data) > maxRecvBuf {
		st.mu.Unlock()
		return false
	}
	_, _ = st.recvBuf.Write(data)
	st.mu.Unlock()
	select {
	case st.recvNotify <- struct{}{}:
	default:
	}
	return true
}

func (st *stream) markRemoteEOF() {
	st.mu.Lock()
	st.remoteEOF = true
	st.mu.Unlock()
	select {
	case st.recvNotify <- struct{}{}:
	default:
	}
}

func (st *stream) addSendWindow(delta uint32) {
	st.mu.Lock()
	st.sendWindow += int64(delta)
	st.mu.Unlock()
	select {
	case st.winNotify <- struct{}{}:
	default:
	}
}

func (st *stream) pumpToLocal() {
	var pendingCredit uint32
	chunk := make([]byte, MaxChunk)
	for {
		st.mu.Lock()
		if st.closed {
			st.mu.Unlock()
			return
		}
		if st.recvBuf.Len() == 0 {
			if st.remoteEOF {
				st.mu.Unlock()
				if cw, ok := st.conn.(interface{ CloseWrite() error }); ok {
					_ = cw.CloseWrite()
				}
				return
			}
			st.mu.Unlock()
			select {
			case <-st.recvNotify:
				continue
			case <-st.ctx.Done():
				return
			}
		}
		n, _ := st.recvBuf.Read(chunk)
		st.mu.Unlock()
		if _, err := st.conn.Write(chunk[:n]); err != nil {
			st.sess.abortStream(st.id, st, true)
			return
		}
		pendingCredit += uint32(n)
		if pendingCredit >= WindowStep {
			if err := st.sess.sendWindow(st.id, pendingCredit); err != nil {
				st.sess.abortStream(st.id, st, false)
				return
			}
			pendingCredit = 0
		}
	}
}

func (st *stream) pumpFromLocal() {
	buf := make([]byte, MaxChunk)
	for {
		n, err := st.conn.Read(buf)
		if n > 0 {
			data := buf[:n]
			for len(data) > 0 {
				allowed, ok := st.takeSendWindow(len(data))
				if !ok {
					return
				}
				if werr := st.sess.send(FrameData, st.id, data[:allowed]); werr != nil {
					st.sess.abortStream(st.id, st, false)
					return
				}
				data = data[allowed:]
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				_ = st.sess.send(FrameCloseWrite, st.id, nil)
			} else {
				st.sess.abortStream(st.id, st, true)
			}
			return
		}
	}
}

func (st *stream) takeSendWindow(want int) (int, bool) {
	for {
		st.mu.Lock()
		if st.closed {
			st.mu.Unlock()
			return 0, false
		}
		if st.sendWindow > 0 {
			n := want
			if int64(n) > st.sendWindow {
				n = int(st.sendWindow)
			}
			st.sendWindow -= int64(n)
			st.mu.Unlock()
			return n, true
		}
		st.mu.Unlock()
		select {
		case <-st.winNotify:
		case <-st.ctx.Done():
			return 0, false
		}
	}
}
