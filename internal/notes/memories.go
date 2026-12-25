package notes

import (
	"context"
	"fmt"
	"math/rand/v2"
	"time"
)

type Memory struct {
	ID      int64
	Body    string
	Created time.Time
}

func parseCreated(value string) (time.Time, error) {
	for _, layout := range []string{"2006-01-02 15:04:05", time.RFC3339Nano} {
		if t, err := time.Parse(layout, value); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("unsupported note timestamp %q", value)
}

func (s *Service) Memories(ctx context.Context, now time.Time, loc *time.Location) ([]Memory, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,created_at FROM notes ORDER BY id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	local := now.In(loc)
	var picked, older []int64
	for rows.Next() {
		var id int64
		var value string
		if err := rows.Scan(&id, &value); err != nil {
			return nil, err
		}
		created, err := parseCreated(value)
		if err != nil {
			continue
		}
		created = created.In(loc)
		sameDay := created.Day() == local.Day() && created.Before(local) && (created.Month() != local.Month() || created.Year() != local.Year())
		if sameDay && len(picked) < 3 {
			picked = append(picked, id)
		} else if created.Before(local.AddDate(0, 0, -30)) {
			older = append(older, id)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	if len(older) > 0 {
		picked = append(picked, older[rand.IntN(len(older))])
	}
	var memories []Memory
	for _, id := range picked {
		memory, err := s.Get(ctx, id)
		if err != nil {
			return nil, err
		}
		memories = append(memories, memory)
	}
	return memories, nil
}

func (s *Service) Get(ctx context.Context, id int64) (Memory, error) {
	memory := Memory{ID: id}
	var value string
	if err := s.db.QueryRowContext(ctx, `SELECT body,created_at FROM notes WHERE id=?`, id).Scan(&memory.Body, &value); err != nil {
		return Memory{}, err
	}
	var err error
	memory.Created, err = parseCreated(value)
	return memory, err
}
