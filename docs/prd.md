# finlist 产品需求与架构设计文档（PRD v1.0）

## 1. 项目定位与边界

**`finlist`** 是一款面向个人自用的轻量级 Go 单二进制影音服务器，融合 **网盘 VFS 直连/代理（借鉴 OpenList）+ 最小 Range 稀疏探测（复用 `mediastub/core`）+ 电影/剧集刮削 + Jellyfin 10.11 兼容协议**，服务于 **Web（改造版 `jellyfin-vue`）** 与 **Android（Findroid）** 在线播放。

### 1.1 硬性约束与非目标（Scope）

| 维度 | 明确约定 |
| :--- | :--- |
| **媒体类型** | 仅支持 **电影（Movie）** 与 **电视剧（Series / Season / Episode）**；不做音乐、电子书、照片、Live TV、DLNA、SyncPlay、插件市场。 |
| **容器格式** | 仅索引与播放 **`mp4` / `m4v` / `mkv` / `webm`**；其余视频容器直接忽略。 |
| **播放策略** | **纯 Direct Play，永不依赖后端视频/音频转码**；Web 端不支持的格式/编码直接报错提示，不做 FFmpeg 实时转码。 |
| **字幕策略** | Findroid 原生支持内封 + 外挂字幕；**Web 端仅加载外挂字幕**（`.srt` / `.vtt` / `.ass` / `.ssa`），不做 MKV 内封字幕抽取。 |
| **网盘策略** | **严格只读**（永不向网盘写入、修改或删除文件）；内置 **`onedrive`、`gdrive`、`189pc`（天翼云盘个人/家庭云）、`alias`**（加开发测试用 `local`）。 |
| **元数据策略** | 以 **TMDB v3** 为主，**尊重网盘已有 `.nfo` 与本地海报**；所有结构化数据与图片缓存仅存本地（SQLite + 缓存目录）。 |
| **运行环境** | 个人自用，目标部署环境为低配 **`x86_64-linux` NixOS + Nginx**，服务端依赖仅需系统 `ffprobe`。 |

---

## 2. 系统总体架构

```mermaid
flowchart TD
    subgraph Clients["客户端"]
        Web["改造版 jellyfin-vue (Browser)"]
        Findroid["Findroid (Android ExoPlayer)"]
    end

    Nginx["Nginx (TLS / HTTP2 / WS / proxy_buffering off)"]
    Web --> Nginx
    Findroid --> Nginx

    subgraph Finlist["finlist (Go 单二进制 + 内嵌/同源前端静态资源)"]
        API["Jellyfin 10.11 兼容 API + /socket WebSocket"]
        Stream["Direct Play 路由器 (302 重定向 / 透明 Range 代理 / 字幕转 VTT)"]
        Scanner["限速增量扫库 + mediastub/core 稀疏探测 + ffprobe"]
        Scraper["NFO 解析器 + TMDB v3 刮削 + 图片缩放/WebP 缓存"]
        VFS["统一 VFS 层 (挂载路由 + singleflight 目录/直链 TTL 缓存)"]
        Drivers["驱动层: onedrive / gdrive / 189pc / alias / local"]
        Store[("SQLite (WAL) + 本地图片缓存")]
    end

    Nginx --> API
    Nginx --> Stream
    API --> Store
    API --> Stream
    Stream --> VFS
    Scanner --> VFS
    Scanner --> Scraper
    Scraper --> Store
    VFS --> Drivers

    Drivers -->|"302 直链 / Graph API"| OD["OneDrive / SharePoint"]
    Drivers -->|"Bearer 代理 / Drive v3"| GD["Google Drive"]
    Drivers -->|"302 直链 / HMAC-SHA1 PC API"| C189["天翼云盘 (189pc 个人/家庭云)"]
    Scraper -.->|"仅刮削期"| TMDB["TMDB API v3"]
```

---

## 3. 核心模块需求

### M1. 存储驱动与 VFS 层

借鉴 OpenList 架构进行干净重写（去除其 90+ 冗余依赖与全局状态），统一定义只读驱动接口：
- `List(ctx, dir) ([]Obj, error)`
- `Get(ctx, path) (Obj, error)`
- `Link(ctx, obj) (*Link, error)`（包含 `URL`、`Headers`、`MustProxy`、`ExpiresAt`）

#### 驱动规格
1. **`onedrive`（Microsoft Graph API）**：
   - 支持个人版（`/v1.0/me/drive`）与 SharePoint（`/v1.0/sites/{site_id}/drive`），按路径（`root_path`）寻址。
   - **OAuth 认证**：静态配置仅需 `client_id`（公共客户端 `client_secret` 允许留空）；`refresh_token` 可选（推荐留空并通过 `finlist auth` 交互式授权热加载），**运行时刷新不强制 `redirect_uri`**。未授权挂载不阻塞服务启动，访问时返回 `ErrNotAuthenticated`。
   - **修复 OpenList 隐患**：Token 刷新必须加并发互斥锁（`sync.Mutex`）；因微软会轮换 `refresh_token`，刷新成功后必须**原子持久化到 SQLite 状态表**（与只读 NixOS `config.yaml` / `sops-nix` 静态配置彻底解耦）。
   - **播放策略**：默认支持 **302 直链**（`@microsoft.graph.downloadUrl`，显式设置 35 分钟 Link TTL），可选配置 `custom_host`（如 Cloudflare Worker 反代并补齐 CORS）或 `proxy: true` 强制代理。
2. **`gdrive`（Google Drive API v3）**：
   - 按 `root_folder_id` 寻址，全量开启 `includeItemsFromAllDrives=true&supportsAllDrives=true`（支持共享云端硬盘），自动解析 Shortcut 目标。
   - **OAuth 认证**：静态配置仅需 `client_id` / `client_secret`（同时可选支持 Service Account JSON）；`refresh_token` 可选（推荐通过 `finlist auth` 交互式授权由服务端使用自身 `client_secret` 完成 code 换取并热加载）。刷新请求不传 `redirect_uri`。
   - **修复 OpenList 隐患**：刷新加互斥锁、限制 401 重试次数（最多 1 次）、显式设置 45 分钟 Link TTL、对 403/429 限流实现指数退避与 `Retry-After` 支持。
   - **播放策略**：强制 `MustProxy: true`，由 `finlist` 透传 `Authorization: Bearer` 并完整转发 HTTP `Range` / `206 Partial Content`。
3. **`189pc`（天翼云盘 PC API，个人云 / 家庭云）**：
   - 严格只读（仅 `List` / `Get` / `Link`），支持个人云（`cloud_type: "personal"`，默认 `root_folder_id: "-11"`）与家庭云（`cloud_type: "family"`，`family_id` 留空时自动解析默认家庭空间）。
   - **动态认证（Mode 1）**：静态配置无需 `client_id`、`client_secret` 或 `refresh_token`，未授权挂载不阻塞服务启动（访问返回 `ErrNotAuthenticated`）；通过 `finlist auth` 交互式**扫码登录**（天翼云盘 App 扫码确认，零验证码破解、零 OCR）或粘贴已有 `refresh_token` / `access_token` 推送至服务端持久化到 SQLite 并即时热加载。
   - **协议与刷新**：按天翼云盘 PC 协议使用 HMAC-SHA1 请求签名；会话与 Token 刷新加并发互斥锁，遇 `InvalidSessionKey` / `InvalidAccessToken` / 401 最多自动重试 1 次，并原子持久化轮换后的 `refresh_token`。
   - **播放策略**：默认 **302 直链**（通过单跳无自动重定向客户端解析最终 CDN 下载地址，默认 `link_ttl: 10m`），同时支持按需设置 `proxy: true` 走服务端透明 Range 代理。
4. **`alias`（虚拟聚合/容灾驱动）**：
   - 支持单路径映射与同名多源合并（union），`List` 按文件名首源优先去重，`Link` 支持 `first`（顺序容灾）与 `random`（随机负载）策略。
5. **`local`（开发测试专用）**：
   - 仅限本地目录只读，供 L2/L3 自动化测试和浏览器冒烟使用。

#### VFS 公共能力
- 最长前缀挂载路由；
- 两级缓存：目录缓存（默认 5m TTL，可按挂载配置）+ 直链缓存（遵循驱动 `ExpiresAt`，默认 ≤35m、`189pc` 默认 10m），均用 `singleflight` 合并并发穿透；
- 限速递归遍历（`rate.Limiter` 控制每挂载 QPS，防止触发网盘风控）。

#### CLI 交互式 OAuth 授权向导（`rclone config` 风格）
内置 `finlist auth` 交互式向导（直接与运行中的 `finlist.service` 通信，支持 HTTP/HTTPS 与 Unix Domain Socket `unix:///run/finlist/finlist.sock`，避免 `sops-nix` 轮换漂移与 `/var/lib/finlist` 权限问题）：
- 管理员鉴权后拉取 `GET /api/finlist/mounts` 展示 OAuth 挂载列表与授权状态（含 `189pc/personal`、`189pc/family` 提示，绝不泄露 `client_secret` 或任何 token）；
- **OneDrive**：运行 Microsoft Device Code Flow（无需 `client_secret`），将 token 推送至 `POST /api/finlist/mounts/{name}/token`，由服务端写入 SQLite 并即时生效（免重启）；
- **Google Drive**：本地 Mac/桌面端支持拉起本地 `http://127.0.0.1:53682/callback` 自动接收回调；无头 NixOS VPS 支持 `--headless` 粘贴回调 URL 模式，仅提交 `code` + `redirect_uri` 给服务端用其自身的 `client_secret` 换取 token 并热加载；
- **天翼云盘（`189pc`）**：提供 `[1] QR Code login`（打印二维码链接并轮询扫码确认状态，Mac 与无头 VPS 体验一致，无任何验证码/OCR 逻辑）与 `[2] 粘贴已有 refresh_token / access_token` 回退方案，完成后直接推送至 `POST /api/finlist/mounts/{name}/token` 持久化并免重启热加载。

---

### M2. 媒体库扫描与容器探测（复用 `mediastub/core`）

1. **增量指纹判定**：
   - 每个远端文件生成指纹 `Fingerprint = Path + Size + ModTime + ETag`。
   - 扫描时指纹未变则直接跳过探测与刮削；已删除的远端文件从本地库清理（级联清理孤儿 Season/Series）。
2. **文件识别规则**：
   - 视频：仅 `.mp4`、`.m4v`、`.mkv`、`.webm`。
   - 外挂字幕（同目录最长视频主干前缀匹配，支持 0~2 段语言/标记如 `.zh.forced.srt`）：`.srt`、`.vtt`、`.ass`、`.ssa`。
   - 本地元数据与图片（严格只读）：
     - 电影级：`<stem>.nfo`、`movie.nfo`、`<stem>-poster.jpg`、`poster.jpg`、`fanart.jpg`、`backdrop.jpg`、`clearlogo.png` 等；
     - 剧集级：`tvshow.nfo`、`season.nfo`、`<episode_stem>.nfo`、`poster.jpg`、`fanart.jpg`、`season01-poster.jpg`、`<episode_stem>-thumb.jpg` 等。
3. **低流量容器探测**：
   - 将网盘驱动的 Range Reader 封装为 `mediastub/core.Source`，经 `BudgetedSource`（256 KiB 合并窗口、硬上限 16 MiB / 128 请求）构造稀疏容器计划 `core.Plan`。
   - 将 `core.Plan` 写入内存/临时稀疏文件后调用系统 `ffprobe -v quiet -print_format json -show_format -show_streams -show_chapters`，提取：
     - `RunTimeTicks`（`duration * 10_000_000`）、`Container`、`Bitrate`；
     - 所有 `Video`（Codec、Profile、Width、Height、BitDepth、VideoRange/HDR、FPS）、`Audio`（Codec、Channels、Language、Title、IsDefault）、`Subtitle`（内封轨道信息，供 Findroid 识别）。
   - **对 `mediastub/core` 的增量增强**：在 `matroska.go` 中补充保留 `Chapters`（`0x1043a770`）以支持章节跳转（Phase 2/3）。

---

### M3. 刮削与元数据引擎（尊重 `.nfo` + TMDB v3）

1. **信息来源优先级（严格只读网盘）**：
   - **Level 1：已有 `.nfo` 文件**（Kodi / Jellyfin XML 格式）：
     - 若存在 `movie.nfo` / `<stem>.nfo` / `tvshow.nfo` / `<ep>.nfo`，解析标题、原名、排序名、简介、年份、首播日、分级、评分、类型、演职员以及外部 ID（`<tmdbid>` / `<imdbid>` / `<uniqueid type="tmdb">`）。
     - **尊重原则**：NFO 中已明确给出的文本字段不被 TMDB 覆盖；若 NFO 中带有 `tmdbid` 且缺少图片或演职员头像，仅按需向 TMDB 补充缺失项。
   - **Level 2：文件名 / 目录名解析 + TMDB v3 API**：
     - 支持标准命名：`Movie Title (2024)`、`Show Name (2023)/Season 01/Show.S01E02.2160p.mkv`、`S00E01`（Specials）、以及目录/文件名显式标记 `[tmdbid-12345]`。
     - 语言策略：优先请求 `zh-CN`，若标题/简介为空自动回退 `en-US`。
2. **图片服务与本地缓存**：
   - 优先级：网盘同目录本地海报/背景图 → TMDB 图片。
   - 首次读取后落盘到本地 `cache/images/` 目录（按 `item_id + image_type + tag` 寻址），后续完全本地提供，不重复请求网盘或 TMDB。
   - 支持 Jellyfin 图片缩放参数（`maxWidth`、`maxHeight`、`quality`、`format=Webp|Jpg|Png`），缩放结果落本地缓存。

---

### M4. Jellyfin 10.11 兼容协议层

#### 通用约定
- **版本声明**：`/System/Info/Public` 返回 `Version: "10.11.11"`（满足 Findroid v1.x 与 `@jellyfin/sdk@0.13.0` 的最低版本校验）。
- **序列化**：JSON 字段 PascalCase、字符串枚举、省略 `null`、GUID 输出 32 位小写无连字符十六进制（输入兼容带连字符 UUID）。
- **鉴权**：按序解析 `Authorization: MediaBrowser Token="..."`、`X-Emby-Authorization`、`X-Emby-Token`、`X-MediaBrowser-Token`、`ApiKey` / `api_key` 查询参数。
- **路由双兼容**：所有现代 10.9+ 扁平路由同时挂载 `/Users/{userId}/...` 兼容别名。

#### 核心端点清单

| 分类 | 必须实现的接口（含旧版别名） |
| :--- | :--- |
| **系统与鉴权** | `GET /System/Info/Public`, `GET /System/Info`, `GET/POST /System/Ping`, `GET /Branding/Configuration`, `GET /Users/Public`, `POST /Users/AuthenticateByName`, `GET /Users/Me`, `GET /Users/{id}`, `POST /Sessions/Logout` |
| **视图与首页** | `GET /UserViews` (`/Users/{id}/Views`), `GET /Items/Latest` (`/Users/{id}/Items/Latest`, **返回裸数组**), `GET /UserItems/Resume` (`/Users/{id}/Items/Resume`), `GET /Shows/NextUp` |
| **库浏览与详情** | `GET /Items` (`/Users/{id}/Items`, 支持 `parentId`/`ids`/`recursive`/`includeItemTypes`/`filters`/`sortBy`/`sortOrder`/`genres`/`genreIds`/`years`/`personIds`/`searchTerm`/`startIndex`/`limit`), `GET /Items/{id}` (`/Users/{id}/Items/{id}`), `GET /Items/{id}/Similar`, `GET /Items/{id}/Ancestors`, `GET /Shows/{id}/Seasons`, `GET /Shows/{id}/Episodes`, `GET /Items/Filters`, `GET /Genres`, `GET /Persons`, `GET /Search/Hints` |
| **播放与媒体流** | `GET/POST /Items/{id}/PlaybackInfo`, `GET/HEAD /Videos/{id}/stream` & `/Videos/{id}/stream.{container}`, `GET /Items/{id}/Download` |
| **外挂字幕** | `GET /Videos/{id}/{mediaSourceId}/Subtitles/{index}/Stream.{format}` & `.../{startPositionTicks}/Stream.{format}`（支持 `.srt` 实时转 `.vtt` 与 `.ass`/`.ssa` 原样输出） |
| **图片** | `GET/HEAD /Items/{id}/Images/{type}` & `/{type}/{index}`, `GET/HEAD /UserImage`（免鉴权） |
| **进度与状态** | `POST /Sessions/Capabilities/Full`, `POST /Sessions/Playing`, `POST /Sessions/Playing/Progress`, `POST /Sessions/Playing/Stopped`, `POST/DELETE /UserPlayedItems/{id}` (`/Users/{uid}/PlayedItems/{id}`), `POST/DELETE /UserFavoriteItems/{id}` (`/Users/{uid}/FavoriteItems/{id}`), `GET/POST /DisplayPreferences/{id}` |
| **实时推送** | `GET /socket`（WebSocket：处理 `ForceKeepAlive`/`KeepAlive`，状态变更推送 `UserDataChanged` 与 `LibraryChanged`） |

#### 纯 Direct Play 播放响应规范
- `BaseItemDto.MediaSources` 与 `PlaybackInfoResponse.MediaSources` 统一返回：
  - `SupportsDirectPlay: true`、`SupportsDirectStream: true`、`SupportsTranscoding: false`
  - `Type: "Default"`、`Container: "mp4" | "mkv" | "webm"`、`Protocol: "File"`
- `GET/HEAD /Videos/{id}/stream.{container}` 分发逻辑：
  - `gdrive` 或配置 `proxy: true` → 服务端透明 Range 代理（透传 `Range` / `If-Range`，返回 `206`、`Accept-Ranges`、`Content-Range`、`Content-Type`）；
  - `onedrive` / `189pc`（默认）→ `302 Found` 跳转新鲜直链（带 `Referrer-Policy: no-referrer`、`Cache-Control: no-store`）；
- 外挂字幕 `MediaStream` 统一设置 `IsExternal: true`、`DeliveryMethod: "External"`、`DeliveryUrl: "/Videos/{itemId}/{mediaSourceId}/Subtitles/{index}/Stream.{vtt|ass|ssa}"`（相对路径，由 `finlist` 同源提供）。

---

### M5. 配置体系与诊断能力（Phase 1 配置文件驱动）

> [!IMPORTANT]
> **NixOS 只读配置与动态 Token 彻底解耦（Mode 1）**：NixOS 生成的 `config.yaml` 通常位于只读的 `/nix/store`，且静态凭据由 `sops-nix` / systemd `EnvironmentFile` 管理。为避免 `refresh_token` 轮换导致 `sops-nix` 漂移与 `/var/lib/finlist` 文件权限冲突，`config.yaml` 仅保存静态的 `client_id` / `client_secret`（`189pc` 甚至无需任何静态凭据，均无需写 `refresh_token`），未授权挂载不阻塞 `finlist serve` 启动；交互式执行 `finlist auth` 通过 HTTP/HTTPS 或 Unix Socket 推送 token / auth code，由 `finlist.service` 统一持久化到 SQLite `oauth_tokens` 表并即时热加载。

- `config.yaml` 结构概览：
  - `server`: 监听地址（支持 `unix:///run/finlist/finlist.sock` 或 `127.0.0.1:8096`）、`data_dir`、`cache_dir`、`web_dir`、`log_http_compat`；
  - `auth`: 个人用户名 + 密码哈希（或初始密码环境变量）；
  - `tmdb`: `api_key`（环境变量注入）、`language: zh-CN`、`proxy`（可选）；
  - `mounts`: `onedrive` / `gdrive` / `189pc` / `alias` / `local` 挂载定义（`onedrive` / `gdrive` 仅需静态 `client_id` / `client_secret`，`189pc` 仅需 `cloud_type` 等非敏感字段）；
  - `libraries`: 媒体库列表（`name`、`type: movies | tvshows`、`paths: ["/alias-movies"]`、`scan_concurrency: 2`）；**仅支持手动触发扫库，不设后台定时扫库**，单次扫库通过全局互斥锁防重入，并严格限制探测/刮削并发度与每挂载 QPS。
- 轻量运维 API（`/api/finlist/*`，需管理员 Token）：
  - `GET /api/finlist/mounts`（列出各挂载授权状态，绝不泄露 `client_secret` 或任何 token）、`POST /api/finlist/mounts/{name}/token`（接收直接 token 或由服务端完成 `code` 换取，持久化 SQLite 并热加载挂载）；
  - `POST /api/finlist/scan`（手动触发指定或全库增量扫描，受全局单任务锁 + 并发上限约束）、`GET /api/finlist/scan/status`、`GET /api/finlist/health`。
- 诊断日志（`log_http_compat: true`）：记录客户端标识、所有 4xx/5xx/404 请求与脱敏参数，专用于 Findroid 联调排错。

---

### M6. `jellyfin-vue` 前端改造要点（Phase 2）

1. **功能裁剪**：移除音乐、专辑、艺术家、电子书、直播电视、SyncPlay、服务端插件/转码设置等无关菜单和路由，聚焦电影与电视剧。
2. **去除 `<video crossorigin>` 跨域阻塞**：
   - 仅保留视频外挂字幕通过同源 `fetch` 拉取并用内置 `SubtitleTrack` / `assjs` 渲染，去掉 `<video>` 上的 `crossorigin`，使 OneDrive 302 直链即使不走 `CustomHost` 也能在 Chromium 直接播放。
3. **无转码明确报错**：当 `<video>` 触发 `MEDIA_ERR_SRC_NOT_SUPPORTED` / 编码不支持时，直接弹窗清晰提示“当前浏览器不支持该媒体格式/编码（建议使用 Chrome/Edge 或 Findroid 播放）”，并附带一键复制流地址按钮。
4. **同源交付**：CI 构建为静态 `dist/` 目录，由 `finlist` 同端口托管（SPA fallback 到 `index.html`），Nginx 仅需反代单个上游。

---

## 4. SQLite 核心数据模型

默认采用纯 Go SQLite（`modernc.org/sqlite`，`CGO_ENABLED=0`）并开启 `WAL` + `FOREIGN KEY`：

| 表名 | 核心字段与用途 |
| :--- | :--- |
| `users` / `sessions` | 个人用户信息、AccessToken、DeviceId、ClientName、LastActivity。 |
| `oauth_tokens` | `mount_name (PK)`, `seed_hash`, `refresh_token`, `access_token`, `expires_at`, `updated_at`（解决 OneDrive / GDrive / 189pc 轮换持久化）。 |
| `libraries` | `id (32-hex)`, `name`, `collection_type ('movies'|'tvshows')`, `vfs_paths_json`。 |
| `items` | `id (32-hex)`, `library_id`, `parent_id`, `series_id`, `season_id`, `type ('Movie'|'Series'|'Season'|'Episode')`, `name`, `original_title`, `sort_name`, `overview`, `year`, `premiere_date`, `season_number`, `episode_number`, `community_rating`, `official_rating`, `tmdb_id`, `imdb_id`, `nfo_hash`, `runtime_ticks`, `date_created`, `updated_at`。 |
| `media_files` | `item_id (PK)`, `vfs_path (UNIQUE)`, `fingerprint`, `size`, `mod_time`, `etag`, `container`, `bitrate`, `streams_json` (`[]MediaStream`), `chapters_json`。 |
| `subtitles` | `id`, `item_id`, `stream_index`, `vfs_path`, `format`, `language`, `title`, `is_default`, `is_forced`, `fingerprint`。 |
| `images` | `item_id`, `image_type`, `image_index`, `tag`, `source_type ('vfs'|'tmdb')`, `source_ref`, `local_path`, `width`, `height`, `blur_hash`。 |
| `genres` / `item_genres` | 类型标签与多对多关联。 |
| `people` / `item_people` | 演职员（Name、Role、Type、TmdbID、ImageTag）与关联。 |
| `user_item_data` | `(user_id, item_id)`、`played`、`play_count`、`playback_position_ticks`、`is_favorite`、`last_played_date`。 |
| `display_preferences` | `(user_id, client, pref_id)`、`custom_prefs_json`（供 `jellyfin-vue` 保存前端偏好）。 |

---

## 5. 开发、测试与 NixOS（`x86_64` + Nginx）部署闭环

### 5.1 自动化测试（云端开发沙盒）
- **L1 单测**：`mediastub/core` 合成媒体 + `ffprobe`；`onedrive`/`gdrive`/`189pc`/`alias` Mock HTTP（含并发刷新锁、HMAC-SHA1 签名、QR 扫码登录轮询、401/429、206 Range、302）；NFO 解析 + TMDB Mock。
- **L2 协议契约测试**：Go `httptest` 完整回放 Findroid + `jellyfin-vue` 认证、浏览、播放、Range、SRT→VTT、进度上报、WebSocket 推送。
- **L3 浏览器冒烟**：本地 `ffmpeg` 合成极小 `mp4`/`mkv`/`webm` + `.srt`/`.ass` → `local` 驱动 → 内置浏览器实测改造版 `jellyfin-vue`。

### 5.2 GitHub Actions 自动构建与部署（模式 B）
- **CI Workflow**（`.github/workflows/ci-deploy.yml`）：
  1. 在 `ubuntu-latest` 跑 `go test ./...`；
  2. 编译静态后端：`CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o finlist ./cmd/finlist`；
  3. 编译改造版 `jellyfin-vue` 静态产物；
  4. 打包发布 GitHub Release（`dev` / semver tag）并更新制品；
  5. **自动部署到 NixOS（仅限受限 Deploy Key）**：通过 GitHub Repo Encrypted Secret 里的专用受限 SSH Key 触发低配 NixOS 拉取预编译产物并重启 `finlist.service`（不执行任何本机编译）。
- **NixOS 集成**：
  - 提供与 [`mediastub`](https://github.com/qbisi/mediastub) 风格一致的 `flake.nix` + `module.nix`（`services.finlist`、`StateDirectory=finlist`、`CacheDirectory=finlist`、`EnvironmentFile`、可选监听 Unix Socket `/run/finlist/finlist.sock`）。
  - **Nginx 反代要点**：关闭 `proxy_buffering off;`（避免视频 Range 流卡顿与内存暴涨）、支持 `/socket` WebSocket `Upgrade`、合理 `proxy_read_timeout`（长连接流播放）。

---

## 6. 分阶段实施路线图

| 阶段 | 核心交付物 | 验收标准（DoD） |
| :--- | :--- | :--- |
| **Phase 1：MVP 闭环（Findroid 可播）** | 项目脚手架 + SQLite + `config.yaml` + `onedrive`/`gdrive`/`189pc`/`alias`/`local` 驱动 + `finlist auth` CLI + 嵌入 `mediastub/core` 探测 + NFO 优先 & TMDB 刮削 + Jellyfin 10.11 核心 API + CI 自动编译部署 | **Android Findroid** 成功登录 NixOS 域名、浏览真实 OneDrive/GDrive/天翼云盘（189pc）电影与剧集海报墙、302/代理直放 `mp4/mkv/webm`、正常拖拽与续播进度同步。 |
| **Phase 2：Web 端与体验闭环** | `/socket` WebSocket 实时推送、图片缩放/WebP 缓存、`DisplayPreferences`、改造版 `jellyfin-vue`（裁剪 + 去 `crossorigin` + 明确不可播报错 + 字幕渲染）并由 `finlist` 同端口托管 | **Chrome / Edge** 访问域名完成登录、浏览、Direct Play 播放（含 OneDrive/189pc 302 与 GDrive 代理）、外挂字幕切换、收藏/已看实时同步。 |
| **Phase 3：稳定性与进阶完善** | 手动限并发增量扫库优化、手动识别/重刮削 API（Identify）、多版本电影合并、Findroid 离线下载、MKV `Chapters` 探测扩展、纯声明式 NixOS `module.nix` 收口 | 长期稳定运行、低内存（目标常驻 < 80 MiB）、扫库严格可控不触发网盘风控。 |
