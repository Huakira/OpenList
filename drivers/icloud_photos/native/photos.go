package native

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	photosPageSize       = 200
	urlRefreshMargin     = 120
	photosPrimaryZone    = "PrimarySync"
	photosCustomZoneType = "REGULAR_CUSTOM_ZONE"
	photosIndexingRecord = "CheckIndexingState"
	photosLibraryQuery   = "CPLAssetAndMasterByAssetDateWithoutHiddenOrDeleted"
	photosHiddenQuery    = "CPLAssetAndMasterHiddenByAssetDate"
	photosDeletedQuery   = "CPLAssetAndMasterDeletedByExpungedDate"
	photosSmartQuery     = "CPLAssetAndMasterInSmartAlbumByAssetDate"
	photosBurstQuery     = "CPLBurstStackAssetAndMasterByAssetDate"
	photosRelationQuery  = "CPLContainerRelationLiveByAssetDate"
	photosAlbumQuery     = "CPLAlbumByPositionLive"
)

var errPhotosNotReady = errors.New("iCloud Photos indexing is not finished")

type cloudKitBackend struct {
	client *Client

	// These seams are set only by deterministic tests. Production uses auth.
	service func(context.Context) (string, error)
	upload  func(context.Context) (string, error)
	params  func() (url.Values, error)
	zone    func() (string, string, string, bool)

	mu     sync.Mutex
	assets map[string]cachedAsset
	locks  map[string]*sync.Mutex
	lockMu sync.Mutex
}

type cachedAsset struct {
	record   assetRecord
	original string
	thumb    string
}

type ckField struct {
	Type  string          `json:"type"`
	Value json.RawMessage `json:"value"`
}

type ckRecord struct {
	RecordName      string             `json:"recordName"`
	RecordType      string             `json:"recordType"`
	RecordChangeTag string             `json:"recordChangeTag,omitempty"`
	ServerErrorCode string             `json:"serverErrorCode,omitempty"`
	Reason          string             `json:"reason,omitempty"`
	Fields          map[string]ckField `json:"fields,omitempty"`
	Deleted         bool               `json:"deleted,omitempty"`
}

type ckZone struct {
	ZoneName        string `json:"zoneName"`
	ZoneType        string `json:"zoneType"`
	OwnerRecordName string `json:"ownerRecordName,omitempty"`
}

type ckFilter struct {
	Comparator string  `json:"comparator"`
	FieldName  string  `json:"fieldName"`
	FieldValue ckValue `json:"fieldValue"`
}

type ckValue struct {
	Type  string `json:"type"`
	Value any    `json:"value"`
}

type ckQuery struct {
	Query struct {
		RecordType string     `json:"recordType"`
		FilterBy   []ckFilter `json:"filterBy,omitempty"`
	} `json:"query"`
	ZoneID             ckZone  `json:"zoneID"`
	ResultsLimit       int     `json:"resultsLimit,omitempty"`
	ContinuationMarker *string `json:"continuationMarker,omitempty"`
}

type ckLookupDescriptor struct {
	RecordName string `json:"recordName"`
}

type ckLookupRequest struct {
	Records []ckLookupDescriptor `json:"records"`
	ZoneID  ckZone               `json:"zoneID"`
}

type ckResponse struct {
	Records            []ckRecord `json:"records"`
	ContinuationMarker string     `json:"continuationMarker"`
	SyncToken          string     `json:"syncToken"`
}

func (b *cloudKitBackend) serviceEndpoint(ctx context.Context) (string, error) {
	if b.service != nil {
		return b.service(ctx)
	}
	return b.client.auth.serviceEndpoint(ctx)
}

func (b *cloudKitBackend) serviceParams() (url.Values, error) {
	if b.params != nil {
		return b.params()
	}
	return b.client.auth.serviceParams()
}

func (b *cloudKitBackend) uploadEndpoint(ctx context.Context) (string, error) {
	if b.upload != nil {
		return b.upload(ctx)
	}
	root := b.client.auth.ServiceURL("photosupload")
	if root == "" {
		return "", errors.New("iCloud Photos upload service is unavailable")
	}
	return strings.TrimRight(root, "/"), nil
}

func (b *cloudKitBackend) primaryZone() ckZone {
	z := ckZone{ZoneName: photosPrimaryZone, ZoneType: photosCustomZoneType}
	if b.zone != nil {
		name, kind, owner, ok := b.zone()
		if !ok {
			return z
		}
		z.ZoneName, z.ZoneType, z.OwnerRecordName = name, kind, owner
		if z.ZoneName == "" {
			z.ZoneName = photosPrimaryZone
		}
		if z.ZoneType == "" {
			z.ZoneType = photosCustomZoneType
		}
		return z
	}
	name, kind, owner, ok := b.client.auth.photoZone()
	if ok {
		if name != "" {
			z.ZoneName = name
		}
		if kind != "" {
			z.ZoneType = kind
		}
		z.OwnerRecordName = owner
	}
	return z
}

func (b *cloudKitBackend) recordsURL(ctx context.Context, operation string) (string, error) {
	endpoint, err := b.serviceEndpoint(ctx)
	if err != nil {
		return "", err
	}
	params, err := b.serviceParams()
	if err != nil {
		return "", err
	}
	endpoint = strings.TrimRight(endpoint, "/")
	if endpoint == "" {
		return "", errors.New("iCloud Photos service endpoint is empty")
	}
	u, err := url.Parse(endpoint + "/records/" + operation)
	if err != nil {
		return "", fmt.Errorf("iCloud Photos service endpoint: %w", err)
	}
	q := u.Query()
	for key, values := range params {
		for _, value := range values {
			q.Add(key, value)
		}
	}
	q.Set("remapEnums", "True")
	q.Set("getCurrentSyncToken", "True")
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func (b *cloudKitBackend) queryURL(ctx context.Context) (string, error) {
	return b.recordsURL(ctx, "query")
}

func stringValue(v string) ckValue { return ckValue{Type: "STRING", Value: v} }
func intValue(v int64) ckValue     { return ckValue{Type: "INT64", Value: v} }

func ckJSON(value any) json.RawMessage {
	data, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return data
}

func ckInteger(value int64) ckField {
	return ckField{Type: "INT64", Value: ckJSON(value)}
}

func (b *cloudKitBackend) lookupRecords(ctx context.Context, names []string) ([]ckRecord, error) {
	if len(names) == 0 {
		return nil, nil
	}
	request := ckLookupRequest{ZoneID: b.primaryZone()}
	for _, name := range names {
		request.Records = append(request.Records, ckLookupDescriptor{RecordName: name})
	}
	rawURL, err := b.recordsURL(ctx, "lookup")
	if err != nil {
		return nil, err
	}
	var response ckResponse
	if err := b.client.doJSON(ctx, "POST", rawURL, request, &response); err != nil {
		return nil, err
	}
	return response.Records, nil
}

func (b *cloudKitBackend) query(ctx context.Context, request ckQuery) (ckResponse, error) {
	var response ckResponse
	rawURL, err := b.queryURL(ctx)
	if err != nil {
		return response, err
	}
	if request.ZoneID.ZoneName == "" {
		request.ZoneID = b.primaryZone()
	}
	if err := b.client.doJSON(ctx, "POST", rawURL, request, &response); err != nil {
		return response, err
	}
	return response, nil
}

func (b *cloudKitBackend) ChangeToken(ctx context.Context) (string, error) {
	request := ckQuery{ResultsLimit: 1}
	request.Query.RecordType = photosIndexingRecord
	response, err := b.query(ctx, request)
	if err != nil {
		return "", err
	}
	return response.SyncToken, nil
}

func (b *cloudKitBackend) initialize(ctx context.Context) error {
	request := ckQuery{ResultsLimit: 1}
	request.Query.RecordType = photosIndexingRecord
	response, err := b.query(ctx, request)
	if err != nil {
		return err
	}
	if len(response.Records) == 0 {
		return errPhotosNotReady
	}
	for _, record := range response.Records {
		if fieldString(record.Fields["state"]) != "FINISHED" {
			return errPhotosNotReady
		}
	}
	return nil
}

func (b *cloudKitBackend) assetQuery(ctx context.Context, index, direction string, offset int64, filters []ckFilter) (ckResponse, error) {
	all := []ckFilter{{Comparator: "EQUALS", FieldName: "direction", FieldValue: stringValue(direction)},
		{Comparator: "EQUALS", FieldName: "startRank", FieldValue: intValue(offset)}}
	request := ckQuery{ResultsLimit: photosPageSize}
	request.Query.RecordType = index
	request.Query.FilterBy = append(all, filters...)
	response, err := b.query(ctx, request)
	if err != nil {
		return response, err
	}
	seen := make(map[string]bool, len(response.Records))
	for _, record := range response.Records {
		seen[record.RecordName] = true
	}
	marker := response.ContinuationMarker
	for marker != "" && len(response.Records) > 0 {
		request.ContinuationMarker = &marker
		page, err := b.query(ctx, request)
		if err != nil {
			return response, err
		}
		for _, record := range page.Records {
			if !seen[record.RecordName] {
				seen[record.RecordName] = true
				response.Records = append(response.Records, record)
			}
		}
		marker = page.ContinuationMarker
	}
	return response, nil
}

func (b *cloudKitBackend) assetPages(ctx context.Context, index, direction string, filters []ckFilter) ([]ckRecord, error) {
	var records []ckRecord
	for offset := int64(0); ; {
		response, err := b.assetQuery(ctx, index, direction, offset, filters)
		if err != nil {
			return nil, err
		}
		if len(response.Records) == 0 {
			return records, nil
		}
		records = append(records, response.Records...)
		// CloudKit query indices are rank based. A short page (fewer than the
		// half-page source guard used by pyicloud) terminates enumeration.
		if len(response.Records) < photosPageSize/2 {
			return records, nil
		}
		offset += int64(len(response.Records))
	}
}

func photoAssets(records []ckRecord) []cachedAsset {
	masters := make(map[string]ckRecord, len(records)/2)
	assets := make([]ckRecord, 0, len(records)/2)
	for _, record := range records {
		if record.Deleted {
			continue
		}
		switch record.RecordType {
		case "CPLMaster":
			masters[record.RecordName] = record
		case "CPLAsset":
			assets = append(assets, record)
		}
	}
	sort.Slice(assets, func(i, j int) bool { return assets[i].RecordName < assets[j].RecordName })
	result := make([]cachedAsset, 0, len(assets))
	for _, asset := range assets {
		masterID := fieldString(asset.Fields["masterRef"])
		if masterID == "" {
			masterID = asset.RecordName
		}
		master, ok := masters[masterID]
		if !ok {
			master, ok = masters[asset.RecordName]
		}
		if !ok {
			continue
		}
		if rec, ok := assetFromRecords(asset, master); ok {
			result = append(result, rec)
		}
	}
	return result
}

func assetFromRecords(asset, master ckRecord) (cachedAsset, bool) {
	if asset.RecordName == "" || asset.RecordType != "CPLAsset" || master.RecordType != "CPLMaster" {
		return cachedAsset{}, false
	}
	filename := fieldString(master.Fields["filenameEnc"])
	if filename == "" {
		filename = asset.RecordName
	}
	kind := "image"
	if fieldString(master.Fields["itemType"]) == "movie" || strings.Contains(strings.ToLower(fieldString(master.Fields["resOriginalFileType"])), "quicktime") {
		kind = "movie"
	}
	original := fieldToken(master.Fields["resOriginalRes"], "downloadURL")
	thumb := fieldToken(master.Fields["resJPEGThumbRes"], "downloadURL")
	if thumb == "" && kind == "movie" {
		thumb = fieldToken(master.Fields["resVidSmallRes"], "downloadURL")
	}
	live := kind == "image" && fieldPresent(master.Fields["resOriginalVidComplFileType"])
	favorite := fieldBool(asset.Fields["isFavorite"])
	created := fieldTime(asset.Fields["assetDate"])
	modified := fieldTime(asset.Fields["addedDate"])
	return cachedAsset{
		record: assetRecord{ID: asset.RecordName, Filename: filename, Size: tokenSize(master.Fields["resOriginalRes"]),
			Created: created, Modified: modified, ItemType: kind, Favorite: favorite, Live: live, Status: "ready"},
		original: original, thumb: thumb,
	}, true
}

func fieldValue(field ckField) any {
	if len(field.Value) == 0 || string(field.Value) == "null" {
		return nil
	}
	var value any
	decoder := json.NewDecoder(bytes.NewReader(field.Value))
	decoder.UseNumber()
	if decoder.Decode(&value) != nil {
		return nil
	}
	return value
}

func fieldText(fields map[string]ckField, name string) string { return fieldString(fields[name]) }

func fieldString(field ckField) string {
	value := fieldValue(field)
	if text, ok := value.(string); ok {
		if field.Type == "ENCRYPTED_BYTES" || field.Type == "BYTES" {
			if decoded, err := base64.StdEncoding.DecodeString(text); err == nil {
				return string(decoded)
			}
		}
		return text
	}
	if ref, ok := value.(map[string]any); ok {
		if name, ok := ref["recordName"].(string); ok {
			return name
		}
	}
	if field.Type == "REFERENCE" {
		var ref struct{ RecordName string }
		if json.Unmarshal(field.Value, &ref) == nil {
			return ref.RecordName
		}
	}
	return ""
}

func fieldBool(field ckField) bool {
	switch value := fieldValue(field).(type) {
	case bool:
		return value
	case float64:
		return value != 0
	case json.Number:
		n, err := value.Float64()
		return err == nil && n != 0
	case string:
		return value == "1" || value == "true"
	default:
		return false
	}
}

func fieldPresent(field ckField) bool { return fieldValue(field) != nil }

func fieldNumber(field ckField) (float64, bool) {
	switch value := fieldValue(field).(type) {
	case float64:
		return value, true
	case json.Number:
		n, err := value.Float64()
		return n, err == nil
	case string:
		n, err := strconv.ParseFloat(value, 64)
		return n, err == nil
	default:
		return 0, false
	}
}

func fieldTime(field ckField) time.Time {
	n, ok := fieldNumber(field)
	if !ok {
		return time.Time{}
	}
	if n > 1e12 {
		n /= 1000
	}
	seconds := int64(n)
	return time.Unix(seconds, int64(math.Round((n-float64(seconds))*1e9))).UTC()
}

func fieldToken(field ckField, key string) string {
	value := fieldValue(field)
	object, ok := value.(map[string]any)
	if !ok {
		return ""
	}
	text, _ := object[key].(string)
	return text
}

func tokenSize(field ckField) int64 {
	object, ok := fieldValue(field).(map[string]any)
	if !ok {
		return 0
	}
	return parseTokenSize(object["size"])
}

func parseTokenSize(value any) int64 {
	var text string
	switch value := value.(type) {
	case float64:
		text = strconv.FormatFloat(value, 'f', -1, 64)
	case json.Number:
		text = value.String()
	case string:
		text = strings.TrimSpace(value)
	default:
		return 0
	}
	if n, err := strconv.ParseInt(text, 10, 64); err == nil {
		return n
	}
	n, err := strconv.ParseFloat(text, 64)
	if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
		return 0
	}
	parsed, err := strconv.ParseInt(strconv.FormatFloat(n, 'f', -1, 64), 10, 64)
	if err != nil {
		return 0
	}
	return parsed
}

func (b *cloudKitBackend) Snapshot(ctx context.Context) (snapshot, error) {
	if err := b.initialize(ctx); err != nil {
		return snapshot{}, err
	}
	records, err := b.assetPages(ctx, photosLibraryQuery, "ASCENDING", nil)
	if err != nil {
		return snapshot{}, err
	}
	result := snapshot{Members: make(map[string][]string), Smart: make(map[string][]string)}
	photos := make(map[string]cachedAsset)
	hidden := make(map[string]bool)
	deleted := make(map[string]bool)
	for _, asset := range photoAssets(records) {
		photos[asset.record.ID] = asset
	}

	smartQueries := []struct {
		name, index, filter string
	}{
		{"Favorites", photosSmartQuery, "FAVORITE"},
		{"Videos", photosSmartQuery, "VIDEO"},
		{"Screenshots", photosSmartQuery, "SCREENSHOT"},
		{"Live", photosSmartQuery, "LIVE"},
		{"Panoramas", photosSmartQuery, "PANORAMA"},
		{"Bursts", photosBurstQuery, ""},
		{"Slo-mo", photosSmartQuery, "SLOMO"},
		{"Time-lapse", photosSmartQuery, "TIMELAPSE"},
		{"Hidden", photosHiddenQuery, ""},
		{"Recently Deleted", photosDeletedQuery, ""},
	}
	for _, smart := range smartQueries {
		var filters []ckFilter
		if smart.filter != "" {
			filters = []ckFilter{{Comparator: "EQUALS", FieldName: "smartAlbum", FieldValue: stringValue(smart.filter)}}
		}
		records, err := b.assetPages(ctx, smart.index, "ASCENDING", filters)
		if err != nil {
			return snapshot{}, err
		}
		ids := make([]string, 0)
		for _, asset := range photoAssets(records) {
			id := asset.record.ID
			if _, ok := photos[id]; !ok {
				photos[id] = asset
			}
			ids = append(ids, id)
			switch smart.name {
			case "Hidden":
				hidden[id] = true
			case "Recently Deleted":
				deleted[id] = true
			}
		}
		if smart.name != "Recently Deleted" {
			result.Smart[smart.name] = ids
		}
	}

	albumRecords, err := b.albumPages(ctx, "")
	if err != nil {
		return snapshot{}, err
	}
	// Discover nested folders depth-first, without depending on record order.
	for i := 0; i < len(albumRecords); i++ {
		if fieldInt(albumRecords[i].Fields["albumType"]) != 3 {
			continue
		}
		children, err := b.albumPages(ctx, albumRecords[i].RecordName)
		if err != nil {
			return snapshot{}, err
		}
		albumRecords = append(albumRecords, children...)
	}
	sort.Slice(albumRecords, func(i, j int) bool { return albumRecords[i].RecordName < albumRecords[j].RecordName })
	seenAlbums := make(map[string]bool, len(albumRecords))
	for _, record := range albumRecords {
		if seenAlbums[record.RecordName] {
			continue
		}
		seenAlbums[record.RecordName] = true
		album := albumRecord{ID: record.RecordName, Name: fieldString(record.Fields["albumNameEnc"]),
			ParentID: fieldText(record.Fields, "parentId"), IsFolder: fieldInt(record.Fields["albumType"]) == 3}
		if album.Name == "" || fieldBool(record.Fields["isDeleted"]) {
			continue
		}
		result.Albums = append(result.Albums, album)
		if album.IsFolder {
			continue
		}
		filters := []ckFilter{{Comparator: "EQUALS", FieldName: "parentId", FieldValue: stringValue(album.ID)}}
		records, err := b.assetPages(ctx, photosRelationQuery, "ASCENDING", filters)
		if err != nil {
			return snapshot{}, err
		}
		ids := make([]string, 0)
		for _, asset := range photoAssets(records) {
			id := asset.record.ID
			if _, ok := photos[id]; !ok {
				photos[id] = asset
			}
			ids = append(ids, id)
		}
		result.Members[album.ID] = ids
	}

	result.Assets = make([]assetRecord, 0, len(photos))
	for _, asset := range photos {
		asset.record.Hidden = hidden[asset.record.ID]
		asset.record.Deleted = deleted[asset.record.ID]
		result.Assets = append(result.Assets, asset.record)
	}
	sort.Slice(result.Assets, func(i, j int) bool { return result.Assets[i].ID < result.Assets[j].ID })

	b.mu.Lock()
	b.assets = photos
	b.mu.Unlock()
	return result, nil
}

func (b *cloudKitBackend) albumPages(ctx context.Context, parent string) ([]ckRecord, error) {
	var records []ckRecord
	var marker *string
	for {
		request := ckQuery{}
		request.Query.RecordType = photosAlbumQuery
		request.ContinuationMarker = marker
		if parent != "" {
			request.Query.FilterBy = []ckFilter{{Comparator: "EQUALS", FieldName: "parentId", FieldValue: stringValue(parent)}}
		}
		response, err := b.query(ctx, request)
		if err != nil {
			return nil, err
		}
		for _, record := range response.Records {
			if !record.Deleted && !fieldBool(record.Fields["isDeleted"]) {
				records = append(records, record)
			}
		}
		if response.ContinuationMarker == "" {
			return records, nil
		}
		marker = &response.ContinuationMarker
	}
}

func (b *cloudKitBackend) assetLock(id string) *sync.Mutex {
	b.lockMu.Lock()
	defer b.lockMu.Unlock()
	if b.locks == nil {
		b.locks = make(map[string]*sync.Mutex)
	}
	lock := b.locks[id]
	if lock == nil {
		lock = &sync.Mutex{}
		b.locks[id] = lock
	}
	return lock
}

func (b *cloudKitBackend) queryAssetRecords(ctx context.Context, assetID string) ([]ckRecord, string, error) {
	records, err := b.lookupRecords(ctx, []string{assetID})
	if err != nil {
		return nil, "", err
	}
	var asset ckRecord
	for _, record := range records {
		if record.RecordType == "CPLAsset" && record.RecordName == assetID && !record.Deleted {
			asset = record
			break
		}
	}
	if asset.RecordName == "" {
		return nil, "", nil
	}
	masterID := fieldString(asset.Fields["masterRef"])
	hasMaster := false
	for _, record := range records {
		if record.RecordType == "CPLMaster" && record.RecordName == masterID {
			hasMaster = true
			break
		}
	}
	if masterID != "" && masterID != assetID && !hasMaster {
		masters, err := b.lookupRecords(ctx, []string{masterID})
		if err != nil {
			return nil, "", err
		}
		records = append(records, masters...)
	}
	index := photosLibraryQuery
	if fieldBool(asset.Fields["isDeleted"]) {
		index = photosDeletedQuery
	} else if fieldBool(asset.Fields["isHidden"]) {
		index = photosHiddenQuery
	}
	return records, index, nil
}

func (b *cloudKitBackend) AssetURL(ctx context.Context, assetID string, version Version) (string, error) {
	if version != VersionOriginal && version != VersionThumb {
		return "", fmt.Errorf("invalid iCloud photo version %q", version)
	}
	lock := b.assetLock(assetID)
	lock.Lock()
	defer lock.Unlock()

	b.mu.Lock()
	asset, ok := b.assets[assetID]
	b.mu.Unlock()
	if ok {
		rawURL := asset.original
		if version == VersionThumb {
			rawURL = asset.thumb
		}
		if rawURL != "" && urlUsable(rawURL, time.Now()) {
			return rawURL, nil
		}
	}
	records, index, err := b.queryAssetRecords(ctx, assetID)
	if err != nil {
		return "", err
	}
	if index == "" {
		return "", fmt.Errorf("asset %q not found while refreshing download URL", assetID)
	}
	for _, fresh := range photoAssets(records) {
		if fresh.record.ID != assetID {
			continue
		}
		if index == photosHiddenQuery {
			fresh.record.Hidden = true
		}
		if index == photosDeletedQuery {
			fresh.record.Deleted = true
		}
		b.mu.Lock()
		b.assets[assetID] = fresh
		b.mu.Unlock()
		if version == VersionThumb {
			return fresh.thumb, nil
		}
		return fresh.original, nil
	}
	return "", fmt.Errorf("asset %q not found while refreshing download URL", assetID)
}

func (b *cloudKitBackend) InvalidateAssetURL(assetID string, version Version) {
	if version != VersionOriginal && version != VersionThumb {
		return
	}
	lock := b.assetLock(assetID)
	lock.Lock()
	defer lock.Unlock()
	b.mu.Lock()
	defer b.mu.Unlock()
	asset, ok := b.assets[assetID]
	if !ok {
		return
	}
	if version == VersionOriginal {
		asset.original = ""
	} else {
		asset.thumb = ""
	}
	b.assets[assetID] = asset
}

func urlExpiry(rawURL string) (time.Time, bool) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return time.Time{}, false
	}
	value := u.Query().Get("e")
	if value == "" {
		return time.Time{}, false
	}
	seconds, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return time.Time{}, false
	}
	return time.Unix(seconds, 0), true
}

func urlUsable(rawURL string, now time.Time) bool {
	expiry, ok := urlExpiry(rawURL)
	return !ok || expiry.After(now.Add(urlRefreshMargin*time.Second))
}

func fieldInt(field ckField) int64 {
	n, _ := fieldNumber(field)
	return int64(n)
}

var _ photoWriter = (*cloudKitBackend)(nil)

type photoModification struct {
	Atomic     bool       `json:"atomic"`
	ZoneID     ckZone     `json:"zoneID"`
	Operations []ckUpdate `json:"operations"`
}

type ckUpdate struct {
	OperationType string   `json:"operationType"`
	Record        ckRecord `json:"record"`
}

func (b *cloudKitBackend) modify(ctx context.Context, operations ...ckUpdate) ([]ckRecord, error) {
	endpoint, err := b.serviceEndpoint(ctx)
	if err != nil {
		return nil, err
	}
	params, err := b.serviceParams()
	if err != nil {
		return nil, err
	}
	u, err := url.Parse(strings.TrimRight(endpoint, "/") + "/records/modify")
	if err != nil {
		return nil, err
	}
	query := u.Query()
	for key, values := range params {
		for _, value := range values {
			query.Add(key, value)
		}
	}
	query.Set("remapEnums", "True")
	query.Set("getCurrentSyncToken", "True")
	u.RawQuery = query.Encode()
	var response struct {
		Records []ckRecord `json:"records"`
	}
	if err := b.client.doTextJSON(ctx, http.MethodPost, u.String(), photoModification{
		Atomic: true, ZoneID: b.primaryZone(), Operations: operations,
	}, &response); err != nil {
		return nil, err
	}
	for _, record := range response.Records {
		if record.ServerErrorCode != "" {
			return nil, fmt.Errorf("iCloud mutation %s: %s (%s)", record.RecordName, record.Reason, record.ServerErrorCode)
		}
	}
	return response.Records, nil
}

func newPhotoID() (string, error) {
	var value [16]byte
	if _, err := rand.Read(value[:]); err != nil {
		return "", err
	}
	value[6] = (value[6] & 0x0f) | 0x40
	value[8] = (value[8] & 0x3f) | 0x80
	return fmt.Sprintf("%X-%X-%X-%X-%X", value[0:4], value[4:6], value[6:8], value[8:10], value[10:16]), nil
}

func mutationRecord(id, recordType string, fields map[string]ckField) ckRecord {
	return ckRecord{RecordName: id, RecordType: recordType, Fields: fields}
}

func encryptedName(name string) ckField {
	return ckField{Type: "ENCRYPTED_BYTES", Value: ckJSON(base64.StdEncoding.EncodeToString([]byte(name)))}
}

func (b *cloudKitBackend) CreateAlbum(ctx context.Context, name, parentID string) (albumRecord, error) {
	if parentID != "" {
		return albumRecord{}, errors.New("creating albums inside folders is not supported")
	}
	id, err := newPhotoID()
	if err != nil {
		return albumRecord{}, err
	}
	record := mutationRecord(id, "CPLAlbum", map[string]ckField{
		"albumNameEnc": encryptedName(name), "albumType": ckInteger(0), "isDeleted": ckInteger(0),
		"isExpunged": ckInteger(0), "position": ckInteger(time.Now().UnixMilli()), "sortType": ckInteger(1), "sortAscending": ckInteger(1),
	})
	_, err = b.modify(ctx, ckUpdate{OperationType: "create", Record: record})
	if err != nil {
		// A timeout does not prove rejection: the server may have committed the
		// create. Confirm by exact name before allowing the caller to retry.
		albums, lookupErr := b.albumPages(ctx, "")
		if lookupErr == nil {
			var matches []albumRecord
			for _, album := range albums {
				if fieldString(album.Fields["albumNameEnc"]) == name && fieldInt(album.Fields["albumType"]) != 3 && !fieldBool(album.Fields["isDeleted"]) {
					matches = append(matches, albumRecord{ID: album.RecordName, Name: name})
				}
			}
			if len(matches) == 1 {
				return matches[0], nil
			}
			if len(matches) > 1 {
				return albumRecord{}, fmt.Errorf("create album %q has uncertain outcome: %d matching albums", name, len(matches))
			}
		}
		return albumRecord{}, err
	}
	return albumRecord{ID: id, Name: name}, nil
}

func (b *cloudKitBackend) findAlbum(ctx context.Context, albumID string) (ckRecord, error) {
	records, err := b.albumPages(ctx, "")
	if err != nil {
		return ckRecord{}, err
	}
	for i := 0; i < len(records); i++ {
		if records[i].RecordName == albumID {
			return records[i], nil
		}
		if fieldInt(records[i].Fields["albumType"]) != 3 {
			continue
		}
		children, err := b.albumPages(ctx, records[i].RecordName)
		if err != nil {
			return ckRecord{}, err
		}
		records = append(records, children...)
	}
	return ckRecord{}, fmt.Errorf("album %q not found", albumID)
}

func (b *cloudKitBackend) RenameAlbum(ctx context.Context, albumID, name string) error {
	album, err := b.findAlbum(ctx, albumID)
	if err != nil {
		return err
	}
	record := mutationRecord(albumID, "CPLAlbum", map[string]ckField{"albumNameEnc": encryptedName(name)})
	record.RecordChangeTag = album.RecordChangeTag
	_, err = b.modify(ctx, ckUpdate{OperationType: "update", Record: record})
	return err
}

func (b *cloudKitBackend) DeleteAlbum(ctx context.Context, albumID string) error {
	album, err := b.findAlbum(ctx, albumID)
	if err != nil {
		return err
	}
	record := mutationRecord(albumID, "CPLAlbum", map[string]ckField{"isDeleted": ckInteger(1)})
	record.RecordChangeTag = album.RecordChangeTag
	_, err = b.modify(ctx, ckUpdate{OperationType: "update", Record: record})
	return err
}

func (b *cloudKitBackend) AddToAlbum(ctx context.Context, assetID, albumID string) error {
	record := mutationRecord(assetID+"-IN-"+albumID, "CPLContainerRelation", map[string]ckField{
		"itemId": {Type: "STRING", Value: ckJSON(assetID)}, "containerId": {Type: "STRING", Value: ckJSON(albumID)}, "position": ckInteger(1024),
	})
	_, err := b.modify(ctx, ckUpdate{OperationType: "create", Record: record})
	return err
}

func (b *cloudKitBackend) RemoveFromAlbum(ctx context.Context, assetID, albumID string) error {
	record := mutationRecord(assetID+"-IN-"+albumID, "CPLContainerRelation", map[string]ckField{"isDeleted": ckInteger(1)})
	_, err := b.modify(ctx, ckUpdate{OperationType: "forceUpdate", Record: record})
	return err
}

func (b *cloudKitBackend) SetFlag(ctx context.Context, assetID, flag string, value bool) error {
	field := map[string]string{"favorite": "isFavorite", "hidden": "isHidden", "deleted": "isDeleted"}[flag]
	if field == "" {
		return fmt.Errorf("unknown flag %q", flag)
	}
	records, _, err := b.queryAssetRecords(ctx, assetID)
	if err != nil {
		return err
	}
	var asset, master ckRecord
	for _, record := range records {
		if record.RecordType == "CPLAsset" && record.RecordName == assetID {
			asset = record
		}
		if record.RecordType == "CPLMaster" {
			master = record
		}
	}
	if asset.RecordName == "" {
		return fmt.Errorf("asset %q not found", assetID)
	}
	number := int64(0)
	if value {
		number = 1
	}
	record := mutationRecord(assetID, "CPLAsset", map[string]ckField{field: ckInteger(number)})
	record.RecordChangeTag = asset.RecordChangeTag
	if record.RecordChangeTag == "" {
		record.RecordChangeTag = master.RecordChangeTag
	}
	if _, err := b.modify(ctx, ckUpdate{OperationType: "update", Record: record}); err != nil {
		return err
	}
	b.mu.Lock()
	if cached, ok := b.assets[assetID]; ok {
		switch flag {
		case "favorite":
			cached.record.Favorite = value
		case "hidden":
			cached.record.Hidden = value
		case "deleted":
			cached.record.Deleted = value
		}
		b.assets[assetID] = cached
	}
	b.mu.Unlock()
	return nil
}

func (b *cloudKitBackend) Upload(ctx context.Context, reader io.Reader, filename string, size int64) (assetRecord, error) {
	if size < 0 {
		return assetRecord{}, errors.New("upload size cannot be negative")
	}
	id, err := newPhotoID()
	if err != nil {
		return assetRecord{}, err
	}
	endpoint, err := b.uploadEndpoint(ctx)
	if err != nil {
		return assetRecord{}, err
	}
	params, err := b.serviceParams()
	if err != nil {
		return assetRecord{}, err
	}
	apiURL, err := url.Parse(strings.TrimRight(endpoint, "/") + "/photosupload/createUploadUrl")
	if err != nil {
		return assetRecord{}, err
	}
	apiURL.RawQuery = params.Encode()
	var reservation struct {
		UploadURLs map[string]string `json:"uploadUrls"`
	}
	if err := b.client.doJSON(ctx, http.MethodPost, apiURL.String(), map[string]any{
		"zoneName": b.primaryZone().ZoneName, "assets": map[string]int64{id: size},
	}, &reservation); err != nil {
		return assetRecord{}, err
	}
	uploadURL := reservation.UploadURLs[id]
	if uploadURL == "" {
		return assetRecord{}, errors.New("iCloud upload reservation returned no URL")
	}
	receipt, err := b.transferUpload(ctx, uploadURL, reader, size)
	if err != nil {
		return assetRecord{}, err
	}
	registerURL := *apiURL
	registerURL.Path = strings.TrimSuffix(apiURL.Path, "createUploadUrl") + "putAsset"
	var registrations []struct {
		CPLMaster string `json:"cplMaster"`
		CPLAsset  string `json:"cplAsset"`
		Response  *struct {
			Status       int    `json:"status"`
			ErrorMessage string `json:"errorMessage"`
		} `json:"response"`
	}
	if err := b.client.doJSON(ctx, http.MethodPost, registerURL.String(), map[string]any{
		"zoneName": b.primaryZone().ZoneName,
		"files": []map[string]any{{"fileName": filename, "lastModDate": time.Now().UnixMilli(), "timeZoneOffset": 0,
			"singleFileUploadRequest": receipt}},
		"localTimeZoneId": "UTC", "importGroup": id,
	}, &registrations); err != nil {
		return assetRecord{}, err
	}
	if len(registrations) != 1 || registrations[0].Response == nil {
		return assetRecord{}, errors.New("iCloud upload registration returned an invalid result")
	}
	registration := registrations[0]
	if registration.Response.Status != 200 && registration.Response.Status != 409 {
		return assetRecord{}, fmt.Errorf("iCloud upload registration: %s (%d)", registration.Response.ErrorMessage, registration.Response.Status)
	}
	if registration.CPLMaster == "" || registration.CPLAsset == "" {
		return assetRecord{}, errors.New("iCloud upload registration returned no asset identifiers")
	}
	asset, err := b.hydrateUpload(ctx, registration.CPLMaster, registration.CPLAsset, endpoint, params)
	if errors.Is(err, errUploadNotReady) {
		for attempt := 0; attempt < 30 && errors.Is(err, errUploadNotReady); attempt++ {
			delay := time.Duration(min(1<<attempt, 5)) * time.Second
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return assetRecord{}, ctx.Err()
			case <-timer.C:
			}
			asset, err = b.hydrateUpload(ctx, registration.CPLMaster, registration.CPLAsset, endpoint, params)
		}
	}
	if err != nil {
		return assetRecord{}, err
	}
	b.mu.Lock()
	if b.assets == nil {
		b.assets = make(map[string]cachedAsset)
	}
	b.assets[asset.record.ID] = asset
	b.mu.Unlock()
	return asset.record, nil
}

func (b *cloudKitBackend) transferUpload(ctx context.Context, rawURL string, reader io.Reader, size int64) (map[string]any, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Fragment != "" {
		return nil, errors.New("invalid iCloud upload destination")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rawURL, reader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.ContentLength = size
	if size == 0 {
		req.ContentLength = -1
		req.TransferEncoding = []string{"chunked"}
	}
	response, err := b.client.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, fmt.Errorf("iCloud upload transfer: %s", response.Status)
	}
	var payload struct {
		SingleFile map[string]any `json:"singleFile"`
	}
	if err := json.NewDecoder(response.Body).Decode(&payload); err != nil {
		return nil, err
	}
	if payload.SingleFile == nil {
		return nil, errors.New("iCloud upload transfer returned no receipt")
	}
	return payload.SingleFile, nil
}

var errUploadNotReady = errors.New("iCloud uploaded asset is not indexed yet")

var uploadDesiredKeys = []string{
	"filenameEnc", "itemType", "resOriginalRes", "resOriginalFileType", "resOriginalVidComplFileType",
	"resJPEGThumbRes", "resJPEGMedRes", "resVidSmallRes", "resVidMedRes", "masterRef", "assetDate", "addedDate", "isFavorite",
}

func (b *cloudKitBackend) hydrateUpload(ctx context.Context, masterID, assetID, endpoint string, params url.Values) (cachedAsset, error) {
	u, err := url.Parse(strings.TrimRight(endpoint, "/") + "/records/lookup")
	if err != nil {
		return cachedAsset{}, err
	}
	query := u.Query()
	for key, values := range params {
		for _, value := range values {
			query.Add(key, value)
		}
	}
	query.Set("remapEnums", "True")
	query.Set("getCurrentSyncToken", "True")
	u.RawQuery = query.Encode()
	var response ckResponse
	if err := b.client.doJSON(ctx, http.MethodPost, u.String(), map[string]any{
		"zoneID": b.primaryZone(), "desiredKeys": uploadDesiredKeys,
		"records": []map[string]string{{"recordName": masterID}, {"recordName": assetID}},
	}, &response); err != nil {
		return cachedAsset{}, err
	}
	for _, record := range response.Records {
		if record.ServerErrorCode == "" {
			continue
		}
		if record.Reason == "CKErrorItem" && record.ServerErrorCode == "NOT_FOUND" {
			return cachedAsset{}, errUploadNotReady
		}
		return cachedAsset{}, fmt.Errorf("iCloud upload lookup %s: %s (%s)", record.RecordName, record.Reason, record.ServerErrorCode)
	}
	assets := photoAssets(response.Records)
	if len(assets) == 1 && assets[0].record.ID == assetID {
		return assets[0], nil
	}
	return cachedAsset{}, errUploadNotReady
}
