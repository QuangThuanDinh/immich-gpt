package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"gorm.io/gorm"
)

var ErrJobQueueFull = errors.New("background job queue is full")
var ErrJobManagerClosed = errors.New("background job manager is not running")
var errJobStopped = errors.New("job paused or cancelled")

type queuedWork struct {
	ctx context.Context
	fn  func(context.Context)
}
type JobManager struct {
	server           *Server
	mu               sync.Mutex
	queue            chan queuedWork
	ctx              context.Context
	cancel           context.CancelFunc
	started, closing bool
	wg               sync.WaitGroup
	done             chan struct{}
	shutdownOnce     sync.Once
	progressMu       sync.Mutex
	userAI           map[string]*aiUserLimiter
	activeJobs       map[string]context.CancelFunc
}

func NewJobManager(s *Server) *JobManager {
	workers := max(1, s.Config.WorkerConcurrency)
	return &JobManager{server: s, queue: make(chan queuedWork, workers*16), userAI: map[string]*aiUserLimiter{}, activeJobs: map[string]context.CancelFunc{}, done: make(chan struct{})}
}
func (m *JobManager) Start(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.started {
		return errors.New("job manager already started")
	}
	if m.closing {
		return ErrJobManagerClosed
	}
	now := time.Now().UTC()
	// Persisted work is replayed cooperatively; plan items and sync cursors prevent reprocessing.
	if err := m.server.DB.Model(&JobRun{}).Where("job_type IN ? AND status NOT IN ?", []string{"asset_sync", "routing_classification"}, []string{"completed", "failed", "cancelled", "paused"}).Updates(map[string]any{"status": "queued", "worker_active": false, "message": "Recovered after server restart", "updated_at": now}).Error; err != nil {
		return err
	}
	if err := m.server.DB.Model(&JobRun{}).Where("worker_active = ?", true).Updates(map[string]any{"worker_active": false, "updated_at": now}).Error; err != nil {
		return err
	}
	m.ctx, m.cancel = context.WithCancel(ctx)
	m.started = true
	for i := 0; i < max(1, m.server.Config.WorkerConcurrency); i++ {
		m.wg.Add(1)
		go m.worker()
	}
	m.wg.Add(1)
	go m.recoverQueued(now)
	return nil
}
func (m *JobManager) recoverQueued(before time.Time) {
	defer m.wg.Done()
	last := ""
	for {
		var jobs []JobRun
		if err := m.server.DB.Where("id > ? AND created_at <= ? AND status = ? AND job_type IN ?", last, before, "queued", []string{"asset_sync", "routing_classification"}).Order("id ASC").Limit(100).Find(&jobs).Error; err != nil {
			slog.Error("recover queued jobs failed", "error", err)
			return
		}
		for _, job := range jobs {
			last = job.ID
			id := job.ID
			select {
			case <-m.ctx.Done():
				return
			case m.queue <- queuedWork{ctx: m.ctx, fn: func(ctx context.Context) { m.server.executeBackgroundJob(ctx, id) }}:
			}
		}
		if len(jobs) < 100 {
			return
		}
	}
}
func (m *JobManager) worker() {
	defer m.wg.Done()
	for {
		select {
		case <-m.ctx.Done():
			return
		case work := <-m.queue:
			if m.ctx.Err() != nil {
				return
			}
			if work.ctx.Err() != nil {
				continue
			}
			ctx, cancel := context.WithCancel(m.ctx)
			stop := context.AfterFunc(work.ctx, cancel)
			func() {
				defer func() {
					if value := recover(); value != nil {
						slog.Error("background work panic", "error", value)
					}
				}()
				work.fn(ctx)
			}()
			stop()
			cancel()
		}
	}
}
func (m *JobManager) Submit(ctx context.Context, fn func(context.Context)) error {
	if fn == nil {
		return errors.New("job function is required")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.started || m.closing || m.ctx.Err() != nil {
		return ErrJobManagerClosed
	}
	select {
	case m.queue <- queuedWork{ctx: ctx, fn: fn}:
		return nil
	default:
		return ErrJobQueueFull
	}
}
func (m *JobManager) Shutdown(ctx context.Context) error {
	m.mu.Lock()
	if !m.closing {
		m.closing = true
		if m.cancel != nil {
			m.cancel()
		}
	}
	m.mu.Unlock()
	m.shutdownOnce.Do(func() { go func() { m.wg.Wait(); close(m.done) }() })
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-m.done:
		for {
			select {
			case <-m.queue:
				continue
			default:
				goto drained
			}
		}
	drained:
		now := time.Now().UTC()
		return m.server.DB.Model(&JobRun{}).Where("worker_active = ?", true).Updates(map[string]any{"worker_active": false, "updated_at": now}).Error
	}
}
func (m *JobManager) Done() <-chan struct{} {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ctx != nil {
		return m.ctx.Done()
	}
	done := make(chan struct{})
	close(done)
	return done
}
func (m *JobManager) Close() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := m.Shutdown(ctx); err != nil {
		slog.Error("job shutdown failed", "error", err)
	}
}

type SyncRequest struct {
	Scope           string   `json:"scope"`
	AlbumIDs        []string `json:"album_ids"`
	RunRoutingAfter bool     `json:"run_routing_after"`
	QuickSync       bool     `json:"quick_sync"`
	FullSync        bool     `json:"full_sync"`
	Recurring       bool     `json:"recurring,omitempty"`
	AutoApprove     bool     `json:"auto_approve,omitempty"`
	ScheduleID      *string  `json:"schedule_id,omitempty"`
	CreatedAssetIDs []string `json:"created_asset_ids,omitempty"`
}
type ClassifyRequest struct {
	AssetIDs    []string `json:"asset_ids"`
	Limit       *int     `json:"limit"`
	Force       bool     `json:"force"`
	ReviewOnly  bool     `json:"review_only"`
	Recurring   bool     `json:"recurring,omitempty"`
	AutoApprove bool     `json:"auto_approve,omitempty"`
	PlanID      string   `json:"plan_id,omitempty"`
}

func (r *SyncRequest) validate() error {
	if r.Scope == "" {
		r.Scope = "all"
	}
	if r.Scope != "all" && r.Scope != "favorites" && r.Scope != "albums" {
		return errors.New("scope must be all, favorites, or albums")
	}
	if r.QuickSync && r.FullSync {
		return errors.New("quick_sync and full_sync cannot both be enabled")
	}
	if r.Scope == "albums" && len(r.AlbumIDs) == 0 {
		return errors.New("album_ids is required for album scope")
	}
	if len(r.AlbumIDs) > 1000 {
		return errors.New("too many album IDs")
	}
	return nil
}
func terminalJob(status string) bool {
	return status == "completed" || status == "failed" || status == "cancelled"
}
func jobResponse(j JobRun) map[string]any {
	var logs []string
	if json.Unmarshal(j.LogLinesJSON, &logs) != nil || logs == nil {
		logs = []string{}
	}
	return map[string]any{"id": j.ID, "job_type": j.JobType, "status": j.Status, "current_step": j.CurrentStep, "progress_percent": j.ProgressPercent, "processed_count": j.ProcessedCount, "total_count": j.TotalCount, "success_count": j.SuccessCount, "error_count": j.ErrorCount, "message": j.Message, "log_lines": logs, "started_at": j.StartedAt, "updated_at": j.UpdatedAt, "completed_at": j.CompletedAt, "created_at": j.CreatedAt}
}
func (s *Server) ownedJob(r *http.Request) (*JobRun, error) {
	var job JobRun
	err := s.DB.Where("id = ? AND user_id = ?", r.PathValue("job_id"), s.User(r).ID).First(&job).Error
	return &job, err
}
func (s *Server) RegisterJobRoutes() {
	s.Handle("GET /api/jobs", func(w http.ResponseWriter, r *http.Request) {
		limit, err := queryInt(r, "limit", 20, 1, 1000)
		if err != nil {
			fail(w, 422, err.Error())
			return
		}
		query := s.DB.Where("user_id = ? AND COALESCE(json_extract(params_json,'$.review_only'),0) = 0", s.User(r).ID)
		for _, field := range []string{"job_type", "status"} {
			if value := r.URL.Query().Get(field); value != "" {
				query = query.Where(field+" = ?", value)
			}
		}
		var jobs []JobRun
		if err := query.Order("created_at DESC").Limit(limit).Find(&jobs).Error; err != nil {
			fail(w, 500, "Could not list jobs")
			return
		}
		results := make([]map[string]any, 0, len(jobs))
		for _, job := range jobs {
			results = append(results, jobResponse(job))
		}
		writeJSON(w, 200, results)
	})
	s.Handle("DELETE /api/jobs", func(w http.ResponseWriter, r *http.Request) {
		deleted, err := s.deleteTerminalJobs(s.User(r).ID, nil)
		if err != nil {
			fail(w, 409, err.Error())
			return
		}
		writeJSON(w, 200, map[string]any{"deleted": deleted})
	})
	s.Handle("POST /api/jobs/sync", func(w http.ResponseWriter, r *http.Request) {
		var request SyncRequest
		if r.ContentLength != 0 {
			if err := decodeBody(r, &request); err != nil {
				fail(w, 422, err.Error())
				return
			}
		}
		if err := request.validate(); err != nil {
			fail(w, 422, err.Error())
			return
		}
		id, err := s.StartSync(s.User(r).ID, request)
		if err != nil {
			fail(w, 503, err.Error())
			return
		}
		writeJSON(w, 200, map[string]any{"job_id": id, "status": "queued", "message": "Sync job started"})
	})
	s.Handle("GET /api/jobs/{job_id}", func(w http.ResponseWriter, r *http.Request) {
		job, err := s.ownedJob(r)
		if err != nil {
			fail(w, 404, "Job not found")
			return
		}
		writeJSON(w, 200, jobResponse(*job))
	})
	s.Handle("GET /api/jobs/{job_id}/stream", s.streamJob)
	for _, action := range []string{"pause", "cancel", "resume"} {
		action := action
		s.Handle("POST /api/jobs/{job_id}/"+action, func(w http.ResponseWriter, r *http.Request) {
			s.Jobs.progressMu.Lock()
			job, err := s.ownedJob(r)
			if err != nil {
				s.Jobs.progressMu.Unlock()
				fail(w, 404, "Job not found")
				return
			}
			if terminalJob(job.Status) || action == "pause" && job.Status == "paused" || action == "resume" && job.Status != "paused" {
				s.Jobs.progressMu.Unlock()
				fail(w, 400, "Cannot "+action+" job in state: "+job.Status)
				return
			}
			if action == "resume" && job.WorkerActive {
				s.Jobs.progressMu.Unlock()
				fail(w, 409, "Worker is stopping; retry resume shortly")
				return
			}
			updates := map[string]any{"updated_at": time.Now().UTC()}
			if action == "cancel" {
				updates["status"] = "cancelled"
				updates["completed_at"] = time.Now().UTC()
			} else if action == "pause" {
				updates["status"] = "paused"
			} else {
				updates["status"] = "queued"
			}
			err = s.DB.Model(job).Updates(updates).Error
			s.Jobs.progressMu.Unlock()
			if err != nil {
				fail(w, 500, "Could not update job")
				return
			}
			if action == "pause" || action == "cancel" {
				s.Jobs.stopJob(job.ID)
			}
			if action == "resume" {
				if err := s.enqueuePersistedJob(job.ID); err != nil {
					if restoreErr := s.DB.Model(&JobRun{}).Where("id = ?", job.ID).Updates(map[string]any{"status": "paused", "updated_at": time.Now().UTC()}).Error; restoreErr != nil {
						slog.Error("restore paused job failed", "error", restoreErr)
					}
					fail(w, 503, err.Error())
					return
				}
			}
			key := map[string]string{"pause": "paused", "cancel": "cancelled", "resume": "resumed"}[action]
			writeJSON(w, 200, map[string]bool{key: true})
		})
	}
	s.Handle("DELETE /api/jobs/{job_id}", func(w http.ResponseWriter, r *http.Request) {
		job, err := s.ownedJob(r)
		if err != nil {
			fail(w, 404, "Job not found")
			return
		}
		if !terminalJob(job.Status) {
			fail(w, 400, "Can only delete completed, failed, or cancelled jobs")
			return
		}
		if job.WorkerActive {
			fail(w, 409, "Job worker is still active")
			return
		}
		if _, err := s.deleteTerminalJobs(s.User(r).ID, []string{job.ID}); err != nil {
			fail(w, 409, err.Error())
			return
		}
		writeJSON(w, 200, map[string]bool{"deleted": true})
	})
}
func (s *Server) streamJob(w http.ResponseWriter, r *http.Request) {
	job, err := s.ownedJob(r)
	if err != nil {
		fail(w, 404, "Job not found")
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		fail(w, 500, "Streaming unavailable")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	var updated time.Time
	for {
		if !job.UpdatedAt.Equal(updated) {
			data, err := json.Marshal(jobResponse(*job))
			if err != nil {
				return
			}
			if _, err := fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
				return
			}
			flusher.Flush()
			updated = job.UpdatedAt
		}
		if terminalJob(job.Status) {
			fmt.Fprint(w, "event: done\ndata: {}\n\n")
			flusher.Flush()
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-s.Jobs.Done():
			return
		case <-ticker.C:
		}
		if err := s.DB.Where("id = ? AND user_id = ?", job.ID, s.User(r).ID).First(job).Error; err != nil {
			fmt.Fprint(w, "event: error\ndata: {\"detail\":\"Job not found\"}\n\n")
			flusher.Flush()
			return
		}
	}
}

func (s *Server) createBackgroundJob(kind, userID string, params any) (*JobRun, error) {
	data, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	job := &JobRun{ID: newID(), UserID: &userID, JobType: kind, Status: "queued", ParamsJSON: data, LogLinesJSON: json.RawMessage("[]")}
	if err := s.DB.Create(job).Error; err != nil {
		return nil, err
	}
	return job, nil
}
func (s *Server) StartSync(userID string, request SyncRequest) (string, error) {
	if err := request.validate(); err != nil {
		return "", err
	}
	job, err := s.createBackgroundJob("asset_sync", userID, request)
	if err != nil {
		return "", err
	}
	if err := s.enqueuePersistedJob(job.ID); err != nil {
		s.failBackgroundJob(job.ID, err)
		return "", err
	}
	return job.ID, nil
}
func (s *Server) StartClassification(userID string, request ClassifyRequest) (string, string, error) {
	if request.Limit != nil && *request.Limit < 1 {
		return "", "", errors.New("limit must be positive")
	}
	if len(request.AssetIDs) > 100000 {
		return "", "", errors.New("too many asset IDs")
	}
	if _, err := s.CompileRoutingPrompt(userID); err != nil {
		return "", "", err
	}
	job, err := s.createBackgroundJob("routing_classification", userID, request)
	if err != nil {
		return "", "", err
	}
	plan := RoutingPlan{ID: newID(), UserID: userID, JobID: &job.ID, Status: "draft", ScopeJSON: jsonBytes(request), SummaryJSON: json.RawMessage("{}")}
	if err := s.DB.Create(&plan).Error; err != nil {
		s.failBackgroundJob(job.ID, err)
		return "", "", err
	}
	request.PlanID = plan.ID
	if err := s.DB.Model(job).Update("params_json", string(jsonBytes(request))).Error; err != nil {
		s.failBackgroundJob(job.ID, err)
		return "", "", err
	}
	if err := s.enqueuePersistedJob(job.ID); err != nil {
		s.failBackgroundJob(job.ID, err)
		return "", "", err
	}
	return job.ID, plan.ID, nil
}
func (s *Server) enqueuePersistedJob(id string) error {
	var job JobRun
	if err := s.DB.First(&job, "id = ?", id).Error; err != nil {
		return err
	}
	if job.UserID == nil {
		return errors.New("Job is missing an owner")
	}
	if job.JobType != "asset_sync" && job.JobType != "routing_classification" {
		return errors.New("Job type cannot be resumed")
	}
	return s.Jobs.Submit(context.Background(), func(ctx context.Context) { s.executeBackgroundJob(ctx, id) })
}
func (s *Server) failBackgroundJob(id string, err error) {
	now := time.Now().UTC()
	status := "failed"
	if errors.Is(err, context.Canceled) {
		status = "cancelled"
	}
	message := err.Error()
	if len(message) > 2000 {
		message = message[:2000]
	}
	if updateErr := s.DB.Model(&JobRun{}).Where("id = ? AND status NOT IN ?", id, []string{"paused", "cancelled"}).Updates(map[string]any{"status": status, "message": message, "completed_at": now, "updated_at": now}).Error; updateErr != nil {
		slog.Error("mark job failed", "job_id", id, "error", updateErr)
	}
	slog.Error("background job failed", "job_id", id, "error", err)
}
func (s *Server) jobProgress(id string, updates map[string]any, line string) error {
	s.Jobs.progressMu.Lock()
	defer s.Jobs.progressMu.Unlock()
	var job JobRun
	if err := s.DB.First(&job, "id = ?", id).Error; err != nil {
		return err
	}
	if job.Status == "paused" || job.Status == "cancelled" {
		return errJobStopped
	}
	if updates == nil {
		updates = map[string]any{}
	}
	updates["updated_at"] = time.Now().UTC()
	if line != "" {
		if len(line) > 2000 {
			line = line[:2000]
		}
		var logs []string
		if len(job.LogLinesJSON) > 0 {
			if err := json.Unmarshal(job.LogLinesJSON, &logs); err != nil {
				return err
			}
		}
		logs = append(logs, line)
		if len(logs) > 500 {
			logs = logs[len(logs)-500:]
		}
		updates["log_lines_json"] = string(jsonBytes(logs))
	}
	if processed, ok := updates["processed_count"].(int); ok && job.TotalCount > 0 {
		updates["progress_percent"] = min(100, float64(processed)*100/float64(job.TotalCount))
	}
	return s.DB.Model(&job).Updates(updates).Error
}
func (s *Server) checkJob(ctx context.Context, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var job JobRun
	if err := s.DB.Select("status").First(&job, "id = ?", id).Error; err != nil {
		return err
	}
	if job.Status == "paused" || job.Status == "cancelled" {
		return errJobStopped
	}
	return nil
}
func (s *Server) executeBackgroundJob(ctx context.Context, id string) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	claimed := false
	defer func() {
		if value := recover(); value != nil {
			s.failBackgroundJob(id, fmt.Errorf("job panic: %v", value))
		}
		if !claimed {
			return
		}
		if err := s.DB.Model(&JobRun{}).Where("id = ?", id).Updates(map[string]any{"worker_active": false, "updated_at": time.Now().UTC()}).Error; err != nil {
			slog.Error("release worker failed", "job_id", id, "error", err)
		}
	}()
	result := s.DB.Model(&JobRun{}).Where("id = ? AND status = ? AND worker_active = ?", id, "queued", false).Updates(map[string]any{"status": "starting", "worker_active": true, "started_at": gorm.Expr("COALESCE(started_at, ?)", time.Now().UTC()), "updated_at": time.Now().UTC()})
	if result.Error != nil {
		s.failBackgroundJob(id, result.Error)
		return
	}
	if result.RowsAffected == 0 {
		return
	}
	claimed = true
	s.Jobs.mu.Lock()
	s.Jobs.activeJobs[id] = cancel
	s.Jobs.mu.Unlock()
	defer func() { s.Jobs.mu.Lock(); delete(s.Jobs.activeJobs, id); s.Jobs.mu.Unlock() }()
	if err := s.checkJob(ctx, id); err != nil {
		if !errors.Is(err, errJobStopped) {
			s.failBackgroundJob(id, err)
		}
		return
	}
	var job JobRun
	if err := s.DB.First(&job, "id = ?", id).Error; err != nil {
		s.failBackgroundJob(id, err)
		return
	}
	var err error
	if job.UserID == nil {
		err = errors.New("Job is missing an owner")
	} else if job.JobType == "asset_sync" {
		var request SyncRequest
		err = json.Unmarshal(job.ParamsJSON, &request)
		if err == nil {
			err = s.runSync(ctx, job, *job.UserID, request)
		}
	} else {
		var request ClassifyRequest
		err = json.Unmarshal(job.ParamsJSON, &request)
		if err == nil {
			err = s.runClassification(ctx, job, *job.UserID, request)
		}
	}
	if errors.Is(err, errJobStopped) {
		return
	}
	if err != nil {
		s.failBackgroundJob(id, err)
		return
	}
	now := time.Now().UTC()
	if err := s.jobProgress(id, map[string]any{"status": "completed", "progress_percent": 100.0, "completed_at": now, "message": "Job completed"}, "Job completed"); err != nil && !errors.Is(err, errJobStopped) {
		s.failBackgroundJob(id, err)
	}
}
func (m *JobManager) stopJob(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if cancel := m.activeJobs[id]; cancel != nil {
		cancel()
	}
}
func preserveJobRoutingState(tx *gorm.DB, userID string) error {
	current := `EXISTS (SELECT 1 FROM prompt_runs p WHERE p.asset_id=assets.id AND (assets.routing_last_prompt_at IS NULL OR p.created_at > assets.routing_last_prompt_at OR (p.created_at=assets.routing_last_prompt_at AND p.id>=COALESCE(assets.routing_last_prompt_id,''))))`
	latest := func(column string) string {
		return "(SELECT " + column + " FROM prompt_runs WHERE asset_id=assets.id ORDER BY created_at DESC,id DESC LIMIT 1)"
	}
	statement := `UPDATE assets SET routing_processed = routing_processed OR EXISTS (SELECT 1 FROM routing_plan_items i JOIN routing_plans p ON p.id=i.plan_id WHERE i.asset_id=assets.id AND i.user_id=assets.user_id AND p.user_id=assets.user_id AND COALESCE(json_extract(p.scope_json,'$.review_only'),0)=0),
		routing_last_status=CASE WHEN ` + current + ` THEN ` + latest("status") + ` ELSE routing_last_status END,
		routing_last_prompt_at=CASE WHEN ` + current + ` THEN ` + latest("created_at") + ` ELSE routing_last_prompt_at END,
		routing_last_prompt_id=CASE WHEN ` + current + ` THEN ` + latest("id") + ` ELSE routing_last_prompt_id END
		WHERE user_id=?`
	return tx.Exec(statement, userID).Error
}
func (s *Server) deleteTerminalJobs(userID string, requested []string) (deleted int, err error) {
	err = s.DB.Transaction(func(tx *gorm.DB) error {
		query := func() *gorm.DB {
			q := tx.Model(&JobRun{}).Where("user_id = ? AND status IN ?", userID, []string{"completed", "failed", "cancelled"})
			if requested != nil {
				q = q.Where("id IN ?", requested)
			}
			return q
		}
		var active int64
		if err := query().Where("worker_active = ?", true).Count(&active).Error; err != nil {
			return err
		}
		if active > 0 {
			return errors.New("A finished job still has an active worker; wait for it to stop")
		}
		if requested != nil {
			var count int64
			if err := query().Count(&count).Error; err != nil {
				return err
			}
			if count != int64(len(requested)) {
				return errors.New("Job state changed before deletion; wait for execution to stop")
			}
		}
		if err := preserveJobRoutingState(tx, userID); err != nil {
			return err
		}
		for {
			var ids []string
			if err := query().Order("id ASC").Limit(100).Pluck("id", &ids).Error; err != nil {
				return err
			}
			if len(ids) == 0 {
				return nil
			}
			plans := tx.Model(&RoutingPlan{}).Select("id").Where("user_id = ? AND job_id IN ?", userID, ids)
			if err := tx.Where("user_id = ? AND plan_id IN (?)", userID, plans).Delete(&RoutingPlanItem{}).Error; err != nil {
				return err
			}
			if err := tx.Where("user_id = ? AND job_id IN ?", userID, ids).Delete(&RoutingPlan{}).Error; err != nil {
				return err
			}
			if err := tx.Where("job_run_id IN ? AND asset_id IN (SELECT id FROM assets WHERE user_id = ?)", ids, userID).Delete(&PromptRun{}).Error; err != nil {
				return err
			}
			if err := tx.Where("user_id = ? AND job_run_id IN ?", userID, ids).Delete(&AuditLog{}).Error; err != nil {
				return err
			}
			result := tx.Where("user_id = ? AND id IN ? AND worker_active = ?", userID, ids, false).Delete(&JobRun{})
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected != int64(len(ids)) {
				return errors.New("Job worker became active during deletion")
			}
			deleted += len(ids)
		}
	})
	return deleted, err
}
