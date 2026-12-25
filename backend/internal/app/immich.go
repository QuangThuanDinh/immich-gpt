package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

type RemoteError struct {
	Status  int
	Service string
	Message string
}

func (e *RemoteError) Error() string {
	return fmt.Sprintf("%s returned HTTP %d: %s", e.Service, e.Status, e.Message)
}

type ImmichClient struct {
	BaseURL  string
	APIKey   string
	HTTP     *http.Client
	MaxBytes int64
	mu       sync.Mutex
	albums   map[string][]map[string]any
}

func (s *Server) NewImmichClient(userID string) (*ImmichClient, error) {
	if userID == "" {
		return nil, errors.New("Immich client requires an owner")
	}
	base, err := s.GetSetting(userID, "immich_url")
	if err != nil {
		return nil, err
	}
	key, err := s.GetSetting(userID, "immich_api_key")
	if err != nil {
		return nil, err
	}
	if base == "" {
		base = s.Config.ImmichURL
	}
	if key == "" {
		key = s.Config.ImmichAPIKey
	} else {
		key, err = s.DecryptSecret(key)
		if err != nil {
			return nil, fmt.Errorf("decrypt Immich credentials: %w", err)
		}
	}
	if err := s.ValidateServiceURL(base); err != nil {
		return nil, err
	}
	if key == "" {
		return nil, errors.New("Immich API key is not configured")
	}
	return &ImmichClient{BaseURL: strings.TrimRight(base, "/"), APIKey: key, HTTP: s.HTTP, MaxBytes: int64(s.Config.MaxImageBytes), albums: map[string][]map[string]any{}}, nil
}

func waitRemote(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// Remote requests never follow redirects: a service must not forward its credentials elsewhere.
func remoteHTTP(client *http.Client) *http.Client {
	if client == nil {
		client = &http.Client{Timeout: 120 * time.Second}
	}
	copy := *client
	copy.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &copy
}

func readLimited(body io.Reader, limit int64) ([]byte, error) {
	if limit <= 0 {
		limit = 32 << 20
	}
	data, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("remote response exceeds %d bytes", limit)
	}
	return data, nil
}

func (c *ImmichClient) request(ctx context.Context, method, path string, payload any, limit int64) ([]byte, error) {
	if !strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//") {
		return nil, errors.New("Immich request requires a relative API path")
	}
	var data []byte
	var err error
	if payload != nil {
		data, err = json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		if len(data) > 4<<20 {
			return nil, errors.New("Immich request exceeds 4 MiB")
		}
	}
	attempts := 1
	if method == http.MethodGet {
		attempts = 4
	}
	for attempt := 0; attempt < attempts; attempt++ {
		req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, bytes.NewReader(data))
		if err != nil {
			return nil, err
		}
		req.Header.Set("x-api-key", c.APIKey)
		req.Header.Set("Accept", "application/json")
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := remoteHTTP(c.HTTP).Do(req)
		if err == nil {
			result, readErr := readLimited(resp.Body, limit)
			resp.Body.Close()
			if readErr != nil {
				return nil, readErr
			}
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				return result, nil
			}
			err = &RemoteError{Status: resp.StatusCode, Service: "Immich", Message: http.StatusText(resp.StatusCode)}
			if resp.StatusCode != 429 && resp.StatusCode != 502 && resp.StatusCode != 503 && resp.StatusCode != 504 {
				return nil, err
			}
		}
		if attempt == attempts-1 {
			return nil, err
		}
		if err := waitRemote(ctx, 500*time.Millisecond*time.Duration(1<<attempt)); err != nil {
			return nil, err
		}
	}
	return nil, errors.New("Immich retry limit reached")
}

func (c *ImmichClient) Request(ctx context.Context, method, path string, payload, result any) error {
	data, err := c.request(ctx, method, path, payload, 32<<20)
	if err != nil {
		return err
	}
	if result == nil || len(data) == 0 {
		return nil
	}
	if err := json.Unmarshal(data, result); err != nil {
		return fmt.Errorf("invalid Immich JSON: %w", err)
	}
	return nil
}

func remoteStatus(err error, status int) bool {
	var remote *RemoteError
	return errors.As(err, &remote) && remote.Status == status
}

func (c *ImmichClient) ListAssets(ctx context.Context, page int, filters map[string]any) ([]map[string]any, error) {
	body := map[string]any{"page": page, "size": 100, "withExif": true, "withArchived": true}
	for k, v := range filters {
		body[k] = v
	}
	var raw json.RawMessage
	err := c.Request(ctx, "POST", "/api/search/metadata", body, &raw)
	if remoteStatus(err, 404) {
		err = c.Request(ctx, "POST", "/api/search/assets", body, &raw)
	}
	if remoteStatus(err, 404) {
		if filters["createdAfter"] != nil || filters["createdBefore"] != nil {
			return nil, errors.New("Quick Sync requires Immich asset search API")
		}
		query := url.Values{"page": {fmt.Sprint(page)}, "size": {"100"}, "withExif": {"true"}}
		for _, k := range []string{"type", "isFavorite", "isArchived"} {
			if v, ok := filters[k]; ok {
				query.Set(k, fmt.Sprint(v))
			}
		}
		if filters["withDeleted"] == true {
			query.Set("isTrashed", "true")
		}
		err = c.Request(ctx, "GET", "/api/assets?"+query.Encode(), nil, &raw)
	}
	if err != nil {
		return nil, err
	}
	var items []map[string]any
	if len(raw) > 0 && raw[0] == '[' {
		err = json.Unmarshal(raw, &items)
		return items, err
	}
	var result struct {
		Items  []map[string]any `json:"items"`
		Assets struct {
			Items []map[string]any `json:"items"`
		} `json:"assets"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, err
	}
	if result.Items != nil {
		return result.Items, nil
	}
	return result.Assets.Items, nil
}

func (c *ImmichClient) AlbumAssets(ctx context.Context, id string, page int, after, before *time.Time) ([]map[string]any, error) {
	c.mu.Lock()
	items, ok := c.albums[id]
	c.mu.Unlock()
	if !ok {
		var result struct {
			Assets []map[string]any `json:"assets"`
		}
		if err := c.Request(ctx, "GET", "/api/albums/"+url.PathEscape(id)+"?withoutAssets=false", nil, &result); err != nil {
			return nil, err
		}
		items = result.Assets
		c.mu.Lock()
		c.albums[id] = items
		c.mu.Unlock()
	}
	if after != nil || before != nil {
		filtered := make([]map[string]any, 0)
		for _, item := range items {
			created := parseRemoteTime(item["createdAt"])
			if created == nil || after != nil && !created.After(*after) || before != nil && created.After(*before) {
				continue
			}
			filtered = append(filtered, item)
		}
		items = filtered
	}
	start := (page - 1) * 100
	if start >= len(items) {
		return []map[string]any{}, nil
	}
	end := start + 100
	if end > len(items) {
		end = len(items)
	}
	return items[start:end], nil
}

func (c *ImmichClient) ReleaseAlbumAssets(id string) {
	c.mu.Lock()
	delete(c.albums, id)
	c.mu.Unlock()
}
func (c *ImmichClient) Thumbnail(ctx context.Context, id, size string) ([]byte, error) {
	if size != "thumbnail" && size != "preview" {
		return nil, errors.New("invalid thumbnail size")
	}
	return c.request(ctx, "GET", "/api/assets/"+url.PathEscape(id)+"/thumbnail?size="+size, nil, c.MaxBytes)
}
func (s *Server) ImmichClientForCredentials(rawURL, key string) (*ImmichClient, error) {
	if err := s.ValidateServiceURL(rawURL); err != nil {
		return nil, err
	}
	if key == "" {
		return nil, errors.New("Immich API key is required")
	}
	return &ImmichClient{BaseURL: strings.TrimRight(rawURL, "/"), APIKey: key, HTTP: s.HTTP, MaxBytes: int64(s.Config.MaxImageBytes), albums: map[string][]map[string]any{}}, nil
}
func (c *ImmichClient) PersonThumbnail(ctx context.Context, id string) ([]byte, error) {
	return c.request(ctx, "GET", "/api/people/"+url.PathEscape(id)+"/thumbnail", nil, c.MaxBytes)
}
func (c *ImmichClient) Connectivity(ctx context.Context) (map[string]any, error) {
	var ping any
	if err := c.Request(ctx, "GET", "/api/server/ping", nil, &ping); err != nil {
		return nil, err
	}
	var info map[string]any
	if err := c.Request(ctx, "GET", "/api/server/about", nil, &info); err != nil {
		return nil, err
	}
	return map[string]any{"connected": true, "info": info}, nil
}
func (c *ImmichClient) AssetCount(ctx context.Context) (int, error) {
	var count struct {
		Total int `json:"total"`
	}
	err := c.Request(ctx, "GET", "/api/assets/statistics", nil, &count)
	return count.Total, err
}
func parseRemoteTime(value any) *time.Time {
	text, ok := value.(string)
	if !ok || text == "" {
		return nil
	}
	for _, format := range []string{time.RFC3339Nano, "2006-01-02T15:04:05.999999", "2006-01-02T15:04:05", "2006-01-02 15:04:05"} {
		if parsed, err := time.Parse(format, text); err == nil {
			return &parsed
		}
	}
	return nil
}
func stringValue(value any) string {
	if v, ok := value.(string); ok {
		return v
	}
	return ""
}
func stringPointer(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}
func pointerString(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}
