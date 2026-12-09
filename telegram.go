package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

type telegramModerator struct {
	baseURL  string
	chatID   int64 // A positive private chat ID is also the moderator's Telegram user ID.
	client   *http.Client
	username string // getMe result; only the polling goroutine builds catalog pages.
}

func newTelegramModerator(token string, chatID int64) *telegramModerator {
	return &telegramModerator{
		baseURL: "https://api.telegram.org/bot" + token + "/",
		chatID:  chatID,
		client: &http.Client{
			Timeout:       45 * time.Second, // getUpdates long polls for 30 seconds.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

func (m *telegramModerator) run(ctx context.Context, db *sql.DB) {
	var workers sync.WaitGroup
	// Each outbox has its own retry clock. A backlog or failed send in one
	// must not stop delivery from the other or the handling of bot commands.
	workers.Go(func() {
		notifyTelegram(ctx, db, "review notification", nextReview, m.send, func(n *reviewNotice) error {
			return markReviewSent(ctx, db, n.ID)
		})
	})
	workers.Go(func() {
		notifyTelegram(ctx, db, "report notification", nextReport, m.sendReport, func(n *reportNotice) error {
			return markReportSent(ctx, db, n.ID)
		})
	})
	m.poll(ctx, db)
	workers.Wait()
}

// Neither Telegram descriptions nor transport errors are safe to log: they can
// contain the token-bearing URL, user data or chat IDs.
var errTelegramRequest = errors.New("Telegram request failed")

type telegramError struct {
	code            int
	retryAfter      time.Duration
	unchangedOrGone bool
}

func (e *telegramError) Error() string { return fmt.Sprintf("Telegram error %d", e.code) }

func telegramCall[T any](ctx context.Context, m *telegramModerator, method, contentType string, body io.Reader) (T, error) {
	var zero T
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, m.baseURL+method, body)
	if err != nil {
		return zero, errTelegramRequest
	}
	req.Header.Set("Content-Type", contentType)
	resp, err := m.client.Do(req)
	if err != nil {
		return zero, errTelegramRequest
	}
	defer resp.Body.Close()
	var reply struct {
		OK          bool   `json:"ok"`
		Result      T      `json:"result"`
		ErrorCode   int    `json:"error_code"`
		Description string `json:"description"`
		Parameters  struct {
			RetryAfter int32 `json:"retry_after"`
		} `json:"parameters"`
	}
	err = json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&reply)
	if resp.StatusCode >= 200 && resp.StatusCode < 300 && err == nil && reply.OK {
		return reply.Result, nil
	}
	code := resp.StatusCode
	if code >= 200 && code < 300 {
		code = reply.ErrorCode
	}
	delay := time.Duration(reply.Parameters.RetryAfter) * time.Second
	if code == http.StatusTooManyRequests {
		if sec, err := strconv.ParseInt(resp.Header.Get("Retry-After"), 10, 32); err == nil {
			delay = max(delay, time.Duration(sec)*time.Second)
		}
	}
	detail := strings.TrimPrefix(strings.ToLower(reply.Description), "bad request: ")
	unchangedOrGone := code == http.StatusBadRequest && (detail == "message is not modified" ||
		strings.HasPrefix(detail, "message is not modified:") || detail == "message to edit not found" || detail == "message to delete not found")
	return zero, &telegramError{code: code, retryAfter: delay, unchangedOrGone: unchangedOrGone}
}

const telegramForm = "application/x-www-form-urlencoded"

func telegramSleep(ctx context.Context, delay time.Duration) {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
	}
}

type telegramBackoff time.Duration

func (b *telegramBackoff) retry(ctx context.Context, operation string, err error) {
	if ctx.Err() != nil {
		return
	}
	*b = telegramBackoff(min(time.Minute, max(time.Second, 2*time.Duration(*b))))
	delay := time.Duration(*b)
	var apiErr *telegramError
	if errors.As(err, &apiErr) {
		delay = max(delay, apiErr.retryAfter)
		log.Printf("telegram %s failed (code %d); retry in %s", operation, apiErr.code, delay)
	} else {
		log.Printf("telegram %s failed; retry in %s", operation, delay)
	}
	telegramSleep(ctx, delay)
}

func notifyTelegram[T any](ctx context.Context, db *sql.DB, operation string,
	next func(context.Context, *sql.DB) (*T, error), send func(context.Context, *T) error, markSent func(*T) error) {
	var backoff telegramBackoff
	for ctx.Err() == nil {
		n, err := next(ctx, db)
		if err == nil && n == nil {
			backoff = 0
			telegramSleep(ctx, 2*time.Second)
			continue
		}
		if err == nil {
			err = send(ctx, n)
		}
		if err == nil {
			// A crash before this write can replay the notice, not change its revision.
			err = markSent(n)
		}
		if err != nil {
			backoff.retry(ctx, operation, err)
		} else {
			backoff = 0
		}
	}
}

func (m *telegramModerator) sendReport(ctx context.Context, n *reportNotice) error {
	text := fmt.Sprintf("Gallery report\nTitle: %q\nToy ID: %s\nReason: %q", n.Title, n.ToyID, n.Reason)
	var rows catalogKeyboard
	if telegramReviewID.MatchString(n.ReviewID) {
		rows = catalogKeyboard{{{"View submission", "item:" + n.ReviewID}}}
	}
	return m.textMessage(ctx, 0, text, rows, "")
}

func (m *telegramModerator) send(ctx context.Context, n *reviewNotice) error {
	// The revision is a server-generated lowercase hex ID. Each button carries
	// 32 hex bytes plus its action, well below Telegram's 64-byte limit.
	keyboard := `{"inline_keyboard":[[{"text":"Accept","callback_data":"accept:` + n.ID + `"},{"text":"Hide","callback_data":"hide:` + n.ID + `"}]]}`
	caption := fmt.Sprintf("Title: %q\nKind: %s\nOwner: %s\nToy ID: %s", n.Title, n.Kind, n.OwnerID, n.ToyID)
	return m.sendToyDocument(ctx, n.Document, caption, keyboard)
}

func (m *telegramModerator) sendToyDocument(ctx context.Context, document, caption, reviewKeyboard string) error {
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	// Writes to bytes.Buffer cannot fail. Quote the title so user-supplied
	// newlines/control characters cannot impersonate the metadata below it.
	_ = form.WriteField("chat_id", strconv.FormatInt(m.chatID, 10))
	_ = form.WriteField("caption", caption)
	if reviewKeyboard != "" {
		_ = form.WriteField("reply_markup", reviewKeyboard)
		_ = form.WriteField("protect_content", "true")
	}
	part, err := form.CreatePart(textproto.MIMEHeader{
		"Content-Disposition": {`form-data; name="document"; filename="toy.json"`},
		"Content-Type":        {"application/json"},
	})
	if err != nil {
		return err
	}
	if _, err := io.WriteString(part, document); err != nil {
		return err
	}
	if err := form.Close(); err != nil {
		return err
	}
	_, err = telegramCall[struct{}](ctx, m, "sendDocument", form.FormDataContentType(), &body)
	return err
}

type telegramUser struct {
	ID    int64 `json:"id"`
	IsBot bool  `json:"is_bot"`
}

type telegramMessage struct {
	ID       int64        `json:"message_id"`
	From     telegramUser `json:"from"`
	Text     string       `json:"text"`
	Caption  string       `json:"caption"`
	Document *struct {
		Filename string `json:"file_name"`
	} `json:"document"`
	ReplyMarkup struct {
		Rows catalogKeyboard `json:"inline_keyboard"`
	} `json:"reply_markup"`
	Chat struct {
		ID   int64  `json:"id"`
		Type string `json:"type"`
	} `json:"chat"`
}

func (m *telegramModerator) authorized(from telegramUser, msg telegramMessage) bool {
	return !from.IsBot && from.ID == m.chatID && msg.Chat.Type == "private" && msg.Chat.ID == m.chatID
}

type telegramCallback struct {
	ID      string          `json:"id"`
	Data    string          `json:"data"`
	From    telegramUser    `json:"from"`
	Message telegramMessage `json:"message"`
}

type telegramUpdate struct {
	ID       int64             `json:"update_id"`
	Callback *telegramCallback `json:"callback_query"`
	Message  *telegramMessage  `json:"message"`
}

// Bare /list always opens the entire catalog; a status argument is a shortcut to its filter.
func catalogCommand(text string) string {
	args := strings.Fields(text)
	if len(args) == 0 || args[0] != "/list" {
		return ""
	}
	if len(args) == 1 {
		return "all"
	}
	if len(args) == 2 {
		if filter := strings.ToLower(args[1]); validCatalogFilter(filter) {
			return filter
		}
	}
	return ""
}

func (m *telegramModerator) poll(ctx context.Context, db *sql.DB) {
	var backoff telegramBackoff
	var offset int64
	var expires time.Time
	for ctx.Err() == nil {
		// Telegram keeps updates for at most 24 hours, and may choose a new,
		// lower update_id after a week's silence. Never persist an old numeric
		// watermark. Review buttons check the revision; catalog writes also check its status.
		now := time.Now().UTC()
		if now.After(expires) {
			offset = 0
		}
		params := url.Values{"timeout": {"30"}, "limit": {"10"}, "allowed_updates": {`["message","callback_query"]`}, "offset": {strconv.FormatInt(offset, 10)}}
		updates, err := telegramCall[[]telegramUpdate](ctx, m, "getUpdates", telegramForm, strings.NewReader(params.Encode()))
		// Even an unsuccessful request may have acknowledged the previous batch.
		// An empty response has acknowledged it and should not carry an offset forward.
		offset = 0
		expires = now.Add(24 * time.Hour)
		if err == nil {
			for _, u := range updates {
				if u.Callback != nil && u.Callback.ID != "" {
					if err = m.handle(ctx, db, u.Callback); err != nil {
						break // Do not acknowledge this update until its DB write succeeds.
					}
				} else if msg := u.Message; msg != nil && m.authorized(msg.From, *msg) {
					if err = m.catalogCommandMessage(ctx, db, msg.Text); err != nil {
						break
					}
				}
				offset = u.ID + 1
			}
		}
		if err != nil {
			backoff.retry(ctx, "updates", err)
		} else {
			backoff = 0
		}
	}
}

var telegramReviewID = regexp.MustCompile(`^[0-9a-f]{32}$`)

func (m *telegramModerator) handle(ctx context.Context, db *sql.DB, q *telegramCallback) error {
	text := "Not authorized."
	if m.authorized(q.From, q.Message) {
		action, id, _ := strings.Cut(q.Data, ":")
		text = "Unknown review action."
		if (action == "accept" || action == "hide") && telegramReviewID.MatchString(id) {
			decision := "approved"
			if action == "hide" {
				decision = "hidden"
			}
			var err error
			text, err = m.reviewReceipt(ctx, db, q, id, decision)
			if err != nil {
				return err
			}
		} else if q.Message.ID > 0 {
			var err error
			text, err = m.catalogCallback(ctx, db, q.Message.ID, action, id)
			if err != nil {
				return err
			}
		}
	}
	params := url.Values{"callback_query_id": {q.ID}, "text": {text}}
	_, err := telegramCall[bool](ctx, m, "answerCallbackQuery", telegramForm, strings.NewReader(params.Encode()))
	// Expired or invalid callback IDs cannot be answered; don't block newer
	// updates behind one after a restart. The decision itself is already durable.
	var apiErr *telegramError
	if errors.As(err, &apiErr) && apiErr.code == http.StatusBadRequest {
		return nil
	}
	return err
}
