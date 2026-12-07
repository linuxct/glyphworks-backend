package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

type galleryAPI struct {
	t *testing.T
	h http.Handler
}

func (g galleryAPI) request(method, path, token, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "/v1/"+path, strings.NewReader(body))
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	w := httptest.NewRecorder()
	g.h.ServeHTTP(w, r)
	return w
}

func (g galleryAPI) call(method, path, token, body string, status int, code string) []byte {
	g.t.Helper()
	w := g.request(method, path, token, body)
	if w.Code != status {
		g.t.Fatalf("%s %s: got %d %s, want %d", method, path, w.Code, w.Body, status)
	}
	if code != "" {
		var p struct{ Code string }
		if err := json.Unmarshal(w.Body.Bytes(), &p); err != nil || p.Code != code {
			g.t.Fatalf("%s %s: got %q, want error %s", method, path, w.Body, code)
		}
	}
	return w.Body.Bytes()
}

func (g galleryAPI) login() string {
	g.t.Helper()
	var s struct {
		Token string `json:"access_token"`
	}
	if err := json.Unmarshal(g.call("POST", "sessions", "", `{}`, 201, ""), &s); err != nil || s.Token == "" {
		g.t.Fatal("session missing bearer", err)
	}
	return s.Token
}

func (g galleryAPI) register(token, code string) string {
	g.t.Helper()
	var owner string
	if err := json.Unmarshal(g.call("POST", "owner/register", token, `{"code":"`+code+`"}`, 200, ""), &owner); err != nil || !validID(owner) {
		g.t.Fatal("registration missing owner", err)
	}
	return owner
}

func (g galleryAPI) rows(path, token string) []toyListing {
	g.t.Helper()
	var rows []toyListing
	if err := json.Unmarshal(g.call("GET", path, token, "", 200, ""), &rows); err != nil || rows == nil {
		g.t.Fatal("expected JSON listing array", err)
	}
	return rows
}

func toyBody(id, title, kind, toy string) string {
	return fmt.Sprintf(`{"id":%q,"title":%q,"kind":%q,"toy":%s}`, id, title, kind, toy)
}

const sampleGalleryToy = `{"v":1,"author":"Artwork credit","modified":1,"framedata":{"a":{"pixels":[0,168],"brightness":{"default":10,"42":[0]}}},"animation":{"run":{"frames":["a","a"],"dif":0.125,"loop":false}},"code":"opaque"}`

func TestGalleryAccessAndRecovery(t *testing.T) {
	a := newTestApp(t)
	g := galleryAPI{t, a.handler()}
	id := newID()
	path := "toys/" + id
	create := toyBody(id, "Cat", "toy", sampleGalleryToy)
	update := `{"title":"New cat","kind":"toy","toy":{"v":1}}`
	g.call("GET", "toys/mine", "", "", 401, "unauthorized")
	g.call("POST", "toys", "", create, 401, "unauthorized")
	g.call("PUT", path, "", update, 401, "unauthorized")
	g.call("DELETE", path, "", "", 401, "unauthorized")
	if rows := g.rows("toys", ""); len(rows) != 0 {
		t.Fatal(rows)
	}
	publisher := g.login()
	g.call("POST", "toys", publisher, create, 403, "forbidden")
	const recovery = "ABCDEFGHJKLMNPQRSTUVWXYZ"
	owner := g.register(publisher, recovery)
	g.call("POST", "toys", publisher, create, 201, "")
	approveNextToy(t, a.db, id)
	if rows := g.rows("toys", ""); len(rows) != 1 || rows[0].ID != id || rows[0].UserID != owner || rows[0].Author != "" || rows[0].Title != "Cat" || rows[0].Kind != "toy" {
		t.Fatalf("bad public listing: %+v", rows)
	} else if stamp, err := time.Parse(time.RFC3339, rows[0].CreatedAt); err != nil || stamp.Location() != time.UTC {
		t.Fatalf("expected UTC timestamp, got %q", rows[0].CreatedAt)
	}
	g.call("PUT", "profile", publisher, `{"username":"CatArtist"}`, 200, "")
	if rows := g.rows("toys/mine", publisher); len(rows) != 1 || rows[0].Author != "CatArtist" {
		t.Fatalf("not the registered byline: %+v", rows)
	}
	foreign := g.login()
	g.register(foreign, strings.Repeat("B", 24))
	g.call("POST", "toys", foreign, create, 409, "conflict")
	g.call("POST", "toys", publisher, create, 200, "")
	g.call("POST", "toys", publisher, toyBody(id, "Changed", "toy", sampleGalleryToy), 409, "conflict")
	g.call("POST", "toys", publisher, toyBody(id, "Cat", "toy", `{"v":1}`), 409, "conflict")
	g.call("PUT", path, foreign, update, 403, "forbidden")
	g.call("DELETE", path, foreign, "", 403, "forbidden")
	g.call("PUT", path, publisher, strings.Replace(update, `"kind":"toy"`, `"kind":"animation"`, 1), 409, "conflict")
	if rows := g.rows("toys/mine", foreign); len(rows) != 0 {
		t.Fatalf("foreign mine: %+v", rows)
	}
	if raw := g.call("GET", path, "", "", 200, ""); string(raw) != sampleGalleryToy {
		t.Fatalf("collision/foreign write changed toy: %s", raw)
	}
	// The old bearer remains a valid login, but all subsequent mutations must
	// use the current owner link, not the one cached when the session was issued.
	g.call("POST", "owner/claim", foreign, `{"code":"`+recovery+`"}`, 200, "")
	g.call("PUT", path, publisher, update, 403, "forbidden")
	g.call("DELETE", path, publisher, "", 403, "forbidden")
	g.call("POST", "toys", publisher, create, 403, "forbidden")
	g.call("PUT", path, foreign, update, 200, "")
	approveNextToy(t, a.db, id)
	if rows := g.rows("toys/mine", foreign); len(rows) != 1 || rows[0].Title != "New cat" || rows[0].UserID != owner {
		t.Fatalf("updated listing: %+v", rows)
	}
	if raw := g.call("GET", path, "", "", 200, ""); string(raw) != `{"v":1}` {
		t.Fatalf("updated raw: %s", raw)
	}
	g.call("DELETE", path, foreign, "", 204, "")
	g.call("DELETE", path, foreign, "", 204, "")
	g.call("GET", path, "", "", 404, "not_found")
	g.call("PUT", path, foreign, update, 404, "not_found")
}

func TestGallerySearchAndPaging(t *testing.T) {
	a := newTestApp(t)
	g := galleryAPI{t, a.handler()}
	owner := g.login()
	g.register(owner, strings.Repeat("C", 24))
	for i, title := range []string{"Sunrise", "sUn_SEt", "100% sun", "Lunar"} {
		kind := "toy"
		if i == 2 {
			kind = "animation"
		}
		id := fmt.Sprintf("00000000-0000-4000-8000-%012d", i+1)
		g.call("POST", "toys", owner, toyBody(id, title, kind, `{"v":1}`), 201, "")
		approveNextToy(t, a.db, id)
	}
	// This matching row sorts first, but must not consume a page slot.
	g.call("POST", "toys", owner, toyBody("ffffffff-ffff-4fff-8fff-ffffffffffff", "Pending sun", "toy", `{"v":1}`), 201, "")
	// Same-second publishes are common. The id tie-breaker keeps adjacent
	// pages from skipping or repeating a row even when all timestamps match.
	if _, err := a.db.Exec(`UPDATE toys SET created_at=100`); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string][]string{
		"toys?q=SUN&limit=2":            {"100% sun", "sUn_SEt"},
		"toys?q=SUN&limit=2&offset=2":   {"Sunrise"},
		"toys?q=SUN&kind=toy":           {"sUn_SEt", "Sunrise"},
		"toys?q=SUN&kind=animation":     {"100% sun"},
		"toys?q=%25":                    {"100% sun"},
		"toys?q=_":                      {"sUn_SEt"},
		"toys?q=%27%20OR%201%3D1%20--":  {},
		"toys?offset=1000000&limit=101": {},
	} {
		rows := g.rows(path, "")
		var titles []string
		for _, row := range rows {
			titles = append(titles, row.Title)
		}
		if !slices.Equal(titles, want) {
			t.Fatalf("%s: %v, want %v", path, titles, want)
		}
	}
	for _, q := range []string{"limit=0", "limit=102", "limit=3.5", "offset=-1", "kind=something"} {
		g.call("GET", "toys?"+q, "", "", 400, "invalid")
	}
}

func TestGalleryQuotaAndRollback(t *testing.T) {
	a := newTestApp(t)
	g := galleryAPI{t, a.handler()}
	token := g.login()
	g.register(token, strings.Repeat("D", 24))
	// This failure happens after the quota debit. An all-or-nothing publish
	// leaves the account able to publish all five and exposes no partial listing.
	if _, err := a.db.Exec(`CREATE TRIGGER reject_notice BEFORE INSERT ON review_outbox BEGIN SELECT RAISE(ABORT,'disk write failure'); END`); err != nil {
		t.Fatal(err)
	}
	id := newID()
	create := toyBody(id, "Toy", "animation", `{"v":1}`)
	g.call("POST", "toys", token, create, 500, "internal")
	g.call("GET", "toys/"+id, "", "", 404, "not_found")
	if rows := g.rows("toys/mine", token); len(rows) != 0 {
		t.Fatalf("failed enqueue left an owner listing: %+v", rows)
	}
	if _, err := a.db.Exec(`DROP TRIGGER reject_notice`); err != nil {
		t.Fatal(err)
	}
	g.call("POST", "toys", token, create, 201, "")
	for range 4 {
		other := newID()
		g.call("POST", "toys", token, toyBody(other, "Other toy", "toy", `{"v":1}`), 201, "")
		g.call("DELETE", "toys/"+other, token, "", 204, "")
	}
	g.call("POST", "toys", token, create, 200, "")
	g.call("PUT", "toys/"+id, token, `{"title":"Updated","kind":"animation","toy":{"v":1}}`, 200, "")
	g.call("DELETE", "toys/"+id, token, "", 204, "")
	g.call("POST", "toys", token, create, 429, "limit")
	if _, err := a.db.Exec(`UPDATE toy_submissions SET created_at=? WHERE rowid=(SELECT min(rowid) FROM toy_submissions WHERE is_edit=0)`, time.Now().Add(-25*time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	g.call("POST", "toys", token, create, 201, "")
	g.call("POST", "toys", token, toyBody(newID(), "No second slot", "toy", `{"v":1}`), 429, "limit")
}

func TestGalleryConcurrentPublications(t *testing.T) {
	g := galleryAPI{t, newTestApp(t).handler()}
	token := g.login()
	g.register(token, strings.Repeat("E", 24))
	const attempts = 8
	start := make(chan struct{})
	results := make(chan *httptest.ResponseRecorder, attempts)
	for range attempts {
		go func() {
			<-start
			results <- g.request("POST", "toys", token, toyBody(newID(), "Toy", "toy", `{"v":1}`))
		}()
	}
	close(start)
	created := 0
	for range attempts {
		w := <-results
		switch w.Code {
		case 201:
			created++
		case 429:
		default:
			t.Fatalf("unexpected publish status %d %s", w.Code, w.Body)
		}
	}
	if created != 5 || len(g.rows("toys/mine", token)) != 5 {
		t.Fatalf("non-atomic creation quota: %d accepted", created)
	}
}

func TestGalleryReportsAndPersistence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gallery.db")
	a := openGalleryAt(t, path)
	g := galleryAPI{t, a.handler()}
	id, publisher, watcher := newID(), g.login(), g.login()
	g.register(publisher, strings.Repeat("F", 24))
	create := toyBody(id, "Persisted", "toy", sampleGalleryToy)
	g.call("POST", "toys", publisher, create, 201, "")
	approveNextToy(t, a.db, id)
	reports := "toys/" + id + "/reports"
	reason := `{"reason":"broken"}`
	g.call("POST", reports, "", reason, 401, "unauthorized")
	g.call("POST", reports, watcher, `{"reason":"  "}`, 400, "invalid")
	g.call("POST", reports, watcher, `{"reason":"`+strings.Repeat("x", 281)+`"}`, 400, "invalid")
	g.call("POST", "toys/"+newID()+"/reports", watcher, reason, 404, "not_found")
	g.call("POST", reports, watcher, reason, 204, "") // Reporters need not own or publish anything.
	if err := a.db.Close(); err != nil {
		t.Fatal(err)
	}
	a = openGalleryAt(t, path)
	g.h = a.handler()
	if raw := g.call("GET", "toys/"+id, "", "", 200, ""); string(raw) != sampleGalleryToy {
		t.Fatalf("document did not survive reopen: %s", raw)
	}
	g.call("POST", reports, watcher, `{"reason":"other"}`, 409, "already_reported")
	g.call("POST", reports, publisher, reason, 204, "")
	if _, err := a.db.Exec(`CREATE TRIGGER reject_removal AFTER DELETE ON toys BEGIN SELECT RAISE(ABORT,'write failure'); END`); err != nil {
		t.Fatal(err)
	}
	g.call("DELETE", "toys/"+id, publisher, "", 500, "internal")
	g.call("GET", "toys/"+id, "", "", 200, "")
	g.call("POST", reports, watcher, reason, 409, "already_reported")
	if _, err := a.db.Exec(`DROP TRIGGER reject_removal`); err != nil {
		t.Fatal(err)
	}
	g.call("DELETE", "toys/"+id, publisher, "", 204, "")
	g.call("POST", reports, watcher, reason, 404, "not_found")
	g.call("POST", "toys", publisher, create, 201, "")
	approveNextToy(t, a.db, id)
	g.call("POST", reports, watcher, reason, 204, "") // A recreated listing has no stale reports.
}

func TestGalleryToyValidation(t *testing.T) {
	a := newTestApp(t)
	g := galleryAPI{t, a.handler()}
	token := g.login()
	g.register(token, strings.Repeat("G", 24))
	id := newID()
	for _, doc := range []string{
		`null`, `[]`, `{}`, `{"V":1}`, `{"v":"1"}`, `{"v":2}`, `{"v":1,"modified":-1}`, `{"v":1,"code":false}`,
		`{"v":1,"author":"` + strings.Repeat("\U0001D11E", 33) + `"}`, `{"v":1,"framedata":null}`,
		`{"v":1,"framedata":{"bad name":{"pixels":[]}}}`, `{"v":1,"framedata":{"a":{}}}`,
		`{"v":1,"framedata":{"a":{"pixels":[169]}}}`, `{"v":1,"framedata":{"a":{"pixels":[0,0]}}}`,
		`{"v":1,"framedata":{"a":{"pixels":[0],"brightness":{"101":[0]}}}}`,
		`{"v":1,"framedata":{"a":{"pixels":[0],"brightness":{"3":[0],"4":[0]}}}}`,
		`{"v":1,"animation":{"a":{"frames":["missing"],"dif":1}}}`, `{"v":1,"animation":{"a":{"frames":[],"dif":0}}}`,
		`{"v":1,"animation":{"a":{"frames":[],"dif":3601}}}`, `{"v":1,"animation":{"a":{"frames":[],"dif":1,"loop":null}}}`,
	} {
		g.call("POST", "toys", token, toyBody(id, "Toy", "toy", doc), 400, "invalid")
	}
	g.call("POST", "toys", token, toyBody(id, " ", "toy", `{"v":1}`), 400, "invalid")
	g.call("POST", "toys", token, toyBody(id, strings.Repeat("x", 49), "toy", `{"v":1}`), 400, "invalid")
	g.call("POST", "toys", token, toyBody(id, "Toy", "bad", `{"v":1}`), 400, "invalid")
	g.call("POST", "toys", token, toyBody("invalid", "Toy", "toy", `{"v":1}`), 400, "invalid")
	const prefix = `{"v":1,"code":"`
	doc := prefix + strings.Repeat("<", 5120-len(prefix)-2) + `"}`
	g.call("POST", "toys", token, toyBody(id, "Boundary", "toy", doc[:len(doc)-1]+" }"), 400, "invalid")
	g.call("POST", "toys", token, toyBody(id, "Boundary", "toy", doc), 201, "")
	approveNextToy(t, a.db, id)
	if got := g.call("GET", "toys/"+id, "", "", 200, ""); string(got) != doc {
		t.Fatalf("wire length %d, want exact 5120-byte document", len(got))
	}
}
