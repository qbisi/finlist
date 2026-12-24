/**
 * Typed REST client for Finlist Control Panel (/api/finlist/*) endpoints.
 */
import { isAxiosError } from '@jellyfin-vue/shared/validation';
import RemotePluginAxiosInstance from '#/plugins/remote/axios.ts';
import { remote } from '#/plugins/remote/index.ts';

type AdminRequestConfig = Omit<
  Parameters<typeof RemotePluginAxiosInstance.instance.request>[0],
  'url'
>;

export interface ScanStatus {
  running: boolean;
  current_library: string;
  current_path: string;
  started_at: string;
  finished_at: string;
  scanned_files: number;
  added: number;
  updated: number;
  skipped: number;
  deleted: number;
  errors: string[];
}

export interface FinlistStatsResponse {
  movies: number;
  series: number;
  seasons: number;
  episodes: number;
  missing_images: number;
  incomplete_items: number;
  locked_items: number;
  scan_errors: number;
  ignored_paths: number;
  db_size_bytes: number;
  image_cache_bytes: number;
  scan: ScanStatus;
}

export interface PruneImagesResponse {
  removed_files: number;
  freed_bytes: number;
}

export interface StartScanRequest {
  library_id: string;
  path: string;
}

export interface StartScanResponse {
  status: string;
}

export interface CancelScanResponse {
  canceled: boolean;
}

export interface ScanErrorRecord {
  vfs_path: string;
  library_id: string;
  stage: string;
  message: string;
  last_seen: string;
}

export interface IgnoredPathRecord {
  vfs_path: string;
  library_id: string;
  reason: string;
  created_at: string;
}

export interface AddIgnoredPathRequest {
  vfs_path: string;
  library_id: string;
  reason: string;
}

export type LibraryCollectionType = 'movies' | 'tvshows';
export type LibrarySource = 'config' | 'panel';

export interface AdminLibrary {
  id: string;
  name: string;
  collection_type: LibraryCollectionType;
  vfs_paths: string[];
  source: LibrarySource;
  scan_concurrency: number;
  created_at: string;
}

export interface CreateLibraryRequest {
  name: string;
  collection_type: LibraryCollectionType;
  vfs_paths: string[];
  scan_concurrency: number;
}

export interface UpdateLibraryRequest {
  name: string;
  vfs_paths: string[];
  scan_concurrency: number;
}

export interface AdminMount {
  Name: string;
  MountPath: string;
  Type: string;
  Authorized: boolean;
  NeedsAuth: boolean;
  ClientID: string;
  Region: string;
  IsSharePoint: boolean;
  CloudType: string;
}

export interface MountAuthSession {
  session_id: string;
  mount_name: string;
  provider: string;
  status: string;
  qr_data_url: string;
  qr_image_url: string;
  verification_uri: string;
  user_code: string;
  auth_url: string;
  redirect_uri: string;
  message: string;
  error: string;
  expires_at: string;
}

export interface SubmitMountTokenRequest {
  RefreshToken?: string;
  AccessToken?: string;
  Code?: string;
  RedirectURI?: string;
}

export interface VfsEntry {
  name: string;
  path: string;
  is_dir: boolean;
  size: number;
  mod_time: string;
  is_video: boolean;
  indexed: boolean;
  item_id: string;
  ignored: boolean;
}

export interface VfsListResponse {
  path: string;
  entries: VfsEntry[];
}

export interface MediaStreamRecord {
  Type?: string;
  type?: string;
  Index?: number;
  index?: number;
  Codec?: string;
  codec?: string;
  Profile?: string;
  profile?: string;
  Language?: string;
  language?: string;
  Title?: string;
  title?: string;
  DisplayTitle?: string;
  display_title?: string;
  Width?: number;
  width?: number;
  Height?: number;
  height?: number;
  BitRate?: number;
  bitrate?: number;
  Channels?: number;
  channels?: number;
  IsDefault?: boolean;
  is_default?: boolean;
  IsForced?: boolean;
  is_forced?: boolean;
}

export interface ChapterRecord {
  StartPositionTicks?: number;
  start_position_ticks?: number;
  Name?: string;
  name?: string;
}

export interface VfsProbeResult {
  path: string;
  container: string;
  runtime_ticks: number;
  bitrate: number;
  range_requests: number;
  bytes_read: number;
  duration_ms: number;
  must_proxy: boolean;
  streams: MediaStreamRecord[];
  chapters: ChapterRecord[];
}

export type MediaFilterType = 'all' | 'missing_images' | 'incomplete' | 'locked';

export interface MediaQueryParams {
  libraryId?: string;
  type?: string;
  filter?: MediaFilterType;
  q?: string;
  offset?: number;
  limit?: number;
}

export interface AdminMediaItem {
  id: string;
  library_id: string;
  type: string;
  name: string;
  original_title: string;
  sort_name: string;
  year: number;
  premiere_date: string;
  overview: string;
  official_rating: string;
  community_rating: number;
  season_number: number;
  episode_number: number;
  locked_fields: string[];
  metadata_source: string;
  has_primary: boolean;
  has_backdrop: boolean;
  primary_tag: string;
  vfs_path: string;
  container: string;
  size: number;
  runtime_ticks: number;
  subtitle_count: number;
}

export interface AdminMediaListResponse {
  total: number;
  items: AdminMediaItem[];
}

export interface AdminItemMediaFile {
  vfs_path: string;
  size: number;
  container: string;
  bitrate: number;
  streams: MediaStreamRecord[];
  chapters: ChapterRecord[];
}

export interface AdminSubtitleRecord {
  id: string;
  item_id: string;
  stream_index: number;
  vfs_path: string;
  format: string;
  language: string;
  title: string;
  is_default: boolean;
  is_forced: boolean;
}

export interface AdminImageRecord {
  id: string;
  image_type: string;
  tag: string;
  source_type: string;
  source_ref: string;
  local_path: string;
  width: number;
  height: number;
  is_locked: boolean;
}

export interface AdminItemDetail {
  item: AdminMediaItem;
  media_file?: AdminItemMediaFile;
  subtitles: AdminSubtitleRecord[];
  images: AdminImageRecord[];
  genres: string[];
}

export interface UpdateItemRequest {
  name?: string;
  original_title?: string;
  sort_name?: string;
  year?: number;
  premiere_date?: string;
  overview?: string;
  official_rating?: string;
  community_rating?: number;
  season_number?: number;
  episode_number?: number;
  genres?: string[];
  locked_fields?: string[];
  unlock_all?: boolean;
}

export interface UpdateSubtitleRequest {
  language?: string;
  title?: string;
  is_default?: boolean;
  is_forced?: boolean;
}

export interface DiagnosticLogEntry {
  time: string;
  status: number;
  method: string;
  path: string;
  query: string;
  client: string;
  device: string;
  remote_addr: string;
}

export interface AdminSession {
  token_prefix: string;
  user_id: string;
  device_id: string;
  device_name: string;
  client_name: string;
  client_version: string;
  last_activity: string;
  created_at: string;
}

/**
 * Resolves the active Jellyfin/Finlist server base URL without a trailing slash.
 */
function getBaseUrl(): string {
  const base = remote.sdk.api?.basePath ?? remote.auth.currentServer.value?.PublicAddress ?? '';

  return base.replace(/\/$/, '');
}

/**
 * Builds auth headers required by /api/finlist/* admin endpoints.
 */
function getAuthHeaders(): Record<string, string> {
  const token = remote.auth.currentUserToken.value;

  return token ? { 'X-Emby-Token': token } : {};
}

/**
 * Executes an authenticated request against /api/finlist/*.
 */
async function adminRequest<T>(
  path: string,
  config: AdminRequestConfig = {}
): Promise<T> {
  const response = await RemotePluginAxiosInstance.instance.request<T>({
    ...config,
    url: `${getBaseUrl()}${path}`,
    headers: {
      ...getAuthHeaders(),
      ...(config.headers as Record<string, string> | undefined)
    }
  });

  return response.data;
}

/**
 * Extracts an error message string from an HTTP response payload body.
 */
function extractResponseBodyMessage(data: unknown): string {
  if (typeof data === 'string') {
    return data.trim();
  }

  if (data && typeof data === 'object') {
    const body = data as { error?: unknown; message?: unknown };

    if (typeof body.error === 'string' && body.error.trim()) {
      return body.error.trim();
    }

    if (typeof body.message === 'string' && body.message.trim()) {
      return body.message.trim();
    }
  }

  return '';
}

/**
 * Extracts a human-readable error message from an unknown thrown value.
 */
export function extractErrorMessage(error: unknown, fallback = 'Request failed'): string {
  if (isAxiosError(error)) {
    const bodyMessage = extractResponseBodyMessage(error.response?.data);

    return bodyMessage || error.message || fallback;
  }

  if (error instanceof Error && error.message) {
    return error.message;
  }

  return fallback;
}

/**
 * Safely trims an unknown input value, returning an empty string for nullish values.
 */
export function safeTrim(value: unknown): string {
  return typeof value === 'string' ? value.trim() : '';
}

/**
 * Formats a byte count into a compact human-readable unit string.
 */
export function formatBytes(bytes: number | undefined | null): string {
  if (!bytes || bytes <= 0) {
    return '0 B';
  }

  const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB'];
  let value = bytes;
  let idx = 0;

  while (value >= 1024 && idx < units.length - 1) {
    value /= 1024;
    idx += 1;
  }

  return `${value >= 100 || idx === 0 ? value.toFixed(0) : value.toFixed(1)} ${units[idx]}`;
}

/**
 * Formats Jellyfin 100ns runtime ticks as HH:MM:SS or MM:SS.
 */
export function formatRuntimeTicks(ticks: number | undefined | null): string {
  if (!ticks || ticks <= 0) {
    return '—';
  }

  const totalSeconds = Math.floor(ticks / 10_000_000);
  const hours = Math.floor(totalSeconds / 3600);
  const minutes = Math.floor((totalSeconds % 3600) / 60);
  const seconds = totalSeconds % 60;
  const pad = (n: number): string => String(n).padStart(2, '0');

  return hours > 0
    ? `${hours}:${pad(minutes)}:${pad(seconds)}`
    : `${minutes}:${pad(seconds)}`;
}

/**
 * Formats an ISO timestamp into a local date/time string.
 */
export function formatTimestamp(value: string | undefined | null): string {
  if (!value) {
    return '—';
  }

  const parsed = new Date(value);

  if (Number.isNaN(parsed.getTime()) || parsed.getUTCFullYear() <= 1) {
    return '—';
  }

  return parsed.toLocaleString();
}

/**
 * Builds an authenticated item artwork preview URL with optional cache busting.
 */
export function getItemImageUrl(
  itemId: string,
  imageType: 'Primary' | 'Backdrop',
  tag?: string,
  cacheBust?: number
): string {
  const params = new URLSearchParams({ maxWidth: imageType === 'Backdrop' ? '640' : '240' });
  const token = remote.auth.currentUserToken.value;

  if (tag) {
    params.set('tag', tag);
  }

  if (token) {
    params.set('api_key', token);
  }

  if (cacheBust) {
    params.set('_t', String(cacheBust));
  }

  return `${getBaseUrl()}/Items/${encodeURIComponent(itemId)}/Images/${imageType}?${params.toString()}`;
}

/**
 * Reads a string field from a possibly snake_case or PascalCase JSON object.
 */
function pickStr(obj: Record<string, unknown>, snake: string, pascal: string): string {
  const val = obj[snake] ?? obj[pascal];

  return typeof val === 'string' ? val : '';
}

/**
 * Reads a number field from a possibly snake_case or PascalCase JSON object.
 */
function pickNum(obj: Record<string, unknown>, snake: string, pascal: string): number {
  const val = obj[snake] ?? obj[pascal];

  return typeof val === 'number' ? val : 0;
}

/**
 * Reads a boolean field from a possibly snake_case or PascalCase JSON object.
 */
function pickBool(obj: Record<string, unknown>, snake: string, pascal: string): boolean {
  const val = obj[snake] ?? obj[pascal];

  return Boolean(val);
}

/**
 * Normalizes a locked_fields value whether returned as string[] or comma-separated string.
 */
function normalizeLockedFields(raw: unknown): string[] {
  if (Array.isArray(raw)) {
    return raw.filter((v): v is string => typeof v === 'string' && v.trim().length > 0);
  }

  if (typeof raw === 'string' && raw.trim()) {
    return raw.split(',').map(v => v.trim()).filter(Boolean);
  }

  return [];
}

/**
 * Normalizes an item detail response into consistent snake_case fields.
 */
function normalizeItemDetail(raw: Record<string, unknown>): AdminItemDetail {
  const rawItem = (raw.item ?? {}) as Record<string, unknown>;
  const rawMedia = raw.media_file && typeof raw.media_file === 'object'
    ? (raw.media_file as Record<string, unknown>)
    : undefined;
  const rawSubs = Array.isArray(raw.subtitles) ? (raw.subtitles as Record<string, unknown>[]) : [];
  const rawImages = Array.isArray(raw.images) ? (raw.images as Record<string, unknown>[]) : [];
  const rawGenres = Array.isArray(raw.genres)
    ? raw.genres.map(g => (typeof g === 'string' ? g : pickStr(g as Record<string, unknown>, 'name', 'Name'))).filter(Boolean)
    : [];

  const images: AdminImageRecord[] = rawImages.map(img => ({
    id: pickStr(img, 'id', 'ID'),
    image_type: pickStr(img, 'image_type', 'ImageType'),
    tag: pickStr(img, 'tag', 'Tag'),
    source_type: pickStr(img, 'source_type', 'SourceType'),
    source_ref: pickStr(img, 'source_ref', 'SourceRef'),
    local_path: pickStr(img, 'local_path', 'LocalPath'),
    width: pickNum(img, 'width', 'Width'),
    height: pickNum(img, 'height', 'Height'),
    is_locked: pickBool(img, 'is_locked', 'IsLocked')
  }));

  const primaryImg = images.find(img => img.image_type === 'Primary');
  const backdropImg = images.find(img => img.image_type === 'Backdrop');

  const subtitles: AdminSubtitleRecord[] = rawSubs.map(sub => ({
    id: pickStr(sub, 'id', 'ID'),
    item_id: pickStr(sub, 'item_id', 'ItemID'),
    stream_index: pickNum(sub, 'stream_index', 'StreamIndex'),
    vfs_path: pickStr(sub, 'vfs_path', 'VFSPath'),
    format: pickStr(sub, 'format', 'Format'),
    language: pickStr(sub, 'language', 'Language'),
    title: pickStr(sub, 'title', 'Title'),
    is_default: pickBool(sub, 'is_default', 'IsDefault'),
    is_forced: pickBool(sub, 'is_forced', 'IsForced')
  }));

  const mediaFile: AdminItemMediaFile | undefined = rawMedia
    ? {
        vfs_path: pickStr(rawMedia, 'vfs_path', 'VFSPath'),
        size: pickNum(rawMedia, 'size', 'Size'),
        container: pickStr(rawMedia, 'container', 'Container'),
        bitrate: pickNum(rawMedia, 'bitrate', 'Bitrate'),
        streams: (rawMedia.streams ?? rawMedia.Streams ?? []) as MediaStreamRecord[],
        chapters: (rawMedia.chapters ?? rawMedia.Chapters ?? []) as ChapterRecord[]
      }
    : undefined;

  const item: AdminMediaItem = {
    id: pickStr(rawItem, 'id', 'ID'),
    library_id: pickStr(rawItem, 'library_id', 'LibraryID'),
    type: pickStr(rawItem, 'type', 'Type'),
    name: pickStr(rawItem, 'name', 'Name'),
    original_title: pickStr(rawItem, 'original_title', 'OriginalTitle'),
    sort_name: pickStr(rawItem, 'sort_name', 'SortName'),
    year: pickNum(rawItem, 'year', 'Year'),
    premiere_date: pickStr(rawItem, 'premiere_date', 'PremiereDate'),
    overview: pickStr(rawItem, 'overview', 'Overview'),
    official_rating: pickStr(rawItem, 'official_rating', 'OfficialRating'),
    community_rating: pickNum(rawItem, 'community_rating', 'CommunityRating'),
    season_number: pickNum(rawItem, 'season_number', 'SeasonNumber'),
    episode_number: pickNum(rawItem, 'episode_number', 'EpisodeNumber'),
    locked_fields: normalizeLockedFields(rawItem.locked_fields ?? rawItem.LockedFields),
    metadata_source: pickStr(rawItem, 'metadata_source', 'MetadataSource'),
    has_primary: Boolean(rawItem.has_primary ?? primaryImg),
    has_backdrop: Boolean(rawItem.has_backdrop ?? backdropImg),
    primary_tag: pickStr(rawItem, 'primary_tag', 'PrimaryTag') || (primaryImg?.tag ?? ''),
    vfs_path: pickStr(rawItem, 'vfs_path', 'VFSDir') || (mediaFile?.vfs_path ?? ''),
    container: pickStr(rawItem, 'container', 'Container') || (mediaFile?.container ?? ''),
    size: pickNum(rawItem, 'size', 'Size') || (mediaFile?.size ?? 0),
    runtime_ticks: pickNum(rawItem, 'runtime_ticks', 'RuntimeTicks'),
    subtitle_count: pickNum(rawItem, 'subtitle_count', 'SubtitleCount') || subtitles.length
  };

  return {
    item,
    media_file: mediaFile,
    subtitles,
    images,
    genres: rawGenres
  };
}

export const finlistAdminApi = {
  /**
   * Fetches overall library stats, cache sizes, and current scan status.
   */
  getStats(): Promise<FinlistStatsResponse> {
    return adminRequest<FinlistStatsResponse>('/api/finlist/stats');
  },

  /**
   * Deletes unreferenced orphan files from the local image cache.
   */
  pruneImages(): Promise<PruneImagesResponse> {
    return adminRequest<PruneImagesResponse>('/api/finlist/cache/prune-images', {
      method: 'POST'
    });
  },

  /**
   * Starts a manual scan across all libraries, one library, or a specific VFS subpath.
   */
  startScan(payload: Partial<StartScanRequest> = {}): Promise<StartScanResponse> {
    return adminRequest<StartScanResponse>('/api/finlist/scan', {
      method: 'POST',
      data: {
        library_id: payload.library_id ?? '',
        path: payload.path ?? ''
      }
    });
  },

  /**
   * Requests cancellation of an active manual scan.
   */
  cancelScan(): Promise<CancelScanResponse> {
    return adminRequest<CancelScanResponse>('/api/finlist/scan/cancel', {
      method: 'POST'
    });
  },

  /**
   * Lists recorded scan error entries.
   */
  async getScanErrors(): Promise<ScanErrorRecord[]> {
    const data = await adminRequest<{ errors?: ScanErrorRecord[] }>('/api/finlist/scan/errors');

    return data.errors ?? [];
  },

  /**
   * Lists all ignored VFS paths.
   */
  async getIgnoredPaths(): Promise<IgnoredPathRecord[]> {
    const data = await adminRequest<{ ignored?: IgnoredPathRecord[] }>('/api/finlist/ignored');

    return data.ignored ?? [];
  },

  /**
   * Adds a VFS path to the ignored list so subsequent scans skip it.
   */
  async addIgnoredPath(payload: AddIgnoredPathRequest): Promise<void> {
    await adminRequest<unknown>('/api/finlist/ignored', {
      method: 'POST',
      data: payload
    });
  },

  /**
   * Removes a VFS path from the ignored list.
   */
  async removeIgnoredPath(path: string): Promise<void> {
    await adminRequest<unknown>('/api/finlist/ignored', {
      method: 'DELETE',
      params: { path }
    });
  },

  /**
   * Lists all config and panel-managed libraries.
   */
  async getLibraries(): Promise<AdminLibrary[]> {
    const data = await adminRequest<{ libraries?: AdminLibrary[] }>('/api/finlist/libraries');

    return data.libraries ?? [];
  },

  /**
   * Creates a new panel-managed remote library.
   */
  createLibrary(payload: CreateLibraryRequest): Promise<AdminLibrary> {
    return adminRequest<AdminLibrary>('/api/finlist/libraries', {
      method: 'POST',
      data: payload
    });
  },

  /**
   * Updates an existing panel-managed library.
   */
  updateLibrary(id: string, payload: UpdateLibraryRequest): Promise<AdminLibrary> {
    return adminRequest<AdminLibrary>(`/api/finlist/libraries/${encodeURIComponent(id)}`, {
      method: 'PATCH',
      data: payload
    });
  },

  /**
   * Deletes a panel-managed library.
   */
  async deleteLibrary(id: string): Promise<void> {
    await adminRequest<unknown>(`/api/finlist/libraries/${encodeURIComponent(id)}`, {
      method: 'DELETE'
    });
  },

  /**
   * Lists all configured mounts and their authorization status.
   */
  async getMounts(): Promise<AdminMount[]> {
    const data = await adminRequest<{ Mounts?: AdminMount[] }>('/api/finlist/mounts');

    return data.Mounts ?? [];
  },

  /**
   * Clears directory and URL caches for a mount.
   */
  clearMountCache(name: string): Promise<{ cleared: boolean }> {
    return adminRequest<{ cleared: boolean }>(
      `/api/finlist/mounts/${encodeURIComponent(name)}/cache/clear`,
      { method: 'POST' }
    );
  },

  /**
   * Starts a Web Mode-1 authorization session for a mount.
   */
  async startMountAuth(name: string, redirectUri?: string): Promise<MountAuthSession> {
    const data = await adminRequest<{ session: MountAuthSession }>(
      `/api/finlist/mounts/${encodeURIComponent(name)}/auth/start`,
      {
        method: 'POST',
        data: redirectUri ? { redirect_uri: redirectUri } : {}
      }
    );

    return data.session;
  },

  /**
   * Polls the state of an active Web Mode-1 mount authorization session.
   */
  async pollMountAuth(name: string, sessionId: string): Promise<MountAuthSession> {
    const data = await adminRequest<{ session: MountAuthSession }>(
      `/api/finlist/mounts/${encodeURIComponent(name)}/auth/poll`,
      {
        params: { sessionId }
      }
    );

    return data.session;
  },

  /**
   * Submits manual OAuth tokens or an authorization callback code for a mount.
   */
  submitMountToken(name: string, payload: SubmitMountTokenRequest): Promise<unknown> {
    return adminRequest<unknown>(
      `/api/finlist/mounts/${encodeURIComponent(name)}/token`,
      {
        method: 'POST',
        data: payload
      }
    );
  },

  /**
   * Lists read-only VFS entries at the specified path.
   */
  listVfs(path: string): Promise<VfsListResponse> {
    return adminRequest<VfsListResponse>('/api/finlist/vfs/list', {
      params: { path: path || '/' }
    });
  },

  /**
   * Runs a sparse mediastub/core + ffprobe diagnostic probe on a single VFS video file.
   */
  probeVfs(path: string): Promise<VfsProbeResult> {
    return adminRequest<VfsProbeResult>('/api/finlist/vfs/probe', {
      method: 'POST',
      data: { path }
    });
  },

  /**
   * Queries media items for curation with pagination and problem filters.
   */
  async getMedia(params: MediaQueryParams): Promise<AdminMediaListResponse> {
    const data = await adminRequest<{ total?: number; items?: AdminMediaItem[] }>('/api/finlist/media', {
      params: {
        libraryId: params.libraryId ?? '',
        type: params.type ?? '',
        filter: params.filter ?? 'all',
        q: params.q ?? '',
        offset: params.offset ?? 0,
        limit: params.limit ?? 50
      }
    });

    return {
      total: data.total ?? 0,
      items: data.items ?? []
    };
  },

  /**
   * Fetches full local curation details for a single media item.
   */
  async getItemDetail(id: string): Promise<AdminItemDetail> {
    const data = await adminRequest<Record<string, unknown>>(
      `/api/finlist/items/${encodeURIComponent(id)}`
    );

    return normalizeItemDetail(data);
  },

  /**
   * Updates editable metadata fields and field locks for a media item.
   */
  updateItem(id: string, payload: UpdateItemRequest): Promise<unknown> {
    return adminRequest<unknown>(`/api/finlist/items/${encodeURIComponent(id)}`, {
      method: 'PATCH',
      data: payload
    });
  },

  /**
   * Re-runs ffprobe and sidecar NFO synchronization for a single media item.
   */
  reprobeItem(id: string): Promise<unknown> {
    return adminRequest<unknown>(`/api/finlist/items/${encodeURIComponent(id)}/reprobe`, {
      method: 'POST'
    });
  },

  /**
   * Uploads and locks a custom local Primary or Backdrop artwork image.
   */
  uploadItemImage(
    id: string,
    type: 'Primary' | 'Backdrop',
    file: File
  ): Promise<unknown> {
    const formData = new FormData();

    formData.append('type', type);
    formData.append('file', file);

    return adminRequest<unknown>(`/api/finlist/items/${encodeURIComponent(id)}/images`, {
      method: 'POST',
      data: formData
    });
  },

  /**
   * Updates metadata attributes on an external subtitle record.
   */
  updateSubtitle(id: string, payload: UpdateSubtitleRequest): Promise<unknown> {
    return adminRequest<unknown>(`/api/finlist/subtitles/${encodeURIComponent(id)}`, {
      method: 'PATCH',
      data: payload
    });
  },

  /**
   * Retrieves sanitized 4xx/5xx HTTP compatibility diagnostic logs.
   */
  async getDiagnosticLogs(
    params: { status?: string; client?: string; limit?: number } = {}
  ): Promise<DiagnosticLogEntry[]> {
    const data = await adminRequest<{ logs?: DiagnosticLogEntry[] }>(
      '/api/finlist/diagnostics/logs',
      {
        params: {
          status: params.status ?? '',
          client: params.client ?? '',
          limit: params.limit ?? 200
        }
      }
    );

    return data.logs ?? [];
  },

  /**
   * Lists active device sessions.
   */
  async getSessions(): Promise<AdminSession[]> {
    const data = await adminRequest<{ sessions?: AdminSession[] }>('/api/finlist/sessions');

    return data.sessions ?? [];
  },

  /**
   * Revokes an active device session by token prefix.
   */
  async revokeSession(prefix: string): Promise<void> {
    await adminRequest<unknown>(`/api/finlist/sessions/${encodeURIComponent(prefix)}`, {
      method: 'DELETE'
    });
  }
};
