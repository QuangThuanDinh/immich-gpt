package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"
)

type AIRoutingPath struct {
	Path       string  `json:"path"`
	Confidence float64 `json:"confidence"`
}
type AIRoutingMetadata struct {
	Description *string         `json:"description"`
	Tags        []string        `json:"tags"`
	Location    json.RawMessage `json:"location"`
	Caption     *string         `json:"caption"`
}
type AIRoutingResult struct {
	Disposition       string            `json:"disposition"`
	PrimaryPath       *string           `json:"primary_path"`
	PrimaryConfidence *float64          `json:"primary_confidence"`
	SecondaryPaths    []AIRoutingPath   `json:"secondary_paths"`
	ReviewRequired    bool              `json:"review_required"`
	ReviewReasons     []string          `json:"review_reasons"`
	ReasonCodes       []string          `json:"reason_codes"`
	SafetyFlags       map[string]bool   `json:"safety_flags"`
	QualityFlags      map[string]bool   `json:"quality_flags"`
	Metadata          AIRoutingMetadata `json:"metadata"`
}
type routingCandidate struct {
	leaf          Bucket
	confidence    float64
	reviewReasons []string
}

func decodeRoutingResult(raw map[string]any) (AIRoutingResult, error) {
	result := AIRoutingResult{Disposition: "review", ReviewRequired: true, SafetyFlags: map[string]bool{}, QualityFlags: map[string]bool{}}
	data, err := json.Marshal(raw)
	if err != nil {
		return result, err
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return result, fmt.Errorf("invalid routing response: %w", err)
	}
	if result.Disposition != "keep" && result.Disposition != "review" && result.Disposition != "trash_candidate" {
		return result, errors.New("invalid routing disposition")
	}
	if result.PrimaryConfidence != nil && (*result.PrimaryConfidence < 0 || *result.PrimaryConfidence > 1) {
		return result, errors.New("primary confidence must be between 0 and 1")
	}
	for _, path := range result.SecondaryPaths {
		if path.Confidence < 0 || path.Confidence > 1 {
			return result, errors.New("secondary confidence must be between 0 and 1")
		}
	}
	return result, nil
}
func leafRules(leaf Bucket, confidence float64, safety, quality map[string]bool) (bool, []string, error) {
	reasons := []string{}
	var privacy map[string]string
	if len(leaf.PrivacyRulesJSON) > 0 {
		if err := json.Unmarshal(leaf.PrivacyRulesJSON, &privacy); err != nil {
			return false, nil, err
		}
	}
	for _, flag := range []string{"faces_visible", "children_visible", "address_visible", "documents_visible", "license_plate_visible", "private_info_visible"} {
		if !safety[flag] {
			continue
		}
		switch privacy[flag] {
		case "reject":
			return true, []string{flag + "_rejected"}, nil
		case "review":
			reasons = append(reasons, flag+"_requires_review")
		case "tag":
			reasons = append(reasons, flag+"_tagged")
		}
	}
	for _, rule := range []struct {
		allowed bool
		flag    string
	}{{leaf.AllowBlurry, "blurry"}, {leaf.AllowDark, "dark"}, {leaf.AllowScreenshot, "screenshot"}} {
		if !rule.allowed && quality[rule.flag] {
			return true, []string{rule.flag + "_rejected"}, nil
		}
	}
	if !leaf.AllowDuplicate && quality["duplicate_candidate"] {
		reasons = append(reasons, "duplicate_requires_review")
	}
	if leaf.MinimumQuality == "high" && quality["low_quality"] {
		return true, []string{"quality_below_minimum"}, nil
	}
	if leaf.ReviewBelowThreshold != nil && confidence < *leaf.ReviewBelowThreshold {
		reasons = append(reasons, "low_confidence")
	}
	return false, reasons, nil
}

func resolveRouting(userID, assetID string, result AIRoutingResult, leaves []Bucket) (*RoutingPlanItem, error) {
	byPath := map[string]Bucket{}
	for _, leaf := range leaves {
		path := leaf.Path
		if path == "" {
			path = leaf.Name
		}
		byPath[path] = leaf
	}
	suggestions := append([]AIRoutingPath(nil), result.SecondaryPaths...)
	if result.PrimaryPath != nil && result.PrimaryConfidence != nil {
		suggestions = append([]AIRoutingPath{{Path: *result.PrimaryPath, Confidence: *result.PrimaryConfidence}}, suggestions...)
	}
	candidates := []routingCandidate{}
	seen := map[string]bool{}
	for _, suggestion := range suggestions {
		leaf, ok := byPath[suggestion.Path]
		if !ok || !leaf.Enabled || !leaf.IsLeaf || seen[leaf.ID] {
			continue
		}
		rejected, reasons, err := leafRules(leaf, suggestion.Confidence, result.SafetyFlags, result.QualityFlags)
		if err != nil {
			return nil, err
		}
		if rejected {
			continue
		}
		seen[leaf.ID] = true
		candidates = append(candidates, routingCandidate{leaf: leaf, confidence: suggestion.Confidence, reviewReasons: reasons})
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].leaf.Priority != candidates[j].leaf.Priority {
			return candidates[i].leaf.Priority < candidates[j].leaf.Priority
		}
		return candidates[i].confidence > candidates[j].confidence
	})
	reasons := append([]string(nil), result.ReviewReasons...)
	if result.ReviewRequired {
		reasons = append(reasons, "ai_requested_review")
	}
	item := &RoutingPlanItem{ID: newID(), UserID: userID, AssetID: assetID, Disposition: result.Disposition, Status: "pending", SuggestedDescription: result.Metadata.Description, SuggestedCaption: result.Metadata.Caption, SuggestedTagsJSON: jsonBytes(result.Metadata.Tags), SuggestedLocationJSON: result.Metadata.Location, ReasonCodesJSON: jsonBytes(result.ReasonCodes), SafetyFlagsJSON: jsonBytes(result.SafetyFlags), QualityFlagsJSON: jsonBytes(result.QualityFlags)}
	secondary := []string{}
	if len(candidates) == 0 {
		reasons = append(reasons, "no_matching_destination")
	} else {
		primary := candidates[0]
		path := primary.leaf.Path
		if path == "" {
			path = primary.leaf.Name
		}
		item.PrimaryBucketID = &primary.leaf.ID
		item.PrimaryBucketPath = &path
		item.Confidence = &primary.confidence
		reasons = append(reasons, primary.reviewReasons...)
		if !primary.leaf.Exclusive && primary.leaf.AllowSecondary {
			for _, candidate := range candidates[1:] {
				secondary = append(secondary, candidate.leaf.ID)
			}
		}
		if primary.leaf.DestinationType == "immich_trash" {
			item.Disposition = "trash_candidate"
		}
		item.ReviewRequired = len(reasons) > 0
		item.AutoApply = !item.ReviewRequired && primary.leaf.AutoApplyEnabled && primary.confidence >= primary.leaf.AutoApplyThreshold
		if item.AutoApply {
			item.Status = "approved"
		}
	}
	item.ReviewRequired = len(reasons) > 0 || len(candidates) == 0
	item.ReviewReasonsJSON = jsonBytes(uniqueStrings(reasons))
	item.SecondaryBucketIDsJSON = jsonBytes(secondary)
	if item.SuggestedTagsJSON == nil || string(item.SuggestedTagsJSON) == "null" {
		item.SuggestedTagsJSON = json.RawMessage("[]")
	}
	return item, nil
}

type aiUserLimiter struct {
	slots chan struct{}
	refs  int
}

func (m *JobManager) acquireAI(ctx context.Context, userID string, concurrency int) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	limiter := m.userAI[userID]
	if limiter == nil {
		limiter = &aiUserLimiter{slots: make(chan struct{}, concurrency)}
		m.userAI[userID] = limiter
	}
	limiter.refs++
	m.mu.Unlock()
	releaseRef := func() {
		m.mu.Lock()
		limiter.refs--
		if limiter.refs == 0 {
			delete(m.userAI, userID)
		}
		m.mu.Unlock()
	}
	select {
	case limiter.slots <- struct{}{}:
		return func() { <-limiter.slots; releaseRef() }, nil
	case <-ctx.Done():
		releaseRef()
		return nil, ctx.Err()
	}
}
func recognizedFaces(asset Asset) ([]FaceAnnotation, error) {
	var faces []FaceAnnotation
	if len(asset.FacesJSON) > 0 {
		if err := json.Unmarshal(asset.FacesJSON, &faces); err != nil {
			return nil, err
		}
	}
	result := []FaceAnnotation{}
	for _, face := range faces {
		if face.PersonID == "" || face.PersonName == "" {
			continue
		}
		face.Label = len(result) + 1
		result = append(result, face)
	}
	return result, nil
}
func assetPromptSummary(asset Asset, faces []FaceAnnotation) string {
	lines := []string{}
	for _, field := range []struct {
		name  string
		value *string
	}{{"Filename", asset.OriginalFilename}, {"Type", asset.AssetType}, {"City", asset.City}, {"Country", asset.Country}, {"Camera make", asset.CameraMake}, {"Camera model", asset.CameraModel}, {"Current description", asset.Description}} {
		if field.value != nil {
			lines = append(lines, field.name+": "+*field.value)
		}
	}
	if asset.FileCreatedAt != nil {
		lines = append(lines, "Date: "+asset.FileCreatedAt.Format(time.RFC3339))
	}
	if len(asset.TagsJSON) > 0 {
		lines = append(lines, "Current tags: "+string(asset.TagsJSON))
	}
	if len(faces) > 0 {
		lines = append(lines, "Trusted Immich identity labels (matching numbered face boxes):")
		for _, face := range faces {
			lines = append(lines, fmt.Sprintf("Face %d = %s", face.Label, face.PersonName))
		}
		lines = append(lines, "Use every trusted name exactly as written in metadata.description. Do not mention boxes, labels, coordinates or face recognition.")
	}
	return strings.Join(lines, "\n")
}
func missingIdentityNames(raw map[string]any, faces []FaceAnnotation) []string {
	description := strings.ToLower(stringValue(mapValue(raw["metadata"])["description"]))
	names := []string{}
	for _, face := range faces {
		if !strings.Contains(description, strings.ToLower(face.PersonName)) {
			names = append(names, face.PersonName)
		}
	}
	return uniqueStrings(names)
}
func (s *Server) ClassifyAsset(ctx context.Context, userID string, asset Asset) (*RoutingPlanItem, error) {
	return s.classifyAsset(ctx, userID, asset, nil)
}
func (s *Server) classifyAsset(ctx context.Context, userID string, asset Asset, jobID *string) (item *RoutingPlanItem, err error) {
	if asset.UserID != userID {
		return nil, errors.New("asset does not belong to user")
	}
	provider, err := s.ProviderForUser(userID)
	if err != nil {
		return nil, err
	}
	prompt, err := s.CompileRoutingPrompt(userID)
	if err != nil {
		return nil, err
	}
	leaves, err := s.enabledLeaves(userID)
	if err != nil {
		return nil, err
	}
	faces, err := recognizedFaces(asset)
	if err != nil {
		return nil, err
	}
	run := PromptRun{ID: newID(), AssetID: asset.ID, JobRunID: jobID, ProviderName: provider.Provider, ModelName: &provider.Model, Status: "pending"}
	if err := s.DB.Create(&run).Error; err != nil {
		return nil, err
	}
	defer func() {
		status := "success"
		updates := map[string]any{"updated_at": time.Now().UTC()}
		if err != nil {
			status = "failed"
			if errors.Is(err, context.Canceled) || errors.Is(err, errJobStopped) {
				status = "cancelled"
			}
			updates["error_message"] = err.Error()
		}
		updates["status"] = status
		if updateErr := s.DB.Model(&run).Updates(updates).Error; updateErr != nil {
			err = errors.Join(err, updateErr)
		}
		if updateErr := s.DB.Model(&Asset{}).Where("id = ? AND user_id = ? AND (routing_last_prompt_at IS NULL OR routing_last_prompt_at < ? OR (routing_last_prompt_at = ? AND COALESCE(routing_last_prompt_id,'') <= ?))", asset.ID, userID, run.CreatedAt, run.CreatedAt, run.ID).Updates(map[string]any{"routing_last_status": status, "routing_last_prompt_at": run.CreatedAt, "routing_last_prompt_id": run.ID}).Error; updateErr != nil {
			err = errors.Join(err, updateErr)
		}
	}()
	concurrency, err := s.processingConcurrency(userID)
	if err != nil {
		return nil, err
	}
	release, err := s.Jobs.acquireAI(ctx, userID, concurrency)
	if err != nil {
		return nil, err
	}
	defer release()
	image, err := s.PrepareImage(ctx, userID, asset.ImmichID, "thumbnail", faces)
	if err != nil {
		return nil, err
	}
	messages := []AIMessage{{Role: "system", Content: prompt}, {Role: "user", Content: "Classify this asset into the best routing leaf.\n\nAsset Metadata:\n" + assetPromptSummary(asset, faces) + "\nThe asset image is attached. Return JSON only."}}
	raw, err := provider.Classify(ctx, messages, image)
	if err != nil {
		return nil, err
	}
	if missing := missingIdentityNames(raw, faces); len(missing) > 0 {
		line := fmt.Sprintf("Identity caption retry for asset %s: omitted %d trusted names", asset.ImmichID, len(missing))
		if jobID != nil {
			if err := s.jobProgress(*jobID, nil, line); err != nil {
				return nil, err
			}
		} else {
			slog.Info(line)
		}
		messages = append(messages, AIMessage{Role: "assistant", Content: string(jsonBytes(raw))}, AIMessage{Role: "user", Content: "Correct the previous JSON response. Its metadata.description omitted these trusted Immich names: " + strings.Join(missing, ", ") + ". Include every name exactly as written in one natural personal-photo caption. Do not change the output schema or mention identity labels."})
		raw, err = provider.Classify(ctx, messages, image)
		if err != nil {
			return nil, err
		}
		if remaining := missingIdentityNames(raw, faces); len(remaining) > 0 {
			line = fmt.Sprintf("Identity caption retry incomplete for asset %s: saving last response with %d names omitted", asset.ImmichID, len(remaining))
		} else {
			line = "Identity caption retry succeeded for asset " + asset.ImmichID
		}
		if jobID != nil {
			if err := s.jobProgress(*jobID, nil, line); err != nil {
				return nil, err
			}
		} else {
			slog.Info(line)
		}
	}
	result, err := decodeRoutingResult(raw)
	if err != nil {
		return nil, err
	}
	if err := s.DB.Model(&run).Updates(map[string]any{"raw_response": string(jsonBytes(raw)), "parsed_response_json": string(jsonBytes(result))}).Error; err != nil {
		return nil, err
	}
	return resolveRouting(userID, asset.ID, result, leaves)
}
