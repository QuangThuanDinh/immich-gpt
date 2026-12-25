package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"gorm.io/gorm"
)

type Server struct {
	DB     *gorm.DB
	Config Config
	Mux    *http.ServeMux
	HTTP   *http.Client
	Jobs   *JobManager
	Routes []string
}

func NewServer(db *gorm.DB, config Config) *Server {
	s := &Server{DB: db, Config: config, Mux: http.NewServeMux(), HTTP: &http.Client{Timeout: 120 * time.Second}}
	s.Jobs = NewJobManager(s)
	s.RegisterAuthRoutes()
	s.RegisterBasicRoutes()
	s.RegisterJobRoutes()
	s.RegisterRoutingRoutes()
	s.RegisterEvaluationRoutes()
	s.RegisterScheduleRoutes()
	s.HandlePublic("GET /health", s.health)
	s.HandlePublic("GET /api/health", s.health)
	s.RegisterAPIDocs()
	s.Mux.HandleFunc("/", s.static)
	return s
}

func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if value := recover(); value != nil {
				slog.Error("request panic", "method", r.Method, "path", r.URL.Path, "error", value)
				fail(w, http.StatusInternalServerError, "Internal server error")
			}
		}()
		if origin := r.Header.Get("Origin"); origin != "" {
			for _, allowed := range strings.Split(s.Config.CORSOrigins, ",") {
				if origin == strings.TrimSpace(allowed) {
					w.Header().Set("Access-Control-Allow-Origin", origin)
					w.Header().Set("Access-Control-Allow-Credentials", "true")
					w.Header().Add("Vary", "Origin")
					w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
					w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
					if r.Method == http.MethodOptions {
						w.WriteHeader(http.StatusNoContent)
						return
					}
					break
				}
			}
		}
		s.Mux.ServeHTTP(w, r)
	})
}

type userContextKey struct{}

func (s *Server) User(r *http.Request) *User {
	user, _ := r.Context().Value(userContextKey{}).(*User)
	return user
}

func (s *Server) HandlePublic(pattern string, handler http.HandlerFunc) {
	s.Routes = append(s.Routes, pattern)
	s.Mux.HandleFunc(pattern, handler)
}

func (s *Server) Handle(pattern string, handler http.HandlerFunc) {
	s.Routes = append(s.Routes, pattern)
	s.Mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		user, err := s.Authenticate(r)
		if err != nil {
			if !errors.Is(err, ErrUnauthorized) {
				slog.Error("session lookup failed", "error", err)
				fail(w, 500, "Could not verify session")
				return
			}
			fail(w, http.StatusUnauthorized, "Not authenticated")
			return
		}
		if !user.IsActive {
			fail(w, http.StatusForbidden, "This account is disabled.")
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			if !s.ValidRequestOrigin(r) {
				fail(w, http.StatusForbidden, "Cross-origin request rejected")
				return
			}
		}
		handler(w, r.WithContext(context.WithValue(r.Context(), userContextKey{}, user)))
	})
}

func (s *Server) HandleAdmin(pattern string, handler http.HandlerFunc) {
	s.Handle(pattern, func(w http.ResponseWriter, r *http.Request) {
		if s.User(r).Role != "admin" {
			fail(w, http.StatusForbidden, "Admin access required")
			return
		}
		handler(w, r)
	})
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	data, err := json.Marshal(value)
	if err != nil {
		slog.Error("response encoding failed", "error", err)
		http.Error(w, `{"detail":"Could not encode response"}`, 500)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if _, err := w.Write(data); err != nil {
		slog.Debug("response write failed", "error", err)
	}
}

func fail(w http.ResponseWriter, status int, detail string) {
	writeJSON(w, status, map[string]string{"detail": detail})
}

func decodeBody(r *http.Request, target any) error {
	reader := http.MaxBytesReader(nil, r.Body, 4*1024*1024)
	decoder := json.NewDecoder(reader)
	if err := decoder.Decode(target); err != nil {
		return err
	}
	var extra any
	if err := decoder.Decode(&extra); errors.Is(err, io.EOF) {
		return nil
	}
	return errors.New("request must contain one JSON value")
}

func queryInt(r *http.Request, name string, fallback, min, max int) (int, error) {
	raw := r.URL.Query().Get(name)
	if raw == "" {
		return fallback, nil
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value < min || value > max {
		return 0, errors.New(name + " is out of range")
	}
	return value, nil
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]string{"status": "ok", "version": s.Config.AppVersion})
}

func (s *Server) static(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/api" || strings.HasPrefix(r.URL.Path, "/api/") {
		fail(w, 404, "Not found")
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	root, err := filepath.Abs(s.Config.StaticDir)
	if err != nil {
		fail(w, 500, "Invalid static directory")
		return
	}
	relative := filepath.FromSlash(strings.TrimPrefix(r.URL.Path, "/"))
	candidate := filepath.Join(root, relative)
	if !filepath.IsLocal(relative) && relative != "." && relative != "" {
		fail(w, 404, "Not found")
		return
	}
	if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
		resolved, err := filepath.EvalSymlinks(candidate)
		if err != nil {
			fail(w, 404, "Not found")
			return
		}
		resolvedRoot, err := filepath.EvalSymlinks(root)
		if err != nil {
			fail(w, 404, "Not found")
			return
		}
		rel, err := filepath.Rel(resolvedRoot, resolved)
		if err != nil || !filepath.IsLocal(rel) {
			fail(w, 404, "Not found")
			return
		}
		http.ServeFile(w, r, resolved)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/assets/") {
		fail(w, 404, "Not found")
		return
	}
	index := filepath.Join(root, "index.html")
	if _, err := os.Stat(index); err != nil {
		fail(w, 404, "Frontend not built. Run npm run build in frontend.")
		return
	}
	http.ServeFile(w, r, index)
}
