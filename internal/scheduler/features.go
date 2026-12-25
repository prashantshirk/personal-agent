package scheduler

import (
	"context"
	"fmt"
	"strings"
	"time"

	"secondbrain/internal/notes"
	"secondbrain/internal/reminders"
	"secondbrain/internal/telegram"
)

type Row struct {
	ID                  int64
	Kind, Title, Repeat string
	Next                time.Time
}

func (s *Service) SetReminders(service *reminders.Service) { s.reminders = service }

func (s *Service) Rows(ctx context.Context, chatID int64) ([]Row, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,kind,prompt,COALESCE(repeat_rule,''),next_at FROM schedules WHERE chat_id=? AND status IN ('scheduled','running') ORDER BY next_at LIMIT 50`, chatID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Row
	for rows.Next() {
		var row Row
		var next string
		if err := rows.Scan(&row.ID, &row.Kind, &row.Title, &row.Repeat, &next); err != nil {
			return nil, err
		}
		row.Title = title(row.Kind, row.Title)
		if t, err := time.Parse(time.RFC3339Nano, next); err == nil {
			row.Next = t.In(s.loc)
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

func title(kind, prompt string) string {
	prompt = strings.TrimSpace(prompt)
	switch {
	case kind == "agenda" && prompt != "":
		return "Morning brief + " + prompt
	case kind == "agenda":
		return "Morning brief"
	case kind == "memories":
		return "Old notes"
	case kind == "send_file" && prompt == "":
		return "Send a file"
	}
	return prompt
}

func (s *Service) Cancel(ctx context.Context, chatID, id int64) error {
	return s.stop(ctx, `id=? AND chat_id=?`, id, chatID)
}

func (s *Service) StopBrief(ctx context.Context, chatID int64) error {
	return s.stop(ctx, `kind='agenda' AND chat_id=?`, chatID)
}

func (s *Service) stop(ctx context.Context, where string, args ...any) error {
	res, err := s.db.ExecContext(ctx, `UPDATE schedules SET status='cancelled' WHERE status IN ('scheduled','running') AND `+where, args...)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n > 0 {
		return err
	}
	return reminders.ErrNotFound
}

func (s *Service) SetBrief(ctx context.Context, chatID int64, when, topic string) (time.Time, error) {
	return s.replace(ctx, chatID, "agenda", when, "daily", strings.TrimSpace(topic))
}

func (s *Service) SetMemories(ctx context.Context, chatID int64, on bool) (time.Time, error) {
	if !on {
		return time.Time{}, s.stop(ctx, `kind='memories' AND chat_id=?`, chatID)
	}
	return s.replace(ctx, chatID, "memories", "sunday 10:00", "weekly", "")
}

func (s *Service) replace(ctx context.Context, chatID int64, kind, when, repeat, prompt string) (time.Time, error) {
	next, err := reminders.ParseWhen(when, s.now(), s.loc)
	if err != nil {
		return time.Time{}, err
	}
	if next, err = reminders.FirstOccurrence(next, repeat, s.loc); err != nil {
		return time.Time{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return time.Time{}, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE schedules SET status='cancelled' WHERE chat_id=? AND kind=? AND status IN ('scheduled','running')`, chatID, kind); err != nil {
		return time.Time{}, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO schedules(chat_id,kind,prompt,next_at,repeat_rule,status,created_at) VALUES(?,?,?,?,?,'scheduled',?)`, chatID, kind, prompt, stamp(next), repeat, stamp(s.now())); err != nil {
		return time.Time{}, err
	}
	return next.In(s.loc), tx.Commit()
}

func (s *Service) sendAgenda(ctx context.Context, chatID int64, topic string) error {
	if s.reminders == nil {
		return fmt.Errorf("agenda is not configured")
	}
	body, err := s.reminders.Agenda(ctx)
	if err != nil {
		return err
	}
	if _, err := s.api.SendHTML(ctx, chatID, body, nil); err != nil {
		return err
	}
	if topic == "" {
		return nil
	}
	report, err := s.report(ctx, chatID, topic)
	if err == nil {
		err = s.sendLong(ctx, chatID, "📰 "+topic+"\n\n"+report)
	}
	if err != nil {
		s.log.Warn("brief topic failed", "error", err)
		_ = s.api.SendMessage(ctx, chatID, "📰 I couldn't load “"+topic+"” today.")
	}
	return nil
}

func (s *Service) sendMemories(ctx context.Context, chatID int64) error {
	items, err := notes.New(s.db).Memories(ctx, s.now(), s.loc)
	if err != nil || len(items) == 0 {
		return err
	}
	_, err = s.api.SendHTML(ctx, chatID, FormatMemories(items, s.loc), nil)
	return err
}

func FormatMemories(items []notes.Memory, loc *time.Location) string {
	var b strings.Builder
	b.WriteString("💭 <b>From your notes</b>")
	for i, item := range items {
		if i == 6 {
			break
		}
		body := []rune(strings.TrimSpace(item.Body))
		if len(body) > 400 {
			body = append(body[:399], '…')
		}
		fmt.Fprintf(&b, "\n\n<i>%s</i>\n%s", item.Created.In(loc).Format("2 Jan 2006"), telegram.EscapeHTML(string(body)))
	}
	return b.String()
}
