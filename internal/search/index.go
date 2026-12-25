package search

import (
	"context"
	"database/sql"
)

var indexTables = []string{"search_fts", "search_tri"}

func rowID(kind string, id int64, page int) int64 {
	row := rowBase | id<<pageBits | min(int64(page), maxPage)
	if kind == "note" {
		row |= noteBit
	}
	return row
}

func deleteRange(ctx context.Context, tx *sql.Tx, kind string, id int64, from, to int) error {
	for _, table := range indexTables {
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE rowid BETWEEN ? AND ?`, rowID(kind, id, from), rowID(kind, id, to)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE rowid<? AND kind=? AND CAST(ref_id AS INTEGER)=? AND CAST(page AS INTEGER) BETWEEN ? AND ?`, rowBase, kind, id, from, to); err != nil {
			return err
		}
	}
	return nil
}

func insertRow(ctx context.Context, tx *sql.Tx, kind string, id int64, page int, title, tags, body string) error {
	for _, table := range indexTables {
		if _, err := tx.ExecContext(ctx, `INSERT INTO `+table+`(rowid,title,tags,body,kind,ref_id,page) VALUES(?,?,?,?,?,?,?)`, rowID(kind, id, page), title, tags, body, kind, id, page); err != nil {
			return err
		}
	}
	return nil
}

func IndexNote(ctx context.Context, tx *sql.Tx, id int64, body, tags string) error {
	if err := DeleteNote(ctx, tx, id); err != nil {
		return err
	}
	return insertRow(ctx, tx, "note", id, 0, body, Normalize(tags), Normalize(body))
}

func DeleteNote(ctx context.Context, tx *sql.Tx, id int64) error {
	return deleteRange(ctx, tx, "note", id, 0, 0)
}

func IndexFileMetadata(ctx context.Context, tx *sql.Tx, id int64, title, caption, tags string) error {
	if err := deleteRange(ctx, tx, "file", id, 0, 0); err != nil {
		return err
	}
	return insertRow(ctx, tx, "file", id, 0, Normalize(title), Normalize(tags), Normalize(caption))
}

func IndexFilePage(ctx context.Context, tx *sql.Tx, id int64, page int, title, tags, body string) error {
	if err := deleteRange(ctx, tx, "file", id, page, page); err != nil {
		return err
	}
	return InsertFilePage(ctx, tx, id, page, title, tags, body)
}

func InsertFilePage(ctx context.Context, tx *sql.Tx, id int64, page int, title, tags, body string) error {
	return insertRow(ctx, tx, "file", id, page, Normalize(title), Normalize(tags), Normalize(body))
}

func DeleteFile(ctx context.Context, tx *sql.Tx, id int64) error {
	return deleteRange(ctx, tx, "file", id, 0, int(maxPage))
}

func DeleteFilePages(ctx context.Context, tx *sql.Tx, id int64) error {
	return deleteRange(ctx, tx, "file", id, 1, int(maxPage))
}

func Rekey(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, table := range indexTables {
		legacy, err := legacyRows(ctx, tx, table)
		if err != nil {
			return err
		}
		for _, old := range legacy {
			var title, tags, body, kind string
			var id int64
			var page int
			if err := tx.QueryRowContext(ctx, `SELECT title,tags,body,kind,CAST(ref_id AS INTEGER),COALESCE(CAST(page AS INTEGER),0) FROM `+table+` WHERE rowid=?`, old).Scan(&title, &tags, &body, &kind, &id, &page); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE rowid IN (?,?)`, old, rowID(kind, id, page)); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO `+table+`(rowid,title,tags,body,kind,ref_id,page) VALUES(?,?,?,?,?,?,?)`, rowID(kind, id, page), title, tags, body, kind, id, page); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

func legacyRows(ctx context.Context, tx *sql.Tx, table string) ([]int64, error) {
	rows, err := tx.QueryContext(ctx, `SELECT rowid FROM `+table+` WHERE rowid<? ORDER BY rowid`, rowBase)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}
