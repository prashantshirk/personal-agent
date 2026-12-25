package llm

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"secondbrain/internal/telegram"
)

const maxCardRunes = 3000

type pendingTool struct {
	Tool      string `json:"tool"`
	Arguments string `json:"arguments"`
	ChatID    int64  `json:"chat_id"`
	Origin    int64  `json:"origin"`
}

func (b *Brain) requestConfirmation(ctx context.Context, chatID int64, call FunctionCall, origin int64) (string, error) {
	args, err := parseArgs(call)
	if err != nil {
		return "", err
	}
	friendly, err := b.prepareArgs(ctx, chatID, call.Name, args)
	if err != nil {
		return "", err
	}
	card, err := b.confirmationText(ctx, call.Name, args, friendly)
	if err != nil {
		return "", err
	}
	resolved, err := json.Marshal(args)
	if err != nil {
		return "", err
	}
	encoded, err := json.Marshal(pendingTool{call.Name, string(resolved), chatID, origin})
	if err != nil {
		return "", err
	}
	now := time.Now().UTC()
	res, err := b.db.ExecContext(ctx, `INSERT INTO pending_actions(kind,payload,created_at,expires_at,origin_inbox_id) VALUES('tool',?,?,?,NULLIF(?,0))`, string(encoded), now.Format(time.RFC3339Nano), now.Add(10*time.Minute).Format(time.RFC3339Nano), origin)
	if err != nil {
		return "", err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return "", err
	}
	keyboard := telegram.InlineKeyboardMarkup{InlineKeyboard: [][]telegram.InlineKeyboardButton{{
		{Text: "✅ Confirm", CallbackData: fmt.Sprintf("confirm:yes:%d", id)},
		{Text: "✖ Cancel", CallbackData: fmt.Sprintf("confirm:no:%d", id)},
	}}}
	if _, err := b.api.SendHTML(ctx, chatID, card, &keyboard); err != nil {
		return "", err
	}
	return confirmationResult, nil
}

func (b *Brain) confirmationText(ctx context.Context, name string, args toolArgs, friendly map[string]string) (string, error) {
	size := 0
	var out strings.Builder
	fmt.Fprintf(&out, "🔐 <b>Confirm: %s</b>\n", telegram.EscapeHTML(strings.ReplaceAll(name, "_", " ")))
	keys := make([]string, 0, len(args))
	for key := range args {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		value := strings.TrimSpace(args.str(key))
		if value == "" {
			value = string(args[key])
		}
		if value == `""` || value == "null" {
			continue
		}
		if friendly[key] != "" {
			value = friendly[key]
		}
		if size += len([]rune(value)); size > maxCardRunes {
			return "", fmt.Errorf("the text is too long to confirm; shorten it to under %d characters in total", maxCardRunes)
		}
		fmt.Fprintf(&out, "\n<b>%s:</b> %s", telegram.EscapeHTML(strings.ReplaceAll(key, "_", " ")), telegram.EscapeHTML(value))
	}
	if subject := b.subject(ctx, args); subject != "" {
		fmt.Fprintf(&out, "\n<i>%s</i>", telegram.EscapeHTML(clipRunes(subject, 200)))
	}
	return out.String(), nil
}

func (b *Brain) subject(ctx context.Context, args toolArgs) string {
	for key, query := range map[string]string{
		"reminder_id": `SELECT body FROM reminders WHERE id=?`,
		"task_id":     `SELECT body FROM tasks WHERE id=?`,
		"schedule_id": `SELECT kind||': '||prompt FROM schedules WHERE id=?`,
		"file_id":     `SELECT name FROM files WHERE id=?`,
	} {
		id, err := args.integer(key)
		if err != nil {
			continue
		}
		var text string
		if b.db.QueryRowContext(ctx, query, id).Scan(&text) == nil {
			return text
		}
	}
	return ""
}

func (b *Brain) ConfirmAction(ctx context.Context, id int64, yes bool) error {
	var kind, payload, expires string
	var origin sql.NullInt64
	if err := b.db.QueryRowContext(ctx, `SELECT kind,payload,expires_at,origin_inbox_id FROM pending_actions WHERE id=? AND status='pending'`, id).Scan(&kind, &payload, &expires, &origin); err != nil {
		return err
	}
	if kind != "tool" {
		return fmt.Errorf("unknown pending action")
	}
	if !yes {
		return b.claimAction(ctx, id, "rejected")
	}
	expiry, err := time.Parse(time.RFC3339Nano, expires)
	if err != nil {
		return err
	}
	if time.Now().After(expiry) {
		_ = b.claimAction(ctx, id, "expired")
		return fmt.Errorf("confirmation expired")
	}
	if origin.Valid {
		var state string
		_ = b.db.QueryRowContext(ctx, `SELECT status FROM pending_transcripts WHERE origin_inbox_id=? ORDER BY id DESC LIMIT 1`, origin.Int64).Scan(&state)
		if state == "undone" {
			_ = b.claimAction(ctx, id, "rejected")
			return fmt.Errorf("source voice action was undone")
		}
	}
	var value pendingTool
	if err := json.Unmarshal([]byte(payload), &value); err != nil {
		return err
	}
	if err := b.claimAction(ctx, id, "confirmed"); err != nil {
		return err
	}
	if err := b.executeConfirmed(ctx, value); err != nil {
		_, _ = b.db.ExecContext(context.WithoutCancel(ctx), `UPDATE pending_actions SET status='failed' WHERE id=?`, id)
		return err
	}
	return nil
}

func (b *Brain) claimAction(ctx context.Context, id int64, status string) error {
	res, err := b.db.ExecContext(ctx, `UPDATE pending_actions SET status=? WHERE id=? AND status='pending'`, status, id)
	if err != nil {
		return err
	}
	if changed, _ := res.RowsAffected(); changed == 0 {
		return fmt.Errorf("this action was already handled")
	}
	return nil
}

func (b *Brain) executeConfirmed(ctx context.Context, value pendingTool) error {
	call := FunctionCall{Name: value.Tool, Arguments: value.Arguments}
	if call.Name != "cancel_reminder" {
		_, err := b.execute(ctx, call, value.ChatID, value.Origin)
		return err
	}
	args, err := parseArgs(call)
	if err != nil {
		return err
	}
	id, err := args.integer("reminder_id")
	if err != nil {
		return err
	}
	return b.reminders.Cancel(ctx, id)
}
