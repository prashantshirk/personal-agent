package reminders

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode"

	"secondbrain/internal/db"
	"secondbrain/internal/ntfy"
	"secondbrain/internal/telegram"
)

type Service struct {
	db          *db.DB
	api         *telegram.Client
	loc         *time.Location
	log         *slog.Logger
	chatIDValue int64
	notifier    *ntfy.Client
	now         func() time.Time
}

func New(database *db.DB, api *telegram.Client, timezone string, chatID int64, logger *slog.Logger) (*Service, error) {
	loc, err := time.LoadLocation(timezone)
	if err != nil {
		return nil, err
	}
	return &Service{db: database, api: api, loc: loc, chatIDValue: chatID, log: logger, now: time.Now}, nil
}

func (s *Service) Location() *time.Location        { return s.loc }
func (s *Service) SetNotifier(client *ntfy.Client) { s.notifier = client }

func (s *Service) AddReminder(ctx context.Context, when, text, repeat string, critical bool) (int64, time.Time, error) {
	return s.AddReminderFrom(ctx, when, text, repeat, critical, 0)
}

func (s *Service) AddTask(ctx context.Context, body string) (int64, error) {
	return s.AddTaskFrom(ctx, body, 0)
}

func (s *Service) AddTaskFrom(ctx context.Context, body string, origin int64) (int64, error) {
	id, _, err := s.AddTaskDue(ctx, body, "", origin)
	return id, err
}

func IsUrgent(text string) bool {
	words := " " + strings.Join(strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !unicode.IsMark(r)
	}), " ") + " "
	if strings.Contains(words, " no rush ") {
		return false
	}
	for _, denial := range []string{" not urgent ", " isn t urgent ", " isnt urgent ", " not critical ", " not very important ", " not an emergency "} {
		words = strings.ReplaceAll(words, denial, " ")
	}
	if words == " ring " {
		return true
	}
	for _, phrase := range []string{" urgent ", " critical ", " max priority ", " maximum priority ", " highest priority ", " very important ", " emergency ", " set an alarm ", " set alarm ", " alarm me ", " wake me ", " ring me ", " asap ", " very very "} {
		if strings.Contains(words, phrase) {
			return true
		}
	}
	return false
}

func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

func (s *Service) AddReminderFrom(ctx context.Context, when, text, repeat string, critical bool, origin int64) (int64, time.Time, error) {
	text = strings.TrimSpace(text)
	repeat = strings.TrimSpace(repeat)
	if text == "" {
		return 0, time.Time{}, fmt.Errorf("reminder text is required")
	}
	due, err := ParseWhen(when, s.now(), s.loc)
	if err != nil {
		return 0, time.Time{}, err
	}
	if err := ValidateRepeat(repeat); err != nil {
		return 0, time.Time{}, err
	}
	if due, err = FirstOccurrence(due, repeat, s.loc); err != nil {
		return 0, time.Time{}, err
	}
	res, err := s.db.ExecContext(ctx, `INSERT INTO reminders(body,due_at,occurrence_at,anchor_day,repeat_rule,critical,status,origin_inbox_id) VALUES(?,?,?,?,NULLIF(?,''),?,'scheduled',NULLIF(?,0))`,
		text, stamp(due), stamp(due), due.In(s.loc).Day(), repeat, critical || IsUrgent(text), origin)
	if err != nil {
		return 0, time.Time{}, err
	}
	id, err := res.LastInsertId()
	return id, due, err
}

func (s *Service) ListReminders(ctx context.Context) (string, error) {
	rows, err := s.Reminders(ctx)
	if err != nil {
		return "", err
	}
	if len(rows) == 0 {
		return "No upcoming reminders.", nil
	}
	var b strings.Builder
	for _, r := range rows[:min(len(rows), listLimit)] {
		fmt.Fprintf(&b, "%d. %s — %s", r.ID, r.Body, r.Due.Format("Mon Jan 2 15:04"))
		if r.Critical {
			b.WriteString(" [critical]")
		}
		if r.Repeat != "" {
			fmt.Fprintf(&b, " [%s]", r.Repeat)
		}
		b.WriteByte('\n')
	}
	return b.String(), nil
}

func (s *Service) ListTasks(ctx context.Context) (string, error) {
	rows, err := s.Tasks(ctx)
	if err != nil {
		return "", err
	}
	if len(rows) == 0 {
		return "No open tasks.", nil
	}
	var b strings.Builder
	for _, t := range rows[:min(len(rows), listLimit)] {
		fmt.Fprintf(&b, "%d. %s", t.ID, t.Body)
		if !t.Due.IsZero() {
			label := "due"
			if t.Due.Before(s.now()) {
				label = "overdue since"
			}
			fmt.Fprintf(&b, " — %s %s", label, FormatDue(t.Due))
		}
		b.WriteByte('\n')
	}
	return b.String(), nil
}

func (s *Service) Get(ctx context.Context, id int64) (string, time.Time, error) {
	var body, due string
	if err := s.db.QueryRowContext(ctx, `SELECT body,due_at FROM reminders WHERE id=?`, id).Scan(&body, &due); err != nil {
		return "", time.Time{}, err
	}
	t, _ := time.Parse(time.RFC3339Nano, due)
	return body, t, nil
}

func (s *Service) Cancel(ctx context.Context, id int64) error {
	return changed(s.db.ExecContext(ctx, `UPDATE reminders SET status='cancelled' WHERE id=? AND status IN ('scheduled','fired')`, id))
}

func (s *Service) CompleteTask(ctx context.Context, id int64) error {
	return changed(s.db.ExecContext(ctx, `UPDATE tasks SET status='done',done_at=? WHERE id=? AND status='open'`, stamp(s.now()), id))
}

func changed(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n > 0 {
		return err
	}
	return ErrNotFound
}

type state struct {
	id, fileID          int64
	body, status, rule  string
	dueRaw, occRaw      string
	due, occurrence     time.Time
	nextDue             time.Time
	critical            bool
	attempts, anchorDay int
}

const stateColumns = `id,COALESCE(file_id,0),body,status,COALESCE(repeat_rule,''),due_at,COALESCE(occurrence_at,due_at),COALESCE(next_due_at,''),critical,attempts,COALESCE(anchor_day,0)`

func scanState(scan func(...any) error) (state, error) {
	var r state
	var next string
	if err := scan(&r.id, &r.fileID, &r.body, &r.status, &r.rule, &r.dueRaw, &r.occRaw, &next, &r.critical, &r.attempts, &r.anchorDay); err != nil {
		return r, err
	}
	var err error
	if r.due, err = time.Parse(time.RFC3339Nano, r.dueRaw); err != nil {
		return r, err
	}
	if r.occurrence, err = time.Parse(time.RFC3339Nano, r.occRaw); err != nil {
		return r, err
	}
	if next != "" {
		r.nextDue, err = time.Parse(time.RFC3339Nano, next)
	}
	return r, err
}

func (s *Service) states(ctx context.Context, where string, args ...any) ([]state, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+stateColumns+` FROM reminders WHERE `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []state
	for rows.Next() {
		r, err := scanState(rows.Scan)
		if err != nil {
			s.log.Error("scan reminder failed", "reminder_id", r.id, "error", err)
			continue
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Service) active(ctx context.Context, id int64) (state, error) {
	r, err := scanState(s.db.QueryRowContext(ctx, `SELECT `+stateColumns+` FROM reminders WHERE id=? AND status IN ('scheduled','fired')`, id).Scan)
	if err == sql.ErrNoRows {
		return r, ErrNotFound
	}
	return r, err
}

func (s *Service) forButton(ctx context.Context, id int64, token string) (state, error) {
	r, err := s.active(ctx, id)
	if err != nil {
		return r, err
	}
	if token == "" && r.status != "fired" || token != "" && token != r.token() {
		return r, ErrNotFound
	}
	return r, nil
}

func (r state) token() string { return fmt.Sprint(r.occurrence.Unix()) }

func (s *Service) next(r state, after time.Time) (time.Time, error) {
	return NextAfter(r.occurrence, r.rule, r.anchorDay, after, s.loc)
}

func (s *Service) Done(ctx context.Context, id int64) error {
	r, err := s.active(ctx, id)
	if err != nil {
		return err
	}
	return s.complete(ctx, r)
}

func (s *Service) AckReminder(ctx context.Context, id int64, token string) error {
	r, err := s.forButton(ctx, id, token)
	if err != nil {
		return err
	}
	return s.complete(ctx, r)
}

func (s *Service) complete(ctx context.Context, r state) error {
	now := s.now()
	guard := ` WHERE id=? AND status IN ('scheduled','fired') AND COALESCE(occurrence_at,due_at)=?`
	if r.rule != "" {
		after := now
		if r.occurrence.After(after) {
			after = r.occurrence
		}
		next, err := s.next(r, after)
		if err == nil {
			return changed(s.db.ExecContext(ctx, `UPDATE reminders SET due_at=?,occurrence_at=?,next_due_at=NULL,status='scheduled',attempts=0,next_attempt_at=NULL,anchor_day=COALESCE(anchor_day,?),acked_at=?`+guard, stamp(next), stamp(next), r.occurrence.In(s.loc).Day(), stamp(now), r.id, r.occRaw))
		}
		s.log.Warn("recurring reminder has no next occurrence", "reminder_id", r.id, "error", err)
	}
	return changed(s.db.ExecContext(ctx, `UPDATE reminders SET status='acked',acked_at=?,next_attempt_at=NULL`+guard, stamp(now), r.id, r.occRaw))
}

func (s *Service) Snooze(ctx context.Context, id int64, d time.Duration) error {
	_, err := s.SnoozeReminder(ctx, id, "", d)
	return err
}

func (s *Service) SnoozeReminder(ctx context.Context, id int64, token string, d time.Duration) (time.Time, error) {
	r, err := s.forButton(ctx, id, token)
	if err != nil {
		return time.Time{}, err
	}
	now := s.now()
	next := ""
	if r.rule != "" {
		if r.nextDue.IsZero() {
			if r.nextDue, err = s.next(r, now); err != nil {
				return time.Time{}, err
			}
		}
		next = stamp(r.nextDue)
	}
	due := now.Add(d)
	err = changed(s.db.ExecContext(ctx, `UPDATE reminders SET due_at=?,occurrence_at=?,next_due_at=NULLIF(?,''),status='scheduled',attempts=0,next_attempt_at=NULL WHERE id=? AND status IN ('scheduled','fired') AND COALESCE(occurrence_at,due_at)=?`, stamp(due), r.occRaw, next, id, r.occRaw))
	return due.In(s.loc), err
}

func (s *Service) Run(ctx context.Context) {
	ticker := time.NewTicker(20 * time.Second)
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

func (s *Service) fireDue(ctx context.Context) {
	now := s.now()
	s.rollOver(ctx, now)
	due, err := s.states(ctx, `(status='scheduled' AND due_at<=? AND (next_attempt_at IS NULL OR next_attempt_at<=?)) OR (status='fired' AND critical=1 AND (attempts<12 OR occurrence_at IS NOT NULL) AND next_attempt_at<=?) ORDER BY due_at LIMIT 20`, stamp(now), stamp(now), stamp(now))
	if err != nil {
		s.log.Error("select reminders failed", "error", err)
		return
	}
	for _, r := range due {
		if ctx.Err() != nil {
			return
		}
		s.fire(ctx, r, now)
	}
}

func (s *Service) rollOver(ctx context.Context, now time.Time) {
	rows, err := s.states(ctx, `repeat_rule IS NOT NULL AND ((status IN ('scheduled','fired') AND next_due_at<=?) OR (status='fired' AND next_due_at IS NULL))`, stamp(now))
	if err != nil {
		s.log.Error("select recurring reminders failed", "error", err)
		return
	}
	for _, r := range rows {
		s.advance(ctx, r, now)
	}
}

func (s *Service) advance(ctx context.Context, r state, now time.Time) {
	defer func() {
		if cause := recover(); cause != nil {
			s.log.Error("advance recurring reminder panicked", "reminder_id", r.id, "panic", cause)
		}
	}()
	next, err := s.next(r, now)
	if err != nil {
		s.log.Error("advance recurring reminder failed", "reminder_id", r.id, "error", err)
		return
	}
	if r.nextDue.IsZero() {
		_, err = s.db.ExecContext(ctx, `UPDATE reminders SET next_due_at=? WHERE id=? AND status='fired' AND next_due_at IS NULL`, stamp(next), r.id)
	} else {
		current := r.nextDue
		for {
			following, e := NextAfter(current, r.rule, r.anchorDay, current, s.loc)
			if e != nil || following.After(now) {
				break
			}
			current = following
		}
		_, err = s.db.ExecContext(ctx, `UPDATE reminders SET due_at=?,occurrence_at=?,next_due_at=?,status='scheduled',attempts=0,next_attempt_at=NULL,anchor_day=COALESCE(anchor_day,?) WHERE id=? AND status IN ('scheduled','fired') AND COALESCE(occurrence_at,due_at)=?`, stamp(current), stamp(current), stamp(next), r.occurrence.In(s.loc).Day(), r.id, r.occRaw)
	}
	if err != nil {
		s.log.Error("advance recurring reminder failed", "reminder_id", r.id, "error", err)
	}
}

func (s *Service) backOff(ctx context.Context, r state, now time.Time) {
	wait := min(time.Minute<<min(r.attempts, 4), 15*time.Minute)
	if _, err := s.db.ExecContext(ctx, `UPDATE reminders SET attempts=attempts+1,next_attempt_at=? WHERE id=? AND status=? AND due_at=?`, stamp(now.Add(wait)), r.id, r.status, r.dueRaw); err != nil {
		s.log.Error("back off reminder failed", "reminder_id", r.id, "error", err)
	}
}

func (s *Service) fire(ctx context.Context, r state, now time.Time) {
	defer func() {
		if cause := recover(); cause != nil {
			s.log.Error("reminder panicked", "reminder_id", r.id, "panic", cause)
			s.backOff(ctx, r, now)
		}
	}()
	if s.notifier != nil && (r.critical || r.attempts == 0) {
		title, priority := "Reminder", "default"
		if r.critical {
			title, priority = "Critical reminder", "5"
		}
		if err := s.notifier.Publish(ctx, title, r.body, priority); err != nil {
			s.log.Error("ntfy alert failed", "reminder_id", r.id, "error", err)
		}
	}
	body, keyboard := s.message(r, now)
	guard := ` WHERE id=? AND status=? AND due_at=?`
	if _, err := s.api.SendHTML(ctx, s.chatIDValue, body, &keyboard); err != nil {
		s.log.Error("send reminder failed", "reminder_id", r.id, "error", err)
		s.backOff(ctx, r, now)
		return
	}
	attempts := 1
	if r.status == "fired" {
		attempts = r.attempts + 1
	}
	retry, next := "", ""
	if r.critical {
		wait := 5 * time.Minute
		if attempts >= 12 {
			wait = 15 * time.Minute
		}
		retry = stamp(now.Add(wait))
	}
	if r.rule != "" {
		if r.nextDue.IsZero() {
			var err error
			if r.nextDue, err = s.next(r, now); err != nil {
				s.log.Error("compute next reminder failed", "reminder_id", r.id, "error", err)
			}
		}
		if !r.nextDue.IsZero() {
			next = stamp(r.nextDue)
		}
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE reminders SET status='fired',occurrence_at=?,next_due_at=NULLIF(?,''),attempts=?,next_attempt_at=NULLIF(?,'')`+guard, r.occRaw, next, attempts, retry, r.id, r.status, r.dueRaw); err != nil {
		s.log.Error("update fired reminder failed", "reminder_id", r.id, "error", err)
	}
}

func (s *Service) message(r state, now time.Time) (string, telegram.InlineKeyboardMarkup) {
	icon := "⏰"
	if r.critical {
		icon = "🚨"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s <b>%s</b>\n🗓 %s", icon, telegram.EscapeHTML(clipRunes(r.body, 700)), r.occurrence.In(s.loc).Format("Mon 2 Jan, 15:04"))
	if r.status == "scheduled" && now.Sub(r.due) > time.Minute {
		b.WriteString(" · late")
	}
	if r.rule != "" {
		fmt.Fprintf(&b, " · 🔁 %s", telegram.EscapeHTML(r.rule))
	}
	if r.critical {
		b.WriteString("\n\n<i>Keeps alerting until you tap Done.</i>")
	}
	return b.String(), Keyboard(r.id, r.token(), r.fileID)
}

func Keyboard(id int64, token string, fileID int64) telegram.InlineKeyboardMarkup {
	button := func(text, action string) telegram.InlineKeyboardButton {
		return telegram.InlineKeyboardButton{Text: text, CallbackData: fmt.Sprintf("reminder:%s:%d:%s", action, id, token)}
	}
	rows := [][]telegram.InlineKeyboardButton{
		{button("✅ Done", "done")},
		{button("💤 10 min", "snooze10"), button("💤 1 hour", "snooze60"), button("🌅 Tomorrow", "snoozeDay")},
	}
	if fileID > 0 {
		rows = append(rows, []telegram.InlineKeyboardButton{{Text: "📤 Send file", CallbackData: fmt.Sprintf("file:send:%d", fileID)}})
	}
	return telegram.InlineKeyboardMarkup{InlineKeyboard: rows}
}

func clipRunes(text string, n int) string {
	runes := []rune(strings.TrimSpace(text))
	if len(runes) <= n {
		return string(runes)
	}
	return string(runes[:n-1]) + "…"
}
