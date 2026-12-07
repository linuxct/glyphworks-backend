package main

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestCatalogKeysetPages(t *testing.T) {
	a := newTestApp(t)
	g := galleryAPI{t, a.handler()}
	tokens := []string{g.login(), g.login()}
	owners := []string{g.register(tokens[0], strings.Repeat("B", 24)), g.register(tokens[1], strings.Repeat("C", 24))}
	const count = 7
	var want [count]catalogToy
	for i := count - 1; i >= 0; i-- {
		id := fmt.Sprintf("00000000-0000-4000-8000-%012d", i+1)
		title := fmt.Sprintf("Toy %d", i)
		g.call("POST", "toys", tokens[i%2], toyBody(id, title, "toy", `{"v":1}`), 201, "")
		n := takeReviewForTest(t, a.db)
		status := []string{"pending", "approved", "hidden"}[i%3]
		if status != "pending" {
			wantReviewDecision(t, a.db, n.ID, status, true)
		}
		want[i] = catalogToy{ID: id, ReviewID: n.ID, Title: title, Kind: "toy", Owner: owners[i%2], Status: status}
	}
	page := func(filter, after string, items []catalogToy, more bool) {
		t.Helper()
		got, err := catalogPage(t.Context(), a.db, filter, after)
		if err != nil || got.more != more || !slices.Equal(got.items, items) {
			t.Fatalf("%s after %q: %+v, err=%v; want %+v, more=%v", filter, after, got, err, items, more)
		}
	}
	page("all", "", want[:6], true)
	page("all", want[0].ID, want[1:], false) // An exactly full last page has no successor.
	page("approved", want[1].ID, []catalogToy{want[4]}, false)
	// A previously issued cursor still works after its row disappears.
	g.call("DELETE", "toys/"+want[5].ID, tokens[5%2], "", 204, "")
	page("all", want[5].ID, want[6:], false)
	page("all", want[6].ID, nil, false)
}

func TestCatalogChangesVisibilityAndPurgesDeletedToy(t *testing.T) {
	a := newTestApp(t)
	g := galleryAPI{t, a.handler()}
	owner, reporter := g.login(), g.login()
	ownerID := g.register(owner, strings.Repeat("D", 24))
	id := newID()
	path := "toys/" + id
	ctx := t.Context()
	change := func(review, status, action string, want bool) {
		t.Helper()
		got, err := catalogChange(ctx, a.db, review, status, action)
		if err != nil || got != want {
			t.Fatalf("%s from %s: changed=%v, err=%v; want changed=%v", action, status, got, err, want)
		}
	}
	gone := func(review string) {
		t.Helper()
		if _, err := catalogItem(ctx, a.db, review); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("retrieved obsolete review %s: %v", review, err)
		}
	}
	public := func(doc string) {
		t.Helper()
		if rows := g.rows("toys", ""); len(rows) != 1 || rows[0].ID != id {
			t.Fatalf("wrong public catalog: %+v", rows)
		}
		if raw := g.call("GET", path, "", "", 200, ""); string(raw) != doc {
			t.Fatalf("wrong public document: %s", raw)
		}
	}
	private := func() {
		t.Helper()
		if rows := g.rows("toys", ""); len(rows) != 0 {
			t.Fatalf("exposed private listing: %+v", rows)
		}
		g.call("GET", path, owner, "", 404, "not_found")
	}

	const original = `{"v":1}`
	g.call("POST", "toys", owner, toyBody(id, "Original", "animation", original), 201, "")
	first, err := nextReview(ctx, a.db) // Leave both the original and the edit queued.
	if err != nil || first == nil {
		t.Fatal("original notice:", first, err)
	}
	change(first.ID, "pending", "enable", true)
	public(original)
	g.call("POST", path+"/reports", reporter, `{"reason":"broken"}`, 204, "")
	change(first.ID, "pending", "disable", false)
	change(first.ID, "approved", "disable", true)
	private()
	if rows := g.rows("toys/mine", owner); len(rows) != 1 || rows[0].ModerationStatus != "hidden" {
		t.Fatalf("hidden toy missing from owner's list: %+v", rows)
	}
	change(first.ID, "approved", "delete", false)
	change(first.ID, "hidden", "enable", true)
	public(original)

	g.call("PUT", path, owner, `{"title":"Edit","kind":"animation","toy":`+sampleGalleryToy+`}`, 200, "")
	private()
	gone(first.ID)
	for _, action := range []string{"enable", "disable", "delete"} {
		change(first.ID, "pending", action, false)
	}
	page, err := catalogPage(ctx, a.db, "all", "")
	if err != nil || len(page.items) != 1 {
		t.Fatalf("current revision missing: %+v (%v)", page, err)
	}
	review := page.items[0].ReviewID
	item, err := catalogItem(ctx, a.db, review)
	want := catalogToy{ID: id, ReviewID: review, Title: "Edit", Kind: "animation", Owner: ownerID, Status: "pending"}
	if err != nil || item != want {
		t.Fatalf("current item: %+v (%v), want %+v", item, err, want)
	}
	change(review, "pending", "disable", true)
	wantReviewDecision(t, a.db, review, "approved", false)
	change(review, "hidden", "enable", true)
	public(sampleGalleryToy)

	other := newID()
	g.call("POST", "toys", owner, toyBody(other, "Keep", "toy", original), 201, "")
	// A failure purging snapshots must not commit deletion of the toy or its reports.
	if _, err := a.db.Exec(`CREATE TRIGGER reject_purge BEFORE DELETE ON review_outbox BEGIN SELECT RAISE(ABORT,'disk write failure'); END`); err != nil {
		t.Fatal(err)
	}
	if changed, err := catalogChange(ctx, a.db, review, "approved", "delete"); changed || err == nil {
		t.Fatalf("failed purge: changed=%v, err=%v", changed, err)
	}
	public(sampleGalleryToy)
	g.call("POST", path+"/reports", reporter, `{"reason":"broken"}`, 409, "already_reported")
	if _, err := a.db.Exec(`DROP TRIGGER reject_purge`); err != nil {
		t.Fatal(err)
	}
	change(review, "approved", "delete", true)
	change(review, "approved", "delete", false)
	gone(review)
	private()
	if rows := g.rows("toys/mine", owner); len(rows) != 1 || rows[0].ID != other {
		t.Fatalf("wrong owner catalog after removal: %+v", rows)
	}
	if notice := takeReviewForTest(t, a.db); notice.ToyID != other {
		t.Fatalf("deleted document retained in outbox: %+v", notice)
	}
	wantEmptyOutbox(t, a.db)
	var reports, creates, edits int
	err = a.db.QueryRow(`SELECT (SELECT count(*) FROM reports WHERE toy_id=?),count(*) FILTER(WHERE is_edit=0),count(*) FILTER(WHERE is_edit=1) FROM toy_submissions WHERE user_id=?`, id, ownerID).Scan(&reports, &creates, &edits)
	if err != nil || reports != 0 || creates != 2 || edits != 1 {
		t.Fatalf("after removal: reports=%d creates=%d edits=%d err=%v", reports, creates, edits, err)
	}
}

func TestCatalogDeleteRacingUploadDecision(t *testing.T) {
	a := newTestApp(t)
	g := galleryAPI{t, a.handler()}
	owner := g.login()
	g.register(owner, strings.Repeat("E", 24))
	id := newID()
	g.call("POST", "toys", owner, toyBody(id, "Race", "toy", `{"v":1}`), 201, "")
	n := takeReviewForTest(t, a.db)
	ctx := t.Context()
	type result struct {
		changed bool
		err     error
	}
	accept := make(chan result, 1)
	go func() {
		changed, err := decideReview(ctx, a.db, n.ID, "approved")
		accept <- result{changed, err}
	}()
	deleted, err := catalogChange(ctx, a.db, n.ID, "pending", "delete")
	accepted := <-accept
	if err != nil || accepted.err != nil || deleted == accepted.changed {
		t.Fatalf("expected one winner: delete=(%v, %v), approve=(%v, %v)", deleted, err, accepted.changed, accepted.err)
	}
	if deleted {
		g.call("GET", "toys/"+id, "", "", 404, "not_found")
	} else {
		g.call("GET", "toys/"+id, "", "", 200, "")
	}
}
