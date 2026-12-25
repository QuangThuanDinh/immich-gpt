package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"gorm.io/gorm"
)

var routingJSONFields = map[string]string{
	"positive_criteria": "positive_criteria_json", "negative_criteria": "negative_criteria_json",
	"privacy_rules": "privacy_rules_json", "quality_rules": "quality_rules_json",
	"automation_rules": "automation_rules_json", "metadata_rules": "metadata_rules_json",
}

func routingMap(value any) map[string]any {
	data, _ := json.Marshal(value)
	out := map[string]any{}
	_ = json.Unmarshal(data, &out)
	return out
}

func routingString(value any) string {
	text, _ := value.(string)
	return text
}

func routingDefaultNode() map[string]any {
	return map[string]any{
		"name": "", "parent_id": nil, "description": nil, "enabled": true, "priority": 100,
		"destination_type": "virtual", "immich_album_name": nil, "create_album_if_missing": true,
		"auto_apply_enabled": false, "auto_apply_threshold": .95, "review_below_threshold": .85,
		"exclusive": false, "allow_secondary": true, "minimum_quality": "any",
		"allow_blurry": true, "allow_dark": true, "allow_screenshot": true, "allow_duplicate": true,
		"suggest_description": true, "suggest_tags": true, "suggest_location": false, "suggest_caption": false,
		"write_description": true, "write_tags": true, "write_location": false,
		"custom_prompt_enabled": false, "custom_prompt": nil,
		"positive_criteria": []string{}, "negative_criteria": []string{},
		"privacy_rules": map[string]any{}, "quality_rules": map[string]any{},
		"automation_rules": map[string]any{}, "metadata_rules": map[string]any{},
	}
}

func routingNodeOut(node Bucket) map[string]any {
	raw := routingMap(node)
	out := routingDefaultNode()
	for key := range out {
		if value, ok := raw[key]; ok {
			out[key] = value
		}
	}
	for api, column := range routingJSONFields {
		if value := raw[column]; value != nil {
			out[api] = value
		}
	}
	for _, key := range []string{"id", "path", "is_leaf", "created_at", "updated_at"} {
		out[key] = raw[key]
	}
	if routingString(out["path"]) == "" {
		out["path"] = node.Name
	}
	out["children"] = []any{}
	return out
}

func routingValidateNode(values map[string]any) error {
	name := strings.TrimSpace(routingString(values["name"]))
	if name == "" {
		return errors.New("Routing node name cannot be empty")
	}
	if strings.Contains(name, "/") {
		return errors.New("Routing node name must not contain '/'")
	}
	values["name"] = name
	switch routingString(values["destination_type"]) {
	case "virtual", "immich_album", "immich_trash", "review_only":
	default:
		return errors.New("Invalid destination_type")
	}
	switch routingString(values["minimum_quality"]) {
	case "any", "usable", "high":
	default:
		return errors.New("Invalid minimum_quality")
	}
	for _, key := range []string{"auto_apply_threshold", "review_below_threshold"} {
		value := values[key]
		if value == nil && key == "review_below_threshold" {
			continue
		}
		data, _ := json.Marshal(value)
		var number float64
		if json.Unmarshal(data, &number) != nil || number < 0 || number > 1 {
			return fmt.Errorf("%s must be between 0 and 1", key)
		}
	}
	for _, key := range []string{"enabled", "create_album_if_missing", "auto_apply_enabled", "exclusive",
		"allow_secondary", "allow_blurry", "allow_dark", "allow_screenshot", "allow_duplicate",
		"suggest_description", "suggest_tags", "suggest_location", "suggest_caption", "write_description",
		"write_tags", "write_location", "custom_prompt_enabled"} {
		if _, ok := values[key].(bool); !ok {
			return fmt.Errorf("%s must be a boolean", key)
		}
	}
	for key, value := range values {
		if key == "positive_criteria" || key == "negative_criteria" {
			if value == nil {
				continue
			}
			var list []string
			data, _ := json.Marshal(value)
			if json.Unmarshal(data, &list) != nil {
				return fmt.Errorf("%s must be a list of strings", key)
			}
		}
	}
	if privacy := values["privacy_rules"]; privacy != nil {
		data, _ := json.Marshal(privacy)
		var rules map[string]string
		if json.Unmarshal(data, &rules) != nil {
			return errors.New("privacy_rules must be an object")
		}
		for flag, action := range rules {
			switch action {
			case "allow", "tag", "review", "reject":
			default:
				return fmt.Errorf("Invalid privacy action '%s' for '%s'", action, flag)
			}
		}
	}
	for _, key := range []string{"quality_rules", "automation_rules", "metadata_rules"} {
		if values[key] != nil {
			data, _ := json.Marshal(values[key])
			var object map[string]any
			if json.Unmarshal(data, &object) != nil {
				return fmt.Errorf("%s must be an object", key)
			}
		}
	}
	return nil
}

func routingNodeColumns(values map[string]any) map[string]any {
	out := map[string]any{}
	for key := range routingDefaultNode() {
		value := values[key]
		if column, ok := routingJSONFields[key]; ok {
			if value == nil {
				out[column] = nil
			} else {
				data, _ := json.Marshal(value)
				out[column] = string(data)
			}
		} else {
			out[key] = value
		}
	}
	return out
}

func routingGetNode(db *gorm.DB, userID, id string) (Bucket, error) {
	var node Bucket
	err := db.Where("user_id = ? AND id = ?", userID, id).First(&node).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return node, fmt.Errorf("Routing node %s not found", id)
	}
	return node, err
}

func routingNodes(db *gorm.DB, userID string) ([]Bucket, error) {
	nodes := []Bucket{}
	err := db.Where("user_id = ?", userID).Order("priority, name").Find(&nodes).Error
	return nodes, err
}

func routingBuildTree(nodes []Bucket) []any {
	byID := map[string]map[string]any{}
	for _, node := range nodes {
		byID[node.ID] = routingNodeOut(node)
	}
	roots := []any{}
	for _, node := range nodes {
		out := byID[node.ID]
		if node.ParentID != nil && byID[*node.ParentID] != nil {
			parent := byID[*node.ParentID]
			parent["children"] = append(parent["children"].([]any), out)
		} else {
			roots = append(roots, out)
		}
	}
	return roots
}

func routingUniquePath(db *gorm.DB, userID, path, ignoreID string) error {
	var count int64
	if err := db.Model(&Bucket{}).Where("user_id = ? AND path = ? AND id <> ?", userID, path, ignoreID).Count(&count).Error; err != nil {
		return err
	}
	if count > 0 {
		return fmt.Errorf("Routing path already exists: %s", path)
	}
	return nil
}

func routingSyncLeaves(db *gorm.DB, userID string) error {
	return db.Exec("UPDATE buckets SET is_leaf = NOT EXISTS (SELECT 1 FROM buckets child WHERE child.parent_id = buckets.id AND child.user_id = buckets.user_id) WHERE user_id = ?", userID).Error
}

func routingCreateNode(db *gorm.DB, userID string, input map[string]any) (Bucket, error) {
	values := routingDefaultNode()
	for key, value := range input {
		if _, ok := values[key]; ok {
			values[key] = value
		}
	}
	if err := routingValidateNode(values); err != nil {
		return Bucket{}, err
	}
	path := routingString(values["name"])
	if parentID := routingString(values["parent_id"]); parentID != "" {
		parent, err := routingGetNode(db, userID, parentID)
		if err != nil {
			return Bucket{}, fmt.Errorf("Parent node %s not found", parentID)
		}
		path = parent.Path + "/" + path
	} else {
		values["parent_id"] = nil
	}
	if err := routingUniquePath(db, userID, path, ""); err != nil {
		return Bucket{}, err
	}
	id := newID()
	columns := routingNodeColumns(values)
	columns["id"], columns["user_id"], columns["path"], columns["is_leaf"] = id, userID, path, true
	columns["created_at"], columns["updated_at"] = time.Now().UTC(), time.Now().UTC()
	if err := db.Model(&Bucket{}).Create(columns).Error; err != nil {
		return Bucket{}, err
	}
	if err := routingSyncLeaves(db, userID); err != nil {
		return Bucket{}, err
	}
	return routingGetNode(db, userID, id)
}

func routingRepath(db *gorm.DB, userID string, node Bucket, name string, parentID *string) error {
	path := name
	if parentID != nil {
		if *parentID == node.ID {
			return errors.New("Cannot move a node into itself")
		}
		parent, err := routingGetNode(db, userID, *parentID)
		if err != nil {
			return fmt.Errorf("Target parent %s not found", *parentID)
		}
		seen := map[string]bool{node.ID: true}
		current := parent
		for {
			if seen[current.ID] {
				return errors.New("Cannot move a node into one of its descendants")
			}
			seen[current.ID] = true
			if current.ParentID == nil {
				break
			}
			current, err = routingGetNode(db, userID, *current.ParentID)
			if err != nil {
				return err
			}
		}
		path = parent.Path + "/" + name
	}
	nodes, err := routingNodes(db, userID)
	if err != nil {
		return err
	}
	changes := map[string]string{node.ID: path}
	for _, child := range nodes {
		if strings.HasPrefix(child.Path, node.Path+"/") {
			changes[child.ID] = path + strings.TrimPrefix(child.Path, node.Path)
		}
	}
	for _, other := range nodes {
		if _, moving := changes[other.ID]; moving {
			continue
		}
		for _, targetPath := range changes {
			if other.Path == targetPath {
				return fmt.Errorf("Routing path already exists: %s", targetPath)
			}
		}
	}
	for id, targetPath := range changes {
		update := map[string]any{"path": targetPath, "updated_at": time.Now().UTC()}
		if id == node.ID {
			update["name"], update["parent_id"] = name, parentID
		}
		if err := db.Model(&Bucket{}).Where("user_id = ? AND id = ?", userID, id).Updates(update).Error; err != nil {
			return err
		}
	}
	return routingSyncLeaves(db, userID)
}

func (s *Server) RegisterRoutingRoutes() {
	s.Handle("GET /api/routing/tree", s.routingTree)
	s.Handle("GET /api/routing/tree/settings", s.routingExport)
	s.Handle("PUT /api/routing/tree/settings", s.routingImport)
	s.Handle("GET /api/routing/nodes", s.routingListNodes)
	s.Handle("POST /api/routing/nodes", s.routingCreate)
	s.Handle("GET /api/routing/nodes/{node_id}", s.routingGet)
	s.Handle("PATCH /api/routing/nodes/{node_id}", s.routingUpdate)
	s.Handle("DELETE /api/routing/nodes/{node_id}", s.routingDelete)
	s.Handle("POST /api/routing/nodes/{node_id}/move", s.routingMove)
	s.Handle("POST /api/routing/nodes/{node_id}/duplicate", s.routingDuplicate)
	s.Handle("GET /api/routing/nodes/{node_id}/examples", s.routingExamples)
	s.Handle("POST /api/routing/nodes/{node_id}/examples", s.routingAddExample)
	s.Handle("DELETE /api/routing/examples/{example_id}", s.routingDeleteExample)
	s.Handle("GET /api/routing/nodes/{node_id}/prompt-preview", s.routingPrompt)
	s.Handle("POST /api/routing/classify", s.routingClassify)
	s.registerPlanRoutes()
}

func (s *Server) routingTree(w http.ResponseWriter, r *http.Request) {
	nodes, err := routingNodes(s.DB, s.User(r).ID)
	if err != nil {
		fail(w, 500, "Could not load routing tree")
		return
	}
	writeJSON(w, 200, map[string]any{"nodes": routingBuildTree(nodes)})
}

func (s *Server) routingListNodes(w http.ResponseWriter, r *http.Request) {
	nodes, err := routingNodes(s.DB, s.User(r).ID)
	if err != nil {
		fail(w, 500, "Could not load routing nodes")
		return
	}
	out := []any{}
	for _, node := range nodes {
		out = append(out, routingNodeOut(node))
	}
	writeJSON(w, 200, out)
}

func (s *Server) routingGet(w http.ResponseWriter, r *http.Request) {
	node, err := routingGetNode(s.DB, s.User(r).ID, r.PathValue("node_id"))
	if err != nil {
		fail(w, 404, err.Error())
		return
	}
	writeJSON(w, 200, routingNodeOut(node))
}

func (s *Server) routingCreate(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if err := decodeBody(r, &body); err != nil {
		fail(w, 422, err.Error())
		return
	}
	var node Bucket
	err := s.DB.Transaction(func(tx *gorm.DB) error {
		var err error
		node, err = routingCreateNode(tx, s.User(r).ID, body)
		return err
	})
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	writeJSON(w, 200, routingNodeOut(node))
}

func (s *Server) routingUpdate(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if err := decodeBody(r, &body); err != nil {
		fail(w, 422, err.Error())
		return
	}
	userID, id := s.User(r).ID, r.PathValue("node_id")
	err := s.DB.Transaction(func(tx *gorm.DB) error {
		node, err := routingGetNode(tx, userID, id)
		if err != nil {
			return err
		}
		values := routingNodeOut(node)
		for key, value := range body {
			if _, ok := routingDefaultNode()[key]; ok && value != nil && key != "parent_id" {
				values[key] = value
			}
		}
		if err := routingValidateNode(values); err != nil {
			return err
		}
		if err := routingRepath(tx, userID, node, routingString(values["name"]), node.ParentID); err != nil {
			return err
		}
		columns := routingNodeColumns(values)
		delete(columns, "parent_id")
		columns["updated_at"] = time.Now().UTC()
		return tx.Model(&Bucket{}).Where("user_id = ? AND id = ?", userID, id).Updates(columns).Error
	})
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	node, _ := routingGetNode(s.DB, userID, id)
	writeJSON(w, 200, routingNodeOut(node))
}

func (s *Server) routingMove(w http.ResponseWriter, r *http.Request) {
	var body struct {
		NewParentID *string `json:"new_parent_id"`
	}
	if err := decodeBody(r, &body); err != nil {
		fail(w, 422, err.Error())
		return
	}
	userID, id := s.User(r).ID, r.PathValue("node_id")
	err := s.DB.Transaction(func(tx *gorm.DB) error {
		node, err := routingGetNode(tx, userID, id)
		if err != nil {
			return err
		}
		return routingRepath(tx, userID, node, node.Name, body.NewParentID)
	})
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	node, _ := routingGetNode(s.DB, userID, id)
	writeJSON(w, 200, routingNodeOut(node))
}

func (s *Server) routingDelete(w http.ResponseWriter, r *http.Request) {
	userID, id := s.User(r).ID, r.PathValue("node_id")
	err := s.DB.Transaction(func(tx *gorm.DB) error {
		node, err := routingGetNode(tx, userID, id)
		if err != nil {
			return err
		}
		nodes, err := routingNodes(tx, userID)
		if err != nil {
			return err
		}
		ids := []string{id}
		for _, child := range nodes {
			if strings.HasPrefix(child.Path, node.Path+"/") {
				ids = append(ids, child.ID)
			}
		}
		if len(ids) > 1 && r.URL.Query().Get("cascade") != "true" && r.URL.Query().Get("cascade") != "1" {
			return errors.New("Cannot delete a node with children unless cascade=true")
		}
		if err := tx.Where("user_id = ? AND bucket_id IN ?", userID, ids).Delete(&RoutingExample{}).Error; err != nil {
			return err
		}
		if err := tx.Where("user_id = ? AND id IN ?", userID, ids).Delete(&Bucket{}).Error; err != nil {
			return err
		}
		return routingSyncLeaves(tx, userID)
	})
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	writeJSON(w, 200, map[string]bool{"deleted": true})
}

func (s *Server) routingDuplicate(w http.ResponseWriter, r *http.Request) {
	userID := s.User(r).ID
	var copy Bucket
	err := s.DB.Transaction(func(tx *gorm.DB) error {
		node, err := routingGetNode(tx, userID, r.PathValue("node_id"))
		if err != nil {
			return err
		}
		values := routingNodeOut(node)
		base := ""
		if node.ParentID != nil {
			parent, err := routingGetNode(tx, userID, *node.ParentID)
			if err != nil {
				return err
			}
			base = parent.Path + "/"
		}
		for suffix := 1; ; suffix++ {
			name := node.Name + " (copy)"
			if suffix > 1 {
				name = fmt.Sprintf("%s (copy %d)", node.Name, suffix)
			}
			var count int64
			if err := tx.Model(&Bucket{}).Where("user_id = ? AND path = ?", userID, base+name).Count(&count).Error; err != nil {
				return err
			}
			if count == 0 {
				values["name"] = name
				break
			}
		}
		copy, err = routingCreateNode(tx, userID, values)
		return err
	})
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	writeJSON(w, 200, routingNodeOut(copy))
}

func routingTransfer(nodes []any) []any {
	out := []any{}
	for _, item := range nodes {
		node := item.(map[string]any)
		values := map[string]any{}
		for key := range routingDefaultNode() {
			if key != "parent_id" {
				values[key] = node[key]
			}
		}
		values["children"] = routingTransfer(node["children"].([]any))
		out = append(out, values)
	}
	return out
}

func (s *Server) routingExport(w http.ResponseWriter, r *http.Request) {
	nodes, err := routingNodes(s.DB, s.User(r).ID)
	if err != nil {
		fail(w, 500, "Could not export routing tree")
		return
	}
	writeJSON(w, 200, map[string]any{"version": 1, "nodes": routingTransfer(routingBuildTree(nodes))})
}

func (s *Server) routingImport(w http.ResponseWriter, r *http.Request) {
	var body map[string]json.RawMessage
	if err := decodeBody(r, &body); err != nil {
		fail(w, 422, err.Error())
		return
	}
	for key := range body {
		if key != "version" && key != "nodes" {
			fail(w, 422, "Unknown tree setting: "+key)
			return
		}
	}
	var version int = 1
	if data, ok := body["version"]; ok {
		if json.Unmarshal(data, &version) != nil || version != 1 {
			fail(w, 422, "Unsupported tree settings version")
			return
		}
	}
	roots := []map[string]any{}
	if data, ok := body["nodes"]; ok {
		if json.Unmarshal(data, &roots) != nil || roots == nil {
			fail(w, 422, "nodes must be a list")
			return
		}
	}
	count, paths := 0, map[string]bool{}
	var validate func(map[string]any, string, int) error
	validate = func(input map[string]any, parentPath string, depth int) error {
		count++
		if count > 500 {
			return errors.New("Routing tree cannot contain more than 500 nodes")
		}
		if depth > 20 {
			return errors.New("Routing tree cannot exceed 20 levels")
		}
		values := routingDefaultNode()
		for key, value := range input {
			if key == "parent_id" {
				return errors.New("parent_id is not allowed in tree settings")
			}
			if key == "children" {
				continue
			}
			if _, ok := values[key]; !ok {
				return fmt.Errorf("Unknown node setting: %s", key)
			}
			values[key] = value
		}
		if err := routingValidateNode(values); err != nil {
			return err
		}
		path := routingString(values["name"])
		if parentPath != "" {
			path = parentPath + "/" + path
		}
		if paths[path] {
			return fmt.Errorf("Duplicate routing path: %s", path)
		}
		paths[path] = true
		if children, ok := input["children"]; ok {
			list, ok := children.([]any)
			if !ok {
				return errors.New("children must be a list")
			}
			for _, child := range list {
				childMap, ok := child.(map[string]any)
				if !ok {
					return errors.New("children must contain nodes")
				}
				if err := validate(childMap, path, depth+1); err != nil {
					return err
				}
			}
		}
		return nil
	}
	for _, root := range roots {
		if err := validate(root, "", 1); err != nil {
			fail(w, 400, err.Error())
			return
		}
	}
	userID := s.User(r).ID
	err := s.DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("user_id = ?", userID).Delete(&RoutingExample{}).Error; err != nil {
			return err
		}
		if err := tx.Where("user_id = ?", userID).Delete(&Bucket{}).Error; err != nil {
			return err
		}
		var create func(map[string]any, *string) error
		create = func(input map[string]any, parentID *string) error {
			values := map[string]any{}
			for key, value := range input {
				values[key] = value
			}
			if parentID != nil {
				values["parent_id"] = *parentID
			}
			node, err := routingCreateNode(tx, userID, values)
			if err != nil {
				return err
			}
			children, _ := input["children"].([]any)
			for _, child := range children {
				if err := create(child.(map[string]any), &node.ID); err != nil {
					return err
				}
			}
			return nil
		}
		for _, root := range roots {
			if err := create(root, nil); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	s.routingTree(w, r)
}

func (s *Server) routingExamples(w http.ResponseWriter, r *http.Request) {
	userID, nodeID := s.User(r).ID, r.PathValue("node_id")
	if _, err := routingGetNode(s.DB, userID, nodeID); err != nil {
		fail(w, 404, err.Error())
		return
	}
	examples := []RoutingExample{}
	if err := s.DB.Where("user_id = ? AND bucket_id = ?", userID, nodeID).Order("created_at DESC").Find(&examples).Error; err != nil {
		fail(w, 500, "Could not load examples")
		return
	}
	out := []any{}
	for _, example := range examples {
		value := routingMap(example)
		delete(value, "user_id")
		out = append(out, value)
	}
	writeJSON(w, 200, out)
}

func (s *Server) routingAddExample(w http.ResponseWriter, r *http.Request) {
	var body struct {
		AssetID     *string `json:"asset_id"`
		ExampleType string  `json:"example_type"`
		Source      string  `json:"source"`
		Note        *string `json:"note"`
	}
	body.ExampleType, body.Source = "positive", "manual"
	if err := decodeBody(r, &body); err != nil {
		fail(w, 422, err.Error())
		return
	}
	userID, nodeID := s.User(r).ID, r.PathValue("node_id")
	if _, err := routingGetNode(s.DB, userID, nodeID); err != nil {
		fail(w, 404, err.Error())
		return
	}
	if body.ExampleType != "positive" && body.ExampleType != "negative" {
		fail(w, 400, "example_type must be 'positive' or 'negative'")
		return
	}
	if body.AssetID != nil && *body.AssetID != "" {
		var asset Asset
		if s.DB.Where("user_id = ? AND id = ?", userID, *body.AssetID).First(&asset).Error != nil {
			fail(w, 404, "Asset not found")
			return
		}
	}
	if body.Source == "" {
		body.Source = "manual"
	}
	example := RoutingExample{ID: newID(), UserID: userID, BucketID: nodeID, AssetID: body.AssetID, ExampleType: body.ExampleType, Source: body.Source, Note: body.Note}
	if err := s.DB.Create(&example).Error; err != nil {
		fail(w, 500, "Could not save example")
		return
	}
	out := routingMap(example)
	delete(out, "user_id")
	writeJSON(w, 200, out)
}

func (s *Server) routingDeleteExample(w http.ResponseWriter, r *http.Request) {
	result := s.DB.Where("user_id = ? AND id = ?", s.User(r).ID, r.PathValue("example_id")).Delete(&RoutingExample{})
	if result.Error != nil {
		fail(w, 500, "Could not delete example")
		return
	}
	if result.RowsAffected == 0 {
		fail(w, 404, "Example not found")
		return
	}
	writeJSON(w, 200, map[string]bool{"deleted": true})
}

func (s *Server) routingPrompt(w http.ResponseWriter, r *http.Request) {
	node, err := routingGetNode(s.DB, s.User(r).ID, r.PathValue("node_id"))
	if err != nil {
		fail(w, 404, err.Error())
		return
	}
	prompt, err := s.CompileLeafPrompt(s.User(r).ID, node.ID)
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"bucket_id": node.ID, "path": node.Path, "compiled_prompt": prompt})
}

func (s *Server) routingClassify(w http.ResponseWriter, r *http.Request) {
	var body ClassifyRequest
	if err := decodeBody(r, &body); err != nil {
		fail(w, 422, err.Error())
		return
	}
	jobID, planID, err := s.StartClassification(s.User(r).ID, body)
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	writeJSON(w, 200, map[string]string{"job_id": jobID, "plan_id": planID, "status": "queued"})
}
