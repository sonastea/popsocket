package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	// connectTimeout is instead of the 2 minutes of pgxpool.
	connectTimeout = 5 * time.Second

	// statementTimeout is longer than any query is waited for. PostgreSQL stops those
	// that it wasn't told to cancel, for example because the connection broke.
	statementTimeout = 15 * time.Second

	// lockTimeout is shorter than saving a message is waited for. The error then says
	// that it's because of a lock, and the connection can still be used.
	lockTimeout = 4 * time.Second
)

// DB abstracts the database operations used by PopSocket's stores.
type DB interface {
	Begin(ctx context.Context) (pgx.Tx, error)
	BeginTx(ctx context.Context, txOptions pgx.TxOptions) (pgx.Tx, error)
	Exec(ctx context.Context, query string, args ...interface{}) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, query string, args ...interface{}) pgx.Row
	SendBatch(ctx context.Context, batch *pgx.Batch) pgx.BatchResults
	Ping(ctx context.Context) error
	Close()
}

// PoolStats is how busy the connections of a pool are, since it was created.
type PoolStats struct {
	// WaitTime is how long was waited for a connection, including to open one.
	WaitTime time.Duration
	// Waits is how often that was.
	Waits int64
	// GaveUp is how often there was none in time.
	GaveUp int64
	InUse  int32
	Max    int32
}

// PoolReporter is a DB with a pool of connections, which NewPostgres returns.
type PoolReporter interface {
	PoolStats() PoolStats
}

// IsNoRows reports whether err is a pgx or database/sql no-rows error.
func IsNoRows(err error) bool {
	return errors.Is(err, pgx.ErrNoRows) || errors.Is(err, sql.ErrNoRows)
}

// IsForeignKeyViolation reports whether err is a Postgres foreign key constraint violation.
func IsForeignKeyViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23503"
}

// NewPostgres creates a DB backed by a pgx connection pool. Timeouts that are in the
// connection string are used instead of the default ones.
func NewPostgres(ctx context.Context, connString string) (DB, error) {
	config, err := pgxpool.ParseConfig(connString)
	if err != nil {
		return nil, fmt.Errorf("unable to parse connection string: %w", err)
	}
	// Idle connections are pinged before they're used. Without a timeout, one
	// that silently broke holds up the request.
	config.PingTimeout = 2 * time.Second
	if config.ConnConfig.ConnectTimeout == 0 {
		config.ConnConfig.ConnectTimeout = connectTimeout
	}
	for name, timeout := range map[string]time.Duration{
		"statement_timeout": statementTimeout,
		"lock_timeout":      lockTimeout,
	} {
		if _, ok := config.ConnConfig.RuntimeParams[name]; !ok {
			config.ConnConfig.RuntimeParams[name] = strconv.FormatInt(timeout.Milliseconds(), 10)
		}
	}

	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		return nil, fmt.Errorf("unable to create connection pool: %w", err)
	}

	return &postgres{pool: pool}, nil
}
