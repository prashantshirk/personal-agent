package tracker

import (
	"errors"
	"log/slog"
	"strings"
	"time"

	"secondbrain/internal/db"
	"secondbrain/internal/telegram"
)

var ErrNotFound = errors.New("not found")

const dayFormat = "2006-01-02"

type Service struct {
	db     *db.DB
	api    *telegram.Client
	loc    *time.Location
	chatID int64
	log    *slog.Logger
	now    func() time.Time
}

func New(database *db.DB, api *telegram.Client, loc *time.Location, chatID int64, logger *slog.Logger) *Service {
	return &Service{db: database, api: api, loc: loc, chatID: chatID, log: logger, now: time.Now}
}

func (s *Service) today() time.Time {
	now := s.now().In(s.loc)
	return time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, s.loc)
}

func clip(text string, limit int) string {
	runes := []rune(strings.Join(strings.Fields(text), " "))
	if len(runes) <= limit {
		return string(runes)
	}
	return string(runes[:limit-1]) + "…"
}

func menuRow() []telegram.InlineKeyboardButton {
	return []telegram.InlineKeyboardButton{{Text: "⬅ Menu", CallbackData: "menu:home"}}
}
