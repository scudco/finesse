package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

// setupTestDB creates an in-memory SQLite database with the solid_cable_messages
// table and returns the db handle plus a cleanup function.
func setupTestDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	_, err = db.Exec(`CREATE TABLE solid_cable_messages (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		channel TEXT NOT NULL,
		payload TEXT NOT NULL
	)`)
	if err != nil {
		t.Fatalf("create table: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func insertMessage(t *testing.T, db *sql.DB, channel, html string) int64 {
	t.Helper()
	payload, _ := json.Marshal(html)
	res, err := db.Exec(
		"INSERT INTO solid_cable_messages (channel, payload) VALUES (?, ?)",
		[]byte(channel), payload,
	)
	if err != nil {
		t.Fatalf("insert: %v", err)
	}
	id, _ := res.LastInsertId()
	return id
}

func testConfig() Config {
	return Config{
		TableName:    "solid_cable_messages",
		PollInterval: 5 * time.Millisecond,
	}
}

func TestBroadcaster_SubscribeFreshConnection(t *testing.T) {
	db := setupTestDB(t)
	cfg := testConfig()

	// Insert a message before creating the broadcaster.
	insertMessage(t, db, "chat", "<div>old</div>")

	b := newBroadcaster(db, "chat", cfg)
	defer b.stop()

	// Fresh connection (lastID = -1) should get no catchup.
	ch, catchup := b.subscribe(-1)
	defer b.unsubscribe(ch)

	if len(catchup) != 0 {
		t.Fatalf("expected no catchup for fresh connection, got %d", len(catchup))
	}
}

func TestBroadcaster_SubscribeWithLastID(t *testing.T) {
	db := setupTestDB(t)
	cfg := testConfig()

	b := newBroadcaster(db, "chat", cfg)
	defer b.stop()

	// Insert after broadcaster is created so the poll loop picks them up.
	id1 := insertMessage(t, db, "chat", "<div>first</div>")
	insertMessage(t, db, "chat", "<div>second</div>")

	// Wait for poll to buffer the messages.
	time.Sleep(30 * time.Millisecond)

	// Reconnect with last seen id1 — should get second message as catchup.
	ch, catchup := b.subscribe(id1)
	defer b.unsubscribe(ch)

	if len(catchup) != 1 {
		t.Fatalf("expected 1 catchup message, got %d", len(catchup))
	}
	if catchup[0].html != "<div>second</div>" {
		t.Fatalf("unexpected catchup html: %q", catchup[0].html)
	}
}

func TestBroadcaster_LiveDelivery(t *testing.T) {
	db := setupTestDB(t)
	cfg := testConfig()

	b := newBroadcaster(db, "chat", cfg)
	t.Cleanup(b.stop) // stop before db.Close()

	ch, _ := b.subscribe(-1)
	defer b.unsubscribe(ch)

	// Insert after subscribing.
	insertMessage(t, db, "chat", "<div>live</div>")

	select {
	case msgs := <-ch:
		if len(msgs) != 1 || msgs[0].html != "<div>live</div>" {
			t.Fatalf("unexpected message: %+v", msgs)
		}
	case <-time.After(200 * time.Millisecond):
		t.Fatal("timed out waiting for live message")
	}
}

func TestBroadcaster_ChannelIsolation(t *testing.T) {
	db := setupTestDB(t)
	cfg := testConfig()

	b := newBroadcaster(db, "chat", cfg)
	defer b.stop()

	ch, _ := b.subscribe(-1)
	defer b.unsubscribe(ch)

	// Insert to a different channel.
	insertMessage(t, db, "other", "<div>wrong channel</div>")

	select {
	case msgs := <-ch:
		t.Fatalf("should not receive messages from other channel: %+v", msgs)
	case <-time.After(30 * time.Millisecond):
		// Expected: no message received.
	}
}

func TestBroadcaster_MultipleClients(t *testing.T) {
	db := setupTestDB(t)
	cfg := testConfig()

	b := newBroadcaster(db, "chat", cfg)
	defer b.stop()

	ch1, _ := b.subscribe(-1)
	defer b.unsubscribe(ch1)
	ch2, _ := b.subscribe(-1)
	defer b.unsubscribe(ch2)

	insertMessage(t, db, "chat", "<div>broadcast</div>")

	for i, ch := range []chan []message{ch1, ch2} {
		select {
		case msgs := <-ch:
			if msgs[0].html != "<div>broadcast</div>" {
				t.Fatalf("client %d: unexpected html: %q", i, msgs[0].html)
			}
		case <-time.After(200 * time.Millisecond):
			t.Fatalf("client %d: timed out", i)
		}
	}
}

func TestBroadcaster_Unsubscribe(t *testing.T) {
	db := setupTestDB(t)
	cfg := testConfig()

	b := newBroadcaster(db, "chat", cfg)
	defer b.stop()

	ch, _ := b.subscribe(-1)
	b.unsubscribe(ch)

	b.mu.Lock()
	count := len(b.clients)
	b.mu.Unlock()

	if count != 0 {
		t.Fatalf("expected 0 clients after unsubscribe, got %d", count)
	}
}

func TestBroadcaster_BufferLimit(t *testing.T) {
	db := setupTestDB(t)
	cfg := testConfig()

	// Insert more than bufferSize messages.
	for i := 0; i < bufferSize+10; i++ {
		insertMessage(t, db, "chat", fmt.Sprintf("<div>msg-%d</div>", i))
	}

	b := newBroadcaster(db, "chat", cfg)
	defer b.stop()

	// Wait for poll.
	time.Sleep(30 * time.Millisecond)

	b.mu.Lock()
	bufLen := len(b.buffer)
	b.mu.Unlock()

	if bufLen > bufferSize {
		t.Fatalf("buffer exceeded max size: %d > %d", bufLen, bufferSize)
	}
}

func TestBroadcasterRegistry_SubscribeGetOrCreate(t *testing.T) {
	db := setupTestDB(t)
	cfg := testConfig()

	r := newBroadcasterRegistry(db, cfg)
	defer r.stopAll()

	r.subscribe("chat", -1)
	r.subscribe("chat", -1)
	r.subscribe("other", -1)

	r.mu.Lock()
	count := len(r.broadcasters)
	chatClients := len(r.broadcasters["chat"].clients)
	r.mu.Unlock()

	if count != 2 {
		t.Fatalf("expected 2 broadcasters, got %d", count)
	}
	if chatClients != 2 {
		t.Fatalf("expected 2 clients on shared broadcaster, got %d", chatClients)
	}
}

func TestBroadcasterRegistry_ReapOnLastUnsubscribe(t *testing.T) {
	db := setupTestDB(t)
	cfg := testConfig()

	r := newBroadcasterRegistry(db, cfg)
	defer r.stopAll()

	ch1, _ := r.subscribe("chat", -1)
	ch2, _ := r.subscribe("chat", -1)

	r.mu.Lock()
	b := r.broadcasters["chat"]
	r.mu.Unlock()

	r.unsubscribe("chat", ch1)

	r.mu.Lock()
	_, ok := r.broadcasters["chat"]
	r.mu.Unlock()
	if !ok {
		t.Fatal("broadcaster reaped while a client remained")
	}

	r.unsubscribe("chat", ch2)

	r.mu.Lock()
	_, ok = r.broadcasters["chat"]
	r.mu.Unlock()
	if ok {
		t.Fatal("broadcaster still registered after last unsubscribe")
	}

	select {
	case <-b.doneCh:
	case <-time.After(time.Second):
		t.Fatal("poll goroutine still running after reap")
	}
}

func TestBroadcasterRegistry_ResubscribeAfterReap(t *testing.T) {
	db := setupTestDB(t)
	cfg := testConfig()

	r := newBroadcasterRegistry(db, cfg)
	defer r.stopAll()

	ch1, _ := r.subscribe("chat", -1)
	r.unsubscribe("chat", ch1)

	// Rows inserted while nobody listens must not replay to the next client.
	insertMessage(t, db, "chat", "<div>while-idle</div>")

	ch2, catchup := r.subscribe("chat", -1)
	defer r.unsubscribe("chat", ch2)

	if len(catchup) != 0 {
		t.Fatalf("expected no catch-up after reap, got %d messages", len(catchup))
	}

	insertMessage(t, db, "chat", "<div>live</div>")
	select {
	case msgs := <-ch2:
		if len(msgs) != 1 || msgs[0].html != "<div>live</div>" {
			t.Fatalf("unexpected live messages after resubscribe: %v", msgs)
		}
	case <-time.After(time.Second):
		t.Fatal("no live delivery after resubscribe")
	}
}

func TestBroadcasterRegistry_JoinLeaveRace(t *testing.T) {
	db := setupTestDB(t)
	cfg := testConfig()

	r := newBroadcasterRegistry(db, cfg)
	defer r.stopAll()

	for range 200 {
		chOld, _ := r.subscribe("chat", -1)

		var chNew chan []message
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			r.unsubscribe("chat", chOld)
		}()
		go func() {
			defer wg.Done()
			chNew, _ = r.subscribe("chat", -1)
		}()
		wg.Wait()

		// The joining client must be registered on the live broadcaster,
		// whichever side won the race.
		r.mu.Lock()
		b, ok := r.broadcasters["chat"]
		r.mu.Unlock()
		if !ok {
			t.Fatal("no broadcaster while a client is subscribed")
		}
		b.mu.Lock()
		_, registered := b.clients[chNew]
		b.mu.Unlock()
		if !registered {
			t.Fatal("joining client lost during reap race")
		}

		r.unsubscribe("chat", chNew)
	}

	r.mu.Lock()
	leaked := len(r.broadcasters)
	r.mu.Unlock()
	if leaked != 0 {
		t.Fatalf("leaked %d broadcasters after all clients left", leaked)
	}
}

func TestBroadcaster_WakeTriggersImmediatePoll(t *testing.T) {
	db := setupTestDB(t)
	cfg := testConfig()
	cfg.PollInterval = time.Hour // only wake() can deliver within the test
	b := newBroadcaster(db, "chat", cfg)
	defer b.stop()

	ch, catchup := b.subscribe(-1)
	if len(catchup) != 0 {
		t.Fatalf("expected no catchup, got %d", len(catchup))
	}

	insertMessage(t, db, "chat", "<div>hi</div>")
	b.wake()

	select {
	case msgs := <-ch:
		if len(msgs) != 1 || msgs[0].html != "<div>hi</div>" {
			t.Fatalf("unexpected messages: %+v", msgs)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("wake did not trigger a poll")
	}
}

func TestBroadcasterRegistry_WakeRoutesToChannel(t *testing.T) {
	db := setupTestDB(t)
	cfg := testConfig()
	cfg.PollInterval = time.Hour
	r := newBroadcasterRegistry(db, cfg)
	defer r.stopAll()

	ch, _ := r.subscribe("chat", -1)
	defer r.unsubscribe("chat", ch)

	r.wake("nobody-listening") // must not panic or create a broadcaster

	insertMessage(t, db, "chat", "<div>pg</div>")
	r.wake("chat")

	select {
	case msgs := <-ch:
		if len(msgs) != 1 || msgs[0].html != "<div>pg</div>" {
			t.Fatalf("unexpected messages: %+v", msgs)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("registry wake did not reach the broadcaster")
	}
}

// setupFileDB is setupTestDB on a WAL file, for tests that read and write
// from several goroutines (separate :memory: connections are separate databases).
func setupFileDB(t *testing.T) *sql.DB {
	t.Helper()
	dsn := "file:" + t.TempDir() + "/cable.db?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	if _, err := db.Exec(`CREATE TABLE solid_cable_messages (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		channel TEXT NOT NULL,
		payload TEXT NOT NULL
	)`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func TestBroadcasterRegistry_ReconnectAfterReapReplaysFromTable(t *testing.T) {
	db := setupFileDB(t)
	cfg := testConfig()

	r := newBroadcasterRegistry(db, cfg)
	defer r.stopAll()

	ch1, _ := r.subscribe("chat", -1)
	seen := insertMessage(t, db, "chat", "<div>seen</div>")
	select {
	case <-ch1:
	case <-time.After(time.Second):
		t.Fatal("no live delivery")
	}
	r.unsubscribe("chat", ch1) // last client leaves, broadcaster is reaped

	insertMessage(t, db, "chat", "<div>missed-1</div>")
	insertMessage(t, db, "chat", "<div>missed-2</div>")
	insertMessage(t, db, "other", "<div>elsewhere</div>")

	ch2, catchup := r.subscribe("chat", seen)
	defer r.unsubscribe("chat", ch2)

	if len(catchup) != 2 || catchup[0].html != "<div>missed-1</div>" || catchup[1].html != "<div>missed-2</div>" {
		t.Fatalf("expected the 2 missed messages from the table, got %+v", catchup)
	}
}

func TestBroadcaster_LastIDOlderThanBufferReplaysFromTable(t *testing.T) {
	db := setupFileDB(t)
	cfg := testConfig()

	b := newBroadcaster(db, "chat", cfg)
	defer b.stop()

	first := insertMessage(t, db, "chat", "<div>msg-0</div>")
	total := bufferSize + 50
	for i := 1; i < total; i++ {
		insertMessage(t, db, "chat", fmt.Sprintf("<div>msg-%d</div>", i))
	}
	waitFor(t, func() bool {
		b.mu.Lock()
		defer b.mu.Unlock()
		return b.latestID == first+int64(total-1)
	})

	ch, catchup := b.subscribe(first)
	defer b.unsubscribe(ch)

	if len(catchup) != total-1 {
		t.Fatalf("expected %d messages, got %d", total-1, len(catchup))
	}
	for i, m := range catchup {
		if want := first + int64(i) + 1; m.id != want {
			t.Fatalf("catchup[%d].id = %d, want %d", i, m.id, want)
		}
	}
}

func TestBroadcaster_ReplayKeepsNewestWhenOverLimit(t *testing.T) {
	db := setupTestDB(t)
	cfg := testConfig()

	for i := 0; i < replayLimit+100; i++ {
		insertMessage(t, db, "chat", fmt.Sprintf("<div>msg-%d</div>", i))
	}
	b := newBroadcaster(db, "chat", cfg)
	defer b.stop()

	ch, catchup := b.subscribe(0)
	defer b.unsubscribe(ch)

	if len(catchup) != replayLimit {
		t.Fatalf("expected %d messages, got %d", replayLimit, len(catchup))
	}
	if catchup[0].html != "<div>msg-100</div>" || catchup[len(catchup)-1].html != fmt.Sprintf("<div>msg-%d</div>", replayLimit+99) {
		t.Fatalf("expected the newest rows, got %q .. %q", catchup[0].html, catchup[len(catchup)-1].html)
	}
}

// A reconnect while rows are still being inserted must see every row after
// lastID exactly once, whether it arrives as catch-up or live.
func TestBroadcaster_ReplayLiveBoundaryNoGapNoDuplicate(t *testing.T) {
	db := setupFileDB(t)
	cfg := testConfig()
	const preload, total = bufferSize + 100, 2*bufferSize + 200

	first := insertMessage(t, db, "chat", "<div>msg-0</div>")
	b := newBroadcaster(db, "chat", cfg)
	defer b.stop()
	for i := 1; i < preload; i++ {
		insertMessage(t, db, "chat", fmt.Sprintf("<div>msg-%d</div>", i))
	}
	// The buffer has rolled over: replaying from first needs the table.
	waitFor(t, func() bool {
		b.mu.Lock()
		defer b.mu.Unlock()
		return b.floor > first
	})

	go func() {
		for i := preload; i < total; i++ {
			payload, _ := json.Marshal(fmt.Sprintf("<div>msg-%d</div>", i))
			db.Exec("INSERT INTO solid_cable_messages (channel, payload) VALUES (?, ?)", []byte("chat"), payload)
			if i%20 == 0 {
				time.Sleep(10 * time.Millisecond)
			}
		}
	}()
	time.Sleep(5 * time.Millisecond) // subscribe mid-stream

	ch, catchup := b.subscribe(first)
	defer b.unsubscribe(ch)

	got := catchup
	last := first + int64(total-1)
	for len(got) == 0 || got[len(got)-1].id < last {
		select {
		case msgs := <-ch:
			got = append(got, msgs...)
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out at %d of %d messages", len(got), total-1)
		}
	}
	if len(got) != total-1 {
		t.Fatalf("expected %d messages, got %d", total-1, len(got))
	}
	for i, m := range got {
		if want := first + int64(i) + 1; m.id != want {
			t.Fatalf("message %d has id %d, want %d (gap or duplicate)", i, m.id, want)
		}
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met in time")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// queryGate makes queries that bind a given channel name block until released.
type queryGate struct {
	mu      sync.Mutex
	channel []byte
	entered chan struct{}
	release chan struct{}
}

// hold blocks every query on channel until release is called. entered
// receives once per query that is held.
func (g *queryGate) hold(channel string) (entered <-chan struct{}, release func()) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.channel = []byte(channel)
	g.entered = make(chan struct{}, 16)
	g.release = make(chan struct{})
	rel := g.release
	var once sync.Once
	return g.entered, func() {
		once.Do(func() {
			g.mu.Lock()
			g.channel = nil
			g.mu.Unlock()
			close(rel)
		})
	}
}

// wait blocks a held query until release, or until its context ends, like a
// query stuck on a dead peer that the driver abandons at the deadline.
func (g *queryGate) wait(ctx context.Context, args []driver.NamedValue) error {
	g.mu.Lock()
	held := false
	for _, a := range args {
		if v, ok := a.Value.([]byte); ok && g.channel != nil && string(v) == string(g.channel) {
			held = true
		}
	}
	entered, release := g.entered, g.release
	g.mu.Unlock()
	if held {
		entered <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

type gatedConnector struct {
	drv  driver.Driver
	dsn  string
	gate *queryGate
}

func (c gatedConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.drv.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return gatedConn{conn, c.gate}, nil
}

func (c gatedConnector) Driver() driver.Driver { return c.drv }

// gatedConn passes everything to the SQLite connection; queries go through
// the gate first.
type gatedConn struct {
	driver.Conn
	gate *queryGate
}

func (c gatedConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if err := c.gate.wait(ctx, args); err != nil {
		return nil, err
	}
	return c.Conn.(driver.QueryerContext).QueryContext(ctx, query, args)
}

// setupGatedDB is setupFileDB with queries routed through gate.
func setupGatedDB(t *testing.T, gate *queryGate) *sql.DB {
	t.Helper()
	probe, err := sql.Open("sqlite", "")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	drv := probe.Driver()
	probe.Close()
	dsn := "file:" + t.TempDir() + "/cable.db?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
	db := sql.OpenDB(gatedConnector{drv: drv, dsn: dsn, gate: gate})
	if _, err := db.Exec(`CREATE TABLE solid_cable_messages (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		channel TEXT NOT NULL,
		payload TEXT NOT NULL
	)`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// A slow query on one channel (seeding its new broadcaster, or replaying a
// reconnect from the table) must not hold up subscribe, wake or unsubscribe
// on other channels, nor a wake on the slow channel itself.
func TestBroadcasterRegistry_SlowQueryDoesNotBlockOtherChannels(t *testing.T) {
	gate := &queryGate{}
	db := setupGatedDB(t, gate)
	cfg := testConfig()
	cfg.PollInterval = time.Hour // only wake() delivers
	r := newBroadcasterRegistry(db, cfg)
	defer r.stopAll()

	fast, _ := r.subscribe("fast", -1)
	defer r.unsubscribe("fast", fast)

	payload, _ := json.Marshal("<div>fast</div>")
	othersResponsive := func(t *testing.T, slow string) {
		t.Helper()
		done := make(chan error, 1)
		go func() {
			ch, _ := r.subscribe("other", -1) // creates and seeds a broadcaster
			r.wake(slow)
			_, err := db.Exec("INSERT INTO solid_cable_messages (channel, payload) VALUES (?, ?)", []byte("fast"), payload)
			r.wake("fast")
			r.unsubscribe("other", ch) // reaps it
			done <- err
		}()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("insert: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("subscribe/wake/unsubscribe on other channels blocked behind %q's query", slow)
		}
		select {
		case msgs := <-fast:
			if len(msgs) != 1 || msgs[0].html != "<div>fast</div>" {
				t.Fatalf("unexpected messages: %+v", msgs)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("wake on fast not delivered while %q's query hung", slow)
		}
	}

	t.Run("seed", func(t *testing.T) {
		entered, release := gate.hold("seeding")
		defer release()
		joined := make(chan chan []message, 2)
		for range 2 { // the creator and a joiner that must wait for the seed
			go func() {
				ch, _ := r.subscribe("seeding", -1)
				joined <- ch
			}()
		}
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("seed query never ran")
		}
		othersResponsive(t, "seeding")
		select {
		case <-joined:
			t.Fatal("subscriber returned before its broadcaster was seeded")
		default:
		}

		release()
		a, b := <-joined, <-joined
		r.mu.Lock()
		bc := r.broadcasters["seeding"]
		refs := bc.refs
		r.mu.Unlock()
		bc.mu.Lock()
		clients := len(bc.clients)
		bc.mu.Unlock()
		if refs != 2 || clients != 2 {
			t.Fatalf("concurrent creators split: refs=%d clients=%d, want 2 and 2", refs, clients)
		}
		r.unsubscribe("seeding", a)
		r.unsubscribe("seeding", b)
	})

	t.Run("replay", func(t *testing.T) {
		insertMessage(t, db, "replaying", "<div>old</div>")
		ch, _ := r.subscribe("replaying", -1) // floor is now that row
		defer r.unsubscribe("replaying", ch)

		entered, release := gate.hold("replaying")
		defer release()
		replayed := make(chan []message, 1)
		go func() {
			ch2, catchup := r.subscribe("replaying", 0) // below floor: replays from the table
			r.unsubscribe("replaying", ch2)
			replayed <- catchup
		}()
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("replay query never ran")
		}
		othersResponsive(t, "replaying")

		release()
		if catchup := <-replayed; len(catchup) != 1 || catchup[0].html != "<div>old</div>" {
			t.Fatalf("unexpected replay: %+v", catchup)
		}
	})
}

func TestFrontier_SettlesIDsSeenTTLAgo(t *testing.T) {
	f := &frontier{ttl: 10 * time.Second}
	t0 := time.Now()
	if got := f.settled(t0); got != 0 {
		t.Fatalf("settled with no samples = %d, want 0", got)
	}
	f.observe(t0, 10)
	f.observe(t0.Add(5*time.Second), 20)
	f.observe(t0.Add(6*time.Second), 15) // older snapshot from another poller: no news
	f.observe(t0.Add(4*time.Second), 30) // raced a poller that recorded t0+5s: counts as seen at t0+5s
	f.observe(t0.Add(8*time.Second), 40)
	for _, c := range []struct {
		after time.Duration
		want  int64
	}{
		{9 * time.Second, 0},
		{10 * time.Second, 10},
		{14 * time.Second, 10},
		{15 * time.Second, 30},
		{17 * time.Second, 30},
		{18 * time.Second, 40},
		{time.Hour, 40},
	} {
		if got := f.settled(t0.Add(c.after)); got != c.want {
			t.Errorf("settled at t0+%s = %d, want %d", c.after, got, c.want)
		}
	}
}

// A poll stuck on a dead database must time out and hand its connection back
// to a capped pool, and the next poll must deliver.
func TestBroadcasterRegistry_HungQueryTimesOutAndFreesConnection(t *testing.T) {
	gate := &queryGate{}
	db := setupGatedDB(t, gate)
	db.SetMaxOpenConns(1) // a second query can only run once the first lets go
	cfg := testConfig()
	cfg.PollInterval = time.Hour
	r := newBroadcasterRegistry(db, cfg)
	r.queryTimeout = 100 * time.Millisecond
	defer r.stopAll()

	ch, _ := r.subscribe("chat", -1)
	defer r.unsubscribe("chat", ch)
	insertMessage(t, db, "chat", "<div>a</div>")

	entered, release := gate.hold("chat")
	defer release()
	for i := range 2 {
		r.wake("chat")
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatalf("poll %d never reached the database: the hung one kept the connection", i+1)
		}
	}

	release()
	r.wake("chat")
	select {
	case msgs := <-ch:
		if len(msgs) != 1 || msgs[0].html != "<div>a</div>" {
			t.Fatalf("unexpected messages: %+v", msgs)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no delivery after the database came back")
	}
}

// A seed that times out must not leave latestID at 0: the next poll would
// send the channel's whole history to fresh clients. The poll loop re-seeds
// first.
func TestBroadcasterRegistry_FailedSeedDoesNotReplayHistory(t *testing.T) {
	gate := &queryGate{}
	db := setupGatedDB(t, gate)
	cfg := testConfig()
	cfg.PollInterval = time.Hour
	r := newBroadcasterRegistry(db, cfg)
	r.queryTimeout = 100 * time.Millisecond
	defer r.stopAll()

	old := insertMessage(t, db, "chat", "<div>history</div>")
	_, release := gate.hold("chat")
	ch, catchup := r.subscribe("chat", -1) // seed times out
	defer r.unsubscribe("chat", ch)
	if len(catchup) != 0 {
		t.Fatalf("expected no catchup, got %+v", catchup)
	}
	release()

	r.mu.Lock()
	b := r.broadcasters["chat"]
	r.mu.Unlock()
	r.wake("chat")
	waitFor(t, func() bool {
		b.mu.Lock()
		defer b.mu.Unlock()
		return b.latestID == old
	})
	insertMessage(t, db, "chat", "<div>new</div>")
	r.wake("chat")
	select {
	case msgs := <-ch:
		if len(msgs) != 1 || msgs[0].html != "<div>new</div>" {
			t.Fatalf("expected only the new row, got %+v", msgs)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no delivery after re-seed")
	}
}
