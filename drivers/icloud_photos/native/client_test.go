package native

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type rawTestBackend struct {
	url          string
	invalidated  atomic.Int32
	assetURLFunc func(string, Version) string
}

type countingRawBackend struct {
	rawTestBackend
	changeCalls atomic.Int32
}

func (b *countingRawBackend) ChangeToken(context.Context) (string, error) {
	b.changeCalls.Add(1)
	return "token", nil
}

func (b *rawTestBackend) ChangeToken(context.Context) (string, error) { return "token", nil }
func (b *rawTestBackend) Snapshot(context.Context) (snapshot, error)  { return snapshot{}, nil }
func (b *rawTestBackend) AssetURL(_ context.Context, _ string, version Version) (string, error) {
	if b.assetURLFunc != nil {
		return b.assetURLFunc("asset", version), nil
	}
	return b.url, nil
}
func (b *rawTestBackend) InvalidateAssetURL(string, Version) { b.invalidated.Add(1) }

func newRawTestClient(t *testing.T, backend photoBackend) *Client {
	t.Helper()
	dir := t.TempDir()
	idx, err := openIndex(filepath.Join(dir, "index.sqlite3"), true)
	if err != nil {
		t.Fatal(err)
	}
	if err := idx.SetMeta("sync_token", "token"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = idx.Close() })
	return &Client{cfg: Config{DataDir: dir}, index: idx, backend: backend, http: http.DefaultClient}
}

func putReadyAsset(t *testing.T, c *Client) {
	t.Helper()
	if err := c.index.PutAsset(assetRecord{ID: "asset", Filename: "a.jpg", Size: 6, Created: time.Now(), Modified: time.Now(), ItemType: "image"}, "ready"); err != nil {
		t.Fatal(err)
	}
}

func TestEnsureFreshThrottlesChangeToken(t *testing.T) {
	backend := &countingRawBackend{}
	c := newRawTestClient(t, backend)
	if err := c.ensureFresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := c.ensureFresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := backend.changeCalls.Load(); got != 1 {
		t.Fatalf("change token calls=%d", got)
	}
}

func TestOpenRawServesStagedUploadWithRange(t *testing.T) {
	c := newRawTestClient(t, &rawTestBackend{})
	if err := c.index.PutAsset(assetRecord{ID: "pending", Filename: "a.jpg", Size: 6, Created: time.Now(), Modified: time.Now(), ItemType: "image"}, "processing"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(c.cfg.DataDir, "staged.jpg")
	if err := os.WriteFile(path, []byte("abcdef"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := c.setUploadStatus("pending", "processing", path); err != nil {
		t.Fatal(err)
	}
	body, _, err := c.OpenRaw(context.Background(), "f|all|pending", VersionOriginal, "bytes=2-4")
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	data, _ := io.ReadAll(body)
	if string(data) != "cde" {
		t.Fatalf("staged range=%q", data)
	}
}

func TestOpenRawRangeFallbackWhenServerIgnoresRange(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") != "bytes=2-4" {
			t.Fatalf("range=%q", r.Header.Get("Range"))
		}
		w.Write([]byte("abcdef"))
	}))
	defer srv.Close()
	c := newRawTestClient(t, &rawTestBackend{url: srv.URL})
	putReadyAsset(t, c)
	body, _, err := c.OpenRaw(context.Background(), "f|all|asset", VersionOriginal, "bytes=2-4")
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	data, _ := io.ReadAll(body)
	if string(data) != "cde" {
		t.Fatalf("range fallback=%q", data)
	}
}

func TestOpenRawRetriesOnceAfterGone(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusGone)
			return
		}
		w.Write([]byte("abcdef"))
	}))
	defer srv.Close()
	backend := &rawTestBackend{url: srv.URL}
	c := newRawTestClient(t, backend)
	putReadyAsset(t, c)
	body, _, err := c.OpenRaw(context.Background(), "f|all|asset", VersionOriginal, "bytes=1-3")
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	data, _ := io.ReadAll(body)
	if string(data) != "bcd" || calls.Load() != 2 || backend.invalidated.Load() != 1 {
		t.Fatalf("data=%q calls=%d invalidated=%d", data, calls.Load(), backend.invalidated.Load())
	}
}

func TestOpenRawRejectsStagedThumbnail(t *testing.T) {
	c := newRawTestClient(t, &rawTestBackend{})
	if err := c.index.PutAsset(assetRecord{ID: "pending", Filename: "a.jpg", Size: 6, Created: time.Now(), Modified: time.Now(), ItemType: "image"}, "processing"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(c.cfg.DataDir, "staged.jpg")
	if err := os.WriteFile(path, []byte("abcdef"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := c.setUploadStatus("pending", "processing", path); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.OpenRaw(context.Background(), "f|all|pending", VersionThumb, ""); err == nil || !strings.Contains(err.Error(), "not ready") {
		t.Fatalf("thumb err=%v", err)
	}
}
