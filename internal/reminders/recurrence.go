package reminders

import (
	"fmt"
	"time"

	"github.com/robfig/cron/v3"
)

func NextOccurrence(prev time.Time, rule string, loc *time.Location) (time.Time, error) {
	return nextAnchored(prev, rule, prev.In(loc).Day(), loc)
}

func NextAfter(occurrence time.Time, rule string, anchorDay int, after time.Time, loc *time.Location) (time.Time, error) {
	if anchorDay == 0 {
		anchorDay = occurrence.In(loc).Day()
	}
	if rule != "daily" && rule != "weekly" && rule != "monthly" && after.After(occurrence) {
		return nextAnchored(after, rule, anchorDay, loc)
	}
	next, err := nextAnchored(occurrence, rule, anchorDay, loc)
	for err == nil && !next.After(after) {
		next, err = nextAnchored(next, rule, anchorDay, loc)
	}
	return next, err
}

func FirstOccurrence(due time.Time, rule string, loc *time.Location) (time.Time, error) {
	switch rule {
	case "", "daily", "weekly", "monthly":
		return due, nil
	}
	return nextAnchored(due.Add(-time.Minute), rule, 1, loc)
}

func nextAnchored(prev time.Time, rule string, anchorDay int, loc *time.Location) (time.Time, error) {
	local := prev.In(loc)
	switch rule {
	case "daily":
		return local.AddDate(0, 0, 1), nil
	case "weekly":
		return local.AddDate(0, 0, 7), nil
	case "monthly":
		return addMonthOn(local, anchorDay), nil
	}
	schedule, err := parseCron(rule)
	if err != nil {
		return time.Time{}, err
	}
	next := schedule.Next(local)
	if next.IsZero() {
		return time.Time{}, fmt.Errorf("recurrence rule %q never occurs", rule)
	}
	return next, nil
}

func parseCron(rule string) (cron.Schedule, error) {
	schedule, err := cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow).Parse(rule)
	if err != nil {
		return nil, fmt.Errorf("invalid recurrence rule: %w", err)
	}
	return schedule, nil
}

func ValidateRepeat(rule string) error {
	if rule == "" {
		return nil
	}
	_, err := nextAnchored(time.Now(), rule, 1, time.UTC)
	return err
}

func addMonthClamped(t time.Time) time.Time { return addMonthOn(t, t.Day()) }

func addMonthOn(t time.Time, day int) time.Time {
	last := time.Date(t.Year(), t.Month()+2, 0, 0, 0, 0, 0, t.Location())
	return time.Date(last.Year(), last.Month(), min(day, last.Day()), t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), t.Location())
}
