package files

import (
	"context"
	"encoding/json"
	"time"

	"secondbrain/internal/search"
)

func (s *Service) Reindex(ctx context.Context) (int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT id FROM files WHERE COALESCE(mime,'') NOT LIKE 'video/%'
AND (mime LIKE 'image/%' OR index_status IN ('failed','skipped','pending','running') OR COALESCE(ocr_pages,0)>0)
AND id NOT IN (SELECT json_extract(payload,'$.file_id') FROM jobs WHERE type='index_file' AND status IN ('pending','running')) ORDER BY id`)
	if err != nil {
		return 0, err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	for _, id := range ids {
		if err := search.DeleteFilePages(ctx, tx, id); err != nil {
			return 0, err
		}
		for _, statement := range []string{
			`DELETE FROM file_pages WHERE file_id=?`,
			`DELETE FROM jobs WHERE type='index_file' AND json_extract(payload,'$.file_id')=?`,
			`UPDATE files SET index_status='pending',pages=NULL,ocr_pages=NULL,progress_message_id=0 WHERE id=?`,
		} {
			if _, err := tx.ExecContext(ctx, statement, id); err != nil {
				return 0, err
			}
		}
		payload, err := json.Marshal(map[string]any{"file_id": id, "bulk": true})
		if err != nil {
			return 0, err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO jobs(type,payload,status,created_at) VALUES('index_file',?,'pending',?)`, string(payload), now); err != nil {
			return 0, err
		}
	}
	return len(ids), tx.Commit()
}
