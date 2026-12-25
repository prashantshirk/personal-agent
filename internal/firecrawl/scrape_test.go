package firecrawl

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"secondbrain/internal/db"
)

func TestScrapeReadsTitleAndSharesDailyCap(t *testing.T) {
	database, err := db.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"data":{"markdown":"# Hi","metadata":{"title":"Page"}}}`))
	}))
	defer server.Close()
	client := New("k", time.Second)
	client.scrapeEndpoint = server.URL
	page, err := client.Scrape(context.Background(), database.DB, "https://example.com", 1)
	if err != nil || page.Title != "Page" || page.Markdown != "# Hi" {
		t.Fatalf("page=%+v err=%v", page, err)
	}
	if _, err := client.Search(context.Background(), database.DB, "x", 5, 1); err == nil {
		t.Fatal("scrape and search must share the daily cap")
	}
}
