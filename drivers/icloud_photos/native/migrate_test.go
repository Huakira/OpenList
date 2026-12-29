package native

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPyicloudFileBase(t *testing.T) {
	if got := pyicloudFileBase("Mei.Gui_Meng@example.com"); got != "MeiGui_Mengexamplecom" {
		t.Fatalf("base=%q", got)
	}
}

func TestParseLWPCookieLine(t *testing.T) {
	line := `token="a\"b\\c"; path="/"; domain=.icloud.com; path_spec; domain_dot; secure; expires="2027-01-27 04:10:34Z"; version=0`
	cookie, ok := parseLWPCookieLine(line)
	if !ok {
		t.Fatal("parse failed")
	}
	if cookie.Name != "token" || cookie.Value != `a"b\c` || cookie.Domain != ".icloud.com" || cookie.Path != "/" || !cookie.Secure {
		t.Fatalf("cookie=%+v", cookie)
	}
	if cookie.Expires.IsZero() || cookie.Expires.Year() != 2027 {
		t.Fatalf("expires=%v", cookie.Expires)
	}
}

func TestParseLWPCookieLineStripsQuotedTokenForNetHTTP(t *testing.T) {
	line := `token="\"v=2:abc==\""; path=/; domain=.icloud.com; secure; discard; version=0`
	cookie, ok := parseLWPCookieLine(line)
	if !ok {
		t.Fatal("parse failed")
	}
	if cookie.Value != "v=2:abc==" {
		t.Fatalf("value=%q", cookie.Value)
	}
}

func TestParseLWPCookiesGroupsByEndpointHost(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.cookiejar")
	data := "#LWP-Cookies-2.0\n" +
		"Set-Cookie3: a=one; path=/; domain=.icloud.com; secure; discard; version=0\n" +
		"Set-Cookie3: b=two; path=/; domain=.idmsa.apple.com; secure; discard; version=0\n"
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := parseLWPCookies(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(store["www.icloud.com"]) != 1 || len(store["idmsa.apple.com"]) != 1 {
		t.Fatalf("store=%+v", store)
	}
}

func TestLoadPyicloudMigratesAndPersistsNativeSession(t *testing.T) {
	dir := t.TempDir()
	sessionDir := filepath.Join(dir, "session")
	if err := os.MkdirAll(sessionDir, 0o700); err != nil {
		t.Fatal(err)
	}
	base := pyicloudFileBase("a@b.com")
	session := `{"client_id":"client","session_token":"token","scnt":"scnt","session_id":"sid","account_country":"USA","trust_token":"trust"}`
	if err := os.WriteFile(filepath.Join(sessionDir, base+".session"), []byte(session), 0o600); err != nil {
		t.Fatal(err)
	}
	cookies := "#LWP-Cookies-2.0\n" +
		"Set-Cookie3: X-APPLE-WEBAUTH-TOKEN=abc; path=/; domain=.icloud.com; secure; expires=\"2027-01-27 04:10:34Z\"; version=0\n" +
		"Set-Cookie3: aasp=def; path=/; domain=.idmsa.apple.com; secure; discard; version=0\n"
	if err := os.WriteFile(filepath.Join(sessionDir, base+".cookiejar"), []byte(cookies), 0o600); err != nil {
		t.Fatal(err)
	}
	client := &Client{cfg: Config{AppleID: "a@b.com", DataDir: dir}, http: &http.Client{}}
	auth := newAuthState(client)
	if auth.session.SessionToken != "token" || auth.session.ClientID != "client" || auth.session.TrustToken != "trust" {
		t.Fatalf("session=%+v", auth.session)
	}
	if len(auth.session.Cookies["www.icloud.com"]) != 1 || len(auth.session.Cookies["idmsa.apple.com"]) != 1 {
		t.Fatalf("cookies=%+v", auth.session.Cookies)
	}
	for _, name := range []string{"session.json", "cookies.json"} {
		if _, err := os.Stat(filepath.Join(sessionDir, name)); err != nil {
			t.Fatalf("native %s: %v", name, err)
		}
	}
	jar := client.http.Jar
	got := jar.Cookies(mustParseURL("https://www.icloud.com"))
	if len(got) == 0 || got[0].Name != "X-APPLE-WEBAUTH-TOKEN" {
		t.Fatalf("restored cookies=%+v", got)
	}
}

func TestNativeSessionTakesPrecedenceOverPyicloud(t *testing.T) {
	dir := t.TempDir()
	sessionDir := filepath.Join(dir, "session")
	if err := os.MkdirAll(sessionDir, 0o700); err != nil {
		t.Fatal(err)
	}
	native := sessionData{AppleID: "a@b.com", SessionToken: "native", ClientID: "native-client"}
	if err := writePrivateJSON(filepath.Join(sessionDir, "session.json"), native); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sessionDir, "abcom.session"), []byte(`{"session_token":"old"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	client := &Client{cfg: Config{AppleID: "a@b.com", DataDir: dir}, http: &http.Client{}}
	auth := newAuthState(client)
	if auth.session.SessionToken != "native" {
		t.Fatalf("session=%+v", auth.session)
	}
}

func TestMigratedSessionCookieExpiryIsPreserved(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.cookiejar")
	data := "Set-Cookie3: a=one; path=/; domain=.icloud.com; expires=\"2027-01-27 04:10:34Z\"; version=0\n"
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := parseLWPCookies(path)
	if err != nil {
		t.Fatal(err)
	}
	cookie := store["www.icloud.com"][0]
	if cookie.Expires.IsZero() || time.Until(cookie.Expires) <= 0 || strings.Contains(cookie.Value, "token") {
		t.Fatalf("cookie=%+v", cookie)
	}
}
