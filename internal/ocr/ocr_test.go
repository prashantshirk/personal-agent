package ocr

import (
	"archive/zip"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"secondbrain/internal/config"
	"secondbrain/internal/db"
	"secondbrain/internal/files"
	"secondbrain/internal/search"
)

const tsvHead = "level\tpage_num\tblock_num\tpar_num\tline_num\tword_num\tleft\ttop\twidth\theight\tconf\ttext\n"

func tsvLine(line, word, conf, text string) string {
	return strings.Join([]string{"5", "1", "1", "1", line, word, "0", "0", "1", "1", conf, text}, "\t") + "\n"
}

func TestParseTSVKeepsLinesAndScoresConfidence(t *testing.T) {
	clean := parseTSV(tsvHead + tsvLine("1", "1", "95", "Total") + tsvLine("1", "2", "93", "amount") + tsvLine("2", "1", "96", "450") + tsvLine("2", "2", "5", "~|"))
	if clean.Text != "Total amount\n450" || !clean.good() {
		t.Fatalf("unexpected result: %+v", clean)
	}
	garbage := parseTSV(tsvHead + strings.Repeat(tsvLine("1", "1", "30", "xqzj"), 6))
	if garbage.trusted().Text != "" {
		t.Fatalf("junk must not be indexed: %+v", garbage)
	}
	if garbage.good() || garbage.score >= clean.score {
		t.Fatalf("long garbage must not beat clean text: %+v vs %+v", garbage, clean)
	}
}

func TestRecognizeFallsBackWhenRawPassFails(t *testing.T) {
	e := &engine{tempDir: t.TempDir(), langs: "eng+hin+xyz", run: func(_ context.Context, name string, args ...string) ([]byte, error) {
		switch {
		case name == "tesseract" && args[0] == "--list-langs":
			return []byte("List of available languages (2):\neng\nhin\n"), nil
		case name == "identify":
			return []byte("800 600\n"), nil
		case name == "tesseract" && args[0] == "raw":
			return nil, errors.New("unsupported format")
		case name == "tesseract":
			return []byte(tsvHead + tsvLine("1", "1", "95", "hello") + tsvLine("1", "2", "95", "from") + tsvLine("1", "3", "95", "image")), nil
		}
		return []byte("0.9"), nil
	}}
	result, err := e.recognize(context.Background(), "raw")
	if err != nil || result.Text != "hello from image" {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if _, all := e.languages(context.Background()); all != "eng+hin" {
		t.Fatalf("languages=%q", all)
	}
}

func TestGarbledTextLayer(t *testing.T) {
	if !garbled("\ufffd\ufffd\ufffd %%% ## a") || garbled("Invoice no. 45, total ₹450") || garbled("आधार कार्ड") {
		t.Fatal("text layer classification is wrong")
	}
}

func writeZip(t *testing.T, name string, parts map[string]string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	out, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	archive := zip.NewWriter(out)
	for part, content := range parts {
		writer, err := archive.Create(part)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(writer, content); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(archive.Close(), out.Close()); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestOfficeAndTextExtraction(t *testing.T) {
	sheet := writeZip(t, "a.xlsx", map[string]string{
		"xl/sharedStrings.xml":     `<sst><si><t>Rent</t></si><si><r><t>Elec</t></r><r><t>tricity</t></r></si></sst>`,
		"xl/worksheets/sheet1.xml": `<worksheet><sheetData><row><c t="s"><v>0</v></c><c><v>12000</v></c></row><row><c t="s"><v>1</v></c><c t="inlineStr"><is><t>paid</t></is></c></row></sheetData></worksheet>`,
	})
	slides := writeZip(t, "a.pptx", map[string]string{
		"ppt/slides/slide10.xml": `<s><p><t>ten</t></p></s>`, "ppt/slides/slide2.xml": `<s><p><t>two</t></p></s>`,
	})
	for path, want := range map[string]string{sheet: "Rent\t12000\t\nElectricity\tpaid", slides: "two|ten"} {
		document, err := openOffice(path)
		if err != nil {
			t.Fatal(err)
		}
		document.archive.Close()
		if got := strings.Join(document.pages, "|"); got != want {
			t.Fatalf("got %q want %q", got, want)
		}
	}
	page := filepath.Join(t.TempDir(), "a.html")
	if err := os.WriteFile(page, []byte("<style>x{}</style><p>Tom &amp; Jerry</p>"), 0600); err != nil {
		t.Fatal(err)
	}
	if text, err := readTextFile(page, true); err != nil || strings.TrimSpace(text) != "Tom & Jerry" {
		t.Fatalf("html=%q err=%v", text, err)
	}
	if got := decodeText([]byte{0xFF, 0xFE, 'h', 0, 'i', 0}); got != "hi" {
		t.Fatalf("utf16=%q", got)
	}
	if pages := splitPages(strings.Repeat("word ", 2000)); len(pages) != 3 {
		t.Fatalf("pages=%d", len(pages))
	}
}

type diskStore struct {
	dir  string
	fail bool
}

func (s *diskStore) path(key string) string {
	return filepath.Join(s.dir, strings.ReplaceAll(key, "/", "_"))
}
func (s *diskStore) UploadEncrypted(_ context.Context, key, source, _ string) error {
	data, err := os.ReadFile(source)
	if err != nil {
		return err
	}
	return os.WriteFile(s.path(key), data, 0600)
}
func (s *diskStore) DownloadDecrypted(_ context.Context, key, dest string) error {
	if s.fail {
		return errors.New("storage offline")
	}
	data, err := os.ReadFile(s.path(key))
	if err != nil {
		return err
	}
	return os.WriteFile(dest, data, 0600)
}
func (s *diskStore) Delete(_ context.Context, key string) error { return os.Remove(s.path(key)) }

func TestWorkerRetriesThenIndexesAndReindexesOnce(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	store := &diskStore{dir: t.TempDir(), fail: true}
	service := files.New(database, store)
	source := filepath.Join(t.TempDir(), "notes.md")
	if err := os.WriteFile(source, []byte("# Landlord\nsecurity deposit is 40000"), 0600); err != nil {
		t.Fatal(err)
	}
	saved, err := service.Save(ctx, source, "notes.md", "", "")
	if err != nil {
		t.Fatal(err)
	}
	w := NewWorker(config.Config{TempDir: t.TempDir(), OCRLangs: "eng"}, database, store, nil, 1, slog.New(slog.NewTextHandler(io.Discard, nil)))
	state := func() (job, file string) {
		if err := database.QueryRow(`SELECT j.status,f.index_status FROM jobs j, files f WHERE j.type='index_file' AND f.id=?`, saved.ID).Scan(&job, &file); err != nil {
			t.Fatal(err)
		}
		return
	}
	ready := func() {
		if _, err := database.Exec(`UPDATE jobs SET next_attempt_at=NULL`); err != nil {
			t.Fatal(err)
		}
	}
	w.runOne(ctx)
	w.runOne(ctx)
	if job, _ := state(); job != "pending" {
		t.Fatalf("first failure must wait for a retry, got %s", job)
	}
	ready()
	w.runOne(ctx)
	ready()
	w.runOne(ctx)
	if job, file := state(); job != "failed" || file != "failed" {
		t.Fatalf("third failure must be final, got %s/%s", job, file)
	}
	store.fail = false
	if err := w.reindexOnce(ctx); err != nil {
		t.Fatal(err)
	}
	w.runOne(ctx)
	if job, file := state(); job != "done" || file != "done" {
		t.Fatalf("reindex must recover the file, got %s/%s", job, file)
	}
	results, _, err := search.Query(ctx, database.DB, "security deposit", 10, 0)
	if err != nil || len(results) != 1 || results[0].RefID != saved.ID {
		t.Fatalf("results=%+v err=%v", results, err)
	}
	if err := w.reindexOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if job, _ := state(); job != "done" {
		t.Fatal("reindex must run only once")
	}
}

func TestStorePageIgnoresDeletedFile(t *testing.T) {
	database, err := db.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	w := &Worker{db: database}
	if err := w.storePage(context.Background(), &indexedFile{id: 9}, 1, "text", "x"); !errors.Is(err, errFileGone) {
		t.Fatalf("err=%v", err)
	}
}

func TestSampleRecognition(t *testing.T) {
	dir := os.Getenv("OCR_SAMPLE_DIR")
	if dir == "" {
		t.Skip("set OCR_SAMPLE_DIR to measure real images")
	}
	samples, _ := filepath.Glob(filepath.Join(dir, "sample-*"))
	e := &engine{tempDir: t.TempDir(), langs: "eng+hin+mar", run: runCommand}
	for _, sample := range samples {
		started := time.Now()
		result, err := e.recognize(context.Background(), sample)
		t.Logf("SAMPLE\t%s\t%.1fs\t%.0f\t%v\t%s", filepath.Base(sample), time.Since(started).Seconds(), result.Confidence, err, strings.Join(strings.Fields(result.Text), " "))
	}
}
