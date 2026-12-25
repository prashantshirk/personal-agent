package searchui

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"secondbrain/internal/search"
	"secondbrain/internal/telegram"
)

const messageLimit = 3800

var modeLabels = map[string]string{"or": "partial matches", "fuzzy": "similar spellings", "filter": "newest first"}

func Format(results []search.Result, mode string, offset, pageSize int, seq int64) (string, telegram.InlineKeyboardMarkup) {
	header := "🔍 <b>Search results</b>"
	if label := modeLabels[mode]; label != "" {
		header += " · " + label
	}
	if offset > 0 && pageSize > 0 {
		header += fmt.Sprintf(" · page %d", offset/pageSize+1)
	}
	var body strings.Builder
	body.WriteString(header + "\n")
	size := utf8.RuneCountInString(header)
	reserve := 200 * len(results)
	var buttons []telegram.InlineKeyboardButton
	for i, item := range results {
		number := offset + i + 1
		title, icon := item.Name, "📝"
		if item.Kind == "file" {
			icon = "📄"
		}
		if title == "" {
			title = item.Title
		}
		heading := fmt.Sprintf("\n%s <b>%d. %s</b>", icon, number, telegram.EscapeHTML(clip(oneLine(title), 60)))
		if item.Page > 0 {
			heading += fmt.Sprintf(" · p.%d", item.Page)
		}
		if item.Pages > 1 {
			heading += fmt.Sprintf(" (+%d more)", item.Pages-1)
		}
		heading += "\n"
		highlight := item.Highlight
		if highlight == "" {
			highlight = item.Snippet
		}
		snippet := markup(clip(oneLine(highlight), 200))
		if snippet != "" {
			snippet += "\n"
		}
		reserve -= 200
		if size+utf8.RuneCountInString(heading+snippet)+reserve > messageLimit {
			snippet = ""
		}
		size += utf8.RuneCountInString(heading + snippet)
		body.WriteString(heading + snippet)
		if item.Kind == "file" {
			buttons = append(buttons,
				telegram.InlineKeyboardButton{Text: fmt.Sprintf("👁 %d", number), CallbackData: fmt.Sprintf("file:preview:%d:%d", item.RefID, max(item.Page, 1))},
				telegram.InlineKeyboardButton{Text: fmt.Sprintf("📤 %d", number), CallbackData: fmt.Sprintf("file:send:%d", item.RefID)})
		} else {
			buttons = append(buttons, telegram.InlineKeyboardButton{Text: fmt.Sprintf("📝 %d", number), CallbackData: fmt.Sprintf("note:view:%d", item.RefID)})
		}
	}
	keyboard := telegram.InlineKeyboardMarkup{InlineKeyboard: [][]telegram.InlineKeyboardButton{}}
	for len(buttons) > 0 {
		count := min(4, len(buttons))
		keyboard.InlineKeyboard = append(keyboard.InlineKeyboard, buttons[:count])
		buttons = buttons[count:]
	}
	var paging []telegram.InlineKeyboardButton
	if seq > 0 && offset > 0 {
		paging = append(paging, telegram.InlineKeyboardButton{Text: "⬅ Prev", CallbackData: fmt.Sprintf("search:prev:%d", seq)})
	}
	if seq > 0 && len(results) == pageSize {
		paging = append(paging, telegram.InlineKeyboardButton{Text: "Next ➡", CallbackData: fmt.Sprintf("search:next:%d", seq)})
	}
	if len(paging) > 0 {
		keyboard.InlineKeyboard = append(keyboard.InlineKeyboard, paging)
	}
	return body.String(), keyboard
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

func clip(s string, limit int) string {
	runes := []rune(s)
	if len(runes) <= limit {
		return s
	}
	return string(runes[:limit-1]) + "…"
}

func markup(s string) string {
	s = telegram.EscapeHTML(s)
	if strings.Count(s, search.HighlightStart) > strings.Count(s, search.HighlightEnd) {
		s += search.HighlightEnd
	}
	return strings.NewReplacer(search.HighlightStart, "<b>", search.HighlightEnd, "</b>").Replace(s)
}
