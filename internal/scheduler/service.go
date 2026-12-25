package scheduler

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"secondbrain/internal/db"
	"secondbrain/internal/files"
	"secondbrain/internal/llm"
	"secondbrain/internal/reminders"
	"secondbrain/internal/telegram"
)

const maxAttempts = 3
const retryDelay = 5 * time.Minute

type Service struct {
	db        *db.DB
	api       *telegram.Client
	brain     *llm.Brain
	files     *files.Service
	reminders *reminders.Service
	log       *slog.Logger
	loc       *time.Location
	tempDir   string
	now       func() time.Time
}

type job struct {
	id, chatID, fileID          int64
	kind, prompt, rule, planned string
	attempts, anchorDay         int
}

func New(database *db.DB, api *telegram.Client, brain *llm.Brain, fileService *files.Service, loc *time.Location, tempDir string, logger *slog.Logger) *Service {
	return &Service{db: database, api: api, brain: brain, files: fileService, loc: loc, tempDir: tempDir, log: logger, now: time.Now}
}

func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

func (s *Service) Run(ctx context.Context) {
	if _, err := s.db.ExecContext(ctx, `UPDATE schedules SET status='scheduled' WHERE status='running'`); err != nil {
		s.log.Error("recover interrupted schedules failed", "error", err)
	}
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	s.fireDue(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.fireDue(ctx)
		}
	}
}

func (s *Service) due(ctx context.Context) ([]job, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,chat_id,kind,prompt,COALESCE(file_id,0),COALESCE(occurrence_at,next_at),COALESCE(repeat_rule,''),attempts,COALESCE(anchor_day,0) FROM schedules WHERE status='scheduled' AND next_at<=? ORDER BY next_at LIMIT 10`, stamp(s.now()))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []job
	for rows.Next() {
		var x job
		if err := rows.Scan(&x.id, &x.chatID, &x.kind, &x.prompt, &x.fileID, &x.planned, &x.rule, &x.attempts, &x.anchorDay); err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

func (s *Service) fireDue(ctx context.Context) {
	jobs, err := s.due(ctx)
	if err != nil {
		s.log.Error("select schedules failed", "error", err)
		return
	}
	for _, x := range jobs {
		if ctx.Err() != nil {
			return
		}
		claim, err := s.db.ExecContext(ctx, `UPDATE schedules SET status='running' WHERE id=? AND status='scheduled'`, x.id)
		if err != nil {
			s.log.Error("claim schedule failed", "schedule_id", x.id, "error", err)
			continue
		}
		if claimed, _ := claim.RowsAffected(); claimed == 0 {
			continue
		}
		err = s.execute(ctx, x)
		if ctx.Err() != nil {
			return
		}
		s.settle(ctx, x, err)
	}
}

func (s *Service) settle(ctx context.Context, x job, failure error) {
	lastError := ""
	if failure != nil {
		lastError = failure.Error()
		s.log.Error("schedule execution failed", "schedule_id", x.id, "attempt", x.attempts+1, "error", failure)
		if x.attempts+1 < maxAttempts {
			s.update(ctx, x.id, `status='scheduled',attempts=?,last_error=?,occurrence_at=?,next_at=?`, x.attempts+1, lastError, x.planned, stamp(s.now().Add(retryDelay)))
			return
		}
	}
	status := "done"
	if failure != nil {
		status = "failed"
	}
	next, anchor, err := s.following(x)
	if err != nil {
		s.log.Error("schedule has no next run", "schedule_id", x.id, "error", err)
	}
	var kept bool
	if next.IsZero() {
		kept = s.update(ctx, x.id, `status=?,attempts=0,last_error=NULLIF(?,'')`, status, lastError)
	} else {
		kept = s.update(ctx, x.id, `status='scheduled',attempts=0,last_error=NULLIF(?,''),occurrence_at=?,next_at=?,anchor_day=?`, lastError, stamp(next), stamp(next), anchor)
	}
	if failure == nil || !kept {
		return
	}
	message := fmt.Sprintf("⚠️ Scheduled item “%s” failed after %d tries.", clip(title(x.kind, x.prompt), 200), maxAttempts)
	if !next.IsZero() {
		message += "\nNext try: " + next.In(s.loc).Format("Mon 2 Jan, 15:04")
	}
	if err := s.api.SendMessage(ctx, x.chatID, message); err != nil {
		s.log.Error("schedule failure notice failed", "schedule_id", x.id, "error", err)
	}
}

func (s *Service) following(x job) (time.Time, int, error) {
	if x.rule == "" {
		return time.Time{}, 0, nil
	}
	planned, err := time.Parse(time.RFC3339Nano, x.planned)
	if err != nil {
		return time.Time{}, 0, err
	}
	anchor := x.anchorDay
	if anchor == 0 {
		anchor = planned.In(s.loc).Day()
	}
	next, err := reminders.NextAfter(planned, x.rule, anchor, s.now(), s.loc)
	return next, anchor, err
}

func (s *Service) update(ctx context.Context, id int64, set string, args ...any) bool {
	res, err := s.db.ExecContext(ctx, `UPDATE schedules SET `+set+` WHERE id=? AND status='running'`, append(args, id)...)
	if err != nil {
		s.log.Error("update schedule failed", "schedule_id", id, "error", err)
		return false
	}
	n, _ := res.RowsAffected()
	return n > 0
}

func (s *Service) report(ctx context.Context, chatID int64, topic string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	return s.brain.RunReport(ctx, chatID, topic)
}

func (s *Service) execute(ctx context.Context, x job) (err error) {
	defer func() {
		if cause := recover(); cause != nil {
			err = fmt.Errorf("panic: %v", cause)
		}
	}()
	switch x.kind {
	case "report":
		text, err := s.report(ctx, x.chatID, x.prompt)
		if err != nil {
			return err
		}
		return s.sendLong(ctx, x.chatID, "📰 "+x.prompt+"\n\n"+text)
	case "message":
		return s.sendLong(ctx, x.chatID, x.prompt)
	case "agenda":
		return s.sendAgenda(ctx, x.chatID, x.prompt)
	case "memories":
		return s.sendMemories(ctx, x.chatID)
	case "send_file":
		if s.files == nil {
			return fmt.Errorf("file storage is unavailable")
		}
		if err := s.files.SendToChat(ctx, x.fileID, x.chatID, s.tempDir, s.api); err != nil {
			return err
		}
		if strings.TrimSpace(x.prompt) != "" {
			if err := s.sendLong(ctx, x.chatID, x.prompt); err != nil {
				s.log.Warn("scheduled file note failed", "schedule_id", x.id, "error", err)
			}
		}
		return nil
	}
	return fmt.Errorf("unknown schedule kind %q", x.kind)
}

func (s *Service) sendLong(ctx context.Context, chatID int64, text string) error {
	const limit = 3900
	runes := []rune(text)
	for len(runes) > 0 {
		cut := min(len(runes), limit)
		if len(runes) > limit {
			for i := limit - 1; i > limit/2; i-- {
				if runes[i] == '\n' {
					cut = i
					break
				}
			}
		}
		if part := strings.TrimSpace(string(runes[:cut])); part != "" {
			if err := s.api.SendMessage(ctx, chatID, part); err != nil {
				return err
			}
		}
		runes = runes[cut:]
	}
	return nil
}

func clip(text string, n int) string {
	runes := []rune(text)
	if len(runes) <= n {
		return text
	}
	return string(runes[:n-1]) + "…"
}
