package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

func (m *telegramModerator) reviewReceipt(ctx context.Context, db *sql.DB, q *telegramCallback, id, decision string) (string, error) {
	changed, err := decideReview(ctx, db, id, decision)
	if err != nil {
		return "", err
	}
	if !changed {
		// An opposite button on a duplicate delivery cannot reverse a decision.
		// Read by revision, never by toy ID: a replacement is a different review.
		err = db.QueryRowContext(ctx, `SELECT moderation_status FROM toys WHERE review_id=?`, id).Scan(&decision)
		if errors.Is(err, sql.ErrNoRows) {
			decision = ""
		} else if err != nil {
			return "", err
		}
	}
	label := "No longer current"
	switch decision {
	case "approved":
		label = "Approved"
	case "hidden":
		label = "Hidden"
	}
	return label + ".", m.editReviewReceipt(ctx, &q.Message, q.Data, label)
}

func (m *telegramModerator) editReviewReceipt(ctx context.Context, msg *telegramMessage, data, label string) error {
	// An inaccessible message has no document; a catalog menu is text. Neither
	// is an attachment we should edit or delete, even with valid callback data.
	if msg.ID <= 0 || !msg.From.IsBot || msg.Document == nil {
		return nil
	}
	matched := false
	for _, row := range msg.ReplyMarkup.Rows {
		for _, button := range row {
			if button.Data == data {
				matched = true
			}
		}
	}
	if !matched && (len(msg.ReplyMarkup.Rows) > 0 || msg.Document.Filename != "toy.json") {
		return nil // Not this review's keyboard or an already-cleared notification.
	}
	// The bot quoted the title and sent the original caption as plain text.
	// Keep the snapshot (even on withdrawal); replace rather than stack receipts.
	metadata, _, _ := strings.Cut(msg.Caption, "\nStatus: ")
	params := url.Values{"chat_id": {strconv.FormatInt(m.chatID, 10)}, "message_id": {strconv.FormatInt(msg.ID, 10)},
		"caption": {metadata + "\nStatus: " + label}, "reply_markup": {`{"inline_keyboard":[]}`}}
	for _, method := range [...]string{"editMessageCaption", "editMessageReplyMarkup", "deleteMessage"} {
		switch method {
		case "editMessageReplyMarkup":
			params.Del("caption")
		case "deleteMessage":
			if !matched { // No evidence of a remaining review button; do not destroy the attachment.
				return nil
			}
			params.Del("reply_markup")
		}
		_, err := telegramCall[json.RawMessage](ctx, m, method, telegramForm, strings.NewReader(params.Encode()))
		var apiErr *telegramError
		if err == nil || (errors.As(err, &apiErr) && apiErr.unchangedOrGone) {
			return nil
		}
		if apiErr == nil || apiErr.code < 400 || apiErr.code >= 500 || apiErr.code == http.StatusRequestTimeout ||
			apiErr.code == http.StatusConflict || apiErr.code == http.StatusTooManyRequests {
			return err // Leave the update queued; the poller's backoff honors retry_after.
		}
		if method == "deleteMessage" {
			log.Printf("telegram review notification cleanup rejected (code %d)", apiErr.code)
		}
	}
	return nil // A permanently uneditable/undeletable message must not block moderation.
}
