package api

import (
	"context"
	"errors"
	"io"

	"github.com/barad-io/barad/wire"
	jinn "usejinn.com/go"
)

// End-to-end encrypted workspace file access over Jinn's blind /pipe relay,
// backed by one persistent jinn.FilesClient per session.

func (c *Client) filesClientFor(sessionID string) *jinn.FilesClient {
	c.filesMu.Lock()
	defer c.filesMu.Unlock()
	if c.files == nil {
		c.files = map[string]*jinn.FilesClient{}
	}
	fc := c.files[sessionID]
	if fc == nil {
		fc = jinn.NewFilesClient(func(ctx context.Context) (*jinn.E2EPipe, error) {
			return c.DialPipe(ctx, sessionID, "files", nil)
		})
		c.files[sessionID] = fc
	}
	return fc
}

func mapFilesError(err error) error {
	var je *jinn.Error
	if errors.As(err, &je) {
		return &Error{Status: je.Status, Code: je.Code, Message: je.Message}
	}
	return err
}

// CloseFiles closes any cached E2E files pipe for sessionID, releasing the VM lease.
func (c *Client) CloseFiles(ctx context.Context, sessionID string) {
	c.filesMu.Lock()
	fc := c.files[sessionID]
	delete(c.files, sessionID)
	c.filesMu.Unlock()
	if fc != nil {
		_ = fc.Close(ctx)
	}
}

// CloseAllFiles closes all cached E2E files pipes.
func (c *Client) CloseAllFiles(ctx context.Context) {
	c.filesMu.Lock()
	all := c.files
	c.files = nil
	c.filesMu.Unlock()
	for _, fc := range all {
		_ = fc.Close(ctx)
	}
}

// ListFiles lists one page of entries in absDir on the session's VM.
func (c *Client) ListFiles(ctx context.Context, sessionID, absDir, cursor string) (*wire.FileList, error) {
	res, err := c.filesClientFor(sessionID).List(ctx, absDir, cursor, 0)
	if err != nil {
		return nil, mapFilesError(err)
	}
	entries := make([]wire.FileEntry, len(res.Entries))
	for i, e := range res.Entries {
		entries[i] = wire.FileEntry{Name: e.Name, Type: e.Type, Size: e.Size, Target: e.Target}
	}
	return &wire.FileList{Entries: entries, NextCursor: res.NextCursor}, nil
}

// ReadFile opens an E2E decrypted stream for absPath on the session's VM.
func (c *Client) ReadFile(ctx context.Context, sessionID, absPath string, maxBytes int64) (io.ReadCloser, error) {
	rc, err := c.filesClientFor(sessionID).Read(ctx, absPath, 0, maxBytes)
	if err != nil {
		return nil, mapFilesError(err)
	}
	return rc, nil
}

// WriteFile streams size bytes from body to absPath on the session's VM over E2E /pipe.
func (c *Client) WriteFile(ctx context.Context, sessionID, absPath string, body io.ReadSeeker, size int64, overwrite bool) error {
	return mapFilesError(c.filesClientFor(sessionID).Write(ctx, absPath, body, size, overwrite))
}
