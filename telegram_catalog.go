package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode"
)

type catalogButton struct {
	Text string `json:"text"`
	Data string `json:"callback_data"`
}

type catalogKeyboard [][]catalogButton

func (m *telegramModerator) textMessage(ctx context.Context, messageID int64, text string, rows catalogKeyboard, parseMode string) error {
	method := "sendMessage"
	params := url.Values{"chat_id": {strconv.FormatInt(m.chatID, 10)}, "text": {text}, "link_preview_options": {`{"is_disabled":true}`}}
	if len(rows) != 0 {
		markup, err := json.Marshal(struct {
			Rows catalogKeyboard `json:"inline_keyboard"`
		}{rows})
		if err != nil {
			return err
		}
		params.Set("reply_markup", string(markup))
	}
	if parseMode != "" {
		params.Set("parse_mode", parseMode)
	}
	if messageID == 0 {
		params.Set("protect_content", "true")
	} else {
		method = "editMessageText"
		params.Set("message_id", strconv.FormatInt(messageID, 10))
	}
	_, err := telegramCall[json.RawMessage](ctx, m, method, telegramForm, strings.NewReader(params.Encode()))
	// Replayed edits can already be visible, or the moderator may have deleted the menu.
	// Telegram rejects both with 400; retrying the update cannot repair the message.
	var apiErr *telegramError
	if messageID != 0 && errors.As(err, &apiErr) && apiErr.code == http.StatusBadRequest {
		return nil
	}
	return err
}

func (m *telegramModerator) catalogCommandMessage(ctx context.Context, db *sql.DB, text string) error {
	if filter := catalogCommand(text); filter != "" {
		return m.showCatalog(ctx, db, 0, filter, "", false)
	}
	args := strings.Fields(text)
	if len(args) == 2 && args[0] == "/start" {
		if review, ok := strings.CutPrefix(args[1], "toy_"); ok && telegramReviewID.MatchString(review) {
			_, err := m.catalogCallback(ctx, db, 0, "item", review)
			return err
		}
	}
	return nil
}

func (m *telegramModerator) catalogLinkPrefix(ctx context.Context) (string, error) {
	if m.username == "" {
		me, err := telegramCall[struct{ Username string }](ctx, m, "getMe", telegramForm, nil)
		if err != nil {
			return "", err
		}
		if me.Username == "" {
			return "", errors.New("Telegram bot has no username for catalog links")
		}
		m.username = me.Username
	}
	return "https://t.me/" + html.EscapeString(url.PathEscape(m.username)) + "?start=toy_", nil
}

func (m *telegramModerator) showCatalog(ctx context.Context, db *sql.DB, messageID int64, filter, cursor string, backwards bool) error {
	page, err := catalogPage(ctx, db, filter, cursor, backwards)
	if err != nil {
		return err
	}
	rows := catalogKeyboard{{{"All", "list:all"}, {"Pending", "list:pending"}},
		{{"Approved", "list:approved"}, {"Hidden", "list:hidden"}}}
	var nav []catalogButton
	if cursor != "" {
		nav = append(nav, catalogButton{"First page", "list:" + filter})
	}
	if len(page.items) > 0 && page.hasPrev {
		nav = append(nav, catalogButton{"Previous", "prev:" + filter + ":" + page.items[0].ID})
	}
	if len(page.items) > 0 && page.hasNext {
		nav = append(nav, catalogButton{"Next", "list:" + filter + ":" + page.items[len(page.items)-1].ID})
	}
	if len(nav) != 0 {
		rows = append(rows, nav)
	}
	var body strings.Builder
	fmt.Fprintf(&body, "Submissions: %s\nPending: %d · Approved: %d · Hidden: %d", filter, page.pending, page.approved, page.hidden)
	if len(page.items) == 0 {
		body.WriteString("\n\nNo submissions on this page.")
	} else {
		prefix, err := m.catalogLinkPrefix(ctx)
		if err != nil {
			return err
		}
		body.WriteString("\n\nTap a title to manage it:\n")
		for _, item := range page.items {
			title := strings.TrimSpace(strings.Map(func(r rune) rune {
				if !unicode.IsPrint(r) {
					return ' '
				}
				return r
			}, item.Title))
			if title == "" {
				title = "Untitled"
			}
			fmt.Fprintf(&body, "\n• <a href=\"%s%s\">%s</a> · %s", prefix, item.ReviewID, html.EscapeString(title), item.Status)
		}
	}
	return m.textMessage(ctx, messageID, body.String(), rows, "HTML")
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
	return m.textMessage(ctx, messageID, text, rows, "")
}

func (m *telegramModerator) catalogCallback(ctx context.Context, db *sql.DB, messageID int64, action, arg string) (string, error) {
	const unknown = "Unknown review action."
	const stale = "Submission changed or was removed. Select it again."
	if action == "list" || action == "prev" {
		filter, after, _ := strings.Cut(arg, ":")
		if action == "list" && (arg == "" || validID(arg)) { // Previously delivered list:<UUID> or list: buttons.
			filter, after = "all", arg
		}
		if !validCatalogFilter(filter) || (after != "" && !validID(after)) || (action == "prev" && after == "") {
			return unknown, nil
		}
		return "Submissions", m.showCatalog(ctx, db, messageID, filter, after, action == "prev")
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
			return stale, m.showCatalog(ctx, db, messageID, "all", "", false)
		}
		if change == "delete" {
			return "Deleted.", m.showCatalog(ctx, db, messageID, "all", "", false)
		}
		notice = "Visibility updated."
	}
	var document string
	var download *string
	if messageID == 0 { // Opening a title from /list, not redrawing its moderation controls.
		download = &document
	}
	item, err := catalogItem(ctx, db, review, download)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && action == "delete" && expected != item.Status) {
		if messageID == 0 {
			return stale, m.textMessage(ctx, 0, stale, catalogKeyboard{{{"List", "list:all"}}}, "")
		}
		return stale, m.showCatalog(ctx, db, messageID, "all", "", false)
	}
	if err != nil {
		return "", err
	}
	if err := m.showCatalogItem(ctx, messageID, item, action == "delete"); err != nil {
		return "", err
	}
	if download != nil {
		return notice, m.sendToyDocument(ctx, document, fmt.Sprintf("Title: %q\nToy ID: %s", item.Title, item.ID), "")
	}
	return notice, nil
}
