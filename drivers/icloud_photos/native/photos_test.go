package native

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func testBackend(t *testing.T, handler http.HandlerFunc) *cloudKitBackend {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client := &Client{http: server.Client()}
	return &cloudKitBackend{
		client: client,
		service: func(context.Context) (string, error) {
			return server.URL + "/database/1/com.apple.photos.cloud/production/private", nil
		},
		params: func() (url.Values, error) {
			return url.Values{"clientId": {"test-client"}, "dsid": {"test-account"}}, nil
		},
	}
}

func readQuery(t *testing.T, r *http.Request) ckQuery {
	t.Helper()
	if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/records/query") {
		t.Errorf("request = %s %s", r.Method, r.URL.Path)
	}
	if r.URL.Query().Get("clientId") != "test-client" || r.URL.Query().Get("dsid") != "test-account" {
		t.Errorf("missing authenticated service parameters: %s", r.URL.RawQuery)
	}
	if r.URL.Query().Get("remapEnums") != "True" || r.URL.Query().Get("getCurrentSyncToken") != "True" {
		t.Errorf("missing CloudKit flags: %s", r.URL.RawQuery)
	}
	var query ckQuery
	if err := json.NewDecoder(r.Body).Decode(&query); err != nil {
		t.Fatal(err)
	}
	if query.ZoneID.ZoneName != photosPrimaryZone || query.ZoneID.ZoneType != photosCustomZoneType {
		t.Errorf("zone = %#v", query.ZoneID)
	}
	return query
}

func readLookup(t *testing.T, r *http.Request) ckLookupRequest {
	t.Helper()
	if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/records/lookup") {
		t.Fatalf("request = %s %s", r.Method, r.URL.Path)
	}
	var request ckLookupRequest
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		t.Fatal(err)
	}
	if request.ZoneID.ZoneName != photosPrimaryZone || request.ZoneID.ZoneType != photosCustomZoneType {
		t.Fatalf("zone = %#v", request.ZoneID)
	}
	return request
}

func writeRecords(w http.ResponseWriter, response any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(response)
}

func writeLookupRecords(t *testing.T, w http.ResponseWriter, r *http.Request, records []ckRecord) {
	t.Helper()
	request := readLookup(t, r)
	name := ""
	if len(request.Records) > 0 {
		name = request.Records[0].RecordName
	}
	var matched []ckRecord
	for _, record := range records {
		if record.RecordName == name {
			matched = append(matched, record)
		}
	}
	writeRecords(w, ckResponse{Records: matched})
}

func queryFilters(q ckQuery) map[string]any {
	values := make(map[string]any)
	for _, filter := range q.Query.FilterBy {
		values[filter.FieldName] = filter.FieldValue.Value
	}
	return values
}

func str(value string) ckField    { return ckField{Type: "STRING", Value: mustJSON(value)} }
func integer(value int64) ckField { return ckField{Type: "INT64", Value: mustJSON(value)} }
func encrypted(value string) ckField {
	return ckField{Type: "ENCRYPTED_BYTES", Value: mustJSON(value)}
}
func mustJSON(value any) json.RawMessage {
	raw, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return raw
}
func TestQueryAssetRecordsUsesLookup(t *testing.T) {
	calls := 0
	backend := testBackend(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/records/lookup") {
			t.Fatalf("request = %s %s", r.Method, r.URL.Path)
		}
		var request ckLookupRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatal(err)
		}
		if request.ZoneID.ZoneName != photosPrimaryZone || request.ZoneID.ZoneType != photosCustomZoneType {
			t.Fatalf("zone = %#v", request.ZoneID)
		}
		calls++
		switch calls {
		case 1:
			if len(request.Records) != 1 || request.Records[0].RecordName != "asset" {
				t.Fatalf("records = %#v", request.Records)
			}
			writeRecords(w, ckResponse{Records: []ckRecord{{RecordName: "asset", RecordType: "CPLAsset", Fields: map[string]ckField{
				"masterRef": {Type: "REFERENCE", Value: ckJSON(map[string]any{"recordName": "master"})},
			}}}})
		case 2:
			if len(request.Records) != 1 || request.Records[0].RecordName != "master" {
				t.Fatalf("records = %#v", request.Records)
			}
			writeRecords(w, ckResponse{Records: []ckRecord{{RecordName: "master", RecordType: "CPLMaster"}}})
		default:
			t.Fatalf("unexpected lookup call %d", calls)
		}
	})
	records, index, err := backend.queryAssetRecords(context.Background(), "asset")
	if err != nil {
		t.Fatal(err)
	}
	if calls != 2 || index != photosLibraryQuery || len(records) != 2 {
		t.Fatalf("calls=%d index=%q records=%d", calls, index, len(records))
	}
}

func TestTokenSize(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value any
		want  int64
	}{
		{name: "float64", value: float64(1234567), want: 1234567},
		{name: "json number", value: json.Number("1234567"), want: 1234567},
		{name: "string", value: "1234567", want: 1234567},
		{name: "scientific float64", value: float64(1.234567e6), want: 1234567},
		{name: "scientific json number", value: json.Number("1.234567e6"), want: 1234567},
		{name: "scientific string", value: "1.234567e6", want: 1234567},
		{name: "fraction", value: "123.5", want: 0},
		{name: "invalid", value: "not-a-size", want: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseTokenSize(tc.value); got != tc.want {
				t.Errorf("parseTokenSize(%#v) = %d, want %d", tc.value, got, tc.want)
			}
		})
	}
	field := ckField{Type: "ASSETID", Value: mustJSON(map[string]any{"size": 1234567})}
	if got := tokenSize(field); got != 1234567 {
		t.Errorf("tokenSize(size=1234567) = %d", got)
	}
}

func photoFixture(assetID, masterID, filename string, itemType string, created int64, original, thumb string) []ckRecord {
	originalField := ckField{Type: "ASSETID", Value: mustJSON(map[string]any{"downloadURL": original, "size": 42})}
	fields := map[string]ckField{
		"filenameEnc":         encrypted(filename),
		"itemType":            str(itemType),
		"resOriginalRes":      originalField,
		"resOriginalFileType": str("public.jpeg"),
	}
	if thumb != "" {
		fields["resJPEGThumbRes"] = ckField{Type: "ASSETID", Value: mustJSON(map[string]any{"downloadURL": thumb, "size": 3})}
	}
	return []ckRecord{
		{RecordName: masterID, RecordType: "CPLMaster", Fields: fields},
		{RecordName: assetID, RecordType: "CPLAsset", Fields: map[string]ckField{
			"masterRef":  {Type: "REFERENCE", Value: mustJSON(map[string]any{"recordName": masterID, "action": "VALIDATE"})},
			"assetDate":  {Type: "TIMESTAMP", Value: mustJSON(created)},
			"addedDate":  {Type: "TIMESTAMP", Value: mustJSON(created + 1000)},
			"isFavorite": integer(1),
		}},
	}
}

func TestSnapshotCloudKitQueriesAndMemberships(t *testing.T) {
	ctx := context.Background()
	var folderQueried atomic.Bool
	var filterMu sync.Mutex
	var smartFilters []string
	backend := testBackend(t, func(w http.ResponseWriter, r *http.Request) {
		q := readQuery(t, r)
		filters := queryFilters(q)
		switch q.Query.RecordType {
		case photosIndexingRecord:
			writeRecords(w, ckResponse{SyncToken: "sync-1", Records: []ckRecord{{RecordType: photosIndexingRecord,
				Fields: map[string]ckField{"state": str("FINISHED")}}}})
		case photosLibraryQuery:
			writeRecords(w, ckResponse{Records: photoFixture("a", "master-a", "a.jpg", "image", 1700000000000, "https://assets.test/a", "https://assets.test/a-thumb")})
		case photosSmartQuery:
			name := fmt.Sprint(filters["smartAlbum"])
			filterMu.Lock()
			smartFilters = append(smartFilters, name)
			filterMu.Unlock()
			if name == "FAVORITE" {
				writeRecords(w, ckResponse{Records: photoFixture("a", "master-a", "a.jpg", "image", 1700000000000, "https://assets.test/a", "https://assets.test/a-thumb")})
				return
			}
			writeRecords(w, ckResponse{})
		case photosBurstQuery:
			writeRecords(w, ckResponse{})
		case photosHiddenQuery:
			writeRecords(w, ckResponse{Records: photoFixture("h", "master-h", "hidden.heic", "image", 1700000001000, "https://assets.test/h", "")})
		case photosDeletedQuery:
			writeRecords(w, ckResponse{Records: photoFixture("d", "master-d", "deleted.mov", "movie", 1700000002000, "https://assets.test/d", "")})
		case photosRelationQuery:
			if filters["parentId"] == "album-a" {
				records := photoFixture("a", "master-a", "a.jpg", "image", 1700000000000, "https://assets.test/a", "https://assets.test/a-thumb")
				records = append(records, photoFixture("b", "master-b", "b.jpg", "image", 1700000003000, "https://assets.test/b", "")...)
				writeRecords(w, ckResponse{Records: records})
				return
			}
			writeRecords(w, ckResponse{})
		case photosAlbumQuery:
			parent, _ := filters["parentId"].(string)
			switch parent {
			case "":
				writeRecords(w, ckResponse{Records: []ckRecord{
					{RecordName: "folder", RecordType: "CPLAlbum", Fields: map[string]ckField{"albumNameEnc": encrypted("Folder"), "albumType": integer(3)}},
					{RecordName: "album-a", RecordType: "CPLAlbum", Fields: map[string]ckField{"albumNameEnc": encrypted("Album"), "albumType": integer(0), "parentId": str("folder")}},
					{RecordName: "gone", RecordType: "CPLAlbum", Fields: map[string]ckField{"albumNameEnc": encrypted("Gone"), "isDeleted": integer(1)}},
				}})
			case "folder":
				folderQueried.Store(true)
				writeRecords(w, ckResponse{Records: []ckRecord{{RecordName: "album-a", RecordType: "CPLAlbum",
					Fields: map[string]ckField{"albumNameEnc": encrypted("Album"), "albumType": integer(0), "parentId": str("folder")}}}})
			default:
				writeRecords(w, ckResponse{})
			}
		default:
			t.Errorf("unexpected record type %q", q.Query.RecordType)
			writeRecords(w, ckResponse{})
		}
	})

	token, err := backend.ChangeToken(ctx)
	if err != nil || token != "sync-1" {
		t.Fatalf("ChangeToken() = %q, %v", token, err)
	}
	snap, err := backend.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !folderQueried.Load() {
		t.Error("nested album folder was not queried")
	}
	filterMu.Lock()
	gotFilters := append([]string(nil), smartFilters...)
	filterMu.Unlock()
	wantFilters := []string{"FAVORITE", "VIDEO", "SCREENSHOT", "LIVE", "PANORAMA", "SLOMO", "TIMELAPSE"}
	if !reflect.DeepEqual(gotFilters, wantFilters) {
		t.Errorf("smart album filters = %v, want %v", gotFilters, wantFilters)
	}
	if got := snap.Members["album-a"]; !reflect.DeepEqual(got, []string{"a", "b"}) {
		t.Errorf("album membership = %v", got)
	}
	if got := snap.Smart["Favorites"]; !reflect.DeepEqual(got, []string{"a"}) {
		t.Errorf("favorites = %v", got)
	}
	if _, ok := snap.Smart["Recently Deleted"]; ok {
		t.Error("Recently Deleted must not be a smart directory")
	}
	if len(snap.Albums) != 2 || snap.Albums[0].ID != "album-a" || snap.Albums[1].ID != "folder" || !snap.Albums[1].IsFolder || snap.Albums[0].ParentID != "folder" {
		t.Errorf("albums = %#v", snap.Albums)
	}
	if len(snap.Assets) != 4 {
		t.Fatalf("assets = %#v", snap.Assets)
	}
	byID := make(map[string]assetRecord)
	for _, asset := range snap.Assets {
		byID[asset.ID] = asset
	}
	a := byID["a"]
	if a.Filename != "a.jpg" || a.Size != 42 || !a.Favorite || a.ItemType != "image" || a.Created.UnixMilli() != 1700000000000 || a.Modified.UnixMilli() != 1700000001000 || a.Status != "ready" {
		t.Errorf("asset metadata = %#v", a)
	}
	if !byID["h"].Hidden || byID["h"].Deleted || !byID["d"].Deleted || byID["d"].ItemType != "movie" {
		t.Errorf("flags = hidden:%#v deleted:%#v", byID["h"], byID["d"])
	}
}

func TestSnapshotAssetMetadataLivePhoto(t *testing.T) {
	records := photoFixture("live", "master-live", "live.heic", "image", 1700000000000, "https://assets.test/live", "https://assets.test/live-thumb")
	records[0].Fields["resOriginalVidComplFileType"] = str("com.apple.quicktime-movie")
	assets := photoAssets(records)
	if len(assets) != 1 || !assets[0].record.Live {
		t.Fatalf("live assets = %#v", assets)
	}
	if assets[0].record.Size != 42 || assets[0].record.ItemType != "image" || assets[0].thumb != "https://assets.test/live-thumb" {
		t.Errorf("live asset = %#v", assets[0])
	}
}

func TestAssetURLColdCacheUsesLookupWithoutSnapshot(t *testing.T) {
	backend := testBackend(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/records/lookup") {
			t.Fatalf("cold cache must use lookup, got %s", r.URL.Path)
		}
		writeLookupRecords(t, w, r, photoFixture("a", "master-a", "a.jpg", "image", 1700000000000, "https://assets.test/new", ""))
	})
	backend.assets = make(map[string]cachedAsset)
	got, err := backend.AssetURL(context.Background(), "a", VersionOriginal)
	if err != nil || got != "https://assets.test/new" {
		t.Fatalf("AssetURL() = %q, %v", got, err)
	}
}

func TestAssetURLRefreshesOnceNearExpiry(t *testing.T) {
	var lookups atomic.Int64
	backend := testBackend(t, func(w http.ResponseWriter, r *http.Request) {
		lookups.Add(1)
		fresh := "https://assets.test/new?e=" + strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10)
		writeLookupRecords(t, w, r, photoFixture("a", "master-a", "a.jpg", "image", 1700000000000, fresh, "https://assets.test/thumb"))
	})
	stale := "https://assets.test/old?e=" + strconv.FormatInt(time.Now().Add(60*time.Second).Unix(), 10)
	backend.assets = map[string]cachedAsset{"a": {record: assetRecord{ID: "a"}, original: stale, thumb: stale}}

	const callers = 8
	var wg sync.WaitGroup
	results := make(chan string, callers)
	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rawURL, err := backend.AssetURL(context.Background(), "a", VersionOriginal)
			if err != nil {
				t.Errorf("AssetURL: %v", err)
			}
			results <- rawURL
		}()
	}
	wg.Wait()
	close(results)
	for rawURL := range results {
		if !strings.HasPrefix(rawURL, "https://assets.test/new?e=") {
			t.Errorf("URL = %q", rawURL)
		}
	}
	if lookups.Load() != 2 {
		t.Errorf("lookup request count = %d, want 2", lookups.Load())
	}
}

func TestAssetURLRefreshesFromHiddenAndDeletedRecords(t *testing.T) {
	for _, tc := range []struct {
		name        string
		wantHidden  bool
		wantDeleted bool
	}{
		{name: "hidden", wantHidden: true},
		{name: "deleted", wantDeleted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fresh := "https://assets.test/" + tc.name
			records := photoFixture("a", "master-a", "a.jpg", "image", 1700000000000, fresh, "")
			if tc.wantHidden {
				records[1].Fields["isHidden"] = integer(1)
			}
			if tc.wantDeleted {
				records[1].Fields["isDeleted"] = integer(1)
			}
			backend := testBackend(t, func(w http.ResponseWriter, r *http.Request) {
				writeLookupRecords(t, w, r, records)
			})
			backend.assets = map[string]cachedAsset{"a": {record: assetRecord{ID: "a"}, original: "https://assets.test/stale?e=1"}}
			got, err := backend.AssetURL(context.Background(), "a", VersionOriginal)
			if err != nil || got != fresh {
				t.Fatalf("AssetURL() = %q, %v; want %q", got, err, fresh)
			}
			backend.mu.Lock()
			cached := backend.assets["a"]
			backend.mu.Unlock()
			if cached.record.Hidden != tc.wantHidden || cached.record.Deleted != tc.wantDeleted {
				t.Errorf("cached flags = hidden:%v deleted:%v", cached.record.Hidden, cached.record.Deleted)
			}
		})
	}
}

func TestInvalidateAssetURL(t *testing.T) {
	for _, tc := range []struct {
		name    string
		version Version
	}{
		{name: "original", version: VersionOriginal},
		{name: "thumb", version: VersionThumb},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var lookups atomic.Int64
			backend := testBackend(t, func(w http.ResponseWriter, r *http.Request) {
				lookups.Add(1)
				writeLookupRecords(t, w, r, photoFixture("a", "master-a", "a.jpg", "image", 1700000000000, "https://assets.test/new-original", "https://assets.test/new-thumb"))
			})
			backend.assets = map[string]cachedAsset{"a": {
				record:   assetRecord{ID: "a"},
				original: "https://assets.test/old-original?e=1",
				thumb:    "https://assets.test/old-thumb?e=1",
			}}
			backend.InvalidateAssetURL("a", tc.version)
			backend.mu.Lock()
			cached := backend.assets["a"]
			backend.mu.Unlock()
			if tc.version == VersionOriginal && cached.original != "" {
				t.Errorf("original URL was not invalidated: %q", cached.original)
			}
			if tc.version == VersionThumb && cached.thumb != "" {
				t.Errorf("thumb URL was not invalidated: %q", cached.thumb)
			}
			if tc.version == VersionOriginal && cached.thumb == "" {
				t.Error("thumb URL was unexpectedly invalidated")
			}
			if tc.version == VersionThumb && cached.original == "" {
				t.Error("original URL was unexpectedly invalidated")
			}
			if _, err := backend.AssetURL(context.Background(), "a", tc.version); err != nil {
				t.Fatal(err)
			}
			if lookups.Load() != 2 {
				t.Errorf("lookups = %d, want 2", lookups.Load())
			}
		})
	}
}

func TestAssetURLVersionSelectionIsRangeIndependent(t *testing.T) {
	backend := testBackend(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("fresh URLs must not trigger a query")
		writeRecords(w, ckResponse{})
	})
	expiry := time.Now().Add(time.Hour).Unix()
	backend.assets = map[string]cachedAsset{"a": {
		original: fmt.Sprintf("https://assets.test/original?e=%d&range=0-1", expiry),
		thumb:    fmt.Sprintf("https://assets.test/thumb?e=%d", expiry),
	}}
	for _, tc := range []struct {
		version Version
		want    string
	}{{VersionOriginal, fmt.Sprintf("https://assets.test/original?e=%d&range=0-1", expiry)}, {VersionThumb, fmt.Sprintf("https://assets.test/thumb?e=%d", expiry)}} {
		got, err := backend.AssetURL(context.Background(), "a", tc.version)
		if err != nil || got != tc.want {
			t.Errorf("AssetURL(%s) = %q, %v; want %q", tc.version, got, err, tc.want)
		}
	}
	if _, err := backend.AssetURL(context.Background(), "a", Version("invalid")); err == nil {
		t.Error("invalid version accepted")
	}
}

func TestMutationsAndAssetFlags(t *testing.T) {
	var operations []photoModification
	backend := testBackend(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/records/modify") {
			if r.Header.Get("Content-Type") != "text/plain" {
				t.Errorf("mutation content type = %q", r.Header.Get("Content-Type"))
			}
			var payload photoModification
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Fatal(err)
			}
			operations = append(operations, payload)
			record := payload.Operations[0].Record
			record.RecordChangeTag = "new-tag"
			writeRecords(w, map[string]any{"records": []ckRecord{record}})
			return
		}
		if strings.HasSuffix(r.URL.Path, "/records/lookup") {
			records := photoFixture("asset", "master", "a.jpg", "image", 1700000000000, "https://assets.test/a", "")
			records[1].RecordChangeTag = "asset-tag"
			writeLookupRecords(t, w, r, records)
			return
		}
		q := readQuery(t, r)
		if q.Query.RecordType == photosAlbumQuery {
			writeRecords(w, ckResponse{Records: []ckRecord{{RecordName: "album", RecordType: "CPLAlbum", RecordChangeTag: "old-tag",
				Fields: map[string]ckField{"albumNameEnc": encryptedName("Old"), "albumType": integer(0)}}}})
			return
		}
		t.Errorf("unexpected mutation query %q", q.Query.RecordType)
	})
	backend.assets = map[string]cachedAsset{"asset": {record: assetRecord{ID: "asset"}}}
	ctx := context.Background()
	if err := backend.RenameAlbum(ctx, "album", "New"); err != nil {
		t.Fatal(err)
	}
	if err := backend.DeleteAlbum(ctx, "album"); err != nil {
		t.Fatal(err)
	}
	if err := backend.AddToAlbum(ctx, "asset", "album"); err != nil {
		t.Fatal(err)
	}
	if err := backend.RemoveFromAlbum(ctx, "asset", "album"); err != nil {
		t.Fatal(err)
	}
	if err := backend.SetFlag(ctx, "asset", "favorite", true); err != nil {
		t.Fatal(err)
	}
	if !backend.assets["asset"].record.Favorite {
		t.Error("cached favorite flag not updated")
	}
	if len(operations) != 5 {
		t.Fatalf("modify calls = %d", len(operations))
	}
	if operations[0].Operations[0].Record.RecordChangeTag != "old-tag" || fieldString(operations[0].Operations[0].Record.Fields["albumNameEnc"]) != "New" {
		t.Errorf("rename = %#v", operations[0])
	}
	if fieldBool(operations[1].Operations[0].Record.Fields["isDeleted"]) != true {
		t.Errorf("album delete = %#v", operations[1])
	}
	if operations[2].Operations[0].OperationType != "create" || operations[2].Operations[0].Record.RecordName != "asset-IN-album" {
		t.Errorf("add relation = %#v", operations[2])
	}
	if operations[3].Operations[0].OperationType != "forceUpdate" || !fieldBool(operations[3].Operations[0].Record.Fields["isDeleted"]) {
		t.Errorf("remove relation = %#v", operations[3])
	}
	if operations[4].Operations[0].Record.RecordChangeTag != "asset-tag" || !fieldBool(operations[4].Operations[0].Record.Fields["isFavorite"]) {
		t.Errorf("favorite = %#v", operations[4])
	}
}

func TestSetFlagUsesLookupForHiddenAndDeletedRecords(t *testing.T) {
	for _, tc := range []struct {
		name  string
		flag  string
		field string
		value bool
	}{
		{name: "hidden", flag: "hidden", field: "isHidden", value: true},
		{name: "deleted", flag: "deleted", field: "isDeleted", value: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var modifications []photoModification
			backend := testBackend(t, func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/records/modify") {
					var payload photoModification
					if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
						t.Fatal(err)
					}
					mu.Lock()
					modifications = append(modifications, payload)
					mu.Unlock()
					record := payload.Operations[0].Record
					writeRecords(w, map[string]any{"records": []ckRecord{record}})
					return
				}
				records := photoFixture("asset", "master", "a.jpg", "image", 1700000000000, "https://assets.test/a", "")
				records[1].RecordChangeTag = "asset-tag"
				if tc.name == "hidden" {
					records[1].Fields["isHidden"] = integer(1)
				} else {
					records[1].Fields["isDeleted"] = integer(1)
				}
				writeLookupRecords(t, w, r, records)
			})
			backend.assets = map[string]cachedAsset{"asset": {record: assetRecord{ID: "asset"}}}
			if err := backend.SetFlag(context.Background(), "asset", tc.flag, tc.value); err != nil {
				t.Fatal(err)
			}
			mu.Lock()
			gotModifications := append([]photoModification(nil), modifications...)
			mu.Unlock()
			if len(gotModifications) != 1 {
				t.Fatalf("modifications = %d, want 1", len(gotModifications))
			}
			record := gotModifications[0].Operations[0].Record
			if record.RecordChangeTag != "asset-tag" || fieldBool(record.Fields[tc.field]) != tc.value {
				t.Errorf("mutation = %#v", record)
			}
		})
	}
}

func TestCreateAlbumConfirmsUncertainOutcome(t *testing.T) {
	backend := testBackend(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/records/modify") {
			http.Error(w, "timeout", http.StatusGatewayTimeout)
			return
		}
		q := readQuery(t, r)
		if q.Query.RecordType != photosAlbumQuery {
			t.Errorf("confirmation query = %q", q.Query.RecordType)
		}
		writeRecords(w, ckResponse{Records: []ckRecord{{RecordName: "existing", RecordType: "CPLAlbum",
			Fields: map[string]ckField{"albumNameEnc": encryptedName("Trip"), "albumType": integer(0)}}}})
	})
	album, err := backend.CreateAlbum(context.Background(), "Trip", "")
	if err != nil || album.ID != "existing" || album.Name != "Trip" {
		t.Fatalf("CreateAlbum() = %#v, %v", album, err)
	}
	if _, err := backend.CreateAlbum(context.Background(), "Trip", "folder"); err == nil {
		t.Error("nested album creation accepted")
	}
}

func TestMutationRejectsPerRecordErrors(t *testing.T) {
	backend := testBackend(t, func(w http.ResponseWriter, r *http.Request) {
		writeRecords(w, map[string]any{"records": []ckRecord{{ServerErrorCode: "112", Reason: "ZONE_BUSY"}}})
	})
	if err := backend.RemoveFromAlbum(context.Background(), "asset", "album"); err == nil || !strings.Contains(err.Error(), "ZONE_BUSY") {
		t.Fatalf("RemoveFromAlbum error = %v", err)
	}
}

func TestUploadReserveTransferRegisterAndHydrate(t *testing.T) {
	var reservedID, masterID, assetID string
	var transferred []byte
	content := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var err error
		transferred, err = io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		if r.ContentLength != 3 {
			t.Errorf("upload length = %d", r.ContentLength)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"singleFile":{"size":3,"receipt":"receipt","fileChecksum":"checksum","extra":"keep"}}`))
	}))
	defer content.Close()
	backend := testBackend(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/uploads/photosupload/createUploadUrl":
			var payload struct {
				ZoneName string           `json:"zoneName"`
				Assets   map[string]int64 `json:"assets"`
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Fatal(err)
			}
			for id := range payload.Assets {
				reservedID = id
			}
			writeRecords(w, map[string]any{"uploadUrls": map[string]string{reservedID: content.URL + "/upload"}})
		case "/uploads/photosupload/putAsset":
			var payload struct {
				Files []struct {
					FileName string         `json:"fileName"`
					Receipt  map[string]any `json:"singleFileUploadRequest"`
				} `json:"files"`
				ImportGroup string `json:"importGroup"`
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Fatal(err)
			}
			if len(payload.Files) != 1 || payload.Files[0].FileName != "upload.jpg" || payload.Files[0].Receipt["extra"] != "keep" || payload.ImportGroup != reservedID {
				t.Errorf("registration = %#v", payload)
			}
			masterID, assetID = "master-upload", "asset-upload"
			writeRecords(w, []map[string]any{{"cplMaster": masterID, "cplAsset": assetID, "response": map[string]any{"status": 200}}})
		case "/uploads/records/lookup":
			var payload struct {
				Records []struct {
					RecordName string `json:"recordName"`
				} `json:"records"`
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Fatal(err)
			}
			if len(payload.Records) != 2 || payload.Records[0].RecordName != masterID || payload.Records[1].RecordName != assetID {
				t.Errorf("lookup = %#v", payload)
			}
			writeRecords(w, ckResponse{Records: photoFixture(assetID, masterID, "upload.jpg", "image", 1700000000000, "https://assets.test/upload", "")})
		default:
			t.Errorf("unexpected upload path %q", r.URL.Path)
			http.NotFound(w, r)
		}
	})
	backend.upload = func(context.Context) (string, error) { return backendServiceURLForUpload(backend), nil }
	backend.client.http = content.Client()
	asset, err := backend.Upload(context.Background(), strings.NewReader("abc"), "upload.jpg", 3)
	if err != nil {
		t.Fatal(err)
	}
	if reservedID == "" || string(transferred) != "abc" || asset.ID != assetID || asset.Filename != "upload.jpg" || asset.Size != 42 {
		t.Fatalf("upload id=%q bytes=%q asset=%#v", reservedID, transferred, asset)
	}
	if _, ok := backend.assets[assetID]; !ok {
		t.Error("hydrated upload not cached")
	}
}

func TestHydrateUploadParsesRecordErrors(t *testing.T) {
	for _, tc := range []struct {
		name        string
		reason      string
		code        string
		wantReady   bool
		wantErrText string
	}{
		{name: "not found is retryable", reason: "CKErrorItem", code: "NOT_FOUND", wantReady: true},
		{name: "other error is fatal", reason: "ZONE_BUSY", code: "112", wantErrText: "ZONE_BUSY"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := testBackend(t, func(w http.ResponseWriter, r *http.Request) {
				writeRecords(w, ckResponse{Records: []ckRecord{{RecordName: "asset-upload", Reason: tc.reason, ServerErrorCode: tc.code}}})
			})
			ctx := context.Background()
			endpoint, err := backend.service(ctx)
			if err != nil {
				t.Fatal(err)
			}
			params, err := backend.params()
			if err != nil {
				t.Fatal(err)
			}
			_, err = backend.hydrateUpload(ctx, "master-upload", "asset-upload", endpoint, params)
			if tc.wantReady {
				if !errors.Is(err, errUploadNotReady) {
					t.Fatalf("hydrateUpload error = %v, want errUploadNotReady", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErrText) || errors.Is(err, errUploadNotReady) {
				t.Fatalf("hydrateUpload error = %v", err)
			}
		})
	}
}

func backendServiceURLForUpload(backend *cloudKitBackend) string {
	endpoint, _ := backend.service(context.Background())
	return strings.TrimSuffix(endpoint, "/database/1/com.apple.photos.cloud/production/private") + "/uploads"
}

func TestURLExpiry(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		rawURL string
		usable bool
	}{{"https://assets.test/a", true}, {"https://assets.test/a?e=not-a-number", true},
		{"https://assets.test/a?e=" + strconv.FormatInt(now.Add(-time.Second).Unix(), 10), false},
		{"https://assets.test/a?x=1&e=" + strconv.FormatInt(now.Add(60*time.Second).Unix(), 10), false},
		{"https://assets.test/a?e=" + strconv.FormatInt(now.Add(121*time.Second).Unix(), 10), true}} {
		if got := urlUsable(tc.rawURL, now); got != tc.usable {
			t.Errorf("urlUsable(%q) = %v, want %v", tc.rawURL, got, tc.usable)
		}
	}
}
