// Package cli is barad's commands that work without the app: everything the
// app and the web app do, as `barad NOUN VERB [ARGS] [FLAGS]`, for scripts
// and for a quick change. Lists print a table, or JSON with --json.
package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"
	"time"
	"unicode/utf8"

	"golang.org/x/term"

	"github.com/barad-io/barad/internal/api"
	"github.com/barad-io/barad/internal/sessionutil"
)

// pollEvery is how often a command that waits asks again: for a reply, a
// sign-in, a payment. Tests shorten it.
var pollEvery = 2 * time.Second

// A command runs one verb of a noun. Its flags are declared on fs; run gets
// the arguments that are not flags.
type command struct {
	usage  string // "projects new NAME [--provider P] …"
	about  string
	rawOut bool // true for interactive shells or raw binary streams (files cat)
	flags  func(fs *flag.FlagSet, c *call)
	run    func(c *call) error
}

// call is one command's run: its client, arguments, flags and output.
type call struct {
	ctx    context.Context
	api    *api.Client
	args   []string
	asJSON bool
	yes    bool
	out    io.Writer
	in     io.Reader
	values map[string]any // flag values, by name
}

// verbs is every command, in the order help lists them. A noun's first verb
// is what the noun alone does (`barad projects` lists them).
var verbs = []struct {
	noun, verb string
	cmd        *command
}{
	{"sessions", "list", &sessionsList}, {"sessions", "show", &sessionsShow}, {"sessions", "log", &sessionsLog},
	{"sessions", "read", &sessionsRead}, {"sessions", "unread", &sessionsUnread},
	{"sessions", "new", &sessionsNew}, {"sessions", "continue", &sessionsContinue},
	{"sessions", "edit", &sessionsEdit}, {"sessions", "repos", &sessionsRepos}, {"sessions", "wake", &sessionsWake},
	{"sessions", "stop", &sessionsStop}, {"sessions", "share", &sessionsShare},
	{"sessions", "publications", &sessionsPublications}, {"sessions", "unshare", &sessionsUnshare},
	{"sessions", "archive", &sessionsArchive},
	{"sessions", "delete", &sessionsDelete}, {"sessions", "login", &loginAgentCommand},
	{"send", "", &send},
	{"shell", "", &shellCommand},
	{"tunnel", "", &tunnelCommand},
	{"login-agent", "", &loginAgentCommand},
	{"files", "list", &filesList}, {"files", "cat", &filesCat}, {"files", "get", &filesGet}, {"files", "put", &filesPut},
	{"projects", "list", &projectsList}, {"projects", "show", &projectsShow}, {"projects", "new", &projectsNew},
	{"projects", "edit", &projectsEdit}, {"projects", "delete", &projectsDelete},
	{"env", "list", &envList}, {"env", "set", &envSet}, {"env", "unset", &envUnset},
	{"git", "status", &gitStatus}, {"git", "login", &gitLogin}, {"git", "logout", &gitLogout}, {"git", "connect", &gitConnect},
	{"git", "repos", &gitRepos}, {"git", "rename", &gitRename}, {"git", "remove", &gitRemove}, {"git", "identity", &gitIdentity},
	{"usage", "summary", &usageSummary}, {"usage", "sessions", &usageSessions}, {"usage", "providers", &usageProviders},
	{"usage", "models", &usageModels}, {"usage", "daily", &usageDaily},
	{"billing", "status", &billingStatus}, {"billing", "history", &billingHistory}, {"billing", "buy", &billingBuy},
	{"billing", "terms", &billingTerms},
	{"account", "show", &accountShow}, {"account", "password", &accountPassword},
	{"config", "", &configCommand},
}

// lookup is noun's verb, or with verb "", the noun's first.
func lookup(noun, verb string) *command {
	for _, v := range verbs {
		if v.noun == noun && (v.verb == verb || verb == "") {
			return v.cmd
		}
	}
	return nil
}

// Known reports whether name is a command line noun.
func Known(name string) bool { return lookup(name, "") != nil }

// Run runs `barad NOUN [VERB] ARGS…`, reading from in (a value to set, an
// answer to a question) and printing to out.
func Run(ctx context.Context, client *api.Client, args []string, in io.Reader, out io.Writer) (err error) {
	noun, rest := args[0], args[1:]
	if len(rest) > 0 && (rest[0] == "help" || rest[0] == "-h" || rest[0] == "--help") {
		return Help(out, noun)
	}
	cmd := lookup(noun, "")
	if len(rest) > 0 {
		if named := lookup(noun, rest[0]); named != nil && rest[0] != "" {
			cmd, rest = named, rest[1:]
		}
	}
	c := &call{ctx: ctx, api: client, out: out, in: in, values: map[string]any{}}
	fs := flag.NewFlagSet("barad "+noun, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.BoolVar(&c.asJSON, "json", false, "print JSON")
	fs.BoolVar(&c.yes, "yes", false, "do not ask before a change that cannot be undone")
	if cmd.flags != nil {
		cmd.flags(fs, c)
	}
	positional, err := parse(fs, rest)
	if err != nil {
		return fmt.Errorf("%v\nusage: barad %s", err, cmd.usage)
	}
	c.args = positional
	if !c.asJSON && !cmd.rawOut {
		if _, tty := c.outTerminal(); tty {
			sw := &sanitizingWriter{dst: c.out}
			c.out = sw
			defer func() {
				if ferr := sw.Flush(); ferr != nil && err == nil {
					err = ferr
				}
			}()
		}
	}
	return cmd.run(c)
}

// sanitizingWriter enforces terminal escape/control sanitization once at the
// CLI output boundary for all human-readable TTY commands. Complete lines and
// escape-free prompts flush immediately; bytes starting an escape or partial
// UTF-8 rune wait until the line completes or Flush().
type sanitizingWriter struct {
	dst io.Writer
	buf []byte
}

func (w *sanitizingWriter) Write(p []byte) (int, error) {
	w.buf = append(w.buf, p...)
	if nl := bytes.LastIndexByte(w.buf, '\n'); nl >= 0 {
		if err := w.writeClean(w.buf[:nl+1]); err != nil {
			w.buf = w.buf[:0]
			return 0, err
		}
		w.buf = append(w.buf[:0], w.buf[nl+1:]...)
	}
	// Flush interactive prompts without a trailing newline (e.g. "[y/N] ")
	// immediately when they contain no pending escape introducer or partial rune.
	if len(w.buf) > 0 && !bytes.ContainsAny(w.buf, "\x1b\r") && utf8.Valid(w.buf) && !hasC1Rune(w.buf) {
		if err := w.writeClean(w.buf); err != nil {
			w.buf = w.buf[:0]
			return 0, err
		}
		w.buf = w.buf[:0]
	}
	return len(p), nil
}

func (w *sanitizingWriter) Flush() error {
	if len(w.buf) == 0 {
		return nil
	}
	err := w.writeClean(w.buf)
	w.buf = w.buf[:0]
	return err
}

func (w *sanitizingWriter) writeClean(raw []byte) error {
	clean := sessionutil.SanitizeText(string(raw))
	if clean == "" {
		return nil
	}
	_, err := io.WriteString(w.dst, clean)
	return err
}

func hasC1Rune(b []byte) bool {
	for i := 0; i < len(b); {
		r, sz := utf8.DecodeRune(b[i:])
		if r >= 0x80 && r <= 0x9f {
			return true
		}
		i += sz
	}
	return false
}

// parse parses flags wherever they are among the arguments, stopping flag
// parsing at "--" so remote commands like `barad shell SESSION -- uname -a`
// pass flags through untouched.
func parse(fs *flag.FlagSet, args []string) ([]string, error) {
	var positional []string
	for len(args) > 0 {
		if args[0] == "--" {
			positional = append(positional, args[1:]...)
			return positional, nil
		}
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		if fs.NArg() == 0 {
			return positional, nil
		}
		// Check whether fs stopped because of "--"
		rest := fs.Args()
		consumed := len(args) - len(rest)
		if consumed > 0 && args[consumed-1] == "--" {
			positional = append(positional, rest...)
			return positional, nil
		}
		positional = append(positional, rest[0])
		args = rest[1:]
	}
	return positional, nil
}

// Help prints the commands of one noun, or of them all, each under its noun.
func Help(out io.Writer, noun string) error {
	heading := ""
	seen := map[*command]bool{}
	for _, v := range verbs {
		if noun != "" && v.noun != noun {
			continue
		}
		if noun == "" && seen[v.cmd] {
			continue
		}
		seen[v.cmd] = true
		if v.noun != heading && v.verb != "" {
			heading = v.noun
			fmt.Fprintf(out, "\n%s\n", strings.ToUpper(heading))
		}
		fmt.Fprintf(out, "  barad %s\n      %s\n", v.cmd.usage, v.cmd.about)
	}
	fmt.Fprintln(out, "\nNamed things take an ID or a name (any case, or a part only one has). Every command takes\n--json for machine-readable output, and --yes to skip a confirmation.")
	return nil
}

// table prints rows under a header, or the value as JSON with --json.
func (c *call) table(value any, header []string, rows [][]string) error {
	if c.asJSON {
		return c.json(value)
	}
	if len(rows) == 0 {
		fmt.Fprintln(c.out, "Nothing yet.")
		return nil
	}
	w := tabwriter.NewWriter(c.out, 0, 0, 3, ' ', 0)
	fmt.Fprintln(w, strings.Join(header, "\t"))
	for _, r := range rows {
		safe := make([]string, len(r))
		for i, cell := range r {
			safe[i] = c.safeCell(cell)
		}
		fmt.Fprintln(w, strings.Join(safe, "\t"))
	}
	return w.Flush()
}

func (c *call) json(value any) error {
	enc := json.NewEncoder(c.out)
	enc.SetIndent("", "  ")
	return enc.Encode(value)
}

// say prints what a change did, unless the output is JSON (then the changed
// thing is printed).
func (c *call) say(value any, format string, args ...any) error {
	if c.asJSON {
		return c.json(value)
	}
	_, err := fmt.Fprintf(c.out, format+"\n", args...)
	return err
}

func (c *call) safeCell(s string) string {
	if _, tty := c.outTerminal(); tty {
		s = sessionutil.SanitizeText(s)
	}
	return strings.NewReplacer("\t", " ", "\r", " ", "\n", " ").Replace(s)
}

func (c *call) flush() {
	if sw, ok := c.out.(*sanitizingWriter); ok {
		_ = sw.Flush()
	}
}

// arg is the i-th positional argument, named for the error when it is missing.
func (c *call) arg(i int, name string) (string, error) {
	if i >= len(c.args) || strings.TrimSpace(c.args[i]) == "" {
		return "", fmt.Errorf("missing %s", name)
	}
	return c.args[i], nil
}

// confirm asks before a change that cannot be undone. --yes answers for you;
// without a terminal to ask on, it is required.
func (c *call) confirm(question string) error {
	if c.yes {
		return nil
	}
	if _, ok := c.terminal(); !ok {
		return errors.New(question + " Run again with --yes to confirm.")
	}
	fmt.Fprint(c.out, question+" [y/N] ")
	c.flush()
	line, _ := bufio.NewReader(c.in).ReadString('\n')
	if a := strings.ToLower(strings.TrimSpace(line)); a != "y" && a != "yes" {
		return errors.New("nothing changed")
	}
	return nil
}

// stringsFlag is a repeatable string flag (--repo a --repo b).
type stringsFlag []string

func (s *stringsFlag) String() string     { return strings.Join(*s, ",") }
func (s *stringsFlag) Set(v string) error { *s = append(*s, v); return nil }

func (c *call) str(name string) string    { return *c.values[name].(*string) }
func (c *call) list(name string) []string { return *c.values[name].(*stringsFlag) }
func (c *call) flag(name string) bool     { return *c.values[name].(*bool) }

func strFlag(fs *flag.FlagSet, c *call, name, usage string) {
	c.values[name] = fs.String(name, "", usage)
}

func listFlag(fs *flag.FlagSet, c *call, name, usage string) {
	v := &stringsFlag{}
	fs.Var(v, name, usage)
	c.values[name] = v
}

func boolFlag(fs *flag.FlagSet, c *call, name, usage string) {
	c.values[name] = fs.Bool(name, false, usage)
}

// piped reports whether input comes from a pipe or a file, not a terminal
// (or nothing at all).
func (c *call) piped() bool {
	f, ok := c.in.(*os.File)
	if !ok {
		return c.in != nil
	}
	info, err := f.Stat()
	return err == nil && (info.Mode()&os.ModeNamedPipe != 0 || info.Mode().IsRegular())
}

// terminal is the input's terminal, if it is one.
func (c *call) terminal() (int, bool) {
	f, ok := c.in.(*os.File)
	if !ok || !term.IsTerminal(int(f.Fd())) {
		return 0, false
	}
	return int(f.Fd()), true
}

// outTerminal is the output's terminal, if it is one.
func (c *call) outTerminal() (int, bool) {
	out := c.out
	if sw, ok := out.(*sanitizingWriter); ok {
		out = sw.dst
	}
	f, ok := out.(*os.File)
	if !ok || !term.IsTerminal(int(f.Fd())) {
		return 0, false
	}
	return int(f.Fd()), true
}

// browse opens a page in the browser, and prints the URL if none opened.
func (c *call) browse(page string) {
	safe := sessionutil.SanitizeText(page)
	if sessionutil.OpenURL(page) == nil {
		fmt.Fprintf(c.out, "If no browser opened, go to %s\n", safe)
	} else {
		fmt.Fprintf(c.out, "Open %s\n", safe)
	}
	fmt.Fprintln(c.out, "Waiting for you…")
}
