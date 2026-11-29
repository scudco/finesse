package main

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"slices"
	"sort"
	"sync"
	"time"
)

const (
	bufferSize = 200

	// replayLimit caps how many rows one reconnect loads from the table.
	// ponytail: a client further behind than this loses its oldest missed
	// rows. Raise it, or page the replay, if that matters.
	replayLimit = 1000

	// PostgreSQL commit-order handling. Ids come from a sequence at INSERT
	// time but rows become visible at COMMIT, so a row can show up after a
	// higher id was already delivered. An id below the newest one that is
	// missing from the table entirely is still in flight, rolled back, or
	// deleted (SolidCable trims old rows). We re-query such ids each poll
	// until they are settled: allocated more than gapTTL ago, which the
	// frontier proves once the table held a higher id gapTTL ago.
	// ponytail: a transaction open longer than gapTTL, or holding an id more
	// than gapWindow below the newest visible one, can still be missed. A
	// per-row xid horizon would close that but lets any idle transaction in
	// the database stall every channel.
	gapTTL    = 10 * time.Second
	gapWindow = 10000

	// queryTimeout bounds every broadcaster query, so a query stuck on a dead
	// database peer hands its pooled connection back instead of holding it
	// until TCP keepalive notices. A timed-out poll is retried on the next
	// tick or wake.
	queryTimeout = 10 * time.Second
)

// message is a decoded SSE event ready to send to clients.
type message struct {
	id   int64
	html string
	late bool // committed after a higher id was already delivered (postgres)
}

// broadcaster runs a single poll loop and fans out to all connected clients.
type broadcaster struct {
	db        *sql.DB
	channel   []byte
	seedQ     string
	pollQuery string
	replayQ   string
	postgres  bool
	pgQuery   string
	stopCh    chan struct{}
	doneCh    chan struct{}
	wakeCh    chan struct{} // notify-driven poll wakeup (postgres)

	// Registry lifecycle, guarded by broadcasterRegistry.mu.
	refs  int           // clients subscribed or still subscribing
	ready chan struct{} // closed by start once the poll loop runs

	timeout time.Duration // per query
	seeded  bool          // latestID came from the table; poll goroutine only once running

	mu       sync.Mutex
	clients  map[chan []message]struct{}
	buffer   []message // last bufferSize messages, in delivery order
	latestID int64
	// floor: the buffer holds every row of this channel with id > floor.
	// Reconnects from at or above it replay from memory, below it from the table.
	floor int64

	// postgres only; touched by the poll goroutine alone
	gaps     map[int64]struct{} // missing ids that may still commit
	frontier *frontier          // shared by every broadcaster of a registry
}

// newBroadcaster returns a seeded, running broadcaster.
func newBroadcaster(db *sql.DB, channel string, cfg Config) *broadcaster {
	b := allocBroadcaster(db, channel, cfg, &frontier{ttl: gapTTL}, queryTimeout)
	b.start(cfg)
	return b
}

// allocBroadcaster builds a broadcaster without touching the database, so the
// registry can publish it under its lock and seed it (start) outside.
func allocBroadcaster(db *sql.DB, channel string, cfg Config, f *frontier, timeout time.Duration) *broadcaster {
	return &broadcaster{
		db:      db,
		channel: []byte(channel),
		seedQ: bind(fmt.Sprintf(
			"SELECT COALESCE(MAX(id), 0) FROM %s WHERE channel = ?",
			cfg.TableName), cfg.Postgres()),
		pollQuery: bind(fmt.Sprintf(
			`SELECT id, payload FROM %s WHERE channel = ? AND id > ? ORDER BY id ASC`,
			cfg.TableName), cfg.Postgres()),
		replayQ: bind(fmt.Sprintf(
			`SELECT id, payload FROM %s WHERE channel = ? AND id > ? AND id <= ? ORDER BY id DESC LIMIT ?`,
			cfg.TableName), cfg.Postgres()),
		postgres: cfg.Postgres(),
		// One row per result kind, told apart by which columns are NULL:
		//   (NULL, NULL, top)  the table's newest id, for the frontier
		//   (id, payload, NULL) a row of this channel: new, or a pending gap
		//   (id, NULL, NULL)    an id missing from the whole table in
		//                       (lo, hi): lo is latestID, the settled id ($5)
		//                       or hi - gapWindow, hi this channel's newest
		// Missing from the whole table, not just this channel: other
		// channels' rows share the sequence and are normal holes. The anti-join
		// runs in PostgreSQL, so only the missing ids cross the wire.
		pgQuery: fmt.Sprintf(`
WITH new AS (
  SELECT id, payload FROM %[1]s WHERE channel = $1 AND (id > $2 OR id = ANY($3))
), win AS (
  SELECT GREATEST($2::bigint, $5::bigint, max(id) - $4::bigint) AS lo, max(id) AS hi FROM new WHERE id > $2
)
SELECT NULL::bigint AS id, NULL::bytea AS payload, (SELECT max(id) FROM %[1]s) AS top
UNION ALL
SELECT id, payload, NULL FROM new
UNION ALL
SELECT g, NULL, NULL FROM (
  SELECT generate_series(lo + 1, hi - 1) AS g FROM win
  EXCEPT
  SELECT t.id FROM %[1]s t, win WHERE t.id > win.lo AND t.id < win.hi
) missing
ORDER BY id NULLS FIRST`, cfg.TableName),
		stopCh:   make(chan struct{}),
		doneCh:   make(chan struct{}),
		wakeCh:   make(chan struct{}, 1),
		ready:    make(chan struct{}),
		clients:  make(map[chan []message]struct{}),
		gaps:     make(map[int64]struct{}),
		frontier: f,
		timeout:  timeout,
	}
}

// start seeds latestID, starts the poll loop and closes ready. Call it once.
func (b *broadcaster) start(cfg Config) {
	b.seeded = b.seed()
	go b.run(cfg)
	close(b.ready)
}

// seed sets latestID and floor to the channel's newest id, so fresh
// connections don't replay history. If it fails, the poll loop retries it
// before polling: polling from 0 would send the channel's whole history.
// ponytail: clients that join before a retry succeeds miss rows inserted
// until it does.
func (b *broadcaster) seed() bool {
	ctx, cancel := context.WithTimeout(context.Background(), b.timeout)
	defer cancel()
	var id int64
	if err := b.db.QueryRowContext(ctx, b.seedQ, b.channel).Scan(&id); err != nil {
		log.Printf("broadcaster seed error: %v", err)
		return false
	}
	b.mu.Lock()
	b.latestID, b.floor = id, id
	b.mu.Unlock()
	return true
}

func (b *broadcaster) run(cfg Config) {
	defer close(b.doneCh)
	ticker := time.NewTicker(cfg.PollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-b.stopCh:
			return
		case <-ticker.C:
			b.poll()
		case <-b.wakeCh:
			b.poll()
		}
	}
}

// wake triggers an immediate poll. Non-blocking: a pending wakeup already
// guarantees a poll that will see the new rows.
func (b *broadcaster) wake() {
	select {
	case b.wakeCh <- struct{}{}:
	default:
	}
}

func (b *broadcaster) poll() {
	if !b.seeded {
		if b.seeded = b.seed(); !b.seeded {
			return
		}
	}
	msgs, err := b.fetch()
	if err != nil {
		log.Printf("broadcaster query error: %v", err)
		return
	}
	if len(msgs) == 0 {
		return
	}

	b.mu.Lock()
	for i := range msgs {
		msgs[i].late = msgs[i].id <= b.latestID
	}
	b.buffer = append(b.buffer, msgs...)
	if drop := len(b.buffer) - bufferSize; drop > 0 {
		for _, m := range b.buffer[:drop] {
			b.floor = max(b.floor, m.id)
		}
		b.buffer = b.buffer[drop:]
	}
	b.latestID = max(b.latestID, msgs[len(msgs)-1].id)
	for ch := range b.clients {
		select {
		case ch <- msgs:
		default: // slow client -- drop; they'll catch up on reconnect via Last-Event-ID
		}
	}
	b.mu.Unlock()
}

// fetch loads this channel's rows above latestID, oldest first (postgres:
// plus pending gaps that have since committed).
func (b *broadcaster) fetch() ([]message, error) {
	if b.postgres {
		return b.fetchPostgres()
	}
	ctx, cancel := context.WithTimeout(context.Background(), b.timeout)
	defer cancel()
	rows, err := b.db.QueryContext(ctx, b.pollQuery, b.channel, b.latestID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanMessages(rows), nil
}

// fetchPostgres runs pgQuery and updates gaps: drops the settled ones and
// the ones that arrived, adds the ids the query reports missing.
func (b *broadcaster) fetchPostgres() ([]message, error) {
	settled := b.frontier.settled(time.Now())
	pending := make([]int64, 0, len(b.gaps))
	for id := range b.gaps {
		if id <= settled {
			delete(b.gaps, id)
		} else {
			pending = append(pending, id)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), b.timeout)
	defer cancel()
	rows, err := b.db.QueryContext(ctx, b.pgQuery, b.channel, b.latestID, pending, int64(gapWindow), settled)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var msgs []message
	for rows.Next() {
		var id, top sql.NullInt64
		var payload []byte
		if err := rows.Scan(&id, &payload, &top); err != nil {
			log.Printf("scan error: %v", err)
			continue
		}
		switch {
		case top.Valid:
			b.frontier.observe(time.Now(), top.Int64)
		case payload == nil:
			b.gaps[id.Int64] = struct{}{}
		default:
			delete(b.gaps, id.Int64)
			if m, ok := decodeMessage(id.Int64, payload); ok {
				msgs = append(msgs, m)
			}
		}
	}
	if err := rows.Err(); err != nil {
		log.Printf("broadcaster rows error: %v", err)
	}
	return msgs, nil
}

// scanMessages decodes rows of (id, payload).
func scanMessages(rows *sql.Rows) []message {
	var msgs []message
	for rows.Next() {
		var id int64
		var payload []byte
		if err := rows.Scan(&id, &payload); err != nil {
			log.Printf("scan error: %v", err)
			continue
		}
		if m, ok := decodeMessage(id, payload); ok {
			msgs = append(msgs, m)
		}
	}
	return msgs
}

func decodeMessage(id int64, payload []byte) (message, bool) {
	html, err := extractTurboHTML(payload)
	if err != nil {
		log.Printf("payload parse error (id=%d): %v", id, err)
		return message{}, false
	}
	return message{id: id, html: html}, true
}

// frontier records when the table's newest id was seen, so a missing id can
// be declared settled (postgres): sequence ids are handed out in order, so if
// the table already held a higher id gapTTL ago, the missing id was allocated
// more than gapTTL ago. Its transaction has run past gapTTL, or it was rolled
// back, or the row was committed and has since been deleted, which is what
// SolidCable's trimming does to every old row. Shared by all broadcasters of
// a registry, so a new or quiet channel benefits from its busy neighbours.
type frontier struct {
	ttl     time.Duration
	mu      sync.Mutex
	samples []frontierSample // ascending in at and top
}

type frontierSample struct {
	at  time.Time // no earlier than the snapshot that saw top
	top int64
}

// observe records that the table held id top no later than at.
func (f *frontier) observe(at time.Time, top int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if n := len(f.samples); n > 0 {
		last := f.samples[n-1]
		if top <= last.top {
			return // an earlier sample already covers it
		}
		if at.Before(last.at) {
			at = last.at // concurrent pollers: later is still a true bound
		}
	}
	f.samples = append(f.samples, frontierSample{at: at, top: top})
}

// settled returns the highest id known to be allocated more than ttl before
// now, or 0, and forgets samples that can no longer matter.
func (f *frontier) settled(now time.Time) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	cutoff := now.Add(-f.ttl)
	n := sort.Search(len(f.samples), func(i int) bool { return f.samples[i].at.After(cutoff) })
	if n == 0 {
		return 0
	}
	f.samples = f.samples[n-1:]
	return f.samples[0].top
}

// subscribe registers a client and returns its channel plus every message
// since lastID. If lastID is -1, uses the current latestID (fresh
// connection). Rows above floor come from the buffer, rows at or below it
// from the table, so a reaped broadcaster, a restart or a long disconnect
// still replays. Everything runs under b.mu, so no row can fall between
// catch-up and live delivery, or arrive in both. That holds this channel's
// fan-out (and its other joiners) for the replay query; no other channel
// waits on it.
func (b *broadcaster) subscribe(lastID int64) (chan []message, []message) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if lastID < 0 {
		lastID = b.latestID
	}

	var catchup []message
	if lastID < b.floor {
		catchup = b.replay(lastID)
	}
	for _, m := range b.buffer {
		if m.id > lastID && m.id > b.floor {
			// This client is behind the row's id, so it never saw a higher
			// one: send it with an id like any other catch-up row.
			m.late = false
			catchup = append(catchup, m)
		}
	}
	// Late commits (postgres) sit out of order in the buffer.
	slices.SortFunc(catchup, func(x, y message) int { return int(x.id - y.id) })

	ch := make(chan []message, 50)
	b.clients[ch] = struct{}{}
	return ch, catchup
}

// replay loads rows in (lastID, floor] from the table, oldest first, keeping
// the newest replayLimit if there are more. Caller holds b.mu.
func (b *broadcaster) replay(lastID int64) []message {
	ctx, cancel := context.WithTimeout(context.Background(), b.timeout)
	defer cancel()
	rows, err := b.db.QueryContext(ctx, b.replayQ, b.channel, lastID, b.floor, replayLimit)
	if err != nil {
		log.Printf("replay query error: %v", err)
		return nil
	}
	defer rows.Close()
	msgs := scanMessages(rows)
	slices.Reverse(msgs) // fetched newest first so the limit drops the oldest
	return msgs
}

// unsubscribe removes a client and reports whether it was registered.
func (b *broadcaster) unsubscribe(ch chan []message) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	_, ok := b.clients[ch]
	delete(b.clients, ch)
	return ok
}

func (b *broadcaster) stop() {
	close(b.stopCh)
	<-b.doneCh
}

// broadcasterRegistry is a registry of per-channel broadcasters.
//
// mu guards the map and each broadcaster's refs, and is never held across a
// database query or while taking a broadcaster's mu, so a slow query on one
// channel never delays another channel's subscribe, unsubscribe or wake.
// Lifecycle invariants:
//   - refs counts clients that are subscribed or inside subscribe. It goes up
//     under mu before the client touches the broadcaster, so a broadcaster
//     with a joiner in flight is never reaped.
//   - Whoever creates a broadcaster publishes it unseeded, then seeds it
//     outside mu; concurrent joiners wait on ready. A wake that lands before
//     the poll loop starts stays queued in wakeCh.
//   - Only the unsubscribe that takes refs to 0 while the broadcaster is
//     still in the map removes and stops it; stopAll empties the map first,
//     so each broadcaster is stopped exactly once.
//
// Under a capped connection pool this cannot deadlock. mu and the frontier's
// mu are leaves: held for a few map or slice operations, never across a query
// or another lock. A joiner holds b.mu while it waits for a connection to
// replay, but nothing waits for b.mu while holding a connection: poll closes
// its rows before taking b.mu, seed releases its connection first. No
// goroutine holds two connections. Every query carries queryTimeout, so a
// hung one gives its connection back.
type broadcasterRegistry struct {
	mu           sync.Mutex
	broadcasters map[string]*broadcaster
	db           *sql.DB
	cfg          Config
	frontier     *frontier
	queryTimeout time.Duration
}

func newBroadcasterRegistry(db *sql.DB, cfg Config) *broadcasterRegistry {
	return &broadcasterRegistry{
		broadcasters: make(map[string]*broadcaster),
		db:           db,
		cfg:          cfg,
		frontier:     &frontier{ttl: gapTTL},
		queryTimeout: queryTimeout,
	}
}

// wake pokes a channel's broadcaster after a pg_notify. No-op when nobody is
// subscribed: the broadcaster seeds from MAX(id) on first subscribe anyway.
func (r *broadcasterRegistry) wake(channel string) {
	r.mu.Lock()
	b := r.broadcasters[channel]
	r.mu.Unlock()
	if b != nil {
		b.wake()
	}
}

// subscribe registers a client on the channel's broadcaster, creating it if
// needed.
func (r *broadcasterRegistry) subscribe(channel string, lastID int64) (chan []message, []message) {
	r.mu.Lock()
	b, ok := r.broadcasters[channel]
	if !ok {
		b = allocBroadcaster(r.db, channel, r.cfg, r.frontier, r.queryTimeout)
		r.broadcasters[channel] = b
	}
	b.refs++
	r.mu.Unlock()

	if !ok {
		b.start(r.cfg)
	}
	<-b.ready
	return b.subscribe(lastID)
}

// unsubscribe removes a client. When the last one leaves, the broadcaster is
// reaped: removed from the registry and its poll goroutine stopped. The next
// subscriber gets a fresh broadcaster that re-seeds latestID from MAX(id).
// Fresh connections replay nothing; reconnects replay from the table.
func (r *broadcasterRegistry) unsubscribe(channel string, ch chan []message) {
	r.mu.Lock()
	b := r.broadcasters[channel]
	r.mu.Unlock()
	// ch holds a ref on b, so b cannot be reaped in between; only stopAll can
	// take it out of the map, and then b (or a successor) does not know ch.
	if b == nil || !b.unsubscribe(ch) {
		return
	}
	r.mu.Lock()
	b.refs--
	reap := b.refs == 0 && r.broadcasters[channel] == b
	if reap {
		delete(r.broadcasters, channel)
	}
	r.mu.Unlock()
	if reap {
		// b is unreachable now; stop() waits for an in-flight poll to end.
		b.stop()
	}
}

func (r *broadcasterRegistry) stopAll() {
	r.mu.Lock()
	bs := r.broadcasters
	// A fresh map, so a handler's deferred unsubscribe, racing shutdown,
	// cannot stop a broadcaster twice.
	r.broadcasters = make(map[string]*broadcaster)
	r.mu.Unlock()
	for _, b := range bs {
		<-b.ready // its creator may still be seeding it
		b.stop()
	}
}
