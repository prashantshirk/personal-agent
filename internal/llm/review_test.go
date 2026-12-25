package llm

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const emptyReply = `{"choices":[{"message":{"role":"assistant","content":""}}],"usage":{"prompt_tokens":7,"completion_tokens":1}}`

func TestSavedLinkHistoryHasOnlyTheURL(t *testing.T) {
	ctx := context.Background()
	b, _ := testBrain(t)
	if _, err := b.execute(ctx, FunctionCall{Name: "save_link", Arguments: `{"url":"https://example.com/a"}`}, 1, 0); err != nil {
		t.Fatal(err)
	}
	var content string
	if err := b.db.QueryRow(`SELECT content FROM chat_history`).Scan(&content); err != nil || content != "Saved a link: https://example.com/a" {
		t.Fatalf("history=%q err=%v", content, err)
	}
}

func TestConfirmationStoresAbsoluteTimes(t *testing.T) {
	b, sent := testBrain(t)
	if _, err := b.requestConfirmation(context.Background(), 1, FunctionCall{Name: "set_reminder", Arguments: `{"when":"in 2 hours","text":"call"}`}, 0); err != nil {
		t.Fatal(err)
	}
	var payload string
	if err := b.db.QueryRow(`SELECT payload FROM pending_actions`).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	var pending pendingTool
	var args map[string]string
	if json.Unmarshal([]byte(payload), &pending) != nil || json.Unmarshal([]byte(pending.Arguments), &args) != nil {
		t.Fatalf("payload=%s", payload)
	}
	at, err := time.Parse(time.RFC3339, args["when"])
	if err != nil || time.Until(at) < 119*time.Minute {
		t.Fatalf("when=%q must be absolute", args["when"])
	}
	if !strings.Contains((*sent)[0], at.Format("Mon 2 Jan 2006, 15:04")) {
		t.Fatalf("card must show the resolved time: %s", (*sent)[0])
	}
	if stored, _, err := resolveTime("due", "tomorrow", time.Now(), time.UTC); err != nil || len(stored) != 10 {
		t.Fatalf("a due date without a clock must stay a date: %q %v", stored, err)
	}
}

func TestEmptyAnswerKeepsTheAcknowledgement(t *testing.T) {
	b, _ := testBrain(t, toolReply("add_task", `{"text":"pay rent"}`), emptyReply)
	answer, err := b.Handle(context.Background(), "task pay rent", 1, 0)
	if err != nil || !strings.HasPrefix(answer, "Done: added the task") {
		t.Fatalf("answer=%q err=%v", answer, err)
	}
	b, _ = testBrain(t, toolReply("complete_task", `{"task_id":99}`), emptyReply)
	if answer, err := b.Handle(context.Background(), "done 99", 1, 0); err == nil {
		t.Fatalf("a failed action with an empty answer must be an error, got %q", answer)
	}
}

func TestInvalidActionsNeverReachConfirmation(t *testing.T) {
	b, sent := testBrain(t)
	for name, arguments := range map[string]string{
		"cancel_schedule":  `{"schedule_id":9}`,
		"complete_task":    `{"task_id":9}`,
		"cancel_reminder":  `{"reminder_id":9}`,
		"schedule_file":    `{"when":"in 2 hours","file_id":9}`,
		"schedule_message": `{"when":"in 2 hours","text":"x","repeat":"nonsense"}`,
		"set_reminder":     `{"when":"whenever","text":"x"}`,
		"save_link":        `{"url":"http://127.0.0.1"}`,
		"add_note":         `{"text":"` + strings.Repeat("a", maxCardRunes+1) + `"}`,
	} {
		if _, err := b.requestConfirmation(context.Background(), 1, FunctionCall{Name: name, Arguments: arguments}, 0); err == nil {
			t.Errorf("%s must be refused", name)
		}
	}
	if len(*sent) != 0 || count(t, b, `SELECT count(*) FROM pending_actions`) != 0 {
		t.Fatal("refused actions must not create a card")
	}
}

func TestExtraContentOnlyGoesToGemini(t *testing.T) {
	extra := json.RawMessage(`{"google":1}`)
	messages := []Message{{Role: "assistant", ExtraContent: extra, ToolCalls: []ToolCall{{ID: "1", ExtraContent: extra}}}}
	encoded, _ := json.Marshal(messagesFor(Provider{BaseURL: "https://api.groq.com/openai/v1"}, messages))
	if strings.Contains(string(encoded), "extra_content") {
		t.Fatalf("leaked: %s", encoded)
	}
	encoded, _ = json.Marshal(messagesFor(Provider{BaseURL: "https://generativelanguage.googleapis.com/v1beta/openai"}, messages))
	if strings.Count(string(encoded), "extra_content") != 2 {
		t.Fatalf("Gemini needs its own metadata back: %s", encoded)
	}
}

func TestLastRoundOnlyAnswers(t *testing.T) {
	b, _ := testBrain(t)
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), `"tool_choice":"none"`) && strings.Contains(string(body), `"tools"`) {
			_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"All set."}}]}`))
			return
		}
		_, _ = w.Write([]byte(toolReply("add_note", `{"text":"x"}`)))
	}))
	defer server.Close()
	b.client.Providers[0].BaseURL = server.URL
	answer, err := b.Handle(context.Background(), "loop", 1, 0)
	if err != nil || answer != "All set." || calls != 6 {
		t.Fatalf("answer=%q calls=%d err=%v", answer, calls, err)
	}
}

func TestWebHistoryDropsPrivateViews(t *testing.T) {
	ctx := context.Background()
	b, _ := testBrain(t)
	b.logHistory(ctx, 1, "assistant", "Shown to user:\nsalary 5000", false)
	if messages, _ := b.loadHistory(ctx, 1); len(messages) != 1 {
		t.Fatalf("messages=%d, want the view kept without web content", len(messages))
	}
	b.logHistory(ctx, 1, "assistant", "web answer", true)
	if messages, web := b.loadHistory(ctx, 1); !web || len(messages) != 1 || messages[0].Content != "web answer" {
		t.Fatalf("private view must be dropped: %+v", messages)
	}
}

func TestEmptyCompletionStillCountsTokensAndEmptyReportFails(t *testing.T) {
	b, _ := testBrain(t, emptyReply)
	if report, err := b.RunReport(context.Background(), 1, "x"); err == nil {
		t.Fatalf("report=%q, want an error", report)
	}
	if n := count(t, b, `SELECT prompt_tokens+completion_tokens FROM llm_usage`); n != 8 {
		t.Fatalf("tokens=%d, want 8", n)
	}
}
