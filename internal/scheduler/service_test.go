package scheduler

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"secondbrain/internal/db"
	"secondbrain/internal/files"
	"secondbrain/internal/reminders"
	"secondbrain/internal/telegram"
)

func setup(t *testing.T) (*Service, *time.Time, *bool, *[]string) {
	fail, sent := false, []string{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if fail && strings.Contains(string(body), "drink water\"") {
			_, _ = w.Write([]byte(`{"ok":false,"description":"down"}`))
			return
		}
		sent = append(sent, string(body))
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":1}}`))
	}))
	t.Cleanup(server.Close)
	database, err := db.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	api := telegram.New("t", server.URL, time.Second)
	reminderService, err := reminders.New(database, api, "Asia/Kolkata", 1, logger)
	if err != nil {
		t.Fatal(err)
	}
	s := New(database, api, nil, nil, reminderService.Location(), t.TempDir(), logger)
	s.SetReminders(reminderService)
	clock := time.Date(2026, 12, 25, 6, 0, 0, 0, s.loc)
	s.now = func() time.Time { return clock }
	return s, &clock, &fail, &sent
}

func TestRecurringFailureRetriesNotifiesAndKeepsTime(t *testing.T) {
	s, clock, fail, sent := setup(t)
	ctx := context.Background()
	if _, err := s.replace(ctx, 1, "message", "7am", "daily", "drink water"); err != nil {
		t.Fatal(err)
	}
	*fail = true
	for _, minute := range []int{0, 5, 10} {
		*clock = time.Date(2026, 12, 25, 7, minute, 0, 0, s.loc)
		s.fireDue(ctx)
	}
	if len(*sent) != 1 || !strings.Contains((*sent)[0], "failed after 3 tries") {
		t.Fatalf("messages=%q, want one failure notice", *sent)
	}
	rows, err := s.Rows(ctx, 1)
	if err != nil || len(rows) != 1 || rows[0].Next.Format("Jan 2 15:04") != "Dec 26 07:00" {
		t.Fatalf("rows=%+v err=%v, want next run Dec 26 07:00", rows, err)
	}
	var lastError string
	if err := s.db.QueryRow(`SELECT COALESCE(last_error,'') FROM schedules`).Scan(&lastError); err != nil || lastError == "" {
		t.Fatalf("last_error=%q err=%v, want it kept", lastError, err)
	}
}

func TestCancelWhileRunningSticks(t *testing.T) {
	s, _, _, _ := setup(t)
	ctx := context.Background()
	if _, err := s.replace(ctx, 1, "message", "7am", "daily", "x"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE schedules SET status='running'`); err != nil {
		t.Fatal(err)
	}
	if err := s.Cancel(ctx, 1, 1); err != nil {
		t.Fatal(err)
	}
	s.settle(ctx, job{id: 1, chatID: 1, kind: "message", rule: "daily", planned: "2026-12-25T01:30:00Z"}, nil)
	if rows, _ := s.Rows(ctx, 1); len(rows) != 0 {
		t.Fatalf("cancelled schedule came back: %+v", rows)
	}
}

func TestBriefReplacesAndSurvivesTopicFailure(t *testing.T) {
	s, clock, _, sent := setup(t)
	ctx := context.Background()
	for _, when := range []string{"6:30", "7:30"} {
		if _, err := s.SetBrief(ctx, 1, when, "AI news"); err != nil {
			t.Fatal(err)
		}
	}
	*clock = time.Date(2026, 12, 25, 7, 30, 0, 0, s.loc)
	s.fireDue(ctx)
	if len(*sent) != 2 || !strings.Contains((*sent)[0], "parse_mode") || !strings.Contains((*sent)[1], "couldn't load") {
		t.Fatalf("messages=%q, want one agenda then a topic notice", *sent)
	}
	rows, _ := s.Rows(ctx, 1)
	if len(rows) != 1 || rows[0].Next.Format("Jan 2 15:04") != "Dec 26 07:30" {
		t.Fatalf("rows=%+v, want a single brief for tomorrow", rows)
	}
	if err := s.StopBrief(ctx, 1); err != nil {
		t.Fatal(err)
	}
}

func TestPanicCountsAsFailedAttempt(t *testing.T) {
	s, clock, _, sent := setup(t)
	s.files = &files.Service{}
	ctx := context.Background()
	if _, err := s.db.Exec(`INSERT INTO schedules(chat_id,kind,prompt,file_id,next_at,created_at) VALUES(1,'send_file','x',1,?,'')`, stamp(*clock)); err != nil {
		t.Fatal(err)
	}
	for range maxAttempts {
		s.fireDue(ctx)
		*clock = clock.Add(retryDelay)
	}
	var status string
	if err := s.db.QueryRow(`SELECT status FROM schedules`).Scan(&status); err != nil || status != "failed" || len(*sent) != 1 {
		t.Fatalf("status=%q messages=%d err=%v, want failed and one notice", status, len(*sent), err)
	}
}

func TestCronScheduleStartsOnRule(t *testing.T) {
	s, _, _, _ := setup(t)
	next, err := s.replace(context.Background(), 1, "message", "9am", "0 9 * * 1", "standup")
	if err != nil || next.Format("Jan 2 15:04") != "Dec 28 09:00" {
		t.Fatalf("first run %s err=%v, want Dec 28 09:00", next, err)
	}
}
