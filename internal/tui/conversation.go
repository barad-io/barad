package tui

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/barad-io/barad/internal/api"
	"github.com/barad-io/barad/wire"
)

// conversation holds the currently attached session's state synced from the
// Barad API: transcript items (supporting Barad v2 in-place streaming updates),
// turns, server-queued inbox messages, and live status events.
type conversation struct {
	id      string
	session wire.Session
	items   []wire.TranscriptItem
	read    map[int64]readItem
	turns   map[string]wire.Turn
	pending []api.PendingMessage // uniform post-turn queue held by server
	sending []api.PendingMessage // in-flight upload/send from this client

	initialized     bool
	afterTranscript int64
	afterEvent      int64
	before          int64
	hasOlder        bool
	loadingOlder    bool
	backfilling     bool
	backfillPages   int
	syncing, resync bool

	// Legacy v1 event-streamed text + v2 retry notice.
	liveTurn, liveSID string
	liveText          string
	retryNotice       string
	retryTurnID       string

	blks       []scrollBlock
	derived    bool
	ver        uint64
	prunedKeys []string
}

func (c *conversation) changed() {
	c.derived = false
	c.ver++
}

func newConversation(s wire.Session) *conversation {
	return &conversation{
		id:      s.SessionID,
		session: s,
		read:    map[int64]readItem{},
		turns:   map[string]wire.Turn{},
	}
}

// merge incorporates items by sequence, replacing existing items at the same
// sequence so Barad v2 in-place streaming text/reasoning updates render live.
func (c *conversation) merge(items []wire.TranscriptItem) {
	index := make(map[int64]int, len(c.items))
	for i, it := range c.items {
		index[it.Sequence] = i
	}
	for _, it := range items {
		if idx, exists := index[it.Sequence]; exists {
			c.items[idx] = it
			c.read[it.Sequence] = readPayload(it)
		} else {
			index[it.Sequence] = len(c.items)
			c.items = append(c.items, it)
			c.read[it.Sequence] = readPayload(it)
		}
	}
	sort.Slice(c.items, func(a, b int) bool { return c.items[a].Sequence < c.items[b].Sequence })
}

// applySync applies a /sync response. Returns true if another page follows.
func (c *conversation) applySync(d *api.Sync) bool {
	nextSession := wire.NewerSession(c.session, d.Session)
	if c.liveTurn != "" && c.liveTurn != nextSession.CurrentTurnID {
		c.liveTurn, c.liveSID, c.liveText = "", "", ""
	}
	if c.retryTurnID != "" && c.retryTurnID != nextSession.CurrentTurnID {
		c.retryTurnID, c.retryNotice = "", ""
	}
	c.session = nextSession
	for _, t := range d.Turns {
		c.turns[t.TurnID] = t
	}
	c.applyEvents(d.Events)
	c.merge(d.Items)
	c.prunedKeys = append(c.prunedKeys, c.pruneRegatedUserItems(d.PendingMessages)...)
	if !c.initialized {
		c.before, c.hasOlder = d.TranscriptBeforeCursor, d.TranscriptHasOlder
		if c.before == 0 && len(c.items) > 0 {
			c.before = c.items[0].Sequence
		}
	}
	c.initialized = true
	c.afterTranscript, c.afterEvent = d.TranscriptNextCursor, d.EventNextCursor
	c.pending = d.PendingMessages
	var still []api.PendingMessage
	for _, s := range c.sending {
		if !c.hasRequest(s.RequestID) {
			still = append(still, s)
		}
	}
	c.sending = still
	committed := false
	for _, it := range c.items {
		if it.TurnID == c.liveTurn && it.StreamID == c.liveSID && c.liveSID != "" && !it.Streaming {
			committed = true
		}
	}
	if c.session.CurrentTurnID == "" || committed || c.liveTurn != c.session.CurrentTurnID {
		c.liveTurn, c.liveSID, c.liveText = "", "", ""
	}
	// Clear retry notice once new text/tools arrive after it or turn ends.
	if c.session.CurrentTurnID == "" {
		c.retryTurnID, c.retryNotice = "", ""
	}
	c.changed()
	return d.TranscriptHasMore || d.EventHasMore
}

func (c *conversation) hasRequest(id string) bool {
	for _, p := range c.pending {
		if p.RequestID == id {
			return true
		}
	}
	for _, it := range c.items {
		if it.Kind == wire.ItemKindUser {
			var p wire.UserPromptPayload
			if json.Unmarshal(it.Payload, &p) == nil && p.RequestID == id {
				return true
			}
		}
	}
	return false
}

// pruneRegatedUserItems removes in-memory user items and empty turns that the
// server atomically reverted back to pending inbox messages after a zero-output
// auth_required failure, preventing duplicate prompts on Auth Gate recovery.
// It returns the scrollback block keys ("user:<seq>") of any removed items so
// the TUI can reset primary scrollback if a pruned prompt was already committed.
func (c *conversation) pruneRegatedUserItems(pending []api.PendingMessage) []string {
	if len(pending) == 0 || len(c.items) == 0 {
		return nil
	}
	pendingIDs := map[string]bool{}
	for _, p := range pending {
		if p.Kind == "inbox" && p.RequestID != "" {
			pendingIDs[p.RequestID] = true
		}
	}
	if len(pendingIDs) == 0 {
		return nil
	}
	regatedTurns := map[string]bool{}
	var prunedKeys []string
	var kept []wire.TranscriptItem
	for _, it := range c.items {
		if it.Kind == wire.ItemKindUser {
			var p wire.UserPromptPayload
			if json.Unmarshal(it.Payload, &p) == nil && pendingIDs[p.RequestID] {
				if it.TurnID != "" {
					regatedTurns[it.TurnID] = true
				}
				prunedKeys = append(prunedKeys, fmt.Sprintf("user:%d", it.Sequence))
				delete(c.read, it.Sequence)
				continue
			}
		}
		kept = append(kept, it)
	}
	if len(prunedKeys) == 0 {
		return nil
	}
	c.items = kept
	for tid := range regatedTurns {
		delete(c.turns, tid)
	}
	return prunedKeys
}

func (c *conversation) takePrunedKeys() []string {
	keys := c.prunedKeys
	c.prunedKeys = nil
	return keys
}

func (c *conversation) applyEvents(events []wire.Event) {
	sort.Slice(events, func(a, b int) bool { return events[a].Sequence < events[b].Sequence })
	for _, e := range events {
		if e.Sequence <= c.afterEvent {
			continue
		}
		switch e.Kind {
		case wire.EventKindModelDelta:
			var p struct {
				Delta *string `json:"delta"`
			}
			if json.Unmarshal(e.Payload, &p) != nil || p.Delta == nil {
				continue
			}
			if c.liveTurn != e.TurnID || c.liveSID != e.StreamID {
				c.liveTurn, c.liveSID, c.liveText = e.TurnID, e.StreamID, ""
			}
			c.liveText += *p.Delta
		case wire.EventKindStatus:
			var p struct {
				Type        string `json:"type"`
				Message     string `json:"message"`
				Code        string `json:"code"`
				HTTPStatus  int    `json:"http_status"`
				Attempt     int    `json:"attempt"`
				MaxAttempts int    `json:"max_attempts"`
				RetryInMS   int64  `json:"retry_in_ms"`
			}
			if json.Unmarshal(e.Payload, &p) != nil {
				continue
			}
			if p.Type == "provider_retry" {
				c.retryTurnID = e.TurnID
				c.retryNotice = formatRetry(p.Message, p.Code, p.HTTPStatus, p.Attempt, p.MaxAttempts, p.RetryInMS)
			}
			if c.liveTurn == e.TurnID && c.liveSID != "" && c.liveSID != e.StreamID {
				c.liveTurn, c.liveSID, c.liveText = "", "", ""
				continue
			}
			switch p.Type {
			case "response.failed", "response.incomplete", "response.error", "error", "provider_error", "provider_retry":
				if c.liveTurn == e.TurnID && c.liveSID == e.StreamID {
					c.liveTurn, c.liveSID, c.liveText = "", "", ""
				}
			}
		}
	}
}

func formatRetry(msg, code string, status, attempt, maxAttempts int, retryInMS int64) string {
	var parts []string
	if msg != "" {
		parts = append(parts, msg)
	} else if code != "" {
		parts = append(parts, strings.ReplaceAll(code, "_", " "))
	} else {
		parts = append(parts, "Transient provider error")
	}
	if status > 0 {
		parts = append(parts, fmt.Sprintf("HTTP %d", status))
	}
	if attempt > 0 {
		if maxAttempts > 0 {
			parts = append(parts, fmt.Sprintf("retry %d/%d", attempt, maxAttempts))
		} else {
			parts = append(parts, fmt.Sprintf("retry #%d", attempt))
		}
	}
	if retryInMS > 0 {
		parts = append(parts, fmt.Sprintf("in %.1fs", float64(retryInMS)/1000))
	}
	return strings.Join(parts, " · ")
}

func (c *conversation) applyOlder(d *api.Older) {
	for _, t := range d.Turns {
		if _, ok := c.turns[t.TurnID]; !ok {
			c.turns[t.TurnID] = t
		}
	}
	c.merge(d.Items)
	c.changed()
	c.before, c.hasOlder = d.BeforeCursor, d.HasOlder
	if c.before == 0 && len(c.items) > 0 {
		c.before = c.items[0].Sequence
	}
}

// ---------------------------------------------------------------- exchanges

type exchange struct {
	user   *userMessage
	parts  []part
	pics   []picRef
	moving bool
}

type userMessage struct {
	text  string
	media []wire.PromptMediaRef
	at    time.Time
}

type partKind int

const (
	partRun partKind = iota
	partText
	partCompaction
	partFailure
	partEnd
)

type part struct {
	kind    partKind
	turnID  string
	steps   []*step
	text    string
	turn    *wire.Turn
	call    *wire.TranscriptItem
	result  *wire.TranscriptItem
	live    bool
	working bool
}

type subagentStep struct {
	ID        string    `json:"id,omitempty"`
	Kind      string    `json:"kind"`
	Tool      string    `json:"tool,omitempty"`
	Summary   string    `json:"summary,omitempty"`
	Status    string    `json:"status,omitempty"`
	Error     string    `json:"error,omitempty"`
	StartedAt time.Time `json:"started_at,omitempty"`
	EndedAt   time.Time `json:"ended_at,omitempty"`
}

type step struct {
	kind         string
	call         *wire.TranscriptItem
	result       *wire.TranscriptItem
	args         map[string]any
	arrayArgs    []any // for v2 tool calls whose arguments are a JSON array (e.g. file_change)
	subSteps     []subagentStep
	subStepCount int
	subOmitted   int
	subLastAt    time.Time
	think        string
	live         bool
}

// scrollBlock is one independently committable primary-scrollback unit keyed by
// immutable identity ("user:<seq>", "compact:<seq>", "turn:<turnID>" /
// "turn:<turnID>:<seq>" for post-steer segments, or "anon:<seq>").
type scrollBlock struct {
	key    string
	turnID string
	ex     exchange
	moving bool
}

func (c *conversation) blocks() []scrollBlock {
	if !c.derived {
		c.blks = c.deriveBlocks()
		c.derived = true
	}
	return c.blks
}

// exchanges returns the ordered exchange payloads from the single canonical
// block derivation so primary scrollback, the alt-screen pager, and plain CLI
// output always agree on turn and steer ordering.
func (c *conversation) exchanges() []exchange {
	blks := c.blocks()
	out := make([]exchange, len(blks))
	for i, b := range blks {
		out[i] = b.ex
	}
	return out
}

func (c *conversation) deriveBlocks() []scrollBlock {
	var out []scrollBlock
	calls := map[string]*step{}
	anonKey := ""
	seenTurnBlock := map[string]bool{}
	lastTurnBlock := map[string]int{} // turnID -> latest turn segment block index in out
	lastItemBlock := map[string]int{} // turnID -> latest block index (incl. steered user/compact) touched by turnID

	blockForTurn := func(turnID string, seq int64) *scrollBlock {
		if turnID != "" {
			anonKey = ""
			// Only append to the current tail block when it belongs to the same turn.
			// Never jump backward across an intervening user (mid-turn steer) or
			// compaction block, which would pull later responses ahead of the steer.
			if n := len(out); n > 0 && out[n-1].turnID == turnID {
				return &out[n-1]
			}
			key := "turn:" + turnID
			if seenTurnBlock[turnID] {
				if seq > 0 {
					key = fmt.Sprintf("turn:%s:%d", turnID, seq)
				} else {
					key = "turn:" + turnID + ":live"
				}
			}
			seenTurnBlock[turnID] = true
			idx := len(out)
			out = append(out, scrollBlock{key: key, turnID: turnID})
			lastTurnBlock[turnID] = idx
			lastItemBlock[turnID] = idx
			return &out[idx]
		}
		if anonKey == "" || len(out) == 0 || out[len(out)-1].key != anonKey {
			anonKey = fmt.Sprintf("anon:%d", seq)
			out = append(out, scrollBlock{key: anonKey})
		}
		return &out[len(out)-1]
	}
	runFor := func(turnID string, seq int64) *part {
		b := blockForTurn(turnID, seq)
		if n := len(b.ex.parts); n > 0 && b.ex.parts[n-1].kind == partRun && b.ex.parts[n-1].turnID == turnID {
			return &b.ex.parts[n-1]
		}
		b.ex.parts = append(b.ex.parts, part{kind: partRun, turnID: turnID})
		return &b.ex.parts[len(b.ex.parts)-1]
	}

	for i := range c.items {
		it := &c.items[i]
		r := c.read[it.Sequence]
		switch it.Kind {
		case wire.ItemKindUser:
			anonKey = ""
			key := fmt.Sprintf("user:%d", it.Sequence)
			out = append(out, scrollBlock{
				key: key,
				ex:  exchange{user: &userMessage{text: r.text, media: r.media, at: it.CreatedAt}},
			})
			if it.TurnID != "" {
				lastItemBlock[it.TurnID] = len(out) - 1
			}
		case wire.ItemKindContextCompaction:
			anonKey = ""
			key := fmt.Sprintf("compact:%d", it.Sequence)
			out = append(out, scrollBlock{
				key: key,
				ex:  exchange{parts: []part{{kind: partCompaction, text: r.text}}},
			})
			if it.TurnID != "" {
				lastItemBlock[it.TurnID] = len(out) - 1
			}
		case wire.ItemKindReasoning:
			if r.text != "" {
				run := runFor(it.TurnID, it.Sequence)
				live := it.Streaming && (it.TurnID == "" || it.TurnID == c.session.CurrentTurnID)
				run.steps = append(run.steps, &step{kind: "reasoning", call: it, think: r.text, live: live})
			}
		case wire.ItemKindToolCall:
			s := &step{
				kind:         r.kind,
				call:         it,
				args:         r.args,
				arrayArgs:    r.arrayArgs,
				subSteps:     r.subSteps,
				subStepCount: r.subStepCount,
				subOmitted:   r.subOmitted,
				subLastAt:    r.subLastAt,
			}
			if it.ToolCallID != "" {
				calls[it.ToolCallID] = s
			}
			run := runFor(it.TurnID, it.Sequence)
			run.steps = append(run.steps, s)
		case wire.ItemKindToolResult:
			if s, ok := calls[it.ToolCallID]; ok && it.ToolCallID != "" {
				s.result = it
				break
			}
			run := runFor(it.TurnID, it.Sequence)
			run.steps = append(run.steps, &step{kind: "tool", result: it})
		case wire.ItemKindAssistant, wire.ItemKindProviderOutput:
			if r.text != "" {
				b := blockForTurn(it.TurnID, it.Sequence)
				live := it.Streaming && (it.TurnID == "" || it.TurnID == c.session.CurrentTurnID)
				b.ex.parts = append(b.ex.parts, part{kind: partText, turnID: it.TurnID, text: r.text, live: live})
			}
		}
	}

	ended := make([]string, 0, len(c.turns))
	for id := range c.turns {
		ended = append(ended, id)
	}
	sort.Slice(ended, func(i, j int) bool { return c.turns[ended[i]].CreatedAt.Before(c.turns[ended[j]].CreatedAt) })
	endBlocksAfter := map[int][]scrollBlock{}
	var orphanEnds []scrollBlock
	for _, id := range ended {
		t := c.turns[id]
		if t.Status != wire.TurnStatusFailed && t.Status != wire.TurnStatusCompleted && t.Status != wire.TurnStatusCancelled {
			continue
		}
		var endParts []part
		switch t.Status {
		case wire.TurnStatusFailed:
			endParts = []part{{kind: partFailure, turnID: id, turn: &t}, {kind: partEnd, turnID: id, turn: &t}}
		case wire.TurnStatusCompleted, wire.TurnStatusCancelled:
			endParts = []part{{kind: partEnd, turnID: id, turn: &t}}
		}
		tbIdx, hasTB := lastTurnBlock[id]
		itemIdx, hasItem := lastItemBlock[id]
		switch {
		case hasTB && (!hasItem || tbIdx >= itemIdx):
			out[tbIdx].ex.parts = append(out[tbIdx].ex.parts, endParts...)
		case hasItem:
			endKey := "turn:" + id
			if seenTurnBlock[id] {
				endKey = "turn:" + id + ":end"
			}
			endBlocksAfter[itemIdx] = append(endBlocksAfter[itemIdx], scrollBlock{
				key:    endKey,
				turnID: id,
				ex:     exchange{parts: endParts},
			})
		case id == c.session.LatestTerminalTurnID:
			orphanEnds = append(orphanEnds, scrollBlock{
				key:    "turn:" + id,
				turnID: id,
				ex:     exchange{parts: endParts},
			})
		}
	}
	if len(endBlocksAfter) > 0 {
		expanded := make([]scrollBlock, 0, len(out)+len(endBlocksAfter))
		for i, b := range out {
			expanded = append(expanded, b)
			if extra := endBlocksAfter[i]; len(extra) > 0 {
				expanded = append(expanded, extra...)
			}
		}
		out = expanded
	}
	if len(orphanEnds) > 0 {
		out = append(out, orphanEnds...)
	}

	// Active turn state.
	if cur := c.session.CurrentTurnID; cur != "" {
		b := blockForTurn(cur, 0)
		hasStreamingText := false
		for _, p := range b.ex.parts {
			if p.kind == partText && p.turnID == cur && p.live {
				hasStreamingText = true
			}
		}
		n := len(b.ex.parts)
		if n > 0 && b.ex.parts[n-1].kind == partRun && b.ex.parts[n-1].turnID == cur {
			b.ex.parts[n-1].working = true
		} else if c.liveText == "" && !hasStreamingText {
			b.ex.parts = append(b.ex.parts, part{kind: partRun, turnID: cur, working: true})
		}
		if c.liveText != "" && c.liveTurn == cur && !hasStreamingText {
			b.ex.parts = append(b.ex.parts, part{kind: partText, turnID: cur, text: c.liveText, live: true})
		}
		b.ex.moving = true
	}

	for i := range out {
		c.settle(&out[i].ex)
		if tid := out[i].turnID; tid != "" {
			if tid == c.session.CurrentTurnID {
				out[i].ex.moving = true
			} else if t, ok := c.turns[tid]; ok {
				if t.Status != wire.TurnStatusCompleted && t.Status != wire.TurnStatusFailed && t.Status != wire.TurnStatusCancelled {
					out[i].ex.moving = true
				}
			}
		}
		out[i].moving = out[i].ex.moving
	}
	return out
}

func (c *conversation) settle(ex *exchange) {
	if u := ex.user; u != nil {
		for _, m := range u.media {
			if isImage(m.MediaType) && m.MediaID != "" {
				ex.pics = append(ex.pics, mediaRef(m))
			}
		}
	}
	for _, p := range ex.parts {
		if p.live || p.working {
			ex.moving = true
		}
		for _, s := range p.steps {
			if s.live {
				ex.moving = true
			}
			if s.screenshot() {
				ex.pics = append(ex.pics, shotRef(s.result))
			}
		}
		if c.session.CurrentTurnID != "" && p.turnID == c.session.CurrentTurnID {
			ex.moving = true
		}
	}
}

// allSteps returns every non-empty step in chronological order for /tools inspection.
func (c *conversation) allSteps() []*step {
	var out []*step
	for _, ex := range c.exchanges() {
		for _, p := range ex.parts {
			if p.kind == partRun {
				out = append(out, p.steps...)
			}
		}
	}
	return out
}

type picRef struct {
	key, name string
	mediaID   string
	shot      int64
}

func mediaRef(m wire.PromptMediaRef) picRef {
	return picRef{key: "media/" + m.MediaID, name: m.Filename, mediaID: m.MediaID}
}

func shotRef(res *wire.TranscriptItem) picRef {
	return picRef{key: fmt.Sprintf("shot/%d", res.Sequence), name: "screenshot " + res.CreatedAt.Local().Format("Jan 2 15:04:05"), shot: res.Sequence}
}

func (s *step) screenshot() bool {
	if s.kind != "screenshot" || s.result == nil {
		return false
	}
	r := readResult(s.result)
	_, ok := r.value["screenshot"].(map[string]any)
	return ok && r.failure(s.kind) == "" && !r.cancelled
}

func (c *conversation) pictures() []picRef {
	var out []picRef
	for _, ex := range c.exchanges() {
		out = append(out, ex.pics...)
	}
	return out
}

// ---------------------------------------------------------------- payload decoding

type readItem struct {
	text         string
	media        []wire.PromptMediaRef
	kind         string
	args         map[string]any
	arrayArgs    []any
	subSteps     []subagentStep
	subStepCount int
	subOmitted   int
	subLastAt    time.Time
}

func readPayload(it wire.TranscriptItem) readItem {
	var r readItem
	switch it.Kind {
	case wire.ItemKindUser:
		var p wire.UserPromptPayload
		_ = json.Unmarshal(it.Payload, &p)
		if p.Text == "" {
			_ = json.Unmarshal(it.Payload, &p.Text)
		}
		r.text, r.media = p.Text, p.Media
	case wire.ItemKindReasoning:
		r.text = reasoningSummary(it.Payload)
	case wire.ItemKindToolCall:
		var p struct {
			Kind                   string          `json:"kind"`
			Name                   string          `json:"name"`
			Arguments              json.RawMessage `json:"arguments"`
			RawArguments           string          `json:"raw_arguments"`
			SubagentSteps          []subagentStep  `json:"subagent_steps"`
			SubagentStepCount      int             `json:"subagent_step_count"`
			SubagentOmittedSteps   int             `json:"subagent_omitted_steps"`
			SubagentLastActivityAt string          `json:"subagent_last_activity_at"`
		}
		_ = json.Unmarshal(it.Payload, &p)
		if len(p.SubagentSteps) > 0 || p.SubagentStepCount > 0 {
			r.subSteps = p.SubagentSteps
			r.subStepCount = max(p.SubagentStepCount, len(p.SubagentSteps))
			r.subOmitted = p.SubagentOmittedSteps
			if ts := strings.TrimSpace(p.SubagentLastActivityAt); ts != "" {
				if parsed, err := time.Parse(time.RFC3339Nano, ts); err == nil {
					r.subLastAt = parsed
				}
			}
		}
		if len(p.Arguments) > 0 {
			if json.Unmarshal(p.Arguments, &r.args) != nil {
				if json.Unmarshal(p.Arguments, &r.arrayArgs) != nil {
					var rawStr string
					if json.Unmarshal(p.Arguments, &rawStr) == nil && strings.TrimSpace(rawStr) != "" {
						r.args = map[string]any{"input": rawStr}
					}
				}
			}
		}
		if r.args == nil && r.arrayArgs == nil && strings.TrimSpace(p.RawArguments) != "" {
			if json.Unmarshal([]byte(p.RawArguments), &r.args) != nil {
				if json.Unmarshal([]byte(p.RawArguments), &r.arrayArgs) != nil {
					r.args = map[string]any{"input": p.RawArguments}
				}
			}
		}
		r.kind = strings.ToLower(strings.TrimSpace(p.Kind))
		if r.kind == "" {
			r.kind = strings.ToLower(strings.TrimSpace(p.Name))
		}
		if r.kind == "" {
			r.kind = "tool"
		}
	case wire.ItemKindAssistant:
		r.text = payloadText(it.Payload)
	case wire.ItemKindProviderOutput:
		r.text = providerMessageText(it.Payload)
	case wire.ItemKindContextCompaction:
		var p struct {
			Status string `json:"status"`
		}
		_ = json.Unmarshal(it.Payload, &p)
		r.text = "Context compacted"
		if p.Status == "failed" {
			r.text = "Context compaction failed"
		}
	}
	return r
}

func payloadText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var p struct {
		Text string `json:"text"`
	}
	_ = json.Unmarshal(raw, &p)
	return p.Text
}

func providerMessageText(raw json.RawMessage) string {
	var p struct {
		Type          string `json:"type"`
		ClaudeContent *struct {
			Type      string `json:"type"`
			Text      string `json:"text"`
			Citations []struct {
				URL, Title string
			} `json:"citations"`
		} `json:"claude_content"`
		Content []struct {
			Type        string `json:"type"`
			Text        string `json:"text"`
			Refusal     string `json:"refusal"`
			Annotations []struct {
				URL, Title string
			} `json:"annotations"`
		} `json:"content"`
	}
	if json.Unmarshal(raw, &p) != nil {
		return ""
	}
	type source struct{ title, url string }
	var text string
	var sources []source
	switch {
	case p.Type == "claude_content" && p.ClaudeContent != nil:
		if p.ClaudeContent.Type != "text" {
			return ""
		}
		text = p.ClaudeContent.Text
		for _, c := range p.ClaudeContent.Citations {
			sources = append(sources, source{c.Title, c.URL})
		}
	case p.Type == "message":
		for _, part := range p.Content {
			switch part.Type {
			case "output_text":
				text += part.Text
			case "refusal":
				text += part.Refusal
			}
			for _, a := range part.Annotations {
				sources = append(sources, source{a.Title, a.URL})
			}
		}
	default:
		return ""
	}
	seen := map[string]bool{}
	var lines []string
	for _, s := range sources {
		if s.url == "" || seen[s.url] {
			continue
		}
		seen[s.url] = true
		title := strings.TrimSpace(s.title)
		if title == "" {
			title = "Source"
		}
		lines = append(lines, fmt.Sprintf("- %s: %s", title, s.url))
	}
	if len(lines) > 0 {
		text += "\n\nSources:\n" + strings.Join(lines, "\n")
	}
	return text
}

func reasoningSummary(raw json.RawMessage) string {
	var p struct {
		Type          string `json:"type"`
		Text          string `json:"text"`
		ClaudeContent *struct {
			Type     string `json:"type"`
			Thinking string `json:"thinking"`
		} `json:"claude_content"`
		Summary json.RawMessage `json:"summary"`
	}
	if json.Unmarshal(raw, &p) != nil {
		return ""
	}
	if p.Type == "claude_content" {
		if p.ClaudeContent != nil && p.ClaudeContent.Type == "thinking" {
			return p.ClaudeContent.Thinking
		}
		return ""
	}
	var s string
	if json.Unmarshal(p.Summary, &s) == nil && s != "" {
		return s
	}
	if p.Text != "" {
		return p.Text
	}
	var parts []json.RawMessage
	if json.Unmarshal(p.Summary, &parts) != nil {
		return ""
	}
	var texts []string
	for _, part := range parts {
		var t string
		if json.Unmarshal(part, &t) == nil && t != "" {
			texts = append(texts, t)
			continue
		}
		var o struct {
			Text string `json:"text"`
		}
		if json.Unmarshal(part, &o) == nil && o.Text != "" {
			texts = append(texts, o.Text)
		}
	}
	return strings.Join(texts, "\n\n")
}

// ---------------------------------------------------------------- tool results

type result struct {
	direct    string
	value     map[string]any
	status    string
	errCode   string
	errMsg    string
	cancelled bool
}

func readResult(it *wire.TranscriptItem) result {
	if it == nil {
		return result{}
	}
	var r result
	if json.Unmarshal(it.Payload, &r.direct) == nil {
		return r
	}
	var p struct {
		Result json.RawMessage `json:"result"`
		Status string          `json:"status"`
		Error  *struct {
			Code, Message string
		} `json:"error"`
	}
	_ = json.Unmarshal(it.Payload, &p)
	r.status = p.Status
	if p.Error != nil {
		r.errCode, r.errMsg = p.Error.Code, p.Error.Message
	}
	if json.Unmarshal(p.Result, &r.value) != nil {
		var s string
		if json.Unmarshal(p.Result, &s) == nil {
			r.direct = s
		}
	}
	r.cancelled = r.errCode == "cancelled" || r.status == "cancelled"
	return r
}

func (r result) failure(kind string) string {
	if r.errMsg != "" {
		return r.errMsg
	}
	if kind == "web_search" && strings.HasPrefix(r.direct, "Web search failed:") {
		return r.direct
	}
	exit, hasExit := r.value["exit_code"].(float64)
	failed := r.status == "failed" || r.value["outcome"] == "failure" || (hasExit && exit != 0)
	if !failed {
		return ""
	}
	if d, _ := r.value["detail"].(string); d != "" {
		return d
	}
	if hasExit && exit != 0 {
		return fmt.Sprintf("Exited with status %d", int(exit))
	}
	return "Tool execution failed"
}

func (r result) output() string {
	if r.direct != "" {
		return r.direct
	}
	s, _ := r.value["output"].(string)
	return s
}
