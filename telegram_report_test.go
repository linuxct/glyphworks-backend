package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestTelegramReportDelivery(t *testing.T) {
	a := newTestApp(t)
	g := galleryAPI{t, a.handler()}
	publisher := g.login()
	g.register(publisher, strings.Repeat("A", 24))
	reporter := identitySession(t, g.h)
	reporterOwner := g.register(reporter.AccessToken, strings.Repeat("B", 24))
	toy := newID()
	const title = "<Lamp>\nToy ID: impostor"
	const reason = "Broken\nTitle: impostor\u202e <b>bad</b>"
	g.call("POST", "toys", publisher, toyBody(toy, title, "toy", sampleGalleryToy), 201, "")
	revision := takeReviewForTest(t, a.db).ID
	wantReviewDecision(t, a.db, revision, "approved", true)
	report := func(status int, code string) {
		t.Helper()
		g.call("POST", "toys/"+toy+"/reports", reporter.AccessToken, fmt.Sprintf(`{"reason":%q}`, reason), status, code)
	}
	report(204, "")
	pending, err := nextReport(t.Context(), a.db)
	if err != nil || pending == nil {
		t.Fatalf("accepted report not queued: %v", err)
	}
	g.call("POST", "toys", publisher, toyBody(newID(), "Separate pending review", "toy", sampleGalleryToy), 201, "")

	ctx, cancel := context.WithCancel(t.Context())
	reports := make(chan url.Values)
	response := make(chan int, 1)
	review := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/botsynthetic/sendMessage":
			if err := r.ParseForm(); err != nil {
				t.Error(err)
				return
			}
			select {
			case reports <- r.PostForm:
			case <-ctx.Done():
				return
			}
			select {
			case status := <-response:
				w.WriteHeader(status)
				if status == http.StatusTooManyRequests {
					io.WriteString(w, `{"ok":false,"error_code":429,"parameters":{"retry_after":2}}`)
				} else {
					io.WriteString(w, `{"ok":true,"result":{"message_id":17}}`)
				}
			case <-ctx.Done():
			}
		case "/botsynthetic/sendDocument":
			review <- struct{}{}
			<-ctx.Done() // An unavailable review destination must not stall reports.
		case "/botsynthetic/getUpdates":
			<-ctx.Done()
		default:
			t.Errorf("unexpected Telegram endpoint %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	m := newTelegramModerator("synthetic", catalogTestModerator)
	m.baseURL = server.URL + "/botsynthetic/"
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.run(ctx, a.db)
	}()
	defer func() {
		cancel()
		telegramTestEvent(t, done)
	}()

	first := telegramTestEvent(t, reports)
	telegramTestEvent(t, review) // Both requests must be in flight, neither has a response.
	view := catalogFormView(t, first, "text")
	if first.Get("chat_id") != strconv.FormatInt(m.chatID, 10) || first.Get("protect_content") != "true" || view.mode != "" {
		t.Fatal("report did not target the private moderator as protected, plain text")
	}
	for _, want := range []string{strconv.Quote(title), toy, strconv.Quote(reason)} {
		if !strings.Contains(view.text, want) {
			t.Fatalf("report missing %q in %q", want, view.text)
		}
	}
	if strings.Contains(first.Encode(), reporter.User.ID) || strings.Contains(first.Encode(), reporterOwner) {
		t.Fatal("report identifies the reporter")
	}
	if len(view.rows) != 1 || len(view.rows[0]) != 1 || view.rows[0][0].Data != "item:"+revision {
		t.Fatalf("report must offer only the reported revision's view action: %+v", view.rows)
	}
	report(409, "already_reported")
	start := time.Now()
	response <- http.StatusTooManyRequests
	retry := telegramTestEvent(t, reports)
	if time.Since(start) < 2*time.Second || retry.Encode() != first.Encode() {
		t.Fatal("rate-limited report did not retry the same notice after retry_after")
	}
	if n, err := nextReport(t.Context(), a.db); err != nil || n == nil || n.ID != pending.ID {
		t.Fatalf("rate-limited report not retained until successful send: %+v, %v", n, err)
	}
	response <- http.StatusOK
	for deadline := time.Now().Add(2 * time.Second); ; {
		n, err := nextReport(t.Context(), a.db)
		if err != nil {
			t.Fatal(err)
		}
		if n == nil {
			break
		}
		if n.ID != pending.ID || time.Now().After(deadline) {
			t.Fatalf("unexpected undelivered report after acknowledgement: %+v", n)
		}
		time.Sleep(5 * time.Millisecond)
	}
	report(409, "already_reported")
	if n, err := nextReport(t.Context(), a.db); n != nil || err != nil {
		t.Fatalf("duplicate queued another delivery: %+v, %v", n, err)
	}
	if raw := g.call("GET", "toys/"+toy, "", "", 200, ""); string(raw) != sampleGalleryToy {
		t.Fatal("report changed the published toy")
	}
	if rows := g.rows("toys", ""); len(rows) != 1 || rows[0].ID != toy {
		t.Fatalf("delivery changed public visibility: %+v", rows)
	}
}

func TestTelegramReportWithoutRevision(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/sendMessage" || r.FormValue("reply_markup") != "" || !strings.Contains(r.FormValue("text"), "Old report") {
			t.Error("report without a revision should be a plain notice with no actions")
		}
		io.WriteString(w, `{"ok":true,"result":{"message_id":18}}`)
	}))
	defer server.Close()
	m := newTelegramModerator("synthetic", catalogTestModerator)
	m.baseURL = server.URL + "/"
	if err := m.sendReport(t.Context(), &reportNotice{Title: "Old report", ToyID: newID(), Reason: "Broken"}); err != nil {
		t.Fatal(err)
	}
}
