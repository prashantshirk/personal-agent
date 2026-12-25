package tracker

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"secondbrain/internal/telegram"
)

func NormalizeList(name string) string {
	name = strings.ToLower(strings.Join(strings.Fields(name), " "))
	name = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(name, "my "), " list"))
	if name == "" || name == "list" {
		return "shopping"
	}
	return clip(name, 40)
}

func (s *Service) AddItems(ctx context.Context, list string, items []string, origin int64) error {
	list = NormalizeList(list)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	valid := 0
	for _, item := range items {
		item = clip(item, 200)
		if item == "" {
			continue
		}
		valid++
		if _, err := tx.ExecContext(ctx, `INSERT INTO list_items(list,body,created_at,origin_inbox_id) SELECT ?,?,?,NULLIF(?,0) WHERE NOT EXISTS(SELECT 1 FROM list_items WHERE list=? AND done=0 AND lower(body)=lower(?))`,
			list, item, s.now().UTC().Format(time.RFC3339), origin, list, item); err != nil {
			return err
		}
	}
	if valid == 0 {
		return fmt.Errorf("no items to add")
	}
	return tx.Commit()
}

func (s *Service) Lists(ctx context.Context) (string, telegram.InlineKeyboardMarkup, error) {
	keyboard := telegram.InlineKeyboardMarkup{}
	rows, err := s.db.QueryContext(ctx, `SELECT list,sum(done=0),count(*),COALESCE(max(CASE WHEN done=0 THEN id END),max(id)) FROM list_items GROUP BY list ORDER BY max(id) DESC LIMIT 30`)
	if err != nil {
		return "", keyboard, err
	}
	defer rows.Close()
	for rows.Next() {
		var list string
		var open, total int
		var id int64
		if err := rows.Scan(&list, &open, &total, &id); err != nil {
			return "", keyboard, err
		}
		keyboard.InlineKeyboard = append(keyboard.InlineKeyboard, []telegram.InlineKeyboardButton{{Text: fmt.Sprintf("🗒 %s · %d open / %d", list, open, total), CallbackData: fmt.Sprintf("list:open:%d", id)}})
	}
	body := "🗒 <b>Your lists</b>\nTap a list to open it."
	if len(keyboard.InlineKeyboard) == 0 {
		body = "🗒 <b>Your lists</b>\n\nNothing here yet. Try <i>add milk, eggs to shopping</i>."
	}
	keyboard.InlineKeyboard = append(keyboard.InlineKeyboard, menuRow())
	return body, keyboard, rows.Err()
}

func (s *Service) ListView(ctx context.Context, list string) (string, telegram.InlineKeyboardMarkup, error) {
	list = NormalizeList(list)
	keyboard := telegram.InlineKeyboardMarkup{}
	var open, total int
	if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(sum(done=0),0),count(*) FROM list_items WHERE list=?`, list).Scan(&open, &total); err != nil {
		return "", keyboard, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id,body,done FROM list_items WHERE list=? ORDER BY done,id LIMIT 40`, list)
	if err != nil {
		return "", keyboard, err
	}
	defer rows.Close()
	var firstID int64
	for rows.Next() {
		var id int64
		var body string
		var done bool
		if err := rows.Scan(&id, &body, &done); err != nil {
			return "", keyboard, err
		}
		if firstID == 0 {
			firstID = id
		}
		mark := "⬜ "
		if done {
			mark = "✅ "
		}
		keyboard.InlineKeyboard = append(keyboard.InlineKeyboard, []telegram.InlineKeyboardButton{{Text: mark + clip(body, 48), CallbackData: fmt.Sprintf("list:tick:%d", id)}})
	}
	if err := rows.Err(); err != nil {
		return "", keyboard, err
	}
	text := fmt.Sprintf("🗒 <b>%s</b>\n", telegram.EscapeHTML(list))
	switch {
	case total == 0:
		text += "\nThis list is empty."
	case open == 0:
		text += "🎉 All done!"
	default:
		text += fmt.Sprintf("%d of %d left. Tap an item to tick it.", open, total)
	}
	if total > 40 {
		text += "\nShowing the first 40 items."
	}
	actions := []telegram.InlineKeyboardButton{{Text: "⬅ Lists", CallbackData: "list:home"}}
	if total > open {
		actions = append([]telegram.InlineKeyboardButton{{Text: "🧹 Clear done", CallbackData: fmt.Sprintf("list:clear:%d", firstID)}}, actions...)
	}
	keyboard.InlineKeyboard = append(keyboard.InlineKeyboard, actions, menuRow())
	return text, keyboard, nil
}

func (s *Service) ListOfItem(ctx context.Context, itemID int64) (string, error) {
	var list string
	err := s.db.QueryRowContext(ctx, `SELECT list FROM list_items WHERE id=?`, itemID).Scan(&list)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return list, err
}

func (s *Service) ToggleItem(ctx context.Context, itemID int64) (string, error) {
	if err := s.changeOne(ctx, `UPDATE list_items SET done=1-done WHERE id=?`, itemID); err != nil {
		return "", err
	}
	return s.ListOfItem(ctx, itemID)
}

func (s *Service) ClearDone(ctx context.Context, itemID int64) (string, error) {
	list, err := s.ListOfItem(ctx, itemID)
	if err != nil {
		return "", err
	}
	_, err = s.db.ExecContext(ctx, `DELETE FROM list_items WHERE list=? AND done=1`, list)
	return list, err
}
