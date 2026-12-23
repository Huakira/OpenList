package icloud_drive

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/OpenListTeam/OpenList/v4/internal/errs"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/stream"
	"github.com/OpenListTeam/OpenList/v4/pkg/http_range"
)

type fakeBridgeState struct {
	pendingLogin string
	authed       bool
	calls        []string
}

func fakeBridge(t *testing.T, st *fakeBridgeState) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if st.authed {
			_, _ = w.Write([]byte(`{"ok":true,"session":"ok"}`))
		} else {
			w.WriteHeader(503)
			_, _ = w.Write([]byte(`{"ok":false,"pending_login":"` + st.pendingLogin + `"}`))
		}
	})
	mux.HandleFunc("/v1/login", func(w http.ResponseWriter, r *http.Request) {
		var b map[string]string
		_ = json.NewDecoder(r.Body).Decode(&b)
		st.calls = append(st.calls, "login")
		if b["code"] != "" {
			if b["code"] == "123456" {
				st.authed = true
				st.pendingLogin = ""
				_, _ = w.Write([]byte(`{"ok":true,"needs_2fa":false}`))
			} else {
				w.WriteHeader(502)
				_, _ = w.Write([]byte(`{"error":"2FA code rejected","kind":"BackendError"}`))
			}
			return
		}
		st.pendingLogin = b["apple_id"]
		_, _ = w.Write([]byte(`{"ok":false,"needs_2fa":true}`))
	})
	mux.HandleFunc("/v1/list", func(w http.ResponseWriter, r *http.Request) {
		st.calls = append(st.calls, "list:"+r.URL.Query().Get("id"))
		if r.URL.Query().Get("id") == "missing" {
			w.WriteHeader(404)
			_, _ = w.Write([]byte(`{"error":"folder not in cache","kind":"DriveOpError"}`))
			return
		}
		_, _ = w.Write([]byte(`{"items":[{"id":"f1","name":"a.txt","is_dir":false,"size":10,"modified":"2026-12-23T00:00:00Z"},{"id":"d1","name":"sub","is_dir":true}]}`))
	})
	mux.HandleFunc("/v1/raw", func(w http.ResponseWriter, r *http.Request) {
		st.calls = append(st.calls, "raw")
		if r.Header.Get("Range") == "bytes=2-5" {
			w.Header().Set("Content-Range", "bytes 2-5/10")
			w.WriteHeader(206)
			_, _ = w.Write([]byte("3456"))
			return
		}
		_, _ = w.Write([]byte("0123456789"))
	})
	for _, p := range []string{"/v1/mkdir", "/v1/rename", "/v1/move", "/v1/copy", "/v1/remove", "/v1/refresh"} {
		p := p
		mux.HandleFunc(p, func(w http.ResponseWriter, r *http.Request) {
			st.calls = append(st.calls, strings.TrimPrefix(p, "/v1/"))
			if p == "/v1/mkdir" || p == "/v1/rename" {
				_, _ = w.Write([]byte(`{"id":"new1","name":"ok","is_dir":false,"size":0}`))
				return
			}
			_, _ = w.Write([]byte(`{"ok":true}`))
		})
	}
	mux.HandleFunc("/v1/upload", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		st.calls = append(st.calls, "upload:"+string(b))
		_, _ = w.Write([]byte(`{"id":"u1","name":"up.txt","is_dir":false,"size":7}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func setupDriver(t *testing.T, authed bool) (*ICloudDrive, *fakeBridgeState) {
	st := &fakeBridgeState{authed: authed}
	srv := fakeBridge(t, st)
	prevHook, prevBridges := startBridgeHook, bridges
	startBridgeHook = func(ctx context.Context, d *ICloudDrive) (*bridgeProc, error) {
		return &bridgeProc{baseURL: srv.URL, token: "tok", appleID: d.AppleID}, nil
	}
	bridges = map[string]*bridgeProc{}
	t.Cleanup(func() { startBridgeHook, bridges = prevHook, prevBridges })

	d := &ICloudDrive{Addition: Addition{AppleID: "test@example.com", DataDir: t.TempDir()}}
	return d, st
}

func TestInitTwoStepLoginAndRootFolder(t *testing.T) {
	d, st := setupDriver(t, false)
	d.Password = "secret"
	err := d.Init(context.Background())
	if err == nil || !strings.Contains(err.Error(), "6 位验证码") {
		t.Fatalf("expected 2FA prompt error, got %v", err)
	}
	if st.pendingLogin != "test@example.com" {
		t.Fatalf("pending login not recorded: %+v", st)
	}
	// second save: code only
	d.TwoFactorCode = "123456"
	d.RootFolder = "icloud"
	if err := d.Init(context.Background()); err != nil {
		t.Fatalf("second Init failed: %v", err)
	}
	if d.RootFolder != "/icloud" {
		t.Fatalf("RootFolder not normalized: %q", d.RootFolder)
	}
}

func TestListLinkAndWrites(t *testing.T) {
	d, st := setupDriver(t, true)
	if err := d.Init(context.Background()); err != nil {
		t.Fatalf("Init with authed session: %v", err)
	}

	root := &model.Object{ID: "root", Name: "root", IsFolder: true}
	items, err := d.List(context.Background(), root, model.ListArgs{})
	if err != nil || len(items) != 2 {
		t.Fatalf("List: %v len=%d", err, len(items))
	}
	if items[0].ModTime().IsZero() {
		t.Fatalf("Modified time not parsed: %+v", items[0])
	}

	_, err = d.List(context.Background(), &model.Object{ID: "missing"}, model.ListArgs{})
	if err == nil || !strings.Contains(err.Error(), errs.ObjectNotFound.Error()) {
		t.Fatalf("expected ObjectNotFound, got %v", err)
	}

	l, err := d.Link(context.Background(), items[0], model.LinkArgs{})
	if err != nil {
		t.Fatal(err)
	}
	rc, err := l.RangeReader.RangeRead(context.Background(), http_range.Range{Start: 2, Length: 4})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(rc)
	rc.Close()
	if string(b) != "3456" {
		t.Fatalf("range body = %q", string(b))
	}

	if _, err := d.MakeDir(context.Background(), root, "new"); err != nil {
		t.Fatal(err)
	}
	obj := &model.Object{ID: "f1", Name: "a.txt"}
	if _, err := d.Rename(context.Background(), obj, "b.txt"); err != nil {
		t.Fatal(err)
	}
	if err := d.Move(context.Background(), obj, &model.Object{ID: "d1"}); err != nil {
		t.Fatal(err)
	}
	if err := d.Copy(context.Background(), obj, &model.Object{ID: "d1"}); err != nil {
		t.Fatal(err)
	}
	if err := d.Remove(context.Background(), obj); err != nil {
		t.Fatal(err)
	}
	upObj, err := d.Put(context.Background(), root, &stream.FileStream{
		Ctx: context.Background(), Obj: &model.Object{Name: "up.txt", Size: 7}, Reader: strings.NewReader("payload"),
	}, func(float64) {})
	if err != nil || upObj.GetID() != "u1" {
		t.Fatalf("Put: %v obj=%v", err, upObj)
	}

	joined := strings.Join(st.calls, ",")
	for _, want := range []string{"list:root", "raw", "mkdir", "rename", "move", "copy", "remove", "upload:payload"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing bridge call %q in %s", want, joined)
		}
	}
}
