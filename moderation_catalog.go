package main

import (
	"context"
	"database/sql"
	"errors"
)

const catalogPageSize = 6

type catalogToy struct {
	ID, ReviewID, Title, Kind, Owner, Status string
}

const catalogSelect = `SELECT id,review_id,title,kind,user_id,moderation_status FROM toys`

func scanCatalogToy(row interface{ Scan(...any) error }) (catalogToy, error) {
	var item catalogToy
	err := row.Scan(&item.ID, &item.ReviewID, &item.Title, &item.Kind, &item.Owner, &item.Status)
	return item, err
}

type catalogListing struct {
	items                     []catalogToy
	more                      bool
	pending, approved, hidden int
}

func validCatalogFilter(filter string) bool {
	return filter == "all" || filter == "pending" || filter == "approved" || filter == "hidden"
}

func catalogPage(ctx context.Context, db *sql.DB, filter, after string) (catalogListing, error) {
	var page catalogListing
	// A racing decision must not put a toy in this page but leave it out of the totals.
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return page, err
	}
	defer tx.Rollback()
	err = tx.QueryRowContext(ctx, `SELECT count(*) FILTER (WHERE moderation_status='pending'),
		count(*) FILTER (WHERE moderation_status='approved'), count(*) FILTER (WHERE moderation_status='hidden')
		FROM toys`).Scan(&page.pending, &page.approved, &page.hidden)
	if err != nil {
		return page, err
	}
	query := catalogSelect + ` WHERE id>?`
	args := []any{after}
	if filter != "all" {
		query += ` AND moderation_status=?`
		args = append(args, filter)
	}
	rows, err := tx.QueryContext(ctx, query+` ORDER BY id LIMIT ?`, append(args, catalogPageSize+1)...)
	if err != nil {
		return page, err
	}
	defer rows.Close()
	page.items = make([]catalogToy, 0, catalogPageSize)
	for rows.Next() {
		if len(page.items) == catalogPageSize {
			page.more = true
			break
		}
		item, err := scanCatalogToy(rows)
		if err != nil {
			return page, err
		}
		page.items = append(page.items, item)
	}
	return page, rows.Err()
}

func catalogItem(ctx context.Context, db *sql.DB, reviewID string) (catalogToy, error) {
	return scanCatalogToy(db.QueryRowContext(ctx, catalogSelect+` WHERE review_id=?`, reviewID))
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
	var id string
	err = tx.QueryRowContext(ctx, `DELETE FROM toys WHERE review_id=? AND moderation_status=? RETURNING id`, reviewID, expected).Scan(&id)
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
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}
