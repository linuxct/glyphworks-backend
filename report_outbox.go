package main

import (
	"context"
	"database/sql"
	"errors"
)

// Snapshot in SQLite so an accepted report and its notification commit together,
// including for older writers. Like review copies, notices survive owner withdrawal.
// A legacy report only identifies the listing, not the revision it was filed against.
const reportSchema = `
CREATE TABLE report_outbox (
  notice_id TEXT PRIMARY KEY NOT NULL DEFAULT (lower(hex(randomblob(16)))),
  toy_id TEXT NOT NULL,
  instance_id TEXT NOT NULL,
  title TEXT NOT NULL,
  reason TEXT NOT NULL,
  review_id TEXT NOT NULL
);
CREATE INDEX report_outbox_instance ON report_outbox(instance_id);
INSERT INTO report_outbox(toy_id,instance_id,title,reason,review_id)
  SELECT t.id,t.instance_id,t.title,r.reason,'' FROM reports r JOIN toys t ON t.id=r.toy_id
  ORDER BY r.created_at,r.rowid;
CREATE TRIGGER reports_enqueue AFTER INSERT ON reports BEGIN
  INSERT INTO report_outbox(toy_id,instance_id,title,reason,review_id)
    SELECT id,instance_id,title,NEW.reason,coalesce(review_id,'') FROM toys WHERE id=NEW.toy_id;
END;
`

type reportNotice struct {
	ID, ToyID, Title, Reason, ReviewID string
}

func nextReport(ctx context.Context, db *sql.DB) (*reportNotice, error) {
	var n reportNotice
	err := db.QueryRowContext(ctx, `SELECT notice_id,toy_id,title,reason,review_id
		FROM report_outbox ORDER BY rowid LIMIT 1`).Scan(&n.ID, &n.ToyID, &n.Title, &n.Reason, &n.ReviewID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &n, nil
}

func markReportSent(ctx context.Context, db *sql.DB, noticeID string) error {
	_, err := db.ExecContext(ctx, `DELETE FROM report_outbox WHERE notice_id=?`, noticeID)
	return err
}

// Operator hard-delete purges every revision of this listing, but not notices
// for a previous owner who happened to publish under the same client-supplied ID.
func purgeReportNotices(ctx context.Context, tx *sql.Tx, instanceID string) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM report_outbox WHERE instance_id=?`, instanceID)
	return err
}
