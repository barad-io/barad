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

	"github.com/barad-io/barad/internal/sessionutil"
)

const maxRexLabelBytes = 128

// rexChrome keeps the enclosing Rex window's label and project section synced
// with the attached Barad session when running in single-session embedded mode.
type rexChrome struct {
	enabled       bool
	lastTitle     string
	lastProjectID string
	run           func(title string) error
	move          func(sessionID string) error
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
		move: func(sessionID string) error {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			return exec.CommandContext(ctx, bin, "do", "barad_switch", "session="+sessionID, "focus=false").Run()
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
// whenever the session title changes, and reconciles its Rex project section
// whenever the session's project changes after initial attach.
func (rc *rexChrome) sync(c *conversation) tea.Cmd {
	if !rc.enabled || c == nil || c.session.SessionID == "" {
		return nil
	}
	title := sanitizeRexLabel(sessionTitle(c.session))
	pid := sessionutil.ProjectOf(c.session)

	var needRename bool
	if rc.run != nil && title != "" && title != rc.lastTitle {
		rc.lastTitle = title
		needRename = true
	}

	var needMove bool
	if rc.lastProjectID == "" {
		rc.lastProjectID = pid
	} else if pid != rc.lastProjectID {
		rc.lastProjectID = pid
		if rc.move != nil {
			needMove = true
		}
	}

	if !needRename && !needMove {
		return nil
	}
	sid := c.session.SessionID
	run := rc.run
	move := rc.move
	return func() tea.Msg {
		if needMove {
			_ = move(sid)
		}
		if needRename {
			_ = run(title)
		}
		return nil
	}
}
