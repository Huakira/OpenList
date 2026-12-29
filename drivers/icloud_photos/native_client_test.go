package icloud_photos

import "testing"

func TestNativeClientKeyIncludesWriteSwitches(t *testing.T) {
	base := ICloudPhotos{Addition: Addition{AppleID: "a@b.c", DataDir: "/tmp/icloud", ShowSmartAlbums: true}}
	readOnly := base
	readOnly.ReadOnly = true
	writeExisting := base
	writeExisting.WriteExisting = true
	if nativeClientKey(&base) == nativeClientKey(&readOnly) {
		t.Fatal("read_only must change the native client key")
	}
	if nativeClientKey(&base) == nativeClientKey(&writeExisting) {
		t.Fatal("write_existing must change the native client key")
	}
}
