# Finesse

SSE server gem that replaces ActionCable's WebSocket transport. A Ruby gem wraps a Go binary that watches SolidCable's database (SQLite or PostgreSQL 14+) and streams Turbo updates to browsers via Server-Sent Events.

## Architecture

Two languages, clear boundary:

- **Ruby side** (`lib/`, `exe/finesse`) — gem packaging, platform detection, signing key derivation from Rails secrets. The exe wrapper is the entrypoint: it resolves the db path (SQLite) or DSN (Postgres), derives the HMAC signing key via `rails runner`, then `exec`s the Go binary.
- **Go side** (`ext/finesse/`) — the actual SSE server. Watches SolidCable's table (SQLite polling, or Postgres LISTEN/NOTIFY with a polling safety net), verifies signed stream tokens (HMAC-SHA256), fans out to connected browsers. Zero Ruby dependencies at runtime.

The signing key flow is the most complex part: Rails encrypts `secret_key_base` in credentials, derives a signing key via PBKDF2, and Turbo uses it to sign channel names. The Ruby wrapper extracts this derived key and passes it as a hex env var (`FINESSE_SIGNING_KEY`) to the Go binary, which uses it to verify tokens on every `/events` request.

## Key Files

```
exe/finesse                    Ruby wrapper — resolves db path + signing key, execs Go binary
lib/finesse.rb                 Finesse.signing_key — hex-encodes Turbo's verifier key
lib/finesse/platforms.rb       Platform detection, binary path resolution, database.yml parsing
app/assets/javascripts/finesse.js  <finesse-stream-source>: Web Lock leader tab, BroadcastChannel fan-out, bfcache-safe
config/importmap.rb            `pin "finesse"` (registered by the Railtie)
lib/finesse/railtie.rb         config.finesse.url, includes the helper into ActionView, adds the JS dir to asset paths + importmap, finesse:signing_key rake task (loaded only if Rails::Railtie is defined)
lib/finesse/streams_helper.rb  finesse_stream_from view helper
lib/generators/finesse/        finesse:install (puma.rb + initializer + `import "finesse"`) and finesse:systemd (config/finesse.service)
Dockerfile                     Scratch image: static Go binary + CA certs, built by .github/workflows/image.yml
lib/puma/plugin/finesse.rb     Puma plugin shim — makes `plugin :finesse` resolvable in puma.rb
lib/finesse/puma_plugin.rb     Puma plugin logic — spawns/monitors/stops the Go binary from inside Puma
ext/finesse/main.go            Server entrypoint — HTTP routing, version, Postgres NOTIFY listener startup, drain-then-stop shutdown
ext/finesse/config.go          CLI flag parsing, env var reading (signing keys), input validation
ext/finesse/store.go           Backend open (SQLite WAL / pgx), ?→$n binding, pg_notify trigger install + LISTEN loop
ext/finesse/handler.go         SSE handler (retry, heartbeats, id-less late rows), multi-key HMAC token verification, CORS, Turbo payload extraction
ext/finesse/broadcaster.go     Per-channel polling + notify wakeup, ring buffer (200 msgs) with table replay, PostgreSQL commit-order gap tracking, client fan-out
```

## Commands

```sh
bundle exec rake ci            # Gate: test:go (-race) + test:ruby + RuboCop — exactly what CI runs (~10s)
bundle exec rake test          # Go + Ruby tests, no RuboCop
bundle exec rake test:go       # Go tests only
bundle exec rake test:ruby     # Ruby tests only
bundle exec rake build:local   # Compile Go binary for current platform
```

Always use `bundle exec` — Ruby tests spawn subprocesses that need the gem's lib/ on the load path.

`bundle exec rake ci` is the gate: a change is done when it passes. The Ruby tests print `warning: method redefined; discarding old signed_stream_verifier_key` (two tests stub Turbo); it is harmless.

The `TestPostgres_*` end-to-end tests skip unless `FINESSE_TEST_PG_URL` points at a PostgreSQL 14+. CI sets it against a `postgres:14` service, so the gate on the PR covers the Postgres path (`store.go`, `broadcaster.go`). Locally it is unset (this machine has no PostgreSQL) and they skip — say in the PR when a Postgres change was only verified in CI.

Release tasks are maintainer-only; agents never run them: `rake release_gem[VERSION]` (bumps version, commits, tags, pushes, creates a GitHub release), `rake release` (Bundler: tags and pushes the gem to rubygems.org), and `rake build` / `rake build:all` (cross-compile and package release artifacts).

## Test Structure

- `test/exe/finesse_test.rb` — exe wrapper integration tests (db-path/db-url injection, flag passthrough)
- `test/lib/finesse_test.rb` — signing key derivation (stubs Turbo module)
- `test/lib/finesse/railtie_test.rb` — asset path, precompile, and importmap registration
- `test/lib/finesse/platforms_test.rb` — platform detection, binary resolution, database.yml parsing, Postgres DSN building
- `test/lib/finesse/railtie_test.rb` — `finesse:signing_key` rake task prints the key
- `test/lib/finesse/streams_helper_test.rb` — finesse_stream_from output (src, token escaping, attributes, url)
- `test/lib/generators/finesse/*_test.rb` — install idempotence + puma.rb append, systemd unit contents
- `test/lib/finesse/puma_plugin_test.rb` — plugin command/env assembly, origin parsing, skip-on-misconfiguration
- `ext/finesse/handler_test.go` — token verification (multi-key), payload extraction, SSE formatting, CORS, retry/heartbeat/version
- `ext/finesse/main_test.go` — drain: stream stays open, closes with 200/EOF, listener refused, second signal aborts
- `ext/finesse/broadcaster_test.go` — subscriptions, catchup, fan-out, channel isolation, buffer limits, replay from the table, notify wakeup
- `ext/finesse/config_test.go` — required flag/env validation, signing key parsing (subprocess exit-code tests)
- `ext/finesse/store_test.go` — `?`→`$n` placeholder binding
- `ext/finesse/postgres_test.go` — end-to-end LISTEN/NOTIFY and out-of-order commit delivery against a real PG (skipped unless `FINESSE_TEST_PG_URL` is set)

## Token Format

```
base64strict(json(channel_name))--hex(hmac_sha256(base64_data, derived_key))
```

Compatible with Rails' `ActiveSupport::MessageVerifier`. The HMAC is computed over the base64 string, not decoded bytes.

## Supported Platforms

arm64-darwin, x86_64-darwin, aarch64-linux, x86_64-linux (precompiled Go binaries in `exe/`).
