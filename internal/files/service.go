package files

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"secondbrain/internal/db"
	"secondbrain/internal/search"
	"secondbrain/internal/storage"
	"secondbrain/internal/telegram"
)

type Service struct {
	db      *db.DB
	storage storage.Store
}
type Saved struct {
	ID        int64
	Name      string
	Size      int64
	Duplicate bool
}

func New(database *db.DB, store storage.Store) *Service {
	return &Service{db: database, storage: store}
}

func (s *Service) Save(ctx context.Context, path, name, mimeType, caption string) (Saved, error) {
	if s.storage == nil {
		return Saved{}, fmt.Errorf("file storage is not configured")
	}
	name = safeName(name)
	file, err := os.Open(path)
	if err != nil {
		return Saved{}, err
	}
	hash := sha256.New()
	size, copyErr := io.Copy(hash, file)
	closeErr := file.Close()
	if copyErr != nil {
		return Saved{}, copyErr
	}
	if closeErr != nil {
		return Saved{}, closeErr
	}
	digest := hex.EncodeToString(hash.Sum(nil))
	var existingID int64
	var existingName string
	err = s.db.QueryRowContext(ctx, `SELECT id,name FROM files WHERE sha256=?`, digest).Scan(&existingID, &existingName)
	if err == nil {
		return Saved{ID: existingID, Name: existingName, Size: size, Duplicate: true}, nil
	}
	if err != sql.ErrNoRows {
		return Saved{}, err
	}
	key, err := storage.RandomKey()
	if err != nil {
		return Saved{}, err
	}
	if err = s.storage.UploadEncrypted(ctx, key, path, mimeType); err != nil {
		return Saved{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		_ = s.storage.Delete(ctx, key)
		return Saved{}, err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `INSERT INTO file_ids DEFAULT VALUES`)
	if err != nil {
		_ = s.storage.Delete(ctx, key)
		return Saved{}, err
	}
	id, err := res.LastInsertId()
	if err == nil {
		_, err = tx.ExecContext(ctx, `INSERT INTO files(id,created_at,name,mime,size,sha256,r2_key,encrypted,caption,tags,index_status) VALUES(?,?,?,?,?,?,?,1,?,?,'pending')`, id, time.Now().UTC().Format(time.RFC3339Nano), name, mimeType, size, digest, key, caption, caption)
	}
	if err != nil {
		_ = s.storage.Delete(ctx, key)
		return Saved{}, err
	}
	if err = search.IndexFileMetadata(ctx, tx, id, name, caption, caption); err != nil {
		_ = s.storage.Delete(ctx, key)
		return Saved{}, err
	}
	payload, _ := json.Marshal(map[string]int64{"file_id": id})
	if _, err = tx.ExecContext(ctx, `INSERT INTO jobs(type,payload,status,created_at) VALUES('index_file',?,'pending',?)`, string(payload), time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		_ = s.storage.Delete(ctx, key)
		return Saved{}, err
	}
	if err = tx.Commit(); err != nil {
		_ = s.storage.Delete(ctx, key)
		return Saved{}, err
	}
	return Saved{ID: id, Name: name, Size: size}, nil
}
func (s *Service) SetProgressMessage(ctx context.Context, id, messageID int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE files SET progress_message_id=? WHERE id=?`, messageID, id)
	return err
}
func (s *Service) Search(ctx context.Context, query string, limit, offset int) ([]search.Result, string, error) {
	query += " type:file"
	return search.Query(ctx, s.db.DB, query, limit, offset)
}
func (s *Service) Recent(ctx context.Context) (string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,name,created_at,size,index_status FROM files ORDER BY created_at DESC LIMIT 20`)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var b strings.Builder
	for rows.Next() {
		var id, size int64
		var name, created, status string
		if err := rows.Scan(&id, &name, &created, &size, &status); err != nil {
			return "", err
		}
		fmt.Fprintf(&b, "#%d %s (%s, %s)\n", id, name, formatBytes(size), status)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if b.Len() == 0 {
		return "No files saved yet.", nil
	}
	return b.String(), nil
}

type FileRow struct {
	ID, Size           int64
	Name, Status, Mime string
}

func Category(mime, name string) string {
	ext := strings.ToLower(filepath.Ext(name))
	switch {
	case strings.HasPrefix(mime, "image/"):
		return "photo"
	case strings.HasPrefix(mime, "video/"):
		return "video"
	case mime == "application/pdf" || ext == ".pdf" || ext == ".docx" || ext == ".doc" || ext == ".txt" || ext == ".md" || ext == ".csv" || ext == ".xlsx" || ext == ".xls" || ext == ".pptx" || strings.Contains(mime, "word") || strings.Contains(mime, "document"):
		return "document"
	case ext == ".go" || ext == ".py" || ext == ".js" || ext == ".ts" || ext == ".java" || ext == ".c" || ext == ".cpp" || ext == ".rs" || ext == ".sh" || ext == ".json" || ext == ".html" || ext == ".css" || ext == ".yml" || ext == ".yaml":
		return "code"
	default:
		return "other"
	}
}

func (s *Service) List(ctx context.Context, category string, limit int) ([]FileRow, error) {
	return s.ListPage(ctx, category, limit, 0)
}

func (s *Service) ListPage(ctx context.Context, category string, limit, offset int) ([]FileRow, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,name,COALESCE(mime,''),size,index_status FROM files ORDER BY created_at DESC,id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []FileRow
	for rows.Next() {
		var r FileRow
		if err := rows.Scan(&r.ID, &r.Name, &r.Mime, &r.Size, &r.Status); err != nil {
			return nil, err
		}
		if Category(r.Mime, r.Name) != category {
			continue
		}
		if offset > 0 {
			offset--
			continue
		}
		out = append(out, r)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, rows.Err()
}

func (s *Service) Tag(ctx context.Context, id int64, tags string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var name, caption string
	if err = tx.QueryRowContext(ctx, `SELECT name,caption FROM files WHERE id=?`, id).Scan(&name, &caption); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE files SET tags=? WHERE id=?`, tags, id); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT page,source,body FROM file_pages WHERE file_id=? ORDER BY page`, id)
	if err != nil {
		return err
	}
	type page struct {
		n            int
		source, body string
	}
	var pages []page
	for rows.Next() {
		var p page
		if err = rows.Scan(&p.n, &p.source, &p.body); err != nil {
			rows.Close()
			return err
		}
		pages = append(pages, p)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	if err = search.DeleteFile(ctx, tx, id); err != nil {
		return err
	}
	if err = search.IndexFileMetadata(ctx, tx, id, name, caption, tags); err != nil {
		return err
	}
	for _, p := range pages {
		if err = search.InsertFilePage(ctx, tx, id, p.n, name, tags, p.body); err != nil {
			return err
		}
	}
	return tx.Commit()
}
func (s *Service) SendToChat(ctx context.Context, id, chatID int64, tempDir string, api *telegram.Client) error {
	var key, name, mimeType string
	if err := s.db.QueryRowContext(ctx, `SELECT r2_key,name,COALESCE(mime,'application/octet-stream') FROM files WHERE id=?`, id).Scan(&key, &name, &mimeType); err != nil {
		return err
	}
	if err := os.MkdirAll(tempDir, 0700); err != nil {
		return err
	}
	file, err := os.CreateTemp(tempDir, "retrieve-*")
	if err != nil {
		return err
	}
	path := file.Name()
	_ = file.Close()
	_ = os.Remove(path)
	defer os.Remove(path)
	if err = s.storage.DownloadDecrypted(ctx, key, path); err != nil {
		return err
	}
	return api.SendFile(ctx, chatID, path, name, mimeType)
}
func (s *Service) RequestDelete(ctx context.Context, id int64) (int64, error) {
	var name string
	if err := s.db.QueryRowContext(ctx, `SELECT name FROM files WHERE id=?`, id).Scan(&name); err != nil {
		return 0, err
	}
	payload, _ := json.Marshal(map[string]int64{"file_id": id})
	res, err := s.db.ExecContext(ctx, `INSERT INTO pending_actions(kind,payload,created_at,expires_at) VALUES('delete_file',?,?,?)`, string(payload), time.Now().UTC().Format(time.RFC3339Nano), time.Now().Add(10*time.Minute).UTC().Format(time.RFC3339Nano))
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}
func (s *Service) FinishDelete(ctx context.Context, actionID int64, confirm bool) error {
	var payload string
	err := s.db.QueryRowContext(ctx, `SELECT payload FROM pending_actions WHERE id=? AND kind='delete_file' AND status='pending' AND expires_at>?`, actionID, time.Now().UTC().Format(time.RFC3339Nano)).Scan(&payload)
	if err != nil {
		return err
	}
	var value struct {
		FileID int64 `json:"file_id"`
	}
	if err = json.Unmarshal([]byte(payload), &value); err != nil {
		return err
	}
	if !confirm {
		_, err = s.db.ExecContext(ctx, `UPDATE pending_actions SET status='rejected' WHERE id=?`, actionID)
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var key string
	if err = tx.QueryRowContext(ctx, `SELECT r2_key FROM files WHERE id=?`, value.FileID).Scan(&key); err != nil {
		return err
	}
	if err = search.DeleteFile(ctx, tx, value.FileID); err != nil {
		return err
	}
	for _, statement := range []string{
		`DELETE FROM files WHERE id=?`,
		`DELETE FROM jobs WHERE type='index_file' AND json_extract(payload,'$.file_id')=?`,
		`UPDATE schedules SET status='cancelled' WHERE file_id=? AND status IN ('scheduled','running')`,
		`UPDATE reminders SET status='cancelled' WHERE file_id=? AND status IN ('scheduled','fired')`,
		`UPDATE pending_actions SET status='rejected' WHERE kind='delete_file' AND status='pending' AND json_extract(payload,'$.file_id')=?`,
	} {
		if _, err = tx.ExecContext(ctx, statement, value.FileID); err != nil {
			return err
		}
	}
	if _, err = tx.ExecContext(ctx, `UPDATE pending_actions SET status='confirmed' WHERE id=?`, actionID); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if err = s.storage.Delete(ctx, key); err != nil {
		slog.Warn("deleted file left an orphaned stored object", "file_id", value.FileID, "error", err)
	}
	return nil
}
func safeName(name string) string {
	name = filepath.Base(strings.TrimSpace(name))
	if name == "" || name == "." || name == string(filepath.Separator) {
		return "file"
	}
	var b strings.Builder
	for _, r := range name {
		if r < 32 || r == 127 || r == '/' || r == '\\' {
			continue
		}
		b.WriteRune(r)
	}
	out := strings.TrimSpace(b.String())
	if out == "" {
		return "file"
	}
	return out
}
func formatBytes(size int64) string {
	if size >= 1<<20 {
		return fmt.Sprintf("%.1f MB", float64(size)/(1<<20))
	}
	if size >= 1<<10 {
		return fmt.Sprintf("%.1f KB", float64(size)/(1<<10))
	}
	return fmt.Sprintf("%d bytes", size)
}
