package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"
)

const toySchema = `
CREATE TABLE IF NOT EXISTS toys (
  id TEXT PRIMARY KEY NOT NULL,
  user_id TEXT NOT NULL REFERENCES owners(id),
  title TEXT NOT NULL CHECK(length(title) BETWEEN 1 AND 48),
  kind TEXT NOT NULL CHECK(kind IN ('toy','animation')),
  toy TEXT NOT NULL CHECK(length(CAST(toy AS BLOB)) BETWEEN 1 AND 5120),
  created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS toys_feed ON toys(created_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS toys_mine ON toys(user_id, created_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS toys_kind ON toys(kind, created_at DESC, id DESC);
CREATE TABLE IF NOT EXISTS reports (
  toy_id TEXT NOT NULL REFERENCES toys(id) ON DELETE CASCADE,
  reporter_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
  reason TEXT NOT NULL CHECK(length(reason) BETWEEN 1 AND 280),
  created_at INTEGER NOT NULL,
  PRIMARY KEY(toy_id, reporter_id)
);
-- Not tied to toys: deleting a publication must not refund its quota.
CREATE TABLE IF NOT EXISTS toy_creations (
  user_id TEXT NOT NULL REFERENCES owners(id),
  created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS toy_creations_owner ON toy_creations(user_id, created_at);
`

// Earlier clients sent a random publication UUID, not their local file ID.
// Leave those sources unknown until the owner explicitly replaces the listing.
const sourceSchema = `
ALTER TABLE toys ADD COLUMN source_id TEXT;
CREATE UNIQUE INDEX toys_source ON toys(user_id,kind,source_id) WHERE source_id IS NOT NULL;
CREATE INDEX toys_legacy_match ON toys(user_id,kind,title) WHERE source_id IS NULL;
ALTER TABLE toys ADD COLUMN instance_id TEXT NOT NULL DEFAULT '';
UPDATE toys SET instance_id=lower(hex(randomblob(16)));
CREATE TRIGGER toys_new_instance AFTER INSERT ON toys BEGIN
  UPDATE toys SET instance_id=lower(hex(randomblob(16))) WHERE id=NEW.id;
END;
`

const instanceHeader = "X-GlyphWorks-Instance"

func (a *app) toyRoutes(m *http.ServeMux) {
	m.HandleFunc("GET /v1/toys", endpoint(a.listToys))
	m.HandleFunc("GET /v1/toys/mine", endpoint(a.myToys))
	m.HandleFunc("GET /v1/toys/{id}", endpoint(a.getToy))
	m.HandleFunc("POST /v1/toys", endpoint(a.publishToy))
	m.HandleFunc("PUT /v1/toys/{id}", endpoint(a.updateToy))
	m.HandleFunc("DELETE /v1/toys/{id}", endpoint(a.deleteToy))
	m.HandleFunc("POST /v1/toys/{id}/reports", endpoint(a.reportToy))
}

type toyListing struct {
	ID               string `json:"id"`
	UserID           string `json:"user_id"`
	Title            string `json:"title"`
	Author           string `json:"author"`
	Kind             string `json:"kind"`
	CreatedAt        string `json:"created_at"`
	ModerationStatus string `json:"moderation_status,omitempty"`
	SourceID         string `json:"source_id,omitempty"`
	InstanceID       string `json:"instance_id"`
}

const toyListings = `SELECT t.id,t.user_id,t.title,coalesce(o.username,''),t.kind,t.created_at,t.moderation_status,coalesce(t.source_id,''),t.instance_id FROM toys t JOIN owners o ON o.id=t.user_id`

func scanToy(row interface{ Scan(...any) error }) (toyListing, error) {
	var t toyListing
	var stamp int64
	err := row.Scan(&t.ID, &t.UserID, &t.Title, &t.Author, &t.Kind, &stamp, &t.ModerationStatus, &t.SourceID, &t.InstanceID)
	if err == nil {
		t.CreatedAt = time.Unix(stamp, 0).UTC().Format(time.RFC3339)
	}
	return t, err
}

func (a *app) listToys(w http.ResponseWriter, r *http.Request) error {
	return a.toyPage(w, r, false)
}

func (a *app) myToys(w http.ResponseWriter, r *http.Request) error {
	return a.toyPage(w, r, true)
}

func toyPageNumber(params url.Values, key string, fallback, min, max int) (int, error) {
	values, ok := params[key]
	if !ok {
		return fallback, nil
	}
	if len(values) == 1 {
		n, err := strconv.Atoi(values[0])
		if err == nil && n >= min && (max == 0 || n <= max) {
			return n, nil
		}
	}
	return 0, problem(400, "invalid")
}

func (a *app) toyPage(w http.ResponseWriter, r *http.Request, mine bool) error {
	params, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return problem(400, "invalid")
	}
	base, max := 20, 101
	var where []string
	var args []any
	var readTx *sql.Tx
	queryPage := a.db.QueryContext
	if mine {
		// Read the session's current owner link and its private listings in the
		// same snapshot, including if a recovery claim is racing this request.
		readTx, err = a.db.BeginTx(r.Context(), &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return err
		}
		defer readTx.Rollback()
		queryPage = readTx.QueryContext
		_, owner, err := a.actor(r.Context(), readTx, r)
		if err != nil {
			return err
		}
		base, max = 100, 100
		where = append(where, "t.user_id=?")
		args = append(args, owner)
		if params.Has("source_id") {
			source := params.Get("source_id")
			if !sourceIDPattern.MatchString(source) {
				return problem(400, "invalid")
			}
			where = append(where, "t.source_id=?")
			args = append(args, source)
		}
	} else {
		where = append(where, "t.moderation_status='approved'")
	}
	limit, err := toyPageNumber(params, "limit", base, 1, max)
	if err != nil {
		return err
	}
	offset, err := toyPageNumber(params, "offset", 0, 0, 0)
	if err != nil {
		return err
	}
	if params.Has("kind") {
		kind := params.Get("kind")
		if !validToyKind(kind) {
			return problem(400, "invalid")
		}
		where = append(where, "t.kind=?")
		args = append(args, kind)
	}
	if q := strings.TrimSpace(params.Get("q")); q != "" {
		// Literal title substring; input such as '%' and '_' is not a wildcard.
		where = append(where, "instr(lower(t.title),lower(?))>0")
		args = append(args, q)
	}
	query := toyListings + " WHERE " + strings.Join(where, " AND ") + " ORDER BY t.created_at DESC,t.id DESC LIMIT ? OFFSET ?"
	rows, err := queryPage(r.Context(), query, append(args, limit, offset)...)
	if err != nil {
		return err
	}
	defer rows.Close()
	items := []toyListing{}
	for rows.Next() {
		item, err := scanToy(rows)
		if err != nil {
			return err
		}
		if !mine {
			item.ModerationStatus = ""
			item.SourceID = ""
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if readTx != nil {
		if err := readTx.Commit(); err != nil {
			return err
		}
	}
	return reply(w, 200, items)
}

func (a *app) getToy(w http.ResponseWriter, r *http.Request) error {
	id := r.PathValue("id")
	if !validID(id) {
		return problem(400, "invalid")
	}
	var raw []byte
	err := a.db.QueryRowContext(r.Context(), `SELECT toy FROM toys WHERE id=? AND moderation_status='approved' AND (?2='' OR instance_id=?2)`, id, r.Header.Get(instanceHeader)).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return problem(404, "not_found")
	}
	if err != nil {
		return err
	}
	// Re-encoding (HTML escaping or even an extra newline) could push a valid
	// 5120-byte document beyond the Android decoder's hard wire-size limit.
	w.Header().Set("Content-Type", "application/json")
	_, err = w.Write(raw)
	return err
}

type toyContent struct {
	Title    string          `json:"title"`
	Kind     string          `json:"kind"`
	Toy      json.RawMessage `json:"toy"`
	SourceID *string         `json:"source_id"`
}

var sourceIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

func validToyKind(kind string) bool { return kind == "toy" || kind == "animation" }

func boundedToyText(s string, max int) bool {
	return strings.TrimSpace(s) != "" && !strings.ContainsRune(s, 0) && utf8.RuneCountInString(s) <= max
}

func (c toyContent) valid() bool {
	return boundedToyText(c.Title, 48) && validToyKind(c.Kind) && (c.SourceID == nil || sourceIDPattern.MatchString(*c.SourceID)) && validToyDocument(c.Toy)
}

var toyResourceName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,32}$`)

func toyInteger(v any, min, max int64) (int, bool) {
	n, ok := v.(json.Number)
	if !ok {
		return 0, false
	}
	i, err := n.Int64()
	return int(i), err == nil && i >= min && i <= max
}

func toyPixels(v any, seen *[169]bool) bool {
	pixels, ok := v.([]any)
	if !ok || len(pixels) > len(seen) {
		return false
	}
	for _, p := range pixels {
		id, ok := toyInteger(p, 0, 168)
		if !ok || seen[id] {
			return false
		}
		seen[id] = true
	}
	return true
}

func validToyFrame(v any) bool {
	frame, ok := v.(map[string]any)
	if !ok || !toyPixels(frame["pixels"], new([169]bool)) {
		return false
	}
	b, exists := frame["brightness"]
	if !exists {
		return true
	}
	brightness, ok := b.(map[string]any)
	if !ok {
		return false
	}
	var overrides [169]bool
	for key, value := range brightness {
		if key == "default" {
			if _, ok := toyInteger(value, 0, 100); !ok {
				return false
			}
			continue
		}
		i, err := strconv.Atoi(key)
		if err != nil || i < 0 || i > 100 || strconv.Itoa(i) != key || !toyPixels(value, &overrides) {
			return false
		}
	}
	return true
}

func validToyAnimation(v any, frames map[string]any) bool {
	a, ok := v.(map[string]any)
	if !ok {
		return false
	}
	steps, ok := a["frames"].([]any)
	if !ok || len(steps) > 240 {
		return false
	}
	for _, step := range steps {
		name, ok := step.(string)
		if !ok || frames[name] == nil {
			return false
		}
	}
	n, ok := a["dif"].(json.Number)
	if !ok {
		return false
	}
	delay, err := n.Float64()
	if err != nil || delay <= 0 || delay > 3600 {
		return false
	}
	if loop, present := a["loop"]; present {
		_, ok = loop.(bool)
		return ok
	}
	return true
}

// Validate ToyJson v1's data shape. The Android importer is authoritative for
// the toy language: the service never parses, evaluates, or runs toy code.
func validToyDocument(raw json.RawMessage) bool {
	if len(raw) == 0 || len(raw) > 5120 || !utf8.Valid(raw) {
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var doc map[string]any
	if dec.Decode(&doc) != nil {
		return false
	}
	if _, ok := toyInteger(doc["v"], 1, 1); !ok {
		return false
	}
	if a, present := doc["author"]; present {
		author, ok := a.(string)
		if !ok {
			return false
		}
		n := 0
		for _, r := range author {
			n += utf16.RuneLen(r) // Kotlin String.length counts UTF-16 code units.
		}
		if n > 64 {
			return false
		}
	}
	if m, present := doc["modified"]; present {
		if _, ok := toyInteger(m, 0, 1<<63-1); !ok {
			return false
		}
	}
	if c, present := doc["code"]; present {
		if _, ok := c.(string); !ok {
			return false
		}
	}
	var frames map[string]any
	if fd, present := doc["framedata"]; present {
		var ok bool
		frames, ok = fd.(map[string]any)
		if !ok || len(frames) > 64 {
			return false
		}
		for name, frame := range frames {
			if !toyResourceName.MatchString(name) || !validToyFrame(frame) {
				return false
			}
		}
	}
	if an, present := doc["animation"]; present {
		animations, ok := an.(map[string]any)
		if !ok || len(animations) > 32 {
			return false
		}
		for name, anim := range animations {
			if !toyResourceName.MatchString(name) || !validToyAnimation(anim, frames) {
				return false
			}
		}
	}
	return true
}

func (a *app) toyOwner(r *http.Request, tx *sql.Tx) (string, error) {
	_, owner, err := a.actor(r.Context(), tx, r)
	if err == nil && owner == "" {
		return "", problem(403, "forbidden")
	}
	return owner, err
}

// Called under BEGIN IMMEDIATE; check before debiting quota. The unique index
// also protects the invariant against other writers.
func checkSource(r *http.Request, tx *sql.Tx, owner, id string, body toyContent) error {
	if body.SourceID == nil {
		return nil
	}
	var exists bool
	if err := tx.QueryRowContext(r.Context(), `SELECT EXISTS(SELECT 1 FROM toys WHERE user_id=? AND kind=? AND source_id=? AND id<>?)`, owner, body.Kind, *body.SourceID, id).Scan(&exists); err != nil {
		return err
	}
	if exists {
		return problem(409, "already_shared")
	}
	return nil
}

// Old submissions have no local ID. Only reject a new create if the owner,
// kind, title AND entire JSON document match. Compare JSON tree nodes by
// path (including array index), type and scalar value rather than wire spelling:
// object key order, whitespace, string escapes and equivalent numbers can vary.
const legacyDuplicate = `SELECT EXISTS(
 SELECT 1 FROM toys AS t WHERE user_id=?1 AND kind=?2 AND title=?3 AND source_id IS NULL
 AND (toy=?4 OR NOT EXISTS(
   SELECT 1 FROM (
     SELECT fullkey,type,atom,1 AS side FROM json_tree(t.toy)
     UNION ALL SELECT fullkey,type,atom,-1 FROM json_tree(?4)
   ) GROUP BY fullkey,CASE type WHEN 'real' THEN 'integer' ELSE type END,atom
   HAVING sum(side)<>0
 )))`

func (a *app) publishToy(w http.ResponseWriter, r *http.Request) error {
	var body struct {
		ID string `json:"id"`
		toyContent
	}
	if err := readJSON(w, r, &body); err != nil {
		return err
	}
	if !validID(body.ID) || !body.valid() {
		return problem(400, "invalid")
	}
	var item toyListing
	status := 201
	ctx := r.Context()
	err := a.tx(r, func(tx *sql.Tx) error {
		owner, err := a.toyOwner(r, tx)
		if err != nil {
			return err
		}
		raw := string(body.Toy)
		var same bool
		err = tx.QueryRowContext(ctx, `SELECT user_id=? AND title=? AND kind=? AND toy=? AND source_id IS ? FROM toys WHERE id=?`, owner, body.Title, body.Kind, raw, body.SourceID, body.ID).Scan(&same)
		switch {
		case err == nil:
			if !same {
				return problem(409, "conflict")
			}
			status = 200
		case errors.Is(err, sql.ErrNoRows):
			if err := checkSource(r, tx, owner, body.ID, body.toyContent); err != nil {
				return err
			}
			var duplicate bool
			if err := tx.QueryRowContext(ctx, legacyDuplicate, owner, body.Kind, body.Title, raw).Scan(&duplicate); err != nil {
				return err
			}
			if duplicate {
				return problem(409, "already_shared")
			}
			now := time.Now().Unix()
			if err := debitSubmission(ctx, tx, owner, false, now); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO toys(id,user_id,title,kind,toy,created_at,source_id) VALUES(?,?,?,?,?,?,?)`, body.ID, owner, body.Title, body.Kind, raw, now, body.SourceID); err != nil {
				return err
			}
			if err := enqueueReview(ctx, tx, body.ID); err != nil {
				return err
			}
		default:
			return err
		}
		item, err = scanToy(tx.QueryRowContext(ctx, toyListings+` WHERE t.id=?`, body.ID))
		return err
	})
	if err != nil {
		return err
	}
	return reply(w, status, item)
}

func (a *app) updateToy(w http.ResponseWriter, r *http.Request) error {
	id := r.PathValue("id")
	var body toyContent
	if err := readJSON(w, r, &body); err != nil {
		return err
	}
	if !validID(id) || !body.valid() {
		return problem(400, "invalid")
	}
	var item toyListing
	ctx := r.Context()
	err := a.tx(r, func(tx *sql.Tx) error {
		owner, err := a.toyOwner(r, tx)
		if err != nil {
			return err
		}
		item, err = scanToy(tx.QueryRowContext(ctx, toyListings+` WHERE t.id=?`, id))
		if errors.Is(err, sql.ErrNoRows) {
			return problem(404, "not_found")
		}
		if err != nil {
			return err
		}
		if item.UserID != owner {
			return problem(403, "forbidden")
		}
		if expected := r.Header.Get(instanceHeader); expected != "" && item.InstanceID != expected {
			return problem(404, "not_found")
		}
		if item.Kind != body.Kind {
			return problem(409, "conflict")
		}
		// Old PUTs preserve the binding. An explicit replacement can bind a
		// legacy publication, or change which local file the listing represents.
		if body.SourceID != nil && *body.SourceID != item.SourceID {
			if err := checkSource(r, tx, owner, id, body); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE toys SET source_id=? WHERE id=?`, *body.SourceID, id); err != nil {
				return err
			}
			item.SourceID = *body.SourceID
		}
		res, err := tx.ExecContext(ctx, `UPDATE toys SET title=?1,toy=?2 WHERE id=?3 AND (title<>?1 OR toy<>?2)`, body.Title, string(body.Toy), id)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil || n == 0 {
			return err // Exact retries keep the current decision and don't use quota.
		}
		if err := debitSubmission(ctx, tx, owner, true, time.Now().Unix()); err != nil {
			return err
		}
		item.Title, item.ModerationStatus = body.Title, "pending"
		return enqueueReview(ctx, tx, id)
	})
	if err != nil {
		return err
	}
	return reply(w, 200, item)
}

func (a *app) deleteToy(w http.ResponseWriter, r *http.Request) error {
	id := r.PathValue("id")
	if !validID(id) {
		return problem(400, "invalid")
	}
	ctx := r.Context()
	err := a.tx(r, func(tx *sql.Tx) error {
		owner, err := a.toyOwner(r, tx)
		if err != nil {
			return err
		}
		var publisher, instance string
		err = tx.QueryRowContext(ctx, `SELECT user_id,instance_id FROM toys WHERE id=?`, id).Scan(&publisher, &instance)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if publisher != owner {
			return problem(403, "forbidden")
		}
		if expected := r.Header.Get(instanceHeader); expected != "" && instance != expected {
			return problem(404, "not_found")
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM toys WHERE id=?`, id)
		return err
	})
	if err != nil {
		return err
	}
	return reply(w, 204, nil)
}

func (a *app) reportToy(w http.ResponseWriter, r *http.Request) error {
	id := r.PathValue("id")
	var body struct {
		Reason string `json:"reason"`
	}
	if err := readJSON(w, r, &body); err != nil {
		return err
	}
	if !validID(id) || !boundedToyText(body.Reason, 280) {
		return problem(400, "invalid")
	}
	ctx := r.Context()
	err := a.tx(r, func(tx *sql.Tx) error {
		account, _, err := a.actor(ctx, tx, r)
		if err != nil {
			return err
		}
		var present bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM toys WHERE id=? AND moderation_status='approved' AND (?2='' OR instance_id=?2))`, id, r.Header.Get(instanceHeader)).Scan(&present); err != nil {
			return err
		}
		if !present {
			return problem(404, "not_found")
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO reports(toy_id,reporter_id,reason,created_at) VALUES(?,?,?,?) ON CONFLICT(toy_id,reporter_id) DO NOTHING`, id, account, body.Reason, time.Now().Unix())
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err == nil && n == 0 {
			return problem(409, "already_reported")
		}
		return err
	})
	if err != nil {
		return err
	}
	return reply(w, 204, nil)
}
