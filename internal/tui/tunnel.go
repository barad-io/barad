package tui

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/barad-io/barad/internal/tunnel"
	"github.com/barad-io/barad/wire"
	jinn "usejinn.com/go"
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
		return a.openTunnelOverlay()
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
	if !s.ArchivedAt.IsZero() || s.MachineStatus == wire.MachineStatusArchived {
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
		a.refreshTunnelOverlay()
		return nil
	}

	a.flash("Opening tunnel…", false)
	apiClient := a.api
	return func() tea.Msg {
		ctx := context.Background()
		priv, pub, err := jinn.NewE2EKeyPair()
		if err != nil {
			return tunnelOpenedMsg{sessionID: sid, sessionName: name, specs: specs, err: err}
		}
		tkt, err := apiClient.OpenTunnel(ctx, sid, pub)
		if err != nil {
			return tunnelOpenedMsg{sessionID: sid, sessionName: name, specs: specs, err: err}
		}
		sess, err := tunnel.Dial(ctx, tunnel.Ticket{
			Ticket:        tkt.Ticket,
			RelayURL:      tkt.RelayURL,
			HostPublicKey: tkt.HostPublicKey,
			Run:           tkt.Run,
		}, priv, tunnel.Options{})
		if err != nil {
			return tunnelOpenedMsg{sessionID: sid, sessionName: name, specs: specs, err: err}
		}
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
	// If another dial finished concurrently, reuse it and close the duplicate.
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
			}
			a.flash(err.Error(), true)
			a.refreshTunnelOverlay()
			return nil
		}
		added = append(added, formatForwardShort(fwd))
	}
	a.flash("Tunneling "+strings.Join(added, ", "), false)
	a.refreshTunnelOverlay()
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
	a.refreshTunnelOverlay()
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
				a.refreshTunnelOverlay()
				return nil
			}
		}
		a.closeAllTunnels()
		a.flash("Stopped all tunnels", false)
		a.refreshTunnelOverlay()
		return nil
	}
	if strings.EqualFold(args[0], "all") {
		a.closeAllTunnels()
		a.flash("Stopped all tunnels", false)
		a.refreshTunnelOverlay()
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
			a.refreshTunnelOverlay()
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

func (a *app) openTunnelOverlay() tea.Cmd {
	ov := a.buildTunnelOverlay()
	a.ov = ov
	return nil
}

func (a *app) refreshTunnelOverlay() {
	ov, ok := a.ov.(*listOverlay)
	if !ok || ov.kind != ovTunnels {
		return
	}
	next := a.buildTunnelOverlay()
	ov.items = next.items
	ov.hint = next.hint
	if ov.sel >= len(ov.items) {
		ov.sel = max(0, len(ov.items)-1)
	}
}

func (a *app) buildTunnelOverlay() *listOverlay {
	var items []listItem
	type row struct {
		sid  string
		name string
		fwd  tunnel.Forward
	}
	var rows []row
	for sid, at := range a.tunnels {
		for _, f := range at.sess.Forwards() {
			rows = append(rows, row{sid: sid, name: at.sessionName, fwd: f})
		}
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].fwd.LocalPort != rows[j].fwd.LocalPort {
			return rows[i].fwd.LocalPort < rows[j].fwd.LocalPort
		}
		return rows[i].sid < rows[j].sid
	})
	for _, r := range rows {
		r := r
		val := fmt.Sprintf("vm:%d", r.fwd.RemotePort)
		if r.fwd.ActiveConns > 0 {
			val += fmt.Sprintf(" · %d active", r.fwd.ActiveConns)
		}
		if a.conv == nil || r.sid != a.conv.id {
			val += " · " + r.name
		}
		val += " · Enter to stop"
		items = append(items, listItem{
			label: r.fwd.LocalAddr(),
			value: val,
			run: func(a *app) tea.Cmd {
				return a.stopTunnelArgs([]string{strconv.Itoa(r.fwd.LocalPort)})
			},
		})
	}
	items = append(items, listItem{
		label: "+ Forward port(s)…",
		value: "3000 or 8080:3000",
		run: func(a *app) tea.Cmd {
			if ov, ok := a.ov.(*listOverlay); ok {
				ov.input = &inputPrompt{
					label: "Port(s) to forward (e.g. 3000 or 8080:3000 5173):",
					submit: func(a *app, value string) tea.Cmd {
						fields := strings.Fields(strings.TrimSpace(value))
						if len(fields) == 0 {
							return nil
						}
						return a.startTunnels(fields)
					},
				}
			}
			return nil
		},
	})
	if len(rows) > 0 {
		items = append(items, listItem{
			label:  "Stop all tunnels",
			value:  fmt.Sprintf("%d active", len(rows)),
			danger: true,
			run: func(a *app) tea.Cmd {
				return a.stopTunnelArgs([]string{"all"})
			},
		})
	}
	return &listOverlay{
		kind:  ovTunnels,
		title: "Tunnels",
		hint:  "Enter select · /tunnel 3000 · /tunnel stop · Esc close",
		items: items,
	}
}

func formatForwardShort(f tunnel.Forward) string {
	if f.LocalPort == int(f.RemotePort) {
		return fmt.Sprintf("%s:%d", f.BindHost, f.LocalPort)
	}
	return fmt.Sprintf("%s:%d→%d", f.BindHost, f.LocalPort, f.RemotePort)
}

// tunnelBadge returns a compact footer badge when local tunnels are active.
func (a *app) tunnelBadge() string {
	var fwds []tunnel.Forward
	for _, at := range a.tunnels {
		fwds = append(fwds, at.sess.Forwards()...)
	}
	if len(fwds) == 0 {
		return ""
	}
	sort.Slice(fwds, func(i, j int) bool { return fwds[i].LocalPort < fwds[j].LocalPort })
	if len(fwds) == 1 {
		f := fwds[0]
		if f.LocalPort == int(f.RemotePort) {
			return fmt.Sprintf("⇄ :%d", f.LocalPort)
		}
		return fmt.Sprintf("⇄ :%d→%d", f.LocalPort, f.RemotePort)
	}
	if len(fwds) == 2 {
		return fmt.Sprintf("⇄ :%d,:%d", fwds[0].LocalPort, fwds[1].LocalPort)
	}
	return fmt.Sprintf("⇄ %d ports", len(fwds))
}
