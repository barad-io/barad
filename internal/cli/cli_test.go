package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/barad-io/barad/internal/fakeapi"
	"github.com/barad-io/barad/internal/sessionutil"
	"github.com/barad-io/barad/wire"
)

// barad runs command lines against a fake Barad, from one computer: its
// files (what you have read, the preferences) last between commands.
type barad struct {
	t   *testing.T
	f   *fakeapi.API
	dir string
}

func newBarad(t *testing.T) *barad {
	f := fakeapi.New(0)
	t.Cleanup(f.Srv.Close)
	b := &barad{t: t, f: f, dir: t.TempDir()}
	pollEvery = 5 * time.Millisecond
	open := sessionutil.OpenURL
	sessionutil.OpenURL = func(string) error { return nil }
	t.Cleanup(func() { sessionutil.OpenURL = open })
	return b
}

// run runs a command line with stdin, returning what it printed.
func (b *barad) run(stdin string, args ...string) (string, error) {
	b.t.Helper()
	client := b.f.SignIn(b.t, b.dir)
	var out bytes.Buffer
	err := Run(context.Background(), client, args, strings.NewReader(stdin), &out)
	return out.String(), err
}

func (b *barad) ok(args ...string) string {
	b.t.Helper()
	out, err := b.run("", args...)
	if err != nil {
		b.t.Fatalf("barad %s: %v", strings.Join(args, " "), err)
	}
	return out
}

func (b *barad) fails(want string, args ...string) {
	b.t.Helper()
	if _, err := b.run("", args...); err == nil || !strings.Contains(err.Error(), want) {
		b.t.Fatalf("barad %s: %v, want an error saying %q", strings.Join(args, " "), err, want)
	}
}

func contains(t *testing.T, out string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(out, w) {
			t.Fatalf("the output does not show %q:\n%s", w, out)
		}
	}
}

func TestVariablesForASessionAndAProject(t *testing.T) {
	b := newBarad(t)
	b.ok("env", "set", "REGION=eu-west-1", "--session", "checkout")
	if _, err := b.run("sk-live-123\n", "env", "set", "STRIPE_KEY", "--secret", "--session", "checkout"); err != nil {
		t.Fatal(err)
	}
	out := b.ok("env", "--session", "checkout")
	contains(t, out, "REGION", "eu-west-1", "STRIPE_KEY", "(secret)")
	if strings.Contains(out, "sk-live") {
		t.Fatal("a secret value was printed")
	}
	stored := b.f.Environments["sessions/ses_checkout"].Variables
	if i := slices.IndexFunc(stored, func(v wire.EnvironmentVariable) bool { return v.Name == "STRIPE_KEY" }); i < 0 || stored[i].Value != "sk-live-123" || !stored[i].Secret {
		t.Fatalf("stored %+v", stored)
	}
	b.ok("env", "unset", "REGION", "--session", "checkout")
	b.fails("has no variable", "env", "unset", "REGION", "--session", "checkout")
	b.fails("either --session or --project", "env", "--session", "checkout", "--project", "acme")
	b.fails("name the --session or the --project", "env", "list")
}

func TestStartingWorkingWithAndEndingSessions(t *testing.T) {
	b := newBarad(t)
	// From the project: its agent and repositories.
	b.ok("sessions", "new", "Add", "a", "queue", "--project", "acme", "--env", "MODE=test", "--secret-env", "TOKEN=x")
	s := b.f.List[len(b.f.List)-1]
	if s.S.Model != "claude-opus-5" || s.S.ReasoningEffort != "high" || !slices.Equal(s.Repos, []string{"acme/web"}) || s.S.ProjectID != "proj_acme" {
		t.Fatalf("started %+v with %v", s.S, s.Repos)
	}
	if env, _ := json.Marshal(s.Created["environment"]); string(env) != `[{"name":"MODE","secret":false,"value":"test"},{"name":"TOKEN","secret":true,"value":"x"}]` {
		t.Fatalf("environment %s", env)
	}
	if n := len(s.Items); n == 0 {
		t.Fatal("the task was not sent")
	}

	// Named outright, at a branch, with custom v2 harness + fast mode.
	out := b.ok("sessions", "new", "--agent", "codex", "--fast", "--repo", "acme/api@release", "--repo", "acme/infra", "--json")
	var started wire.Session
	if err := json.Unmarshal([]byte(out), &started); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, out)
	}
	s = b.f.List[len(b.f.List)-1]
	repos, _ := s.Created["repositories"].([]any)
	if started.Agent != "codex" || started.Model != "gpt-5.5" || !started.FastMode || started.Size != "l" || len(repos) != 2 || repos[0].(map[string]any)["requested_ref"] != "release" {
		t.Fatalf("started %+v from %+v", started, s.Created)
	}
	// Non-interactive `barad shell SESSION -- CMD...` passes flags through `--`.
	contains(t, b.ok("shell", "checkout", "--", "uname", "-a"), "fake-cmd-output")
}

func TestSendWaitStdinAndAttachments(t *testing.T) {
	b := newBarad(t)
	out := b.ok("send", "checkout", "Add", "a", "regression", "test", "--wait")
	contains(t, out, "Agent", "Done. I made the change and ran the tests")
	if strings.Contains(out, "The test was flaky") {
		t.Fatalf("--wait printed more than the new reply:\n%s", out)
	}
	if _, err := b.run("What changed?\n", "send", "checkout"); err != nil {
		t.Fatal(err)
	}
	if s := b.f.Find("ses_checkout"); !strings.Contains(string(s.Items[len(s.Items)-1].Payload), "Done.") {
		t.Fatal("the piped message was not answered")
	}
	note := filepath.Join(t.TempDir(), "notes.md")
	_ = os.WriteFile(note, []byte("# Notes\n"), 0o600)
	b.ok("send", "checkout", "Read this", "--file", note)
	b.fails("neither an image", "send", "checkout", "x", "--file", os.Args[0])
}

func TestFilesInAWorkspace(t *testing.T) {
	b := newBarad(t)
	contains(t, b.ok("files", "checkout"), "notes.txt", "18", "web/")
	contains(t, b.ok("files", "checkout", "/workspace/web"), "README.md", "checkout/")
	contains(t, b.ok("files", "cat", "checkout", "web/README.md"), "The storefront.")
	b.fails("no such file", "files", "cat", "checkout", "nope.txt")

	here := t.TempDir()
	contains(t, b.ok("files", "get", "checkout", "notes.txt", "web/README.md", "--to", here), "notes.txt", "README.md")
	if data, _ := os.ReadFile(filepath.Join(here, "README.md")); string(data) != "# Web\n\nThe storefront.\n" {
		t.Fatalf("got %q", data)
	}

	plan := filepath.Join(here, "plan.md")
	_ = os.WriteFile(plan, []byte("ship it\n"), 0o600)
	contains(t, b.ok("files", "put", "checkout", plan, "--to", "web"), "Put 1 file in /workspace/web")
	contains(t, b.ok("files", "cat", "checkout", "web/plan.md"), "ship it")
	b.fails("exists", "files", "put", "checkout", plan, "--to", "web")
	b.ok("files", "put", "checkout", plan, "--to", "web", "--overwrite")
}

type failOnceWriter struct {
	failed bool
	writes []string
}

func (w *failOnceWriter) Write(p []byte) (int, error) {
	w.writes = append(w.writes, string(p))
	if !w.failed {
		w.failed = true
		return 0, io.ErrClosedPipe
	}
	return len(p), nil
}

func TestSanitizingWriterPromptFlushAndErrorReset(t *testing.T) {
	// Prompt containing an escape sequence flushes explicitly via c.flush() before stdin read.
	var dst bytes.Buffer
	sw := &sanitizingWriter{dst: &dst}
	c := &call{out: sw}
	_, _ = sw.Write([]byte("Delete \x1b[31mfoo\x1b[0m? [y/N] "))
	if dst.Len() != 0 {
		t.Fatalf("expected buffered escape-containing prompt before flush, got %q", dst.String())
	}
	c.flush()
	if got := dst.String(); got != "Delete foo? [y/N] " {
		t.Fatalf("flushed prompt = %q, want %q", got, "Delete foo? [y/N] ")
	}

	// Write error clears w.buf so deferred Flush does not double-write the failed chunk.
	fw := &failOnceWriter{}
	sw2 := &sanitizingWriter{dst: fw}
	if _, err := sw2.Write([]byte("hello\n")); err == nil {
		t.Fatal("expected Write error")
	}
	if err := sw2.Flush(); err != nil {
		t.Fatalf("Flush after Write error = %v", err)
	}
	if len(fw.writes) != 1 {
		t.Fatalf("Flush double-wrote failed chunk: %v", fw.writes)
	}
}
