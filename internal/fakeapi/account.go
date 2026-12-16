package fakeapi

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/coder/websocket"

	"github.com/barad-io/barad/wire"
)

const (
	termFrameInput  byte = 1
	termFrameOutput byte = 2
	termFrameResize byte = 3
	termFrameExit   byte = 4
)

func encodeTermFrame(kind byte, data []byte) []byte {
	out := make([]byte, 1+len(data))
	out[0] = kind
	copy(out[1:], data)
	return out
}

func decodeTermFrame(frame []byte) (byte, []byte, error) {
	if len(frame) == 0 {
		return 0, nil, fmt.Errorf("empty frame")
	}
	return frame[0], frame[1:], nil
}

// The account's routes, as the fake keeps them: provider connections,
// source control, billing, and a session's files and terminal.

type account struct {
	Providers    []wire.ProviderView
	Sources      []wire.AccountResource
	GitHub       wire.GitHubAccount
	Git          wire.GitSettings
	Billing      wire.BillingAccount
	History      []wire.BillingEntry
	Bought       []int64           // cents, at each checkout
	Password     string            // the account's password, for ChangePassword
	Activity     []string          // the sessions activity was reported for, in order
	Flows        map[string]*flow  // provider sign-ins, by flow ID
	fileTickets  map[string]string // unused files relay tickets -> session ID
	fileSessions map[string]string // active files relay bearer tokens -> session ID
	tickets      map[string]bool   // unused terminal tickets
}

type flow struct {
	Type, Name, ResourceID string
	Polls                  int
	Code                   string // Claude: the code you pasted
}

func (f *API) seedAccount() {
	f.Providers = []wire.ProviderView{
		{AccountResource: wire.AccountResource{ResourceID: "prov_claude", Name: "Claude Max", ProviderType: "claude"}, Ready: true},
		{AccountResource: wire.AccountResource{ResourceID: "prov_openai", Name: "OpenAI", ProviderType: "openai_api"}, Ready: true},
	}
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
	f.Flows, f.fileTickets, f.fileSessions, f.tickets = map[string]*flow{}, map[string]string{}, map[string]string{}, map[string]bool{}
}

func (f *API) provider(id string) *wire.ProviderView {
	for i := range f.Providers {
		if f.Providers[i].ResourceID == id {
			return &f.Providers[i]
		}
	}
	return nil
}

// serveAccount answers the account's routes and a session's files and
// terminal; it reports whether it did. It runs with f.Mu held.
func (f *API) serveAccount(w http.ResponseWriter, r *http.Request, parts []string, body map[string]any, reply func(int, any), fail func(int, string, string)) bool {
	p := strings.Join(parts, "/")
	str := func(k string) string { s, _ := body[k].(string); return s }
	switch {
	case p == "account/providers" && r.Method == http.MethodGet:
		reply(200, map[string]any{"providers": f.Providers})
	case p == "account/providers/api-key":
		v := wire.ProviderView{AccountResource: wire.AccountResource{ResourceID: fmt.Sprintf("prov_%d", len(f.Providers)), Name: str("name"), ProviderType: str("type")}, Ready: str("api_key") != ""}
		f.Providers = append(f.Providers, v)
		reply(201, v)
	case p == "account/providers/authorize":
		id := str("resource_id")
		if id == "" {
			id = fmt.Sprintf("prov_%d", len(f.Providers))
			f.Providers = append(f.Providers, wire.ProviderView{AccountResource: wire.AccountResource{ResourceID: id, Name: str("name"), ProviderType: str("type")}})
		}
		fid := fmt.Sprintf("flow_%d", len(f.Flows))
		f.Flows[fid] = &flow{Type: str("type"), Name: str("name"), ResourceID: id}
		out := wire.ProviderAuthorization{FlowID: fid, ResourceID: id, ExpiresAt: time.Now().Add(15 * time.Minute)}
		if str("type") != "claude" {
			out.VerificationURL, out.UserCode = f.Srv.URL+"/device", "WXYZ-1234"
		}
		reply(201, out)
	case len(parts) == 5 && parts[1] == "providers" && parts[2] == "authorization":
		fl := f.Flows[parts[3]]
		if fl == nil {
			fail(404, "not_found", "no such flow")
			return true
		}
		switch parts[4] {
		case "code":
			fl.Code = str("code")
			reply(200, map[string]any{"accepted": true})
		case "cancel":
			delete(f.Flows, parts[3])
			reply(200, map[string]any{"accepted": true})
		case "poll":
			fl.Polls++
			out := wire.ProviderAuthorizationPoll{Pending: true}
			switch {
			case fl.Type == "claude" && fl.Code == "":
				out.VerificationURL = f.Srv.URL + "/claude-sign-in"
			case fl.Type == "claude" || fl.Polls >= 2:
				out = wire.ProviderAuthorizationPoll{Connected: true}
				f.provider(fl.ResourceID).Ready = true
			}
			if out.Pending {
				reply(202, out)
			} else {
				reply(200, out)
			}
		}
	case len(parts) == 4 && parts[1] == "providers" && parts[3] == "api-key":
		v := f.provider(parts[2])
		v.Ready = true
		reply(200, v)
	case len(parts) == 4 && parts[1] == "providers" && parts[3] == "credential":
		f.provider(parts[2]).Ready = false
		w.WriteHeader(http.StatusNoContent)
	case len(parts) == 4 && parts[0] == "account" && parts[3] == "dependencies":
		var out []wire.ResourceDependency
		for _, s := range f.List {
			if s.S.ProviderResourceID == parts[2] || parts[1] == "git-sources" && len(s.Repos) > 0 {
				out = append(out, wire.ResourceDependency{SessionID: s.S.SessionID, AttachedAt: s.S.CreatedAt})
			}
		}
		reply(200, map[string]any{"sessions": out})
	case len(parts) == 3 && parts[0] == "account" && (parts[1] == "providers" || parts[1] == "git-sources") && r.Method == http.MethodPatch:
		if v := f.provider(parts[2]); v != nil {
			v.Name = str("name")
		}
		for i := range f.Sources {
			if f.Sources[i].ResourceID == parts[2] {
				f.Sources[i].Name = str("name")
			}
		}
		reply(200, map[string]any{})
	case len(parts) == 3 && parts[0] == "account" && (parts[1] == "providers" || parts[1] == "git-sources") && r.Method == http.MethodDelete:
		f.Providers = slices.DeleteFunc(f.Providers, func(v wire.ProviderView) bool { return v.ResourceID == parts[2] })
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
		f.GitHub.SignedIn = true // as if you finished on GitHub at once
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
		f.Billing.BalanceUSDNanos += int64(cents) * 10_000_000 // as if you paid at once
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
		ticket := fmt.Sprintf("ftkt_%d", len(f.fileTickets)+1)
		f.fileTickets[ticket] = s.S.SessionID
		reply(201, wire.FilesTicket{Ticket: ticket, RelayURL: f.Srv.URL + "/files-relay"})
	case len(parts) == 3 && parts[0] == "sessions" && parts[2] == "terminal":
		s := f.Find(parts[1])
		if s.S.MachineStatus != wire.MachineStatusHydrated {
			fail(409, "terminal_unavailable", "terminal access requires an already hydrated session")
			return true
		}
		ticket := fmt.Sprintf("tkt_%d", len(f.tickets))
		f.tickets[ticket] = true
		q := url.Values{"ticket": {ticket}, "rows": {fmt.Sprint(body["rows"])}, "cols": {fmt.Sprint(body["cols"])}}
		reply(201, map[string]any{"url": "ws" + strings.TrimPrefix(f.Srv.URL, "http") + "/relay?" + q.Encode()})
	case len(parts) == 3 && parts[0] == "sessions" && parts[2] == "activity":
		f.Activity = append(f.Activity, parts[1])
		reply(200, map[string]string{"status": "ok"})
	default:
		return false
	}
	return true
}

// filesRelay emulates Jinn's direct SFTP files relay (/files-relay/{sessions,list,raw}).
func (f *API) filesRelay(w http.ResponseWriter, r *http.Request) {
	reply := func(status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
	fail := func(status int, code, msg string) {
		reply(status, map[string]any{"error": map[string]string{"code": code, "message": msg}})
	}
	sub := strings.TrimPrefix(r.URL.Path, "/files-relay/")
	if sub == "sessions" && r.Method == http.MethodPost {
		var in struct {
			Ticket string `json:"ticket"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		f.Mu.Lock()
		sid, ok := f.fileTickets[in.Ticket]
		delete(f.fileTickets, in.Ticket)
		var token string
		if ok {
			token = fmt.Sprintf("fs_%d", len(f.fileSessions)+1)
			f.fileSessions[token] = sid
		}
		f.Mu.Unlock()
		if !ok {
			fail(401, "invalid_ticket", "invalid or used files ticket")
			return
		}
		reply(201, map[string]any{"token": token, "idle_seconds": 300})
		return
	}
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if token == "" || token == r.Header.Get("Authorization") {
		fail(401, "session_expired", "files session expired")
		return
	}
	f.Mu.Lock()
	sid, ok := f.fileSessions[token]
	if sub == "sessions" && r.Method == http.MethodDelete {
		delete(f.fileSessions, token)
		f.Mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if !ok {
		f.Mu.Unlock()
		fail(401, "session_expired", "files session expired")
		return
	}
	s := f.Find(sid)
	if s == nil {
		f.Mu.Unlock()
		fail(404, "not_found", "no such session")
		return
	}
	if s.Files == nil {
		s.Files = map[string][]byte{}
	}
	relKey := func(p string) string {
		p = path.Clean("/" + strings.TrimSpace(p))
		p = strings.TrimPrefix(p, "/workspace")
		return strings.TrimPrefix(p, "/")
	}
	switch {
	case sub == "list" && r.Method == http.MethodGet:
		rawPath := r.URL.Query().Get("path")
		dir := relKey(rawPath)
		seen := map[string]wire.FileEntry{}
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
				seen[first] = wire.FileEntry{Name: first, Type: "directory"}
			} else {
				seen[first] = wire.FileEntry{Name: first, Type: "file", Size: int64(len(data))}
			}
		}
		f.Mu.Unlock()
		if len(seen) == 0 && dir != "" {
			fail(404, "not_found", rawPath+": no such directory")
			return
		}
		var list wire.FileList
		for _, e := range seen {
			list.Entries = append(list.Entries, e)
		}
		sort.Slice(list.Entries, func(i, j int) bool { return list.Entries[i].Name < list.Entries[j].Name })
		reply(200, list)
	case sub == "raw" && r.Method == http.MethodGet:
		rawPath := r.URL.Query().Get("path")
		data, exists := s.Files[relKey(rawPath)]
		var buf []byte
		if exists {
			buf = slices.Clone(data)
		}
		f.Mu.Unlock()
		if !exists {
			fail(404, "not_found", rawPath+": no such file")
			return
		}
		http.ServeContent(w, r, path.Base(rawPath), time.Time{}, bytes.NewReader(buf))
	case sub == "raw" && r.Method == http.MethodPut:
		rawPath := r.URL.Query().Get("path")
		key := relKey(rawPath)
		overwrite := r.URL.Query().Get("overwrite") == "1"
		_, exists := s.Files[key]
		if exists && !overwrite {
			f.Mu.Unlock()
			fail(409, "already_exists", path.Base(rawPath)+" exists")
			return
		}
		f.Mu.Unlock()
		data, err := io.ReadAll(r.Body)
		if err != nil {
			fail(500, "io_error", err.Error())
			return
		}
		f.Mu.Lock()
		if _, exists := s.Files[key]; exists && !overwrite {
			f.Mu.Unlock()
			fail(409, "already_exists", path.Base(rawPath)+" exists")
			return
		}
		s.Files[key] = data
		f.Mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	default:
		f.Mu.Unlock()
		fail(404, "not_found", "no route "+r.URL.Path)
	}
}

// relay is Jinn's relay and the run's shell in one: it redeems a ticket once, and the shell
// says where it is, echoes each line, and exits on "exit".
func (f *API) relay(w http.ResponseWriter, r *http.Request) {
	ticket := r.URL.Query().Get("ticket")
	f.Mu.Lock()
	ok := f.tickets[ticket]
	delete(f.tickets, ticket)
	f.Mu.Unlock()
	if !ok {
		http.Error(w, "invalid or used ticket", http.StatusUnauthorized)
		return
	}
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer conn.CloseNow()
	ctx := r.Context()
	send := func(kind byte, data []byte) {
		_ = conn.Write(ctx, websocket.MessageBinary, encodeTermFrame(kind, data))
	}
	send(termFrameOutput, []byte("you@workspace:~$ "))
	var line []byte
	for {
		_, frame, err := conn.Read(ctx)
		if err != nil {
			return
		}
		kind, data, err := decodeTermFrame(frame)
		if err != nil {
			return
		}
		switch kind {
		case termFrameResize:
			send(termFrameOutput, fmt.Appendf(nil, "[%dx%d]", binary.BigEndian.Uint16(data[2:]), binary.BigEndian.Uint16(data)))
		case termFrameInput:
			for _, c := range data {
				if c != '\r' && c != '\n' {
					line = append(line, c)
					send(termFrameOutput, []byte{c})
					continue
				}
				cmd := string(line)
				if cmd == "exit" || strings.Contains(cmd, "; exit ") || strings.HasSuffix(cmd, "; exit") {
					if strings.Contains(cmd, "__BARAD_BEGIN_") {
						// Support non-interactive RunCommand in tests.
						send(termFrameOutput, []byte("\r\nfake-cmd-output\r\n"))
					} else {
						send(termFrameOutput, []byte("\r\nlogout\r\n"))
					}
					send(termFrameExit, []byte{0, 0, 0, 0})
					return
				}
				send(termFrameOutput, fmt.Appendf(nil, "\r\nyou said %s\r\nyou@workspace:~$ ", line))
				line = line[:0]
			}
		}
	}
}
