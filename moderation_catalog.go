package main

import (
	"context"
	"database/sql"
	"errors"
	"slices"
)

const catalogPageSize = 6

// Keep counts in SQLite so all writers, including older v2 binaries, update
// them in the same transaction as the toy. Migration seeds them exactly once.
const catalogSchema = `
CREATE INDEX IF NOT EXISTS toys_moderation_catalog ON toys(moderation_status,id);
CREATE TABLE catalog_totals (
  singleton INTEGER PRIMARY KEY CHECK(singleton=1),
  pending INTEGER NOT NULL,
  approved INTEGER NOT NULL,
  hidden INTEGER NOT NULL
);
INSERT INTO catalog_totals
SELECT 1, count(*) FILTER (WHERE moderation_status='pending'),
          count(*) FILTER (WHERE moderation_status='approved'),
          count(*) FILTER (WHERE moderation_status='hidden') FROM toys;
CREATE TRIGGER catalog_toy_insert AFTER INSERT ON toys BEGIN
  UPDATE catalog_totals SET pending=pending+(NEW.moderation_status='pending'),
    approved=approved+(NEW.moderation_status='approved'), hidden=hidden+(NEW.moderation_status='hidden');
END;
CREATE TRIGGER catalog_toy_delete AFTER DELETE ON toys BEGIN
  UPDATE catalog_totals SET pending=pending-(OLD.moderation_status='pending'),
    approved=approved-(OLD.moderation_status='approved'), hidden=hidden-(OLD.moderation_status='hidden');
END;
CREATE TRIGGER catalog_toy_status AFTER UPDATE OF moderation_status ON toys
WHEN OLD.moderation_status<>NEW.moderation_status BEGIN
  UPDATE catalog_totals SET pending=pending-(OLD.moderation_status='pending')+(NEW.moderation_status='pending'),
    approved=approved-(OLD.moderation_status='approved')+(NEW.moderation_status='approved'),
    hidden=hidden-(OLD.moderation_status='hidden')+(NEW.moderation_status='hidden');
END;
`

type catalogToy struct {
	ID, ReviewID, Title, Kind, Owner, Status string
}

const catalogColumns = `id,review_id,title,kind,user_id,moderation_status`

func (item *catalogToy) fields() []any {
	return []any{&item.ID, &item.ReviewID, &item.Title, &item.Kind, &item.Owner, &item.Status}
}

type catalogListing struct {
	items                     []catalogToy
	hasPrev, hasNext          bool
	pending, approved, hidden int
}

func validCatalogFilter(filter string) bool {
	return filter == "all" || filter == "pending" || filter == "approved" || filter == "hidden"
}

func catalogPage(ctx context.Context, db *sql.DB, filter, cursor string, backwards bool) (catalogListing, error) {
	var page catalogListing
	// A racing decision must not put a toy in this page but leave it out of the totals.
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return page, err
	}
	defer tx.Rollback()
	err = tx.QueryRowContext(ctx, `SELECT pending,approved,hidden FROM catalog_totals`).Scan(&page.pending, &page.approved, &page.hidden)
	if err != nil {
		return page, err
	}
	where, and := "", " WHERE "
	args := make([]any, 0, 3)
	if filter != "all" {
		where, and = " WHERE moderation_status=?", " AND "
		args = append(args, filter)
	}
	order, seek, opposite := "ASC", ">", "<="
	near, far := &page.hasPrev, &page.hasNext
	if backwards {
		order, seek, opposite = "DESC", "<", ">="
		near, far = &page.hasNext, &page.hasPrev
	}
	if cursor != "" {
		args = append(args, cursor)
		where += and + "id"
		// The anchor (or even its whole page) may have disappeared. One
		// index seek tells us whether navigation back still has a destination.
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM toys`+where+opposite+`?)`, args...).Scan(near); err != nil {
			return page, err
		}
		where += seek + "?"
	}
	rows, err := tx.QueryContext(ctx, `SELECT `+catalogColumns+` FROM toys`+where+` ORDER BY id `+order+` LIMIT ?`, append(args, catalogPageSize+1)...)
	if err != nil {
		return page, err
	}
	defer rows.Close()
	page.items = make([]catalogToy, 0, catalogPageSize)
	for rows.Next() {
		if len(page.items) == catalogPageSize {
			*far = true
			break
		}
		var item catalogToy
		if err := rows.Scan(item.fields()...); err != nil {
			return page, err
		}
		page.items = append(page.items, item)
	}
	if backwards {
		slices.Reverse(page.items)
	}
	return page, rows.Err()
}

func catalogItem(ctx context.Context, db *sql.DB, reviewID string, document *string) (catalogToy, error) {
	var item catalogToy
	columns, fields := catalogColumns, item.fields()
	if document != nil {
		columns += ",toy"
		fields = append(fields, document)
	}
	err := db.QueryRowContext(ctx, `SELECT `+columns+` FROM toys WHERE review_id=?`, reviewID).Scan(fields...)
	return item, err
}

func catalogChange(ctx context.Context, db *sql.DB, reviewID, expected, action string) (bool, error) {
	var status string
	switch action {
	case "enable":
		status = "approved"
	case "disable":
		status = "hidden"
	case "delete":
		return deleteCatalogToy(ctx, db, reviewID, expected)
	default:
		return false, errors.New("invalid catalog action")
	}
	if status == expected {
		return false, nil
	}
	res, err := db.ExecContext(ctx, `UPDATE toys SET moderation_status=? WHERE review_id=? AND moderation_status=?`, status, reviewID, expected)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n != 0, err
}

func deleteCatalogToy(ctx context.Context, db *sql.DB, reviewID, expected string) (bool, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var id, instance string
	err = tx.QueryRowContext(ctx, `DELETE FROM toys WHERE review_id=? AND moderation_status=? RETURNING id,instance_id`, reviewID, expected).Scan(&id, &instance)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	// Reports cascade; snapshots intentionally survive owner withdrawal, but
	// a moderator's deletion must remove every queued revision of this toy.
	if _, err := tx.ExecContext(ctx, `DELETE FROM review_outbox WHERE toy_id=?`, id); err != nil {
		return false, err
	}
	if err := purgeReportNotices(ctx, tx, instance); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// The CLI removes a listing and its reports by ID, without acknowledging any
// pending submission reviews. Catalog deletion separately purges those reviews.
func removeToy(ctx context.Context, db *sql.DB, toyID string) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var instance string
	err = tx.QueryRowContext(ctx, `DELETE FROM toys WHERE id=? RETURNING instance_id`, toyID).Scan(&instance)
	if errors.Is(err, sql.ErrNoRows) {
		return errors.New("toy not found")
	}
	if err != nil {
		return err
	}
	if err := purgeReportNotices(ctx, tx, instance); err != nil {
		return err
	}
	return tx.Commit()
}
