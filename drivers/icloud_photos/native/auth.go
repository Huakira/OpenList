package native

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/pbkdf2"
)

const (
	authClientID = "d39ba9916b7251055b22c7f910e2ea796ee65e98b2ddecea8f5dde8d9d1a815d"
	authUA       = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/109.0.0.0 Safari/537.36"
	authFDInfo   = `{"U":"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/109.0.0.0 Safari/537.36","L":"en-US","Z":"GMT+00:00","V":"1.1","F":""}`

	srpModulusHex = "AC6BDB41324A9A9BF166DE5E1389582FAF72B6651987EE07FC3192943DB56050A37329CBB4A099ED8193E0757767A13DD52312AB4B03310DCD7F48A9DA04FD50E8083969EDB767B0CF6095179A163AB3661A05FBD5FAAAE82918A9962F0B93B855F97993EC975EEAA80D740ADBF4FF747359D041D5C33EA71D281E446B14773BCA97B43A23FB801676BD207A436C6481F1D2B9078717461A5B9D32E688F87748544523B524B0D57D5EA77A2775D2ECFA032CFBDBF52FB3786160279004E57AE6AF874E7303CE53299CCC041C7BC308D82A5698F3A8D0C38271AE35F8E9DBFBB694B5C803D89F7AE435DE236D525F54759B65E372FCD68EF20FA7111F9E4AFF73"
)

// ErrRepairRequired reports that Apple opened an account-repair session during
// two-factor verification. The user must finish repair in a browser.
var ErrRepairRequired = errors.New("iCloud account requires repair; sign in at https://icloud.com/ to finish setting up your account")

// sessionData is the reusable authentication material returned by Apple. It is
// deliberately kept separate from passwords and verification codes.
type sessionData struct {
	AppleID        string      `json:"apple_id"`
	ClientID       string      `json:"client_id"`
	SessionToken   string      `json:"session_token"`
	Scnt           string      `json:"scnt"`
	SessionID      string      `json:"session_id"`
	AuthAttributes string      `json:"auth_attributes"`
	AccountCountry string      `json:"account_country"`
	TrustToken     string      `json:"trust_token"`
	Cookies        cookieStore `json:"cookies"`
}

type dsInfo struct {
	HsaVersion int    `json:"hsaVersion"`
	Dsid       string `json:"dsid"`
	Country    string `json:"countryCode"`
	AppleID    string `json:"appleId"`
	FullName   string `json:"fullName"`
}

type webService struct {
	URL       string `json:"url"`
	UploadURL string `json:"uploadUrl"`
	Status    string `json:"status"`
}

// validateData is the account discovery document. photos.go consumes its
// service URLs through ServiceURL and its account identity through Account.
type validateData struct {
	DsInfo               *dsInfo                `json:"dsInfo"`
	Webservices          map[string]*webService `json:"webservices"`
	HsaTrustedBrowser    bool                   `json:"hsaTrustedBrowser"`
	HsaChallengeRequired bool                   `json:"hsaChallengeRequired"`
	TermsUpdateNeeded    bool                   `json:"termsUpdateNeeded"`
}

type pendingLogin struct {
	appleID string
}

type authState struct {
	client  *Client
	mu      sync.Mutex
	loginMu sync.Mutex

	session sessionData
	data    *validateData
	pending *pendingLogin

	setupEndpoint string
	authEndpoint  string
	homeEndpoint  string
	sessionDir    string
	sessionPath   string
	cookiesPath   string
}

func newAuthState(c *Client) *authState {
	setup := "https://setup.icloud.com/setup/ws/1"
	home := "https://www.icloud.com"
	if c.cfg.China {
		setup = "https://setup.icloud.com.cn/setup/ws/1"
		home = "https://www.icloud.com.cn"
	}
	if c.cfg.SetupEndpoint != "" {
		setup = strings.TrimRight(c.cfg.SetupEndpoint, "/")
	}
	authEndpoint := "https://idmsa.apple.com/appleauth/auth"
	if c.cfg.AuthEndpoint != "" {
		authEndpoint = strings.TrimRight(c.cfg.AuthEndpoint, "/")
	}
	if c.cfg.HomeEndpoint != "" {
		home = strings.TrimRight(c.cfg.HomeEndpoint, "/")
	}
	dir := filepath.Join(c.cfg.DataDir, "session")
	a := &authState{
		client:        c,
		setupEndpoint: setup,
		authEndpoint:  authEndpoint,
		homeEndpoint:  home,
		sessionDir:    dir,
		sessionPath:   filepath.Join(dir, "session.json"),
		cookiesPath:   filepath.Join(dir, "cookies.json"),
	}
	c.http.Jar = newSourceCookieJar()
	transport := c.http.Transport
	c.http.Transport = &authTransport{base: transport, auth: a}
	a.load()
	return a
}

// Pending reports whether a password sign-in is waiting for a verification
// code. A client with a pending login must survive between two saves.
func (a *authState) Pending() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.pending != nil
}

// ServiceURL returns a discovered web-service URL.
func (a *authState) ServiceURL(name string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.serviceURL(name)
}

func (a *authState) serviceURL(name string) string {
	if a.data == nil || a.data.Webservices[name] == nil {
		return ""
	}
	return a.data.Webservices[name].URL
}

// serviceEndpoint returns the private photos CloudKit database endpoint.
func (a *authState) serviceEndpoint(context.Context) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	root := a.serviceURL("ckdatabasews")
	if root == "" {
		return "", errors.New("iCloud Photos database service is unavailable")
	}
	return strings.TrimRight(root, "/") + "/database/1/com.apple.photos.cloud/production/private", nil
}

// serviceParams returns the account-scoped CloudKit query parameters. The
// photos backend adds remapEnums and getCurrentSyncToken when constructing a
// query.
func (a *authState) serviceParams() (url.Values, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.data == nil || a.data.DsInfo == nil || a.data.DsInfo.Dsid == "" {
		return nil, errors.New("iCloud account discovery is unavailable")
	}
	return url.Values{"clientId": {authClientID}, "dsid": {a.data.DsInfo.Dsid}}, nil
}

// photoZone returns the private photos zone. Its zero values intentionally let
// cloudKitBackend apply the PrimarySync and REGULAR_CUSTOM_ZONE defaults.
func (a *authState) photoZone() (name, kind, owner string, ok bool) {
	return "", "", "", true
}

// Account returns stable account identity fields from discovery.
func (a *authState) Account() (dsid, country, fullName string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.data == nil || a.data.DsInfo == nil {
		return "", "", ""
	}
	return a.data.DsInfo.Dsid, a.data.DsInfo.Country, a.data.DsInfo.FullName
}

func (a *authState) ensure(ctx context.Context, password, code string) error {
	a.loginMu.Lock()
	defer a.loginMu.Unlock()

	a.mu.Lock()
	pending := a.pending
	hasToken := a.session.SessionToken != ""
	a.mu.Unlock()

	if pending != nil {
		if strings.TrimSpace(code) == "" {
			return ErrTwoFactorRequired
		}
		return a.submitCode(ctx, strings.TrimSpace(code))
	}

	if hasToken {
		ready, err := a.validate(ctx)
		if err == nil && ready {
			return nil
		}
		// A stale cached session must not prevent a fresh password login.
		a.clear()
	}
	if password == "" {
		return ErrPasswordRequired
	}
	return a.signIn(ctx, password)
}

func (a *authState) signIn(ctx context.Context, password string) error {
	a.clear()
	a.mu.Lock()
	a.session.AppleID = strings.TrimSpace(a.client.cfg.AppleID)
	appleID := a.session.AppleID
	trustToken := a.session.TrustToken
	a.mu.Unlock()
	if appleID == "" {
		return errors.New("Apple ID is empty")
	}

	a.mu.Lock()
	state := a.session.ClientID
	a.mu.Unlock()
	if state == "" {
		state = newClientID()
		a.mu.Lock()
		if a.session.ClientID == "" {
			a.session.ClientID = state
		}
		state = a.session.ClientID
		a.mu.Unlock()
	}
	query := url.Values{
		"frame_id":      {state},
		"skVersion":     {"7"},
		"iframeid":      {state},
		"client_id":     {authClientID},
		"response_type": {"code"},
		"redirect_uri":  {a.homeEndpoint},
		"response_mode": {"web_message"},
		"state":         {state},
		"authVersion":   {"latest"},
	}
	if _, err := a.doAuth(ctx, http.MethodGet, a.authEndpoint+"/authorize/signin", query, nil, nil); err != nil {
		return fmt.Errorf("iCloud sign-in authorization failed: %w", err)
	}

	username, public, secret, err := startSRP(appleID, password)
	if err != nil {
		return fmt.Errorf("iCloud SRP initialization failed: %w", err)
	}
	initBody := map[string]any{
		"accountName": username,
		"a":           base64.StdEncoding.EncodeToString(public),
		"protocols":   []string{"s2k", "s2k_fo"},
	}
	var init srpInitResponse
	if _, err := a.doAuth(ctx, http.MethodPost, a.authEndpoint+"/signin/init", nil, initBody, &init); err != nil {
		return fmt.Errorf("iCloud SRP initiation failed: %w", err)
	}
	salt, err := base64.StdEncoding.DecodeString(init.Salt)
	if err != nil || len(salt) == 0 {
		return errors.New("iCloud SRP initiation returned an invalid salt")
	}
	serverPublic, err := base64.StdEncoding.DecodeString(init.B)
	if err != nil || len(serverPublic) == 0 {
		return errors.New("iCloud SRP initiation returned an invalid server public value")
	}
	if init.Iteration <= 0 || len(init.C) == 0 {
		return errors.New("iCloud SRP initiation returned incomplete parameters")
	}
	m1, m2, err := completeSRP(username, password, secret, public, salt, serverPublic, init.Iteration, init.Protocol)
	if err != nil {
		return fmt.Errorf("iCloud SRP proof failed: %w", err)
	}
	completeBody := map[string]any{
		"accountName": username,
		"c":           json.RawMessage(init.C),
		"m1":          base64.StdEncoding.EncodeToString(m1),
		"m2":          base64.StdEncoding.EncodeToString(m2),
		"rememberMe":  true,
		"trustTokens": []string{},
	}
	if trustToken != "" {
		completeBody["trustTokens"] = []string{trustToken}
	}
	if _, err := a.doAuth(ctx, http.MethodPost, a.authEndpoint+"/signin/complete", url.Values{"isRememberMeEnabled": {"true"}}, completeBody, nil, http.StatusOK, http.StatusNoContent, http.StatusConflict); err != nil {
		return fmt.Errorf("iCloud sign-in failed: %w", err)
	}

	a.mu.Lock()
	token := a.session.SessionToken
	a.mu.Unlock()
	if token == "" {
		return errors.New("iCloud sign-in returned no session token")
	}
	return a.loginWithToken(ctx)
}

type srpInitResponse struct {
	Salt      string          `json:"salt"`
	B         string          `json:"b"`
	C         json.RawMessage `json:"c"`
	Iteration int             `json:"iteration"`
	Protocol  string          `json:"protocol"`
}

// loginWithToken exchanges the IDMS session for account discovery. It is used
// after password sign-in, after 2FA verification, and on saved-session recovery.
func (a *authState) loginWithToken(ctx context.Context) error {
	a.mu.Lock()
	session := a.session
	a.mu.Unlock()
	body := map[string]any{
		"accountCountryCode": session.AccountCountry,
		"dsWebAuthToken":     session.SessionToken,
		"extended_login":     true,
		"trustToken":         session.TrustToken,
	}
	var data validateData
	if err := a.client.doTextJSON(ctx, http.MethodPost, a.setupEndpoint+"/accountLogin", body, &data); err != nil {
		return fmt.Errorf("iCloud account login failed: %w", err)
	}
	required := requires2FA(&data)
	if requires2SA(&data) {
		return errors.New("accounts with legacy two-step authentication are not supported")
	}
	if data.TermsUpdateNeeded {
		return errors.New("iCloud account requires updated terms acceptance")
	}

	a.mu.Lock()
	a.data = &data
	if required {
		a.pending = &pendingLogin{appleID: session.AppleID}
	} else {
		a.pending = nil
	}
	a.mu.Unlock()
	if required {
		// Apple normally sends the prompt during sign-in. Retrying is harmless
		// and mirrors pyicloud's request_2fa_code; a delivery failure must not
		// hide an already delivered challenge.
		_ = a.client.doJSON(ctx, http.MethodPost, a.authEndpoint+"/verify/trusteddevice", map[string]any{}, nil)
		return ErrTwoFactorRequired
	}
	if err := a.trust(ctx); err != nil {
		// As in the Python bridge, trust is an optimization, not a login
		// failure: the session cookie is still usable.
		a.mu.Lock()
		if a.data != nil {
			a.data.HsaTrustedBrowser = false
		}
		a.mu.Unlock()
	}
	a.mu.Lock()
	stillRequired := requires2FA(a.data)
	a.mu.Unlock()
	if stillRequired {
		return errors.New("iCloud still requires two-factor authentication after trusting the session")
	}
	return a.persist()
}

func (a *authState) submitCode(ctx context.Context, code string) error {
	body := map[string]any{"securityCode": map[string]string{"code": code}}
	response, err := a.doAuth(ctx, http.MethodPost, a.authEndpoint+"/verify/trusteddevice/securitycode", nil, body, nil, http.StatusNoContent, http.StatusConflict, http.StatusPreconditionFailed)
	if err != nil {
		return fmt.Errorf("2FA verification failed: %w", err)
	}
	if response.status == http.StatusPreconditionFailed {
		if response.header.Get("X-Apple-Repair-Session-Token") != "" {
			return ErrRepairRequired
		}
		return fmt.Errorf("2FA verification failed: %s", response.statusText)
	}
	if response.status == http.StatusConflict {
		var result struct {
			SecurityCode struct {
				Valid bool `json:"valid"`
			} `json:"securityCode"`
		}
		if err := json.Unmarshal(response.body, &result); err != nil || !result.SecurityCode.Valid {
			return fmt.Errorf("2FA verification failed: %w", response.error(http.MethodPost, a.authEndpoint+"/verify/trusteddevice/securitycode"))
		}
	}
	if err := a.loginWithToken(ctx); err != nil {
		// Keep the pending login alive so the user can retry a rejected code.
		a.mu.Lock()
		a.pending = &pendingLogin{appleID: strings.TrimSpace(a.client.cfg.AppleID)}
		a.mu.Unlock()
		return err
	}
	a.mu.Lock()
	a.pending = nil
	a.mu.Unlock()
	return a.persist()
}

// validate checks cached authentication without asking for a password.
func (a *authState) validate(ctx context.Context) (bool, error) {
	var data validateData
	if err := a.client.doTextJSON(ctx, http.MethodPost, a.setupEndpoint+"/validate", map[string]any{}, &data); err != nil {
		return false, err
	}
	a.mu.Lock()
	a.data = &data
	required := requires2FA(&data)
	if required {
		a.pending = &pendingLogin{appleID: strings.TrimSpace(a.client.cfg.AppleID)}
	} else {
		a.pending = nil
	}
	a.mu.Unlock()
	if requires2SA(&data) {
		return false, errors.New("accounts with legacy two-step authentication are not supported")
	}
	if data.TermsUpdateNeeded {
		return false, errors.New("iCloud account requires updated terms acceptance")
	}
	if required {
		return false, ErrTwoFactorRequired
	}
	if !data.HsaTrustedBrowser {
		_ = a.trust(ctx)
	}
	return true, a.persist()
}

func (a *authState) trust(ctx context.Context) error {
	a.mu.Lock()
	trusted := a.data != nil && a.data.HsaTrustedBrowser
	a.mu.Unlock()
	if trusted {
		return nil
	}
	if err := a.client.doJSON(ctx, http.MethodGet, a.authEndpoint+"/2sv/trust", nil, nil); err != nil {
		return err
	}
	var data validateData
	if err := a.client.doTextJSON(ctx, http.MethodPost, a.setupEndpoint+"/validate", map[string]any{}, &data); err != nil {
		return err
	}
	a.mu.Lock()
	a.data = &data
	a.mu.Unlock()
	return nil
}

func requires2FA(data *validateData) bool {
	return data != nil && data.DsInfo != nil && data.DsInfo.HsaVersion == 2 && data.HsaChallengeRequired
}

func requires2SA(data *validateData) bool {
	return data != nil && data.DsInfo != nil && data.DsInfo.HsaVersion == 1 && data.HsaChallengeRequired
}

func (a *authState) requires2FA() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return requires2FA(a.data)
}

func (a *authState) requires2SA() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return requires2SA(a.data)
}

func (a *authState) clear() {
	a.mu.Lock()
	defer a.mu.Unlock()
	// A trust token is not an authenticated session: retain it (and the OAuth
	// client identity) so password re-authentication can still avoid a fresh
	// challenge on devices Apple already trusts.
	trustToken, clientID := a.session.TrustToken, a.session.ClientID
	a.session = sessionData{
		AppleID:    strings.TrimSpace(a.client.cfg.AppleID),
		ClientID:   clientID,
		TrustToken: trustToken,
	}
	a.data = nil
	a.pending = nil
	if jar, ok := a.client.http.Jar.(*sourceCookieJar); ok {
		jar.reset()
	}
}

func (a *authState) load() {
	_ = os.MkdirAll(a.sessionDir, 0o700)
	_ = os.Chmod(a.sessionDir, 0o700)
	nativeSession := false
	if b, err := os.ReadFile(a.sessionPath); err == nil {
		var saved sessionData
		if json.Unmarshal(b, &saved) == nil && saved.AppleID == strings.TrimSpace(a.client.cfg.AppleID) {
			a.session = saved
			nativeSession = saved.SessionToken != ""
		}
	}
	if b, err := os.ReadFile(a.cookiesPath); err == nil {
		var cookies cookieStore
		if json.Unmarshal(b, &cookies) == nil {
			a.session.Cookies = cookies
		}
	}
	migrated := false
	if !nativeSession {
		migrated = a.loadPyicloud()
	}
	if a.session.ClientID == "" {
		a.session.ClientID = newClientID()
	}
	a.restoreCookieStore()
	if migrated {
		_ = a.persist()
	}
}

func (a *authState) persist() error {
	if err := os.MkdirAll(a.sessionDir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(a.sessionDir, 0o700); err != nil {
		return err
	}
	a.mu.Lock()
	session := a.session
	session.Cookies = a.allCookiesLocked()
	a.mu.Unlock()
	if err := writePrivateJSON(a.sessionPath, session); err != nil {
		return fmt.Errorf("save iCloud session: %w", err)
	}
	if err := writePrivateJSON(a.cookiesPath, session.Cookies); err != nil {
		return fmt.Errorf("save iCloud cookies: %w", err)
	}
	return nil
}

func (a *authState) allCookies() cookieStore {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.allCookiesLocked()
}

func (a *authState) allCookiesLocked() cookieStore {
	if jar, ok := a.client.http.Jar.(*sourceCookieJar); ok {
		return jar.snapshot()
	}
	return nil
}

func newClientID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("auth-%d", time.Now().UnixNano())
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("auth-%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func writePrivateJSON(path string, value any) error {
	b, err := json.Marshal(value)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".session-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if err = f.Chmod(0o600); err == nil {
		_, err = f.Write(b)
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func mustParseURL(raw string) *url.URL {
	u, _ := url.Parse(raw)
	return u
}

// authTransport supplies the browser/OAuth headers required by IDMS and
// captures refreshed session metadata from every response.
type authTransport struct {
	base http.RoundTripper
	auth *authState
}

func (t *authTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.Header.Set("Accept", "application/json")
	clone.Header.Set("Origin", t.auth.homeEndpoint)
	clone.Header.Set("Referer", t.auth.homeEndpoint+"/")
	clone.Header.Set("User-Agent", authUA)

	authOrigin := sameOrigin(req.URL, mustParseURL(t.auth.authEndpoint))
	t.auth.mu.Lock()
	if t.auth.session.ClientID == "" {
		t.auth.session.ClientID = newClientID()
	}
	state := t.auth.session.ClientID
	scnt, sessionID := t.auth.session.Scnt, t.auth.session.SessionID
	authAttributes := t.auth.session.AuthAttributes
	t.auth.mu.Unlock()

	if authOrigin {
		clone.Header.Set("Referer", t.auth.authEndpoint)
		clone.Header.Set("X-Apple-OAuth-Client-Id", authClientID)
		clone.Header.Set("X-Apple-OAuth-Client-Type", "firstPartyAuth")
		clone.Header.Set("X-Apple-OAuth-Redirect-URI", t.auth.homeEndpoint)
		clone.Header.Set("X-Apple-OAuth-Require-Grant-Code", "true")
		clone.Header.Set("X-Apple-OAuth-Response-Mode", "web_message")
		clone.Header.Set("X-Apple-OAuth-Response-Type", "code")
		clone.Header.Set("X-Apple-OAuth-State", state)
		clone.Header.Set("X-Apple-Widget-Key", authClientID)
		clone.Header.Set("X-Apple-Frame-Id", state)
		clone.Header.Set("X-Apple-FD-Client-Info", authFDInfo)
		if authAttributes != "" {
			clone.Header.Set("X-Apple-Auth-Attributes", authAttributes)
		}
	}
	if sameOrigin(req.URL, mustParseURL(t.auth.setupEndpoint)) || authOrigin {
		if scnt != "" {
			clone.Header.Set("scnt", scnt)
		}
		if sessionID != "" {
			clone.Header.Set("X-Apple-ID-Session-Id", sessionID)
		}
	}
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	res, err := base.RoundTrip(clone)
	if err == nil {
		t.auth.captureHeaders(res.Header)
	}
	return res, err
}

func (a *authState) captureHeaders(h http.Header) {
	a.mu.Lock()
	defer a.mu.Unlock()
	set := func(dst *string, name string) {
		if v := h.Get(name); v != "" {
			*dst = v
		}
	}
	set(&a.session.AccountCountry, "X-Apple-ID-Account-Country")
	set(&a.session.SessionID, "X-Apple-ID-Session-Id")
	set(&a.session.AuthAttributes, "X-Apple-Auth-Attributes")
	set(&a.session.SessionToken, "X-Apple-Session-Token")
	set(&a.session.TrustToken, "X-Apple-TwoSV-Trust-Token")
	set(&a.session.Scnt, "scnt")
}

func sameOrigin(a, b *url.URL) bool {
	return a != nil && b != nil && strings.EqualFold(a.Scheme, b.Scheme) && strings.EqualFold(a.Host, b.Host)
}

type authResponse struct {
	status     int
	statusText string
	header     http.Header
	body       []byte
}

type authHTTPError struct {
	method string
	url    string
	status string
	body   string
}

func (e *authHTTPError) Error() string {
	return fmt.Sprintf("iCloud %s %s: %s: %s", e.method, e.url, e.status, e.body)
}

func (r authResponse) error(method, rawURL string) error {
	return &authHTTPError{method: method, url: rawURL, status: r.statusText, body: strings.TrimSpace(string(r.body))}
}

func (a *authState) doAuth(ctx context.Context, method, rawURL string, query url.Values, body, out any, accepted ...int) (authResponse, error) {
	var response authResponse
	var rd io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return response, err
		}
		rd = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, rd)
	if err != nil {
		return response, err
	}
	if len(query) != 0 {
		req.URL.RawQuery = query.Encode()
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := a.client.http.Do(req)
	if err != nil {
		return response, err
	}
	defer res.Body.Close()
	response.status = res.StatusCode
	response.statusText = res.Status
	response.header = res.Header.Clone()
	response.body, err = io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return response, err
	}
	ok := res.StatusCode >= 200 && res.StatusCode < 300
	for _, status := range accepted {
		if res.StatusCode == status {
			ok = true
			break
		}
	}
	if !ok {
		return response, response.error(method, rawURL)
	}
	if out != nil && len(bytes.TrimSpace(response.body)) != 0 {
		if err := json.Unmarshal(response.body, out); err != nil {
			return response, err
		}
	}
	return response, nil
}

var srpGroupN = func() *big.Int {
	n, ok := new(big.Int).SetString(srpModulusHex, 16)
	if !ok {
		panic("invalid SRP modulus")
	}
	return n
}()

func startSRP(username, password string) (string, []byte, *big.Int, error) {
	secretBytes := make([]byte, 256)
	if _, err := rand.Read(secretBytes); err != nil {
		return "", nil, nil, err
	}
	secretBytes[0] |= 0x80
	secret := new(big.Int).SetBytes(secretBytes)
	public := new(big.Int).Exp(big.NewInt(2), secret, srpGroupN)
	return username, public.Bytes(), secret, nil
}

func completeSRP(username, password string, secret *big.Int, public, salt, serverPublic []byte, iterations int, protocol string) ([]byte, []byte, error) {
	passwordHash := sha256.Sum256([]byte(password))
	var passwordMaterial []byte
	switch protocol {
	case "s2k":
		passwordMaterial = passwordHash[:]
	case "s2k_fo":
		passwordMaterial = []byte(hexEncode(passwordHash[:]))
	default:
		return nil, nil, fmt.Errorf("unsupported SRP protocol %q", protocol)
	}
	derived := pbkdf2.Key(passwordMaterial, salt, iterations, 32, sha256.New)

	innerHash := sha256.New()
	_, _ = innerHash.Write([]byte(":"))
	_, _ = innerHash.Write(derived)
	inner := innerHash.Sum(nil)
	xHash := sha256.New()
	_, _ = xHash.Write(salt)
	_, _ = xHash.Write(inner)
	x := new(big.Int).SetBytes(xHash.Sum(nil))

	n := srpGroupN
	g := big.NewInt(2)
	server := new(big.Int).SetBytes(serverPublic)
	if server.Sign() == 0 || new(big.Int).Mod(server, n).Sign() == 0 {
		return nil, nil, errors.New("invalid SRP server public value")
	}
	paddedN := padBig(n, 256)
	paddedG := padBig(g, 256)
	k := new(big.Int).SetBytes(srpHash(paddedN, paddedG))
	paddedPublic := padBig(new(big.Int).SetBytes(public), 256)
	paddedServer := padBig(server, 256)
	u := new(big.Int).SetBytes(srpHash(paddedPublic, paddedServer))
	if u.Sign() == 0 {
		return nil, nil, errors.New("invalid SRP scrambling parameter")
	}
	v := new(big.Int).Exp(g, x, n)
	base := new(big.Int).Sub(server, new(big.Int).Mul(k, v))
	base.Mod(base, n)
	exponent := new(big.Int).Add(secret, new(big.Int).Mul(u, x))
	shared := new(big.Int).Exp(base, exponent, n)
	keyHash := sha256.Sum256(shared.Bytes())
	key := keyHash[:]

	hN := sha256.Sum256(paddedN)
	hG := sha256.Sum256(paddedG)
	hashNXorG := make([]byte, sha256.Size)
	for i := range hashNXorG {
		hashNXorG[i] = hN[i] ^ hG[i]
	}
	usernameHash := sha256.Sum256([]byte(username))
	proof := srpHash(hashNXorG, usernameHash[:], salt, paddedPublic, paddedServer, key)
	serverProof := srpHash(paddedPublic, proof, key)
	return proof, serverProof, nil
}

func srpHash(parts ...[]byte) []byte {
	h := sha256.New()
	for _, part := range parts {
		_, _ = h.Write(part)
	}
	return h.Sum(nil)
}

func padBig(n *big.Int, size int) []byte {
	raw := n.Bytes()
	if len(raw) >= size {
		return raw
	}
	padded := make([]byte, size)
	copy(padded[size-len(raw):], raw)
	return padded
}

func hexEncode(src []byte) string {
	const digits = "0123456789abcdef"
	dst := make([]byte, len(src)*2)
	for i, b := range src {
		dst[i*2] = digits[b>>4]
		dst[i*2+1] = digits[b&0x0f]
	}
	return string(dst)
}

// cookieStore keeps cookies under the endpoint host that set them. A cookie's
// Domain and Path remain unchanged inside each group.
type cookieStore map[string][]*http.Cookie

func (s *cookieStore) UnmarshalJSON(data []byte) error {
	data = bytes.TrimSpace(data)
	if len(data) == 0 || bytes.Equal(data, []byte("null")) {
		*s = nil
		return nil
	}
	var grouped map[string][]*http.Cookie
	if err := json.Unmarshal(data, &grouped); err == nil {
		*s = grouped
		return nil
	}
	var flat []*http.Cookie
	if err := json.Unmarshal(data, &flat); err != nil {
		return err
	}
	grouped = make(map[string][]*http.Cookie)
	for _, cookie := range flat {
		if cookie != nil {
			grouped[cookie.Domain] = append(grouped[cookie.Domain], cookie)
		}
	}
	*s = grouped
	return nil
}

// sourceCookieJar retains cookie attributes that net/http/cookiejar's Cookies
// method intentionally omits, so persistence never turns host-only or
// path-scoped cookies into cross-host cookies.
type sourceCookieJar struct {
	mu      sync.Mutex
	jar     *cookiejar.Jar
	cookies map[string]map[string]*http.Cookie
}

func newSourceCookieJar() *sourceCookieJar {
	jar, _ := cookiejar.New(nil)
	return &sourceCookieJar{jar: jar, cookies: make(map[string]map[string]*http.Cookie)}
}

func (j *sourceCookieJar) SetCookies(u *url.URL, cookies []*http.Cookie) {
	if u == nil {
		return
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	host := strings.ToLower(u.Host)
	group := j.cookies[host]
	if group == nil {
		group = make(map[string]*http.Cookie)
		j.cookies[host] = group
	}
	for _, cookie := range cookies {
		if cookie == nil {
			continue
		}
		clone := *cookie
		if clone.Path == "" {
			clone.Path = defaultCookiePath(u.Path)
		}
		if clone.MaxAge > 0 {
			clone.Expires = time.Now().Add(time.Duration(clone.MaxAge) * time.Second)
			clone.MaxAge = 0
		}
		key := storedCookieKey(&clone)
		actual := clone
		if actual.Domain == "" {
			actual.Domain = u.Hostname()
		}
		if clone.MaxAge < 0 || (!clone.Expires.IsZero() && !clone.Expires.After(time.Now())) {
			delete(group, key)
			j.jar.SetCookies(u, []*http.Cookie{&actual})
			continue
		}
		copy := clone
		group[key] = &copy
		j.jar.SetCookies(u, []*http.Cookie{&actual})
	}
}

func (j *sourceCookieJar) Cookies(u *url.URL) []*http.Cookie {
	if u == nil {
		return nil
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.jar.Cookies(u)
}

func (j *sourceCookieJar) restore(host string, u *url.URL, cookies []*http.Cookie) {
	j.mu.Lock()
	defer j.mu.Unlock()
	host = strings.ToLower(host)
	group := j.cookies[host]
	if group == nil {
		group = make(map[string]*http.Cookie)
		j.cookies[host] = group
	}
	for _, cookie := range cookies {
		if cookie == nil {
			continue
		}
		clone := *cookie
		if clone.Path == "" {
			clone.Path = defaultCookiePath(u.Path)
		}
		key := storedCookieKey(&clone)
		if clone.MaxAge < 0 || (!clone.Expires.IsZero() && !clone.Expires.After(time.Now())) {
			delete(group, key)
			continue
		}
		copy := clone
		group[key] = &copy
		actual := clone
		if actual.Domain == "" {
			actual.Domain = u.Hostname()
		}
		j.jar.SetCookies(u, []*http.Cookie{&actual})
	}
}

func (j *sourceCookieJar) reset() {
	j.mu.Lock()
	defer j.mu.Unlock()
	jar, _ := cookiejar.New(nil)
	j.jar = jar
	j.cookies = make(map[string]map[string]*http.Cookie)
}

func (j *sourceCookieJar) snapshot() cookieStore {
	j.mu.Lock()
	defer j.mu.Unlock()
	now := time.Now()
	result := make(cookieStore, len(j.cookies))
	for host, group := range j.cookies {
		for _, cookie := range group {
			if !cookie.Expires.IsZero() && !cookie.Expires.After(now) {
				continue
			}
			clone := *cookie
			result[host] = append(result[host], &clone)
		}
		sort.Slice(result[host], func(i, k int) bool {
			a, b := result[host][i], result[host][k]
			if a.Name != b.Name {
				return a.Name < b.Name
			}
			if a.Domain != b.Domain {
				return a.Domain < b.Domain
			}
			return a.Path < b.Path
		})
		if len(result[host]) == 0 {
			delete(result, host)
		}
	}
	return result
}

func storedCookieKey(cookie *http.Cookie) string {
	return cookie.Domain + "\x00" + cookie.Path + "\x00" + cookie.Name
}

func defaultCookiePath(requestPath string) string {
	if requestPath == "" || requestPath[0] != '/' {
		return "/"
	}
	lastSlash := strings.LastIndex(requestPath, "/")
	if lastSlash <= 0 {
		return "/"
	}
	return requestPath[:lastSlash]
}
