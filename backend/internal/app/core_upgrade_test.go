package app

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestCoreLatestPythonSchemaNeverRewritesActiveTables(t *testing.T) {
	db := coreDB(t)
	secret := "enc:v1:existing-python-credential"
	queries := []string{
		`DROP TABLE go_schema_versions`,
		`CREATE TABLE alembic_version(version_num VARCHAR(32) PRIMARY KEY)`,
		`INSERT INTO alembic_version VALUES('4e5f6a7b8c9d')`,
		`INSERT INTO users(id,username,oidc_issuer,oidc_subject,role,is_active,force_password_change) VALUES('owner','python-user','https://identity.example','subject','admin',1,0)`,
		`INSERT INTO app_settings(id,user_id,"key",value) VALUES('setting','owner','immich_api_key','enc:v1:existing-python-credential')`,
		`INSERT INTO provider_configs(id,user_id,provider_name,api_key_encrypted,model_name,base_url,enabled,is_default,extra_config_json) VALUES('provider','owner','openai','enc:v1:existing-python-credential','existing-model','https://api.example/v1',1,1,'{"temperature":0.1}')`,
		`INSERT INTO assets(id,user_id,immich_id,tags_json,people_json,faces_json,raw_metadata_json,routing_processed,routing_last_status,routing_last_prompt_id) VALUES('asset','owner','immich','["saved"]','[{"name":"person"}]','[]','{"exifInfo":{"city":"Paris"}}',1,'success','deleted-history-prompt')`,
		`INSERT INTO buckets(id,user_id,name,path,enabled,is_leaf,priority,destination_type,auto_apply_enabled,positive_criteria_json) VALUES('bucket','owner','Existing','Existing',0,1,7,'immich_album',0,'["criterion"]')`,
		`INSERT INTO routing_plans(id,user_id,status,archived,scope_json) VALUES('plan','owner','ready',1,'{"review_only":true}')`,
		`INSERT INTO routing_plan_items(id,user_id,plan_id,asset_id,status,review_required,auto_apply,suggested_tags_json) VALUES('item','owner','plan','asset','approved',0,0,'["tag"]')`,
		`INSERT INTO workflow_schedules(id,user_id,daily_time,timezone,enabled) VALUES('schedule','owner','10:30','Europe/Paris',0)`,
		`INSERT INTO job_runs(id,user_id,job_type,status,worker_active,log_lines_json,params_json) VALUES('job','owner','sync','paused',0,'["saved log"]','{"limit":10}')`,
		`INSERT INTO user_sessions(id,user_id,created_at,last_seen_at,expires_at,auth_method) VALUES('python-cookie','owner',datetime('now'),datetime('now'),datetime('now','+1 hour'),'oidc')`,
	}
	for _, q := range queries {
		if err := db.Exec(q).Error; err != nil {
			t.Fatal(err)
		}
	}
	type entry struct {
		Name string
		SQL  string
	}
	snapshot := func() []entry {
		var entries []entry
		if err := db.Raw("SELECT name,sql FROM sqlite_master WHERE type='table' AND name NOT IN ('go_schema_versions','sqlite_sequence') ORDER BY name").Scan(&entries).Error; err != nil {
			t.Fatal(err)
		}
		return entries
	}
	before := jsonBytes(snapshot())
	if err := db.Transaction(migrateSchema); err != nil {
		t.Fatal(err)
	}
	if after := jsonBytes(snapshot()); string(before) != string(after) {
		t.Fatal("current Python tables unexpectedly rebuilt or changed")
	}
	var asset Asset
	if err := db.First(&asset, "id='asset'").Error; err != nil {
		t.Fatal(err)
	}
	if !asset.RoutingProcessed || asset.RoutingLastPromptID == nil || *asset.RoutingLastPromptID != "deleted-history-prompt" || string(asset.TagsJSON) != `["saved"]` {
		t.Fatal("persistent processing state changed")
	}
	var item RoutingPlanItem
	if err := db.First(&item, "id='item'").Error; err != nil {
		t.Fatal(err)
	}
	if item.Status != "approved" || item.ReviewRequired || item.AutoApply {
		t.Fatal("manual review state changed")
	}
	var provider ProviderConfig
	if err := db.First(&provider, "id='provider'").Error; err != nil {
		t.Fatal(err)
	}
	if provider.APIKeyEncrypted == nil || *provider.APIKeyEncrypted != secret {
		t.Fatal("existing encrypted key rewritten")
	}
	var config map[string]any
	if err := json.Unmarshal(provider.ExtraConfigJSON, &config); err != nil || config["temperature"] != 0.1 {
		t.Fatal("provider configuration changed")
	}
	var schedule WorkflowSchedule
	if err := db.First(&schedule, "id='schedule'").Error; err != nil || schedule.Enabled || schedule.Timezone != "Europe/Paris" {
		t.Fatal("schedule changed")
	}
	var job JobRun
	if err := db.First(&job, "id='job'").Error; err != nil || job.Status != "paused" || string(job.LogLinesJSON) != `["saved log"]` {
		t.Fatal("job history changed")
	}
	s := &Server{DB: db}
	if value, err := s.GetSetting("owner", "immich_api_key"); err != nil || value != secret {
		t.Fatal("existing setting key encoding changed")
	}
	if err := db.Exec("UPDATE alembic_version SET version_num='unknown-future'").Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Transaction(migrateSchema); err == nil || !strings.Contains(err.Error(), "unknown") {
		t.Fatal("future Alembic schema accepted after Go adoption")
	}
}
