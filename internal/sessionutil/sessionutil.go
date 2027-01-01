// Package sessionutil holds small helpers shared by the CLI and TUI so
// formatting, path resolution, model display, and attachment validation stay
// consistent across both frontends.
package sessionutil

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/barad-io/barad/wire"
)

// WorkspaceAbsPath resolves a path argument to an absolute VM path: empty or "."
// resolves to "/workspace", relative paths resolve under "/workspace", and
// absolute paths are cleaned as-is.
func WorkspaceAbsPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" || p == "." {
		return "/workspace"
	}
	if strings.HasPrefix(p, "/") {
		return path.Clean(p)
	}
	return path.Clean("/workspace/" + p)
}

// ProjectOf returns s's project ID, defaulting to wire.DefaultProjectID.
func ProjectOf(s wire.Session) string {
	if p := strings.TrimSpace(s.ProjectID); p != "" {
		return p
	}
	return wire.DefaultProjectID
}

// IsArchived reports whether s has been archived.
func IsArchived(s wire.Session) bool {
	return !s.ArchivedAt.IsZero() || s.MachineStatus == wire.MachineStatusArchived
}

// OpenProjects returns the Default project first (preserving custom Default
// metadata if present in projects) followed by all non-closing projects,
// deduplicated by ProjectID.
func OpenProjects(projects []wire.Project) []wire.Project {
	out := []wire.Project{{ProjectID: wire.DefaultProjectID, Name: wire.DefaultProjectName}}
	seen := map[string]bool{wire.DefaultProjectID: true}
	for _, p := range projects {
		if p.ProjectID == wire.DefaultProjectID {
			out[0] = p
			continue
		}
		if seen[p.ProjectID] || !p.ClosingAt.IsZero() {
			continue
		}
		seen[p.ProjectID] = true
		out = append(out, p)
	}
	return out
}

func truncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	n := 0
	for i := range s {
		_, sz := utf8.DecodeRuneInString(s[i:])
		if i+sz > maxBytes {
			break
		}
		n = i + sz
	}
	return s[:n]
}

// CleanLabel strips control characters, collapses whitespace, and truncates
// UTF-8-safely to at most maxBytes bytes, returning "" when nothing remains.
func CleanLabel(raw string, maxBytes int) string {
	var b strings.Builder
	b.Grow(len(raw))
	for i := 0; i < len(raw); {
		r, sz := utf8.DecodeRuneInString(raw[i:])
		i += sz
		if r == utf8.RuneError && sz == 1 {
			continue
		}
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			b.WriteByte(' ')
			continue
		}
		b.WriteRune(r)
	}
	clean := strings.Join(strings.Fields(b.String()), " ")
	if clean == "" {
		return ""
	}
	return strings.TrimSpace(truncateUTF8(clean, maxBytes))
}

// SanitizeInput strips invalid UTF-8 and C0/DEL/C1 control characters while
// preserving ordinary spaces (including trailing spaces during interactive
// editing), and truncates UTF-8-safely to at most maxBytes bytes.
func SanitizeInput(raw string, maxBytes int) string {
	var b strings.Builder
	b.Grow(len(raw))
	for i := 0; i < len(raw); {
		r, sz := utf8.DecodeRuneInString(raw[i:])
		i += sz
		if r == utf8.RuneError && sz == 1 {
			continue
		}
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			if r == '\r' || r == '\n' || r == '\t' {
				b.WriteByte(' ')
			}
			continue
		}
		b.WriteRune(r)
	}
	return truncateUTF8(b.String(), maxBytes)
}

// SanitizeLabel strips control characters, collapses whitespace, applies
// fallback when empty, and truncates UTF-8-safely to at most maxBytes bytes.
func SanitizeLabel(raw, fallback string, maxBytes int) string {
	if clean := CleanLabel(raw, maxBytes); clean != "" {
		return clean
	}
	if clean := CleanLabel(fallback, maxBytes); clean != "" {
		return clean
	}
	return "barad"
}

// DisplayModel formats a session's model, showing "default (<resolved>)" when
// using the harness default and the resolved model name is known from agents.
func DisplayModel(s wire.Session, agents []wire.AgentSpec) string {
	m := strings.TrimSpace(s.Model)
	if m != "" && !strings.EqualFold(m, "default") {
		return m
	}
	hid := s.HarnessID()
	for _, ag := range agents {
		if strings.EqualFold(ag.ID, hid) {
			if resolved := ResolvedDefaultModel(ag); resolved != "" {
				return "default (" + resolved + ")"
			}
			break
		}
	}
	return "default"
}

// TimeZone returns the local IANA time zone name, or "UTC" when unknown.
func TimeZone() string {
	if tz := time.Local.String(); tz != "Local" {
		return tz
	}
	return "UTC"
}

// RandomID returns prefix followed by n random hex-encoded bytes.
func RandomID(prefix string, n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return prefix + hex.EncodeToString(b)
}

// Activity returns the timestamp that orders a session: the latest real user
// prompt or terminal turn, falling back to CreatedAt for new sessions. Internal
// server mutations (UpdatedAt) never reorder sessions.
func Activity(s wire.Session) time.Time {
	t := s.CreatedAt
	for _, u := range []time.Time{s.LatestTerminalTurnAt, s.LatestUserPromptAt} {
		if u.After(t) {
			t = u
		}
	}
	return t
}

// ResolvedDefaultModel returns the concrete default model label/ID for a
// harness from GET /agents when available (either a non-"default" DefaultModel
// or the first concrete live-discovered model in Models).
func ResolvedDefaultModel(ag wire.AgentSpec) string {
	if dm := strings.TrimSpace(ag.DefaultModel); dm != "" && !strings.EqualFold(dm, "default") {
		for _, m := range ag.Models {
			if m.ID == dm {
				if m.Label != "" {
					return m.Label
				}
				return m.ID
			}
		}
		return dm
	}
	for _, m := range ag.Models {
		id := strings.ToLower(strings.TrimSpace(m.ID))
		if id == "" || id == "default" || id == "opus" || id == "sonnet" || id == "haiku" || id == "fable" {
			continue
		}
		if m.Label != "" {
			return m.Label
		}
		return m.ID
	}
	return ""
}

// Money formats nanodollars as a signed US dollar string (e.g. "$12.50", "-$0.05").
func Money(nanos int64) string {
	sign := ""
	if nanos < 0 {
		sign, nanos = "-", -nanos
	}
	return fmt.Sprintf("%s$%.2f", sign, float64(nanos)/1e9)
}

// Tokens formats a token count compactly (e.g. "12.4K", "3.1M", "1.2B").
func Tokens(n int64) string {
	switch {
	case n >= 1e9:
		return fmt.Sprintf("%.1fB", float64(n)/1e9)
	case n >= 1e6:
		return fmt.Sprintf("%.1fM", float64(n)/1e6)
	case n >= 1e3:
		return fmt.Sprintf("%.1fK", float64(n)/1e3)
	}
	return fmt.Sprint(n)
}

// Attachment is an image or UTF-8 text file queued with a prompt.
type Attachment struct {
	Name      string
	MediaType string
	Data      []byte
}

// IsImage reports whether mediaType is one of Barad's accepted image MIME types.
func IsImage(mediaType string) bool {
	return mediaType == "image/png" || mediaType == "image/jpeg" || mediaType == "image/webp" || mediaType == "image/gif"
}

// CleanPastedPath normalizes a drag-dropped or pasted local file path.
func CleanPastedPath(p string) string {
	p = strings.TrimSpace(p)
	p = strings.Trim(p, `"'`)
	p = strings.ReplaceAll(p, `\ `, " ")
	p = strings.TrimPrefix(p, "file://")
	return p
}

// ReadAttachment reads a local file as an image or UTF-8 text attachment,
// enforcing per-file byte limits.
func ReadAttachment(p string) (Attachment, error) {
	info, err := os.Stat(p)
	if err != nil {
		return Attachment{}, err
	}
	if info.IsDir() {
		return Attachment{}, errors.New("not a file")
	}
	if info.Size() > wire.PromptMediaMaximumBytes {
		return Attachment{}, fmt.Errorf("%s is larger than %d MB", filepath.Base(p), wire.PromptMediaMaximumBytes>>20)
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return Attachment{}, err
	}
	name := filepath.Base(p)
	mt := http.DetectContentType(data)
	if !IsImage(mt) {
		if ext := mime.TypeByExtension(filepath.Ext(p)); IsImage(ext) {
			mt = ext
		} else if utf8.Valid(data) {
			if len(data) > wire.PromptTextMaximumBytes {
				return Attachment{}, fmt.Errorf("%s is larger than %d MB of text", name, wire.PromptTextMaximumBytes>>20)
			}
			mt = wire.PromptTextType
		} else {
			return Attachment{}, fmt.Errorf("%s is neither an image (PNG, JPEG, WebP, GIF) nor text; put it in the workspace with `barad files put`", name)
		}
	}
	return Attachment{Name: name, MediaType: mt, Data: data}, nil
}

// ValidateAttachments enforces Barad's per-message attachment count and total size caps.
func ValidateAttachments(files []Attachment) error {
	if len(files) > wire.PromptMediaMaximumItems {
		return fmt.Errorf("a message takes at most %d files", wire.PromptMediaMaximumItems)
	}
	total := 0
	for _, f := range files {
		total += len(f.Data)
	}
	if total > wire.PromptMediaMaximumTotalBytes {
		return fmt.Errorf("a message's files take at most %d MB together", wire.PromptMediaMaximumTotalBytes>>20)
	}
	return nil
}
