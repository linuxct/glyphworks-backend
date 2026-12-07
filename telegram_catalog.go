package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

type catalogButton struct {
	Text string `json:"text"`
	Data string `json:"callback_data"`
}

type catalogKeyboard [][]catalogButton

func (m *telegramModerator) catalogMessage(ctx context.Context, messageID int64, text string, rows catalogKeyboard) error {
	markup, err := json.Marshal(struct {
		Rows catalogKeyboard `json:"inline_keyboard"`
	}{rows})
	if err != nil {
		return err
	}
	method := "sendMessage"
	params := url.Values{"chat_id": {strconv.FormatInt(m.chatID, 10)}, "text": {text}, "reply_markup": {string(markup)}, "link_preview_options": {`{"is_disabled":true}`}}
	if messageID == 0 {
		params.Set("protect_content", "true")
	} else {
		method = "editMessageText"
		params.Set("message_id", strconv.FormatInt(messageID, 10))
	}
	_, err = telegramCall[json.RawMessage](ctx, m, method, telegramForm, strings.NewReader(params.Encode()))
	// Replayed edits can already be visible, or the moderator may have deleted the menu.
	// Telegram rejects both with 400; retrying the update cannot repair the message.
	var apiErr *telegramError
	if messageID != 0 && errors.As(err, &apiErr) && apiErr.code == http.StatusBadRequest {
		return nil
	}
	return err
}

func (m *telegramModerator) showCatalog(ctx context.Context, db *sql.DB, messageID int64, filter, after string) error {
	page, err := catalogPage(ctx, db, filter, after)
	if err != nil {
		return err
	}
	rows := make(catalogKeyboard, 0, len(page.items)+3)
	rows = append(rows, []catalogButton{{"All", "list:all"}, {"Pending", "list:pending"}},
		[]catalogButton{{"Approved", "list:approved"}, {"Hidden", "list:hidden"}})
	for _, item := range page.items {
		rows = append(rows, []catalogButton{{fmt.Sprintf("%s · %q", item.Status, item.Title), "item:" + item.ReviewID}})
	}
	var nav []catalogButton
	if after != "" {
		nav = append(nav, catalogButton{"First page", "list:" + filter})
	}
	if page.more {
		nav = append(nav, catalogButton{"Next", "list:" + filter + ":" + page.items[len(page.items)-1].ID})
	}
	if len(nav) != 0 {
		rows = append(rows, nav)
	}
	text := fmt.Sprintf("Submissions: %s\nPending: %d · Approved: %d · Hidden: %d", filter, page.pending, page.approved, page.hidden)
	if len(page.items) == 0 {
		text += "\n\nNo submissions on this page."
	} else {
		text += "\n\nSelect a submission to manage."
	}
	return m.catalogMessage(ctx, messageID, text, rows)
}

func (m *telegramModerator) showCatalogItem(ctx context.Context, messageID int64, item catalogToy, confirm bool) error {
	text := fmt.Sprintf("Title: %q\nKind: %s\nStatus: %s\nOwner: %s\nToy ID: %s", item.Title, item.Kind, item.Status, item.Owner, item.ID)
	guard := ":" + item.Status + ":" + item.ReviewID
	var rows catalogKeyboard
	if confirm {
		text += "\n\nPermanently delete this submission and its reports? This cannot be undone."
		rows = catalogKeyboard{{{"Confirm delete", "purge" + guard}, {"Cancel", "item:" + item.ReviewID}}}
	} else {
		var visibility []catalogButton
		if item.Status != "approved" {
			visibility = append(visibility, catalogButton{"Enable", "enable" + guard})
		}
		if item.Status != "hidden" {
			visibility = append(visibility, catalogButton{"Disable", "disable" + guard})
		}
		rows = catalogKeyboard{visibility, {{"Delete", "delete" + guard}, {"List", "list:"}}}
	}
	return m.catalogMessage(ctx, messageID, text, rows)
}

func (m *telegramModerator) catalogCallback(ctx context.Context, db *sql.DB, messageID int64, action, arg string) (string, error) {
	const unknown = "Unknown review action."
	const stale = "Submission changed or was removed. Select it again."
	if action == "list" {
		filter, after, _ := strings.Cut(arg, ":")
		if arg == "" || validID(arg) { // Previously delivered list:<UUID> or list: buttons.
			filter, after = "all", arg
		}
		if !validCatalogFilter(filter) || (after != "" && !validID(after)) {
			return unknown, nil
		}
		return "Submissions", m.showCatalog(ctx, db, messageID, filter, after)
	}
	var expected string
	review := arg
	switch action {
	case "item":
	case "enable", "disable", "delete", "purge":
		expected, review, _ = strings.Cut(arg, ":")
		if expected != "pending" && expected != "approved" && expected != "hidden" {
			return unknown, nil
		}
	default:
		return unknown, nil
	}
	if !telegramReviewID.MatchString(review) {
		return unknown, nil
	}
	notice := "Submission details"
	if action == "enable" || action == "disable" || action == "purge" {
		change := action
		if change == "purge" {
			change = "delete"
		}
		changed, err := catalogChange(ctx, db, review, expected, change)
		if err != nil {
			return "", err
		}
		if !changed {
			return stale, m.showCatalog(ctx, db, messageID, "all", "")
		}
		if change == "delete" {
			return "Deleted.", m.showCatalog(ctx, db, messageID, "all", "")
		}
		notice = "Visibility updated."
	}
	item, err := catalogItem(ctx, db, review)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && action == "delete" && expected != item.Status) {
		return stale, m.showCatalog(ctx, db, messageID, "all", "")
	}
	if err != nil {
		return "", err
	}
	return notice, m.showCatalogItem(ctx, messageID, item, action == "delete")
}
