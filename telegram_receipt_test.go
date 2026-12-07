package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestTelegramReceiptRecovery(t *testing.T) {
	a := newTestApp(t)
	g := galleryAPI{t, a.handler()}
	user := g.login()
	g.register(user, "ABCDEFGHJKLMNPQRSTUVWXYZ")
	toy := newID()
	g.call("POST", "toys", user, toyBody(toy, "Lamp", "toy", `{ "v": 1 }`), 201, "")
	n, err := nextReview(t.Context(), a.db)
	if err != nil || n == nil {
		t.Fatalf("missing review: %v", err)
	}
	data := "accept:" + n.ID
	type step struct {
		method string
		code   int
		detail string
	}
	caption := step{"editMessageCaption", 200, ""}
	cannotCaption := step{"editMessageCaption", 400, "Bad Request: there is no caption in the message to edit"}
	cannotClear := step{"editMessageReplyMarkup", 400, "Bad Request: message can't be edited"}
	answer := step{"answerCallbackQuery", 200, ""}
	for _, tc := range []struct {
		name       string
		steps      []step
		retryAfter time.Duration
	}{
		{"throttle then replay", []step{{caption.method, 429, "Too Many Requests"}, caption, answer}, 3 * time.Second},
		{"unchanged", []step{{caption.method, 400, "Bad Request: message is not modified: specified new message content and reply markup are exactly the same"}, answer}, 0},
		{"already deleted", []step{{caption.method, 400, "Bad Request: message to edit not found"}, answer}, 0},
		{"clear buttons", []step{cannotCaption, {cannotClear.method, 200, ""}, answer}, 0},
		{"delete only as last resort", []step{cannotCaption, cannotClear, {"deleteMessage", 200, ""}, answer}, 0},
		{"permanent refusal", []step{cannotCaption, cannotClear, {"deleteMessage", 400, "Bad Request: message can't be deleted"}, answer}, 0},
		{"unrelated keyboard", []step{answer}, 0},
		{"inaccessible message", []step{answer}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var q telegramCallback
			const metadata = `Title: "Lamp"`
			err := json.Unmarshal([]byte(fmt.Sprintf(`{"id":"press","from":{"id":12},"message":{"message_id":59,"chat":{"id":12,"type":"private"},"from":{"is_bot":true},"document":{"file_name":"toy.json"},"caption":%q,"reply_markup":{"inline_keyboard":[[{"text":"Accept","callback_data":%q}]]}},"data":%q}`, metadata, data, data)), &q)
			if err != nil {
				t.Fatal(err)
			}
			switch tc.name {
			case "unrelated keyboard":
				q.Message.ReplyMarkup.Rows[0][0].Data = "hide:" + strings.Repeat("f", 32)
			case "inaccessible message":
				q.Message.Document = nil
			}
			var calls atomic.Int32
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				i := int(calls.Add(1)) - 1
				if i >= len(tc.steps) || r.URL.Path != "/"+tc.steps[i].method {
					t.Errorf("unexpected call %d to %s", i, r.URL.Path)
					w.WriteHeader(500)
					return
				}
				want := tc.steps[i]
				if want.method == answer.method {
					if r.FormValue("callback_query_id") != q.ID || r.FormValue("text") != "Approved." {
						t.Error("did not acknowledge the actual outcome")
					}
				} else {
					var status string
					if err := a.db.QueryRow(`SELECT moderation_status FROM toys WHERE id=?`, toy).Scan(&status); err != nil || status != "approved" {
						t.Errorf("Telegram called before decision committed: status %q, err %v", status, err)
					}
					if r.FormValue("chat_id") != "12" || r.FormValue("message_id") != "59" {
						t.Error("cleanup targeted a different message")
					}
					if want.method == caption.method && r.FormValue("caption") != metadata+"\nStatus: Approved" {
						t.Error("lost the decision receipt")
					}
					if want.method != "deleteMessage" && r.FormValue("reply_markup") != `{"inline_keyboard":[]}` {
						t.Error("did not explicitly remove the keyboard")
					}
				}
				w.WriteHeader(want.code)
				if want.code == 200 {
					io.WriteString(w, `{"ok":true,"result":true}`)
				} else {
					fmt.Fprintf(w, `{"ok":false,"error_code":%d,"description":%q,"parameters":{"retry_after":%d}}`, want.code, want.detail, int(tc.retryAfter.Seconds()))
				}
			}))
			defer s.Close()
			m := newTelegramModerator("synthetic", 12)
			m.baseURL = s.URL + "/"
			if tc.retryAfter != 0 {
				err := m.handle(t.Context(), a.db, &q)
				var apiErr *telegramError
				if !errors.As(err, &apiErr) || apiErr.retryAfter != tc.retryAfter || calls.Load() != 1 {
					t.Fatalf("transient error did not return retry_after to poller: %v", err)
				}
			}
			if err := m.handle(t.Context(), a.db, &q); err != nil || int(calls.Load()) != len(tc.steps) {
				t.Fatalf("callback did not complete: %d calls, error %v", calls.Load(), err)
			}
		})
	}
}
