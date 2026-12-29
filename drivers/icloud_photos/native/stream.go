package native

import (
	"fmt"
	"io"
	"mime"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/OpenListTeam/OpenList/v4/pkg/http_range"
)

const maxThumbBytes = 8 << 20

type limitedReadCloser struct {
	io.Reader
	io.Closer
}

type sectionReadCloser struct {
	*io.SectionReader
	file *os.File
}

func (r *sectionReadCloser) Close() error {
	return r.file.Close()
}

func openStagedFile(path, rangeHeader string) (io.ReadCloser, string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, "", err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, "", err
	}
	ctype := mime.TypeByExtension(filepath.Ext(path))
	if rangeHeader == "" {
		return f, ctype, nil
	}
	ranges, err := http_range.ParseRange(rangeHeader, info.Size())
	if err != nil {
		f.Close()
		return nil, "", fmt.Errorf("staged Range: %w", err)
	}
	if len(ranges) != 1 {
		f.Close()
		return nil, "", fmt.Errorf("staged Range requires one range")
	}
	return &sectionReadCloser{SectionReader: io.NewSectionReader(f, ranges[0].Start, ranges[0].Length), file: f}, ctype, nil
}

var thumbExtByType = map[string]string{
	"image/jpeg": "jpg",
	"image/jpg":  "jpg",
	"image/png":  "png",
	"image/heic": "heic",
	"image/heif": "heif",
	"image/gif":  "gif",
	"image/webp": "webp",
}

var thumbCacheMu sync.Mutex

func (c *Client) cachedThumb(assetID string) (io.ReadCloser, string, error) {
	thumbCacheMu.Lock()
	defer thumbCacheMu.Unlock()
	dir := filepath.Join(c.cfg.DataDir, "thumbs", thumbPrefix(assetID))
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, "", nil
		}
		return nil, "", err
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		ext := strings.TrimPrefix(filepath.Ext(e.Name()), ".")
		if ext == "" || ext == "bin" {
			continue
		}
		f, err := os.Open(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		return f, mime.TypeByExtension("." + ext), nil
	}
	return nil, "", nil
}

func (c *Client) storeThumb(assetID string, data []byte, contentType string) error {
	if len(data) == 0 {
		return nil
	}
	mediaType, _, _ := mime.ParseMediaType(contentType)
	ext := thumbExtByType[strings.ToLower(mediaType)]
	if ext == "" {
		ext = "bin"
	}
	thumbCacheMu.Lock()
	defer thumbCacheMu.Unlock()
	dir := filepath.Join(c.cfg.DataDir, "thumbs", thumbPrefix(assetID))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".thumb-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	final := filepath.Join(dir, safeThumbName(assetID)+"."+ext)
	if err := os.Rename(tmpName, final); err != nil {
		return fmt.Errorf("store thumbnail: %w", err)
	}
	return nil
}

func thumbPrefix(assetID string) string {
	s := safeThumbName(assetID)
	if len(s) < 2 {
		return "x"
	}
	return s[:2]
}

func safeThumbName(assetID string) string {
	var b strings.Builder
	for _, r := range assetID {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
			b.WriteRune(r)
		}
		if b.Len() >= 64 {
			break
		}
	}
	if b.Len() == 0 {
		return "x"
	}
	return b.String()
}
