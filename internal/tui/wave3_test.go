package tui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNoOverlayTitleStringDispatch(t *testing.T) {
	matches, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	forbidden := []string{
		`ov.title ==`,
		`lo.title ==`,
		`HasPrefix(ov.title`,
		`HasPrefix(lo.title`,
	}
	for _, path := range matches {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		src := string(raw)
		for _, tok := range forbidden {
			if strings.Contains(src, tok) {
				t.Errorf("%s dispatches on overlay title string (%q); use typed overlayKind instead", path, tok)
			}
		}
	}
}

func TestScrollbackCoalescesBurstsWhileShrinking(t *testing.T) {
	sb := newScrollbackState()
	sb.recordView(4, 3)

	cmd1 := sb.queuePrint([]string{"line 1"})
	if cmd1 == nil || sb.phase != sbShrinking {
		t.Fatalf("expected initial shrink cmd, phase=%v cmd=%v", sb.phase, cmd1 != nil)
	}
	gen1 := sb.gen

	// A second burst while shrinking must coalesce into sb.pending without
	// bumping gen or starving the in-flight flushPendingMsg timer.
	cmd2 := sb.queuePrint([]string{"line 2"})
	if cmd2 != nil {
		t.Fatal("expected second queuePrint during sbShrinking to coalesce without re-arming timer")
	}
	if sb.gen != gen1 {
		t.Fatalf("gen bumped during coalesced burst: got %d, want %d", sb.gen, gen1)
	}
	if len(sb.pending) != 2 || sb.pending[0] != "line 1" || sb.pending[1] != "line 2" {
		t.Fatalf("unexpected pending lines: %#v", sb.pending)
	}

	shouldFlush, drainCmd := sb.onFlushPending(flushPendingMsg{gen: gen1}, false)
	if !shouldFlush || drainCmd == nil || sb.phase != sbReady || len(sb.pending) != 0 {
		t.Fatalf("expected drain on original gen=%d, shouldFlush=%v phase=%v pending=%d", gen1, shouldFlush, sb.phase, len(sb.pending))
	}
}
