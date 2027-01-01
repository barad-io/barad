package tui

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/barad-io/barad/internal/sessionutil"
	"github.com/barad-io/barad/internal/tunnel"
	"github.com/barad-io/barad/wire"
)

type activeTunnel struct {
	sessionID   string
	sessionName string
	sess        *tunnel.Session
}

type tunnelOpenedMsg struct {
	sessionID   string
	sessionName string
	sess        *tunnel.Session // non-nil only when a new Session was dialed
	specs       []tunnel.Spec
	err         error
}

type tunnelClosedMsg struct {
	sessionID string
	sess      *tunnel.Session
	err       error
}

// handleTunnelCommand handles `/tunnel`, `/tunnel 3000`, `/tunnel 8080:3000 5173`,
// and `/tunnel stop [PORT]`.
func (a *app) handleTunnelCommand(arg string) tea.Cmd {
	fields := strings.Fields(strings.TrimSpace(arg))
	if len(fields) == 0 {
		a.openModal(&tunnelModal{})
		return nil
	}
	sub := strings.ToLower(fields[0])
	if sub == "stop" || sub == "close" || sub == "rm" {
		return a.stopTunnelArgs(fields[1:])
	}
	return a.startTunnels(fields)
}

func (a *app) startTunnels(rawSpecs []string) tea.Cmd {
	if a.conv == nil {
		a.flash("Attach to a session first (/sessions)", true)
		return nil
	}
	s := a.conv.session
	if sessionutil.IsArchived(s) {
		a.flash("Archived session has no workspace VM", true)
		return nil
	}
	if s.MachineStatus != wire.MachineStatusHydrated {
		a.flash("Workspace is asleep — wake it first (/settings → Wake)", true)
		return nil
	}
	specs := make([]tunnel.Spec, 0, len(rawSpecs))
	for _, raw := range rawSpecs {
		sp, err := tunnel.ParseSpec(raw, "127.0.0.1")
		if err != nil {
			a.flash(err.Error(), true)
			return nil
		}
		specs = append(specs, sp)
	}

	sid := s.SessionID
	name := sessionTitle(s)
	if existing := a.tunnels[sid]; existing != nil {
		var added []string
		for _, sp := range specs {
			fwd, err := existing.sess.Add(sp)
			if err != nil {
				a.flash(err.Error(), true)
				return nil
			}
			added = append(added, formatForwardShort(fwd))
		}
		a.flash("Tunneling "+strings.Join(added, ", "), false)
		return nil
	}

	a.flash("Opening tunnel…", false)
	apiClient := a.api
	return func() tea.Msg {
		dialCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		pipe, err := apiClient.DialPipe(dialCtx, sid, "tunnel", nil)
		cancel()
		if err != nil {
			return tunnelOpenedMsg{sessionID: sid, sessionName: name, specs: specs, err: fmt.Errorf("could not reach the tunnel relay: %w", err)}
		}
		sess := tunnel.New(pipe, tunnel.Options{})
		return tunnelOpenedMsg{sessionID: sid, sessionName: name, sess: sess, specs: specs}
	}
}

func (a *app) onTunnelOpened(msg tunnelOpenedMsg) tea.Cmd {
	if msg.err != nil {
		a.flash("Tunnel failed: "+msg.err.Error(), true)
		return nil
	}
	if a.tunnels == nil {
		a.tunnels = map[string]*activeTunnel{}
	}
	at := a.tunnels[msg.sessionID]
	var watchCmd tea.Cmd
	if at == nil {
		at = &activeTunnel{
			sessionID:   msg.sessionID,
			sessionName: msg.sessionName,
			sess:        msg.sess,
		}
		a.tunnels[msg.sessionID] = at
		watchCmd = watchTunnelClosed(msg.sessionID, msg.sess)
	} else if msg.sess != nil {
		msg.sess.Close()
	}

	var added []string
	for _, sp := range msg.specs {
		fwd, err := at.sess.Add(sp)
		if err != nil {
			if len(at.sess.Forwards()) == 0 {
				at.sess.Close()
				delete(a.tunnels, msg.sessionID)
				watchCmd = nil
			}
			a.flash(err.Error(), true)
			return watchCmd
		}
		added = append(added, formatForwardShort(fwd))
	}
	a.flash("Tunneling "+strings.Join(added, ", "), false)
	return watchCmd
}

func watchTunnelClosed(sessionID string, sess *tunnel.Session) tea.Cmd {
	return func() tea.Msg {
		<-sess.Done()
		return tunnelClosedMsg{sessionID: sessionID, sess: sess, err: sess.Err()}
	}
}

func (a *app) onTunnelClosed(msg tunnelClosedMsg) {
	at := a.tunnels[msg.sessionID]
	if at == nil || at.sess != msg.sess {
		return
	}
	delete(a.tunnels, msg.sessionID)
	if msg.err != nil {
		a.flash("Tunnel disconnected ("+at.sessionName+")", true)
	}
}

func (a *app) stopTunnelArgs(args []string) tea.Cmd {
	if len(a.tunnels) == 0 {
		a.flash("No active tunnels", false)
		return nil
	}
	if len(args) == 0 {
		if a.conv != nil {
			if at := a.tunnels[a.conv.id]; at != nil {
				delete(a.tunnels, a.conv.id)
				at.sess.Close()
				a.flash("Stopped tunnels for "+at.sessionName, false)
				return nil
			}
		}
		a.closeAllTunnels()
		a.flash("Stopped all tunnels", false)
		return nil
	}
	if strings.EqualFold(args[0], "all") {
		a.closeAllTunnels()
		a.flash("Stopped all tunnels", false)
		return nil
	}
	port, err := strconv.Atoi(strings.TrimPrefix(args[0], ":"))
	if err != nil || port < 1 || port > 65535 {
		a.flash("Usage: /tunnel stop [LOCAL_PORT|all]", true)
		return nil
	}
	for sid, at := range a.tunnels {
		if at.sess.Remove(port) {
			if len(at.sess.Forwards()) == 0 {
				delete(a.tunnels, sid)
				at.sess.Close()
			}
			a.flash(fmt.Sprintf("Stopped tunnel on :%d", port), false)
			return nil
		}
	}
	a.flash(fmt.Sprintf("No active tunnel on local port %d", port), true)
	return nil
}

func (a *app) closeAllTunnels() {
	for sid, at := range a.tunnels {
		delete(a.tunnels, sid)
		at.sess.Close()
	}
}

type tunnelModal struct {
	nav listNav
	pr  promptState
}

func (m *tunnelModal) Animating(*app) bool { return false }

type tunnelRowInfo struct {
	sid  string
	name string
	fwd  tunnel.Forward
}

func (m *tunnelModal) entries(a *app) ([]tunnelRowInfo, []modalRow) {
	var fwds []tunnelRowInfo
	for sid, at := range a.tunnels {
		for _, f := range at.sess.Forwards() {
			fwds = append(fwds, tunnelRowInfo{sid: sid, name: at.sessionName, fwd: f})
		}
	}
	sort.Slice(fwds, func(i, j int) bool {
		if fwds[i].fwd.LocalPort != fwds[j].fwd.LocalPort {
			return fwds[i].fwd.LocalPort < fwds[j].fwd.LocalPort
		}
		return fwds[i].sid < fwds[j].sid
	})
	rows := make([]modalRow, 0, len(fwds)+2)
	for _, r := range fwds {
		val := fmt.Sprintf("vm:%d", r.fwd.RemotePort)
		if r.fwd.ActiveConns > 0 {
			val += fmt.Sprintf(" · %d active", r.fwd.ActiveConns)
		}
		if a.conv == nil || r.sid != a.conv.id {
			val += " · " + r.name
		}
		val += " · Enter to stop"
		rows = append(rows, modalRow{label: r.fwd.LocalAddr(), value: val})
	}
	rows = append(rows, modalRow{label: "+ Forward port(s)…", value: "3000 or 8080:3000"})
	if len(fwds) > 0 {
		rows = append(rows, modalRow{label: "Stop all tunnels", value: fmt.Sprintf("%d active", len(fwds)), danger: true})
	}
	return fwds, rows
}

func (m *tunnelModal) Update(a *app, msg tea.Msg) tea.Cmd {
	if cmd, handled := m.pr.update(a, msg, false); handled {
		return cmd
	}
	k, ok := msg.(tea.KeyPressMsg)
	if !ok {
		return nil
	}
	ks := k.String()
	if ks == "esc" {
		a.popModal()
		return nil
	}
	fwds, rows := m.entries(a)
	if m.nav.key(ks, len(rows)) {
		return nil
	}
	if ks == "enter" {
		m.nav.clamp(len(rows))
		switch {
		case m.nav.sel < len(fwds):
			return a.stopTunnelArgs([]string{strconv.Itoa(fwds[m.nav.sel].fwd.LocalPort)})
		case m.nav.sel == len(fwds):
			m.pr.openInput("Port(s) to forward (e.g. 3000 or 8080:3000 5173):", "", false, false, func(a *app, value string) tea.Cmd {
				fields := strings.Fields(strings.TrimSpace(value))
				if len(fields) == 0 {
					return nil
				}
				return a.startTunnels(fields)
			})
		default:
			return a.stopTunnelArgs([]string{"all"})
		}
	}
	return nil
}

func (m *tunnelModal) View(a *app, w, h int) []string {
	_, rows := m.entries(a)
	return renderModal(a, "Tunnels", nil, "", rows, &m.nav, &m.pr,
		"Enter select · /tunnel 3000 · /tunnel stop · Esc close", w, h)
}

func (a *app) tunnelBadge() string {
	var ports []int
	if a.conv != nil {
		if at := a.tunnels[a.conv.id]; at != nil {
			for _, f := range at.sess.Forwards() {
				ports = append(ports, f.LocalPort)
			}
		}
	}
	if len(ports) == 0 {
		for _, at := range a.tunnels {
			for _, f := range at.sess.Forwards() {
				ports = append(ports, f.LocalPort)
			}
		}
	}
	if len(ports) == 0 {
		return ""
	}
	sort.Ints(ports)
	if len(ports) == 1 {
		return fmt.Sprintf("⇄ :%d", ports[0])
	}
	if len(ports) == 2 {
		return fmt.Sprintf("⇄ :%d,:%d", ports[0], ports[1])
	}
	return fmt.Sprintf("⇄ :%d +%d", ports[0], len(ports)-1)
}

func formatForwardShort(f tunnel.Forward) string {
	if f.LocalPort == int(f.RemotePort) {
		return fmt.Sprintf(":%d", f.LocalPort)
	}
	return fmt.Sprintf(":%d→%d", f.LocalPort, f.RemotePort)
}
