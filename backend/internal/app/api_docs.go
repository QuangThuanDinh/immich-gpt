package app

import (
	"html/template"
	"log/slog"
	"net/http"
	"strings"
)

func (s *Server) RegisterAPIDocs() {
	s.HandlePublic("GET /openapi.json", s.openAPI)
	s.HandlePublic("GET /docs", s.apiDocs)
	s.HandlePublic("GET /redoc", s.apiDocs)
}

func (s *Server) openAPI(w http.ResponseWriter, r *http.Request) {
	paths := map[string]map[string]any{}
	for _, pattern := range s.Routes {
		method, path, ok := strings.Cut(pattern, " ")
		if !ok || !strings.HasPrefix(path, "/api/") {
			continue
		}
		if paths[path] == nil {
			paths[path] = map[string]any{}
		}
		operation := map[string]any{
			"summary": method + " " + path,
			"responses": map[string]any{
				"200":     map[string]string{"description": "Successful response"},
				"default": map[string]string{"description": "Error with a JSON detail field"},
			},
		}
		if !strings.HasPrefix(path, "/api/auth/oidc/") && path != "/api/health" {
			operation["security"] = []map[string][]string{{"session": {}}}
		}
		paths[path][strings.ToLower(method)] = operation
	}
	writeJSON(w, 200, map[string]any{
		"openapi": "3.0.3",
		"info": map[string]string{
			"title": "Immich GPT", "version": s.Config.AppVersion,
			"description": "Compact Go route index. Request and response types are defined in frontend/src/services/api.ts and frontend/src/types/index.ts.",
		},
		"paths": paths,
		"components": map[string]any{"securitySchemes": map[string]any{
			"session": map[string]string{"type": "apiKey", "in": "cookie", "name": s.Config.SessionCookieName},
		}},
	})
}

var docsTemplate = template.Must(template.New("docs").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width">
<title>Immich GPT API</title></head><body><h1>Immich GPT API {{.Version}}</h1>
<p>The Go route index requires no external scripts or runtime downloads.
<a href="/openapi.json">OpenAPI route index</a> · <a href="/">Application</a></p>
<p>Authenticated routes use the application's session cookie. Request and response
contracts are maintained in the frontend API client and types.</p>
<table><thead><tr><th>Route</th></tr></thead><tbody>
{{range .Routes}}<tr><td><code>{{.}}</code></td></tr>{{end}}
</tbody></table></body></html>`))

func (s *Server) apiDocs(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := docsTemplate.Execute(w, struct {
		Version string
		Routes  []string
	}{s.Config.AppVersion, s.Routes}); err != nil {
		slog.Error("API reference rendering failed", "error", err)
	}
}
