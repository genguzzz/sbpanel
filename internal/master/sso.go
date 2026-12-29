package master

// Single sign-on (OpenID Connect), optional and off until an admin sets it up under Settings →
// Account & security. The panel is a client of any standard provider (Pocket ID, Authelia,
// Keycloak, …). It never creates admins: a signed-in admin links their own identity first, and
// only a linked identity (issuer + subject) can sign in. Names and e-mail addresses are not used
// for matching. Password, TOTP and passkeys keep working, so a provider that is down or
// misconfigured never locks anyone out.
//
// The provider checks who signs in, so SSO skips the panel's TOTP, like a passkey does.
// What a sign-in needs between its two halves (state, nonce, PKCE verifier) travels in an
// encrypted, short-lived cookie; the server keeps nothing for sign-ins that are never finished.

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

const (
	ssoCookie       = "sbm_sso"
	ssoCallbackPath = "/api/auth/sso/callback"
	ssoFlowTTL      = 10 * time.Minute
	ssoProviderTTL  = time.Hour
	ssoNameMax      = 32
	ssoLoginUser    = "sso" // audit name before the admin is known
)

// ---------- configuration ----------

type ssoConfig struct {
	Enabled  bool   `json:"enabled"`
	Issuer   string `json:"issuer"`
	ClientID string `json:"client_id"`
	Name     string `json:"name"` // on the sign-in button
	secret   string
}

func (m *Master) ssoConfig() (ssoConfig, error) {
	c := ssoConfig{
		Enabled:  settingOr(m.db, "sso_enabled", "") == "1",
		Issuer:   settingOr(m.db, "sso_issuer", ""),
		ClientID: settingOr(m.db, "sso_client_id", ""),
		Name:     settingOr(m.db, "sso_name", ""),
	}
	secret, err := m.box.open(settingOr(m.db, "sso_secret_enc", ""), "sso_secret")
	c.secret = string(secret)
	return c, err
}

// ssoReady returns the configuration when SSO is on and usable.
func (m *Master) ssoReady() (ssoConfig, bool) {
	c, err := m.ssoConfig()
	return c, err == nil && c.Enabled && c.Issuer != "" && c.ClientID != ""
}

// checkIssuer accepts https URLs, and http only on this machine: tokens and the client secret
// must not cross a network in the clear.
func checkIssuer(s string) error {
	u, err := url.Parse(s)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("The issuer must be a URL such as https://id.example.com")
	}
	ip := net.ParseIP(u.Hostname())
	if u.Scheme == "https" || u.Scheme == "http" && (u.Hostname() == "localhost" || ip != nil && ip.IsLoopback()) {
		return nil
	}
	return errors.New("The issuer must use https")
}

// ssoProviders caches the provider's discovery document and keys.
type ssoProviders struct {
	mu     sync.Mutex
	issuer string
	p      *oidc.Provider
	exp    time.Time
}

func (s *ssoProviders) get(issuer string) (*oidc.Provider, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.p != nil && s.issuer == issuer && time.Now().Before(s.exp) {
		return s.p, nil
	}
	// the provider keeps this context for fetching keys later, so it must not be a request's
	p, err := oidc.NewProvider(oidc.ClientContext(context.Background(), ssoClient), issuer)
	if err != nil {
		return nil, err
	}
	s.issuer, s.p, s.exp = issuer, p, time.Now().Add(ssoProviderTTL)
	return p, nil
}

var ssoClient = guardedClient(10 * time.Second)

func (c ssoConfig) oauth(p *oidc.Provider, redirect string) *oauth2.Config {
	return &oauth2.Config{ClientID: c.ClientID, ClientSecret: c.secret, Endpoint: p.Endpoint(), RedirectURL: redirect,
		Scopes: []string{oidc.ScopeOpenID, "profile", "email"}}
}

func ssoRedirectURL(r *http.Request) string {
	return requestScheme(r) + "://" + r.Host + ssoCallbackPath
}

// ---------- account endpoints (session only) ----------

type ssoIdentity struct {
	Name       string `json:"name"`
	CreatedAt  int64  `json:"created_at"`
	LastUsedAt int64  `json:"last_used_at"`
}

func (m *Master) apiSSO(w http.ResponseWriter, r *http.Request) {
	c, err := m.ssoConfig()
	out := map[string]any{"enabled": c.Enabled, "issuer": c.Issuer, "client_id": c.ClientID, "name": c.Name,
		"secret_set": err == nil && c.secret != "", "redirect_url": ssoRedirectURL(r), "identity": nil}
	var id ssoIdentity
	if m.db.QueryRow(`SELECT name, created_at, last_used_at FROM sso_identities WHERE admin=? AND issuer=?`, actor(r), c.Issuer).
		Scan(&id.Name, &id.CreatedAt, &id.LastUsedAt) == nil {
		out["identity"] = id
	}
	writeJSON(w, 200, out)
}

func (m *Master) apiSaveSSO(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ssoConfig
		ClientSecret *string `json:"client_secret"` // absent = keep
	}
	if err := readJSON(r, &req); err != nil {
		writeErr(w, 400, "bad request")
		return
	}
	req.Issuer, req.ClientID = strings.TrimSpace(req.Issuer), strings.TrimSpace(req.ClientID)
	req.Name = truncate(strings.TrimSpace(req.Name), ssoNameMax)
	old, _ := m.ssoConfig()
	if req.Issuer != "" {
		if err := checkIssuer(req.Issuer); err != nil {
			writeErr(w, 400, err.Error())
			return
		}
	}
	if req.Enabled {
		if req.Issuer == "" || req.ClientID == "" {
			writeErr(w, 400, "Enter the issuer and the client ID to turn on single sign-on")
			return
		}
		m.sso.mu.Lock()
		m.sso.p = nil // look again: the owner may have just fixed the provider
		m.sso.mu.Unlock()
		if _, err := m.sso.get(req.Issuer); err != nil {
			writeJSON(w, 400, map[string]string{"error": T(langOf(w), "Can't read the provider's configuration: %s", truncate(err.Error(), 300))})
			return
		}
	}
	secret := old.secret
	if req.ClientSecret != nil {
		secret = strings.TrimSpace(*req.ClientSecret)
	} else if req.Issuer != old.Issuer {
		secret = "" // the stored secret belongs to the old provider and is not sent to another
	}
	enabled := ""
	if req.Enabled {
		enabled = "1"
	}
	for k, v := range map[string]string{"sso_issuer": req.Issuer, "sso_client_id": req.ClientID, "sso_name": req.Name,
		"sso_secret_enc": m.box.seal([]byte(secret), "sso_secret"), "sso_enabled": enabled} {
		if errf(w, setSetting(m.db, k, v)) {
			return
		}
	}
	state := "off"
	if req.Enabled {
		state = "on"
	}
	m.audit(r, "admin.sso_config", state, req.Issuer)
	m.apiSSO(w, r)
}

// SetupSSO switches single sign-on on from the command line (sbmaster sso). With a subject it also
// links that identity to admin, so nobody has to sign in the old way first. An empty issuer
// switches it off and leaves the rest as it is.
func (m *Master) SetupSSO(issuer, clientID, secret, name, admin, subject string) error {
	if issuer == "" {
		return setSetting(m.db, "sso_enabled", "")
	}
	if err := checkIssuer(issuer); err != nil {
		return err
	}
	if clientID == "" {
		return errors.New("a client ID is needed")
	}
	if _, err := m.sso.get(issuer); err != nil {
		return err
	}
	if subject != "" {
		if _, ok := m.credGen(admin); !ok {
			return errors.New("no admin named " + admin)
		}
		if err := m.linkSSO(admin, issuer, subject, subject); err != nil {
			return err
		}
	}
	for k, v := range map[string]string{"sso_issuer": issuer, "sso_client_id": clientID, "sso_name": truncate(name, ssoNameMax),
		"sso_secret_enc": m.box.seal([]byte(secret), "sso_secret"), "sso_enabled": "1"} {
		if err := setSetting(m.db, k, v); err != nil {
			return err
		}
	}
	_, err := m.db.Exec(`INSERT INTO audit_log(ts, admin, action, target, detail) VALUES(?,?,?,?,?)`, now(), "system", "admin.sso_config", "on", issuer)
	return err
}

func (m *Master) apiSSOLink(w http.ResponseWriter, r *http.Request) {
	gen, ok := m.credGen(actor(r))
	if !ok {
		writeErr(w, 403, "forbidden")
		return
	}
	m.beginSSO(w, r, ssoFlow{Admin: actor(r), Gen: gen})
}

func (m *Master) apiSSOUnlink(w http.ResponseWriter, r *http.Request) {
	res, err := m.db.Exec(`DELETE FROM sso_identities WHERE admin=?`, actor(r))
	if errf(w, err) {
		return
	}
	if n, _ := res.RowsAffected(); n > 0 {
		m.renewOwnSession(w, r)
		m.audit(r, "admin.sso_unlink", actor(r), "")
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}

// ---------- sign-in (public) ----------

// ssoFlow is what the browser carries, encrypted, from begin to the callback.
type ssoFlow struct {
	State    string `json:"s"`
	Nonce    string `json:"n"`
	Verifier string `json:"v"`
	Issuer   string `json:"i"`
	Redirect string `json:"r"`
	Exp      int64  `json:"e"`
	Admin    string `json:"a,omitempty"` // set: link the identity to this admin instead of signing in
	Gen      string `json:"g,omitempty"` // their credentials when they asked for it
}

func randToken() string {
	b := make([]byte, 32)
	rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// setSSOCookie is Lax, unlike the session cookie: the provider's redirect back is cross-site.
func setSSOCookie(w http.ResponseWriter, r *http.Request, v string, age int) {
	http.SetCookie(w, &http.Cookie{Name: ssoCookie, Value: v, Path: ssoCallbackPath, MaxAge: age, HttpOnly: true,
		SameSite: http.SameSiteLaxMode, Secure: requestScheme(r) == "https"})
}

// apiSSOInfo tells the sign-in page whether to offer SSO, and nothing more.
func (m *Master) apiSSOInfo(w http.ResponseWriter, r *http.Request) {
	c, ok := m.ssoReady()
	if !ok {
		c.Name = ""
	}
	writeJSON(w, 200, map[string]any{"enabled": ok, "name": c.Name})
}

func (m *Master) apiSSOBegin(w http.ResponseWriter, r *http.Request) { m.beginSSO(w, r, ssoFlow{}) }

func (m *Master) beginSSO(w http.ResponseWriter, r *http.Request, f ssoFlow) {
	c, ok := m.ssoReady()
	if !ok {
		writeErr(w, 404, "Single sign-on is not enabled")
		return
	}
	p, err := m.sso.get(c.Issuer)
	if err != nil {
		m.log.Printf("sso: %v", err)
		writeErr(w, 502, "The sign-in service can't be reached; use another way to sign in")
		return
	}
	f.State, f.Nonce, f.Verifier = randToken(), randToken(), oauth2.GenerateVerifier()
	f.Issuer, f.Redirect, f.Exp = c.Issuer, ssoRedirectURL(r), time.Now().Add(ssoFlowTTL).Unix()
	raw, _ := json.Marshal(f)
	setSSOCookie(w, r, m.box.seal(raw, "sso_flow"), int(ssoFlowTTL.Seconds()))
	writeJSON(w, 200, map[string]string{"url": c.oauth(p, f.Redirect).AuthCodeURL(f.State, oidc.Nonce(f.Nonce), oauth2.S256ChallengeOption(f.Verifier))})
}

func (m *Master) ssoFlowOf(r *http.Request) (ssoFlow, bool) {
	var f ssoFlow
	ck, err := r.Cookie(ssoCookie)
	if err != nil {
		return f, false
	}
	raw, err := m.box.open(ck.Value, "sso_flow")
	if err != nil || json.Unmarshal(raw, &f) != nil {
		return f, false
	}
	return f, f.State != "" && time.Now().Unix() < f.Exp && hmac.Equal([]byte(f.State), []byte(r.URL.Query().Get("state")))
}

// apiSSOCallback is where the provider sends the browser back. It always answers with a redirect
// into the panel; `sso` in the address says what happened.
func (m *Master) apiSSOCallback(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	f, ok := m.ssoFlowOf(r)
	setSSOCookie(w, r, "", -1)
	back := func(result string) {
		page := "/#/overview?sso="
		if f.Admin != "" {
			page = "/#/settings?s=account&sso="
		}
		if result == "ok" && f.Admin == "" {
			page, result = "/", ""
		}
		http.Redirect(w, r, page+result, http.StatusSeeOther)
	}
	if !ok {
		f = ssoFlow{}
		back("expired")
		return
	}
	ip := clientIP(r)
	limitKey := ssoLoginUser + "@" + limiterIP(ip)
	if m.logins.blocked(ip, limitKey) > 0 {
		back("blocked")
		return
	}
	c, ready := m.ssoReady()
	if !ready || c.Issuer != f.Issuer {
		back("off")
		return
	}
	q := r.URL.Query()
	if q.Get("error") != "" { // cancelled or refused there
		back("denied")
		return
	}
	sub, name, err := m.ssoExchange(r.Context(), c, f, q)
	if err != nil {
		m.log.Printf("sso: %v", err)
		m.logins.fail(ip, limitKey)
		m.db.Exec(`INSERT INTO audit_log(ts, admin, action, target, ip) VALUES(?,?,?,?,?)`, now(), ssoLoginUser, "login.failed", "sso", ip)
		back("failed")
		return
	}

	var owner string
	err = m.db.QueryRow(`SELECT admin FROM sso_identities WHERE issuer=? AND subject=?`, c.Issuer, sub).Scan(&owner)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		back("failed")
		return
	}
	if f.Admin != "" {
		// the session cookie is Strict and doesn't come along here; the sealed cookie stands for it, as
		// long as the admin's credentials are what they were when they asked
		if gen, ok := m.credGen(f.Admin); !ok || !hmac.Equal([]byte(gen), []byte(f.Gen)) {
			back("expired")
			return
		}
		if owner != "" && owner != f.Admin {
			back("taken")
			return
		}
		if err := m.linkSSO(f.Admin, c.Issuer, sub, name); err != nil {
			back("failed")
			return
		}
		m.setSession(w, r, f.Admin) // their other sessions end (credGen)
		m.audit(withActor(r, f.Admin), "admin.sso_link", f.Admin, name)
		back("linked")
		return
	}
	if owner == "" {
		m.logins.fail(ip, limitKey)
		m.db.Exec(`INSERT INTO audit_log(ts, admin, action, target, ip) VALUES(?,?,?,?,?)`, now(), ssoLoginUser, "login.failed", "sso: "+name, ip)
		back("unlinked")
		return
	}
	m.db.Exec(`UPDATE sso_identities SET last_used_at=?, name=? WHERE issuer=? AND subject=?`, now(), name, c.Issuer, sub)
	m.signIn(w, r, owner, "login.sso")
	back("ok")
}

// ssoExchange redeems the code and verifies the ID token (signature, issuer, audience, expiry,
// nonce). It returns the subject and a name to show for it.
func (m *Master) ssoExchange(ctx context.Context, c ssoConfig, f ssoFlow, q url.Values) (sub, name string, err error) {
	if iss := q.Get("iss"); iss != "" && iss != c.Issuer {
		return "", "", errors.New("answer from another issuer")
	}
	p, err := m.sso.get(c.Issuer)
	if err != nil {
		return "", "", err
	}
	ctx, cancel := context.WithTimeout(oidc.ClientContext(ctx, ssoClient), 15*time.Second)
	defer cancel()
	tok, err := c.oauth(p, f.Redirect).Exchange(ctx, q.Get("code"), oauth2.VerifierOption(f.Verifier))
	if err != nil {
		var re *oauth2.RetrieveError
		if errors.As(err, &re) { // its text repeats the provider's whole answer
			return "", "", errors.New("the provider refused the code: " + truncate(re.ErrorCode+" "+re.ErrorDescription, 200))
		}
		return "", "", err
	}
	raw, _ := tok.Extra("id_token").(string)
	id, err := p.Verifier(&oidc.Config{ClientID: c.ClientID}).Verify(ctx, raw)
	if err != nil {
		return "", "", err
	}
	if id.Subject == "" || !hmac.Equal([]byte(id.Nonce), []byte(f.Nonce)) {
		return "", "", errors.New("the ID token doesn't belong to this sign-in")
	}
	var claims struct {
		Username string `json:"preferred_username"`
		Name     string `json:"name"`
		Email    string `json:"email"`
	}
	id.Claims(&claims) // only for display
	for _, v := range []string{claims.Username, claims.Email, claims.Name, id.Subject} {
		if v = strings.TrimSpace(v); v != "" {
			return id.Subject, truncate(v, 64), nil
		}
	}
	return id.Subject, id.Subject, nil
}

// linkSSO makes the identity the admin's only one.
func (m *Master) linkSSO(admin, issuer, sub, name string) error {
	tx, err := m.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM sso_identities WHERE admin=?`, admin); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO sso_identities(issuer, subject, admin, name, created_at) VALUES(?,?,?,?,?)`, issuer, sub, admin, name, now()); err != nil {
		return err
	}
	return tx.Commit()
}
