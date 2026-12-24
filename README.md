# finlist

Lightweight, single-binary personal cloud-drive media server written in Go (Jellyfin 10.11 compatible API), paired with a customized `jellyfin-vue` web client.

- **Scope**: Movies & TV Shows only; container support is strictly `.mp4`, `.m4v`, `.mkv`, and `.webm`.
- **Pure Direct Play**: Zero backend video/audio transcoding — OneDrive and Tianyi Cloud Drive (`189pc`) use 302 direct links (or optional `proxy: true` / OneDrive `custom_host`), Google Drive uses transparent HTTP Range proxying, and external `.srt` subtitles are converted to WebVTT on the fly.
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
| `finlist serve -config <path> [--log-http-compat] [--web-dir <path>] [--listen <addr>]` | Starts the Jellyfin 10.11 HTTP/WebSocket server and optional same-origin SPA. Boots cleanly even if OAuth mounts are not yet authorized. `--listen` accepts TCP (`127.0.0.1:8096`) or Unix sockets (`unix:///run/finlist/finlist.sock` or `/path/to/finlist.sock`). `--log-http-compat` logs 4xx/5xx and unmatched routes with redacted credentials for Findroid debugging. |
| `finlist auth [--server <url-or-sock>] [-config <path>] [--mount <name>] [--user <name>] [--token <tok>] [--headless]` | Interactive `rclone config`-style OAuth wizard. Connects to the running `finlist.service` over HTTP/HTTPS or Unix domain socket, lets you pick an OAuth mount (`onedrive`, `gdrive`, or `189pc`), runs OneDrive Device Code Flow, Google Drive OAuth (local browser callback or `--headless` paste-URL mode), or Tianyi Cloud Drive (`189pc`) QR Code login / paste-token fallback, persists tokens in SQLite via `finlist.service`, and hot-activates the mount without restart. |
| `finlist scan -config <path> [-library <name-or-id>]` | Runs a one-shot manual incremental library scan (all libraries, or a single library by name or ID) and prints a structured summary (`ScannedFiles`, `Added`, `Updated`, `Skipped`, `Deleted`, `Errors`). |
| `finlist version` | Prints build version, git commit, and build date. |

### Admin Endpoints

- `GET /api/finlist/mounts` (admin token; lists mount authorization status without ever exposing secrets/tokens)
- `POST /api/finlist/mounts/{name}/token` (admin token; accepts direct OAuth tokens or an authorization `Code` + `RedirectURI` for server-side exchange, persists to SQLite, and hot-activates the mount)
- `POST /api/finlist/scan` (admin token; optional JSON/query `library_id`, `?async=true`; returns `409 Conflict` if a scan is already running)
- `GET /api/finlist/scan/status` (admin token)
- `GET /api/finlist/health` (unauthenticated health & status check)

---

## OAuth Authorization (`finlist auth`)

`finlist` separates **static app credentials** from **rotating OAuth tokens**:

- Put only static `client_id` / `client_secret` in `config.yaml` (via `${ENV_VAR}` / `sops-nix` / systemd `EnvironmentFile`) — **no `refresh_token` is needed in `config.yaml`** (and `189pc` mounts require no static app credentials at all).
- Start `finlist serve` first (it boots cleanly with unauthorized mounts).
- Run `finlist auth` interactively to authorize mounts; `finlist.service` handles token exchange (keeping `client_secret` server-side), persists tokens exclusively in its own SQLite database (`oauth_tokens` table, avoiding `/var/lib/finlist` permission issues and `sops-nix` rotating-token drift), and activates the mount immediately without restart.

### Workflow A: Local Mac / Desktop → Remote NixOS Server over HTTPS (Recommended)

Run `finlist auth` on your Mac/laptop pointing at your public HTTPS URL:

```bash
finlist auth --server https://finlist.yourdomain.com
```

1. Enter your admin username and password (the CLI automatically logs out its temporary session on exit).
2. Pick a mount from the interactive numbered menu (`[needs auth]` / `[authorized]`, including `189pc/personal` and `189pc/family`).
3. **OneDrive**: follow the Microsoft Device Code Flow prompt in your browser.
4. **Google Drive**: press Enter to accept auto-config; your local browser opens natively, redirects to `http://127.0.0.1:53682/callback`, and `finlist auth` forwards the authorization code over HTTPS to your server (where `client_secret` lives).
5. **Tianyi Cloud Drive (`189pc`)**: choose `[1] QR Code login` (open the printed QR Image URL or scan the link with the Tianyi Cloud mobile app and confirm login) or `[2]` to paste an existing `refresh_token` / `access_token`.

### Workflow B: Directly on a Headless NixOS VPS via Unix Socket

SSH into your NixOS server and talk directly to the running service's Unix domain socket (or pass `-config /etc/finlist/config.yaml` to auto-read `server.listen` and `auth.username`):

```bash
# Interactive menu over Unix domain socket (OneDrive Device Code Flow and 189pc QR Code login work natively on headless servers)
finlist auth --server unix:///run/finlist/finlist.sock

# Google Drive on a headless VPS without a local browser (paste-URL mode)
finlist auth --server unix:///run/finlist/finlist.sock --headless
```

In `--headless` mode for Google Drive, `finlist auth` prints the Google authorization URL with redirect `http://127.0.0.1:53682/callback`. Open it in your local browser, approve access, copy the redirected `http://127.0.0.1:53682/callback?code=...` URL from the address bar, and paste it back into the SSH terminal.

### Cloud App Setup Tips

#### OneDrive / SharePoint

1. Create an app registration in Microsoft Entra ID with delegated read-only permissions: `offline_access`, `Files.Read.All`, `Sites.Read.All`, `User.Read`.
2. Enable **Allow public client flows** in Entra ID (Device Code Flow requires no `client_secret` and no redirect URI).
3. **No runtime `redirect_uri` is required** for token refresh; rotated refresh tokens are persisted atomically in SQLite by `finlist.service`.

#### Google Drive

1. Create a Google Cloud project, enable the **Google Drive API**, and create an OAuth 2.0 Desktop (or Web) Client ID + Client Secret.
   - If you created a Web Application client instead of Desktop, register `http://127.0.0.1:53682/callback` as an authorized redirect URI in Google Cloud Console.
2. **Important — Publish your OAuth consent screen**: In Google Cloud Console → *APIs & Services → OAuth consent screen*, switch **Publishing status** from *Testing* to **In production** (*Publish App*). Apps left in *Testing* mode automatically expire refresh tokens after 7 days. (For personal self-use you do not need Google verification—simply click through the "Unverified app" warning once during authorization.)
3. **No runtime `redirect_uri` is sent** during token refresh.

#### Tianyi Cloud Drive (`189pc`)

1. Supports both **Personal Cloud** (`cloud_type: "personal"`, default `root_folder_id: "-11"`) and **Family Cloud** (`cloud_type: "family"`, optional `family_id` auto-resolved at runtime if omitted).
2. **Zero static secrets**: Do not put `refresh_token` in `config.yaml`. Run `finlist auth` and select `[1] QR Code login` to scan and confirm with the Tianyi Cloud mobile app (works on both Mac/desktop and headless VPS, with no captcha or OCR), or choose `[2]` to paste an existing `refresh_token` / `access_token`.
3. **Streaming & link TTL**: Uses 302 direct CDN links by default (set `proxy: true` to proxy Range streams through `finlist`) with a default `link_ttl: "10m"` since Tianyi CDN links expire quickly. Rotated tokens are persisted atomically in SQLite by `finlist.service`.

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
- `internal/vfs/` — Read-only storage drivers (`onedrive`, `gdrive`, `189pc`, `alias`, `local`), VFS routing, singleflight TTL caching, QPS rate limiting, Range proxy, and OAuth/QR CLI helpers
- `internal/probe/` — Minimal HTTP Range sparse MP4/MKV container planner (`mediastub`-style) + `ffprobe` extraction
- `internal/metadata/` — Filename/episode/sidecar parser, Kodi/Jellyfin `.nfo` parser, NFO-first merger, TMDB v3 client, and local resizing image cache
- `internal/scanner/` — Concurrency-bounded, manual-only incremental library scanner
- `internal/jellyfin/` — Jellyfin 10.11 compatible REST API, Pure Direct Play streaming, SRT→VTT subtitle converter, WebSocket hub, admin endpoints, and SPA server
- `web/` — Customized [`jellyfin-vue`](https://github.com/qbisi/jellyfin-vue) web client (GPL-3.0-only; see `web/LICENSE`)
- `deploy/nginx.conf.example` — Production Nginx reverse-proxy template
- `config.example.yaml` — Full commented configuration template
- `docs/prd.md` — Product requirements & architecture design document
