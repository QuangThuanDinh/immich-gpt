package app

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"time"
)

func newID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	b[6] = (b[6] & 15) | 64
	b[8] = (b[8] & 63) | 128
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}
func jsonBytes(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}
func parseJSON[T any](raw json.RawMessage) (T, error) {
	var v T
	err := json.Unmarshal(raw, &v)
	return v, err
}

type User struct {
	ID                  string    `gorm:"primaryKey" json:"id"`
	Email               *string   `gorm:"uniqueIndex" json:"email"`
	Username            string    `gorm:"not null;uniqueIndex" json:"username"`
	HashedPassword      *string   `json:"-"`
	OIDCIssuer          *string   `gorm:"column:oidc_issuer;uniqueIndex:uq_users_oidc_identity" json:"-"`
	OIDCSubject         *string   `gorm:"column:oidc_subject;uniqueIndex:uq_users_oidc_identity" json:"-"`
	Role                string    `gorm:"not null;default:user" json:"role"`
	IsActive            bool      `gorm:"not null;default:true" json:"is_active"`
	ForcePasswordChange bool      `gorm:"not null;default:false" json:"force_password_change"`
	CreatedAt           time.Time `gorm:"default:CURRENT_TIMESTAMP" json:"created_at"`
	UpdatedAt           time.Time `gorm:"default:CURRENT_TIMESTAMP" json:"updated_at"`
}
type UserSession struct {
	ID         string    `gorm:"primaryKey" json:"-"`
	UserID     string    `gorm:"not null;index" json:"-"`
	CreatedAt  time.Time `gorm:"default:CURRENT_TIMESTAMP" json:"-"`
	ExpiresAt  time.Time `gorm:"not null" json:"-"`
	LastSeenAt time.Time `gorm:"default:CURRENT_TIMESTAMP" json:"-"`
	IPAddress  *string   `json:"-"`
	UserAgent  *string   `json:"-"`
	AuthMethod string    `gorm:"not null;default:legacy" json:"-"`
}
type PasswordResetToken struct {
	ID        string     `gorm:"primaryKey" json:"-"`
	UserID    string     `gorm:"not null;index" json:"-"`
	TokenHash string     `gorm:"not null;uniqueIndex" json:"-"`
	ExpiresAt time.Time  `gorm:"not null" json:"-"`
	UsedAt    *time.Time `json:"-"`
	CreatedAt time.Time  `gorm:"default:CURRENT_TIMESTAMP" json:"-"`
}
type Asset struct {
	ID                  string          `gorm:"primaryKey" json:"id"`
	UserID              string          `gorm:"not null;index;uniqueIndex:uq_assets_user_immich" json:"user_id"`
	ImmichID            string          `gorm:"not null;index;uniqueIndex:uq_assets_user_immich" json:"immich_id"`
	OriginalFilename    *string         `json:"original_filename"`
	FileCreatedAt       *time.Time      `json:"file_created_at"`
	FileModifiedAt      *time.Time      `json:"file_modified_at"`
	LocalDateTime       *time.Time      `json:"local_date_time"`
	AssetType           *string         `json:"asset_type"`
	MimeType            *string         `json:"mime_type"`
	Duration            *string         `json:"duration"`
	IsFavorite          bool            `gorm:"default:false" json:"is_favorite"`
	IsArchived          bool            `gorm:"default:false" json:"is_archived"`
	IsTrashed           bool            `gorm:"default:false" json:"is_trashed"`
	IsExternalLibrary   bool            `gorm:"default:false" json:"is_external_library"`
	City                *string         `json:"city"`
	Country             *string         `json:"country"`
	CameraMake          *string         `json:"camera_make"`
	CameraModel         *string         `json:"camera_model"`
	Description         *string         `json:"description"`
	TagsJSON            json.RawMessage `gorm:"serializer:json;type:json" json:"tags_json"`
	PeopleJSON          json.RawMessage `gorm:"serializer:json;type:json" json:"people_json"`
	FacesJSON           json.RawMessage `gorm:"serializer:json;type:json" json:"faces_json"`
	AlbumIDsJSON        json.RawMessage `gorm:"serializer:json;type:json" json:"album_ids_json"`
	RawMetadataJSON     json.RawMessage `gorm:"serializer:json;type:json" json:"raw_metadata_json"`
	RoutingProcessed    bool            `gorm:"not null;default:false" json:"routing_processed"`
	RoutingLastStatus   *string         `json:"routing_last_status"`
	RoutingLastPromptAt *time.Time      `json:"routing_last_prompt_at"`
	RoutingLastPromptID *string         `json:"routing_last_prompt_id"`
	SyncedAt            *time.Time      `json:"synced_at"`
	CreatedAt           time.Time       `gorm:"default:CURRENT_TIMESTAMP" json:"created_at"`
	UpdatedAt           time.Time       `gorm:"default:CURRENT_TIMESTAMP" json:"updated_at"`
}
type Bucket struct {
	ID                   string          `gorm:"primaryKey" json:"id"`
	UserID               string          `gorm:"not null;index;uniqueIndex:uq_buckets_user_path" json:"user_id"`
	ParentID             *string         `gorm:"index" json:"parent_id"`
	Path                 string          `gorm:"not null;index;uniqueIndex:uq_buckets_user_path" json:"path"`
	IsLeaf               bool            `gorm:"not null;default:true" json:"is_leaf"`
	Name                 string          `gorm:"not null;index" json:"name"`
	Description          *string         `json:"description"`
	Enabled              bool            `gorm:"not null;default:true" json:"enabled"`
	Priority             int             `gorm:"not null;default:100" json:"priority"`
	DestinationType      string          `gorm:"not null;default:virtual" json:"destination_type"`
	ImmichAlbumID        *string         `json:"immich_album_id"`
	ImmichAlbumName      *string         `json:"immich_album_name"`
	CreateAlbumIfMissing bool            `gorm:"not null;default:true" json:"create_album_if_missing"`
	AutoApplyEnabled     bool            `gorm:"not null;default:false" json:"auto_apply_enabled"`
	AutoApplyThreshold   float64         `gorm:"not null;default:0.95" json:"auto_apply_threshold"`
	ReviewBelowThreshold *float64        `gorm:"default:0.85" json:"review_below_threshold"`
	Exclusive            bool            `gorm:"not null;default:false" json:"exclusive"`
	AllowSecondary       bool            `gorm:"not null;default:true" json:"allow_secondary"`
	MinimumQuality       string          `gorm:"not null;default:any" json:"minimum_quality"`
	AllowBlurry          bool            `gorm:"not null;default:true" json:"allow_blurry"`
	AllowDark            bool            `gorm:"not null;default:true" json:"allow_dark"`
	AllowScreenshot      bool            `gorm:"not null;default:true" json:"allow_screenshot"`
	AllowDuplicate       bool            `gorm:"not null;default:true" json:"allow_duplicate"`
	SuggestDescription   bool            `gorm:"not null;default:true" json:"suggest_description"`
	SuggestTags          bool            `gorm:"not null;default:true" json:"suggest_tags"`
	SuggestLocation      bool            `gorm:"not null;default:false" json:"suggest_location"`
	SuggestCaption       bool            `gorm:"not null;default:false" json:"suggest_caption"`
	WriteDescription     bool            `gorm:"not null;default:true" json:"write_description"`
	WriteTags            bool            `gorm:"not null;default:true" json:"write_tags"`
	WriteLocation        bool            `gorm:"not null;default:false" json:"write_location"`
	CustomPromptEnabled  bool            `gorm:"not null;default:false" json:"custom_prompt_enabled"`
	CustomPrompt         *string         `json:"custom_prompt"`
	PositiveCriteriaJSON json.RawMessage `gorm:"serializer:json;type:json" json:"positive_criteria_json"`
	NegativeCriteriaJSON json.RawMessage `gorm:"serializer:json;type:json" json:"negative_criteria_json"`
	PrivacyRulesJSON     json.RawMessage `gorm:"serializer:json;type:json" json:"privacy_rules_json"`
	QualityRulesJSON     json.RawMessage `gorm:"serializer:json;type:json" json:"quality_rules_json"`
	AutomationRulesJSON  json.RawMessage `gorm:"serializer:json;type:json" json:"automation_rules_json"`
	MetadataRulesJSON    json.RawMessage `gorm:"serializer:json;type:json" json:"metadata_rules_json"`
	CreatedAt            time.Time       `gorm:"default:CURRENT_TIMESTAMP" json:"created_at"`
	UpdatedAt            time.Time       `gorm:"default:CURRENT_TIMESTAMP" json:"updated_at"`
}
type PromptRun struct {
	ID                 string          `gorm:"primaryKey;index:ix_prompt_runs_latest_status,priority:3" json:"id"`
	AssetID            string          `gorm:"not null;index;index:ix_prompt_runs_latest_status,priority:1" json:"asset_id"`
	JobRunID           *string         `gorm:"index" json:"job_run_id"`
	ProviderName       string          `gorm:"not null" json:"provider_name"`
	ModelName          *string         `json:"model_name"`
	RawResponse        *string         `json:"raw_response"`
	ParsedResponseJSON json.RawMessage `gorm:"serializer:json;type:json" json:"parsed_response_json"`
	Status             string          `gorm:"default:pending;index:ix_prompt_runs_latest_status,priority:4" json:"status"`
	ErrorMessage       *string         `json:"error_message"`
	CreatedAt          time.Time       `gorm:"default:CURRENT_TIMESTAMP;index:ix_prompt_runs_latest_status,priority:2" json:"created_at"`
	UpdatedAt          time.Time       `gorm:"default:CURRENT_TIMESTAMP" json:"updated_at"`
}
type JobRun struct {
	ID              string          `gorm:"primaryKey" json:"id"`
	UserID          *string         `gorm:"index" json:"user_id"`
	JobType         string          `gorm:"not null;index" json:"job_type"`
	Status          string          `gorm:"default:queued;index" json:"status"`
	WorkerActive    bool            `gorm:"not null;default:false" json:"worker_active"`
	CurrentStep     *string         `json:"current_step"`
	ProgressPercent float64         `gorm:"default:0" json:"progress_percent"`
	ProcessedCount  int             `gorm:"default:0" json:"processed_count"`
	TotalCount      int             `gorm:"default:0" json:"total_count"`
	SuccessCount    int             `gorm:"default:0" json:"success_count"`
	ErrorCount      int             `gorm:"default:0" json:"error_count"`
	Message         *string         `json:"message"`
	ParamsJSON      json.RawMessage `gorm:"serializer:json;type:json" json:"params_json"`
	LogLinesJSON    json.RawMessage `gorm:"serializer:json;type:json;default:'[]'" json:"log_lines_json"`
	StartedAt       *time.Time      `json:"started_at"`
	UpdatedAt       time.Time       `gorm:"default:CURRENT_TIMESTAMP" json:"updated_at"`
	CompletedAt     *time.Time      `json:"completed_at"`
	CreatedAt       time.Time       `gorm:"default:CURRENT_TIMESTAMP" json:"created_at"`
}
type AuditLog struct {
	ID           string          `gorm:"primaryKey" json:"id"`
	UserID       *string         `gorm:"index" json:"user_id"`
	AssetID      *string         `gorm:"index" json:"asset_id"`
	JobRunID     *string         `gorm:"index" json:"job_run_id"`
	Action       string          `gorm:"not null" json:"action"`
	Status       *string         `json:"status"`
	Level        *string         `gorm:"default:info" json:"level"`
	Source       *string         `json:"source"`
	DetailsJSON  json.RawMessage `gorm:"serializer:json;type:json" json:"details_json"`
	ErrorMessage *string         `json:"error_message"`
	CreatedAt    time.Time       `gorm:"default:CURRENT_TIMESTAMP" json:"created_at"`
}
type ProviderConfig struct {
	ID              string          `gorm:"primaryKey" json:"id"`
	UserID          string          `gorm:"not null;index;uniqueIndex:uq_provider_configs_user_provider" json:"user_id"`
	ProviderName    string          `gorm:"not null;index;uniqueIndex:uq_provider_configs_user_provider" json:"provider_name"`
	Enabled         bool            `gorm:"default:false" json:"enabled"`
	IsDefault       bool            `gorm:"default:false" json:"is_default"`
	APIKeyEncrypted *string         `json:"-"`
	BaseURL         *string         `json:"base_url"`
	ModelName       *string         `json:"model_name"`
	ExtraConfigJSON json.RawMessage `gorm:"serializer:json;type:json" json:"extra_config_json"`
	CreatedAt       time.Time       `gorm:"default:CURRENT_TIMESTAMP" json:"created_at"`
	UpdatedAt       time.Time       `gorm:"default:CURRENT_TIMESTAMP" json:"updated_at"`
}
type AppSetting struct {
	ID        string    `gorm:"primaryKey" json:"id"`
	UserID    string    `gorm:"not null;index;uniqueIndex:uq_app_settings_user_key" json:"user_id"`
	Key       string    `gorm:"not null;uniqueIndex:uq_app_settings_user_key" json:"key"`
	Value     *string   `json:"-"`
	UpdatedAt time.Time `gorm:"default:CURRENT_TIMESTAMP" json:"updated_at"`
}
type RoutingExample struct {
	ID          string    `gorm:"primaryKey" json:"id"`
	UserID      string    `gorm:"not null;index" json:"user_id"`
	BucketID    string    `gorm:"not null;index" json:"bucket_id"`
	AssetID     *string   `gorm:"index" json:"asset_id"`
	ExampleType string    `gorm:"not null;default:positive" json:"example_type"`
	Source      string    `gorm:"not null;default:manual" json:"source"`
	Note        *string   `json:"note"`
	CreatedAt   time.Time `gorm:"default:CURRENT_TIMESTAMP" json:"created_at"`
}
type RoutingPlan struct {
	ID          string          `gorm:"primaryKey" json:"id"`
	UserID      string          `gorm:"not null;index" json:"user_id"`
	JobID       *string         `gorm:"index" json:"job_id"`
	Status      string          `gorm:"not null;default:draft;index" json:"status"`
	ScopeJSON   json.RawMessage `gorm:"serializer:json;type:json" json:"scope_json"`
	SummaryJSON json.RawMessage `gorm:"serializer:json;type:json" json:"summary_json"`
	Archived    bool            `gorm:"not null;default:false;index" json:"archived"`
	CreatedAt   time.Time       `gorm:"default:CURRENT_TIMESTAMP" json:"created_at"`
	UpdatedAt   time.Time       `gorm:"default:CURRENT_TIMESTAMP" json:"updated_at"`
}
type RoutingPlanItem struct {
	ID                     string          `gorm:"primaryKey" json:"id"`
	UserID                 string          `gorm:"not null;index;index:ix_routing_plan_items_owner_asset,priority:1" json:"user_id"`
	PlanID                 string          `gorm:"not null;index;index:ix_routing_plan_items_owner_asset,priority:3" json:"plan_id"`
	AssetID                string          `gorm:"not null;index;index:ix_routing_plan_items_owner_asset,priority:2" json:"asset_id"`
	PrimaryBucketID        *string         `gorm:"index" json:"primary_bucket_id"`
	PrimaryBucketPath      *string         `json:"primary_bucket_path"`
	SecondaryBucketIDsJSON json.RawMessage `gorm:"serializer:json;type:json" json:"secondary_bucket_ids_json"`
	Disposition            string          `gorm:"not null;default:review" json:"disposition"`
	Confidence             *float64        `json:"confidence"`
	ReviewRequired         bool            `gorm:"not null;default:true" json:"review_required"`
	AutoApply              bool            `gorm:"not null;default:false" json:"auto_apply"`
	ReviewReasonsJSON      json.RawMessage `gorm:"serializer:json;type:json" json:"review_reasons_json"`
	ReasonCodesJSON        json.RawMessage `gorm:"serializer:json;type:json" json:"reason_codes_json"`
	SafetyFlagsJSON        json.RawMessage `gorm:"serializer:json;type:json" json:"safety_flags_json"`
	QualityFlagsJSON       json.RawMessage `gorm:"serializer:json;type:json" json:"quality_flags_json"`
	SuggestedDescription   *string         `json:"suggested_description"`
	SuggestedTagsJSON      json.RawMessage `gorm:"serializer:json;type:json" json:"suggested_tags_json"`
	SuggestedLocationJSON  json.RawMessage `gorm:"serializer:json;type:json" json:"suggested_location_json"`
	SuggestedCaption       *string         `json:"suggested_caption"`
	Status                 string          `gorm:"not null;default:pending;index" json:"status"`
	ErrorMessage           *string         `json:"error_message"`
	CreatedAt              time.Time       `gorm:"default:CURRENT_TIMESTAMP" json:"created_at"`
	UpdatedAt              time.Time       `gorm:"default:CURRENT_TIMESTAMP" json:"updated_at"`
}
type RoutingEvaluation struct {
	ID          string     `gorm:"primaryKey" json:"id"`
	UserID      string     `gorm:"not null;uniqueIndex:uq_routing_evaluations_user" json:"user_id"`
	TotalScore  *float64   `json:"total_score"`
	MaxScore    *float64   `json:"max_score"`
	EvaluatedAt *time.Time `json:"evaluated_at"`
	CreatedAt   time.Time  `gorm:"default:CURRENT_TIMESTAMP" json:"created_at"`
	UpdatedAt   time.Time  `gorm:"default:CURRENT_TIMESTAMP" json:"updated_at"`
}
type RoutingEvaluationItem struct {
	ID                  string          `gorm:"primaryKey" json:"id"`
	EvaluationID        string          `gorm:"not null;index" json:"evaluation_id"`
	UserID              string          `gorm:"not null;index" json:"user_id"`
	Position            int             `gorm:"not null" json:"position"`
	ImmichID            string          `gorm:"not null" json:"immich_id"`
	ExpectedTag         *string         `json:"expected_tag"`
	ExpectedAbsentTag   *string         `json:"expected_absent_tag"`
	ExpectedDestination *string         `json:"expected_destination"`
	ResultDescription   *string         `json:"result_description"`
	ResultTagsJSON      json.RawMessage `gorm:"serializer:json;type:json" json:"result_tags_json"`
	ResultDestination   *string         `json:"result_destination"`
	ResultDisposition   *string         `json:"result_disposition"`
	TagMatched          *bool           `json:"tag_matched"`
	AbsentTagMatched    *bool           `json:"absent_tag_matched"`
	DestinationMatched  *bool           `json:"destination_matched"`
	Score               *float64        `json:"score"`
	MaxScore            *float64        `json:"max_score"`
	ErrorMessage        *string         `json:"error_message"`
	EvaluatedAt         *time.Time      `json:"evaluated_at"`
	CreatedAt           time.Time       `gorm:"default:CURRENT_TIMESTAMP" json:"created_at"`
	UpdatedAt           time.Time       `gorm:"default:CURRENT_TIMESTAMP" json:"updated_at"`
}
type WorkflowSchedule struct {
	ID        string     `gorm:"primaryKey" json:"id"`
	UserID    string     `gorm:"not null;index;uniqueIndex:uq_workflow_schedules_user_time_timezone" json:"user_id"`
	DailyTime string     `gorm:"not null;uniqueIndex:uq_workflow_schedules_user_time_timezone" json:"daily_time"`
	Timezone  string     `gorm:"not null;uniqueIndex:uq_workflow_schedules_user_time_timezone" json:"timezone"`
	Enabled   bool       `gorm:"not null;default:true" json:"enabled"`
	NextRunAt *time.Time `gorm:"index" json:"next_run_at"`
	LastRunAt *time.Time `json:"last_run_at"`
	CreatedAt time.Time  `gorm:"default:CURRENT_TIMESTAMP" json:"created_at"`
	UpdatedAt time.Time  `gorm:"default:CURRENT_TIMESTAMP" json:"updated_at"`
}
