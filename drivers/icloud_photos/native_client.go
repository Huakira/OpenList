package icloud_photos

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	icloudnative "github.com/OpenListTeam/OpenList/v4/drivers/icloud_photos/native"
)

type iCloudClient interface {
	EnsureSession(context.Context, string, string) error
	PendingLogin() bool
	List(context.Context, string) ([]icloudnative.Entry, error)
	OpenRaw(context.Context, string, icloudnative.Version, string) (io.ReadCloser, string, error)
	Refresh(context.Context) error
	MakeDir(context.Context, string, string) (icloudnative.Entry, error)
	Rename(context.Context, string, string) (icloudnative.Entry, error)
	Move(context.Context, string, string) error
	Copy(context.Context, string, string) error
	Remove(context.Context, string) error
	Put(context.Context, string, string, io.Reader, int64, func(int64, int64)) (icloudnative.Entry, error)
	Other(context.Context, string, string) error
	Close() error
}

type nativeClientEntry struct {
	key    string
	client iCloudClient
}

var nativeClients = struct {
	sync.Mutex
	items map[string]nativeClientEntry
}{items: make(map[string]nativeClientEntry)}

func nativeClientKey(d *ICloudPhotos) string {
	return strings.Join([]string{
		d.DataDir,
		strings.TrimSpace(d.AppleID),
		fmt.Sprintf("china=%t", d.China),
		fmt.Sprintf("smart=%t", d.ShowSmartAlbums),
		"proxy=" + strings.TrimSpace(d.EgressProxy),
		fmt.Sprintf("readonly=%t", d.ReadOnly),
		fmt.Sprintf("write_existing=%t", d.WriteExisting),
	}, "\x00")
}

func ensureNativeClient(ctx context.Context, d *ICloudPhotos) (iCloudClient, error) {
	key := nativeClientKey(d)
	for {
		nativeClients.Lock()
		entry, ok := nativeClients.items[d.DataDir]
		if ok && entry.key == key {
			nativeClients.Unlock()
			if err := entry.client.EnsureSession(ctx, d.Password, d.TwoFactorCode); err != nil {
				return nil, err
			}
			return entry.client, nil
		}
		if ok {
			delete(nativeClients.items, d.DataDir)
			nativeClients.Unlock()
			_ = entry.client.Close()
			continue
		}
		nativeClients.Unlock()

		c, err := icloudnative.New(icloudnative.Config{
			AppleID:         d.AppleID,
			China:           d.China,
			DataDir:         d.DataDir,
			Proxy:           d.EgressProxy,
			ShowSmartAlbums: d.ShowSmartAlbums,
			ReadOnly:        d.ReadOnly,
			WriteExisting:   d.WriteExisting,
		})
		if err != nil {
			return nil, err
		}
		sessionErr := c.EnsureSession(ctx, d.Password, d.TwoFactorCode)

		nativeClients.Lock()
		if existing, exists := nativeClients.items[d.DataDir]; exists {
			nativeClients.Unlock()
			_ = c.Close()
			if existing.key == key {
				if err := existing.client.EnsureSession(ctx, d.Password, d.TwoFactorCode); err != nil {
					return nil, err
				}
				return existing.client, nil
			}
			continue
		}
		nativeClients.items[d.DataDir] = nativeClientEntry{key: key, client: c}
		nativeClients.Unlock()

		if sessionErr != nil {
			if errors.Is(sessionErr, icloudnative.ErrTwoFactorRequired) {
				return nil, sessionErr
			}
			releaseNativeClient(d)
			return nil, sessionErr
		}
		return c, nil
	}
}

func releaseNativeClient(d *ICloudPhotos) {
	nativeClients.Lock()
	entry, ok := nativeClients.items[d.DataDir]
	if !ok {
		nativeClients.Unlock()
		return
	}
	if entry.client.PendingLogin() {
		nativeClients.Unlock()
		time.AfterFunc(10*time.Minute, func() {
			nativeClients.Lock()
			current, exists := nativeClients.items[d.DataDir]
			if exists && current.client == entry.client {
				delete(nativeClients.items, d.DataDir)
			}
			nativeClients.Unlock()
			_ = entry.client.Close()
		})
		return
	}
	delete(nativeClients.items, d.DataDir)
	nativeClients.Unlock()
	_ = entry.client.Close()
}
