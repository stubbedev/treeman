package mysql

import (
	"context"
	"fmt"

	"github.com/stubbedev/treeman/internal/db/ident"
	"github.com/stubbedev/treeman/internal/db/row_count"
)

// nonEmptyTables lists up to row_count.SampleLimit of `db`'s base tables
// — the ones information_schema estimates are smallest but non-empty.
// Estimates only PICK the sample; exact counts decide.
func (d *Driver) nonEmptyTables(ctx context.Context, db string) ([]string, error) {
	rows, err := d.DB.QueryContext(ctx, `
		SELECT TABLE_NAME FROM information_schema.TABLES
		WHERE TABLE_SCHEMA = ? AND TABLE_TYPE = 'BASE TABLE' AND TABLE_ROWS > 0
		ORDER BY TABLE_ROWS ASC
		LIMIT ?`, db, row_count.SampleLimit)
	if err != nil {
		return nil, fmt.Errorf("row-count sample list %s: %w", db, err)
	}
	defer func() { _ = rows.Close() }()
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		tables = append(tables, name)
	}
	return tables, rows.Err()
}

// countOf counts one table with identifier validation + quoting.
func (d *Driver) countOf(ctx context.Context, db, table string) (int64, error) {
	if err := ident.ValidateMySQL(db); err != nil {
		return 0, err
	}
	tableQ, err := ident.QuoteMySQL(table)
	if err != nil {
		return 0, err
	}
	var n int64
	if err := d.DB.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM `"+db+"`."+tableQ).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

// RowCountSample returns exact row counts for a small sample of `db`'s
// tables (see nonEmptyTables). Capture/restore verification compares
// the source's sample against the copy's; an empty map means "no table
// the catalog believes non-empty" and is NOT a verification failure.
func (d *Driver) RowCountSample(ctx context.Context, db string) (map[string]int64, error) {
	return row_count.Sample(ctx, d.nonEmptyTables, d.countOf, db)
}

// RowCountsFor returns exact row counts for the NAMED tables in `db`.
// Capture verification uses it to count the SOURCE's sample tables in
// the COPY — by name, so the copy's own catalog estimates never decide.
func (d *Driver) RowCountsFor(ctx context.Context, db string, tables []string) (map[string]int64, error) {
	if err := ident.ValidateMySQL(db); err != nil {
		return nil, err
	}
	return row_count.CountsFor(ctx, d.countOf, db, tables)
}
