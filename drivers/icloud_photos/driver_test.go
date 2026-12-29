package icloud_photos

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/errs"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
	"github.com/OpenListTeam/OpenList/v4/pkg/http_range"

	icloudnative "github.com/OpenListTeam/OpenList/v4/drivers/icloud_photos/native"
)

type fakeNativeClient struct {
	entries     []icloudnative.Entry
	lastFileID  string
	lastVersion icloudnative.Version
	lastRange   string
}

func (f *fakeNativeClient) EnsureSession(context.Context, string, string) error { return nil }
func (f *fakeNativeClient) PendingLogin() bool                                  { return false }
func (f *fakeNativeClient) Refresh(context.Context) error                       { return nil }
func (f *fakeNativeClient) MakeDir(context.Context, string, string) (icloudnative.Entry, error) {
	return icloudnative.Entry{}, nil
}
func (f *fakeNativeClient) Rename(context.Context, string, string) (icloudnative.Entry, error) {
	return icloudnative.Entry{}, nil
}
func (f *fakeNativeClient) Move(context.Context, string, string) error { return nil }
func (f *fakeNativeClient) Copy(context.Context, string, string) error { return nil }
func (f *fakeNativeClient) Remove(context.Context, string) error       { return nil }
func (f *fakeNativeClient) Put(context.Context, string, string, io.Reader, int64, func(int64, int64)) (icloudnative.Entry, error) {
	return icloudnative.Entry{}, nil
}
func (f *fakeNativeClient) Other(context.Context, string, string) error { return nil }
func (f *fakeNativeClient) Close() error                                { return nil }
func (f *fakeNativeClient) List(context.Context, string) ([]icloudnative.Entry, error) {
	return f.entries, nil
}
func (f *fakeNativeClient) OpenRaw(_ context.Context, fileID string, version icloudnative.Version, rangeHeader string) (io.ReadCloser, string, error) {
	f.lastFileID, f.lastVersion, f.lastRange = fileID, version, rangeHeader
	if version == icloudnative.VersionThumb {
		return io.NopCloser(strings.NewReader("thumbbytes")), "image/jpeg", nil
	}
	return io.NopCloser(strings.NewReader("cde")), "image/heic", nil
}

func newTestDriver(t *testing.T, fake *fakeNativeClient) *ICloudPhotos {
	t.Helper()
	op.Cache.SetSetting(conf.LinkExpiration, &model.SettingItem{Key: conf.LinkExpiration, Value: "0"})
	op.Cache.SetSetting(conf.Token, &model.SettingItem{Key: conf.Token, Value: "test-token"})
	return &ICloudPhotos{Addition: Addition{ShowSmartAlbums: false}, client: fake}
}

func TestNativeListAndLink(t *testing.T) {
	stamp := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
	fake := &fakeNativeClient{entries: []icloudnative.Entry{
		{ID: "all", Name: "全部照片", IsDir: true},
		{ID: "smart:Favorites", Name: "收藏", IsDir: true},
		{ID: "f|all|A1", Name: "IMG_1.HEIC", Size: 7, Modified: stamp, Created: stamp, Status: "ready"},
	}}
	d := newTestDriver(t, fake)
	ctx := context.Background()

	objs, err := d.List(ctx, &model.Object{ID: "root"}, model.ListArgs{ReqPath: "/photos/album"})
	if err != nil {
		t.Fatal(err)
	}
	if len(objs) != 2 {
		t.Fatalf("got %d objs", len(objs))
	}
	f := objs[1]
	if f.GetName() != "IMG_1.HEIC" || f.GetSize() != 7 || f.IsDir() || f.ModTime().Year() != 2001 {
		t.Fatalf("bad obj %+v", f)
	}
	th, ok := f.(model.Thumb)
	if !ok {
		t.Fatal("file must expose a thumbnail")
	}
	if got := th.Thumb(); !strings.HasPrefix(got, "/d/photos/album/IMG_1.HEIC?") ||
		!strings.Contains(got, "type=thumb") || !strings.Contains(got, "sign=") {
		t.Fatalf("thumbnail must be a local /d url, got %q", got)
	}

	l, err := d.Link(ctx, f, model.LinkArgs{})
	if err != nil || l.URL != "" || l.RangeReader == nil {
		t.Fatalf("link must be proxied, got %+v %v", l, err)
	}
	rc, err := l.RangeReader.RangeRead(ctx, http_range.Range{Start: 2, Length: 3})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(rc)
	rc.Close()
	if string(b) != "cde" || fake.lastRange != "bytes=2-4" || fake.lastVersion != icloudnative.VersionOriginal {
		t.Fatalf("raw=%q range=%q version=%q", b, fake.lastRange, fake.lastVersion)
	}

	tl, err := d.Link(ctx, f, model.LinkArgs{Type: "thumb"})
	if err != nil {
		t.Fatal(err)
	}
	if tl.ContentLength != int64(len("thumbbytes")) || tl.RangeReader == nil {
		t.Fatalf("bad thumb link %+v", tl)
	}
	tr, err := tl.RangeReader.RangeRead(ctx, http_range.Range{Start: 0, Length: -1})
	if err != nil {
		t.Fatal(err)
	}
	tb, _ := io.ReadAll(tr)
	tr.Close()
	if string(tb) != "thumbbytes" || fake.lastVersion != icloudnative.VersionThumb {
		t.Fatalf("thumb=%q version=%q", tb, fake.lastVersion)
	}
}

func TestNativeWriteOpsForwardAndMapErrors(t *testing.T) {
	fake := &fakeNativeClient{}
	d := newTestDriver(t, fake)
	ctx := context.Background()
	if _, err := d.MakeDir(ctx, &model.Object{ID: "root"}, "x"); err != nil {
		t.Fatalf("MakeDir err=%v", err)
	}
	if err := d.Remove(ctx, &model.Object{ID: "f|all|A1"}); err != nil {
		t.Fatalf("Remove err=%v", err)
	}
	if err := mapNativeWriteError(fmt.Errorf("wrap: %w", icloudnative.ErrNotFound)); !errors.Is(err, errs.ObjectNotFound) {
		t.Fatalf("not-found mapping err=%v", err)
	}
	if err := mapNativeWriteError(fmt.Errorf("wrap: %w", icloudnative.ErrConflict)); !errors.Is(err, errs.ObjectAlreadyExists) {
		t.Fatalf("conflict mapping err=%v", err)
	}
	if err := mapNativeWriteError(fmt.Errorf("wrap: %w", icloudnative.ErrReadOnly)); !errors.Is(err, errs.PermissionDenied) {
		t.Fatalf("read-only mapping err=%v", err)
	}
}
