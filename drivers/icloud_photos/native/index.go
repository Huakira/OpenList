package native

import (
	"crypto/sha1"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	_ "github.com/glebarez/sqlite"
)

const indexSchema = `
CREATE TABLE IF NOT EXISTS assets (
  id TEXT PRIMARY KEY, filename TEXT NOT NULL, size INTEGER NOT NULL,
  created TEXT NOT NULL, modified TEXT NOT NULL, item_type TEXT NOT NULL,
  favorite INTEGER NOT NULL DEFAULT 0, hidden INTEGER NOT NULL DEFAULT 0,
  deleted INTEGER NOT NULL DEFAULT 0, live INTEGER NOT NULL DEFAULT 0,
  status TEXT NOT NULL DEFAULT 'ready',
  staged_path TEXT
);
CREATE TABLE IF NOT EXISTS albums (
  id TEXT PRIMARY KEY, name TEXT NOT NULL, parent_id TEXT,
  is_folder INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS members (
  album_id TEXT NOT NULL, asset_id TEXT NOT NULL, PRIMARY KEY (album_id, asset_id)
);
CREATE TABLE IF NOT EXISTS smart (
  name TEXT NOT NULL, asset_id TEXT NOT NULL, PRIMARY KEY (name, asset_id)
);
CREATE TABLE IF NOT EXISTS names (
  dir_key TEXT NOT NULL, asset_id TEXT NOT NULL, display TEXT NOT NULL,
  PRIMARY KEY (dir_key, asset_id), UNIQUE (dir_key, display)
);
CREATE TABLE IF NOT EXISTS owned (
  kind TEXT NOT NULL, id TEXT NOT NULL, created_at TEXT NOT NULL,
  PRIMARY KEY (kind, id)
);
CREATE TABLE IF NOT EXISTS meta (key TEXT PRIMARY KEY, value TEXT);
CREATE INDEX IF NOT EXISTS assets_created ON assets(created);
CREATE INDEX IF NOT EXISTS members_asset ON members(asset_id);
CREATE INDEX IF NOT EXISTS smart_asset ON smart(asset_id);
`

var smartLabels = map[string]string{
	"Favorites":   "收藏",
	"Videos":      "视频",
	"Screenshots": "截屏",
	"Hidden":      "已隐藏",
	"Live":        "实况",
	"Panoramas":   "全景",
	"Bursts":      "连拍",
	"Slo-mo":      "慢动作",
	"Time-lapse":  "延时摄影",
}

// Index is the local SQLite mirror of the remote photo library.
type Index struct {
	mu        sync.Mutex
	db        *sql.DB
	showSmart bool
}

func openIndex(path string, showSmart bool) (*Index, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	// Keep all operations on one connection. This also makes the mutex protect
	// SQLite's in-process locking state as well as the index's transactions.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	if _, err := db.Exec("PRAGMA journal_mode=WAL"); err != nil {
		db.Close()
		return nil, err
	}
	if _, err := db.Exec("PRAGMA busy_timeout=5000"); err != nil {
		db.Close()
		return nil, err
	}
	if _, err := db.Exec(indexSchema); err != nil {
		db.Close()
		return nil, err
	}
	return &Index{db: db, showSmart: showSmart}, nil
}

func (idx *Index) Close() error {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	return idx.db.Close()
}

// ReplaceSnapshot replaces the remote-owned portion of the index atomically.
// Assets still being uploaded or processed locally are deliberately retained.
func (idx *Index) ReplaceSnapshot(snap snapshot) error {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	tx, err := idx.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.Exec("DELETE FROM assets WHERE status = 'ready'"); err != nil {
		return err
	}
	for _, table := range []string{"albums", "members", "smart"} {
		if _, err := tx.Exec("DELETE FROM " + table); err != nil {
			return err
		}
	}
	assetStmt, err := tx.Prepare(`INSERT OR REPLACE INTO assets
		(id, filename, size, created, modified, item_type, favorite, hidden,
		 deleted, live, status) VALUES (?,?,?,?,?,?,?,?,?,?,'ready')`)
	if err != nil {
		return err
	}
	defer assetStmt.Close()
	for _, a := range snap.Assets {
		if _, err := assetStmt.Exec(a.ID, a.Filename, a.Size, formatTime(a.Created),
			formatTime(a.Modified), a.ItemType, boolInt(a.Favorite), boolInt(a.Hidden),
			boolInt(a.Deleted), boolInt(a.Live)); err != nil {
			return err
		}
	}
	albumStmt, err := tx.Prepare("INSERT INTO albums (id, name, parent_id, is_folder) VALUES (?,?,?,?)")
	if err != nil {
		return err
	}
	defer albumStmt.Close()
	for _, a := range snap.Albums {
		var parent any
		if a.ParentID != "" {
			parent = a.ParentID
		}
		if _, err := albumStmt.Exec(a.ID, a.Name, parent, boolInt(a.IsFolder)); err != nil {
			return err
		}
	}
	memberStmt, err := tx.Prepare("INSERT OR IGNORE INTO members (album_id, asset_id) VALUES (?,?)")
	if err != nil {
		return err
	}
	defer memberStmt.Close()
	for albumID, ids := range snap.Members {
		for _, id := range ids {
			if _, err := memberStmt.Exec(albumID, id); err != nil {
				return err
			}
		}
	}
	smartStmt, err := tx.Prepare("INSERT OR IGNORE INTO smart (name, asset_id) VALUES (?,?)")
	if err != nil {
		return err
	}
	defer smartStmt.Close()
	for name, ids := range snap.Smart {
		for _, id := range ids {
			if _, err := smartStmt.Exec(name, id); err != nil {
				return err
			}
		}
	}
	if _, err := tx.Exec("INSERT OR REPLACE INTO meta (key, value) VALUES ('last_sync', ?)", formatTime(time.Now())); err != nil {
		return err
	}
	return tx.Commit()
}

func (idx *Index) SetMeta(key, value string) error {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	_, err := idx.db.Exec("INSERT OR REPLACE INTO meta (key, value) VALUES (?,?)", key, value)
	return err
}

func (idx *Index) GetMeta(key string) (string, error) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	var value string
	err := idx.db.QueryRow("SELECT value FROM meta WHERE key=?", key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return value, err
}

func (idx *Index) UploadStatus(id string) (status, stagedPath string, ok bool) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	var staged sql.NullString
	err := idx.db.QueryRow("SELECT status, staged_path FROM assets WHERE id=?", id).Scan(&status, &staged)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", false
	}
	if err != nil {
		return "", "", false
	}
	return status, staged.String, true
}

func (idx *Index) Asset(id string) (assetRecord, bool) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	var a assetRecord
	var created, modified string
	err := idx.db.QueryRow(`SELECT id, filename, size, created, modified, item_type,
		favorite, hidden, deleted, live, status FROM assets WHERE id=?`, id).Scan(
		&a.ID, &a.Filename, &a.Size, &created, &modified, &a.ItemType,
		&a.Favorite, &a.Hidden, &a.Deleted, &a.Live, &a.Status)
	if errors.Is(err, sql.ErrNoRows) {
		return assetRecord{}, false
	}
	if err != nil {
		return assetRecord{}, false
	}
	a.Created = parseTime(created)
	a.Modified = parseTime(modified)
	return a, true
}

func (idx *Index) List(dirID string) ([]Entry, error) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if dirID == "" || dirID == "/" {
		dirID = "root"
	}
	switch dirID {
	case "root":
		return idx.listRoot()
	case "all":
		return idx.listAssets("SELECT "+assetColumns+" FROM assets a WHERE a.deleted=0 AND a.hidden=0 ORDER BY a.created, a.id", dirID)
	case "deleted":
		return idx.listAssets("SELECT "+assetColumns+" FROM assets a WHERE a.deleted=1 ORDER BY a.created, a.id", dirID)
	}
	kind, id, ok := strings.Cut(dirID, ":")
	if !ok || id == "" {
		return nil, fmt.Errorf("unknown directory %q", dirID)
	}
	switch kind {
	case "smart":
		return idx.listAssets("SELECT "+assetColumns+" FROM assets a JOIN smart s ON s.asset_id=a.id WHERE s.name=? AND a.deleted=0 ORDER BY a.created, a.id", dirID, id)
	case "album":
		var exists bool
		if err := idx.db.QueryRow("SELECT 1 FROM albums WHERE id=? AND is_folder=0", id).Scan(&exists); errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("unknown directory %q", dirID)
		} else if err != nil {
			return nil, err
		}
		return idx.listAssets("SELECT "+assetColumns+" FROM assets a JOIN members m ON m.asset_id=a.id WHERE m.album_id=? AND a.deleted=0 ORDER BY a.created, a.id", dirID, id)
	case "folder":
		return idx.listDirectories(id, nil)
	default:
		return nil, fmt.Errorf("unknown directory %q", dirID)
	}
}

func (idx *Index) listRoot() ([]Entry, error) {
	out := []Entry{{ID: "all", Name: "全部照片", IsDir: true}}
	if idx.showSmart {
		rows, err := idx.db.Query("SELECT DISTINCT name FROM smart ORDER BY name")
		if err != nil {
			return nil, err
		}
		var names []string
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				rows.Close()
				return nil, err
			}
			if _, ok := smartLabels[name]; ok {
				names = append(names, name)
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
		for _, name := range names {
			out = append(out, Entry{ID: "smart:" + name, Name: smartLabels[name], IsDir: true})
		}
	}
	out = append(out, Entry{ID: "deleted", Name: "最近删除", IsDir: true})
	children, err := idx.listDirectories("", out)
	if err != nil {
		return nil, err
	}
	return append(out, children...), nil
}

func (idx *Index) listDirectories(parentID string, taken []Entry) ([]Entry, error) {
	rows, err := idx.db.Query("SELECT id, name, parent_id, is_folder FROM albums WHERE parent_id IS ?", nullableString(parentID))
	if err != nil {
		return nil, err
	}
	var albums []albumRecord
	for rows.Next() {
		var a albumRecord
		var parent sql.NullString
		if err := rows.Scan(&a.ID, &a.Name, &parent, &a.IsFolder); err != nil {
			rows.Close()
			return nil, err
		}
		a.ParentID = parent.String
		albums = append(albums, a)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	sort.Slice(albums, func(i, j int) bool {
		a, b := safeName(albums[i].Name), safeName(albums[j].Name)
		if a != b {
			return a < b
		}
		return albums[i].ID < albums[j].ID
	})
	used := make(map[string]bool, len(taken)+len(albums))
	for _, e := range taken {
		used[e.Name] = true
	}
	out := make([]Entry, 0, len(albums))
	for _, a := range albums {
		base := safeName(a.Name)
		name := base
		if used[name] {
			unique := false
			for _, length := range []int{4, 6, 8, 40} {
				candidate := base + "~" + shortID(a.ID, length)
				if !used[candidate] {
					name = candidate
					unique = true
					break
				}
			}
			if !unique {
				return nil, fmt.Errorf("cannot name album %q", a.ID)
			}
		}
		used[name] = true
		kind := "album"
		if a.IsFolder {
			kind = "folder"
		}
		out = append(out, Entry{ID: kind + ":" + a.ID, Name: name, IsDir: true})
	}
	return out, nil
}

const assetColumns = `a.id, a.filename, a.size, a.created, a.modified,
	a.item_type, a.favorite, a.hidden, a.deleted, a.live, a.status`

func (idx *Index) listAssets(query, dirID string, args ...any) ([]Entry, error) {
	rows, err := idx.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var assets []assetRecord
	for rows.Next() {
		var a assetRecord
		var created, modified string
		if err := rows.Scan(&a.ID, &a.Filename, &a.Size, &created, &modified,
			&a.ItemType, &a.Favorite, &a.Hidden, &a.Deleted, &a.Live, &a.Status); err != nil {
			return nil, err
		}
		a.Created = parseTime(created)
		a.Modified = parseTime(modified)
		assets = append(assets, a)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return idx.displayFiles(dirID, assets)
}

func (idx *Index) displayFiles(dirID string, assets []assetRecord) ([]Entry, error) {
	rows, err := idx.db.Query("SELECT asset_id, display FROM names WHERE dir_key=?", dirID)
	if err != nil {
		return nil, err
	}
	existing := make(map[string]string)
	for rows.Next() {
		var id, name string
		if err := rows.Scan(&id, &name); err != nil {
			rows.Close()
			return nil, err
		}
		existing[id] = name
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	taken := make(map[string]bool, len(existing))
	for _, name := range existing {
		taken[name] = true
	}
	out := make([]Entry, 0, len(assets))
	for _, a := range assets {
		name, ok := existing[a.ID]
		if !ok {
			name, err = uniqueFileName(a, taken)
			if err != nil {
				return nil, err
			}
			if _, err := idx.db.Exec("INSERT INTO names (dir_key, asset_id, display) VALUES (?,?,?)", dirID, a.ID, name); err != nil {
				return nil, err
			}
			taken[name] = true
		}
		out = append(out, Entry{
			ID:       "f|" + dirID + "|" + a.ID,
			Name:     name,
			Size:     a.Size,
			Modified: a.Modified,
			Created:  a.Created,
			Status:   a.Status,
		})
	}
	return out, nil
}

func (idx *Index) PutAsset(a assetRecord, status string) error {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	_, err := idx.db.Exec(`INSERT OR REPLACE INTO assets
		(id, filename, size, created, modified, item_type, favorite, hidden,
		 deleted, live, status, staged_path)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,NULL)`, a.ID, a.Filename, a.Size,
		formatTime(a.Created), formatTime(a.Modified), a.ItemType,
		boolInt(a.Favorite), boolInt(a.Hidden), boolInt(a.Deleted), boolInt(a.Live), status)
	return err
}

func (idx *Index) ReplaceAssetID(oldID string, a assetRecord) error {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	tx, err := idx.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec("DELETE FROM assets WHERE id=?", oldID); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO assets
		(id, filename, size, created, modified, item_type, favorite, hidden,
		 deleted, live, status, staged_path)
		VALUES (?,?,?,?,?,?,?,?,?,?,'ready',NULL)`, a.ID, a.Filename, a.Size,
		formatTime(a.Created), formatTime(a.Modified), a.ItemType,
		boolInt(a.Favorite), boolInt(a.Hidden), boolInt(a.Deleted), boolInt(a.Live)); err != nil {
		return err
	}
	for _, table := range []string{"members", "names"} {
		if _, err := tx.Exec("UPDATE "+table+" SET asset_id=? WHERE asset_id=?", a.ID, oldID); err != nil {
			return err
		}
	}
	if _, err := tx.Exec("UPDATE owned SET id=? WHERE kind='asset' AND id=?", a.ID, oldID); err != nil {
		return err
	}
	return tx.Commit()
}

func (idx *Index) PutAlbum(a albumRecord) error {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	_, err := idx.db.Exec(`INSERT OR REPLACE INTO albums (id, name, parent_id, is_folder)
		VALUES (?,?,?,?)`, a.ID, a.Name, nullableString(a.ParentID), boolInt(a.IsFolder))
	return err
}

func (idx *Index) DropAlbum(id string) error {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	tx, err := idx.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec("DELETE FROM albums WHERE id=?", id); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM members WHERE album_id=?", id); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM names WHERE dir_key=?", "album:"+id); err != nil {
		return err
	}
	return tx.Commit()
}

func (idx *Index) AddMember(albumID, assetID string) error {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	_, err := idx.db.Exec("INSERT OR IGNORE INTO members (album_id, asset_id) VALUES (?,?)", albumID, assetID)
	return err
}

func (idx *Index) RemoveMember(albumID, assetID string) error {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	tx, err := idx.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec("DELETE FROM members WHERE album_id=? AND asset_id=?", albumID, assetID); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM names WHERE dir_key=? AND asset_id=?", "album:"+albumID, assetID); err != nil {
		return err
	}
	return tx.Commit()
}

func (idx *Index) SetFlag(assetID, flag string, value bool) error {
	if flag != "favorite" && flag != "hidden" && flag != "deleted" {
		return fmt.Errorf("unknown asset flag %q", flag)
	}
	idx.mu.Lock()
	defer idx.mu.Unlock()
	_, err := idx.db.Exec("UPDATE assets SET "+flag+"=? WHERE id=?", boolInt(value), assetID)
	return err
}

func (idx *Index) Own(kind, id string) error {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	_, err := idx.db.Exec("INSERT OR IGNORE INTO owned (kind, id, created_at) VALUES (?,?,?)",
		kind, id, formatTime(time.Now()))
	return err
}

func (idx *Index) Disown(kind, id string) error {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	_, err := idx.db.Exec("DELETE FROM owned WHERE kind=? AND id=?", kind, id)
	return err
}

func (idx *Index) IsOwned(kind, id string) (bool, error) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	var owned bool
	err := idx.db.QueryRow("SELECT 1 FROM owned WHERE kind=? AND id=?", kind, id).Scan(&owned)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return owned, err
}

func (idx *Index) Album(id string) (albumRecord, bool) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	var a albumRecord
	var parent sql.NullString
	err := idx.db.QueryRow("SELECT id, name, parent_id, is_folder FROM albums WHERE id=?", id).Scan(
		&a.ID, &a.Name, &parent, &a.IsFolder)
	if errors.Is(err, sql.ErrNoRows) || err != nil {
		return albumRecord{}, false
	}
	a.ParentID = parent.String
	return a, true
}

func (idx *Index) AlbumByName(name, parentID string) (albumRecord, bool) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	var a albumRecord
	var parent sql.NullString
	err := idx.db.QueryRow("SELECT id, name, parent_id, is_folder FROM albums WHERE name=? AND parent_id IS ?",
		name, nullableString(parentID)).Scan(&a.ID, &a.Name, &parent, &a.IsFolder)
	if errors.Is(err, sql.ErrNoRows) || err != nil {
		return albumRecord{}, false
	}
	a.ParentID = parent.String
	return a, true
}

func (idx *Index) ChildAlbums(parentID string) ([]albumRecord, error) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	rows, err := idx.db.Query("SELECT id, name, parent_id, is_folder FROM albums WHERE parent_id IS ? ORDER BY name, id", nullableString(parentID))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var albums []albumRecord
	for rows.Next() {
		var a albumRecord
		var parent sql.NullString
		if err := rows.Scan(&a.ID, &a.Name, &parent, &a.IsFolder); err != nil {
			return nil, err
		}
		a.ParentID = parent.String
		albums = append(albums, a)
	}
	return albums, rows.Err()
}

func (idx *Index) AlbumAssets(albumID string) ([]assetRecord, error) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	return idx.queryAssets(`SELECT `+assetColumns+` FROM assets a
		JOIN members m ON m.asset_id=a.id WHERE m.album_id=? AND a.deleted=0
		ORDER BY a.created, a.id`, albumID)
}

func (idx *Index) AlbumsOf(assetID string) ([]string, error) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	rows, err := idx.db.Query("SELECT album_id FROM members WHERE asset_id=? ORDER BY album_id", assetID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (idx *Index) AllAssets(deleted bool) ([]assetRecord, error) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	query := "SELECT " + assetColumns + " FROM assets a WHERE a.deleted=0 AND a.hidden=0 ORDER BY a.created, a.id"
	if deleted {
		query = "SELECT " + assetColumns + " FROM assets a WHERE a.deleted=1 ORDER BY a.created, a.id"
	}
	return idx.queryAssets(query)
}

func (idx *Index) queryAssets(query string, args ...any) ([]assetRecord, error) {
	rows, err := idx.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var assets []assetRecord
	for rows.Next() {
		var a assetRecord
		var created, modified string
		if err := rows.Scan(&a.ID, &a.Filename, &a.Size, &created, &modified,
			&a.ItemType, &a.Favorite, &a.Hidden, &a.Deleted, &a.Live, &a.Status); err != nil {
			return nil, err
		}
		a.Created = parseTime(created)
		a.Modified = parseTime(modified)
		assets = append(assets, a)
	}
	return assets, rows.Err()
}

func safeName(name string) string {
	name = strings.NewReplacer("/", "／", "\\", "＼", "\x00", "").Replace(name)
	name = strings.TrimSpace(name)
	if name == "" {
		return "未命名"
	}
	return name
}

func shortID(id string, length int) string {
	sum := sha1.Sum([]byte(id))
	return hex.EncodeToString(sum[:])[:length]
}

func uniqueFileName(a assetRecord, taken map[string]bool) (string, error) {
	base := safeName(a.Filename)
	if !taken[base] {
		return base, nil
	}
	stem, dot, ext := base, "", ""
	if i := strings.LastIndexByte(base, '.'); i >= 0 {
		stem, dot, ext = base[:i], ".", base[i+1:]
	}
	for _, length := range []int{4, 6, 8, 40} {
		candidate := stem + "~" + shortID(a.ID, length) + dot + ext
		if !taken[candidate] {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("cannot name asset %q", a.ID)
}

func formatTime(t time.Time) string {
	return t.UTC().Format(time.RFC3339Nano)
}

func parseTime(value string) time.Time {
	t, _ := time.Parse(time.RFC3339Nano, value)
	return t.UTC()
}

func boolInt(value bool) int {
	if value {
		return 1
	}
	return 0
}

func nullableString(value string) any {
	if value == "" {
		return nil
	}
	return value
}
