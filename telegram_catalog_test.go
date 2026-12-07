package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
)

const catalogTestModerator = 9000000042

type catalogTestSender struct {
	actor, chat int64
	chatType    string
	bot         bool
}

var catalogTestPrivate = catalogTestSender{catalogTestModerator, catalogTestModerator, "private", false}
var catalogTestDenied = []catalogTestSender{
	{catalogTestModerator + 1, catalogTestModerator + 1, "private", false},
	{catalogTestModerator + 1, catalogTestModerator, "private", false},
	{catalogTestModerator, catalogTestModerator + 1, "private", false},
	{catalogTestModerator, catalogTestModerator, "group", false},
	{catalogTestModerator, catalogTestModerator, "private", true},
}

type catalogTestRequest struct {
	method string
	form   url.Values
	reply  chan string
}

type catalogTestBot struct {
	t        *testing.T
	m        *telegramModerator
	uploads  chan url.Values
	requests chan catalogTestRequest
	poll     chan string
	update   int
}

// A getUpdates request is the synchronization point: once it arrives, all
// Telegram calls and database changes for the previous update are observable.
func startCatalogTestBot(t *testing.T, a *app) *catalogTestBot {
	t.Helper()
	b := &catalogTestBot{t: t, requests: make(chan catalogTestRequest), uploads: make(chan url.Values, 1)}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.ParseForm() != nil {
			t.Error("expected Telegram POST form")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		q := catalogTestRequest{strings.TrimPrefix(r.URL.Path, "/botsynthetic/"), r.PostForm, nil}
		if q.method == "sendDocument" {
			if err := r.ParseMultipartForm(1 << 20); err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			b.uploads <- r.MultipartForm.Value
			io.WriteString(w, `{"ok":true,"result":{"message_id":37}}`)
			return
		}
		if q.method == "getUpdates" {
			q.reply = make(chan string, 1)
		}
		select {
		case b.requests <- q:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch q.method {
		case "getUpdates":
			select {
			case updates := <-q.reply:
				fmt.Fprintf(w, `{"ok":true,"result":%s}`, updates)
			case <-r.Context().Done():
			}
		case "answerCallbackQuery":
			io.WriteString(w, `{"ok":true,"result":true}`)
		case "sendMessage", "editMessageText", "editMessageCaption":
			io.WriteString(w, `{"ok":true,"result":{"message_id":37}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	m := newTelegramModerator("synthetic", catalogTestModerator)
	m.baseURL = s.URL + "/botsynthetic/"
	b.m = m
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.poll(ctx, a.db)
	}()
	t.Cleanup(func() {
		cancel()
		s.Close()
		telegramTestEvent(t, done)
	})
	q := telegramTestEvent(t, b.requests)
	if q.method != "getUpdates" {
		t.Fatalf("expected long poll, got %s", q.method)
	}
	b.poll = q.reply
	return b
}

type catalogTestButton struct {
	Text string `json:"text"`
	Data string `json:"callback_data"`
}

type catalogTestView struct {
	text string
	rows [][]catalogTestButton
}

func (v catalogTestView) find(label string) string {
	for _, row := range v.rows {
		for _, button := range row {
			if button.Text == label || (strings.HasPrefix(label, `"`) && strings.Contains(button.Text, label)) {
				return button.Data
			}
		}
	}
	return ""
}

func (v catalogTestView) button(t *testing.T, label string) string {
	t.Helper()
	if data := v.find(label); data != "" {
		return data
	}
	t.Fatalf("button %q missing from %v", label, v.rows)
	return ""
}

func catalogFormView(t *testing.T, form url.Values, field string) catalogTestView {
	t.Helper()
	var markup struct {
		Rows [][]catalogTestButton `json:"inline_keyboard"`
	}
	if err := json.Unmarshal([]byte(form.Get("reply_markup")), &markup); err != nil {
		t.Fatal(err)
	}
	for _, row := range markup.Rows {
		for _, button := range row {
			if button.Text == "" || len(button.Data) == 0 || len(button.Data) > 64 {
				t.Fatalf("invalid Telegram button: %+v", button)
			}
		}
	}
	return catalogTestView{form.Get(field), markup.Rows}
}

// Empty data sends /list, a slash sends a command, otherwise press a button.
func (b *catalogTestBot) interact(sender catalogTestSender, data string) catalogTestView {
	b.t.Helper()
	return b.interactWithMessage(sender, data, nil)
}

func (b *catalogTestBot) interactWithMessage(sender catalogTestSender, data string, upload url.Values) catalogTestView {
	t := b.t
	t.Helper()
	b.update++
	from := fmt.Sprintf(`{"id":%d,"is_bot":%t}`, sender.actor, sender.bot)
	chat := fmt.Sprintf(`{"id":%d,"type":%q}`, sender.chat, sender.chatType)
	pressID := strconv.Itoa(b.update)
	command := data == "" || strings.HasPrefix(data, "/")
	text := data
	if text == "" {
		text = "/list"
	}
	payload := fmt.Sprintf(`"message":{"message_id":12,"from":%s,"chat":%s,"text":%q}`, from, chat, text)
	wantMethod := "sendMessage"
	if !command {
		var attachment string
		wantMethod = "editMessageText"
		if upload != nil {
			attachment = fmt.Sprintf(`,"document":{"file_name":"toy.json"},"caption":%q,"reply_markup":%s`, upload.Get("caption"), upload.Get("reply_markup"))
			wantMethod = "editMessageCaption"
		}
		payload = fmt.Sprintf(`"callback_query":{"id":%q,"from":%s,"message":{"message_id":37,"chat":%s,"from":{"id":42,"is_bot":true}%s},"data":%q}`, pressID, from, chat, attachment, data)
	}
	b.poll <- fmt.Sprintf(`[{"update_id":%d,%s}]`, b.update, payload)
	var view catalogTestView
	var answered bool
	for {
		q := telegramTestEvent(t, b.requests)
		switch q.method {
		case "getUpdates":
			b.poll = q.reply
			if !command && !answered {
				t.Fatalf("button press %s not acknowledged", pressID)
			}
			if sender == catalogTestPrivate && view.text == "" {
				t.Fatalf("no catalog view after update %d", b.update)
			}
			return view
		case "answerCallbackQuery":
			if command || answered || q.form.Get("callback_query_id") != pressID {
				t.Fatalf("unexpected callback answer %v", q.form)
			}
			answered = true
		case "editMessageText", "editMessageCaption", "sendMessage":
			if sender != catalogTestPrivate || q.method != wantMethod || view.text != "" || q.form.Get("chat_id") != strconv.FormatInt(catalogTestModerator, 10) {
				t.Fatalf("unexpected %s to chat %q for sender %+v", q.method, q.form.Get("chat_id"), sender)
			}
			if q.method != "sendMessage" && q.form.Get("message_id") != "37" {
				t.Fatalf("edited wrong catalog message: %v", q.form)
			}
			field := "text"
			if q.method == "editMessageCaption" {
				field = "caption"
			}
			view = catalogFormView(t, q.form, field)
		default:
			t.Fatalf("unexpected Telegram method %s", q.method)
		}
	}
}

func TestTelegramCatalogPrivatePagination(t *testing.T) {
	a := newTestApp(t)
	g := galleryAPI{t, a.handler()}
	owners := []string{g.login(), g.login(), g.login()}
	for i, token := range owners {
		g.register(token, strings.Repeat([]string{"A", "B", "C"}[i], 24))
	}
	id := func(i int) string { return fmt.Sprintf("00000000-0000-4000-8000-%012d", i) }
	title := func(i int) string { return fmt.Sprintf("Entry %d", i) }
	const count = 13
	var reviews [count + 1]string
	var notification reviewNotice
	for i := count; i >= 1; i-- { // Insertion order intentionally opposes catalog order.
		g.call("POST", "toys", owners[i%len(owners)], toyBody(id(i), title(i), "animation", sampleGalleryToy), 201, "")
		n := takeReviewForTest(t, a.db)
		reviews[i] = n.ID
		if i == 2 {
			wantReviewDecision(t, a.db, n.ID, "hidden", true)
		} else if i == 7 {
			notification = n
		}
	}
	checkPage := func(v catalogTestView, want ...int) {
		t.Helper()
		var result []int
		for _, row := range v.rows {
			for _, button := range row {
				for i := 1; i <= count; i++ {
					if strings.Contains(button.Text, strconv.Quote(title(i))) {
						result = append(result, i)
					}
				}
			}
		}
		if !slices.Equal(result, want) {
			t.Fatalf("listed %v; want %v", result, want)
		}
	}
	b := startCatalogTestBot(t, a)
	press := func(data string) catalogTestView { return b.interact(catalogTestPrivate, data) }
	for _, sender := range catalogTestDenied {
		b.interact(sender, "")
		b.interact(sender, "/list approved")
	}
	page := press("")
	checkPage(page, 1, 2, 3, 4, 5, 6)
	for _, sender := range catalogTestDenied {
		b.interact(sender, page.button(t, "Approved"))
	}
	empty := press(page.button(t, "Approved"))
	checkPage(empty)
	if !strings.Contains(empty.text, "No submissions") || empty.find("Next") != "" {
		t.Fatalf("expected empty approved view: %+v", empty)
	}
	// Six earlier decisions plus a press on the actual upload's Accept button.
	for i := 8; i <= count; i++ {
		wantReviewDecision(t, a.db, reviews[i], "approved", true)
	}
	if err := b.m.send(t.Context(), &notification); err != nil {
		t.Fatal(err)
	}
	upload := telegramTestEvent(t, b.uploads)
	accept := catalogFormView(t, upload, "caption").button(t, "Accept")
	receipt := b.interactWithMessage(catalogTestPrivate, accept, upload)
	if !strings.Contains(receipt.text, "Approved") || len(receipt.rows) != 0 {
		t.Fatalf("expected approved receipt without buttons: %+v", receipt)
	}
	if doc := g.call("GET", "toys/"+id(7), "", "", 200, ""); string(doc) != sampleGalleryToy {
		t.Fatalf("accepted document changed: %s", doc)
	}
	page = press(empty.button(t, "All"))
	checkPage(page, 1, 2, 3, 4, 5, 6)
	const totals = "Pending: 5 · Approved: 7 · Hidden: 1"
	if !strings.Contains(page.text, totals) {
		t.Fatalf("missing whole-catalog totals: %s", page.text)
	}
	approved := press(page.button(t, "Approved"))
	checkPage(approved, 7, 8, 9, 10, 11, 12)
	checkPage(press("/list approved"), 7, 8, 9, 10, 11, 12)
	last := press(approved.button(t, "Next"))
	checkPage(last, 13)
	if last.find("Next") != "" || !strings.Contains(last.text, totals) {
		t.Fatalf("unexpected last approved page: %+v", last)
	}
	checkPage(press(last.button(t, "First page")), 7, 8, 9, 10, 11, 12)
	checkPage(press(last.button(t, "Pending")), 1, 3, 4, 5, 6)
	checkPage(press(last.button(t, "Hidden")), 2)
	// An old unfiltered Next must still work when a row before its cursor disappears.
	g.call("DELETE", "toys/"+id(1), owners[1], "", 204, "")
	checkPage(press("list:"+id(6)), 7, 8, 9, 10, 11, 12)
	detail := press(last.button(t, strconv.Quote(title(13))))
	for _, field := range []string{title(13), id(13), "animation", "approved"} {
		if !strings.Contains(detail.text, field) {
			t.Fatalf("detail missing %q: %s", field, detail.text)
		}
	}
	detail = press(detail.button(t, "Disable"))
	g.call("GET", "toys/"+id(13), "", "", 404, "not_found")
	page = press(detail.button(t, "List"))
	checkPage(page, 2, 3, 4, 5, 6, 7)
	approved = press(page.button(t, "Approved"))
	checkPage(approved, 7, 8, 9, 10, 11, 12)
	if approved.find("Next") != "" {
		t.Fatal("disabled entry still occupies the last approved page")
	}
}

func TestTelegramCatalogModeration(t *testing.T) {
	a := newTestApp(t)
	g := galleryAPI{t, a.handler()}
	token := g.login()
	g.register(token, strings.Repeat("C", 24))
	id := newID()
	path := "toys/" + id
	const title = "Catalog target"
	g.call("POST", "toys", token, toyBody(id, title, "toy", sampleGalleryToy), 201, "")
	state := func(status string) {
		t.Helper()
		rows := g.rows("toys/mine", token)
		if status == "deleted" {
			if len(rows) != 0 {
				t.Fatalf("owner still sees deleted toy: %+v", rows)
			}
		} else if len(rows) != 1 || rows[0].ID != id || rows[0].ModerationStatus != status {
			t.Fatalf("expected owner to see %s toy; got %+v", status, rows)
		}
		public := g.rows("toys", "")
		if status == "approved" {
			if len(public) != 1 || public[0].ID != id || string(g.call("GET", path, "", "", 200, "")) != sampleGalleryToy {
				t.Fatalf("approved submission not published intact: %+v", public)
			}
		} else {
			if len(public) != 0 {
				t.Fatalf("%s submission leaked: %+v", status, public)
			}
			g.call("GET", path, "", "", 404, "not_found")
		}
	}
	b := startCatalogTestBot(t, a)
	press := func(data string) catalogTestView { return b.interact(catalogTestPrivate, data) }
	selectToy := func(page catalogTestView) catalogTestView { return press(page.button(t, strconv.Quote(title))) }
	pending := selectToy(press(""))
	enable := pending.button(t, "Enable")
	for _, sender := range catalogTestDenied {
		b.interact(sender, enable)
		state("pending")
	}
	approved := press(enable)
	state("approved")
	if approved.find("Enable") != "" {
		t.Fatal("offered Enable for an already public toy")
	}
	confirm := press(approved.button(t, "Delete"))
	state("approved") // The first press must not delete, or even unpublish.
	staleStatus := confirm.button(t, "Confirm delete")
	approved = press(confirm.button(t, "Cancel"))
	state("approved")
	hidden := press(approved.button(t, "Disable"))
	state("hidden")
	if hidden.find("Disable") != "" {
		t.Fatal("offered Disable for an already hidden toy")
	}
	press(staleStatus) // Same revision, different moderation status.
	state("hidden")
	page := press(enable) // Old pending button is not a hidden-to-approved action.
	state("hidden")
	hidden = selectToy(page)
	press(hidden.button(t, "Enable"))
	state("approved")

	// Replace a pending revision with another pending revision: checking only
	// the expected status cannot protect its bytes from the old confirmation.
	edit := func(doc string) {
		g.call("PUT", path, token, fmt.Sprintf(`{"title":%q,"kind":"toy","toy":%s}`, title, doc), 200, "")
	}
	edit(`{"v":1}`)
	pending = selectToy(press(""))
	staleRevision := press(pending.button(t, "Delete")).button(t, "Confirm delete")
	edit(sampleGalleryToy)
	page = press(staleRevision)
	state("pending")
	pending = selectToy(page)
	hidden = press(pending.button(t, "Disable"))
	confirm = press(hidden.button(t, "Delete"))
	state("hidden")
	page = press(confirm.button(t, "Confirm delete"))
	state("deleted")
	if page.find(strconv.Quote(title)) != "" || press("").find(strconv.Quote(title)) != "" {
		t.Fatal("deleted submission still appears in the moderator catalog")
	}
}
