package native

import (
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

var (
	testCreated  = time.Date(2024, 2, 3, 4, 5, 6, 123456789, time.FixedZone("UTC+8", 8*60*60))
	testModified = testCreated.Add(time.Hour)
)

func testAsset(id, name string) assetRecord {
	return assetRecord{
		ID: id, Filename: name, Size: 42, Created: testCreated,
		Modified: testModified, ItemType: "image", Status: "ready",
	}
}

func newTestIndex(t *testing.T, showSmart bool) *Index {
	t.Helper()
	idx, err := openIndex(filepath.Join(t.TempDir(), "index.sqlite3"), showSmart)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := idx.Close(); err != nil {
			t.Error(err)
		}
	})
	return idx
}

func replaceTestSnapshot(t *testing.T, idx *Index, snap snapshot) {
	t.Helper()
	if err := idx.ReplaceSnapshot(snap); err != nil {
		t.Fatal(err)
	}
}

func listTestDir(t *testing.T, idx *Index, dir string) []Entry {
	t.Helper()
	entries, err := idx.List(dir)
	if err != nil {
		t.Fatal(err)
	}
	return entries
}

func entryNames(entries []Entry) []string {
	names := make([]string, len(entries))
	for i, e := range entries {
		names[i] = e.Name
	}
	return names
}

func TestReplaceSnapshot(t *testing.T) {
	idx := newTestIndex(t, true)
	first := testAsset("a1", "one.jpg")
	first.Hidden = true
	replaceTestSnapshot(t, idx, snapshot{
		Assets:  []assetRecord{first, testAsset("a2", "two.jpg")},
		Albums:  []albumRecord{{ID: "album1", Name: "Trip"}},
		Members: map[string][]string{"album1": {"a1", "a2"}},
		Smart:   map[string][]string{"Favorites": {"a1"}},
	})
	if got := listTestDir(t, idx, "all"); len(got) != 1 || got[0].ID != "f|all|a2" {
		t.Fatalf("all filtering = %#v", got)
	}
	if got := listTestDir(t, idx, "smart:Favorites"); len(got) != 1 || got[0].ID != "f|smart:Favorites|a1" {
		t.Fatalf("smart listing = %#v", got)
	}
	if got := listTestDir(t, idx, "album:album1"); len(got) != 2 {
		t.Fatalf("album listing length = %d", len(got))
	}
	if token, err := idx.GetMeta("last_sync"); err != nil || token == "" {
		t.Fatalf("last_sync = %q, %v", token, err)
	}

	// Non-ready local work survives replacement of the remote snapshot.
	if _, err := idx.db.Exec(`INSERT INTO assets
		(id, filename, size, created, modified, item_type, status)
		VALUES ('staged', 'staged.jpg', 1, '2024-01-01T00:00:00Z', '2024-01-01T00:00:00Z', 'image', 'processing')`); err != nil {
		t.Fatal(err)
	}
	replaceTestSnapshot(t, idx, snapshot{Assets: []assetRecord{testAsset("a3", "three.jpg")}})
	if _, ok := idx.Asset("staged"); !ok {
		t.Fatal("non-ready asset was removed")
	}
	if _, ok := idx.Asset("a1"); ok {
		t.Fatal("ready asset from old snapshot survived")
	}
	if _, err := idx.List("album:album1"); err == nil {
		t.Fatal("deleted album remains listable")
	}
	if got := listTestDir(t, idx, "smart:Favorites"); len(got) != 0 {
		t.Fatalf("old smart members remain: %#v", got)
	}
}

func TestRootListingSmartAlbums(t *testing.T) {
	snap := snapshot{
		Albums: []albumRecord{
			{ID: "folder1", Name: " Folder ", IsFolder: true},
			{ID: "album1", Name: "Trip"},
		},
		Smart: map[string][]string{
			"Favorites": {"a1"}, "Videos": {"a2"}, "Screenshots": {"a3"},
			"Hidden": {"a4"}, "Live": {"a5"}, "Panoramas": {"a6"},
			"Bursts": {"a7"}, "Slo-mo": {"a8"}, "Time-lapse": {"a9"},
			"Unknown": {"a10"},
		},
	}
	idx := newTestIndex(t, true)
	replaceTestSnapshot(t, idx, snap)
	got := listTestDir(t, idx, "root")
	wantNames := []string{"全部照片", "连拍", "收藏", "已隐藏", "实况", "全景", "截屏", "慢动作", "延时摄影", "视频", "最近删除", "Folder", "Trip"}
	if names := entryNames(got); !reflect.DeepEqual(names, wantNames) {
		t.Fatalf("root names = %#v, want %#v", names, wantNames)
	}
	for _, e := range got {
		if !e.IsDir {
			t.Fatalf("root entry is not a directory: %#v", e)
		}
	}

	idxOff := newTestIndex(t, false)
	replaceTestSnapshot(t, idxOff, snap)
	got = listTestDir(t, idxOff, "root")
	wantNames = []string{"全部照片", "最近删除", "Folder", "Trip"}
	if names := entryNames(got); !reflect.DeepEqual(names, wantNames) {
		t.Fatalf("root names without smart albums = %#v", names)
	}
}

func TestFolderAndAlbumListings(t *testing.T) {
	idx := newTestIndex(t, false)
	replaceTestSnapshot(t, idx, snapshot{
		Assets: []assetRecord{
			testAsset("a1", "one.jpg"), testAsset("a2", "two.jpg"),
			{ID: "a3", Filename: "gone.jpg", Deleted: true},
		},
		Albums: []albumRecord{
			{ID: "folder", Name: "Parent", IsFolder: true},
			{ID: "child", Name: "Child", ParentID: "folder", IsFolder: true},
			{ID: "album", Name: "Album", ParentID: "folder"},
			{ID: "wrong", Name: "Wrong", IsFolder: true},
		},
		Members: map[string][]string{"album": {"a1", "a3"}, "wrong": {"a2"}},
	})
	got := listTestDir(t, idx, "folder:folder")
	want := []string{"Album", "Child"}
	if names := entryNames(got); !reflect.DeepEqual(names, want) {
		t.Fatalf("folder names = %#v", names)
	}
	for _, e := range got {
		if e.ID != "album:album" && e.ID != "folder:child" {
			t.Fatalf("wrong child id %q", e.ID)
		}
	}
	if got := listTestDir(t, idx, "album:album"); len(got) != 1 || got[0].ID != "f|album:album|a1" {
		t.Fatalf("album listing = %#v", got)
	}
	if _, err := idx.List("album:missing"); err == nil {
		t.Fatal("missing album did not fail")
	}
	if _, err := idx.List("bad:x"); err == nil {
		t.Fatal("invalid directory did not fail")
	}
}

func TestAllAndDeletedFilteringAndOrdering(t *testing.T) {
	idx := newTestIndex(t, false)
	early := testAsset("early", "early.jpg")
	early.Created = early.Created.Add(-time.Hour)
	hidden := testAsset("hidden", "hidden.jpg")
	hidden.Hidden = true
	hidden.Deleted = true
	deletedEarly := testAsset("deleted-early", "deleted-early.jpg")
	deletedEarly.Created = early.Created
	deletedEarly.Deleted = true
	replaceTestSnapshot(t, idx, snapshot{Assets: []assetRecord{
		testAsset("late", "late.jpg"), early, hidden, deletedEarly,
	}})
	for _, tc := range []struct {
		dir  string
		want []string
	}{
		{"all", []string{"f|all|early", "f|all|late"}},
		{"deleted", []string{"f|deleted|deleted-early", "f|deleted|hidden"}},
	} {
		got := listTestDir(t, idx, tc.dir)
		var ids []string
		for _, e := range got {
			ids = append(ids, e.ID)
			if e.Created.Location() != time.UTC || e.Modified.Location() != time.UTC {
				t.Fatalf("entry times not UTC: %#v", e)
			}
			wantCreated := testCreated
			if strings.Contains(e.ID, "early") {
				wantCreated = wantCreated.Add(-time.Hour)
			}
			if !e.Created.Equal(wantCreated) {
				t.Fatalf("created time changed: %#v", e)
			}
		}
		if !reflect.DeepEqual(ids, tc.want) {
			t.Fatalf("%s IDs = %#v, want %#v", tc.dir, ids, tc.want)
		}
	}
}

func TestStableUniqueFileNames(t *testing.T) {
	idx := newTestIndex(t, false)
	safe := testAsset("safe", " /bad\\name\x00.jpg ")
	first := testAsset("first", "same.jpg")
	second := testAsset("second", "same.jpg")
	replaceTestSnapshot(t, idx, snapshot{Assets: []assetRecord{safe, first, second}})
	got := listTestDir(t, idx, "all")
	if got[1].Name != "／bad＼name.jpg" {
		t.Fatalf("unsafe name was not translated: %q", got[1].Name)
	}
	if got[0].Name != "same.jpg" {
		t.Fatalf("first holder lost name: %q", got[0].Name)
	}
	wantSecond := "same~" + shortID("second", 4) + ".jpg"
	if got[2].Name != wantSecond {
		t.Fatalf("collision name = %q, want %q", got[2].Name, wantSecond)
	}
	// A repeated snapshot keeps the assignments, even if the query order changes.
	replaceTestSnapshot(t, idx, snapshot{Assets: []assetRecord{second, safe, first}})
	got = listTestDir(t, idx, "all")
	if got[0].Name != "same.jpg" || got[2].Name != wantSecond {
		t.Fatalf("names were not stable: %#v", entryNames(got))
	}
	// The same asset can retain a different display name in another directory.
	replaceTestSnapshot(t, idx, snapshot{
		Assets:  []assetRecord{first},
		Albums:  []albumRecord{{ID: "album", Name: "Album"}},
		Members: map[string][]string{"album": {"first"}},
	})
	if got := listTestDir(t, idx, "album:album"); got[0].Name != "same.jpg" {
		t.Fatalf("per-directory name = %q", got[0].Name)
	}
}

func TestFileNameCollisionLengths(t *testing.T) {
	a := testAsset("asset", "photo.jpg")
	taken := map[string]bool{"photo.jpg": true}
	for _, length := range []int{4, 6, 8} {
		taken["photo~"+shortID(a.ID, length)+".jpg"] = true
	}
	name, err := uniqueFileName(a, taken)
	if err != nil {
		t.Fatal(err)
	}
	if want := "photo~" + shortID(a.ID, 40) + ".jpg"; name != want {
		t.Fatalf("name = %q, want %q", name, want)
	}
	taken[name] = true
	if _, err := uniqueFileName(a, taken); err == nil {
		t.Fatal("exhausted collision suffixes did not fail")
	}
	if got := safeName(" \x00 "); got != "未命名" {
		t.Fatalf("empty safe name = %q", got)
	}
}

func TestDirectoryNameCollisions(t *testing.T) {
	idx := newTestIndex(t, false)
	replaceTestSnapshot(t, idx, snapshot{Albums: []albumRecord{
		{ID: "a", Name: "全部照片"},
		{ID: "b", Name: " Trip "},
		{ID: "c", Name: "Trip"},
		{ID: "d", Name: " /bad\\name\x00 "},
	}})
	got := listTestDir(t, idx, "root")
	want := []string{"全部照片", "最近删除", "Trip", "Trip~" + shortID("c", 4), "全部照片~" + shortID("a", 4), "／bad＼name"}
	if names := entryNames(got); !reflect.DeepEqual(names, want) {
		t.Fatalf("root names = %#v, want %#v", names, want)
	}
	for i, e := range got {
		for j := range got {
			other := got[j]
			if i != j && e.Name == other.Name {
				t.Fatalf("duplicate directory name %q", e.Name)
			}
		}
	}
}

func TestOwnership(t *testing.T) {
	idx := newTestIndex(t, false)
	if owned, err := idx.IsOwned("asset", "a1"); err != nil || owned {
		t.Fatalf("initial ownership = %v, %v", owned, err)
	}
	for range 2 {
		if err := idx.Own("asset", "a1"); err != nil {
			t.Fatal(err)
		}
	}
	if err := idx.Own("album", "a1"); err != nil {
		t.Fatal(err)
	}
	if owned, err := idx.IsOwned("asset", "a1"); err != nil || !owned {
		t.Fatalf("asset ownership = %v, %v", owned, err)
	}
	if err := idx.Disown("asset", "a1"); err != nil {
		t.Fatal(err)
	}
	if owned, err := idx.IsOwned("asset", "a1"); err != nil || owned {
		t.Fatalf("ownership after disown = %v, %v", owned, err)
	}
	if owned, err := idx.IsOwned("album", "a1"); err != nil || !owned {
		t.Fatalf("unrelated ownership = %v, %v", owned, err)
	}
}

func TestAssetFlags(t *testing.T) {
	idx := newTestIndex(t, false)
	if err := idx.PutAsset(testAsset("a1", "one.jpg"), "processing"); err != nil {
		t.Fatal(err)
	}
	for _, flag := range []string{"favorite", "hidden", "deleted"} {
		value := flag != "hidden"
		if err := idx.SetFlag("a1", flag, value); err != nil {
			t.Fatal(err)
		}
		a, ok := idx.Asset("a1")
		if !ok || a.Status != "processing" {
			t.Fatalf("asset = %#v, %v", a, ok)
		}
		got := map[string]bool{"favorite": a.Favorite, "hidden": a.Hidden, "deleted": a.Deleted, "live": a.Live}[flag]
		if got != value {
			t.Fatalf("%s = %v, want %v", flag, got, value)
		}
	}
	if err := idx.SetFlag("a1", "filename", true); err == nil {
		t.Fatal("invalid flag did not fail")
	}
}

func TestMembershipAndAlbumLifecycle(t *testing.T) {
	idx := newTestIndex(t, false)
	for _, a := range []albumRecord{
		{ID: "root", Name: "Root", IsFolder: true},
		{ID: "child", Name: "Child", ParentID: "root"},
		{ID: "other", Name: "Other", ParentID: "root", IsFolder: true},
	} {
		if err := idx.PutAlbum(a); err != nil {
			t.Fatal(err)
		}
	}
	if err := idx.PutAlbum(albumRecord{ID: "child", Name: "Renamed", ParentID: "root"}); err != nil {
		t.Fatal(err)
	}
	a, ok := idx.Album("child")
	if !ok || a.Name != "Renamed" || a.ParentID != "root" || a.IsFolder {
		t.Fatalf("album = %#v, %v", a, ok)
	}
	if _, ok := idx.Album("missing"); ok {
		t.Fatal("missing album found")
	}
	if a, ok := idx.AlbumByName("Renamed", "root"); !ok || a.ID != "child" {
		t.Fatalf("album by name = %#v, %v", a, ok)
	}
	if _, ok := idx.AlbumByName("Renamed", ""); ok {
		t.Fatal("album lookup ignored parent")
	}
	children, err := idx.ChildAlbums("root")
	if err != nil || len(children) != 2 || children[0].ID != "other" || children[1].ID != "child" {
		t.Fatalf("children = %#v, %v", children, err)
	}
	for _, id := range []string{"a1", "a2"} {
		if err := idx.PutAsset(testAsset(id, id+".jpg"), "ready"); err != nil {
			t.Fatal(err)
		}
		if err := idx.AddMember("child", id); err != nil {
			t.Fatal(err)
		}
		if err := idx.AddMember("child", id); err != nil {
			t.Fatal(err)
		}
	}
	ids, err := idx.AlbumsOf("a1")
	if err != nil || !reflect.DeepEqual(ids, []string{"child"}) {
		t.Fatalf("albums of asset = %#v, %v", ids, err)
	}
	if err := idx.RemoveMember("child", "a1"); err != nil {
		t.Fatal(err)
	}
	if ids, err := idx.AlbumsOf("a1"); err != nil || len(ids) != 0 {
		t.Fatalf("membership after removal = %#v, %v", ids, err)
	}
	if err := idx.RemoveMember("child", "a1"); err != nil {
		t.Fatal(err)
	}
	if err := idx.DropAlbum("child"); err != nil {
		t.Fatal(err)
	}
	if _, ok := idx.Album("child"); ok {
		t.Fatal("dropped album still exists")
	}
	if ids, err := idx.AlbumsOf("a2"); err != nil || len(ids) != 0 {
		t.Fatalf("membership after album drop = %#v, %v", ids, err)
	}
}

func TestAlbumAndAllAssetQueries(t *testing.T) {
	idx := newTestIndex(t, false)
	if err := idx.PutAlbum(albumRecord{ID: "album", Name: "Album"}); err != nil {
		t.Fatal(err)
	}
	early := testAsset("early", "early.jpg")
	early.Created = early.Created.Add(-time.Hour)
	hidden := testAsset("hidden", "hidden.jpg")
	hidden.Hidden = true
	deleted := testAsset("deleted", "deleted.jpg")
	deleted.Deleted = true
	for _, a := range []assetRecord{testAsset("late", "late.jpg"), early, hidden, deleted} {
		if err := idx.PutAsset(a, "ready"); err != nil {
			t.Fatal(err)
		}
		if err := idx.AddMember("album", a.ID); err != nil {
			t.Fatal(err)
		}
	}
	assets, err := idx.AlbumAssets("album")
	if err != nil || len(assets) != 3 {
		t.Fatalf("album assets = %#v, %v", assets, err)
	}
	for i, want := range []string{"early", "hidden", "late"} {
		if assets[i].ID != want {
			t.Fatalf("album asset order = %#v", assets)
		}
	}
	all, err := idx.AllAssets(false)
	if err != nil || len(all) != 2 || all[0].ID != "early" || all[1].ID != "late" {
		t.Fatalf("all assets = %#v, %v", all, err)
	}
	gone, err := idx.AllAssets(true)
	if err != nil || len(gone) != 1 || gone[0].ID != "deleted" {
		t.Fatalf("deleted assets = %#v, %v", gone, err)
	}
}

func TestPlaceholderReplacement(t *testing.T) {
	idx := newTestIndex(t, false)
	if err := idx.PutAlbum(albumRecord{ID: "album", Name: "Album"}); err != nil {
		t.Fatal(err)
	}
	if err := idx.PutAsset(testAsset("placeholder", "upload.jpg"), "processing"); err != nil {
		t.Fatal(err)
	}
	if err := idx.Own("asset", "placeholder"); err != nil {
		t.Fatal(err)
	}
	if err := idx.AddMember("album", "placeholder"); err != nil {
		t.Fatal(err)
	}
	if got := listTestDir(t, idx, "album:album"); len(got) != 1 || got[0].Name != "upload.jpg" {
		t.Fatalf("placeholder listing = %#v", got)
	}
	final := testAsset("real", "upload.jpg")
	final.Favorite = true
	if err := idx.ReplaceAssetID("placeholder", final); err != nil {
		t.Fatal(err)
	}
	if _, ok := idx.Asset("placeholder"); ok {
		t.Fatal("placeholder still exists")
	}
	if a, ok := idx.Asset("real"); !ok || a.Status != "ready" || !a.Favorite || a.Created.Location() != time.UTC {
		t.Fatalf("replacement asset = %#v, %v", a, ok)
	}
	if owned, err := idx.IsOwned("asset", "real"); err != nil || !owned {
		t.Fatalf("replacement ownership = %v, %v", owned, err)
	}
	if ids, err := idx.AlbumsOf("real"); err != nil || !reflect.DeepEqual(ids, []string{"album"}) {
		t.Fatalf("replacement membership = %#v, %v", ids, err)
	}
	if got := listTestDir(t, idx, "album:album"); len(got) != 1 || got[0].ID != "f|album:album|real" || got[0].Name != "upload.jpg" {
		t.Fatalf("replacement listing = %#v", got)
	}
}

func TestMetaRoundTrip(t *testing.T) {
	idx := newTestIndex(t, false)
	if got, err := idx.GetMeta("missing"); err != nil || got != "" {
		t.Fatalf("missing meta = %q, %v", got, err)
	}
	for i := range 3 {
		value := fmt.Sprintf("value-%d", i)
		if err := idx.SetMeta("token", value); err != nil {
			t.Fatal(err)
		}
		if got, err := idx.GetMeta("token"); err != nil || got != value {
			t.Fatalf("meta = %q, %v, want %q", got, err, value)
		}
	}
}
