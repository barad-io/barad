package fakeapi

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"path"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/coder/websocket"
	jinn "usejinn.com/go"

	"github.com/barad-io/barad/wire"
)

const (
	termFrameInput  byte = 1
	termFrameOutput byte = 2
	termFrameResize byte = 3
	termFrameExit   byte = 4
)

type fakePipeTicket struct {
	purpose   string
	sessionID string
	runID     string
	clientPub string
}

// The account's routes, as the fake keeps them: provider connections,
// source control, billing, and a session's E2E files, terminal, and tunnel.

type account struct {
	Sources     []wire.AccountResource
	GitHub      wire.GitHubAccount
	Git         wire.GitSettings
	Billing     wire.BillingAccount
	History     []wire.BillingEntry
	Bought      []int64                   // cents, at each checkout
	Password    string                    // the account's password, for ChangePassword
	Activity    []string                  // the sessions activity was reported for, in order
	vmHostPriv  ed25519.PrivateKey        // fake VM Ed25519 host key
	vmHostPub   string                    // "ssh-ed25519 AAAA..."
	pipeTickets map[string]fakePipeTicket // unused single-use E2E /pipe tickets
}

func (f *API) seedAccount() {
	f.Sources = []wire.AccountResource{{ResourceID: "src_1", Name: "acme", GitSourceType: "github", InstallationID: 1, AccountLogin: "acme"}}
	f.GitHub = wire.GitHubAccount{SignedIn: true, Login: "you", Installations: []wire.GitHubInstallation{
		{InstallationID: 1, AccountLogin: "acme", AccountType: "Organization", SourceID: "src_1"},
		{InstallationID: 2, AccountLogin: "you", AccountType: "User"},
	}}
	f.Git = wire.GitSettings{UserName: "You", HumanEmail: "you@example.com"}
	f.Billing = wire.BillingAccount{Currency: "usd", BalanceUSDNanos: 8_200_000_000, WorkspaceRateUSDNanosPerHour: 200_000_000,
		TermsVersion: "2026-07-01", TermsURL: "https://barad.io/terms", TermsAccepted: true, MinimumPurchaseUSDCents: 500, MaximumPurchaseUSDCents: 50_000}
	f.History = []wire.BillingEntry{
		{OperationID: "op_3", Kind: "workspace_runtime", AmountUSDNanos: -400_000_000, SessionID: "ses_checkout", EffectiveAt: Start.Add(-2 * time.Hour)},
		{OperationID: "op_2", Kind: "purchase", AmountUSDNanos: 10_000_000_000, EffectiveAt: Start.Add(-72 * time.Hour)},
		{OperationID: "op_1", Kind: "account_initialized", AmountUSDNanos: 0, EffectiveAt: Start.Add(-30 * 24 * time.Hour)},
	}
	f.Password = "correct horse"
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	f.vmHostPriv = priv
	f.vmHostPub, _ = jinn.FormatEd25519HostPublicKey(pub)
	f.pipeTickets = map[string]fakePipeTicket{}
}

func (f *API) issuePipeTicket(purpose, sessionID, clientPub string) map[string]string {
	tkt := fmt.Sprintf("tkt_%024d", len(f.pipeTickets)+1)
	runID := "run_0123456789abcdef01234567"
	f.pipeTickets[tkt] = fakePipeTicket{purpose: purpose, sessionID: sessionID, runID: runID, clientPub: clientPub}
	return map[string]string{
		"ticket":      tkt,
		"relay_url":   "ws" + strings.TrimPrefix(f.Srv.URL, "http") + "/pipe",
		"host_pubkey": f.vmHostPub,
		"run":         runID,
	}
}

// serveAccount answers the account's routes and a session's files and
// terminal; it reports whether it did. It runs with f.Mu held.
func (f *API) serveAccount(w http.ResponseWriter, r *http.Request, parts []string, body map[string]any, reply func(int, any), fail func(int, string, string)) bool {
	p := strings.Join(parts, "/")
	str := func(k string) string { s, _ := body[k].(string); return s }
	switch {
	case len(parts) == 4 && parts[0] == "account" && parts[1] == "git-sources" && parts[3] == "dependencies":
		var out []wire.ResourceDependency
		for _, s := range f.List {
			if len(s.Repos) > 0 {
				out = append(out, wire.ResourceDependency{SessionID: s.S.SessionID, AttachedAt: s.S.CreatedAt})
			}
		}
		reply(200, map[string]any{"sessions": out})
	case len(parts) == 3 && parts[0] == "account" && parts[1] == "git-sources" && r.Method == http.MethodPatch:
		for i := range f.Sources {
			if f.Sources[i].ResourceID == parts[2] {
				f.Sources[i].Name = str("name")
			}
		}
		reply(200, map[string]any{})
	case len(parts) == 3 && parts[0] == "account" && parts[1] == "git-sources" && r.Method == http.MethodDelete:
		f.Sources = slices.DeleteFunc(f.Sources, func(v wire.AccountResource) bool { return v.ResourceID == parts[2] })
		w.WriteHeader(http.StatusNoContent)
	case p == "account/git-sources" && r.Method == http.MethodGet:
		reply(200, map[string]any{"sources": f.Sources})
	case p == "account/github" && r.Method == http.MethodGet:
		reply(200, f.GitHub)
	case p == "account/github" && r.Method == http.MethodDelete:
		f.GitHub = wire.GitHubAccount{Login: f.GitHub.Login, Installations: []wire.GitHubInstallation{}}
		w.WriteHeader(http.StatusNoContent)
	case p == "account/github/sign-in":
		f.GitHub.SignedIn = true
		reply(201, wire.GitHubLink{URL: f.Srv.URL + "/github/sign-in", ExpiresAt: time.Now().Add(10 * time.Minute)})
	case p == "account/git-sources/github/install":
		reply(201, wire.GitHubLink{URL: f.Srv.URL + "/github/install", ExpiresAt: time.Now().Add(10 * time.Minute)})
	case len(parts) == 4 && parts[1] == "github" && parts[2] == "installations":
		for i, in := range f.GitHub.Installations {
			if fmt.Sprint(in.InstallationID) == parts[3] {
				src := wire.AccountResource{ResourceID: fmt.Sprintf("src_%d", len(f.Sources)+1), Name: in.AccountLogin, GitSourceType: "github", InstallationID: in.InstallationID, AccountLogin: in.AccountLogin}
				f.Sources = append(f.Sources, src)
				f.GitHub.Installations[i].SourceID = src.ResourceID
				reply(201, src)
				return true
			}
		}
		fail(404, "not_found", "no such installation")
	case p == "account/git-settings" && r.Method == http.MethodGet:
		reply(200, f.Git)
	case p == "account/git-settings" && r.Method == http.MethodPut:
		_ = json.Unmarshal(raw(body), &f.Git)
		reply(200, f.Git)
	case p == "account/billing":
		reply(200, f.Billing)
	case p == "account/billing/terms":
		f.Billing.TermsAccepted = str("version") == f.Billing.TermsVersion
		reply(201, map[string]any{"version": str("version")})
	case p == "account/billing/checkout":
		if !f.Billing.TermsAccepted || str("terms_version") != f.Billing.TermsVersion {
			fail(409, "terms_required", "Accept the current Terms of Service to continue.")
			return true
		}
		cents, _ := body["amount_usd_cents"].(float64)
		f.Bought = append(f.Bought, int64(cents))
		f.Billing.BalanceUSDNanos += int64(cents) * 10_000_000
		reply(201, wire.Checkout{PurchaseID: "pur_1", URL: f.Srv.URL + "/pay/pur_1"})
	case p == "account/billing/history":
		reply(200, wire.BillingHistory{Entries: f.History})
	case len(parts) == 3 && parts[0] == "sessions" && parts[2] == "files" && r.Method == http.MethodPost:
		s := f.Find(parts[1])
		if s == nil {
			fail(404, "not_found", "no such session")
			return true
		}
		if s.S.MachineStatus != wire.MachineStatusHydrated {
			fail(409, "files_unavailable", "files access requires an already hydrated session")
			return true
		}
		cpub := str("client_pubkey")
		if _, err := jinn.DecodeE2EPublicKey(cpub); err != nil {
			fail(400, "invalid_arguments", err.Error())
			return true
		}
		reply(201, f.issuePipeTicket("files", s.S.SessionID, cpub))
	case len(parts) == 3 && parts[0] == "sessions" && parts[2] == "terminal":
		s := f.Find(parts[1])
		if s == nil {
			fail(404, "not_found", "no such session")
			return true
		}
		if s.S.MachineStatus != wire.MachineStatusHydrated {
			fail(409, "terminal_unavailable", "terminal access requires an already hydrated session")
			return true
		}
		cpub := str("client_pubkey")
		if _, err := jinn.DecodeE2EPublicKey(cpub); err != nil {
			fail(400, "invalid_arguments", err.Error())
			return true
		}
		reply(201, f.issuePipeTicket("terminal", s.S.SessionID, cpub))
	case len(parts) == 3 && parts[0] == "sessions" && parts[2] == "activity":
		f.Activity = append(f.Activity, parts[1])
		reply(200, map[string]string{"status": "ok"})
	default:
		return false
	}
	return true
}

// pipe serves Jinn's unified E2E encrypted /pipe WebSocket for terminal, files, and tunnel.
func (f *API) pipe(w http.ResponseWriter, r *http.Request) {
	tktID := r.URL.Query().Get("ticket")
	f.Mu.Lock()
	tkt, ok := f.pipeTickets[tktID]
	delete(f.pipeTickets, tktID)
	priv := f.vmHostPriv
	f.Mu.Unlock()
	if !ok {
		http.Error(w, "invalid or used ticket", http.StatusUnauthorized)
		return
	}
	cPub, err := jinn.DecodeE2EPublicKey(tkt.clientPub)
	if err != nil {
		http.Error(w, "invalid client_pubkey", http.StatusBadRequest)
		return
	}
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer conn.CloseNow()
	conn.SetReadLimit(128 << 10)
	ctx := r.Context()

	hello, ch, err := jinn.GuestE2EHandshake(priv, tkt.purpose, tkt.runID, tktID, cPub)
	if err != nil {
		return
	}
	if err := conn.Write(ctx, websocket.MessageBinary, hello); err != nil {
		return
	}
	send := func(kind byte, plain []byte) error {
		wire, err := ch.Seal(kind, plain)
		if err != nil {
			return err
		}
		return conn.Write(ctx, websocket.MessageBinary, wire)
	}
	recv := func() (byte, []byte, error) {
		_, wire, err := conn.Read(ctx)
		if err != nil {
			return 0, nil, err
		}
		return ch.Open(wire)
	}

	switch tkt.purpose {
	case "terminal":
		f.servePipeTerminal(send, recv)
	case "files":
		f.servePipeFiles(tkt.sessionID, send, recv)
	case "tunnel":
		f.servePipeTunnel(send, recv)
	}
}

func (f *API) servePipeTerminal(send func(byte, []byte) error, recv func() (byte, []byte, error)) {
	_ = send(termFrameOutput, []byte("barad@jinn:/workspace$ "))
	var line []byte
	for {
		kind, data, err := recv()
		if err != nil {
			return
		}
		switch kind {
		case termFrameResize:
			if len(data) >= 4 {
				_ = send(termFrameOutput, fmt.Appendf(nil, "[%dx%d]", binary.BigEndian.Uint16(data[2:]), binary.BigEndian.Uint16(data)))
			}
		case termFrameInput:
			for _, c := range data {
				if c != '\r' && c != '\n' {
					line = append(line, c)
					_ = send(termFrameOutput, []byte{c})
					continue
				}
				cmd := string(line)
				if cmd == "exit" || strings.Contains(cmd, "; exit ") || strings.HasSuffix(cmd, "; exit") {
					if _, after, ok := strings.Cut(cmd, "__BARAD_BEGIN_"); ok {
						if tok, _, ok := strings.Cut(after, "__"); ok {
							_ = send(termFrameOutput, fmt.Appendf(nil, "\r\n__BARAD_BEGIN_%s__\r\nfake-cmd-output\r\n__BARAD_END_%s__:0\r\n", tok, tok))
						}
					} else {
						_ = send(termFrameOutput, []byte("\r\nlogout\r\n"))
					}
					_ = send(termFrameExit, []byte{0, 0, 0, 0})
					return
				}
				_ = send(termFrameOutput, fmt.Appendf(nil, "\r\nyou said %s\r\nbarad@jinn:/workspace$ ", line))
				line = line[:0]
			}
		}
	}
}

func (f *API) servePipeFiles(sessionID string, send func(byte, []byte) error, recv func() (byte, []byte, error)) {
	sendResp := func(reqID uint32, resp jinn.FileRPCResponse) {
		b, _ := json.Marshal(resp)
		p := make([]byte, 4+len(b))
		binary.BigEndian.PutUint32(p[0:4], reqID)
		copy(p[4:], b)
		_ = send(jinn.FileFrameResp, p)
	}
	sendData := func(reqID uint32, eof bool, data []byte) {
		p := make([]byte, 5+len(data))
		binary.BigEndian.PutUint32(p[0:4], reqID)
		if eof {
			p[4] = jinn.FileDataFlagEOF
		}
		copy(p[5:], data)
		_ = send(jinn.FileFrameData, p)
	}
	relKey := func(p string) string {
		p = path.Clean("/" + strings.TrimSpace(p))
		p = strings.TrimPrefix(p, "/workspace")
		return strings.TrimPrefix(p, "/")
	}
	pendingWrites := map[uint32]*struct {
		key       string
		overwrite bool
		buf       bytes.Buffer
	}{}

	for {
		kind, payload, err := recv()
		if err != nil {
			return
		}
		if len(payload) < 4 {
			continue
		}
		reqID := binary.BigEndian.Uint32(payload[0:4])
		body := payload[4:]

		if kind == jinn.FileFrameReq {
			var req jinn.FileRPCRequest
			if json.Unmarshal(body, &req) != nil {
				sendResp(reqID, jinn.FileRPCResponse{Status: 400, Code: "invalid_request", Error: "invalid JSON"})
				continue
			}
			f.Mu.Lock()
			s := f.Find(sessionID)
			if s == nil {
				f.Mu.Unlock()
				sendResp(reqID, jinn.FileRPCResponse{Status: 404, Code: "not_found", Error: "no such session"})
				continue
			}
			if s.Files == nil {
				s.Files = map[string][]byte{}
			}
			switch req.Op {
			case "list":
				dir := relKey(req.Path)
				seen := map[string]jinn.RemoteFileEntry{}
				for name, data := range s.Files {
					rel := name
					if dir != "" {
						if !strings.HasPrefix(name, dir+"/") {
							continue
						}
						rel = strings.TrimPrefix(name, dir+"/")
					}
					first, _, nested := strings.Cut(rel, "/")
					if nested {
						seen[first] = jinn.RemoteFileEntry{Name: first, Type: "directory"}
					} else {
						seen[first] = jinn.RemoteFileEntry{Name: first, Type: "file", Size: int64(len(data))}
					}
				}
				f.Mu.Unlock()
				if len(seen) == 0 && dir != "" {
					sendResp(reqID, jinn.FileRPCResponse{Status: 404, Code: "not_found", Error: req.Path + ": no such directory"})
					continue
				}
				var entries []jinn.RemoteFileEntry
				for _, e := range seen {
					entries = append(entries, e)
				}
				sort.Slice(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })
				sendResp(reqID, jinn.FileRPCResponse{OK: true, Entries: entries})

			case "read":
				data, exists := s.Files[relKey(req.Path)]
				buf := slices.Clone(data)
				f.Mu.Unlock()
				if !exists {
					sendResp(reqID, jinn.FileRPCResponse{Status: 404, Code: "not_found", Error: req.Path + ": no such file"})
					continue
				}
				off := req.Offset
				if off > int64(len(buf)) || (off == int64(len(buf)) && len(buf) > 0 && req.Length > 0) {
					sendResp(reqID, jinn.FileRPCResponse{Status: 416, Code: "range_not_satisfiable", Error: "eof"})
					continue
				}
				end := int64(len(buf))
				if req.Length > 0 && off+req.Length < end {
					end = off + req.Length
				}
				sendResp(reqID, jinn.FileRPCResponse{OK: true, Size: int64(len(buf)), Offset: off, Length: end - off})
				sendData(reqID, true, buf[off:end])

			case "write":
				key := relKey(req.Path)
				_, exists := s.Files[key]
				f.Mu.Unlock()
				if exists && !req.Overwrite {
					sendResp(reqID, jinn.FileRPCResponse{Status: 409, Code: "already_exists", Error: path.Base(req.Path) + " exists"})
					continue
				}
				pendingWrites[reqID] = &struct {
					key       string
					overwrite bool
					buf       bytes.Buffer
				}{key: key, overwrite: req.Overwrite}

			default:
				f.Mu.Unlock()
				sendResp(reqID, jinn.FileRPCResponse{Status: 400, Code: "invalid_op", Error: "unsupported op"})
			}
		} else if kind == jinn.FileFrameData && len(body) >= 1 {
			pw := pendingWrites[reqID]
			if pw == nil {
				continue
			}
			pw.buf.Write(body[1:])
			if body[0]&jinn.FileDataFlagEOF != 0 {
				delete(pendingWrites, reqID)
				f.Mu.Lock()
				s := f.Find(sessionID)
				if s != nil {
					if s.Files == nil {
						s.Files = map[string][]byte{}
					}
					if _, exists := s.Files[pw.key]; exists && !pw.overwrite {
						f.Mu.Unlock()
						sendResp(reqID, jinn.FileRPCResponse{Status: 409, Code: "already_exists", Error: "exists"})
						continue
					}
					s.Files[pw.key] = append([]byte(nil), pw.buf.Bytes()...)
				}
				f.Mu.Unlock()
				sendResp(reqID, jinn.FileRPCResponse{OK: true, Bytes: int64(pw.buf.Len())})
			}
		}
	}
}

func (f *API) servePipeTunnel(send func(byte, []byte) error, recv func() (byte, []byte, error)) {
	for {
		kind, body, err := recv()
		if err != nil {
			return
		}
		sid, payload, err := jinn.DecodeTunnelPayload(body)
		if err != nil {
			return
		}
		switch kind {
		case jinn.TunnelOpen:
			_ = send(jinn.TunnelOpenOK, jinn.EncodeTunnelPayload(sid, nil))
		case jinn.TunnelData:
			_ = send(jinn.TunnelData, jinn.EncodeTunnelPayload(sid, payload))
		case jinn.TunnelCloseWrite:
			_ = send(jinn.TunnelCloseWrite, jinn.EncodeTunnelPayload(sid, nil))
		}
	}
}
