// Package icloud_photos is the OpenList driver for iCloud Photos.
package icloud_photos

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/errs"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/stream"
	"github.com/OpenListTeam/OpenList/v4/pkg/http_range"

	icloudnative "github.com/OpenListTeam/OpenList/v4/drivers/icloud_photos/native"
)

type ICloudPhotos struct {
	model.Storage
	Addition
	client iCloudClient
}

func (d *ICloudPhotos) Config() driver.Config          { return config }
func (d *ICloudPhotos) GetAddition() driver.Additional { return &d.Addition }

func (d *ICloudPhotos) Init(ctx context.Context) error {
	if strings.TrimSpace(d.AppleID) == "" {
		return fmt.Errorf("请填写 Apple ID")
	}
	if d.RootFolderID == "" {
		d.RootFolderID = "root"
	}
	if strings.TrimSpace(d.DataDir) == "" {
		d.DataDir = filepath.Join(conf.DataDir, "icloud-photos")
	}
	if abs, err := filepath.Abs(d.DataDir); err == nil {
		d.DataDir = abs
	}
	c, err := ensureNativeClient(ctx, d)
	if err != nil {
		switch {
		case errors.Is(err, icloudnative.ErrTwoFactorRequired):
			return fmt.Errorf("Apple 已向你的设备发送两步验证提示：请把设备上显示的 6 位验证码填进「两步验证码」，再保存一次")
		case errors.Is(err, icloudnative.ErrPasswordRequired):
			return fmt.Errorf("还没有 iCloud 会话：请填写 Apple ID 和密码后保存，Apple 会推送两步验证")
		case errors.Is(err, icloudnative.ErrRepairRequired):
			return fmt.Errorf("Apple 要求修复登录会话，请重新完成账号登录/验证")
		default:
			return fmt.Errorf("iCloud 登录失败：%w（若提示账号或密码错误，先确认「中国区账号」开关与 Apple ID 地区一致：中国大陆填 icloud.com.cn，其余地区用国际版）", err)
		}
	}
	d.client = c
	return nil
}

func (d *ICloudPhotos) Drop(ctx context.Context) error {
	releaseNativeClient(d)
	d.client = nil
	return nil
}

func (d *ICloudPhotos) List(ctx context.Context, dir model.Obj, args model.ListArgs) ([]model.Obj, error) {
	entries, err := d.client.List(ctx, dir.GetID())
	if err != nil {
		return nil, err
	}
	out := make([]model.Obj, 0, len(entries))
	for _, e := range entries {
		if !d.ShowSmartAlbums && strings.HasPrefix(e.ID, "smart:") {
			continue
		}
		out = append(out, objWithThumb(ctx, entryFromNative(e), args.ReqPath))
	}
	return out, nil
}

const maxThumbBytes = 8 << 20

func (d *ICloudPhotos) Link(ctx context.Context, file model.Obj, args model.LinkArgs) (*model.Link, error) {
	if args.Type == "thumb" {
		body, ctype, err := d.client.OpenRaw(ctx, file.GetID(), icloudnative.VersionThumb, "")
		if err != nil {
			return nil, err
		}
		defer body.Close()
		data, err := io.ReadAll(io.LimitReader(body, maxThumbBytes+1))
		if err != nil {
			return nil, err
		}
		if len(data) > maxThumbBytes {
			return nil, fmt.Errorf("iCloud thumbnail %d bytes is larger than the thumbnail limit", len(data))
		}
		if len(data) == 0 {
			return nil, errs.NotSupport
		}
		if ctype == "application/octet-stream" {
			ctype = ""
		}
		size := int64(len(data))
		rr := stream.RangeReaderFunc(func(ctx context.Context, hr http_range.Range) (io.ReadCloser, error) {
			start := hr.Start
			if start < 0 {
				start = 0
			}
			if start > size {
				start = size
			}
			length := hr.Length
			if length < 0 || start+length > size {
				length = size - start
			}
			return io.NopCloser(io.NewSectionReader(bytes.NewReader(data), start, length)), nil
		})
		link := &model.Link{ContentLength: size, RangeReader: rr}
		if ctype != "" {
			link.Header = http.Header{"Content-Type": []string{ctype}}
		}
		return link, nil
	}

	rr := stream.RangeReaderFunc(func(ctx context.Context, hr http_range.Range) (io.ReadCloser, error) {
		header := http_range.ApplyRangeToHttpHeader(hr, nil)
		body, _, err := d.client.OpenRaw(ctx, file.GetID(), icloudnative.VersionOriginal, header.Get("Range"))
		if err != nil {
			return nil, err
		}
		return body, nil
	})
	return &model.Link{RangeReader: rr}, nil
}

func (d *ICloudPhotos) MakeDir(ctx context.Context, parentDir model.Obj, dirName string) (model.Obj, error) {
	e, err := d.client.MakeDir(ctx, parentDir.GetID(), dirName)
	if err != nil {
		return nil, mapNativeWriteError(err)
	}
	return entryFromNative(e).toObj(), nil
}

func (d *ICloudPhotos) Rename(ctx context.Context, srcObj model.Obj, newName string) (model.Obj, error) {
	e, err := d.client.Rename(ctx, srcObj.GetID(), newName)
	if err != nil {
		return nil, mapNativeWriteError(err)
	}
	return entryFromNative(e).toObj(), nil
}

func (d *ICloudPhotos) Move(ctx context.Context, srcObj, dstDir model.Obj) error {
	return mapNativeWriteError(d.client.Move(ctx, srcObj.GetID(), dstDir.GetID()))
}

func (d *ICloudPhotos) Copy(ctx context.Context, srcObj, dstDir model.Obj) error {
	return mapNativeWriteError(d.client.Copy(ctx, srcObj.GetID(), dstDir.GetID()))
}

func (d *ICloudPhotos) Remove(ctx context.Context, obj model.Obj) error {
	return mapNativeWriteError(d.client.Remove(ctx, obj.GetID()))
}

func (d *ICloudPhotos) Put(ctx context.Context, dstDir model.Obj, file model.FileStreamer, up driver.UpdateProgress) (model.Obj, error) {
	progress := func(done, total int64) {
		if total > 0 && up != nil {
			up(float64(done) * 100 / float64(total))
		}
	}
	e, err := d.client.Put(ctx, dstDir.GetID(), file.GetName(), file, file.GetSize(), progress)
	if err != nil {
		return nil, mapNativeWriteError(err)
	}
	return entryFromNative(e).toObj(), nil
}

func (d *ICloudPhotos) Other(ctx context.Context, args model.OtherArgs) (interface{}, error) {
	switch args.Method {
	case "refresh":
		return nil, d.client.Refresh(ctx)
	case "login":
		if err := d.client.EnsureSession(ctx, d.Password, d.TwoFactorCode); err != nil {
			return nil, err
		}
		return map[string]any{"ok": true}, nil
	case "favorite", "unfavorite", "hide", "unhide", "recover", "purge":
		if args.Obj == nil {
			return nil, errs.ObjectNotFound
		}
		return nil, mapNativeWriteError(d.client.Other(ctx, args.Method, args.Obj.GetID()))
	default:
		return nil, errs.NotSupport
	}
}

func mapNativeWriteError(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, icloudnative.ErrNotFound):
		return fmt.Errorf("%w: %v", errs.ObjectNotFound, err)
	case errors.Is(err, icloudnative.ErrConflict):
		return fmt.Errorf("%w: %v", errs.ObjectAlreadyExists, err)
	case errors.Is(err, icloudnative.ErrReadOnly), errors.Is(err, icloudnative.ErrForbidden):
		return fmt.Errorf("%w: %v", errs.PermissionDenied, err)
	default:
		return err
	}
}

func entryFromNative(e icloudnative.Entry) entry {
	return entry{
		ID:       e.ID,
		Name:     e.Name,
		IsDir:    e.IsDir,
		Size:     e.Size,
		Modified: e.Modified.Format(timeRFC3339Nano),
		Created:  e.Created.Format(timeRFC3339Nano),
		Status:   e.Status,
	}
}

const timeRFC3339Nano = "2006-01-02T15:04:05.999999999Z07:00"

var _ driver.Driver = (*ICloudPhotos)(nil)
var _ driver.MkdirResult = (*ICloudPhotos)(nil)
var _ driver.RenameResult = (*ICloudPhotos)(nil)
var _ driver.Move = (*ICloudPhotos)(nil)
var _ driver.Copy = (*ICloudPhotos)(nil)
var _ driver.Remove = (*ICloudPhotos)(nil)
var _ driver.PutResult = (*ICloudPhotos)(nil)
var _ driver.Other = (*ICloudPhotos)(nil)
