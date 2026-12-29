package native

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func waitForUploadStart(t *testing.T, started <-chan struct{}) {
	t.Helper()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("background upload did not start")
	}
}

func releaseUpload(gate chan struct{}) func() {
	var once sync.Once
	return func() { once.Do(func() { close(gate) }) }
}

func waitWriteUploads(t *testing.T, c *Client) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.WaitUploads(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestPutReturnsProcessingPlaceholderThenCompletes(t *testing.T) {
	c, writer := newWriteClient(t, false, false)
	seedWriteFixture(t, c)
	writer.uploadStart = make(chan struct{})
	writer.uploadGate = make(chan struct{})
	release := releaseUpload(writer.uploadGate)
	t.Cleanup(release)
	progressTotal := int64(-1)
	entry, err := c.Put(context.Background(), "album:A", "new.jpg", strings.NewReader("hello"), 5, func(done, total int64) {
		if total != 5 || done > total {
			t.Fatalf("progress = %d/%d", done, total)
		}
		progressTotal = total
	})
	if err != nil {
		t.Fatal(err)
	}
	waitForUploadStart(t, writer.uploadStart)
	if entry.Status != "processing" || strings.Contains(entry.ID, "uploaded") || entry.Size != 5 {
		t.Fatalf("accepted entry = %#v", entry)
	}
	if progressTotal != 5 {
		t.Fatalf("progress total = %d", progressTotal)
	}
	placeholder := strings.TrimPrefix(entry.ID, "f|album:A|")
	if _, ok := c.index.Asset(placeholder); !ok {
		t.Fatal("placeholder missing while upload is blocked")
	}
	entries := listTestDir(t, c.index, "album:A")
	if len(entries) != 2 || entries[1].ID != entry.ID || entries[1].Name != "new.jpg" {
		t.Fatalf("placeholder listing = %#v", entries)
	}
	release()
	waitWriteUploads(t, c)
	if _, ok := c.index.Asset(placeholder); ok {
		t.Fatal("placeholder survived upload")
	}
	remote := writer.assets["uploaded1"]
	if remote.Filename != "new.jpg" || remote.Size != 5 {
		t.Fatalf("uploaded record = %#v", remote)
	}
	if a, ok := c.index.Asset("uploaded1"); !ok || a.Status != "ready" || a.Filename != "new.jpg" || a.Size != 5 {
		t.Fatalf("completed index asset = %#v, %v", a, ok)
	}
	entries = listTestDir(t, c.index, "album:A")
	if len(entries) != 2 || entries[1].ID != "f|album:A|uploaded1" || entries[1].Name != "new.jpg" || entries[1].Status != "ready" {
		t.Fatalf("completed listing = %#v", entries)
	}
	if _, ok := c.index.AlbumByName(archiveAlbum, ""); ok {
		t.Fatal("new upload unexpectedly created archive album")
	}
	if files, _ := os.ReadDir(filepath.Join(c.cfg.DataDir, "staging")); len(files) != 0 {
		t.Fatalf("successful upload left staged files: %#v", files)
	}
}

func TestPutOverwriteRestoresAlbumsFlagsAndArchivesOldAsset(t *testing.T) {
	c, writer := newWriteClient(t, false, false)
	seedWriteFixture(t, c)
	old := testAsset("a1", "one.jpg")
	old.Favorite, old.Hidden = true, true
	if err := c.index.PutAsset(old, "ready"); err != nil {
		t.Fatal(err)
	}
	if err := c.index.AddMember("B", "a1"); err != nil {
		t.Fatal(err)
	}
	entry, err := c.Put(context.Background(), "album:A", "one.jpg", strings.NewReader("replacement"), 11, nil)
	if err != nil {
		t.Fatal(err)
	}
	waitWriteUploads(t, c)
	if _, ok := c.index.Asset("uploaded1"); !ok {
		t.Fatalf("replacement missing, calls=%#v", writer.calls)
	}
	newAsset, _ := c.index.Asset("uploaded1")
	if !newAsset.Favorite || !newAsset.Hidden {
		t.Fatalf("overwritten flags not restored: %#v", newAsset)
	}
	albums, _ := c.index.AlbumsOf("uploaded1")
	if len(albums) != 2 {
		t.Fatalf("replacement memberships = %#v", albums)
	}
	for _, id := range []string{"A", "B"} {
		found := false
		for _, album := range albums {
			found = found || album == id
		}
		if !found {
			t.Fatalf("replacement missing from %s: %#v", id, albums)
		}
	}
	archive, ok := c.index.AlbumByName(archiveAlbum, "")
	if !ok {
		t.Fatal("overwrite did not create archive")
	}
	members, _ := c.index.AlbumAssets(archive.ID)
	if len(members) != 1 || members[0].ID != "a1" {
		t.Fatalf("old asset archive membership = %#v", members)
	}
	if albums, _ := c.index.AlbumsOf("a1"); len(albums) != 1 || albums[0] != archive.ID {
		t.Fatalf("old asset memberships = %#v", albums)
	}
	for _, dir := range []string{"album:A", "album:B"} {
		entries := listTestDir(t, c.index, dir)
		for _, e := range entries {
			if e.Name == "one.jpg" && (e.ID != "f|"+dir+"|uploaded1" || e.Status != "ready") {
				t.Fatalf("overwrite name in %s = %#v", dir, e)
			}
		}
	}
	if _, ok := c.index.Asset(strings.TrimPrefix(entry.ID, "f|album:A|")); ok {
		t.Fatal("overwrite placeholder remains")
	}
	joined := strings.Join(writer.calls, ",")
	archiveCall := strings.Index(joined, "add:a1:"+archive.ID)
	removeCall := strings.Index(joined, "remove:a1:A")
	if archiveCall < 0 || removeCall < archiveCall {
		t.Fatalf("old asset was removed before archiving: %#v", writer.calls)
	}
}

func TestPutFailureKeepsStagedFileAndMarksPlaceholderFailed(t *testing.T) {
	c, writer := newWriteClient(t, false, false)
	seedWriteFixture(t, c)
	writer.uploadErr = errors.New("upload rejected")
	entry, err := c.Put(context.Background(), "all", "failed.jpg", strings.NewReader("keep me"), 7, nil)
	if err != nil {
		t.Fatal(err)
	}
	placeholder := strings.TrimPrefix(entry.ID, "f|all|")
	waitWriteUploads(t, c)
	asset, ok := c.index.Asset(placeholder)
	if !ok || asset.Status != "failed" {
		t.Fatalf("failed placeholder = %#v, %v", asset, ok)
	}
	c.index.mu.Lock()
	var staged string
	err = c.index.db.QueryRow("SELECT staged_path FROM assets WHERE id=?", placeholder).Scan(&staged)
	c.index.mu.Unlock()
	if err != nil || staged == "" {
		t.Fatalf("failed staged path = %q, %v", staged, err)
	}
	data, err := os.ReadFile(staged)
	if err != nil || string(data) != "keep me" {
		t.Fatalf("staged bytes = %q, %v", data, err)
	}
	if entries := listTestDir(t, c.index, "all"); len(entries) != 3 {
		t.Fatalf("failed upload listing = %#v", entries)
	}
}

func TestPutReplaceAssetIDFailureMarksPlaceholderFailed(t *testing.T) {
	c, writer := newWriteClient(t, false, false)
	seedWriteFixture(t, c)
	if _, err := c.index.db.Exec(`CREATE TRIGGER fail_upload_replace
		BEFORE INSERT ON assets WHEN NEW.id = 'uploaded1'
		BEGIN SELECT RAISE(ABORT, 'replace failed'); END`); err != nil {
		t.Fatal(err)
	}
	entry, err := c.Put(context.Background(), "all", "replace-failed.jpg", strings.NewReader("keep me"), 7, nil)
	if err != nil {
		t.Fatal(err)
	}
	placeholder := strings.TrimPrefix(entry.ID, "f|all|")
	waitWriteUploads(t, c)
	asset, ok := c.index.Asset(placeholder)
	if !ok || asset.Status != "failed" {
		t.Fatalf("failed placeholder = %#v, %v", asset, ok)
	}
	if _, ok := c.index.Asset("uploaded1"); ok {
		t.Fatal("failed replacement was indexed")
	}
	status, stagedPath, ok := c.index.UploadStatus(placeholder)
	if !ok || status != "failed" || stagedPath == "" {
		t.Fatalf("failed upload status = %q, %q, %v", status, stagedPath, ok)
	}
	data, err := os.ReadFile(stagedPath)
	if err != nil || string(data) != "keep me" {
		t.Fatalf("staged bytes = %q, %v", data, err)
	}
	if entries := listTestDir(t, c.index, "all"); len(entries) != 3 || entries[2].ID != entry.ID || entries[2].Status != "failed" {
		t.Fatalf("failed replacement listing = %#v", entries)
	}
	if writer.assets["uploaded1"].Filename != "replace-failed.jpg" {
		t.Fatalf("remote upload = %#v", writer.assets["uploaded1"])
	}
}

type uploadContextWriter struct {
	*fakePhotoWriter
	upload func(context.Context, io.Reader, string, int64) (assetRecord, error)
}

func (w *uploadContextWriter) Upload(ctx context.Context, body io.Reader, name string, size int64) (assetRecord, error) {
	return w.upload(ctx, body, name, size)
}

func TestPutBackgroundUploadUsesBoundedContext(t *testing.T) {
	c, writer := newWriteClient(t, false, false)
	seedWriteFixture(t, c)
	deadlines := make(chan time.Duration, 1)
	c.backend = &uploadContextWriter{
		fakePhotoWriter: writer,
		upload: func(ctx context.Context, body io.Reader, name string, size int64) (assetRecord, error) {
			deadline, ok := ctx.Deadline()
			if !ok {
				return assetRecord{}, errors.New("upload context has no deadline")
			}
			deadlines <- time.Until(deadline)
			return writer.Upload(ctx, body, name, size)
		},
	}
	entry, err := c.Put(context.Background(), "all", "bounded.jpg", strings.NewReader("hello"), 5, nil)
	if err != nil {
		t.Fatal(err)
	}
	waitWriteUploads(t, c)
	select {
	case remaining := <-deadlines:
		if remaining <= 29*time.Minute || remaining > uploadFinishTimeout {
			t.Fatalf("upload deadline remaining = %v, want approximately %v", remaining, uploadFinishTimeout)
		}
	default:
		t.Fatal("upload did not observe a deadline")
	}
	placeholder := strings.TrimPrefix(entry.ID, "f|all|")
	if asset, ok := c.index.Asset("uploaded1"); !ok || asset.Status != "ready" {
		t.Fatalf("completed asset = %#v, %v", asset, ok)
	}
	if _, ok := c.index.Asset(placeholder); ok {
		t.Fatal("placeholder survived bounded upload")
	}
}

func TestBackgroundUploadContextCancellationAndTimeout(t *testing.T) {
	for _, tc := range []struct {
		name    string
		timeout bool
	}{
		{name: "cancellation"},
		{name: "timeout", timeout: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, writer := newWriteClient(t, false, false)
			seedWriteFixture(t, c)
			stagedPath := filepath.Join(c.cfg.DataDir, "staging", "pending-context")
			if err := os.MkdirAll(filepath.Dir(stagedPath), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(stagedPath, []byte("keep me"), 0o600); err != nil {
				t.Fatal(err)
			}
			const placeholder = "pending-context"
			if err := c.index.PutAsset(assetRecord{ID: placeholder, Filename: "context.jpg", Size: 7, ItemType: "image"}, "processing"); err != nil {
				t.Fatal(err)
			}
			if err := c.setUploadStatus(placeholder, "processing", stagedPath); err != nil {
				t.Fatal(err)
			}
			started := make(chan struct{})
			c.backend = &uploadContextWriter{
				fakePhotoWriter: writer,
				upload: func(ctx context.Context, _ io.Reader, _ string, _ int64) (assetRecord, error) {
					close(started)
					<-ctx.Done()
					return assetRecord{}, ctx.Err()
				},
			}
			ctx, cancel := context.WithCancel(context.Background())
			if tc.timeout {
				cancel()
				ctx, cancel = context.WithTimeout(context.Background(), 20*time.Millisecond)
			}
			defer cancel()
			state := &clientWriteState{client: c}
			done := make(chan struct{})
			go func() {
				state.finishWithContext(ctx, &uploadJob{placeholder: placeholder, name: "context.jpg", stagedPath: stagedPath})
				close(done)
			}()
			if !tc.timeout {
				waitForUploadStart(t, started)
				cancel()
			}
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("background upload ignored context cancellation")
			}
			status, retainedPath, ok := c.index.UploadStatus(placeholder)
			if !ok || status != "failed" || retainedPath != stagedPath {
				t.Fatalf("interrupted upload status = %q, %q, %v", status, retainedPath, ok)
			}
			data, err := os.ReadFile(retainedPath)
			if err != nil || string(data) != "keep me" {
				t.Fatalf("interrupted staged bytes = %q, %v", data, err)
			}
			if err := ctx.Err(); err == nil {
				t.Fatal("test context was not interrupted")
			}
		})
	}
}

func TestPutValidationAndWhitelist(t *testing.T) {
	c, writer := newWriteClient(t, false, false)
	seedWriteFixture(t, c)
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		parent string
		file   string
		want   error
	}{
		{"foreign album", "album:foreign", "new.jpg", ErrForbidden},
		{"smart parent", "smart:Favorites", "new.jpg", ErrForbidden},
		{"deleted parent", "deleted", "new.jpg", ErrForbidden},
		{"slash", "all", "bad/name.jpg", ErrInvalid},
		{"blank", "all", "  ", ErrInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := c.Put(ctx, tc.parent, tc.file, strings.NewReader("x"), 1, nil); !errors.Is(err, tc.want) {
				t.Fatalf("Put error = %v, want %v", err, tc.want)
			}
		})
	}
	if len(writer.calls) != 0 {
		t.Fatalf("invalid Put reached backend: %#v", writer.calls)
	}
	replaceTestSnapshot(t, c.index, snapshot{
		Assets:  []assetRecord{testAsset("foreign-asset", "one.jpg"), {ID: "live", Filename: "two.jpg", Live: true}},
		Albums:  []albumRecord{{ID: "A", Name: "__bridge_test_A"}},
		Members: map[string][]string{"A": {"foreign-asset", "live"}},
	})
	ownTestObjects(t, c, "album", "A")
	for _, name := range []string{"one.jpg", "two.jpg"} {
		if _, err := c.Put(ctx, "album:A", name, strings.NewReader("x"), 1, nil); !errors.Is(err, ErrForbidden) {
			t.Fatalf("overwrite %s error = %v", name, err)
		}
	}
	if entries, _ := filepath.Glob(filepath.Join(c.cfg.DataDir, "staging", "*")); len(entries) != 0 {
		t.Fatalf("refused overwrite staged files: %#v", entries)
	}
}

func TestPutUsesSingleWorkerAndUnknownSize(t *testing.T) {
	c, writer := newWriteClient(t, false, false)
	seedWriteFixture(t, c)
	for _, name := range []string{"first.jpg", "second.jpg"} {
		if _, err := c.Put(context.Background(), "all", name, strings.NewReader(name), -1, func(done, total int64) {
			if total != -1 || done != int64(len(name)) {
				t.Fatalf("unknown-size progress = %d/%d", done, total)
			}
		}); err != nil {
			t.Fatal(err)
		}
	}
	waitWriteUploads(t, c)
	if writer.maxActive != 1 {
		t.Fatalf("maximum concurrent uploads = %d", writer.maxActive)
	}
	entries := listTestDir(t, c.index, "all")
	if len(entries) != 4 {
		t.Fatalf("all listing after two uploads = %#v", entries)
	}
	for _, name := range []string{"first.jpg", "second.jpg"} {
		found := false
		for _, entry := range entries {
			found = found || entry.Name == name && entry.Status == "ready"
		}
		if !found {
			t.Fatalf("upload %q missing or not ready: %#v", name, entries)
		}
	}
}

func TestPutReaderFailureDoesNotAcceptUpload(t *testing.T) {
	c, writer := newWriteClient(t, false, false)
	seedWriteFixture(t, c)
	_, err := c.Put(context.Background(), "all", "broken.jpg", io.MultiReader(strings.NewReader("partial"), errorReader{}), -1, nil)
	if err == nil {
		t.Fatal("reader failure was ignored")
	}
	if len(writer.calls) != 0 {
		t.Fatalf("reader failure reached backend: %#v", writer.calls)
	}
	files, _ := os.ReadDir(filepath.Join(c.cfg.DataDir, "staging"))
	if len(files) != 0 {
		t.Fatalf("failed staging left files: %#v", files)
	}
}

type errorReader struct{}

func (errorReader) Read([]byte) (int, error) { return 0, errors.New("reader failed") }
