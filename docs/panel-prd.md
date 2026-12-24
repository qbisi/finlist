# finlist 媒体管理与整理控制面板 PRD（v1.1 定稿）

## 1. 定位与已锁定决策

本控制面板直接内嵌在改造版 `jellyfin-vue` 前端内（路由 `/admin/*`，侧边栏管理员入口，复用现有 Vuetify 3 暗色主题、Admin Token 与 `/socket` WebSocket），零额外端口与服务。

### 已确认的 4 项架构边界
1. **配置与状态分层（NixOS 友好）**：
   - **`config.yaml`（静态稳定配置）**：`server`、`auth`、`tmdb`、`mounts` 静态定义（含 `sops-nix` / `EnvironmentFile` 注入的静态 `client_id`/`client_secret`）以及可选的静态 `libraries`；
   - **SQLite（动态状态与面板管理数据）**：`oauth_tokens`（轮换 Token）、**面板动态管理的远程媒体库与 VFS 路径**（`source='panel'`，与 `config.yaml` 中 `source='config'` 的库隔离互不覆盖）、`ignored_paths`、`scan_errors`、元数据字段锁 `locked_fields`、自定义本地封面。
2. **Phase 1 重点范围**：
   - **纳入 Phase 1**：Web 端模式 1 热授权（含 **`189pc` 网页弹窗二维码扫码**、`onedrive` 设备码、`gdrive` 回调粘贴）、远程媒体库与 VFS 路径管理、只读 VFS 浏览器 + 单文件稀疏探测测试、精细手动扫库（全库/单库/单子目录 + WS 实时进度 + 取消 + 异常/忽略清单）、无 TMDB 依赖的本地元数据编辑与字段锁定/本地封面上传、在线 `--log-http-compat` 诊断日志与会话管理。
   - **暂缓至 Phase 2**：TMDB Identify 候选搜索与 TMDB 候选海报挑选（待有真实 TMDB 测试素材后启用）。
   - **预留至 Phase 3**：云盘侧文件重命名与移动管理（VFS 驱动层预留可选 `WritableDriver` 接口，默认只读，需挂载显式开启 `allow_write: true`）。

---

## 2. 架构与导航设计

```mermaid
flowchart LR
    Admin["Finlist 管理控制台 (/admin)"]
    Admin --> Tab1["总览与扫库\n统计 · 缓存清理 · 定向扫库 · WS 实时进度 · 异常/忽略"]
    Admin --> Tab2["媒体库与 VFS\n远程库 CRUD · 只读目录浏览器 · 单文件稀疏探测诊断"]
    Admin --> Tab3["挂载与授权\n挂载状态 · 189pc 网页扫码 · OneDrive 设备码 · GDrive 授权 · 清缓存"]
    Admin --> Tab4["媒体整理\n待整理筛选 · 元数据在线编辑与字段锁 · 重跑 ffprobe · 上传本地封面 · 字幕调整"]
    Admin --> Tab5["诊断与会话\n在线 --log-http-compat 日志 · 活跃设备会话管理"]
```

---

## 3. Panel Phase 1 详细需求（本次实施范围）

### 3.1 总览、精细手动扫库与异常审计（`/admin`）
- **系统概览**：电影/剧集/季/集统计、异常文件数、缺封面数、SQLite 体积、本地图片缓存体积 + **一键清理孤儿图片缓存**。
- **手动限并发扫库**（严禁定时扫库）：
  - 支持触发全库、单库或**指定 VFS 子目录**扫描；
  - 扫描期间通过 `/socket` 广播 `FinlistScanProgress`（当前库、当前路径、已扫/新增/更新/跳过/失败数），支持**中途取消**（`POST /api/finlist/scan/cancel`）。
- **扫库异常与忽略清单**：
  - 持久化最近扫库失败记录（如天翼 `InfoSecurityErrorCode`、损坏文件、探测失败）；
  - 支持 **“重试单文件”** 与 **“加入忽略清单（`ignored_paths`）”**（后续扫库自动跳过，可随时恢复）。

### 3.2 远程媒体库管理与只读 VFS 浏览器（`/admin/libraries`）
- **远程媒体库 CRUD（SQLite 持久化）**：
  - 面板可新建/编辑/删除 `source='panel'` 媒体库：名称、类型（`movies` / `tvshows`）、一个或多个远程 VFS 路径、`scan_concurrency`（1~8，默认 2）；
  - `config.yaml` 中声明的库标记为 `source='config'`，重启时仅同步 `'config'` 库，绝不误删 `'panel'` 库。
- **只读 VFS 目录树浏览 & 单文件稀疏探测测试**：
  - 在弹窗或分栏中浏览任意已挂载网盘目录树，一键勾选路径加入媒体库；
  - 对任意视频文件点击 **“测试稀疏探测”**，即时跑一次 `mediastub/core` + `ffprobe` + 链接检查，展示：Range 请求数、拉取 KiB、耗时、视频/音频/字幕轨道以及 302/Range 状态。

### 3.3 挂载状态与 Web 端模式 1 热授权（`/admin/mounts`）
- 展示所有挂载（`189pc`、`onedrive`、`gdrive`、`alias`、`local`）的授权状态、302/代理模式、TTL、QPS，支持**一键清空挂载缓存**。
- **Web 端热授权（零终端、零重启、Token 仅落 SQLite）**：
  - **`189pc`**：点击“扫码授权” → 后端启动内存 QR 会话并返回二维码 Data URL（本地 `go-qrcode` 编码的 PNG Base64，零第三方依赖），网页弹窗展示二维码并每秒轮询状态（等待扫码 → 已扫码待确认 → 授权成功热激活）；
  - **`onedrive`**：点击“设备码授权” → 网页展示验证 URL 与短码，后台轮询 Device Code 完成后自动持久化并热激活；
  - **`gdrive`**：网页展示 Google 授权链接 + 回调 URL 粘贴框，提交后由服务端用自身 `client_secret` 换取 Token 并热激活；
  - 全部 OAuth 挂载同时支持“粘贴已有 Token”兜底。

### 3.4 本地媒体整理与元数据编辑（`/admin/media`，无 TMDB 依赖）
- **待整理筛查表格**：分页列出电影/剧集，支持按库、类型、关键词以及快捷标签（`缺海报`、`缺简介/年份`、`已锁定`）筛选。
- **在线编辑与字段锁定**：
  - 编辑标题、原名、排序名、年份、首播日、简介、分级、评分、类型、剧集季/集号；
  - 保存时自动把手工改动写入 `locked_fields`（也可一键解锁），后续扫库/重读 NFO **绝不覆盖已锁字段**。
- **单条目维护**：
  - 查看 VFS 路径、`MediaStreams`、章节与外挂字幕；支持调整外挂字幕语言/标题/默认/强制标记；
  - **一键重跑 `ffprobe` & 重读 `.nfo`**；
  - **上传本地自定义封面/背景图**（落盘到 `cache/images/custom/` 并自动锁定 `is_locked=1`，绝不写回网盘）。

### 3.5 在线协议诊断与活跃会话（`/admin/diagnostics`）
- 内存环形缓冲区（最近 300 条）实时捕获 `--log-http-compat` 脱敏日志（状态码、客户端、路径、脱敏查询参数），支持网页按状态码/客户端过滤，Findroid 联调无需 SSH 翻 `journalctl`。
- 展示活跃设备会话并支持手动踢出。

---

## 4. 数据模型增量设计（SQLite 幂等迁移）

| 变更 | 结构 |
| :--- | :--- |
| `libraries` 扩展列 | `source TEXT NOT NULL DEFAULT 'config'`（`'config'` \| `'panel'`）、`scan_concurrency INTEGER NOT NULL DEFAULT 2` |
| `items` 扩展列 | `locked_fields TEXT NOT NULL DEFAULT ''`、`metadata_source TEXT NOT NULL DEFAULT ''` |
| `images` 扩展列 | `is_locked INTEGER NOT NULL DEFAULT 0` |
| `ignored_paths` 新表 | `(vfs_path TEXT PRIMARY KEY, library_id TEXT NOT NULL DEFAULT '', reason TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL)` |
| `scan_errors` 新表 | `(vfs_path TEXT PRIMARY KEY, library_id TEXT NOT NULL, stage TEXT NOT NULL, message TEXT NOT NULL, last_seen TEXT NOT NULL)` |

---

## 5. 新增 `/api/finlist/*` 契约（管理员鉴权）

| 分类 | 接口 | 说明 |
| :--- | :--- | :--- |
| **总览/诊断** | `GET /api/finlist/stats` | 库统计、异常数、缺图数、DB/缓存大小、扫库状态 |
| | `POST /api/finlist/cache/prune-images` | 清理未引用孤儿图片缓存 |
| | `GET /api/finlist/diagnostics/logs` | 获取环形缓冲区脱敏兼容错误日志 |
| | `GET /api/finlist/sessions` / `DELETE /api/finlist/sessions/{id}` | 查询/吊销设备会话 |
| **扫库/忽略** | `POST /api/finlist/scan`（支持 `library_id` + `path`） | 手动触发全库/单库/单子目录扫库 |
| | `POST /api/finlist/scan/cancel` | 取消运行中的手动扫描 |
| | `GET /api/finlist/scan/errors` | 列出扫库失败文件 |
| | `GET/POST/DELETE /api/finlist/ignored` | 列出/新增/移除忽略路径 |
| **远程媒体库** | `GET/POST /api/finlist/libraries`、`PATCH/DELETE /api/finlist/libraries/{id}` | 面板管理远程媒体库与 VFS 路径（仅 `'panel'` 库允许删除） |
| **挂载/Web 授权/VFS** | `POST /api/finlist/mounts/{name}/cache/clear` | 清空挂载缓存 |
| | `POST /api/finlist/mounts/{name}/auth/start` & `GET /api/finlist/mounts/{name}/auth/poll?sessionId=...` | 发起与轮询 Web 端 `189pc` 二维码 / `onedrive` 设备码 / `gdrive` 链接授权 |
| | `GET /api/finlist/vfs/list?path=...` | 只读浏览 VFS 目录树（含入库/忽略状态） |
| | `POST /api/finlist/vfs/probe` | 单文件即时稀疏探测诊断 |
| **本地媒体整理** | `GET /api/finlist/media` | 管理表格分页查询与问题筛选 |
| | `GET/PATCH /api/finlist/items/{id}` | 获取整理详情 / 编辑元数据与字段锁 |
| | `POST /api/finlist/items/{id}/reprobe` | 单条目重跑 `ffprobe` 与边车同步 |
| | `POST /api/finlist/items/{id}/images` | 上传本地自定义 `Primary`/`Backdrop` 封面并锁定 |
| | `PATCH /api/finlist/subtitles/{id}` | 修改外挂字幕语言/标题/默认/强制标记 |

---

## 6. 后续规划（Phase 2 & Phase 3）
- **Panel Phase 2（TMDB 刮削增强）**：TMDB Identify 搜索匹配、TMDB 候选海报/背景图网格切换、批量重刮削（待准备 TMDB 测试素材后实施）。
- **Panel Phase 3（云盘侧重命名与移动）**：在 `internal/vfs` 引入可选 `WritableDriver`（`Rename`、`Move`、`Mkdir`，按挂载显式 `allow_write: true` 解锁，默认只读），在面板 VFS 浏览器与整理台支持网盘侧规范命名、归档移动与冲突预览，操作后自动同步更新 SQLite `vfs_path` 保持播放记录不丢失。
