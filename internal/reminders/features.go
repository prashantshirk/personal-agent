package reminders

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"secondbrain/internal/telegram"
)

var ErrNotFound = errors.New("not found")

var trailingDue = regexp.MustCompile(`(?i)^(.*\S)\s+(?:by|due|before)\s+(.+)$`)
var bareNumber = regexp.MustCompile(`^\d+(?:\.\d+)?$`)

const listLimit = 25

type ReminderRow struct {
	ID       int64
	Body     string
	Due      time.Time
	Critical bool
	Repeat   string
}
type TaskRow struct {
	ID   int64
	Body string
	Due  time.Time
}

func FormatDue(due time.Time) string {
	if due.Hour() == 23 && due.Minute() == 59 {
		return due.Format("Mon 2 Jan")
	}
	return due.Format("Mon 2 Jan, 15:04")
}

func (s *Service) parseTaskDue(when string) (time.Time, error) {
	due, clock, err := parseWhen(when, s.now(), s.loc)
	if err != nil {
		return time.Time{}, err
	}
	if !clock {
		due = time.Date(due.Year(), due.Month(), due.Day(), 23, 59, 0, 0, s.loc)
	}
	if !due.After(s.now()) {
		return time.Time{}, fmt.Errorf("%q is in the past", when)
	}
	return due.In(s.loc), nil
}

func (s *Service) AddTaskDue(ctx context.Context, body, when string, origin int64) (int64, time.Time, error) {
	body, when = strings.TrimSpace(body), strings.TrimSpace(when)
	var due time.Time
	var err error
	if when == "" {
		if i := strings.LastIndex(body, "|"); i >= 0 {
			when, body = strings.TrimSpace(body[i+1:]), strings.TrimSpace(body[:i])
		} else if m := trailingDue.FindStringSubmatch(body); m != nil && !bareNumber.MatchString(m[2]) {
			if found, e := s.parseTaskDue(m[2]); e == nil {
				due = found
				body = strings.TrimSpace(m[1])
				if lower := strings.ToLower(body); strings.HasSuffix(lower, " due") {
					body = strings.TrimSpace(body[:len(body)-len(" due")])
				}
			}
		}
	}
	if when != "" {
		if due, err = s.parseTaskDue(when); err != nil {
			return 0, time.Time{}, err
		}
	}
	if body == "" {
		return 0, time.Time{}, fmt.Errorf("task text is required")
	}
	stored := ""
	if !due.IsZero() {
		stored = stamp(due)
	}
	res, err := s.db.ExecContext(ctx, `INSERT INTO tasks(created_at,body,due_at,origin_inbox_id) VALUES(?,?,NULLIF(?,''),NULLIF(?,0))`, stamp(s.now()), body, stored, origin)
	if err != nil {
		return 0, time.Time{}, err
	}
	id, err := res.LastInsertId()
	return id, due, err
}

func (s *Service) Reminders(ctx context.Context) ([]ReminderRow, error) {
	states, err := s.states(ctx, `status IN ('scheduled','fired') ORDER BY status='fired' AND COALESCE(repeat_rule,'')='',due_at LIMIT 200`)
	if err != nil {
		return nil, err
	}
	out := make([]ReminderRow, 0, len(states))
	for _, r := range states {
		out = append(out, ReminderRow{ID: r.id, Body: r.body, Due: r.due.In(s.loc), Critical: r.critical, Repeat: r.rule})
	}
	return out, nil
}

func (s *Service) Tasks(ctx context.Context) ([]TaskRow, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,body,COALESCE(due_at,'') FROM tasks WHERE status='open' ORDER BY due_at IS NULL,due_at,id DESC LIMIT 200`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TaskRow
	for rows.Next() {
		var t TaskRow
		var due string
		if err := rows.Scan(&t.ID, &t.Body, &due); err != nil {
			return nil, err
		}
		if parsed, err := time.Parse(time.RFC3339Nano, due); err == nil {
			t.Due = parsed.In(s.loc)
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *Service) Agenda(ctx context.Context) (string, error) {
	now := s.now().In(s.loc)
	start := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, s.loc)
	end := start.AddDate(0, 0, 1)
	tasks, err := s.Tasks(ctx)
	if err != nil {
		return "", err
	}
	tasks = tasks[:min(len(tasks), listLimit)]
	todays, err := s.states(ctx, `status IN ('scheduled','fired') AND due_at>=? AND due_at<? ORDER BY due_at LIMIT 25`, stamp(start), stamp(end))
	if err != nil {
		return "", err
	}
	line := func(text string) string { return telegram.EscapeHTML(clipRunes(text, 80)) }
	var overdue, today, other, alarms []string
	for _, t := range tasks {
		switch {
		case t.Due.IsZero():
			other = append(other, line(t.Body))
		case t.Due.Before(now):
			overdue = append(overdue, line(t.Body)+" <i>("+FormatDue(t.Due)+")</i>")
		case t.Due.Before(end):
			today = append(today, line(t.Body))
		default:
			other = append(other, line(t.Body)+" <i>("+FormatDue(t.Due)+")</i>")
		}
	}
	for _, r := range todays {
		mark := ""
		if r.critical {
			mark = " 🚨"
		}
		alarms = append(alarms, "<b>"+r.due.In(s.loc).Format("15:04")+"</b> "+line(r.body)+mark)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "☀️ <b>%s</b>\n", now.Format("Monday, 2 January"))
	section := func(title string, items []string, limit int) {
		if len(items) == 0 {
			return
		}
		fmt.Fprintf(&b, "\n%s\n", title)
		for i, item := range items {
			if i == limit {
				fmt.Fprintf(&b, "<i>…and %d more</i>\n", len(items)-limit)
				break
			}
			fmt.Fprintf(&b, "• %s\n", item)
		}
	}
	section("🔴 <b>Overdue</b>", overdue, 8)
	section("🎯 <b>Due today</b>", today, 8)
	section("⏰ <b>Reminders</b>", alarms, 10)
	section("📋 <b>Other tasks</b>", other, 6)
	if len(overdue)+len(today)+len(other)+len(alarms) == 0 {
		b.WriteString("\n✨ Nothing planned. Enjoy your day!\n")
	}
	return strings.TrimSpace(b.String()), nil
}

func (s *Service) ActiveKinds(ctx context.Context, id int64) (reminder, task bool, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM reminders WHERE id=? AND status IN ('scheduled','fired')),EXISTS(SELECT 1 FROM tasks WHERE id=? AND status='open')`, id, id).Scan(&reminder, &task)
	return reminder, task, err
}

func (s *Service) SetExpiry(ctx context.Context, fileID int64, date string) (time.Time, error) {
	parsed, _, err := parseWhen(date, s.now(), s.loc)
	if err != nil {
		return time.Time{}, err
	}
	expiry := time.Date(parsed.Year(), parsed.Month(), parsed.Day(), 9, 0, 0, 0, s.loc)
	now := s.now()
	if !expiry.After(now) {
		return time.Time{}, fmt.Errorf("the expiry date must be in the future")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return time.Time{}, err
	}
	defer tx.Rollback()
	if err := changed(tx.ExecContext(ctx, `UPDATE files SET expires_at=? WHERE id=?`, expiry.Format("2006-01-02"), fileID)); err != nil {
		return time.Time{}, err
	}
	var name string
	if err := tx.QueryRowContext(ctx, `SELECT name FROM files WHERE id=?`, fileID).Scan(&name); err != nil {
		return time.Time{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE reminders SET status='cancelled' WHERE file_id=? AND status IN ('scheduled','fired')`, fileID); err != nil {
		return time.Time{}, err
	}
	created := 0
	for _, days := range []int{30, 7, 1, 0} {
		due := expiry.AddDate(0, 0, -days)
		if !due.After(now) || days == 0 && created > 0 {
			continue
		}
		left := fmt.Sprintf("expires in %d days", days)
		if days == 1 {
			left = "expires tomorrow"
		}
		if days == 0 {
			left = "expires today"
		}
		body := fmt.Sprintf("%s %s (%s)", name, left, expiry.Format("2 Jan 2006"))
		if _, err := tx.ExecContext(ctx, `INSERT INTO reminders(body,due_at,occurrence_at,critical,status,file_id) VALUES(?,?,?,0,'scheduled',?)`, body, stamp(due), stamp(due), fileID); err != nil {
			return time.Time{}, err
		}
		created++
	}
	return expiry, tx.Commit()
}
