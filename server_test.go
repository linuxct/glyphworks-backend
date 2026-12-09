package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func newTestApp(t *testing.T) *app {
	t.Helper()
	return openGalleryAt(t, filepath.Join(t.TempDir(), "gallery.db"))
}

func openGalleryAt(t *testing.T, path string) *app {
	t.Helper()
	db, err := openDB(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return &app{db: db}
}

// Exercise the operator commands against data created by the public API, not a second schema fixture.
func TestBackupAndModeration(t *testing.T) {
	a := newTestApp(t)
	handler := a.handler()
	call := func(method, path, token, body string, want int) []byte {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		if body != "" {
			r.Header.Set("Content-Type", "application/json")
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body.String())
		}
		return w.Body.Bytes()
	}
	call("GET", "/readyz", "", "", 204)
	var session struct {
		Token string `json:"access_token"`
	}
	if err := json.Unmarshal(call("POST", "/v1/sessions", "", "{}", 201), &session); err != nil {
		t.Fatal(err)
	}
	call("POST", "/v1/owner/register", session.Token, `{"code":"ABCDEFGHJKLMNPQRSTUVWXYZ"}`, 200)
	id := newID()
	call("POST", "/v1/toys", session.Token, `{"id":"`+id+`","kind":"toy","title":"Morning","toy":{"v":1}}`, 201)
	approveNextToy(t, a.db, id)
	var reporter struct {
		Token string `json:"access_token"`
	}
	if err := json.Unmarshal(call("POST", "/v1/sessions", "", "{}", 201), &reporter); err != nil {
		t.Fatal(err)
	}
	call("POST", "/v1/toys/"+id+"/reports", reporter.Token, `{"reason":"broken"}`, 204)
	copyPath := filepath.Join(t.TempDir(), "copy.db")
	if err := backup(a.db, copyPath); err != nil {
		t.Fatal(err)
	}
	if err := backup(a.db, copyPath); err == nil {
		t.Fatal("overwrote a backup")
	}
	copyDB, err := openDB(copyPath)
	if err != nil {
		t.Fatal(err)
	}
	defer copyDB.Close()
	var records bytes.Buffer
	if err := listReports(copyDB, &records); err != nil {
		t.Fatal(err)
	}
	var entry struct {
		ToyID  string `json:"toy_id"`
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal(records.Bytes(), &entry); err != nil || entry.ToyID != id || entry.Reason != "broken" {
		t.Fatalf("report not restored: %v %v", entry, err)
	}
	t.Setenv("GALLERY_DB", copyPath)
	if err := run([]string{"remove", id}); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"remove", id}); err == nil {
		t.Fatal("reported a second removal")
	}
	records.Reset()
	if err := listReports(copyDB, &records); err != nil || records.Len() != 0 {
		t.Fatal("report survived removal", err)
	}
	wantNoPendingReport(t, copyDB)
	// The independent source gallery was not changed by moderation of its restored backup.
	call(http.MethodGet, "/v1/toys/"+id, "", "", 200)
}
