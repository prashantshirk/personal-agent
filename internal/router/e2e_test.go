package router

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"filippo.io/age"
	"secondbrain/internal/config"
	"secondbrain/internal/db"
	"secondbrain/internal/files"
	"secondbrain/internal/reminders"
	"secondbrain/internal/scheduler"
	"secondbrain/internal/storage"
	"secondbrain/internal/telegram"
	"secondbrain/internal/tracker"
)

const (
	owner   = int64(42)
	hostile = "<b>& pay </i> \"now\""
	escaped = "&lt;b&gt;&amp; pay &lt;/i&gt;"
)

type apiCall struct {
	Method      string
	MessageID   int64
	Text        string `json:"text"`
	ParseMode   string `json:"parse_mode"`
	ReplyMarkup markup `json:"reply_markup"`
}

type fakeTelegram struct {
	server    *httptest.Server
	mu        sync.Mutex
	calls     []apiCall
	nextID    int64
	downloads chan string
	release   chan struct{}
}

func newFakeTelegram(t *testing.T) *fakeTelegram {
	t.Helper()
	f := &fakeTelegram{nextID: 1000, downloads: make(chan string, 16), release: make(chan struct{})}
	f.server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeTelegram) serve(w http.ResponseWriter, req *http.Request) {
	if strings.HasPrefix(req.URL.Path, "/file/") {
		name := filepath.Base(req.URL.Path)
		f.downloads <- name
		select {
		case <-f.release:
			_, _ = io.WriteString(w, "content of "+name)
		case <-req.Context().Done():
		}
		return
	}
	raw, _ := io.ReadAll(req.Body)
	call := apiCall{Method: filepath.Base(req.URL.Path)}
	_ = json.Unmarshal(raw, &call)
	if call.Method == "getFile" {
		var params struct {
			FileID string `json:"file_id"`
		}
		_ = json.Unmarshal(raw, &params)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": map[string]any{"file_id": params.FileID, "file_path": "docs/" + params.FileID}})
		return
	}
	f.mu.Lock()
	f.nextID++
	call.MessageID = f.nextID
	f.calls = append(f.calls, call)
	f.mu.Unlock()
	_, _ = fmt.Fprintf(w, `{"ok":true,"result":{"message_id":%d}}`, call.MessageID)
}

func (f *fakeTelegram) snapshot() []apiCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]apiCall(nil), f.calls...)
}

func (f *fakeTelegram) count(text string) int {
	n := 0
	for _, call := range f.snapshot() {
		if strings.Contains(call.Text, text) {
			n++
		}
	}
	return n
}

type bot struct {
	t        *testing.T
	fake     *fakeTelegram
	db       *db.DB
	router   *Router
	updateID int64
	cancel   context.CancelFunc
	stopOnce sync.Once
}

func testLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func prepareBot(t *testing.T) *bot {
	t.Helper()
	return prepareBotIn(t, t.TempDir(), newFakeTelegram(t))
}

func prepareBotIn(t *testing.T, dir string, fake *fakeTelegram) *bot {
	t.Helper()
	database, err := db.Open(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	identity, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	keyFile := filepath.Join(dir, "identity.txt")
	if err := os.WriteFile(keyFile, []byte(identity.String()+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{AllowedUserID: owner, DataDir: dir, TempDir: filepath.Join(dir, "tmp"), LocalStorageDir: filepath.Join(dir, "objects"), AgeRecipient: identity.Recipient().String(), AgeIdentityFile: keyFile}
	store, err := storage.NewLocal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	api := telegram.New("TOKEN", fake.server.URL, 5*time.Second)
	reminderService, err := reminders.New(database, api, "Asia/Kolkata", owner, testLogger())
	if err != nil {
		t.Fatal(err)
	}
	fileService := files.New(database, store)
	schedules := scheduler.New(database, api, nil, fileService, reminderService.Location(), cfg.TempDir, testLogger())
	schedules.SetReminders(reminderService)
	trackerService := tracker.New(database, api, reminderService.Location(), owner, testLogger())
	return &bot{t: t, fake: fake, db: database, updateID: 100,
		router: New(cfg, database, api, reminderService, nil, fileService, nil, schedules, trackerService, testLogger())}
}

func (b *bot) start() *bot {
	ctx, cancel := context.WithCancel(context.Background())
	b.cancel = cancel
	b.router.Start(ctx)
	b.t.Cleanup(func() { b.shutdown(2 * time.Second) })
	return b
}

func (b *bot) shutdown(grace time.Duration) {
	b.stopOnce.Do(func() {
		b.cancel()
		b.router.Shutdown(grace)
	})
}

func startBot(t *testing.T) *bot {
	t.Helper()
	b := prepareBot(t).start()
	t.Cleanup(func() {
		for _, call := range b.fake.snapshot() {
			checkMarkup(t, call.Method, call.Text, call.ParseMode == "HTML", call.ReplyMarkup)
		}
	})
	return b
}

func eventually(t *testing.T, what string, ready func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !ready() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (b *bot) enqueue(u telegram.Update) {
	b.t.Helper()
	if err := b.router.Enqueue(context.Background(), u); err != nil {
		b.t.Fatal(err)
	}
}

func (b *bot) run(u telegram.Update) []apiCall {
	b.t.Helper()
	b.updateID++
	u.UpdateID = b.updateID
	before := len(b.fake.snapshot())
	b.enqueue(u)
	eventually(b.t, fmt.Sprintf("update %d", u.UpdateID), func() bool {
		return b.number(`SELECT count(*) FROM inbox WHERE update_id=? AND (handled=1 OR error IS NOT NULL)`, u.UpdateID) == 1
	})
	var failure string
	_ = b.db.QueryRow(`SELECT COALESCE(error,'') FROM inbox WHERE update_id=?`, u.UpdateID).Scan(&failure)
	if failure != "" {
		b.t.Fatalf("update failed: %s", failure)
	}
	return b.fake.snapshot()[before:]
}

func textUpdate(id int64, text string) telegram.Update {
	return telegram.Update{UpdateID: id, Message: &telegram.Message{MessageID: id, From: &telegram.User{ID: owner}, Chat: telegram.Chat{ID: owner}, Text: text}}
}

func (b *bot) say(text string) []apiCall {
	b.t.Helper()
	return b.run(textUpdate(0, text))
}

func (b *bot) tap(data string) []apiCall {
	b.t.Helper()
	return b.run(telegram.Update{CallbackQuery: &telegram.CallbackQuery{ID: "q", From: telegram.User{ID: owner}, Message: &telegram.Message{MessageID: 7, Chat: telegram.Chat{ID: owner}}, Data: data}})
}

func (b *bot) number(query string, args ...any) int64 {
	b.t.Helper()
	var n int64
	if err := b.db.QueryRow(query, args...).Scan(&n); err != nil {
		b.t.Fatalf("%s: %v", query, err)
	}
	return n
}

func (b *bot) want(want int64, query string, args ...any) {
	b.t.Helper()
	if got := b.number(query, args...); got != want {
		b.t.Fatalf("%s = %d, want %d", query, got, want)
	}
}

func (b *bot) exec(query string, args ...any) {
	b.t.Helper()
	if _, err := b.db.Exec(query, args...); err != nil {
		b.t.Fatalf("%s: %v", query, err)
	}
}

func wantText(t *testing.T, calls []apiCall, text string) apiCall {
	t.Helper()
	for _, call := range calls {
		if strings.Contains(call.Text, text) {
			return call
		}
	}
	t.Fatalf("no reply contains %q in %+v", text, calls)
	return apiCall{}
}

func callbacks(keyboard markup) []string {
	var out []string
	for _, row := range keyboard.InlineKeyboard {
		for _, b := range row {
			out = append(out, b.CallbackData)
		}
	}
	return out
}

func wantButton(t *testing.T, call apiCall, prefix string) string {
	t.Helper()
	for _, data := range callbacks(call.ReplyMarkup) {
		if strings.HasPrefix(data, prefix) {
			return data
		}
	}
	t.Fatalf("no %q button in %v", prefix, callbacks(call.ReplyMarkup))
	return ""
}

var tagPattern = regexp.MustCompile(`<(/?)(b|i|u|s|code|pre)>`)
var entityPattern = regexp.MustCompile(`&(?:amp|lt|gt|quot);`)

func htmlProblem(body string) string {
	var open []string
	for _, tag := range tagPattern.FindAllStringSubmatch(body, -1) {
		if tag[1] == "" {
			open = append(open, tag[2])
			continue
		}
		if len(open) == 0 || open[len(open)-1] != tag[2] {
			return "unexpected " + tag[0]
		}
		open = open[:len(open)-1]
	}
	if len(open) > 0 {
		return fmt.Sprintf("unclosed %v", open)
	}
	if rest := entityPattern.ReplaceAllString(tagPattern.ReplaceAllString(body, ""), ""); strings.ContainsAny(rest, "<>&") {
		return "unescaped markup character"
	}
	return ""
}

func checkMarkup(t *testing.T, name, body string, isHTML bool, keyboard markup) {
	t.Helper()
	if isHTML {
		if problem := htmlProblem(body); problem != "" {
			t.Errorf("%s: %s in %q", name, problem, body)
		}
		if n := len([]rune(telegram.PlainText(body))); n == 0 || n > 4096 {
			t.Errorf("%s: visible text has %d characters", name, n)
		}
	}
	for _, row := range keyboard.InlineKeyboard {
		for _, b := range row {
			if b.Text == "" || b.CallbackData == "" || len(b.CallbackData) > 64 {
				t.Errorf("%s: invalid button %+v", name, b)
			}
		}
	}
}

func TestHTMLCheckerRejectsBrokenMarkup(t *testing.T) {
	for _, body := range []string{"<b>x", "x</b>", "<b><i>x</b></i>", "a & b", "a < b", "<b>& pay </i>"} {
		if htmlProblem(body) == "" {
			t.Errorf("accepted %q", body)
		}
	}
	if problem := htmlProblem("<b>a &amp; <i>b</i></b>"); problem != "" {
		t.Error(problem)
	}
}

func TestE2EDuplicateOtherUserAndEdit(t *testing.T) {
	b := startBot(t)
	b.enqueue(textUpdate(1, "/task once"))
	b.enqueue(textUpdate(1, "/task once"))
	stranger := textUpdate(2, "/task intruder")
	stranger.Message.From = &telegram.User{ID: 7}
	b.enqueue(stranger)
	b.enqueue(telegram.Update{UpdateID: 3, CallbackQuery: &telegram.CallbackQuery{ID: "q", From: telegram.User{ID: 7}, Data: "menu:tasks"}})
	b.say("/today")
	b.want(1, `SELECT count(*) FROM tasks`)
	b.want(0, `SELECT count(*) FROM inbox WHERE update_id IN (2,3)`)
	if n := b.fake.count("Task added"); n != 1 {
		t.Fatalf("%d confirmations, want 1", n)
	}
	edited := textUpdate(0, "/task edited").Message
	calls := b.run(telegram.Update{EditedMessage: edited})
	if len(calls) != 1 {
		t.Fatalf("edit produced %+v", calls)
	}
	wantText(t, calls, "don't apply edits")
	b.want(1, `SELECT count(*) FROM tasks`)
	b.want(0, `SELECT (SELECT count(*) FROM notes)+(SELECT count(*) FROM reminders)`)
}

func TestE2ERestartRunsOnlyUnstartedMessages(t *testing.T) {
	b := prepareBot(t)
	ctx := context.Background()
	for i, text := range []string{"/task interrupted", "/task waiting"} {
		u := textUpdate(int64(i+1), text)
		raw, _ := json.Marshal(u)
		id, _, err := b.db.LogUpdate(ctx, u.UpdateID, "text", string(raw))
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			if err := b.db.StartInbox(ctx, id); err != nil {
				t.Fatal(err)
			}
		}
	}
	b.start()
	eventually(t, "waiting task", func() bool { return b.fake.count("Task added") == 1 })
	b.say("/today")
	b.want(1, `SELECT count(*) FROM tasks`)
	b.want(1, `SELECT count(*) FROM tasks WHERE body='waiting'`)
	if n := b.fake.count("restarted while handling 1 message"); n != 1 {
		t.Fatalf("%d restart notices, want 1", n)
	}
	b.want(0, `SELECT count(*) FROM inbox WHERE handled=0 AND error IS NULL`)
}

func TestE2ETaskWithDueDateAndDoneButton(t *testing.T) {
	b := startBot(t)
	wantText(t, b.say("/task file GST | friday"), "file GST")
	var body, due string
	if err := b.db.QueryRow(`SELECT body,due_at FROM tasks`).Scan(&body, &due); err != nil {
		t.Fatal(err)
	}
	when, err := time.Parse(time.RFC3339Nano, due)
	if err != nil || body != "file GST" || when.In(b.router.reminders.Location()).Weekday() != time.Friday {
		t.Fatalf("task %q due %q: %v", body, due, err)
	}
	view := wantText(t, b.say("/tasks"), "file GST")
	wantText(t, b.tap(wantButton(t, view, "task:done:")), "Nothing open")
	b.want(1, `SELECT count(*) FROM tasks WHERE status='done'`)
}

func (b *bot) addPair() {
	due := time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano)
	b.exec(`INSERT INTO tasks(id,created_at,body) VALUES(3,?,'the task')`, due)
	b.exec(`INSERT INTO reminders(id,body,due_at,occurrence_at) VALUES(3,'the reminder',?,?)`, due, due)
}

func TestE2EDoneAsksWhenNumberIsAmbiguous(t *testing.T) {
	b := startBot(t)
	b.addPair()
	question := wantText(t, b.say("/done 3"), "Both a task and a reminder")
	b.want(1, `SELECT count(*) FROM tasks WHERE status='open'`)
	b.want(1, `SELECT count(*) FROM reminders WHERE status='scheduled'`)
	wantButton(t, question, "done:rem:3")
	b.tap(wantButton(t, question, "done:task:3"))
	b.want(1, `SELECT count(*) FROM tasks WHERE status='done'`)
	b.want(1, `SELECT count(*) FROM reminders WHERE status='scheduled'`)
}

func TestE2EStaleReminderButtonLeavesTaskOpen(t *testing.T) {
	b := startBot(t)
	b.addPair()
	wantText(t, b.tap("reminder:done:3:12345"), "Already handled")
	b.want(1, `SELECT count(*) FROM reminders WHERE status='scheduled'`)
	b.exec(`UPDATE reminders SET status='acked'`)
	for _, data := range []string{"reminder:done:3", "reminder:done:3:12345", "done:rem:3"} {
		b.tap(data)
		if b.number(`SELECT count(*) FROM tasks WHERE status='open'`) != 1 {
			t.Errorf("stale button %q completed task 3", data)
			b.exec(`UPDATE tasks SET status='open'`)
		}
	}
}

func TestE2EExpenseUndoAndView(t *testing.T) {
	b := startBot(t)
	reply := wantText(t, b.say("spent 250 on lunch"), "₹250")
	b.want(25000, `SELECT amount_paise FROM expenses WHERE category='food' AND note='lunch'`)
	calls := b.say("show me my expenses")
	wantText(t, calls, "Expenses ·")
	if len(calls) != 1 {
		t.Fatalf("expense phrase also triggered %+v", calls)
	}
	wantText(t, b.tap(wantButton(t, reply, "undo:exp:")), "Expense removed")
	b.want(0, `SELECT count(*) FROM expenses`)
	b.want(0, `SELECT count(*) FROM notes`)
}

func TestE2EShoppingList(t *testing.T) {
	b := startBot(t)
	view := wantText(t, b.say("add milk, eggs to shopping list"), "2 of 2 left")
	b.want(2, `SELECT count(*) FROM list_items WHERE list='shopping' AND body IN ('milk','eggs')`)
	wantText(t, b.tap(wantButton(t, view, "list:tick:")), "1 of 2 left")
	b.want(1, `SELECT done FROM list_items WHERE body='milk'`)
	b.want(0, `SELECT done FROM list_items WHERE body='eggs'`)
}

func TestE2EHabitAndBrief(t *testing.T) {
	b := startBot(t)
	view := wantText(t, b.say("/habit gym daily 7pm"), "gym")
	b.want(1, `SELECT count(*) FROM habits WHERE name='gym' AND remind_at='19:00' AND next_at IS NOT NULL`)
	wantText(t, b.tap(wantButton(t, view, "habit:done:")), "1-day streak")
	wantText(t, b.say("/brief 7:30"), "Morning brief is on")
	var next string
	if err := b.db.QueryRow(`SELECT next_at FROM schedules WHERE kind='agenda' AND status='scheduled' AND repeat_rule='daily'`).Scan(&next); err != nil {
		t.Fatal(err)
	}
	when, err := time.Parse(time.RFC3339Nano, next)
	if err != nil || when.In(b.router.reminders.Location()).Format("15:04") != "07:30" || !when.After(time.Now()) {
		t.Fatalf("brief at %q: %v", next, err)
	}
	wantText(t, b.say("/brief off"), "Morning brief is off")
	b.want(0, `SELECT count(*) FROM schedules WHERE status='scheduled'`)
}

var viewNames = []string{"home", "help", "today", "tasks", "reminders", "schedules", "files", "status", "expenses", "lists", "habits", "memories"}

func (b *bot) fill() {
	now := time.Now().UTC()
	stamp := now.Add(time.Minute).Format(time.RFC3339Nano)
	past := now.AddDate(-1, 0, 0).Format(time.RFC3339Nano)
	long := hostile + strings.Repeat(" <&>", 60)
	for i := 0; i < 25; i++ {
		b.exec(`INSERT INTO tasks(created_at,body,due_at) VALUES(?,?,?)`, past, long, past)
		b.exec(`INSERT INTO reminders(body,due_at,occurrence_at,repeat_rule,critical) VALUES(?,?,?,'daily',1)`, long, stamp, stamp)
		b.exec(`INSERT INTO schedules(chat_id,kind,prompt,next_at,repeat_rule,created_at) VALUES(?,'report',?,?,'daily',?)`, owner, long, stamp, past)
	}
	for i := 0; i < 4; i++ {
		b.exec(`INSERT INTO notes(created_at,body) VALUES(?,?)`, past, long)
		b.exec(`INSERT INTO habits(name,created_at) VALUES(?,?)`, long, past)
	}
	b.exec(`INSERT INTO list_items(list,body,created_at) VALUES(?,?,?)`, "<b>&", long, past)
	b.exec(`INSERT INTO expenses(created_at,spent_on,amount_paise,category,note) VALUES(?,?,100,?,?)`, past, now.In(b.router.reminders.Location()).Format("2006-01-02"), "<b>&", long)
	b.exec(`INSERT INTO files(id,created_at,name,mime,size,r2_key,tags,index_status,pages) VALUES(9,?,?,'application/pdf',2048,'k',?,'done',3)`, past, hostile, hostile)
	b.exec(`INSERT INTO jobs(type,status,error,finished_at) VALUES('index_file','failed',?,?)`, long, past)
}

func TestE2EViewsAreValidTelegramHTML(t *testing.T) {
	b := startBot(t)
	ctx := context.Background()
	check := func(name string, body string, keyboard markup, err error) {
		t.Helper()
		if err != nil {
			t.Errorf("%s: %v", name, err)
			return
		}
		checkMarkup(t, name, body, true, keyboard)
	}
	for _, name := range viewNames {
		body, keyboard, err := b.router.view(ctx, owner, name)
		check("empty "+name, body, keyboard, err)
	}
	b.fill()
	for _, name := range viewNames {
		body, keyboard, err := b.router.view(ctx, owner, name)
		check(name, body, keyboard, err)
		switch name {
		case "today", "tasks", "reminders", "schedules", "status", "expenses", "habits", "memories":
			if !strings.Contains(body, escaped[:len("&lt;b&gt;&amp;")]) {
				t.Errorf("%s does not show the escaped user text: %q", name, body)
			}
		}
	}
	body, keyboard, err := b.router.fileCard(ctx, 9)
	check("file card", body, keyboard, err)
	body, keyboard, err = b.router.filesView(ctx, "document", 0)
	check("file list", body, keyboard, err)
	body, keyboard, err = b.router.noteView(ctx, 1)
	check("note", body, keyboard, err)
	body, keyboard, err = b.router.tracker.ListView(ctx, "<b>&")
	check("list", body, keyboard, err)
	for _, data := range callbacks(menuKeyboard()) {
		edits := 0
		for _, call := range b.tap(data) {
			if call.Method == "editMessageText" {
				edits++
			}
		}
		if edits != 1 {
			t.Errorf("%s edited %d messages, want 1", data, edits)
		}
	}
	for _, text := range []string{"/task " + hostile, "/note " + hostile, "spent 10 on " + hostile, "/habit " + hostile, "/add " + hostile} {
		b.say(text)
	}
}

func TestE2EFileCardShowsExpiry(t *testing.T) {
	b := startBot(t)
	b.exec(`INSERT INTO files(id,created_at,name,r2_key,index_status) VALUES(8,?,'passport.pdf','k','done')`, time.Now().UTC().Format(time.RFC3339Nano))
	date := time.Now().AddDate(2, 0, 0)
	wantText(t, b.say("/expires 8 "+date.Format("2006-01-02")), "expires on")
	wantText(t, b.tap("file:open:8"), "Expires "+date.Format("2 Jan 2006"))
}

func document(id int64, name string) telegram.Update {
	u := textUpdate(id, "")
	u.Message.Document = &telegram.Document{FileID: name, FileName: name, MimeType: "text/plain", FileSize: 20}
	return u
}

func (b *bot) awaitDownload() {
	b.t.Helper()
	select {
	case <-b.fake.downloads:
	case <-time.After(3 * time.Second):
		b.t.Fatal("download did not start")
	}
}

func TestE2ESlowUploadsDoNotBlockText(t *testing.T) {
	b := startBot(t)
	b.enqueue(document(1, "one.txt"))
	b.enqueue(document(2, "two.txt"))
	b.awaitDownload()
	wantText(t, b.say("/task quick"), "quick")
	b.want(0, `SELECT count(*) FROM files`)
	close(b.fake.release)
	eventually(t, "both uploads", func() bool { return b.fake.count("📥 Saved") == 2 })
	b.want(2, `SELECT count(*) FROM files WHERE name IN ('one.txt','two.txt')`)
	b.want(2, `SELECT count(*) FROM jobs WHERE status='pending'`)
}

func TestE2EShutdownReturnsDuringUploadAndRestartRecovers(t *testing.T) {
	dir, fake := t.TempDir(), newFakeTelegram(t)
	b := prepareBotIn(t, dir, fake).start()
	b.enqueue(document(1, "stuck.txt"))
	b.awaitDownload()
	b.enqueue(document(2, "queued.txt"))
	started := time.Now()
	b.shutdown(100 * time.Millisecond)
	if took := time.Since(started); took > 3*time.Second {
		t.Fatalf("shutdown took %s", took)
	}
	if err := b.db.Close(); err != nil {
		t.Fatal(err)
	}
	close(fake.release)
	again := prepareBotIn(t, dir, fake).start()
	eventually(t, "queued upload", func() bool { return fake.count("📥 Saved queued.txt") == 1 })
	eventually(t, "restart notice", func() bool { return fake.count("restarted while handling 1 message") == 1 })
	again.want(1, `SELECT count(*) FROM files`)
}
