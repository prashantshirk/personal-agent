package router

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"secondbrain/internal/backup"
	"secondbrain/internal/config"
	"secondbrain/internal/convert"
	"secondbrain/internal/db"
	"secondbrain/internal/files"
	"secondbrain/internal/llm"
	"secondbrain/internal/notes"
	"secondbrain/internal/ntfy"
	"secondbrain/internal/reminders"
	"secondbrain/internal/scheduler"
	"secondbrain/internal/search"
	"secondbrain/internal/searchui"
	"secondbrain/internal/stt"
	"secondbrain/internal/telegram"
	"secondbrain/internal/tracker"
)

type Router struct {
	cfg         config.Config
	db          *db.DB
	api         *telegram.Client
	log         *slog.Logger
	startedAt   time.Time
	reminders   *reminders.Service
	brain       *llm.Brain
	fileService *files.Service
	backups     *backup.Service
	schedules   *scheduler.Service
	tracker     *tracker.Service
	base        context.Context
	stop        context.CancelFunc
	workers     sync.WaitGroup
	lanes       map[string]chan queued
	// searchMu/searches/searchSeq hold only the last page of in-memory
	// search state (query + offset), keyed by a small sequence number in
	// the callback. No file or note contents are stored here, the map is
	// capped, and a restart simply makes old Next/Prev buttons expire.
	searchMu  sync.Mutex
	searches  map[int64]searchState
	searchSeq int64
}

type searchState struct {
	query  string
	offset int
}

func New(cfg config.Config, database *db.DB, api *telegram.Client, reminderService *reminders.Service, brain *llm.Brain, fileService *files.Service, backupService *backup.Service, scheduleService *scheduler.Service, trackerService *tracker.Service, logger *slog.Logger) *Router {
	return &Router{cfg: cfg, db: database, api: api, log: logger, reminders: reminderService, brain: brain, fileService: fileService, backups: backupService, schedules: scheduleService, tracker: trackerService, startedAt: time.Now(), searches: make(map[int64]searchState)}
}
func AllowedUser(userID, allowed int64) bool { return userID != 0 && userID == allowed }

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	if n <= 1 {
		return string(r[:n])
	}
	return string(r[:n-1]) + "…"
}

// splitMessage splits on newlines where possible, never breaking a rune,
// so long Telegram answers are sent as several short messages instead of
// one message that Telegram rejects for being over 4096 characters.
func splitMessage(text string, max int) []string {
	if max <= 0 {
		max = 3900
	}
	var out []string
	runes := []rune(text)
	for len(runes) > 0 {
		if len(runes) <= max {
			out = append(out, string(runes))
			break
		}
		cut := max
		for i := max - 1; i > max/2; i-- {
			if runes[i] == '\n' {
				cut = i
				break
			}
		}
		out = append(out, string(runes[:cut]))
		runes = runes[cut:]
		for len(runes) > 0 && runes[0] == '\n' {
			runes = runes[1:]
		}
	}
	return out
}

func (r *Router) sendLong(ctx context.Context, chatID int64, text string) error {
	for _, chunk := range splitMessage(text, 3900) {
		if err := r.api.SendMessage(ctx, chatID, chunk); err != nil {
			return err
		}
	}
	return nil
}

// sendLongWithFirst edits a placeholder message (for example "Thinking…")
// into the first chunk, then sends any remaining chunks as new messages.
// If there is no placeholder it behaves like sendLong.
func (r *Router) sendLongWithFirst(ctx context.Context, chatID, firstID int64, text string) error {
	chunks := splitMessage(text, 3900)
	for i, chunk := range chunks {
		if i == 0 && firstID > 0 {
			if err := r.api.EditMessageText(ctx, chatID, firstID, chunk); err != nil {
				if err := r.api.SendMessage(ctx, chatID, chunk); err != nil {
					return err
				}
			}
			continue
		}
		if err := r.api.SendMessage(ctx, chatID, chunk); err != nil {
			return err
		}
	}
	return nil
}

func (r *Router) handleTextFromInbox(ctx context.Context, m *telegram.Message, text string, originInboxID int64) error {
	text = strings.TrimSpace(text)
	lower := strings.ToLower(text)
	if lower == "/start" {
		if err := r.api.SendReplyKeyboard(ctx, m.Chat.ID, "👋 Welcome! These buttons stay at the bottom for quick access.", [][]string{{"📅 Today", "✅ Tasks", "🏠 Menu"}}); err != nil {
			return err
		}
		return r.sendView(ctx, m.Chat.ID, "help")
	}
	if handled, err := r.handleFeature(ctx, m.Chat.ID, text, originInboxID); handled {
		return err
	}
	switch {
	case lower == "/forget" || lower == "/clear":
		if r.brain == nil {
			return r.api.SendMessage(ctx, m.Chat.ID, "Chat memory is not configured.")
		}
		if err := r.brain.ForgetHistory(ctx, m.Chat.ID); err != nil {
			return err
		}
		return r.api.SendMessage(ctx, m.Chat.ID, "🧹 Cleared our recent conversation memory.")
	case strings.HasPrefix(lower, "/find"):
		query := strings.TrimSpace(text[len("/find"):])
		if query == "" {
			return r.api.SendMessage(ctx, m.Chat.ID, "Usage: /find <query>")
		}
		return r.handleSearchRequest(ctx, m.Chat.ID, query)
	case lower == "/remind" || strings.HasPrefix(lower, "/remind "):
		return r.createReminderFrom(ctx, m.Chat.ID, strings.TrimSpace(text[len("/remind"):]), originInboxID)
	case lower == "/files":
		if r.fileService == nil {
			return r.api.SendMessage(ctx, m.Chat.ID, "File storage is not configured.")
		}
		return r.sendView(ctx, m.Chat.ID, "files")
	case strings.HasPrefix(lower, "/tag "):
		if r.fileService == nil {
			return r.api.SendMessage(ctx, m.Chat.ID, "File storage is not configured.")
		}
		parts := strings.SplitN(strings.TrimSpace(text[len("/tag "):]), " ", 2)
		if len(parts) != 2 {
			return r.api.SendMessage(ctx, m.Chat.ID, "Usage: /tag <file id> <tags>")
		}
		id, err := strconv.ParseInt(parts[0], 10, 64)
		if err != nil {
			return r.api.SendMessage(ctx, m.Chat.ID, "Usage: /tag <file id> <tags>")
		}
		if err = r.fileService.Tag(ctx, id, strings.TrimSpace(parts[1])); err != nil {
			return err
		}
		return r.api.SendMessage(ctx, m.Chat.ID, "Updated file tags.")
	case strings.HasPrefix(lower, "/delete "):
		if r.fileService == nil {
			return r.api.SendMessage(ctx, m.Chat.ID, "File storage is not configured.")
		}
		id, err := strconv.ParseInt(strings.TrimSpace(text[len("/delete "):]), 10, 64)
		if err != nil {
			return r.api.SendMessage(ctx, m.Chat.ID, "Usage: /delete <file id>")
		}
		actionID, err := r.fileService.RequestDelete(ctx, id)
		if err != nil {
			return r.api.SendMessage(ctx, m.Chat.ID, "I couldn't find that file.")
		}
		body, _, err := r.fileCard(ctx, id)
		if err != nil {
			return err
		}
		return r.say(ctx, m.Chat.ID, body+"\n\n⚠️ <b>Delete this file permanently?</b>", deleteKeyboard(actionID).InlineKeyboard...)
	case strings.HasPrefix(lower, "/task "):
		body, when, _ := strings.Cut(text[len("/task "):], "|")
		id, due, err := r.reminders.AddTaskDue(ctx, strings.TrimSpace(body), strings.TrimSpace(when), originInboxID)
		if err != nil {
			return r.say(ctx, m.Chat.ID, "I couldn't add that task: "+esc(err.Error()))
		}
		message := "✅ Task added: <b>" + esc(clip(body, 300)) + "</b>"
		if !due.IsZero() {
			message += "\n📆 Due " + friendlyTime(due, time.Now().In(r.reminders.Location()))
		}
		return r.say(ctx, m.Chat.ID, message, []button{{Text: "↩️ Undo", CallbackData: fmt.Sprintf("undo:task:%d", id)}, {Text: "📋 All tasks", CallbackData: "menu:tasks"}})
	case strings.HasPrefix(lower, "/done "):
		return r.completeByID(ctx, m.Chat.ID, strings.TrimSpace(text[len("/done "):]))
	case strings.HasPrefix(lower, "/cancel "):
		id, err := strconv.ParseInt(strings.TrimSpace(text[len("/cancel "):]), 10, 64)
		if err != nil {
			return r.api.SendMessage(ctx, m.Chat.ID, "Usage: /cancel <id>")
		}
		err = r.reminders.Cancel(ctx, id)
		if errors.Is(err, reminders.ErrNotFound) {
			return r.api.SendMessage(ctx, m.Chat.ID, "I couldn't find an active reminder with that number.")
		}
		if err != nil {
			return err
		}
		return r.api.SendMessage(ctx, m.Chat.ID, "Cancelled reminder.")
	case lower == "/usage":
		if r.brain == nil {
			return r.api.SendMessage(ctx, m.Chat.ID, "LLM is not configured.")
		}
		return r.api.SendMessage(ctx, m.Chat.ID, r.brain.Usage(ctx))
	case lower == "/backup":
		if r.backups == nil {
			return r.api.SendMessage(ctx, m.Chat.ID, "Encrypted backups are not configured.")
		}
		key, err := r.backups.Run(ctx)
		if err != nil {
			r.log.Error("manual backup failed", "error", err)
			return r.api.SendMessage(ctx, m.Chat.ID, "Backup failed. Check service logs.")
		}
		return r.api.SendMessage(ctx, m.Chat.ID, "Encrypted backup completed: "+key)
	case lower == "/testalarm":
		if r.cfg.NtfyURL == "" || r.cfg.NtfyToken == "" {
			return r.api.SendMessage(ctx, m.Chat.ID, "ntfy is not configured yet.")
		}
		client := ntfy.New(r.cfg.NtfyURL, r.cfg.NtfyTopic, r.cfg.NtfyToken)
		if err := client.Publish(ctx, "Second Brain test alarm", "This is a test notification.", "5"); err != nil {
			return r.api.SendMessage(ctx, m.Chat.ID, "ntfy test failed. Check the ntfy URL and token.")
		}
		return r.api.SendMessage(ctx, m.Chat.ID, "🚨 Test alarm sent to ntfy at max priority (5). If it did not ring, allow ntfy to bypass Do Not Disturb/Focus on your phone, then try again.")
	case strings.HasPrefix(lower, "/note "):
		body := strings.TrimSpace(text[len("/note "):])
		if body == "" {
			return r.api.SendMessage(ctx, m.Chat.ID, "Usage: /note <text>")
		}
		id, err := notes.New(r.db).AddWithOrigin(ctx, body, noteSource(originInboxID), originInboxID)
		if err != nil {
			return err
		}
		return r.say(ctx, m.Chat.ID, "📝 Note saved.", []button{{Text: "↩️ Undo", CallbackData: fmt.Sprintf("undo:note:%d", id)}, {Text: "👁 Open", CallbackData: fmt.Sprintf("note:view:%d", id)}})
	default:
		if isLocalSearch(text) && !r.cfg.LLMSearchIntent {
			return r.handleSearchRequest(ctx, m.Chat.ID, searchRemainder(text))
		}
		if isExplicitWeb(text) && !r.cfg.LLMSearchIntent {
			// "search the web for X" still checks local first, per the
			// local-first policy, then falls back to the web if empty.
			query := explicitWebQuery(text)
			if query != "" {
				return r.handleSearchRequest(ctx, m.Chat.ID, query)
			}
		}
		if r.brain == nil {
			if _, err := notes.New(r.db).AddWithOrigin(ctx, text, noteSource(originInboxID), originInboxID); err != nil {
				return err
			}
			return r.api.SendMessage(ctx, m.Chat.ID, "Saved as a note. Configure the LLM to enable natural language actions.")
		}
		// Show work in progress instead of silence while the LLM round
		// trips: a typing action plus a placeholder that is edited into
		// the answer, so a slow provider does not look like a dead bot.
		_ = r.api.SendChatAction(ctx, m.Chat.ID, "typing")
		placeholderID, _ := r.api.SendMessageID(ctx, m.Chat.ID, "Thinking…")
		stopSpinner := r.startSpinner(ctx, m.Chat.ID, placeholderID, "Thinking…")
		brainCtx, cancel := context.WithTimeout(ctx, 100*time.Second)
		answer, err := r.brain.Handle(brainCtx, text, m.Chat.ID, originInboxID)
		cancel()
		stopSpinner()
		if err != nil {
			r.log.Warn("LLM request failed; saved message as note", "error", err)
			if _, saveErr := notes.New(r.db).AddWithOrigin(ctx, text, noteSource(originInboxID), originInboxID); saveErr != nil {
				return saveErr
			}
			if placeholderID > 0 {
				return r.api.EditMessageText(ctx, m.Chat.ID, placeholderID, "I couldn't process that with the chat assistant, so I saved it as a note.")
			}
			return r.api.SendMessage(ctx, m.Chat.ID, "I couldn't process that with the chat assistant, so I saved it as a note.")
		}
		if strings.TrimSpace(answer) == "" {
			if placeholderID > 0 {
				return r.api.DeleteMessage(ctx, m.Chat.ID, placeholderID)
			}
			return nil
		}
		return r.sendLongWithFirst(ctx, m.Chat.ID, placeholderID, answer)
	}
}

var searchPrefixes = []string{"search ", "search for ", "find ", "find me ", "look for ", "look up ", "where is ", "show me "}

func isLocalSearch(text string) bool {
	lower := strings.ToLower(strings.TrimSpace(text))
	for _, prefix := range searchPrefixes {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}
func searchRemainder(text string) string {
	trimmed := strings.TrimSpace(text)
	lower := strings.ToLower(trimmed)
	// Longest prefix first, so "search for x" does not leave "for x".
	for _, prefix := range []string{"search for ", "find me ", "search ", "find ", "look for ", "look up ", "where is ", "show me "} {
		if strings.HasPrefix(lower, prefix) {
			return strings.TrimSpace(trimmed[len(prefix):])
		}
	}
	return trimmed
}

// isExplicitWeb reports whether the user explicitly asked for a web/online
// search. A topic that merely contains the word "web" (e.g. "web
// development") is not explicit.
func isExplicitWeb(text string) bool {
	lower := " " + strings.ToLower(strings.TrimSpace(text)) + " "
	for _, phrase := range []string{" on the web ", " on web ", " online ", " on the internet ", " from the internet ", " search web ", " search the web ", " search online ", " web search ", " google it ", " google "} {
		if strings.Contains(lower, phrase) {
			return true
		}
	}
	return false
}

// explicitWebQuery strips the "search the web for" phrasing, leaving the
// topic to search locally first, then on the web if local is empty.
func explicitWebQuery(text string) string {
	lower := strings.ToLower(strings.TrimSpace(text))
	for _, prefix := range []string{"search the web for ", "search web for ", "search online for ", "search the internet for ", "google ", "google for "} {
		if strings.HasPrefix(lower, prefix) {
			return strings.TrimSpace(text[len(prefix):])
		}
	}
	return strings.TrimSpace(text)
}

// handleSearchRequest is the local-first search policy the user asked for:
//  1. Always search the local notes/files index first.
//  2. If local results exist, send only those — never the web.
//  3. Only when local finds nothing, fall back to a web report (via the
//     brain's report path, which uses Firecrawl + LLM on public content
//     only, never on file contents), and say so explicitly.
func (r *Router) handleSearchRequest(ctx context.Context, chatID int64, query string) error {
	if strings.TrimSpace(query) == "" {
		return r.api.SendMessage(ctx, chatID, "Usage: /find <query>")
	}
	_ = r.api.SendChatAction(ctx, chatID, "typing")
	found, err := r.sendLocalSearch(ctx, chatID, query, 0)
	if err != nil {
		return err
	}
	if found {
		return nil
	}
	if r.brain == nil || !r.brain.HasWeb() {
		return r.api.SendMessage(ctx, chatID, "🔍 No local matches found.\n\nTip: send a file or note first, or say “search the web for …” if web search is configured.")
	}
	placeholderID, _ := r.api.SendMessageID(ctx, chatID, "🔍 No local matches — searching the web…")
	reportCtx, cancel := context.WithTimeout(ctx, 150*time.Second)
	report, err := r.brain.RunReport(reportCtx, chatID, query)
	cancel()
	if err != nil {
		if placeholderID > 0 {
			return r.api.EditMessageText(ctx, chatID, placeholderID, "🔍 No local matches found, and the web search failed. Try a different word.")
		}
		return r.api.SendMessage(ctx, chatID, "🔍 No local matches found, and the web search failed. Try a different word.")
	}
	return r.sendLongWithFirst(ctx, chatID, placeholderID, "🌐 No local matches, so here is what I found on the web:\n\n"+report)
}

// sendLocalSearch runs one local page and sends it if there are results.
// It returns false (without sending a "no matches" message) when empty, so
// the caller can decide on a web fallback.
func (r *Router) sendLocalSearch(ctx context.Context, chatID int64, query string, offset int) (bool, error) {
	results, mode, err := search.Query(ctx, r.db.DB, query, 10, offset)
	if err != nil {
		_ = r.api.SendMessage(ctx, chatID, "I couldn't parse that search. Use dates as YYYY-MM-DD.")
		return false, fmt.Errorf("%w: %w", errReported, err)
	}
	if len(results) == 0 {
		return false, nil
	}
	r.searchMu.Lock()
	r.searchSeq++
	seq := r.searchSeq
	if len(r.searches) > 50 {
		for k := range r.searches {
			delete(r.searches, k)
			break
		}
	}
	r.searches[seq] = searchState{query: query, offset: offset}
	r.searchMu.Unlock()
	answer, keyboard := searchui.Format(results, mode, offset, 10, seq)
	_, err = r.api.SendHTML(ctx, chatID, answer, &keyboard)
	return true, err
}

func (r *Router) handleSearchPage(ctx context.Context, q telegram.CallbackQuery, seq int64, delta int) error {
	r.searchMu.Lock()
	state, ok := r.searches[seq]
	if ok {
		state.offset += delta
		if state.offset < 0 {
			state.offset = 0
		}
		r.searches[seq] = state
	}
	r.searchMu.Unlock()
	if !ok || q.Message == nil {
		return r.api.AnswerCallback(ctx, q.ID, "Search expired — send /find again")
	}
	results, mode, err := search.Query(ctx, r.db.DB, state.query, 10, state.offset)
	if err != nil {
		return r.api.AnswerCallback(ctx, q.ID, "Search failed")
	}
	if len(results) == 0 {
		// Step back so the next Prev still works from the last good page.
		r.searchMu.Lock()
		state.offset -= delta
		if state.offset < 0 {
			state.offset = 0
		}
		r.searches[seq] = state
		r.searchMu.Unlock()
		return r.api.AnswerCallback(ctx, q.ID, "No more results")
	}
	answer, keyboard := searchui.Format(results, mode, state.offset, 10, seq)
	return r.showResult(ctx, q, answer, keyboard, nil, "")
}

// spinnerFrames are the Braille spinner used for "live" placeholder
// messages. Telegram bots have no native animation, so editing the
// placeholder on a timer is the way to show work in progress.
var spinnerFrames = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

func (r *Router) startSpinner(ctx context.Context, chatID, messageID int64, base string) func() {
	if messageID == 0 {
		return func() {}
	}
	spinCtx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(3 * time.Second)
		defer ticker.Stop()
		for i := 0; ; i++ {
			select {
			case <-spinCtx.Done():
				return
			case <-ticker.C:
				_ = r.api.SendChatAction(spinCtx, chatID, "typing")
				_ = r.api.EditMessageText(spinCtx, chatID, messageID, fmt.Sprintf("%s %s", base, spinnerFrames[i%len(spinnerFrames)]))
			}
		}
	}()
	return func() {
		cancel()
		wg.Wait()
	}
}

// clearMessage rewrites a message and removes its buttons, so a tap is
// visible in the chat itself — not only as a toast that disappears.
// Telegram treats an empty inline_keyboard as "remove the keyboard".
func (r *Router) clearMessage(ctx context.Context, chatID, msgID int64, text string) {
	// If the edit fails (e.g. the message is too old to edit), send a
	// new message instead — a tap must never silently do nothing.
	if err := r.api.EditMessageKeyboard(ctx, chatID, msgID, text, telegram.InlineKeyboardMarkup{InlineKeyboard: [][]telegram.InlineKeyboardButton{}}); err != nil {
		_ = r.api.SendMessage(ctx, chatID, text)
	}
}

func (r *Router) transcriptText(ctx context.Context, id, userID int64) string {
	var text string
	_ = r.db.QueryRowContext(ctx, `SELECT text FROM pending_transcripts WHERE id=? AND user_id=?`, id, userID).Scan(&text)
	return text
}

func (r *Router) handleCallback(ctx context.Context, q telegram.CallbackQuery) error {
	if !AllowedUser(q.From.ID, r.cfg.AllowedUserID) {
		r.log.Info("ignored callback", "callback_id", q.ID)
		return nil
	}
	parts := strings.Split(q.Data, ":")
	if len(parts) == 2 && parts[0] == "menu" {
		return r.showView(ctx, q, parts[1], "")
	}
	if handled, err := r.handleFeatureCallback(ctx, q, parts); handled {
		return err
	}
	if len(parts) == 3 && parts[0] == "search" && (parts[1] == "next" || parts[1] == "prev") {
		seq, err := strconv.ParseInt(parts[2], 10, 64)
		if err != nil {
			return r.api.AnswerCallback(ctx, q.ID, "Invalid search")
		}
		delta := 10
		if parts[1] == "prev" {
			delta = -10
		}
		return r.handleSearchPage(ctx, q, seq, delta)
	}
	if len(parts) == 3 && parts[0] == "confirm" {
		id, err := strconv.ParseInt(parts[2], 10, 64)
		if err != nil {
			return r.api.AnswerCallback(ctx, q.ID, "Invalid action")
		}
		if r.brain == nil {
			return r.api.AnswerCallback(ctx, q.ID, "LLM actions are disabled")
		}
		err = r.brain.ConfirmAction(ctx, id, parts[1] == "yes")
		if err != nil {
			return r.api.AnswerCallback(ctx, q.ID, "Confirmation expired or failed")
		}
		if q.Message != nil {
			if parts[1] == "yes" {
				r.clearMessage(ctx, q.Message.Chat.ID, q.Message.MessageID, "✅ Confirmed — action completed.")
			} else {
				r.clearMessage(ctx, q.Message.Chat.ID, q.Message.MessageID, "❌ Cancelled — no action taken.")
			}
		}
		return r.api.AnswerCallback(ctx, q.ID, "Action updated")
	}
	if len(parts) == 3 && parts[0] == "voice" {
		id, err := strconv.ParseInt(parts[2], 10, 64)
		if err != nil {
			return r.api.AnswerCallback(ctx, q.ID, "Invalid transcript")
		}
		transcript := r.transcriptText(ctx, id, q.From.ID)
		switch parts[1] {
		case "undo":
			err = r.undoTranscript(ctx, id, q.From.ID)
		case "edit":
			err = r.beginTranscriptEdit(ctx, id, q.From.ID)
		default:
			return r.api.AnswerCallback(ctx, q.ID, "Unknown action")
		}
		if err != nil {
			return r.api.AnswerCallback(ctx, q.ID, "Transcript action expired or failed")
		}
		if q.Message != nil {
			if parts[1] == "edit" {
				r.clearMessage(ctx, q.Message.Chat.ID, q.Message.MessageID, fmt.Sprintf("✏️ Editing — send the corrected text as your next message.\n\nOriginal: %s", clip(transcript, 300)))
			} else {
				r.clearMessage(ctx, q.Message.Chat.ID, q.Message.MessageID, fmt.Sprintf("↩️ Undone — the note, reminder and task from this voice note were removed.\n\nOriginal: %s", clip(transcript, 300)))
			}
		}
		if parts[1] == "edit" {
			return r.api.AnswerCallback(ctx, q.ID, "Send the corrected transcript as your next message")
		}
		return r.api.AnswerCallback(ctx, q.ID, "Voice action undone")
	}
	if len(parts) == 3 && parts[0] == "file" && parts[1] == "send" {
		id, err := strconv.ParseInt(parts[2], 10, 64)
		if err != nil {
			return r.api.AnswerCallback(ctx, q.ID, "Invalid file")
		}
		if r.fileService == nil {
			return r.api.AnswerCallback(ctx, q.ID, "File storage is unavailable")
		}
		if q.Message == nil {
			return r.api.AnswerCallback(ctx, q.ID, "File message is unavailable")
		}
		_ = r.api.AnswerCallback(ctx, q.ID, "📤 Sending…")
		if err = r.fileService.SendToChat(ctx, id, q.Message.Chat.ID, r.cfg.TempDir, r.api); err != nil {
			r.log.Error("file send failed", "file_id", id, "error", err)
			return r.api.SendMessage(ctx, q.Message.Chat.ID, "I couldn't retrieve that file. It may have been deleted.")
		}
		return nil
	}
	if len(parts) >= 3 && parts[0] == "file" && parts[1] == "preview" {
		id, err := strconv.ParseInt(parts[2], 10, 64)
		if err != nil {
			return r.api.AnswerCallback(ctx, q.ID, "Invalid file")
		}
		page := 1
		if len(parts) > 3 {
			if n, err := strconv.Atoi(parts[3]); err == nil && n > 0 {
				page = n
			}
		}
		return r.previewFile(ctx, q, id, page)
	}
	if parts[0] == "preview" && len(parts) >= 2 && parts[1] == "close" {
		if q.Message != nil {
			_ = r.api.DeleteMessage(ctx, q.Message.Chat.ID, q.Message.MessageID)
		}
		return r.api.AnswerCallback(ctx, q.ID, "Closed")
	}
	if parts[0] == "files" {
		return r.handleFilesCallback(ctx, q, parts)
	}
	if len(parts) == 3 && parts[0] == "delete" {
		id, err := strconv.ParseInt(parts[2], 10, 64)
		if err != nil {
			return r.api.AnswerCallback(ctx, q.ID, "Invalid confirmation")
		}
		if r.fileService == nil {
			return r.api.AnswerCallback(ctx, q.ID, "File storage is unavailable")
		}
		err = r.fileService.FinishDelete(ctx, id, parts[1] == "yes")
		if err != nil {
			return r.api.AnswerCallback(ctx, q.ID, "Delete failed or confirmation expired")
		}
		if q.Message != nil {
			if parts[1] == "yes" {
				r.clearMessage(ctx, q.Message.Chat.ID, q.Message.MessageID, "🗑 Deleted permanently.")
			} else {
				r.clearMessage(ctx, q.Message.Chat.ID, q.Message.MessageID, "✅ Kept — file was not deleted.")
			}
		}
		return r.api.AnswerCallback(ctx, q.ID, "File action complete")
	}
	if len(parts) < 3 || parts[0] != "reminder" {
		return r.api.AnswerCallback(ctx, q.ID, "Unknown action")
	}
	return r.handleReminderButton(ctx, q, parts)
}

var snoozeDurations = map[string]time.Duration{"snooze10": 10 * time.Minute, "snooze60": time.Hour, "snoozeDay": 24 * time.Hour}

func (r *Router) handleReminderButton(ctx context.Context, q telegram.CallbackQuery, parts []string) error {
	id, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil {
		return r.api.AnswerCallback(ctx, q.ID, "Invalid reminder")
	}
	token := ""
	if len(parts) > 3 {
		token = parts[3]
	}
	body, _, err := r.reminders.Get(ctx, id)
	if err != nil {
		return r.api.AnswerCallback(ctx, q.ID, "That reminder no longer exists")
	}
	duration, snooze := snoozeDurations[parts[1]]
	var until time.Time
	switch {
	case parts[1] == "done":
		err = r.reminders.AckReminder(ctx, id, token)
	case snooze:
		until, err = r.reminders.SnoozeReminder(ctx, id, token, duration)
	default:
		return r.api.AnswerCallback(ctx, q.ID, "Unknown action")
	}
	if errors.Is(err, reminders.ErrNotFound) {
		if q.Message != nil {
			r.clearMessage(ctx, q.Message.Chat.ID, q.Message.MessageID, "☑️ Already handled\n"+body)
		}
		return r.api.AnswerCallback(ctx, q.ID, "Already handled")
	}
	if err != nil {
		return err
	}
	if q.Message == nil {
		return r.api.AnswerCallback(ctx, q.ID, "Reminder updated")
	}
	chatID, msgID := q.Message.Chat.ID, q.Message.MessageID
	if !snooze {
		r.clearMessage(ctx, chatID, msgID, "✅ Done\n"+body)
		return r.api.AnswerCallback(ctx, q.ID, "✅ Done")
	}
	var fileID int64
	_ = r.db.QueryRowContext(ctx, `SELECT COALESCE(file_id,0) FROM reminders WHERE id=?`, id).Scan(&fileID)
	when := friendlyTime(until, time.Now().In(r.reminders.Location()))
	keyboard := reminders.Keyboard(id, token, fileID)
	return r.showResult(ctx, q, "💤 Snoozed until <b>"+when+"</b>\n"+esc(clip(body, 1000)), keyboard, nil, "Snoozed until "+when)
}

func (r *Router) createReminderFrom(ctx context.Context, chatID int64, input string, origin int64) error {
	if input == "" {
		return r.api.SendMessage(ctx, chatID, "Usage: /remind [critical] <when> | <text> [| daily|weekly|monthly|cron expression]")
	}
	critical := false
	if strings.HasPrefix(strings.ToLower(input), "critical ") {
		critical = true
		input = strings.TrimSpace(input[len("critical "):])
	}
	parts := strings.Split(input, "|")
	if len(parts) < 2 || len(parts) > 3 {
		return r.api.SendMessage(ctx, chatID, "Use /remind <when> | <text> [| daily|weekly|monthly|cron expression]")
	}
	when, body := strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])
	repeat := ""
	if len(parts) == 3 {
		repeat = strings.TrimSpace(parts[2])
	}
	id, due, err := r.reminders.AddReminderFrom(ctx, when, body, repeat, critical, origin)
	if err != nil {
		return r.api.SendMessage(ctx, chatID, "Couldn't create reminder: "+err.Error())
	}
	message := fmt.Sprintf("⏰ <b>%s</b>\n%s", friendlyTime(due, time.Now().In(r.reminders.Location())), esc(clip(body, 500)))
	if repeat != "" {
		message += "\n🔁 " + esc(repeat)
	}
	if reminders.IsUrgent(body) {
		critical = true
	}
	if critical {
		message += "\n🚨 Critical: repeats every 5 min for an hour, then every 15 min, until you tap Done."
		if r.cfg.NtfyURL == "" || r.cfg.NtfyToken == "" {
			message += "\n<i>Phone alarm (ntfy) isn't set up, so it will only ring in Telegram.</i>"
		}
	}
	return r.say(ctx, chatID, message, []button{{Text: "↩️ Undo", CallbackData: fmt.Sprintf("undo:rem:%d", id)}, {Text: "⏰ All reminders", CallbackData: "menu:reminders"}})
}
func noteSource(origin int64) string {
	if origin > 0 {
		return "voice"
	}
	return "text"
}
func (r *Router) handleVoice(ctx context.Context, m *telegram.Message, inboxID int64) error {
	if m.Voice == nil {
		return nil
	}
	if r.cfg.GroqAPIKey == "" {
		return r.api.SendMessage(ctx, m.Chat.ID, "Voice transcription is not configured yet; add GROQ_API_KEY to the service environment.")
	}
	if err := os.MkdirAll(r.cfg.TempDir, 0700); err != nil {
		return err
	}
	file, err := os.CreateTemp(r.cfg.TempDir, "voice-*.ogg")
	if err != nil {
		return err
	}
	path := file.Name()
	_ = file.Close()
	_ = os.Remove(path)
	_ = r.api.SendChatAction(ctx, m.Chat.ID, "typing")
	placeholderID, _ := r.api.SendMessageID(ctx, m.Chat.ID, "🎙 Transcribing…")
	stopSpinner := r.startSpinner(ctx, m.Chat.ID, placeholderID, "🎙 Transcribing…")
	_, err = r.api.DownloadFile(ctx, m.Voice.FileID, path, stt.MaxFreeRequestBytes)
	if err != nil {
		stopSpinner()
		if placeholderID > 0 {
			_ = r.api.EditMessageText(ctx, m.Chat.ID, placeholderID, "I couldn't download that voice note. Please try sending it again.")
		} else {
			_ = r.api.SendMessage(ctx, m.Chat.ID, "I couldn't download that voice note. Please try sending it again.")
		}
		return fmt.Errorf("%w: %w", errReported, err)
	}
	defer os.Remove(path)
	transcriber := stt.New(r.cfg.GroqAPIKey, r.cfg.STTModel, r.cfg.STTLanguage)
	transcript, err := transcriber.Transcribe(ctx, path, r.cfg.STTLanguage, r.cfg.TempDir)
	stopSpinner()
	if err != nil {
		message := "I couldn't transcribe that voice note. Please try again."
		if apiErr, ok := err.(*stt.APIError); ok && apiErr.Status == 429 {
			message = "Voice transcription is rate-limited right now. Please wait a little and resend the voice note."
		}
		if placeholderID > 0 {
			_ = r.api.EditMessageText(ctx, m.Chat.ID, placeholderID, message)
		} else {
			_ = r.api.SendMessage(ctx, m.Chat.ID, message)
		}
		return fmt.Errorf("%w: %w", errReported, err)
	}
	res, err := r.db.ExecContext(ctx, `INSERT INTO pending_transcripts(user_id,chat_id,text,created_at,status,origin_inbox_id) VALUES(?,?,?,?, 'processed',?)`, m.From.ID, m.Chat.ID, transcript, time.Now().UTC().Format(time.RFC3339Nano), inboxID)
	if err != nil {
		return err
	}
	transcriptID, err := res.LastInsertId()
	if err != nil {
		return err
	}
	kb := markup{InlineKeyboard: [][]button{{{Text: "✏️ Edit", CallbackData: fmt.Sprintf("voice:edit:%d", transcriptID)}, {Text: "↩️ Undo", CallbackData: fmt.Sprintf("voice:undo:%d", transcriptID)}}}}
	heard := "🎙 <i>" + esc(truncateRunes(transcript, 3000)) + "</i>"
	displayErr := errors.New("no placeholder")
	if placeholderID > 0 {
		displayErr = r.api.EditHTML(ctx, m.Chat.ID, placeholderID, heard, &kb)
	}
	if displayErr != nil {
		if _, err := r.api.SendHTML(ctx, m.Chat.ID, heard, &kb); err != nil {
			r.log.Warn("transcript display failed", "error", err)
		}
	}
	handleErr := r.handleTextFromInbox(ctx, m, transcript, inboxID)
	var state string
	_ = r.db.QueryRowContext(ctx, `SELECT status FROM pending_transcripts WHERE id=?`, transcriptID).Scan(&state)
	if state == "undone" {
		return errors.Join(handleErr, r.undoEffects(ctx, inboxID))
	}
	return handleErr
}
func (r *Router) handleFile(ctx context.Context, m *telegram.Message) error {
	if r.fileService == nil {
		return r.api.SendMessage(ctx, m.Chat.ID, "File storage is not configured yet; configure local storage or R2 with age encryption first.")
	}
	fileID, name, mimeType := "", "", ""
	var reportedSize int64
	switch {
	case m.Document != nil:
		fileID, name, mimeType, reportedSize = m.Document.FileID, m.Document.FileName, m.Document.MimeType, m.Document.FileSize
	case m.Video != nil:
		fileID, name, mimeType, reportedSize = m.Video.FileID, m.Video.FileName, m.Video.MimeType, m.Video.FileSize
		if name == "" {
			name = "video.mp4"
		}
		if mimeType == "" {
			mimeType = "video/mp4"
		}
	case len(m.Photo) > 0:
		p := m.Photo[len(m.Photo)-1]
		fileID, name, mimeType, reportedSize = p.FileID, "photo.jpg", "image/jpeg", p.FileSize
	}
	const maxFileSize = int64(200 << 20)
	if reportedSize > maxFileSize {
		return r.api.SendMessage(ctx, m.Chat.ID, "That file is over the 200 MB limit.")
	}
	if err := os.MkdirAll(r.cfg.TempDir, 0700); err != nil {
		return err
	}
	temp, err := os.CreateTemp(r.cfg.TempDir, "incoming-*")
	if err != nil {
		return err
	}
	path := temp.Name()
	_ = temp.Close()
	_ = os.Remove(path)
	defer os.Remove(path)
	meta, err := r.api.DownloadFile(ctx, fileID, path, maxFileSize)
	if err != nil {
		return r.api.SendMessage(ctx, m.Chat.ID, "I couldn't download that file. If it is over 20 MB, the local Telegram Bot API server must be running.")
	}
	defer r.cleanupTelegramCache(meta.FilePath)
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	caption := strings.TrimSpace(m.Caption)
	if target, ok := parseConvert(caption); ok {
		if cErr := r.handleConvert(ctx, m.Chat.ID, path, name, mimeType, target); cErr != nil {
			_ = r.api.SendMessage(ctx, m.Chat.ID, "Conversion failed: "+cErr.Error())
		}
		caption = ""
	}
	saved, err := r.fileService.Save(ctx, path, name, mimeType, caption)
	if err != nil {
		return r.api.SendMessage(ctx, m.Chat.ID, "I couldn't save that file to encrypted storage.")
	}
	if saved.Duplicate {
		return r.say(ctx, m.Chat.ID, "📄 You already saved this as <b>"+esc(saved.Name)+"</b>.", []button{{Text: "📄 Open it", CallbackData: fmt.Sprintf("file:open:%d", saved.ID)}})
	}
	messageID, err := r.api.SendMessageID(ctx, m.Chat.ID, fmt.Sprintf("📥 Saved %s (%s)\nReading it now so you can search inside it…", saved.Name, formatBytes(saved.Size)))
	if err != nil {
		return err
	}
	if err = r.fileService.SetProgressMessage(ctx, saved.ID, messageID); err != nil {
		r.log.Warn("save progress message id failed", "file_id", saved.ID, "error", err)
	}
	return nil
}
func (r *Router) cleanupTelegramCache(filePath string) {
	root := r.cfg.TelegramFileCacheDir
	if root == "" || !filepath.IsAbs(filePath) {
		return
	}
	absoluteRoot, err := filepath.Abs(root)
	if err != nil {
		return
	}
	absoluteFile, err := filepath.Abs(filePath)
	if err != nil {
		return
	}
	rel, err := filepath.Rel(absoluteRoot, absoluteFile)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return
	}
	_ = os.Remove(absoluteFile)
}
func formatBytes(size int64) string {
	if size >= 1<<20 {
		return fmt.Sprintf("%.1f MB", float64(size)/(1<<20))
	}
	if size >= 1<<10 {
		return fmt.Sprintf("%.1f KB", float64(size)/(1<<10))
	}
	return fmt.Sprintf("%d bytes", size)
}
func (r *Router) editingTranscript(ctx context.Context, chatID int64) (int64, int64, bool) {
	var id, origin int64
	err := r.db.QueryRowContext(ctx, `SELECT id,origin_inbox_id FROM pending_transcripts WHERE chat_id=? AND status='editing' AND created_at>=? ORDER BY id DESC LIMIT 1`, chatID, time.Now().Add(-10*time.Minute).UTC().Format(time.RFC3339Nano)).Scan(&id, &origin)
	return id, origin, err == nil
}
func (r *Router) beginTranscriptEdit(ctx context.Context, id, userID int64) error {
	var origin int64
	if err := r.db.QueryRowContext(ctx, `SELECT origin_inbox_id FROM pending_transcripts WHERE id=? AND user_id=? AND status IN ('processed','corrected')`, id, userID).Scan(&origin); err != nil {
		return err
	}
	if err := r.undoEffects(ctx, origin); err != nil {
		return err
	}
	_, err := r.db.ExecContext(ctx, `UPDATE pending_transcripts SET status='editing' WHERE id=?`, id)
	return err
}
func (r *Router) undoTranscript(ctx context.Context, id, userID int64) error {
	var origin int64
	if err := r.db.QueryRowContext(ctx, `SELECT origin_inbox_id FROM pending_transcripts WHERE id=? AND user_id=? AND status IN ('processed','corrected','editing')`, id, userID).Scan(&origin); err != nil {
		return err
	}
	if err := r.undoEffects(ctx, origin); err != nil {
		return err
	}
	_, err := r.db.ExecContext(ctx, `UPDATE pending_transcripts SET status='undone' WHERE id=?`, id)
	return err
}
func (r *Router) undoEffects(ctx context.Context, origin int64) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, table := range []string{"expenses", "list_items", "habits"} {
		if _, err = tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE origin_inbox_id=?`, origin); err != nil {
			return err
		}
	}
	if _, err = tx.ExecContext(ctx, `UPDATE schedules SET status='cancelled' WHERE origin_inbox_id=? AND status IN ('scheduled','running')`, origin); err != nil {
		return err
	}
	for _, table := range []string{"search_fts", "search_tri"} {
		if _, err = tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE kind='note' AND CAST(ref_id AS INTEGER) IN (SELECT id FROM notes WHERE origin_inbox_id=?)`, origin); err != nil {
			return err
		}
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM notes WHERE origin_inbox_id=?`, origin); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE reminders SET status='cancelled' WHERE origin_inbox_id=? AND status IN ('scheduled','fired')`, origin); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM tasks WHERE origin_inbox_id=?`, origin); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE pending_actions SET status='rejected' WHERE origin_inbox_id=? AND status='pending'`, origin); err != nil {
		return err
	}
	return tx.Commit()
}
func (r *Router) handleFilesCallback(ctx context.Context, q telegram.CallbackQuery, parts []string) error {
	if r.fileService == nil {
		return r.api.AnswerCallback(ctx, q.ID, "File storage is unavailable")
	}
	if len(parts) >= 3 && parts[1] == "cat" {
		offset := 0
		if len(parts) > 3 {
			offset, _ = strconv.Atoi(parts[3])
		}
		body, keyboard, err := r.filesView(ctx, parts[2], max(0, offset))
		return r.showResult(ctx, q, body, keyboard, err, "")
	}
	return r.showView(ctx, q, "files", "")
}

func (r *Router) previewFile(ctx context.Context, q telegram.CallbackQuery, id int64, page int) error {
	if r.fileService == nil || q.Message == nil {
		return r.api.AnswerCallback(ctx, q.ID, "Unavailable")
	}
	_ = r.api.AnswerCallback(ctx, q.ID, "👁 Opening…")
	path, cleanup, err := r.fileService.PreviewPage(ctx, id, page, r.cfg.TempDir)
	if err != nil {
		r.log.Warn("preview failed", "file_id", id, "page", page, "error", err)
		return r.say(ctx, q.Message.Chat.ID, "There's no preview for this file.", []button{{Text: "📤 Send the file", CallbackData: fmt.Sprintf("file:send:%d", id)}})
	}
	defer cleanup()
	var name string
	var pages int
	_ = r.db.QueryRowContext(ctx, `SELECT name,COALESCE(pages,0) FROM files WHERE id=?`, id).Scan(&name, &pages)
	caption := clip(name, 200)
	var turn []button
	if pages > 1 {
		caption += fmt.Sprintf(" · page %d of %d", page, pages)
		if page > 1 {
			turn = append(turn, button{Text: "⬅ Page", CallbackData: fmt.Sprintf("file:preview:%d:%d", id, page-1)})
		}
		if page < pages {
			turn = append(turn, button{Text: "Page ➡", CallbackData: fmt.Sprintf("file:preview:%d:%d", id, page+1)})
		}
	}
	var rows [][]button
	if len(turn) > 0 {
		rows = append(rows, turn)
	}
	rows = append(rows, []button{{Text: "📤 Send file", CallbackData: fmt.Sprintf("file:send:%d", id)}, {Text: "✕ Close", CallbackData: "preview:close"}})
	if err := r.api.SendPhotoWithKeyboard(ctx, q.Message.Chat.ID, path, caption, markup{InlineKeyboard: rows}); err != nil {
		r.log.Warn("preview send failed", "file_id", id, "error", err)
		return r.say(ctx, q.Message.Chat.ID, "I couldn't show that preview.", []button{{Text: "📤 Send the file", CallbackData: fmt.Sprintf("file:send:%d", id)}})
	}
	return nil
}

func clip(s string, n int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= n {
		return string(r)
	}
	if n <= 1 {
		return string(r[:n])
	}
	return string(r[:n-1]) + "…"
}

// parseConvert detects a conversion request in an upload caption, e.g. "convert to pdf",
// "covert this to pdf" (typo-tolerant), or a caption beginning "to pdf" / "as docx".
func parseConvert(caption string) (string, bool) {
	l := strings.ToLower(strings.TrimSpace(caption))
	if l == "" {
		return "", false
	}
	hasVerb := strings.Contains(l, "convert") || strings.Contains(l, "covert") || strings.Contains(l, "conver")
	hasPrefix := false
	for _, p := range []string{"to pdf", "to docx", "to word", "to document", "to doc", "as pdf", "as docx", "as word", "into pdf", "into docx", "into word"} {
		if strings.HasPrefix(l, p) {
			hasPrefix = true
			break
		}
	}
	if !hasVerb && !hasPrefix {
		return "", false
	}
	switch {
	case strings.Contains(l, "pdf"):
		return "pdf", true
	case strings.Contains(l, "docx") || strings.Contains(l, "word") || strings.Contains(l, "document") || strings.Contains(l, "doc"):
		return "docx", true
	}
	return "", false
}

func (r *Router) handleConvert(ctx context.Context, chatID int64, srcPath, name, mime, target string) error {
	lower := strings.ToLower(name)
	isPDF := mime == "application/pdf" || strings.HasSuffix(lower, ".pdf")
	isDocx := strings.HasSuffix(lower, ".docx") || strings.Contains(mime, "word") || strings.Contains(mime, "document")
	base := strings.TrimSuffix(name, filepath.Ext(name))
	if strings.TrimSpace(base) == "" {
		base = "converted"
	}
	if err := os.MkdirAll(r.cfg.TempDir, 0700); err != nil {
		return err
	}
	dir, err := os.MkdirTemp(r.cfg.TempDir, "convert-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	switch target {
	case "pdf":
		if isPDF {
			return fmt.Errorf("that's already a PDF")
		}
		if !isDocx {
			return fmt.Errorf("I can only convert Word (.docx) files to PDF")
		}
		out := filepath.Join(dir, "converted.pdf")
		converted := false
		if convert.GraphEnabled(r.cfg.MSGraphTokenFile) {
			if err := convert.GraphDocxToPDF(ctx, r.cfg.MSGraphTokenFile, srcPath, out, filepath.Ext(name)); err != nil {
				r.log.Warn("graph docx->pdf failed; using local fallback", "error", err)
			} else {
				converted = true
			}
		}
		if !converted {
			if err := convert.DocxToPDF(ctx, srcPath, out); err != nil {
				return err
			}
		}
		return r.api.SendFile(ctx, chatID, out, base+".pdf", "application/pdf")
	case "docx":
		if isDocx {
			return fmt.Errorf("that's already a Word document")
		}
		if !isPDF {
			return fmt.Errorf("I can only convert PDF files to Word (.docx)")
		}
		out := filepath.Join(dir, "converted.docx")
		if err := convert.PDFToDocx(ctx, srcPath, out); err != nil {
			return err
		}
		return r.api.SendFile(ctx, chatID, out, base+".docx", "application/vnd.openxmlformats-officedocument.wordprocessingml.document")
	}
	return fmt.Errorf("unsupported conversion target")
}
