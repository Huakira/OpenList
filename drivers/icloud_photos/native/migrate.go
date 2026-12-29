package native

import (
	"bufio"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"
)

type pyicloudSession struct {
	ClientID       string `json:"client_id"`
	SessionToken   string `json:"session_token"`
	Scnt           string `json:"scnt"`
	SessionID      string `json:"session_id"`
	AccountCountry string `json:"account_country"`
	TrustToken     string `json:"trust_token"`
}

// loadPyicloud migrates the session layout used by the previous Python bridge
// into the native session/cookie store. It returns true when a session was found.
func (a *authState) loadPyicloud() bool {
	base := pyicloudFileBase(a.client.cfg.AppleID)
	sessionPath := filepath.Join(a.sessionDir, base+".session")
	cookiePath := filepath.Join(a.sessionDir, base+".cookiejar")
	data, err := os.ReadFile(sessionPath)
	if err != nil {
		return false
	}
	var saved pyicloudSession
	if json.Unmarshal(data, &saved) != nil || saved.SessionToken == "" {
		return false
	}
	a.session = sessionData{
		AppleID:        strings.TrimSpace(a.client.cfg.AppleID),
		ClientID:       saved.ClientID,
		SessionToken:   saved.SessionToken,
		Scnt:           saved.Scnt,
		SessionID:      saved.SessionID,
		AccountCountry: saved.AccountCountry,
		TrustToken:     saved.TrustToken,
	}
	if cookies, err := parseLWPCookies(cookiePath); err == nil {
		a.session.Cookies = cookies
	}
	if a.session.ClientID == "" {
		a.session.ClientID = newClientID()
	}
	a.restoreCookieStore()
	return true
}

func (a *authState) restoreCookieStore() {
	jar, _ := a.client.http.Jar.(*sourceCookieJar)
	if jar == nil {
		return
	}
	for host, cookies := range a.session.Cookies {
		for _, endpoint := range []string{a.setupEndpoint, a.authEndpoint, a.homeEndpoint} {
			u := mustParseURL(endpoint)
			if strings.EqualFold(u.Host, host) {
				jar.restore(host, u, cookies)
				break
			}
		}
	}
}

func pyicloudFileBase(appleID string) string {
	var b strings.Builder
	for _, r := range appleID {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func parseLWPCookies(path string) (cookieStore, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	store := make(cookieStore)
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		const prefix = "Set-Cookie3:"
		if !strings.HasPrefix(line, prefix) {
			continue
		}
		cookie, ok := parseLWPCookieLine(strings.TrimSpace(strings.TrimPrefix(line, prefix)))
		if !ok {
			continue
		}
		host := cookieHost(cookie.Domain)
		if host == "" {
			continue
		}
		store[host] = append(store[host], cookie)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return store, nil
}

func parseLWPCookieLine(line string) (*http.Cookie, bool) {
	parts := strings.Split(line, ";")
	if len(parts) == 0 {
		return nil, false
	}
	name, value, ok := strings.Cut(strings.TrimSpace(parts[0]), "=")
	if !ok || name == "" {
		return nil, false
	}
	cookie := &http.Cookie{Name: name, Value: unquoteCookieValue(strings.TrimSpace(value))}
	for _, attr := range parts[1:] {
		attr = strings.TrimSpace(attr)
		if attr == "" {
			continue
		}
		key, val, hasValue := strings.Cut(attr, "=")
		switch strings.ToLower(strings.TrimSpace(key)) {
		case "path":
			cookie.Path = strings.Trim(unquoteCookieValue(strings.TrimSpace(val)), "\"")
		case "domain":
			cookie.Domain = strings.Trim(unquoteCookieValue(strings.TrimSpace(val)), "\"")
		case "secure":
			cookie.Secure = true
		case "expires":
			if !hasValue {
				continue
			}
			if t, err := time.Parse("Mon, 02 Jan 2006 15:04:05 MST", strings.Trim(unquoteCookieValue(strings.TrimSpace(val)), "\"")); err == nil {
				cookie.Expires = t
			} else if t, err := time.Parse("2006-01-02 15:04:05Z", strings.Trim(unquoteCookieValue(strings.TrimSpace(val)), "\"")); err == nil {
				cookie.Expires = t
			}
		case "discard":
			cookie.Expires = time.Time{}
		}
	}
	if cookie.Path == "" {
		cookie.Path = "/"
	}
	return cookie, true
}

func unquoteCookieValue(value string) string {
	if len(value) >= 2 && value[0] == '"' && value[len(value)-1] == '"' {
		value = value[1 : len(value)-1]
		value = strings.ReplaceAll(value, `\"`, `"`)
		value = strings.ReplaceAll(value, `\\`, `\`)
	}
	// pyicloud's LWP writer preserves a quoted cookie string for some Apple
	// tokens. net/http rejects quote bytes in Cookie.Value, while Apple accepts
	// the same token without the surrounding quotes.
	if len(value) >= 2 && value[0] == '"' && value[len(value)-1] == '"' {
		value = value[1 : len(value)-1]
	}
	return value
}

func cookieHost(domain string) string {
	domain = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(domain)), ".")
	switch {
	case domain == "idmsa.apple.com" || strings.HasSuffix(domain, ".idmsa.apple.com"):
		return "idmsa.apple.com"
	case domain == "icloud.com" || strings.HasSuffix(domain, ".icloud.com"):
		return "www.icloud.com"
	case domain == "apple.com" || strings.HasSuffix(domain, ".apple.com"):
		return "idmsa.apple.com"
	default:
		return domain
	}
}
