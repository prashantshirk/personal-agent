package monitor

import (
	"context"
	"log/slog"
	"time"

	"secondbrain/internal/db"
	"secondbrain/internal/ntfy"
)

const backupMaxAge = 26 * time.Hour

func Run(ctx context.Context, path string, database *db.DB, client *ntfy.Client, backups bool, notify func(context.Context, string) error, logger *slog.Logger) {
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()
	started := time.Now()
	lastFailed := -1
	diskWarned := false
	var backupWarned time.Time
	alert := func(title, text string) error {
		if client != nil {
			if err := client.Publish(ctx, title, text, "default"); err != nil {
				logger.Warn("ntfy alert failed", "error", err)
			}
		}
		return notify(ctx, "⚠️ "+text)
	}
	check := func() {
		var failed int
		if err := database.QueryRowContext(ctx, `SELECT count(*) FROM jobs WHERE status='failed'`).Scan(&failed); err == nil {
			if lastFailed >= 0 && failed > lastFailed && client != nil {
				if err := client.Publish(ctx, "Second Brain job failure", "One or more files could not be indexed.", "default"); err != nil {
					logger.Warn("failed-job alert failed", "error", err)
				}
			}
			lastFailed = failed
		}
		if percent, err := DiskPercent(path); err == nil {
			over := percent >= 80
			if over && !diskWarned {
				if err := alert("Second Brain disk warning", "Disk usage on the server is above 80%."); err != nil {
					logger.Warn("disk alert failed", "error", err)
					over = false
				}
			}
			diskWarned = over
		}
		if backups && time.Since(backupWarned) > 24*time.Hour && BackupOverdue(ctx, database, started, time.Now()) {
			if err := alert("Second Brain backup overdue", "There has been no successful backup for over 26 hours. Send /backup to run one now."); err != nil {
				logger.Warn("backup alert failed", "error", err)
			} else {
				backupWarned = time.Now()
			}
		}
	}
	for {
		check()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func BackupOverdue(ctx context.Context, database *db.DB, started, now time.Time) bool {
	var last string
	if err := database.QueryRowContext(ctx, `SELECT COALESCE(max(created_at),'') FROM backups`).Scan(&last); err != nil {
		return false
	}
	reference := started
	if t, err := time.Parse(time.RFC3339Nano, last); err == nil {
		reference = t
	}
	return now.Sub(reference) > backupMaxAge
}
