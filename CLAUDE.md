# bookorbit-slskd-bridge

Go service, standard library only. BookOrbit sees a Torznab indexer and a qBittorrent client; behind them is slskd.

## Commands

- `go test -race ./...` runs all tests. They use `internal/fakeslskd`, never Soulseek.
- `go vet ./... && gofmt -l .` must be clean.
- `go run ./internal/fakeslskd/cmd <address> <key> <downloads> <shares>` starts the fake by hand.
- A push to `main` publishes `ghcr.io/sireteanu/bookorbit-slskd-bridge:latest`; a `v*` tag publishes that version.

## Layout

- `internal/config` settings from environment variables
- `internal/slskd` client for the slskd API
- `internal/books` groups search results into books and builds titles
- `internal/jobs` download engine (`step.go`), saved state (`jobs.go`, `store.go`)
- `internal/web` Torznab, qBittorrent API, status page
- `unraid/` template. Keep it, the README table and `internal/config` in step

## Rules

- Never log, commit or show secrets: `SLSKD_API_KEY`, `TORZNAB_API_KEY`, `QBIT_PASSWORD`. Don't log full request URLs, because the Torznab key is in them.
- Titles use only words from the shared path. The query may only help tell author from title.
- Delete only files recorded in `Attempt.Placed` (or matched in that attempt's own folder), always through `os.Root`.
- Never report progress that didn't happen, not even to avoid BookOrbit's 12-hour limit.
- Don't copy code from slskd-lidarr-bridge, slskd or BookOrbit. All three are AGPL-3.0; this project is MIT.
- No telemetry, no public access, no new dependencies without a good reason.

## Facts that shaped the design (BookOrbit v3.14.0, slskd 0.26.2)

- BookOrbit only calls login, version, info, add and delete, and only `t=caps` and `t=search`.
- It waits 20 seconds for a direct indexer, shared by its title+author and title-only searches.
- It sends every magnet to its top torrent client. A refused `add` makes automatic grabbing skip all other torrent-type results, so `add` accepts at once and problems are reported later as state `error`.
- It fails a download after 12 hours without new bytes, but re-adding the same hash picks the job up again. Hashes must therefore be stable.
- `content_path` must be set for unfinished jobs too, or BookOrbit can't remove them with their files.
- More than 12 `files` lowers the score, so the count isn't sent.
- slskd's per-download `destination` came in 0.26.0. It is relative to slskd's downloads folder and is ignored when `subdirectory` is `{}`.
- slskd can show a search as `Completed` before its results are saved. Wait for `endedAt`.
- A transfer can be `Succeeded` before the file is visible here, so files are checked on disk before a job is finished.
