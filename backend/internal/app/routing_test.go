package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func routingTestServer(t *testing.T) *Server {
	t.Helper()
	db, err := gorm.Open(sqlite.Open("file:"+newID()+"?mode=memory&cache=shared"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })
	if err := db.AutoMigrate(&Bucket{}, &Asset{}, &AppSetting{}, &RoutingExample{}, &RoutingPlan{}, &RoutingPlanItem{}, &RoutingEvaluation{}, &RoutingEvaluationItem{}, &JobRun{}, &AuditLog{}, &ProviderConfig{}, &PromptRun{}); err != nil {
		t.Fatal(err)
	}
	return &Server{DB: db, Config: Config{RoutingPlanPageSize: 2, WorkerConcurrency: 2, AllowPrivateServiceURLs: true, SecretKey: strings.Repeat("a", 64)}, HTTP: &http.Client{Timeout: time.Second}}
}

func routingTestCall(t *testing.T, handler http.HandlerFunc, method, target, body, userID string, paths map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(method, target, strings.NewReader(body))
	request = request.WithContext(context.WithValue(request.Context(), userContextKey{}, &User{ID: userID, IsActive: true}))
	for key, value := range paths {
		request.SetPathValue(key, value)
	}
	recorder := httptest.NewRecorder()
	handler(recorder, request)
	return recorder
}

func routingTestNode(t *testing.T, s *Server, userID, name string, parentID *string) Bucket {
	t.Helper()
	input := map[string]any{"name": name}
	if parentID != nil {
		input["parent_id"] = *parentID
	}
	var node Bucket
	if err := s.DB.Transaction(func(tx *gorm.DB) error { var err error; node, err = routingCreateNode(tx, userID, input); return err }); err != nil {
		t.Fatal(err)
	}
	return node
}

func TestRoutingTreeReparentPreservesPathsAndIsolation(t *testing.T) {
	s := routingTestServer(t)
	a := routingTestNode(t, s, "alice", "A", nil)
	b := routingTestNode(t, s, "alice", "B", &a.ID)
	c := routingTestNode(t, s, "alice", "C", &b.ID)
	other := routingTestNode(t, s, "bob", "B", nil)
	response := routingTestCall(t, s.routingMove, "POST", "/", `{"new_parent_id":"`+c.ID+`"}`, "alice", map[string]string{"node_id": a.ID})
	if response.Code != 400 {
		t.Fatalf("cycle accepted: %d %s", response.Code, response.Body)
	}
	response = routingTestCall(t, s.routingMove, "POST", "/", `{"new_parent_id":"`+other.ID+`"}`, "alice", map[string]string{"node_id": b.ID})
	if response.Code != 400 {
		t.Fatal("cross-user parent accepted")
	}
	response = routingTestCall(t, s.routingMove, "POST", "/", `{"new_parent_id":null}`, "alice", map[string]string{"node_id": b.ID})
	if response.Code != 200 {
		t.Fatalf("move: %s", response.Body)
	}
	a, _ = routingGetNode(s.DB, "alice", a.ID)
	b, _ = routingGetNode(s.DB, "alice", b.ID)
	c, _ = routingGetNode(s.DB, "alice", c.ID)
	if !a.IsLeaf || b.IsLeaf || b.Path != "B" || c.Path != "B/C" {
		t.Fatalf("incorrect leaf/path state: %#v %#v %#v", a, b, c)
	}
}

func TestRoutingTreeImportAtomicDefaultsAndRoundTrip(t *testing.T) {
	s := routingTestServer(t)
	node := routingTestNode(t, s, "alice", "Existing", nil)
	routingTestNode(t, s, "bob", "Private", nil)
	body := `{"version":1,"nodes":[{"name":"Duplicate"},{"name":"Duplicate"}]}`
	response := routingTestCall(t, s.routingImport, "PUT", "/", body, "alice", nil)
	if response.Code != 400 {
		t.Fatalf("invalid import: %d", response.Code)
	}
	if _, err := routingGetNode(s.DB, "alice", node.ID); err != nil {
		t.Fatal("invalid import destroyed existing tree")
	}
	body = `{"version":1,"nodes":[{"name":" Documents ","enabled":false,"write_tags":false,"positive_criteria":["tax"],"privacy_rules":{"faces_visible":"review"},"children":[{"name":"Tax","auto_apply_threshold":0.97}]}]}`
	response = routingTestCall(t, s.routingImport, "PUT", "/", body, "alice", nil)
	if response.Code != 200 {
		t.Fatalf("import: %d %s", response.Code, response.Body)
	}
	nodes, _ := routingNodes(s.DB, "alice")
	if len(nodes) != 2 {
		t.Fatal(nodes)
	}
	var root Bucket
	for _, n := range nodes {
		if n.ParentID == nil {
			root = n
		}
	}
	if root.Enabled || root.WriteTags || root.Name != "Documents" || root.IsLeaf {
		t.Fatalf("explicit false/default lost: %#v", root)
	}
	out := routingNodeOut(root)
	if len(out["positive_criteria"].([]any)) != 1 || out["privacy_rules"].(map[string]any)["faces_visible"] != "review" {
		t.Fatal(out)
	}
	if _, err := routingAvailableLeaf(s.DB, "alice", nodes[1].ID); err == nil {
		t.Fatal("disabled ancestor allowed")
	}
	exported := routingTestCall(t, s.routingExport, "GET", "/", "", "alice", nil)
	var transfer map[string]any
	if err := json.Unmarshal(exported.Body.Bytes(), &transfer); err != nil {
		t.Fatal(err)
	}
	first := transfer["nodes"].([]any)[0].(map[string]any)
	if _, ok := first["id"]; ok {
		t.Fatal("export includes IDs")
	}
	response = routingTestCall(t, s.routingImport, "PUT", "/", exported.Body.String(), "alice", nil)
	if response.Code != 200 {
		t.Fatalf("roundtrip: %s", response.Body)
	}
	other, _ := routingNodes(s.DB, "bob")
	if len(other) != 1 || other[0].Name != "Private" {
		t.Fatal("other user's tree changed")
	}
}

func TestRoutingTreeDeleteRequiresCascadeAndPromotesParent(t *testing.T) {
	s := routingTestServer(t)
	root := routingTestNode(t, s, "alice", "Root", nil)
	child := routingTestNode(t, s, "alice", "Child", &root.ID)
	response := routingTestCall(t, s.routingDelete, "DELETE", "/", "", "alice", map[string]string{"node_id": root.ID})
	if response.Code != 400 {
		t.Fatal("noncascade deletion accepted")
	}
	response = routingTestCall(t, s.routingDelete, "DELETE", "/", "", "alice", map[string]string{"node_id": child.ID})
	if response.Code != 200 {
		t.Fatal(response.Body)
	}
	root, _ = routingGetNode(s.DB, "alice", root.ID)
	if !root.IsLeaf {
		t.Fatal("parent not promoted")
	}
}
