package search

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	"secondbrain/internal/db"
)

func TestNormalize(t *testing.T) {
	if got, want := Normalize("  Dépo-\nsit\t  security   \n\n deposit "), "déposit security deposit"; got != want {
		t.Fatalf("Normalize()=%q, want %q", got, want)
	}
}

func TestParseFilters(t *testing.T) {
	query, filter, err := Parse("lease type:pdf after:2026-01-02 tag:home")
	if err != nil || query != "lease" || filter.Type != "pdf" || filter.Tag != "home" || filter.After.IsZero() {
		t.Fatalf("unexpected parse: %q %#v %v", query, filter, err)
	}
	if _, _, err := Parse("x type:nope"); err == nil {
		t.Fatal("unknown type filter must fail")
	}
}

func TestTermsDropFillerAndQuoteOperators(t *testing.T) {
	if got := joinTerms(Terms("where is my passport?"), " AND "); got != `"passport"*` {
		t.Fatalf("query=%q", got)
	}
	if got := Terms("the"); len(got) != 1 {
		t.Fatalf("filler-only query must keep its words, got %v", got)
	}
	if got := joinTerms([]string{`"rent due"`, "or"}, " OR "); got != `"rent due" OR "or"` {
		t.Fatalf("query=%q", got)
	}
}

func fixture(t *testing.T) *sql.DB {
	t.Helper()
	database, err := db.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	return database.DB
}

func inTx(t *testing.T, database *sql.DB, work func(*sql.Tx) error) {
	t.Helper()
	tx, err := database.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := work(tx); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func addFile(t *testing.T, database *sql.DB, id int64, name, mime, created string, pages ...string) {
	t.Helper()
	inTx(t, database, func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO files(id,created_at,name,mime,sha256,r2_key) VALUES(?,?,?,?,?,?)`, id, created, name, mime, name, name); err != nil {
			return err
		}
		if err := IndexFileMetadata(context.Background(), tx, id, name, "", ""); err != nil {
			return err
		}
		for i, body := range pages {
			if err := IndexFilePage(context.Background(), tx, id, i+1, name, "", body); err != nil {
				return err
			}
		}
		return nil
	})
}

func addNote(t *testing.T, database *sql.DB, id int64, body, created string) {
	t.Helper()
	inTx(t, database, func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO notes(id,created_at,body) VALUES(?,?,?)`, id, created, body); err != nil {
			return err
		}
		return IndexNote(context.Background(), tx, id, body, "")
	})
}

func find(t *testing.T, database *sql.DB, query string) ([]Result, string) {
	t.Helper()
	results, mode, err := Query(context.Background(), database, query, 10, 0)
	if err != nil {
		t.Fatalf("%q: %v", query, err)
	}
	return results, mode
}

func TestQueryBehaviour(t *testing.T) {
	database := fixture(t)
	addNote(t, database, 1, "wifi password is under the router", "2026-01-05 10:00:00")
	addFile(t, database, 1, "Invoice_Dec.pdf", "application/pdf", "2026-12-20T10:00:00Z", "electricity invoice total 450", "invoice terms", "blank")
	addFile(t, database, 2, "budget.xlsx", "", "2026-11-01T10:00:00Z", "rent groceries")
	addFile(t, database, 3, "scan.jpg", "image/jpeg", "2026-10-01T10:00:00Z", "passport number of holder")

	results, _ := find(t, database, "invoice after:2026-12-01")
	if len(results) != 1 || results[0].RefID != 1 || results[0].Pages < 2 || results[0].Name != "Invoice_Dec.pdf" {
		t.Fatalf("file must be judged by its own date and grouped: %+v", results)
	}
	if !strings.Contains(results[0].Highlight, HighlightStart+"invoice"+HighlightEnd) {
		t.Fatalf("missing highlight: %q", results[0].Highlight)
	}
	if results, _ = find(t, database, "wifi after:2026-12-01"); len(results) != 0 {
		t.Fatalf("old note must be filtered: %+v", results)
	}
	if results, mode := find(t, database, "type:sheet"); len(results) != 1 || results[0].RefID != 2 || mode != "filter" {
		t.Fatalf("filter-only search: %+v %s", results, mode)
	}
	if results, _ = find(t, database, "where is my passport?"); len(results) != 1 || results[0].RefID != 3 {
		t.Fatalf("question search: %+v", results)
	}
	if results, _ = find(t, database, "groc"); len(results) != 1 || results[0].RefID != 2 {
		t.Fatalf("prefix search: %+v", results)
	}
	if results, mode := find(t, database, "electrcity"); len(results) != 1 || results[0].RefID != 1 || mode != "fuzzy" {
		t.Fatalf("typo search: %+v %s", results, mode)
	}
	if results, _ = find(t, database, "zebra"); len(results) != 0 {
		t.Fatalf("junk returned: %+v", results)
	}
	if results, _ = find(t, database, `a"b* (NEAR ^ col:x`); len(results) != 0 {
		t.Fatalf("operators must be literal: %+v", results)
	}
}

func TestLegacyRowsAreFoundDeletedAndRekeyed(t *testing.T) {
	database := fixture(t)
	addFile(t, database, 1, "a.pdf", "application/pdf", "2026-01-01T00:00:00Z")
	addFile(t, database, 2, "b.pdf", "application/pdf", "2026-01-01T00:00:00Z")
	for _, table := range indexTables {
		for id := 1; id <= 2; id++ {
			if _, err := database.Exec(`INSERT INTO `+table+`(rowid,title,tags,body,kind,ref_id,page) VALUES(?,'t','','legacyword','file',?,1)`, id, id); err != nil {
				t.Fatal(err)
			}
		}
	}
	inTx(t, database, func(tx *sql.Tx) error { return DeleteFile(context.Background(), tx, 1) })
	if results, _ := find(t, database, "legacyword"); len(results) != 1 || results[0].RefID != 2 {
		t.Fatalf("legacy delete: %+v", results)
	}
	if err := Rekey(context.Background(), database); err != nil {
		t.Fatal(err)
	}
	var old int
	if err := database.QueryRow(`SELECT count(*) FROM search_fts WHERE rowid<?`, rowBase).Scan(&old); err != nil || old != 0 {
		t.Fatalf("legacy rows left=%d err=%v", old, err)
	}
	if results, _ := find(t, database, "legacyword"); len(results) != 1 || results[0].Page != 1 {
		t.Fatalf("rekeyed row lost: %+v", results)
	}
}
