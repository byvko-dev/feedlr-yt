# [Feedlr](https://feedlr.app)

Feedlr is a subscription reader for YouTube channels and podcasts. The main goal is to make following your favorite creators simpler and reduce doom scrolling.

## Approach

- No recommendation, play-next, or related videos
- No channel discovery; you need to know who you want to follow
- A simpler feed split into new and watched items
- Embedded sponsor segments can be skipped with SponsorBlock

## Current State

Core functionality is complete and working reliably. Implemented in this repository:

- Passkey auth (WebAuthn) with sessions
- YouTube and podcast RSS subscriptions
- Watch later playlist
- YouTube playlist sync via OAuth (home feed, Watch Later, and all user/imported playlists)
- YouTube TV lounge sync (pairing, progress sync, SponsorBlock skip, send video to an online TV)
- Native player through YouTube proxy
- YouTube chapter navigation, native scrub previews even without chapters, and a SponsorBlock-aware timeline
- Cached podcast sponsor scanning with optional OpenRouter transcript generation
- Background cron jobs for cache and sync tasks

## Go application

Feedlr uses [Laravel Go](https://github.com/laravel/go), the application starter
for `go.laravel.com` v0.4.0. `main.go` builds the database pool, provider clients,
metrics and library once per application. The HTTP routes and scheduled jobs
share those instances. Laravel's request guard reads Feedlr's existing
`session_id` cookies so the web app and native clients can keep their sessions.

## Setup Examples

### 1. Local development (recommended)

`task dev` runs:

- Go with `-tags dev` (mock auth middleware)
- Vite with React hot updates

Copy `.env.example` to `.env` and fill in the API credentials. Feedlr stores
its data in Postgres; `docker compose up -d db` starts one that matches the
example `DATABASE_URL`.
Feedlr uses youtube-tv-core through cgo for anonymous video and channel
metadata, chapter markers, scrub previews and playback. Set
`NATIVE_PLAYBACK_ENABLED="true"` to play videos natively. Feedlr proxies
playlists and media to hls.js under the viewer's session.
Install Rust and a C compiler locally. `task core` builds the pinned library
before standalone Go commands. The Docker build includes both toolchains.

Run locally:

```bash
docker compose up -d db
npm ci
npm --prefix web ci
task migrate
task dev
```

Open `http://localhost:3000`.

Notes:

- YouTube playlist sync starts only when `YOUTUBE_OAUTH_CLIENT_ID`, `YOUTUBE_OAUTH_CLIENT_SECRET`, `YOUTUBE_OAUTH_REDIRECT_URL`, and `YOUTUBE_SYNC_ENCRYPTION_SECRET` are all set.
- PodcastIndex credentials enable catalog search. Users can subscribe to a direct RSS feed URL without them.
- Set `YOUTUBE_API_KEY` for YouTube imports and search. Only Data API requests use the key. Leave it empty to use podcasts and cached data.
- Set `YOUTUBE_PROXY_URLS` to a comma-separated list of HTTP proxies for channel lookups, watch pages, artwork, Data API and TV remote requests. Player requests and playback stay direct.
- Set `COOKIE_DOMAIN` to the public host, including any nonstandard port. It determines the passkey origin and the default `APP_URL`. `DB_MAX_CONNECTIONS` defaults to 10. Playlist sync needs at least two connections.

### 2. Production-style local run

```bash
task core
npm run build
APP_ENV=production go run .
```

Use this mode when you want the non-dev runtime behavior (passkeys + production middleware path).

## Common Commands

```bash
# Development (Go + Vite)
task dev

# Tests use temporary databases on FEEDLR_TEST_DATABASE_URL.
task test
task check

# Inspect registered routes and scheduled jobs after building assets
go run . route:list
go run . schedule:list

# Apply pending migrations
task migrate
```

The production server runs Laravel's scheduler alongside HTTP. A separate
`schedule:work` process isn't required. Only serving replicas own TV connections.

Laravel applies the same SQL as the deployed Atlas init container. `migrate`
recognizes existing Atlas tables. Keep using Atlas on deployments managed by
Atlas. To move a Laravel-created database to Atlas, baseline its applied
versions in Atlas first. Register new SQL files in `migrations.All` and run
`task migrate-hash` so both runners stay in sync.

## Running several replicas

Replicas share all state through Postgres, so any number can serve the same
database:

- Scheduled jobs (channel and podcast refresh, playlist sync, cleanups, the TV
  lifecycle check) run on one replica per scheduled slot.
- Each YouTube TV account's Lounge connection runs on the one replica holding
  its lease. Others read its receiver presence from the database and pass
  "send to TV" requests to it. On shutdown a replica releases its leases;
  after a crash they expire within 30 seconds and another replica takes over.
- Native playback sessions are stored in the database, so a player's manifest
  and media requests can reach any replica.
- Podcast processing claims jobs and transcription slots in the database, so
  the global limits hold across replicas.

Request rate limits are kept per replica.

## Moving from SQLite

Releases before Postgres kept data in a SQLite file. To move it, with every
writer to that file stopped:

```bash
# 1. Create the schema in the new, empty database
atlas migrate apply --dir file://internal/database/migrations --tx-mode all --url "$DATABASE_URL"
# 2. Copy the data; the image's binary includes this command
DATABASE_URL=... app migrate-sqlite -from /data/prod
```

`migrate-sqlite` requires the SQLite schema at its final version
(20261022183000) and an empty destination. It copies every table in one
transaction, verifies row counts and content checksums, and writes nothing if
any check fails. The SQLite file is opened read-only and kept as the rollback
copy.
