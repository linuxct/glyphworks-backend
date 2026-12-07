package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// A real HTTP server with a test-controlled long poll. Presses use callback
// data read from the actual multipart upload, not a second implementation of it.
func TestTelegramPrivateReview(t *testing.T) {
	a := newTestApp(t)
	g := galleryAPI{t, a.handler()}
	user := g.login()
	owner := g.register(user, "ABCDEFGHJKLMNPQRSTUVWXYZ")
	toy := newID()
	document := "{\n  \"v\": 1,\n  \"code\": \"" + strings.Repeat("x", 4500) + "\"\n}"
	const title = "<Widget>\nOwner: impostor \u202e"
	g.call("POST", "toys", user, toyBody(toy, title, "toy", document), 201, "")

	type upload struct {
		fields                 url.Values
		name, mediaType, bytes string
		at                     time.Time
	}
	type poll struct {
		offset string
		reply  chan string
	}
	uploads := make(chan upload, 4)
	polls := make(chan poll)
	answers := make(chan url.Values, 1)
	edits := make(chan url.Values, 1)
	var attempts atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("unexpected Telegram method %s", r.Method)
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/botsynthetic/sendDocument":
			f, h, err := r.FormFile("document")
			if err != nil {
				t.Error(err)
				return
			}
			defer f.Close()
			data, err := io.ReadAll(f)
			if err != nil {
				t.Error(err)
				return
			}
			select {
			case uploads <- upload{r.MultipartForm.Value, h.Filename, h.Header.Get("Content-Type"), string(data), time.Now()}:
			case <-r.Context().Done():
				return
			}
			if attempts.Add(1) == 1 {
				w.WriteHeader(http.StatusTooManyRequests)
				io.WriteString(w, `{"ok":false,"error_code":429,"parameters":{"retry_after":2}}`)
				return
			}
			io.WriteString(w, `{"ok":true,"result":{"message_id":37}}`)
		case "/botsynthetic/getUpdates":
			if r.FormValue("allowed_updates") != `["message","callback_query"]` || r.FormValue("timeout") == "0" || r.FormValue("timeout") == "" {
				t.Error("expected a long poll for bot commands and inline buttons")
			}
			p := poll{r.FormValue("offset"), make(chan string, 1)}
			select {
			case polls <- p:
			case <-r.Context().Done():
				return
			}
			select {
			case result := <-p.reply:
				fmt.Fprintf(w, `{"ok":true,"result":%s}`, result)
			case <-r.Context().Done():
			}
		case "/botsynthetic/editMessageCaption":
			if err := r.ParseForm(); err != nil {
				t.Error(err)
				return
			}
			select {
			case edits <- r.PostForm:
			case <-r.Context().Done():
				return
			}
			io.WriteString(w, `{"ok":true,"result":{"message_id":37}}`)
		case "/botsynthetic/answerCallbackQuery":
			if err := r.ParseForm(); err != nil {
				t.Error(err)
				return
			}
			select {
			case answers <- r.PostForm:
			case <-r.Context().Done():
				return
			}
			io.WriteString(w, `{"ok":true,"result":true}`)
		default:
			t.Errorf("unexpected Telegram endpoint %q", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer s.Close()
	const moderator = int64(9000000042)
	m := newTelegramModerator("synthetic", moderator)
	m.baseURL = s.URL + "/botsynthetic/"
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.run(ctx, a.db)
	}()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Error("workers did not stop with the long poll outstanding")
		}
	}()

	buttons := func(u upload, wantTitle, wantDoc string) map[string]string {
		t.Helper()
		if u.fields.Get("chat_id") != strconv.FormatInt(moderator, 10) || u.fields.Get("parse_mode") != "" {
			t.Fatal("notification did not target the private moderator with a plain caption")
		}
		if strings.ContainsAny(u.fields.Get("caption"), "\u202e") || strings.Contains(u.fields.Get("caption"), "\nOwner: impostor") {
			t.Fatal("untrusted title can impersonate notification metadata")
		}
		for _, field := range []string{strconv.Quote(wantTitle), "toy", owner, toy} {
			if !strings.Contains(u.fields.Get("caption"), field) {
				t.Fatalf("caption missing %q", field)
			}
		}
		if !strings.HasSuffix(u.name, ".json") || u.mediaType != "application/json" || u.bytes != wantDoc {
			t.Fatal("attachment is not the complete unmodified JSON document")
		}
		var markup struct {
			Rows [][]struct {
				Text string `json:"text"`
				Data string `json:"callback_data"`
			} `json:"inline_keyboard"`
		}
		if err := json.Unmarshal([]byte(u.fields.Get("reply_markup")), &markup); err != nil {
			t.Fatal(err)
		}
		b := make(map[string]string)
		for _, row := range markup.Rows {
			for _, button := range row {
				if len(button.Data) == 0 || len(button.Data) >= 64 {
					t.Fatal("invalid callback data length")
				}
				b[button.Text] = button.Data
			}
		}
		if b["Accept"] == "" || b["Hide"] == "" || b["Accept"] == b["Hide"] {
			t.Fatal("missing actionable Accept/Hide buttons")
		}
		return b
	}
	status := func(want string) {
		t.Helper()
		rows := g.rows("toys/mine", user)
		if len(rows) != 1 || rows[0].ID != toy || rows[0].ModerationStatus != want {
			t.Fatalf("owner did not retain the %s toy: %+v", want, rows)
		}
	}
	var offset int
	nextPoll := func() poll {
		t.Helper()
		p := telegramTestEvent(t, polls)
		if p.offset != strconv.Itoa(offset) {
			t.Fatalf("getUpdates offset = %s; want %d", p.offset, offset)
		}
		return p
	}
	press := func(update int, actor, chat int64, chatType, data string, msgID int, fields url.Values, oldLabel, wantLabel string) {
		t.Helper()
		p := nextPoll()
		key := fmt.Sprintf("press-%d", update)
		caption := fields.Get("caption")
		if oldLabel != "" {
			caption += "\nStatus: " + oldLabel
		}
		p.reply <- fmt.Sprintf(`[{"update_id":%d,"callback_query":{"id":%q,"from":{"id":%d},"message":{"chat":{"id":%d,"type":%q},"from":{"is_bot":true},"message_id":%d,"document":{"file_name":"toy.json"},"caption":%q,"reply_markup":%s},"data":%q}}]`,
			update, key, actor, chat, chatType, msgID, caption, fields.Get("reply_markup"), data)
		offset = update + 1
		answer := telegramTestEvent(t, answers)
		if answer.Get("callback_query_id") != key || answer.Get("text") == "" {
			t.Fatal("press was not acknowledged")
		}
		if wantLabel == "" {
			select {
			case <-edits:
				t.Fatal("unauthorized press edited a message")
			default:
			}
			return
		}
		edit := telegramTestEvent(t, edits)
		if edit.Get("chat_id") != strconv.FormatInt(moderator, 10) || edit.Get("message_id") != strconv.Itoa(msgID) ||
			edit.Get("caption") != fields.Get("caption")+"\nStatus: "+wantLabel || edit.Has("parse_mode") ||
			edit.Get("reply_markup") != `{"inline_keyboard":[]}` || answer.Get("text") != wantLabel+"." {
			t.Fatalf("incorrect receipt for %d: %v, answer %v", msgID, edit, answer)
		}
	}

	first := telegramTestEvent(t, uploads)
	original := buttons(first, title, document)
	retry := telegramTestEvent(t, uploads)
	originalRetry := buttons(retry, title, document)
	if retry.at.Sub(first.at) < 2*time.Second || originalRetry["Accept"] != original["Accept"] || originalRetry["Hide"] != original["Hide"] {
		t.Fatal("rate-limited delivery did not retry the same revision after retry_after")
	}
	press(101, moderator+1, moderator, "private", original["Accept"], 41, first.fields, "", "")
	press(102, moderator, moderator+1, "private", original["Hide"], 41, first.fields, "", "")
	press(103, moderator, moderator, "supergroup", original["Accept"], 41, first.fields, "", "")
	status("pending")
	g.call("GET", "toys/"+toy, "", "", 404, "not_found")
	press(104, moderator, moderator, "private", original["Accept"], 41, first.fields, "", "Approved")
	press(105, moderator, moderator, "private", original["Hide"], 42, retry.fields, "", "Approved")
	status("approved")
	g.call("GET", "toys/"+toy, "", "", 200, "")

	// The next edit must have different buttons, including after the server
	// acknowledges a batch, idles, and Telegram assigns a lower update_id.
	nextPoll().reply <- `[]`
	offset = 0
	const edited = `{ "v": 1 }`
	g.call("PUT", "toys/"+toy, user, `{"title":"New widget","kind":"toy","toy":`+edited+`}`, 200, "")
	second := telegramTestEvent(t, uploads)
	current := buttons(second, "New widget", edited)
	press(3, moderator, moderator, "private", original["Hide"], 41, first.fields, "Approved", "No longer current")
	status("pending")
	press(4, moderator, moderator, "private", current["Hide"], 45, second.fields, "", "Hidden")
	press(5, moderator, moderator, "private", current["Accept"], 45, second.fields, "Hidden", "Hidden")
	status("hidden")
	g.call("GET", "toys/"+toy, "", "", 404, "not_found")
	g.call("DELETE", "toys/"+toy, user, "", 204, "")
	press(6, moderator, moderator, "private", current["Accept"], 45, second.fields, "Hidden", "No longer current")
	nextPoll() // Leave this request hanging until cancel() above.
}

func telegramTestEvent[T any](t *testing.T, events <-chan T) T {
	t.Helper()
	select {
	case e := <-events:
		return e
	case <-time.After(6 * time.Second):
		t.Fatal("timed out waiting for the local Telegram server")
		var zero T
		return zero
	}
}

func TestTelegramDoesNotRedirectPrivateUploads(t *testing.T) {
	var leaked atomic.Bool
	destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leaked.Store(true)
		io.WriteString(w, `{"ok":true,"result":{"message_id":1}}`)
	}))
	defer destination.Close()
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, destination.URL, http.StatusTemporaryRedirect)
	}))
	defer redirect.Close()
	m := newTelegramModerator("synthetic", 1)
	m.baseURL = redirect.URL + "/"
	if err := m.send(t.Context(), &reviewNotice{ID: strings.Repeat("f", 32), Document: `{ "v": 1 }`}); err == nil || leaked.Load() {
		t.Fatal("private upload redirect was accepted")
	}
}
