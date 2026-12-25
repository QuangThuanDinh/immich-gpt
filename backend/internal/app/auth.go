package app

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
	"gorm.io/gorm"
)

var ErrUnauthorized = errors.New("not authenticated")

type authError struct {
	status int
	detail string
}

func (e *authError) Error() string                { return e.detail }
func authFailure(status int, detail string) error { return &authError{status, detail} }

func (s *Server) Authenticate(r *http.Request) (*User, error) {
	cookie, err := r.Cookie(s.Config.SessionCookieName)
	if err != nil || cookie.Value == "" {
		return nil, ErrUnauthorized
	}
	var session UserSession
	if err = s.DB.WithContext(r.Context()).First(&session, "id = ?", cookie.Value).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrUnauthorized
		}
		return nil, err
	}
	now := time.Now().UTC()
	if now.After(session.ExpiresAt) || now.Sub(session.CreatedAt) > 7*24*time.Hour {
		if err = s.DB.WithContext(r.Context()).Delete(&session).Error; err != nil {
			return nil, err
		}
		return nil, ErrUnauthorized
	}
	if session.AuthMethod != "oidc" {
		return nil, ErrUnauthorized
	}
	var user User
	if err = s.DB.WithContext(r.Context()).First(&user, "id = ?", session.UserID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrUnauthorized
		}
		return nil, err
	}
	if !user.IsActive || user.OIDCSubject == nil || *user.OIDCSubject == "" || user.OIDCIssuer == nil || *user.OIDCIssuer != s.Config.OIDCIssuer {
		return nil, ErrUnauthorized
	}
	last := session.LastSeenAt
	if last.IsZero() {
		last = session.CreatedAt
	}
	if now.Sub(last) >= 15*time.Minute {
		if err = s.DB.WithContext(r.Context()).Model(&session).Updates(map[string]any{"expires_at": now.Add(24 * time.Hour), "last_seen_at": now}).Error; err != nil {
			return nil, err
		}
	}
	return &user, nil
}

func (s *Server) ValidRequestOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return r.Header.Get("Sec-Fetch-Site") != "cross-site"
	}
	u, err := url.Parse(origin)
	if err != nil || u.User != nil || u.Host == "" || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || (u.Scheme != "https" && u.Scheme != "http") {
		return false
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if origin == scheme+"://"+r.Host {
		return true
	}
	if redirect, err := url.Parse(s.Config.OIDCRedirectURI); err == nil && redirect.Host == r.Host && origin == redirect.Scheme+"://"+redirect.Host {
		return true
	}
	for _, allowed := range strings.Split(s.Config.CORSOrigins, ",") {
		if origin == strings.TrimSpace(allowed) {
			return true
		}
	}
	return false
}

type callbackState struct {
	State    string `json:"state"`
	Nonce    string `json:"nonce"`
	Verifier string `json:"verifier"`
	Expires  int64  `json:"expires"`
}

func randomToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}
func (s *Server) signState(state callbackState) (string, error) {
	data, err := json.Marshal(state)
	if err != nil {
		return "", err
	}
	encoded := base64.RawURLEncoding.EncodeToString(data)
	m := hmac.New(sha256.New, []byte(s.Config.SecretKey))
	m.Write([]byte(encoded))
	return encoded + "." + base64.RawURLEncoding.EncodeToString(m.Sum(nil)), nil
}
func (s *Server) readState(raw string) (callbackState, error) {
	var state callbackState
	parts := strings.Split(raw, ".")
	if len(parts) != 2 || len(raw) > 4096 {
		return state, ErrUnauthorized
	}
	signature, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return state, ErrUnauthorized
	}
	m := hmac.New(sha256.New, []byte(s.Config.SecretKey))
	m.Write([]byte(parts[0]))
	if !hmac.Equal(signature, m.Sum(nil)) {
		return state, ErrUnauthorized
	}
	data, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return state, ErrUnauthorized
	}
	if json.Unmarshal(data, &state) != nil || state.Expires <= time.Now().Unix() || state.State == "" || state.Nonce == "" || state.Verifier == "" {
		return state, ErrUnauthorized
	}
	return state, nil
}
func (s *Server) callbackCookie(w http.ResponseWriter, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{Name: "immich_oidc_login", Value: value, Path: "/", HttpOnly: true, Secure: strings.HasPrefix(s.Config.OIDCRedirectURI, "https://"), SameSite: http.SameSiteLaxMode, MaxAge: maxAge})
}
func (s *Server) sessionCookie(w http.ResponseWriter, value string, maxAge int) {
	mode := http.SameSiteStrictMode
	switch s.Config.SessionCookieSameSite {
	case "lax":
		mode = http.SameSiteLaxMode
	case "none":
		mode = http.SameSiteNoneMode
	}
	http.SetCookie(w, &http.Cookie{Name: s.Config.SessionCookieName, Value: value, Path: "/", HttpOnly: true, Secure: s.Config.SessionCookieSecure || strings.HasPrefix(s.Config.OIDCRedirectURI, "https://"), SameSite: mode, MaxAge: maxAge})
}

type oidcMetadata struct {
	Issuer        string   `json:"issuer"`
	Authorization string   `json:"authorization_endpoint"`
	Token         string   `json:"token_endpoint"`
	JWKS          string   `json:"jwks_uri"`
	UserInfo      string   `json:"userinfo_endpoint"`
	Algorithms    []string `json:"id_token_signing_alg_values_supported"`
}

type oidcBoundedBody struct {
	io.Reader
	io.Closer
}
type oidcTransport struct{ base http.RoundTripper }

func (t oidcTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	response, err := t.base.RoundTrip(r)
	if err != nil {
		return nil, err
	}
	response.Body = oidcBoundedBody{Reader: io.LimitReader(response.Body, 4*1024*1024), Closer: response.Body}
	return response, nil
}

func (s *Server) oidcClient(ctx context.Context) (context.Context, *oidc.Provider, *oauth2.Config, *oidc.IDTokenVerifier, oidcMetadata, error) {
	var meta oidcMetadata
	if !s.Config.OIDCConfigured() {
		return ctx, nil, nil, nil, meta, authFailure(503, "Configure OIDC environment variables before signing in.")
	}
	client := &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	base := http.DefaultTransport
	if s.HTTP != nil && s.HTTP.Transport != nil {
		base = s.HTTP.Transport
	}
	client.Transport = oidcTransport{base: base}
	ctx = oidc.ClientContext(ctx, client)
	provider, err := oidc.NewProvider(ctx, s.Config.OIDCIssuer)
	if err != nil {
		return ctx, nil, nil, nil, meta, authFailure(502, "OIDC discovery failed.")
	}
	if err = provider.Claims(&meta); err != nil {
		return ctx, nil, nil, nil, meta, authFailure(502, "Invalid OIDC discovery response.")
	}
	if meta.Issuer != s.Config.OIDCIssuer {
		return ctx, nil, nil, nil, meta, authFailure(502, "OIDC discovery issuer does not match configuration.")
	}
	for _, endpoint := range []string{meta.Authorization, meta.Token, meta.JWKS} {
		if _, err = validateOIDCURL(endpoint); err != nil {
			return ctx, nil, nil, nil, meta, authFailure(502, "Invalid OIDC provider endpoint.")
		}
	}
	supported := map[string]bool{"RS256": true, "RS384": true, "RS512": true, "PS256": true, "PS384": true, "PS512": true, "ES256": true, "ES384": true, "ES512": true, "EdDSA": true}
	if len(meta.Algorithms) == 0 {
		meta.Algorithms = []string{"RS256"}
	}
	algorithms := []string{}
	for _, a := range meta.Algorithms {
		if supported[a] {
			algorithms = append(algorithms, a)
		}
	}
	if len(algorithms) == 0 {
		return ctx, nil, nil, nil, meta, authFailure(502, "OIDC provider has no supported ID-token signing algorithm.")
	}
	endpoint := provider.Endpoint()
	if s.Config.OIDCTokenAuthMethod == "client_secret_post" {
		endpoint.AuthStyle = oauth2.AuthStyleInParams
	} else {
		endpoint.AuthStyle = oauth2.AuthStyleInHeader
	}
	cfg := &oauth2.Config{ClientID: s.Config.OIDCClientID, ClientSecret: s.Config.OIDCClientSecret, RedirectURL: s.Config.OIDCRedirectURI, Endpoint: endpoint, Scopes: []string{oidc.ScopeOpenID, "profile", "email"}}
	verifier := provider.Verifier(&oidc.Config{ClientID: s.Config.OIDCClientID, SupportedSigningAlgs: algorithms, Now: func() time.Time { return time.Now().Add(-30 * time.Second) }})
	return ctx, provider, cfg, verifier, meta, nil
}

func (s *Server) oidcFailure(w http.ResponseWriter, err error) {
	s.callbackCookie(w, "", -1)
	status := 401
	message := "Check your provider configuration and account status, then try again."
	var ae *authError
	if errors.As(err, &ae) {
		status = ae.status
		message = ae.detail
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.WriteHeader(status)
	fmt.Fprintf(w, `<!doctype html><html lang="en"><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><title>Sign-in failed</title><h1>OIDC sign-in failed</h1><p>%s</p><a href="/login">Return to sign in</a></html>`, html.EscapeString(message))
}

func (s *Server) RegisterAuthRoutes() {
	s.HandlePublic("GET /api/auth/oidc/status", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"configured": s.Config.OIDCConfigured(), "login_url": "/api/auth/oidc/login"})
	})
	type window struct {
		start time.Time
		count int
	}
	var mu sync.Mutex
	limits := map[string]window{}
	s.HandlePublic("GET /api/auth/oidc/login", func(w http.ResponseWriter, r *http.Request) {
		if s.Config.RateLimitEnabled {
			host, _, err := net.SplitHostPort(r.RemoteAddr)
			if err != nil {
				host = r.RemoteAddr
			}
			now := time.Now()
			mu.Lock()
			for key, entry := range limits {
				if now.Sub(entry.start) >= time.Minute {
					delete(limits, key)
				}
			}
			v := limits[host]
			if v.start.IsZero() {
				v.start = now
			}
			v.count++
			blocked := v.count > 10 || len(limits) >= 1024 && limits[host].start.IsZero()
			if !blocked {
				limits[host] = v
			}
			mu.Unlock()
			if blocked {
				fail(w, 429, "Rate limit exceeded: 10 per 1 minute")
				return
			}
		}
		_, _, cfg, _, _, err := s.oidcClient(r.Context())
		if err != nil {
			s.oidcFailure(w, err)
			return
		}
		state, err := randomToken()
		if err != nil {
			s.oidcFailure(w, err)
			return
		}
		nonce, err := randomToken()
		if err != nil {
			s.oidcFailure(w, err)
			return
		}
		verifier, err := randomToken()
		if err != nil {
			s.oidcFailure(w, err)
			return
		}
		signed, err := s.signState(callbackState{state, nonce, verifier, time.Now().Add(10 * time.Minute).Unix()})
		if err != nil {
			s.oidcFailure(w, err)
			return
		}
		s.callbackCookie(w, signed, 600)
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		http.Redirect(w, r, cfg.AuthCodeURL(state, oauth2.S256ChallengeOption(verifier), oidc.Nonce(nonce), oauth2.SetAuthURLParam("response_mode", "query")), 302)
	})
	s.HandlePublic("GET /api/auth/oidc/callback", s.oidcCallback)
	s.HandlePublic("POST /api/auth/logout", func(w http.ResponseWriter, r *http.Request) {
		if !s.ValidRequestOrigin(r) {
			fail(w, 403, "Cross-origin request rejected")
			return
		}
		if cookie, err := r.Cookie(s.Config.SessionCookieName); err == nil {
			if err = s.DB.WithContext(r.Context()).Delete(&UserSession{}, "id = ?", cookie.Value).Error; err != nil {
				fail(w, 500, "Could not delete session")
				return
			}
		}
		s.sessionCookie(w, "", -1)
		s.callbackCookie(w, "", -1)
		writeJSON(w, 200, map[string]bool{"logged_out": true})
	})
	s.Handle("GET /api/auth/me", func(w http.ResponseWriter, r *http.Request) {
		u := s.User(r)
		writeJSON(w, 200, map[string]any{"id": u.ID, "email": u.Email, "username": u.Username, "role": u.Role, "force_password_change": false})
	})
	s.registerAdminRoutes()
}

func (s *Server) oidcCallback(w http.ResponseWriter, r *http.Request) {
	for _, values := range r.URL.Query() {
		if len(values) != 1 {
			s.oidcFailure(w, authFailure(400, "Duplicate OIDC callback parameter."))
			return
		}
	}
	if issuer, present := r.URL.Query()["iss"]; present && issuer[0] != s.Config.OIDCIssuer {
		s.oidcFailure(w, authFailure(400, "Invalid authorization response issuer."))
		return
	}
	cookie, err := r.Cookie("immich_oidc_login")
	if err != nil {
		s.oidcFailure(w, ErrUnauthorized)
		return
	}
	state, err := s.readState(cookie.Value)
	if err != nil {
		s.oidcFailure(w, err)
		return
	}
	if subtle.ConstantTimeCompare([]byte(state.State), []byte(r.URL.Query().Get("state"))) != 1 || r.URL.Query().Get("code") == "" || r.URL.Query().Get("error") != "" {
		s.oidcFailure(w, ErrUnauthorized)
		return
	}
	ctx, provider, cfg, verifier, meta, err := s.oidcClient(r.Context())
	if err != nil {
		s.oidcFailure(w, err)
		return
	}
	token, err := cfg.Exchange(ctx, r.URL.Query().Get("code"), oauth2.VerifierOption(state.Verifier))
	if err != nil {
		var rejected *oauth2.RetrieveError
		if errors.As(err, &rejected) {
			s.oidcFailure(w, ErrUnauthorized)
		} else {
			s.oidcFailure(w, authFailure(502, "OIDC token exchange failed."))
		}
		return
	}
	raw, ok := token.Extra("id_token").(string)
	if !ok || raw == "" {
		s.oidcFailure(w, authFailure(401, "A validated OIDC ID token is required."))
		return
	}
	idToken, err := verifier.Verify(ctx, raw)
	if err != nil {
		s.oidcFailure(w, ErrUnauthorized)
		return
	}
	if subtle.ConstantTimeCompare([]byte(idToken.Nonce), []byte(state.Nonce)) != 1 || idToken.Subject == "" {
		s.oidcFailure(w, ErrUnauthorized)
		return
	}
	var identity map[string]any
	if err = idToken.Claims(&identity); err != nil {
		s.oidcFailure(w, err)
		return
	}
	if _, present := identity["preferred_username"]; !present {
		if _, err = validateOIDCURL(meta.UserInfo); err != nil {
			s.oidcFailure(w, authFailure(502, "Invalid UserInfo endpoint."))
			return
		}
		info, e := provider.UserInfo(ctx, oauth2.StaticTokenSource(token))
		if e != nil {
			s.oidcFailure(w, authFailure(502, "OIDC UserInfo request failed."))
			return
		}
		if info.Subject != idToken.Subject {
			s.oidcFailure(w, authFailure(401, "UserInfo subject does not match the ID token."))
			return
		}
		if err = info.Claims(&identity); err != nil {
			s.oidcFailure(w, err)
			return
		}
	}
	username, ok := identity["preferred_username"].(string)
	if !ok || strings.TrimSpace(username) == "" {
		s.oidcFailure(w, authFailure(401, "A non-empty preferred_username is required."))
		return
	}
	var email *string
	if value, ok := identity["email"].(string); ok && strings.TrimSpace(value) != "" {
		value = strings.ToLower(strings.TrimSpace(value))
		email = &value
	}
	user, err := s.resolveOIDCUser(ctx, idToken.Subject, username, email)
	if err != nil {
		var typed *authError
		if !errors.As(err, &typed) {
			err = authFailure(500, "Could not resolve OIDC account.")
		}
		s.oidcFailure(w, err)
		return
	}
	now := time.Now().UTC()
	ip, _, _ := net.SplitHostPort(r.RemoteAddr)
	agent := r.UserAgent()
	session := UserSession{ID: newID(), UserID: user.ID, CreatedAt: now, ExpiresAt: now.Add(24 * time.Hour), LastSeenAt: now, IPAddress: &ip, UserAgent: &agent, AuthMethod: "oidc"}
	err = s.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if old, e := r.Cookie(s.Config.SessionCookieName); e == nil {
			if e = tx.Delete(&UserSession{}, "id = ?", old.Value).Error; e != nil {
				return e
			}
		}
		return tx.Create(&session).Error
	})
	if err != nil {
		s.oidcFailure(w, authFailure(500, "Could not create session."))
		return
	}
	s.callbackCookie(w, "", -1)
	s.sessionCookie(w, session.ID, 7*24*3600)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	http.Redirect(w, r, "/", 303)
}

func (s *Server) resolveOIDCUser(ctx context.Context, subject, username string, email *string) (*User, error) {
	var user User
	err := s.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		created, linked := false, false
		err := tx.Where("oidc_issuer = ? AND oidc_subject = ?", s.Config.OIDCIssuer, subject).First(&user).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			err = tx.First(&user, "username = ?", username).Error
			if err == nil {
				if user.OIDCIssuer != nil || user.OIDCSubject != nil {
					return authFailure(409, "This username is already linked to another OIDC identity.")
				}
				linked = true
			} else if errors.Is(err, gorm.ErrRecordNotFound) {
				var count int64
				if err = tx.Model(&User{}).Count(&count).Error; err != nil {
					return err
				}
				role := "user"
				if count == 0 {
					role = "admin"
				}
				user = User{ID: newID(), Username: username, Email: email, Role: role, IsActive: true}
				created = true
			} else {
				return err
			}
		} else if err != nil {
			return err
		}
		if !user.IsActive {
			return authFailure(403, "This account is disabled.")
		}
		issuer := s.Config.OIDCIssuer
		user.Username = username
		user.OIDCIssuer = &issuer
		user.OIDCSubject = &subject
		user.HashedPassword = nil
		user.ForcePasswordChange = false
		if created {
			if err = tx.Create(&user).Error; err != nil {
				return err
			}
			if err = seedUserDefaults(tx, user.ID); err != nil {
				return err
			}
		} else {
			if err = tx.Model(&user).Updates(map[string]any{"username": username, "oidc_issuer": issuer, "oidc_subject": subject, "hashed_password": nil, "force_password_change": false}).Error; err != nil {
				return err
			}
		}
		if linked {
			for _, model := range []any{&UserSession{}, &PasswordResetToken{}} {
				if err = tx.Where("user_id = ?", user.ID).Delete(model).Error; err != nil {
					return err
				}
			}
		}
		if created || linked {
			action := "oidc_user_created"
			if linked {
				action = "oidc_account_linked"
			}
			status, level, source := "success", "info", "oidc"
			if err = tx.Create(&AuditLog{ID: newID(), UserID: &user.ID, Action: action, Status: &status, Level: &level, Source: &source, DetailsJSON: jsonBytes(map[string]string{"username": username})}).Error; err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "unique constraint") {
			return nil, authFailure(409, "OIDC username or email conflicts with an existing account.")
		}
		return nil, err
	}
	return &user, nil
}

func seedUserDefaults(db *gorm.DB, userID string) error {
	leaves := []struct {
		name, description  string
		priority           int
		positive, negative []string
		privacy            any
	}{
		{"Business", "Construction, renovation, work sites, tools, project documentation, invoices.", 10, []string{"construction or renovation site", "tools, materials, work progress, finished work", "estimates, invoices, project documentation"}, nil, nil},
		{"Documents", "Receipts, invoices, contracts, scans, screenshots, notes, paper.", 5, []string{"receipt, invoice, form, scan, contract", "screenshot of emails, notes, whiteboard", "photo of paper"}, nil, map[string]string{"documents_visible": "allow", "address_visible": "review"}},
		{"Personal", "Family, social events, travel, everyday life.", 20, []string{"family photo, selfie, group photo", "social event, travel, food, pets, hobby", "everyday life moments"}, nil, nil},
		{"Trash", "Blurry, accidental, duplicates, test shots — items with no value.", 100, []string{"blurry, dark, or overexposed shots with no value", "accidental, duplicate, or test shots"}, []string{"valuable memories", "anything you might want to keep"}, nil},
	}
	for _, leaf := range leaves {
		b := Bucket{ID: newID(), UserID: userID, Name: leaf.name, Path: leaf.name, Description: &leaf.description, Priority: leaf.priority, PositiveCriteriaJSON: jsonBytes(leaf.positive)}
		if leaf.negative != nil {
			b.NegativeCriteriaJSON = jsonBytes(leaf.negative)
		}
		if leaf.privacy != nil {
			b.PrivacyRulesJSON = jsonBytes(leaf.privacy)
		}
		if err := db.Create(&b).Error; err != nil {
			return err
		}
	}
	return nil
}

func strictAuthBody(r *http.Request, target any) error {
	d := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 64*1024))
	d.DisallowUnknownFields()
	if err := d.Decode(target); err != nil {
		return err
	}
	var extra any
	if err := d.Decode(&extra); err == nil {
		return errors.New("extra JSON value")
	} else if err.Error() != "EOF" {
		return err
	}
	return nil
}
func (s *Server) registerAdminRoutes() {
	s.HandleAdmin("GET /api/admin/users", func(w http.ResponseWriter, r *http.Request) {
		users := []User{}
		if err := s.DB.WithContext(r.Context()).Order("created_at ASC").Find(&users).Error; err != nil {
			fail(w, 500, "Could not list users")
			return
		}
		writeJSON(w, 200, users)
	})
	s.HandleAdmin("POST /api/admin/users", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Email    *string `json:"email"`
			Username string  `json:"username"`
			Role     string  `json:"role"`
		}
		if err := strictAuthBody(r, &body); err != nil {
			fail(w, 422, "Invalid user request")
			return
		}
		body.Username = strings.TrimSpace(body.Username)
		if body.Username == "" {
			fail(w, 400, "Username is required")
			return
		}
		if body.Role == "" {
			body.Role = "user"
		}
		if body.Role != "admin" && body.Role != "user" {
			fail(w, 422, "Invalid role")
			return
		}
		if body.Email != nil {
			value := strings.ToLower(strings.TrimSpace(*body.Email))
			if value == "" {
				body.Email = nil
			} else {
				body.Email = &value
			}
		}
		user := User{ID: newID(), Email: body.Email, Username: body.Username, Role: body.Role, IsActive: true}
		err := s.DB.WithContext(r.Context()).Transaction(func(tx *gorm.DB) error {
			if err := tx.Create(&user).Error; err != nil {
				return err
			}
			return seedUserDefaults(tx, user.ID)
		})
		if err != nil {
			if strings.Contains(strings.ToLower(err.Error()), "unique") {
				fail(w, 409, "Email or username already exists")
			} else {
				fail(w, 500, "Could not create user")
			}
			return
		}
		writeJSON(w, 200, user)
	})
	s.HandleAdmin("PATCH /api/admin/users/{user_id}", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			IsActive *bool `json:"is_active"`
		}
		if strictAuthBody(r, &body) != nil {
			fail(w, 422, "Invalid user request")
			return
		}
		var user User
		err := s.DB.WithContext(r.Context()).Transaction(func(tx *gorm.DB) error {
			if err := tx.First(&user, "id = ?", r.PathValue("user_id")).Error; err != nil {
				return err
			}
			if body.IsActive == nil {
				return nil
			}
			if !*body.IsActive {
				if err := protectLastAdmin(tx, user, "disable"); err != nil {
					return err
				}
				if err := tx.Where("user_id = ?", user.ID).Delete(&UserSession{}).Error; err != nil {
					return err
				}
			}
			user.IsActive = *body.IsActive
			return tx.Model(&user).Update("is_active", *body.IsActive).Error
		})
		if adminErr(w, err) {
			return
		}
		writeJSON(w, 200, user)
	})
	s.HandleAdmin("DELETE /api/admin/users/{user_id}", func(w http.ResponseWriter, r *http.Request) {
		err := s.DB.WithContext(r.Context()).Transaction(func(tx *gorm.DB) error {
			var user User
			if err := tx.First(&user, "id = ?", r.PathValue("user_id")).Error; err != nil {
				return err
			}
			if err := protectLastAdmin(tx, user, "delete"); err != nil {
				return err
			}
			if err := tx.Model(&AuditLog{}).Where("user_id = ?", user.ID).Update("user_id", nil).Error; err != nil {
				return err
			}
			if err := tx.Where("asset_id IN (SELECT id FROM assets WHERE user_id = ?)", user.ID).Delete(&PromptRun{}).Error; err != nil {
				return err
			}
			for _, model := range []any{&WorkflowSchedule{}, &RoutingEvaluationItem{}, &RoutingEvaluation{}, &RoutingPlanItem{}, &RoutingPlan{}, &RoutingExample{}, &Asset{}, &JobRun{}, &Bucket{}, &ProviderConfig{}, &AppSetting{}, &UserSession{}, &PasswordResetToken{}} {
				if err := tx.Where("user_id = ?", user.ID).Delete(model).Error; err != nil {
					return err
				}
			}
			return tx.Delete(&user).Error
		})
		if adminErr(w, err) {
			return
		}
		writeJSON(w, 200, map[string]bool{"deleted": true})
	})
}
func protectLastAdmin(db *gorm.DB, user User, action string) error {
	if user.Role != "admin" || !user.IsActive {
		return nil
	}
	var count int64
	if err := db.Model(&User{}).Where("role = 'admin' AND is_active = 1").Count(&count).Error; err != nil {
		return err
	}
	if count <= 1 {
		return authFailure(400, "Cannot "+action+" the last active admin")
	}
	return nil
}
func adminErr(w http.ResponseWriter, err error) bool {
	if err == nil {
		return false
	}
	var ae *authError
	if errors.Is(err, gorm.ErrRecordNotFound) {
		fail(w, 404, "User not found")
	} else if errors.As(err, &ae) {
		fail(w, ae.status, ae.detail)
	} else {
		fail(w, 500, "Could not update user")
	}
	return true
}
