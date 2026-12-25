package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func basicFixture(t *testing.T) (*Server, User, User) {
	t.Helper()
	config := Config{DatabaseURL: "sqlite:///:memory:", SecretKey: strings.Repeat("s", 64), AllowPrivateServiceURLs: true, TZ: "UTC", WorkerConcurrency: 2}
	db, err := OpenDB(config)
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := sqlDB.Close(); err != nil {
			t.Error(err)
		}
	})
	first := User{ID: newID(), Username: "first", Role: "admin", IsActive: true}
	second := User{ID: newID(), Username: "second", Role: "user", IsActive: true}
	for _, user := range []User{first, second} {
		if err := db.Create(&user).Error; err != nil {
			t.Fatal(err)
		}
	}
	return &Server{DB: db, Config: config, HTTP: &http.Client{Timeout: time.Second}}, first, second
}

func basicRequest(method, path, body string, user *User) *http.Request {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	return r.WithContext(context.WithValue(r.Context(), userContextKey{}, user))
}

func TestAssetsPreserveJSONAndUserIsolation(t *testing.T) {
	s, first, second := basicFixture(t)
	filename := "holiday.jpg"
	asset := Asset{ID: newID(), UserID: first.ID, ImmichID: "immich-asset", OriginalFilename: &filename, TagsJSON: json.RawMessage(`["travel"]`), PeopleJSON: json.RawMessage(`[]`)}
	if err := s.DB.Create(&asset).Error; err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	s.listAssets(response, basicRequest("GET", "/api/assets?q=holiday", "", &first))
	if response.Code != 200 {
		t.Fatal(response.Body.String())
	}
	var rows []struct {
		ID   string   `json:"id"`
		Tags []string `json:"tags"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &rows); err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].ID != asset.ID || len(rows[0].Tags) != 1 || rows[0].Tags[0] != "travel" {
		t.Fatalf("unexpected asset response: %s", response.Body.String())
	}
	r := basicRequest("GET", "/api/assets/"+asset.ID, "", &second)
	r.SetPathValue("asset_id", asset.ID)
	response = httptest.NewRecorder()
	s.getAsset(response, r)
	if response.Code != 404 {
		t.Fatalf("other user's asset visible: %d", response.Code)
	}
	response = httptest.NewRecorder()
	s.countAssets(response, basicRequest("GET", "/api/assets/count", "", &second))
	if response.Code != 200 || !strings.Contains(response.Body.String(), `"count":0`) {
		t.Fatalf("other user's count visible: %s", response.Body.String())
	}
}

func TestProviderUpdatePreservesEncryptedKeyAndOtherUserDefault(t *testing.T) {
	s, first, second := basicFixture(t)
	for _, user := range []User{first, second} {
		response := httptest.NewRecorder()
		s.saveProvider(response, basicRequest("POST", "/api/settings/providers", `{"provider_name":"openai","enabled":true,"is_default":true,"api_key":"original-key"}`, &user))
		if response.Code != 200 {
			t.Fatal(response.Body.String())
		}
		if strings.Contains(response.Body.String(), "original-key") || strings.Contains(response.Body.String(), "enc:v1:") {
			t.Fatal("provider response exposes stored credentials")
		}
	}
	response := httptest.NewRecorder()
	s.saveProvider(response, basicRequest("POST", "/api/settings/providers", `{"provider_name":"openai","enabled":true,"is_default":true,"api_key":"","model_name":"new-model"}`, &first))
	if response.Code != 200 {
		t.Fatal(response.Body.String())
	}
	var row ProviderConfig
	if err := s.DB.Where("user_id = ?", first.ID).First(&row).Error; err != nil {
		t.Fatal(err)
	}
	key, err := s.DecryptSecret(optionalString(row.APIKeyEncrypted))
	if err != nil || key != "original-key" {
		t.Fatalf("existing secret lost: %q %v", key, err)
	}
	row = ProviderConfig{}
	if err := s.DB.Where("user_id = ?", second.ID).First(&row).Error; err != nil {
		t.Fatal(err)
	}
	if !row.IsDefault {
		t.Fatal("another user's default provider changed")
	}
}

func TestStaticServingKeepsSPARoutesAndRejectsTraversal(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "index.html"), []byte("<html>React</html>"), 0600); err != nil {
		t.Fatal(err)
	}
	s := &Server{Config: Config{StaticDir: root}}
	for _, test := range []struct {
		path string
		code int
	}{{"/routing/plans", 200}, {"/api/missing", 404}, {"/assets/missing.js", 404}, {"/../private.txt", 404}} {
		t.Run(test.path, func(t *testing.T) {
			response := httptest.NewRecorder()
			s.static(response, httptest.NewRequest("GET", test.path, nil))
			if response.Code != test.code {
				t.Fatalf("got %d: %s", response.Code, response.Body.String())
			}
		})
	}
}

func TestRotatingLogClosesAndBoundsArchives(t *testing.T) {
	path := filepath.Join(t.TempDir(), "immich-gpt.log")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	writer := &rotatingLog{path: path, file: file}
	t.Cleanup(func() {
		if err := writer.file.Close(); err != nil {
			t.Error(err)
		}
	})
	for i := 0; i < 8; i++ {
		writer.size = 10 * 1024 * 1024
		if _, err := writer.Write([]byte("rotate\n")); err != nil {
			t.Fatal(err)
		}
	}
	var wait sync.WaitGroup
	for i := 0; i < 8; i++ {
		wait.Add(1)
		go func() {
			defer wait.Done()
			for j := 0; j < 10; j++ {
				if _, err := writer.Write([]byte("concurrent\n")); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	wait.Wait()
	files, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 6 {
		t.Fatalf("log archives grew beyond limit: %d", len(files))
	}
}
