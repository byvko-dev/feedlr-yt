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

## Setup Examples

### 1. Local development (recommended)

`task dev` runs:

- Go with `-tags dev` (mock auth middleware)
- Tailwind in watch mode

Copy `.env.example` to `.env` and fill in the API credentials. Feedlr stores
its data in Postgres; `docker compose up -d db` starts one that matches the
example `DATABASE_URL`.
Set `NATIVE_PLAYBACK_ENABLED="true"` to play videos natively. Feedlr links
youtube-tv-core through cgo to resolve public YouTube HLS streams without an
account. It proxies playlists and media to hls.js under the viewer's session.
Install Rust and a C compiler locally. `task core` builds the pinned library
before standalone Go commands. The Docker build includes both toolchains.

Run locally:

```bash
docker compose up -d db
npm install
task migrate-apply
task dev
```

Open `http://localhost:3000`.

Notes:

- YouTube playlist sync starts only when `YOUTUBE_OAUTH_CLIENT_ID`, `YOUTUBE_OAUTH_CLIENT_SECRET`, `YOUTUBE_OAUTH_REDIRECT_URL`, and `YOUTUBE_SYNC_ENCRYPTION_SECRET` are all set.
- PodcastIndex credentials enable catalog search. Users can subscribe to a direct RSS feed URL without them.
- The YouTube auth client may ask for device authentication on first run. Check the server logs.

### 2. Production-style local run

```bash
npm install
go generate ./...
npm run build
go run .
```

Use this mode when you want the non-dev runtime behavior (passkeys + production middleware path).

## Common Commands

```bash
# Development (Go + Tailwind watch)
task dev

# Test suite
task test

# Generate templ/sqlboiler artifacts
task generate

# Apply DB migrations
task migrate-apply
```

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
