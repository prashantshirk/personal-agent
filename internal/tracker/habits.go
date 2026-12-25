package tracker

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"secondbrain/internal/reminders"
	"secondbrain/internal/telegram"
)

const buttonDay = "20060102"

func (s *Service) nextPrompt(clock string, after time.Time) (time.Time, error) {
	at, err := time.Parse("15:04", clock)
	if err != nil {
		return time.Time{}, err
	}
	local := after.In(s.loc)
	next := time.Date(local.Year(), local.Month(), local.Day(), at.Hour(), at.Minute(), 0, 0, s.loc)
	if !next.After(local) {
		next = time.Date(local.Year(), local.Month(), local.Day()+1, at.Hour(), at.Minute(), 0, 0, s.loc)
	}
	return next, nil
}

func (s *Service) AddHabit(ctx context.Context, name, remindAt string, origin int64) (int64, error) {
	if name = clip(name, 80); name == "" {
		return 0, fmt.Errorf("habit name is required")
	}
	clock := ""
	var nextAt any
	now := s.now()
	if remindAt = strings.TrimSpace(remindAt); remindAt != "" {
		when, err := reminders.ParseWhen(remindAt, now, s.loc)
		if err != nil {
			return 0, err
		}
		clock = when.In(s.loc).Format("15:04")
		next, err := s.nextPrompt(clock, now)
		if err != nil {
			return 0, err
		}
		nextAt = next.UTC().Format(time.RFC3339)
	}
	res, err := s.db.ExecContext(ctx, `INSERT INTO habits(name,remind_at,next_at,created_at,origin_inbox_id) VALUES(?,?,?,?,NULLIF(?,0))`, name, clock, nextAt, now.UTC().Format(time.RFC3339), origin)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (s *Service) RemoveHabit(ctx context.Context, id int64) error {
	return s.changeOne(ctx, `UPDATE habits SET active=0 WHERE id=? AND active=1`, id)
}

func (s *Service) habitDays(ctx context.Context, id int64) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT day,status FROM habit_log WHERE habit_id=?`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	days := map[string]string{}
	for rows.Next() {
		var day, status string
		if err := rows.Scan(&day, &status); err != nil {
			return nil, err
		}
		days[day] = status
	}
	return days, rows.Err()
}

func streak(days map[string]string, today time.Time) int {
	count := 0
	for back := 0; ; back++ {
		switch days[today.AddDate(0, 0, -back).Format(dayFormat)] {
		case "done":
			count++
		case "skip":
		default:
			if back > 0 {
				return count
			}
		}
	}
}

func (s *Service) LogHabit(ctx context.Context, id int64, day, status string) (string, error) {
	if status != "done" && status != "skip" {
		return "", fmt.Errorf("habit status must be done or skip")
	}
	today := s.today()
	date := today
	if day != "" {
		var err error
		if date, err = time.ParseInLocation(buttonDay, day, s.loc); err != nil || date.After(today) {
			return "", fmt.Errorf("invalid habit day")
		}
	}
	var name string
	err := s.db.QueryRowContext(ctx, `SELECT name FROM habits WHERE id=? AND active=1`, id).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", err
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO habit_log(habit_id,day,status) VALUES(?,?,?) ON CONFLICT(habit_id,day) DO UPDATE SET status=excluded.status`, id, date.Format(dayFormat), status); err != nil {
		return "", err
	}
	days, err := s.habitDays(ctx, id)
	if err != nil {
		return "", err
	}
	mark := "✅"
	if status == "skip" {
		mark = "➖"
	}
	return fmt.Sprintf("%s <b>%s</b> · 🔥 %d-day streak", mark, telegram.EscapeHTML(name), streak(days, today)), nil
}

func (s *Service) HabitsView(ctx context.Context) (string, telegram.InlineKeyboardMarkup, error) {
	keyboard := telegram.InlineKeyboardMarkup{}
	rows, err := s.db.QueryContext(ctx, `SELECT id,name,remind_at FROM habits WHERE active=1 ORDER BY id LIMIT 20`)
	if err != nil {
		return "", keyboard, err
	}
	defer rows.Close()
	type habit struct {
		id          int64
		name, clock string
	}
	var habits []habit
	for rows.Next() {
		var h habit
		if err := rows.Scan(&h.id, &h.name, &h.clock); err != nil {
			return "", keyboard, err
		}
		habits = append(habits, h)
	}
	if err := rows.Err(); err != nil {
		return "", keyboard, err
	}
	rows.Close()
	today := s.today()
	var b strings.Builder
	b.WriteString("🔥 <b>Habits</b>\n")
	if len(habits) == 0 {
		b.WriteString("\nNone yet. Try <code>/habit gym daily 7pm</code>.")
	}
	for _, h := range habits {
		days, err := s.habitDays(ctx, h.id)
		if err != nil {
			return "", keyboard, err
		}
		fmt.Fprintf(&b, "\n<b>%s</b> · %d-day streak", telegram.EscapeHTML(clip(h.name, 40)), streak(days, today))
		if h.clock != "" {
			b.WriteString(" · ⏰ " + h.clock)
		}
		b.WriteByte('\n')
		for back := 6; back >= 0; back-- {
			switch days[today.AddDate(0, 0, -back).Format(dayFormat)] {
			case "done":
				b.WriteString("✅")
			case "skip":
				b.WriteString("➖")
			default:
				b.WriteString("⬜")
			}
		}
		b.WriteByte('\n')
		day := today.Format(buttonDay)
		keyboard.InlineKeyboard = append(keyboard.InlineKeyboard, []telegram.InlineKeyboardButton{
			{Text: "✅ " + clip(h.name, 18), CallbackData: fmt.Sprintf("habit:done:%d:%s", h.id, day)},
			{Text: "➖ Skip", CallbackData: fmt.Sprintf("habit:skip:%d:%s", h.id, day)},
			{Text: "🗑", CallbackData: fmt.Sprintf("habit:remove:%d", h.id)},
		})
	}
	keyboard.InlineKeyboard = append(keyboard.InlineKeyboard, menuRow())
	return b.String(), keyboard, nil
}

func (s *Service) Run(ctx context.Context) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		s.tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *Service) tick(ctx context.Context) {
	defer func() {
		if r := recover(); r != nil {
			s.log.Error("habit prompt panicked", "panic", r)
		}
	}()
	if err := s.promptDue(ctx); err != nil && ctx.Err() == nil {
		s.log.Error("habit prompt failed", "error", err)
	}
}

func (s *Service) promptDue(ctx context.Context) error {
	now := s.now()
	today := s.today()
	rows, err := s.db.QueryContext(ctx, `SELECT id,name,remind_at,next_at,EXISTS(SELECT 1 FROM habit_log WHERE habit_id=habits.id AND day=?) FROM habits WHERE active=1 AND remind_at<>'' AND next_at<=? ORDER BY next_at LIMIT 20`, today.Format(dayFormat), now.UTC().Format(time.RFC3339))
	if err != nil {
		return err
	}
	defer rows.Close()
	type prompt struct {
		id                int64
		name, clock, next string
		logged            bool
	}
	var due []prompt
	for rows.Next() {
		var p prompt
		if err := rows.Scan(&p.id, &p.name, &p.clock, &p.next, &p.logged); err != nil {
			return err
		}
		due = append(due, p)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	var failures []error
	for _, p := range due {
		planned, _ := time.Parse(time.RFC3339, p.next)
		if !p.logged && !planned.Before(today) {
			day := today.Format(buttonDay)
			keyboard := telegram.InlineKeyboardMarkup{InlineKeyboard: [][]telegram.InlineKeyboardButton{
				{{Text: "✅ Done", CallbackData: fmt.Sprintf("habit:done:%d:%s", p.id, day)}, {Text: "➖ Skip", CallbackData: fmt.Sprintf("habit:skip:%d:%s", p.id, day)}},
				menuRow(),
			}}
			if _, err := s.api.SendHTML(ctx, s.chatID, fmt.Sprintf("🔥 Time for <b>%s</b>", telegram.EscapeHTML(p.name)), &keyboard); err != nil {
				failures = append(failures, err)
				continue
			}
		}
		next, err := s.nextPrompt(p.clock, now)
		if err == nil {
			_, err = s.db.ExecContext(ctx, `UPDATE habits SET next_at=? WHERE id=?`, next.UTC().Format(time.RFC3339), p.id)
		}
		if err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}
