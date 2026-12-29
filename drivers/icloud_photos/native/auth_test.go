package native

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

type authFixture struct {
	t              *testing.T
	server         *httptest.Server
	mu             sync.Mutex
	needs2FA       bool
	accepted       bool
	repair         bool
	calls          map[string]int
	authorizeQuery url.Values
	requestHeaders map[string]http.Header
	initBody       map[string]any
	completeBody   map[string]any
	codeBodies     []string
}

func newAuthFixture(t *testing.T) *authFixture {
	t.Helper()
	f := &authFixture{
		t:              t,
		calls:          make(map[string]int),
		requestHeaders: make(map[string]http.Header),
	}
	f.server = httptest.NewServer(http.HandlerFunc(f.serveHTTP))
	t.Cleanup(f.server.Close)
	return f
}

func (f *authFixture) serveHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	call := r.Method + " " + r.URL.Path
	f.calls[call]++
	f.requestHeaders[call] = r.Header.Clone()
	w.Header().Set("Content-Type", "application/json")
	if r.URL.Path == "/auth/signin" {
		http.Error(w, "deprecated plaintext sign-in endpoint called", http.StatusNotFound)
		return
	}
	switch call {
	case "GET /auth/authorize/signin":
		f.authorizeQuery = r.URL.Query()
		_, _ = w.Write([]byte(`{}`))
	case "POST /auth/signin/init":
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		f.initBody = body
		if body["accountName"] != "test@example.invalid" {
			http.Error(w, "wrong account name", http.StatusBadRequest)
			return
		}
		if _, err := base64.StdEncoding.DecodeString(fmt.Sprint(body["a"])); err != nil {
			http.Error(w, "invalid SRP public value", http.StatusBadRequest)
			return
		}
		protocols, _ := body["protocols"].([]any)
		if len(protocols) != 2 || protocols[0] != "s2k" || protocols[1] != "s2k_fo" {
			http.Error(w, "wrong SRP protocols", http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"salt":      base64.StdEncoding.EncodeToString([]byte("0123456789abcdef")),
			"b":         base64.StdEncoding.EncodeToString([]byte(strings.Repeat("\x7f", 256))),
			"c":         "test-challenge",
			"iteration": 2,
			"protocol":  "s2k_fo",
		})
	case "POST /auth/signin/complete":
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		f.completeBody = body
		if body["accountName"] != "test@example.invalid" || body["c"] != "test-challenge" || body["rememberMe"] != true {
			http.Error(w, "incomplete SRP completion", http.StatusBadRequest)
			return
		}
		for _, key := range []string{"m1", "m2"} {
			proof, err := base64.StdEncoding.DecodeString(fmt.Sprint(body[key]))
			if err != nil || len(proof) != 32 {
				http.Error(w, "invalid SRP proof", http.StatusBadRequest)
				return
			}
		}
		if _, ok := body["password"]; ok {
			http.Error(w, "password sent to signin/complete", http.StatusBadRequest)
			return
		}
		w.Header().Set("X-Apple-Session-Token", "test-session-token")
		w.Header().Set("X-Apple-ID-Session-Id", "test-session-id")
		w.Header().Set("X-Apple-Auth-Attributes", "test-auth-attributes")
		w.Header().Set("scnt", "test-scnt")
		http.SetCookie(w, &http.Cookie{Name: "test-auth", Value: "cookie-value", Path: "/"})
		if f.needs2FA && !f.accepted {
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"authType":"hsa2"}`))
			return
		}
		w.WriteHeader(http.StatusNoContent)
	case "POST /auth/verify/trusteddevice":
		w.WriteHeader(http.StatusNoContent)
	case "POST /auth/verify/trusteddevice/securitycode":
		var body struct {
			SecurityCode struct {
				Code string `json:"code"`
			} `json:"securityCode"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		f.codeBodies = append(f.codeBodies, body.SecurityCode.Code)
		if f.repair {
			w.Header().Set("X-Apple-Repair-Session-Token", "repair-token")
			w.WriteHeader(http.StatusPreconditionFailed)
			_, _ = w.Write([]byte(`{"error":"repair required"}`))
			return
		}
		if body.SecurityCode.Code != "123456" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"bad code"}`))
			return
		}
		f.accepted = true
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"securityCode":{"valid":true}}`))
	case "GET /auth/2sv/trust":
		w.WriteHeader(http.StatusNoContent)
	case "POST /setup/accountLogin", "POST /setup/validate":
		requires := f.needs2FA && !f.accepted
		trusted := !requires
		if f.accepted && r.URL.Path == "/setup/accountLogin" {
			trusted = false
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"dsInfo": map[string]any{"hsaVersion": 2, "dsid": "test-dsid", "countryCode": "US", "fullName": "Test Account"},
			"webservices": map[string]any{
				"photos":       map[string]any{"url": f.server.URL + "/photos", "status": "active"},
				"photosupload": map[string]any{"url": f.server.URL + "/upload", "status": "active"},
				"ckdatabasews": map[string]any{"url": f.server.URL + "/ckdatabase", "status": "active"},
			},
			"hsaTrustedBrowser":    trusted,
			"hsaChallengeRequired": requires,
		})
	default:
		http.Error(w, "unexpected endpoint", http.StatusNotFound)
	}
}

func (f *authFixture) client(t *testing.T, extra Config) (*Client, *authState) {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{
		AppleID:         "test@example.invalid",
		DataDir:         t.TempDir(),
		SetupEndpoint:   f.server.URL + "/setup",
		AuthEndpoint:    f.server.URL + "/auth",
		HomeEndpoint:    f.server.URL,
		ShowSmartAlbums: true,
	}
	if extra.China {
		cfg.China = true
	}
	c := &Client{cfg: cfg, http: &http.Client{Transport: http.DefaultTransport, Jar: jar}}
	a := newAuthState(c)
	c.auth = a
	return c, a
}

func TestSavedSessionReuse(t *testing.T) {
	f := newAuthFixture(t)
	c, _ := f.client(t, Config{})
	if err := c.auth.ensure(context.Background(), "test-password", ""); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	callsBefore := f.calls["POST /setup/validate"]
	f.mu.Unlock()

	cfg := c.cfg
	jar, _ := cookiejar.New(nil)
	saved := &Client{cfg: cfg, http: &http.Client{Transport: http.DefaultTransport, Jar: jar}}
	saved.auth = newAuthState(saved)
	if err := saved.EnsureSession(context.Background(), "", ""); err != nil {
		t.Fatalf("saved session should be reused: %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if got := f.calls["POST /setup/validate"]; got != callsBefore+1 {
		t.Fatalf("validation calls = %d, want %d", got, callsBefore+1)
	}
	if f.calls["POST /auth/signin/complete"] != 1 || f.calls["POST /auth/signin"] != 0 {
		t.Fatalf("saved session re-authenticated: complete=%d plaintext=%d", f.calls["POST /auth/signin/complete"], f.calls["POST /auth/signin"])
	}
	if saved.auth.ServiceURL("photos") == "" || saved.auth.ServiceURL("photosupload") == "" || saved.auth.ServiceURL("ckdatabasews") == "" {
		t.Fatal("saved session lost service discovery")
	}
	endpoint, err := saved.auth.serviceEndpoint(context.Background())
	if err != nil || endpoint != f.server.URL+"/ckdatabase/database/1/com.apple.photos.cloud/production/private" {
		t.Fatalf("photos endpoint = %q, %v", endpoint, err)
	}
	params, err := saved.auth.serviceParams()
	if err != nil || params.Get("clientId") != authClientID || params.Get("dsid") != "test-dsid" {
		t.Fatalf("photos params = %v, %v", params, err)
	}
	if len(saved.http.Jar.Cookies(mustParseURL(f.server.URL))) == 0 {
		t.Fatal("saved cookies were not restored to the cookie jar")
	}
	dsid, country, name := saved.auth.Account()
	if dsid != "test-dsid" || country != "US" || name != "Test Account" {
		t.Fatalf("account discovery = %q, %q, %q", dsid, country, name)
	}
	for _, path := range []string{saved.auth.sessionPath, saved.auth.cookiesPath} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("%s permissions = %o", filepath.Base(path), info.Mode().Perm())
		}
	}
}

func TestPasswordStartAndPending(t *testing.T) {
	f := newAuthFixture(t)
	f.needs2FA = true
	c, a := f.client(t, Config{})
	if err := c.EnsureSession(context.Background(), "", ""); !errors.Is(err, ErrPasswordRequired) {
		t.Fatalf("empty password error = %v", err)
	}
	if err := c.EnsureSession(context.Background(), "test-password", ""); !errors.Is(err, ErrTwoFactorRequired) {
		t.Fatalf("2FA start error = %v", err)
	}
	if !a.Pending() {
		t.Fatal("pending login not exposed")
	}
	if err := c.EnsureSession(context.Background(), "test-password", ""); !errors.Is(err, ErrTwoFactorRequired) {
		t.Fatalf("pending empty code error = %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.initBody["accountName"] != "test@example.invalid" {
		t.Fatal("SRP initiation used the wrong account")
	}
	if _, ok := f.initBody["password"]; ok {
		t.Fatal("plaintext password was sent to SRP initiation")
	}
	if f.completeBody["accountName"] != "test@example.invalid" || f.completeBody["c"] != "test-challenge" {
		t.Fatal("SRP completion body was not preserved")
	}
	state := f.authorizeQuery.Get("state")
	if state == "" || state != f.authorizeQuery.Get("frame_id") || state != f.authorizeQuery.Get("iframeid") {
		t.Fatalf("authorize state = %q, frame_id = %q, iframeid = %q", state, f.authorizeQuery.Get("frame_id"), f.authorizeQuery.Get("iframeid"))
	}
	authorizeHeaders := f.requestHeaders["GET /auth/authorize/signin"]
	if authorizeHeaders.Get("X-Apple-OAuth-State") != state || authorizeHeaders.Get("X-Apple-Frame-Id") != state {
		t.Fatal("authorize OAuth headers do not match state")
	}
	if f.authorizeQuery.Get("client_id") != authClientID || f.authorizeQuery.Get("response_type") != "code" || f.authorizeQuery.Get("redirect_uri") != f.server.URL || f.authorizeQuery.Get("response_mode") != "web_message" {
		t.Fatalf("authorize query = %v", f.authorizeQuery)
	}
	initHeaders := f.requestHeaders["POST /auth/signin/init"]
	if initHeaders.Get("X-Apple-OAuth-State") != state || initHeaders.Get("X-Apple-OAuth-Client-Id") != authClientID || initHeaders.Get("X-Apple-Widget-Key") != authClientID {
		t.Fatal("SRP initiation omitted OAuth headers")
	}
	if f.calls["GET /auth/authorize/signin"] != 1 || f.calls["POST /auth/signin/init"] != 1 || f.calls["POST /auth/signin/complete"] != 1 {
		t.Fatalf("SRP chain calls = %v", f.calls)
	}
	if f.calls["POST /auth/verify/trusteddevice"] != 1 {
		t.Fatal("2FA code was not requested")
	}
	if f.calls["POST /setup/validate"] != 0 {
		t.Fatal("untrusted sign-in should not be persisted")
	}
}

func TestTwoFactorPendingThenSuccess(t *testing.T) {
	f := newAuthFixture(t)
	f.needs2FA = true
	c, a := f.client(t, Config{})
	if err := c.EnsureSession(context.Background(), "test-password", ""); !errors.Is(err, ErrTwoFactorRequired) {
		t.Fatal(err)
	}
	if err := c.EnsureSession(context.Background(), "", "wrong"); err == nil {
		t.Fatal("bad 2FA code was accepted")
	}
	if !a.Pending() {
		t.Fatal("bad code discarded pending login")
	}
	if err := c.EnsureSession(context.Background(), "", "123456"); err != nil {
		f.mu.Lock()
		calls := fmt.Sprint(f.calls)
		accepted := f.accepted
		f.mu.Unlock()
		t.Fatalf("valid code failed: %v (accepted=%v calls=%v)", err, accepted, calls)
	}
	if a.Pending() {
		t.Fatal("successful 2FA left login pending")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if strings.Join(f.codeBodies, ",") != "wrong,123456" {
		t.Fatalf("submitted codes = %v", f.codeBodies)
	}
	if f.calls["POST /auth/signin/complete"] != 1 || f.calls["POST /auth/signin"] != 0 {
		t.Fatal("2FA completion repeated password sign-in")
	}
	if f.calls["GET /auth/2sv/trust"] != 1 {
		t.Fatal("successful 2FA did not trust session")
	}
	if _, err := os.Stat(a.sessionPath); err != nil {
		t.Fatalf("successful 2FA did not persist session: %v", err)
	}
}

func TestTwoFactorRepairSession(t *testing.T) {
	f := newAuthFixture(t)
	f.needs2FA = true
	f.repair = true
	c, a := f.client(t, Config{})
	if err := c.EnsureSession(context.Background(), "test-password", ""); !errors.Is(err, ErrTwoFactorRequired) {
		t.Fatal(err)
	}
	if err := c.EnsureSession(context.Background(), "", "123456"); !errors.Is(err, ErrRepairRequired) {
		t.Fatalf("repair response error = %v", err)
	}
	if !a.Pending() {
		t.Fatal("repair response discarded pending login")
	}
}

func TestCookieHostIsolation(t *testing.T) {
	cfg := Config{
		AppleID:       "test@example.invalid",
		DataDir:       t.TempDir(),
		SetupEndpoint: "https://setup.example.test/setup",
		AuthEndpoint:  "https://auth.example.test/auth",
		HomeEndpoint:  "https://home.example.test",
	}
	c := &Client{cfg: cfg, http: &http.Client{Transport: http.DefaultTransport}}
	a := newAuthState(c)
	authURL := mustParseURL(cfg.AuthEndpoint)
	setupURL := mustParseURL(cfg.SetupEndpoint)
	c.http.Jar.SetCookies(authURL, []*http.Cookie{{Name: "shared-name", Value: "auth-value", Path: "/auth"}})
	c.http.Jar.SetCookies(setupURL, []*http.Cookie{{Name: "shared-name", Value: "setup-value", Path: "/setup"}})

	cookies := a.allCookies()
	if len(cookies) != 2 || len(cookies["auth.example.test"]) != 1 || len(cookies["setup.example.test"]) != 1 {
		t.Fatalf("cookies were not grouped by source host: %#v", cookies)
	}
	authCookie := cookies["auth.example.test"][0]
	if authCookie.Domain != "" || authCookie.Path != "/auth" || authCookie.Value != "auth-value" {
		t.Fatalf("auth cookie attributes changed: %#v", authCookie)
	}
	if err := a.persist(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(a.cookiesPath)
	if err != nil {
		t.Fatal(err)
	}
	var stored cookieStore
	if err := json.Unmarshal(data, &stored); err != nil {
		t.Fatal(err)
	}
	if len(stored["auth.example.test"]) != 1 || len(stored["setup.example.test"]) != 1 {
		t.Fatalf("persisted cookies are not host-grouped: %s", data)
	}

	saved := &Client{cfg: cfg, http: &http.Client{Transport: http.DefaultTransport}}
	saved.auth = newAuthState(saved)
	authCookies := saved.http.Jar.Cookies(mustParseURL(cfg.AuthEndpoint + "/resource"))
	if len(authCookies) != 1 || authCookies[0].Value != "auth-value" {
		t.Fatalf("auth host received foreign cookies: %#v", authCookies)
	}
	setupCookies := saved.http.Jar.Cookies(mustParseURL(cfg.SetupEndpoint + "/resource"))
	if len(setupCookies) != 1 || setupCookies[0].Value != "setup-value" {
		t.Fatalf("setup host received foreign cookies: %#v", setupCookies)
	}
	if homeCookies := saved.http.Jar.Cookies(mustParseURL(cfg.HomeEndpoint)); len(homeCookies) != 0 {
		t.Fatalf("host-only cookies were broadcast to home host: %#v", homeCookies)
	}
}

func TestSRPProofMatchesReference(t *testing.T) {
	secret := make([]byte, 256)
	secret[0] = 0x80
	public := new(big.Int).Exp(big.NewInt(2), new(big.Int).SetBytes(secret), srpGroupN)
	wantPublic := "CQK9CmdTUgJBr/YHyDEPvgktCndvj6Fan1lzTuqO6+jeyLB8qxoFQcgydmQk3ZxiDOx9ft1Nd3vqNV28z//+bA+xtFG+gs77Ucuowb6dQu1dRPNhNQplOzNT5LJxEKX0TEoeCRTc42k0cAbcY/Nfsn9ryWHlDRGP0rXtVEjx/603D/C7gctYnsDrB9/vwGwzET1KaZDw1OKLaOPy63B9ejZy6cheKJFC2BewSD+3era8X864emLARs9gcTrkBfD/WLwpP7wE2wLEU/DGGC8D94gZf098Sgb30hiies4tcSEGjB0nj7nOkEY7g4hKp1j1s84BfGC2/C3KoUUzF0Ieuw=="
	if got := base64.StdEncoding.EncodeToString(public.Bytes()); got != wantPublic {
		t.Fatalf("public value = %s, want %s", got, wantPublic)
	}
	salt := []byte("0123456789abcdef")
	serverPublic := []byte(strings.Repeat("\x7f", 256))
	tests := []struct {
		protocol string
		m1       string
		m2       string
	}{
		{"s2k", "ETCfleVGWRuosOwPd8GoD9IYz/oX9tofBnyg1G3Vg0c=", "WSGODzvAroNSganwfPrDFTV3ZOAoSlK7k207fig8e2Y="},
		{"s2k_fo", "TESUjShxTRrqBIKfmSAp1U9DhQA5fg47AIWTN7mlIIM=", "gJ0wUlTryZZJM6Bm0L+Zs6PX9DEoetI93cxeqWs2aSM="},
	}
	for _, test := range tests {
		t.Run(test.protocol, func(t *testing.T) {
			m1, m2, err := completeSRP("test@example.invalid", "test-password", new(big.Int).SetBytes(secret), public.Bytes(), salt, serverPublic, 2, test.protocol)
			if err != nil {
				t.Fatal(err)
			}
			if base64.StdEncoding.EncodeToString(m1) != test.m1 || base64.StdEncoding.EncodeToString(m2) != test.m2 {
				t.Fatalf("proof = %s, %s; want %s, %s", base64.StdEncoding.EncodeToString(m1), base64.StdEncoding.EncodeToString(m2), test.m1, test.m2)
			}
		})
	}
}

type authRoundTripperFunc func(*http.Request) (*http.Response, error)

func (f authRoundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestAuthSessionConcurrentAccess(t *testing.T) {
	f := newAuthFixture(t)
	c, a := f.client(t, Config{})
	transport := c.http.Transport.(*authTransport)
	transport.base = authRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Status:     "200 OK",
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader("")),
			Request:    req,
		}, nil
	})
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 100 {
				req, err := http.NewRequest(http.MethodGet, f.server.URL+"/auth/authorize/signin", nil)
				if err != nil {
					t.Error(err)
					return
				}
				res, err := transport.RoundTrip(req)
				if err != nil {
					t.Error(err)
					return
				}
				_ = res.Body.Close()
				_ = a.Pending()
				_, _, _ = a.Account()
				_ = a.ServiceURL("photos")
				_ = a.allCookies()
			}
		}()
	}
	for worker := range 2 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := range 100 {
				a.captureHeaders(http.Header{
					"X-Apple-Session-Token": {fmt.Sprintf("token-%d-%d", worker, i)},
					"Scnt":                  {fmt.Sprintf("scnt-%d-%d", worker, i)},
				})
			}
		}(worker)
	}
	wg.Wait()
}

func TestChinaEndpointDefaults(t *testing.T) {
	c := &Client{cfg: Config{AppleID: "test@example.invalid", China: true, DataDir: t.TempDir()}, http: &http.Client{}}
	a := newAuthState(c)
	if a.setupEndpoint != "https://setup.icloud.com.cn/setup/ws/1" {
		t.Fatalf("China setup endpoint = %q", a.setupEndpoint)
	}
	if a.homeEndpoint != "https://www.icloud.com.cn" {
		t.Fatalf("China home endpoint = %q", a.homeEndpoint)
	}
	if a.authEndpoint != "https://idmsa.apple.com/appleauth/auth" {
		t.Fatalf("auth endpoint = %q", a.authEndpoint)
	}
	global := &Client{cfg: Config{AppleID: "test@example.invalid", DataDir: t.TempDir()}, http: &http.Client{}}
	ga := newAuthState(global)
	if ga.setupEndpoint != "https://setup.icloud.com/setup/ws/1" || ga.homeEndpoint != "https://www.icloud.com" {
		t.Fatal(fmt.Sprintf("global endpoints = %q, %q", ga.setupEndpoint, ga.homeEndpoint))
	}
}
