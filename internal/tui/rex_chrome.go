package tui

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
)

const maxRexLabelBytes = 128

// rexChrome keeps the enclosing Rex window's label synced with the attached
// Barad session title when running in single-session embedded mode.
type rexChrome struct {
	enabled   bool
	lastTitle string
	run       func(title string) error
}

func newRexChrome(singleSession bool) rexChrome {
	if !singleSession || os.Getenv("REX_BLOCK") == "" {
		return rexChrome{}
	}
	bin := findRexBinary()
	if bin == "" {
		return rexChrome{}
	}
	return rexChrome{
		enabled: true,
		run: func(title string) error {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			return exec.CommandContext(ctx, bin, "window", "rename", "--", title).Run()
		},
	}
}

func findRexBinary() string {
	if dir := strings.TrimSpace(os.Getenv("REX_BIN_DIR")); dir != "" {
		candidate := filepath.Join(dir, "rex")
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate
		}
	}
	bin, err := exec.LookPath("rex")
	if err != nil {
		return ""
	}
	return bin
}

func sanitizeRexLabel(raw string) string {
	var b strings.Builder
	b.Grow(len(raw))
	for _, r := range raw {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			b.WriteByte(' ')
			continue
		}
		b.WriteRune(r)
	}
	clean := strings.Join(strings.Fields(b.String()), " ")
	if clean == "" {
		return "barad"
	}
	if len(clean) <= maxRexLabelBytes {
		return clean
	}
	n := 0
	for i := range clean {
		_, sz := utf8.DecodeRuneInString(clean[i:])
		if i+sz > maxRexLabelBytes {
			break
		}
		n = i + sz
	}
	if n == 0 {
		return "barad"
	}
	return strings.TrimSpace(clean[:n])
}

// sync emits a non-blocking tea.Cmd that renames the enclosing Rex window
// whenever the attached session's display title changes.
func (rc *rexChrome) sync(c *conversation) tea.Cmd {
	if !rc.enabled || rc.run == nil || c == nil || c.session.SessionID == "" {
		return nil
	}
	title := sanitizeRexLabel(sessionTitle(c.session))
	if title == "" || title == rc.lastTitle {
		return nil
	}
	rc.lastTitle = title
	run := rc.run
	return func() tea.Msg {
		_ = run(title)
		return nil
	}
}
