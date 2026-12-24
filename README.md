# finlist

Lightweight, single-binary personal cloud-drive media server written in Go (Jellyfin 10.11 compatible API), paired with a customized `jellyfin-vue` web client.

- **Scope**: Movies & TV Shows only; container support is strictly `.mp4`, `.m4v`, `.mkv`, and `.webm`.
- **Pure Direct Play**: Zero backend video/audio transcoding — OneDrive uses 302 direct links (or optional proxy / `custom_host`), Google Drive uses transparent HTTP Range proxying, and external `.srt` subtitles are converted to WebVTT on the fly.
- **Read-only cloud storage**: `finlist` never writes, modifies, or deletes files on your cloud drives. All metadata, rotated OAuth tokens, and cached/resized images stay in local SQLite (`modernc.org/sqlite`, `CGO_ENABLED=0`) and `cache_dir`.
- **Manual scanning only**: No background scan timers. Scans are triggered explicitly via CLI or admin API with strict per-library concurrency and per-mount QPS limits.

---

## Quickstart

### 1. Build (or download a release tarball)

Requires Go 1.26+ and system `ffprobe` (from `ffmpeg`) at runtime.

```bash
# Static Go binary (CGO_ENABLED=0)
CGO_ENABLED=0 go build -trimpath -o finlist ./cmd/finlist

# Optional: build the customized jellyfin-vue web client (Node 24 + pnpm 11.17.0)
pnpm --dir web install --frozen-lockfile
pnpm --dir web --filter @jellyfin-vue/frontend build
```

### 2. Configure

```bash
cp config.example.yaml config.yaml
# Set secrets in environment variables referenced by ${ENV_VAR} in config.yaml
export FINLIST_PASSWORD="change-me"
export TMDB_API_KEY="your-tmdb-v3-api-key"
```

### 3. Run & trigger your first manual scan

```bash
# Option A: run a one-shot manual scan from CLI
./finlist scan -config config.yaml

# Option B: start the server and trigger scans via API (or Jellyfin client refresh)
./finlist serve -config config.yaml --web-dir ./web/packages/frontend/dist
```

Trigger a manual scan against a running server (requires admin token):

```bash
curl -X POST http://127.0.0.1:8096/api/finlist/scan \
  -H 'X-Emby-Token: <ADMIN_ACCESS_TOKEN>'
```

---

## CLI Subcommands

| Command | Description |
| :--- | :--- |
| `finlist serve -config <path> [--log-http-compat] [--web-dir <path>] [--listen <addr>]` | Starts the Jellyfin 10.11 HTTP/WebSocket server and optional same-origin SPA. `--listen` accepts TCP (`127.0.0.1:8096`) or Unix sockets (`unix:///run/finlist/finlist.sock` or `/path/to/finlist.sock`). `--log-http-compat` logs 4xx/5xx and unmatched routes with redacted credentials for Findroid debugging. |
| `finlist scan -config <path> [-library <name-or-id>]` | Runs a one-shot manual incremental library scan (all libraries, or a single library by name or ID) and prints a structured summary (`ScannedFiles`, `Added`, `Updated`, `Skipped`, `Deleted`, `Errors`). |
| `finlist auth onedrive --client-id <id> [--client-secret <sec>] [--region global\|cn\|us\|de] [--callback] [--port <n>] [--redirect-uri <uri>] [--sharepoint] [--site-url <url>]` | Interactive OneDrive/SharePoint OAuth helper. Uses Microsoft Device Code Flow by default (no callback URL required); pass `--callback` for local HTTP callback + PKCE, and `--site-url` to resolve a SharePoint `site_id`. |
| `finlist auth gdrive --client-id <id> --client-secret <sec> [--port <n>] [--redirect-uri <uri>]` | Interactive Google Drive OAuth helper using a temporary local `http://127.0.0.1:<port>/callback` server. |
| `finlist version` | Prints build version, git commit, and build date. |

### Admin Endpoints

- `POST /api/finlist/scan` (admin token; optional JSON/query `library_id`, `?async=true`; returns `409 Conflict` if a scan is already running)
- `GET /api/finlist/scan/status` (admin token)
- `GET /api/finlist/health` (unauthenticated health & status check)

---

## OAuth Setup Tips

### OneDrive / SharePoint

1. Create an app registration in Microsoft Entra ID with delegated read-only permissions: `offline_access`, `Files.Read.All`, `Sites.Read.All`, `User.Read`.
2. For public clients, enable **Allow public client flows** and run:
   ```bash
   finlist auth onedrive --client-id "<CLIENT_ID>"
   ```
   (For SharePoint, add `--sharepoint --site-url "https://<tenant>.sharepoint.com/sites/<name>"` to also print `site_id`.)
3. **No runtime `redirect_uri` is required** for token refresh.
4. **NixOS read-only config safe**: Microsoft rotates `refresh_token` on refresh; `finlist` atomically persists rotated tokens in SQLite (`oauth_tokens` table) keyed by a SHA-256 hash of the initial token in `config.yaml`. Changing the seed token in `config.yaml` automatically overrides stale DB state.

### Google Drive

1. Create a Google Cloud project, enable the **Google Drive API**, and create an OAuth 2.0 Desktop (or Web) Client ID + Client Secret.
2. **Important — Publish your OAuth consent screen**: In Google Cloud Console → *APIs & Services → OAuth consent screen*, switch **Publishing status** from *Testing* to **In production** (*Publish App*). Apps left in *Testing* mode automatically expire refresh tokens after 7 days. (For personal self-use you do not need Google verification—simply click through the "Unverified app" warning once during authorization.)
3. Run the one-time CLI helper:
   ```bash
   finlist auth gdrive --client-id "<CLIENT_ID>" --client-secret "<CLIENT_SECRET>"
   ```
   If you created a Web Application client instead of Desktop, register e.g. `http://127.0.0.1:53682/callback` in GCP and pass `--port 53682 --redirect-uri http://127.0.0.1:53682/callback`.
4. **No runtime `redirect_uri` is sent** during token refresh.

---

## NixOS & Nginx Deployment

- **Unix domain socket**: Set `server.listen: "unix:///run/finlist/finlist.sock"` in `config.yaml` (or `--listen`). `finlist` removes stale sockets on start/shutdown and sets `0660` permissions so Nginx in the shared group can connect directly.
- **Nginx reverse proxy**: Start from [`deploy/nginx.conf.example`](deploy/nginx.conf.example). Critical settings:
  - `proxy_buffering off;` and `proxy_request_buffering off;` (essential for Range seeking and low memory usage on small servers)
  - `Range` / `If-Range` header passthrough
  - WebSocket `Upgrade` on `/socket` with `proxy_read_timeout 3600s`
- **CI/CD (Mode B)**: [`.github/workflows/ci.yml`](.github/workflows/ci.yml) tests and cross-compiles `CGO_ENABLED=0 GOOS=linux GOARCH=amd64`, builds `web/packages/frontend/dist`, bundles `finlist-linux-amd64.tar.gz`, publishes GitHub Releases on `v*` tags, and optionally deploys prebuilt artifacts to your NixOS host over SSH when `vars.DEPLOY_ENABLED == 'true'` and `secrets.DEPLOY_SSH_KEY` is configured (no compilation on the target server).

---

## Repository Layout

- `cmd/finlist/` — Go CLI & server entrypoint (`serve`, `scan`, `auth`, `version`) and end-to-end integration tests
- `internal/config/` — YAML config loader with `${ENV_VAR}` expansion, defaults, and validation
- `internal/db/` — Pure-Go SQLite (`modernc.org/sqlite`, WAL) schema, deterministic 32-hex IDs, queries, and OAuth token persistence
- `internal/vfs/` — Read-only storage drivers (`onedrive`, `gdrive`, `alias`, `local`), VFS routing, singleflight TTL caching, QPS rate limiting, Range proxy, and OAuth CLI helpers
- `internal/probe/` — Minimal HTTP Range sparse MP4/MKV container planner (`mediastub`-style) + `ffprobe` extraction
- `internal/metadata/` — Filename/episode/sidecar parser, Kodi/Jellyfin `.nfo` parser, NFO-first merger, TMDB v3 client, and local resizing image cache
- `internal/scanner/` — Concurrency-bounded, manual-only incremental library scanner
- `internal/jellyfin/` — Jellyfin 10.11 compatible REST API, Pure Direct Play streaming, SRT→VTT subtitle converter, WebSocket hub, admin endpoints, and SPA server
- `web/` — Customized [`jellyfin-vue`](https://github.com/qbisi/jellyfin-vue) web client (GPL-3.0-only; see `web/LICENSE`)
- `deploy/nginx.conf.example` — Production Nginx reverse-proxy template
- `config.example.yaml` — Full commented configuration template
- `docs/prd.md` — Product requirements & architecture design document
