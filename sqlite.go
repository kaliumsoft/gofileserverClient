package main

import (
	"context"
	"database/sql"
	"net/url"
	"path/filepath"
	"strings"

	_ "modernc.org/sqlite"
)

func openSQLite(ctx context.Context, filename string) (*sql.DB, error) {
	name := filepath.ToSlash(filename)
	if !strings.HasPrefix(name, "/") {
		name = "/" + name
	}
	// WAL with synchronous=NORMAL syncs at checkpoints, not every commit: a per-file baseline write stays cheap.
	// Trade-off: after a power loss the last few commits may be missing.
	uri := url.URL{Scheme: "file", Path: name, RawQuery: "_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)"}
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err = db.PingContext(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

type statement struct {
	SQL  string
	Args []any
}

func transaction(ctx context.Context, db *sql.DB, statements []statement) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, s := range statements {
		if _, err = tx.ExecContext(ctx, s.SQL, s.Args...); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Materialize rows before callers issue another statement on the same connection.
func queryRows(ctx context.Context, db *sql.DB, query string, args ...any) ([][]any, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	var values [][]any
	dest := make([]any, len(cols))
	for rows.Next() {
		row := make([]any, len(cols))
		for i := range row {
			dest[i] = &row[i]
		}
		if err = rows.Scan(dest...); err != nil {
			return nil, err
		}
		values = append(values, row)
	}
	return values, rows.Err()
}
