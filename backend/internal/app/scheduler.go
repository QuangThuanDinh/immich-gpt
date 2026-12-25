package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
)

func CalculateNextRun(dailyTime, timezone string, after time.Time) (time.Time, error) {
	parts := strings.Split(dailyTime, ":")
	if len(parts) != 2 || len(parts[0]) != 2 || len(parts[1]) != 2 {
		return time.Time{}, errors.New("daily_time must use HH:MM")
	}
	hour, err := strconv.Atoi(parts[0])
	if err != nil || hour < 0 || hour > 23 {
		return time.Time{}, errors.New("invalid schedule hour")
	}
	minute, err := strconv.Atoi(parts[1])
	if err != nil || minute < 0 || minute > 59 {
		return time.Time{}, errors.New("invalid schedule minute")
	}
	location, err := time.LoadLocation(timezone)
	if err != nil {
		return time.Time{}, errors.New("Unknown timezone")
	}
	local := after.In(location)
	next := time.Date(local.Year(), local.Month(), local.Day(), hour, minute, 0, 0, location)
	if !next.After(local) {
		next = time.Date(local.Year(), local.Month(), local.Day()+1, hour, minute, 0, 0, location)
	}
	return next.UTC(), nil
}
func (s *Server) RegisterScheduleRoutes() {
	s.Handle("GET /api/workflow-schedules", func(w http.ResponseWriter, r *http.Request) {
		var schedules []WorkflowSchedule
		if err := s.DB.Where("user_id = ?", s.User(r).ID).Order("daily_time ASC,id ASC").Find(&schedules).Error; err != nil {
			fail(w, 500, "Could not list schedules")
			return
		}
		if schedules == nil {
			schedules = []WorkflowSchedule{}
		}
		writeJSON(w, 200, schedules)
	})
	s.Handle("POST /api/workflow-schedules", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			DailyTime string `json:"daily_time"`
			Timezone  string `json:"timezone"`
		}
		if err := decodeBody(r, &body); err != nil {
			fail(w, 422, err.Error())
			return
		}
		if !strings.HasSuffix(body.DailyTime, ":00") {
			fail(w, 422, "daily_time must use an exact hour (HH:00)")
			return
		}
		if body.Timezone == "" {
			body.Timezone = "UTC"
		}
		next, err := CalculateNextRun(body.DailyTime, body.Timezone, time.Now().UTC())
		if err != nil {
			fail(w, 400, err.Error())
			return
		}
		schedule := WorkflowSchedule{ID: newID(), UserID: s.User(r).ID, DailyTime: body.DailyTime, Timezone: body.Timezone, Enabled: true, NextRunAt: &next}
		if err := s.DB.Create(&schedule).Error; err != nil {
			fail(w, 409, "A recurring workflow already exists at this time")
			return
		}
		writeJSON(w, 201, schedule)
	})
	s.Handle("PATCH /api/workflow-schedules/{schedule_id}", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Enabled *bool `json:"enabled"`
		}
		if err := decodeBody(r, &body); err != nil {
			fail(w, 422, err.Error())
			return
		}
		if body.Enabled == nil {
			fail(w, 422, "enabled is required")
			return
		}
		var schedule WorkflowSchedule
		if err := s.DB.Where("id = ? AND user_id = ?", r.PathValue("schedule_id"), s.User(r).ID).First(&schedule).Error; err != nil {
			fail(w, 404, "Workflow schedule not found")
			return
		}
		schedule.Enabled = *body.Enabled
		schedule.NextRunAt = nil
		if schedule.Enabled {
			next, err := CalculateNextRun(schedule.DailyTime, schedule.Timezone, time.Now().UTC())
			if err != nil {
				fail(w, 400, err.Error())
				return
			}
			schedule.NextRunAt = &next
		}
		if err := s.DB.Save(&schedule).Error; err != nil {
			fail(w, 500, "Could not update schedule")
			return
		}
		writeJSON(w, 200, schedule)
	})
	s.Handle("DELETE /api/workflow-schedules/{schedule_id}", func(w http.ResponseWriter, r *http.Request) {
		result := s.DB.Where("id = ? AND user_id = ?", r.PathValue("schedule_id"), s.User(r).ID).Delete(&WorkflowSchedule{})
		if result.Error != nil {
			fail(w, 500, "Could not delete schedule")
			return
		}
		if result.RowsAffected == 0 {
			fail(w, 404, "Workflow schedule not found")
			return
		}
		writeJSON(w, 200, map[string]bool{"deleted": true})
	})
}
func (s *Server) EnqueueDueSchedules(ctx context.Context, now time.Time) (int, error) {
	count := 0
	last := ""
	for {
		if err := ctx.Err(); err != nil {
			return count, err
		}
		var schedules []WorkflowSchedule
		if err := s.DB.Model(&WorkflowSchedule{}).Joins("JOIN users ON users.id = workflow_schedules.user_id").Where("users.is_active = ? AND workflow_schedules.enabled = ? AND workflow_schedules.next_run_at <= ? AND workflow_schedules.id > ?", true, true, now, last).Order("workflow_schedules.id ASC").Limit(100).Find(&schedules).Error; err != nil {
			return count, err
		}
		for _, schedule := range schedules {
			last = schedule.ID
			next, err := CalculateNextRun(schedule.DailyTime, schedule.Timezone, now)
			if err != nil {
				return count, err
			}
			result := s.DB.Model(&WorkflowSchedule{}).Where("id = ? AND enabled = ? AND next_run_at = ?", schedule.ID, true, schedule.NextRunAt).Updates(map[string]any{"last_run_at": now, "next_run_at": next, "updated_at": now})
			if result.Error != nil {
				return count, result.Error
			}
			if result.RowsAffected == 0 {
				continue
			}
			recurring, err := s.createBackgroundJob("recurring_workflow", schedule.UserID, map[string]any{"schedule_id": schedule.ID, "daily_time": schedule.DailyTime, "timezone": schedule.Timezone, "scheduled_for": schedule.NextRunAt})
			if err != nil {
				return count, err
			}
			id, err := s.StartSync(schedule.UserID, SyncRequest{Scope: "all", QuickSync: true, RunRoutingAfter: true, Recurring: true, AutoApprove: true, ScheduleID: &schedule.ID})
			if err != nil {
				s.failBackgroundJob(recurring.ID, fmt.Errorf("Could not start Asset Sync: %w", err))
				return count, err
			}
			if err := s.jobProgress(recurring.ID, map[string]any{"status": "completed", "started_at": now, "completed_at": now, "progress_percent": 100, "current_step": "Recurring run at " + schedule.DailyTime + " (" + schedule.Timezone + ")", "message": "Started Asset Sync job " + id, "params_json": string(jsonBytes(map[string]any{"schedule_id": schedule.ID, "daily_time": schedule.DailyTime, "timezone": schedule.Timezone, "asset_sync_job_id": id}))}, "Starting recurring Quick Sync + Route"); err != nil {
				return count, err
			}
			count++
		}
		if len(schedules) < 100 {
			return count, nil
		}
	}
}

// StartScheduler blocks; the main process owns the goroutine and cancellation.
func (s *Server) StartScheduler(ctx context.Context) {
	ticker := time.NewTicker(10 * time.Minute)
	defer ticker.Stop()
	for {
		if _, err := s.EnqueueDueSchedules(ctx, time.Now().UTC()); err != nil && ctx.Err() == nil {
			slog.Error("recurring workflow scheduler tick failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-s.Jobs.Done():
			return
		case <-ticker.C:
		}
	}
}
