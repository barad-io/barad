package tui

import (
	"context"
	"os"
	"os/exec"
	"path"
	"slices"
	"sort"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/barad-io/barad/internal/api"
	"github.com/barad-io/barad/wire"
)

// ---------------------------------------------------------------- prompt history

func (a *app) resetHistory() {
	a.histIdx = -1
	a.histDraft = ""
}

func (a *app) recordSentPrompt(sessionID, text string) {
	text = strings.TrimSpace(text)
	if sessionID == "" || text == "" {
		return
	}
	list := a.sentHistory[sessionID]
	if len(list) > 0 && list[len(list)-1] == text {
		return
	}
	list = append(list, text)
	if len(list) > 100 {
		list = list[len(list)-100:]
	}
	a.sentHistory[sessionID] = list
}

// promptHistory returns the current session's sent user prompts in chronological
// order (oldest -> newest) with adjacent duplicates collapsed.
func (a *app) promptHistory() []string {
	if a.conv == nil {
		return nil
	}
	var out []string
	push := func(raw string) {
		s := strings.TrimSpace(raw)
		if s == "" {
			return
		}
		if len(out) > 0 && out[len(out)-1] == s {
			return
		}
		out = append(out, s)
	}
	for _, it := range a.conv.items {
		if it.Kind == wire.ItemKindUser {
			push(a.conv.read[it.Sequence].text)
		}
	}
	for _, s := range a.sentHistory[a.conv.id] {
		push(s)
	}
	return out
}

func (a *app) historyPrev(edW int) bool {
	if a.conv == nil || !a.comp.AtFirstRow(edW) {
		return false
	}
	hist := a.promptHistory()
	if len(hist) == 0 {
		return false
	}
	if a.histIdx < 0 {
		a.histDraft = a.comp.Value()
		a.histIdx = len(hist) - 1
	} else if a.histIdx > 0 {
		a.histIdx--
	}
	a.comp.Set(hist[a.histIdx])
	return true
}

func (a *app) historyNext(edW int) bool {
	if a.conv == nil || a.histIdx < 0 || !a.comp.AtLastRow(edW) {
		return false
	}
	hist := a.promptHistory()
	if a.histIdx+1 < len(hist) {
		a.histIdx++
		a.comp.Set(hist[a.histIdx])
		return true
	}
	draft := a.histDraft
	a.resetHistory()
	a.comp.Set(draft)
	return true
}

// ---------------------------------------------------------------- external $EDITOR

func splitEditorCmd(raw string) []string {
	var parts []string
	var cur strings.Builder
	var quote rune
	inTok := false
	for _, r := range strings.TrimSpace(raw) {
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				cur.WriteRune(r)
			}
		case r == '\'' || r == '"':
			quote = r
			inTok = true
		case r == ' ' || r == '\t':
			if inTok {
				parts = append(parts, cur.String())
				cur.Reset()
				inTok = false
			}
		default:
			cur.WriteRune(r)
			inTok = true
		}
	}
	if inTok {
		parts = append(parts, cur.String())
	}
	return parts
}

func resolveExternalEditor() (string, []string) {
	for _, envKey := range []string{"VISUAL", "EDITOR"} {
		if raw := strings.TrimSpace(os.Getenv(envKey)); raw != "" {
			if parts := splitEditorCmd(raw); len(parts) > 0 {
				return parts[0], parts[1:]
			}
		}
	}
	for _, cand := range []string{"nvim", "vim", "nano", "vi"} {
		if p, err := exec.LookPath(cand); err == nil {
			return p, nil
		}
	}
	return "", nil
}

func (a *app) execExternalEditor() tea.Cmd {
	bin, args := resolveExternalEditor()
	if bin == "" {
		a.flash("No editor found — set $VISUAL or $EDITOR", true)
		return nil
	}
	f, err := os.CreateTemp("", "barad-prompt-*.md")
	if err != nil {
		a.flash("Could not open temp file for editor: "+err.Error(), true)
		return nil
	}
	tmpPath := f.Name()
	if _, err := f.WriteString(a.comp.Value()); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		a.flash("Could not write draft to temp file: "+err.Error(), true)
		return nil
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		a.flash("Could not close temp file: "+err.Error(), true)
		return nil
	}
	cmd := exec.Command(bin, append(args, tmpPath)...)
	return tea.ExecProcess(cmd, func(err error) tea.Msg {
		return editorDoneMsg{path: tmpPath, err: err}
	})
}

func (a *app) applyEditorResult(msg editorDoneMsg) {
	if msg.path != "" {
		defer func() { _ = os.Remove(msg.path) }()
	}
	if msg.err != nil {
		a.flash("Editor exited with error: "+msg.err.Error(), true)
		return
	}
	data, err := os.ReadFile(msg.path)
	if err != nil {
		a.flash("Could not read edited prompt: "+err.Error(), true)
		return
	}
	text := strings.ReplaceAll(string(data), "\r\n", "\n")
	// Strip a single trailing newline that editors like vim/nano auto-append.
	text = strings.TrimSuffix(text, "\n")
	a.resetHistory()
	a.comp.Set(text)
	a.compSel = 0
	a.saveCurrentDraft()
	if strings.TrimSpace(text) == "" {
		a.flash("Cleared prompt from editor", false)
	} else {
		a.flash("Loaded prompt from editor", false)
	}
}

// ---------------------------------------------------------------- deep @file completion

var ignoredWorkspaceDirs = map[string]bool{
	".git":         true,
	"node_modules": true,
	"vendor":       true,
	".next":        true,
	"dist":         true,
	"build":        true,
	"target":       true,
	"__pycache__":  true,
	".venv":        true,
	".cache":       true,
	".idea":        true,
	".vscode":      true,
	".claude":      true,
	".codex":       true,
}

func normalizeWorkspaceRelPath(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if strings.HasPrefix(s, "file://") {
		s = strings.TrimPrefix(s, "file://")
	}
	if strings.HasPrefix(s, "/workspace/") {
		s = strings.TrimPrefix(s, "/workspace/")
	} else if s == "/workspace" {
		return ""
	}
	if strings.HasPrefix(s, "/") {
		// External host/system path outside /workspace: skip for workspace @completion.
		return ""
	}
	isDir := strings.HasSuffix(s, "/")
	s = strings.TrimPrefix(s, "./")
	clean := path.Clean(s)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return ""
	}
	if isDir {
		return clean + "/"
	}
	return clean
}

// mergeWorkspaceEntries merges fs_list entries for dir into the session's
// cached completion path list and returns newly discovered non-ignored
// subdirectories when dir == "." for shallow background prefetch.
func (a *app) mergeWorkspaceEntries(sessionID, dir string, entries []wire.FileEntry) []string {
	if a.wsFetchedDirs[sessionID] == nil {
		a.wsFetchedDirs[sessionID] = map[string]bool{}
	}
	cleanDir := strings.Trim(strings.TrimPrefix(strings.TrimSpace(dir), "./"), "/")
	if cleanDir == "" || cleanDir == "." {
		cleanDir = "."
	}
	a.wsFetchedDirs[sessionID][cleanDir] = true

	existing := a.wsFiles[sessionID]
	seen := make(map[string]bool, len(existing)+len(entries))
	for _, p := range existing {
		seen[p] = true
	}
	var subdirs []string
	for _, e := range entries {
		name := strings.TrimSpace(e.Name)
		if name == "" || name == "." || name == ".." {
			continue
		}
		full := name
		if cleanDir != "." {
			full = cleanDir + "/" + name
		}
		if e.Type == "directory" {
			full += "/"
			if cleanDir == "." && !ignoredWorkspaceDirs[name] && !strings.HasPrefix(name, ".") {
				subdirs = append(subdirs, name)
			}
		}
		if !seen[full] {
			seen[full] = true
			existing = append(existing, full)
		}
	}
	sort.Strings(existing)
	a.wsFiles[sessionID] = existing
	if len(subdirs) > 12 {
		subdirs = subdirs[:12]
	}
	return subdirs
}

// transcriptFiles extracts workspace-relative paths touched by tool calls in the
// attached session's transcript so @completion immediately knows nested edited/read files.
func (a *app) transcriptFiles() []string {
	if a.conv == nil {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	push := func(v any) {
		s, ok := v.(string)
		if !ok {
			return
		}
		if clean := normalizeWorkspaceRelPath(s); clean != "" && !seen[clean] {
			seen[clean] = true
			out = append(out, clean)
		}
	}
	pathKeys := []string{"path", "file_path", "target_file", "TargetFile", "Path", "file", "filename", "old_path", "new_path"}
	for i := len(a.conv.items) - 1; i >= 0; i-- {
		it := a.conv.items[i]
		if it.Kind != wire.ItemKindToolCall {
			continue
		}
		r := a.conv.read[it.Sequence]
		for _, k := range pathKeys {
			if v, ok := r.args[k]; ok {
				push(v)
			}
		}
		if list, ok := r.args["paths"].([]any); ok {
			for _, v := range list {
				push(v)
			}
		}
		for _, elem := range r.arrayArgs {
			if m, ok := elem.(map[string]any); ok {
				for _, k := range pathKeys {
					if v, ok := m[k]; ok {
						push(v)
					}
				}
			}
		}
	}
	return out
}

// maybeFetchAtDir triggers an on-demand fs_list when the user types a nested
// "@dir/..." path that hasn't been listed yet on the hydrated workspace VM.
func (a *app) maybeFetchAtDir() tea.Cmd {
	if a.conv == nil || a.conv.session.MachineStatus != wire.MachineStatusHydrated {
		return nil
	}
	_, prefix, ok := atToken(&a.comp)
	if !ok || !strings.Contains(prefix, "/") {
		return nil
	}
	dir := prefix
	if !strings.HasSuffix(dir, "/") {
		dir = path.Dir(dir)
	}
	dir = strings.Trim(strings.TrimPrefix(dir, "./"), "/")
	if dir == "" || dir == "." || dir == ".." || strings.HasPrefix(dir, "../") || strings.Contains(dir, "..") {
		return nil
	}
	sid := a.conv.id
	if a.wsFetchedDirs[sid] == nil {
		a.wsFetchedDirs[sid] = map[string]bool{}
	}
	if a.wsFetchedDirs[sid][dir] {
		return nil
	}
	a.wsFetchedDirs[sid][dir] = true
	return a.fetchFiles(sid, dir, false)
}

func rankAtMatch(prefix, candidate string) (int, bool) {
	if prefix == "" {
		if strings.HasSuffix(candidate, "/") {
			return 2, true
		}
		return 1, true
	}
	lp := strings.ToLower(prefix)
	lc := strings.ToLower(candidate)
	if strings.HasPrefix(lc, lp) {
		return 0, true
	}
	base := strings.ToLower(path.Base(strings.TrimSuffix(candidate, "/")))
	if strings.HasPrefix(base, lp) {
		return 1, true
	}
	if strings.Contains(lc, lp) {
		return 2, true
	}
	if Fuzzy(lp, lc) {
		return 3, true
	}
	return 0, false
}

// atMatches returns ranked workspace and transcript-referenced paths matching "@prefix".
func (a *app) atMatches(prefix string) []string {
	if a.conv == nil {
		return nil
	}
	seen := map[string]bool{}
	type scored struct {
		path      string
		rank      int
		fromTrans bool
	}
	var matches []scored
	consider := func(p string, fromTrans bool) {
		if p == "" || seen[p] {
			return
		}
		seen[p] = true
		if rank, ok := rankAtMatch(prefix, p); ok {
			matches = append(matches, scored{path: p, rank: rank, fromTrans: fromTrans})
		}
	}
	// Prioritize recently touched transcript files first, then workspace fs_list cache.
	for _, f := range a.transcriptFiles() {
		consider(f, true)
	}
	for _, f := range a.wsFiles[a.conv.id] {
		consider(f, false)
	}
	if len(matches) == 0 {
		return nil
	}
	sort.SliceStable(matches, func(i, j int) bool {
		if matches[i].rank != matches[j].rank {
			return matches[i].rank < matches[j].rank
		}
		iDir := strings.HasSuffix(matches[i].path, "/")
		jDir := strings.HasSuffix(matches[j].path, "/")
		if prefix != "" && !strings.HasSuffix(prefix, "/") && iDir != jDir {
			return !iDir
		}
		if matches[i].fromTrans != matches[j].fromTrans {
			return matches[i].fromTrans
		}
		if len(matches[i].path) != len(matches[j].path) {
			return len(matches[i].path) < len(matches[j].path)
		}
		return matches[i].path < matches[j].path
	})
	limit := min(len(matches), 8)
	out := make([]string, limit)
	for i := 0; i < limit; i++ {
		out[i] = matches[i].path
	}
	return out
}

// ---------------------------------------------------------------- queued prompt pop / cancel

func (a *app) popQueuedPrompt(reqID string) tea.Cmd {
	if a.conv == nil {
		a.flash("Attach to a session first (/sessions)", true)
		return nil
	}
	if len(a.conv.pending) == 0 {
		a.flash("No queued prompts to pop", false)
		return nil
	}
	var target *api.PendingMessage
	if reqID != "" {
		for i := range a.conv.pending {
			if a.conv.pending[i].RequestID == reqID {
				target = &a.conv.pending[i]
				break
			}
		}
	} else {
		target = &a.conv.pending[len(a.conv.pending)-1]
	}
	if target == nil {
		a.flash("Queued prompt already started", false)
		return nil
	}
	sid := a.conv.id
	rid := target.RequestID
	fallbackText := target.Text
	a.flash("Cancelling queued prompt…", false)
	return call(func(ctx context.Context) (*api.CancelledPendingMessage, error) {
		return a.api.CancelPendingMessage(ctx, sid, rid)
	}, func(res *api.CancelledPendingMessage, err error) tea.Msg {
		text := fallbackText
		if res != nil && res.Text != "" {
			text = res.Text
		}
		return effectMsg(func(a *app) tea.Cmd {
			if err != nil {
				a.flash("Could not cancel queued prompt: "+err.Error(), true)
				if a.conv != nil && a.conv.id == sid {
					return a.syncConv(a.conv)
				}
				return nil
			}
			if a.conv != nil && a.conv.id == sid {
				a.conv.pending = slices.DeleteFunc(a.conv.pending, func(p api.PendingMessage) bool {
					return p.RequestID == rid
				})
				a.conv.changed()
				if trimmed := strings.TrimSpace(text); trimmed != "" {
					cur := a.comp.Value()
					if strings.TrimSpace(cur) == "" {
						a.comp.Set(trimmed)
					} else {
						a.comp.Set(trimmed + "\n" + cur)
					}
					a.resetHistory()
					a.saveCurrentDraft()
					a.flash("Pulled queued prompt back into composer", false)
				} else {
					a.flash("Cancelled queued prompt", false)
				}
				return a.syncConv(a.conv)
			}
			return nil
		})
	})
}

func (a *app) openQueueOverlay() tea.Cmd {
	if a.conv == nil {
		a.flash("Attach to a session first (/sessions)", true)
		return nil
	}
	if len(a.conv.pending) == 0 {
		a.flash("No queued prompts", false)
		return nil
	}
	ov := &listOverlay{
		kind:   ovQueuedPrompts,
		hint:   "Enter pop back to composer · Esc close",
		topics: topicSession,
		refresh: func(a *app, o *listOverlay) {
			o.items = nil
			if a.conv == nil {
				o.title = "Queued prompts"
				return
			}
			o.title = "Queued prompts (" + sessionTitle(a.conv.session) + ")"
			for i := len(a.conv.pending) - 1; i >= 0; i-- {
				p := a.conv.pending[i]
				first, _, more := strings.Cut(strings.TrimSpace(p.Text), "\n")
				if more {
					first += " …"
				}
				if first == "" && len(p.Media) > 0 {
					first = "[attachment]"
				}
				val := "queued"
				if p.DeliveryMode == wire.DeliveryModeSteer {
					val = "steering"
				}
				rid := p.RequestID
				o.items = append(o.items, listItem{
					label: first,
					value: val,
					run: func(a *app) tea.Cmd {
						a.closeOverlayID(o.id)
						return a.popQueuedPrompt(rid)
					},
				})
			}
		},
	}
	a.openOverlay(ov)
	return nil
}
