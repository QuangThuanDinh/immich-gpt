package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"gorm.io/gorm"
)

var routingEvaluationGate = make(chan struct{}, 1)

type routingEvaluationInput struct {
	ID                  *string `json:"id"`
	ImmichID            string  `json:"immich_id"`
	ExpectedTag         *string `json:"expected_tag"`
	ExpectedAbsentTag   *string `json:"expected_absent_tag"`
	ExpectedDestination *string `json:"expected_destination"`
}

type routingEvaluationRequest struct {
	Items []routingEvaluationInput `json:"items"`
}

func routingEvaluationLock(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case routingEvaluationGate <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Server) RegisterEvaluationRoutes() {
	s.Handle("GET /api/routing/evaluation", s.routingEvaluationGet)
	s.Handle("PUT /api/routing/evaluation", s.routingEvaluationSave)
	s.Handle("POST /api/routing/evaluation/run/start", s.routingEvaluationPrepare)
	s.Handle("POST /api/routing/evaluation/run", s.routingEvaluationRun)
	s.Handle("POST /api/routing/evaluation/items/{item_id}/run", s.routingEvaluationRunItem)
}

func routingEvaluationTags(value *string) []string {
	tags := []string{}
	if value != nil {
		for _, tag := range strings.Split(*value, ",") {
			if tag = strings.TrimSpace(tag); tag != "" {
				tags = append(tags, tag)
			}
		}
	}
	return tags
}

func routingNormalizeExpectedTags(value **string) error {
	if *value == nil {
		return nil
	}
	if utf8.RuneCountInString(**value) > 255 {
		return errors.New("Expected tags cannot exceed 255 characters")
	}
	tags := strings.Split(**value, ",")
	allEmpty := true
	for i, tag := range tags {
		tags[i] = strings.TrimSpace(tag)
		if tags[i] != "" {
			allEmpty = false
		}
	}
	if allEmpty {
		*value = nil
		return nil
	}
	for _, tag := range tags {
		if tag == "" {
			return errors.New("Expected tags must not contain empty entries")
		}
		if strings.IndexFunc(tag, unicode.IsSpace) >= 0 {
			return errors.New("Each expected tag must not contain spaces")
		}
	}
	normalized := strings.Join(tags, ",")
	*value = &normalized
	return nil
}

func routingEvaluationChecks(item RoutingEvaluationItem) int {
	checks := len(routingEvaluationTags(item.ExpectedTag)) + len(routingEvaluationTags(item.ExpectedAbsentTag))
	if item.ExpectedDestination != nil && *item.ExpectedDestination != "" {
		checks++
	}
	return checks
}

func routingEvaluationClear() map[string]any {
	return map[string]any{
		"result_description": nil, "result_tags_json": nil, "result_destination": nil,
		"result_disposition": nil, "tag_matched": nil, "absent_tag_matched": nil,
		"destination_matched": nil, "score": nil, "max_score": nil, "error_message": nil,
		"evaluated_at": nil,
	}
}

func routingSameString(a, b *string) bool {
	return (a == nil && b == nil) || (a != nil && b != nil && *a == *b)
}

func routingGetEvaluation(db *gorm.DB, userID string) (RoutingEvaluation, error) {
	var evaluation RoutingEvaluation
	err := db.Where("user_id = ?", userID).First(&evaluation).Error
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return evaluation, err
	}
	evaluation = RoutingEvaluation{ID: newID(), UserID: userID}
	err = db.Create(&evaluation).Error
	return evaluation, err
}

func routingEvaluationItems(db *gorm.DB, evaluation RoutingEvaluation) ([]RoutingEvaluationItem, error) {
	items := []RoutingEvaluationItem{}
	err := db.Where("user_id = ? AND evaluation_id = ?", evaluation.UserID, evaluation.ID).Order("position ASC").Limit(100).Find(&items).Error
	return items, err
}

func routingEvaluationOut(db *gorm.DB, userID string) (map[string]any, error) {
	evaluation, err := routingGetEvaluation(db, userID)
	if err != nil {
		return nil, err
	}
	items, err := routingEvaluationItems(db, evaluation)
	if err != nil {
		return nil, err
	}
	if evaluation.TotalScore != nil {
		total, maximum := 0.0, 0.0
		for _, item := range items {
			if item.Score != nil {
				total += *item.Score
			}
			if routingEvaluationChecks(item) > 0 {
				maximum++
			}
		}
		total = math.Round(total*10000) / 10000
		if *evaluation.TotalScore != total || evaluation.MaxScore == nil || *evaluation.MaxScore != maximum {
			if err := db.Model(&RoutingEvaluation{}).Where("user_id = ? AND id = ?", userID, evaluation.ID).Updates(map[string]any{"total_score": total, "max_score": maximum}).Error; err != nil {
				return nil, err
			}
			evaluation.TotalScore, evaluation.MaxScore = &total, &maximum
		}
	}
	outItems := []any{}
	for _, item := range items {
		out := routingMap(item)
		tags := []string{}
		_ = json.Unmarshal(item.ResultTagsJSON, &tags)
		if tags == nil {
			tags = []string{}
		}
		out["result_tags"] = tags
		for _, key := range []string{"user_id", "evaluation_id", "position", "result_tags_json", "created_at", "updated_at"} {
			delete(out, key)
		}
		outItems = append(outItems, out)
	}
	return map[string]any{"items": outItems, "total_score": evaluation.TotalScore, "max_score": evaluation.MaxScore, "evaluated_at": evaluation.EvaluatedAt}, nil
}

func (s *Server) routingValidateEvaluation(userID string, inputs []routingEvaluationInput) error {
	if len(inputs) > 100 {
		return errors.New("Evaluation cannot contain more than 100 items")
	}
	seen := map[string]bool{}
	nodes, err := routingNodes(s.DB, userID)
	if err != nil {
		return err
	}
	destinations := map[string]bool{"__trash__": true}
	for _, node := range nodes {
		if _, err := routingAvailableLeaf(s.DB, userID, node.ID); err == nil {
			destinations[node.Path] = true
		}
	}
	for i := range inputs {
		input := &inputs[i]
		input.ImmichID = strings.TrimSpace(input.ImmichID)
		if input.ImmichID == "" || utf8.RuneCountInString(input.ImmichID) > 255 {
			return errors.New("Image ID is required and must not exceed 255 characters")
		}
		if input.ID != nil {
			if seen[*input.ID] {
				return errors.New("Duplicate evaluation item IDs are not allowed")
			}
			seen[*input.ID] = true
		}
		if err := routingNormalizeExpectedTags(&input.ExpectedTag); err != nil {
			return err
		}
		if err := routingNormalizeExpectedTags(&input.ExpectedAbsentTag); err != nil {
			return err
		}
		if input.ExpectedDestination != nil {
			dest := strings.TrimSpace(*input.ExpectedDestination)
			if utf8.RuneCountInString(dest) > 1000 {
				return errors.New("Expected destination cannot exceed 1000 characters")
			}
			if dest == "" {
				input.ExpectedDestination = nil
			} else if !destinations[dest] {
				return fmt.Errorf("Invalid evaluation destinations: %s", dest)
			} else {
				input.ExpectedDestination = &dest
			}
		}
	}
	return nil
}

func (s *Server) routingSaveEvaluation(userID string, inputs []routingEvaluationInput, prepare bool) error {
	if err := s.routingValidateEvaluation(userID, inputs); err != nil {
		return err
	}
	return s.DB.Transaction(func(tx *gorm.DB) error {
		evaluation, err := routingGetEvaluation(tx, userID)
		if err != nil {
			return err
		}
		items, err := routingEvaluationItems(tx, evaluation)
		if err != nil {
			return err
		}
		existing := map[string]RoutingEvaluationItem{}
		for _, item := range items {
			existing[item.ID] = item
		}
		for _, input := range inputs {
			if input.ID != nil {
				if _, ok := existing[*input.ID]; !ok {
					return fmt.Errorf("Evaluation item %s was not found", *input.ID)
				}
			}
		}
		retained, changed := map[string]bool{}, false
		maximum := 0.0
		for position, input := range inputs {
			item := RoutingEvaluationItem{}
			if input.ID != nil {
				item = existing[*input.ID]
			}
			newItem := item.ID == ""
			configChanged := item.ImmichID != input.ImmichID || !routingSameString(item.ExpectedTag, input.ExpectedTag) || !routingSameString(item.ExpectedAbsentTag, input.ExpectedAbsentTag) || !routingSameString(item.ExpectedDestination, input.ExpectedDestination)
			if newItem {
				item.ID = newID()
				item.UserID = userID
				item.EvaluationID = evaluation.ID
			}
			item.Position, item.ImmichID = position, input.ImmichID
			item.ExpectedTag, item.ExpectedAbsentTag, item.ExpectedDestination = input.ExpectedTag, input.ExpectedAbsentTag, input.ExpectedDestination
			retained[item.ID] = true
			if routingEvaluationChecks(item) > 0 {
				maximum++
			}
			if newItem {
				if err := tx.Create(&item).Error; err != nil {
					return err
				}
			} else {
				update := map[string]any{"position": position, "immich_id": input.ImmichID, "expected_tag": input.ExpectedTag, "expected_absent_tag": input.ExpectedAbsentTag, "expected_destination": input.ExpectedDestination}
				if configChanged || prepare {
					for key, value := range routingEvaluationClear() {
						update[key] = value
					}
				}
				if err := tx.Model(&RoutingEvaluationItem{}).Where("user_id = ? AND evaluation_id = ? AND id = ?", userID, evaluation.ID, item.ID).Updates(update).Error; err != nil {
					return err
				}
			}
			if newItem || configChanged {
				changed = true
			}
		}
		for _, item := range items {
			if !retained[item.ID] {
				if err := tx.Where("user_id = ? AND evaluation_id = ? AND id = ?", userID, evaluation.ID, item.ID).Delete(&RoutingEvaluationItem{}).Error; err != nil {
					return err
				}
				changed = true
			}
		}
		if prepare || changed {
			update := map[string]any{"total_score": nil, "max_score": nil, "evaluated_at": nil}
			if prepare {
				update["total_score"], update["max_score"] = 0.0, maximum
			}
			return tx.Model(&RoutingEvaluation{}).Where("user_id = ? AND id = ?", userID, evaluation.ID).Updates(update).Error
		}
		return nil
	})
}

func (s *Server) routingEvaluationGet(w http.ResponseWriter, r *http.Request) {
	if err := routingEvaluationLock(r.Context()); err != nil {
		fail(w, 408, err.Error())
		return
	}
	defer func() { <-routingEvaluationGate }()
	out, err := routingEvaluationOut(s.DB, s.User(r).ID)
	if err != nil {
		fail(w, 500, "Could not load evaluation")
		return
	}
	writeJSON(w, 200, out)
}

func (s *Server) routingEvaluationSave(w http.ResponseWriter, r *http.Request) {
	s.routingEvaluationSaveHandler(w, r, false)
}

func (s *Server) routingEvaluationPrepare(w http.ResponseWriter, r *http.Request) {
	// The React client runs the returned item IDs individually; starting here
	// must only clear results, not enqueue a second copy of the evaluation.
	s.routingEvaluationSaveHandler(w, r, true)
}

func (s *Server) routingEvaluationSaveHandler(w http.ResponseWriter, r *http.Request, prepare bool) {
	var body routingEvaluationRequest
	if err := decodeBody(r, &body); err != nil {
		fail(w, 422, err.Error())
		return
	}
	if err := routingEvaluationLock(r.Context()); err != nil {
		fail(w, 408, err.Error())
		return
	}
	defer func() { <-routingEvaluationGate }()
	if err := s.routingSaveEvaluation(s.User(r).ID, body.Items, prepare); err != nil {
		fail(w, 400, err.Error())
		return
	}
	out, err := routingEvaluationOut(s.DB, s.User(r).ID)
	if err != nil {
		fail(w, 500, "Could not load evaluation")
		return
	}
	writeJSON(w, 200, out)
}

type routingEvaluationRunResult struct {
	State map[string]any
	Err   error
}

func (s *Server) routingEvaluationSubmit(w http.ResponseWriter, r *http.Request, execute func(context.Context) (map[string]any, error)) {
	results := make(chan routingEvaluationRunResult, 1)
	if s.Jobs == nil {
		fail(w, 503, "Job manager is not running")
		return
	}
	err := s.Jobs.Submit(r.Context(), func(ctx context.Context) {
		defer func() {
			if recover() != nil {
				results <- routingEvaluationRunResult{Err: errors.New("Evaluation failed unexpectedly")}
			}
		}()
		state, err := execute(ctx)
		results <- routingEvaluationRunResult{state, err}
	})
	if err != nil {
		fail(w, 503, err.Error())
		return
	}
	select {
	case <-r.Context().Done():
		return
	case <-s.Jobs.Done():
		fail(w, 503, "Job manager is shutting down")
		return
	case result := <-results:
		if result.Err != nil {
			fail(w, 400, result.Err.Error())
			return
		}
		writeJSON(w, 200, result.State)
	}
}

func (s *Server) routingEvaluationRun(w http.ResponseWriter, r *http.Request) {
	var body routingEvaluationRequest
	if err := decodeBody(r, &body); err != nil {
		fail(w, 422, err.Error())
		return
	}
	userID := s.User(r).ID
	if err := s.routingValidateEvaluation(userID, body.Items); err != nil {
		fail(w, 400, err.Error())
		return
	}
	s.routingEvaluationSubmit(w, r, func(ctx context.Context) (map[string]any, error) {
		if err := routingEvaluationLock(ctx); err != nil {
			return nil, err
		}
		defer func() { <-routingEvaluationGate }()
		if err := s.routingSaveEvaluation(userID, body.Items, true); err != nil {
			return nil, err
		}
		evaluation, err := routingGetEvaluation(s.DB, userID)
		if err != nil {
			return nil, err
		}
		items, err := routingEvaluationItems(s.DB, evaluation)
		if err != nil {
			return nil, err
		}
		for _, item := range items {
			if err := s.routingEvaluateItem(ctx, userID, item.ID); err != nil {
				return nil, err
			}
		}
		return routingEvaluationOut(s.DB, userID)
	})
}

func (s *Server) routingEvaluationRunItem(w http.ResponseWriter, r *http.Request) {
	userID, itemID := s.User(r).ID, r.PathValue("item_id")
	s.routingEvaluationSubmit(w, r, func(ctx context.Context) (map[string]any, error) {
		if err := routingEvaluationLock(ctx); err != nil {
			return nil, err
		}
		defer func() { <-routingEvaluationGate }()
		if err := s.routingEvaluateItem(ctx, userID, itemID); err != nil {
			return nil, err
		}
		return routingEvaluationOut(s.DB, userID)
	})
}

func routingEvaluationScore(item RoutingEvaluationItem, result *RoutingPlanItem) map[string]any {
	tags := []string{}
	_ = json.Unmarshal(result.SuggestedTagsJSON, &tags)
	keys := map[string]bool{}
	fold := cases.Fold()
	for _, tag := range tags {
		keys[fold.String(tag)] = true
	}
	expected, absent := routingEvaluationTags(item.ExpectedTag), routingEvaluationTags(item.ExpectedAbsentTag)
	update := map[string]any{
		"result_description": result.SuggestedDescription, "result_tags_json": string(jsonBytes(tags)),
		"result_destination": result.PrimaryBucketPath, "result_disposition": result.Disposition,
		"tag_matched": nil, "absent_tag_matched": nil, "destination_matched": nil, "error_message": nil,
	}
	if result.Disposition == "trash_candidate" {
		update["result_destination"] = "__trash__"
	}
	matches := 0
	if len(expected) > 0 {
		all := true
		for _, tag := range expected {
			if keys[fold.String(tag)] {
				matches++
			} else {
				all = false
			}
		}
		update["tag_matched"] = all
	}
	if len(absent) > 0 {
		all := true
		for _, tag := range absent {
			if !keys[fold.String(tag)] {
				matches++
			} else {
				all = false
			}
		}
		update["absent_tag_matched"] = all
	}
	if item.ExpectedDestination != nil {
		destination := ""
		if result.PrimaryBucketPath != nil {
			destination = *result.PrimaryBucketPath
		}
		if result.Disposition == "trash_candidate" {
			destination = "__trash__"
		}
		match := destination == *item.ExpectedDestination
		update["destination_matched"] = match
		if match {
			matches++
		}
	}
	score, maximum := 0.0, 0.0
	if checks := routingEvaluationChecks(item); checks > 0 {
		maximum = 1
		score = math.Round(float64(matches)/float64(checks)*10000) / 10000
	}
	update["score"], update["max_score"] = score, maximum
	return update
}

func (s *Server) routingEvaluateItem(ctx context.Context, userID, itemID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	evaluation, err := routingGetEvaluation(s.DB, userID)
	if err != nil {
		return err
	}
	var item RoutingEvaluationItem
	if err := s.DB.Where("user_id = ? AND evaluation_id = ? AND id = ?", userID, evaluation.ID, itemID).First(&item).Error; err != nil {
		return fmt.Errorf("Evaluation item %s was not found", itemID)
	}
	nodes, err := routingNodes(s.DB, userID)
	if err != nil {
		return err
	}
	hasLeaves := false
	for _, node := range nodes {
		if _, err := routingAvailableLeaf(s.DB, userID, node.ID); err == nil {
			hasLeaves = true
			break
		}
	}
	if !hasLeaves {
		return errors.New("No enabled routing leaves configured")
	}
	if _, err := s.ProviderForUser(userID); err != nil {
		return err
	}
	if _, err := s.NewImmichClient(userID); err != nil {
		return err
	}
	var asset Asset
	err = s.DB.Where("user_id = ? AND immich_id = ?", userID, item.ImmichID).First(&asset).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		var synced *Asset
		synced, err = s.SyncImmichAsset(ctx, userID, item.ImmichID)
		if err == nil && synced != nil {
			asset = *synced
		}
	}
	var result *RoutingPlanItem
	if err == nil {
		result, err = s.ClassifyAsset(ctx, userID, asset)
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	update := map[string]any{}
	if err != nil || result == nil {
		if err == nil {
			err = errors.New("AI returned no routing result")
		}
		update = routingEvaluationClear()
		update["result_tags_json"], update["score"], update["max_score"] = "[]", 0.0, 0.0
		if routingEvaluationChecks(item) > 0 {
			update["max_score"] = 1.0
		}
		if item.ExpectedTag != nil {
			update["tag_matched"] = false
		}
		if item.ExpectedAbsentTag != nil {
			update["absent_tag_matched"] = false
		}
		if item.ExpectedDestination != nil {
			update["destination_matched"] = false
		}
		update["error_message"] = routingTruncate(err.Error(), 1000)
	} else {
		if result.PrimaryBucketID != nil {
			if leaf, err := routingGetNode(s.DB, userID, *result.PrimaryBucketID); err == nil && leaf.DestinationType == "immich_trash" {
				result.Disposition = "trash_candidate"
			}
		}
		update = routingEvaluationScore(item, result)
	}
	now := time.Now().UTC()
	update["evaluated_at"] = now
	if err := s.DB.Model(&RoutingEvaluationItem{}).Where("user_id = ? AND evaluation_id = ? AND id = ?", userID, evaluation.ID, itemID).Updates(update).Error; err != nil {
		return err
	}
	if err := s.DB.Model(&RoutingEvaluation{}).Where("user_id = ? AND id = ?", userID, evaluation.ID).Updates(map[string]any{"total_score": 0.0, "evaluated_at": now}).Error; err != nil {
		return err
	}
	_, err = routingEvaluationOut(s.DB, userID)
	return err
}
