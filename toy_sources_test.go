package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func sourceToy(id, title, kind, source string) string {
	return fmt.Sprintf(`{"id":%q,"title":%q,"kind":%q,"source_id":%q,"toy":{"v":1}}`, id, title, kind, source)
}

func TestGallerySourceLifetimeAndQuota(t *testing.T) {
	file := filepath.Join(t.TempDir(), "gallery.db")
	a := openGalleryAt(t, file)
	g := galleryAPI{t, a.handler()}
	owner := g.login()
	g.register(owner, strings.Repeat("B", 24))
	id := newID()
	body := sourceToy(id, "Cat", "toy", "local")
	g.call("POST", "toys", owner, body, 201, "")
	mine := g.rows("toys/mine?source_id=local&kind=toy", owner)
	if len(mine) != 1 || mine[0].SourceID != "local" || mine[0].InstanceID == "" {
		t.Fatalf("no source receipt: %+v", mine)
	}
	instance := mine[0].InstanceID
	oldReview := takeReviewForTest(t, a.db)
	if err := a.db.Close(); err != nil {
		t.Fatal(err)
	}
	a = openGalleryAt(t, file)
	g.h = a.handler()
	duplicate := sourceToy(newID(), "Renamed", "toy", "local")
	g.call("POST", "toys", owner, duplicate, 409, "already_shared") // Pending, after restart.
	wantReviewDecision(t, a.db, oldReview.ID, "hidden", true)
	g.call("POST", "toys", owner, duplicate, 409, "already_shared")
	g.call("POST", "toys", owner, body, 200, "") // Exact retry, not a second creation.
	g.call("POST", "toys", owner, sourceToy(newID(), "Cat", "animation", "local"), 201, "")
	g.call("POST", "toys", owner, sourceToy(newID(), "Cat", "toy", "other"), 201, "")
	foreign := g.login()
	g.register(foreign, strings.Repeat("C", 24))
	g.call("POST", "toys", foreign, sourceToy(newID(), "Cat", "toy", "local"), 201, "")

	path := "toys/" + id
	g.call("DELETE", path, owner, "", 204, "")
	g.call("POST", "toys", owner, body, 201, "") // Even a reused remote UUID has a new lifetime.
	mine = g.rows("toys/mine?kind=toy&source_id=local", owner)
	if len(mine) != 1 || mine[0].InstanceID == instance || mine[0].ModerationStatus != "pending" {
		t.Fatalf("replacement inherited old listing: %+v", mine)
	}
	wantReviewDecision(t, a.db, oldReview.ID, "approved", false)
	if changed, err := catalogChange(t.Context(), a.db, oldReview.ID, "hidden", "delete"); err != nil || changed {
		t.Fatalf("stale moderation delete changed=%v err=%v", changed, err)
	}
	if _, err := a.db.Exec(`UPDATE toys SET moderation_status='approved' WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	if got := g.rows("toys", ""); len(got) != 1 || got[0].SourceID != "" {
		t.Fatalf("private source exposed on public listing: %+v", got)
	}
	stale := galleryAPI{t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Set(instanceHeader, instance)
		g.h.ServeHTTP(w, r)
	})}
	stale.call("GET", path, "", "", 404, "not_found")
	stale.call("POST", path+"/reports", foreign, `{"reason":"spam"}`, 404, "not_found")
	stale.call("PUT", path, owner, `{"title":"Old edit","kind":"toy","source_id":"old","toy":{"v":1}}`, 404, "not_found")
	stale.call("DELETE", path, owner, "", 404, "not_found")
	g.call("GET", path, "", "", 200, "")
	g.call("POST", "toys", owner, duplicate, 409, "already_shared") // Approved.
	g.call("DELETE", path, owner, "", 204, "")
	g.call("POST", "toys", owner, body, 201, "") // Fifth create; rejected duplicates spent no slots.
	g.call("DELETE", path, owner, "", 204, "")
	g.call("POST", "toys", owner, body, 429, "limit")
}

func TestGalleryConcurrentSourceCreates(t *testing.T) {
	g := galleryAPI{t, newTestApp(t).handler()}
	token := g.login()
	g.register(token, strings.Repeat("D", 24))
	start := make(chan struct{})
	results := make(chan *httptest.ResponseRecorder, 2)
	for _, title := range []string{"Original", "Renamed"} {
		go func() {
			<-start
			results <- g.request("POST", "toys", token, sourceToy(newID(), title, "toy", "same"))
		}()
	}
	close(start)
	a, b := <-results, <-results
	if b.Code == 201 {
		a, b = b, a
	}
	if a.Code != 201 || b.Code != 409 || !strings.Contains(b.Body.String(), `"already_shared"`) || len(g.rows("toys/mine", token)) != 1 {
		t.Fatalf("non-atomic creates: %d %s, %d %s", a.Code, a.Body, b.Code, b.Body)
	}
}

func TestGalleryExplicitSourceReplacement(t *testing.T) {
	g := galleryAPI{t, newTestApp(t).handler()}
	token := g.login()
	g.register(token, strings.Repeat("E", 24))
	legacy, other := newID(), newID()
	g.call("POST", "toys", token, toyBody(legacy, "Twins", "toy", `{"v":1}`), 201, "")
	g.call("POST", "toys", token, sourceToy(other, "Other", "toy", "other"), 201, "")
	bind := func(source string) string {
		return fmt.Sprintf(`{"title":"Twins","kind":"toy","source_id":%q,"toy":{"v":1}}`, source)
	}
	g.call("PUT", "toys/"+legacy, token, bind("original"), 200, "") // Identical legacy content can acquire a source.
	g.call("POST", "toys", token, sourceToy(newID(), "Renamed", "toy", "original"), 409, "already_shared")
	g.call("PUT", "toys/"+legacy, token, bind("other"), 409, "already_shared")
	g.call("PUT", "toys/"+legacy, token, `{"title":"Renamed","kind":"toy","toy":{"v":1}}`, 200, "") // An old client keeps the link.
	if got := g.rows("toys/mine?source_id=original", token); len(got) != 1 || got[0].ID != legacy || got[0].Title != "Renamed" {
		t.Fatalf("lost original source: %+v", got)
	}
	g.call("PUT", "toys/"+legacy, token, bind("replacement"), 200, "")
	g.call("POST", "toys", token, sourceToy(newID(), "Renamed", "toy", "original"), 201, "")
	g.call("POST", "toys", token, sourceToy(newID(), "Renamed", "toy", "replacement"), 409, "already_shared")
}

func TestGalleryIdentifiableLegacyDuplicate(t *testing.T) {
	g := galleryAPI{t, newTestApp(t).handler()}
	token := g.login()
	g.register(token, strings.Repeat("F", 24))
	const legacyDoc = `{ "v":1, "code":"\u003c", "framedata":{"a":{"pixels":[1,2]}} }`
	old := toyBody(newID(), "Rain", "toy", legacyDoc)
	g.call("POST", "toys", token, old, 201, "")
	g.call("POST", "toys", token, old, 200, "")
	const equivalent = `{"framedata":{"a":{"pixels":[1,2]}},"code":"<","v":1}`
	modern := func(source, doc string) string {
		return strings.Replace(sourceToy(newID(), "Rain", "toy", source), `{"v":1}`, doc, 1)
	}
	g.call("POST", "toys", token, modern("rain", equivalent), 409, "already_shared")
	g.call("POST", "toys", token, toyBody(newID(), "Rain", "toy", equivalent), 409, "already_shared")
	if got := g.rows("toys/mine?source_id=rain", token); len(got) != 0 {
		t.Fatal("duplicate check claimed an unbound legacy listing")
	}
	// Two explicitly distinct files with the same title and this same changed
	// artwork are both legitimate.
	different := strings.Replace(equivalent, "[1,2]", "[2,3]", 1)
	g.call("POST", "toys", token, modern("rain", different), 201, "")
	g.call("POST", "toys", token, modern("another-rain", different), 201, "")
}
