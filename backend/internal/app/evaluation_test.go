package app

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestRoutingEvaluationScoresEachTagAbsentTagAndDestination(t *testing.T) {
	expected, absent, destination := "tax,missing", "private,document,personal", "Documents"
	path, description := "Documents", "Tax document."
	item := RoutingEvaluationItem{ExpectedTag: &expected, ExpectedAbsentTag: &absent, ExpectedDestination: &destination}
	result := &RoutingPlanItem{SuggestedTagsJSON: json.RawMessage(`["Tax","document"]`), SuggestedDescription: &description, PrimaryBucketPath: &path, Disposition: "keep"}
	score := routingEvaluationScore(item, result)
	if score["score"] != .6667 || score["max_score"] != 1.0 || score["tag_matched"] != false || score["absent_tag_matched"] != false || score["destination_matched"] != true {
		t.Fatal(score)
	}
	destination = "__trash__"
	result.Disposition = "trash_candidate"
	score = routingEvaluationScore(item, result)
	if score["result_destination"] != "__trash__" || score["destination_matched"] != true {
		t.Fatal(score)
	}
	unicodeTag := "STRASSE"
	score = routingEvaluationScore(RoutingEvaluationItem{ExpectedTag: &unicodeTag}, &RoutingPlanItem{SuggestedTagsJSON: json.RawMessage(`["Straße"]`)})
	if score["tag_matched"] != true || score["score"] != 1.0 {
		t.Fatal("Unicode case folding not preserved", score)
	}
	score = routingEvaluationScore(RoutingEvaluationItem{}, &RoutingPlanItem{})
	if score["score"] != 0.0 || score["max_score"] != 0.0 || score["tag_matched"] != nil {
		t.Fatal(score)
	}
}

func TestRoutingEvaluationSaveUnsyncedIDsAndClearOnlyChangedResults(t *testing.T) {
	s := routingTestServer(t)
	routingTestNode(t, s, "alice", "Documents", nil)
	body := `{"items":[{"immich_id":" unsynced ","expected_tag":"tax, document","expected_absent_tag":"private","expected_destination":"Documents"}]}`
	response := routingTestCall(t, s.routingEvaluationSave, "PUT", "/", body, "alice", nil)
	if response.Code != 200 {
		t.Fatalf("save unsynced ID: %d %s", response.Code, response.Body)
	}
	var state struct {
		Items []routingEvaluationInput `json:"items"`
	}
	_ = json.Unmarshal(response.Body.Bytes(), &state)
	if len(state.Items) != 1 || state.Items[0].ImmichID != "unsynced" || *state.Items[0].ExpectedTag != "tax,document" {
		t.Fatal(state)
	}
	id := *state.Items[0].ID
	s.DB.Model(&RoutingEvaluationItem{}).Where("id = ?", id).Updates(map[string]any{"score": .5, "result_description": "kept"})
	encoded, _ := json.Marshal(map[string]any{"items": state.Items})
	response = routingTestCall(t, s.routingEvaluationSave, "PUT", "/", string(encoded), "alice", nil)
	if response.Code != 200 {
		t.Fatal(response.Body)
	}
	var saved RoutingEvaluationItem
	s.DB.First(&saved, "id = ?", id)
	if saved.Score == nil || *saved.Score != .5 {
		t.Fatal("unchanged configuration cleared result")
	}
	changed := "newtag"
	state.Items[0].ExpectedTag = &changed
	encoded, _ = json.Marshal(map[string]any{"items": state.Items})
	response = routingTestCall(t, s.routingEvaluationSave, "PUT", "/", string(encoded), "alice", nil)
	s.DB.First(&saved, "id = ?", id)
	if response.Code != 200 || saved.Score != nil || saved.ResultDescription != nil {
		t.Fatalf("changed configuration retained result: %#v %s", saved, response.Body)
	}
}

func TestRoutingEvaluationInputValidationAndAtomicOwnership(t *testing.T) {
	s := routingTestServer(t)
	routingTestNode(t, s, "alice", "Documents", nil)
	for _, body := range []string{
		`{"items":[{"immich_id":"x","expected_tag":"tax,,document"}]}`,
		`{"items":[{"immich_id":"x","expected_tag":"tax document"}]}`,
		`{"items":[{"immich_id":"x","expected_destination":"unknown"}]}`,
	} {
		response := routingTestCall(t, s.routingEvaluationSave, "PUT", "/", body, "alice", nil)
		if response.Code != 400 {
			t.Fatalf("invalid input accepted: %s", body)
		}
	}
	response := routingTestCall(t, s.routingEvaluationSave, "PUT", "/", `{"items":[{"immich_id":"other"}]}`, "bob", nil)
	var state struct {
		Items []routingEvaluationInput `json:"items"`
	}
	_ = json.Unmarshal(response.Body.Bytes(), &state)
	foreignID := *state.Items[0].ID
	response = routingTestCall(t, s.routingEvaluationSave, "PUT", "/", `{"items":[{"immich_id":"new"},{"id":"`+foreignID+`","immich_id":"other"}]}`, "alice", nil)
	if response.Code != 400 {
		t.Fatal("cross-user evaluation item accepted")
	}
	var count int64
	s.DB.Model(&RoutingEvaluationItem{}).Where("user_id = ?", "alice").Count(&count)
	if count != 0 {
		t.Fatal("failed save was not atomic")
	}
}

func TestRoutingEvaluationRepeatedPrepareDoesNotAccumulateItems(t *testing.T) {
	s := routingTestServer(t)
	for i := 0; i < 40; i++ {
		response := routingTestCall(t, s.routingEvaluationPrepare, "POST", "/", `{"items":[{"immich_id":"unsynced","expected_tag":"tax"}]}`, "alice", nil)
		if response.Code != 200 {
			t.Fatalf("prepare: %s", response.Body)
		}
		var state map[string]any
		_ = json.Unmarshal(response.Body.Bytes(), &state)
		if state["total_score"] != 0.0 || state["max_score"] != 1.0 || state["evaluated_at"] != nil {
			t.Fatal(state)
		}
	}
	var count int64
	s.DB.Model(&RoutingEvaluationItem{}).Count(&count)
	if count != 1 {
		t.Fatalf("repeated replacement retained %d items", count)
	}
	s.DB.Model(&RoutingEvaluation{}).Count(&count)
	if count != 1 {
		t.Fatalf("repeated replacement retained %d evaluations", count)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := routingEvaluationLock(ctx); err == nil {
		<-routingEvaluationGate
		t.Fatal("cancelled operation acquired gate")
	}
}

func TestRoutingEvaluationFetchesUnsyncedImmichAssetAndRunsAI(t *testing.T) {
	s := routingTestServer(t)
	s.Config.MaxImageBytes, s.Config.ThumbnailWidth, s.Config.ThumbnailHeight = 1<<20, 64, 64
	routingTestNode(t, s, "alice", "Documents", nil)
	var pngBytes bytes.Buffer
	if err := png.Encode(&pngBytes, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	var assetReads, imageReads, aiCalls atomic.Int32
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/assets/unsynced":
			assetReads.Add(1)
			_, _ = w.Write([]byte(`{"id":"unsynced","type":"IMAGE","originalFileName":"tax.png","exifInfo":{},"people":[]}`))
		case "/api/faces":
			_, _ = w.Write([]byte(`[]`))
		case "/api/assets/unsynced/thumbnail":
			imageReads.Add(1)
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(pngBytes.Bytes())
		case "/chat/completions":
			aiCalls.Add(1)
			result := `{"disposition":"keep","primary_path":"Documents","primary_confidence":0.98,"review_required":false,"metadata":{"description":"Tax document.","tags":["Tax","document"]}}`
			writeJSON(w, 200, map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": result}}}})
		default:
			t.Errorf("unexpected external request: %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	}))
	defer remote.Close()
	for key, value := range map[string]string{"immich_url": remote.URL, "immich_api_key": "alice-key"} {
		if err := s.SetSetting("alice", key, value); err != nil {
			t.Fatal(err)
		}
	}
	model, key, base := "fake-model", "ai-key", remote.URL
	if err := s.DB.Create(&ProviderConfig{ID: "provider", UserID: "alice", ProviderName: "openai", Enabled: true, IsDefault: true, BaseURL: &base, ModelName: &model, APIKeyEncrypted: &key}).Error; err != nil {
		t.Fatal(err)
	}
	s.Jobs = NewJobManager(s)
	if err := s.Jobs.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer s.Jobs.Close()
	response := routingTestCall(t, s.routingEvaluationRun, "POST", "/", `{"items":[{"immich_id":"unsynced","expected_tag":"tax,missing","expected_absent_tag":"private,document","expected_destination":"Documents"}]}`, "alice", nil)
	if response.Code != 200 {
		t.Fatalf("%d %s", response.Code, response.Body)
	}
	var state map[string]any
	_ = json.Unmarshal(response.Body.Bytes(), &state)
	item := state["items"].([]any)[0].(map[string]any)
	if item["error_message"] != nil || item["score"] != .6 || state["total_score"] != .6 || state["max_score"] != 1.0 {
		t.Fatal(state)
	}
	if assetReads.Load() != 1 || imageReads.Load() != 1 || aiCalls.Load() != 1 {
		t.Fatalf("unexpected calls: asset=%d image=%d ai=%d", assetReads.Load(), imageReads.Load(), aiCalls.Load())
	}
	var assets int64
	s.DB.Model(&Asset{}).Where("user_id = ?", "alice").Count(&assets)
	if assets != 1 {
		t.Fatal("unsynced asset was not saved for future runs")
	}
}

func TestRoutingEvaluationQueuedRequestsExitOnCancellationAndShutdown(t *testing.T) {
	for _, shutdown := range []bool{false, true} {
		t.Run(map[bool]string{false: "request cancellation", true: "manager shutdown"}[shutdown], func(t *testing.T) {
			s := routingTestServer(t)
			s.Config.WorkerConcurrency = 1
			s.Jobs = NewJobManager(s)
			if err := s.Jobs.Start(context.Background()); err != nil {
				t.Fatal(err)
			}
			defer s.Jobs.Close()
			entered := make(chan struct{})
			if err := s.Jobs.Submit(context.Background(), func(ctx context.Context) { close(entered); <-ctx.Done() }); err != nil {
				t.Fatal(err)
			}
			<-entered
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			request := httptest.NewRequest("POST", "/", nil)
			request = request.WithContext(context.WithValue(ctx, userContextKey{}, &User{ID: "alice", IsActive: true}))
			request.SetPathValue("item_id", "missing")
			recorder, returned := httptest.NewRecorder(), make(chan struct{})
			go func() { s.routingEvaluationRunItem(recorder, request); close(returned) }()
			// Wait for the bounded queue to contain the evaluation callback.
			deadline := time.Now().Add(time.Second)
			for len(s.Jobs.queue) == 0 && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			if len(s.Jobs.queue) == 0 {
				t.Fatal("evaluation was not queued")
			}
			if shutdown {
				closeCtx, closeCancel := context.WithTimeout(context.Background(), time.Second)
				defer closeCancel()
				if err := s.Jobs.Shutdown(closeCtx); err != nil {
					t.Fatal(err)
				}
			} else {
				cancel()
			}
			select {
			case <-returned:
			case <-time.After(time.Second):
				t.Fatal("queued request retained after cancellation/shutdown")
			}
			if shutdown && recorder.Code != 503 {
				t.Fatalf("shutdown: %d %s", recorder.Code, recorder.Body)
			}
		})
	}
}
