package router

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"secondbrain/internal/telegram"
)

type queued struct {
	inboxID int64
	update  telegram.Update
}

var laneTimeouts = map[string]time.Duration{
	"text":     6 * time.Minute,
	"callback": time.Minute,
	"upload":   30 * time.Minute,
	"send":     20 * time.Minute,
}

func laneFor(u telegram.Update) string {
	if u.CallbackQuery != nil {
		if strings.HasPrefix(u.CallbackQuery.Data, "file:send:") || strings.HasPrefix(u.CallbackQuery.Data, "file:preview:") {
			return "send"
		}
		if strings.HasPrefix(u.CallbackQuery.Data, "link:save") {
			return "text"
		}
		return "callback"
	}
	if m := u.Message; m != nil && (m.Document != nil || len(m.Photo) > 0 || m.Video != nil) {
		return "upload"
	}
	return "text"
}

func updateKind(u telegram.Update) string {
	m := u.Message
	switch {
	case u.CallbackQuery != nil:
		return "callback"
	case m == nil:
		return "message"
	case m.Voice != nil:
		return "voice"
	case m.Document != nil:
		return "file"
	case len(m.Photo) > 0:
		return "photo"
	case m.Video != nil:
		return "video"
	case m.Text != "":
		return "text"
	}
	return "message"
}

func (r *Router) allowed(u telegram.Update) bool {
	switch {
	case u.CallbackQuery != nil:
		return AllowedUser(u.CallbackQuery.From.ID, r.cfg.AllowedUserID)
	case u.Message != nil && u.Message.From != nil:
		return AllowedUser(u.Message.From.ID, r.cfg.AllowedUserID)
	case u.EditedMessage != nil && u.EditedMessage.From != nil:
		return AllowedUser(u.EditedMessage.From.ID, r.cfg.AllowedUserID)
	}
	return false
}

func (r *Router) Start(ctx context.Context) {
	r.base, r.stop = context.WithCancel(context.WithoutCancel(ctx))
	r.lanes = make(map[string]chan queued, len(laneTimeouts))
	for name, timeout := range laneTimeouts {
		lane := make(chan queued, 256)
		r.lanes[name] = lane
		r.workers.Add(1)
		go func() {
			defer r.workers.Done()
			for {
				if ctx.Err() != nil {
					return
				}
				select {
				case <-ctx.Done():
					return
				case item := <-lane:
					r.process(item, timeout)
				}
			}
		}()
	}
	r.recoverInbox(ctx)
	go r.pruneDaily(ctx)
}

func (r *Router) Shutdown(grace time.Duration) {
	done := make(chan struct{})
	go func() {
		r.workers.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(grace):
	}
	r.stop()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
	}
}

func (r *Router) Enqueue(ctx context.Context, u telegram.Update) error {
	if !r.allowed(u) {
		r.log.Info("ignored update", "update_id", u.UpdateID)
		return nil
	}
	encoded, err := json.Marshal(u)
	if err != nil {
		return err
	}
	id, fresh, err := r.db.LogUpdate(ctx, u.UpdateID, updateKind(u), string(encoded))
	if err != nil || !fresh {
		return err
	}
	return r.push(ctx, queued{inboxID: id, update: u})
}

func (r *Router) push(ctx context.Context, item queued) error {
	select {
	case r.lanes[laneFor(item.update)] <- item:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *Router) process(item queued, timeout time.Duration) {
	ctx, cancel := context.WithTimeout(r.base, timeout)
	defer cancel()
	if err := r.db.StartInbox(ctx, item.inboxID); err != nil {
		r.log.Error("inbox start failed", "update_id", item.update.UpdateID, "error", err)
	}
	err := r.safely(func() error { return r.handleUpdate(ctx, item.inboxID, item.update) })
	r.db.MarkInbox(r.base, item.inboxID, err)
	if err == nil {
		return
	}
	r.log.Error("update processing failed", "update_id", item.update.UpdateID, "error", err)
	if item.update.CallbackQuery != nil {
		_ = r.api.AnswerCallback(r.base, item.update.CallbackQuery.ID, "Something went wrong. Please try again.")
		return
	}
	if !errors.Is(err, errReported) {
		_ = r.api.SendMessage(r.base, r.cfg.AllowedUserID, "⚠️ Something went wrong with that message. Please try again.")
	}
}

var errReported = errors.New("already reported to user")

func (r *Router) safely(run func() error) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("panic: %v", recovered)
		}
	}()
	return run()
}

func (r *Router) recoverInbox(ctx context.Context) {
	rows, err := r.db.UnfinishedInbox(ctx)
	if err != nil {
		r.log.Error("read unfinished inbox failed", "error", err)
		return
	}
	interrupted := 0
	for _, row := range rows {
		var u telegram.Update
		if err := json.Unmarshal([]byte(row.Raw), &u); err != nil {
			r.db.MarkInbox(ctx, row.ID, err)
			continue
		}
		if row.Started {
			r.db.MarkInbox(ctx, row.ID, errors.New("interrupted by restart"))
			if u.Message != nil {
				interrupted++
			}
			continue
		}
		if err := r.push(ctx, queued{inboxID: row.ID, update: u}); err != nil {
			return
		}
	}
	if interrupted > 0 {
		_ = r.api.SendMessage(ctx, r.cfg.AllowedUserID, fmt.Sprintf("🔄 I restarted while handling %d message(s). Please check whether your last request went through before sending it again.", interrupted))
	}
}

func (r *Router) pruneDaily(ctx context.Context) {
	ticker := time.NewTicker(24 * time.Hour)
	defer ticker.Stop()
	for {
		if err := r.db.Prune(ctx, time.Now()); err != nil && ctx.Err() == nil {
			r.log.Warn("history cleanup failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (r *Router) handleUpdate(ctx context.Context, id int64, u telegram.Update) error {
	if u.CallbackQuery != nil {
		return r.handleCallback(ctx, *u.CallbackQuery)
	}
	if u.EditedMessage != nil {
		return r.api.SendMessage(ctx, u.EditedMessage.Chat.ID, "✏️ I don't apply edits to messages I've already handled. Please send the corrected version as a new message.")
	}
	m := u.Message
	switch {
	case m == nil:
		return nil
	case m.Voice != nil:
		return r.handleVoice(ctx, m, id)
	case m.Document != nil || len(m.Photo) > 0 || m.Video != nil:
		return r.handleFile(ctx, m)
	case m.Text == "":
		return r.api.SendMessage(ctx, m.Chat.ID, "I can't handle this kind of message yet. Send audio as a voice note, and anything else as a file.")
	}
	if transcriptID, origin, ok := r.editingTranscript(ctx, m.Chat.ID); ok {
		if err := r.undoEffects(ctx, origin); err != nil {
			return err
		}
		if _, err := r.db.ExecContext(ctx, `UPDATE pending_transcripts SET text=?,status='corrected' WHERE id=?`, m.Text, transcriptID); err != nil {
			return err
		}
		return r.handleTextFromInbox(ctx, m, m.Text, origin)
	}
	return r.handleTextFromInbox(ctx, m, m.Text, 0)
}
