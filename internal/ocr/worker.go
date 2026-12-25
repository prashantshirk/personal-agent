package ocr

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"secondbrain/internal/config"
	"secondbrain/internal/db"
	"secondbrain/internal/files"
	"secondbrain/internal/search"
	"secondbrain/internal/storage"
	"secondbrain/internal/telegram"
)

const (
	jobInterval      = time.Second
	maxAttempts      = 3
	retryDelay       = 2 * time.Minute
	maxRenderSide    = 3500
	maxEmbeddedCount = 10
	reindexMarker    = "reindex_v2"
)

var pageCountPattern = regexp.MustCompile(`(?m)^Pages:\s+(\d+)\s*$`)
var errFileGone = errors.New("file was deleted")

type Worker struct {
	cfg     config.Config
	db      *db.DB
	storage storage.Store
	api     *telegram.Client
	chatID  int64
	log     *slog.Logger
	engine  *engine
}

type fileJob struct {
	FileID int64 `json:"file_id"`
	Bulk   bool  `json:"bulk"`
}

type indexedFile struct {
	id, progressID                 int64
	name, mime, key, caption, tags string
	path, dir                      string
}

func NewWorker(cfg config.Config, database *db.DB, store storage.Store, api *telegram.Client, chatID int64, logger *slog.Logger) *Worker {
	return &Worker{cfg: cfg, db: database, storage: store, api: api, chatID: chatID, log: logger, engine: &engine{tempDir: cfg.TempDir, langs: cfg.OCRLangs, run: runCommand}}
}

func timestamp(at time.Time) string { return at.UTC().Format(time.RFC3339Nano) }

func (w *Worker) Run(ctx context.Context) {
	w.recover(ctx)
	if err := w.reindexOnce(ctx); err != nil {
		w.log.Error("one-time reindex failed", "error", err)
	}
	ticker := time.NewTicker(jobInterval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		w.runOne(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (w *Worker) recover(ctx context.Context) {
	for _, statement := range []string{
		`UPDATE files SET index_status='failed' WHERE id IN (SELECT json_extract(payload,'$.file_id') FROM jobs WHERE type='index_file' AND status='running' AND attempts>=?)`,
		`UPDATE jobs SET status='failed',error='stopped the service repeatedly' WHERE status='running' AND attempts>=?`,
		`UPDATE jobs SET status='pending',started_at=NULL WHERE status='running' AND attempts<?`,
	} {
		if _, err := w.db.ExecContext(ctx, statement, maxAttempts); err != nil {
			w.log.Error("reset interrupted jobs failed", "error", err)
		}
	}
}

func (w *Worker) reindexOnce(ctx context.Context) error {
	var done int
	if err := w.db.QueryRowContext(ctx, `SELECT count(*) FROM jobs WHERE type=?`, reindexMarker).Scan(&done); err != nil || done > 0 {
		return err
	}
	if err := search.Rekey(ctx, w.db.DB); err != nil {
		return err
	}
	count, err := files.New(w.db, w.storage).Reindex(ctx)
	if err != nil {
		return err
	}
	w.log.Info("queued files for improved indexing", "count", count)
	_, err = w.db.ExecContext(ctx, `INSERT INTO jobs(type,payload,status,created_at,finished_at) VALUES(?,'{}','done',?,?)`, reindexMarker, timestamp(time.Now()), timestamp(time.Now()))
	return err
}

func (w *Worker) runOne(ctx context.Context) {
	var id int64
	var attempts int
	var typ, payload string
	err := w.db.QueryRowContext(ctx, `SELECT id,type,payload,attempts FROM jobs WHERE status='pending' AND (next_attempt_at IS NULL OR next_attempt_at<=?) ORDER BY COALESCE(json_extract(payload,'$.bulk'),0),id LIMIT 1`, timestamp(time.Now())).Scan(&id, &typ, &payload, &attempts)
	if err == sql.ErrNoRows || ctx.Err() != nil {
		return
	}
	if err != nil {
		w.log.Error("read next job failed", "error", err)
		return
	}
	attempts++
	if _, err = w.db.ExecContext(ctx, `UPDATE jobs SET status='running',attempts=?,started_at=? WHERE id=? AND status='pending'`, attempts, timestamp(time.Now()), id); err != nil {
		w.log.Error("claim job failed", "job_id", id, "error", err)
		return
	}
	var job fileJob
	if typ != "index_file" {
		err, attempts = fmt.Errorf("unsupported job type %q", typ), maxAttempts
	} else if err = json.Unmarshal([]byte(payload), &job); err != nil {
		attempts = maxAttempts
	} else {
		err = w.indexFile(ctx, job.FileID)
	}
	w.finish(ctx, id, attempts, job, err)
}

func (w *Worker) finish(ctx context.Context, id int64, attempts int, job fileJob, jobErr error) {
	save, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	exec := func(statement string, args ...any) {
		if _, err := w.db.ExecContext(save, statement, args...); err != nil {
			w.log.Error("update job failed", "job_id", id, "error", err)
		}
	}
	now := time.Now()
	switch {
	case jobErr == nil || errors.Is(jobErr, errFileGone):
		exec(`UPDATE jobs SET status='done',finished_at=?,error=NULL WHERE id=?`, timestamp(now), id)
	case ctx.Err() != nil:
		exec(`UPDATE jobs SET status='pending',attempts=?,started_at=NULL WHERE id=?`, attempts-1, id)
	case attempts < maxAttempts:
		w.log.Warn("background job will retry", "job_id", id, "attempt", attempts, "error", jobErr)
		exec(`UPDATE jobs SET status='pending',error=?,started_at=NULL,next_attempt_at=? WHERE id=?`, jobErr.Error(), timestamp(now.Add(time.Duration(attempts)*retryDelay)), id)
	default:
		w.log.Error("background job failed", "job_id", id, "error", jobErr)
		exec(`UPDATE jobs SET status='failed',error=?,finished_at=? WHERE id=?`, jobErr.Error(), timestamp(now), id)
		exec(`UPDATE files SET index_status='failed' WHERE id=?`, job.FileID)
		var name string
		var progressID int64
		if err := w.db.QueryRowContext(save, `SELECT name,COALESCE(progress_message_id,0) FROM files WHERE id=?`, job.FileID).Scan(&name, &progressID); err == nil {
			w.progress(progressID, fmt.Sprintf("⚠️ Saved %s, but I couldn't read its text after %d tries. You can still find it by name.", name, attempts))
		}
	}
}

func (w *Worker) indexFile(ctx context.Context, id int64) error {
	f := indexedFile{id: id}
	err := w.db.QueryRowContext(ctx, `SELECT name,COALESCE(mime,''),r2_key,COALESCE(caption,''),COALESCE(tags,''),COALESCE(progress_message_id,0) FROM files WHERE id=?`, id).Scan(&f.name, &f.mime, &f.key, &f.caption, &f.tags, &f.progressID)
	if err == sql.ErrNoRows {
		return errFileGone
	}
	if err != nil {
		return err
	}
	extension := strings.ToLower(filepath.Ext(f.name))
	var index func(context.Context, *indexedFile) error
	switch {
	case strings.HasPrefix(f.mime, "video/"):
		return w.skip(ctx, &f, "Video text is not read; find it by name, caption, tags or date.")
	case f.mime == "application/pdf" || extension == ".pdf":
		index = w.indexPDF
	case strings.HasPrefix(f.mime, "image/"):
		index = w.indexImage
	case extension == ".docx" || extension == ".xlsx" || extension == ".pptx" || strings.HasPrefix(f.mime, "application/vnd.openxmlformats-officedocument."):
		index = w.indexOffice
	case isText(f.mime, extension):
		index = w.indexText
	default:
		return w.skip(ctx, &f, "I can't read text inside this file type; find it by name, caption or tags.")
	}
	if err := os.MkdirAll(w.cfg.TempDir, 0700); err != nil {
		return err
	}
	if f.dir, err = os.MkdirTemp(w.cfg.TempDir, "index-*"); err != nil {
		return err
	}
	defer os.RemoveAll(f.dir)
	f.path = filepath.Join(f.dir, "source")
	if err := w.storage.DownloadDecrypted(ctx, f.key, f.path); err != nil {
		return err
	}
	if _, err := w.db.ExecContext(ctx, `UPDATE files SET index_status='running' WHERE id=?`, id); err != nil {
		return err
	}
	return index(ctx, &f)
}

func (w *Worker) skip(ctx context.Context, f *indexedFile, reason string) error {
	_, err := w.db.ExecContext(ctx, `UPDATE files SET index_status='skipped',pages=0,ocr_pages=0 WHERE id=?`, f.id)
	if err == nil {
		w.progress(f.progressID, fmt.Sprintf("✅ Saved %s. %s", f.name, reason))
	}
	return err
}

func (w *Worker) complete(ctx context.Context, f *indexedFile, pages int, message string) error {
	_, err := w.db.ExecContext(ctx, `UPDATE files SET index_status='done',pages=?,ocr_pages=(SELECT count(*) FROM file_pages WHERE file_id=files.id AND source IN ('ocr','ocr+text')) WHERE id=?`, pages, f.id)
	if err == nil {
		w.progress(f.progressID, message)
	}
	return err
}

func (w *Worker) indexPDF(ctx context.Context, f *indexedFile) error {
	info, err := runCommand(ctx, "pdfinfo", f.path)
	if err != nil {
		return err
	}
	matches := pageCountPattern.FindSubmatch(info)
	if len(matches) != 2 {
		return fmt.Errorf("pdfinfo did not report page count")
	}
	pages, _ := strconv.Atoi(string(matches[1]))
	if pages < 1 || pages > 100000 {
		return fmt.Errorf("PDF page count %d is outside supported bounds", pages)
	}
	imagePages := map[int]bool{}
	if w.cfg.OCRImagePages {
		if imagePages, err = w.findImagePages(ctx, f.path); err != nil {
			w.log.Warn("pdfimages page discovery failed", "file_id", f.id, "error", err)
		}
	}
	unreadable := 0
	for page := 1; page <= pages; page++ {
		var exists int
		if err := w.db.QueryRowContext(ctx, `SELECT count(*) FROM file_pages WHERE file_id=? AND page=?`, f.id, page).Scan(&exists); err != nil {
			return err
		}
		if exists > 0 {
			continue
		}
		body, source, pageErr := w.readPDFPage(ctx, f, page, imagePages[page])
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if pageErr != nil {
			w.log.Warn("PDF page could not be fully read", "file_id", f.id, "page", page, "error", pageErr)
			unreadable++
			if unreadable == pages {
				return pageErr
			}
		}
		if pageErr == nil || body != "" {
			if err := w.storePage(ctx, f, page, source, body); err != nil {
				return err
			}
		}
		if page%5 == 0 && page < pages {
			w.progress(f.progressID, fmt.Sprintf("📖 Reading %s\n%s · page %d of %d", f.name, progressBar(page, pages), page, pages))
		}
	}
	message := fmt.Sprintf("✅ %s is searchable: %d pages.", f.name, pages)
	if unreadable > 0 {
		message += fmt.Sprintf(" %d could not be read.", unreadable)
	}
	return w.complete(ctx, f, pages, message)
}

func (w *Worker) readPDFPage(ctx context.Context, f *indexedFile, page int, hasImages bool) (string, string, error) {
	number := strconv.Itoa(page)
	text, textErr := runCommand(ctx, "pdftotext", "-f", number, "-l", number, "-layout", "-nopgbrk", f.path, "-")
	body := strings.TrimSpace(string(text))
	unusable := garbled(body)
	if unusable || utf8.RuneCountInString(body) < w.cfg.OCRMinTextChars {
		result, err := w.ocrPDFPage(ctx, f, number)
		if err != nil {
			return body, "text", errors.Join(textErr, err)
		}
		if unusable {
			body = ""
		}
		return strings.TrimSpace(body + "\n" + result.Text), "ocr", nil
	}
	if !hasImages {
		return body, "text", nil
	}
	embedded, err := w.ocrEmbeddedImages(ctx, f, number)
	if err != nil {
		w.log.Warn("embedded image OCR failed", "file_id", f.id, "page", page, "error", err)
	}
	if embedded == "" {
		return body, "text", nil
	}
	return body + "\n" + embedded, "ocr+text", nil
}

func (w *Worker) ocrPDFPage(ctx context.Context, f *indexedFile, number string) (ocrResult, error) {
	prefix := filepath.Join(f.dir, "page")
	image := prefix + ".png"
	defer os.Remove(image)
	side := strconv.Itoa(min(w.cfg.OCRDPI*12, maxRenderSide))
	if _, err := runCommand(ctx, "pdftoppm", "-f", number, "-l", number, "-singlefile", "-scale-to", side, "-png", "-gray", f.path, prefix); err != nil {
		return ocrResult{}, err
	}
	return w.engine.recognize(ctx, image)
}

func (w *Worker) ocrEmbeddedImages(ctx context.Context, f *indexedFile, number string) (string, error) {
	dir, err := os.MkdirTemp(f.dir, "images-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	if _, err := runCommand(ctx, "pdfimages", "-f", number, "-l", number, "-png", f.path, filepath.Join(dir, "img")); err != nil {
		return "", err
	}
	images, err := filepath.Glob(filepath.Join(dir, "*.png"))
	if err != nil {
		return "", err
	}
	var texts []string
	var failures []error
	for _, image := range images[:min(len(images), maxEmbeddedCount)] {
		result, err := w.engine.recognize(ctx, image)
		if err != nil {
			failures = append(failures, err)
		} else if result.Text != "" {
			texts = append(texts, result.Text)
		}
	}
	return strings.Join(texts, "\n"), errors.Join(failures...)
}

func progressBar(done, total int) string {
	if total <= 0 {
		return ""
	}
	pct := done * 100 / total
	filled := pct * 10 / 100
	return fmt.Sprintf("%s%s %d%%", strings.Repeat("▓", filled), strings.Repeat("░", 10-filled), pct)
}

func (w *Worker) indexImage(ctx context.Context, f *indexedFile) error {
	result, err := w.engine.recognize(ctx, f.path)
	if err != nil {
		return err
	}
	if err := w.storePage(ctx, f, 1, "ocr", strings.TrimSpace(f.caption+"\n"+result.Text)); err != nil {
		return err
	}
	message := fmt.Sprintf("✅ Saved %s, but I found no readable text in it. For small text, send it as a File, because Telegram compresses photos.", f.name)
	if result.Text != "" {
		message = fmt.Sprintf("✅ %s is searchable. I read %d words:\n\n%s", f.name, result.Words, preview(result.Text))
		if result.Confidence < 60 {
			message += "\n\n⚠️ Some of this may be wrong. A sharper picture sent as a File will read better."
		}
	}
	return w.complete(ctx, f, 1, message)
}

func preview(text string) string {
	runes := []rune(strings.Join(strings.Fields(text), " "))
	if len(runes) <= 220 {
		return string(runes)
	}
	return string(runes[:219]) + "…"
}

func (w *Worker) clearPages(ctx context.Context, id int64) error {
	tx, err := w.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM file_pages WHERE file_id=?`, id); err != nil {
		return err
	}
	if err := search.DeleteFilePages(ctx, tx, id); err != nil {
		return err
	}
	return tx.Commit()
}

func (w *Worker) storePages(ctx context.Context, f *indexedFile, pages []string) error {
	if err := w.clearPages(ctx, f.id); err != nil {
		return err
	}
	for i, body := range pages {
		if err := w.storePage(ctx, f, i+1, "text", body); err != nil {
			return err
		}
	}
	return nil
}

func (w *Worker) indexText(ctx context.Context, f *indexedFile) error {
	extension := strings.ToLower(filepath.Ext(f.name))
	text, err := readTextFile(f.path, extension == ".html" || extension == ".htm" || f.mime == "text/html")
	if err != nil {
		return err
	}
	pages := splitPages(f.caption + "\n" + text)
	if err := w.storePages(ctx, f, pages); err != nil {
		return err
	}
	return w.complete(ctx, f, len(pages), fmt.Sprintf("✅ %s is searchable.", f.name))
}

func (w *Worker) indexOffice(ctx context.Context, f *indexedFile) error {
	document, err := openOffice(f.path)
	if err != nil {
		return err
	}
	defer document.archive.Close()
	pages := document.pages
	if f.caption != "" {
		pages = append([]string{f.caption}, pages...)
	}
	if err := w.storePages(ctx, f, pages); err != nil {
		return err
	}
	count, pictures := len(pages), 0
	for i, media := range document.media {
		text, err := w.ocrMedia(ctx, func() (string, error) { return extractMedia(media, f.dir, i) })
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			w.log.Warn("document image OCR failed", "file_id", f.id, "entry", media.Name, "error", err)
			continue
		}
		if text == "" {
			continue
		}
		count++
		pictures++
		if err := w.storePage(ctx, f, count, "ocr", text); err != nil {
			return err
		}
	}
	message := fmt.Sprintf("✅ %s is searchable: %d sections", f.name, count)
	if pictures > 0 {
		message += fmt.Sprintf(", including text from %d pictures", pictures)
	}
	return w.complete(ctx, f, count, message+".")
}

func (w *Worker) ocrMedia(ctx context.Context, extract func() (string, error)) (string, error) {
	image, err := extract()
	defer os.Remove(image)
	if err != nil {
		return "", err
	}
	result, err := w.engine.recognize(ctx, image)
	return result.Text, err
}

func (w *Worker) storePage(ctx context.Context, f *indexedFile, page int, source, body string) error {
	tx, err := w.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM files WHERE id=?`, f.id).Scan(&exists); err != nil {
		return err
	}
	if exists == 0 {
		return errFileGone
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO file_pages(file_id,page,source,body) VALUES(?,?,?,?) ON CONFLICT(file_id,page) DO UPDATE SET source=excluded.source,body=excluded.body`, f.id, page, source, body); err != nil {
		return err
	}
	if err := search.IndexFilePage(ctx, tx, f.id, page, f.name, f.tags, body); err != nil {
		return err
	}
	return tx.Commit()
}

func (w *Worker) findImagePages(ctx context.Context, pdf string) (map[int]bool, error) {
	out, err := runCommand(ctx, "pdfimages", "-list", pdf)
	if err != nil {
		return nil, err
	}
	found := map[int]bool{}
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 5 {
			continue
		}
		page, e1 := strconv.Atoi(fields[0])
		width, e2 := strconv.Atoi(fields[3])
		height, e3 := strconv.Atoi(fields[4])
		if e1 == nil && e2 == nil && e3 == nil && width >= 300 && height >= 100 && int64(width)*int64(height) >= 90000 {
			found[page] = true
		}
	}
	return found, nil
}

func (w *Worker) progress(messageID int64, text string) {
	if messageID == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := w.api.EditMessageText(ctx, w.chatID, messageID, text); err != nil {
		w.log.Debug("progress message edit failed", "error", err)
	}
}
