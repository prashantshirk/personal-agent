package firecrawl

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

const maxPageBytes = 1 << 20

type Page struct{ Title, Markdown string }

func reserveCall(ctx context.Context, db *sql.DB, dailyCap int) error {
	day := time.Now().UTC().Format("2006-01-02")
	res, err := db.ExecContext(ctx, `INSERT INTO firecrawl_usage(day,calls) SELECT ?,1 WHERE ?>0 ON CONFLICT(day) DO UPDATE SET calls=calls+1 WHERE calls<?`, day, dailyCap, dailyCap)
	if err != nil {
		return err
	}
	if changed, _ := res.RowsAffected(); changed == 0 {
		return fmt.Errorf("daily web search limit reached")
	}
	return nil
}

func (c *Client) Scrape(ctx context.Context, db *sql.DB, link string, dailyCap int) (Page, error) {
	if err := reserveCall(ctx, db, dailyCap); err != nil {
		return Page{}, err
	}
	payload, err := json.Marshal(map[string]any{"url": link, "formats": []string{"markdown"}, "onlyMainContent": true})
	if err != nil {
		return Page{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.scrapeEndpoint, bytes.NewReader(payload))
	if err != nil {
		return Page{}, err
	}
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return Page{}, fmt.Errorf("Firecrawl scrape failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return Page{}, fmt.Errorf("Firecrawl returned HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 2*maxPageBytes))
	if err != nil {
		return Page{}, err
	}
	var decoded struct {
		Success bool `json:"success"`
		Data    struct {
			Markdown string `json:"markdown"`
			Metadata struct {
				Title json.RawMessage `json:"title"`
			} `json:"metadata"`
		} `json:"data"`
	}
	if err := json.Unmarshal(data, &decoded); err != nil {
		return Page{}, fmt.Errorf("decode Firecrawl page: %w", err)
	}
	if !decoded.Success {
		return Page{}, fmt.Errorf("Firecrawl could not read the page")
	}
	var title string
	_ = json.Unmarshal(decoded.Data.Metadata.Title, &title)
	return Page{Title: clip(title, 200), Markdown: clip(decoded.Data.Markdown, maxPageBytes)}, nil
}
