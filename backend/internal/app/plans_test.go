package app

import (
	"encoding/json"
	"testing"
)

func TestRoutingPlanPaginationArchiveReviewOnlyAndOwnership(t *testing.T) {
	s := routingTestServer(t)
	for _, plan := range []RoutingPlan{
		{ID: "a", UserID: "alice", Status: "ready", ScopeJSON: json.RawMessage(`{"recurring":true,"auto_approve":true}`)},
		{ID: "b", UserID: "alice", Status: "ready"},
		{ID: "hidden", UserID: "alice", Status: "ready", ScopeJSON: json.RawMessage(`{"review_only":true}`)},
		{ID: "other", UserID: "bob", Status: "ready"},
	} {
		if err := s.DB.Create(&plan).Error; err != nil {
			t.Fatal(err)
		}
	}
	response := routingTestCall(t, s.routingPlans, "GET", "/?limit=1", "", "alice", nil)
	if response.Code != 200 {
		t.Fatalf("list: %s", response.Body)
	}
	var page struct {
		Items   []map[string]any `json:"items"`
		HasMore bool             `json:"has_more"`
	}
	_ = json.Unmarshal(response.Body.Bytes(), &page)
	if len(page.Items) != 1 || !page.HasMore || page.Items[0]["id"] == "hidden" || page.Items[0]["id"] == "other" {
		t.Fatal(page)
	}
	response = routingTestCall(t, s.routingArchivePlan, "PATCH", "/", `{"archived":true}`, "alice", map[string]string{"plan_id": "a"})
	if response.Code != 200 {
		t.Fatal(response.Body)
	}
	response = routingTestCall(t, s.routingPlans, "GET", "/?archived=true", "", "alice", nil)
	_ = json.Unmarshal(response.Body.Bytes(), &page)
	if len(page.Items) != 1 || page.Items[0]["id"] != "a" {
		t.Fatal(page)
	}
	response = routingTestCall(t, s.routingDeletePlan, "DELETE", "/", "", "alice", map[string]string{"plan_id": "other"})
	if response.Code != 404 {
		t.Fatal("cross-user plan deletion accepted")
	}
}

func TestRoutingPlanCorrectionsNullEditsLearningAndReviewLock(t *testing.T) {
	s := routingTestServer(t)
	a := routingTestNode(t, s, "alice", "A", nil)
	b := routingTestNode(t, s, "alice", "B", nil)
	plan := RoutingPlan{ID: "plan", UserID: "alice", Status: "ready"}
	item := RoutingPlanItem{ID: "item", UserID: "alice", PlanID: plan.ID, AssetID: "asset", PrimaryBucketID: &a.ID, PrimaryBucketPath: &a.Path, Status: "pending"}
	asset := Asset{ID: "asset", UserID: "alice", ImmichID: "remote"}
	for _, value := range []any{&plan, &item, &asset} {
		if err := s.DB.Create(value).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SetSetting("alice", "routing_learn_from_corrections", "true"); err != nil {
		t.Fatal(err)
	}
	response := routingTestCall(t, s.routingUpdatePlanItem, "PATCH", "/", `{"primary_bucket_id":"`+b.ID+`","suggested_tags":["corrected"],"suggested_description":null}`, "alice", map[string]string{"plan_id": plan.ID, "item_id": item.ID})
	if response.Code != 200 {
		t.Fatalf("edit: %d %s", response.Code, response.Body)
	}
	var out map[string]any
	_ = json.Unmarshal(response.Body.Bytes(), &out)
	if out["primary_bucket_path"] != "B" || out["suggested_description"] != nil || out["suggested_tags"].([]any)[0] != "corrected" {
		t.Fatal(out)
	}
	var examples []RoutingExample
	s.DB.Where("user_id = ?", "alice").Find(&examples)
	if len(examples) != 2 {
		t.Fatalf("correction examples: %#v", examples)
	}
	s.DB.Model(&RoutingPlanItem{}).Where("id = ?", item.ID).Update("status", "approved")
	response = routingTestCall(t, s.routingUpdatePlanItem, "PATCH", "/", `{"suggested_tags":[]}`, "alice", map[string]string{"plan_id": plan.ID, "item_id": item.ID})
	if response.Code != 400 {
		t.Fatal("approved item was editable")
	}
}

func TestRoutingPlanExactGroupsAndRejectIsolation(t *testing.T) {
	s := routingTestServer(t)
	plan := RoutingPlan{ID: "plan", UserID: "alice", Status: "ready"}
	other := RoutingPlan{ID: "other", UserID: "alice", Status: "ready"}
	s.DB.Create(&plan)
	s.DB.Create(&other)
	path := "A"
	for _, item := range []RoutingPlanItem{
		{ID: "pending", UserID: "alice", PlanID: "plan", AssetID: "asset", Status: "pending", ReviewRequired: true, PrimaryBucketPath: &path},
		{ID: "trash", UserID: "alice", PlanID: "plan", AssetID: "asset", Status: "pending", Disposition: "trash_candidate", PrimaryBucketPath: &path},
		{ID: "applied", UserID: "alice", PlanID: "plan", AssetID: "asset", Status: "applied", PrimaryBucketPath: &path},
		{ID: "foreign", UserID: "alice", PlanID: "other", AssetID: "asset", Status: "pending"},
	} {
		if err := s.DB.Create(&item).Error; err != nil {
			t.Fatal(err)
		}
	}
	response := routingTestCall(t, s.routingPlanItems, "GET", "/?group_key=needs_review&path=A&page_size=1", "", "alice", map[string]string{"plan_id": "plan"})
	var items []map[string]any
	_ = json.Unmarshal(response.Body.Bytes(), &items)
	if response.Code != 200 || len(items) != 1 || items[0]["id"] != "pending" {
		t.Fatalf("%d %s", response.Code, response.Body)
	}
	response = routingTestCall(t, s.routingRejectPlan, "POST", "/", `{"item_ids":["foreign","pending","applied"]}`, "alice", map[string]string{"plan_id": "plan"})
	if response.Code != 200 || response.Body.String() != `{"rejected":1}` {
		t.Fatalf("%d %s", response.Code, response.Body)
	}
	var foreign RoutingPlanItem
	s.DB.First(&foreign, "id = ?", "foreign")
	if foreign.Status != "pending" {
		t.Fatal("other plan item rejected")
	}
}
