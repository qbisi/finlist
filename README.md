# finlist

Personal cloud-drive Movie & TV Show media server in Go (Jellyfin 10.11 compatible API) in a monorepo with a customized `jellyfin-vue` web client.

## Repository Layout

- `cmd/finlist/` — Go server & CLI entrypoint
- `docs/prd.md` — Product requirements & architecture design draft
- `web/` — Web frontend based on [`jellyfin-vue`](https://github.com/qbisi/jellyfin-vue) (imported cleanly from commit `132c7e6`, licensed under GPL-3.0-only; see `web/LICENSE`)

## Key Goals

- **Media scope**: Movies & TV Shows only (`mp4`, `m4v`, `mkv`, `webm`)
- **Cloud backends**: Read-only `onedrive`, `gdrive`, `alias` (+ `local` for dev/test)
- **Media probing**: Minimal HTTP Range sparse probing (inspired by [`mediastub`](https://github.com/qbisi/mediastub)) + `ffprobe`
- **Metadata**: Local `.nfo` priority + TMDB v3 scraping (cached locally in SQLite)
- **Playback**: Pure Direct Play only (OneDrive 302 / GDrive Range proxy), zero backend transcoding, compatible with Findroid & customized `jellyfin-vue`
