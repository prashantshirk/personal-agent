package router

import (
	"strings"
	"testing"
)

func TestPhrasesOpenTheRightFeature(t *testing.T) {
	for text, want := range map[string]string{"show me my expenses": "expenses", "my tasks": "tasks", "to-do": "tasks", "show reminders": "reminders", "/today": "today", "🏠 menu": "home", "schedules": "schedules"} {
		if got, ok := viewForText(text); !ok || got != want {
			t.Errorf("viewForText(%q)=%q %v, want %q", text, got, ok, want)
		}
	}
	for _, text := range []string{"show me passport", "find my tasks for school", "today was a good day", "/tasks please", "open"} {
		if got, ok := viewForText(text); ok {
			t.Errorf("viewForText(%q) captured as %q", text, got)
		}
	}
}

func TestParseListAdd(t *testing.T) {
	for text, want := range map[string]string{
		"add milk, eggs and bread to shopping": "shopping:milk|eggs|bread",
		"add tickets to Goa to travel list":    "travel:tickets to Goa",
		"put soap on my grocery list":          "grocery:soap",
	} {
		list, items, ok := parseListAdd(text)
		if got := list + ":" + strings.Join(items, "|"); !ok || got != want {
			t.Errorf("parseListAdd(%q)=%q %v, want %q", text, got, ok, want)
		}
	}
	for _, text := range []string{"add call the bank to my to-do list", "add rent to my task list", "add a meeting to calendar", "put it on the table"} {
		if list, _, ok := parseListAdd(text); ok {
			t.Errorf("parseListAdd(%q) captured into %q", text, list)
		}
	}
}
