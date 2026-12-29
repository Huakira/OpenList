package native

import (
	"context"
	"errors"
	"io"
	"time"
)

// Config is the storage configuration needed by the native iCloud client.
type Config struct {
	AppleID         string
	China           bool
	DataDir         string
	Proxy           string
	ShowSmartAlbums bool
	ReadOnly        bool
	WriteExisting   bool

	// Optional endpoint overrides used by deterministic tests.
	SetupEndpoint string
	AuthEndpoint  string
	HomeEndpoint  string
}

// Entry is one object returned by the local iCloud index.
type Entry struct {
	ID       string
	Name     string
	IsDir    bool
	Size     int64
	Modified time.Time
	Created  time.Time
	Status   string
}

type Version string

const (
	VersionOriginal Version = "original"
	VersionThumb    Version = "thumb"
)

var (
	ErrTwoFactorRequired = errors.New("two-factor code required")
	ErrPasswordRequired  = errors.New("password required")
)

type assetRecord struct {
	ID       string
	Filename string
	Size     int64
	Created  time.Time
	Modified time.Time
	ItemType string
	Favorite bool
	Hidden   bool
	Deleted  bool
	Live     bool
	Status   string
}

type albumRecord struct {
	ID       string
	Name     string
	ParentID string
	IsFolder bool
}

type snapshot struct {
	Assets  []assetRecord
	Albums  []albumRecord
	Members map[string][]string
	Smart   map[string][]string
}

type photoBackend interface {
	ChangeToken(context.Context) (string, error)
	Snapshot(context.Context) (snapshot, error)
	AssetURL(context.Context, string, Version) (string, error)
}

type photoWriter interface {
	CreateAlbum(context.Context, string, string) (albumRecord, error)
	RenameAlbum(context.Context, string, string) error
	DeleteAlbum(context.Context, string) error
	AddToAlbum(context.Context, string, string) error
	RemoveFromAlbum(context.Context, string, string) error
	SetFlag(context.Context, string, string, bool) error
	Upload(context.Context, io.Reader, string, int64) (assetRecord, error)
}

type rawFile struct {
	Body        io.ReadCloser
	ContentType string
}
