package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func workerTestServer(t *testing.T) *Server {
	t.Helper()
	config := Config{DatabaseURL: "sqlite:///:memory:", WorkerConcurrency: 1, MaxImageBytes: 2 << 20, ThumbnailWidth: 256, ThumbnailHeight: 256, SecretKey: strings.Repeat("s", 64), AllowPrivateServiceURLs: true, TZ: "UTC"}
	db, err := OpenDB(config)
	if err != nil {
		t.Fatal(err)
	}
	s := NewServer(db, config)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := s.Jobs.Shutdown(ctx); err != nil {
			t.Error(err)
		}
		sqlDB, _ := db.DB()
		sqlDB.Close()
	})
	return s
}
func workerJPEG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 100, 100))
	for x := 0; x < 100; x++ {
		for y := 0; y < 100; y++ {
			img.Set(x, y, color.RGBA{R: 128, G: 64, B: 32, A: 255})
		}
	}
	var output bytes.Buffer
	if err := jpeg.Encode(&output, img, nil); err != nil {
		t.Fatal(err)
	}
	return output.Bytes()
}
func workerWaitJob(t *testing.T, s *Server, id string) JobRun {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var job JobRun
		if err := s.DB.First(&job, "id = ?", id).Error; err != nil {
			t.Fatal(err)
		}
		if terminalJob(job.Status) && !job.WorkerActive {
			return job
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("job did not terminate")
	return JobRun{}
}
func workerLeaf(t *testing.T, s *Server, userID string) Bucket {
	t.Helper()
	leaf := Bucket{ID: newID(), UserID: userID, Path: "Memories", Name: "Memories", Enabled: true, IsLeaf: true, DestinationType: "virtual", AllowBlurry: true, AllowDark: true, AllowScreenshot: true, AllowDuplicate: true, AllowSecondary: true, MinimumQuality: "any", ReviewBelowThreshold: nil}
	if err := s.DB.Create(&leaf).Error; err != nil {
		t.Fatal(err)
	}
	if err := s.DB.Model(&leaf).Update("review_below_threshold", nil).Error; err != nil {
		t.Fatal(err)
	}
	leaf.ReviewBelowThreshold = nil
	return leaf
}

func TestWorkerQueueBoundedAndRepeatedShutdown(t *testing.T) {
	for iteration := 0; iteration < 3; iteration++ {
		s := workerTestServer(t)
		if err := s.Jobs.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		started := make(chan struct{})
		stopped := make(chan struct{})
		if err := s.Jobs.Submit(context.Background(), func(ctx context.Context) { close(started); <-ctx.Done(); close(stopped) }); err != nil {
			t.Fatal(err)
		}
		<-started
		var executed atomic.Int32
		for i := 0; i < cap(s.Jobs.queue); i++ {
			if err := s.Jobs.Submit(context.Background(), func(context.Context) { executed.Add(1) }); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.Jobs.Submit(context.Background(), func(context.Context) {}); !errors.Is(err, ErrJobQueueFull) {
			t.Fatalf("want full queue, got %v", err)
		}
		for i := 0; i < 5; i++ {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			err := s.Jobs.Shutdown(ctx)
			cancel()
			if err != nil {
				t.Fatal(err)
			}
		}
		<-stopped
		if executed.Load() != 0 || len(s.Jobs.queue) != 0 {
			t.Fatal("queued work executed or closures retained after shutdown")
		}
		if err := s.Jobs.Submit(context.Background(), func(context.Context) {}); !errors.Is(err, ErrJobManagerClosed) {
			t.Fatal(err)
		}
	}
}
func TestWorkerQueuedCancellationDoesNotExecute(t *testing.T) {
	s := workerTestServer(t)
	if err := s.Jobs.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	gate := make(chan struct{})
	started := make(chan struct{})
	if err := s.Jobs.Submit(context.Background(), func(ctx context.Context) {
		close(started)
		select {
		case <-gate:
		case <-ctx.Done():
		}
	}); err != nil {
		t.Fatal(err)
	}
	<-started
	var called atomic.Bool
	ctx, cancel := context.WithCancel(context.Background())
	if err := s.Jobs.Submit(ctx, func(context.Context) { called.Store(true) }); err != nil {
		t.Fatal(err)
	}
	cancel()
	close(gate)
	finished := make(chan struct{})
	if err := s.Jobs.Submit(context.Background(), func(context.Context) { close(finished) }); err != nil {
		t.Fatal(err)
	}
	<-finished
	if called.Load() {
		t.Fatal("cancelled queued callback executed")
	}
}
func TestWorkerRecoveryPreservesPausedAndResumesInterrupted(t *testing.T) {
	s := workerTestServer(t)
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"assets": map[string]any{"items": []any{}}})
	}))
	defer remote.Close()
	s.Config.ImmichURL = remote.URL
	s.Config.ImmichAPIKey = "key"
	user := "u"
	interrupted := JobRun{ID: "old-running", UserID: &user, JobType: "asset_sync", Status: "syncing_assets", WorkerActive: true, ParamsJSON: jsonBytes(SyncRequest{Scope: "all", QuickSync: true}), LogLinesJSON: json.RawMessage("[]"), CreatedAt: time.Now().Add(-time.Hour)}
	paused := JobRun{ID: "old-paused", UserID: &user, JobType: "asset_sync", Status: "paused", WorkerActive: true, ParamsJSON: jsonBytes(SyncRequest{Scope: "all"}), LogLinesJSON: json.RawMessage("[]")}
	if err := s.DB.Create(&interrupted).Error; err != nil {
		t.Fatal(err)
	}
	if err := s.DB.Create(&paused).Error; err != nil {
		t.Fatal(err)
	}
	if err := s.Jobs.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	job := workerWaitJob(t, s, interrupted.ID)
	if job.Status != "completed" {
		t.Fatalf("recovery failed: %s", pointerString(job.Message))
	}
	if err := s.DB.First(&paused, "id = ?", paused.ID).Error; err != nil {
		t.Fatal(err)
	}
	if paused.Status != "paused" || paused.WorkerActive {
		t.Fatal("paused state not preserved")
	}
}
func TestWorkerQuickSyncRoutesOnlyCreatedAssets(t *testing.T) {
	s := workerTestServer(t)
	workerLeaf(t, s, "u")
	oldTime := "2026-10-01T00:00:00Z"
	old := Asset{ID: "old-local", UserID: "u", ImmichID: "old", AssetType: stringPointer("IMAGE"), RawMetadataJSON: jsonBytes(map[string]any{"id": "old", "updatedAt": oldTime}), TagsJSON: json.RawMessage("[]"), PeopleJSON: json.RawMessage("[]"), FacesJSON: json.RawMessage("[]")}
	if err := s.DB.Create(&old).Error; err != nil {
		t.Fatal(err)
	}
	var trashCalls, oldDetails, aiCalls atomic.Int32
	jpegData := workerJPEG(t)
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/search/"):
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			if body["trashedAfter"] != nil {
				trashCalls.Add(1)
			}
			if body["createdBefore"] == nil {
				t.Error("quick sync missing upper upload boundary")
			}
			writeJSON(w, 200, map[string]any{"assets": map[string]any{"items": []any{map[string]any{"id": "old", "type": "IMAGE", "updatedAt": oldTime}, map[string]any{"id": "new", "type": "IMAGE", "updatedAt": oldTime}}}})
		case r.URL.Path == "/api/assets/old":
			oldDetails.Add(1)
			writeJSON(w, 200, map[string]any{"id": "old"})
		case r.URL.Path == "/api/assets/new":
			writeJSON(w, 200, map[string]any{"id": "new", "type": "IMAGE", "updatedAt": oldTime, "tags": []any{}, "people": []any{}})
		case r.URL.Path == "/api/faces":
			writeJSON(w, 200, []any{})
		case strings.HasSuffix(r.URL.Path, "/thumbnail"):
			w.Write(jpegData)
		case r.URL.Path == "/v1/chat/completions":
			aiCalls.Add(1)
			writeJSON(w, 200, map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": `{"disposition":"keep","primary_path":"Memories","primary_confidence":0.99,"review_required":false,"metadata":{"description":"A lovely afternoon","tags":["moment"]}}`}}}})
		default:
			t.Errorf("unexpected remote path %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer remote.Close()
	s.Config.ImmichURL = remote.URL
	s.Config.ImmichAPIKey = "key"
	key, err := s.EncryptSecret("ai-key")
	if err != nil {
		t.Fatal(err)
	}
	provider := ProviderConfig{ID: newID(), UserID: "u", ProviderName: "openai", Enabled: true, IsDefault: true, APIKeyEncrypted: &key, BaseURL: stringPointer(remote.URL + "/v1"), ModelName: stringPointer("test")}
	if err := s.DB.Create(&provider).Error; err != nil {
		t.Fatal(err)
	}
	if err := s.Jobs.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	id, err := s.StartSync("u", SyncRequest{Scope: "all", QuickSync: true, RunRoutingAfter: true})
	if err != nil {
		t.Fatal(err)
	}
	job := workerWaitJob(t, s, id)
	if job.Status != "completed" {
		t.Fatalf("sync failed: %s", pointerString(job.Message))
	}
	if trashCalls.Load() != 0 || oldDetails.Load() != 0 || aiCalls.Load() != 1 {
		t.Fatalf("trash=%d old=%d ai=%d", trashCalls.Load(), oldDetails.Load(), aiCalls.Load())
	}
	var items []RoutingPlanItem
	if err := s.DB.Find(&items).Error; err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].AssetID == old.ID || items[0].ReviewRequired {
		t.Fatalf("incorrect routing items: %+v", items)
	}
	cursor, err := s.GetSetting("u", "quick_sync_cursor:all")
	if err != nil || cursor == "" {
		t.Fatalf("cursor not advanced: %q %v", cursor, err)
	}
}
func TestWorkerSyncFailureDoesNotAdvanceCursorOrStoreSummary(t *testing.T) {
	s := workerTestServer(t)
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/search/") {
			writeJSON(w, 200, map[string]any{"items": []any{map[string]any{"id": "missing", "type": "IMAGE"}}})
			return
		}
		w.WriteHeader(404)
	}))
	defer remote.Close()
	s.Config.ImmichURL = remote.URL
	s.Config.ImmichAPIKey = "key"
	if err := s.Jobs.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	id, err := s.StartSync("u", SyncRequest{Scope: "all", QuickSync: true})
	if err != nil {
		t.Fatal(err)
	}
	job := workerWaitJob(t, s, id)
	if job.Status != "failed" || job.ErrorCount != 1 {
		t.Fatalf("want explicit failure: %+v", job)
	}
	var count int64
	s.DB.Model(&Asset{}).Count(&count)
	if count != 0 {
		t.Fatal("summary stored without hydration")
	}
	cursor, err := s.GetSetting("u", "quick_sync_cursor:all")
	if err != nil || cursor != "" {
		t.Fatal("cursor advanced on failed scan")
	}
}
func TestWorkerLivePhotoCleanupIsOwnerScopedAndVideoOnly(t *testing.T) {
	s := workerTestServer(t)
	assets := []Asset{{ID: "still", UserID: "u", ImmichID: "still", AssetType: stringPointer("IMAGE"), RawMetadataJSON: jsonBytes(map[string]any{"livePhotoVideoId": "motion"})}, {ID: "motion", UserID: "u", ImmichID: "motion", AssetType: stringPointer("VIDEO")}, {ID: "other", UserID: "v", ImmichID: "motion", AssetType: stringPointer("VIDEO")}, {ID: "image", UserID: "u", ImmichID: "not-video", AssetType: stringPointer("IMAGE")}}
	if err := s.DB.Create(&assets).Error; err != nil {
		t.Fatal(err)
	}
	if err := s.removeMotionAssets("u", map[string]bool{"not-video": true}); err != nil {
		t.Fatal(err)
	}
	var remaining []Asset
	if err := s.DB.Find(&remaining).Error; err != nil {
		t.Fatal(err)
	}
	if len(remaining) != 3 {
		t.Fatalf("wrong cleanup: %+v", remaining)
	}
	for _, asset := range remaining {
		if asset.ID == "motion" {
			t.Fatal("Live Photo companion retained")
		}
	}
}
func TestWorkerAIConcurrencyCancellationReleasesKeys(t *testing.T) {
	s := workerTestServer(t)
	for i := 0; i < 20; i++ {
		release, err := s.Jobs.acquireAI(context.Background(), "u", 1)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := s.Jobs.acquireAI(ctx, "u", 1); !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		release()
		if len(s.Jobs.userAI) != 0 {
			t.Fatal("per-user limiter retained after completion")
		}
	}
}
func workerAuthenticatedRequest(t *testing.T, s *Server, method, path string, body string) *http.Request {
	t.Helper()
	s.Config.SessionCookieName = "session_id"
	s.Config.OIDCIssuer = "https://identity.example"
	var count int64
	if err := s.DB.Model(&User{}).Where("id = ?", "u").Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count == 0 {
		if err := s.DB.Create(&User{ID: "u", Username: "user", Role: "user", IsActive: true, OIDCIssuer: stringPointer(s.Config.OIDCIssuer), OIDCSubject: stringPointer("subject")}).Error; err != nil {
			t.Fatal(err)
		}
	}
	session := UserSession{ID: newID(), UserID: "u", ExpiresAt: time.Now().Add(time.Hour), AuthMethod: "oidc"}
	if err := s.DB.Create(&session).Error; err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	request.AddCookie(&http.Cookie{Name: "session_id", Value: session.ID})
	return request
}
func TestWorkerPauseResumeCancelAndSSETermination(t *testing.T) {
	s := workerTestServer(t)
	remoteStarted := make(chan struct{}, 1)
	remoteStopped := make(chan struct{}, 1)
	var shouldBlock atomic.Bool
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		if shouldBlock.Load() {
			remoteStarted <- struct{}{}
			<-r.Context().Done()
			remoteStopped <- struct{}{}
			return
		}
		writeJSON(w, 200, map[string]any{"items": []any{}})
	}))
	defer remote.Close()
	s.Config.ImmichURL = remote.URL
	s.Config.ImmichAPIKey = "key"
	if err := s.Jobs.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	blocked := make(chan struct{})
	release := make(chan struct{})
	if err := s.Jobs.Submit(context.Background(), func(ctx context.Context) {
		close(blocked)
		select {
		case <-release:
		case <-ctx.Done():
		}
	}); err != nil {
		t.Fatal(err)
	}
	<-blocked
	id, err := s.StartSync("u", SyncRequest{Scope: "all", QuickSync: true})
	if err != nil {
		t.Fatal(err)
	}
	recorder := httptest.NewRecorder()
	s.Handler().ServeHTTP(recorder, workerAuthenticatedRequest(t, s, "POST", "/api/jobs/"+id+"/pause", ""))
	if recorder.Code != 200 {
		t.Fatal(recorder.Code, recorder.Body.String())
	}
	close(release)
	finished := make(chan struct{})
	if err := s.Jobs.Submit(context.Background(), func(context.Context) { close(finished) }); err != nil {
		t.Fatal(err)
	}
	<-finished
	var paused JobRun
	if err := s.DB.First(&paused, "id = ?", id).Error; err != nil {
		t.Fatal(err)
	}
	if paused.Status != "paused" || paused.WorkerActive {
		t.Fatal("queued pause lost", paused)
	}
	recorder = httptest.NewRecorder()
	s.Handler().ServeHTTP(recorder, workerAuthenticatedRequest(t, s, "POST", "/api/jobs/"+id+"/resume", ""))
	if recorder.Code != 200 {
		t.Fatal(recorder.Code, recorder.Body.String())
	}
	if job := workerWaitJob(t, s, id); job.Status != "completed" {
		t.Fatal(job)
	}
	recorder = httptest.NewRecorder()
	s.Handler().ServeHTTP(recorder, workerAuthenticatedRequest(t, s, "GET", "/api/jobs/"+id+"/stream", ""))
	if recorder.Code != 200 || !strings.Contains(recorder.Body.String(), "event: done") || !strings.Contains(recorder.Body.String(), `"status":"completed"`) {
		t.Fatal("terminal SSE failed", recorder.Body.String())
	}
	shouldBlock.Store(true)
	cancelID, err := s.StartSync("u", SyncRequest{Scope: "all", QuickSync: true})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-remoteStarted:
	case <-time.After(time.Second):
		t.Fatal("remote job did not start")
	}
	recorder = httptest.NewRecorder()
	s.Handler().ServeHTTP(recorder, workerAuthenticatedRequest(t, s, "POST", "/api/jobs/"+cancelID+"/cancel", ""))
	if recorder.Code != 200 {
		t.Fatal(recorder.Code, recorder.Body.String())
	}
	select {
	case <-remoteStopped:
	case <-time.After(time.Second):
		t.Fatal("cancel did not stop in-flight HTTP")
	}
	if job := workerWaitJob(t, s, cancelID); job.Status != "cancelled" {
		t.Fatal(job)
	}
	s.Jobs.mu.Lock()
	active := len(s.Jobs.activeJobs)
	s.Jobs.mu.Unlock()
	if active != 0 {
		t.Fatal("terminal job context retained")
	}
}
func TestWorkerSSEDisconnectReleasesRequest(t *testing.T) {
	s := workerTestServer(t)
	if err := s.Jobs.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	user := "u"
	job := JobRun{ID: "streaming", UserID: &user, JobType: "asset_sync", Status: "paused", LogLinesJSON: json.RawMessage("[]")}
	if err := s.DB.Create(&job).Error; err != nil {
		t.Fatal(err)
	}
	request := workerAuthenticatedRequest(t, s, "GET", "/api/jobs/streaming/stream", "")
	server := httptest.NewServer(s.Handler())
	defer server.Close()
	ctx, cancel := context.WithCancel(context.Background())
	request, err := http.NewRequestWithContext(ctx, "GET", server.URL+"/api/jobs/streaming/stream", nil)
	if err != nil {
		t.Fatal(err)
	}
	auth := workerAuthenticatedRequest(t, s, "GET", "/api/jobs/streaming/stream", "")
	request.Header = auth.Header
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	if response.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatal("not SSE")
	}
	buffer := make([]byte, 1)
	if _, err := response.Body.Read(buffer); err != nil {
		t.Fatal(err)
	}
	cancel()
	_, err = io.Copy(io.Discard, response.Body)
	response.Body.Close()
	if err == nil {
		t.Fatal("disconnected SSE did not terminate")
	}
}
func TestWorkerJobDeletionCleansHistoryPreservesRoutingState(t *testing.T) {
	s := workerTestServer(t)
	user := "u"
	job := JobRun{ID: "history", UserID: &user, JobType: "routing_classification", Status: "completed"}
	asset := Asset{ID: "asset", UserID: user, ImmichID: "remote"}
	plan := RoutingPlan{ID: "plan", UserID: user, JobID: &job.ID, Status: "ready", ScopeJSON: json.RawMessage("{}")}
	item := RoutingPlanItem{ID: "item", UserID: user, PlanID: plan.ID, AssetID: asset.ID, Status: "pending"}
	prompt := PromptRun{ID: "prompt", AssetID: asset.ID, JobRunID: &job.ID, ProviderName: "fake", Status: "failed"}
	audit := AuditLog{ID: "audit", UserID: &user, JobRunID: &job.ID, Action: "classify"}
	for _, row := range []any{&job, &asset, &plan, &item, &prompt, &audit} {
		if err := s.DB.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	deleted, err := s.deleteTerminalJobs(user, []string{job.ID})
	if err != nil || deleted != 1 {
		t.Fatal(deleted, err)
	}
	for _, model := range []any{&JobRun{}, &RoutingPlan{}, &RoutingPlanItem{}, &PromptRun{}, &AuditLog{}} {
		var count int64
		if err := s.DB.Model(model).Count(&count).Error; err != nil || count != 0 {
			t.Fatal("history retained", count, err)
		}
	}
	if err := s.DB.First(&asset, "id = ?", asset.ID).Error; err != nil {
		t.Fatal(err)
	}
	if !asset.RoutingProcessed || pointerString(asset.RoutingLastStatus) != "failed" || pointerString(asset.RoutingLastPromptID) != "prompt" {
		t.Fatal("routing tombstone was not preserved", asset)
	}
	active := JobRun{ID: "active", UserID: &user, JobType: "asset_sync", Status: "completed", WorkerActive: true}
	if err := s.DB.Create(&active).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := s.deleteTerminalJobs(user, nil); err == nil {
		t.Fatal("active terminal worker deleted")
	}
}
