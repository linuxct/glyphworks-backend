package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func takeReviewForTest(t *testing.T, db *sql.DB) reviewNotice {
	t.Helper()
	n, err := nextReview(t.Context(), db)
	if err != nil || n == nil {
		t.Fatalf("expected an unsent submission, got %v, %v", n, err)
	}
	if err := markReviewSent(t.Context(), db, n.ID); err != nil {
		t.Fatal(err)
	}
	return *n
}

func wantReviewDecision(t *testing.T, db *sql.DB, reviewID, decision string, want bool) {
	t.Helper()
	if changed, err := decideReview(t.Context(), db, reviewID, decision); err != nil || changed != want {
		t.Fatalf("decision %s: changed=%v, err=%v, want changed=%v", decision, changed, err, want)
	}
}

func approveNextToy(t *testing.T, db *sql.DB, toyID string) {
	t.Helper()
	n := takeReviewForTest(t, db)
	if n.ToyID != toyID {
		t.Fatalf("review for %s, expected %s", n.ToyID, toyID)
	}
	wantReviewDecision(t, db, n.ID, "approved", true)
}

func wantEmptyOutbox(t *testing.T, db *sql.DB) {
	t.Helper()
	if n, err := nextReview(t.Context(), db); n != nil || err != nil {
		t.Fatalf("unexpected outbox result: %v, %v", n, err)
	}
}

func wantListingStatus(t *testing.T, response []byte, status string) {
	t.Helper()
	var item toyListing
	if err := json.Unmarshal(response, &item); err != nil || item.ModerationStatus != status {
		t.Fatalf("expected %s listing, got %s (%v)", status, response, err)
	}
}

func TestGalleryModerationVisibility(t *testing.T) {
	a := newTestApp(t)
	g := galleryAPI{t, a.handler()}
	owner, other := g.login(), g.login()
	ownerID := g.register(owner, strings.Repeat("B", 24))
	g.register(other, strings.Repeat("C", 24))
	id := newID()
	path := "toys/" + id
	const original = `{"v":1}`
	create := toyBody(id, "Secret toy", "animation", original)
	const same = `{"title":"Secret toy","kind":"animation","toy":{"v":1}}`
	changed := `{"title":"Revised secret","kind":"animation","toy":` + sampleGalleryToy + `}`
	private := func(title, status string) {
		t.Helper()
		for _, query := range []string{"toys", "toys?q=secret&limit=1", "toys?kind=animation"} {
			if rows := g.rows(query, ""); len(rows) != 0 {
				t.Fatalf("%s exposed a %s listing: %+v", query, status, rows)
			}
		}
		for _, token := range []string{"", owner, other} {
			g.call("GET", path, token, "", 404, "not_found")
		}
		g.call("POST", path+"/reports", other, `{"reason":"test"}`, 404, "not_found")
		if rows := g.rows("toys/mine", other); len(rows) != 0 {
			t.Fatalf("foreign mine exposed private listing: %+v", rows)
		}
		if rows := g.rows("toys/mine", owner); len(rows) != 1 || rows[0].ID != id || rows[0].Title != title || rows[0].ModerationStatus != status {
			t.Fatalf("owner did not see %s %s: %+v", title, status, rows)
		}
	}
	wantListingStatus(t, g.call("POST", "toys", owner, create, 201, ""), "pending")
	private("Secret toy", "pending")
	first := takeReviewForTest(t, a.db)
	if first.ToyID != id || first.OwnerID != ownerID || first.Title != "Secret toy" || first.Kind != "animation" || first.Document != original {
		t.Fatalf("incomplete submission: %+v", first)
	}
	wantReviewDecision(t, a.db, first.ID, "approved", true)
	wantReviewDecision(t, a.db, first.ID, "hidden", false)
	wantListingStatus(t, g.call("POST", "toys", owner, create, 200, ""), "approved")
	wantListingStatus(t, g.call("PUT", path, owner, same, 200, ""), "approved")
	wantEmptyOutbox(t, a.db)
	if rows := g.rows("toys", ""); len(rows) != 1 || rows[0].ID != id || rows[0].ModerationStatus != "" {
		t.Fatalf("unexpected accepted public listing: %+v", rows)
	}
	if doc := g.call("GET", path, "", "", 200, ""); string(doc) != original {
		t.Fatalf("accepted bytes changed: %s", doc)
	}
	wantListingStatus(t, g.call("PUT", path, owner, changed, 200, ""), "pending")
	private("Revised secret", "pending")
	wantReviewDecision(t, a.db, first.ID, "approved", false)
	second := takeReviewForTest(t, a.db)
	if second.ID == first.ID || second.Document != sampleGalleryToy || second.Title != "Revised secret" {
		t.Fatalf("not the revised submission: %+v", second)
	}
	wantReviewDecision(t, a.db, second.ID, "hidden", true)
	wantReviewDecision(t, a.db, second.ID, "approved", false)
	wantListingStatus(t, g.call("PUT", path, owner, changed, 200, ""), "hidden")
	wantListingStatus(t, g.call("POST", "toys", owner, toyBody(id, "Revised secret", "animation", sampleGalleryToy), 200, ""), "hidden")
	wantEmptyOutbox(t, a.db)
	private("Revised secret", "hidden")

	// Operator review of hidden and approved toys never deletes the bytes or
	// reuses old buttons. It withdraws previously approved bytes immediately.
	for _, previous := range []string{"hidden", "approved"} {
		if err := requestReview(t.Context(), a.db, id); err != nil {
			t.Fatal(err)
		}
		private("Revised secret", "pending")
		wantReviewDecision(t, a.db, second.ID, "approved", false)
		second = takeReviewForTest(t, a.db)
		if second.Document != sampleGalleryToy || second.Title != "Revised secret" {
			t.Fatalf("lost %s submission: %+v", previous, second)
		}
		wantReviewDecision(t, a.db, second.ID, "approved", true)
		if doc := g.call("GET", path, "", "", 200, ""); string(doc) != sampleGalleryToy {
			t.Fatalf("lost document after %s re-review: %s", previous, doc)
		}
	}
	// Keeping the approved title must not make changed document bytes public.
	wantListingStatus(t, g.call("PUT", path, owner, `{"title":"Revised secret","kind":"animation","toy":{"v":1}}`, 200, ""), "pending")
	private("Revised secret", "pending")
	if err := requestReview(t.Context(), a.db, newID()); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("re-review of missing toy: %v", err)
	}
}

func TestGalleryModerationWithdrawnOutboxSurvivesRestart(t *testing.T) {
	file := filepath.Join(t.TempDir(), "gallery.db")
	a := openGalleryAt(t, file)
	g := galleryAPI{t, a.handler()}
	first, next := g.login(), g.login()
	one, two := g.register(first, strings.Repeat("D", 24)), g.register(next, strings.Repeat("E", 24))
	id := newID()
	path := "toys/" + id
	const doc = `{"v":1}`
	g.call("POST", "toys", first, toyBody(id, "Original", "toy", doc), 201, "")
	g.call("PUT", path, first, `{"title":"Edited","kind":"toy","toy":`+sampleGalleryToy+`}`, 200, "")
	inFlight, err := nextReview(t.Context(), a.db)
	if err != nil || inFlight == nil {
		t.Fatal("missing original notice", err)
	}
	wantReviewDecision(t, a.db, inFlight.ID, "approved", false) // Superseded, not yet deleted.
	g.call("DELETE", path, first, "", 204, "")
	g.call("GET", path, "", "", 404, "not_found")
	g.call("POST", "toys", next, toyBody(id, "Original", "toy", doc), 201, "")
	if err := a.db.Close(); err != nil {
		t.Fatal(err)
	}
	a = openGalleryAt(t, file)
	g.h = a.handler()
	original := takeReviewForTest(t, a.db)
	if original != *inFlight || original.OwnerID != one || original.Document != doc || original.Title != "Original" {
		t.Fatalf("unacknowledged original did not redeliver: %+v", original)
	}
	if err := markReviewSent(t.Context(), a.db, original.ID); err != nil {
		t.Fatal(err)
	}
	edited := takeReviewForTest(t, a.db)
	if edited.ID == original.ID || edited.ToyID != id || edited.OwnerID != one || edited.Title != "Edited" || edited.Document != sampleGalleryToy {
		t.Fatalf("withdrawn edit was not preserved: %+v", edited)
	}
	for _, stale := range []string{original.ID, edited.ID} {
		wantReviewDecision(t, a.db, stale, "approved", false)
		wantReviewDecision(t, a.db, stale, "hidden", false)
	}
	g.call("GET", path, "", "", 404, "not_found")
	replacement := takeReviewForTest(t, a.db)
	if replacement.OwnerID != two || replacement.Document != doc || replacement.Title != "Original" || replacement.ToyID != id {
		t.Fatalf("wrong replacement: %+v", replacement)
	}
	wantReviewDecision(t, a.db, replacement.ID, "approved", true)
	wantEmptyOutbox(t, a.db)
	g.call("GET", path, "", "", 200, "")
}

func TestGalleryModerationMigration(t *testing.T) {
	file := filepath.Join(t.TempDir(), "v1.db")
	legacy, err := sql.Open("sqlite", file)
	if err != nil {
		t.Fatal(err)
	}
	defer legacy.Close()
	if _, err := legacy.Exec(authSchema + toySchema + "PRAGMA user_version=1;"); err != nil {
		t.Fatal(err)
	}
	g := galleryAPI{t, (&app{db: legacy}).handler()}
	token := g.login()
	owner := g.register(token, strings.Repeat("F", 24))
	ids := []string{newID(), newID()}
	for i, id := range ids {
		if _, err := legacy.Exec(`INSERT INTO toys(id,user_id,title,kind,toy,created_at) VALUES(?,?,'Legacy','toy',?,?)`, id, owner, sampleGalleryToy, i); err != nil {
			t.Fatal(err)
		}
	}
	for range 5 {
		if _, err := legacy.Exec(`INSERT INTO toy_creations(user_id,created_at) VALUES(?,unixepoch())`, owner); err != nil {
			t.Fatal(err)
		}
	}
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}
	a := openGalleryAt(t, file)
	g.h = a.handler()
	if rows := g.rows("toys?q=Legacy", ""); len(rows) != 0 {
		t.Fatalf("migration exposed existing publications: %+v", rows)
	}
	if rows := g.rows("toys/mine", token); len(rows) != 2 || rows[0].ModerationStatus != "pending" || rows[1].ModerationStatus != "pending" {
		t.Fatalf("migration lost owner metadata: %+v", rows)
	}
	g.call("POST", "toys", token, toyBody(newID(), "Over quota", "toy", sampleGalleryToy), 429, "limit")
	for i, id := range ids {
		g.call("GET", "toys/"+id, "", "", 404, "not_found")
		n := takeReviewForTest(t, a.db)
		if n.ToyID != id || n.OwnerID != owner || n.Title != "Legacy" || n.Kind != "toy" || n.Document != sampleGalleryToy {
			t.Fatalf("bad migration snapshot: %+v", n)
		}
		wantReviewDecision(t, a.db, n.ID, []string{"approved", "hidden"}[i], true)
	}
	if err := a.db.Close(); err != nil {
		t.Fatal(err)
	}
	a = openGalleryAt(t, file)
	g.h = a.handler()
	wantEmptyOutbox(t, a.db)
	g.call("GET", "toys/"+ids[0], "", "", 200, "")
	g.call("GET", "toys/"+ids[1], "", "", 404, "not_found")
	if rows := g.rows("toys/mine", token); len(rows) != 2 || rows[0].ID != ids[1] || rows[0].ModerationStatus != "hidden" {
		t.Fatalf("hidden decision did not persist: %+v", rows)
	}
}

func TestGalleryModerationEditQuotaAndRollback(t *testing.T) {
	file := filepath.Join(t.TempDir(), "gallery.db")
	a := openGalleryAt(t, file)
	g := galleryAPI{t, a.handler()}
	owner := g.login()
	g.register(owner, strings.Repeat("G", 24))
	id := newID()
	path := "toys/" + id
	create := toyBody(id, "Original", "toy", sampleGalleryToy)
	g.call("POST", "toys", owner, create, 201, "")
	approveNextToy(t, a.db, id)
	edit := func(i int) string { return fmt.Sprintf(`{"title":"Revision %d","kind":"toy","toy":{"v":1}}`, i) }
	if _, err := a.db.Exec(`CREATE TRIGGER reject_notice BEFORE INSERT ON review_outbox BEGIN SELECT RAISE(ABORT,'write failure'); END`); err != nil {
		t.Fatal(err)
	}
	g.call("PUT", path, owner, edit(1), 500, "internal")
	if raw := g.call("GET", path, "", "", 200, ""); string(raw) != sampleGalleryToy {
		t.Fatalf("failed enqueue changed approved content: %s", raw)
	}
	if _, err := a.db.Exec(`DROP TRIGGER reject_notice`); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 5; i++ {
		wantListingStatus(t, g.call("PUT", path, owner, edit(i), 200, ""), "pending")
		wantListingStatus(t, g.call("PUT", path, owner, edit(i), 200, ""), "pending")
		approveNextToy(t, a.db, id)
		wantEmptyOutbox(t, a.db)
	}
	if err := a.db.Close(); err != nil {
		t.Fatal(err)
	}
	a = openGalleryAt(t, file)
	g.h = a.handler()
	g.call("PUT", path, owner, edit(6), 429, "limit")
	wantListingStatus(t, g.call("PUT", path, owner, edit(5), 200, ""), "approved")
	wantEmptyOutbox(t, a.db)
	g.call("DELETE", path, owner, "", 204, "")
	g.call("POST", "toys", owner, create, 201, "") // Creates have their own quota.
	approveNextToy(t, a.db, id)
	g.call("PUT", path, owner, edit(6), 429, "limit") // Withdrawal doesn't refund edits.
	if _, err := a.db.Exec(`UPDATE toy_submissions SET created_at=? WHERE rowid=(SELECT min(rowid) FROM toy_submissions WHERE is_edit=1)`, time.Now().Add(-25*time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	wantListingStatus(t, g.call("PUT", path, owner, edit(6), 200, ""), "pending")
	g.call("PUT", path, owner, edit(7), 429, "limit")
}
