package tui

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/barad-io/barad/internal/prefs"
	"github.com/barad-io/barad/wire"
)

// ---------------------------------------------------------------- conversation-first rendering

// renderExchange renders one exchange full-width with zero permanent chrome,
// ready to print cleanly into the terminal's primary buffer or render live.
func renderExchange(c *conversation, ex exchange, w int, work prefs.Work, frame int, now time.Time, cancelOn string) []string {
	w = max(w, 28)
	var lines []Line

	// User prompt: crisp left-aligned coding-agent prompt line (`❯ ...`).
	if u := ex.user; u != nil {
		promptText := strings.TrimSpace(u.text)
		if promptText != "" {
			wrapped := Wrap(linkify(promptText, SText.Bold(true)), max(12, w-2))
			for i, wl := range wrapped {
				prefix := S("  ", SText)
				if i == 0 {
					prefix = S("❯ ", SAccent.Bold(true))
				}
				lines = append(lines, append(Line{prefix}, wl...))
			}
		}
		if len(u.media) > 0 {
			var chips Line
			chips = append(chips, S("  ", SText))
			for i, m := range u.media {
				if i > 0 {
					chips = append(chips, S("  ", SText))
				}
				chips = append(chips, S(attachMark(m.MediaType)+m.Filename, SMuted))
			}
			lines = append(lines, chips)
		}
		if len(ex.parts) > 0 {
			lines = append(lines, Line{})
		}
	}

	lastRun := map[string]int{}
	for i, p := range ex.parts {
		if p.kind == partRun {
			lastRun[p.turnID] = i
		}
	}

	for i, p := range ex.parts {
		switch p.kind {
		case partRun:
			lines = append(lines, renderRun(c, p, lastRun[p.turnID] == i, w, work, frame, now)...)
		case partText:
			md := Markdown(p.text, w)
			if p.live && len(md) > 0 {
				md[len(md)-1] = append(md[len(md)-1], S("▍", SAccent))
			}
			if len(lines) > 0 && len(lines[len(lines)-1]) > 0 {
				lines = append(lines, Line{})
			}
			lines = append(lines, md...)
		case partCompaction:
			lines = append(lines, Line{}, Line{S("── ", Fg(BorderDefault)), S(strings.ToLower(p.text), SFaint), S(" ──", Fg(BorderDefault))})
		case partFailure:
			msg := "The turn failed."
			if p.turn != nil && p.turn.Failure != nil {
				msg = p.turn.Failure.Message
				if p.turn.Failure.Code != "" {
					msg += " (" + p.turn.Failure.Code + ")"
				}
			}
			lines = append(lines, Line{}, Line{S("✕ ", SDanger.Bold(true)), S("Error", SDanger.Bold(true))})
			lines = append(lines, ruled(Wrap([]Seg{S(msg, SSec)}, max(12, w-2)), Danger)...)
		case partEnd:
			if p.turn != nil {
				lines = append(lines, Line{}, renderTurnEnd(*p.turn, w, now))
			}
		}
	}

	// Retry notice + active working spinner.
	if c.retryNotice != "" && c.retryTurnID == c.session.CurrentTurnID && ex.moving {
		lines = append(lines, Line{S("↻ ", SWarn.Bold(true)), S(c.retryNotice, SWarn)})
	}
	for _, p := range ex.parts {
		if p.working {
			if len(lines) > 0 && len(lines[len(lines)-1]) > 0 {
				lines = append(lines, Line{})
			}
			lines = append(lines, renderWorkingLine(c, ex, p, frame, now, cancelOn))
		}
	}

	out := make([]string, len(lines))
	for i, l := range lines {
		out[i] = l.Paint(nil, 0)
	}
	return out
}

func renderRun(c *conversation, p part, last bool, w int, work prefs.Work, frame int, now time.Time) []Line {
	t, hasTurn := c.turns[p.turnID]
	working := p.working
	var start, end time.Time
	calls := 0
	for _, s := range p.steps {
		if s.call != nil {
			if start.IsZero() {
				start = s.call.CreatedAt
			}
			end = s.call.CreatedAt
		}
		if s.result != nil {
			end = s.result.CreatedAt
		}
		if s.kind != "reasoning" {
			calls++
		}
	}
	if hasTurn && (start.IsZero() || working) {
		start = t.CreatedAt
	}
	took := time.Duration(0)
	if !start.IsZero() {
		if working {
			took = now.Sub(start)
		} else {
			took = end.Sub(start)
		}
		took = max(0, took).Truncate(time.Second)
	}

	var out []Line
	// In compact (default) mode on finished turns, always fold the work run into
	// a single informative summary line (still surfacing any failed step so errors
	// are never hidden, and fully expandable via Ctrl+T or /tools).
	if !working && work == prefs.WorkFolded {
		summary := summarizeSteps(p.steps)
		var label string
		switch {
		case calls == 0:
			label = fmt.Sprintf("▸ thought · %s", dur(took))
		case last && hasTurn && t.Status == wire.TurnStatusFailed:
			label = fmt.Sprintf("▸ stopped after %s · %d %s (%s)", dur(took), calls, plural(calls, "step", "steps"), summary)
		default:
			label = fmt.Sprintf("▸ %d %s: %s · %s (Ctrl+T expand)", calls, plural(calls, "step", "steps"), summary, dur(took))
		}
		out = append(out, Line{S(ansi.Truncate(label, w, "…"), SFaint)})
		for _, s := range p.steps {
			if s.kind != "reasoning" && s.result != nil && readResult(s.result).failure(s.kind) != "" {
				out = append(out, renderStep(s, false, w, prefs.WorkShown, frame)...)
			}
		}
		return out
	}

	// During an active turn in compact (default) mode, keep progress clean and
	// scannable: collapse completed steps into a single summary line, show any
	// failed steps, and display live in-flight tools (or current thought snippet).
	if working && work == prefs.WorkFolded {
		var completed, active, failed []*step
		var latestThought *step
		for _, s := range p.steps {
			if s.kind == "reasoning" {
				if strings.TrimSpace(s.think) != "" {
					latestThought = s
				}
				continue
			}
			if s.result == nil {
				active = append(active, s)
			} else {
				completed = append(completed, s)
				if readResult(s.result).failure(s.kind) != "" {
					failed = append(failed, s)
				}
			}
		}
		if len(completed) > 0 {
			lbl := fmt.Sprintf("  ▸ %d %s: %s  (Ctrl+T expand)", len(completed), plural(len(completed), "step", "steps"), summarizeSteps(completed))
			out = append(out, Line{S(ansi.Truncate(lbl, w, "…"), SFaint)})
		}
		if len(failed) > 2 {
			failed = failed[len(failed)-2:]
		}
		for _, s := range failed {
			out = append(out, renderStep(s, false, w, prefs.WorkFolded, frame)...)
		}
		if len(active) == 1 {
			out = append(out, renderStep(active[0], true, w, prefs.WorkFolded, frame)...)
		} else if len(active) > 1 {
			out = append(out, renderActiveToolSummary(active, w, frame))
		} else if latestThought != nil {
			out = append(out, renderStep(latestThought, false, w, prefs.WorkFolded, frame)...)
		}
		return out
	}

	steps := p.steps
	for _, s := range steps {
		running := working && s.result == nil && s.kind != "reasoning"
		out = append(out, renderStep(s, running, w, work, frame)...)
	}
	return out
}

// renderActiveToolSummary collapses multiple parallel in-flight tool calls into
// a single line so live viewport height stays rock-steady during parallel bursts.
func renderActiveToolSummary(active []*step, w, frame int) Line {
	cur := active[len(active)-1]
	totalSubSteps := 0
	for _, s := range active {
		totalSubSteps += s.subStepCount
		if !s.subLastAt.IsZero() && s.subLastAt.After(cur.subLastAt) {
			cur = s
		}
	}
	dot := S(Spinner[frame%len(Spinner)]+" ", SAgent.Bold(true))
	kindName := cur.kind
	target := strings.TrimSpace(toolSummary(cur))
	if nl := strings.IndexByte(target, '\n'); nl >= 0 {
		target = target[:nl] + " …"
	}
	if latest := latestSubagentStep(cur.subSteps); latest != nil {
		if hl := subagentStepHeadline(latest); hl != "" {
			if target != "" {
				target = target + " · " + hl
			} else {
				target = hl
			}
		}
	}
	if len(kindName) > 18 {
		kindName = ansi.Truncate(kindName, 18, "…")
	}
	var meta Line
	if totalSubSteps > 0 {
		meta = append(meta, S(fmt.Sprintf("%d %s · ", totalSubSteps, plural(totalSubSteps, "step", "steps")), SFaint))
	}
	meta = append(meta, S(fmt.Sprintf("+%d more running", len(active)-1), SAgent))
	left := Line{dot, S(kindName, SSec.Bold(true))}
	if target != "" {
		avail := max(8, w-left.Width()-meta.Width()-3)
		left = append(left, S(" "+ansi.Truncate(target, avail, "…"), SMuted))
	}
	return spread(left, meta, w)
}

func latestSubagentStep(steps []subagentStep) *subagentStep {
	if len(steps) == 0 {
		return nil
	}
	for i := len(steps) - 1; i >= 0; i-- {
		if steps[i].Status == "running" {
			return &steps[i]
		}
	}
	return &steps[len(steps)-1]
}

func subagentStepBadge(st subagentStep) string {
	switch st.Kind {
	case "tool":
		if st.Tool != "" {
			return strings.ReplaceAll(st.Tool, "_", " ")
		}
		return "tool"
	case "text":
		return "note"
	case "error":
		return "error"
	case "status":
		if st.Tool != "" {
			return strings.ReplaceAll(st.Tool, "_", " ")
		}
		return "status"
	default:
		if st.Kind != "" {
			return st.Kind
		}
		return "step"
	}
}

func subagentStepSummary(st subagentStep) string {
	if st.Summary != "" && st.Error != "" && st.Error != st.Summary {
		return st.Summary + " — " + st.Error
	}
	if st.Summary != "" {
		return st.Summary
	}
	return st.Error
}

func subagentStepHeadline(st *subagentStep) string {
	if st == nil {
		return ""
	}
	badge := subagentStepBadge(*st)
	text := subagentStepSummary(*st)
	if text == "" {
		return badge
	}
	if st.Kind == "text" {
		return text
	}
	return badge + ": " + text
}

func renderSubagentStepLine(st subagentStep, parentRunning bool, bodyW, frame int) Line {
	running := parentRunning && st.Status == "running"
	failed := st.Status == "failed" || st.Kind == "error"
	dot := S("● ", SOk)
	switch {
	case running:
		dot = S(Spinner[frame%len(Spinner)]+" ", SAgent)
	case failed:
		dot = S("✕ ", SDanger)
	case st.Kind == "text", st.Kind == "status":
		dot = S("· ", SFaint)
	}
	badge := subagentStepBadge(st)
	badgeStyle := SFaint.Bold(true)
	if running {
		badgeStyle = SAgent.Bold(true)
	} else if failed {
		badgeStyle = SDanger.Bold(true)
	}
	var right Line
	if running {
		right = Line{S("running", SAgent)}
	} else if !st.StartedAt.IsZero() && !st.EndedAt.IsZero() && !st.EndedAt.Before(st.StartedAt) {
		d := st.EndedAt.Sub(st.StartedAt)
		if d > 0 || st.Kind == "tool" {
			right = Line{S(dur(d), SFaint)}
		}
	}
	left := Line{dot, S(badge, badgeStyle)}
	text := subagentStepSummary(st)
	if text != "" {
		avail := max(8, bodyW-left.Width()-right.Width()-2)
		textStyle := SMuted
		if st.Kind == "text" {
			textStyle = SFaint.Italic(true)
		} else if failed {
			textStyle = SDanger
		}
		left = append(left, S(" "+ansi.Truncate(strings.ReplaceAll(text, "\t", "  "), avail, "…"), textStyle))
	}
	if len(right) == 0 {
		return left
	}
	return spread(left, right, bodyW)
}

func renderStep(s *step, running bool, w int, work prefs.Work, frame int) []Line {
	if s.kind == "reasoning" {
		txt := strings.TrimSpace(s.think)
		if txt == "" {
			return nil
		}
		if work == prefs.WorkFolded {
			first, _, more := strings.Cut(txt, "\n")
			if more {
				first += " …"
			}
			return []Line{{S("  💭 ", SFaint), S(ansi.Truncate(first, max(10, w-5), "…"), SFaint.Italic(true))}}
		}
		wrapped := Wrap([]Seg{S(txt, SFaint.Italic(true))}, max(12, w-4))
		if work == prefs.WorkShown && len(wrapped) > 4 {
			wrapped = append(wrapped[:4], Line{S("…", SFaint)})
		}
		out := make([]Line, 0, len(wrapped))
		for i, wl := range wrapped {
			lead := S("    ", SFaint)
			if i == 0 {
				lead = S("  💭 ", SFaint)
			}
			out = append(out, append(Line{lead}, wl...))
		}
		return out
	}

	r := readResult(s.result)
	failure := ""
	if s.result != nil {
		failure = r.failure(s.kind)
	}
	dot := S("● ", SFaint)
	if running {
		dot = S(Spinner[frame%len(Spinner)]+" ", SAgent.Bold(true))
	} else if failure != "" {
		dot = S("✕ ", SDanger)
	} else if s.result != nil && !r.cancelled {
		dot = S("● ", SOk)
	}

	kindName := s.kind
	target := strings.TrimSpace(toolSummary(s))
	if nl := strings.IndexByte(target, '\n'); nl >= 0 {
		target = target[:nl] + " …"
	}
	// ACP harnesses (grok/agy) sometimes put the full command/path inside the
	// tool name (e.g. "execute `sleep 12`"). Normalize so we never duplicate it.
	if len(kindName) > 18 {
		if verb, rest, ok := strings.Cut(kindName, " "); ok && len(verb) <= 16 {
			rest = strings.Trim(strings.TrimSpace(rest), "`")
			kindName = verb
			if target == "" {
				target = rest
			}
		} else {
			kindName = ansi.Truncate(kindName, 18, "…")
		}
	} else if target != "" && strings.Contains(strings.ToLower(kindName), strings.ToLower(target)) {
		target = ""
	}

	var meta Line
	if s.subStepCount > 0 {
		meta = append(meta, S(fmt.Sprintf("%d %s · ", s.subStepCount, plural(s.subStepCount, "step", "steps")), SFaint))
	}
	if s.call != nil && s.result != nil {
		d := s.result.CreatedAt.Sub(s.call.CreatedAt).Truncate(100 * time.Millisecond)
		if d > 0 {
			meta = append(meta, S(dur(d)+" ", SFaint))
		}
	}
	switch {
	case running:
		meta = append(meta, S("running", SAgent))
	case r.cancelled:
		meta = append(meta, S("stopped", SFaint))
	case failure != "":
		meta = append(meta, S("failed", SDanger))
	case s.kind == "edit":
		add, del := editCounts(s.args)
		if add > 0 || del > 0 {
			meta = append(meta, S(fmt.Sprintf("+%d", add), SOk), S(" ", SFaint), S(fmt.Sprintf("−%d", del), SDanger))
		} else {
			meta = append(meta, S("✓", SOk))
		}
	case s.screenshot():
		meta = append(meta, S("screenshot (/open)", SAgent))
	case s.result != nil:
		meta = append(meta, S("✓", SOk))
	}

	leftPrefix := Line{dot, S(kindName, SSec.Bold(true))}
	if target != "" {
		avail := max(8, w-leftPrefix.Width()-meta.Width()-3)
		leftPrefix = append(leftPrefix, S(" "+ansi.Truncate(target, avail, "…"), SMuted))
	}
	out := []Line{spread(leftPrefix, meta, w)}

	bodyW := max(12, w-4)
	clip := func(o string) string { return ansi.Truncate(strings.ReplaceAll(o, "\t", "  "), bodyW, "…") }
	under := func(ls ...Line) {
		for _, l := range ls {
			out = append(out, append(Line{S("  ▏ ", Fg(BorderSubtle))}, l...))
		}
	}

	if len(s.subSteps) > 0 {
		switch {
		case work == prefs.WorkFolded && running:
			if latest := latestSubagentStep(s.subSteps); latest != nil {
				under(renderSubagentStepLine(*latest, true, bodyW, frame))
			}
		case work != prefs.WorkFolded:
			steps := s.subSteps
			skipped := s.subOmitted
			if work == prefs.WorkShown && len(steps) > 8 {
				skipped += len(steps) - 8
				steps = steps[len(steps)-8:]
			}
			if skipped > 0 {
				under(Line{S(fmt.Sprintf("… %d earlier %s", skipped, plural(skipped, "step", "steps")), SFaint)})
			}
			for _, st := range steps {
				under(renderSubagentStepLine(st, running, bodyW, frame))
			}
		}
	}

	if (work == prefs.WorkFolded && !running) || s.result == nil || r.cancelled {
		return out
	}

	text := strings.TrimRight(r.output(), "\n")
	if failure != "" && text == "" {
		under(Wrap([]Seg{S(failure, SDanger)}, bodyW)...)
		return out
	}

	switch {
	case s.kind == "edit":
		diffLines := renderEditDiff(s.args, bodyW, work == prefs.WorkFull)
		under(diffLines...)
		return out
	case s.kind == "file_change":
		patch := text
		if patch == "" && len(s.arrayArgs) > 0 {
			var diffs []string
			for _, item := range s.arrayArgs {
				if m, ok := item.(map[string]any); ok {
					if d, _ := m["diff"].(string); strings.TrimSpace(d) != "" {
						diffs = append(diffs, strings.TrimRight(d, "\n"))
					}
				}
			}
			patch = strings.Join(diffs, "\n\n")
		}
		if patch != "" {
			under(renderPatchLines(patch, bodyW, work == prefs.WorkFull)...)
		}
		return out
	case s.kind == "write" && work == prefs.WorkFull:
		content, _ := s.args["content"].(string)
		if content == "" {
			content, _ = s.args["Content"].(string)
		}
		if content != "" {
			under(codeLines(content, filepath.Ext(target), bodyW)...)
		}
		return out
	case (s.kind == "read" || s.kind == "fs_read") && text != "" && failure == "":
		if work == prefs.WorkFull {
			under(codeLines(text, filepath.Ext(target), bodyW)...)
		} else {
			under(Line{S(fmt.Sprintf("%d lines", strings.Count(text, "\n")+1), SFaint)})
		}
		return out
	case (s.kind == "web_search" || s.kind == "websearch" || s.kind == "search_web") && text == "" && failure == "":
		if detail := webSearchDetail(s, r.value); detail != "" {
			for _, line := range strings.Split(detail, "\n") {
				under(Line{S(clip(line), SFaint)})
			}
		}
		return out
	}

	if text == "" {
		return out
	}
	output := strings.Split(text, "\n")
	if work == prefs.WorkFull {
		const limit = 200
		for i, o := range output {
			if i == limit {
				under(Line{S(fmt.Sprintf("… %d more lines", len(output)-limit), SFaint)})
				break
			}
			st := SFaint
			if strings.Contains(o, "FAIL") || strings.Contains(o, "panic:") || strings.Contains(o, "Error") {
				st = SDanger
			}
			under(Line{S(clip(o), st)})
		}
		return out
	}
	last := telling(output)
	if last != "" {
		l := Line{S(ansi.Truncate(strings.ReplaceAll(last, "\t", "  "), max(8, bodyW-12), "…"), SFaint)}
		if more := len(output) - 1; more > 0 {
			l = append(l, S(fmt.Sprintf("  +%d lines", more), SFaint))
		}
		under(l)
	}
	return out
}

func renderEditDiff(args map[string]any, w int, full bool) []Line {
	var out []Line
	maxLines := 12
	if full {
		maxLines = 200
	}
	addLine := func(prefix, text string, st lipgloss.Style) bool {
		if len(out) >= maxLines {
			return false
		}
		out = append(out, Line{S(ansi.Truncate(prefix+" "+strings.ReplaceAll(text, "\t", "  "), w, "…"), st)})
		return true
	}
	emitPair := func(oldText, newText string) {
		if oldText != "" {
			for _, l := range strings.Split(strings.TrimSuffix(oldText, "\n"), "\n") {
				if !addLine("-", l, SDanger) {
					return
				}
			}
		}
		if newText != "" {
			for _, l := range strings.Split(strings.TrimSuffix(newText, "\n"), "\n") {
				if !addLine("+", l, SOk) {
					return
				}
			}
		}
	}
	if edits, ok := args["edits"].([]any); ok {
		for _, e := range edits {
			m, _ := e.(map[string]any)
			oldT, _ := m["old_text"].(string)
			newT, _ := m["new_text"].(string)
			emitPair(oldT, newT)
		}
	} else {
		oldT, _ := args["old_string"].(string)
		if oldT == "" {
			oldT, _ = args["old_text"].(string)
		}
		if oldT == "" {
			oldT, _ = args["Target"].(string)
		}
		newT, _ := args["new_string"].(string)
		if newT == "" {
			newT, _ = args["new_text"].(string)
		}
		if newT == "" {
			newT, _ = args["Replacement"].(string)
		}
		emitPair(oldT, newT)
	}
	return out
}

func renderPatchLines(text string, w int, full bool) []Line {
	lines := strings.Split(text, "\n")
	limit := 12
	if full {
		limit = 200
	}
	var out []Line
	for i, l := range lines {
		if i == limit {
			out = append(out, Line{S(fmt.Sprintf("… %d more lines", len(lines)-limit), SFaint)})
			break
		}
		st := SFaint
		switch {
		case strings.HasPrefix(l, "+") && !strings.HasPrefix(l, "+++"):
			st = SOk
		case strings.HasPrefix(l, "-") && !strings.HasPrefix(l, "---"):
			st = SDanger
		case strings.HasPrefix(l, "@@"):
			st = SAgent
		}
		out = append(out, Line{S(ansi.Truncate(strings.ReplaceAll(l, "\t", "  "), w, "…"), st)})
	}
	return out
}

func renderWorkingLine(c *conversation, ex exchange, p part, frame int, now time.Time, cancelOn string) Line {
	t, hasTurn := c.turns[p.turnID]
	var activeTools []*step
	var writing bool
	for _, ep := range ex.parts {
		if ep.turnID != p.turnID {
			continue
		}
		if ep.kind == partText && ep.live {
			writing = true
		}
		if ep.kind == partRun {
			for _, s := range ep.steps {
				if s.kind != "reasoning" && s.result == nil {
					activeTools = append(activeTools, s)
				}
			}
		}
	}
	word := "Thinking"
	if hasTurn && t.Origin == wire.TurnOriginAutonomous {
		word = "Working in background"
	}
	switch {
	case cancelOn == p.turnID || (hasTurn && t.CancelRequested):
		word = "Stopping"
	case c.session.MachineStatus == wire.MachineStatusHydrating:
		word = "Waking workspace"
	case hasTurn && t.Status == wire.TurnStatusCompacting:
		word = "Compacting context"
	case len(activeTools) == 1:
		if activeTools[0].subStepCount > 0 {
			word = fmt.Sprintf("Running %s (%d %s)", activeTools[0].kind, activeTools[0].subStepCount, plural(activeTools[0].subStepCount, "step", "steps"))
		} else {
			word = "Running " + activeTools[0].kind
		}
	case len(activeTools) > 1:
		subTotal := 0
		for _, at := range activeTools {
			subTotal += at.subStepCount
		}
		if subTotal > 0 {
			word = fmt.Sprintf("Running %d tools (%d subagent %s)", len(activeTools), subTotal, plural(subTotal, "step", "steps"))
		} else {
			word = fmt.Sprintf("Running %d tools", len(activeTools))
		}
	case writing:
		word = "Writing response"
	}
	l := Line{S(Spinner[frame%len(Spinner)]+" ", SAccent.Bold(true)), S(word, SText.Bold(true))}
	if hasTurn && !t.CreatedAt.IsZero() {
		l = append(l, S(" · "+dur(max(0, now.Sub(t.CreatedAt)).Truncate(time.Second)), SMuted))
	}
	l = append(l, S(" · Esc to stop", SFaint))
	return l
}

func renderTurnEnd(t wire.Turn, w int, now time.Time) Line {
	var l Line
	bg := ""
	if t.Origin == wire.TurnOriginAutonomous {
		bg = " (background)"
	}
	switch t.Status {
	case wire.TurnStatusFailed:
		l = Line{S("✕ ", SDanger), S("failed"+bg, SFaint)}
	case wire.TurnStatusCancelled:
		l = Line{S("■ ", SFaint), S("stopped"+bg, SFaint)}
	default:
		l = Line{S("✓ ", SFaint), S("done"+bg, SFaint)}
	}
	if !t.CompletedAt.IsZero() {
		l = append(l, S(" · "+clock(t.CompletedAt, now), SFaint))
		if !t.CreatedAt.IsZero() && t.CompletedAt.After(t.CreatedAt) {
			l = append(l, S(" · "+dur(t.CompletedAt.Sub(t.CreatedAt).Truncate(time.Second)), SFaint))
		}
	}
	rem := max(0, w-l.Width()-1)
	if rem > 0 {
		l = append(l, S(" "+strings.Repeat("─", rem), Fg(BorderSubtle)))
	}
	return l
}

func shortWorkspacePath(p string) string {
	p = strings.TrimSpace(p)
	if strings.HasPrefix(p, "/workspace/") && len(p) > len("/workspace/") {
		return strings.TrimPrefix(p, "/workspace/")
	}
	return p
}

func numArg(args map[string]any, keys ...string) (int, bool) {
	for _, k := range keys {
		switch v := args[k].(type) {
		case float64:
			if v > 0 {
				return int(v), true
			}
		case int:
			if v > 0 {
				return v, true
			}
		}
	}
	return 0, false
}

func toolSummary(s *step) string {
	str := func(keys ...string) string {
		for _, k := range keys {
			if v, ok := s.args[k].(string); ok && strings.TrimSpace(v) != "" {
				return strings.TrimSpace(v)
			}
		}
		return ""
	}
	switch s.kind {
	case "web_search", "websearch", "search_web":
		return webSearchSummary(s)
	case "webfetch", "fetch":
		return str("url", "Url", "URL", "input")
	case "bash", "shell", "exec", "execute", "run_command":
		return str("description", "toolSummary", "command", "CommandLine", "cmd", "input")
	case "read", "read_file":
		p := shortWorkspacePath(str("file_path", "target_file", "Path", "path", "notebook_path", "input"))
		if p == "" {
			return ""
		}
		if start, ok := numArg(s.args, "StartLine", "start_line", "offset"); ok {
			if end, ok := numArg(s.args, "EndLine", "end_line"); ok && end >= start {
				return fmt.Sprintf("%s:%d–%d", p, start, end)
			}
			if lim, ok := numArg(s.args, "limit"); ok {
				return fmt.Sprintf("%s:%d–%d", p, start, start+lim-1)
			}
			return fmt.Sprintf("%s:%d+", p, start)
		}
		return p
	case "write", "write_file", "edit", "edit_file", "notebookedit":
		return shortWorkspacePath(str("file_path", "target_file", "Path", "path", "notebook_path", "input"))
	case "glob", "grep", "search":
		pat := str("pattern", "Pattern", "query", "Query", "input")
		dir := shortWorkspacePath(str("path", "Path", "Directory", "SearchDirectory", "target_directory"))
		if pat != "" && dir != "" {
			return pat + " in " + dir
		}
		if pat != "" {
			return pat
		}
		return dir
	case "agent", "invoke_subagent":
		return str("Role", "description", "Prompt", "prompt", "input")
	case "skill":
		return str("skill", "name", "input")
	case "fs_list", "fs_read", "publish":
		return shortWorkspacePath(str("path", "Path", "target_directory", "Directory", "input"))
	case "file_change":
		if len(s.arrayArgs) > 0 {
			var files []string
			for _, item := range s.arrayArgs {
				if m, ok := item.(map[string]any); ok {
					p := shortWorkspacePath(fmt.Sprint(m["path"]))
					if m["path"] == nil || p == "" {
						continue
					}
					var k string
					switch kv := m["kind"].(type) {
					case string:
						k = kv
					case map[string]any:
						k, _ = kv["type"].(string)
					}
					if k != "" {
						files = append(files, p+" ("+k+")")
					} else {
						files = append(files, p)
					}
				}
			}
			if len(files) > 0 {
				return strings.Join(files, ", ")
			}
		}
		return shortWorkspacePath(str("path", "Path", "file_path", "input"))
	}
	if v := str("description", "toolSummary", "title", "command", "CommandLine", "file_path", "target_file", "Path", "path", "query", "Query", "pattern", "Pattern", "url", "Url", "name", "Role", "input"); v != "" {
		return shortWorkspacePath(v)
	}
	var keys []string
	for k := range s.args {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if sv, ok := s.args[k].(string); ok {
			sv = strings.TrimSpace(sv)
			if sv != "" && !strings.Contains(sv, "\n") && len(sv) <= 120 {
				return shortWorkspacePath(sv)
			}
		}
	}
	return ""
}

func webSearchFields(s *step) map[string]any {
	merged := map[string]any{}
	if s.result != nil {
		for k, v := range readResult(s.result).value {
			merged[k] = v
		}
	}
	for k, v := range s.args {
		if sv, ok := v.(string); ok && strings.TrimSpace(sv) == "" {
			continue
		}
		if v != nil {
			merged[k] = v
		}
	}
	return merged
}

func webSearchQueries(m map[string]any) []string {
	raw, ok := m["queries"].([]any)
	if !ok {
		return nil
	}
	var out []string
	for _, item := range raw {
		if q, ok := item.(string); ok && strings.TrimSpace(q) != "" {
			out = append(out, strings.TrimSpace(q))
		}
	}
	return out
}

func webSearchSummary(s *step) string {
	m := webSearchFields(s)
	str := func(keys ...string) string {
		for _, k := range keys {
			if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
				return strings.TrimSpace(v)
			}
		}
		return ""
	}
	pat, u := str("pattern", "Pattern"), str("url", "Url", "URL")
	if pat != "" && u != "" {
		return pat + " in " + u
	}
	if u != "" {
		return u
	}
	if q := str("query", "Query", "q", "input"); q != "" {
		return q
	}
	if qs := webSearchQueries(m); len(qs) > 0 {
		return strings.Join(qs, " · ")
	}
	return ""
}

func webSearchDetail(s *step, res map[string]any) string {
	m := webSearchFields(s)
	for k, v := range res {
		if _, exists := m[k]; !exists {
			m[k] = v
		}
	}
	str := func(k string) string {
		v, _ := m[k].(string)
		return strings.TrimSpace(v)
	}
	var lines []string
	if action := str("action"); action != "" {
		lines = append(lines, "action: "+action)
	}
	if q := str("query"); q != "" {
		lines = append(lines, "query: "+q)
	}
	if qs := webSearchQueries(m); len(qs) > 1 {
		lines = append(lines, "queries: "+strings.Join(qs, " · "))
	}
	if u := str("url"); u != "" {
		lines = append(lines, "url: "+u)
	}
	if pat := str("pattern"); pat != "" {
		lines = append(lines, "pattern: "+pat)
	}
	return strings.Join(lines, "\n")
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// summarizeSteps produces a compact human-readable description of a group of
// tool steps (e.g. "read 3 files, edited app.go, ran 2 commands").
func summarizeSteps(steps []*step) string {
	type bucket struct {
		key    string
		count  int
		single string
	}
	order := []string{}
	byKey := map[string]*bucket{}
	add := func(key, single string) {
		b, ok := byKey[key]
		if !ok {
			b = &bucket{key: key, single: single}
			byKey[key] = b
			order = append(order, key)
		}
		b.count++
		if b.count > 1 {
			b.single = ""
		}
	}
	baseOf := func(s *step) string {
		t := toolSummary(s)
		if idx := strings.IndexByte(t, ':'); idx > 0 {
			t = t[:idx]
		}
		if idx := strings.Index(t, " ("); idx > 0 {
			t = t[:idx]
		}
		t = strings.TrimSpace(t)
		if t == "" || strings.Contains(t, ",") {
			return ""
		}
		return filepath.Base(t)
	}
	for _, s := range steps {
		if s.kind == "reasoning" {
			continue
		}
		switch s.kind {
		case "read", "read_file", "fs_read":
			add("read", baseOf(s))
		case "edit", "edit_file", "file_change", "notebookedit":
			add("edit", baseOf(s))
		case "write", "write_file":
			add("write", baseOf(s))
		case "bash", "shell", "exec", "execute", "run_command":
			add("bash", "")
		case "grep", "glob", "search", "fs_list":
			add("search", "")
		case "web_search", "websearch", "search_web":
			add("web", "")
		case "webfetch", "fetch":
			add("fetch", "")
		case "screenshot":
			add("shot", "")
		case "agent", "invoke_subagent":
			add("agent", "")
		default:
			add("other:"+s.kind, "")
		}
	}
	var parts []string
	for _, k := range order {
		b := byKey[k]
		switch k {
		case "read":
			if b.count == 1 && b.single != "" {
				parts = append(parts, "read "+b.single)
			} else {
				parts = append(parts, fmt.Sprintf("read %d %s", b.count, plural(b.count, "file", "files")))
			}
		case "edit":
			if b.count == 1 && b.single != "" {
				parts = append(parts, "edited "+b.single)
			} else {
				parts = append(parts, fmt.Sprintf("edited %d %s", b.count, plural(b.count, "file", "files")))
			}
		case "write":
			if b.count == 1 && b.single != "" {
				parts = append(parts, "wrote "+b.single)
			} else {
				parts = append(parts, fmt.Sprintf("wrote %d %s", b.count, plural(b.count, "file", "files")))
			}
		case "bash":
			parts = append(parts, fmt.Sprintf("ran %d %s", b.count, plural(b.count, "command", "commands")))
		case "search":
			parts = append(parts, fmt.Sprintf("%d %s", b.count, plural(b.count, "search", "searches")))
		case "web":
			parts = append(parts, fmt.Sprintf("%d %s", b.count, plural(b.count, "web search", "web searches")))
		case "fetch":
			parts = append(parts, fmt.Sprintf("fetched %d %s", b.count, plural(b.count, "page", "pages")))
		case "shot":
			parts = append(parts, fmt.Sprintf("%d %s", b.count, plural(b.count, "screenshot", "screenshots")))
		case "agent":
			parts = append(parts, fmt.Sprintf("%d %s", b.count, plural(b.count, "subagent", "subagents")))
		default:
			name := strings.TrimPrefix(k, "other:")
			parts = append(parts, fmt.Sprintf("%d %s", b.count, name))
		}
	}
	if len(parts) > 3 {
		parts = append(parts[:3], fmt.Sprintf("+%d more", len(parts)-3))
	}
	return strings.Join(parts, ", ")
}

func codeLines(content, ext string, w int) []Line {
	lines := strings.Split(content, "\n")
	more := ""
	if len(lines) > 150 {
		more = fmt.Sprintf("… %d more lines", len(lines)-150)
		lines = lines[:150]
	}
	out := CodeBlock(strings.Join(lines, "\n"), strings.TrimPrefix(ext, "."), w)
	if more != "" {
		out = append(out, Line{S(more, SFaint)})
	}
	return out
}

func telling(output []string) string {
	for _, o := range output {
		if strings.Contains(o, "FAIL") || strings.Contains(o, "panic:") {
			return o
		}
	}
	for i := len(output) - 1; i >= 0; i-- {
		if strings.TrimSpace(output[i]) != "" {
			return output[i]
		}
	}
	return ""
}

func editCounts(args map[string]any) (add, del int) {
	countPair := func(oldText, newText string) {
		have := map[string]int{}
		for _, l := range strings.Split(oldText, "\n") {
			if l != "" {
				have[l]++
			}
		}
		for _, l := range strings.Split(newText, "\n") {
			if l == "" {
				continue
			}
			if have[l] > 0 {
				have[l]--
				continue
			}
			add++
		}
		for _, n := range have {
			del += n
		}
	}
	if edits, ok := args["edits"].([]any); ok {
		for _, e := range edits {
			m, _ := e.(map[string]any)
			oldT, _ := m["old_text"].(string)
			newT, _ := m["new_text"].(string)
			countPair(oldT, newT)
		}
		return add, del
	}
	oldT, _ := args["old_string"].(string)
	if oldT == "" {
		oldT, _ = args["old_text"].(string)
	}
	if oldT == "" {
		oldT, _ = args["Target"].(string)
	}
	newT, _ := args["new_string"].(string)
	if newT == "" {
		newT, _ = args["new_text"].(string)
	}
	if newT == "" {
		newT, _ = args["Replacement"].(string)
	}
	countPair(oldT, newT)
	return add, del
}

func dur(d time.Duration) string {
	switch {
	case d < time.Second:
		return fmt.Sprintf("%dms", d.Milliseconds())
	case d < 10*time.Second && d%time.Second != 0:
		return fmt.Sprintf("%.1fs", d.Seconds())
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm %02ds", int(d.Minutes()), int(d.Seconds())%60)
	}
	return fmt.Sprintf("%dh %02dm", int(d.Hours()), int(d.Minutes())%60)
}

func clock(t, now time.Time) string {
	if t.IsZero() {
		return ""
	}
	t = t.Local()
	switch {
	case t.YearDay() == now.YearDay() && t.Year() == now.Year():
		return t.Format("15:04")
	case now.Sub(t) < 6*24*time.Hour:
		return t.Format("Mon 15:04")
	}
	return t.Format("2 Jan 15:04")
}

func ago(t, now time.Time) string {
	d := now.Sub(t)
	switch {
	case t.IsZero():
		return ""
	case d < time.Minute:
		return "now"
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d/time.Minute))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", int(d/time.Hour))
	}
	return fmt.Sprintf("%dd", int(d/(24*time.Hour)))
}
