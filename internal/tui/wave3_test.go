package tui

import "testing"

func TestScrollbackCoalescesBurstsWhileShrinking(t *testing.T) {
	a, _ := setupApp(t, Options{SessionQuery: "ses_checkout"})
	a.sb.recordView(4)

	cmd1 := a.printScrollbackLines([]string{"line 1"})
	if cmd1 == nil || a.sb.phase != sbShrinking {
		t.Fatalf("expected initial shrink cmd, phase=%v cmd=%v", a.sb.phase, cmd1 != nil)
	}
	gen1 := a.sb.gen

	// A second burst while shrinking must coalesce into sb.adHoc without
	// bumping gen or starving the in-flight sbSettleMsg timer.
	cmd2 := a.printScrollbackLines([]string{"line 2"})
	if cmd2 != nil {
		t.Fatal("expected second print during sbShrinking to coalesce without re-arming timer")
	}
	if a.sb.gen != gen1 {
		t.Fatalf("gen bumped during coalesced burst: got %d, want %d", a.sb.gen, gen1)
	}
	if len(a.sb.adHoc) != 2 || a.sb.adHoc[0] != "line 1" || a.sb.adHoc[1] != "line 2" {
		t.Fatalf("unexpected adHoc lines: %#v", a.sb.adHoc)
	}

	_, drainCmd := a.Update(sbSettleMsg{gen: gen1})
	if drainCmd == nil || a.sb.phase != sbReady || len(a.sb.adHoc) != 0 {
		t.Fatalf("expected drain on original gen=%d, cmd=%v phase=%v adHoc=%d", gen1, drainCmd != nil, a.sb.phase, len(a.sb.adHoc))
	}
}
