package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

const routingSystemPrompt = `You are classifying personal photo library assets into a user-defined routing tree.
Choose the best enabled leaf path when appropriate; secondary paths are allowed only when the asset legitimately belongs in multiple destinations. Return structured JSON only. Never invent paths.
Respect each leaf's description, positive criteria, negative criteria, quality rules, privacy rules and examples. If no path fits, return review_required=true and primary_path=null.
Write natural concise personal-photo captions. Use trusted Immich names exactly as supplied; do not replace named people with "a child", "a man", "a woman" or "an adult". Focus on the memorable moment, activity, setting and atmosphere. Do not infer relationships or identities. Avoid forensic, surveillance or accessibility-alt-text wording. Usually one natural sentence.
Return JSON with disposition ("keep", "review", "trash_candidate"), primary_path (string or null), primary_confidence (0..1 or null), secondary_paths ([{path,confidence}]), review_required (boolean), review_reasons (string[]), reason_codes (string[]), safety_flags ({faces_visible,children_visible,address_visible,documents_visible,license_plate_visible,private_info_visible}: booleans), quality_flags ({blurry,dark,screenshot,duplicate_candidate,low_quality}: booleans), metadata ({description:string|null,tags:string[],location:null|{latitude,longitude,place_name},caption:string|null}).`

func (s *Server) enabledLeaves(userID string) ([]Bucket, error) {
	var leaves []Bucket
	err := s.DB.Where("user_id = ? AND enabled = ? AND is_leaf = ?", userID, true, true).Order("priority ASC").Order("id ASC").Find(&leaves).Error
	return leaves, err
}
func (s *Server) compileLeaf(userID string, leaf Bucket) (string, error) {
	path := leaf.Path
	if path == "" {
		path = leaf.Name
	}
	lines := []string{"Destination path: " + path}
	if leaf.Description != nil {
		lines = append(lines, "Purpose: "+*leaf.Description)
	}
	for _, field := range []struct {
		heading string
		raw     json.RawMessage
	}{{"Select this destination when:", leaf.PositiveCriteriaJSON}, {"Do not select this destination when:", leaf.NegativeCriteriaJSON}} {
		var criteria []string
		if len(field.raw) > 0 {
			if err := json.Unmarshal(field.raw, &criteria); err != nil {
				return "", err
			}
		}
		if len(criteria) > 0 {
			lines = append(lines, field.heading)
			for _, criterion := range criteria {
				lines = append(lines, "  - "+criterion)
			}
		}
	}
	lines = append(lines, "Quality rules:", "  - Minimum acceptable quality: "+leaf.MinimumQuality)
	for _, rule := range []struct {
		allow bool
		text  string
	}{{leaf.AllowBlurry, "Reject blurry images"}, {leaf.AllowDark, "Reject dark / underexposed images"}, {leaf.AllowScreenshot, "Reject screenshots"}, {leaf.AllowDuplicate, "Mark duplicate candidates for review"}} {
		if !rule.allow {
			lines = append(lines, "  - "+rule.text)
		}
	}
	var privacy map[string]string
	if len(leaf.PrivacyRulesJSON) > 0 {
		if err := json.Unmarshal(leaf.PrivacyRulesJSON, &privacy); err != nil {
			return "", err
		}
	}
	if len(privacy) > 0 {
		lines = append(lines, "Privacy rules (allow / tag / review / reject): "+string(leaf.PrivacyRulesJSON))
	}
	if leaf.AutoApplyEnabled {
		lines = append(lines, fmt.Sprintf("Auto-apply allowed at confidence >= %g", leaf.AutoApplyThreshold))
	} else {
		lines = append(lines, "Auto-apply disabled — every match requires review")
	}
	if leaf.ReviewBelowThreshold != nil {
		lines = append(lines, fmt.Sprintf("Force review below confidence %g", *leaf.ReviewBelowThreshold))
	}
	var examples []RoutingExample
	if err := s.DB.Where("bucket_id = ? AND user_id = ?", leaf.ID, userID).Order("created_at DESC").Limit(20).Find(&examples).Error; err != nil {
		return "", err
	}
	for _, example := range examples {
		label := pointerString(example.Note)
		if label == "" && example.AssetID != nil {
			var asset Asset
			if err := s.DB.Where("id = ? AND user_id = ?", *example.AssetID, userID).First(&asset).Error; err != nil {
				return "", err
			}
			label = pointerString(asset.OriginalFilename)
			if label == "" {
				label = asset.ImmichID
			}
		}
		if label != "" {
			lines = append(lines, "Example ("+example.ExampleType+"): "+label)
		}
	}
	if leaf.CustomPromptEnabled && leaf.CustomPrompt != nil {
		lines = append(lines, "Additional user instructions:", strings.TrimSpace(*leaf.CustomPrompt))
	}
	if leaf.DestinationType == "immich_trash" {
		lines = append(lines, "This destination represents Immich trash. Set disposition='trash_candidate' when matching here.")
	}
	return strings.Join(lines, "\n"), nil
}
func (s *Server) CompileLeafPrompt(userID, bucketID string) (string, error) {
	var leaf Bucket
	if err := s.DB.Where("id = ? AND user_id = ?", bucketID, userID).First(&leaf).Error; err != nil {
		return "", err
	}
	return s.compileLeaf(userID, leaf)
}
func (s *Server) CompileRoutingPrompt(userID string) (string, error) {
	leaves, err := s.enabledLeaves(userID)
	if err != nil {
		return "", err
	}
	if len(leaves) == 0 {
		return "", errors.New("No enabled routing leaves configured")
	}
	sections := []string{routingSystemPrompt, "Available Routing Leaves (use exact path strings):"}
	for _, leaf := range leaves {
		section, err := s.compileLeaf(userID, leaf)
		if err != nil {
			return "", err
		}
		sections = append(sections, section)
	}
	return strings.Join(sections, "\n\n"), nil
}
