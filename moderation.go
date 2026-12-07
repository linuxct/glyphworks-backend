package main

import (
	"context"
	"database/sql"
	"errors"
)

// Snapshots are kept until Telegram acknowledges delivery, even if a newer
// revision supersedes them. The current review ID stays on the toy after that.
const snapshotReviews = `INSERT INTO review_outbox(review_id,toy_id,owner_id,title,kind,document)
	SELECT review_id,id,user_id,title,kind,toy FROM toys`

// Executed inside the v2 migration transaction. Existing listings are private
// from the moment the migration commits and go through the same review queue.
const moderationSchema = `
ALTER TABLE toys ADD COLUMN moderation_status TEXT NOT NULL DEFAULT 'pending'
  CHECK(moderation_status IN ('pending','approved','hidden'));
ALTER TABLE toys ADD COLUMN review_id TEXT;
UPDATE toys SET review_id=lower(hex(randomblob(16)));
CREATE UNIQUE INDEX toys_review ON toys(review_id);
DROP INDEX toys_feed;
DROP INDEX toys_kind;
CREATE INDEX toys_feed ON toys(created_at DESC,id DESC) WHERE moderation_status='approved';
CREATE INDEX toys_kind ON toys(kind,created_at DESC,id DESC) WHERE moderation_status='approved';
CREATE TABLE review_outbox (
  review_id TEXT PRIMARY KEY NOT NULL,
  -- Intentionally not a toy FK: withdrawal never cancels a promised delivery.
  toy_id TEXT NOT NULL,
  owner_id TEXT NOT NULL,
  title TEXT NOT NULL,
  kind TEXT NOT NULL,
  document TEXT NOT NULL
);
` + snapshotReviews + ` ORDER BY created_at,id;
ALTER TABLE toy_creations RENAME TO toy_submissions;
ALTER TABLE toy_submissions ADD COLUMN is_edit INTEGER NOT NULL DEFAULT 0 CHECK(is_edit IN (0,1));
DROP INDEX toy_creations_owner;
CREATE INDEX toy_submissions_owner ON toy_submissions(user_id,created_at);
`

func enqueueReview(ctx context.Context, tx *sql.Tx, toyID string) error {
	res, err := tx.ExecContext(ctx, `UPDATE toys SET review_id=lower(hex(randomblob(16))),moderation_status='pending' WHERE id=?`, toyID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return sql.ErrNoRows
	}
	_, err = tx.ExecContext(ctx, snapshotReviews+` WHERE id=?`, toyID)
	return err
}

// Operator re-review both withdraws the current content and issues new buttons.
// No owner submission quota is charged, including when a message was lost.
func requestReview(ctx context.Context, db *sql.DB, toyID string) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := enqueueReview(ctx, tx, toyID); err != nil {
		return err
	}
	return tx.Commit()
}

// Separate five-per-day quotas for creates and changed PUTs. Debits share the
// submission transaction, but not the toy's lifetime: deletion refunds neither.
func debitSubmission(ctx context.Context, tx *sql.Tx, owner string, edit bool, now int64) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM toy_submissions WHERE user_id=? AND created_at<=?`, owner, now-86400); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO toy_submissions(user_id,created_at,is_edit)
		SELECT ?1,?2,?3 WHERE (SELECT count(*) FROM toy_submissions WHERE user_id=?1 AND is_edit=?3)<5`, owner, now, edit)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n == 0 {
		return problem(429, "limit")
	}
	return err
}

type reviewNotice struct {
	ID, ToyID, Title, Kind, OwnerID, Document string
}

func nextReview(ctx context.Context, db *sql.DB) (*reviewNotice, error) {
	var n reviewNotice
	err := db.QueryRowContext(ctx, `SELECT review_id,toy_id,title,kind,owner_id,document
		FROM review_outbox ORDER BY rowid LIMIT 1`).Scan(&n.ID, &n.ToyID, &n.Title, &n.Kind, &n.OwnerID, &n.Document)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &n, nil
}

func markReviewSent(ctx context.Context, db *sql.DB, reviewID string) error {
	_, err := db.ExecContext(ctx, `DELETE FROM review_outbox WHERE review_id=?`, reviewID)
	return err
}

func decideReview(ctx context.Context, db *sql.DB, reviewID, decision string) (bool, error) {
	if decision != "approved" && decision != "hidden" {
		return false, errors.New("invalid moderation decision")
	}
	res, err := db.ExecContext(ctx, `UPDATE toys SET moderation_status=? WHERE review_id=? AND moderation_status='pending'`, decision, reviewID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n != 0, err
}
