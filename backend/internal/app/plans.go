package app

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"gorm.io/gorm"
)

func (s *Server) registerPlanRoutes() {
	s.Handle("GET /api/routing/plans", s.routingPlans)
	s.Handle("GET /api/routing/plans/{plan_id}", s.routingPlan)
	s.Handle("DELETE /api/routing/plans/{plan_id}", s.routingDeletePlan)
	s.Handle("PATCH /api/routing/plans/{plan_id}/archive", s.routingArchivePlan)
	s.Handle("GET /api/routing/plans/{plan_id}/summary", s.routingPlanSummary)
	s.Handle("GET /api/routing/plans/{plan_id}/items", s.routingPlanItems)
	s.Handle("PATCH /api/routing/plans/{plan_id}/items/{item_id}", s.routingUpdatePlanItem)
	s.Handle("POST /api/routing/plans/{plan_id}/approve", s.routingApprovePlan)
	s.Handle("POST /api/routing/plans/{plan_id}/reject", s.routingRejectPlan)
	s.Handle("POST /api/routing/plans/{plan_id}/items/move", s.routingMovePlanItems)
	s.Handle("POST /api/routing/plans/{plan_id}/apply", s.routingApplyPlan)
}

func routingPlanItemOut(item RoutingPlanItem) map[string]any {
	out := routingMap(item)
	for api, column := range map[string]string{
		"secondary_bucket_ids": "secondary_bucket_ids_json", "review_reasons": "review_reasons_json",
		"reason_codes": "reason_codes_json", "safety_flags": "safety_flags_json",
		"quality_flags": "quality_flags_json", "suggested_tags": "suggested_tags_json",
		"suggested_location": "suggested_location_json",
	} {
		value := out[column]
		if value == nil && api != "suggested_location" {
			if api == "safety_flags" || api == "quality_flags" {
				value = map[string]any{}
			} else {
				value = []any{}
			}
		}
		out[api] = value
		delete(out, column)
	}
	delete(out, "user_id")
	delete(out, "created_at")
	delete(out, "updated_at")
	return out
}

func routingGetPlan(db *gorm.DB, userID, planID string) (RoutingPlan, error) {
	var plan RoutingPlan
	err := db.Where("user_id = ? AND id = ?", userID, planID).First(&plan).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return plan, errors.New("Plan not found")
	}
	return plan, err
}

func (s *Server) requireRoutingPlan(w http.ResponseWriter, r *http.Request) (RoutingPlan, bool) {
	plan, err := routingGetPlan(s.DB, s.User(r).ID, r.PathValue("plan_id"))
	if err != nil {
		fail(w, 404, "Plan not found")
		return plan, false
	}
	return plan, true
}

func routingPlanOut(db *gorm.DB, plan RoutingPlan, list bool) map[string]any {
	var count int64
	db.Model(&RoutingPlanItem{}).Where("user_id = ? AND plan_id = ?", plan.UserID, plan.ID).Count(&count)
	scope := map[string]any{}
	_ = json.Unmarshal(plan.ScopeJSON, &scope)
	out := map[string]any{
		"id": plan.ID, "status": plan.Status, "item_count": count, "archived": plan.Archived,
		"created_at": plan.CreatedAt, "updated_at": plan.UpdatedAt,
	}
	if list {
		out["recurring"] = scope["recurring"] == true
		out["auto_approve"] = scope["auto_approve"] == true
	} else {
		summary := map[string]any{}
		_ = json.Unmarshal(plan.SummaryJSON, &summary)
		out["job_id"], out["scope"], out["summary"] = plan.JobID, scope, summary
	}
	return out
}

func (s *Server) routingPlans(w http.ResponseWriter, r *http.Request) {
	limit, err := queryInt(r, "limit", 10, 1, 100)
	if err != nil {
		fail(w, 422, err.Error())
		return
	}
	offset, err := queryInt(r, "offset", 0, 0, int(^uint(0)>>1))
	if err != nil {
		fail(w, 422, err.Error())
		return
	}
	archived := r.URL.Query().Get("archived") == "true" || r.URL.Query().Get("archived") == "1"
	query := s.DB.Where("user_id = ? AND archived = ? AND COALESCE(json_extract(scope_json, '$.review_only'), 0) <> 1", s.User(r).ID, archived)
	if status := r.URL.Query().Get("status"); status != "" {
		query = query.Where("status = ?", status)
	}
	plans := []RoutingPlan{}
	if err := query.Order("created_at DESC, id DESC").Offset(offset).Limit(limit + 1).Find(&plans).Error; err != nil {
		fail(w, 500, "Could not load plans")
		return
	}
	hasMore := len(plans) > limit
	if hasMore {
		plans = plans[:limit]
	}
	out := []any{}
	for _, plan := range plans {
		out = append(out, routingPlanOut(s.DB, plan, true))
	}
	writeJSON(w, 200, map[string]any{"items": out, "has_more": hasMore, "limit": limit, "offset": offset})
}

func (s *Server) routingPlan(w http.ResponseWriter, r *http.Request) {
	plan, ok := s.requireRoutingPlan(w, r)
	if !ok {
		return
	}
	writeJSON(w, 200, routingPlanOut(s.DB, plan, false))
}

func (s *Server) routingDeletePlan(w http.ResponseWriter, r *http.Request) {
	plan, ok := s.requireRoutingPlan(w, r)
	if !ok {
		return
	}
	err := s.DB.Transaction(func(tx *gorm.DB) error {
		if plan.JobID != nil {
			var job JobRun
			if err := tx.Where("id = ? AND user_id = ?", *plan.JobID, plan.UserID).First(&job).Error; err == nil {
				switch job.Status {
				case "completed", "failed", "cancelled":
				default:
					return errors.New("Cannot delete a plan while its job is running")
				}
			} else if !errors.Is(err, gorm.ErrRecordNotFound) {
				return err
			}
		}
		if err := tx.Where("user_id = ? AND plan_id = ?", plan.UserID, plan.ID).Delete(&RoutingPlanItem{}).Error; err != nil {
			return err
		}
		return tx.Where("user_id = ? AND id = ?", plan.UserID, plan.ID).Delete(&RoutingPlan{}).Error
	})
	if err != nil {
		fail(w, 409, err.Error())
		return
	}
	writeJSON(w, 200, map[string]bool{"deleted": true})
}

func (s *Server) routingArchivePlan(w http.ResponseWriter, r *http.Request) {
	plan, ok := s.requireRoutingPlan(w, r)
	if !ok {
		return
	}
	var body struct {
		Archived *bool `json:"archived"`
	}
	if err := decodeBody(r, &body); err != nil {
		fail(w, 422, err.Error())
		return
	}
	if body.Archived == nil {
		fail(w, 422, "archived is required")
		return
	}
	if err := s.DB.Model(&plan).Updates(map[string]any{"archived": *body.Archived, "updated_at": time.Now().UTC()}).Error; err != nil {
		fail(w, 500, "Could not archive plan")
		return
	}
	writeJSON(w, 200, routingPlanOut(s.DB, plan, false))
}

func routingItemGroup(item RoutingPlanItem) string {
	switch item.Status {
	case "applied":
		return "auto_applied"
	case "failed":
		return "failed"
	case "rejected":
		return "rejected"
	}
	if item.Disposition == "trash_candidate" {
		return "trash_candidates"
	}
	if item.ReviewRequired {
		return "needs_review"
	}
	return "ready_to_approve"
}

func (s *Server) routingPlanSummary(w http.ResponseWriter, r *http.Request) {
	plan, ok := s.requireRoutingPlan(w, r)
	if !ok {
		return
	}
	items := []RoutingPlanItem{}
	if err := s.DB.Where("user_id = ? AND plan_id = ?", plan.UserID, plan.ID).Find(&items).Error; err != nil {
		fail(w, 500, "Could not load items")
		return
	}
	keys := []string{"auto_applied", "ready_to_approve", "needs_review", "trash_candidates", "rejected", "failed"}
	groups, byPath := map[string][]any{}, map[string]map[string]map[string]any{}
	for _, key := range keys {
		groups[key] = []any{}
		byPath[key] = map[string]map[string]any{}
	}
	writeback := map[string]int{"write_description": 0, "write_tags": 0, "move_to_album": 0, "move_to_trash": 0}
	nodes, err := routingNodes(s.DB, plan.UserID)
	if err != nil {
		fail(w, 500, "Could not load destinations")
		return
	}
	buckets := map[string]Bucket{}
	for _, node := range nodes {
		buckets[node.ID] = node
	}
	for _, item := range items {
		key, path := routingItemGroup(item), "(no destination)"
		if item.PrimaryBucketPath != nil && *item.PrimaryBucketPath != "" {
			path = *item.PrimaryBucketPath
		}
		group := byPath[key][path]
		if group == nil {
			group = map[string]any{"path": path, "bucket_id": item.PrimaryBucketID, "count": 0, "item_ids": []string{}}
			byPath[key][path] = group
			groups[key] = append(groups[key], group)
		}
		group["count"] = group["count"].(int) + 1
		group["item_ids"] = append(group["item_ids"].([]string), item.ID)
		if item.Status == "rejected" || item.Status == "failed" || item.PrimaryBucketID == nil {
			continue
		}
		node, found := buckets[*item.PrimaryBucketID]
		if !found {
			continue
		}
		if node.WriteDescription {
			writeback["write_description"]++
		}
		if node.WriteTags {
			writeback["write_tags"]++
		}
		if node.DestinationType == "immich_album" {
			writeback["move_to_album"]++
		}
		if node.DestinationType == "immich_trash" {
			writeback["move_to_trash"]++
		}
	}
	writeJSON(w, 200, map[string]any{"plan_id": plan.ID, "total": len(items), "page_size": s.routingPageSize(), "writeback": writeback, "groups": groups})
}

func (s *Server) routingPageSize() int {
	if s.Config.RoutingPlanPageSize > 0 && s.Config.RoutingPlanPageSize <= 100 {
		return s.Config.RoutingPlanPageSize
	}
	return 100
}

func (s *Server) routingPlanItems(w http.ResponseWriter, r *http.Request) {
	plan, ok := s.requireRoutingPlan(w, r)
	if !ok {
		return
	}
	query := s.DB.Where("user_id = ? AND plan_id = ?", plan.UserID, plan.ID)
	group := r.URL.Query().Get("group_key")
	if group != "" {
		page, err := queryInt(r, "page", 1, 1, 1000000)
		if err != nil {
			fail(w, 422, err.Error())
			return
		}
		size, err := queryInt(r, "page_size", s.routingPageSize(), 1, 100)
		if err != nil {
			fail(w, 422, err.Error())
			return
		}
		switch group {
		case "auto_applied":
			query = query.Where("status = 'applied'")
		case "failed":
			query = query.Where("status = 'failed'")
		case "rejected":
			query = query.Where("status = 'rejected'")
		case "trash_candidates":
			query = query.Where("status NOT IN ? AND disposition = 'trash_candidate'", []string{"applied", "failed", "rejected"})
		case "needs_review", "ready_to_approve":
			query = query.Where("status NOT IN ? AND disposition <> 'trash_candidate' AND review_required = ?", []string{"applied", "failed", "rejected"}, group == "needs_review")
		default:
			writeJSON(w, 200, []any{})
			return
		}
		if bucket := r.URL.Query().Get("bucket_id"); bucket != "" {
			query = query.Where("primary_bucket_id = ?", bucket)
		} else if values, present := r.URL.Query()["path"]; present && len(values) > 0 {
			query = query.Where("primary_bucket_path = ?", values[0])
		} else {
			query = query.Where("primary_bucket_path IS NULL")
		}
		query = query.Order("created_at ASC").Offset((page - 1) * size).Limit(size)
	} else {
		if status := r.URL.Query().Get("status"); status != "" {
			query = query.Where("status = ?", status)
		}
		if bucket := r.URL.Query().Get("bucket_id"); bucket != "" {
			query = query.Where("primary_bucket_id = ?", bucket)
		}
	}
	items := []RoutingPlanItem{}
	if err := query.Find(&items).Error; err != nil {
		fail(w, 500, "Could not load plan items")
		return
	}
	out := []any{}
	for _, item := range items {
		out = append(out, routingPlanItemOut(item))
	}
	writeJSON(w, 200, out)
}

func routingAvailableLeaf(db *gorm.DB, userID, id string) (Bucket, error) {
	node, err := routingGetNode(db, userID, id)
	if err != nil || !node.IsLeaf || !node.Enabled {
		return node, errors.New("Target routing destination not found or unavailable")
	}
	seen := map[string]bool{node.ID: true}
	parentID := node.ParentID
	for parentID != nil {
		parent, err := routingGetNode(db, userID, *parentID)
		if err != nil || !parent.Enabled || seen[parent.ID] {
			return node, errors.New("Target routing destination not found or unavailable")
		}
		seen[parent.ID] = true
		parentID = parent.ParentID
	}
	return node, nil
}

func (s *Server) routingUpdatePlanItem(w http.ResponseWriter, r *http.Request) {
	plan, ok := s.requireRoutingPlan(w, r)
	if !ok {
		return
	}
	var body map[string]json.RawMessage
	if err := decodeBody(r, &body); err != nil {
		fail(w, 422, err.Error())
		return
	}
	var item RoutingPlanItem
	err := s.DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("user_id = ? AND plan_id = ? AND id = ?", plan.UserID, plan.ID, r.PathValue("item_id")).First(&item).Error; err != nil {
			return errors.New("Routing plan item not found")
		}
		if item.Status != "pending" && item.Status != "failed" {
			return errors.New("Only pending or failed routing plan items can be edited")
		}
		updates := map[string]any{}
		for api, column := range map[string]string{"suggested_description": "suggested_description", "suggested_caption": "suggested_caption", "suggested_tags": "suggested_tags_json", "suggested_location": "suggested_location_json"} {
			if raw, found := body[api]; found {
				if string(raw) == "null" {
					updates[column] = nil
					continue
				}
				if api == "suggested_tags" {
					var tags []string
					if json.Unmarshal(raw, &tags) != nil {
						return errors.New("suggested_tags must be a list of strings")
					}
					updates[column] = string(raw)
				} else if api == "suggested_location" {
					var location map[string]any
					if json.Unmarshal(raw, &location) != nil {
						return errors.New("suggested_location must be an object")
					}
					updates[column] = string(raw)
				} else {
					var text string
					if json.Unmarshal(raw, &text) != nil {
						return errors.New(api + " must be a string")
					}
					updates[column] = text
				}
			}
		}
		if raw, found := body["primary_bucket_id"]; found {
			var id *string
			if json.Unmarshal(raw, &id) != nil {
				return errors.New("primary_bucket_id must be a string or null")
			}
			if id == nil {
				updates["primary_bucket_id"], updates["primary_bucket_path"], updates["disposition"] = nil, nil, "review"
			} else {
				target, err := routingAvailableLeaf(tx, plan.UserID, *id)
				if err != nil {
					return err
				}
				updates["primary_bucket_id"], updates["primary_bucket_path"], updates["disposition"] = target.ID, target.Path, "keep"
				if target.DestinationType == "immich_trash" {
					updates["disposition"] = "trash_candidate"
				}
				if err := s.routingLearnCorrection(tx, plan.UserID, item.AssetID, item.PrimaryBucketID, target.ID); err != nil {
					return err
				}
			}
		}
		if len(updates) == 0 {
			return nil
		}
		updates["updated_at"] = time.Now().UTC()
		return tx.Model(&RoutingPlanItem{}).Where("user_id = ? AND plan_id = ? AND id = ?", plan.UserID, plan.ID, item.ID).Updates(updates).Error
	})
	if err != nil {
		code := 400
		if err.Error() == "Routing plan item not found" {
			code = 404
		}
		fail(w, code, err.Error())
		return
	}
	if err := s.DB.Where("user_id = ? AND plan_id = ? AND id = ?", plan.UserID, plan.ID, item.ID).First(&item).Error; err != nil {
		fail(w, 500, "Could not load updated item")
		return
	}
	writeJSON(w, 200, routingPlanItemOut(item))
}

type routingActionRequest struct {
	ItemIDs     []string `json:"item_ids"`
	BucketID    *string  `json:"bucket_id"`
	Disposition *string  `json:"disposition"`
}

func routingActionItems(db *gorm.DB, plan RoutingPlan, body routingActionRequest, reject bool) ([]RoutingPlanItem, error) {
	items := []RoutingPlanItem{}
	query := db.Where("user_id = ? AND plan_id = ? AND status IN ?", plan.UserID, plan.ID, []string{"pending", "failed"})
	if len(body.ItemIDs) > 0 {
		if body.BucketID != nil {
			query = query.Where("(id IN ? OR primary_bucket_id = ?)", body.ItemIDs, *body.BucketID)
		} else {
			query = query.Where("id IN ?", body.ItemIDs)
		}
	} else if body.BucketID != nil {
		query = query.Where("primary_bucket_id = ?", *body.BucketID)
	}
	if err := query.Find(&items).Error; err != nil {
		return nil, err
	}
	if reject && len(items) == 0 && len(body.ItemIDs) == 0 {
		err := db.Where("user_id = ? AND plan_id = ? AND status IN ?", plan.UserID, plan.ID, []string{"pending", "failed"}).Find(&items).Error
		return items, err
	}
	return items, nil
}

func (s *Server) routingApprovePlan(w http.ResponseWriter, r *http.Request) {
	plan, ok := s.requireRoutingPlan(w, r)
	if !ok {
		return
	}
	var body routingActionRequest
	if err := decodeBody(r, &body); err != nil {
		fail(w, 422, err.Error())
		return
	}
	items, err := routingActionItems(s.DB, plan, body, false)
	if err != nil {
		fail(w, 500, "Could not load items")
		return
	}
	ids := []string{}
	for _, item := range items {
		ids = append(ids, item.ID)
	}
	var count int64
	if len(ids) > 0 {
		result := s.DB.Model(&RoutingPlanItem{}).Where("user_id = ? AND plan_id = ? AND id IN ? AND status IN ?", plan.UserID, plan.ID, ids, []string{"pending", "failed"}).Updates(map[string]any{"status": "approved", "error_message": nil})
		if result.Error != nil {
			fail(w, 500, "Could not approve items")
			return
		}
		count = result.RowsAffected
	}
	applied, failed, err := s.ApplyPlanItems(r.Context(), plan.UserID, plan.ID, ids)
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"approved": count, "applied": applied, "failed": failed})
}

func (s *Server) routingRejectPlan(w http.ResponseWriter, r *http.Request) {
	plan, ok := s.requireRoutingPlan(w, r)
	if !ok {
		return
	}
	var body routingActionRequest
	if err := decodeBody(r, &body); err != nil {
		fail(w, 422, err.Error())
		return
	}
	items, err := routingActionItems(s.DB, plan, body, true)
	if err != nil {
		fail(w, 500, "Could not load items")
		return
	}
	ids := []string{}
	for _, item := range items {
		ids = append(ids, item.ID)
	}
	var count int64
	if len(ids) > 0 {
		result := s.DB.Model(&RoutingPlanItem{}).Where("user_id = ? AND plan_id = ? AND id IN ? AND status IN ?", plan.UserID, plan.ID, ids, []string{"pending", "failed"}).Updates(map[string]any{"status": "rejected", "error_message": nil})
		if result.Error != nil {
			fail(w, 500, "Could not reject items")
			return
		}
		count = result.RowsAffected
	}
	writeJSON(w, 200, map[string]any{"rejected": count})
}

func (s *Server) routingLearnCorrection(db *gorm.DB, userID, assetID string, fromID *string, toID string) error {
	var setting AppSetting
	if db.Where("user_id = ? AND key = ?", userID, "routing_learn_from_corrections").First(&setting).Error != nil {
		return nil
	}
	if setting.Value == nil {
		return nil
	}
	switch strings.ToLower(strings.TrimSpace(*setting.Value)) {
	case "1", "true", "yes", "on":
	default:
		return nil
	}
	if toID == "" || (fromID != nil && *fromID == toID) {
		return nil
	}
	note := assetID
	var asset Asset
	if db.Where("user_id = ? AND id = ?", userID, assetID).First(&asset).Error == nil {
		if asset.OriginalFilename != nil && *asset.OriginalFilename != "" {
			note = *asset.OriginalFilename
		} else if asset.ImmichID != "" {
			note = asset.ImmichID
		}
	}
	add := func(bucketID, kind string) error {
		var count int64
		if err := db.Model(&Bucket{}).Where("user_id = ? AND id = ?", userID, bucketID).Count(&count).Error; err != nil {
			return err
		}
		if count == 0 {
			return nil
		}
		return db.Create(&RoutingExample{ID: newID(), UserID: userID, BucketID: bucketID, AssetID: &assetID, ExampleType: kind, Source: "correction", Note: &note}).Error
	}
	if fromID != nil {
		if err := add(*fromID, "negative"); err != nil {
			return err
		}
	}
	return add(toID, "positive")
}

func (s *Server) routingMovePlanItems(w http.ResponseWriter, r *http.Request) {
	plan, ok := s.requireRoutingPlan(w, r)
	if !ok {
		return
	}
	var body struct {
		ItemIDs        []string `json:"item_ids"`
		TargetBucketID string   `json:"target_bucket_id"`
	}
	if err := decodeBody(r, &body); err != nil {
		fail(w, 422, err.Error())
		return
	}
	if body.ItemIDs == nil || body.TargetBucketID == "" {
		fail(w, 422, "item_ids and target_bucket_id are required")
		return
	}
	count := 0
	err := s.DB.Transaction(func(tx *gorm.DB) error {
		target, err := routingAvailableLeaf(tx, plan.UserID, body.TargetBucketID)
		if err != nil {
			return err
		}
		items := []RoutingPlanItem{}
		if err := tx.Where("user_id = ? AND plan_id = ? AND id IN ?", plan.UserID, plan.ID, body.ItemIDs).Find(&items).Error; err != nil {
			return err
		}
		for _, item := range items {
			disposition := item.Disposition
			if target.DestinationType == "immich_trash" {
				disposition = "trash_candidate"
			} else if disposition == "trash_candidate" {
				disposition = "review"
			}
			if err := tx.Model(&RoutingPlanItem{}).Where("user_id = ? AND plan_id = ? AND id = ?", plan.UserID, plan.ID, item.ID).Updates(map[string]any{"primary_bucket_id": target.ID, "primary_bucket_path": target.Path, "disposition": disposition}).Error; err != nil {
				return err
			}
			if err := s.routingLearnCorrection(tx, plan.UserID, item.AssetID, item.PrimaryBucketID, target.ID); err != nil {
				return err
			}
			count++
		}
		return nil
	})
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	writeJSON(w, 200, map[string]int{"moved": count})
}

func (s *Server) routingApplyPlan(w http.ResponseWriter, r *http.Request) {
	plan, ok := s.requireRoutingPlan(w, r)
	if !ok {
		return
	}
	items := []RoutingPlanItem{}
	if err := s.DB.Where("user_id = ? AND plan_id = ? AND status = 'approved'", plan.UserID, plan.ID).Find(&items).Error; err != nil {
		fail(w, 500, "Could not load approved items")
		return
	}
	ids := []string{}
	for _, item := range items {
		ids = append(ids, item.ID)
	}
	applied, failed, err := s.ApplyPlanItems(r.Context(), plan.UserID, plan.ID, ids)
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	writeJSON(w, 200, map[string]int{"applied": applied, "failed": failed})
}
