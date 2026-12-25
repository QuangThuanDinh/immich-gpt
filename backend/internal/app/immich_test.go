package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestImmichSearchCompatibilityAndQuickSyncRequirements(t *testing.T) {
	var paths []string
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		if strings.HasPrefix(r.URL.Path, "/api/search") {
			w.WriteHeader(404)
			return
		}
		writeJSON(w, 200, []any{map[string]any{"id": "old"}})
	}))
	defer remote.Close()
	client := &ImmichClient{HTTP: remote.Client(), BaseURL: remote.URL}
	items, err := client.ListAssets(context.Background(), 1, nil)
	if err != nil || len(items) != 1 || len(paths) != 3 {
		t.Fatal(items, err, paths)
	}
	paths = nil
	if _, err := client.ListAssets(context.Background(), 1, map[string]any{"createdBefore": "2026-10-01T00:00:00Z"}); err == nil || len(paths) != 2 {
		t.Fatal("quick sync silently used legacy listing", err, paths)
	}
}
func TestImmichAlbumCacheReleasedAndUploadWindow(t *testing.T) {
	var calls atomic.Int32
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		writeJSON(w, 200, map[string]any{"assets": []any{map[string]any{"id": "old", "createdAt": "2026-10-01T00:00:00Z"}, map[string]any{"id": "new", "createdAt": "2026-10-02T00:00:00Z"}}})
	}))
	defer remote.Close()
	client := &ImmichClient{HTTP: remote.Client(), BaseURL: remote.URL, albums: map[string][]map[string]any{}}
	after := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	before := after.Add(24 * time.Hour)
	for i := 0; i < 30; i++ {
		items, err := client.AlbumAssets(context.Background(), "album", 1, &after, &before)
		if err != nil || len(items) != 1 || items[0]["id"] != "new" {
			t.Fatal(items, err)
		}
		if _, err := client.AlbumAssets(context.Background(), "album", 2, &after, &before); err != nil {
			t.Fatal(err)
		}
		client.ReleaseAlbumAssets("album")
		if len(client.albums) != 0 {
			t.Fatal("album cache retained")
		}
	}
	if calls.Load() != 30 {
		t.Fatal("album cache redownloaded within iteration", calls.Load())
	}
}
func TestImmichResponseLimitAndRedirectRejected(t *testing.T) {
	targetCalled := atomic.Bool{}
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { targetCalled.Store(true) }))
	defer target.Close()
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, target.URL, 302)
			return
		}
		w.Write([]byte(strings.Repeat("x", 101)))
	}))
	defer remote.Close()
	client := &ImmichClient{HTTP: remote.Client(), BaseURL: remote.URL, APIKey: "secret"}
	if _, err := client.request(context.Background(), "GET", "/large", nil, 100); err == nil {
		t.Fatal("oversized remote response accepted")
	}
	var result json.RawMessage
	if err := client.Request(context.Background(), "GET", "/redirect", nil, &result); err == nil || targetCalled.Load() {
		t.Fatal("redirect leaked API key")
	}
	if err := client.Request(context.Background(), "GET", "//other.example", nil, nil); err == nil {
		t.Fatal("absolute URL accepted")
	}
}
