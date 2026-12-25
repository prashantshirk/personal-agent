package tracker

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"secondbrain/internal/db"
	"secondbrain/internal/telegram"
)

func newService(t *testing.T, clock *time.Time, base string) *Service {
	t.Helper()
	database, err := db.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	s := New(database, telegram.New("t", base, time.Second), time.FixedZone("IST", 19800), 1, slog.New(slog.NewTextHandler(io.Discard, nil)))
	s.now = func() time.Time { return *clock }
	return s
}

func TestParseSpent(t *testing.T) {
	for text, want := range map[string]struct {
		paise          int64
		category, note string
	}{
		"spent 250 on lunch":      {25000, "food", "lunch"},
		"₹1,250.50 groceries":     {125050, "groceries", "groceries"},
		"paid rs 90 for auto":     {9000, "transport", "auto"},
		"Spent 2k on shoes":       {200000, "shopping", "shoes"},
		"spent 1.5k on gift wrap": {150000, "other", "gift wrap"},
		"spent 0.1 on x":          {10, "other", "x"},
		"rs. 40 tea":              {4000, "food", "tea"},
		"spent 2 lakh on car":     {20000000, "other", "car"},
		"spent 5 k on shoes":      {500000, "shopping", "shoes"},
		"spent 1.5 crore on land": {1500000000, "other", "land"},
	} {
		paise, category, note, ok := ParseSpent(text)
		if !ok || paise != want.paise || category != want.category || note != want.note {
			t.Errorf("ParseSpent(%q) = %d %q %q %v, want %+v", text, paise, category, note, ok, want)
		}
	}
	for _, text := range []string{"spent the day at home", "2 meetings tomorrow", "250 lunch", "spent 2 hours on report", "paid 2 invoices today", "spent 0 on lunch", "rsync 5 files", "pay 1200 for electricity by Friday", "pay 200 to Ram", "Rs 500 pending from Ravi", "spent 250 on lunch and remind me to call mom at 6pm", "spent 250 on lunch yesterday", "spent 20 dollars on game", "spent 250 on lunch and 90 on auto"} {
		if paise, _, _, ok := ParseSpent(text); ok {
			t.Errorf("ParseSpent(%q) matched as %d paise", text, paise)
		}
	}
	if paise, category, _, ok := ParseAmount("250 lunch"); !ok || paise != 25000 || category != "food" {
		t.Errorf("ParseAmount = %d %q %v", paise, category, ok)
	}
}

func TestExpenseSummaryAndCSV(t *testing.T) {
	ctx := context.Background()
	clock := time.Date(2026, 11, 30, 19, 0, 0, 0, time.UTC)
	s := newService(t, &clock, "http://127.0.0.1:1")
	for i := 0; i < 3; i++ {
		if _, err := s.AddExpense(ctx, 10, "food", "=1+1 <b>", 0); err != nil {
			t.Fatal(err)
		}
	}
	id, _ := s.AddExpense(ctx, 12345678, "travel", "flight", 0)
	body, err := s.ExpenseSummary(ctx, "2026-12")
	if err != nil || !strings.Contains(body, "₹1,23,457.08") || !strings.Contains(body, "4 logged") || strings.Contains(body, "=1+1 <b>") {
		t.Fatalf("summary = %q, err = %v", body, err)
	}
	if err := s.DeleteExpense(ctx, id); err != nil {
		t.Fatal(err)
	}
	if body, _ = s.ExpenseSummary(ctx, "month"); !strings.Contains(body, "₹0.30") {
		t.Fatalf("paise total lost precision: %q", body)
	}
	if body, err = s.ExpenseSummary(ctx, "2026-11"); err != nil || !strings.Contains(body, "Nothing logged") {
		t.Fatalf("local midnight put the expense in the wrong month: %q %v", body, err)
	}
	path := filepath.Join(t.TempDir(), "out.csv")
	if err := s.ExportCSV(ctx, path, "week"); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	if !strings.Contains(string(data), "0.10,food,'=1+1") {
		t.Fatalf("CSV formula was not neutralised: %s", data)
	}
}

func TestListTickAndClear(t *testing.T) {
	ctx := context.Background()
	clock := time.Now()
	s := newService(t, &clock, "http://127.0.0.1:1")
	if err := s.AddItems(ctx, "My Shopping List", []string{"milk", "Milk", "eggs", " "}, 0); err != nil {
		t.Fatal(err)
	}
	if list, err := s.ToggleItem(ctx, 1); err != nil || list != "shopping" {
		t.Fatalf("toggle = %q %v", list, err)
	}
	body, keyboard, err := s.ListView(ctx, "shopping")
	if err != nil || !strings.Contains(body, "1 of 2 left") || keyboard.InlineKeyboard[0][0].Text != "⬜ eggs" {
		t.Fatalf("view = %q %+v %v", body, keyboard, err)
	}
	if _, err := s.ToggleItem(ctx, 2); err != nil {
		t.Fatal(err)
	}
	if list, err := s.ClearDone(ctx, 2); err != nil || list != "shopping" {
		t.Fatalf("clear = %q %v", list, err)
	}
	if body, _, err = s.ListView(ctx, "shopping"); err != nil || !strings.Contains(body, "empty") {
		t.Fatalf("empty list = %q %v", body, err)
	}
	if _, _, err = s.Lists(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestHabitStreakAcrossSkipAndMidnight(t *testing.T) {
	ctx := context.Background()
	clock := time.Date(2026, 12, 25, 18, 20, 0, 0, time.UTC)
	s := newService(t, &clock, "http://127.0.0.1:1")
	id, err := s.AddHabit(ctx, "gym <x>", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	for day, status := range map[string]string{"20261222": "done", "20261224": "skip", "20261223": "done", "": "done"} {
		if _, err := s.LogHabit(ctx, id, day, status); err != nil {
			t.Fatal(err)
		}
	}
	clock = clock.Add(20 * time.Minute)
	body, _, err := s.HabitsView(ctx)
	if err != nil || !strings.Contains(body, "3-day streak") || !strings.Contains(body, "⬜⬜✅✅➖✅⬜") {
		t.Fatalf("after local midnight: %q %v", body, err)
	}
	clock = clock.Add(24 * time.Hour)
	if body, _, _ = s.HabitsView(ctx); !strings.Contains(body, "0-day streak") {
		t.Fatalf("missed day must break the streak: %q", body)
	}
}

func TestHabitPromptsOnceAndSkipsMissedDays(t *testing.T) {
	ctx := context.Background()
	sent := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent++
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":1}}`))
	}))
	defer server.Close()
	clock := time.Date(2026, 12, 25, 6, 0, 0, 0, time.UTC)
	s := newService(t, &clock, server.URL)
	if _, err := s.AddHabit(ctx, "gym", "7pm", 0); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		at   time.Time
		want int
	}{
		{time.Date(2026, 12, 25, 13, 29, 0, 0, time.UTC), 0},
		{time.Date(2026, 12, 25, 13, 31, 0, 0, time.UTC), 1},
		{time.Date(2026, 12, 25, 13, 32, 0, 0, time.UTC), 1},
		{time.Date(2026, 12, 29, 3, 0, 0, 0, time.UTC), 1},
		{time.Date(2026, 12, 29, 13, 31, 0, 0, time.UTC), 2},
	} {
		clock = step.at
		if err := s.promptDue(ctx); err != nil || sent != step.want {
			t.Fatalf("at %v sent=%d want=%d err=%v", step.at, sent, step.want, err)
		}
	}
}
