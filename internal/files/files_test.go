package files

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"secondbrain/internal/db"
)

type memoryStore map[string]bool

func (m memoryStore) UploadEncrypted(_ context.Context, key, _, _ string) error {
	m[key] = true
	return nil
}
func (m memoryStore) DownloadDecrypted(context.Context, string, string) error { return nil }
func (m memoryStore) Delete(_ context.Context, key string) error              { delete(m, key); return nil }

func TestDeletedFileIDIsNeverReusedOrTargeted(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	store := memoryStore{}
	service := New(database, store)
	save := func(name string) Saved {
		path := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(path, []byte(name), 0600); err != nil {
			t.Fatal(err)
		}
		saved, err := service.Save(ctx, path, name, "text/plain", "")
		if err != nil {
			t.Fatal(err)
		}
		return saved
	}
	first := save("a.txt")
	confirm, _ := service.RequestDelete(ctx, first.ID)
	stale, _ := service.RequestDelete(ctx, first.ID)
	if _, err := database.Exec(`INSERT INTO schedules(chat_id,kind,file_id,next_at,created_at) VALUES(1,'send_file',?,'2030','2026')`, first.ID); err != nil {
		t.Fatal(err)
	}
	if err := service.FinishDelete(ctx, confirm, true); err != nil {
		t.Fatal(err)
	}
	second := save("b.txt")
	if second.ID == first.ID {
		t.Fatalf("file ID %d was reused", first.ID)
	}
	if err := service.FinishDelete(ctx, stale, true); err == nil {
		t.Fatal("stale confirmation must not delete anything")
	}
	var active int
	if err := database.QueryRow(`SELECT count(*) FROM schedules WHERE status='scheduled'`).Scan(&active); err != nil || active != 0 {
		t.Fatalf("active schedules=%d err=%v", active, err)
	}
	if len(store) != 1 {
		t.Fatalf("stored objects=%d, want 1", len(store))
	}
	if err := service.Tag(ctx, second.ID, "home"); err != nil {
		t.Fatal(err)
	}
	if results, _, err := service.Search(ctx, "tag:home", 10, 0); err != nil || len(results) != 1 {
		t.Fatalf("results=%+v err=%v", results, err)
	}
	if rows, err := service.ListPage(ctx, "document", 5, 1); err != nil || len(rows) != 0 {
		t.Fatalf("rows=%+v err=%v", rows, err)
	}
}
