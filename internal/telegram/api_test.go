package telegram

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestNetworkErrorsNeverContainToken(t *testing.T) {
	client := New("123456:SECRET", "http://127.0.0.1:1", time.Second)
	_, pollErr := client.GetUpdates(context.Background(), 0)
	for _, err := range []error{client.SendMessage(context.Background(), 1, "x"), pollErr} {
		if err == nil || strings.Contains(err.Error(), "SECRET") {
			t.Fatalf("error must exist and hide the bot token: %v", err)
		}
	}
}

func TestRateLimitRetriesAndUnchangedEditSucceeds(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			_, _ = w.Write([]byte(`{"ok":false,"description":"Too Many Requests","parameters":{"retry_after":1}}`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":false,"description":"Bad Request: message is not modified"}`))
	}))
	defer server.Close()
	if err := New("t", server.URL, time.Second).EditMessageText(context.Background(), 1, 2, "x"); err != nil || calls != 2 {
		t.Fatalf("err=%v calls=%d, want nil and 2", err, calls)
	}
}
