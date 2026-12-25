package app

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
	"gorm.io/gorm/schema"
	"sync"
)

const goSchemaVersion = 1

var models = []any{&User{}, &UserSession{}, &PasswordResetToken{}, &Asset{}, &Bucket{}, &PromptRun{}, &JobRun{}, &AuditLog{}, &ProviderConfig{}, &AppSetting{}, &RoutingExample{}, &RoutingPlan{}, &RoutingPlanItem{}, &RoutingEvaluation{}, &RoutingEvaluationItem{}, &WorkflowSchedule{}}
var alembicRevisions = map[string]bool{
	"9c1abd88978b": true, "a09ef291a4e4": true, "733fd949e72e": true, "b1e2f3a4c5d6": true, "c8f3b2a1d4e5": true,
	"d4e5f6a7b8c9": true, "e5f6a7b8c9d0": true, "f6a7b8c9d0e1": true, "a7b8c9d0e1f2": true, "b8c9d0e1f2a3": true,
	"c9d0e1f2a3b4": true, "d0e1f2a3b4c5": true, "f7a8b9c0d1e2": true, "0a1b2c3d4e5f": true, "1b2c3d4e5f6a": true,
	"2c3d4e5f6a7b": true, "3d4e5f6a7b8c": true, "4e5f6a7b8c9d": true,
}

func OpenDB(config Config) (*gorm.DB, error) {
	path, err := sqlitePath(config.DatabaseURL)
	if err != nil {
		return nil, err
	}
	if path != ":memory:" {
		if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return nil, err
		}
	}
	db, err := gorm.Open(sqlite.Open(path), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		return nil, err
	}
	sqlDB, err := db.DB()
	if err != nil {
		return nil, err
	}
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(1)
	for _, q := range []string{"PRAGMA busy_timeout=10000", "PRAGMA foreign_keys=ON", "PRAGMA journal_mode=WAL"} {
		if err = db.Exec(q).Error; err != nil {
			sqlDB.Close()
			return nil, err
		}
	}
	err = db.Transaction(func(tx *gorm.DB) error { return migrateSchema(tx) })
	if err != nil {
		sqlDB.Close()
		return nil, err
	}
	return db, nil
}

func migrateSchema(db *gorm.DB) error {
	var version int
	if db.Migrator().HasTable("go_schema_versions") {
		if err := db.Raw("SELECT COALESCE(MAX(version),0) FROM go_schema_versions").Scan(&version).Error; err != nil {
			return err
		}
		if version > goSchemaVersion {
			return fmt.Errorf("database Go schema %d is newer than supported schema %d", version, goSchemaVersion)
		}
	}
	legacy := db.Migrator().HasTable("alembic_version")
	legacyRevision := ""
	if legacy {
		var revisions []string
		if err := db.Raw("SELECT version_num FROM alembic_version").Scan(&revisions).Error; err != nil {
			return err
		}
		if len(revisions) != 1 || !alembicRevisions[revisions[0]] {
			return fmt.Errorf("unknown or branched Alembic schema: %v", revisions)
		}
		legacyRevision = revisions[0]
	}
	if version == goSchemaVersion {
		return nil
	}
	hadState := db.Migrator().HasColumn(&Asset{}, "routing_processed")
	hadOIDC := db.Migrator().HasColumn(&User{}, "oidc_issuer")
	hadDestination := db.Migrator().HasColumn(&Bucket{}, "destination_type")
	for _, model := range models {
		if !db.Migrator().HasTable(model) {
			if err := db.Migrator().CreateTable(model); err != nil {
				return err
			}
			continue
		}
		s, err := schema.Parse(model, &sync.Map{}, db.NamingStrategy)
		if err != nil {
			return err
		}
		for _, f := range s.Fields {
			if f.DBName == "" || db.Migrator().HasColumn(model, f.DBName) {
				continue
			}
			// Additive upgrades never ask GORM to rebuild an existing table.
			copyField := *f
			if !f.HasDefaultValue {
				copyField.NotNull = false
			}
			timestampDefault := strings.EqualFold(f.DefaultValue, "CURRENT_TIMESTAMP")
			if timestampDefault {
				copyField.HasDefaultValue = false
				copyField.DefaultValue = ""
				copyField.NotNull = false
			}
			typeSQL := db.Migrator().FullDataTypeOf(&copyField).SQL
			if err = db.Exec(fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", quoteSQL(s.Table), quoteSQL(f.DBName), typeSQL)).Error; err != nil {
				return fmt.Errorf("add %s.%s: %w", s.Table, f.DBName, err)
			}
			if timestampDefault {
				if err = db.Exec("UPDATE " + quoteSQL(s.Table) + " SET " + quoteSQL(f.DBName) + "=CURRENT_TIMESTAMP WHERE " + quoteSQL(f.DBName) + " IS NULL").Error; err != nil {
					return err
				}
			}
		}
	}
	if legacy {
		if legacyRevision == "9c1abd88978b" || legacyRevision == "a09ef291a4e4" || legacyRevision == "733fd949e72e" || legacyRevision == "b1e2f3a4c5d6" || legacyRevision == "c8f3b2a1d4e5" || legacyRevision == "d4e5f6a7b8c9" || legacyRevision == "e5f6a7b8c9d0" {
			if err := db.Exec("UPDATE routing_plan_items SET status='pending' WHERE status='approved' AND auto_apply=0").Error; err != nil {
				return err
			}
		}
		for _, pair := range [][2]string{{"assets", "immich_id"}, {"buckets", "name"}, {"provider_configs", "provider_name"}} {
			var indexes []struct {
				Name   string
				Unique int
				Origin string
			}
			if err := db.Raw("PRAGMA index_list(" + quoteSQL(pair[0]) + ")").Scan(&indexes).Error; err != nil {
				return err
			}
			for _, index := range indexes {
				if index.Unique == 0 || index.Origin != "c" {
					continue
				}
				var columns []struct{ Name string }
				if err := db.Raw("PRAGMA index_info(" + quoteSQL(index.Name) + ")").Scan(&columns).Error; err != nil {
					return err
				}
				if len(columns) == 1 && columns[0].Name == pair[1] {
					if err := db.Exec("DROP INDEX " + quoteSQL(index.Name)).Error; err != nil {
						return err
					}
				}
			}
		}
		for _, table := range []string{"assets", "buckets", "provider_configs", "app_settings"} {
			if err := db.Exec("UPDATE " + quoteSQL(table) + " SET user_id = 'legacy' WHERE user_id IS NULL OR user_id = ''").Error; err != nil {
				return err
			}
		}
		if err := db.Exec("UPDATE buckets SET path = name WHERE path IS NULL OR path = ''").Error; err != nil {
			return err
		}
		if !hadDestination && db.Migrator().HasColumn(&Bucket{}, "mapping_mode") {
			if err := db.Exec("UPDATE buckets SET destination_type = CASE WHEN mapping_mode IN ('immich_trash','immich_album','review_only') THEN mapping_mode ELSE 'virtual' END").Error; err != nil {
				return err
			}
		}
		if err := upgradeLegacySettings(db); err != nil {
			return err
		}
		if err := relaxLegacyUserColumns(db); err != nil {
			return err
		}
		if !hadOIDC {
			for _, q := range []string{"DELETE FROM user_sessions", "DELETE FROM password_reset_tokens", "UPDATE users SET force_password_change=0"} {
				if err := db.Exec(q).Error; err != nil {
					return err
				}
			}
		}
		if !hadState {
			q := `UPDATE assets SET
				routing_processed=EXISTS(SELECT 1 FROM routing_plan_items i JOIN routing_plans p ON p.id=i.plan_id WHERE i.asset_id=assets.id AND i.user_id=assets.user_id AND p.user_id=assets.user_id AND COALESCE(json_extract(p.scope_json,'$.review_only'),0)=0),
				routing_last_status=(SELECT status FROM prompt_runs WHERE asset_id=assets.id ORDER BY created_at DESC,id DESC LIMIT 1),
				routing_last_prompt_at=(SELECT created_at FROM prompt_runs WHERE asset_id=assets.id ORDER BY created_at DESC,id DESC LIMIT 1),
				routing_last_prompt_id=(SELECT id FROM prompt_runs WHERE asset_id=assets.id ORDER BY created_at DESC,id DESC LIMIT 1)`
			if err := db.Exec(q).Error; err != nil {
				return err
			}
		}
		for _, pair := range [][2]string{{"prompt_runs", "assembled_prompt_json"}, {"routing_plan_items", "raw_ai_response_json"}} {
			if db.Migrator().HasColumn(pair[0], pair[1]) {
				if err := db.Exec("ALTER TABLE " + quoteSQL(pair[0]) + " DROP COLUMN " + quoteSQL(pair[1])).Error; err != nil {
					return err
				}
				for _, table := range []string{"review_decisions", "suggested_metadata", "suggested_classifications", "prompt_templates"} {
					if db.Migrator().HasTable(table) {
						if err := db.Exec("DROP TABLE " + quoteSQL(table)).Error; err != nil {
							return err
						}
					}
				}
				for _, column := range []string{"mapping_mode", "classification_prompt", "examples_json", "negative_examples_json", "confidence_threshold"} {
					if db.Migrator().HasColumn(&Bucket{}, column) {
						if err := db.Exec("ALTER TABLE buckets DROP COLUMN " + quoteSQL(column)).Error; err != nil {
							return err
						}
					}
				}
			}
		}
	}
	for _, model := range models {
		s, err := schema.Parse(model, &sync.Map{}, db.NamingStrategy)
		if err != nil {
			return err
		}
		for _, index := range s.ParseIndexes() {
			name := index.Name
			if !db.Migrator().HasIndex(model, name) {
				if err = db.Migrator().CreateIndex(model, name); err != nil {
					return fmt.Errorf("create index %s: %w", name, err)
				}
			}
		}
	}
	if err := db.Exec("CREATE TABLE IF NOT EXISTS go_schema_versions(version INTEGER NOT NULL PRIMARY KEY, applied_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP)").Error; err != nil {
		return err
	}
	return db.Exec("INSERT INTO go_schema_versions(version) VALUES (?)", goSchemaVersion).Error
}
func quoteSQL(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

func upgradeLegacySettings(db *gorm.DB) error {
	var columns []struct {
		Name string
		PK   int
	}
	if err := db.Raw("PRAGMA table_info(app_settings)").Scan(&columns).Error; err != nil {
		return err
	}
	keyPK := false
	for _, c := range columns {
		if c.Name == "key" && c.PK != 0 {
			keyPK = true
		}
	}
	if !keyPK {
		return nil
	}
	var duplicates int64
	if err := db.Raw(`SELECT COUNT(*) FROM (SELECT user_id,"key" FROM app_settings GROUP BY user_id,"key" HAVING COUNT(*)>1)`).Scan(&duplicates).Error; err != nil {
		return err
	}
	if duplicates > 0 {
		return errors.New("legacy app_settings contains duplicate user/key rows; refusing to discard active settings")
	}
	if err := db.Exec(`CREATE TABLE __go_settings_upgrade(id TEXT NOT NULL PRIMARY KEY,user_id TEXT NOT NULL,"key" TEXT NOT NULL,value TEXT,updated_at DATETIME DEFAULT CURRENT_TIMESTAMP,CONSTRAINT uq_app_settings_user_key UNIQUE(user_id,"key"))`).Error; err != nil {
		return err
	}
	if err := db.Exec(`INSERT INTO __go_settings_upgrade SELECT COALESCE(NULLIF(id,''),lower(hex(randomblob(16)))),user_id,"key",value,updated_at FROM app_settings`).Error; err != nil {
		return err
	}
	if err := db.Exec("DROP TABLE app_settings").Error; err != nil {
		return err
	}
	return db.Exec("ALTER TABLE __go_settings_upgrade RENAME TO app_settings").Error
}

func relaxLegacyUserColumns(db *gorm.DB) error {
	var raw string
	if err := db.Raw("SELECT sql FROM sqlite_master WHERE type='table' AND name='users'").Scan(&raw).Error; err != nil {
		return err
	}
	re := regexp.MustCompile(`(?i)(["` + "`" + `\[]?(?:email|hashed_password)["` + "`" + `\]]?\s+(?:VARCHAR(?:\(\d+\))?|TEXT))\s+NOT\s+NULL`)
	revised := re.ReplaceAllString(raw, "$1")
	if revised == raw {
		return nil
	}
	start := strings.Index(revised, "(")
	if start < 0 {
		return errors.New("invalid legacy users schema")
	}
	if err := db.Exec("CREATE TABLE __go_users_upgrade " + revised[start:]).Error; err != nil {
		return err
	}
	if err := db.Exec("INSERT INTO __go_users_upgrade SELECT * FROM users").Error; err != nil {
		return err
	}
	if err := db.Exec("DROP TABLE users").Error; err != nil {
		return err
	}
	return db.Exec("ALTER TABLE __go_users_upgrade RENAME TO users").Error
}
