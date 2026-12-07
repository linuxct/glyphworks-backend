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

func catalogPage(ctx context.Context, db *sql.DB, after string) ([]catalogToy, bool, error) {
	rows, err := db.QueryContext(ctx, catalogSelect+` WHERE id>? ORDER BY id LIMIT ?`, after, catalogPageSize+1)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	items := make([]catalogToy, 0, catalogPageSize)
	for rows.Next() {
		if len(items) == catalogPageSize {
			return items, true, nil
		}
		item, err := scanCatalogToy(rows)
		if err != nil {
			return nil, false, err
		}
		items = append(items, item)
	}
	return items, false, rows.Err()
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
