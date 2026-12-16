package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/barad-io/barad/internal/shell"
	"github.com/barad-io/barad/wire"
)

// A session's computer, directly: a shell in it, and its files, as the
// web app's Terminal and Files tabs give them.

var shellCommand = command{
	usage: "shell SESSION [-- CMD...]",
	about: "open a login shell in a session's workspace, or run CMD non-interactively (waking if asleep)",
	run: func(c *call) error {
		s, err := c.sessionArg(true)
		if err != nil {
			return err
		}
		if len(c.args) > 1 {
			if err := shell.Wake(c.ctx, c.api, s, io.Discard); err != nil {
				return err
			}
			status, err := shell.RunCommand(c.ctx, c.api, s.SessionID, c.args[1:], c.out)
			if err != nil {
				return err
			}
			if status != 0 {
				return exitStatus(status)
			}
			return nil
		}
		in, ok := c.in.(*os.File)
		if _, term := c.terminal(); !ok || !term {
			return errors.New("an interactive shell needs a terminal (or pass -- CMD... to run a command)")
		}
		if err := shell.Wake(c.ctx, c.api, s, c.out); err != nil {
			return err
		}
		status, err := shell.Run(c.ctx, c.api, s.SessionID, in, c.out)
		if err != nil {
			return err
		}
		if status != 0 {
			return exitStatus(status)
		}
		return nil
	},
}

var loginAgentCommand = command{
	usage: "login-agent SESSION",
	about: "sign in to a session's native coding agent harness inside its workspace terminal",
	run: func(c *call) error {
		s, err := c.sessionArg(true)
		if err != nil {
			return err
		}
		in, ok := c.in.(*os.File)
		if _, isTerm := c.terminal(); !ok || !isTerm {
			return errors.New("harness login needs an interactive terminal")
		}
		agentID := s.HarnessID()
		loginCmd := shell.DefaultLoginCommand(agentID)
		if cat, err := c.api.Agents(c.ctx); err == nil {
			for _, a := range cat.Agents {
				if strings.EqualFold(a.ID, agentID) && a.LoginCommand != "" {
					loginCmd = a.LoginCommand
					break
				}
			}
		}
		cmd := &shell.LoginCommand{
			Client:       c.api,
			Session:      s,
			AgentID:      agentID,
			LoginCommand: loginCmd,
		}
		cmd.SetStdin(in)
		cmd.SetStdout(c.out)
		return cmd.Run()
	},
}

// exitStatus is a shell's exit status, passed on as barad's own.
type exitStatus int

func (e exitStatus) Error() string { return fmt.Sprintf("the shell exited with status %d", int(e)) }

// ExitCode is the status barad exits with for err: a shell's own (which
// said what it had to), or 1, saying err.
func ExitCode(err error) (code int, say bool) {
	var e exitStatus
	if errors.As(err, &e) {
		return int(e), false
	}
	return 1, true
}

// workspacePath resolves a path argument to an absolute VM path: relative paths
// (and empty / ".") are under /workspace; absolute paths are cleaned as-is.
func workspacePath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" || p == "." {
		return "/workspace"
	}
	if strings.HasPrefix(p, "/") {
		return path.Clean(p)
	}
	return path.Clean("/workspace/" + p)
}

func (c *call) closeFiles(sessionID string) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	c.api.CloseFiles(ctx, sessionID)
}

// awake is the session the first argument names, its computer awake.
func (c *call) awake() (wire.Session, error) {
	s, err := c.sessionArg(true)
	if err != nil {
		return s, err
	}
	return s, shell.Wake(c.ctx, c.api, s, io.Discard)
}

var filesList = command{
	usage: "files SESSION [PATH]",
	about: "what is in a directory of a session's workspace (/workspace, or PATH)",
	run: func(c *call) error {
		s, err := c.awake()
		if err != nil {
			return err
		}
		defer c.closeFiles(s.SessionID)
		dir := "/workspace"
		if len(c.args) > 1 {
			dir = workspacePath(c.args[1])
		}
		var all []wire.FileEntry
		cursor := ""
		for {
			page, err := c.api.ListFiles(c.ctx, s.SessionID, dir, cursor)
			if err != nil {
				return err
			}
			all = append(all, page.Entries...)
			if cursor = page.NextCursor; cursor == "" {
				break
			}
		}
		var rows [][]string
		for _, e := range all {
			name, size := e.Name, fmt.Sprint(e.Size)
			switch e.Type {
			case "directory":
				name, size = name+"/", ""
			case "symlink":
				name, size = name+" -> "+e.Target, ""
			}
			rows = append(rows, []string{name, size})
		}
		return c.table(all, []string{"NAME", "BYTES"}, rows)
	},
}

var filesCat = command{
	usage: "files cat SESSION PATH",
	about: "print a file in a session's workspace",
	run: func(c *call) error {
		s, err := c.awake()
		if err != nil {
			return err
		}
		p, err := c.arg(1, "the file")
		if err != nil {
			return err
		}
		defer c.closeFiles(s.SessionID)
		rc, err := c.api.ReadFile(c.ctx, s.SessionID, workspacePath(p), 0)
		if err != nil {
			return err
		}
		defer rc.Close()
		_, err = io.Copy(c.out, rc)
		return err
	},
}

var filesGet = command{
	usage: "files get SESSION PATH… [--to DIR]",
	about: "copy files from a session's workspace here (or to DIR)",
	flags: func(fs *flag.FlagSet, c *call) { strFlag(fs, c, "to", "the directory they go to (default: here)") },
	run: func(c *call) error {
		s, err := c.awake()
		if err != nil {
			return err
		}
		if len(c.args) < 2 {
			return errors.New("missing the files to get")
		}
		defer c.closeFiles(s.SessionID)
		to := firstNonEmpty(c.str("to"), ".")
		var got []string
		for _, raw := range c.args[1:] {
			remote := workspacePath(raw)
			base := path.Base(remote)
			if !filepath.IsLocal(base) {
				return fmt.Errorf("unexpected file name %q", raw)
			}
			rc, err := c.api.ReadFile(c.ctx, s.SessionID, remote, 0)
			if err != nil {
				return err
			}
			target := filepath.Join(to, base)
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				rc.Close()
				return err
			}
			dst, err := os.Create(target)
			if err == nil {
				_, err = io.Copy(dst, rc)
				if cerr := dst.Close(); err == nil {
					err = cerr
				}
			}
			rc.Close()
			if err != nil {
				return err
			}
			got = append(got, target)
		}
		return c.say(got, "Copied %s to %s.", strings.Join(got, ", "), to)
	},
}

var filesPut = command{
	usage: "files put SESSION FILE… [--to DIR] [--overwrite]",
	about: "copy files here into a session's workspace (/workspace, or DIR)",
	flags: func(fs *flag.FlagSet, c *call) {
		strFlag(fs, c, "to", "the workspace directory they go to")
		boolFlag(fs, c, "overwrite", "replace files that are there already")
	},
	run: func(c *call) error {
		s, err := c.awake()
		if err != nil {
			return err
		}
		if len(c.args) < 2 {
			return errors.New("missing the files to put")
		}
		defer c.closeFiles(s.SessionID)
		type uploadedFile struct {
			Name  string `json:"name"`
			Bytes int64  `json:"bytes"`
		}
		var files []uploadedFile
		for _, p := range c.args[1:] {
			info, err := os.Stat(p)
			if err != nil {
				return err
			}
			if !info.Mode().IsRegular() {
				return fmt.Errorf("%s is not a file", p)
			}
			files = append(files, uploadedFile{Name: filepath.Base(p), Bytes: info.Size()})
		}
		dir := workspacePath(c.str("to"))
		overwrite := c.flag("overwrite")
		for i, p := range c.args[1:] {
			f, err := os.Open(p)
			if err != nil {
				return err
			}
			err = c.api.WriteFile(c.ctx, s.SessionID, path.Join(dir, files[i].Name), f, files[i].Bytes, overwrite)
			f.Close()
			if err != nil {
				return fmt.Errorf("%s: %w", p, err)
			}
		}
		return c.say(files, "Put %s in %s.", count(len(files), "file"), dir)
	},
}
