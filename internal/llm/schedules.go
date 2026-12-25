package llm

import (
	"context"
	"fmt"
	"strings"
	"time"

	"secondbrain/internal/reminders"
)

func (b *Brain) createSchedule(ctx context.Context, chatID int64, kind, prompt string, fileID int64, when, repeat string, origin int64) (string, error) {
	loc := b.reminders.Location()
	due, err := reminders.ParseWhen(when, time.Now(), loc)
	if err != nil {
		return "", err
	}
	if err := reminders.ValidateRepeat(repeat); err != nil {
		return "", err
	}
	if due, err = reminders.FirstOccurrence(due, repeat, loc); err != nil {
		return "", err
	}
	if kind == "send_file" {
		var exists int
		if err := b.db.QueryRowContext(ctx, `SELECT count(*) FROM files WHERE id=?`, fileID).Scan(&exists); err != nil {
			return "", err
		}
		if exists == 0 {
			return "", fmt.Errorf("file #%d not found", fileID)
		}
	}
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	if kind == "agenda" {
		if _, err := tx.ExecContext(ctx, `UPDATE schedules SET status='cancelled' WHERE chat_id=? AND kind='agenda' AND status IN ('scheduled','running')`, chatID); err != nil {
			return "", err
		}
	}
	at := due.UTC().Format(time.RFC3339Nano)
	res, err := tx.ExecContext(ctx, `INSERT INTO schedules(chat_id,kind,prompt,file_id,next_at,occurrence_at,anchor_day,repeat_rule,status,created_at,origin_inbox_id) VALUES(?,?,?,NULLIF(?,0),?,?,?,NULLIF(?,''),'scheduled',?,NULLIF(?,0))`,
		chatID, kind, prompt, fileID, at, at, due.In(loc).Day(), repeat, time.Now().UTC().Format(time.RFC3339Nano), origin)
	if err != nil {
		return "", err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return "", err
	}
	return toolOK(map[string]any{"id": id, "next_at": due.In(loc).Format(time.RFC3339)}), tx.Commit()
}

var scheduleNames = map[string]string{"report": "📰 Report", "send_file": "📎 File", "message": "💬 Message", "agenda": "☀️ Morning brief", "memories": "🕰 Old notes"}

func (b *Brain) ListSchedules(ctx context.Context, chatID int64) (string, error) {
	if b == nil {
		return "", fmt.Errorf("LLM is not configured")
	}
	rows, err := b.db.QueryContext(ctx, `SELECT id,kind,prompt,next_at,COALESCE(repeat_rule,'') FROM schedules WHERE chat_id=? AND status IN ('scheduled','running') ORDER BY next_at LIMIT 50`, chatID)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var out strings.Builder
	for rows.Next() {
		var id int64
		var kind, prompt, nextAt, rule string
		if err := rows.Scan(&id, &kind, &prompt, &nextAt, &rule); err != nil {
			return "", err
		}
		next, _ := time.Parse(time.RFC3339Nano, nextAt)
		name := scheduleNames[kind]
		if name == "" {
			name = kind
		}
		if prompt != "" {
			name += ": " + clipRunes(prompt, 50)
		}
		if rule != "" {
			rule = " (" + rule + ")"
		}
		fmt.Fprintf(&out, "#%d %s — %s%s\n", id, name, next.In(b.reminders.Location()).Format("Mon Jan 2, 15:04"), rule)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if out.Len() == 0 {
		return "No scheduled tasks.", nil
	}
	return out.String(), nil
}
