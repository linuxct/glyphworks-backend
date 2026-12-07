package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func identityCall(h http.Handler, method, path, token, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func expectIdentity(t *testing.T, w *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	if w.Code != status {
		t.Fatalf("expected HTTP %d, got %d", status, w.Code)
	}
	if code != "" {
		var p struct{ Code string }
		if err := json.Unmarshal(w.Body.Bytes(), &p); err != nil || p.Code != code {
			t.Fatalf("expected error %q, got %q (%v)", code, p.Code, err)
		}
	}
}

func identitySession(t *testing.T, h http.Handler) sessionReply {
	t.Helper()
	w := identityCall(h, "POST", "/v1/sessions", "", `{}`)
	expectIdentity(t, w, 201, "")
	var s sessionReply
	if err := json.Unmarshal(w.Body.Bytes(), &s); err != nil {
		t.Fatal(err)
	}
	if !validID(s.User.ID) || s.ExpiresIn != 3600 || s.AccessToken == "" || s.RefreshToken == "" || s.AccessToken == s.RefreshToken {
		t.Fatal("incomplete signup response")
	}
	return s
}

func identityScalar(t *testing.T, w *httptest.ResponseRecorder, want string) {
	t.Helper()
	expectIdentity(t, w, 200, "")
	if strings.TrimSpace(w.Body.String()) != want {
		t.Fatalf("expected %s, got %s", want, w.Body)
	}
}

func TestIdentityRecoveryMovesOnlyRequestedOwner(t *testing.T) {
	a := newTestApp(t)
	h := a.handler()
	old, next := identitySession(t, h), identitySession(t, h)
	const codeA = `{"code":"ABCDEFGHJKLMNPQRSTUVWXYZ"}`
	const codeB = `{"code":"ABCDEFGHJKLMNPQRSTUVWXY2"}`
	link := func(action, token, code string) *httptest.ResponseRecorder {
		return identityCall(h, "POST", "/v1/owner/"+action, token, code)
	}
	owner := func(token string) *httptest.ResponseRecorder {
		return identityCall(h, "GET", "/v1/owner", token, "")
	}
	profile := func(token string) *httptest.ResponseRecorder {
		return identityCall(h, "GET", "/v1/profile", token, "")
	}
	set := func(token, name string) *httptest.ResponseRecorder {
		return identityCall(h, "PUT", "/v1/profile", token, `{"username":"`+name+`"}`)
	}
	identityScalar(t, owner(old.AccessToken), "null")
	expectIdentity(t, link("register", "", codeA), 401, "unauthorized")
	expectIdentity(t, link("register", old.AccessToken, `{"code":"000000000000000000000000"}`), 400, "invalid")
	aOwner := link("register", old.AccessToken, codeA)
	expectIdentity(t, aOwner, 200, "")
	var id string
	if err := json.Unmarshal(aOwner.Body.Bytes(), &id); err != nil || !validID(id) {
		t.Fatal("registration did not return an owner UUID")
	}
	aID := strings.TrimSpace(aOwner.Body.String())
	identityScalar(t, link("register", old.AccessToken, codeA), aID)
	expectIdentity(t, link("register", old.AccessToken, codeB), 409, "conflict")
	expectIdentity(t, link("register", next.AccessToken, codeA), 409, "conflict")
	identityScalar(t, owner(next.AccessToken), "null")
	expectIdentity(t, set(old.AccessToken, "Glyph-WorksGallery"), 400, "invalid")
	expectIdentity(t, set(old.AccessToken, "Artist.1"), 200, "")
	toyID := newID()
	expectIdentity(t, identityCall(h, "POST", "/v1/toys", old.AccessToken, `{"id":"`+toyID+`","title":"Sample","kind":"toy","toy":{"v":1}}`), 201, "")
	approveNextToy(t, a.db, toyID)
	bOwner := link("register", next.AccessToken, codeB)
	expectIdentity(t, bOwner, 200, "")
	bID := strings.TrimSpace(bOwner.Body.String())
	expectIdentity(t, set(next.AccessToken, "artist.1"), 409, "name_taken")
	expectIdentity(t, set(next.AccessToken, "Artist.2"), 200, "")
	expectIdentity(t, link("claim", next.AccessToken, `{"code":"ZZZZZZZZZZZZZZZZZZZZZZZZ"}`), 400, "bad_code")
	identityScalar(t, owner(next.AccessToken), bID)
	identityScalar(t, link("claim", next.AccessToken, codeA), aID)
	identityScalar(t, link("claim", next.AccessToken, codeA), aID)
	identityScalar(t, profile(next.AccessToken), `{"username":"Artist.1"}`)
	identityScalar(t, owner(old.AccessToken), "null")
	identityScalar(t, profile(old.AccessToken), `{"username":null}`)
	expectIdentity(t, set(old.AccessToken, "Changed"), 403, "forbidden")
	expectIdentity(t, identityCall(h, "DELETE", "/v1/toys/"+toyID, old.AccessToken, ""), 403, "forbidden")
	expectIdentity(t, link("claim", old.AccessToken, codeA), 429, "too_soon")
	identityScalar(t, link("claim", old.AccessToken, codeB), bID)
	identityScalar(t, profile(old.AccessToken), `{"username":"Artist.2"}`)
	if _, err := a.db.Exec(`UPDATE owners SET claimed_at=unixepoch()-604800 WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	identityScalar(t, link("claim", old.AccessToken, codeA), aID)
	identityScalar(t, owner(next.AccessToken), "null")
	// Losing an owner is not a logout: reports require an account, not an owner.
	report := func(token string) *httptest.ResponseRecorder {
		return identityCall(h, "POST", "/v1/toys/"+toyID+"/reports", token, `{"reason":"broken"}`)
	}
	expectIdentity(t, report(next.AccessToken), 204, "")
	expectIdentity(t, identityCall(h, "DELETE", "/v1/session", next.AccessToken, ""), 204, "")
	expectIdentity(t, report(next.AccessToken), 401, "unauthorized")
}

func TestIdentityCompetingRecoveries(t *testing.T) {
	h := newTestApp(t).handler()
	source, first, second := identitySession(t, h), identitySession(t, h), identitySession(t, h)
	const code = `{"code":"ZZZZZZZZZZZZZZZZZZZZZZZZ"}`
	created := identityCall(h, "POST", "/v1/owner/register", source.AccessToken, code)
	expectIdentity(t, created, 200, "")
	id := strings.TrimSpace(created.Body.String())
	type outcome struct {
		token    string
		response *httptest.ResponseRecorder
	}
	out := make(chan outcome, 2)
	start := make(chan struct{})
	for _, session := range []sessionReply{first, second} {
		go func(token string) {
			<-start
			out <- outcome{token, identityCall(h, "POST", "/v1/owner/claim", token, code)}
		}(session.AccessToken)
	}
	close(start)
	successes := 0
	for range 2 {
		r := <-out
		got := identityCall(h, "GET", "/v1/owner", r.token, "")
		if r.response.Code == 200 {
			successes++
			identityScalar(t, r.response, id)
			identityScalar(t, got, id)
		} else {
			expectIdentity(t, r.response, 429, "too_soon")
			identityScalar(t, got, "null")
		}
	}
	if successes != 1 {
		t.Fatalf("expected one successful claim, got %d", successes)
	}
	identityScalar(t, identityCall(h, "GET", "/v1/owner", source.AccessToken, ""), "null")
}

func TestIdentityRotationExpiryAndRevocation(t *testing.T) {
	a := newTestApp(t)
	h := a.handler()
	initial := identitySession(t, h)
	refresh := func(token string) *httptest.ResponseRecorder {
		return identityCall(h, "POST", "/v1/sessions/refresh", "", `{"refresh_token":"`+token+`"}`)
	}
	owner := func(token string) *httptest.ResponseRecorder {
		return identityCall(h, "GET", "/v1/owner", token, "")
	}
	expectIdentity(t, owner(initial.RefreshToken), 401, "unauthorized")
	expectIdentity(t, refresh(initial.AccessToken), 401, "unauthorized")
	if _, err := a.db.Exec(`UPDATE sessions SET access_expires=unixepoch() WHERE account_id=?`, initial.User.ID); err != nil {
		t.Fatal(err)
	}
	expectIdentity(t, owner(initial.AccessToken), 401, "unauthorized")
	refreshed := refresh(initial.RefreshToken)
	expectIdentity(t, refreshed, 200, "")
	var next sessionReply
	if err := json.Unmarshal(refreshed.Body.Bytes(), &next); err != nil || next.User.ID != initial.User.ID || next.AccessToken == initial.AccessToken || next.RefreshToken == initial.RefreshToken {
		t.Fatal("rotation did not issue fresh credentials for the account")
	}
	expectIdentity(t, refresh(initial.RefreshToken), 401, "unauthorized")
	identityScalar(t, owner(next.AccessToken), "null")
	expectIdentity(t, identityCall(h, "DELETE", "/v1/session", next.AccessToken, ""), 204, "")
	expectIdentity(t, owner(next.AccessToken), 401, "unauthorized")
	expectIdentity(t, refresh(next.RefreshToken), 401, "unauthorized")

	expired := identitySession(t, h)
	if _, err := a.db.Exec(`UPDATE sessions SET refresh_expires=unixepoch() WHERE account_id=?`, expired.User.ID); err != nil {
		t.Fatal(err)
	}
	expectIdentity(t, refresh(expired.RefreshToken), 401, "unauthorized")
	_ = identitySession(t, h)
	var remains bool
	if err := a.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM sessions WHERE account_id=?)`, expired.User.ID).Scan(&remains); err != nil || remains {
		t.Fatalf("expired session not reaped: remains=%v err=%v", remains, err)
	}
}

func TestIdentityCompetingRefreshes(t *testing.T) {
	h := newTestApp(t).handler()
	s := identitySession(t, h)
	start := make(chan struct{})
	out := make(chan *httptest.ResponseRecorder, 2)
	for range 2 {
		go func() {
			<-start
			out <- identityCall(h, "POST", "/v1/sessions/refresh", "", `{"refresh_token":"`+s.RefreshToken+`"}`)
		}()
	}
	close(start)
	successes := 0
	for range 2 {
		w := <-out
		if w.Code == 200 {
			successes++
			var winner sessionReply
			if err := json.Unmarshal(w.Body.Bytes(), &winner); err != nil {
				t.Fatal(err)
			}
			identityScalar(t, identityCall(h, "GET", "/v1/owner", winner.AccessToken, ""), "null")
		} else {
			expectIdentity(t, w, 401, "unauthorized")
		}
	}
	if successes != 1 {
		t.Fatalf("expected one successful refresh, got %d", successes)
	}
	expectIdentity(t, identityCall(h, "GET", "/v1/owner", s.AccessToken, ""), 401, "unauthorized")
}

type identityTransport func(*http.Request) (*http.Response, error)

func (f identityTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestIdentityCaptchaFailsClosed(t *testing.T) {
	a := newTestApp(t)
	a.captchaSecret = "unit-test-secret"
	replyBody := ""
	called := 0
	a.captchaTransport = identityTransport(func(r *http.Request) (*http.Response, error) {
		called++
		if r.URL.String() != turnstileVerifyURL || r.Method != "POST" || r.PostFormValue("secret") != a.captchaSecret || r.PostFormValue("response") != "unit-test-response" {
			t.Fatal("invalid verification request")
		}
		if replyBody == "" {
			return nil, errors.New("unavailable")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(replyBody)), Header: make(http.Header)}, nil
	})
	h := a.handler()
	expectIdentity(t, identityCall(h, "POST", "/v1/sessions", "", `{}`), 403, "captcha")
	if called != 0 {
		t.Fatal("submitted a missing captcha token")
	}
	for _, body := range []string{"", `{"success":false}`, `{"success":true} trailing`, `{}`} {
		replyBody = body
		expectIdentity(t, identityCall(h, "POST", "/v1/sessions", "", `{"captcha_token":"unit-test-response"}`), 403, "captcha")
	}
	var count int
	if err := a.db.QueryRow(`SELECT count(*) FROM accounts`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("failed verification created an account: count=%d err=%v", count, err)
	}
	replyBody = `{"success":true}`
	expectIdentity(t, identityCall(h, "POST", "/v1/sessions", "", `{"captcha_token":"unit-test-response"}`), 201, "")
}

func TestIdentityDailySignupBudget(t *testing.T) {
	a := newTestApp(t)
	h := a.handler()
	if _, err := a.db.Exec(`INSERT INTO signup_quota(singleton,utc_day,used) VALUES(1,unixepoch()/86400,?)`, uncaptchaedDailySignups-1); err != nil {
		t.Fatal(err)
	}
	s := identitySession(t, h)
	expectIdentity(t, identityCall(h, "POST", "/v1/sessions", "", `{}`), 429, "limit")
	expectIdentity(t, identityCall(h, "POST", "/v1/sessions/refresh", "", `{"refresh_token":"`+s.RefreshToken+`"}`), 200, "")
	if _, err := a.db.Exec(`UPDATE signup_quota SET utc_day=utc_day-1`); err != nil {
		t.Fatal(err)
	}
	_ = identitySession(t, h)
}

func TestIdentityMinuteBudgetsAreIndependent(t *testing.T) {
	h := newTestApp(t).handler()
	s := identitySession(t, h)
	for range authAttemptsPerMinute {
		expectIdentity(t, identityCall(h, "POST", "/v1/owner/claim", s.AccessToken, `{"code":"ZZZZZZZZZZZZZZZZZZZZZZZZ"}`), 400, "bad_code")
	}
	expectIdentity(t, identityCall(h, "POST", "/v1/owner/claim", s.AccessToken, `{"code":"ZZZZZZZZZZZZZZZZZZZZZZZZ"}`), 429, "limit")
	// Use invalid requests to exercise the signup attempt limit without provisioning accounts.
	for i := 1; i < authAttemptsPerMinute; i++ {
		expectIdentity(t, identityCall(h, "POST", "/v1/sessions", "", `null`), 400, "invalid")
	}
	expectIdentity(t, identityCall(h, "POST", "/v1/sessions", "", `{}`), 429, "limit")
	identityScalar(t, identityCall(h, "GET", "/v1/owner", s.AccessToken, ""), "null")
}
