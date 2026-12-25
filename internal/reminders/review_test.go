package reminders

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestSpokenTimes(t *testing.T) {
	loc, _ := time.LoadLocation("Asia/Kolkata")
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, loc)
	for input, want := range map[string]string{
		"8 in the evening": "12-25 20:00", "3 in the afternoon": "12-25 15:00", "9 at night": "12-25 21:00", "8 in the morning": "12-26 08:00",
		"12 at night": "12-26 00:00", "12 in the afternoon": "12-25 12:00", "8pm in the evening": "12-25 20:00", "20:30 in the evening": "12-25 20:30",
		"9 on jan 5": "01-05 09:00", "at 9 jan 5": "01-05 09:00", "10:30 jan 5": "01-05 10:30", "9 jan 5pm": "01-09 17:00", "9 jan 5:30": "01-09 05:30", "9th jan 5": "01-09 05:00", "30 dec 5": "12-30 05:00",
		"tonight at 9pm": "12-25 21:00", "9pm tonight": "12-25 21:00", "tonight at 9": "12-25 21:00", "tonight": "12-25 20:00", "1am tonight": "12-26 01:00",
		"tomorrow night": "12-26 20:00", "tomorrow morning": "12-26 09:00", "tomorrow evening": "12-26 18:00", "tomorrow afternoon": "12-26 15:00", "tomorrow at 8 in the evening": "12-26 20:00",
		"noon": "12-25 12:00", "tomorrow noon": "12-26 12:00", "midnight": "12-26 00:00", "tonight at midnight": "12-26 00:00",
		"in an hour": "12-25 11:00", "in half an hour": "12-25 10:30", "9.30pm": "12-25 21:30", "9.30 pm": "12-25 21:30", "every morning at 8": "12-26 08:00",
	} {
		got, err := ParseWhen(input, now, loc)
		if err != nil || got.In(loc).Format("01-02 15:04") != want {
			t.Errorf("ParseWhen(%q)=%s err=%v, want %s", input, got.In(loc).Format("01-02 15:04"), err, want)
		}
	}
}

func TestSpokenTaskDue(t *testing.T) {
	f := setup(t)
	for input, want := range map[string]string{
		"call mom by tonight": "25 20:00", "send file by 9.30pm": "25 21:30", "pay by tomorrow evening": "26 18:00", "lunch before noon": "25 12:00", "budget by 10.50": "",
	} {
		_, due, err := f.AddTaskDue(context.Background(), input, "", 0)
		got := ""
		if !due.IsZero() {
			got = due.Format("2 15:04")
		}
		if err != nil || got != want {
			t.Errorf("%q due %q err=%v, want %q", input, got, err, want)
		}
	}
}

func TestFiredOneOffsSortLastAndCountsExceedTwentyFive(t *testing.T) {
	f := setup(t)
	f.add("9am", "ignored", "", false)
	f.at(25, 9, 0, 1)
	for range 30 {
		f.add("tomorrow", "upcoming", "", false)
		if _, err := f.AddTask(context.Background(), "task"); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := f.Reminders(context.Background())
	if err != nil || len(rows) != 31 || rows[30].Body != "ignored" {
		t.Fatalf("got %d reminders err=%v, want 31 with the ignored one last", len(rows), err)
	}
	if tasks, err := f.Tasks(context.Background()); err != nil || len(tasks) != 30 {
		t.Fatalf("got %d tasks err=%v, want 30", len(tasks), err)
	}
}

func TestFirstOccurrenceFollowsRule(t *testing.T) {
	loc, _ := time.LoadLocation("Asia/Kolkata")
	due := time.Date(2026, 12, 25, 9, 0, 0, 0, loc)
	for rule, want := range map[string]string{"": "Dec 25 09:00", "daily": "Dec 25 09:00", "0 9 * * *": "Dec 25 09:00", "0 9 * * 1": "Dec 28 09:00", "30 18 * * *": "Dec 25 18:30"} {
		got, err := FirstOccurrence(due, rule, loc)
		if err != nil || got.Format("Jan 2 15:04") != want {
			t.Errorf("FirstOccurrence(%q)=%s err=%v, want %s", rule, got.Format("Jan 2 15:04"), err, want)
		}
	}
	f := setup(t)
	if id := f.add("9am", "standup", "0 9 * * 1", false); f.due(id) != "Dec 28 09:00" {
		t.Fatalf("Monday rule first fires %s, want Dec 28 09:00", f.due(id))
	}
}

func TestLegacyMonthlyAnchorIsSaved(t *testing.T) {
	for _, done := range []bool{true, false} {
		f := setup(t)
		f.clock = time.Date(2027, 1, 31, 9, 0, 0, 0, f.loc)
		if _, err := f.db.Exec(`INSERT INTO reminders(id,body,due_at,repeat_rule,status) VALUES(1,'rent','2027-01-31T03:30:00Z','monthly','scheduled')`); err != nil {
			t.Fatal(err)
		}
		f.fireDue(context.Background())
		if done {
			if err := f.Done(context.Background(), 1); err != nil {
				t.Fatal(err)
			}
		} else {
			f.clock = time.Date(2027, 2, 28, 9, 0, 0, 0, f.loc)
			f.fireDue(context.Background())
		}
		var anchor int
		if err := f.db.QueryRow(`SELECT COALESCE(anchor_day,0) FROM reminders`).Scan(&anchor); err != nil || anchor != 31 {
			t.Fatalf("done=%v anchor_day=%d err=%v, want 31", done, anchor, err)
		}
	}
}

func TestUrgencyNegationAndAlarmPhrases(t *testing.T) {
	for text, want := range map[string]bool{
		"not urgent: pay bill": false, "this isn't urgent": false, "no rush, call mom": false, "buy an alarm clock": false,
		"set an alarm for 6": true, "alarm me at 6": true, "wake me up": true, "urgent, pay bill": true,
	} {
		if IsUrgent(text) != want {
			t.Errorf("IsUrgent(%q)=%v, want %v", text, !want, want)
		}
	}
}

func TestReminderPanicBacksOffAndRecovers(t *testing.T) {
	f := setup(t)
	f.add("9am", "call", "", false)
	api := f.api
	f.api = nil
	f.at(25, 9, 0, 0)
	f.api = api
	f.at(25, 9, 1, 1)
}

func TestDoneNeverTouchesTasks(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	id := f.add("9am", "once", "", false)
	if _, err := f.AddTask(ctx, "unrelated"); err != nil {
		t.Fatal(err)
	}
	if err := f.Done(ctx, id); err != nil {
		t.Fatal(err)
	}
	if err := f.Done(ctx, id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second Done: %v, want ErrNotFound", err)
	}
	if _, task, _ := f.ActiveKinds(ctx, id); !task {
		t.Fatal("Done closed an unrelated task")
	}
}
