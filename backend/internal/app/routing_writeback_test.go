package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func routingWritebackFixture(t *testing.T, s *Server, remoteURL string) (RoutingPlan, RoutingPlanItem) {
	t.Helper()
	s.Config.ImmichURL, s.Config.ImmichAPIKey = "http://invalid.example", "wrong-key"
	for key, value := range map[string]string{"immich_url": remoteURL, "immich_api_key": "alice-key"} {
		if err := s.SetSetting("alice", key, value); err != nil {
			t.Fatal(err)
		}
	}
	node := routingTestNode(t, s, "alice", "Documents", nil)
	description := "Document."
	plan := RoutingPlan{ID: "plan", UserID: "alice", Status: "ready"}
	item := RoutingPlanItem{ID: "item", UserID: "alice", PlanID: plan.ID, AssetID: "asset", PrimaryBucketID: &node.ID, PrimaryBucketPath: &node.Path, Status: "pending", SuggestedDescription: &description, SuggestedTagsJSON: json.RawMessage(`["Tax","tax"]`)}
	for _, value := range []any{&plan, &item, &Asset{ID: "asset", UserID: "alice", ImmichID: "remote"}} {
		if err := s.DB.Create(value).Error; err != nil {
			t.Fatal(err)
		}
	}
	return plan, item
}

func TestRoutingWritebackApproveImmediateCredentialsAuditAndIdempotence(t *testing.T) {
	s := routingTestServer(t)
	var calls, tagCreates atomic.Int32
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("x-api-key") != "alice-key" {
			t.Error("wrong user credentials")
		}
		// Reading SQLite here verifies writeback does not hold a transaction
		// across the external HTTP request (the DB has just one connection).
		var count int64
		if err := s.DB.Model(&RoutingPlan{}).Count(&count).Error; err != nil {
			t.Error(err)
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /api/tags":
			_, _ = w.Write([]byte(`[]`))
		case "POST /api/tags":
			tagCreates.Add(1)
			_, _ = w.Write([]byte(`{"id":"tag","name":"Tax"}`))
		default:
			w.WriteHeader(204)
		}
	}))
	defer remote.Close()
	plan, item := routingWritebackFixture(t, s, remote.URL)
	response := routingTestCall(t, s.routingApprovePlan, "POST", "/", `{"item_ids":["item"]}`, "alice", map[string]string{"plan_id": plan.ID})
	if response.Code != 200 || response.Body.String() != `{"applied":1,"approved":1,"failed":0}` {
		t.Fatalf("%d %s", response.Code, response.Body)
	}
	s.DB.First(&item, "id = ?", item.ID)
	if item.Status != "applied" || tagCreates.Load() != 1 {
		t.Fatalf("writeback failed/did not deduplicate: %#v", item)
	}
	previousCalls := calls.Load()
	response = routingTestCall(t, s.routingApprovePlan, "POST", "/", `{"item_ids":["item"]}`, "alice", map[string]string{"plan_id": plan.ID})
	if response.Code != 200 || calls.Load() != previousCalls {
		t.Fatal("applied item written a second time")
	}
	var audits []AuditLog
	s.DB.Find(&audits)
	if len(audits) != 2 || audits[0].UserID == nil || *audits[0].UserID != "alice" {
		t.Fatal(audits)
	}
}

func TestRoutingWritebackFailureAndMissingJobCannotRecreateHistory(t *testing.T) {
	s := routingTestServer(t)
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			_, _ = w.Write([]byte(`[]`))
			return
		}
		http.Error(w, "bad request", 400)
	}))
	defer remote.Close()
	plan, item := routingWritebackFixture(t, s, remote.URL)
	response := routingTestCall(t, s.routingApprovePlan, "POST", "/", `{"item_ids":["item"]}`, "alice", map[string]string{"plan_id": plan.ID})
	if response.Code != 200 || response.Body.String() != `{"applied":0,"approved":1,"failed":1}` {
		t.Fatalf("%d %s", response.Code, response.Body)
	}
	s.DB.First(&item, "id = ?", item.ID)
	if item.Status != "failed" || item.ErrorMessage == nil || !strings.Contains(*item.ErrorMessage, "Failed to write description") {
		t.Fatal(item)
	}
	missingJob := "deleted-job"
	s.DB.Model(&RoutingPlan{}).Where("id = ?", plan.ID).Update("job_id", missingJob)
	s.DB.Model(&RoutingPlanItem{}).Where("id = ?", item.ID).Update("status", "approved")
	var before int64
	s.DB.Model(&AuditLog{}).Count(&before)
	_, _, err := s.ApplyPlanItems(context.Background(), "alice", plan.ID, []string{item.ID})
	if err == nil || !strings.Contains(err.Error(), "Job history was deleted") {
		t.Fatal(err)
	}
	var after int64
	s.DB.Model(&AuditLog{}).Count(&after)
	if after != before {
		t.Fatal("deleted job history recreated through audit")
	}
}

func TestRoutingWritebackCancellationReleasesGate(t *testing.T) {
	s := routingTestServer(t)
	routingWritebackGate <- struct{}{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, err := s.ApplyPlanItems(ctx, "alice", "missing", []string{"item"})
	<-routingWritebackGate
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	for i := 0; i < 50; i++ {
		_, _, err = s.ApplyPlanItems(context.Background(), "alice", "missing", []string{"item"})
		if err == nil {
			t.Fatal("missing plan accepted")
		}
		if len(routingWritebackGate) != 0 {
			t.Fatal("writeback gate retained after failed operation")
		}
	}
}

func TestRoutingWritebackStopsWhenJobDeletedDuringExternalCall(t *testing.T) {
	s := routingTestServer(t)
	jobID, userID := "job", "alice"
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := s.DB.Where("id = ? AND user_id = ?", jobID, userID).Delete(&JobRun{}).Error; err != nil {
			t.Error(err)
		}
		w.WriteHeader(204)
	}))
	defer remote.Close()
	plan, item := routingWritebackFixture(t, s, remote.URL)
	if err := s.DB.Create(&JobRun{ID: jobID, UserID: &userID, JobType: "routing_classification", Status: "completed"}).Error; err != nil {
		t.Fatal(err)
	}
	s.DB.Model(&RoutingPlan{}).Where("id = ?", plan.ID).Update("job_id", jobID)
	s.DB.Model(&RoutingPlanItem{}).Where("id = ?", item.ID).Update("status", "approved")
	applied, _, err := s.ApplyPlanItems(context.Background(), userID, plan.ID, []string{item.ID})
	if err == nil || applied != 0 || !strings.Contains(err.Error(), "Job history was deleted") {
		t.Fatalf("applied=%d err=%v", applied, err)
	}
	var count int64
	s.DB.Model(&AuditLog{}).Count(&count)
	if count != 0 {
		t.Fatal("deleted job history recreated")
	}
}

func TestRoutingWritebackCancellationDuringHTTPReleasesResources(t *testing.T) {
	s := routingTestServer(t)
	entered := make(chan struct{})
	releaseRemote := make(chan struct{})
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-releaseRemote
	}))
	defer remote.Close()
	defer close(releaseRemote)
	plan, item := routingWritebackFixture(t, s, remote.URL)
	s.DB.Model(&RoutingPlanItem{}).Where("id = ?", item.ID).Update("status", "approved")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, _, err := s.ApplyPlanItems(ctx, "alice", plan.ID, []string{item.ID}); done <- err }()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("HTTP work did not start")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("writeback remained active after cancellation")
	}
	if len(routingWritebackGate) != 0 {
		t.Fatal("cancelled HTTP work retained the gate")
	}
	var count int64
	s.DB.Model(&AuditLog{}).Count(&count)
	if count != 0 {
		t.Fatal("cancelled operation produced an audit")
	}
}
