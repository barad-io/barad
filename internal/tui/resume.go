package tui

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
)

// resumeTracker emits Rex Program Resume Protocol (OSC 7577) reports so Rex
// can restore the exact currently-attached Barad session across server restarts
// — even when barad was launched without arguments or switched sessions in-place.
//
// Spec: https://www.superlogical.com/rex/docs/build/program-resume
type resumeTracker struct {
	token         string
	tokenLoaded   bool
	pid           int
	program       string
	singleSession bool
	now           func() time.Time
	lastSessionID string
	lastTime      int64
}

func (rt *resumeTracker) init() {
	if !rt.tokenLoaded {
		rt.token = os.Getenv("OSC7577_TOKEN")
		rt.tokenLoaded = true
	}
	if rt.pid == 0 {
		rt.pid = os.Getpid()
	}
	if rt.now == nil {
		rt.now = time.Now
	}
	if rt.program == "" {
		rt.program = "barad"
	}
}

func validResumeArg(s string) bool {
	if !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if r <= 0x1F || r == 0x7F || (r >= 0x80 && r <= 0x9F) {
			return false
		}
	}
	return true
}

func (rt *resumeTracker) nextTime() int64 {
	ts := rt.now().Unix()
	if ts < 1 {
		ts = 1
	}
	if ts < rt.lastTime {
		ts = rt.lastTime
	}
	rt.lastTime = ts
	return ts
}

func (rt *resumeTracker) sign(body string) string {
	sum := sha256.Sum256([]byte(body + ":" + rt.token))
	return "\x1b]7577;" + body + ":mac=" + hex.EncodeToString(sum[:]) + "\x1b\\"
}

// report builds an OSC 7577 sequence to resume `barad <sessionID>`.
// Returns "" if OSC 7577 is unsupported (no OSC7577_TOKEN) or unchanged.
func (rt *resumeTracker) report(sessionID string) string {
	rt.init()
	if rt.token == "" || sessionID == "" {
		return ""
	}
	if !validResumeArg(sessionID) || strings.HasPrefix(sessionID, "-") {
		return rt.clearSeq()
	}
	if sessionID == rt.lastSessionID {
		return ""
	}
	parts := []string{base64.StdEncoding.EncodeToString([]byte(rt.program))}
	if rt.singleSession {
		parts = append(parts, base64.StdEncoding.EncodeToString([]byte("--single")))
	}
	parts = append(parts, base64.StdEncoding.EncodeToString([]byte(sessionID)))
	argv := strings.Join(parts, ",")
	body := fmt.Sprintf("pid=%d:time=%d:argv=%s", rt.pid, rt.nextTime(), argv)
	rt.lastSessionID = sessionID
	return rt.sign(body)
}

func (rt *resumeTracker) clearSeq() string {
	rt.init()
	if rt.token == "" || rt.lastSessionID == "" {
		return ""
	}
	rt.lastSessionID = ""
	body := fmt.Sprintf("pid=%d:time=%d:clear=1", rt.pid, rt.nextTime())
	return rt.sign(body)
}

// emit returns a tea.Raw command reporting the attached session for OSC 7577.
func (rt *resumeTracker) emit(c *conversation) tea.Cmd {
	if c == nil || c.session.SessionID == "" {
		return nil
	}
	seq := rt.report(c.session.SessionID)
	if seq == "" {
		return nil
	}
	return tea.Raw(seq)
}

// clear emits an OSC 7577 clear report on exit or detach.
func (rt *resumeTracker) clear() tea.Cmd {
	seq := rt.clearSeq()
	if seq == "" {
		return nil
	}
	return tea.Raw(seq)
}
