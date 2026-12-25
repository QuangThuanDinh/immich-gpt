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

func TestClassificationRulesPriorityPrivacyAndReview(t *testing.T) {
	threshold := 0.85
	leaf := Bucket{ID: "primary", Name: "A", Path: "A", Enabled: true, IsLeaf: true, Priority: 10, MinimumQuality: "high", AllowBlurry: true, AllowDark: true, AllowScreenshot: true, AllowDuplicate: false, AllowSecondary: true, AutoApplyEnabled: true, AutoApplyThreshold: 0.9, ReviewBelowThreshold: &threshold, PrivacyRulesJSON: json.RawMessage(`{"children_visible":"review","address_visible":"reject"}`)}
	other := leaf
	other.ID = "secondary"
	other.Path = "B"
	other.Name = "B"
	other.Priority = 100
	other.PrivacyRulesJSON = json.RawMessage("{}")
	for _, test := range []struct {
		name            string
		safety, quality map[string]bool
		confidence      float64
		primary         string
		review, auto    bool
	}{{"priority", nil, nil, .99, "A", false, true}, {"privacy review", map[string]bool{"children_visible": true}, nil, .99, "A", true, false}, {"privacy reject", map[string]bool{"address_visible": true}, nil, .99, "B", false, true}, {"quality reject", nil, map[string]bool{"low_quality": true}, .99, "", true, false}, {"confidence review", nil, nil, .5, "A", true, false}, {"duplicate", nil, map[string]bool{"duplicate_candidate": true}, .99, "A", true, false}} {
		t.Run(test.name, func(t *testing.T) {
			path := "B"
			confidence := .99
			result := AIRoutingResult{Disposition: "keep", PrimaryPath: &path, PrimaryConfidence: &confidence, SecondaryPaths: []AIRoutingPath{{Path: "A", Confidence: test.confidence}, {Path: "invented", Confidence: 1}}, SafetyFlags: test.safety, QualityFlags: test.quality}
			item, err := resolveRouting("u", "asset", result, []Bucket{other, leaf})
			if err != nil {
				t.Fatal(err)
			}
			if pointerString(item.PrimaryBucketPath) != test.primary || item.ReviewRequired != test.review || item.AutoApply != test.auto {
				t.Fatalf("bad decision: %+v", item)
			}
		})
	}
	leaf.Exclusive = true
	path := "A"
	confidence := .99
	item, err := resolveRouting("u", "asset", AIRoutingResult{Disposition: "keep", PrimaryPath: &path, PrimaryConfidence: &confidence, SecondaryPaths: []AIRoutingPath{{Path: "B", Confidence: 1}}}, []Bucket{leaf, other})
	if err != nil {
		t.Fatal(err)
	}
	if string(item.SecondaryBucketIDsJSON) != "[]" {
		t.Fatal("exclusive primary retained secondary")
	}
}
func TestClassificationValidationRejectsMalformedConfidence(t *testing.T) {
	for _, raw := range []map[string]any{{"primary_confidence": 1.1}, {"secondary_paths": []any{map[string]any{"path": "A", "confidence": -.1}}}, {"disposition": "delete"}, {"review_required": "false"}, {"safety_flags": map[string]any{"faces_visible": "true"}}} {
		if _, err := decodeRoutingResult(raw); err == nil {
			t.Fatalf("accepted malformed response: %#v", raw)
		}
	}
	result, err := decodeRoutingResult(map[string]any{})
	if err != nil || !result.ReviewRequired || result.Disposition != "review" {
		t.Fatal("safe defaults not preserved", result, err)
	}
}
func TestClassificationTrustedIdentityCorrectiveRetry(t *testing.T) {
	s := workerTestServer(t)
	workerLeaf(t, s, "u")
	asset := Asset{ID: "asset", UserID: "u", ImmichID: "remote", AssetType: stringPointer("IMAGE"), FacesJSON: jsonBytes([]FaceAnnotation{{PersonID: "person", PersonName: "Kelly", ImageWidth: 100, ImageHeight: 100, X1: 10, Y1: 10, X2: 70, Y2: 70}})}
	if err := s.DB.Create(&asset).Error; err != nil {
		t.Fatal(err)
	}
	jpegData := workerJPEG(t)
	var calls atomic.Int32
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/thumbnail"):
			if r.URL.Query().Get("size") != "preview" {
				t.Error("recognized faces must use preview")
			}
			w.Write(jpegData)
		case strings.HasSuffix(r.URL.Path, "/chat/completions"):
			call := calls.Add(1)
			var request map[string]any
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Error(err)
			}
			serialized := string(jsonBytes(request))
			if !strings.Contains(serialized, "Face 1 = Kelly") || !strings.Contains(serialized, `"detail":"high"`) {
				t.Error("trusted face annotation missing from provider request")
			}
			caption := "An afternoon outside"
			if call == 2 {
				caption = "Kelly enjoys an afternoon outside"
				if !strings.Contains(serialized, "Correct the previous JSON response") {
					t.Error("correction missing")
				}
			}
			result := map[string]any{"disposition": "keep", "primary_path": "Memories", "primary_confidence": .99, "review_required": false, "metadata": map[string]any{"description": caption, "tags": []string{"outdoors"}}}
			writeJSON(w, 200, map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": string(jsonBytes(result))}}}})
		default:
			t.Error("unexpected request", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer remote.Close()
	s.Config.ImmichURL = remote.URL
	s.Config.ImmichAPIKey = "key"
	key, err := s.EncryptSecret("key")
	if err != nil {
		t.Fatal(err)
	}
	config := ProviderConfig{ID: newID(), UserID: "u", ProviderName: "openai", Enabled: true, APIKeyEncrypted: &key, BaseURL: stringPointer(remote.URL + "/v1")}
	if err := s.DB.Create(&config).Error; err != nil {
		t.Fatal(err)
	}
	item, err := s.ClassifyAsset(context.Background(), "u", asset)
	if err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 || pointerString(item.SuggestedDescription) != "Kelly enjoys an afternoon outside" {
		t.Fatal("identity correction failed", item)
	}
	var count int64
	if err := s.DB.Model(&RoutingPlanItem{}).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatal("ClassifyAsset must return an unsaved plan item")
	}
	var run PromptRun
	if err := s.DB.First(&run).Error; err != nil {
		t.Fatal(err)
	}
	if run.Status != "success" || len(run.ParsedResponseJSON) == 0 {
		t.Fatal("prompt run not saved")
	}
	if err := s.DB.First(&asset, "id = ?", asset.ID).Error; err != nil {
		t.Fatal(err)
	}
	if pointerString(asset.RoutingLastStatus) != "success" || asset.RoutingProcessed {
		t.Fatal("prompt state or review-only isolation lost")
	}
	if len(s.Jobs.userAI) != 0 {
		t.Fatal("AI identity limiter leaked")
	}
}
