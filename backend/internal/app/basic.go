package app

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"gorm.io/gorm"
)

func (s *Server) RegisterBasicRoutes() {
	s.Handle("GET /api/assets", s.listAssets)
	s.Handle("GET /api/assets/count", s.countAssets)
	s.Handle("GET /api/assets/ids", s.assetIDs)
	s.Handle("GET /api/assets/{asset_id}", s.getAsset)
	s.Handle("POST /api/assets/{asset_id}/refresh", s.refreshAsset)
	s.Handle("GET /api/thumbnails/{asset_id}", s.thumbnail)
	s.Handle("GET /api/thumbnails/immich/{immich_id}", s.thumbnail)
	s.Handle("GET /api/thumbnails/{asset_id}/people/{person_id}", s.personThumbnail)
	s.Handle("GET /api/albums", s.albums)
	s.Handle("GET /api/audit-logs", s.auditLogs)
	s.Handle("GET /api/audit-logs/count", s.auditCount)
	s.Handle("GET /api/audit-logs/{log_id}", s.auditLog)
	s.Handle("GET /api/settings/runtime", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]string{"timezone": s.Config.TZ})
	})
	s.Handle("GET /api/settings/immich", s.immichSettings)
	s.Handle("POST /api/settings/immich", s.saveImmich)
	s.Handle("POST /api/settings/immich/test", s.testImmich)
	s.Handle("GET /api/settings/routing", s.routingPreferences)
	s.Handle("POST /api/settings/routing", s.saveRoutingPreferences)
	s.Handle("GET /api/settings/providers", s.providers)
	s.Handle("POST /api/settings/providers", s.saveProvider)
	s.Handle("DELETE /api/settings/providers/{provider_name}", s.deleteProvider)
	s.Handle("GET /api/settings/providers/{provider_name}/test", s.testProvider)
	s.Handle("POST /api/settings/providers/{provider_name}/test", s.testProvider)
	s.Handle("GET /api/settings/providers/{provider_name}/models", s.providerModels)
	s.Handle("POST /api/settings/providers/{provider_name}/models", s.providerModels)
}

func dbFailure(w http.ResponseWriter, err error) {
	slog.Error("database operation failed", "error", err)
	fail(w, 500, "Database operation failed")
}

func assetOut(a Asset) map[string]any {
	return map[string]any{
		"id": a.ID, "immich_id": a.ImmichID, "original_filename": a.OriginalFilename,
		"file_created_at": a.FileCreatedAt, "asset_type": a.AssetType, "mime_type": a.MimeType,
		"city": a.City, "country": a.Country, "camera_make": a.CameraMake, "camera_model": a.CameraModel,
		"description": a.Description, "tags": a.TagsJSON, "people": a.PeopleJSON, "faces": a.FacesJSON,
		"album_ids": a.AlbumIDsJSON, "is_favorite": a.IsFavorite, "is_archived": a.IsArchived,
		"is_external_library": a.IsExternalLibrary, "synced_at": a.SyncedAt, "created_at": a.CreatedAt,
	}
}

func (s *Server) assetQuery(r *http.Request) *gorm.DB {
	query := s.DB.WithContext(r.Context()).Model(&Asset{}).Where("user_id = ?", s.User(r).ID)
	if assetType := r.URL.Query().Get("asset_type"); assetType != "" {
		query = query.Where("asset_type = ?", assetType)
	}
	if search := r.URL.Query().Get("q"); search != "" {
		like := "%" + search + "%"
		query = query.Where("(immich_id LIKE ? OR original_filename LIKE ? OR description LIKE ? OR city LIKE ? OR country LIKE ?)", like, like, like, like, like)
	}
	return query
}

func pageValues(w http.ResponseWriter, r *http.Request) (page, size int, ok bool) {
	page, err := queryInt(r, "page", 1, 1, 1_000_000)
	if err != nil {
		fail(w, 422, err.Error())
		return 0, 0, false
	}
	size, err = queryInt(r, "page_size", 50, 1, 1000)
	if err != nil {
		fail(w, 422, err.Error())
		return 0, 0, false
	}
	return page, size, true
}

func (s *Server) listAssets(w http.ResponseWriter, r *http.Request) {
	page, size, ok := pageValues(w, r)
	if !ok {
		return
	}
	column := map[string]string{"date": "file_created_at", "filename": "original_filename", "location": "city", "tags": "tags_json", "type": "asset_type"}[r.URL.Query().Get("sort")]
	if column == "" {
		column = "file_created_at"
	}
	direction := " DESC"
	if r.URL.Query().Get("dir") == "asc" {
		direction = " ASC"
	}
	rows := []Asset{}
	if err := s.assetQuery(r).Order(column + direction).Order("id ASC").Offset((page - 1) * size).Limit(size).Find(&rows).Error; err != nil {
		dbFailure(w, err)
		return
	}
	out := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		out = append(out, assetOut(row))
	}
	writeJSON(w, 200, out)
}

func (s *Server) countAssets(w http.ResponseWriter, r *http.Request) {
	var count int64
	if err := s.assetQuery(r).Count(&count).Error; err != nil {
		dbFailure(w, err)
		return
	}
	writeJSON(w, 200, map[string]int64{"count": count})
}

func (s *Server) assetIDs(w http.ResponseWriter, r *http.Request) {
	ids := []string{}
	if err := s.assetQuery(r).Order("file_created_at DESC").Pluck("id", &ids).Error; err != nil {
		dbFailure(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"ids": ids})
}

func (s *Server) ownedAsset(w http.ResponseWriter, r *http.Request, allowImmich bool) (*Asset, bool) {
	id := r.PathValue("asset_id")
	if id == "" {
		id = r.PathValue("immich_id")
	}
	query := s.DB.WithContext(r.Context()).Where("user_id = ?", s.User(r).ID)
	if r.PathValue("immich_id") != "" {
		query = query.Where("immich_id = ?", id)
	} else if allowImmich {
		query = query.Where("(id = ? OR immich_id = ?)", id, id)
	} else {
		query = query.Where("id = ?", id)
	}
	var asset Asset
	err := query.First(&asset).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		fail(w, 404, "Asset not found")
		return nil, false
	}
	if err != nil {
		dbFailure(w, err)
		return nil, false
	}
	return &asset, true
}

func (s *Server) getAsset(w http.ResponseWriter, r *http.Request) {
	if asset, ok := s.ownedAsset(w, r, false); ok {
		writeJSON(w, 200, assetOut(*asset))
	}
}

func (s *Server) refreshAsset(w http.ResponseWriter, r *http.Request) {
	asset, ok := s.ownedAsset(w, r, false)
	if !ok {
		return
	}
	refreshed, err := s.RefreshAsset(r.Context(), s.User(r).ID, asset.ImmichID)
	if err != nil {
		fail(w, 502, "Could not refresh asset metadata from Immich: "+err.Error())
		return
	}
	writeJSON(w, 200, assetOut(*refreshed))
}

func imageResponse(w http.ResponseWriter, data []byte) {
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "private, max-age=3600")
	w.WriteHeader(200)
	if _, err := w.Write(data); err != nil {
		slog.Debug("thumbnail response interrupted", "error", err)
	}
}

func (s *Server) thumbnail(w http.ResponseWriter, r *http.Request) {
	asset, ok := s.ownedAsset(w, r, true)
	if !ok {
		return
	}
	size := r.URL.Query().Get("size")
	if size == "" {
		size = "thumbnail"
	}
	if size != "thumbnail" && size != "preview" {
		fail(w, 422, "size must be thumbnail or preview")
		return
	}
	client, err := s.NewImmichClient(s.User(r).ID)
	if err != nil {
		fail(w, 502, err.Error())
		return
	}
	data, err := client.Thumbnail(r.Context(), asset.ImmichID, size)
	if err != nil {
		fail(w, 502, "Could not fetch thumbnail from Immich: "+err.Error())
		return
	}
	imageResponse(w, data)
}

func (s *Server) personThumbnail(w http.ResponseWriter, r *http.Request) {
	asset, ok := s.ownedAsset(w, r, false)
	if !ok {
		return
	}
	var people []struct {
		ID string `json:"id"`
	}
	if len(asset.PeopleJSON) > 0 && string(asset.PeopleJSON) != "null" {
		if err := json.Unmarshal(asset.PeopleJSON, &people); err != nil {
			dbFailure(w, err)
			return
		}
	}
	found := false
	for _, person := range people {
		if person.ID == r.PathValue("person_id") {
			found = true
			break
		}
	}
	if !found {
		fail(w, 404, "Person not found for asset")
		return
	}
	client, err := s.NewImmichClient(s.User(r).ID)
	if err != nil {
		fail(w, 502, err.Error())
		return
	}
	data, err := client.PersonThumbnail(r.Context(), r.PathValue("person_id"))
	if err != nil {
		fail(w, 502, "Could not fetch person thumbnail from Immich: "+err.Error())
		return
	}
	imageResponse(w, data)
}

func (s *Server) albums(w http.ResponseWriter, r *http.Request) {
	client, err := s.NewImmichClient(s.User(r).ID)
	if err != nil {
		fail(w, 502, err.Error())
		return
	}
	rows := []struct {
		ID         string `json:"id"`
		AlbumName  string `json:"albumName"`
		AssetCount int    `json:"assetCount"`
	}{}
	if err := client.Request(r.Context(), "GET", "/albums", nil, &rows); err != nil {
		fail(w, 502, err.Error())
		return
	}
	writeJSON(w, 200, rows)
}

func (s *Server) auditQuery(r *http.Request) *gorm.DB {
	query := s.DB.WithContext(r.Context()).Model(&AuditLog{}).Where("user_id = ?", s.User(r).ID)
	for _, key := range []string{"asset_id", "job_run_id", "action", "status", "level", "source"} {
		if value := r.URL.Query().Get(key); value != "" {
			query = query.Where(key+" = ?", value)
		}
	}
	if search := r.URL.Query().Get("q"); search != "" {
		like := "%" + search + "%"
		query = query.Where("(action LIKE ? OR error_message LIKE ? OR asset_id LIKE ? OR job_run_id LIKE ?)", like, like, like, like)
	}
	return query
}

func (s *Server) auditLogs(w http.ResponseWriter, r *http.Request) {
	page, size, ok := pageValues(w, r)
	if !ok {
		return
	}
	rows := []AuditLog{}
	if err := s.auditQuery(r).Order("created_at DESC").Offset((page - 1) * size).Limit(size).Find(&rows).Error; err != nil {
		dbFailure(w, err)
		return
	}
	writeJSON(w, 200, rows)
}

func (s *Server) auditCount(w http.ResponseWriter, r *http.Request) {
	var count int64
	if err := s.auditQuery(r).Count(&count).Error; err != nil {
		dbFailure(w, err)
		return
	}
	writeJSON(w, 200, map[string]int64{"count": count})
}

func (s *Server) auditLog(w http.ResponseWriter, r *http.Request) {
	var row AuditLog
	err := s.auditQuery(r).Where("id = ?", r.PathValue("log_id")).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		fail(w, 404, "Audit log not found")
		return
	}
	if err != nil {
		dbFailure(w, err)
		return
	}
	writeJSON(w, 200, row)
}

type immichInput struct {
	URL    string `json:"immich_url"`
	APIKey string `json:"immich_api_key"`
}

func (s *Server) immichSettings(w http.ResponseWriter, r *http.Request) {
	rawURL, err := s.GetSetting(s.User(r).ID, "immich_url")
	if err != nil {
		dbFailure(w, err)
		return
	}
	if rawURL == "" {
		rawURL = s.Config.ImmichURL
	}
	if rawURL == "" {
		writeJSON(w, 200, map[string]any{"immich_url": "", "connected": false, "error": "Not configured"})
		return
	}
	client, err := s.NewImmichClient(s.User(r).ID)
	if err == nil {
		_, err = client.Connectivity(r.Context())
	}
	var count int
	if err == nil {
		count, err = client.AssetCount(r.Context())
	}
	if err != nil {
		writeJSON(w, 200, map[string]any{"immich_url": rawURL, "connected": false, "error": err.Error()})
		return
	}
	writeJSON(w, 200, map[string]any{"immich_url": rawURL, "connected": true, "asset_count": count})
}

func (s *Server) saveImmich(w http.ResponseWriter, r *http.Request) {
	var input immichInput
	if err := decodeBody(r, &input); err != nil {
		fail(w, 422, err.Error())
		return
	}
	if err := s.ValidateServiceURL(input.URL); err != nil {
		fail(w, 400, err.Error())
		return
	}
	encrypted := ""
	var err error
	if input.APIKey != "" {
		encrypted, err = s.EncryptSecret(input.APIKey)
		if err != nil {
			fail(w, 500, "Could not encrypt API key")
			return
		}
	}
	if err := s.SetSetting(s.User(r).ID, "immich_url", input.URL); err != nil {
		dbFailure(w, err)
		return
	}
	if encrypted != "" {
		if err := s.SetSetting(s.User(r).ID, "immich_api_key", encrypted); err != nil {
			dbFailure(w, err)
			return
		}
	}
	s.immichSettings(w, r)
}

func (s *Server) testImmich(w http.ResponseWriter, r *http.Request) {
	var input immichInput
	if err := decodeBody(r, &input); err != nil {
		fail(w, 422, err.Error())
		return
	}
	client, err := s.ImmichClientForCredentials(input.URL, input.APIKey)
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	info, err := client.Connectivity(r.Context())
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	count, err := client.AssetCount(r.Context())
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"connected": true, "asset_count": count, "info": info["info"]})
}

type routingPreferenceInput struct {
	Learn       bool `json:"learn_from_corrections"`
	Concurrency int  `json:"processing_concurrency"`
}

func (s *Server) routingPreferences(w http.ResponseWriter, r *http.Request) {
	learn, err := s.GetSetting(s.User(r).ID, "routing_learn_from_corrections")
	if err != nil {
		dbFailure(w, err)
		return
	}
	concurrency, err := s.GetSetting(s.User(r).ID, "processing_concurrency")
	if err != nil {
		dbFailure(w, err)
		return
	}
	value := 1
	if concurrency != "" {
		value, err = strconv.Atoi(concurrency)
		if err != nil || value < 1 || value > 10 {
			fail(w, 500, "Stored processing concurrency is invalid")
			return
		}
	}
	writeJSON(w, 200, routingPreferenceInput{Learn: learn != "" && learn != "false" && learn != "0" && learn != "no", Concurrency: value})
}

func (s *Server) saveRoutingPreferences(w http.ResponseWriter, r *http.Request) {
	input := routingPreferenceInput{Concurrency: 1}
	if err := decodeBody(r, &input); err != nil {
		fail(w, 422, err.Error())
		return
	}
	if input.Concurrency < 1 || input.Concurrency > 10 {
		fail(w, 422, "processing_concurrency must be between 1 and 10")
		return
	}
	if err := s.SetSetting(s.User(r).ID, "routing_learn_from_corrections", strconv.FormatBool(input.Learn)); err != nil {
		dbFailure(w, err)
		return
	}
	if err := s.SetSetting(s.User(r).ID, "processing_concurrency", strconv.Itoa(input.Concurrency)); err != nil {
		dbFailure(w, err)
		return
	}
	writeJSON(w, 200, input)
}

type providerInput struct {
	Name       string          `json:"provider_name"`
	Enabled    bool            `json:"enabled"`
	Default    bool            `json:"is_default"`
	APIKey     string          `json:"api_key"`
	BaseURL    *string         `json:"base_url"`
	ModelName  *string         `json:"model_name"`
	APIVersion *string         `json:"azure_api_version"`
	Deployment *string         `json:"azure_deployment"`
	Extra      json.RawMessage `json:"extra_config"`
}

func (s *Server) providerExtra(input providerInput, existing json.RawMessage) (json.RawMessage, error) {
	config := map[string]any{}
	raw := existing
	if len(input.Extra) > 0 {
		raw = input.Extra
	}
	if len(raw) > 0 && string(raw) != "null" {
		if err := json.Unmarshal(raw, &config); err != nil {
			return nil, err
		}
	}
	if input.APIVersion != nil || input.Deployment != nil {
		delete(config, "azure_api_version")
		delete(config, "azure_deployment")
		version, deployment := "", ""
		if input.APIVersion != nil {
			version = strings.TrimSpace(*input.APIVersion)
		}
		if input.Deployment != nil {
			deployment = strings.TrimSpace(*input.Deployment)
		}
		if version != "" || deployment != "" {
			if input.Name != "openai" {
				return nil, errors.New("Azure configuration is supported only for the OpenAI provider")
			}
			if input.BaseURL == nil || *input.BaseURL == "" || deployment == "" {
				return nil, errors.New("Azure OpenAI requires Base URL and Deployment")
			}
			if version != "" {
				config["azure_api_version"] = version
			}
			config["azure_deployment"] = deployment
		}
	}
	return json.Marshal(config)
}

func (s *Server) providerOut(row ProviderConfig) (map[string]any, error) {
	config := map[string]any{}
	if len(row.ExtraConfigJSON) > 0 && string(row.ExtraConfigJSON) != "null" {
		if err := json.Unmarshal(row.ExtraConfigJSON, &config); err != nil {
			return nil, err
		}
	}
	key, err := s.DecryptSecret(optionalString(row.APIKeyEncrypted))
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"id": row.ID, "provider_name": row.ProviderName, "enabled": row.Enabled, "is_default": row.IsDefault,
		"base_url": row.BaseURL, "model_name": row.ModelName,
		"azure_api_version": config["azure_api_version"], "azure_deployment": config["azure_deployment"],
		"has_api_key": key != "", "created_at": row.CreatedAt, "updated_at": row.UpdatedAt,
	}, nil
}

func optionalString(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func (s *Server) providers(w http.ResponseWriter, r *http.Request) {
	rows := []ProviderConfig{}
	if err := s.DB.WithContext(r.Context()).Where("user_id = ?", s.User(r).ID).Find(&rows).Error; err != nil {
		dbFailure(w, err)
		return
	}
	result := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		out, err := s.providerOut(row)
		if err != nil {
			dbFailure(w, err)
			return
		}
		result = append(result, out)
	}
	writeJSON(w, 200, result)
}

func validProvider(input providerInput) error {
	if input.Name != "openai" && input.Name != "openrouter" && input.Name != "ollama" {
		return errors.New("Unsupported provider")
	}
	if input.BaseURL != nil && *input.BaseURL != "" {
		parsed, err := url.Parse(*input.BaseURL)
		if err != nil || parsed.Host == "" || (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.User != nil || parsed.Fragment != "" || parsed.RawQuery != "" {
			return errors.New("Invalid provider Base URL")
		}
	}
	return nil
}

func (s *Server) saveProvider(w http.ResponseWriter, r *http.Request) {
	var input providerInput
	if err := decodeBody(r, &input); err != nil {
		fail(w, 422, err.Error())
		return
	}
	if err := validProvider(input); err != nil {
		fail(w, 400, err.Error())
		return
	}
	if input.BaseURL != nil && *input.BaseURL != "" {
		if err := s.ValidateServiceURL(*input.BaseURL); err != nil {
			fail(w, 400, err.Error())
			return
		}
	}
	var row ProviderConfig
	err := s.DB.WithContext(r.Context()).Where("user_id = ? AND provider_name = ?", s.User(r).ID, input.Name).First(&row).Error
	exists := err == nil
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		dbFailure(w, err)
		return
	}
	extra, err := s.providerExtra(input, row.ExtraConfigJSON)
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	if !exists {
		row.ID, row.UserID, row.ProviderName = newID(), s.User(r).ID, input.Name
	}
	row.Enabled, row.IsDefault = input.Enabled, input.Default
	if input.BaseURL != nil {
		row.BaseURL = input.BaseURL
	}
	if input.ModelName != nil {
		row.ModelName = input.ModelName
	}
	if input.APIKey != "" {
		key, err := s.EncryptSecret(input.APIKey)
		if err != nil {
			fail(w, 500, "Could not encrypt provider API key")
			return
		}
		row.APIKeyEncrypted = &key
	}
	row.ExtraConfigJSON = extra
	err = s.DB.WithContext(r.Context()).Transaction(func(tx *gorm.DB) error {
		if row.IsDefault {
			if err := tx.Model(&ProviderConfig{}).Where("user_id = ?", row.UserID).Update("is_default", false).Error; err != nil {
				return err
			}
		}
		if exists {
			return tx.Save(&row).Error
		}
		return tx.Create(&row).Error
	})
	if err != nil {
		dbFailure(w, err)
		return
	}
	out, err := s.providerOut(row)
	if err != nil {
		dbFailure(w, err)
		return
	}
	writeJSON(w, 200, out)
}

func (s *Server) providerRow(w http.ResponseWriter, r *http.Request) (*ProviderConfig, bool) {
	var row ProviderConfig
	err := s.DB.WithContext(r.Context()).Where("user_id = ? AND provider_name = ?", s.User(r).ID, r.PathValue("provider_name")).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		fail(w, 404, "Provider not found")
		return nil, false
	}
	if err != nil {
		dbFailure(w, err)
		return nil, false
	}
	if r.Method == "POST" {
		var input providerInput
		if err := decodeBody(r, &input); err != nil {
			fail(w, 422, err.Error())
			return nil, false
		}
		if input.Name != row.ProviderName {
			fail(w, 400, "Provider name does not match URL")
			return nil, false
		}
		if err := validProvider(input); err != nil {
			fail(w, 400, err.Error())
			return nil, false
		}
		extra, err := s.providerExtra(input, row.ExtraConfigJSON)
		if err != nil {
			fail(w, 400, err.Error())
			return nil, false
		}
		row.ExtraConfigJSON = extra
		if input.BaseURL != nil {
			row.BaseURL = input.BaseURL
		}
		if input.ModelName != nil {
			row.ModelName = input.ModelName
		}
		if input.APIKey != "" {
			key, err := s.EncryptSecret(input.APIKey)
			if err != nil {
				fail(w, 500, "Could not encrypt provider API key")
				return nil, false
			}
			row.APIKeyEncrypted = &key
		}
	}
	return &row, true
}

func (s *Server) deleteProvider(w http.ResponseWriter, r *http.Request) {
	row, ok := s.providerRow(w, r)
	if !ok {
		return
	}
	if err := s.DB.WithContext(r.Context()).Delete(row).Error; err != nil {
		dbFailure(w, err)
		return
	}
	writeJSON(w, 200, map[string]bool{"deleted": true})
}

func (s *Server) testProvider(w http.ResponseWriter, r *http.Request) {
	row, ok := s.providerRow(w, r)
	if !ok {
		return
	}
	client, err := s.NewAIClient(*row)
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	if err := client.Health(r.Context()); err != nil {
		writeJSON(w, 200, map[string]any{"connected": false, "error": err.Error()})
		return
	}
	var extra map[string]any
	if len(row.ExtraConfigJSON) > 0 {
		if err := json.Unmarshal(row.ExtraConfigJSON, &extra); err != nil {
			dbFailure(w, err)
			return
		}
	}
	if extra["azure_deployment"] != nil && extra["azure_deployment"] != "" {
		writeJSON(w, 200, map[string]any{"connected": true, "verification_skipped": true, "message": "Azure configuration is valid; model verification is skipped"})
		return
	}
	writeJSON(w, 200, map[string]bool{"connected": true})
}

func (s *Server) providerModels(w http.ResponseWriter, r *http.Request) {
	row, ok := s.providerRow(w, r)
	if !ok {
		return
	}
	if row.ProviderName != "ollama" && row.ProviderName != "openrouter" {
		fail(w, 400, "Model listing not supported for "+row.ProviderName)
		return
	}
	client, err := s.NewAIClient(*row)
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	models, err := client.Models(r.Context())
	if err != nil {
		fail(w, 502, err.Error())
		return
	}
	writeJSON(w, 200, models)
}
