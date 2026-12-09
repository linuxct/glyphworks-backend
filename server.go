package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	_ "modernc.org/sqlite"
)

type app struct {
	db               *sql.DB
	captchaSecret    string
	authLimits       authRateLimits
	captchaTransport http.RoundTripper
}

type dbtx interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// PRAGMAs that are per connection belong in the DSN. BEGIN IMMEDIATE serializes
// authorization, recovery, quota checks and their writes, including across CLI processes.
func openDB(path string) (*sql.DB, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	u := url.URL{Scheme: "file", Path: absolute}
	q := url.Values{"_pragma": {"foreign_keys(1)", "busy_timeout(5000)"}, "_txlock": {"immediate"}}
	u.RawQuery = q.Encode()
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4)
	var mode string
	if err = db.QueryRow("PRAGMA journal_mode=WAL").Scan(&mode); err == nil && mode != "wal" {
		err = fmt.Errorf("database does not support WAL")
	}
	if err == nil {
		err = migrate(db)
	}
	if err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

func migrate(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var version int
	if err := tx.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	switch version {
	case 0:
		if _, err := tx.Exec(authSchema); err != nil {
			return err
		}
		if _, err := tx.Exec(toySchema); err != nil {
			return err
		}
		fallthrough
	case 1:
		if _, err := tx.Exec(moderationSchema); err != nil {
			return err
		}
		fallthrough
	case 2:
		if _, err := tx.Exec(sourceSchema); err != nil {
			return err
		}
		if _, err := tx.Exec("PRAGMA user_version=3"); err != nil {
			return err
		}
	case 3:
	default:
		return fmt.Errorf("unsupported database schema version %d", version)
	}
	// Remain compatible with deployed v3 writers. Each additive migration
	// installs its table, backfill, and triggers atomically. Table presence
	// (not an empty queue) therefore marks a finished migration.
	for _, m := range [...]struct{ table, schema string }{
		{"catalog_totals", catalogSchema},
		{"report_outbox", reportSchema},
	} {
		var installed bool
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name=?)`, m.table).Scan(&installed); err != nil {
			return err
		}
		if !installed {
			if _, err := tx.Exec(m.schema); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

func (a *app) tx(r *http.Request, fn func(*sql.Tx) error) error {
	tx, err := a.db.BeginTx(r.Context(), nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

type apiError struct {
	status int
	code   string
}

func (e apiError) Error() string            { return e.code }
func problem(status int, code string) error { return apiError{status, code} }
func newID() string                         { return uuid.NewString() }
func validID(s string) bool {
	return len(s) == 36 && s == strings.ToLower(s) && uuid.Validate(s) == nil
}

func readJSON[T any](w http.ResponseWriter, r *http.Request, out *T) error {
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" {
		return problem(http.StatusUnsupportedMediaType, "invalid")
	}
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
	d.DisallowUnknownFields()
	// Decode through the pointer: JSON null clears it instead of silently becoming an empty struct.
	if err := d.Decode(&out); err != nil {
		var limit *http.MaxBytesError
		if errors.As(err, &limit) {
			return problem(http.StatusRequestEntityTooLarge, "invalid")
		}
		return problem(http.StatusBadRequest, "invalid")
	}
	if err := d.Decode(new(json.RawMessage)); out == nil || err != io.EOF {
		return problem(http.StatusBadRequest, "invalid")
	}
	return nil
}

func reply(w http.ResponseWriter, status int, value any) error {
	if status == http.StatusNoContent {
		w.WriteHeader(status)
		return nil
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	return json.NewEncoder(w).Encode(value)
}

func endpoint(fn func(http.ResponseWriter, *http.Request) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := fn(w, r); err != nil {
			var p apiError
			if !errors.As(err, &p) {
				log.Printf("%s %s: %v", r.Method, r.Pattern, err)
				p = apiError{500, "internal"}
			}
			_ = reply(w, p.status, map[string]string{"code": p.code})
		}
	}
}

func (a *app) handler() http.Handler {
	m := http.NewServeMux()
	a.authRoutes(m)
	a.toyRoutes(m)
	m.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })
	m.HandleFunc("GET /readyz", endpoint(func(w http.ResponseWriter, r *http.Request) error {
		ctx, cancel := context.WithTimeout(r.Context(), time.Second)
		defer cancel()
		var one int
		if err := a.db.QueryRowContext(ctx, "SELECT 1 FROM sqlite_schema LIMIT 1").Scan(&one); err != nil {
			return problem(503, "internal")
		}
		return reply(w, 204, nil)
	}))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "no-store")
		m.ServeHTTP(w, r)
	})
}
