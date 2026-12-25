package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestProviderAzureAndOpenRouterConfiguration(t *testing.T) {
	s := workerTestServer(t)
	key, err := s.EncryptSecret("api-key")
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name, base, version, deploy, endpoint string
		invalid                               bool
	}{
		{"azure v1", "https://resource.openai.azure.com", "", "deployment", "https://resource.openai.azure.com/openai/v1/chat/completions", false},
		{"azure full v1", "https://resource.openai.azure.com/openai/v1", "", "deployment", "https://resource.openai.azure.com/openai/v1/chat/completions", false},
		{"versioned", "https://resource.openai.azure.com", "2024-06-01", "deployment", "https://resource.openai.azure.com/openai/deployments/deployment/chat/completions?api-version=2024-06-01", false},
		{"bad azure path", "https://resource.openai.azure.com/something", "", "deployment", "", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			client, err := s.NewAIClient(ProviderConfig{ProviderName: "openai", APIKeyEncrypted: &key, BaseURL: &test.base, ExtraConfigJSON: jsonBytes(map[string]any{"azure_api_version": test.version, "azure_deployment": test.deploy})})
			if test.invalid {
				if err == nil {
					t.Fatal("invalid URL accepted")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if actual := client.endpoint("/chat/completions"); actual != test.endpoint {
				t.Fatalf("endpoint %s", actual)
			}
		})
	}
	base := "https://custom.example/api/v1?key=secret"
	if _, err := s.NewAIClient(ProviderConfig{ProviderName: "openrouter", APIKeyEncrypted: &key, BaseURL: &base}); err == nil {
		t.Fatal("provider query accepted")
	}
}
func TestProviderCompatibilityRetriesAndJSONFences(t *testing.T) {
	var calls atomic.Int32
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Error(err)
		}
		switch calls.Add(1) {
		case 1:
			writeJSON(w, 400, map[string]any{"error": map[string]any{"message": "Unsupported max_tokens; use max_completion_tokens"}})
		case 2:
			if payload["max_tokens"] != nil || payload["max_completion_tokens"] != float64(4096) {
				t.Error("token compatibility not applied")
			}
			writeJSON(w, 400, map[string]any{"error": map[string]any{"message": "temperature unsupported; only the default"}})
		default:
			if payload["temperature"] != nil {
				t.Error("temperature not removed")
			}
			writeJSON(w, 200, map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": "```json\n{\"review_required\":true}\n```"}}}})
		}
	}))
	defer remote.Close()
	client := &AIClient{HTTP: remote.Client(), BaseURL: remote.URL, Provider: "openai", Model: "model"}
	result, err := client.Classify(context.Background(), []AIMessage{{Role: "user", Content: "JSON please"}}, nil)
	if err != nil || result["review_required"] != true || calls.Load() != 3 {
		t.Fatal(result, err, calls.Load())
	}
}
func TestProviderRedirectAndMalformedResponsesAreErrors(t *testing.T) {
	var leaked atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { leaked.Store(true); w.Write([]byte(`{"data":[]}`)) }))
	defer target.Close()
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, target.URL, 302) }))
	defer redirect.Close()
	client := &AIClient{HTTP: redirect.Client(), BaseURL: redirect.URL, APIKey: "secret", Provider: "openai"}
	if _, err := client.Models(context.Background()); err == nil || leaked.Load() {
		t.Fatal("redirect forwarded credentials")
	}
	for _, text := range []string{"", "[]", "null", "not JSON"} {
		if _, err := parseAIJSON(text); err == nil {
			t.Fatal("malformed provider JSON accepted", text)
		}
	}
}
func TestProviderModelsAndOllamaImagePayload(t *testing.T) {
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tags":
			writeJSON(w, 200, map[string]any{"models": []any{map[string]any{"name": "llava", "model": "llava:latest"}}})
		case "/v1/chat/completions":
			var payload map[string]any
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Error(err)
			}
			text := string(jsonBytes(payload))
			if !strings.Contains(text, "data:image/jpeg;base64,AA==") || strings.Contains(text, `"detail"`) {
				t.Error("incorrect Ollama image format")
			}
			writeJSON(w, 200, map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": `{"review_required":true}`}}}})
		default:
			t.Error(r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer remote.Close()
	client := &AIClient{HTTP: remote.Client(), BaseURL: remote.URL, Provider: "ollama", Model: "llava"}
	models, err := client.Models(context.Background())
	if err != nil || len(models) != 1 || models[0].ID != "llava:latest" {
		t.Fatal(models, err)
	}
	_, err = client.Classify(context.Background(), []AIMessage{{Role: "user", Content: "Return JSON"}}, &ImagePayload{DataURL: "data:image/jpeg;base64,AA==", Detail: "high"})
	if err != nil {
		t.Fatal(err)
	}
}
