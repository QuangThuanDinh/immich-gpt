package app

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata"

	"github.com/joho/godotenv"
)

type Config struct {
	AppVersion, DatabaseURL                                                          string
	WorkerConcurrency, RoutingPlanPageSize                                           int
	ImmichURL, ImmichAPIKey                                                          string
	AllowPrivateServiceURLs                                                          bool
	OpenAIAPIKey, OpenAIModel                                                        string
	MaxImageBytes, ThumbnailWidth, ThumbnailHeight                                   int
	SessionCookieName                                                                string
	SessionCookieSecure                                                              bool
	SessionCookieSameSite, SecretKey                                                 string
	OIDCIssuer, OIDCClientID, OIDCClientSecret, OIDCRedirectURI, OIDCTokenAuthMethod string
	CORSOrigins, TZ, StaticDir, ListenAddress, LogLevel                              string
	RateLimitEnabled                                                                 bool
}

func LoadConfig() (Config, error) {
	if err := godotenv.Load(); err != nil && !os.IsNotExist(err) {
		return Config{}, err
	}
	get := func(k, d string) string {
		if v, ok := os.LookupEnv(k); ok {
			return v
		}
		return d
	}
	c := Config{AppVersion: get("APP_VERSION", "0.7.0"), DatabaseURL: get("DATABASE_URL", "sqlite:///./data/immich_gpt.db"),
		ImmichURL: get("IMMICH_URL", ""), ImmichAPIKey: get("IMMICH_API_KEY", ""),
		OpenAIAPIKey: get("OPENAI_API_KEY", ""), OpenAIModel: get("OPENAI_MODEL", "gpt-4o"),
		SessionCookieName: get("SESSION_COOKIE_NAME", "session_id"), SessionCookieSameSite: get("SESSION_COOKIE_SAMESITE", "strict"),
		SecretKey: get("SECRET_KEY", ""), OIDCIssuer: get("OIDC_ISSUER", ""), OIDCClientID: get("OIDC_CLIENT_ID", ""),
		OIDCClientSecret: get("OIDC_CLIENT_SECRET", ""), OIDCRedirectURI: get("OIDC_REDIRECT_URI", ""),
		OIDCTokenAuthMethod: get("OIDC_TOKEN_AUTH_METHOD", "client_secret_basic"),
		CORSOrigins:         get("CORS_ORIGINS", ""), TZ: strings.TrimSpace(get("TZ", "UTC")),
		StaticDir: get("STATIC_DIR", "static"), ListenAddress: get("LISTEN_ADDRESS", ":8000"), LogLevel: strings.ToUpper(get("LOG_LEVEL", "INFO"))}
	for _, f := range []struct {
		k string
		d int
		p *int
	}{
		{"WORKER_CONCURRENCY", 2, &c.WorkerConcurrency}, {"ROUTING_PLAN_PAGE_SIZE", 20, &c.RoutingPlanPageSize},
		{"MAX_IMAGE_BYTES", 20 * 1024 * 1024, &c.MaxImageBytes}, {"THUMBNAIL_WIDTH", 512, &c.ThumbnailWidth}, {"THUMBNAIL_HEIGHT", 512, &c.ThumbnailHeight},
	} {
		n, err := strconv.Atoi(get(f.k, strconv.Itoa(f.d)))
		if err != nil || n < 1 {
			return c, fmt.Errorf("%s must be a positive integer", f.k)
		}
		*f.p = n
	}
	if c.RoutingPlanPageSize > 100 {
		return c, errors.New("ROUTING_PLAN_PAGE_SIZE must be between 1 and 100")
	}
	for _, f := range []struct {
		k string
		d bool
		p *bool
	}{{"ALLOW_PRIVATE_SERVICE_URLS", false, &c.AllowPrivateServiceURLs}, {"SESSION_COOKIE_SECURE", false, &c.SessionCookieSecure}, {"RATELIMIT_ENABLED", true, &c.RateLimitEnabled}} {
		v, err := strconv.ParseBool(get(f.k, strconv.FormatBool(f.d)))
		if err != nil {
			return c, fmt.Errorf("invalid %s: %w", f.k, err)
		}
		*f.p = v
	}
	if strings.TrimSpace(get("REDIS_URL", "")) != "" {
		return c, errors.New("REDIS_URL has been removed; Go jobs run in this process without Redis")
	}
	if _, err := time.LoadLocation(c.TZ); err != nil {
		return c, fmt.Errorf("invalid TZ: %w", err)
	}
	if c.SessionCookieSameSite != "strict" && c.SessionCookieSameSite != "lax" && c.SessionCookieSameSite != "none" {
		return c, errors.New("invalid SESSION_COOKIE_SAMESITE")
	}
	switch c.LogLevel {
	case "DEBUG", "INFO", "WARNING", "ERROR", "CRITICAL":
	default:
		return c, errors.New("invalid LOG_LEVEL")
	}
	if c.OIDCIssuer != "" || c.OIDCClientID != "" || c.OIDCClientSecret != "" || c.OIDCRedirectURI != "" {
		if !c.OIDCConfigured() {
			return c, errors.New("incomplete OIDC configuration")
		}
		issuer, err := validateOIDCURL(c.OIDCIssuer)
		if err != nil {
			return c, fmt.Errorf("OIDC_ISSUER: %w", err)
		}
		redirect, err := validateOIDCURL(c.OIDCRedirectURI)
		if err != nil {
			return c, fmt.Errorf("OIDC_REDIRECT_URI: %w", err)
		}
		if issuer.RawQuery != "" || redirect.RawQuery != "" || redirect.Path != "/api/auth/oidc/callback" {
			return c, errors.New("OIDC_REDIRECT_URI must end at /api/auth/oidc/callback without query parameters")
		}
		if c.OIDCTokenAuthMethod != "client_secret_basic" && c.OIDCTokenAuthMethod != "client_secret_post" {
			return c, errors.New("unsupported OIDC_TOKEN_AUTH_METHOD")
		}
	}
	path, err := sqlitePath(c.DatabaseURL)
	if err != nil {
		return c, err
	}
	if c.SecretKey == "" {
		if path == ":memory:" {
			return c, errors.New("SECRET_KEY is required for an in-memory database")
		}
		keyPath := filepath.Join(filepath.Dir(path), ".secret_key")
		b, err := os.ReadFile(keyPath)
		if os.IsNotExist(err) {
			if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				return c, err
			}
			b = make([]byte, 32)
			if _, err = rand.Read(b); err != nil {
				return c, err
			}
			b = []byte(hex.EncodeToString(b))
			f, e := os.OpenFile(keyPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
			if os.IsExist(e) {
				b, err = os.ReadFile(keyPath)
			} else if e != nil {
				return c, e
			} else {
				_, err = f.Write(b)
				closeErr := f.Close()
				if err == nil {
					err = closeErr
				}
			}
		}
		if err != nil {
			return c, fmt.Errorf("persist SECRET_KEY: %w", err)
		}
		if err = os.Chmod(keyPath, 0600); err != nil {
			return c, err
		}
		c.SecretKey = strings.TrimSpace(string(b))
	}
	if len(c.SecretKey) < 32 {
		return c, errors.New("SECRET_KEY must be at least 32 characters and must not be a placeholder")
	}
	switch strings.ToLower(c.SecretKey) {
	case "change-me-in-production", "secret", "changeme", "insecure", "dev":
		return c, errors.New("weak SECRET_KEY")
	}
	return c, nil
}
func (c Config) OIDCConfigured() bool {
	return strings.TrimSpace(c.OIDCIssuer) != "" && strings.TrimSpace(c.OIDCClientID) != "" && strings.TrimSpace(c.OIDCClientSecret) != "" && strings.TrimSpace(c.OIDCRedirectURI) != ""
}
func validateOIDCURL(raw string) (*url.URL, error) {
	for _, r := range raw {
		if r > 127 || r <= 32 {
			return nil, errors.New("URL must be ASCII without whitespace")
		}
	}
	u, e := url.Parse(raw)
	if e != nil {
		return nil, e
	}
	if u.Hostname() == "" || u.User != nil || u.Fragment != "" || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, errors.New("URL must use HTTPS (HTTP allowed only on loopback)")
	}
	if u.Scheme == "http" && u.Hostname() != "localhost" && u.Hostname() != "127.0.0.1" && u.Hostname() != "::1" {
		return nil, errors.New("HTTP allowed only on loopback")
	}
	if p := u.Port(); p != "" {
		n, e := strconv.Atoi(p)
		if e != nil || n < 1 || n > 65535 {
			return nil, errors.New("invalid URL port")
		}
	}
	return u, nil
}
func sqlitePath(raw string) (string, error) {
	if !strings.HasPrefix(raw, "sqlite:///") {
		return "", errors.New("DATABASE_URL must use SQLite (sqlite:///...)")
	}
	p := strings.TrimPrefix(raw, "sqlite:///")
	if p == "" || strings.ContainsAny(p, "?\x00") {
		return "", errors.New("invalid SQLite path")
	}
	if p == ":memory:" {
		return p, nil
	}
	return filepath.FromSlash(p), nil
}
