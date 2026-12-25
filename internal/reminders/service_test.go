package reminders

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"secondbrain/internal/db"
	"secondbrain/internal/telegram"
)

type fixture struct {
	*Service
	t     *testing.T
	clock time.Time
	sent  int
	fail  bool
}

func setup(t *testing.T) *fixture {
	f := &fixture{t: t}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if f.fail {
			_, _ = w.Write([]byte(`{"ok":false,"description":"down"}`))
			return
		}
		f.sent++
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":1}}`))
	}))
	t.Cleanup(server.Close)
	database, err := db.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	f.Service, err = New(database, telegram.New("t", server.URL, time.Second), "Asia/Kolkata", 1, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	f.clock = time.Date(2026, 12, 25, 8, 0, 0, 0, f.loc)
	f.now = func() time.Time { return f.clock }
	return f
}

func (f *fixture) add(when, text, repeat string, critical bool) int64 {
	f.t.Helper()
	id, _, err := f.AddReminderFrom(context.Background(), when, text, repeat, critical, 0)
	if err != nil {
		f.t.Fatal(err)
	}
	return id
}

func (f *fixture) at(day, hour, minute, wantSent int) {
	f.t.Helper()
	f.clock = time.Date(2026, 12, day, hour, minute, 0, 0, f.loc)
	f.fireDue(context.Background())
	if f.sent != wantSent {
		f.t.Fatalf("Dec %d %02d:%02d: sent %d messages, want %d", day, hour, minute, f.sent, wantSent)
	}
}

func (f *fixture) due(id int64) string {
	f.t.Helper()
	_, due, err := f.Get(context.Background(), id)
	if err != nil {
		f.t.Fatal(err)
	}
	return due.In(f.loc).Format("Jan 2 15:04")
}

func (f *fixture) token(id int64) string {
	f.t.Helper()
	r, err := f.active(context.Background(), id)
	if err != nil {
		f.t.Fatal(err)
	}
	return r.token()
}

func TestIgnoredDailyFiresNextDay(t *testing.T) {
	f := setup(t)
	f.add("9am", "medicine", "daily", false)
	f.at(25, 9, 0, 1)
	f.at(25, 20, 0, 1)
	f.at(26, 8, 59, 1)
	f.at(26, 9, 0, 2)
	f.at(29, 10, 0, 3)
	f.at(30, 9, 0, 4)
}

func TestLegacyFiredDailyIsRevived(t *testing.T) {
	f := setup(t)
	if _, err := f.db.Exec(`INSERT INTO reminders(body,due_at,repeat_rule,status) VALUES('old','2026-12-01T03:30:00Z','daily','fired')`); err != nil {
		t.Fatal(err)
	}
	f.at(25, 8, 0, 0)
	f.at(25, 9, 0, 1)
}

func TestDoubleDoneKeepsTaskAndNextOccurrence(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	id := f.add("9am", "medicine", "daily", true)
	taskID, _, err := f.AddTaskDue(ctx, "unrelated", "", 0)
	if err != nil || taskID != id {
		t.Fatalf("task id=%d err=%v, want %d", taskID, err, id)
	}
	f.at(25, 9, 0, 1)
	token := f.token(id)
	if err := f.AckReminder(ctx, id, token); err != nil {
		t.Fatal(err)
	}
	for _, stale := range []string{token, ""} {
		if err := f.AckReminder(ctx, id, stale); !errors.Is(err, ErrNotFound) {
			t.Fatalf("second Done with token %q: %v, want ErrNotFound", stale, err)
		}
	}
	if got := f.due(id); got != "Dec 26 09:00" {
		t.Fatalf("next occurrence %s, want Dec 26 09:00", got)
	}
	if _, task, _ := f.ActiveKinds(ctx, id); !task {
		t.Fatal("Done on a reminder closed an unrelated task")
	}
}

func TestSnoozeTwiceKeepsDailyTime(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	id := f.add("9am", "medicine", "daily", false)
	f.at(25, 9, 0, 1)
	token := f.token(id)
	for _, d := range []time.Duration{10 * time.Minute, time.Hour} {
		if _, err := f.SnoozeReminder(ctx, id, token, d); err != nil {
			t.Fatal(err)
		}
	}
	f.at(25, 9, 30, 1)
	f.at(25, 10, 0, 2)
	if err := f.AckReminder(ctx, id, token); err != nil {
		t.Fatal(err)
	}
	if got := f.due(id); got != "Dec 26 09:00" {
		t.Fatalf("after snooze and Done next is %s, want Dec 26 09:00", got)
	}
}

func TestCriticalKeepsAlertingPastTwelve(t *testing.T) {
	f := setup(t)
	id := f.add("9am", "wake me", "", false)
	start := time.Date(2026, 12, 25, 9, 0, 0, 0, f.loc)
	for minute := 0; minute <= 180; minute += 5 {
		f.clock = start.Add(time.Duration(minute) * time.Minute)
		f.fireDue(context.Background())
	}
	if f.sent != 20 {
		t.Fatalf("sent %d critical alerts in 3 hours, want 20", f.sent)
	}
	if err := f.AckReminder(context.Background(), id, f.token(id)); err != nil {
		t.Fatal(err)
	}
	f.at(25, 20, 0, 20)
}

func TestTelegramFailureBacksOff(t *testing.T) {
	f := setup(t)
	id := f.add("9am", "call", "", false)
	f.fail = true
	f.at(25, 9, 0, 0)
	f.fail = false
	f.clock = f.clock.Add(20 * time.Second)
	f.fireDue(context.Background())
	if f.sent != 0 {
		t.Fatal("reminder retried before its back-off")
	}
	f.at(25, 9, 1, 1)
	if f.token(id) == "" {
		t.Fatal("reminder lost after failure")
	}
}

func TestMonthlyKeepsThirtyFirst(t *testing.T) {
	loc, _ := time.LoadLocation("Asia/Kolkata")
	current := time.Date(2026, 1, 31, 9, 0, 0, 0, loc)
	for _, want := range []string{"Feb 28", "Mar 31", "Apr 30", "May 31"} {
		next, err := NextAfter(current, "monthly", 31, current, loc)
		if err != nil || next.Format("Jan 2") != want {
			t.Fatalf("got %s err=%v, want %s", next.Format("Jan 2"), err, want)
		}
		current = next
	}
}

func TestImpossibleCronIsRejected(t *testing.T) {
	if ValidateRepeat("0 9 30 2 *") == nil {
		t.Fatal("30 February cron rule was accepted")
	}
	if _, err := NextOccurrence(time.Now(), "0 9 30 2 *", time.UTC); err == nil {
		t.Fatal("30 February cron rule produced an occurrence")
	}
}

func TestParseWhenFormatsAndPast(t *testing.T) {
	loc, _ := time.LoadLocation("Asia/Kolkata")
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, loc)
	for input, want := range map[string]string{
		"2026-12-30T18:00:00+05:30": "2026-12-30 18:00", "2026-12-30 6pm": "2026-12-30 18:00", "2026-12-30": "2026-12-30 09:00",
		"30 dec": "2026-12-30 09:00", "Dec 30th at 6 pm": "2026-12-30 18:00", "next friday": "2027-01-01 09:00", "3 jan 2028 8:15": "2028-01-03 08:15", "2 feb": "2027-02-02 09:00",
	} {
		got, err := ParseWhen(input, now, loc)
		if err != nil || got.In(loc).Format("2006-01-02 15:04") != want {
			t.Errorf("ParseWhen(%q)=%s err=%v, want %s", input, got.In(loc).Format("2006-01-02 15:04"), err, want)
		}
	}
	for _, input := range []string{"today 8am", "2026-12-01", "2020-01-01T00:00:00Z", "31 feb", "banana", "tomorrow friday"} {
		if got, err := ParseWhen(input, now, loc); err == nil {
			t.Errorf("ParseWhen(%q)=%s, want an error", input, got)
		}
	}
}

func TestUrgencyIgnoresPunctuationAndShopping(t *testing.T) {
	for text, want := range map[string]bool{"URGENT: call bank": true, "ring me at 6": true, "buy a ring for mom": false, "critically acclaimed film": false} {
		if IsUrgent(text) != want {
			t.Errorf("IsUrgent(%q)=%v, want %v", text, !want, want)
		}
	}
}

func TestTaskDueDatesAndAgenda(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	for _, tc := range []struct{ input, body, due string }{
		{"file <GST> by Friday", "file <GST>", "Fri 1 Jan"}, {"pay rent | tomorrow 6pm", "pay rent", "Sat 26 Dec, 18:00"},
		{"call mom by today", "call mom", "Fri 25 Dec"}, {"stand by me", "stand by me", ""}, {"walk by 5", "walk by 5", ""},
	} {
		id, due, err := f.AddTaskDue(ctx, tc.input, "", 0)
		if err != nil {
			t.Fatal(err)
		}
		var body, got string
		_ = f.db.QueryRow(`SELECT body FROM tasks WHERE id=?`, id).Scan(&body)
		if !due.IsZero() {
			got = FormatDue(due)
		}
		if body != tc.body || got != tc.due {
			t.Errorf("%q -> body=%q due=%q, want %q %q", tc.input, body, got, tc.body, tc.due)
		}
	}
	tasks, err := f.Tasks(ctx)
	if err != nil || tasks[0].Body != "call mom" || !tasks[4].Due.IsZero() {
		t.Fatalf("tasks not ordered by due date: %+v err=%v", tasks, err)
	}
	agenda, err := f.Agenda(ctx)
	if err != nil || !strings.Contains(agenda, "Due today") || !strings.Contains(agenda, "file &lt;GST&gt;") {
		t.Fatalf("agenda=%q err=%v", agenda, err)
	}
}

func TestExpiryReplacesRemindersAndOffersFile(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	if _, err := f.db.Exec(`INSERT INTO files(id,created_at,name,r2_key) VALUES(8,'2026-01-01','passport.pdf','k')`); err != nil {
		t.Fatal(err)
	}
	for _, date := range []string{"2027-03-14", "2027-01-05"} {
		if _, err := f.SetExpiry(ctx, 8, date); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := f.Reminders(ctx)
	if err != nil || len(rows) != 2 {
		t.Fatalf("reminders=%+v err=%v, want 7-day and 1-day only", rows, err)
	}
	if got := Keyboard(rows[0].ID, strconv.Itoa(1), 8).InlineKeyboard; got[len(got)-1][0].CallbackData != "file:send:8" {
		t.Fatalf("keyboard=%+v lacks a file button", got)
	}
	if _, err := f.SetExpiry(ctx, 99, "2027-03-14"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing file: %v, want ErrNotFound", err)
	}
}
