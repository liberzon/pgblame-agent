// Package buffer is the agent's local SQLite buffer.
//
// It owns two responsibilities:
//
//  1. last_raw: the most recent raw counters per query_hash, so each tick
//     can compute deltas against the previous tick. This lets us recover
//     correctly across pg_stat_statements_reset() and queryid reuse — a
//     reset shows up as the new counters being smaller than the previous
//     tick, which we treat as "fresh start" for that hash.
//
//  2. outbox: a durable queue of payloads waiting to be POSTed to
//     /v1/snapshots. Survives agent restart; pruned after a successful
//     POST or after 1h of failed retries.
package buffer

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"
)

// LastRaw is the most recent absolute counters we observed for a query.
type LastRaw struct {
	QueryHash       [16]byte
	QueryID         int64
	Calls           int64
	TotalExecTimeMs float64
	Rows            int64
	SharedBlksHit   int64
	SharedBlksRead  int64
	QueryPreview    string
	CapturedAt      time.Time
}

// OutboxItem is a payload pending upload.
type OutboxItem struct {
	ID         int64
	CapturedAt time.Time
	Payload    []byte
	Attempts   int
}

type Buffer struct {
	db   *sql.DB
	path string
}

// Open opens (or creates) the SQLite database at <dataDir>/agent.db and
// applies the schema. dataDir is created if missing.
func Open(dataDir string) (*Buffer, error) {
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, fmt.Errorf("mkdir data dir: %w", err)
	}
	path := filepath.Join(dataDir, "agent.db")
	// Cache=shared + WAL keeps us safe across the single goroutine that
	// uses this; if we ever go concurrent, the *sql.DB pool serializes
	// writes anyway.
	db, err := sql.Open("sqlite", path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	db.SetMaxOpenConns(1) // SQLite + a single writer is the simplest correct mode.
	if err := applySchema(db); err != nil {
		db.Close()
		return nil, err
	}
	return &Buffer{db: db, path: path}, nil
}

func (b *Buffer) Close() error { return b.db.Close() }

func (b *Buffer) Path() string { return b.path }

const schema = `
CREATE TABLE IF NOT EXISTS settings (
    key   TEXT PRIMARY KEY,
    value TEXT
);

CREATE TABLE IF NOT EXISTS last_raw (
    query_hash         BLOB PRIMARY KEY,
    queryid            INTEGER,
    calls              INTEGER NOT NULL,
    total_exec_time_ms REAL    NOT NULL,
    rows               INTEGER NOT NULL,
    shared_blks_hit    INTEGER,
    shared_blks_read   INTEGER,
    query_preview      TEXT,
    captured_at        TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS outbox (
    id                 INTEGER PRIMARY KEY AUTOINCREMENT,
    captured_at        TEXT NOT NULL,
    payload_json       TEXT NOT NULL,
    attempts           INTEGER NOT NULL DEFAULT 0,
    last_error         TEXT,
    next_retry_at      TEXT
);
CREATE INDEX IF NOT EXISTS outbox_send_idx ON outbox(next_retry_at);
`

func applySchema(db *sql.DB) error {
	if _, err := db.Exec(schema); err != nil {
		return fmt.Errorf("apply schema: %w", err)
	}
	return nil
}

// GetLastRaw returns the previous tick's row for hash. (nil, nil) on miss.
func (b *Buffer) GetLastRaw(ctx context.Context, hash [16]byte) (*LastRaw, error) {
	row := b.db.QueryRowContext(ctx, `
        SELECT queryid, calls, total_exec_time_ms, rows,
               shared_blks_hit, shared_blks_read, query_preview, captured_at
        FROM last_raw WHERE query_hash = ?`, hash[:])
	var out LastRaw
	out.QueryHash = hash
	var capturedAt string
	var hit, read sql.NullInt64
	var qid sql.NullInt64
	var preview sql.NullString
	if err := row.Scan(&qid, &out.Calls, &out.TotalExecTimeMs, &out.Rows,
		&hit, &read, &preview, &capturedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	if qid.Valid {
		out.QueryID = qid.Int64
	}
	out.SharedBlksHit = hit.Int64
	out.SharedBlksRead = read.Int64
	out.QueryPreview = preview.String
	t, err := time.Parse(time.RFC3339Nano, capturedAt)
	if err != nil {
		return nil, fmt.Errorf("parse captured_at: %w", err)
	}
	out.CapturedAt = t
	return &out, nil
}

// PutLastRaw upserts the row.
func (b *Buffer) PutLastRaw(ctx context.Context, r LastRaw) error {
	_, err := b.db.ExecContext(ctx, `
        INSERT INTO last_raw(query_hash, queryid, calls, total_exec_time_ms,
            rows, shared_blks_hit, shared_blks_read, query_preview, captured_at)
        VALUES (?,?,?,?,?,?,?,?,?)
        ON CONFLICT(query_hash) DO UPDATE SET
          queryid            = excluded.queryid,
          calls              = excluded.calls,
          total_exec_time_ms = excluded.total_exec_time_ms,
          rows               = excluded.rows,
          shared_blks_hit    = excluded.shared_blks_hit,
          shared_blks_read   = excluded.shared_blks_read,
          query_preview      = excluded.query_preview,
          captured_at        = excluded.captured_at`,
		r.QueryHash[:], r.QueryID, r.Calls, r.TotalExecTimeMs, r.Rows,
		r.SharedBlksHit, r.SharedBlksRead, r.QueryPreview,
		r.CapturedAt.UTC().Format(time.RFC3339Nano))
	return err
}

// EnqueuePayload stores a payload for later upload.
func (b *Buffer) EnqueuePayload(ctx context.Context, capturedAt time.Time, payload []byte) error {
	_, err := b.db.ExecContext(ctx, `
        INSERT INTO outbox(captured_at, payload_json, next_retry_at)
        VALUES (?, ?, ?)`,
		capturedAt.UTC().Format(time.RFC3339Nano),
		string(payload),
		time.Now().UTC().Format(time.RFC3339Nano))
	return err
}

// DrainBatch returns up to limit ready-to-send outbox items, oldest first.
func (b *Buffer) DrainBatch(ctx context.Context, now time.Time, limit int) ([]OutboxItem, error) {
	rows, err := b.db.QueryContext(ctx, `
        SELECT id, captured_at, payload_json, attempts
        FROM outbox
        WHERE next_retry_at IS NULL OR next_retry_at <= ?
        ORDER BY id ASC
        LIMIT ?`, now.UTC().Format(time.RFC3339Nano), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []OutboxItem
	for rows.Next() {
		var it OutboxItem
		var capturedAt, payload string
		if err := rows.Scan(&it.ID, &capturedAt, &payload, &it.Attempts); err != nil {
			return nil, err
		}
		t, err := time.Parse(time.RFC3339Nano, capturedAt)
		if err != nil {
			return nil, err
		}
		it.CapturedAt = t
		it.Payload = []byte(payload)
		items = append(items, it)
	}
	return items, rows.Err()
}

// AckOutbox deletes successfully-sent items.
func (b *Buffer) AckOutbox(ctx context.Context, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	stmt, err := tx.PrepareContext(ctx, `DELETE FROM outbox WHERE id = ?`)
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	defer stmt.Close()
	for _, id := range ids {
		if _, err := stmt.ExecContext(ctx, id); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}

// RetryLater marks an outbox row failed, increments attempts, sets next_retry_at.
func (b *Buffer) RetryLater(ctx context.Context, id int64, errMsg string, nextRetryAt time.Time) error {
	_, err := b.db.ExecContext(ctx, `
        UPDATE outbox
        SET attempts = attempts + 1,
            last_error = ?,
            next_retry_at = ?
        WHERE id = ?`,
		errMsg, nextRetryAt.UTC().Format(time.RFC3339Nano), id)
	return err
}

// PruneStale drops outbox rows captured before olderThan. The agent calls
// this with now-1h on every tick (per the design: drop after 1h of buffered).
func (b *Buffer) PruneStale(ctx context.Context, olderThan time.Time) (int64, error) {
	res, err := b.db.ExecContext(ctx, `
        DELETE FROM outbox WHERE captured_at < ?`,
		olderThan.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
