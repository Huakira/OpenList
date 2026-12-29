package native

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/proxy"

	"github.com/OpenListTeam/OpenList/v4/pkg/http_range"
)

// Client owns the authenticated iCloud session, local index and HTTP transport.
type Client struct {
	cfg       Config
	http      *http.Client
	auth      *authState
	index     *Index
	backend   photoBackend
	write     *clientWriteState
	mu        sync.RWMutex
	freshMu   sync.Mutex
	lastFresh time.Time
}

func New(cfg Config) (*Client, error) {
	if strings.TrimSpace(cfg.AppleID) == "" {
		return nil, fmt.Errorf("Apple ID is required")
	}
	if strings.TrimSpace(cfg.DataDir) == "" {
		return nil, fmt.Errorf("data directory is required")
	}
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return nil, err
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, err
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if err := configureProxy(transport, cfg.Proxy); err != nil {
		return nil, err
	}
	idx, err := openIndex(filepath.Join(cfg.DataDir, "index.sqlite3"), cfg.ShowSmartAlbums)
	if err != nil {
		return nil, err
	}
	c := &Client{
		cfg:   cfg,
		http:  &http.Client{Transport: transport, Jar: jar, Timeout: 0},
		index: idx,
	}
	c.auth = newAuthState(c)
	c.backend = &cloudKitBackend{client: c, assets: make(map[string]cachedAsset)}
	return c, nil
}

func (c *Client) EnsureSession(ctx context.Context, password, code string) error {
	return c.auth.ensure(ctx, password, code)
}

func (c *Client) PendingLogin() bool {
	return c.auth.Pending()
}

func (c *Client) List(ctx context.Context, dirID string) ([]Entry, error) {
	if err := c.ensureFresh(ctx); err != nil {
		return nil, err
	}
	return c.index.List(dirID)
}

func (c *Client) OpenRaw(ctx context.Context, fileID string, version Version, rangeHeader string) (io.ReadCloser, string, error) {
	if err := c.ensureFresh(ctx); err != nil {
		return nil, "", err
	}
	assetID, err := parseFileID(fileID)
	if err != nil {
		return nil, "", err
	}
	if _, ok := c.index.Asset(assetID); !ok {
		return nil, "", fmt.Errorf("asset %q not found", assetID)
	}
	if status, stagedPath, ok := c.index.UploadStatus(assetID); ok && status != "ready" {
		if version == VersionThumb {
			return nil, "", fmt.Errorf("thumbnail for %q is not ready", assetID)
		}
		if stagedPath == "" {
			return nil, "", fmt.Errorf("asset %q is %s and has no staged copy", assetID, status)
		}
		return openStagedFile(stagedPath, rangeHeader)
	}
	if version == VersionThumb {
		if body, ctype, err := c.cachedThumb(assetID); err != nil {
			return nil, "", err
		} else if body != nil {
			return body, ctype, nil
		}
	}
	for attempt := range 2 {
		u, err := c.backend.AssetURL(ctx, assetID, version)
		if err != nil {
			return nil, "", err
		}
		if u == "" {
			return nil, "", fmt.Errorf("no %s resource for %q", version, assetID)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil, "", err
		}
		if rangeHeader != "" {
			req.Header.Set("Range", rangeHeader)
		}
		res, err := c.http.Do(req)
		if err != nil {
			return nil, "", err
		}
		if res.StatusCode == http.StatusGone && attempt == 0 {
			res.Body.Close()
			if invalidator, ok := c.backend.(interface {
				InvalidateAssetURL(string, Version)
			}); ok {
				invalidator.InvalidateAssetURL(assetID, version)
				continue
			}
		}
		if res.StatusCode < 200 || res.StatusCode >= 300 {
			res.Body.Close()
			return nil, "", fmt.Errorf("iCloud download: %s", res.Status)
		}
		ctype := res.Header.Get("Content-Type")
		if version == VersionThumb {
			defer res.Body.Close()
			data, err := io.ReadAll(io.LimitReader(res.Body, maxThumbBytes+1))
			if err != nil {
				return nil, "", err
			}
			if len(data) > maxThumbBytes {
				return nil, "", fmt.Errorf("iCloud thumbnail %d bytes is larger than the thumbnail limit", len(data))
			}
			if err := c.storeThumb(assetID, data, ctype); err != nil {
				return nil, "", err
			}
			return io.NopCloser(bytes.NewReader(data)), ctype, nil
		}
		if rangeHeader != "" && res.StatusCode == http.StatusOK {
			if res.ContentLength < 0 {
				res.Body.Close()
				return nil, "", fmt.Errorf("iCloud ignored Range without Content-Length")
			}
			ranges, err := http_range.ParseRange(rangeHeader, res.ContentLength)
			if err != nil {
				res.Body.Close()
				return nil, "", fmt.Errorf("iCloud Range fallback: %w", err)
			}
			if len(ranges) != 1 {
				res.Body.Close()
				return nil, "", fmt.Errorf("iCloud Range fallback requires one range")
			}
			if _, err := io.CopyN(io.Discard, res.Body, ranges[0].Start); err != nil {
				res.Body.Close()
				return nil, "", fmt.Errorf("iCloud Range fallback seek: %w", err)
			}
			return &limitedReadCloser{Reader: io.LimitReader(res.Body, ranges[0].Length), Closer: res.Body}, ctype, nil
		}
		return res.Body, ctype, nil
	}
	return nil, "", fmt.Errorf("iCloud download remained expired")
}

func (c *Client) Refresh(ctx context.Context) error {
	token, tokenErr := c.backend.ChangeToken(ctx)
	state := c.writeState()
	state.mu.Lock()
	defer state.mu.Unlock()
	snap, err := c.backend.Snapshot(ctx)
	if err != nil {
		return err
	}
	if err := c.index.ReplaceSnapshot(snap); err != nil {
		return err
	}
	if tokenErr == nil && token != "" {
		return c.index.SetMeta("sync_token", token)
	}
	return nil
}

func (c *Client) ensureFresh(ctx context.Context) error {
	c.freshMu.Lock()
	defer c.freshMu.Unlock()
	if !c.lastFresh.IsZero() && time.Since(c.lastFresh) < time.Minute {
		return nil
	}
	token, err := c.backend.ChangeToken(ctx)
	if err == nil && token != "" {
		stored, _ := c.index.GetMeta("sync_token")
		if stored == token {
			c.lastFresh = time.Now()
			return nil
		}
	}
	if err := c.Refresh(ctx); err != nil {
		return err
	}
	c.lastFresh = time.Now()
	return nil
}

func (c *Client) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), 31*time.Minute)
	defer cancel()
	if err := c.WaitUploads(ctx); err != nil {
		return err
	}
	return c.index.Close()
}

func (c *Client) doJSON(ctx context.Context, method, rawURL string, body, out any) error {
	return c.do(ctx, method, rawURL, body, out, "application/json")
}

func (c *Client) doTextJSON(ctx context.Context, method, rawURL string, body, out any) error {
	return c.do(ctx, method, rawURL, body, out, "text/plain")
}

func (c *Client) do(ctx context.Context, method, rawURL string, body, out any, contentType string) error {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", contentType)
	}
	res, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
		return fmt.Errorf("iCloud %s %s: %s: %s", method, rawURL, res.Status, strings.TrimSpace(string(b)))
	}
	if out == nil {
		_, _ = io.Copy(io.Discard, res.Body)
		return nil
	}
	return json.NewDecoder(res.Body).Decode(out)
}

func parseFileID(id string) (string, error) {
	parts := strings.Split(id, "|")
	if len(parts) != 3 || parts[0] != "f" || parts[2] == "" {
		return "", fmt.Errorf("invalid iCloud file id %q", id)
	}
	return parts[2], nil
}

func configureProxy(transport *http.Transport, raw string) error {
	transport.Proxy = http.ProxyFromEnvironment
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid proxy: %w", err)
	}
	if u.Scheme == "socks5h" {
		u.Scheme = "socks5"
	}
	if u.Scheme == "socks5" {
		dialer, err := proxy.FromURL(u, proxy.Direct)
		if err != nil {
			return fmt.Errorf("invalid SOCKS5 proxy: %w", err)
		}
		contextDialer, ok := dialer.(proxy.ContextDialer)
		if !ok {
			return fmt.Errorf("SOCKS5 proxy does not support context dialing")
		}
		transport.Proxy = nil
		transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
			return contextDialer.DialContext(ctx, network, address)
		}
		return nil
	}
	transport.Proxy = http.ProxyURL(u)
	return nil
}
