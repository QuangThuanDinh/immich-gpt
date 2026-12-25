package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"
)

func syncCursorKey(scope string, albums []string) string {
	if scope != "albums" {
		return "quick_sync_cursor:" + scope
	}
	ids := append([]string(nil), albums...)
	sort.Strings(ids)
	hash := sha256.Sum256([]byte(strings.Join(ids, ",")))
	return "quick_sync_cursor:albums:" + hex.EncodeToString(hash[:])[:16]
}
func (s *Server) syncCursor(userID string, request SyncRequest) (*time.Time, error) {
	value, err := s.GetSetting(userID, syncCursorKey(request.Scope, request.AlbumIDs))
	if err != nil {
		return nil, err
	}
	if value != "" {
		if parsed := parseRemoteTime(value); parsed != nil {
			return parsed, nil
		}
	}
	var jobs []JobRun
	if err := s.DB.Where("user_id = ? AND job_type = ? AND status = ?", userID, "asset_sync", "completed").Order("started_at DESC").Limit(100).Find(&jobs).Error; err != nil {
		return nil, err
	}
	signature := syncCursorKey(request.Scope, request.AlbumIDs)
	for _, job := range jobs {
		var params SyncRequest
		if err := json.Unmarshal(job.ParamsJSON, &params); err != nil {
			return nil, err
		}
		if params.Scope == "" {
			params.Scope = "all"
		}
		if syncCursorKey(params.Scope, params.AlbumIDs) == signature && job.StartedAt != nil {
			return job.StartedAt, nil
		}
	}
	return nil, nil
}
func (s *Server) RefreshAsset(ctx context.Context, userID, immichID string) (*Asset, error) {
	return s.SyncImmichAsset(ctx, userID, immichID)
}
func (s *Server) SyncImmichAsset(ctx context.Context, userID, immichID string) (*Asset, error) {
	client, err := s.NewImmichClient(userID)
	if err != nil {
		return nil, err
	}
	raw, err := hydrateImmichAsset(ctx, client, map[string]any{"id": immichID})
	if err != nil {
		return nil, err
	}
	asset, _, err := s.upsertImmichAsset(userID, raw, time.Now().UTC())
	return asset, err
}
func hydrateImmichAsset(ctx context.Context, client *ImmichClient, summary map[string]any) (map[string]any, error) {
	id := stringValue(summary["id"])
	if id == "" {
		return nil, errors.New("Immich returned an asset without an ID")
	}
	var detail map[string]any
	if err := client.Request(ctx, "GET", "/api/assets/"+url.PathEscape(id), nil, &detail); err != nil {
		return nil, err
	}
	var faces []map[string]any
	if err := client.Request(ctx, "GET", "/api/faces?id="+url.QueryEscape(id), nil, &faces); err != nil {
		return nil, err
	}
	for k, v := range detail {
		summary[k] = v
	}
	summary["_faces"] = faces
	return summary, nil
}
func mapValue(value any) map[string]any {
	if v, ok := value.(map[string]any); ok {
		return v
	}
	return map[string]any{}
}
func listMaps(value any) []map[string]any {
	if values, ok := value.([]map[string]any); ok {
		return values
	}
	result := []map[string]any{}
	if values, ok := value.([]any); ok {
		for _, value := range values {
			if v, ok := value.(map[string]any); ok {
				result = append(result, v)
			}
		}
	}
	return result
}
func boolValue(value any) bool { v, _ := value.(bool); return v }
func numberValue(value any) float64 {
	switch v := value.(type) {
	case float64:
		return v
	case int:
		return float64(v)
	case json.Number:
		f, _ := v.Float64()
		return f
	}
	return 0
}
func (s *Server) upsertImmichAsset(userID string, raw map[string]any, now time.Time) (*Asset, bool, error) {
	id := stringValue(raw["id"])
	if id == "" {
		return nil, false, errors.New("Immich returned an asset without an ID")
	}
	var asset Asset
	err := s.DB.Where("immich_id = ? AND user_id = ?", id, userID).First(&asset).Error
	created := errors.Is(err, gorm.ErrRecordNotFound)
	if err != nil && !created {
		return nil, false, err
	}
	if created {
		asset = Asset{ID: newID(), UserID: userID, ImmichID: id}
	}
	exif := mapValue(raw["exifInfo"])
	tags := []string{}
	albums := []string{}
	people := []map[string]any{}
	faces := []map[string]any{}
	for _, tag := range listMaps(raw["tags"]) {
		if name := stringValue(tag["name"]); name != "" {
			tags = append(tags, name)
		}
	}
	for _, album := range listMaps(raw["albums"]) {
		if id := stringValue(album["id"]); id != "" {
			albums = append(albums, id)
		}
	}
	for _, person := range listMaps(raw["people"]) {
		id := stringValue(person["id"])
		if id == "" {
			continue
		}
		name := stringValue(person["name"])
		if name == "" {
			name = "Unnamed person"
		}
		people = append(people, map[string]any{"id": id, "name": name, "is_hidden": boolValue(person["isHidden"]), "is_favorite": boolValue(person["isFavorite"])})
	}
	for _, face := range listMaps(raw["_faces"]) {
		if stringValue(face["id"]) == "" {
			continue
		}
		valid := true
		for _, k := range []string{"boundingBoxX1", "boundingBoxY1", "boundingBoxX2", "boundingBoxY2", "imageWidth", "imageHeight"} {
			switch face[k].(type) {
			case float64, int, json.Number:
			default:
				valid = false
			}
		}
		if !valid {
			continue
		}
		person := mapValue(face["person"])
		faces = append(faces, map[string]any{"id": face["id"], "bounding_box_x1": face["boundingBoxX1"], "bounding_box_y1": face["boundingBoxY1"], "bounding_box_x2": face["boundingBoxX2"], "bounding_box_y2": face["boundingBoxY2"], "image_width": face["imageWidth"], "image_height": face["imageHeight"], "source_type": face["sourceType"], "person_id": person["id"], "person_name": person["name"]})
	}
	delete(raw, "_faces")
	asset.OriginalFilename = stringPointer(stringValue(raw["originalFileName"]))
	asset.FileCreatedAt = parseRemoteTime(raw["fileCreatedAt"])
	asset.FileModifiedAt = parseRemoteTime(raw["fileModifiedAt"])
	asset.LocalDateTime = parseRemoteTime(raw["localDateTime"])
	asset.AssetType = stringPointer(stringValue(raw["type"]))
	asset.MimeType = stringPointer(stringValue(raw["originalMimeType"]))
	asset.Duration = stringPointer(stringValue(raw["duration"]))
	asset.IsFavorite = boolValue(raw["isFavorite"])
	asset.IsArchived = boolValue(raw["isArchived"])
	asset.IsTrashed = boolValue(raw["isTrashed"])
	asset.IsExternalLibrary = boolValue(raw["isExternal"]) || stringValue(raw["libraryId"]) != "" || boolValue(raw["isExternalLibrary"])
	asset.City = stringPointer(stringValue(exif["city"]))
	asset.Country = stringPointer(stringValue(exif["country"]))
	asset.CameraMake = stringPointer(stringValue(exif["make"]))
	asset.CameraModel = stringPointer(stringValue(exif["model"]))
	asset.Description = stringPointer(stringValue(exif["description"]))
	asset.TagsJSON = jsonBytes(tags)
	asset.PeopleJSON = jsonBytes(people)
	asset.FacesJSON = jsonBytes(faces)
	asset.AlbumIDsJSON = jsonBytes(albums)
	asset.RawMetadataJSON = jsonBytes(raw)
	asset.SyncedAt = &now
	asset.UpdatedAt = now
	if created {
		err = s.DB.Create(&asset).Error
	} else {
		err = s.DB.Save(&asset).Error
	}
	return &asset, created, err
}
func needsHydration(asset *Asset, raw map[string]any, full bool) bool {
	if full || asset == nil || len(asset.TagsJSON) == 0 || len(asset.PeopleJSON) == 0 || len(asset.FacesJSON) == 0 || len(asset.RawMetadataJSON) == 0 {
		return true
	}
	var old map[string]any
	if json.Unmarshal(asset.RawMetadataJSON, &old) != nil {
		return true
	}
	remote := parseRemoteTime(raw["updatedAt"])
	stored := parseRemoteTime(old["updatedAt"])
	return remote == nil || stored == nil || !remote.Equal(*stored)
}
func (s *Server) removeMotionAssets(userID string, motionIDs map[string]bool) error {
	// A SQL correlated lookup also handles a motion video listed before its still.
	condition := `user_id = ? AND asset_type = 'VIDEO' AND immich_id IN (SELECT json_extract(raw_metadata_json, '$.livePhotoVideoId') FROM assets WHERE user_id = ? AND json_extract(raw_metadata_json, '$.livePhotoVideoId') IS NOT NULL)`
	if err := s.DB.Where(condition, userID, userID).Delete(&Asset{}).Error; err != nil {
		return err
	}
	ids := make([]string, 0, 100)
	for id := range motionIDs {
		ids = append(ids, id)
		if len(ids) == 100 {
			if err := s.DB.Where("user_id = ? AND asset_type = ? AND immich_id IN ?", userID, "VIDEO", ids).Delete(&Asset{}).Error; err != nil {
				return err
			}
			ids = ids[:0]
		}
	}
	if len(ids) > 0 {
		return s.DB.Where("user_id = ? AND asset_type = ? AND immich_id IN ?", userID, "VIDEO", ids).Delete(&Asset{}).Error
	}
	return nil
}
func (s *Server) runSync(ctx context.Context, job JobRun, userID string, request SyncRequest) (err error) {
	if err := request.validate(); err != nil {
		return err
	}
	client, err := s.NewImmichClient(userID)
	if err != nil {
		return err
	}
	boundary := time.Now().UTC()
	var after, before *time.Time
	if request.QuickSync {
		cursor, err := s.syncCursor(userID, request)
		if err != nil {
			return err
		}
		if cursor != nil {
			value := cursor.Add(-5 * time.Minute)
			after = &value
		}
		before = &boundary
	}
	mode := "normal"
	if request.FullSync {
		mode = "full"
	} else if request.QuickSync {
		mode = "quick"
	}
	if err := s.jobProgress(job.ID, map[string]any{"status": "syncing_assets", "current_step": "Syncing assets from Immich"}, fmt.Sprintf("Asset sync started (scope: %s, mode: %s)", request.Scope, mode)); err != nil {
		return err
	}
	motionIDs := map[string]bool{}
	if !request.QuickSync {
		for page := 1; ; page++ {
			if err := s.checkJob(ctx, job.ID); err != nil {
				return err
			}
			items, err := client.ListAssets(ctx, page, map[string]any{"withDeleted": true, "trashedAfter": "1970-01-01T00:00:00.000Z"})
			if err != nil {
				return fmt.Errorf("trashed asset relationship scan failed; no destructive reconciliation performed: %w", err)
			}
			for _, item := range items {
				if id := stringValue(item["livePhotoVideoId"]); id != "" {
					motionIDs[id] = true
				}
			}
			if len(items) < 100 {
				break
			}
		}
	}
	createdIDs := append([]string(nil), request.CreatedAssetIDs...)
	defer func() {
		request.CreatedAssetIDs = uniqueStrings(createdIDs)
		saveErr := s.DB.Model(&JobRun{}).Where("id = ?", job.ID).Update("params_json", string(jsonBytes(request))).Error
		if saveErr != nil {
			err = errors.Join(err, fmt.Errorf("persist sync resume parameters: %w", saveErr))
		}
	}()
	syncedIDs := []string{}
	processed := job.ProcessedCount
	success := job.SuccessCount
	failures := job.ErrorCount
	scopes := []string{""}
	if request.Scope == "albums" {
		scopes = request.AlbumIDs
	}
	for _, album := range scopes {
		err := func() error {
			if album != "" {
				defer client.ReleaseAlbumAssets(album)
			}
			for page := 1; ; page++ {
				if err := s.checkJob(ctx, job.ID); err != nil {
					return err
				}
				var items []map[string]any
				var err error
				if album != "" {
					items, err = client.AlbumAssets(ctx, album, page, after, before)
				} else {
					filters := map[string]any{}
					if request.Scope == "favorites" {
						filters["isFavorite"] = true
					}
					if after != nil {
						filters["createdAfter"] = after.Format(time.RFC3339Nano)
						filters["order"] = "asc"
					}
					if before != nil {
						filters["createdBefore"] = before.Format(time.RFC3339Nano)
					}
					items, err = client.ListAssets(ctx, page, filters)
				}
				if err != nil {
					return fmt.Errorf("fetch page %d: %w", page, err)
				}
				if len(items) == 0 {
					break
				}
				for _, item := range items {
					if id := stringValue(item["livePhotoVideoId"]); id != "" {
						motionIDs[id] = true
					}
				}
				ids := make([]string, 0, len(items))
				for _, item := range items {
					if id := stringValue(item["id"]); id != "" {
						ids = append(ids, id)
					}
				}
				var existing []Asset
				if err := s.DB.Where("user_id = ? AND immich_id IN ?", userID, ids).Find(&existing).Error; err != nil {
					return err
				}
				byID := map[string]*Asset{}
				for i := range existing {
					byID[existing[i].ImmichID] = &existing[i]
				}
				type hydrated struct {
					raw  map[string]any
					err  error
					skip bool
				}
				results := make([]hydrated, len(items))
				var wg sync.WaitGroup
				semaphore := make(chan struct{}, 4)
				for i, item := range items {
					if motionIDs[stringValue(item["id"])] && stringValue(item["type"]) == "VIDEO" {
						results[i].skip = true
						continue
					}
					if !needsHydration(byID[stringValue(item["id"])], item, request.FullSync) {
						results[i].skip = true
						continue
					}
					select {
					case semaphore <- struct{}{}:
					case <-ctx.Done():
						wg.Wait()
						return ctx.Err()
					}
					wg.Add(1)
					go func(i int, item map[string]any) {
						defer wg.Done()
						defer func() { <-semaphore }()
						results[i].raw, results[i].err = hydrateImmichAsset(ctx, client, item)
					}(i, item)
				}
				wg.Wait()
				for _, result := range results {
					if err := s.checkJob(ctx, job.ID); err != nil {
						return err
					}
					processed++
					if result.skip {
						continue
					}
					if result.err != nil {
						failures++
						if err := s.jobProgress(job.ID, map[string]any{"error_count": failures}, result.err.Error()); err != nil {
							return err
						}
						continue
					}
					asset, created, err := s.upsertImmichAsset(userID, result.raw, boundary)
					if err != nil {
						return err
					}
					success++
					syncedIDs = append(syncedIDs, asset.ID)
					if created {
						createdIDs = append(createdIDs, asset.ID)
					}
				}
				request.CreatedAssetIDs = uniqueStrings(createdIDs)
				if err := s.jobProgress(job.ID, map[string]any{"processed_count": processed, "success_count": success, "error_count": failures, "params_json": string(jsonBytes(request))}, fmt.Sprintf("Page %d processed: %d hydrated, %d error(s)", page, success, failures)); err != nil {
					return err
				}
				if len(items) < 100 {
					break
				}
			}
			return nil
		}()
		if err != nil {
			return err
		}
	}
	if request.FullSync && request.Scope == "all" {
		last := ""
		for {
			if err := s.checkJob(ctx, job.ID); err != nil {
				return err
			}
			var assets []Asset
			if err := s.DB.Where("user_id = ? AND id > ? AND (tags_json IS NULL OR people_json IS NULL OR faces_json IS NULL OR raw_metadata_json IS NULL)", userID, last).Order("id ASC").Limit(100).Find(&assets).Error; err != nil {
				return err
			}
			for _, asset := range assets {
				last = asset.ID
				if motionIDs[asset.ImmichID] && pointerString(asset.AssetType) == "VIDEO" {
					continue
				}
				raw, err := hydrateImmichAsset(ctx, client, map[string]any{"id": asset.ImmichID})
				if err != nil {
					failures++
					if err := s.jobProgress(job.ID, map[string]any{"error_count": failures}, "Full Sync recovery: "+err.Error()); err != nil {
						return err
					}
					continue
				}
				updated, _, err := s.upsertImmichAsset(userID, raw, boundary)
				if err != nil {
					return err
				}
				syncedIDs = append(syncedIDs, updated.ID)
				success++
			}
			if len(assets) < 100 {
				break
			}
		}
	}
	if err := s.checkJob(ctx, job.ID); err != nil {
		return err
	}
	if err := s.removeMotionAssets(userID, motionIDs); err != nil {
		return err
	}
	if failures > 0 {
		return fmt.Errorf("sync finished with %d asset errors; Quick Sync cursor was not advanced", failures)
	}
	if err := s.DB.Exec(`INSERT INTO app_settings(id,user_id,key,value,updated_at) VALUES(?,?,?,?,?) ON CONFLICT(user_id,key) DO UPDATE SET value=excluded.value,updated_at=excluded.updated_at WHERE app_settings.value IS NULL OR app_settings.value<excluded.value`, newID(), userID, syncCursorKey(request.Scope, request.AlbumIDs), boundary.Format(time.RFC3339Nano), time.Now().UTC()).Error; err != nil {
		return err
	}
	if request.RunRoutingAfter {
		selected := uniqueStrings(createdIDs)
		if request.FullSync {
			selected = uniqueStrings(syncedIDs)
		}
		if len(selected) > 0 {
			id, planID, err := s.prepareClassificationJob(userID, ClassifyRequest{AssetIDs: selected, Recurring: request.Recurring, AutoApprove: request.AutoApprove})
			if err != nil {
				return err
			}
			if err := s.jobProgress(job.ID, nil, "Starting routing job "+id+" (plan "+planID+")"); err != nil {
				return err
			}
			// The chained job executes on the already-owned worker, avoiding queue deadlocks.
			s.executeBackgroundJob(ctx, id)
			var chained JobRun
			if err := s.DB.First(&chained, "id = ?", id).Error; err != nil {
				return err
			}
			if chained.Status == "failed" {
				return fmt.Errorf("chained classification failed: %s", pointerString(chained.Message))
			}
			if err := s.checkJob(ctx, job.ID); err != nil {
				return err
			}
		} else {
			if err := s.jobProgress(job.ID, nil, "No newly synced assets require routing"); err != nil {
				return err
			}
		}
	}
	return s.jobProgress(job.ID, map[string]any{"processed_count": processed, "success_count": success, "error_count": failures}, fmt.Sprintf("Sync complete: %d hydrated", success))
}
func uniqueStrings(values []string) []string {
	seen := map[string]bool{}
	result := make([]string, 0, len(values))
	for _, value := range values {
		if value != "" && !seen[value] {
			seen[value] = true
			result = append(result, value)
		}
	}
	return result
}

func (s *Server) prepareClassificationJob(userID string, request ClassifyRequest) (string, string, error) {
	if _, err := s.CompileRoutingPrompt(userID); err != nil {
		return "", "", err
	}
	job, err := s.createBackgroundJob("routing_classification", userID, request)
	if err != nil {
		return "", "", err
	}
	plan := RoutingPlan{ID: newID(), UserID: userID, JobID: &job.ID, Status: "draft", ScopeJSON: jsonBytes(request), SummaryJSON: json.RawMessage("{}")}
	if err := s.DB.Create(&plan).Error; err != nil {
		s.failBackgroundJob(job.ID, err)
		return "", "", err
	}
	request.PlanID = plan.ID
	if err := s.DB.Model(job).Update("params_json", string(jsonBytes(request))).Error; err != nil {
		s.failBackgroundJob(job.ID, err)
		return "", "", err
	}
	return job.ID, plan.ID, nil
}
func (s *Server) classificationQuery(userID string, request ClassifyRequest) *gorm.DB {
	query := s.DB.Model(&Asset{}).Where("assets.user_id = ?", userID)
	if len(request.AssetIDs) > 0 {
		query = query.Where("assets.id IN ?", request.AssetIDs)
	}
	query = query.Where("assets.id NOT IN (SELECT asset_id FROM routing_plan_items WHERE user_id = ? AND plan_id = ?)", userID, request.PlanID)
	if !request.Force {
		query = query.Where(`routing_processed = 0 AND COALESCE((SELECT status FROM prompt_runs WHERE asset_id = assets.id ORDER BY created_at DESC,id DESC LIMIT 1),routing_last_status,'') != 'failed' AND NOT EXISTS (SELECT 1 FROM routing_plan_items JOIN routing_plans ON routing_plans.id = routing_plan_items.plan_id WHERE routing_plan_items.asset_id = assets.id AND routing_plan_items.user_id = assets.user_id AND routing_plans.user_id = assets.user_id AND COALESCE(json_extract(routing_plans.scope_json, '$.review_only'),0) = 0)`)
	}
	return query
}
func (s *Server) runClassification(ctx context.Context, job JobRun, userID string, request ClassifyRequest) error {
	if request.PlanID == "" {
		return errors.New("classification job has no plan")
	}
	var plan RoutingPlan
	if err := s.DB.Where("id = ? AND user_id = ?", request.PlanID, userID).First(&plan).Error; err != nil {
		return err
	}
	var total int64
	if err := s.classificationQuery(userID, request).Count(&total).Error; err != nil {
		return err
	}
	if request.Limit != nil && total > int64(*request.Limit) {
		total = int64(*request.Limit)
	}
	if err := s.jobProgress(job.ID, map[string]any{"status": "classifying_ai", "total_count": int(total) + job.ProcessedCount}, "Starting routing classification"); err != nil {
		return err
	}
	processed := job.ProcessedCount
	success := job.SuccessCount
	failures := job.ErrorCount
	last := ""
	var lastCreated time.Time
	remaining := int(total)
	concurrency, err := s.processingConcurrency(userID)
	if err != nil {
		return err
	}
	for remaining > 0 {
		if err := s.checkJob(ctx, job.ID); err != nil {
			return err
		}
		var assets []Asset
		batch := min(100, remaining)
		query := s.classificationQuery(userID, request)
		if last != "" {
			query = query.Where("assets.created_at > ? OR (assets.created_at = ? AND assets.id > ?)", lastCreated, lastCreated, last)
		}
		if err := query.Order("assets.created_at ASC,assets.id ASC").Limit(batch).Find(&assets).Error; err != nil {
			return err
		}
		if len(assets) == 0 {
			break
		}
		for start := 0; start < len(assets); start += concurrency {
			if err := s.checkJob(ctx, job.ID); err != nil {
				return err
			}
			end := min(start+concurrency, len(assets))
			type classified struct {
				item *RoutingPlanItem
				err  error
			}
			results := make([]classified, end-start)
			var wg sync.WaitGroup
			for i := start; i < end; i++ {
				wg.Add(1)
				go func(index int) {
					defer wg.Done()
					results[index-start].item, results[index-start].err = s.classifyAsset(ctx, userID, assets[index], &job.ID)
				}(i)
			}
			wg.Wait()
			for i, result := range results {
				if err := s.checkJob(ctx, job.ID); err != nil {
					return err
				}
				processed++
				remaining--
				last = assets[start+i].ID
				lastCreated = assets[start+i].CreatedAt
				if result.err != nil {
					failures++
					if err := s.jobProgress(job.ID, map[string]any{"processed_count": processed, "error_count": failures}, result.err.Error()); err != nil {
						return err
					}
					continue
				}
				item := result.item
				item.PlanID = plan.ID
				if request.ReviewOnly {
					item.Status = "pending"
				}
				// GORM default:true would otherwise override a legitimate false decision.
				reviewRequired := item.ReviewRequired
				if err := s.DB.Create(item).Error; err != nil {
					return err
				}
				if err := s.DB.Model(item).Update("review_required", reviewRequired).Error; err != nil {
					return err
				}
				if !request.ReviewOnly {
					if err := s.DB.Model(&Asset{}).Where("id = ? AND user_id = ?", item.AssetID, userID).Update("routing_processed", true).Error; err != nil {
						return err
					}
				}
				success++
				if err := s.jobProgress(job.ID, map[string]any{"processed_count": processed, "success_count": success}, "Asset "+assets[start+i].ImmichID+" routed"); err != nil {
					return err
				}
			}
		}
	}
	if err := s.DB.Model(&plan).Updates(map[string]any{"status": "ready", "updated_at": time.Now().UTC()}).Error; err != nil {
		return err
	}
	if !request.ReviewOnly {
		if request.AutoApprove {
			if err := s.DB.Model(&RoutingPlanItem{}).Where("user_id = ? AND plan_id = ? AND status = ?", userID, plan.ID, "pending").Update("status", "approved").Error; err != nil {
				return err
			}
		}
		lastItem := ""
		for {
			query := s.DB.Model(&RoutingPlanItem{}).Where("user_id = ? AND plan_id = ? AND id > ? AND status = ?", userID, plan.ID, lastItem, "approved")
			if !request.AutoApprove {
				query = query.Where("auto_apply = ?", true)
			}
			var ids []string
			if err := query.Order("id ASC").Limit(100).Pluck("id", &ids).Error; err != nil {
				return err
			}
			if len(ids) == 0 {
				break
			}
			lastItem = ids[len(ids)-1]
			if err := s.checkJob(ctx, job.ID); err != nil {
				return err
			}
			_, failed, err := s.ApplyPlanItems(ctx, userID, plan.ID, ids)
			if err != nil {
				return err
			}
			if failed > 0 {
				failures += failed
				if err := s.jobProgress(job.ID, map[string]any{"error_count": failures}, fmt.Sprintf("%d writeback errors", failed)); err != nil {
					return err
				}
			}
		}
	}
	if failures > 0 {
		return fmt.Errorf("classification completed with %d errors", failures)
	}
	return nil
}
func (s *Server) processingConcurrency(userID string) (int, error) {
	value, err := s.GetSetting(userID, "processing_concurrency")
	if err != nil {
		return 0, err
	}
	if value == "" {
		return 1, nil
	}
	n, err := strconv.Atoi(value)
	if err != nil {
		return 1, nil
	}
	return min(10, max(1, n)), nil
}
