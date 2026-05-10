package collector

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
)

// RawRow mirrors a row of pg_stat_statements that we care about.
type RawRow struct {
	QueryID         int64
	QueryHash       [16]byte
	QueryPreview    string
	Calls           int64
	TotalExecTimeMs float64
	MeanExecTimeMs  float64
	Rows            int64
	SharedBlksHit   int64
	SharedBlksRead  int64
}

// HashHex returns the query hash as 32 hex characters.
func (r RawRow) HashHex() string {
	return fmt.Sprintf("%x", r.QueryHash)
}

// Collector reads pg_stat_statements from a single Postgres database.
type Collector struct {
	pool *pgxpool.Pool
}

// New opens a pgx connection pool against the given URL with a 5s statement timeout.
// The pool is small (max 2) — the agent only ever runs one collection at a time.
func New(ctx context.Context, url string) (*Collector, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, fmt.Errorf("parse connection string: %w", err)
	}
	cfg.MaxConns = 2
	cfg.MinConns = 0
	if cfg.ConnConfig.RuntimeParams == nil {
		cfg.ConnConfig.RuntimeParams = map[string]string{}
	}
	cfg.ConnConfig.RuntimeParams["application_name"] = "pgblame-agent"
	cfg.ConnConfig.RuntimeParams["statement_timeout"] = "5000"

	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("connect: %w", err)
	}
	return &Collector{pool: pool}, nil
}

// Close releases the connection pool.
func (c *Collector) Close() {
	c.pool.Close()
}

// Ping runs SELECT 1 and reports whether pg_stat_statements is installed and readable.
func (c *Collector) Ping(ctx context.Context) (extInstalled bool, canRead bool, err error) {
	var one int
	if err := c.pool.QueryRow(ctx, "SELECT 1").Scan(&one); err != nil {
		return false, false, fmt.Errorf("SELECT 1: %w", err)
	}
	if err := c.pool.QueryRow(ctx,
		"SELECT EXISTS(SELECT 1 FROM pg_extension WHERE extname='pg_stat_statements')",
	).Scan(&extInstalled); err != nil {
		return false, false, fmt.Errorf("check extension: %w", err)
	}
	if !extInstalled {
		return false, false, nil
	}
	// We don't care about the rows; we only care that the query succeeds.
	if _, err := c.pool.Exec(ctx, "SELECT 1 FROM pg_stat_statements LIMIT 1"); err != nil {
		return true, false, fmt.Errorf("read pg_stat_statements: %w", err)
	}
	return true, true, nil
}

const collectQuery = `
SELECT
    queryid,
    query,
    calls,
    total_exec_time,
    mean_exec_time,
    rows,
    COALESCE(shared_blks_hit, 0),
    COALESCE(shared_blks_read, 0)
FROM pg_stat_statements
WHERE query NOT ILIKE '%pg_stat_statements%'
  AND query NOT ILIKE '%pgblame-agent%'
`

// Collect runs the pg_stat_statements query and returns one RawRow per row.
func (c *Collector) Collect(ctx context.Context) ([]RawRow, error) {
	rows, err := c.pool.Query(ctx, collectQuery)
	if err != nil {
		return nil, fmt.Errorf("query pg_stat_statements: %w", err)
	}
	defer rows.Close()

	var out []RawRow
	for rows.Next() {
		var r RawRow
		var queryText string
		if err := rows.Scan(
			&r.QueryID,
			&queryText,
			&r.Calls,
			&r.TotalExecTimeMs,
			&r.MeanExecTimeMs,
			&r.Rows,
			&r.SharedBlksHit,
			&r.SharedBlksRead,
		); err != nil {
			return nil, fmt.Errorf("scan: %w", err)
		}
		r.QueryHash = HashQuery(queryText)
		r.QueryPreview = preview(queryText, 120)
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rows: %w", err)
	}
	return out, nil
}

// HashQuery returns the first 16 bytes of sha256(normalized query text).
// Normalization: collapse whitespace and trim. pg_stat_statements already
// parameterizes literals, so this is enough to make the hash stable across
// extension resets and queryid reuse.
func HashQuery(q string) [16]byte {
	normalized := strings.Join(strings.Fields(q), " ")
	full := sha256.Sum256([]byte(normalized))
	var out [16]byte
	copy(out[:], full[:16])
	return out
}

func preview(q string, max int) string {
	q = strings.Join(strings.Fields(q), " ")
	if len(q) > max {
		return q[:max]
	}
	return q
}
