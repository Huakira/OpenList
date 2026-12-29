package native

import (
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakePhotoWriter struct {
	mu          sync.Mutex
	albums      map[string]albumRecord
	assets      map[string]assetRecord
	members     map[string]map[string]bool
	calls       []string
	nextAlbum   int
	nextAsset   int
	uploadErr   error
	addErr      error
	uploadStart chan struct{}
	uploadGate  chan struct{}
	active      int
	maxActive   int
}

func newFakePhotoWriter() *fakePhotoWriter {
	return &fakePhotoWriter{
		albums: make(map[string]albumRecord), assets: make(map[string]assetRecord),
		members: make(map[string]map[string]bool),
	}
}

func (f *fakePhotoWriter) recordCall(format string, args ...any) {
	f.calls = append(f.calls, fmt.Sprintf(format, args...))
}

func (f *fakePhotoWriter) ChangeToken(context.Context) (string, error) { return "fake", nil }
func (f *fakePhotoWriter) Snapshot(context.Context) (snapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	snap := snapshot{Members: make(map[string][]string), Smart: make(map[string][]string)}
	for _, a := range f.assets {
		snap.Assets = append(snap.Assets, a)
	}
	for _, a := range f.albums {
		snap.Albums = append(snap.Albums, a)
	}
	for album, members := range f.members {
		for id := range members {
			snap.Members[album] = append(snap.Members[album], id)
		}
	}
	return snap, nil
}
func (f *fakePhotoWriter) AssetURL(context.Context, string, Version) (string, error) {
	return "", nil
}
func (f *fakePhotoWriter) CreateAlbum(_ context.Context, name, parent string) (albumRecord, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.recordCall("create:%s", name)
	f.nextAlbum++
	a := albumRecord{ID: fmt.Sprintf("album%d", f.nextAlbum), Name: name, ParentID: parent}
	f.albums[a.ID] = a
	return a, nil
}
func (f *fakePhotoWriter) RenameAlbum(_ context.Context, id, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.recordCall("rename:%s:%s", id, name)
	a, ok := f.albums[id]
	if !ok {
		return errors.New("album not found")
	}
	a.Name = name
	f.albums[id] = a
	return nil
}
func (f *fakePhotoWriter) DeleteAlbum(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.recordCall("delete:%s", id)
	if _, ok := f.albums[id]; !ok {
		return errors.New("album not found")
	}
	delete(f.albums, id)
	delete(f.members, id)
	return nil
}
func (f *fakePhotoWriter) AddToAlbum(_ context.Context, assetID, albumID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.recordCall("add:%s:%s", assetID, albumID)
	if f.addErr != nil {
		return f.addErr
	}
	if _, ok := f.albums[albumID]; !ok {
		return errors.New("album not found")
	}
	if f.members[albumID] == nil {
		f.members[albumID] = make(map[string]bool)
	}
	f.members[albumID][assetID] = true
	return nil
}
func (f *fakePhotoWriter) RemoveFromAlbum(_ context.Context, assetID, albumID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.recordCall("remove:%s:%s", assetID, albumID)
	delete(f.members[albumID], assetID)
	return nil
}
func (f *fakePhotoWriter) SetFlag(_ context.Context, assetID, flag string, value bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.recordCall("flag:%s:%s:%t", assetID, flag, value)
	a, ok := f.assets[assetID]
	if !ok {
		return errors.New("asset not found")
	}
	switch flag {
	case "favorite":
		a.Favorite = value
	case "hidden":
		a.Hidden = value
	case "deleted":
		a.Deleted = value
	}
	f.assets[assetID] = a
	return nil
}
func (f *fakePhotoWriter) Upload(_ context.Context, body io.Reader, name string, size int64) (assetRecord, error) {
	f.mu.Lock()
	f.active++
	if f.active > f.maxActive {
		f.maxActive = f.active
	}
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.active--
		f.mu.Unlock()
	}()
	if f.uploadStart != nil {
		close(f.uploadStart)
	}
	if f.uploadGate != nil {
		<-f.uploadGate
	}
	f.mu.Lock()
	f.recordCall("upload:%s", name)
	f.mu.Unlock()
	data, err := io.ReadAll(body)
	if err != nil {
		return assetRecord{}, err
	}
	if int64(len(data)) != size {
		return assetRecord{}, fmt.Errorf("upload size mismatch: read %d, want %d", len(data), size)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.uploadErr != nil {
		return assetRecord{}, f.uploadErr
	}
	f.nextAsset++
	a := assetRecord{
		ID: fmt.Sprintf("uploaded%d", f.nextAsset), Filename: name, Size: size,
		Created: time.Now().UTC(), Modified: time.Now().UTC(), ItemType: "image",
	}
	f.assets[a.ID] = a
	return a, nil
}

func newWriteClient(t *testing.T, readOnly, writeExisting bool) (*Client, *fakePhotoWriter) {
	t.Helper()
	idx := newTestIndex(t, true)
	writer := newFakePhotoWriter()
	client := &Client{
		cfg:   Config{DataDir: t.TempDir(), ReadOnly: readOnly, WriteExisting: writeExisting},
		index: idx, backend: writer,
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = client.WaitUploads(ctx)
	})
	return client, writer
}

func ownTestObjects(t *testing.T, c *Client, kind string, ids ...string) {
	t.Helper()
	for _, id := range ids {
		if err := c.index.Own(kind, id); err != nil {
			t.Fatal(err)
		}
	}
}

func seedWriteFixture(t *testing.T, c *Client) {
	t.Helper()
	snap := snapshot{
		Assets: []assetRecord{testAsset("a1", "one.jpg"), testAsset("a2", "two.jpg")},
		Albums: []albumRecord{
			{ID: "A", Name: "__bridge_test_A"}, {ID: "B", Name: "__bridge_test_B"},
			{ID: "F", Name: "__bridge_test_F", IsFolder: true},
			{ID: "foreign", Name: "Foreign"},
		},
		Members: map[string][]string{"A": {"a1"}, "B": {"a2"}},
	}
	replaceTestSnapshot(t, c.index, snap)
	ownTestObjects(t, c, "album", "A", "B", "F")
	ownTestObjects(t, c, "asset", "a1", "a2")
	writer := c.backend.(*fakePhotoWriter)
	for _, a := range snap.Assets {
		writer.assets[a.ID] = a
	}
	for _, a := range snap.Albums {
		writer.albums[a.ID] = a
	}
	for album, ids := range snap.Members {
		writer.members[album] = make(map[string]bool)
		for _, id := range ids {
			writer.members[album][id] = true
		}
	}
	writer.nextAlbum = 4
	writer.nextAsset = 0
}

func TestWriteMethodsReadOnly(t *testing.T) {
	c, writer := newWriteClient(t, true, false)
	seedWriteFixture(t, c)
	ctx := context.Background()
	operations := []struct {
		name string
		run  func() error
	}{
		{"mkdir", func() error { _, err := c.MakeDir(ctx, "root", "__bridge_test_x"); return err }},
		{"rename", func() error { _, err := c.Rename(ctx, "album:A", "__bridge_test_x"); return err }},
		{"move", func() error { return c.Move(ctx, "f|album:A|a1", "album:B") }},
		{"copy", func() error { return c.Copy(ctx, "f|album:A|a1", "album:B") }},
		{"remove", func() error { return c.Remove(ctx, "f|all|a1") }},
		{"other", func() error { return c.Other(ctx, "favorite", "f|all|a1") }},
		{"put", func() error { _, err := c.Put(ctx, "all", "new.jpg", strings.NewReader("x"), 1, nil); return err }},
	}
	for _, op := range operations {
		t.Run(op.name, func(t *testing.T) {
			if err := op.run(); !errors.Is(err, ErrReadOnly) {
				t.Fatalf("error = %v, want ErrReadOnly", err)
			}
		})
	}
	if len(writer.calls) != 0 {
		t.Fatalf("backend called in read-only mode: %#v", writer.calls)
	}
}

func TestMakeDirWhitelistDuplicatesAndRename(t *testing.T) {
	c, _ := newWriteClient(t, false, false)
	seedWriteFixture(t, c)
	ctx := context.Background()
	if _, err := c.MakeDir(ctx, "root", "bad"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("bad prefix error = %v", err)
	}
	if _, err := c.MakeDir(ctx, "album:A", "__bridge_test_x"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("album parent error = %v", err)
	}
	if _, err := c.MakeDir(ctx, "folder:foreign", "__bridge_test_x"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("foreign folder error = %v", err)
	}
	entry, err := c.MakeDir(ctx, "folder:F", "__bridge_test_child")
	if err != nil || !strings.HasPrefix(entry.ID, "album:") || !entry.IsDir {
		t.Fatalf("mkdir = %#v, %v", entry, err)
	}
	if _, ok := c.index.Album(strings.TrimPrefix(entry.ID, "album:")); !ok {
		t.Fatal("new album missing from index")
	}
	if _, err := c.MakeDir(ctx, "folder:F", "__bridge_test_child"); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate error = %v", err)
	}
	if _, err := c.Rename(ctx, "f|all|a1", "__bridge_test_new.jpg"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("photo rename error = %v", err)
	}
	if _, err := c.Rename(ctx, "album:foreign", "__bridge_test_new"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("foreign album rename error = %v", err)
	}
	renamed, err := c.Rename(ctx, "album:A", "__bridge_test_renamed")
	if err != nil || renamed.Name != "__bridge_test_renamed" {
		t.Fatalf("rename = %#v, %v", renamed, err)
	}
	got, _ := c.index.Album("A")
	if got.Name != "__bridge_test_renamed" {
		t.Fatalf("index rename = %#v", got)
	}
	if _, err := c.Rename(ctx, "album:A", "__bridge_test_B"); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate rename error = %v", err)
	}
	if _, err := c.Rename(ctx, "album:missing", "__bridge_test_x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing rename error = %v", err)
	}
}

func TestWhitelistDisabledAllowsExistingObjects(t *testing.T) {
	c, _ := newWriteClient(t, false, true)
	seedWriteFixture(t, c)
	ctx := context.Background()
	entry, err := c.MakeDir(ctx, "folder:F", "ordinary")
	if err != nil || entry.ID == "" {
		t.Fatalf("mkdir with WriteExisting = %#v, %v", entry, err)
	}
	if err := c.Other(ctx, "favorite", "f|all|a1"); err != nil {
		t.Fatalf("owned asset with WriteExisting: %v", err)
	}
	foreign := testAsset("foreign-asset", "x.jpg")
	replaceTestSnapshot(t, c.index, snapshot{Assets: []assetRecord{foreign}})
	writer := c.backend.(*fakePhotoWriter)
	writer.assets[foreign.ID] = foreign
	if err := c.Other(ctx, "favorite", "f|all|foreign-asset"); err != nil {
		t.Fatalf("foreign asset with WriteExisting: %v", err)
	}
}

func TestLivePhotosAlwaysReadOnly(t *testing.T) {
	c, writer := newWriteClient(t, true, true)
	replaceTestSnapshot(t, c.index, snapshot{Assets: []assetRecord{{ID: "live", Filename: "live.heic", Live: true}}})
	ctx := context.Background()
	c.cfg.ReadOnly = false
	for _, run := range []func() error{
		func() error { return c.Remove(ctx, "f|all|live") },
		func() error { return c.Move(ctx, "f|all|live", "deleted") },
		func() error { return c.Copy(ctx, "f|all|live", "deleted") },
		func() error { return c.Other(ctx, "favorite", "f|all|live") },
	} {
		if err := run(); !errors.Is(err, ErrForbidden) {
			t.Fatalf("live photo error = %v", err)
		}
	}
	if len(writer.calls) != 0 {
		t.Fatalf("live photo reached backend: %#v", writer.calls)
	}
}

func TestRemoveArchivesFilesAndDeletesEmptyFolders(t *testing.T) {
	c, writer := newWriteClient(t, false, false)
	seedWriteFixture(t, c)
	ctx := context.Background()
	if _, err := c.MakeDir(ctx, "folder:F", "__bridge_test_child"); err != nil {
		t.Fatal(err)
	}
	if err := c.Remove(ctx, "f|album:A|a1"); err != nil {
		t.Fatal(err)
	}
	archive, ok := c.index.AlbumByName(archiveAlbum, "")
	if !ok {
		t.Fatal("archive album not created")
	}
	if members, _ := c.index.AlbumAssets(archive.ID); len(members) != 1 || members[0].ID != "a1" {
		t.Fatalf("archive members = %#v", members)
	}
	if got := listTestDir(t, c.index, "album:A"); len(got) != 0 {
		t.Fatalf("removed asset still in source: %#v", got)
	}
	if err := c.Remove(ctx, "f|all|a2"); err != nil {
		t.Fatal(err)
	}
	if got := listTestDir(t, c.index, "album:"+archive.ID); len(got) != 2 {
		t.Fatalf("archive listing = %#v", got)
	}
	for _, id := range []string{"f|album:" + archive.ID + "|a2", "f|deleted|a2", "f|root|a2", "album:" + archive.ID} {
		if err := c.Remove(ctx, id); !errors.Is(err, ErrForbidden) {
			t.Fatalf("Remove(%q) = %v", id, err)
		}
	}
	if _, err := c.Rename(ctx, "album:"+archive.ID, "__bridge_test_renamed_archive"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("rename archive error = %v", err)
	}
	if err := c.Remove(ctx, "folder:F"); !errors.Is(err, ErrConflict) {
		t.Fatalf("nonempty folder error = %v", err)
	}
	if err := c.Remove(ctx, "folder:A"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("album-as-folder error = %v", err)
	}
	child, _ := c.index.ChildAlbums("F")
	if len(child) != 1 {
		t.Fatalf("children = %#v", child)
	}
	if err := c.Remove(ctx, "album:"+child[0].ID); err != nil {
		t.Fatal(err)
	}
	if err := c.Remove(ctx, "folder:F"); err != nil {
		t.Fatal(err)
	}
	if _, ok := c.index.Album("F"); ok {
		t.Fatal("empty folder remains in index")
	}
	if owned, _ := c.index.IsOwned("album", "F"); owned {
		t.Fatal("deleted folder remains owned")
	}
	if !reflect.DeepEqual(writer.calls[len(writer.calls)-2:], []string{"delete:" + child[0].ID, "delete:F"}) {
		t.Fatalf("delete calls = %#v", writer.calls)
	}
}

func TestRemoveAlbumArchivesBeforeDeleteAndChecksAllMembers(t *testing.T) {
	c, writer := newWriteClient(t, false, false)
	replaceTestSnapshot(t, c.index, snapshot{
		Assets:  []assetRecord{testAsset("owned", "owned.jpg"), testAsset("foreign", "foreign.jpg")},
		Albums:  []albumRecord{{ID: "A", Name: "__bridge_test_A"}},
		Members: map[string][]string{"A": {"owned", "foreign"}},
	})
	ownTestObjects(t, c, "album", "A")
	ownTestObjects(t, c, "asset", "owned")
	writer.albums["A"] = albumRecord{ID: "A", Name: "__bridge_test_A"}
	writer.assets["owned"] = testAsset("owned", "owned.jpg")
	writer.assets["foreign"] = testAsset("foreign", "foreign.jpg")
	if err := c.Remove(context.Background(), "album:A"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("foreign member error = %v", err)
	}
	if len(writer.calls) != 0 {
		t.Fatalf("backend touched before all members passed guards: %#v", writer.calls)
	}
	ownTestObjects(t, c, "asset", "foreign")
	if err := c.Remove(context.Background(), "album:A"); err != nil {
		t.Fatal(err)
	}
	if _, ok := c.index.Album("A"); ok {
		t.Fatal("deleted album remains")
	}
	archive, _ := c.index.AlbumByName(archiveAlbum, "")
	members, _ := c.index.AlbumAssets(archive.ID)
	if len(members) != 2 {
		t.Fatalf("archived members = %#v", members)
	}
	joined := strings.Join(writer.calls, ",")
	if strings.Index(joined, "delete:A") < strings.Index(joined, "add:owned:") || strings.Index(joined, "delete:A") < strings.Index(joined, "add:foreign:") {
		t.Fatalf("album deleted before members were archived: %#v", writer.calls)
	}
}

func TestMoveCopyMembershipAndRestore(t *testing.T) {
	c, writer := newWriteClient(t, false, false)
	seedWriteFixture(t, c)
	ctx := context.Background()
	if err := c.Move(ctx, "f|album:A|a1", "album:B"); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(writer.calls, ","); got != "add:a1:B,remove:a1:A" {
		t.Fatalf("move order = %q", got)
	}
	if has, _ := c.index.AlbumsOf("a1"); !reflect.DeepEqual(has, []string{"B"}) {
		t.Fatalf("memberships after move = %#v", has)
	}
	writer.calls = nil
	if err := c.Move(ctx, "f|album:B|a1", "album:B"); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(writer.calls, []string{"add:a1:B"}) {
		t.Fatalf("same-album move calls = %#v", writer.calls)
	}
	if err := c.Copy(ctx, "f|all|a1", "album:A"); err != nil {
		t.Fatal(err)
	}
	if got, _ := c.index.AlbumsOf("a1"); !reflect.DeepEqual(got, []string{"A", "B"}) {
		t.Fatalf("copy memberships = %#v", got)
	}
	if err := c.Copy(ctx, "f|all|a1", "all"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("copy to all error = %v", err)
	}
	if err := c.Move(ctx, "f|all|a1", "all"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("move to all error = %v", err)
	}
	writer.addErr = errors.New("album not found")
	if err := c.Move(ctx, "f|album:A|a1", "album:B"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("destination failure = %v", err)
	}
	for _, call := range writer.calls {
		if strings.HasPrefix(call, "remove:a1:A") {
			t.Fatalf("source membership removed after destination failure: %#v", writer.calls)
		}
	}
	writer.addErr = nil
	if err := c.Other(ctx, "purge", "f|all|a2"); err != nil {
		t.Fatal(err)
	}
	if err := c.Move(ctx, "f|deleted|a2", "album:B"); err != nil {
		t.Fatal(err)
	}
	if a, _ := c.index.Asset("a2"); a.Deleted {
		t.Fatal("restore did not clear deleted flag")
	}
	if got, _ := c.index.AlbumsOf("a2"); !reflect.DeepEqual(got, []string{"B"}) {
		t.Fatalf("restore memberships = %#v", got)
	}
	if err := c.Remove(ctx, "f|all|a2"); err != nil {
		t.Fatal(err)
	}
	archive, _ := c.index.AlbumByName(archiveAlbum, "")
	if err := c.Copy(ctx, "f|album:"+archive.ID+"|a2", "album:"+archive.ID); !errors.Is(err, ErrForbidden) {
		t.Fatalf("copy into archive error = %v", err)
	}
	if err := c.Move(ctx, "f|album:"+archive.ID+"|a2", "album:B"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("move out of archive error = %v", err)
	}
	if err := c.Copy(ctx, "f|album:"+archive.ID+"|a2", "album:B"); err != nil {
		t.Fatalf("copy out of archive: %v", err)
	}
}

func TestOtherMirrorsAllFlags(t *testing.T) {
	c, writer := newWriteClient(t, false, false)
	seedWriteFixture(t, c)
	ctx := context.Background()
	for _, tc := range []struct {
		op    string
		flag  string
		value bool
	}{
		{"favorite", "favorite", true}, {"unfavorite", "favorite", false},
		{"hide", "hidden", true}, {"unhide", "hidden", false},
		{"purge", "deleted", true}, {"recover", "deleted", false},
	} {
		if err := c.Other(ctx, tc.op, "f|all|a1"); err != nil {
			t.Fatalf("%s: %v", tc.op, err)
		}
		a, _ := c.index.Asset("a1")
		remote := writer.assets["a1"]
		switch tc.flag {
		case "favorite":
			if a.Favorite != tc.value || remote.Favorite != tc.value {
				t.Fatalf("%s favorite index=%v remote=%v", tc.op, a.Favorite, remote.Favorite)
			}
		case "hidden":
			if a.Hidden != tc.value || remote.Hidden != tc.value {
				t.Fatalf("%s hidden index=%v remote=%v", tc.op, a.Hidden, remote.Hidden)
			}
		case "deleted":
			if a.Deleted != tc.value || remote.Deleted != tc.value {
				t.Fatalf("%s deleted index=%v remote=%v", tc.op, a.Deleted, remote.Deleted)
			}
		}
	}
	if err := c.Other(ctx, "invalid", "f|all|a1"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("unknown op error = %v", err)
	}
	if err := c.Other(ctx, "favorite", "bad"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad file id error = %v", err)
	}
	if err := c.Other(ctx, "favorite", "f|all|missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing asset error = %v", err)
	}
}
