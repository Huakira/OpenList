package native

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const uploadFinishTimeout = 30 * time.Minute

type uploadJob struct {
	placeholder string
	albumID     string
	name        string
	oldID       string
	stagedPath  string
	done        chan struct{}
}

type clientWriteState struct {
	client  *Client
	mu      sync.Mutex
	queueMu sync.Mutex
	queue   []*uploadJob
	running bool
}

func (c *Client) writeState() *clientWriteState {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.write == nil {
		c.write = &clientWriteState{client: c}
	}
	return c.write
}

func (s *clientWriteState) enqueue(job *uploadJob) {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	s.queue = append(s.queue, job)
	if !s.running {
		s.running = true
		go s.run()
	}
}

func (s *clientWriteState) run() {
	for {
		s.queueMu.Lock()
		if len(s.queue) == 0 {
			s.running = false
			s.queueMu.Unlock()
			return
		}
		job := s.queue[0]
		s.queueMu.Unlock()
		s.finish(job)
		s.queueMu.Lock()
		s.queue = s.queue[1:]
		close(job.done)
		s.queueMu.Unlock()
	}
}

func (s *clientWriteState) pending() []*uploadJob {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	return append([]*uploadJob(nil), s.queue...)
}

// WaitUploads waits for uploads accepted so far to finish. It does not wait for
// uploads enqueued after the call began and is safe to use during shutdown.
func (c *Client) WaitUploads(ctx context.Context) error {
	for _, job := range c.writeState().pending() {
		select {
		case <-job.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func (c *Client) setUploadStatus(id, status, stagedPath string) error {
	c.index.mu.Lock()
	defer c.index.mu.Unlock()
	_, err := c.index.db.Exec("UPDATE assets SET status=?, staged_path=? WHERE id=?", status, stagedPath, id)
	return err
}

// claimUploadName makes the placeholder visible under the requested name. For
// overwrite it transfers the old display-name row to the placeholder atomically.
func (c *Client) claimUploadName(parent, placeholder, name, oldID string) error {
	c.index.mu.Lock()
	defer c.index.mu.Unlock()
	tx, err := c.index.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec("DELETE FROM names WHERE dir_key=? AND asset_id=?", parent, placeholder); err != nil {
		return err
	}
	if oldID != "" {
		if _, err := tx.Exec("UPDATE names SET asset_id=? WHERE dir_key=? AND asset_id=?", placeholder, parent, oldID); err != nil {
			return err
		}
	}
	if _, err := tx.Exec("INSERT OR IGNORE INTO names (dir_key, asset_id, display) VALUES (?,?,?)", parent, placeholder, name); err != nil {
		return err
	}
	return tx.Commit()
}

func (c *Client) Put(ctx context.Context, parentID, name string, reader io.Reader, size int64, progress func(done, total int64)) (Entry, error) {
	if err := c.writable(); err != nil {
		return Entry{}, err
	}
	state := c.writeState()
	state.mu.Lock()
	defer state.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return Entry{}, err
	}
	kind, albumID, err := c.kind(parentID)
	if err != nil {
		return Entry{}, err
	}
	if kind != kindAll && kind != kindAlbum {
		return Entry{}, writeError(ErrForbidden, "cannot upload into %q", parentID)
	}
	if albumID != "" {
		if err := c.needAlbum(albumID); err != nil {
			return Entry{}, err
		}
	}
	if err := validateFileName(name); err != nil {
		return Entry{}, err
	}
	if _, err := c.writer(); err != nil {
		return Entry{}, err
	}
	oldID := ""
	entries, err := c.index.List(parentID)
	if err != nil {
		return Entry{}, err
	}
	for _, entry := range entries {
		if entry.Name == name {
			oldID, err = parseFileID(entry.ID)
			if err != nil {
				return Entry{}, writeError(ErrInvalid, "%v", err)
			}
			if err := c.needAsset(oldID); err != nil {
				return Entry{}, err
			}
			break
		}
	}

	stagingDir := filepath.Join(c.cfg.DataDir, "staging")
	if err := os.MkdirAll(stagingDir, 0o700); err != nil {
		return Entry{}, err
	}
	staged, err := os.CreateTemp(stagingDir, "pending-*")
	if err != nil {
		return Entry{}, err
	}
	placeholder := filepath.Base(staged.Name())
	stagedPath := staged.Name()
	keepStaged := false
	defer func() {
		staged.Close()
		if !keepStaged {
			_ = os.Remove(stagedPath)
		}
	}()
	written, copyErr := copyWithProgress(staged, reader, size, progress)
	closeErr := staged.Close()
	if copyErr != nil {
		return Entry{}, copyErr
	}
	if closeErr != nil {
		return Entry{}, closeErr
	}
	now := time.Now().UTC()
	asset := assetRecord{
		ID: placeholder, Filename: name, Size: written,
		Created: now, Modified: now, ItemType: "image",
	}
	if err := c.index.PutAsset(asset, "processing"); err != nil {
		return Entry{}, err
	}
	if err := c.setUploadStatus(placeholder, "processing", stagedPath); err != nil {
		return Entry{}, err
	}
	if err := c.index.Own("asset", placeholder); err != nil {
		return Entry{}, err
	}
	if albumID != "" {
		if err := c.index.AddMember(albumID, placeholder); err != nil {
			return Entry{}, err
		}
	}
	if err := c.claimUploadName(parentID, placeholder, name, oldID); err != nil {
		return Entry{}, err
	}
	keepStaged = true
	state.enqueue(&uploadJob{
		placeholder: placeholder, albumID: albumID,
		name: name, oldID: oldID, stagedPath: stagedPath, done: make(chan struct{}),
	})
	return Entry{
		ID: "f|" + parentID + "|" + placeholder, Name: name, Size: written,
		Modified: now, Created: now, Status: "processing",
	}, nil
}

func copyWithProgress(dst io.Writer, src io.Reader, total int64, progress func(done, total int64)) (int64, error) {
	buf := make([]byte, 64<<10)
	var done int64
	for {
		n, readErr := src.Read(buf)
		if n > 0 {
			written, writeErr := dst.Write(buf[:n])
			done += int64(written)
			if progress != nil {
				progress(done, total)
			}
			if writeErr != nil {
				return done, writeErr
			}
			if written != n {
				return done, io.ErrShortWrite
			}
		}
		if readErr == io.EOF {
			return done, nil
		}
		if readErr != nil {
			return done, readErr
		}
	}
}

type uploadTarget struct {
	albumID string
}

func (c *Client) overwriteTargets(job *uploadJob) ([]uploadTarget, bool, bool, error) {
	if job.oldID == "" {
		if job.albumID != "" {
			return []uploadTarget{{albumID: job.albumID}}, false, false, nil
		}
		return nil, false, false, nil
	}
	old, ok := c.index.Asset(job.oldID)
	if !ok {
		return nil, false, false, writeError(ErrNotFound, "asset %q", job.oldID)
	}
	albums, err := c.index.AlbumsOf(job.oldID)
	if err != nil {
		return nil, false, false, err
	}
	archiveID := ""
	if archive, ok := c.index.AlbumByName(archiveAlbum, ""); ok {
		archiveID = archive.ID
	}
	var targets []uploadTarget
	seen := make(map[string]bool, len(albums)+1)
	for _, id := range albums {
		if id == archiveID || seen[id] {
			continue
		}
		if err := c.needAlbum(id); err != nil {
			return nil, false, false, err
		}
		targets = append(targets, uploadTarget{albumID: id})
		seen[id] = true
	}
	if job.albumID != "" && !seen[job.albumID] {
		if err := c.needAlbum(job.albumID); err != nil {
			return nil, false, false, err
		}
		targets = append(targets, uploadTarget{albumID: job.albumID})
	}
	return targets, old.Favorite, old.Hidden, nil
}

func (s *clientWriteState) finish(job *uploadJob) {
	ctx, cancel := context.WithTimeout(context.Background(), uploadFinishTimeout)
	defer cancel()
	s.finishWithContext(ctx, job)
}

func (s *clientWriteState) finishWithContext(ctx context.Context, job *uploadJob) {
	c := s.client
	s.mu.Lock()
	defer s.mu.Unlock()
	currentID := job.placeholder
	fail := func(err error) {
		_ = c.setUploadStatus(currentID, "failed", job.stagedPath)
	}
	targets, favorite, hidden, err := c.overwriteTargets(job)
	if err != nil {
		fail(err)
		return
	}
	w, err := c.writer()
	if err != nil {
		fail(err)
		return
	}
	staged, err := os.Open(job.stagedPath)
	if err != nil {
		fail(err)
		return
	}
	info, err := staged.Stat()
	if err != nil {
		staged.Close()
		fail(err)
		return
	}
	rec, err := w.Upload(ctx, staged, job.name, info.Size())
	staged.Close()
	if err != nil {
		fail(backendWriteError("upload asset", err))
		return
	}
	if err := c.index.ReplaceAssetID(job.placeholder, rec); err != nil {
		fail(err)
		return
	}
	currentID = rec.ID
	if err := c.index.Own("asset", rec.ID); err != nil {
		fail(err)
		return
	}
	for _, target := range targets {
		if err := w.AddToAlbum(ctx, rec.ID, target.albumID); err != nil {
			fail(backendWriteError("restore uploaded asset to album", err))
			return
		}
		if err := c.index.AddMember(target.albumID, rec.ID); err != nil {
			fail(err)
			return
		}
	}
	if favorite {
		if err := w.SetFlag(ctx, rec.ID, "favorite", true); err != nil {
			fail(backendWriteError("restore favorite flag", err))
			return
		}
		if err := c.index.SetFlag(rec.ID, "favorite", true); err != nil {
			fail(err)
			return
		}
	}
	if hidden {
		if err := w.SetFlag(ctx, rec.ID, "hidden", true); err != nil {
			fail(backendWriteError("restore hidden flag", err))
			return
		}
		if err := c.index.SetFlag(rec.ID, "hidden", true); err != nil {
			fail(err)
			return
		}
	}
	if job.oldID != "" {
		if err := c.archiveAsset(ctx, w, job.oldID); err != nil {
			fail(err)
			return
		}
		for _, target := range targets {
			if err := w.RemoveFromAlbum(ctx, job.oldID, target.albumID); err != nil {
				fail(backendWriteError("remove overwritten asset from album", err))
				return
			}
			if err := c.index.RemoveMember(target.albumID, job.oldID); err != nil {
				fail(err)
				return
			}
		}
	}
	if err := c.setUploadStatus(currentID, "ready", ""); err != nil {
		fail(err)
		return
	}
	// Cleanup is best-effort after a successful upload. If unlink fails, keep
	// the staged copy for inspection without marking the remote asset failed.
	_ = os.Remove(job.stagedPath)
}
