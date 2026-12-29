package native

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

const (
	testAlbumPrefix = "__bridge_test_"
	archiveAlbum    = "__bridge_test_归档"
)

var (
	ErrReadOnly  = errors.New("iCloud Photos writes are disabled")
	ErrForbidden = errors.New("iCloud Photos operation is forbidden")
	ErrNotFound  = errors.New("iCloud Photos object was not found")
	ErrConflict  = errors.New("iCloud Photos object already exists")
	ErrInvalid   = errors.New("invalid iCloud Photos operation")
)

type objectKind string

const (
	kindRoot    objectKind = "root"
	kindAll     objectKind = "all"
	kindDeleted objectKind = "deleted"
	kindSmart   objectKind = "smart"
	kindAlbum   objectKind = "album"
	kindFolder  objectKind = "folder"
	kindArchive objectKind = "archive"
)

func writeError(kind error, format string, args ...any) error {
	return fmt.Errorf("%w: %s", kind, fmt.Sprintf(format, args...))
}

func backendWriteError(op string, err error) error {
	if err == nil {
		return nil
	}
	text := strings.ToLower(err.Error())
	switch {
	case strings.Contains(text, "not found"), strings.Contains(text, "does not exist"), strings.Contains(text, "unknown"):
		return writeError(ErrNotFound, "%s: %v", op, err)
	case strings.Contains(text, "conflict"), strings.Contains(text, "already exists"):
		return writeError(ErrConflict, "%s: %v", op, err)
	case strings.Contains(text, "forbidden"), strings.Contains(text, "permission"), strings.Contains(text, "unauthorized"):
		return writeError(ErrForbidden, "%s: %v", op, err)
	case strings.Contains(text, "invalid"), strings.Contains(text, "bad request"):
		return writeError(ErrInvalid, "%s: %v", op, err)
	default:
		return fmt.Errorf("iCloud %s: %w", op, err)
	}
}

func (c *Client) writer() (photoWriter, error) {
	w, ok := c.backend.(photoWriter)
	if !ok {
		return nil, writeError(ErrForbidden, "configured iCloud backend does not support writes")
	}
	return w, nil
}

func (c *Client) writable() error {
	if c.cfg.ReadOnly {
		return ErrReadOnly
	}
	return nil
}

func (c *Client) needAlbum(id string) error {
	if _, ok := c.index.Album(id); !ok {
		return writeError(ErrNotFound, "album %q", id)
	}
	if c.cfg.WriteExisting {
		return nil
	}
	owned, err := c.index.IsOwned("album", id)
	if err != nil {
		return err
	}
	if !owned {
		return writeError(ErrForbidden, "whitelist: album %q was not created by this client", id)
	}
	return nil
}

func (c *Client) needAsset(id string) error {
	a, ok := c.index.Asset(id)
	if !ok {
		return writeError(ErrNotFound, "asset %q", id)
	}
	if a.Live {
		return writeError(ErrForbidden, "live photo %q is read-only", id)
	}
	if c.cfg.WriteExisting {
		return nil
	}
	owned, err := c.index.IsOwned("asset", id)
	if err != nil {
		return err
	}
	if !owned {
		return writeError(ErrForbidden, "whitelist: asset %q was not created by this client", id)
	}
	return nil
}

func validateAlbumName(c *Client, name string) error {
	if strings.TrimSpace(name) == "" || strings.ContainsAny(name, "/\\\x00") {
		return writeError(ErrInvalid, "invalid album name %q", name)
	}
	if !c.cfg.WriteExisting && !strings.HasPrefix(name, testAlbumPrefix) {
		return writeError(ErrForbidden, "whitelist: album names must start with %s", testAlbumPrefix)
	}
	return nil
}

func validateFileName(name string) error {
	if strings.TrimSpace(name) == "" || strings.ContainsAny(name, "/\\\x00") || name == "." || name == ".." {
		return writeError(ErrInvalid, "invalid file name %q", name)
	}
	return nil
}

func (c *Client) isArchiveAlbum(id string) bool {
	a, ok := c.index.AlbumByName(archiveAlbum, "")
	return ok && a.ID == id
}

func (c *Client) archiveID(ctx context.Context) (string, error) {
	if a, ok := c.index.AlbumByName(archiveAlbum, ""); ok {
		if err := c.needAlbum(a.ID); err != nil {
			return "", err
		}
		return a.ID, nil
	}
	if err := validateAlbumName(c, archiveAlbum); err != nil {
		return "", err
	}
	w, err := c.writer()
	if err != nil {
		return "", err
	}
	a, err := w.CreateAlbum(ctx, archiveAlbum, "")
	if err != nil {
		return "", backendWriteError("create archive album", err)
	}
	if err := c.index.PutAlbum(a); err != nil {
		return "", err
	}
	if err := c.index.Own("album", a.ID); err != nil {
		return "", err
	}
	return a.ID, nil
}

func (c *Client) kind(key string) (objectKind, string, error) {
	switch key {
	case "", "/", "root":
		return kindRoot, "", nil
	case "all":
		return kindAll, "", nil
	case "deleted":
		return kindDeleted, "", nil
	}
	prefix, id, ok := strings.Cut(key, ":")
	if !ok || id == "" {
		return "", "", writeError(ErrNotFound, "unknown directory %q", key)
	}
	switch prefix {
	case "smart":
		return kindSmart, id, nil
	case "album", "folder":
		if _, ok := c.index.Album(id); !ok {
			return "", "", writeError(ErrNotFound, "unknown directory %q", key)
		}
		a, _ := c.index.Album(id)
		if prefix == "album" && a.IsFolder {
			return "", "", writeError(ErrForbidden, "%q is a folder, not an album", key)
		}
		if prefix == "folder" && !a.IsFolder {
			return "", "", writeError(ErrForbidden, "%q is an album, not a folder", key)
		}
		if prefix == "album" {
			if c.isArchiveAlbum(id) {
				return kindArchive, id, nil
			}
			return kindAlbum, id, nil
		}
		return kindFolder, id, nil
	default:
		return "", "", writeError(ErrNotFound, "unknown directory %q", key)
	}
}

func albumEntry(a albumRecord) Entry {
	kind := "album"
	if a.IsFolder {
		kind = "folder"
	}
	return Entry{ID: kind + ":" + a.ID, Name: safeName(a.Name), IsDir: true}
}

func parseFileRef(id string) (string, string, error) {
	parts := strings.Split(id, "|")
	if len(parts) != 3 || parts[0] != "f" || parts[1] == "" || parts[2] == "" {
		return "", "", writeError(ErrInvalid, "invalid iCloud file id %q", id)
	}
	return parts[1], parts[2], nil
}

func parseObjectID(id string) (string, string, error) {
	prefix, ref, ok := strings.Cut(id, ":")
	if !ok || ref == "" {
		return "", "", writeError(ErrInvalid, "invalid object id %q", id)
	}
	return prefix, ref, nil
}

func (c *Client) MakeDir(ctx context.Context, parentID, name string) (Entry, error) {
	if err := c.writable(); err != nil {
		return Entry{}, err
	}
	state := c.writeState()
	state.mu.Lock()
	defer state.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return Entry{}, err
	}
	kind, parent, err := c.kind(parentID)
	if err != nil {
		return Entry{}, err
	}
	if kind != kindRoot && kind != kindFolder {
		return Entry{}, writeError(ErrForbidden, "cannot create an album inside %s", parentID)
	}
	if parent != "" {
		if a, _ := c.index.Album(parent); !a.IsFolder {
			return Entry{}, writeError(ErrForbidden, "parent %q is not a folder", parentID)
		}
		if err := c.needAlbum(parent); err != nil {
			return Entry{}, err
		}
	}
	if err := validateAlbumName(c, name); err != nil {
		return Entry{}, err
	}
	if _, ok := c.index.AlbumByName(name, parent); ok {
		return Entry{}, writeError(ErrConflict, "album %q already exists", name)
	}
	w, err := c.writer()
	if err != nil {
		return Entry{}, err
	}
	a, err := w.CreateAlbum(ctx, name, parent)
	if err != nil {
		return Entry{}, backendWriteError("create album", err)
	}
	if err := c.index.PutAlbum(a); err != nil {
		return Entry{}, err
	}
	if err := c.index.Own("album", a.ID); err != nil {
		return Entry{}, err
	}
	return albumEntry(a), nil
}

func (c *Client) Rename(ctx context.Context, objID, name string) (Entry, error) {
	if err := c.writable(); err != nil {
		return Entry{}, err
	}
	state := c.writeState()
	state.mu.Lock()
	defer state.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return Entry{}, err
	}
	if strings.HasPrefix(objID, "f|") {
		return Entry{}, writeError(ErrForbidden, "renaming photos is not supported")
	}
	if objID == "" || objID == "/" || objID == "root" || objID == "all" || objID == "deleted" {
		return Entry{}, writeError(ErrForbidden, "cannot rename %q", objID)
	}
	prefix, id, err := parseObjectID(objID)
	if err != nil {
		return Entry{}, err
	}
	if prefix != "album" && prefix != "folder" {
		return Entry{}, writeError(ErrForbidden, "cannot rename %q", objID)
	}
	a, ok := c.index.Album(id)
	if !ok {
		return Entry{}, writeError(ErrNotFound, "album %q", id)
	}
	if c.isArchiveAlbum(id) {
		return Entry{}, writeError(ErrForbidden, "the archive album cannot be renamed")
	}
	if err := c.needAlbum(id); err != nil {
		return Entry{}, err
	}
	if err := validateAlbumName(c, name); err != nil {
		return Entry{}, err
	}
	if other, ok := c.index.AlbumByName(name, a.ParentID); ok && other.ID != id {
		return Entry{}, writeError(ErrConflict, "album %q already exists", name)
	}
	w, err := c.writer()
	if err != nil {
		return Entry{}, err
	}
	if err := w.RenameAlbum(ctx, id, name); err != nil {
		return Entry{}, backendWriteError("rename album", err)
	}
	a.Name = name
	if err := c.index.PutAlbum(a); err != nil {
		return Entry{}, err
	}
	return albumEntry(a), nil
}

func (c *Client) archiveAsset(ctx context.Context, w photoWriter, assetID string) error {
	archiveID, err := c.archiveID(ctx)
	if err != nil {
		return err
	}
	if err := w.AddToAlbum(ctx, assetID, archiveID); err != nil {
		return backendWriteError("archive asset", err)
	}
	return c.index.AddMember(archiveID, assetID)
}

func (c *Client) removeDirectory(ctx context.Context, w photoWriter, kind objectKind, id string) error {
	if err := c.needAlbum(id); err != nil {
		return err
	}
	album, _ := c.index.Album(id)
	if (kind == kindFolder) != album.IsFolder {
		return writeError(ErrForbidden, "object %q has the wrong directory type", id)
	}
	if kind == kindFolder {
		children, err := c.index.ChildAlbums(id)
		if err != nil {
			return err
		}
		if len(children) != 0 {
			return writeError(ErrConflict, "folder %q is not empty", id)
		}
	} else {
		members, err := c.index.AlbumAssets(id)
		if err != nil {
			return err
		}
		for _, a := range members {
			if err := c.needAsset(a.ID); err != nil {
				return err
			}
		}
		for _, a := range members {
			if err := c.archiveAsset(ctx, w, a.ID); err != nil {
				return err
			}
		}
	}
	if err := w.DeleteAlbum(ctx, id); err != nil {
		return backendWriteError("delete album", err)
	}
	if err := c.index.DropAlbum(id); err != nil {
		return err
	}
	return c.index.Disown("album", id)
}

func (c *Client) Remove(ctx context.Context, objID string) error {
	if err := c.writable(); err != nil {
		return err
	}
	state := c.writeState()
	state.mu.Lock()
	defer state.mu.Unlock()
	w, err := c.writer()
	if err != nil {
		return err
	}
	if !strings.HasPrefix(objID, "f|") {
		if objID == "" || objID == "/" || objID == "root" || objID == "all" || objID == "deleted" {
			return writeError(ErrForbidden, "cannot delete %q", objID)
		}
		prefix, id, err := parseObjectID(objID)
		if err != nil {
			return err
		}
		if prefix != "album" && prefix != "folder" {
			return writeError(ErrForbidden, "cannot delete %q", objID)
		}
		if prefix == "album" && c.isArchiveAlbum(id) {
			return writeError(ErrForbidden, "the archive album cannot be deleted")
		}
		kind := kindAlbum
		if prefix == "folder" {
			kind = kindFolder
		}
		return c.removeDirectory(ctx, w, kind, id)
	}
	dirKey, assetID, err := parseFileRef(objID)
	if err != nil {
		return writeError(ErrInvalid, "%v", err)
	}
	kind, id, err := c.kind(dirKey)
	if err != nil {
		return err
	}
	if kind == kindArchive || kind == kindDeleted || kind == kindRoot {
		return writeError(ErrForbidden, "deleting from %s is not allowed", kind)
	}
	if err := c.needAsset(assetID); err != nil {
		return err
	}
	if kind == kindAlbum {
		if err := c.needAlbum(id); err != nil {
			return err
		}
		if err := c.archiveAsset(ctx, w, assetID); err != nil {
			return err
		}
		if err := w.RemoveFromAlbum(ctx, assetID, id); err != nil {
			return backendWriteError("remove asset from album", err)
		}
		return c.index.RemoveMember(id, assetID)
	}
	return c.archiveAsset(ctx, w, assetID)
}

func (c *Client) Move(ctx context.Context, fileID, toID string) error {
	if err := c.writable(); err != nil {
		return err
	}
	state := c.writeState()
	state.mu.Lock()
	defer state.mu.Unlock()
	if !strings.HasPrefix(fileID, "f|") {
		return writeError(ErrForbidden, "moving albums is not supported")
	}
	srcKey, assetID, err := parseFileRef(fileID)
	if err != nil {
		return writeError(ErrInvalid, "%v", err)
	}
	srcKind, srcID, err := c.kind(srcKey)
	if err != nil {
		return err
	}
	dstKind, dstID, err := c.kind(toID)
	if err != nil {
		return err
	}
	if err := c.needAsset(assetID); err != nil {
		return err
	}
	w, err := c.writer()
	if err != nil {
		return err
	}
	if srcKind == kindDeleted {
		if err := w.SetFlag(ctx, assetID, "deleted", false); err != nil {
			return backendWriteError("recover asset", err)
		}
		if err := c.index.SetFlag(assetID, "deleted", false); err != nil {
			return err
		}
		if dstKind == kindAlbum || dstKind == kindArchive {
			if err := c.needAlbum(dstID); err != nil {
				return err
			}
			if err := w.AddToAlbum(ctx, assetID, dstID); err != nil {
				return backendWriteError("restore asset to album", err)
			}
			return c.index.AddMember(dstID, assetID)
		}
		return nil
	}
	if dstKind != kindAlbum && dstKind != kindArchive {
		return writeError(ErrForbidden, "cannot move into %q", toID)
	}
	if srcKind == kindArchive {
		return writeError(ErrForbidden, "moving out of the archive is not allowed; use copy")
	}
	if err := c.needAlbum(dstID); err != nil {
		return err
	}
	if err := w.AddToAlbum(ctx, assetID, dstID); err != nil {
		return backendWriteError("add asset to destination album", err)
	}
	if err := c.index.AddMember(dstID, assetID); err != nil {
		return err
	}
	if srcKind == kindAlbum && srcID != dstID {
		if err := c.needAlbum(srcID); err != nil {
			return err
		}
		if err := w.RemoveFromAlbum(ctx, assetID, srcID); err != nil {
			return backendWriteError("remove asset from source album", err)
		}
		return c.index.RemoveMember(srcID, assetID)
	}
	return nil
}

func (c *Client) Copy(ctx context.Context, fileID, toID string) error {
	if err := c.writable(); err != nil {
		return err
	}
	state := c.writeState()
	state.mu.Lock()
	defer state.mu.Unlock()
	dstKind, dstID, err := c.kind(toID)
	if err != nil {
		return err
	}
	if dstKind != kindAlbum {
		return writeError(ErrForbidden, "cannot copy into %q", toID)
	}
	_, assetID, err := parseFileRef(fileID)
	if err != nil {
		return writeError(ErrInvalid, "%v", err)
	}
	if err := c.needAsset(assetID); err != nil {
		return err
	}
	if err := c.needAlbum(dstID); err != nil {
		return err
	}
	w, err := c.writer()
	if err != nil {
		return err
	}
	if err := w.AddToAlbum(ctx, assetID, dstID); err != nil {
		return backendWriteError("copy asset to album", err)
	}
	return c.index.AddMember(dstID, assetID)
}

func (c *Client) Other(ctx context.Context, op, fileID string) error {
	if err := c.writable(); err != nil {
		return err
	}
	flags := map[string]struct {
		name  string
		value bool
	}{
		"favorite":   {"favorite", true},
		"unfavorite": {"favorite", false},
		"hide":       {"hidden", true},
		"unhide":     {"hidden", false},
		"recover":    {"deleted", false},
		"purge":      {"deleted", true},
	}
	flag, ok := flags[op]
	if !ok {
		return writeError(ErrInvalid, "unknown operation %q", op)
	}
	state := c.writeState()
	state.mu.Lock()
	defer state.mu.Unlock()
	_, assetID, err := parseFileRef(fileID)
	if err != nil {
		return writeError(ErrInvalid, "%v", err)
	}
	if err := c.needAsset(assetID); err != nil {
		return err
	}
	w, err := c.writer()
	if err != nil {
		return err
	}
	if err := w.SetFlag(ctx, assetID, flag.name, flag.value); err != nil {
		return backendWriteError("set asset "+flag.name+" flag", err)
	}
	return c.index.SetFlag(assetID, flag.name, flag.value)
}
