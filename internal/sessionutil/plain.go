package sessionutil

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/barad-io/barad/wire"
)

// PlainMessage is one entry of a conversation as plain text, printed by
// `barad sessions log` and `barad send --wait`.
type PlainMessage struct {
	From  string    `json:"from"` // you, agent, failed, stopped, compacted
	Text  string    `json:"text"`
	At    time.Time `json:"at,omitzero"`
	Steps int       `json:"steps,omitempty"` // tool calls and thoughts before it
}

// PayloadText decodes either a bare JSON string or {"text": "..."}.
func PayloadText(raw json.RawMessage) string {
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

// ProviderMessageText decodes provider_output payloads (Claude content blocks
// or OpenAI message content + citations/annotations) into plain text.
func ProviderMessageText(raw json.RawMessage) string {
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

// ReasoningSummary decodes a reasoning transcript item payload into summary text.
func ReasoningSummary(raw json.RawMessage) string {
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

// Plain converts a session's transcript items and turns into plain messages
// for CLI output. Live streaming items in progress are omitted until whole.
func Plain(sess wire.Session, items []wire.TranscriptItem, turns []wire.Turn) []PlainMessage {
	// Deduplicate items by sequence, keeping the newest copy in sequence order.
	bySeq := make(map[int64]wire.TranscriptItem, len(items))
	for _, it := range items {
		bySeq[it.Sequence] = it
	}
	sorted := make([]wire.TranscriptItem, 0, len(bySeq))
	for _, it := range bySeq {
		sorted = append(sorted, it)
	}
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Sequence < sorted[j].Sequence })

	turnMap := make(map[string]wire.Turn, len(turns))
	for _, t := range turns {
		turnMap[t.TurnID] = t
	}

	type seg struct {
		turnID string
		msgs   []PlainMessage
	}
	var segs []seg
	seenCalls := map[string]bool{}
	lastTurnSeg := map[string]int{}
	lastItemSeg := map[string]int{}
	stepsByTurn := map[string]int{}

	appendToTurn := func(turnID string, m PlainMessage) {
		if turnID != "" && len(segs) > 0 && segs[len(segs)-1].turnID == turnID {
			segs[len(segs)-1].msgs = append(segs[len(segs)-1].msgs, m)
			return
		}
		idx := len(segs)
		segs = append(segs, seg{turnID: turnID, msgs: []PlainMessage{m}})
		if turnID != "" {
			lastTurnSeg[turnID] = idx
			lastItemSeg[turnID] = idx
		}
	}

	for _, it := range sorted {
		switch it.Kind {
		case wire.ItemKindUser:
			var p wire.UserPromptPayload
			_ = json.Unmarshal(it.Payload, &p)
			if p.Text == "" {
				_ = json.Unmarshal(it.Payload, &p.Text)
			}
			text := p.Text
			if n := len(p.Media); n > 0 {
				text += fmt.Sprintf("\n[%d attached]", n)
			}
			segs = append(segs, seg{msgs: []PlainMessage{{From: "you", Text: text, At: it.CreatedAt}}})
			if it.TurnID != "" {
				lastItemSeg[it.TurnID] = len(segs) - 1
			}
		case wire.ItemKindContextCompaction:
			var p struct {
				Status string `json:"status"`
			}
			_ = json.Unmarshal(it.Payload, &p)
			text := "Context compacted"
			if p.Status == "failed" {
				text = "Context compaction failed"
			}
			segs = append(segs, seg{msgs: []PlainMessage{{From: "compacted", Text: text}}})
			if it.TurnID != "" {
				lastItemSeg[it.TurnID] = len(segs) - 1
			}
		case wire.ItemKindReasoning:
			if ReasoningSummary(it.Payload) != "" {
				stepsByTurn[it.TurnID]++
			}
		case wire.ItemKindToolCall:
			if it.ToolCallID != "" {
				seenCalls[it.ToolCallID] = true
			}
			stepsByTurn[it.TurnID]++
		case wire.ItemKindToolResult:
			if it.ToolCallID == "" || !seenCalls[it.ToolCallID] {
				stepsByTurn[it.TurnID]++
			}
		case wire.ItemKindAssistant, wire.ItemKindProviderOutput:
			var text string
			if it.Kind == wire.ItemKindAssistant {
				text = PayloadText(it.Payload)
			} else {
				text = ProviderMessageText(it.Payload)
			}
			live := it.Streaming && (it.TurnID == "" || it.TurnID == sess.CurrentTurnID)
			if text != "" && !live {
				appendToTurn(it.TurnID, PlainMessage{From: "agent", Text: text, Steps: stepsByTurn[it.TurnID]})
				stepsByTurn[it.TurnID] = 0
			}
		}
	}

	ended := make([]wire.Turn, 0, len(turnMap))
	for _, t := range turnMap {
		if t.Status == wire.TurnStatusFailed || t.Status == wire.TurnStatusCompleted || t.Status == wire.TurnStatusCancelled {
			ended = append(ended, t)
		}
	}
	sort.Slice(ended, func(i, j int) bool { return ended[i].CreatedAt.Before(ended[j].CreatedAt) })

	backfillAgentAt := func(msgs []PlainMessage, at time.Time) {
		for i := len(msgs) - 1; i >= 0 && msgs[i].From != "you"; i-- {
			if msgs[i].From == "agent" && msgs[i].At.IsZero() {
				msgs[i].At = at
				break
			}
		}
	}

	extraAfter := map[int][]PlainMessage{}
	var orphan []PlainMessage
	applyEnd := func(msgs *[]PlainMessage, t wire.Turn) {
		switch t.Status {
		case wire.TurnStatusFailed:
			msg := "The turn failed."
			if t.Failure != nil && t.Failure.Message != "" {
				msg = t.Failure.Message
			}
			*msgs = append(*msgs, PlainMessage{From: "failed", Text: msg, At: t.CompletedAt})
		case wire.TurnStatusCancelled:
			*msgs = append(*msgs, PlainMessage{From: "stopped", Text: "Stopped.", At: t.CompletedAt})
		}
		backfillAgentAt(*msgs, t.CompletedAt)
	}

	for _, t := range ended {
		tbIdx, hasTB := lastTurnSeg[t.TurnID]
		itemIdx, hasItem := lastItemSeg[t.TurnID]
		switch {
		case hasTB && (!hasItem || tbIdx >= itemIdx):
			applyEnd(&segs[tbIdx].msgs, t)
		case hasItem:
			if hasTB {
				backfillAgentAt(segs[tbIdx].msgs, t.CompletedAt)
			}
			var extra []PlainMessage
			applyEnd(&extra, t)
			extraAfter[itemIdx] = append(extraAfter[itemIdx], extra...)
		case t.TurnID == sess.LatestTerminalTurnID:
			applyEnd(&orphan, t)
		}
	}

	var out []PlainMessage
	for i, sg := range segs {
		out = append(out, sg.msgs...)
		if extra := extraAfter[i]; len(extra) > 0 {
			out = append(out, extra...)
		}
	}
	out = append(out, orphan...)
	return out
}
