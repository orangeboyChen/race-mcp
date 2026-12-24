package mcpoauth

import (
	"crypto/rand"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"time"

	"golang.org/x/oauth2"
	"gorm.io/gorm/clause"
)

// Keep the verifier scoped to this login even if another tab starts one.
const loginCookiePrefix = "__Host-mcp-login-"

var challengePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)

func (s *server) authorize(w http.ResponseWriter, r *http.Request) {
	if len(r.URL.RawQuery) > 16<<10 {
		http.Error(w, "authorization request too large", http.StatusRequestURITooLong)
		return
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	id := q.Get("client_id")
	if err != nil || !s.validParams(q) || q.Get("response_type") != "code" || q.Get("redirect_uri") == "" || callbackFor(id) != q.Get("redirect_uri") ||
		q.Get("code_challenge_method") != "S256" || !challengePattern.MatchString(q.Get("code_challenge")) || len(q.Get("state")) > 4096 {
		http.Error(w, "invalid authorization request", 400)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'; base-uri 'none'")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		io.WriteString(w, `<!doctype html><html lang="en"><title>Race MCP</title>
<meta name="viewport" content="width=device-width, initial-scale=1">
<h1>Allow ChatGPT to query race information?</h1>
<p>ChatGPT will be able to search races, read race details and query observed registration changes.</p>
<form method="post"><button>Continue to sign in</button></form>
<p>Close this page to cancel.</p></html>`)
		return
	}
	if r.Header.Get("Origin") != s.origin {
		http.Error(w, "invalid origin", 403)
		return
	}
	doc, ok := s.clientMetadata(r.Context(), id)
	if !ok {
		http.Error(w, "invalid ChatGPT client metadata", 400)
		return
	}
	provider := s.discoverProvider(r.Context())
	if provider == nil {
		http.Error(w, "identity provider unavailable", 503)
		return
	}
	state, verifier := rand.Text(), oauth2.GenerateVerifier()
	pending := Grant{Hash: digest(state), Kind: "login", Binding: s.binding, ClientID: id, ClientState: q.Get("state"),
		BrowserHash: digest(verifier), Challenge: q.Get("code_challenge"), Refresh: slices.Contains(doc.Grants, "refresh_token"),
		ExpiresAt: time.Now().Add(10 * time.Minute)}
	db := s.db.WithContext(r.Context())
	if db.Where("expires_at <= ?", time.Now()).Delete(&Grant{}).Error != nil || db.Create(&pending).Error != nil {
		http.Error(w, "login unavailable", 503)
		return
	}
	http.SetCookie(w, loginCookie(pending.Hash, verifier, 600))
	http.Redirect(w, r, provider.oauth.AuthCodeURL(state, oauth2.S256ChallengeOption(verifier), oauth2.SetAuthURLParam("nonce", pending.Hash)), http.StatusSeeOther)
}

func loginCookie(stateHash, value string, maxAge int) *http.Cookie {
	return &http.Cookie{Name: loginCookiePrefix + stateHash, Value: value, MaxAge: maxAge, Secure: true, HttpOnly: true, Path: "/", SameSite: http.SameSiteLaxMode}
}

func (s *server) callback(w http.ResponseWriter, r *http.Request) {
	q, parseErr := url.ParseQuery(r.URL.RawQuery)
	stateHash := digest(q.Get("state"))
	cookie, err := r.Cookie(loginCookiePrefix + stateHash)
	if err != nil || parseErr != nil || len(q["state"]) != 1 || len(q["code"]) != 1 || q.Get("state") == "" || q.Get("code") == "" || q.Has("error") {
		http.Error(w, "invalid login", 400)
		return
	}
	// Consume the browser-bound login once, before contacting the provider.
	var pending Grant
	db := s.db.WithContext(r.Context())
	result := db.Clauses(clause.Returning{}).Where("hash = ? AND kind = 'login' AND binding = ? AND browser_hash = ? AND expires_at > ?",
		stateHash, s.binding, digest(cookie.Value), time.Now()).Delete(&pending)
	if result.Error != nil || result.RowsAffected != 1 {
		http.Error(w, "invalid login", 400)
		return
	}
	http.SetCookie(w, loginCookie(stateHash, "", -1))
	if !s.owner(r.Context(), q.Get("code"), cookie.Value, stateHash) {
		http.Error(w, "not authorized", 403)
		return
	}
	code := rand.Text()
	grant := Grant{
		Hash: digest(code), Binding: s.binding, Kind: "code", ClientID: pending.ClientID,
		Challenge: pending.Challenge, Refresh: pending.Refresh, ExpiresAt: time.Now().Add(time.Minute),
	}
	if db.Create(&grant).Error != nil {
		http.Error(w, "authorization unavailable", 503)
		return
	}
	params := url.Values{"code": {code}}
	if pending.ClientState != "" {
		params.Set("state", pending.ClientState)
	}
	http.Redirect(w, r, callbackFor(pending.ClientID)+"?"+params.Encode(), http.StatusFound)
}
