package router

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"secondbrain/internal/notes"
	"secondbrain/internal/reminders"
	"secondbrain/internal/telegram"
	"secondbrain/internal/tracker"
)

var viewCommands = map[string]string{
	"/menu": "home", "/help": "help", "/today": "today", "/tasks": "tasks", "/reminders": "reminders",
	"/schedules": "schedules", "/status": "status", "/lists": "lists", "/habits": "habits", "/memories": "memories", "/expenses": "expenses",
	"📅 today": "today", "✅ tasks": "tasks", "🏠 menu": "home",
}

var viewPhrase = regexp.MustCompile(`^(?:show(?: me)?|list|open|view|see)?\s*(?:all )?(?:my |the )?(today|agenda|tasks?|to-?dos?|reminders?|schedules?|expenses|spending|lists|habits|memories)[.?!]*$`)
var viewWords = map[string]string{"today": "today", "agenda": "today", "expenses": "expenses", "spending": "expenses", "lists": "lists", "habits": "habits", "memories": "memories"}
var addToList = regexp.MustCompile(`(?i)^(?:add|put)\s+(.+)\s+(?:to|on|in)\s+(?:my |the )?(.+?)(\s+list)?[.!]*$`)
var reservedList = regexp.MustCompile(`^(?:to-?\s?dos?|tasks?|reminders?|notes?|calendar|schedule|habits?|expenses?)$`)
var itemSplit = regexp.MustCompile(`(?i)\s*(?:,|\n|;)\s*(?:and\s+)?|\s+and\s+`)
var habitTime = regexp.MustCompile(`(?i)^(.+?)(?:\s+(?:daily|every ?day))?(?:\s+(?:at\s+)?(\d{1,2}(?::\d{2})?\s*(?:am|pm)?))?$`)
var bareLink = regexp.MustCompile(`^https?://\S+$`)
var anyLink = regexp.MustCompile(`https?://\S+`)

func viewForText(lower string) (string, bool) {
	if name, ok := viewCommands[lower]; ok {
		return name, true
	}
	match := viewPhrase.FindStringSubmatch(lower)
	if match == nil {
		return "", false
	}
	word := match[1]
	if name, ok := viewWords[word]; ok {
		return name, true
	}
	switch {
	case strings.HasPrefix(word, "task"), strings.HasPrefix(word, "to"):
		return "tasks", true
	case strings.HasPrefix(word, "reminder"):
		return "reminders", true
	}
	return "schedules", true
}

func parseListAdd(text string) (list string, items []string, ok bool) {
	match := addToList.FindStringSubmatch(strings.TrimSpace(text))
	if match == nil {
		return "", nil, false
	}
	list = strings.ToLower(strings.TrimSpace(match[2]))
	if reservedList.MatchString(list) {
		return "", nil, false
	}
	if match[3] == "" && list != "shopping" && list != "grocery" && list != "groceries" {
		return "", nil, false
	}
	return list, splitItems(match[1]), true
}

func splitItems(text string) []string {
	var items []string
	for _, item := range itemSplit.Split(text, -1) {
		if item = strings.TrimSpace(item); item != "" {
			items = append(items, item)
		}
	}
	return items
}

func argument(text, command string) (string, bool) {
	if len(text) < len(command) || !strings.EqualFold(text[:len(command)], command) {
		return "", false
	}
	rest := text[len(command):]
	if rest != "" && rest[0] != ' ' && rest[0] != '\n' {
		return "", false
	}
	return strings.TrimSpace(rest), true
}

func (r *Router) notes() *notes.Service { return notes.New(r.db) }

func (r *Router) say(ctx context.Context, chatID int64, body string, rows ...[]button) error {
	var keyboard *markup
	if len(rows) > 0 {
		keyboard = &markup{InlineKeyboard: rows}
	}
	_, err := r.api.SendHTML(ctx, chatID, body, keyboard)
	return err
}

func (r *Router) handleFeature(ctx context.Context, chatID int64, text string, origin int64) (bool, error) {
	lower := strings.ToLower(text)
	if name, ok := viewForText(lower); ok {
		return true, r.sendView(ctx, chatID, name)
	}
	if arg, ok := argument(text, "/expenses"); ok {
		body, keyboard, err := r.expensesView(ctx, strings.ToLower(arg))
		if err != nil {
			return true, r.say(ctx, chatID, "Use /expenses <code>today</code>, <code>week</code>, <code>month</code>, <code>year</code> or <code>2026-12</code>.")
		}
		_, err = r.api.SendHTML(ctx, chatID, body, &keyboard)
		return true, err
	}
	if arg, ok := argument(text, "/spent"); ok {
		amount, category, note, valid := tracker.ParseAmount(arg)
		if !valid {
			return true, r.say(ctx, chatID, "Use /spent <code>250 lunch</code>")
		}
		return true, r.recordExpense(ctx, chatID, amount, category, note, origin)
	}
	if amount, category, note, ok := tracker.ParseSpent(text); ok {
		return true, r.recordExpense(ctx, chatID, amount, category, note, origin)
	}
	if arg, ok := argument(text, "/list"); ok {
		return true, r.sendList(ctx, chatID, arg)
	}
	if arg, ok := argument(text, "/add"); ok {
		list, items, valid := parseListAdd("add " + arg)
		if !valid {
			list, items = "shopping", splitItems(arg)
		}
		return true, r.addToList(ctx, chatID, list, items, origin)
	}
	if list, items, ok := parseListAdd(text); ok {
		return true, r.addToList(ctx, chatID, list, items, origin)
	}
	if arg, ok := argument(text, "/habit"); ok {
		return true, r.addHabit(ctx, chatID, arg, origin)
	}
	if arg, ok := argument(text, "/brief"); ok {
		return true, r.setBrief(ctx, chatID, arg)
	}
	if arg, ok := argument(text, "/memories"); ok {
		return true, r.setMemories(ctx, chatID, strings.ToLower(arg))
	}
	if arg, ok := argument(text, "/expires"); ok {
		return true, r.setExpiry(ctx, chatID, arg)
	}
	if arg, ok := argument(text, "/save"); ok {
		return true, r.saveLink(ctx, chatID, arg, origin)
	}
	if _, ok := argument(text, "/reindex"); ok {
		return true, r.reindex(ctx, chatID)
	}
	if bareLink.MatchString(text) {
		return true, r.say(ctx, chatID, "🔗 "+esc(text)+"\n\nSave this to read later?", []button{{Text: "🔖 Save", CallbackData: "link:save"}, {Text: "✖ No", CallbackData: "msg:close"}})
	}
	return false, nil
}

func (r *Router) recordExpense(ctx context.Context, chatID, amount int64, category, note string, origin int64) error {
	id, err := r.tracker.AddExpense(ctx, amount, category, note, origin)
	if err != nil {
		return err
	}
	return r.say(ctx, chatID, fmt.Sprintf("💸 <b>%s</b> · %s\n%s", tracker.FormatRupees(amount), esc(category), esc(note)),
		[]button{{Text: "↩️ Undo", CallbackData: fmt.Sprintf("undo:exp:%d", id)}, {Text: "📊 This month", CallbackData: "menu:expenses"}})
}

func (r *Router) expensesView(ctx context.Context, period string) (string, markup, error) {
	if period == "" {
		period = "month"
	}
	body, err := r.tracker.ExpenseSummary(ctx, period)
	return body, tracker.ExpenseKeyboard(period), err
}

func (r *Router) sendList(ctx context.Context, chatID int64, list string) error {
	if list == "" {
		return r.sendView(ctx, chatID, "lists")
	}
	body, keyboard, err := r.tracker.ListView(ctx, list)
	if err != nil {
		return err
	}
	_, err = r.api.SendHTML(ctx, chatID, body, &keyboard)
	return err
}

func (r *Router) addToList(ctx context.Context, chatID int64, list string, items []string, origin int64) error {
	if len(items) == 0 {
		return r.say(ctx, chatID, "Use /add <code>milk, eggs to shopping</code>")
	}
	if err := r.tracker.AddItems(ctx, list, items, origin); err != nil {
		return err
	}
	return r.sendList(ctx, chatID, list)
}

func (r *Router) addHabit(ctx context.Context, chatID int64, arg string, origin int64) error {
	match := habitTime.FindStringSubmatch(arg)
	if arg == "" || match == nil {
		return r.say(ctx, chatID, "Use /habit <code>gym daily 7pm</code>")
	}
	if _, err := r.tracker.AddHabit(ctx, strings.TrimSpace(match[1]), strings.TrimSpace(match[2]), origin); err != nil {
		return r.say(ctx, chatID, "I couldn't add that habit: "+esc(err.Error()))
	}
	return r.sendView(ctx, chatID, "habits")
}

func (r *Router) setBrief(ctx context.Context, chatID int64, arg string) error {
	when, topic, _ := strings.Cut(arg, "|")
	when, topic = strings.TrimSpace(when), strings.TrimSpace(topic)
	switch strings.ToLower(when) {
	case "":
		return r.say(ctx, chatID, "🌅 <b>Morning brief</b>\n\nSet a time: /brief <code>7:30</code>\nAdd a web topic: /brief <code>7:30 | AI news</code>\nStop it: /brief <code>off</code>")
	case "off", "stop":
		if err := r.schedules.StopBrief(ctx, chatID); err != nil && !errors.Is(err, reminders.ErrNotFound) {
			return err
		}
		return r.say(ctx, chatID, "🌅 Morning brief is off.")
	}
	next, err := r.schedules.SetBrief(ctx, chatID, when, topic)
	if err != nil {
		return r.say(ctx, chatID, "I couldn't understand that time. Try /brief <code>7:30</code>")
	}
	body := "🌅 Morning brief is on. First one: <b>" + friendlyTime(next, time.Now().In(r.reminders.Location())) + "</b>, then every day."
	if topic != "" {
		body += "\n📰 With: " + esc(topic)
	}
	return r.say(ctx, chatID, body)
}

func (r *Router) setMemories(ctx context.Context, chatID int64, arg string) error {
	if arg != "weekly" && arg != "off" {
		return r.say(ctx, chatID, "Use /memories, /memories <code>weekly</code> or /memories <code>off</code>.")
	}
	next, err := r.schedules.SetMemories(ctx, chatID, arg == "weekly")
	if err != nil && !errors.Is(err, reminders.ErrNotFound) {
		return err
	}
	if arg == "off" {
		return r.say(ctx, chatID, "🕰 Weekly memories are off.")
	}
	return r.say(ctx, chatID, "🕰 Weekly memories are on. First one: <b>"+friendlyTime(next, time.Now().In(r.reminders.Location()))+"</b>.")
}

func (r *Router) setExpiry(ctx context.Context, chatID int64, arg string) error {
	idText, date, _ := strings.Cut(arg, " ")
	id, err := strconv.ParseInt(strings.TrimPrefix(idText, "#"), 10, 64)
	if err != nil || strings.TrimSpace(date) == "" {
		return r.say(ctx, chatID, "Use /expires <code>8 2027-03-14</code>. The number is the file ID shown when you open a file.")
	}
	expiry, err := r.reminders.SetExpiry(ctx, id, strings.TrimSpace(date))
	if err != nil {
		return r.say(ctx, chatID, "I couldn't set that expiry: "+esc(err.Error()))
	}
	return r.say(ctx, chatID, fmt.Sprintf("📆 File #%d expires on <b>%s</b>. I'll remind you 30, 7 and 1 days before.", id, expiry.In(r.reminders.Location()).Format("2 Jan 2006")),
		[]button{{Text: "📄 Open file", CallbackData: fmt.Sprintf("file:open:%d", id)}})
}

func (r *Router) saveLink(ctx context.Context, chatID int64, link string, origin int64) error {
	if parsed, err := url.Parse(link); err != nil || parsed.Host == "" {
		return r.say(ctx, chatID, "Use /save <code>https://example.com/article</code>")
	}
	if r.brain == nil {
		if _, err := r.notes().AddWithOrigin(ctx, link+"\n#link", noteSource(origin), origin); err != nil {
			return err
		}
		return r.say(ctx, chatID, "🔖 Saved the link.")
	}
	placeholderID, _ := r.api.SendMessageID(ctx, chatID, "🔖 Saving and summarising…")
	linkCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
	body, err := r.brain.SaveLink(linkCtx, link, origin)
	cancel()
	if err != nil {
		body = "I couldn't save that link: " + esc(err.Error())
	}
	if placeholderID > 0 && r.api.EditHTML(ctx, chatID, placeholderID, body, nil) == nil {
		return nil
	}
	return r.say(ctx, chatID, body)
}

func (r *Router) reindex(ctx context.Context, chatID int64) error {
	if r.fileService == nil {
		return r.say(ctx, chatID, "File storage is not configured.")
	}
	count, err := r.fileService.Reindex(ctx)
	if err != nil {
		return err
	}
	return r.say(ctx, chatID, fmt.Sprintf("🔄 Reading %d file(s) again in the background. /status shows how many are left.", count))
}

func (r *Router) exportExpenses(ctx context.Context, chatID int64, period string) error {
	dir, err := os.MkdirTemp(r.cfg.TempDir, "expenses-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "expenses.csv")
	if err := r.tracker.ExportCSV(ctx, path, period); err != nil {
		return err
	}
	return r.api.SendFile(ctx, chatID, path, "expenses-"+period+".csv", "text/csv")
}

func (r *Router) completeByID(ctx context.Context, chatID int64, arg string) error {
	kind := strings.ToLower(arg)
	id, err := strconv.ParseInt(strings.TrimLeft(kind, "tr#"), 10, 64)
	if err != nil {
		return r.say(ctx, chatID, "Use /done <code>3</code>, or open /tasks and tap a number.")
	}
	reminder, task, err := r.reminders.ActiveKinds(ctx, id)
	if err != nil {
		return err
	}
	if strings.HasPrefix(kind, "t") {
		reminder = false
	} else if strings.HasPrefix(kind, "r") {
		task = false
	}
	switch {
	case reminder && task:
		return r.say(ctx, chatID, fmt.Sprintf("Both a task and a reminder have the number %d. Which one is done?", id),
			[]button{{Text: "✅ Task", CallbackData: fmt.Sprintf("done:task:%d", id)}, {Text: "⏰ Reminder", CallbackData: fmt.Sprintf("done:rem:%d", id)}})
	case reminder:
		err = r.reminders.Done(ctx, id)
	case task:
		err = r.reminders.CompleteTask(ctx, id)
	default:
		return r.say(ctx, chatID, fmt.Sprintf("I couldn't find an open task or reminder with the number %d.", id))
	}
	if err != nil {
		return err
	}
	return r.say(ctx, chatID, "✅ Marked done.")
}

func (r *Router) deleteNote(ctx context.Context, id int64) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, statement := range []string{
		`DELETE FROM search_fts WHERE kind='note' AND CAST(ref_id AS INTEGER)=?`,
		`DELETE FROM search_tri WHERE kind='note' AND CAST(ref_id AS INTEGER)=?`,
		`DELETE FROM notes WHERE id=?`,
	} {
		if _, err := tx.ExecContext(ctx, statement, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (r *Router) handleFeatureCallback(ctx context.Context, q telegram.CallbackQuery, parts []string) (bool, error) {
	if q.Message == nil || len(parts) < 2 {
		return false, nil
	}
	chatID, msgID := q.Message.Chat.ID, q.Message.MessageID
	action := parts[0] + ":" + parts[1]
	switch action {
	case "msg:close":
		_ = r.api.DeleteMessage(ctx, chatID, msgID)
		return true, r.api.AnswerCallback(ctx, q.ID, "")
	case "list:home":
		return true, r.showView(ctx, q, "lists", "")
	case "link:save":
		link := anyLink.FindString(q.Message.Text)
		if link == "" {
			return true, r.api.AnswerCallback(ctx, q.ID, "I couldn't find the link")
		}
		_ = r.api.AnswerCallback(ctx, q.ID, "Saving…")
		_ = r.api.DeleteMessage(ctx, chatID, msgID)
		return true, r.saveLink(ctx, chatID, link, 0)
	}
	if len(parts) < 3 {
		return false, nil
	}
	if action == "exp:sum" {
		body, keyboard, err := r.expensesView(ctx, parts[2])
		return true, r.showResult(ctx, q, body, keyboard, err, "")
	}
	if action == "exp:csv" {
		_ = r.api.AnswerCallback(ctx, q.ID, "Preparing the file…")
		return true, r.exportExpenses(ctx, chatID, parts[2])
	}
	id, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil {
		return false, nil
	}
	gone := func(err error, view, toast string) (bool, error) {
		if err != nil {
			toast = "Already done or removed"
		}
		return true, r.showView(ctx, q, view, toast)
	}
	replace := func(err error, body string) (bool, error) {
		if err != nil {
			return true, r.api.AnswerCallback(ctx, q.ID, "Already done or removed")
		}
		r.clearMessage(ctx, chatID, msgID, body)
		return true, r.api.AnswerCallback(ctx, q.ID, "")
	}
	switch action {
	case "task:done":
		return gone(r.reminders.CompleteTask(ctx, id), "tasks", "✅ Done")
	case "rem:cancel":
		return gone(r.reminders.Cancel(ctx, id), "reminders", "Cancelled")
	case "sched:cancel":
		return gone(r.schedules.Cancel(ctx, chatID, id), "schedules", "Stopped")
	case "done:task":
		return replace(r.reminders.CompleteTask(ctx, id), "✅ Task done.")
	case "done:rem":
		return replace(r.reminders.Done(ctx, id), "✅ Reminder done.")
	case "undo:note":
		return replace(r.deleteNote(ctx, id), "↩️ Note removed.")
	case "undo:task":
		_, err := r.db.ExecContext(ctx, `DELETE FROM tasks WHERE id=?`, id)
		return replace(err, "↩️ Task removed.")
	case "undo:rem":
		return replace(r.reminders.Cancel(ctx, id), "↩️ Reminder cancelled.")
	case "undo:exp":
		return replace(r.tracker.DeleteExpense(ctx, id), "↩️ Expense removed.")
	case "note:view":
		body, keyboard, err := r.noteView(ctx, id)
		if err != nil {
			return true, r.api.AnswerCallback(ctx, q.ID, "That note no longer exists")
		}
		if _, err := r.api.SendHTML(ctx, chatID, body, &keyboard); err != nil {
			return true, err
		}
		return true, r.api.AnswerCallback(ctx, q.ID, "")
	case "note:task":
		note, err := r.notes().Get(ctx, id)
		if err != nil {
			return true, r.api.AnswerCallback(ctx, q.ID, "That note no longer exists")
		}
		if _, err := r.reminders.AddTask(ctx, clip(note.Body, 500)); err != nil {
			return true, err
		}
		return true, r.api.AnswerCallback(ctx, q.ID, "✅ Added to your tasks")
	case "note:ask":
		return true, r.showResult(ctx, q, "🗑 Delete this note permanently?", markup{InlineKeyboard: [][]button{{{Text: "🗑 Delete", CallbackData: fmt.Sprintf("undo:note:%d", id)}, {Text: "Keep", CallbackData: "msg:close"}}}}, nil, "")
	case "file:open":
		body, keyboard, err := r.fileCard(ctx, id)
		if err != nil {
			return true, r.api.AnswerCallback(ctx, q.ID, "That file no longer exists")
		}
		return true, r.showResult(ctx, q, body, keyboard, nil, "")
	case "file:ask":
		if r.fileService == nil {
			return true, r.api.AnswerCallback(ctx, q.ID, "File storage is unavailable")
		}
		actionID, err := r.fileService.RequestDelete(ctx, id)
		if err != nil {
			return true, r.api.AnswerCallback(ctx, q.ID, "That file no longer exists")
		}
		body, _, _ := r.fileCard(ctx, id)
		return true, r.showResult(ctx, q, body+"\n\n⚠️ <b>Delete this file permanently?</b>", deleteKeyboard(actionID), nil, "")
	case "list:open", "list:tick", "list:clear":
		var list string
		var err error
		switch parts[1] {
		case "open":
			list, err = r.tracker.ListOfItem(ctx, id)
		case "tick":
			list, err = r.tracker.ToggleItem(ctx, id)
		case "clear":
			list, err = r.tracker.ClearDone(ctx, id)
		}
		if err != nil {
			return true, r.showView(ctx, q, "lists", "That list has changed")
		}
		body, keyboard, err := r.tracker.ListView(ctx, list)
		return true, r.showResult(ctx, q, body, keyboard, err, "")
	case "habit:done", "habit:skip":
		day := ""
		if len(parts) > 3 {
			day = parts[3]
		}
		line, err := r.tracker.LogHabit(ctx, id, day, parts[1])
		if err != nil {
			return true, r.api.AnswerCallback(ctx, q.ID, "That habit no longer exists")
		}
		return true, r.showView(ctx, q, "habits", telegram.PlainText(line))
	case "habit:remove":
		return gone(r.tracker.RemoveHabit(ctx, id), "habits", "Removed")
	}
	return false, nil
}

func deleteKeyboard(actionID int64) markup {
	return markup{InlineKeyboard: [][]button{{{Text: "🗑 Delete permanently", CallbackData: fmt.Sprintf("delete:yes:%d", actionID)}, {Text: "Keep file", CallbackData: fmt.Sprintf("delete:no:%d", actionID)}}}}
}
