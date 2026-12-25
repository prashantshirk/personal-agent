package db

import (
	"context"
	"time"
)

type InboxRow struct {
	ID      int64
	Raw     string
	Started bool
}

func (d *DB) LogUpdate(ctx context.Context, updateID int64, kind, raw string) (int64, bool, error) {
	res, err := d.ExecContext(ctx, `INSERT OR IGNORE INTO inbox(received_at,kind,raw,update_id) VALUES(datetime('now'),?,?,?)`, kind, raw, updateID)
	if err != nil {
		return 0, false, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return 0, false, nil
	}
	id, err := res.LastInsertId()
	return id, true, err
}

func (d *DB) StartInbox(ctx context.Context, id int64) error {
	_, err := d.ExecContext(ctx, `UPDATE inbox SET started_at=? WHERE id=?`, time.Now().UTC().Format(time.RFC3339Nano), id)
	return err
}

func (d *DB) UnfinishedInbox(ctx context.Context) ([]InboxRow, error) {
	rows, err := d.QueryContext(ctx, `SELECT id,COALESCE(raw,''),started_at IS NOT NULL FROM inbox WHERE update_id IS NOT NULL AND handled=0 AND error IS NULL ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []InboxRow
	for rows.Next() {
		var row InboxRow
		if err := rows.Scan(&row.ID, &row.Raw, &row.Started); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

func (d *DB) Prune(ctx context.Context, now time.Time) error {
	cutoff := now.AddDate(0, 0, -30).UTC()
	for _, statement := range []string{
		`DELETE FROM inbox WHERE received_at<? AND id<(SELECT max(id) FROM inbox)`,
		`DELETE FROM pending_transcripts WHERE created_at<?`,
		`DELETE FROM pending_actions WHERE created_at<?`,
		`DELETE FROM jobs WHERE type='index_file' AND status='done' AND created_at<?`,
	} {
		if _, err := d.ExecContext(ctx, statement, cutoff.Format("2006-01-02")); err != nil {
			return err
		}
	}
	return nil
}
