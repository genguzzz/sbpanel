package master

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// fakeIDP is a small OpenID Connect provider: authorize() plays the owner at its sign-in page.
type fakeIDP struct {
	*httptest.Server
	key    *rsa.PrivateKey
	sub    string
	claims map[string]any // overrides
	nonce  string
	chal   string
	basic  string // Authorization seen at the token endpoint
}

func newFakeIDP(t *testing.T) *fakeIDP {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	p := &fakeIDP{key: key, sub: "subject-1"}
	b64 := base64.RawURLEncoding.EncodeToString
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"issuer": p.URL, "authorization_endpoint": p.URL + "/authorize", "token_endpoint": p.URL + "/token",
			"jwks_uri": p.URL + "/jwks", "id_token_signing_alg_values_supported": []string{"RS256"}})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"keys": []any{map[string]any{"kty": "RSA", "kid": "k", "alg": "RS256", "use": "sig",
			"n": b64(key.N.Bytes()), "e": b64(big.NewInt(int64(key.E)).Bytes())}}})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		p.basic = r.Header.Get("Authorization")
		sum := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
		w.Header().Set("Content-Type", "application/json")
		if r.Form.Get("code") != "good" || b64(sum[:]) != p.chal {
			w.WriteHeader(400)
			w.Write([]byte(`{"error":"invalid_grant"}`))
			return
		}
		c := map[string]any{"iss": p.URL, "aud": "panel", "sub": p.sub, "nonce": p.nonce, "preferred_username": "owner",
			"iat": time.Now().Unix(), "exp": time.Now().Add(time.Minute).Unix()}
		for k, v := range p.claims {
			c[k] = v
		}
		body, _ := json.Marshal(c)
		in := b64([]byte(`{"alg":"RS256","kid":"k"}`)) + "." + b64(body)
		h := sha256.Sum256([]byte(in))
		sig, _ := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, h[:])
		json.NewEncoder(w).Encode(map[string]any{"access_token": "a", "token_type": "Bearer", "id_token": in + "." + b64(sig)})
	})
	p.Server = httptest.NewServer(mux)
	t.Cleanup(p.Close)
	return p
}

// authorize reads the address the panel sent the browser to and returns the callback's query.
func (p *fakeIDP) authorize(t *testing.T, raw string) url.Values {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil || !strings.HasPrefix(raw, p.URL+"/authorize?") {
		t.Fatalf("authorize url %q", raw)
	}
	q := u.Query()
	if q.Get("redirect_uri") != "https://"+passkeyTestHost+ssoCallbackPath || q.Get("code_challenge_method") != "S256" || q.Get("client_id") != "panel" {
		t.Fatalf("authorize query %v", q)
	}
	p.nonce, p.chal = q.Get("nonce"), q.Get("code_challenge")
	return url.Values{"state": {q.Get("state")}, "code": {"good"}, "iss": {p.URL}}
}

func ssoSetup(t *testing.T) (*Master, http.Handler, *fakeIDP) {
	t.Helper()
	m := newTestMaster(t)
	h, p := m.routes(), newFakeIDP(t)
	w := call(h, "PUT", "/api/me/sso", map[string]any{"enabled": true, "issuer": p.URL, "client_id": "panel", "client_secret": "s3cret", "name": "Home"}, passkeyOpt, adminSession(m, "admin"))
	if w.Code != 200 {
		t.Fatalf("save: %d %s", w.Code, w.Body)
	}
	return m, h, p
}

func beginFlow(t *testing.T, h http.Handler, path string, opts ...reqOpt) (string, *http.Cookie) {
	t.Helper()
	w := call(h, "POST", path, nil, append([]reqOpt{passkeyOpt}, opts...)...)
	var b struct{ URL string }
	json.Unmarshal(w.Body.Bytes(), &b)
	ck := cookieNamed(w, ssoCookie)
	if w.Code != 200 || b.URL == "" || ck == nil {
		t.Fatalf("%s: %d %s", path, w.Code, w.Body)
	}
	if ck.SameSite != http.SameSiteLaxMode || !ck.HttpOnly || !ck.Secure {
		t.Fatalf("flow cookie %+v", ck)
	}
	return b.URL, ck
}

func cookieNamed(w *httptest.ResponseRecorder, name string) *http.Cookie {
	for _, c := range w.Result().Cookies() {
		if c.Name == name {
			return c
		}
	}
	return nil
}

// finish returns where the callback sent the browser and the session it was given, if any.
func finishFlow(h http.Handler, q url.Values, ck *http.Cookie) (string, *http.Cookie) {
	opts := []reqOpt{passkeyOpt, hdr("Sec-Fetch-Site", "cross-site")}
	if ck != nil {
		opts = append(opts, func(r *http.Request) { r.AddCookie(&http.Cookie{Name: ck.Name, Value: ck.Value}) })
	}
	w := call(h, "GET", ssoCallbackPath+"?"+q.Encode(), nil, opts...)
	return w.Header().Get("Location"), cookieNamed(w, sessionCookie)
}

func linkAdmin(t *testing.T, m *Master, h http.Handler, p *fakeIDP) {
	t.Helper()
	u, ck := beginFlow(t, h, "/api/me/sso/link", adminSession(m, "admin"))
	loc, sess := finishFlow(h, p.authorize(t, u), ck)
	if loc != "/#/settings?s=account&sso=linked" || sess == nil {
		t.Fatalf("link: %q %v", loc, sess)
	}
}

func TestSSOOffByDefault(t *testing.T) {
	m := newTestMaster(t)
	h := m.routes()
	if w := call(h, "GET", "/api/auth/sso", nil); w.Code != 200 || !strings.Contains(w.Body.String(), `"enabled":false`) {
		t.Fatalf("info: %d %s", w.Code, w.Body)
	}
	if w := call(h, "POST", "/api/auth/sso/begin", nil); w.Code != 404 {
		t.Fatalf("begin: %d", w.Code)
	}
	if w := call(h, "POST", "/api/me/sso/link", nil, adminSession(m, "admin")); w.Code != 404 {
		t.Fatalf("link: %d", w.Code)
	}
	if loc, sess := finishFlow(h, url.Values{"state": {"x"}, "code": {"good"}}, nil); loc != "/#/overview?sso=expired" || sess != nil {
		t.Fatalf("callback: %q %v", loc, sess)
	}
	// configured but not switched on is still off
	if w := call(h, "PUT", "/api/me/sso", map[string]any{"enabled": false, "issuer": "https://id.example.com", "client_id": "panel"}, adminSession(m, "admin")); w.Code != 200 {
		t.Fatalf("save: %d %s", w.Code, w.Body)
	}
	if w := call(h, "POST", "/api/auth/sso/begin", nil); w.Code != 404 {
		t.Fatalf("begin when configured but off: %d", w.Code)
	}
}

func TestSSOSignIn(t *testing.T) {
	m, h, p := ssoSetup(t)

	// an identity nobody linked gets nothing, even with the admin's name
	p.claims = map[string]any{"preferred_username": "admin"}
	u, ck := beginFlow(t, h, "/api/auth/sso/begin")
	if loc, sess := finishFlow(h, p.authorize(t, u), ck); loc != "/#/overview?sso=unlinked" || sess != nil {
		t.Fatalf("unlinked: %q %v", loc, sess)
	}
	p.claims = nil

	before := m.newSession("admin")
	linkAdmin(t, m, h, p)
	if w := call(h, "GET", "/api/auth/me", nil, func(r *http.Request) { r.AddCookie(&http.Cookie{Name: sessionCookie, Value: before}) }); w.Code != 401 {
		t.Fatalf("a session from before the link still works: %d", w.Code)
	}

	u, ck = beginFlow(t, h, "/api/auth/sso/begin")
	loc, sess := finishFlow(h, p.authorize(t, u), ck)
	if loc != "/" || sess == nil || sess.SameSite != http.SameSiteStrictMode {
		t.Fatalf("sign-in: %q %+v", loc, sess)
	}
	if w := call(h, "GET", "/api/auth/me", nil, func(r *http.Request) { r.AddCookie(sess) }); w.Code != 200 || !strings.Contains(w.Body.String(), `"username":"admin"`) {
		t.Fatalf("me: %d %s", w.Code, w.Body)
	}
	if want := "Basic " + base64.StdEncoding.EncodeToString([]byte("panel:s3cret")); p.basic != want {
		t.Fatalf("client auth %q", p.basic)
	}

	// another subject at the same provider
	p.sub = "subject-2"
	u, ck = beginFlow(t, h, "/api/auth/sso/begin")
	if loc, sess := finishFlow(h, p.authorize(t, u), ck); loc != "/#/overview?sso=unlinked" || sess != nil {
		t.Fatalf("other subject: %q %v", loc, sess)
	}
	p.sub = "subject-1"

	// unlinking ends SSO sessions and sign-in
	if w := call(h, "DELETE", "/api/me/sso/link", nil, func(r *http.Request) { r.AddCookie(sess) }); w.Code != 200 {
		t.Fatalf("unlink: %d", w.Code)
	}
	if w := call(h, "GET", "/api/auth/me", nil, func(r *http.Request) { r.AddCookie(sess) }); w.Code != 401 {
		t.Fatalf("session after unlink: %d", w.Code)
	}
}

func TestSSORejects(t *testing.T) {
	m, h, p := ssoSetup(t)
	linkAdmin(t, m, h, p)
	start := func() (url.Values, *http.Cookie) {
		m.logins = loginLimiter{}
		p.claims = nil
		u, ck := beginFlow(t, h, "/api/auth/sso/begin")
		return p.authorize(t, u), ck
	}
	check := func(name, want string, q url.Values, ck *http.Cookie) {
		t.Helper()
		if loc, sess := finishFlow(h, q, ck); loc != "/#/overview?sso="+want || sess != nil {
			t.Errorf("%s: %q %v", name, loc, sess)
		}
	}
	q, ck := start()
	check("no cookie", "expired", q, nil)
	q, _ = start()
	_, other := start()
	check("cookie of another flow", "expired", q, other)
	q, ck = start()
	q.Set("iss", "https://evil.example")
	check("wrong iss", "failed", q, ck)
	q, ck = start()
	q.Set("code", "bad")
	check("bad code", "failed", q, ck)
	q, ck = start()
	q.Set("error", "access_denied")
	check("denied", "denied", q, ck)
	for name, claims := range map[string]map[string]any{
		"nonce": {"nonce": "x"}, "audience": {"aud": "someone-else"}, "issuer": {"iss": "https://evil.example"}, "expired": {"exp": time.Now().Add(-time.Hour).Unix()}, "no subject": {"sub": ""},
	} {
		q, ck = start()
		p.claims = claims
		check(name, "failed", q, ck)
	}
	// switched off while someone is at the provider
	q, ck = start()
	setSetting(m.db, "sso_enabled", "")
	check("switched off", "off", q, ck)
}

func TestSSOLinkNeedsUnchangedCredentials(t *testing.T) {
	m, h, p := ssoSetup(t)
	u, ck := beginFlow(t, h, "/api/me/sso/link", adminSession(m, "admin"))
	q := p.authorize(t, u)
	if err := m.ResetAdmin("admin", "another-password"); err != nil {
		t.Fatal(err)
	}
	if loc, sess := finishFlow(h, q, ck); loc != "/#/settings?s=account&sso=expired" || sess != nil {
		t.Fatalf("link after a reset: %q %v", loc, sess)
	}
	linkAdmin(t, m, h, p)
	m.ResetAdmin("second", "second-password")
	u, ck = beginFlow(t, h, "/api/me/sso/link", adminSession(m, "second"))
	if loc, _ := finishFlow(h, p.authorize(t, u), ck); loc != "/#/settings?s=account&sso=taken" {
		t.Fatalf("identity of another admin: %q", loc)
	}
	m.ResetAdmin("admin", "another-password")
	var n int
	if m.db.QueryRow(`SELECT COUNT(*) FROM sso_identities`).Scan(&n); n != 0 {
		t.Fatal("reset-admin keeps the linked identity")
	}
}

func TestSetupSSOFromTheCommandLine(t *testing.T) {
	m, p := newTestMaster(t), newFakeIDP(t)
	h := m.routes()
	if m.SetupSSO(p.URL, "panel", "s3cret", "", "nobody", p.sub) == nil {
		t.Fatal("linked to an admin that doesn't exist")
	}
	if err := m.SetupSSO(p.URL, "panel", "s3cret", "Home", "admin", p.sub); err != nil {
		t.Fatal(err)
	}
	u, ck := beginFlow(t, h, "/api/auth/sso/begin")
	if loc, sess := finishFlow(h, p.authorize(t, u), ck); loc != "/" || sess == nil {
		t.Fatalf("sign-in: %q %v", loc, sess)
	}
	if err := m.SetupSSO("", "", "", "", "", ""); err != nil {
		t.Fatal(err)
	}
	if w := call(h, "POST", "/api/auth/sso/begin", nil); w.Code != 404 {
		t.Fatalf("still on: %d", w.Code)
	}
}

func TestSSOSettings(t *testing.T) {
	m, h, p := ssoSetup(t)
	w := call(h, "GET", "/api/me/sso", nil, passkeyOpt, adminSession(m, "admin"))
	if s := w.Body.String(); strings.Contains(s, "s3cret") || !strings.Contains(s, `"secret_set":true`) || !strings.Contains(s, "https://"+passkeyTestHost+ssoCallbackPath) {
		t.Fatalf("settings: %s", s)
	}
	if v, _ := getSetting(m.db, "sso_secret_enc"); v == "" || strings.Contains(v, "s3cret") {
		t.Fatalf("secret at rest %q", v)
	}
	save := func(body map[string]any) int {
		return call(h, "PUT", "/api/me/sso", body, adminSession(m, "admin")).Code
	}
	for _, iss := range []string{"http://id.example.com", "ftp://x", "id.example.com", "https://u:p@id.example.com", "https://id.example.com?x=1"} {
		if save(map[string]any{"enabled": false, "issuer": iss, "client_id": "panel"}) != 400 {
			t.Errorf("issuer %q accepted", iss)
		}
	}
	if save(map[string]any{"enabled": true, "issuer": p.URL + "/nowhere", "client_id": "panel"}) != 400 {
		t.Error("a provider that doesn't answer was accepted")
	}
	// the secret isn't handed to another provider
	if save(map[string]any{"enabled": false, "issuer": "https://other.example.com", "client_id": "panel"}) != 200 {
		t.Fatal("save")
	}
	if c, _ := m.ssoConfig(); c.secret != "" {
		t.Error("the old provider's secret was kept")
	}
	// API keys can't touch it, whatever their scope
	tok, _ := mkKey(t, m, h, map[string]any{"name": "all", "scopes": []string{ScopeAdmin}})
	if w := call(h, "PUT", "/api/me/sso", map[string]any{"enabled": false}, bearer(tok)); w.Code != 403 {
		t.Errorf("API key: %d", w.Code)
	}
}
