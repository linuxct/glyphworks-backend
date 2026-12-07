package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

const authSchema = `
CREATE TABLE IF NOT EXISTS owners (
  id TEXT PRIMARY KEY NOT NULL,
  username TEXT COLLATE NOCASE UNIQUE,
  recovery_hash BLOB NOT NULL UNIQUE,
  claimed_at INTEGER
);
CREATE TABLE IF NOT EXISTS accounts (
  id TEXT PRIMARY KEY NOT NULL,
  owner_id TEXT UNIQUE REFERENCES owners(id)
);
CREATE TABLE IF NOT EXISTS sessions (
  account_id TEXT PRIMARY KEY NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
  access_hash BLOB NOT NULL UNIQUE,
  access_expires INTEGER NOT NULL,
  refresh_hash BLOB NOT NULL UNIQUE,
  refresh_expires INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS sessions_expiring ON sessions(refresh_expires);
CREATE TABLE IF NOT EXISTS signup_quota (
  singleton INTEGER PRIMARY KEY CHECK(singleton=1),
  utc_day INTEGER NOT NULL,
  used INTEGER NOT NULL
);
`

const (
	accessSeconds           = 3600
	refreshSeconds          = 30 * 24 * accessSeconds
	claimCooldown           = 7 * 24 * accessSeconds
	uncaptchaedDailySignups = 500
	authAttemptsPerMinute   = 60
)

// Each operation has one process-wide rolling window, independent of client-supplied
// headers, the number of source addresses, and whether Turnstile is enabled.
// A fixed ring bounds limiter storage even when every request is rejected.
type authRateWindow struct {
	mu    sync.Mutex
	times [authAttemptsPerMinute]time.Time
	next  int
}

func (l *authRateWindow) allow() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if previous := l.times[l.next]; !previous.IsZero() && now.Sub(previous) < time.Minute {
		return false
	}
	l.times[l.next] = now
	l.next = (l.next + 1) % len(l.times)
	return true
}

type authRateLimits struct{ signup, recovery authRateWindow }

const turnstileVerifyURL = "https://challenges.cloudflare.com/turnstile/v0/siteverify"

func (a *app) captchaOK(ctx context.Context, token string) bool {
	if a.captchaSecret == "" {
		return true
	}
	if token == "" || len(token) > 2048 {
		return false
	}
	form := url.Values{"secret": {a.captchaSecret}, "response": {token}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, turnstileVerifyURL, strings.NewReader(form.Encode()))
	if err != nil {
		return false
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	client := http.Client{
		Transport:     a.captchaTransport,
		Timeout:       4 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	res, err := client.Do(req)
	if err != nil {
		return false
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return false
	}
	const maxReply = 8192
	body, err := io.ReadAll(io.LimitReader(res.Body, maxReply+1))
	var verdict struct {
		Success bool `json:"success"`
	}
	return err == nil && len(body) <= maxReply && json.Unmarshal(body, &verdict) == nil && verdict.Success
}

func authDigest(value string) []byte {
	sum := sha256.Sum256([]byte(value))
	return sum[:]
}

func opaqueToken() string {
	var bytes [32]byte
	rand.Read(bytes[:]) // Go 1.25: always fills the buffer or terminates the process.
	return base64.RawURLEncoding.EncodeToString(bytes[:])
}

func bearer(r *http.Request) string {
	if len(r.Header.Values("Authorization")) != 1 {
		return ""
	}
	scheme, value, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || len(value) != 43 {
		return ""
	}
	return value
}

func (a *app) actor(ctx context.Context, q dbtx, r *http.Request) (account string, owner string, err error) {
	token := bearer(r)
	if token == "" {
		return "", "", problem(http.StatusUnauthorized, "unauthorized")
	}
	err = q.QueryRowContext(ctx, `SELECT a.id, coalesce(a.owner_id, '')
		FROM sessions s JOIN accounts a ON a.id=s.account_id
		WHERE s.access_hash=? AND s.access_expires>unixepoch()`, authDigest(token)).Scan(&account, &owner)
	if errors.Is(err, sql.ErrNoRows) {
		err = problem(http.StatusUnauthorized, "unauthorized")
	}
	return
}

type sessionUser struct {
	ID string `json:"id"`
}

type sessionReply struct {
	AccessToken  string      `json:"access_token"`
	RefreshToken string      `json:"refresh_token"`
	ExpiresIn    int         `json:"expires_in"`
	User         sessionUser `json:"user"`
}

func issueSession(ctx context.Context, tx *sql.Tx, account string) (sessionReply, error) {
	s := sessionReply{AccessToken: opaqueToken(), RefreshToken: opaqueToken(), ExpiresIn: accessSeconds, User: sessionUser{ID: account}}
	_, err := tx.ExecContext(ctx, `INSERT INTO sessions(account_id,access_hash,access_expires,refresh_hash,refresh_expires)
		VALUES(?,?,unixepoch()+?,?,unixepoch()+?) ON CONFLICT(account_id) DO UPDATE SET
		access_hash=excluded.access_hash, access_expires=excluded.access_expires,
		refresh_hash=excluded.refresh_hash, refresh_expires=excluded.refresh_expires`,
		account, authDigest(s.AccessToken), accessSeconds, authDigest(s.RefreshToken), refreshSeconds)
	return s, err
}

func (a *app) signup(w http.ResponseWriter, r *http.Request) error {
	if !a.authLimits.signup.allow() {
		return problem(http.StatusTooManyRequests, "limit")
	}
	var input struct {
		CaptchaToken string `json:"captcha_token"`
	}
	if err := readJSON(w, r, &input); err != nil {
		return err
	}
	if !a.captchaOK(r.Context(), input.CaptchaToken) {
		return problem(http.StatusForbidden, "captcha")
	}
	ctx := r.Context()
	var session sessionReply
	err := a.tx(r, func(tx *sql.Tx) error {
		if a.captchaSecret == "" {
			// A single persistent counter, charged only if the signup commits.
			res, err := tx.ExecContext(ctx, `INSERT INTO signup_quota(singleton,utc_day,used)
				VALUES(1,unixepoch()/86400,1) ON CONFLICT(singleton) DO UPDATE SET
				utc_day=excluded.utc_day, used=CASE WHEN utc_day=excluded.utc_day THEN used+1 ELSE 1 END
				WHERE utc_day<>excluded.utc_day OR used<?`, uncaptchaedDailySignups)
			if err != nil {
				return err
			}
			n, err := res.RowsAffected()
			if err != nil {
				return err
			}
			if n == 0 {
				return problem(http.StatusTooManyRequests, "limit")
			}
		}
		// Every operation that grows the token table also reaps expired sessions.
		if _, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE refresh_expires<=unixepoch()`); err != nil {
			return err
		}
		account := newID()
		if _, err := tx.ExecContext(ctx, `INSERT INTO accounts(id) VALUES(?)`, account); err != nil {
			return err
		}
		var err error
		session, err = issueSession(ctx, tx, account)
		return err
	})
	if err != nil {
		return err
	}
	return reply(w, http.StatusCreated, session)
}

func (a *app) refresh(w http.ResponseWriter, r *http.Request) error {
	var input struct {
		RefreshToken string `json:"refresh_token"`
	}
	if err := readJSON(w, r, &input); err != nil {
		return err
	}
	if len(input.RefreshToken) != 43 {
		return problem(http.StatusUnauthorized, "unauthorized")
	}
	ctx := r.Context()
	var session sessionReply
	err := a.tx(r, func(tx *sql.Tx) error {
		var account string
		err := tx.QueryRowContext(ctx, `SELECT account_id FROM sessions WHERE refresh_hash=? AND refresh_expires>unixepoch()`, authDigest(input.RefreshToken)).Scan(&account)
		if errors.Is(err, sql.ErrNoRows) {
			return problem(http.StatusUnauthorized, "unauthorized")
		}
		if err != nil {
			return err
		}
		session, err = issueSession(ctx, tx, account)
		return err
	})
	if err != nil {
		return err
	}
	return reply(w, http.StatusOK, session)
}

func (a *app) signout(w http.ResponseWriter, r *http.Request) error {
	err := a.tx(r, func(tx *sql.Tx) error {
		account, _, err := a.actor(r.Context(), tx, r)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(r.Context(), `DELETE FROM sessions WHERE account_id=?`, account)
		return err
	})
	if err != nil {
		return err
	}
	return reply(w, http.StatusNoContent, nil)
}

var recoveryCodeRE = regexp.MustCompile(`^[A-HJ-NP-Z2-9]{24}$`)
var usernameRE = regexp.MustCompile(`^[A-Za-z0-9_.-]{3,20}$`)
var officialNameRE = regexp.MustCompile(`(?i)^(glyph[-_.]?works|admin|moderator|official|staff|support|nothing)`)

func (a *app) getOwner(w http.ResponseWriter, r *http.Request) error {
	_, owner, err := a.actor(r.Context(), a.db, r)
	if err != nil {
		return err
	}
	if owner == "" {
		return reply(w, http.StatusOK, nil)
	}
	return reply(w, http.StatusOK, owner)
}

func (a *app) linkOwner(claim bool) func(http.ResponseWriter, *http.Request) error {
	return func(w http.ResponseWriter, r *http.Request) error {
		if claim && !a.authLimits.recovery.allow() {
			return problem(http.StatusTooManyRequests, "limit")
		}
		var input struct {
			Code string `json:"code"`
		}
		if err := readJSON(w, r, &input); err != nil {
			return err
		}
		ctx := r.Context()
		var result string
		err := a.tx(r, func(tx *sql.Tx) error {
			account, current, err := a.actor(ctx, tx, r)
			if err != nil {
				return err
			}
			if !recoveryCodeRE.MatchString(input.Code) {
				if claim {
					return problem(http.StatusBadRequest, "bad_code")
				}
				return problem(http.StatusBadRequest, "invalid")
			}
			hash := authDigest(input.Code)
			var cooling bool
			err = tx.QueryRowContext(ctx, `SELECT id, coalesce(claimed_at>unixepoch()-?,0) FROM owners WHERE recovery_hash=?`, claimCooldown, hash).Scan(&result, &cooling)
			missing := errors.Is(err, sql.ErrNoRows)
			if err != nil && !missing {
				return err
			}
			if !missing && current == result {
				return nil
			} // retry of a committed response
			if claim {
				if missing {
					return problem(http.StatusBadRequest, "bad_code")
				}
				if cooling {
					return problem(http.StatusTooManyRequests, "too_soon")
				}
				if _, err := tx.ExecContext(ctx, `UPDATE accounts SET owner_id=NULL WHERE owner_id=?`, result); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `UPDATE owners SET claimed_at=unixepoch() WHERE id=?`, result); err != nil {
					return err
				}
			} else {
				// Registration never takes a link away, nor replaces the caller's code.
				if current != "" || !missing {
					return problem(http.StatusConflict, "conflict")
				}
				result = newID()
				if _, err := tx.ExecContext(ctx, `INSERT INTO owners(id,recovery_hash) VALUES(?,?)`, result, hash); err != nil {
					return err
				}
			}
			_, err = tx.ExecContext(ctx, `UPDATE accounts SET owner_id=? WHERE id=?`, result, account)
			return err
		})
		if err != nil {
			return err
		}
		return reply(w, http.StatusOK, result)
	}
}

type profileReply struct {
	Username *string `json:"username"`
}

func (a *app) getProfile(w http.ResponseWriter, r *http.Request) error {
	// Read authorization and profile from the same snapshot, even during a transfer.
	token := bearer(r)
	if token == "" {
		return problem(http.StatusUnauthorized, "unauthorized")
	}
	var profile profileReply
	err := a.db.QueryRowContext(r.Context(), `SELECT o.username FROM sessions s JOIN accounts a ON a.id=s.account_id
		LEFT JOIN owners o ON o.id=a.owner_id WHERE s.access_hash=? AND s.access_expires>unixepoch()`, authDigest(token)).Scan(&profile.Username)
	if errors.Is(err, sql.ErrNoRows) {
		return problem(http.StatusUnauthorized, "unauthorized")
	}
	if err != nil {
		return err
	}
	return reply(w, http.StatusOK, profile)
}

func (a *app) setProfile(w http.ResponseWriter, r *http.Request) error {
	var input struct {
		Username string `json:"username"`
	}
	if err := readJSON(w, r, &input); err != nil {
		return err
	}
	ctx := r.Context()
	err := a.tx(r, func(tx *sql.Tx) error {
		_, owner, err := a.actor(ctx, tx, r)
		if err != nil {
			return err
		}
		if owner == "" {
			return problem(http.StatusForbidden, "forbidden")
		}
		if !usernameRE.MatchString(input.Username) || officialNameRE.MatchString(input.Username) {
			return problem(http.StatusBadRequest, "invalid")
		}
		res, err := tx.ExecContext(ctx, `UPDATE owners SET username=? WHERE id=? AND NOT EXISTS
			(SELECT 1 FROM owners WHERE username=? AND id<>?)`, input.Username, owner, input.Username, owner)
		if err != nil {
			return err
		}
		updated, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if updated == 0 {
			return problem(http.StatusConflict, "name_taken")
		}
		return nil
	})
	if err != nil {
		return err
	}
	return reply(w, http.StatusOK, profileReply{Username: &input.Username})
}

func (a *app) authRoutes(m *http.ServeMux) {
	add := func(pattern string, fn func(http.ResponseWriter, *http.Request) error) {
		m.HandleFunc(pattern, endpoint(func(w http.ResponseWriter, r *http.Request) error {
			w.Header().Set("Cache-Control", "no-store")
			return fn(w, r)
		}))
	}
	add("POST /v1/sessions", a.signup)
	add("POST /v1/sessions/refresh", a.refresh)
	add("DELETE /v1/session", a.signout)
	add("GET /v1/owner", a.getOwner)
	add("POST /v1/owner/register", a.linkOwner(false))
	add("POST /v1/owner/claim", a.linkOwner(true))
	add("GET /v1/profile", a.getProfile)
	add("PUT /v1/profile", a.setProfile)
}
