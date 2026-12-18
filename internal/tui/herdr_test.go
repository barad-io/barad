package tui

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/barad-io/barad/wire"
)

func TestHerdrReporterLifecycleAndResumeArgs(t *testing.T) {
	var mu sync.Mutex
	var calls [][]string
	gotCall := make(chan struct{}, 16)

	r := newHerdrReporterWithRunner(true, "w1:p1", "w1:t1", func(_ context.Context, args ...string) error {
		mu.Lock()
		calls = append(calls, slices.Clone(args))
		mu.Unlock()
		select {
		case gotCall <- struct{}{}:
		default:
		}
		return nil
	})

	waitCalls := func(want int) {
		t.Helper()
		deadline := time.After(2 * time.Second)
		for {
			mu.Lock()
			n := len(calls)
			mu.Unlock()
			if n >= want {
				return
			}
			select {
			case <-gotCall:
			case <-deadline:
				mu.Lock()
				defer mu.Unlock()
				t.Fatalf("timed out waiting for %d calls, got %d: %v", want, len(calls), calls)
			}
		}
	}

	st := statusTracker{}
	conv := newConversation(wire.Session{
		SessionID:      "session-abc123",
		Name:           "Fix auth",
		ProjectID:      "proj-core",
		RuntimeVersion: 2,
		Agent:          "codex",
		CurrentTurnID:  "turn-1",
	})

	r.sync(conv, st.compute(conv))
	waitCalls(3) // report-agent + report-metadata + tab rename

	// Duplicate sync is a no-op.
	r.sync(conv, st.compute(conv))
	time.Sleep(30 * time.Millisecond)

	// Transition to auth blocked updates report-agent only (metadata & tab title unchanged).
	authed := false
	conv.session.CurrentTurnID = ""
	conv.session.AgentAuthenticated = &authed
	r.sync(conv, st.compute(conv))
	waitCalls(4)

	// Close synchronously releases agent and clears metadata tokens.
	r.close()

	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 6 {
		t.Fatalf("expected 6 herdr CLI calls, got %d: %v", len(calls), calls)
	}
	c0 := strings.Join(calls[0], " ")
	for _, want := range []string{
		"pane report-agent w1:p1",
		"--source barad",
		"--agent barad (codex)",
		"--state working",
		"--agent-session-id session-abc123",
		"-- barad --single session-abc123",
	} {
		if !strings.Contains(c0, want) {
			t.Fatalf("call[0] = %q, missing %q", c0, want)
		}
	}
	c1 := strings.Join(calls[1], " ")
	if !strings.Contains(c1, "pane report-metadata w1:p1") || !strings.Contains(c1, "barad_session_id=session-abc123") || !strings.Contains(c1, "barad_project_id=proj-core") {
		t.Fatalf("unexpected metadata call: %q", c1)
	}
	if strings.Join(calls[2], " ") != "tab rename w1:t1 Fix auth" {
		t.Fatalf("unexpected tab rename call: %v", calls[2])
	}
	c3 := strings.Join(calls[3], " ")
	if !strings.Contains(c3, "--state blocked") || !strings.Contains(c3, "Sign-in required") {
		t.Fatalf("unexpected blocked call: %q", c3)
	}
	c4 := strings.Join(calls[4], " ")
	if !strings.Contains(c4, "pane release-agent w1:p1") || !strings.Contains(c4, "--source barad") {
		t.Fatalf("unexpected release call: %q", c4)
	}
	c5 := strings.Join(calls[5], " ")
	if !strings.Contains(c5, "--clear-token barad_session_id") || !strings.Contains(c5, "--clear-token barad_project_id") {
		t.Fatalf("unexpected metadata clear call: %q", c5)
	}
}
