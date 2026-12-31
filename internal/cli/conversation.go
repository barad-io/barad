package cli

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/barad-io/barad/internal/api"
	"github.com/barad-io/barad/internal/prefs"
	"github.com/barad-io/barad/internal/sessionutil"
	"github.com/barad-io/barad/internal/tui"
	"github.com/barad-io/barad/wire"
)

// What you have read is kept on this computer, shared with the app: the
// newest finished turn of each session you have seen.

// reviewed is which turns you have read. The first time anything asks,
// everything so far counts as read, as in the app and the web app.
func (c *call) reviewed(all []wire.Session) map[string]string {
	p := prefs.Load()
	if p.Reviewed == nil {
		p, _ = prefs.Update(func(p *prefs.Prefs) {
			if p.Reviewed == nil {
				p.Read(all)
			}
		})
	}
	return p.Reviewed
}

var sessionsRead = command{
	usage: "sessions read [SESSION…] [--all] [--project P]",
	about: "mark replies read: the sessions named, or with --all every unread one (in a project with --project)",
	flags: func(fs *flag.FlagSet, c *call) {
		boolFlag(fs, c, "all", "every session with a reply you have not read")
		strFlag(fs, c, "project", "with --all, only this project's")
	},
	run: func(c *call) error {
		all, err := c.api.Sessions(c.ctx)
		if err != nil {
			return err
		}
		read := c.reviewed(all)
		var marked []wire.Session
		switch {
		case c.flag("all"):
			only := ""
			if q := c.str("project"); q != "" {
				p, err := c.project(q)
				if err != nil {
					return err
				}
				only = p.ProjectID
			}
			for _, s := range all {
				if !sessionutil.IsArchived(s) && api.Unread(s, read[s.SessionID]) && (only == "" || sessionutil.ProjectOf(s) == only) {
					marked = append(marked, s)
				}
			}
		case len(c.args) == 0:
			return errors.New("name the sessions to mark read, or --all")
		default:
			for _, q := range c.args {
				s, err := c.session(q)
				if err != nil {
					return err
				}
				marked = append(marked, s)
			}
		}
		if _, err := prefs.Update(func(p *prefs.Prefs) { p.Read(marked) }); err != nil {
			return err
		}
		return c.say(marked, "Marked %s read.", count(len(marked), "session"))
	},
}

var sessionsUnread = command{
	usage: "sessions unread SESSION",
	about: "mark a session's last reply unread, so it waits for you again",
	run: func(c *call) error {
		s, err := c.sessionArg(false)
		if err != nil {
			return err
		}
		if s.LatestTerminalTurnID == "" {
			return fmt.Errorf("%s has not replied yet", sessionName(s))
		}
		if _, err := prefs.Update(func(p *prefs.Prefs) { p.Unread(s.SessionID) }); err != nil {
			return err
		}
		return c.say(s, "Marked %s unread.", sessionName(s))
	},
}

var sessionsLog = command{
	usage: "sessions log SESSION [--all] [--last]",
	about: "the conversation as text: your messages and the agent's replies (the newest page; --all for everything, --last for the last reply alone)",
	flags: func(fs *flag.FlagSet, c *call) {
		boolFlag(fs, c, "all", "the whole conversation, loading every earlier page")
		boolFlag(fs, c, "last", "only the agent's last reply, as it wrote it")
	},
	run: func(c *call) error {
		s, err := c.sessionArg(false)
		if err != nil {
			return err
		}
		msgs, err := c.conversation(s.SessionID, c.flag("all"))
		if err != nil {
			return err
		}
		if c.flag("last") {
			msgs = lastReply(msgs)
			if len(msgs) == 0 {
				return fmt.Errorf("%s has not replied yet", sessionName(s))
			}
			if _, err := prefs.Update(func(p *prefs.Prefs) { p.Read([]wire.Session{s}) }); err != nil {
				return err
			}
			if !c.asJSON {
				parts := make([]string, 0, len(msgs))
				for _, m := range msgs {
					if m.Text != "" {
						parts = append(parts, m.Text)
					}
				}
				_, err := fmt.Fprintln(c.out, c.safeOut(strings.Join(parts, "\n\n")))
				return err
			}
			return c.json(msgs)
		}
		if _, err := prefs.Update(func(p *prefs.Prefs) { p.Read([]wire.Session{s}) }); err != nil {
			return err
		}
		if c.asJSON {
			return c.json(msgs)
		}
		c.print(msgs)
		return nil
	},
}

// conversation reads a session's conversation: its newest page, or all of it.
func (c *call) conversation(id string, all bool) ([]tui.Message, error) {
	sync, err := c.api.Sync(c.ctx, id, true, 0, 0)
	if err != nil {
		return nil, err
	}
	for all && sync.TranscriptHasOlder {
		older, err := c.api.TranscriptBefore(c.ctx, id, sync.TranscriptBeforeCursor)
		if err != nil {
			return nil, err
		}
		sync.Items = append(older.Items, sync.Items...)
		sync.Turns = append(older.Turns, sync.Turns...)
		sync.TranscriptBeforeCursor, sync.TranscriptHasOlder = older.BeforeCursor, older.HasOlder
	}
	return tui.Plain(sync), nil
}

// lastReply is what the agent said after your last message: its replies,
// and how the turn ended if not well.
func lastReply(msgs []tui.Message) []tui.Message {
	i := len(msgs)
	for i > 0 && msgs[i-1].From != "you" {
		i--
	}
	var out []tui.Message
	for _, m := range msgs[i:] {
		if m.From != "compacted" {
			out = append(out, m)
		}
	}
	if len(out) > 1 && out[len(out)-1].From == "agent" {
		return out[len(out)-1:] // the reply that ended the turn
	}
	return out
}

// print writes messages as a conversation: who and when on a line, then
// the text, indented.
func (c *call) print(msgs []tui.Message) {
	for i, m := range msgs {
		if i > 0 {
			fmt.Fprintln(c.out)
		}
		head := map[string]string{"you": "You", "agent": "Agent", "failed": "Failed", "stopped": "Stopped", "compacted": "Context compacted"}[m.From]
		if !m.At.IsZero() {
			head += "  ·  " + m.At.Local().Format("2 Jan 15:04")
		}
		if m.Steps > 0 {
			head += fmt.Sprintf("  ·  %s", count(m.Steps, "step"))
		}
		fmt.Fprintln(c.out, head)
		text := m.Text
		if _, tty := c.outTerminal(); tty {
			text = tui.SanitizeTerminalText(text)
		}
		for _, line := range strings.Split(strings.TrimRight(text, "\n"), "\n") {
			fmt.Fprintln(c.out, "  "+line)
		}
	}
}

var send = command{
	usage: "send SESSION [MESSAGE…] [--file PATH]… [--wait]",
	about: "send a session a message, with files (piped input goes too); --wait prints the reply when the turn ends",
	flags: func(fs *flag.FlagSet, c *call) {
		listFlag(fs, c, "file", "an image or text file to attach (repeat for more)")
		boolFlag(fs, c, "wait", "wait for the agent's reply and print it")
	},
	run: func(c *call) error {
		s, err := c.sessionArg(true)
		if err != nil {
			return err
		}
		text := strings.TrimSpace(strings.Join(c.args[1:], " "))
		files, err := c.attachments(c.list("file"))
		if err != nil {
			return err
		}
		if c.piped() { // piped in: the message, or a file with it
			data, err := io.ReadAll(c.in)
			if err != nil {
				return err
			}
			switch piped := strings.TrimSpace(string(data)); {
			case piped == "":
			case text == "" && len(piped) <= wire.MessageTextMaximumBytes:
				text = piped
			default:
				files = append(files, sessionutil.Attachment{Name: "stdin.txt", MediaType: wire.PromptTextType, Data: data})
				if err := sessionutil.ValidateAttachments(files); err != nil {
					return err
				}
			}
		}
		if text == "" && len(files) == 0 {
			return errors.New("missing the message")
		}
		before := s.LatestTerminalTurnID
		id := sessionutil.RandomID("msg_", 8)
		var media []string
		for _, f := range files {
			mid, err := c.api.UploadMedia(c.ctx, s.SessionID, id, sessionutil.RandomID("media_", 8), f.Name, f.MediaType, f.Data)
			if err != nil {
				return err
			}
			media = append(media, mid)
		}
		out, err := c.api.SendMessage(c.ctx, s.SessionID, id, text, media)
		if err != nil {
			return err
		}
		if !c.flag("wait") {
			return c.say(out, "Sent to %s.", sessionName(s))
		}
		return c.waitForReply(s, before)
	},
}

// waitForReply waits for a session to finish a turn after before, then
// prints its reply. A turn that failed is an error.
func (c *call) waitForReply(s wire.Session, before string) error {
	if _, ok := c.outTerminal(); ok && !c.asJSON {
		fmt.Fprintf(c.out, "Waiting for %s to reply… (Ctrl+C stops waiting; the agent carries on)\n\n", c.safeOut(sessionName(s)))
	}
	for {
		select {
		case <-c.ctx.Done():
			return c.ctx.Err()
		case <-time.After(pollEvery):
		}
		all, err := c.api.Sessions(c.ctx)
		if err != nil {
			return err
		}
		var (
			now   wire.Session
			found bool
		)
		for _, item := range all {
			if item.SessionID == s.SessionID {
				now, found = item, true
				break
			}
		}
		if !found || now.MachineStatus == wire.MachineStatusDeleting {
			return fmt.Errorf("%s was deleted", sessionName(s))
		}
		if sessionutil.IsArchived(now) {
			return fmt.Errorf("%s was archived", sessionName(s))
		}
		if now.MachineStatus == wire.MachineStatusBroken {
			return fmt.Errorf("%s's workspace machine is broken", sessionName(s))
		}
		if now.AuthRequired() && now.CurrentTurnID == "" {
			return fmt.Errorf("%s requires harness sign-in (run `barad login-agent %s`)", sessionName(s), s.SessionID)
		}
		if now.LatestTerminalTurnID == before || now.CurrentTurnID != "" || now.PendingTurn {
			continue
		}
		msgs, err := c.conversation(s.SessionID, false)
		if err != nil {
			return err
		}
		if _, err := prefs.Update(func(p *prefs.Prefs) { p.Read([]wire.Session{now}) }); err != nil {
			return err
		}
		reply := lastReply(msgs)
		if c.asJSON {
			err = c.json(reply)
		} else {
			c.print(reply)
		}
		if err == nil && now.LatestTerminalTurnStatus == wire.TurnStatusFailed {
			err = fmt.Errorf("%s's turn failed", sessionName(s))
		}
		return err
	}
}

// attachments reads files to send: images as themselves, other text as
// text, within the API's limits.
func (c *call) attachments(paths []string) ([]sessionutil.Attachment, error) {
	out := make([]sessionutil.Attachment, 0, len(paths))
	for _, p := range paths {
		at, err := sessionutil.ReadAttachment(p)
		if err != nil {
			return nil, err
		}
		out = append(out, at)
	}
	if err := sessionutil.ValidateAttachments(out); err != nil {
		return nil, err
	}
	return out, nil
}

func count(n int, thing string) string {
	if n == 1 {
		return "1 " + thing
	}
	return fmt.Sprintf("%d %ss", n, thing)
}
