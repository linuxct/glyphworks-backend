package main

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
)

func pendingReport(t *testing.T, db *sql.DB) reportNotice {
	t.Helper()
	n, err := nextReport(t.Context(), db)
	if err != nil || n == nil || n.ID == "" {
		t.Fatalf("expected a pending report, got %+v, %v", n, err)
	}
	return *n
}

func acknowledgeReport(t *testing.T, db *sql.DB, n reportNotice) {
	t.Helper()
	if err := markReportSent(t.Context(), db, n.ID); err != nil {
		t.Fatal(err)
	}
}

func wantNoPendingReport(t *testing.T, db *sql.DB) {
	t.Helper()
	if n, err := nextReport(t.Context(), db); err != nil || n != nil {
		t.Fatalf("expected no pending reports, got %+v, %v", n, err)
	}
}

func TestReportQueueMigrationAndOldWriter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v3.db")
	old, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	_, err = old.Exec(authSchema + toySchema + moderationSchema + sourceSchema + catalogSchema + `
PRAGMA user_version=3;
INSERT INTO owners(id,recovery_hash) VALUES('owner',X'00');
INSERT INTO accounts(id) VALUES('a'),('b'),('c');
INSERT INTO toys(id,user_id,title,kind,toy,created_at,review_id,moderation_status)
VALUES('listing','owner','Current','toy','{}',1,'current-revision','approved');
INSERT INTO reports(toy_id,reporter_id,reason,created_at)
VALUES('listing','b','legacy second',20),('listing','a','legacy first',10);`)
	if err != nil {
		t.Fatal(err)
	}
	a := openGalleryAt(t, path)
	// Use the original connection and insertion contract while the new server is running.
	if _, err := old.Exec(`INSERT INTO reports(toy_id,reporter_id,reason,created_at) VALUES('listing','c','new',30)`); err != nil {
		t.Fatal(err)
	}
	first := pendingReport(t, a.db)
	if first.ToyID != "listing" || first.Title != "Current" || first.Reason != "legacy first" || first.ReviewID != "" {
		t.Fatalf("unexpected legacy snapshot: %+v", first)
	}
	acknowledgeReport(t, a.db, first)
	second := pendingReport(t, a.db)
	if second.ID == first.ID || second.Reason != "legacy second" || second.ReviewID != "" {
		t.Fatalf("second legacy report missing or linked to an uncertain revision: %+v", second)
	}
	if err := a.db.Close(); err != nil {
		t.Fatal(err)
	}
	a = openGalleryAt(t, path)
	if got := pendingReport(t, a.db); got != second {
		t.Fatalf("restart changed pending report: %+v, want %+v", got, second)
	}
	acknowledgeReport(t, a.db, second)
	n := pendingReport(t, a.db)
	if n.ToyID != "listing" || n.Title != "Current" || n.Reason != "new" || n.ReviewID != "current-revision" {
		t.Fatalf("old writer missed the current snapshot: %+v", n)
	}
	acknowledgeReport(t, a.db, n)
	if err := a.db.Close(); err != nil {
		t.Fatal(err)
	}
	a = openGalleryAt(t, path)
	wantNoPendingReport(t, a.db)
	var retained int
	if err := a.db.QueryRow(`SELECT count(*) FROM reports`).Scan(&retained); err != nil || retained != 3 {
		t.Fatalf("acknowledging delivery lost reports: count=%d, err=%v", retained, err)
	}
}

func TestReportQueueAtomicSnapshotsAcrossListingReuse(t *testing.T) {
	a := newTestApp(t)
	g := galleryAPI{t, a.handler()}
	owner, reporter := g.login(), g.login()
	g.register(owner, strings.Repeat("D", 24))
	id := newID()
	path := "toys/" + id
	g.call("POST", "toys", owner, toyBody(id, "Original", "toy", `{"v":1}`), 201, "")
	original := takeReviewForTest(t, a.db)
	wantReviewDecision(t, a.db, original.ID, "approved", true)
	// Rejecting the queue write must also roll back the report (so it can be retried).
	if _, err := a.db.Exec(`CREATE TRIGGER reject_notice BEFORE INSERT ON report_outbox BEGIN SELECT RAISE(ABORT,'write failure'); END`); err != nil {
		t.Fatal(err)
	}
	g.call("POST", path+"/reports", reporter, `{"reason":"failed"}`, 500, "internal")
	if _, err := a.db.Exec(`DROP TRIGGER reject_notice`); err != nil {
		t.Fatal(err)
	}
	g.call("POST", path+"/reports", reporter, `{"reason":"broken"}`, 204, "")
	g.call("POST", path+"/reports", reporter, `{"reason":"duplicate"}`, 409, "already_reported")
	g.call("PUT", path, owner, `{"title":"Edited","kind":"toy","toy":{"v":1}}`, 200, "")
	edited := takeReviewForTest(t, a.db)
	wantReviewDecision(t, a.db, edited.ID, "approved", true)
	g.call("DELETE", path, owner, "", 204, "")
	g.call("POST", "toys", owner, toyBody(id, "Replacement", "toy", `{"v":1}`), 201, "")
	replacement := takeReviewForTest(t, a.db)
	wantReviewDecision(t, a.db, replacement.ID, "approved", true)
	g.call("POST", path+"/reports", reporter, `{"reason":"broken again"}`, 204, "")
	first := pendingReport(t, a.db)
	if first.Title != "Original" || first.ReviewID != original.ID || first.Reason != "broken" || first.ToyID != id {
		t.Fatalf("report no longer identifies original revision: %+v", first)
	}
	acknowledgeReport(t, a.db, first)
	acknowledgeReport(t, a.db, first) // Repeated acknowledgement cannot remove a new delivery.
	second := pendingReport(t, a.db)
	if second.ID == first.ID || second.Title != "Replacement" || second.ReviewID != replacement.ID || second.Reason != "broken again" || second.ToyID != id {
		t.Fatalf("unexpected replacement report: %+v", second)
	}
	acknowledgeReport(t, a.db, second)
	wantNoPendingReport(t, a.db)
}

func TestReportQueueOperatorPurgeOnlyCurrentLifetime(t *testing.T) {
	a := newTestApp(t)
	g := galleryAPI{t, a.handler()}
	owner, reporter := g.login(), g.login()
	g.register(owner, strings.Repeat("E", 24))
	id := newID()
	path := "toys/" + id
	publishAndReport := func(title string) string {
		t.Helper()
		g.call("POST", "toys", owner, toyBody(id, title, "toy", `{"v":1}`), 201, "")
		n := takeReviewForTest(t, a.db)
		wantReviewDecision(t, a.db, n.ID, "approved", true)
		g.call("POST", path+"/reports", reporter, `{"reason":"broken"}`, 204, "")
		return n.ID
	}
	withdrawn := publishAndReport("Old")
	g.call("DELETE", path, owner, "", 204, "")
	current := publishAndReport("New")
	if changed, err := catalogChange(t.Context(), a.db, current, "approved", "delete"); err != nil || !changed {
		t.Fatalf("catalog deletion: changed=%v, err=%v", changed, err)
	}
	n := pendingReport(t, a.db)
	if n.ReviewID != withdrawn || n.Title != "Old" {
		t.Fatalf("deleting replacement removed or misattributed the previous notice: %+v", n)
	}
	acknowledgeReport(t, a.db, n)
	wantNoPendingReport(t, a.db)
}
