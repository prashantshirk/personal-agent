package searchui

import (
	"strings"
	"testing"
	"unicode/utf8"

	"secondbrain/internal/search"
)

func TestFormatEscapesHighlightsAndPages(t *testing.T) {
	results := make([]search.Result, 10)
	for i := range results {
		results[i] = search.Result{Kind: "file", RefID: 7, Page: 3, Pages: 2, Name: strings.Repeat("<a&b>", 30), Highlight: strings.Repeat("<x> ", 45) + "\x02match" + strings.Repeat("&", 200)}
	}
	results[9] = search.Result{Kind: "note", RefID: 4, Name: "n"}
	body, keyboard := Format(results, "and", 10, 10, 5)
	if utf8.RuneCountInString(body) >= 3900 || strings.Contains(body, "<x>") || strings.Count(body, "<b>") != strings.Count(body, "</b>") {
		t.Fatalf("unsafe message (%d runes): %s", utf8.RuneCountInString(body), body)
	}
	rows := keyboard.InlineKeyboard
	if rows[0][0].CallbackData != "file:preview:7:3" || rows[0][1].CallbackData != "file:send:7" {
		t.Fatalf("file buttons: %+v", rows[0])
	}
	last := rows[len(rows)-1]
	if len(last) != 2 || last[0].CallbackData != "search:prev:5" || last[1].CallbackData != "search:next:5" {
		t.Fatalf("paging: %+v", last)
	}
	body, keyboard = Format([]search.Result{{Kind: "note", RefID: 4, Name: "n", Highlight: "\x02hit\x03"}}, "and", 0, 1, 0)
	if !strings.Contains(body, "<b>hit</b>") || len(keyboard.InlineKeyboard) != 1 || keyboard.InlineKeyboard[0][0].CallbackData != "note:view:4" {
		t.Fatalf("note result: %s %+v", body, keyboard)
	}
}
