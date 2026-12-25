package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"secondbrain/internal/reminders"
)

var trackerTools = map[string]bool{"add_expense": true, "add_list_items": true, "add_habit": true}

func (b *Brain) prepareArgs(ctx context.Context, chatID int64, name string, args toolArgs) (map[string]string, error) {
	loc := b.reminders.Location()
	now := time.Now()
	friendly := map[string]string{}
	if trackerTools[name] && b.tracker == nil {
		return nil, fmt.Errorf("expenses, lists and habits are not configured")
	}
	for _, key := range []string{"when", "due", "date", "remind_at"} {
		value := args.str(key)
		if value == "" {
			if raw := string(args[key]); raw != "" && raw != "null" && raw != `""` {
				return nil, fmt.Errorf("%s must be text", key)
			}
			continue
		}
		stored, shown, err := resolveTime(key, value, now, loc)
		if err != nil {
			return nil, err
		}
		args[key], _ = json.Marshal(stored)
		friendly[key] = shown
	}
	if err := reminders.ValidateRepeat(args.str("repeat")); err != nil {
		return nil, err
	}
	if _, ok := args["amount"]; ok {
		if _, err := args.paise("amount"); err != nil {
			return nil, err
		}
	}
	switch name {
	case "add_list_items":
		if len(args.strs("items")) == 0 {
			return nil, fmt.Errorf("items is required")
		}
	case "save_link":
		if _, err := publicURL(args.str("url")); err != nil {
			return nil, err
		}
	}
	for _, check := range []struct{ key, query string }{
		{"reminder_id", `SELECT count(*) FROM reminders WHERE id=? AND status IN ('scheduled','fired')`},
		{"task_id", `SELECT count(*) FROM tasks WHERE id=? AND status='open'`},
		{"schedule_id", `SELECT count(*) FROM schedules WHERE id=? AND chat_id=? AND status IN ('scheduled','running')`},
		{"file_id", `SELECT count(*) FROM files WHERE id=?`},
	} {
		if _, ok := args[check.key]; !ok {
			continue
		}
		id, err := args.integer(check.key)
		if err != nil {
			return nil, err
		}
		params := []any{id}
		if check.key == "schedule_id" {
			params = append(params, chatID)
		}
		var found int
		if err := b.db.QueryRowContext(ctx, check.query, params...).Scan(&found); err != nil {
			return nil, err
		}
		if found == 0 {
			return nil, fmt.Errorf("%s #%d was not found", strings.TrimSuffix(check.key, "_id"), id)
		}
	}
	return friendly, nil
}

func resolveTime(key, value string, now time.Time, loc *time.Location) (string, string, error) {
	if key == "due" || key == "date" {
		if day, err := reminders.ParseWhen(value+" 23:59", now, loc); err == nil {
			day = day.In(loc)
			return day.Format("2006-01-02"), day.Format("Mon 2 Jan 2006"), nil
		}
	}
	at, err := reminders.ParseWhen(value, now, loc)
	if err != nil {
		return "", "", err
	}
	at = at.In(loc)
	switch key {
	case "date":
		return at.Format("2006-01-02"), at.Format("Mon 2 Jan 2006"), nil
	case "remind_at":
		return at.Format("15:04"), at.Format("15:04") + " every day", nil
	}
	return at.Format(time.RFC3339), at.Format("Mon 2 Jan 2006, 15:04"), nil
}
