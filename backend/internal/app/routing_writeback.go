package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"gorm.io/gorm"
)

// A single cancellable gate prevents overlapping review requests from applying
// the same approved item twice, without retaining a lock for every plan.
var routingWritebackGate = make(chan struct{}, 1)

func routingTruncate(text string, limit int) string {
	runes := []rune(text)
	if len(runes) > limit {
		return string(runes[:limit])
	}
	return text
}

func routingOwnedWork(db *gorm.DB, userID, planID string, jobID *string) error {
	var count int64
	if err := db.Model(&RoutingPlan{}).Where("user_id = ? AND id = ?", userID, planID).Count(&count).Error; err != nil {
		return err
	}
	if count == 0 {
		return errors.New("Plan was deleted during writeback")
	}
	if jobID != nil {
		if err := db.Model(&JobRun{}).Where("user_id = ? AND id = ?", userID, *jobID).Count(&count).Error; err != nil {
			return err
		}
		if count == 0 {
			return errors.New("Job history was deleted during writeback")
		}
		var job JobRun
		if err := db.Where("user_id = ? AND id = ?", userID, *jobID).First(&job).Error; err != nil {
			return err
		}
		if job.Status == "cancelled" {
			return context.Canceled
		}
	}
	return nil
}

func (s *Server) ApplyPlanItems(ctx context.Context, userID, planID string, itemIDs []string) (applied, failed int, err error) {
	if len(itemIDs) == 0 {
		return 0, 0, nil
	}
	if err := ctx.Err(); err != nil {
		return 0, 0, err
	}
	select {
	case routingWritebackGate <- struct{}{}:
		defer func() { <-routingWritebackGate }()
	case <-ctx.Done():
		return 0, 0, ctx.Err()
	}
	plan, err := routingGetPlan(s.DB, userID, planID)
	if err != nil {
		return 0, 0, err
	}
	if err := routingOwnedWork(s.DB, userID, planID, plan.JobID); err != nil {
		return 0, 0, err
	}
	client, err := s.NewImmichClient(userID)
	if err != nil {
		return 0, 0, err
	}
	// Keep both DB hydration and remote work bounded even for full-library plans.
	for offset := 0; offset < len(itemIDs); offset += 100 {
		end := offset + 100
		if end > len(itemIDs) {
			end = len(itemIDs)
		}
		items := []RoutingPlanItem{}
		if err := s.DB.Where("user_id = ? AND plan_id = ? AND id IN ? AND status = 'approved'", userID, planID, itemIDs[offset:end]).Find(&items).Error; err != nil {
			return applied, failed, err
		}
		for _, item := range items {
			if err := ctx.Err(); err != nil {
				return applied, failed, err
			}
			if err := routingOwnedWork(s.DB, userID, planID, plan.JobID); err != nil {
				return applied, failed, err
			}
			itemErr := s.routingWritebackItem(ctx, client, plan, item)
			if errors.Is(itemErr, context.Canceled) || errors.Is(itemErr, context.DeadlineExceeded) {
				return applied, failed, itemErr
			}
			if err := routingOwnedWork(s.DB, userID, planID, plan.JobID); err != nil {
				return applied, failed, err
			}
			update := map[string]any{"status": "applied", "error_message": nil, "updated_at": time.Now().UTC()}
			if itemErr != nil {
				update["status"], update["error_message"] = "failed", routingTruncate(itemErr.Error(), 500)
				failed++
			} else {
				applied++
			}
			if err := s.DB.Model(&RoutingPlanItem{}).Where("user_id = ? AND plan_id = ? AND id = ? AND status = 'approved'", userID, planID, item.ID).Updates(update).Error; err != nil {
				return applied, failed, err
			}
		}
	}
	type statusCount struct {
		Status string
		Count  int64
	}
	counts := []statusCount{}
	if err := s.DB.Model(&RoutingPlanItem{}).Select("status, count(*) AS count").Where("user_id = ? AND plan_id = ?", userID, planID).Group("status").Scan(&counts).Error; err != nil {
		return applied, failed, err
	}
	pending, anyApplied := false, false
	for _, count := range counts {
		if count.Count > 0 && (count.Status == "pending" || count.Status == "approved") {
			pending = true
		}
		if count.Count > 0 && count.Status == "applied" {
			anyApplied = true
		}
	}
	update := map[string]any{"updated_at": time.Now().UTC()}
	if pending {
		update["status"] = "partially_applied"
	} else if anyApplied {
		update["status"] = "applied"
	}
	err = s.DB.Model(&RoutingPlan{}).Where("user_id = ? AND id = ?", userID, planID).Updates(update).Error
	return applied, failed, err
}

func (s *Server) routingAudit(plan RoutingPlan, assetID, action string, opErr error, details any) error {
	return s.DB.Transaction(func(tx *gorm.DB) error {
		if err := routingOwnedWork(tx, plan.UserID, plan.ID, plan.JobID); err != nil {
			return err
		}
		userID := plan.UserID
		status, level := "success", "info"
		source := "routing_writeback"
		var message *string
		if opErr != nil {
			status, level = "failed", "error"
			text := routingTruncate(opErr.Error(), 1000)
			message = &text
		}
		return tx.Create(&AuditLog{
			ID: newID(), UserID: &userID, AssetID: &assetID, JobRunID: plan.JobID,
			Action: action, Status: &status, Level: &level, Source: &source,
			DetailsJSON: jsonBytes(details), ErrorMessage: message,
		}).Error
	})
}

func (s *Server) routingWritebackItem(ctx context.Context, client *ImmichClient, plan RoutingPlan, item RoutingPlanItem) error {
	var asset Asset
	if err := s.DB.Where("user_id = ? AND id = ?", plan.UserID, item.AssetID).First(&asset).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return errors.New("Asset not found")
		}
		return err
	}
	if item.PrimaryBucketID == nil {
		return errors.New("Routing leaf missing or no longer available")
	}
	leaf, err := routingAvailableLeaf(s.DB, plan.UserID, *item.PrimaryBucketID)
	if err != nil {
		return errors.New("Routing leaf missing or no longer available")
	}
	errorsFound := []string{}
	perform := func(action string, details any, fn func() error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := routingOwnedWork(s.DB, plan.UserID, plan.ID, plan.JobID); err != nil {
			return err
		}
		opErr := fn()
		if errors.Is(opErr, context.Canceled) || errors.Is(opErr, context.DeadlineExceeded) {
			return opErr
		}
		if err := s.routingAudit(plan, asset.ID, action, opErr, details); err != nil {
			return err
		}
		if opErr != nil {
			errorsFound = append(errorsFound, opErr.Error())
		}
		return nil
	}
	assetPath := "/api/assets/" + url.PathEscape(asset.ImmichID)
	if leaf.WriteDescription && item.SuggestedDescription != nil && *item.SuggestedDescription != "" {
		if err := perform("routing_writeback_description", nil, func() error {
			if err := client.Request(ctx, "PUT", assetPath, map[string]any{"description": *item.SuggestedDescription}, nil); err != nil {
				return fmt.Errorf("Failed to write description: %w", err)
			}
			return nil
		}); err != nil {
			return err
		}
	}
	tags := []string{}
	_ = json.Unmarshal(item.SuggestedTagsJSON, &tags)
	if leaf.WriteTags && len(tags) > 0 {
		if err := perform("routing_writeback_tags", map[string]any{"count": len(tags)}, func() error {
			tagIDs, err := routingResolveTags(ctx, client, tags)
			if err == nil && len(tagIDs) > 0 {
				err = client.Request(ctx, "PUT", "/api/tags/assets", map[string]any{"assetIds": []string{asset.ImmichID}, "tagIds": tagIDs}, nil)
			}
			if err != nil {
				return fmt.Errorf("Failed to write tags: %w", err)
			}
			return nil
		}); err != nil {
			return err
		}
	}
	location := map[string]any{}
	_ = json.Unmarshal(item.SuggestedLocationJSON, &location)
	if leaf.WriteLocation && location["latitude"] != nil && location["longitude"] != nil {
		if err := perform("routing_writeback_location", location, func() error {
			lat, latOK := location["latitude"].(float64)
			lon, lonOK := location["longitude"].(float64)
			if !latOK || !lonOK || lat < -90 || lat > 90 || lon < -180 || lon > 180 {
				return errors.New("Failed to write location: invalid coordinates")
			}
			if err := client.Request(ctx, "PUT", assetPath, map[string]any{"latitude": lat, "longitude": lon}, nil); err != nil {
				return fmt.Errorf("Failed to write location: %w", err)
			}
			return nil
		}); err != nil {
			return err
		}
	}
	switch leaf.DestinationType {
	case "immich_trash":
		if err := perform("routing_writeback_trash", map[string]any{"path": leaf.Path}, func() error {
			if err := client.Request(ctx, "DELETE", "/api/assets", map[string]any{"ids": []string{asset.ImmichID}}, nil); err != nil {
				return fmt.Errorf("Failed to trash asset: %w", err)
			}
			return nil
		}); err != nil {
			return err
		}
	case "immich_album":
		name := leaf.Path
		if leaf.ImmichAlbumName != nil && *leaf.ImmichAlbumName != "" {
			name = *leaf.ImmichAlbumName
		}
		if err := perform("routing_writeback_album", map[string]any{"album_name": name}, func() error {
			id := ""
			if leaf.ImmichAlbumID != nil {
				id = *leaf.ImmichAlbumID
			}
			if id == "" {
				var err error
				id, err = routingResolveAlbum(ctx, client, name, leaf.CreateAlbumIfMissing)
				if err != nil {
					return err
				}
				if err := routingOwnedWork(s.DB, plan.UserID, plan.ID, plan.JobID); err != nil {
					return err
				}
				if err := s.DB.Model(&Bucket{}).Where("user_id = ? AND id = ?", plan.UserID, leaf.ID).Update("immich_album_id", id).Error; err != nil {
					return err
				}
			}
			var results any
			if err := client.Request(ctx, "PUT", "/api/albums/"+url.PathEscape(id)+"/assets", map[string]any{"ids": []string{asset.ImmichID}}, &results); err != nil {
				return fmt.Errorf("Failed to add asset to album: %w", err)
			}
			if list, ok := results.([]any); ok {
				for _, value := range list {
					if result, ok := value.(map[string]any); ok && result["success"] == false && result["error"] != "duplicate" {
						return fmt.Errorf("Failed to add asset to album: %v", result["error"])
					}
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	if len(errorsFound) > 0 {
		return errors.New(strings.Join(errorsFound, "; "))
	}
	return nil
}

func routingResolveTags(ctx context.Context, client *ImmichClient, names []string) ([]string, error) {
	type tag struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	existing := []tag{}
	if err := client.Request(ctx, "GET", "/api/tags", nil, &existing); err != nil {
		return nil, err
	}
	byName := map[string]string{}
	for _, tag := range existing {
		byName[strings.ToLower(tag.Name)] = tag.ID
	}
	ids, seen := []string{}, map[string]bool{}
	for _, name := range names {
		key := strings.ToLower(name)
		id := byName[key]
		if id == "" {
			var created tag
			if err := client.Request(ctx, "POST", "/api/tags", map[string]any{"name": name}, &created); err != nil {
				return nil, err
			}
			if created.ID == "" {
				return nil, errors.New("Immich returned a tag without an ID")
			}
			id = created.ID
			byName[key] = id
		}
		if !seen[id] {
			ids = append(ids, id)
			seen[id] = true
		}
	}
	return ids, nil
}

func routingResolveAlbum(ctx context.Context, client *ImmichClient, name string, create bool) (string, error) {
	type album struct {
		ID   string `json:"id"`
		Name string `json:"albumName"`
	}
	albums := []album{}
	if err := client.Request(ctx, "GET", "/api/albums", nil, &albums); err != nil {
		return "", err
	}
	for _, album := range albums {
		if strings.EqualFold(album.Name, name) && album.ID != "" {
			return album.ID, nil
		}
	}
	if !create {
		return "", fmt.Errorf("Album '%s' not found and create_album_if_missing=false", name)
	}
	var created album
	if err := client.Request(ctx, "POST", "/api/albums", map[string]any{"albumName": name}, &created); err != nil {
		return "", fmt.Errorf("Failed to create album '%s': %w", name, err)
	}
	if created.ID == "" {
		return "", errors.New("Immich returned an album without an ID")
	}
	return created.ID, nil
}
