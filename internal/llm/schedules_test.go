package llm

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"secondbrain/internal/db"
	"secondbrain/internal/reminders"
)

func TestCronScheduleStartsOnItsOwnWeekday(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	service, err := reminders.New(database, nil, "Asia/Kolkata", 1, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	brain := &Brain{db: database, reminders: service}
	for _, when := range []string{"tomorrow 9am", "in 3 days"} {
		if _, err := brain.createSchedule(ctx, 1, "message", "standup", 0, when, "0 9 * * 1", 0); err != nil {
			t.Fatal(err)
		}
		var next string
		if err := database.QueryRow(`SELECT next_at FROM schedules ORDER BY id DESC LIMIT 1`).Scan(&next); err != nil {
			t.Fatal(err)
		}
		at, err := time.Parse(time.RFC3339Nano, next)
		if local := at.In(service.Location()); err != nil || local.Weekday() != time.Monday || local.Hour() != 9 {
			t.Fatalf("Monday 09:00 cron first ran at %v (err %v)", local, err)
		}
	}
}
