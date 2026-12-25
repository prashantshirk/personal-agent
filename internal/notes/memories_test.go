package notes

import (
	"context"
	"testing"
	"time"

	"secondbrain/internal/db"
)

func TestMemoriesPicksSameDayAndOneOlderNote(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	loc := time.FixedZone("IST", 19800)
	for _, row := range [][2]string{{"2026-11-24 20:00:00", "same local day"}, {"2026-09-03T10:00:00Z", "old"}, {"2026-12-24 10:00:00", "recent"}} {
		if _, err := database.Exec(`INSERT INTO notes(created_at,body) VALUES(?,?)`, row[0], row[1]); err != nil {
			t.Fatal(err)
		}
	}
	got, err := New(database).Memories(ctx, time.Date(2026, 12, 25, 12, 0, 0, 0, loc), loc)
	if err != nil || len(got) != 2 || got[0].Body != "same local day" || got[1].Body != "old" {
		t.Fatalf("memories = %+v, err = %v", got, err)
	}
}
