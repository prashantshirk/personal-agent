package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"secondbrain/internal/config"
	"secondbrain/internal/db"
	"secondbrain/internal/reminders"
	"secondbrain/internal/telegram"
)

func testBrain(t *testing.T, replies ...string) (*Brain, *[]string) {
	t.Helper()
	database, err := db.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	var sent []string
	bot := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		sent = append(sent, string(body))
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":1}}`))
	}))
	t.Cleanup(bot.Close)
	next := 0
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if next >= len(replies) {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte(replies[next]))
		next++
	}))
	t.Cleanup(provider.Close)
	api := telegram.New("t", bot.URL, time.Second)
	service, err := reminders.New(database, api, "UTC", 1, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	return NewBrain(config.Config{LLMBaseURL: provider.URL, LLMAPIKey: "k", LLMModel: "m", Timezone: "UTC", HTTPTimeout: time.Second}, database, api, service, nil), &sent
}

func toolReply(name, arguments string) string {
	encoded, _ := json.Marshal(arguments)
	return fmt.Sprintf(`{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"1","type":"function","function":{"name":%q,"arguments":%s}}]}}]}`, name, encoded)
}

func count(t *testing.T, b *Brain, query string) (n int) {
	t.Helper()
	if err := b.db.QueryRow(query).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestEveryWriteToolIsGatedAfterWebHistoryAndConfirmsOnce(t *testing.T) {
	ctx := context.Background()
	b, sent := testBrain(t, toolReply("schedule_message", `{"when":"in 2 hours","text":"<b>hi</b>"}`), `{"choices":[{"message":{"role":"assistant","content":"Please confirm."}}]}`)
	b.logHistory(ctx, 1, "assistant", "from the web", true)
	if _, err := b.Handle(ctx, "do it", 1, 0); err != nil {
		t.Fatal(err)
	}
	if n := count(t, b, `SELECT count(*) FROM schedules`); n != 0 {
		t.Fatalf("schedules=%d before confirmation, want 0", n)
	}
	if len(*sent) != 1 || !strings.Contains((*sent)[0], "schedule message") || !strings.Contains((*sent)[0], `lt;b`) {
		t.Fatalf("confirmation must name the action and escape arguments: %v", *sent)
	}
	if err := b.ConfirmAction(ctx, 1, true); err != nil {
		t.Fatal(err)
	}
	if err := b.ConfirmAction(ctx, 1, true); err == nil {
		t.Fatal("second tap must be refused")
	}
	if n := count(t, b, `SELECT count(*) FROM schedules WHERE occurrence_at=next_at`); n != 1 {
		t.Fatalf("schedules=%d after two taps, want 1", n)
	}
}

func TestOnlyKnownReadToolsSkipTheGate(t *testing.T) {
	for _, tool := range toolDefinitions() {
		name := tool.Function.Name
		readName := strings.HasPrefix(name, "list_") || strings.HasPrefix(name, "show_") || strings.HasPrefix(name, "search_") || name == "web_search"
		if readOnlyTools[name] != readName {
			t.Errorf("%s: read-only=%v, want %v", name, readOnlyTools[name], readName)
		}
		if !readName && name != "cancel_reminder" && doneNames[name] == "" {
			t.Errorf("%s has no done label", name)
		}
	}
}

func TestCancelReminderConfirmationDoesNotAskAgain(t *testing.T) {
	ctx := context.Background()
	b, sent := testBrain(t)
	if _, err := b.db.Exec(`INSERT INTO reminders(body,due_at) VALUES('call','2099-01-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if _, err := b.execute(ctx, FunctionCall{Name: "cancel_reminder", Arguments: `{"reminder_id":1}`}, 1, 0); err != nil {
		t.Fatal(err)
	}
	if err := b.ConfirmAction(ctx, 1, true); err != nil {
		t.Fatal(err)
	}
	if len(*sent) != 1 || count(t, b, `SELECT count(*) FROM reminders WHERE status='cancelled'`) != 1 {
		t.Fatalf("messages=%d, reminder must be cancelled after one confirmation", len(*sent))
	}
}

func TestProviderFailureAfterActionReportsDone(t *testing.T) {
	b, _ := testBrain(t, toolReply("add_note", `{"text":"buy milk"}`))
	answer, err := b.Handle(context.Background(), "note buy milk", 1, 0)
	if err != nil || !strings.HasPrefix(answer, "Done: saved the note") {
		t.Fatalf("answer=%q err=%v", answer, err)
	}
}

func TestToolErrorsReachTheModel(t *testing.T) {
	b, _ := testBrain(t)
	_, err := b.execute(context.Background(), FunctionCall{Name: "schedule_message", Arguments: `{"when":"blah blah","text":"x"}`}, 1, 0)
	if err == nil || !strings.Contains(toolError(err), "blah") {
		t.Fatalf("time error must be specific: %v", err)
	}
}

func TestBriefReplacesExisting(t *testing.T) {
	b, _ := testBrain(t)
	for _, when := range []string{"7am", "8am"} {
		if _, err := b.execute(context.Background(), FunctionCall{Name: "schedule_brief", Arguments: `{"when":"` + when + `"}`}, 1, 0); err != nil {
			t.Fatal(err)
		}
	}
	if n := count(t, b, `SELECT count(*) FROM schedules WHERE kind='agenda' AND status='scheduled' AND repeat_rule='daily'`); n != 1 {
		t.Fatalf("active briefs=%d, want 1", n)
	}
}

func TestFinishReasonLength(t *testing.T) {
	b, _ := testBrain(t, `{"choices":[{"finish_reason":"length","message":{"role":"assistant","content":"half"}}]}`, `{"choices":[{"finish_reason":"length","message":{"role":"assistant","content":""}}]}`)
	messages := []Message{{Role: "user", Content: "x"}}
	got, err := b.client.Complete(context.Background(), messages, nil)
	if err != nil || got.Message.Content != "half"+cutShortNotice {
		t.Fatalf("content=%q err=%v", got.Message.Content, err)
	}
	if _, err := b.client.Complete(context.Background(), messages, nil); err == nil {
		t.Fatal("empty truncated answer must be an error")
	}
}

func TestPublicURL(t *testing.T) {
	for _, raw := range []string{"http://localhost/x", "http://127.0.0.1:8081", "http://10.0.0.5", "http://169.254.169.254/latest", "http://[::1]/", "http://[::ffff:127.0.0.1]/", "http://127.1/", "http://2130706433/", "http://vm.internal", "http://user:pw@example.com", "file:///etc/passwd", "example.com"} {
		if _, err := publicURL(raw); err == nil {
			t.Errorf("%s must be rejected", raw)
		}
	}
	if _, err := publicURL("https://example.com/a?b=c"); err != nil {
		t.Error(err)
	}
}

func TestPaiseIsExact(t *testing.T) {
	for raw, want := range map[string]int64{`19.99`: 1999, `250`: 25000, `"1,250.5"`: 125050} {
		if got, err := (toolArgs{"a": json.RawMessage(raw)}).paise("a"); err != nil || got != want {
			t.Errorf("%s = %d, %v; want %d", raw, got, err, want)
		}
	}
	for _, raw := range []string{`0`, `-5`, `1.234`, `1e9`, `"abc"`} {
		if _, err := (toolArgs{"a": json.RawMessage(raw)}).paise("a"); err == nil {
			t.Errorf("%s must be rejected", raw)
		}
	}
}

func TestSaveLinkWithoutWebStillSaves(t *testing.T) {
	b, _ := testBrain(t)
	body, err := b.SaveLink(context.Background(), "https://example.com/a", 0)
	if err != nil || !strings.Contains(body, "example.com") || count(t, b, `SELECT count(*) FROM notes WHERE body LIKE '%#link'`) != 1 {
		t.Fatalf("body=%q err=%v", body, err)
	}
}
