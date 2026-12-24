package mcpoauth

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"golang.org/x/oauth2"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Grant stores only digests of opaque credentials. Each login and authorization
// code is consumed once. An active grant represents one refresh token family.
type Grant struct {
	Hash                                string `gorm:"primaryKey"`
	Kind, Binding, ClientID             string
	ExpiresAt                           time.Time `gorm:"index"`
	BrowserHash, ClientState, Challenge string
	Refresh                             bool
	RefreshHash                         string
	AccessHash                          string `gorm:"index"`
	AccessUntil                         time.Time
}

func (Grant) TableName() string { return "race_mcp_grants" }

func digest(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

var verifierPattern = regexp.MustCompile(`^[A-Za-z0-9._~-]{43,128}$`)
var errGrant = errors.New("invalid grant")

func (s *server) token(w http.ResponseWriter, r *http.Request) {
	fail := func(code string) { writeJSON(w, 400, map[string]string{"error": code}) }
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if media != "application/x-www-form-urlencoded" || r.URL.RawQuery != "" || r.ParseForm() != nil || !s.validParams(r.PostForm) {
		fail("invalid_request")
		return
	}
	q := r.PostForm
	id := q.Get("client_id")
	if callbackFor(id) == "" || r.Header.Get("Authorization") != "" || q.Has("client_secret") || q.Has("client_assertion") {
		fail("invalid_client")
		return
	}
	if q.Get("grant_type") != "authorization_code" && q.Get("grant_type") != "refresh_token" {
		fail("unsupported_grant_type")
		return
	}
	var tokens map[string]any
	err := s.db.WithContext(r.Context()).Transaction(func(tx *gorm.DB) error {
		var err error
		tokens, err = s.exchange(tx, q)
		return err
	})
	switch {
	case errors.Is(err, errGrant), errors.Is(err, gorm.ErrRecordNotFound), err == nil && tokens == nil:
		fail("invalid_grant")
	case err != nil:
		writeJSON(w, 503, map[string]string{"error": "temporarily_unavailable"})
	default:
		writeJSON(w, 200, tokens)
	}
}

func (s *server) exchange(tx *gorm.DB, q url.Values) (map[string]any, error) {
	id := q.Get("client_id")
	valid := tx.Where("binding = ? AND client_id = ? AND expires_at > ?", s.binding, id, time.Now())
	var grant Grant
	var family string
	if q.Get("grant_type") == "authorization_code" {
		verifier := q.Get("code_verifier")
		if q.Get("redirect_uri") != callbackFor(id) || !verifierPattern.MatchString(verifier) {
			return nil, errGrant
		}
		result := valid.Clauses(clause.Returning{}).Where("kind = 'code' AND hash = ? AND challenge = ?", digest(q.Get("code")), oauth2.S256ChallengeFromVerifier(verifier)).Delete(&grant)
		if result.Error != nil {
			return nil, result.Error
		}
		if result.RowsAffected != 1 {
			return nil, errGrant
		}
		family = rand.Text()
		grant.Hash = digest(family)
		grant.Kind = "active"
		grant.Challenge = ""
		grant.ExpiresAt = time.Now().Add(30 * 24 * time.Hour)
	} else {
		token := q.Get("refresh_token")
		var ok bool
		family, _, ok = strings.Cut(token, ".")
		if !ok {
			return nil, errGrant
		}
		err := valid.Clauses(clause.Locking{Strength: "UPDATE"}).Where("kind = 'active' AND hash = ? AND refresh = TRUE", digest(family)).Take(&grant).Error
		if err != nil {
			return nil, err
		}
		// The first random component identifies a secret family. Reuse of an
		// earlier generation revokes the family, including its current access token.
		if grant.RefreshHash != digest(token) {
			return nil, tx.Delete(&grant).Error
		}
	}
	lifetime := min(time.Hour, time.Until(grant.ExpiresAt))
	access := rand.Text()
	grant.AccessHash = digest(access)
	grant.AccessUntil = time.Now().Add(lifetime)
	result := map[string]any{"access_token": access, "token_type": "Bearer", "expires_in": int(lifetime.Seconds())}
	if grant.Refresh {
		token := family + "." + rand.Text()
		grant.RefreshHash = digest(token)
		result["refresh_token"] = token
	}
	if q.Get("grant_type") == "authorization_code" {
		return result, tx.Create(&grant).Error
	}
	return result, tx.Model(&grant).Select("access_hash", "access_until", "refresh_hash").Updates(&grant).Error
}
