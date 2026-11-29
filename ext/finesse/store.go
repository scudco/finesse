package main

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"runtime"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	_ "github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"
)

// notifyChannel is the pg_notify channel the trigger fires and the server
// LISTENs on. Payloads carry only the cable channel name, never the message,
// so the 8000-byte NOTIFY limit cannot apply.
const notifyChannel = "finesse_messages"

// Connection pool bounds. Who uses the pool: each broadcaster's poll
// goroutine runs one query at a time and holds its connection only while it
// scans the rows (database/sql releases it when Next returns false, before
// poll takes b.mu). The seed query in newBroadcaster and replay run under the
// registry lock, so subscribes add at most one more. Peak demand is therefore
// active channels + 1 short queries. No caller holds a pooled connection
// while waiting for a lock or a second connection, so a full pool only queues
// callers until a poll finishes; it cannot deadlock. The pg_notify listener
// and setupNotify use their own pgx connections, outside this pool.
const (
	// PostgreSQL: every connection is a backend process counted against
	// max_connections (default 100), which Rails' Puma, job and cable pools
	// share. Polls are single indexed queries every PollInterval (1s by
	// default; NOTIFY wakeups between), so 100 busy channels keep well under
	// one connection busy on average; 10 absorbs notify bursts. Total from
	// Finesse: at most 10 pooled + 1 LISTEN connection.
	pgMaxConns = 10
	// Recycle connections so a failover, DNS change or pooler rebalance is
	// picked up, and close idle ones so quiet periods give slots back.
	pgConnMaxLifetime = 30 * time.Minute
	pgConnMaxIdleTime = 5 * time.Minute
)

// sqliteMaxConns caps SQLite connections. Finesse only reads; Rails is the
// single writer, and in WAL mode readers block neither each other nor the
// writer, so several connections are safe. modernc.org/sqlite runs queries
// in-process on the calling goroutine, so connections beyond the CPU count
// add page caches but no throughput. The floor of 4 keeps a replay from
// queueing behind polls on small machines.
func sqliteMaxConns() int { return max(4, runtime.GOMAXPROCS(0)) }

// sqlitePragmas apply to every connection the pool opens: busy_timeout is
// per connection, so a one-off PRAGMA Exec would configure only one of them.
// modernc.org/sqlite runs busy_timeout before the other _pragma values.
// WAL lets the Go server read while Rails writes concurrently.
const sqlitePragmas = "_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"

// openDB opens the SolidCable messages database for the configured backend.
func openDB(cfg Config) (*sql.DB, error) {
	if cfg.Postgres() {
		db, err := sql.Open("pgx", cfg.DBURL)
		if err != nil {
			return nil, err
		}
		db.SetMaxOpenConns(pgMaxConns)
		// Idle = open: Go's default of 2 idle connections closes and reopens
		// a backend whenever more than 2 channels poll at once.
		db.SetMaxIdleConns(pgMaxConns)
		db.SetConnMaxLifetime(pgConnMaxLifetime)
		db.SetConnMaxIdleTime(pgConnMaxIdleTime)
		return db, nil
	}
	sep := "?"
	if strings.Contains(cfg.DBPath, "?") {
		sep = "&" // keep any query parameters the path already carries
	}
	db, err := sql.Open("sqlite", cfg.DBPath+sep+sqlitePragmas)
	if err != nil {
		return nil, err
	}
	n := sqliteMaxConns()
	db.SetMaxOpenConns(n)
	// Idle = open, no lifetime: a local file has no server-side resources to
	// recycle, and reopening means re-running the pragmas and reparsing the
	// schema on the 10ms poll path.
	db.SetMaxIdleConns(n)
	db.SetConnMaxLifetime(0)
	// Pragmas now run when a connection opens; surface a failure at startup.
	if err := db.Ping(); err != nil {
		log.Printf("sqlite: %v", err)
	}
	return db, nil
}

// bind rewrites `?` placeholders to `$1..$n` for PostgreSQL.
func bind(query string, postgres bool) string {
	if !postgres {
		return query
	}
	var b strings.Builder
	n := 0
	for _, c := range query {
		if c == '?' {
			n++
			fmt.Fprintf(&b, "$%d", n)
		} else {
			b.WriteRune(c)
		}
	}
	return b.String()
}

// setupNotify installs an AFTER INSERT trigger that NOTIFYs each new row's
// channel name, waking that channel's broadcaster without waiting for the
// poll ticker. Requires PostgreSQL 14+ (CREATE OR REPLACE TRIGGER).
func setupNotify(ctx context.Context, cfg Config) error {
	conn, err := pgx.Connect(ctx, cfg.DBURL)
	if err != nil {
		return err
	}
	defer conn.Close(ctx)

	// TableName is validated in ParseConfig (alphanumeric and underscores).
	ddl := fmt.Sprintf(`
CREATE OR REPLACE FUNCTION finesse_notify() RETURNS trigger AS $fn$
BEGIN
  PERFORM pg_notify('%s', convert_from(NEW.channel, 'UTF8'));
  RETURN NULL;
END
$fn$ LANGUAGE plpgsql;
CREATE OR REPLACE TRIGGER finesse_notify AFTER INSERT ON %s
  FOR EACH ROW EXECUTE FUNCTION finesse_notify();`, notifyChannel, cfg.TableName)
	_, err = conn.Exec(ctx, ddl)
	return err
}

// listenNotify wakes broadcasters from pg_notify until ctx is cancelled.
// On connection errors it reconnects after 1s; the poll ticker remains the
// safety net for notifications missed while disconnected.
func listenNotify(ctx context.Context, cfg Config, registry *broadcasterRegistry) {
	for {
		if err := waitForNotifications(ctx, cfg, registry); err != nil && ctx.Err() == nil {
			log.Printf("pg listen: %v (reconnecting in 1s)", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

func waitForNotifications(ctx context.Context, cfg Config, registry *broadcasterRegistry) error {
	conn, err := pgx.Connect(ctx, cfg.DBURL)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())

	if _, err := conn.Exec(ctx, "LISTEN "+notifyChannel); err != nil {
		return err
	}
	for {
		n, err := conn.WaitForNotification(ctx)
		if err != nil {
			return err
		}
		registry.wake(n.Payload)
	}
}
