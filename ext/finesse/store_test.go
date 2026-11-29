package main

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

func TestBind_SQLitePassthrough(t *testing.T) {
	q := "SELECT id FROM t WHERE channel = ? AND id > ?"
	if got := bind(q, false); got != q {
		t.Fatalf("expected passthrough, got %q", got)
	}
}

func TestBind_PostgresNumbersPlaceholders(t *testing.T) {
	got := bind("SELECT id FROM t WHERE channel = ? AND id > ?", true)
	want := "SELECT id FROM t WHERE channel = $1 AND id > $2"
	if got != want {
		t.Fatalf("expected %q, got %q", want, got)
	}
}

// Every pooled SQLite connection, not just the first, must wait on locks and
// read in WAL mode; the pool stays bounded and keeps its connections idle.
func TestOpenDB_SQLitePragmasOnEveryPooledConnection(t *testing.T) {
	db, err := openDB(Config{DBPath: t.TempDir() + "/cable.db"})
	if err != nil {
		t.Fatalf("openDB: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	ctx := context.Background()
	n := sqliteMaxConns()
	for i := range n {
		// Hold each connection so the next Conn call opens a new one.
		conn, err := db.Conn(ctx)
		if err != nil {
			t.Fatalf("conn %d: %v", i, err)
		}
		defer conn.Close()

		var timeout int
		if err := conn.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&timeout); err != nil {
			t.Fatalf("conn %d busy_timeout: %v", i, err)
		}
		if timeout != 5000 {
			t.Errorf("conn %d: busy_timeout = %d, want 5000", i, timeout)
		}
		var mode string
		if err := conn.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil {
			t.Fatalf("conn %d journal_mode: %v", i, err)
		}
		if mode != "wal" {
			t.Errorf("conn %d: journal_mode = %q, want wal", i, mode)
		}
	}
	if got := db.Stats().OpenConnections; got != n {
		t.Fatalf("open connections = %d, want %d", got, n)
	}

	// The pool is full: one more connection must wait, not open.
	short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if conn, err := db.Conn(short); !errors.Is(err, context.DeadlineExceeded) {
		if conn != nil {
			conn.Close()
		}
		t.Fatalf("connection %d beyond the cap: err = %v, want deadline exceeded", n+1, err)
	}
}

// More channels than pooled connections, all polling, while new subscribers
// replay from the table: the bounded pool must queue, never deadlock.
func TestOpenDB_SQLiteBoundedPoolServesMoreChannelsThanConnections(t *testing.T) {
	db, err := openDB(Config{DBPath: t.TempDir() + "/cable.db"})
	if err != nil {
		t.Fatalf("openDB: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(`CREATE TABLE solid_cable_messages (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		channel TEXT NOT NULL,
		payload TEXT NOT NULL
	)`); err != nil {
		t.Fatalf("create table: %v", err)
	}

	cfg := testConfig()
	cfg.PollInterval = time.Millisecond
	r := newBroadcasterRegistry(db, cfg)
	t.Cleanup(r.stopAll)

	channels := make([]string, 4*sqliteMaxConns())
	for i := range channels {
		channels[i] = fmt.Sprintf("chan-%d", i)
		insertMessage(t, db, channels[i], "<div>old</div>")
	}

	// lastID 0 is below each new broadcaster's floor, so every subscribe
	// replays from the table while earlier broadcasters keep polling.
	subs := make([]chan []message, len(channels))
	var wg sync.WaitGroup
	for i, channel := range channels {
		wg.Go(func() {
			ch, catchup := r.subscribe(channel, 0)
			if len(catchup) != 1 || catchup[0].html != "<div>old</div>" {
				t.Errorf("%s: catchup = %+v, want the old row", channel, catchup)
			}
			subs[i] = ch
		})
	}
	subscribed := make(chan struct{})
	go func() { wg.Wait(); close(subscribed) }()
	select {
	case <-subscribed:
	case <-time.After(10 * time.Second):
		t.Fatal("subscribes did not finish: pool starved or deadlocked")
	}

	for _, channel := range channels {
		insertMessage(t, db, channel, "<div>new</div>")
	}
	deadline := time.After(10 * time.Second)
	for i, ch := range subs {
		select {
		case msgs := <-ch:
			if msgs[0].html != "<div>new</div>" {
				t.Fatalf("%s: got %+v", channels[i], msgs)
			}
		case <-deadline:
			t.Fatalf("%s: live row not delivered: pool starved or deadlocked", channels[i])
		}
	}
}
