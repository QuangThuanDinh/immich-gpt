package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"gorm.io/gorm"
)

type ProviderModel struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}
type AIClient struct {
	HTTP                                                            *http.Client
	BaseURL, APIKey, Model, Provider, AzureVersion, AzureDeployment string
}
type AIMessage struct {
	Role    string `json:"role"`
	Content any    `json:"content"`
}

func (s *Server) ProviderForUser(userID string) (*AIClient, error) {
	var config ProviderConfig
	err := s.DB.Where("user_id = ? AND enabled = ?", userID, true).Order("is_default DESC").Order("created_at ASC").First(&config).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		if s.Config.OpenAIAPIKey == "" {
			return nil, errors.New("No AI provider configured. Set OPENAI_API_KEY or configure a provider.")
		}
		return &AIClient{HTTP: s.HTTP, BaseURL: "https://api.openai.com/v1", APIKey: s.Config.OpenAIAPIKey, Model: s.Config.OpenAIModel, Provider: "openai"}, nil
	}
	if err != nil {
		return nil, err
	}
	return s.NewAIClient(config)
}

func (s *Server) NewAIClient(config ProviderConfig) (*AIClient, error) {
	key, err := s.DecryptSecret(pointerString(config.APIKeyEncrypted))
	if err != nil {
		return nil, fmt.Errorf("decrypt provider credentials: %w", err)
	}
	client := &AIClient{HTTP: s.HTTP, APIKey: key, Model: pointerString(config.ModelName), BaseURL: pointerString(config.BaseURL), Provider: config.ProviderName}
	var extra map[string]any
	if len(config.ExtraConfigJSON) > 0 {
		if err := json.Unmarshal(config.ExtraConfigJSON, &extra); err != nil {
			return nil, err
		}
		if timeout, ok := extra["timeout"]; ok {
			seconds := numberValue(timeout)
			if seconds <= 0 {
				return nil, errors.New("provider timeout must be positive")
			}
			client.HTTP = remoteHTTP(s.HTTP)
			client.HTTP.Timeout = time.Duration(seconds * float64(time.Second))
		}
	}
	client.AzureVersion = stringValue(extra["azure_api_version"])
	client.AzureDeployment = stringValue(extra["azure_deployment"])
	if model := stringValue(extra["model_name"]); model != "" {
		client.Model = model
	}
	switch client.Provider {
	case "openai", "azure", "azure_openai":
		if client.BaseURL == "" {
			client.BaseURL = "https://api.openai.com/v1"
		}
		if client.Model == "" {
			client.Model = "gpt-4o"
		}
		if client.Provider != "openai" || client.AzureVersion != "" || client.AzureDeployment != "" {
			if key == "" || pointerString(config.BaseURL) == "" || client.AzureDeployment == "" {
				return nil, errors.New("Azure OpenAI requires an API key, Base URL and Deployment")
			}
			u, err := url.Parse(client.BaseURL)
			if err != nil {
				return nil, err
			}
			if u.RawQuery != "" || u.Fragment != "" || strings.TrimRight(u.Path, "/") != "" && strings.TrimRight(u.Path, "/") != "/openai/v1" {
				return nil, errors.New("Azure Base URL must be a resource origin or end with /openai/v1")
			}
			client.BaseURL = u.Scheme + "://" + u.Host
			client.Model = client.AzureDeployment
			if client.AzureVersion == "" {
				client.BaseURL += "/openai/v1"
			}
		}
	case "openrouter":
		if client.BaseURL == "" {
			client.BaseURL = "https://openrouter.ai/api/v1"
		}
		if client.Model == "" {
			client.Model = "openai/gpt-4o"
		}
	case "ollama":
		if client.BaseURL == "" {
			client.BaseURL = "http://localhost:11434"
		}
		if client.Model == "" {
			client.Model = "llava"
		}
	default:
		return nil, fmt.Errorf("unsupported AI provider: %s", client.Provider)
	}
	if err := s.ValidateServiceURL(client.BaseURL); err != nil {
		return nil, err
	}
	u, err := url.Parse(client.BaseURL)
	if err != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("provider Base URL cannot contain a query or fragment")
	}
	client.BaseURL = strings.TrimRight(client.BaseURL, "/")
	return client, nil
}

func (c *AIClient) endpoint(path string) string {
	base := c.BaseURL
	if c.AzureVersion != "" {
		if path == "/chat/completions" {
			return base + "/openai/deployments/" + url.PathEscape(c.AzureDeployment) + path + "?api-version=" + url.QueryEscape(c.AzureVersion)
		}
		return base + "/openai" + path + "?api-version=" + url.QueryEscape(c.AzureVersion)
	}
	if c.Provider == "ollama" && !strings.HasSuffix(base, "/v1") && path != "/api/tags" {
		base += "/v1"
	}
	return base + path
}

func (c *AIClient) request(ctx context.Context, method, path string, payload any, result any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	if len(data) > 32<<20 {
		return errors.New("provider request exceeds 32 MiB")
	}
	for attempt := 0; attempt < 4; attempt++ {
		req, err := http.NewRequestWithContext(ctx, method, c.endpoint(path), bytes.NewReader(data))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		if c.APIKey != "" {
			if c.AzureVersion != "" || c.AzureDeployment != "" {
				req.Header.Set("api-key", c.APIKey)
			} else {
				req.Header.Set("Authorization", "Bearer "+c.APIKey)
			}
		}
		if c.Provider == "openrouter" {
			req.Header.Set("X-OpenRouter-Title", "immich-gpt")
			req.Header.Set("HTTP-Referer", "https://github.com/titatom/immich-gpt")
		}
		resp, err := remoteHTTP(c.HTTP).Do(req)
		if err == nil {
			body, readErr := readLimited(resp.Body, 8<<20)
			resp.Body.Close()
			if readErr != nil {
				return readErr
			}
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				if result == nil {
					return nil
				}
				if err := json.Unmarshal(body, result); err != nil {
					return fmt.Errorf("invalid provider response: %w", err)
				}
				return nil
			}
			message := http.StatusText(resp.StatusCode)
			// Compatibility diagnostics must be available without retaining upstream request data.
			var detail struct {
				Error struct {
					Message string `json:"message"`
				} `json:"error"`
			}
			if json.Unmarshal(body, &detail) == nil && detail.Error.Message != "" {
				message = detail.Error.Message
			}
			err = &RemoteError{Status: resp.StatusCode, Service: "AI provider", Message: message}
			if resp.StatusCode != 429 && resp.StatusCode < 500 {
				return err
			}
		}
		if attempt == 3 {
			return err
		}
		if err := waitRemote(ctx, time.Duration(1<<attempt)*500*time.Millisecond); err != nil {
			return err
		}
	}
	return errors.New("provider retries exhausted")
}

func (c *AIClient) Models(ctx context.Context) ([]ProviderModel, error) {
	if c.Provider == "ollama" {
		var response struct {
			Models []struct {
				Name  string `json:"name"`
				Model string `json:"model"`
			} `json:"models"`
		}
		if err := c.request(ctx, "GET", "/api/tags", nil, &response); err != nil {
			return nil, err
		}
		models := make([]ProviderModel, 0, len(response.Models))
		for _, model := range response.Models {
			id := model.Model
			if id == "" {
				id = model.Name
			}
			models = append(models, ProviderModel{ID: id, Name: model.Name})
		}
		return models, nil
	}
	var response struct {
		Data []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"data"`
	}
	if err := c.request(ctx, "GET", "/models", nil, &response); err != nil {
		return nil, err
	}
	models := make([]ProviderModel, 0, len(response.Data))
	for _, model := range response.Data {
		name := model.Name
		if name == "" {
			name = model.ID
		}
		models = append(models, ProviderModel{ID: model.ID, Name: name})
	}
	return models, nil
}
func (c *AIClient) Health(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if c.AzureDeployment != "" {
		var response any
		request := map[string]any{"model": c.Model, "messages": []AIMessage{{Role: "user", Content: "Reply OK"}}, "max_tokens": 16}
		err := c.request(ctx, "POST", "/chat/completions", request, &response)
		if err != nil && strings.Contains(err.Error(), "max_completion_tokens") {
			delete(request, "max_tokens")
			request["max_completion_tokens"] = 16
			return c.request(ctx, "POST", "/chat/completions", request, &response)
		}
		return err
	}
	if c.Provider == "openrouter" && c.BaseURL == "https://openrouter.ai/api/v1" {
		return c.request(ctx, "GET", "/key", nil, nil)
	}
	_, err := c.Models(ctx)
	return err
}

func parseAIJSON(text string) (map[string]any, error) {
	text = strings.TrimSpace(text)
	if strings.HasPrefix(text, "```") {
		text = strings.TrimPrefix(text, "```")
		if i := strings.IndexByte(text, '\n'); i >= 0 && (strings.TrimSpace(text[:i]) == "json" || strings.TrimSpace(text[:i]) == "") {
			text = text[i+1:]
		}
		text = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(text), "```"))
	}
	var value map[string]any
	if err := json.Unmarshal([]byte(text), &value); err != nil {
		return nil, fmt.Errorf("invalid JSON from provider: %w", err)
	}
	if value == nil {
		return nil, errors.New("provider returned no JSON object")
	}
	return value, nil
}

func (c *AIClient) Classify(ctx context.Context, messages []AIMessage, image *ImagePayload) (map[string]any, error) {
	msgs := append([]AIMessage(nil), messages...)
	if image != nil && image.DataURL != "" {
		for i := len(msgs) - 1; i >= 0; i-- {
			if msgs[i].Role != "user" {
				continue
			}
			var content []any
			if text, ok := msgs[i].Content.(string); ok {
				content = []any{map[string]any{"type": "text", "text": text}}
			} else if parts, ok := msgs[i].Content.([]any); ok {
				content = append(content, parts...)
			} else {
				return nil, errors.New("invalid AI message content")
			}
			imageURL := map[string]any{"url": image.DataURL}
			if c.Provider != "ollama" {
				detail := image.Detail
				if detail == "" {
					detail = "low"
				}
				imageURL["detail"] = detail
			}
			content = append(content, map[string]any{"type": "image_url", "image_url": imageURL})
			msgs[i].Content = content
			break
		}
	}
	request := map[string]any{"model": c.Model, "messages": msgs, "response_format": map[string]string{"type": "json_object"}, "temperature": 0.2, "max_tokens": 4096}
	if c.Provider == "openrouter" && c.BaseURL != "https://openrouter.ai/api/v1" {
		delete(request, "temperature")
	}
	if c.Provider == "ollama" {
		request["stream"] = false
		request["max_tokens"] = 1024
	}
	for attempt := 0; attempt < 3; attempt++ {
		var response struct {
			Choices []struct {
				Message struct {
					Content string `json:"content"`
				} `json:"message"`
				FinishReason string `json:"finish_reason"`
			} `json:"choices"`
		}
		err := c.request(ctx, "POST", "/chat/completions", request, &response)
		if err != nil {
			text := strings.ToLower(err.Error())
			changed := false
			if strings.Contains(text, "max_tokens") && strings.Contains(text, "max_completion_tokens") {
				if _, ok := request["max_tokens"]; ok {
					delete(request, "max_tokens")
					request["max_completion_tokens"] = 4096
					changed = true
				}
			}
			if strings.Contains(text, "temperature") && (strings.Contains(text, "unsupported") || strings.Contains(text, "only the default")) {
				if _, ok := request["temperature"]; ok {
					delete(request, "temperature")
					changed = true
				}
				if c.Provider == "openrouter" && (strings.Contains(text, "unsupported") || strings.Contains(text, "doesn't support")) && (strings.Contains(text, "response_format") || strings.Contains(text, "json_object")) {
					if _, ok := request["response_format"]; ok {
						delete(request, "response_format")
						changed = true
					}
				}
			}
			if changed {
				continue
			}
			return nil, err
		}
		if len(response.Choices) == 0 {
			return nil, errors.New("provider response has no choices")
		}
		if response.Choices[0].Message.Content == "" && response.Choices[0].FinishReason == "length" {
			return nil, errors.New("provider exhausted completion budget before returning content")
		}
		return parseAIJSON(response.Choices[0].Message.Content)
	}
	return nil, errors.New("provider compatibility retries exhausted")
}
