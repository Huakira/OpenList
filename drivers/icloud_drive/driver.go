// Package icloud_drive is an OpenList driver for iCloud Drive.
//
// Like icloud_photos, the Apple protocol lives in an embedded Python bridge
// (pyicloud `api.drive`) started as a child process on Init; this file only
// forwards OpenList calls to it over HTTP on 127.0.0.1. The Drive bridge runs
// in its own data directory and its own process so it never shares a cookie
// jar or port with an iCloudPhotos storage.
package icloud_drive

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/errs"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/stream"
	"github.com/OpenListTeam/OpenList/v4/pkg/http_range"
)

type ICloudDrive struct {
	model.Storage
	Addition
	client *http.Client
	// internal: the local bridge this instance talks to, set by Init
	address string
	token   string
}

func (d *ICloudDrive) Config() driver.Config           { return config }
func (d *ICloudDrive) GetAddition() driver.Additional { return &d.Addition }

// GetRoot implements driver.GetRooter: the virtual root id is always "root",
// mapped by the bridge to the configured mount sub-folder (or iCloud Drive root).
func (d *ICloudDrive) GetRoot(ctx context.Context) (model.Obj, error) {
	return &model.Object{ID: "root", Name: config.DefaultRoot, IsFolder: true}, nil
}

func (d *ICloudDrive) Init(ctx context.Context) error {
	d.AppleID = strings.TrimSpace(d.AppleID)
	if d.AppleID == "" {
		return fmt.Errorf("请填写 Apple ID")
	}
	d.RootFolder = normalizeRoot(d.RootFolder)
	if strings.TrimSpace(d.DataDir) == "" {
		d.DataDir = filepath.Join(conf.DataDir, "icloud-drive")
	}
	if abs, err := filepath.Abs(d.DataDir); err == nil {
		d.DataDir = abs
	}
	d.client = &http.Client{Timeout: 6 * time.Hour}
	p, err := ensureBridge(ctx, d)
	if err != nil {
		return err
	}
	d.address, d.token = p.baseURL, p.token
	return d.ensureSession(ctx)
}

// Drop deliberately leaves the bridge process running: a sign-in waiting for
// a 2FA code keeps its half-finished state inside that process between saves.
func (d *ICloudDrive) Drop(ctx context.Context) error { return nil }

type healthResp struct {
	OK           bool   `json:"ok"`
	Error        string `json:"error"`
	Session      string `json:"session"`
	PendingLogin string `json:"pending_login"`
}

type loginResp struct {
	OK       bool `json:"ok"`
	Needs2FA bool `json:"needs_2fa"`
}

func (d *ICloudDrive) health(ctx context.Context) (*healthResp, error) {
	c := &http.Client{Timeout: 20 * time.Second}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.address+"/v1/health", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+d.token)
	res, err := c.Do(req)
	if err != nil {
		return nil, fmt.Errorf("内置 bridge 无响应: %w", err)
	}
	defer res.Body.Close()
	var h healthResp
	_ = json.NewDecoder(res.Body).Decode(&h)
	if res.StatusCode >= 400 && h.Error == "" {
		h.Error = res.Status
	}
	return &h, nil
}

func (d *ICloudDrive) ensureSession(ctx context.Context) error {
	h, err := d.health(ctx)
	if err != nil {
		return err
	}
	if h.OK {
		return nil
	}
	code := strings.TrimSpace(d.TwoFactorCode)
	askCode := fmt.Errorf("Apple 已向你的设备发送两步验证提示：请把设备上显示的 6 位验证码填进「两步验证码」，再保存一次")
	switch {
	case h.PendingLogin != "" && code == "":
		return askCode
	case h.PendingLogin == "" && strings.TrimSpace(d.Password) == "":
		return fmt.Errorf("还没有 iCloud 会话：请填写 Apple ID 和密码后保存，Apple 会推送两步验证")
	}
	body := map[string]string{"apple_id": d.AppleID}
	if h.PendingLogin != "" {
		body["code"] = code
	} else {
		body["password"] = d.Password
	}
	var r loginResp
	if err := d.call(ctx, http.MethodPost, "/v1/login", nil, body, &r); err != nil {
		return fmt.Errorf("iCloud 登录失败：%w（若提示账号或密码错误，先确认「中国大陆账号」开关与 Apple ID 地区一致）", err)
	}
	if r.Needs2FA {
		return askCode
	}
	return nil
}

func (d *ICloudDrive) List(ctx context.Context, dir model.Obj, args model.ListArgs) ([]model.Obj, error) {
	var r listResp
	if err := d.call(ctx, http.MethodGet, "/v1/list", url.Values{"id": {dir.GetID()}}, nil, &r); err != nil {
		return nil, err
	}
	out := make([]model.Obj, 0, len(r.Items))
	for _, e := range r.Items {
		out = append(out, e.toObj())
	}
	return out, nil
}

func (d *ICloudDrive) Link(ctx context.Context, file model.Obj, args model.LinkArgs) (*model.Link, error) {
	if file.IsDir() {
		return nil, errs.NotSupport
	}
	q := url.Values{"id": {file.GetID()}}
	rr := stream.RangeReaderFunc(func(ctx context.Context, hr http_range.Range) (io.ReadCloser, error) {
		u := strings.TrimRight(d.address, "/") + "/v1/raw?" + q.Encode()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil, err
		}
		req.Header = http_range.ApplyRangeToHttpHeader(hr, req.Header)
		req.Header.Set("Authorization", "Bearer "+d.token)
		res, err := d.client.Do(req)
		if err != nil {
			return nil, err
		}
		if res.StatusCode >= 400 {
			res.Body.Close()
			return nil, fmt.Errorf("bridge raw: %s", res.Status)
		}
		return res.Body, nil
	})
	return &model.Link{RangeReader: rr}, nil
}

func (d *ICloudDrive) MakeDir(ctx context.Context, parentDir model.Obj, dirName string) (model.Obj, error) {
	var e entry
	err := d.call(ctx, http.MethodPost, "/v1/mkdir", nil, map[string]string{"parent": parentDir.GetID(), "name": dirName}, &e)
	if err != nil {
		return nil, err
	}
	return e.toObj(), nil
}

func (d *ICloudDrive) Rename(ctx context.Context, srcObj model.Obj, newName string) (model.Obj, error) {
	var e entry
	err := d.call(ctx, http.MethodPost, "/v1/rename", nil, map[string]string{"id": srcObj.GetID(), "name": newName}, &e)
	if err != nil {
		return nil, err
	}
	return e.toObj(), nil
}

func (d *ICloudDrive) Move(ctx context.Context, srcObj, dstDir model.Obj) error {
	return d.call(ctx, http.MethodPost, "/v1/move", nil, map[string]string{"id": srcObj.GetID(), "to": dstDir.GetID()}, nil)
}

func (d *ICloudDrive) Copy(ctx context.Context, srcObj, dstDir model.Obj) error {
	return d.call(ctx, http.MethodPost, "/v1/copy", nil, map[string]string{"id": srcObj.GetID(), "to": dstDir.GetID()}, nil)
}

func (d *ICloudDrive) Remove(ctx context.Context, obj model.Obj) error {
	return d.call(ctx, http.MethodPost, "/v1/remove", nil, map[string]string{"id": obj.GetID()}, nil)
}

func (d *ICloudDrive) Put(ctx context.Context, dstDir model.Obj, file model.FileStreamer, up driver.UpdateProgress) (model.Obj, error) {
	body := driver.NewLimitedUploadStream(ctx, &driver.ReaderUpdatingProgress{
		Reader:         file,
		UpdateProgress: up,
	})
	q := url.Values{"parent": {dstDir.GetID()}, "name": {file.GetName()}}
	var e entry
	if err := d.do(ctx, http.MethodPut, "/v1/upload", q, body, file.GetSize(), "application/octet-stream", &e); err != nil {
		return nil, err
	}
	return e.toObj(), nil
}

// Other exposes refresh (re-read the mount root) and login (retry sign-in).
func (d *ICloudDrive) Other(ctx context.Context, args model.OtherArgs) (interface{}, error) {
	switch args.Method {
	case "refresh":
		var r map[string]any
		return r, d.call(ctx, http.MethodPost, "/v1/refresh", nil, map[string]string{}, &r)
	case "login":
		if err := d.ensureSession(ctx); err != nil {
			return nil, err
		}
		return map[string]any{"ok": true}, nil
	default:
		return nil, errs.NotSupport
	}
}

var _ driver.Driver = (*ICloudDrive)(nil)
var _ driver.GetRooter = (*ICloudDrive)(nil)
var _ driver.MkdirResult = (*ICloudDrive)(nil)
var _ driver.RenameResult = (*ICloudDrive)(nil)
var _ driver.Move = (*ICloudDrive)(nil)
var _ driver.Copy = (*ICloudDrive)(nil)
var _ driver.Remove = (*ICloudDrive)(nil)
var _ driver.PutResult = (*ICloudDrive)(nil)
var _ driver.Other = (*ICloudDrive)(nil)
