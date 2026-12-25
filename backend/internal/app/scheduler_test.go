package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestSchedulerTimezoneAndStrictNextBoundary(t *testing.T) {
	after := time.Date(2026, 10, 14, 3, 0, 0, 0, time.UTC)
	next, err := CalculateNextRun("09:00", "Asia/Bangkok", after)
	if err != nil || !next.Equal(time.Date(2026, 10, 15, 2, 0, 0, 0, time.UTC)) {
		t.Fatal(next, err)
	}
	next, err = CalculateNextRun("06:00", "UTC", time.Date(2026, 10, 14, 6, 0, 0, 0, time.UTC))
	if err != nil || !next.Equal(time.Date(2026, 10, 15, 6, 0, 0, 0, time.UTC)) {
		t.Fatal(next, err)
	}
	for _, test := range []struct{ daily, zone string }{{"24:00", "UTC"}, {"6:00", "UTC"}, {"06:90", "UTC"}, {"09:00", "No/SuchZone"}} {
		if _, err := CalculateNextRun(test.daily, test.zone, after); err == nil {
			t.Fatal("invalid schedule accepted", test)
		}
	}
}
func TestSchedulerClaimsDueOnceSkipsDisabledAndTerminates(t *testing.T) {
	s := workerTestServer(t)
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, map[string]any{"items": []any{}}) }))
	defer remote.Close()
	s.Config.ImmichURL = remote.URL
	s.Config.ImmichAPIKey = "key"
	users := []User{{ID: "u", Username: "user", IsActive: true, Role: "user"}, {ID: "disabled", Username: "disabled", IsActive: true, Role: "user"}}
	if err := s.DB.Create(&users).Error; err != nil {
		t.Fatal(err)
	}
	if err := s.DB.Model(&User{}).Where("id = ?", "disabled").Update("is_active", false).Error; err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 10, 14, 6, 0, 0, 0, time.UTC)
	schedules := []WorkflowSchedule{{ID: "due", UserID: "u", DailyTime: "06:00", Timezone: "UTC", Enabled: true, NextRunAt: &now}, {ID: "disabled", UserID: "disabled", DailyTime: "06:00", Timezone: "UTC", Enabled: true, NextRunAt: &now}}
	if err := s.DB.Create(&schedules).Error; err != nil {
		t.Fatal(err)
	}
	if err := s.Jobs.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		count, err := s.EnqueueDueSchedules(context.Background(), now)
		if err != nil || count != 1-i {
			t.Fatal(count, err)
		}
	}
	var recurring JobRun
	if err := s.DB.Where("job_type = ?", "recurring_workflow").First(&recurring).Error; err != nil {
		t.Fatal(err)
	}
	if recurring.Status != "completed" || pointerString(recurring.CurrentStep) != "Recurring run at 06:00 (UTC)" {
		t.Fatal(recurring)
	}
	if err := s.DB.First(&schedules[0], "id = ?", "due").Error; err != nil {
		t.Fatal(err)
	}
	if !schedules[0].NextRunAt.Equal(now.Add(24 * time.Hour)) {
		t.Fatal("next occurrence not advanced")
	}
	for i := 0; i < 5; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { s.StartScheduler(ctx); close(done) }()
		cancel()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("scheduler failed to terminate")
		}
	}
}
