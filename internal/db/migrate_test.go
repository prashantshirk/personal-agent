package db

import (
	"context"
	"database/sql"
	"fmt"
	"io/fs"
	"path/filepath"
	"testing"
)

func TestMigrateFromVersion10KeepsData(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	old, err := sql.Open("sqlite", "file:"+filepath.ToSlash(filepath.Join(dir, "secondbrain.db"))+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	old.SetMaxOpenConns(1)
	run := func(statement string) {
		t.Helper()
		if _, err := old.Exec(statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	for version := 1; version <= 10; version++ {
		names, err := fs.Glob(migrations, fmt.Sprintf("migrations/%03d_*.sql", version))
		if err != nil || len(names) != 1 {
			t.Fatalf("migration %d: %v %v", version, names, err)
		}
		content, err := migrations.ReadFile(names[0])
		if err != nil {
			t.Fatal(err)
		}
		run(string(content))
	}
	for _, statement := range []string{
		`PRAGMA user_version = 10`,
		`INSERT INTO files(id,created_at,name,r2_key,sha256) VALUES(4,'2026-01-01T00:00:00Z','a.pdf','ka','ha'),(7,'2026-01-02T00:00:00Z','b.pdf','kb','hb')`,
		`INSERT INTO file_pages(file_id,page,source,body) VALUES(4,1,'text','page one'),(7,1,'ocr','page two')`,
		`INSERT INTO schedules(chat_id,kind,file_id,next_at,created_at) VALUES(42,'send_file',19,'2030-01-01T00:00:00Z','2026-01-01T00:00:00Z')`,
		`INSERT INTO notes(created_at,body) VALUES('2026-01-01 10:00:00','keep note')`,
		`INSERT INTO reminders(body,due_at,repeat_rule) VALUES('keep reminder','2030-01-01T00:00:00Z','daily')`,
		`INSERT INTO tasks(created_at,body,due_at) VALUES('2026-01-01T00:00:00Z','keep task','2030-01-01T00:00:00Z')`,
		`INSERT INTO inbox(received_at,kind,raw) VALUES('2026-01-01','text','{}'),('2026-01-01','text','{}')`,
	} {
		run(statement)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	database, err := Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	for query, want := range map[string]int64{
		`PRAGMA user_version`: 11,
		`SELECT count(*) FROM files WHERE (id=4 AND name='a.pdf') OR (id=7 AND name='b.pdf')`:                       2,
		`SELECT count(*) FROM file_pages WHERE (file_id=4 AND body='page one') OR (file_id=7 AND body='page two')`:  2,
		`SELECT count(*) FROM schedules WHERE file_id=19 AND next_at='2030-01-01T00:00:00Z' AND status='scheduled'`: 1,
		`SELECT count(*) FROM notes WHERE body='keep note'`:                                                         1,
		`SELECT count(*) FROM reminders WHERE body='keep reminder' AND repeat_rule='daily' AND status='scheduled'`:  1,
		`SELECT count(*) FROM tasks WHERE body='keep task' AND due_at='2030-01-01T00:00:00Z' AND status='open'`:     1,
		`SELECT count(*) FROM inbox WHERE update_id IS NULL`:                                                        2,
		`SELECT count(*) FROM pragma_foreign_key_check`:                                                             0,
	} {
		var got int64
		if err := database.QueryRow(query).Scan(&got); err != nil {
			t.Errorf("%s: %v", query, err)
		} else if got != want {
			t.Errorf("%s = %d, want %d", query, got, want)
		}
	}
	unfinished, err := database.UnfinishedInbox(ctx)
	if err != nil || len(unfinished) != 0 {
		t.Errorf("old inbox rows would be replayed: %+v, %v", unfinished, err)
	}
	for want := int64(20); want <= 21; want++ {
		res, err := database.Exec(`INSERT INTO file_ids DEFAULT VALUES`)
		if err != nil {
			t.Fatal(err)
		}
		if id, err := res.LastInsertId(); err != nil || id != want {
			t.Fatalf("new file ID = %d, want %d: %v", id, want, err)
		}
	}
}
