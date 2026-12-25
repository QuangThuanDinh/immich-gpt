package app

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	jose "github.com/go-jose/go-jose/v4"
	"golang.org/x/oauth2"
	"gorm.io/gorm"
)

func TestCoreOIDCVerifiedCallbackPKCEAndSession(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: key}, (&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", "test-key"))
	if err != nil {
		t.Fatal(err)
	}
	var issuer, expectedVerifier, nonce string
	missingUsername, wrongUserInfo, wrongNonce := false, false, false
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			writeJSON(w, 200, map[string]any{"issuer": issuer, "authorization_endpoint": issuer + "/authorize", "token_endpoint": issuer + "/token", "jwks_uri": issuer + "/jwks", "userinfo_endpoint": issuer + "/userinfo", "id_token_signing_alg_values_supported": []string{"RS256"}})
		case "/jwks":
			writeJSON(w, 200, jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "test-key", Algorithm: "RS256", Use: "sig"}}})
		case "/token":
			if err := r.ParseForm(); err != nil {
				t.Error(err)
				fail(w, 400, "bad form")
				return
			}
			id, secret, ok := r.BasicAuth()
			if !ok || id != "client" || secret != "client-secret" || r.Form.Get("code_verifier") != expectedVerifier || r.Form.Get("redirect_uri") != "http://localhost/api/auth/oidc/callback" {
				t.Error("token exchange authentication or PKCE incorrect")
				fail(w, 401, "bad exchange")
				return
			}
			idNonce := nonce
			if wrongNonce {
				idNonce = "wrong"
			}
			claims := map[string]any{"iss": issuer, "sub": "subject", "aud": "client", "exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix(), "nonce": idNonce, "email": "User@Example.test"}
			if !missingUsername {
				claims["preferred_username"] = "provider-user"
			}
			signed, e := signer.Sign(jsonBytes(claims))
			if e != nil {
				t.Error(e)
				fail(w, 500, "signing failed")
				return
			}
			token, e := signed.CompactSerialize()
			if e != nil {
				t.Error(e)
				fail(w, 500, "signing failed")
				return
			}
			writeJSON(w, 200, map[string]any{"access_token": "access", "token_type": "Bearer", "id_token": token, "expires_in": 3600})
		case "/userinfo":
			subject := "subject"
			if wrongUserInfo {
				subject = "different"
			}
			if r.Header.Get("Authorization") != "Bearer access" {
				t.Error("missing UserInfo bearer token")
			}
			writeJSON(w, 200, map[string]any{"sub": subject, "preferred_username": "provider-user", "email": "User@Example.test"})
		default:
			fail(w, 404, "not found")
		}
	}))
	defer upstream.Close()
	issuer = upstream.URL
	s := &Server{DB: coreDB(t), Mux: http.NewServeMux(), HTTP: upstream.Client(), Config: Config{SecretKey: strings.Repeat("s", 64), OIDCIssuer: issuer, OIDCClientID: "client", OIDCClientSecret: "client-secret", OIDCRedirectURI: "http://localhost/api/auth/oidc/callback", OIDCTokenAuthMethod: "client_secret_basic", SessionCookieName: "session_id", SessionCookieSameSite: "strict"}}
	s.RegisterAuthRoutes()
	login := func() (*http.Cookie, string) {
		r := httptest.NewRequest("GET", "http://localhost/api/auth/oidc/login", nil)
		w := httptest.NewRecorder()
		s.Mux.ServeHTTP(w, r)
		if w.Code != 302 {
			t.Fatalf("login %d: %s", w.Code, w.Body.String())
		}
		var cookie *http.Cookie
		for _, c := range w.Result().Cookies() {
			if c.Name == "immich_oidc_login" {
				cookie = c
			}
		}
		if cookie == nil {
			t.Fatal("callback cookie missing")
		}
		state, e := s.readState(cookie.Value)
		if e != nil {
			t.Fatal(e)
		}
		expectedVerifier = state.Verifier
		nonce = state.Nonce
		location, e := url.Parse(w.Header().Get("Location"))
		if e != nil {
			t.Fatal(e)
		}
		if location.Query().Get("code_challenge_method") != "S256" || location.Query().Get("code_challenge") != oauth2.S256ChallengeFromVerifier(state.Verifier) || location.Query().Get("nonce") != nonce {
			t.Fatal("PKCE/nonce missing")
		}
		return cookie, state.State
	}
	callback := func(cookie *http.Cookie, state string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", "http://localhost/api/auth/oidc/callback?code=code&state="+url.QueryEscape(state), nil)
		r.AddCookie(cookie)
		w := httptest.NewRecorder()
		s.Mux.ServeHTTP(w, r)
		return w
	}
	cookie, state := login()
	w := callback(cookie, state)
	if w.Code != 303 || w.Header().Get("Location") != "/" {
		t.Fatalf("callback %d: %s", w.Code, w.Body.String())
	}
	var sessionCookie *http.Cookie
	for _, c := range w.Result().Cookies() {
		if c.Name == "session_id" && c.MaxAge > 0 {
			sessionCookie = c
		}
	}
	if sessionCookie == nil || !sessionCookie.HttpOnly || sessionCookie.SameSite != http.SameSiteStrictMode {
		t.Fatal("session cookie missing or unsafe")
	}
	r := httptest.NewRequest("GET", "http://localhost/api/auth/me", nil)
	r.AddCookie(sessionCookie)
	w = httptest.NewRecorder()
	s.Mux.ServeHTTP(w, r)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"username":"provider-user"`) || !strings.Contains(w.Body.String(), `"role":"admin"`) || strings.Contains(w.Body.String(), "hashed_password") {
		t.Fatalf("me %d: %s", w.Code, w.Body.String())
	}
	missingUsername = true
	cookie, state = login()
	w = callback(cookie, state)
	if w.Code != 303 {
		t.Fatalf("userinfo %d: %s", w.Code, w.Body.String())
	}
	wrongUserInfo = true
	cookie, state = login()
	w = callback(cookie, state)
	if w.Code != 401 {
		t.Fatalf("mismatched UserInfo accepted: %d", w.Code)
	}
	missingUsername = false
	wrongNonce = true
	cookie, state = login()
	w = callback(cookie, state)
	if w.Code != 401 {
		t.Fatalf("mismatched nonce accepted: %d", w.Code)
	}
	wrongNonce = false
	cookie, state = login()
	cookie.Value += "tampered"
	w = callback(cookie, state)
	if w.Code != 401 {
		t.Fatalf("tampered cookie accepted: %d", w.Code)
	}
}

func coreDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := OpenDB(Config{DatabaseURL: "sqlite:///:memory:"})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := raw.Close(); err != nil {
			t.Error(err)
		}
	})
	return db
}
func projectTestDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(".test-core-" + newID())
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Error(err)
		}
	})
	return dir
}
func TestCoreSettingsIsolationAndErrors(t *testing.T) {
	db := coreDB(t)
	s := &Server{DB: db}
	if err := s.SetSetting("a", "immich_api_key", "one"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetSetting("b", "immich_api_key", "two"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetSetting("a", "immich_api_key", "updated"); err != nil {
		t.Fatal(err)
	}
	for user, want := range map[string]string{"a": "updated", "b": "two", "missing": ""} {
		got, err := s.GetSetting(user, "immich_api_key")
		if err != nil || got != want {
			t.Fatalf("%s: %q %v", user, got, err)
		}
	}
	var count int64
	if err := db.Model(&AppSetting{}).Count(&count).Error; err != nil || count != 2 {
		t.Fatalf("rows %d: %v", count, err)
	}
	sqlDB, _ := db.DB()
	if err := sqlDB.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetSetting("a", "x"); err == nil {
		t.Fatal("closed database incorrectly looks like a missing setting")
	}
}
func TestCoreSecretCompatibility(t *testing.T) {
	s := &Server{Config: Config{SecretKey: strings.Repeat("a", 64)}}
	value, err := s.EncryptSecret("upstream-credential")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(value, "enc:v1:") {
		t.Fatal(value)
	}
	got, err := s.DecryptSecret(value)
	if err != nil || got != "upstream-credential" {
		t.Fatalf("%s: %v", got, err)
	}
	repeated, err := s.EncryptSecret(value)
	if err != nil || repeated != value {
		t.Fatal("double encryption")
	}
	s.Config.SecretKey = strings.Repeat("b", 64)
	if _, err = s.DecryptSecret(value); err == nil {
		t.Fatal("wrong key accepted")
	}
	if got, err = s.DecryptSecret("old-plaintext"); err != nil || got != "old-plaintext" {
		t.Fatal("legacy plaintext not preserved")
	}
	if _, err = s.DecryptSecret("enc:v1:broken"); err == nil {
		t.Fatal("corrupt token accepted")
	}
}
func TestCorePersistedSecretAndConfigValidation(t *testing.T) {
	dir := projectTestDir(t)
	path := filepath.Join(dir, "app.db")
	t.Setenv("DATABASE_URL", "sqlite:///"+filepath.ToSlash(path))
	t.Setenv("SECRET_KEY", "")
	t.Setenv("REDIS_URL", "")
	for _, key := range []string{"OIDC_ISSUER", "OIDC_CLIENT_ID", "OIDC_CLIENT_SECRET", "OIDC_REDIRECT_URI"} {
		t.Setenv(key, "")
	}
	a, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	b, err := LoadConfig()
	if err != nil || a.SecretKey != b.SecretKey || len(a.SecretKey) != 64 {
		t.Fatalf("persisted key: %v", err)
	}
	info, err := os.Stat(filepath.Join(dir, ".secret_key"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0077 != 0 && os.PathSeparator != '\\' {
		t.Fatalf("secret permissions %o", info.Mode().Perm())
	}
	t.Setenv("REDIS_URL", "redis://old:6379")
	if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "removed") {
		t.Fatal("removed Redis accepted")
	}
	t.Setenv("REDIS_URL", "")
	t.Setenv("SECRET_KEY", "weak")
	if _, err := LoadConfig(); err == nil {
		t.Fatal("weak key accepted")
	}
}
func TestCoreAuthenticationSessionLifecycle(t *testing.T) {
	db := coreDB(t)
	issuer, subject := "https://identity.example", "subject"
	s := &Server{DB: db, Config: Config{OIDCIssuer: issuer, SessionCookieName: "session_id"}}
	user := User{ID: newID(), Username: "user", IsActive: true, OIDCIssuer: &issuer, OIDCSubject: &subject}
	if err := db.Create(&user).Error; err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	session := UserSession{ID: newID(), UserID: user.ID, CreatedAt: now.Add(-time.Hour), ExpiresAt: now.Add(time.Hour), LastSeenAt: now.Add(-time.Hour), AuthMethod: "oidc"}
	if err := db.Create(&session).Error; err != nil {
		t.Fatal(err)
	}
	request := func() *http.Request {
		r := httptest.NewRequest("GET", "http://app/api/auth/me", nil)
		r.AddCookie(&http.Cookie{Name: "session_id", Value: session.ID})
		return r
	}
	for range 50 {
		u, err := s.Authenticate(request())
		if err != nil || u.ID != user.ID {
			t.Fatalf("authentication: %v", err)
		}
	}
	var refreshed UserSession
	if err := db.First(&refreshed, "id=?", session.ID).Error; err != nil {
		t.Fatal(err)
	}
	if !refreshed.LastSeenAt.After(session.LastSeenAt) || refreshed.ExpiresAt.Before(now.Add(23*time.Hour)) {
		t.Fatal("idle expiry not refreshed")
	}
	if err := db.Model(&session).Update("created_at", now.Add(-8*24*time.Hour)).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := s.Authenticate(request()); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("hard expiration: %v", err)
	}
	var count int64
	db.Model(&UserSession{}).Count(&count)
	if count != 0 {
		t.Fatal("expired session retained")
	}
}
func TestCoreOIDCLinkingAndBootstrap(t *testing.T) {
	db := coreDB(t)
	s := &Server{DB: db, Config: Config{OIDCIssuer: "https://identity.example"}}
	first, err := s.resolveOIDCUser(context.Background(), "s1", "first", nil)
	if err != nil || first.Role != "admin" {
		t.Fatalf("bootstrap: %v", err)
	}
	oldPassword := "old-hash"
	legacy := User{ID: newID(), Username: "legacy", HashedPassword: &oldPassword, IsActive: true, ForcePasswordChange: true}
	if err := db.Create(&legacy).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&UserSession{ID: newID(), UserID: legacy.ID, ExpiresAt: time.Now().Add(time.Hour)}).Error; err != nil {
		t.Fatal(err)
	}
	linked, err := s.resolveOIDCUser(context.Background(), "s2", "legacy", nil)
	if err != nil || linked.ID != legacy.ID || linked.HashedPassword != nil || linked.ForcePasswordChange {
		t.Fatalf("link: %v %+v", err, linked)
	}
	var count int64
	db.Model(&UserSession{}).Where("user_id=?", legacy.ID).Count(&count)
	if count != 0 {
		t.Fatal("legacy sessions retained")
	}
	db.Model(&Bucket{}).Where("user_id=?", first.ID).Count(&count)
	if count != 4 {
		t.Fatal("missing routing starter leaves")
	}
	if _, err = s.resolveOIDCUser(context.Background(), "other", "legacy", nil); err == nil {
		t.Fatal("identity collision accepted")
	}
	if err = db.Model(&legacy).Update("is_active", false).Error; err != nil {
		t.Fatal(err)
	}
	if _, err = s.resolveOIDCUser(context.Background(), "s2", "legacy", nil); err == nil {
		t.Fatal("inactive identity accepted")
	}
}
func TestCoreConcurrentFirstOIDCUser(t *testing.T) {
	s := &Server{DB: coreDB(t), Config: Config{OIDCIssuer: "https://identity.example"}}
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, name := range []string{"one", "two"} {
		wg.Add(1)
		go func(name string) {
			defer wg.Done()
			_, err := s.resolveOIDCUser(context.Background(), name, name, nil)
			errs <- err
		}(name)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	var admins int64
	if err := s.DB.Model(&User{}).Where("role='admin'").Count(&admins).Error; err != nil || admins != 1 {
		t.Fatalf("admins=%d: %v", admins, err)
	}
}
func TestCoreSignedOIDCStateAndOrigin(t *testing.T) {
	s := &Server{Config: Config{SecretKey: strings.Repeat("k", 64), OIDCRedirectURI: "https://app.example/api/auth/oidc/callback"}}
	state := callbackState{"state", "nonce", "verifier", time.Now().Add(time.Minute).Unix()}
	raw, err := s.signState(state)
	if err != nil {
		t.Fatal(err)
	}

	if decoded, err := s.readState(raw); err != nil || decoded != state {
		t.Fatal(err)
	}
	if _, err = s.readState(raw + "x"); err == nil {
		t.Fatal("tampered state accepted")
	}
	state.Expires = time.Now().Add(-time.Minute).Unix()
	raw, _ = s.signState(state)
	if _, err = s.readState(raw); err == nil {
		t.Fatal("expired state accepted")
	}
	for origin, want := range map[string]bool{"https://app.example": true, "https://evil.example": false, "null": false, "https://app.example/": false} {
		r := httptest.NewRequest("POST", "http://app.example/api/auth/logout", nil)
		r.Header.Set("Origin", origin)
		if got := s.ValidRequestOrigin(r); got != want {
			t.Fatalf("%s: %v", origin, got)
		}
	}
}

func TestCoreLoginRateLimitHasBoundedClientState(t *testing.T) {
	s := &Server{DB: coreDB(t), Mux: http.NewServeMux(), Config: Config{RateLimitEnabled: true}}
	s.RegisterAuthRoutes()
	request := func(address string) int {
		r := httptest.NewRequest("GET", "http://localhost/api/auth/oidc/login", nil)
		r.RemoteAddr = address
		w := httptest.NewRecorder()
		s.Mux.ServeHTTP(w, r)
		return w.Code
	}
	for i := range 11 {
		want := 503
		if i == 10 {
			want = 429
		}
		if got := request("192.0.2.1:123"); got != want {
			t.Fatalf("attempt %d: %d", i, got)
		}
	}
	for i := range 1023 {
		if got := request(fmt.Sprintf("client-%d:123", i)); got != 503 {
			t.Fatalf("client %d: %d", i, got)
		}
	}
	if got := request("overflow:123"); got != 429 {
		t.Fatalf("client state not bounded: %d", got)
	}
	if got := request("client-0:456"); got != 503 {
		t.Fatalf("existing client blocked by saturation: %d", got)
	}
}

func TestCoreAdminLifecycleGuardsAndOwnedCleanup(t *testing.T) {
	s := &Server{DB: coreDB(t), Mux: http.NewServeMux(), Config: Config{OIDCIssuer: "https://identity.example", SessionCookieName: "session_id"}}
	admin, err := s.resolveOIDCUser(context.Background(), "admin", "admin", nil)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	session := UserSession{ID: newID(), UserID: admin.ID, CreatedAt: now, LastSeenAt: now, ExpiresAt: now.Add(time.Hour), AuthMethod: "oidc"}
	if err = s.DB.Create(&session).Error; err != nil {
		t.Fatal(err)
	}
	s.RegisterAuthRoutes()
	request := func(method, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "http://app"+path, strings.NewReader(body))
		r.AddCookie(&http.Cookie{Name: "session_id", Value: session.ID})
		w := httptest.NewRecorder()
		s.Mux.ServeHTTP(w, r)
		return w
	}
	if w := request("PATCH", "/api/admin/users/"+admin.ID, `{"is_active":false}`); w.Code != 400 {
		t.Fatalf("last admin disable: %d", w.Code)
	}
	if w := request("DELETE", "/api/admin/users/"+admin.ID, ""); w.Code != 400 {
		t.Fatalf("last admin delete: %d", w.Code)
	}
	w := request("POST", "/api/admin/users", `{"username":"other","email":"OTHER@EXAMPLE.TEST"}`)
	if w.Code != 200 {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	var user User
	if err = json.Unmarshal(w.Body.Bytes(), &user); err != nil {
		t.Fatal(err)
	}
	if user.Email == nil || *user.Email != "other@example.test" {
		t.Fatal("email normalization")
	}
	if w = request("POST", "/api/admin/users", `{"username":"other"}`); w.Code != 409 {
		t.Fatalf("collision: %d", w.Code)
	}
	if w = request("POST", "/api/admin/users", `{"username":"bad","password":"must-not-be-accepted"}`); w.Code != 422 {
		t.Fatalf("unknown field: %d", w.Code)
	}
	asset := Asset{ID: newID(), UserID: user.ID, ImmichID: "external"}
	if err = s.DB.Create(&asset).Error; err != nil {
		t.Fatal(err)
	}
	prompt := PromptRun{ID: newID(), AssetID: asset.ID, ProviderName: "openai"}
	if err = s.DB.Create(&prompt).Error; err != nil {
		t.Fatal(err)
	}
	audit := AuditLog{ID: newID(), UserID: &user.ID, Action: "retained"}
	if err = s.DB.Create(&audit).Error; err != nil {
		t.Fatal(err)
	}
	evaluation := RoutingEvaluation{ID: newID(), UserID: user.ID}
	if err = s.DB.Create(&evaluation).Error; err != nil {
		t.Fatal(err)
	}
	if w = request("DELETE", "/api/admin/users/"+user.ID, ""); w.Code != 200 {
		t.Fatalf("delete: %d %s", w.Code, w.Body.String())
	}
	for _, model := range []any{&Asset{}, &PromptRun{}, &RoutingEvaluation{}, &Bucket{}} {
		var count int64
		q := s.DB.Model(model)
		if _, ok := model.(*PromptRun); ok {
			q = q.Where("id=?", prompt.ID)
		} else {
			q = q.Where("user_id=?", user.ID)
		}
		if err = q.Count(&count).Error; err != nil || count != 0 {
			t.Fatalf("owned data retained %T: %d %v", model, count, err)
		}
	}
	var retained AuditLog
	if err = s.DB.First(&retained, "id=?", audit.ID).Error; err != nil || retained.UserID != nil {
		t.Fatal("audit not preserved anonymously")
	}
	if w = request("GET", "/api/admin/users", ""); w.Code != 200 || strings.Contains(w.Body.String(), "hashed_password") || strings.Contains(w.Body.String(), "oidc_subject") {
		t.Fatalf("admin list: %d %s", w.Code, w.Body.String())
	}
}
func TestCoreServiceURLRestrictions(t *testing.T) {
	s := &Server{}
	for _, raw := range []string{"file:///etc/passwd", "http://user:pass@127.0.0.1", "http://127.0.0.1", "http://169.254.169.254", "http://[::1]", "http://192.0.2.1", "http://example.test:99999"} {
		if err := s.ValidateServiceURL(raw); err == nil {
			t.Fatalf("unsafe URL accepted: %s", raw)
		}
	}
	s.Config.AllowPrivateServiceURLs = true
	if err := s.ValidateServiceURL("http://127.0.0.1:2283"); err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{"http://169.254.169.254", "http://224.0.0.1", "http://0.0.0.0"} {
		if err := s.ValidateServiceURL(raw); err == nil {
			t.Fatal(raw)
		}
	}
}
func TestCoreJSONAndOwnershipSchema(t *testing.T) {
	db := coreDB(t)
	a := Asset{ID: newID(), UserID: "one", ImmichID: "external", TagsJSON: json.RawMessage(`["tag"]`)}
	if err := db.Create(&a).Error; err != nil {
		t.Fatal(err)
	}
	var got Asset
	if err := db.First(&got, "id=?", a.ID).Error; err != nil || string(got.TagsJSON) != `["tag"]` {
		t.Fatalf("JSON roundtrip: %s %v", got.TagsJSON, err)
	}
	if err := db.Create(&Asset{ID: newID(), UserID: "one", ImmichID: "external"}).Error; err == nil {
		t.Fatal("duplicate owner asset accepted")
	}
	if err := db.Create(&Asset{ID: newID(), UserID: "two", ImmichID: "external"}).Error; err != nil {
		t.Fatal("ownership not independent", err)
	}
	key := "credential"
	data, err := json.Marshal(ProviderConfig{APIKeyEncrypted: &key})
	if err != nil || strings.Contains(string(data), key) {
		t.Fatal("secret exposed")
	}
}
func TestCoreLegacyPythonDatabaseReopen(t *testing.T) {
	dir := projectTestDir(t)
	path := filepath.Join(dir, "legacy.db")
	db, err := gorm.Open(sqlite.Open(path), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := db.DB()
	raw.SetMaxOpenConns(1)
	statements := []string{
		`CREATE TABLE alembic_version(version_num VARCHAR(32) PRIMARY KEY)`,
		`INSERT INTO alembic_version VALUES('2c3d4e5f6a7b')`,
		`CREATE TABLE users(id VARCHAR PRIMARY KEY,email VARCHAR UNIQUE,username VARCHAR NOT NULL UNIQUE,hashed_password VARCHAR,oidc_issuer VARCHAR,oidc_subject VARCHAR,role VARCHAR NOT NULL DEFAULT 'user',is_active BOOLEAN NOT NULL DEFAULT 1,force_password_change BOOLEAN NOT NULL DEFAULT 0,created_at DATETIME DEFAULT CURRENT_TIMESTAMP,updated_at DATETIME DEFAULT CURRENT_TIMESTAMP)`,
		`INSERT INTO users(id,username,oidc_issuer,oidc_subject,role) VALUES('owner','old-name','https://identity.example','subject','admin')`,
		`CREATE TABLE app_settings(id VARCHAR PRIMARY KEY,user_id VARCHAR NOT NULL,"key" VARCHAR NOT NULL,value TEXT,updated_at DATETIME DEFAULT CURRENT_TIMESTAMP,UNIQUE(user_id,"key"))`,
		`INSERT INTO app_settings(id,user_id,"key",value) VALUES('setting','owner','immich_url','http://photos:2283')`,
		`CREATE TABLE assets(id VARCHAR PRIMARY KEY,user_id VARCHAR NOT NULL,immich_id VARCHAR NOT NULL,original_filename VARCHAR,tags_json JSON,created_at DATETIME DEFAULT CURRENT_TIMESTAMP,updated_at DATETIME DEFAULT CURRENT_TIMESTAMP)`,
		`INSERT INTO assets(id,user_id,immich_id,original_filename,tags_json) VALUES('asset','owner','immich','old.jpg','["old-tag"]')`,
		`CREATE TABLE routing_plans(id VARCHAR PRIMARY KEY,user_id VARCHAR NOT NULL,status VARCHAR NOT NULL DEFAULT 'draft',scope_json JSON)`,
		`INSERT INTO routing_plans VALUES('plan','owner','ready','{"review_only":false}')`,
		`CREATE TABLE routing_plan_items(id VARCHAR PRIMARY KEY,user_id VARCHAR NOT NULL,plan_id VARCHAR NOT NULL,asset_id VARCHAR NOT NULL,status VARCHAR NOT NULL DEFAULT 'pending',auto_apply BOOLEAN NOT NULL DEFAULT 0)`,
		`INSERT INTO routing_plan_items VALUES('item','owner','plan','asset','approved',0)`,
		`CREATE TABLE prompt_runs(id VARCHAR PRIMARY KEY,asset_id VARCHAR NOT NULL,provider_name VARCHAR NOT NULL,status VARCHAR,created_at DATETIME DEFAULT CURRENT_TIMESTAMP,assembled_prompt_json JSON)`,
		`INSERT INTO prompt_runs(id,asset_id,provider_name,status,assembled_prompt_json) VALUES('prompt','asset','openai','success','{"old":true}')`,
	}
	for _, q := range statements {
		if err := db.Exec(q).Error; err != nil {
			raw.Close()
			t.Fatal(err)
		}
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	config := Config{DatabaseURL: "sqlite:///" + filepath.ToSlash(path), SecretKey: strings.Repeat("x", 64), OIDCIssuer: "https://identity.example", SessionCookieName: "session_id"}
	db, err = OpenDB(config)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ = db.DB()
	s := &Server{DB: db, Config: config}
	encrypted, err := s.EncryptSecret("legacy-provider-key")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&ProviderConfig{ID: "provider", UserID: "owner", ProviderName: "openai", APIKeyEncrypted: &encrypted}).Error; err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := db.Create(&UserSession{ID: "existing-python-cookie", UserID: "owner", CreatedAt: now, LastSeenAt: now, ExpiresAt: now.Add(time.Hour), AuthMethod: "oidc"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&WorkflowSchedule{ID: "schedule", UserID: "owner", DailyTime: "12:30", Timezone: "UTC"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&JobRun{ID: "job", UserID: func() *string { v := "owner"; return &v }(), JobType: "sync", Status: "queued"}).Error; err != nil {
		t.Fatal(err)
	}
	var asset Asset
	if err := db.First(&asset, "id='asset'").Error; err != nil || !asset.RoutingProcessed || asset.RoutingLastStatus == nil || *asset.RoutingLastStatus != "success" || string(asset.TagsJSON) != `["old-tag"]` {
		t.Fatalf("state lost: %+v %v", asset, err)
	}
	if db.Migrator().HasColumn(&PromptRun{}, "assembled_prompt_json") {
		t.Fatal("unused AI payload retained")
	}
	var item RoutingPlanItem
	db.First(&item, "id='item'")
	if item.Status != "approved" {
		t.Fatal("existing approval changed")
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		db, err = OpenDB(config)
		if err != nil {
			t.Fatal(err)
		}
		s.DB = db
		raw, _ = db.DB()
		var provider ProviderConfig
		if err = db.First(&provider, "id='provider'").Error; err != nil {
			t.Fatal(err)
		}
		if decrypted, e := s.DecryptSecret(*provider.APIKeyEncrypted); e != nil || decrypted != "legacy-provider-key" {
			t.Fatalf("credential lost: %v", e)
		}
		if url, e := s.GetSetting("owner", "immich_url"); e != nil || url != "http://photos:2283" {
			t.Fatalf("setting lost: %v", e)
		}
		r := httptest.NewRequest("GET", "http://app/api/auth/me", nil)
		r.AddCookie(&http.Cookie{Name: "session_id", Value: "existing-python-cookie"})
		if user, e := s.Authenticate(r); e != nil || user.ID != "owner" {
			t.Fatalf("Python cookie lost: %v", e)
		}
		for _, model := range []any{&RoutingPlan{}, &RoutingPlanItem{}, &WorkflowSchedule{}, &JobRun{}} {
			var count int64
			if e := db.Model(model).Count(&count).Error; e != nil || count != 1 {
				t.Fatalf("data lost %T: %d %v", model, count, e)
			}
		}
		if err := raw.Close(); err != nil {
			t.Fatal(err)
		}
	}
}
func TestCoreUnknownSchemaRejected(t *testing.T) {
	db := coreDB(t)
	if err := db.Exec("INSERT INTO go_schema_versions(version) VALUES(999)").Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Transaction(migrateSchema); err == nil {
		t.Fatal("future schema accepted")
	}
}
func TestCoreLegacyUserAndSettingsConstraints(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := db.DB()
	defer raw.Close()
	for _, q := range []string{
		`CREATE TABLE alembic_version(version_num TEXT)`, `INSERT INTO alembic_version VALUES('b1e2f3a4c5d6')`,
		`CREATE TABLE users(id VARCHAR PRIMARY KEY,email VARCHAR NOT NULL UNIQUE,username VARCHAR NOT NULL UNIQUE,hashed_password VARCHAR NOT NULL,role VARCHAR NOT NULL DEFAULT 'user',is_active BOOLEAN NOT NULL DEFAULT 1,force_password_change BOOLEAN NOT NULL DEFAULT 0)`,
		`INSERT INTO users(id,email,username,hashed_password) VALUES('legacy','old@example.test','old','hash')`,
		`CREATE TABLE app_settings("key" VARCHAR PRIMARY KEY,value TEXT,updated_at DATETIME,id VARCHAR,user_id VARCHAR)`,
		`INSERT INTO app_settings VALUES('immich_url','http://old:2283',CURRENT_TIMESTAMP,'immich_url','legacy')`,
	} {
		if err := db.Exec(q).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Transaction(migrateSchema); err != nil {
		t.Fatal(err)
	}
	s := &Server{DB: db, Config: Config{OIDCIssuer: "https://identity.example"}}
	user, err := s.resolveOIDCUser(context.Background(), "subject", "old", nil)
	if err != nil || user.ID != "legacy" || user.HashedPassword != nil {
		t.Fatalf("legacy linking: %v", err)
	}
	if err := s.SetSetting("new-owner", "immich_url", "http://new:2283"); err != nil {
		t.Fatal("legacy global key uniqueness retained", err)
	}
	old, err := s.GetSetting("legacy", "immich_url")
	if err != nil || old != "http://old:2283" {
		t.Fatal("old setting changed")
	}
}
