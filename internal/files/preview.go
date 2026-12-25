package files

import (
	"archive/zip"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	previewTimeout   = time.Minute
	previewPhotoSize = 5 << 20
)

func (s *Service) PreviewImage(ctx context.Context, id int64, tempDir string) (string, func(), error) {
	return s.PreviewPage(ctx, id, 1, tempDir)
}

func (s *Service) PreviewPage(ctx context.Context, id int64, page int, tempDir string) (string, func(), error) {
	var key, name, mimeType string
	if err := s.db.QueryRowContext(ctx, `SELECT r2_key,name,COALESCE(mime,'') FROM files WHERE id=?`, id).Scan(&key, &name, &mimeType); err != nil {
		return "", nil, err
	}
	if err := os.MkdirAll(tempDir, 0700); err != nil {
		return "", nil, err
	}
	dir, err := os.MkdirTemp(tempDir, "preview-*")
	if err != nil {
		return "", nil, err
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	path, err := s.renderPreview(ctx, dir, key, name, mimeType, max(page, 1))
	if err != nil {
		cleanup()
		return "", nil, err
	}
	return path, cleanup, nil
}

func (s *Service) renderPreview(ctx context.Context, dir, key, name, mimeType string, page int) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, previewTimeout)
	defer cancel()
	ext := strings.ToLower(filepath.Ext(name))
	isImage := strings.HasPrefix(mimeType, "image/")
	isPDF := mimeType == "application/pdf" || ext == ".pdf"
	isOffice := ext == ".docx" || ext == ".pptx" || strings.Contains(mimeType, "word")
	if !isImage && !isPDF && !isOffice {
		return "", fmt.Errorf("no preview available for this file type")
	}
	source := filepath.Join(dir, "source")
	if err := s.storage.DownloadDecrypted(ctx, key, source); err != nil {
		return "", err
	}
	switch {
	case isPDF:
		number := strconv.Itoa(page)
		prefix := filepath.Join(dir, "page")
		cmd := exec.CommandContext(ctx, "pdftoppm", "-f", number, "-l", number, "-singlefile", "-scale-to", "1600", "-png", source, prefix)
		if output, err := cmd.CombinedOutput(); err != nil {
			return "", fmt.Errorf("pdftoppm: %w (%s)", err, strings.TrimSpace(string(output)))
		}
		return prefix + ".png", nil
	case isOffice:
		return extractFirstImage(source, dir)
	}
	return shrinkPhoto(ctx, source, dir), nil
}

func shrinkPhoto(ctx context.Context, source, dir string) string {
	info, err := os.Stat(source)
	if err != nil || info.Size() <= previewPhotoSize {
		return source
	}
	small := filepath.Join(dir, "preview.jpg")
	if err := exec.CommandContext(ctx, "convert", "-limit", "memory", "128MiB", "-limit", "map", "256MiB", "-define", "jpeg:size=3200x3200", source+"[0]", "-auto-orient", "-resize", "1600x1600>", small).Run(); err != nil {
		return source
	}
	return small
}

func extractFirstImage(path, dir string) (string, error) {
	archive, err := zip.OpenReader(path)
	if err != nil {
		return "", err
	}
	defer archive.Close()
	for _, entry := range archive.File {
		ext := strings.ToLower(filepath.Ext(entry.Name))
		if !strings.Contains(entry.Name, "/media/") || ext != ".png" && ext != ".jpg" && ext != ".jpeg" {
			continue
		}
		reader, err := entry.Open()
		if err != nil {
			return "", err
		}
		defer reader.Close()
		out := filepath.Join(dir, "embedded"+ext)
		writer, err := os.Create(out)
		if err != nil {
			return "", err
		}
		_, copyErr := io.Copy(writer, io.LimitReader(reader, 50<<20))
		if closeErr := writer.Close(); copyErr == nil {
			copyErr = closeErr
		}
		return out, copyErr
	}
	return "", fmt.Errorf("document has no embedded image to preview")
}
