package router

import (
	"context"
	"fmt"
	"strings"
	"time"

	"secondbrain/internal/files"
	"secondbrain/internal/telegram"
)

type button = telegram.InlineKeyboardButton
type markup = telegram.InlineKeyboardMarkup

var esc = telegram.EscapeHTML

const helpText = "🤖 <b>Second Brain</b>\nJust talk to me, or tap a button below.\n\n" +
	"<b>Capture</b>\n• <i>remind me to call mom at 6pm</i>\n• <i>file GST by Friday</i>\n• <i>spent 250 on lunch</i>\n• <i>add milk, eggs to shopping list</i>\n• Send a voice note, photo, file or link\n\n" +
	"<b>Find</b>\n• <i>find electricity bill</i> or /find\n• Filters: <code>type:pdf</code> <code>tag:tax</code> <code>after:2026-01-01</code>\n\n" +
	"<b>Reminders and tasks</b>\n/today /tasks /reminders /schedules\n/remind <code>when | text | daily</code>\n/task <code>text | due</code>\n/done <code>id</code> · /cancel <code>id</code>\n\n" +
	"<b>Daily life</b>\n/brief <code>7:30</code> — morning brief (<code>off</code> to stop)\n/expenses <code>month</code> · /spent <code>250 lunch</code>\n/lists · /habits · /habit <code>gym daily 7pm</code>\n/expires <code>file-id 2027-03-14</code>\n/memories — notes from this day (<code>weekly</code> / <code>off</code>)\n\n" +
	"<b>System</b>\n/menu /files /status /usage /backup /forget /reindex\n\n" +
	"🔒 Searches check your own notes and files first. The web is used only if nothing matches, or when you ask for it."

func menuKeyboard() markup {
	return markup{InlineKeyboard: [][]button{
		{{Text: "📅 Today", CallbackData: "menu:today"}, {Text: "✅ Tasks", CallbackData: "menu:tasks"}},
		{{Text: "⏰ Reminders", CallbackData: "menu:reminders"}, {Text: "🗓 Schedules", CallbackData: "menu:schedules"}},
		{{Text: "📂 Files", CallbackData: "menu:files"}, {Text: "🛒 Lists", CallbackData: "menu:lists"}},
		{{Text: "💸 Expenses", CallbackData: "menu:expenses"}, {Text: "🔥 Habits", CallbackData: "menu:habits"}},
		{{Text: "🕰 Memories", CallbackData: "menu:memories"}, {Text: "📊 Status", CallbackData: "menu:status"}},
		{{Text: "❓ Help", CallbackData: "menu:help"}},
	}}
}

func menuRow() []button { return []button{{Text: "⬅ Menu", CallbackData: "menu:home"}} }

func backToMenuKeyboard() markup { return markup{InlineKeyboard: [][]button{menuRow()}} }

func numberedRows(buttons []button, perRow int) [][]button {
	var rows [][]button
	for len(buttons) > perRow {
		rows = append(rows, buttons[:perRow])
		buttons = buttons[perRow:]
	}
	if len(buttons) > 0 {
		rows = append(rows, buttons)
	}
	return rows
}

func withMenu(rows [][]button) markup {
	return markup{InlineKeyboard: append(rows, menuRow())}
}

func friendlyTime(t, now time.Time) string {
	t = t.In(now.Location())
	clock := " " + t.Format("15:04")
	if t.Hour() == 23 && t.Minute() == 59 {
		clock = ""
	}
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	switch {
	case !t.Before(today) && t.Before(today.AddDate(0, 0, 1)):
		return "today" + clock
	case !t.Before(today) && t.Before(today.AddDate(0, 0, 2)):
		return "tomorrow" + clock
	case t.Year() == now.Year():
		return t.Format("Mon 2 Jan") + clock
	}
	return t.Format("2 Jan 2006") + clock
}

func (r *Router) view(ctx context.Context, chatID int64, name string) (string, markup, error) {
	switch name {
	case "home":
		return "🏠 <b>Second Brain</b>\nWhat would you like to see?", menuKeyboard(), nil
	case "help":
		return helpText, menuKeyboard(), nil
	case "today":
		body, err := r.reminders.Agenda(ctx)
		return body, withMenu([][]button{{{Text: "✅ Tasks", CallbackData: "menu:tasks"}, {Text: "⏰ Reminders", CallbackData: "menu:reminders"}}}), err
	case "tasks":
		return r.tasksView(ctx)
	case "reminders":
		return r.remindersView(ctx)
	case "schedules":
		return r.schedulesView(ctx, chatID)
	case "files":
		return "📂 <b>Your files</b>\nChoose a category, or use /find to search inside them.", filesCategoryKeyboard(), nil
	case "status":
		return r.status(ctx), withMenu([][]button{{{Text: "🔄 Refresh", CallbackData: "menu:status"}}}), nil
	case "expenses":
		return r.expensesView(ctx, "month")
	case "lists":
		return r.tracker.Lists(ctx)
	case "habits":
		return r.tracker.HabitsView(ctx)
	case "memories":
		return r.memoriesView(ctx)
	}
	return "", markup{}, fmt.Errorf("unknown view %q", name)
}

func (r *Router) sendView(ctx context.Context, chatID int64, name string) error {
	body, keyboard, err := r.view(ctx, chatID, name)
	if err != nil {
		return err
	}
	_, err = r.api.SendHTML(ctx, chatID, body, &keyboard)
	return err
}

func (r *Router) showView(ctx context.Context, q telegram.CallbackQuery, name, toast string) error {
	if q.Message == nil {
		return r.api.AnswerCallback(ctx, q.ID, "Unavailable")
	}
	body, keyboard, err := r.view(ctx, q.Message.Chat.ID, name)
	return r.showResult(ctx, q, body, keyboard, err, toast)
}

func (r *Router) showResult(ctx context.Context, q telegram.CallbackQuery, body string, keyboard markup, err error, toast string) error {
	if err != nil {
		return err
	}
	if q.Message == nil {
		return r.api.AnswerCallback(ctx, q.ID, "Unavailable")
	}
	if err := r.api.EditHTML(ctx, q.Message.Chat.ID, q.Message.MessageID, body, &keyboard); err != nil {
		if _, err := r.api.SendHTML(ctx, q.Message.Chat.ID, body, &keyboard); err != nil {
			return err
		}
	}
	return r.api.AnswerCallback(ctx, q.ID, toast)
}

func (r *Router) tasksView(ctx context.Context) (string, markup, error) {
	rows, err := r.reminders.Tasks(ctx)
	if err != nil {
		return "", markup{}, err
	}
	if len(rows) == 0 {
		return "✅ <b>Tasks</b>\n\nNothing open. 🎉\nAdd one: <i>file GST by Friday</i>", backToMenuKeyboard(), nil
	}
	now := time.Now().In(r.reminders.Location())
	var b strings.Builder
	fmt.Fprintf(&b, "✅ <b>Tasks</b> · %d open\n", len(rows))
	var buttons []button
	for i, row := range rows {
		if i == 20 {
			fmt.Fprintf(&b, "\n…and %d more", len(rows)-i)
			break
		}
		fmt.Fprintf(&b, "\n<b>%d.</b> %s", i+1, esc(clip(row.Body, 120)))
		if !row.Due.IsZero() {
			icon := "📆"
			if row.Due.Before(now) {
				icon = "🔴 overdue,"
			}
			fmt.Fprintf(&b, "\n    %s %s", icon, friendlyTime(row.Due, now))
		}
		buttons = append(buttons, button{Text: fmt.Sprintf("✅ %d", i+1), CallbackData: fmt.Sprintf("task:done:%d", row.ID)})
	}
	b.WriteString("\n\n<i>Tap a number to complete it.</i>")
	return b.String(), withMenu(numberedRows(buttons, 5)), nil
}

func (r *Router) remindersView(ctx context.Context) (string, markup, error) {
	rows, err := r.reminders.Reminders(ctx)
	if err != nil {
		return "", markup{}, err
	}
	if len(rows) == 0 {
		return "⏰ <b>Reminders</b>\n\nNothing coming up.\nAdd one: <i>remind me to call mom at 6pm</i>", backToMenuKeyboard(), nil
	}
	now := time.Now().In(r.reminders.Location())
	var b strings.Builder
	fmt.Fprintf(&b, "⏰ <b>Reminders</b> · %d active\n", len(rows))
	var buttons []button
	for i, row := range rows {
		if i == 20 {
			fmt.Fprintf(&b, "\n…and %d more", len(rows)-i)
			break
		}
		mark := ""
		if row.Critical {
			mark = "🚨 "
		}
		fmt.Fprintf(&b, "\n<b>%d.</b> %s%s\n    %s", i+1, mark, esc(clip(row.Body, 120)), friendlyTime(row.Due, now))
		if row.Repeat != "" {
			fmt.Fprintf(&b, " · 🔁 %s", esc(row.Repeat))
		}
		buttons = append(buttons, button{Text: fmt.Sprintf("✖ %d", i+1), CallbackData: fmt.Sprintf("rem:cancel:%d", row.ID)})
	}
	b.WriteString("\n\n<i>Tap ✖ to cancel one.</i>")
	return b.String(), withMenu(numberedRows(buttons, 5)), nil
}

var scheduleIcons = map[string]string{"report": "📰", "message": "💬", "send_file": "📤", "agenda": "🌅", "memories": "🕰"}

func (r *Router) schedulesView(ctx context.Context, chatID int64) (string, markup, error) {
	rows, err := r.schedules.Rows(ctx, chatID)
	if err != nil {
		return "", markup{}, err
	}
	if len(rows) == 0 {
		return "🗓 <b>Schedules</b>\n\nNothing scheduled.\nTry: <i>every day at 7am send me an AI news report</i>, or /brief <code>7:30</code>", backToMenuKeyboard(), nil
	}
	now := time.Now().In(r.reminders.Location())
	var b strings.Builder
	b.WriteString("🗓 <b>Schedules</b>\n")
	var buttons []button
	for i, row := range rows {
		if i == 20 {
			fmt.Fprintf(&b, "\n…and %d more", len(rows)-i)
			break
		}
		fmt.Fprintf(&b, "\n<b>%d.</b> %s %s\n    %s", i+1, scheduleIcons[row.Kind], esc(clip(row.Title, 100)), friendlyTime(row.Next, now))
		if row.Repeat != "" {
			fmt.Fprintf(&b, " · 🔁 %s", esc(row.Repeat))
		}
		buttons = append(buttons, button{Text: fmt.Sprintf("✖ %d", i+1), CallbackData: fmt.Sprintf("sched:cancel:%d", row.ID)})
	}
	b.WriteString("\n\n<i>Tap ✖ to stop one.</i>")
	return b.String(), withMenu(numberedRows(buttons, 5)), nil
}

func (r *Router) memoriesView(ctx context.Context) (string, markup, error) {
	loc := r.reminders.Location()
	rows, err := r.notes().Memories(ctx, time.Now(), loc)
	if err != nil {
		return "", markup{}, err
	}
	if len(rows) == 0 {
		return "🕰 <b>Memories</b>\n\nNothing from this day yet. Older notes will show up here as they build up.", backToMenuKeyboard(), nil
	}
	var b strings.Builder
	b.WriteString("🕰 <b>Memories</b>\n")
	var buttons []button
	for i, row := range rows {
		fmt.Fprintf(&b, "\n<b>%d.</b> <i>%s</i>\n%s\n", i+1, row.Created.In(loc).Format("2 Jan 2006"), esc(clip(row.Body, 400)))
		buttons = append(buttons, button{Text: fmt.Sprintf("📝 Open %d", i+1), CallbackData: fmt.Sprintf("note:view:%d", row.ID)})
	}
	return b.String(), withMenu(numberedRows(buttons, 3)), nil
}

func (r *Router) noteView(ctx context.Context, id int64) (string, markup, error) {
	note, err := r.notes().Get(ctx, id)
	if err != nil {
		return "", markup{}, err
	}
	body := fmt.Sprintf("📝 <b>Note</b> · <i>%s</i>\n\n%s", note.Created.In(r.reminders.Location()).Format("2 Jan 2006 15:04"), esc(clip(note.Body, 3000)))
	return body, markup{InlineKeyboard: [][]button{
		{{Text: "✅ Make it a task", CallbackData: fmt.Sprintf("note:task:%d", id)}, {Text: "🗑 Delete", CallbackData: fmt.Sprintf("note:ask:%d", id)}},
		menuRow(),
	}}, nil
}

func (r *Router) status(ctx context.Context) string {
	var queue, failed, tokens int
	var lastError, lastBackup string
	_ = r.db.QueryRowContext(ctx, `SELECT count(*) FROM jobs WHERE status IN ('pending','running')`).Scan(&queue)
	_ = r.db.QueryRowContext(ctx, `SELECT count(*) FROM jobs WHERE status='failed'`).Scan(&failed)
	_ = r.db.QueryRowContext(ctx, `SELECT COALESCE(error,'') FROM jobs WHERE status='failed' ORDER BY finished_at DESC LIMIT 1`).Scan(&lastError)
	_ = r.db.QueryRowContext(ctx, `SELECT COALESCE(max(created_at),'') FROM backups`).Scan(&lastBackup)
	loc := r.reminders.Location()
	now := time.Now().In(loc)
	_ = r.db.QueryRowContext(ctx, `SELECT COALESCE(sum(prompt_tokens+completion_tokens),0) FROM llm_usage WHERE day=?`, now.Format("2006-01-02")).Scan(&tokens)
	next := "none"
	if rows, err := r.reminders.Reminders(ctx); err == nil && len(rows) > 0 {
		next = fmt.Sprintf("%s — %s", clip(rows[0].Body, 60), friendlyTime(rows[0].Due, now))
	}
	backup := "never"
	if t, err := time.Parse(time.RFC3339Nano, lastBackup); err == nil {
		backup = friendlyTime(t, now)
	}
	health := "🟢 All good"
	if failed > 0 {
		health = fmt.Sprintf("🟠 %d file(s) failed to index\n    <i>%s</i>", failed, esc(clip(lastError, 100)))
	}
	return fmt.Sprintf("📊 <b>Status</b>\n%s\n\n⏱ Uptime: %s\n🧠 RAM free: %s · swap %s\n💾 Disk: %s\n📥 Files being indexed: %d\n🔐 Last backup: %s\n💬 AI tokens today: %d\n⏰ Next: %s",
		health, time.Since(r.startedAt).Round(time.Minute), readMem("MemAvailable"), readMem("SwapFree"), esc(diskUsage(r.cfg.DataDir)), queue, backup, tokens, esc(next))
}

func filesCategoryKeyboard() markup {
	return withMenu([][]button{
		{{Text: "📷 Photos", CallbackData: "files:cat:photo"}, {Text: "📄 Documents", CallbackData: "files:cat:document"}},
		{{Text: "🎬 Videos", CallbackData: "files:cat:video"}, {Text: "💻 Code", CallbackData: "files:cat:code"}},
		{{Text: "🗂 Other", CallbackData: "files:cat:other"}},
	})
}

var categoryTitles = map[string]string{"photo": "📷 Photos", "document": "📄 Documents", "video": "🎬 Videos", "code": "💻 Code", "other": "🗂 Other"}

var indexLabels = map[string]string{"done": "🔎 searchable", "pending": "⏳ waiting to be read", "running": "⏳ being read", "failed": "⚠️ couldn't be read", "skipped": "📦 stored only"}

const filesPerPage = 8

func (r *Router) filesView(ctx context.Context, category string, offset int) (string, markup, error) {
	rows, err := r.fileService.ListPage(ctx, category, filesPerPage+1, offset)
	if err != nil {
		return "", markup{}, err
	}
	more := len(rows) > filesPerPage
	if more {
		rows = rows[:filesPerPage]
	}
	title := categoryTitles[category]
	if title == "" {
		title = "Files"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "<b>%s</b>\n", title)
	if len(rows) == 0 {
		b.WriteString("\nNo files here yet. Send me one to save it.")
	}
	var buttons []button
	for i, row := range rows {
		fmt.Fprintf(&b, "\n<b>%d.</b> %s\n    %s · %s", offset+i+1, esc(clip(row.Name, 60)), formatBytes(row.Size), indexLabels[row.Status])
		buttons = append(buttons, button{Text: fmt.Sprint(offset + i + 1), CallbackData: fmt.Sprintf("file:open:%d", row.ID)})
	}
	if len(rows) > 0 {
		b.WriteString("\n\n<i>Tap a number to open a file.</i>")
	}
	keyboard := numberedRows(buttons, 4)
	var pages []button
	if offset > 0 {
		pages = append(pages, button{Text: "⬅ Newer", CallbackData: fmt.Sprintf("files:cat:%s:%d", category, max(0, offset-filesPerPage))})
	}
	if more {
		pages = append(pages, button{Text: "Older ➡", CallbackData: fmt.Sprintf("files:cat:%s:%d", category, offset+filesPerPage)})
	}
	if len(pages) > 0 {
		keyboard = append(keyboard, pages)
	}
	return b.String(), markup{InlineKeyboard: append(keyboard, []button{{Text: "⬅ Categories", CallbackData: "files:home"}})}, nil
}

func (r *Router) fileCard(ctx context.Context, id int64) (string, markup, error) {
	var name, mime, status, tags, created, expires string
	var size int64
	var pages int
	if err := r.db.QueryRowContext(ctx, `SELECT name,COALESCE(mime,''),COALESCE(index_status,''),COALESCE(tags,''),created_at,COALESCE(expires_at,''),COALESCE(size,0),COALESCE(pages,0) FROM files WHERE id=?`, id).Scan(&name, &mime, &status, &tags, &created, &expires, &size, &pages); err != nil {
		return "", markup{}, err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "📄 <b>%s</b>\n\n🆔 File #%d · %s\n%s", esc(clip(name, 120)), id, formatBytes(size), indexLabels[status])
	if pages > 1 {
		fmt.Fprintf(&b, " · %d pages", pages)
	}
	loc := r.reminders.Location()
	if t, err := time.Parse(time.RFC3339Nano, created); err == nil {
		fmt.Fprintf(&b, "\n📥 Saved %s", t.In(loc).Format("2 Jan 2006"))
	}
	if t, err := time.ParseInLocation("2006-01-02", expires, loc); err == nil {
		fmt.Fprintf(&b, "\n📆 Expires %s", t.Format("2 Jan 2006"))
	}
	if tags != "" {
		fmt.Fprintf(&b, "\n🏷 %s", esc(clip(tags, 200)))
	}
	return b.String(), markup{InlineKeyboard: [][]button{
		{{Text: "👁 Preview", CallbackData: fmt.Sprintf("file:preview:%d:1", id)}, {Text: "📤 Send", CallbackData: fmt.Sprintf("file:send:%d", id)}},
		{{Text: "🗑 Delete", CallbackData: fmt.Sprintf("file:ask:%d", id)}, {Text: "⬅ Back", CallbackData: "files:cat:" + files.Category(mime, name)}},
	}}, nil
}
