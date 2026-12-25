package telegram

import (
	"context"
	"html"
	"regexp"
	"strings"
)

var htmlTag = regexp.MustCompile(`</?[a-z][^>]*>`)

func EscapeHTML(text string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(text)
}

func PlainText(body string) string {
	return html.UnescapeString(htmlTag.ReplaceAllString(body, ""))
}

func (c *Client) SendHTML(ctx context.Context, chatID int64, body string, keyboard *InlineKeyboardMarkup) (int64, error) {
	var message struct {
		MessageID int64 `json:"message_id"`
	}
	err := c.callHTML(ctx, "sendMessage", map[string]any{"chat_id": chatID}, body, keyboard, &message)
	return message.MessageID, err
}

func (c *Client) EditHTML(ctx context.Context, chatID, messageID int64, body string, keyboard *InlineKeyboardMarkup) error {
	return c.callHTML(ctx, "editMessageText", map[string]any{"chat_id": chatID, "message_id": messageID}, body, keyboard, nil)
}

func (c *Client) callHTML(ctx context.Context, method string, params map[string]any, body string, keyboard *InlineKeyboardMarkup, result any) error {
	params["text"] = body
	params["parse_mode"] = "HTML"
	params["link_preview_options"] = map[string]any{"is_disabled": true}
	if keyboard != nil {
		params["reply_markup"] = keyboard
	}
	err := c.call(ctx, method, params, result)
	if err != nil && strings.Contains(err.Error(), "can't parse entities") {
		params["text"] = PlainText(body)
		delete(params, "parse_mode")
		return c.call(ctx, method, params, result)
	}
	return err
}

func (c *Client) SendReplyKeyboard(ctx context.Context, chatID int64, text string, rows [][]string) error {
	keyboard := make([][]map[string]string, 0, len(rows))
	for _, row := range rows {
		buttons := make([]map[string]string, 0, len(row))
		for _, label := range row {
			buttons = append(buttons, map[string]string{"text": label})
		}
		keyboard = append(keyboard, buttons)
	}
	return c.call(ctx, "sendMessage", map[string]any{"chat_id": chatID, "text": text, "reply_markup": map[string]any{"keyboard": keyboard, "resize_keyboard": true, "is_persistent": true}}, nil)
}
