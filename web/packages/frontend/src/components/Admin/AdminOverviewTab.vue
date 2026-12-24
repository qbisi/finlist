<template>
  <div class="uno-flex uno-flex-col uno-gap-4">
    <!-- Top Stats Cards -->
    <VRow dense>
      <VCol
        v-for="card in metricCards"
        :key="card.key"
        cols="6"
        sm="4"
        md="3"
        lg="2">
        <VCard
          variant="tonal"
          class="uno-h-full"
          :class="{ 'uno-cursor-pointer': Boolean(card.filter) }"
          @click="card.filter && emit('navigateMedia', card.filter)">
          <VCardText class="d-flex align-center justify-space-between ga-2 pa-3">
            <div class="flex-1-1 uno-min-w-0">
              <div class="text-caption text-medium-emphasis uno-leading-tight">
                {{ card.label }}
              </div>
              <div class="text-h5 font-weight-bold">
                {{ card.value }}
              </div>
            </div>
            <VAvatar
              size="40"
              :color="card.color"
              variant="tonal"
              class="flex-shrink-0">
              <JIcon :class="card.icon" />
            </VAvatar>
          </VCardText>
        </VCard>
      </VCol>
    </VRow>

    <!-- Storage & Cache Card -->
    <VCard variant="outlined">
      <VCardText class="uno-flex uno-flex-wrap uno-items-center uno-justify-between uno-gap-4">
        <div class="uno-flex uno-flex-wrap uno-gap-6">
          <div>
            <div class="text-caption text-medium-emphasis">
              {{ t('finlistAdminDbSize') }}
            </div>
            <div class="text-subtitle-1 font-weight-medium">
              {{ formatBytes(stats?.db_size_bytes) }}
            </div>
          </div>
          <div>
            <div class="text-caption text-medium-emphasis">
              {{ t('finlistAdminImageCacheSize') }}
            </div>
            <div class="text-subtitle-1 font-weight-medium">
              {{ formatBytes(stats?.image_cache_bytes) }}
            </div>
          </div>
          <div>
            <div class="text-caption text-medium-emphasis">
              {{ t('finlistAdminScanErrors') }}
            </div>
            <div class="text-subtitle-1 font-weight-medium">
              {{ stats?.scan_errors ?? 0 }}
            </div>
          </div>
          <div>
            <div class="text-caption text-medium-emphasis">
              {{ t('finlistAdminIgnoredPaths') }}
            </div>
            <div class="text-subtitle-1 font-weight-medium">
              {{ stats?.ignored_paths ?? 0 }}
            </div>
          </div>
        </div>
        <div class="uno-flex uno-flex-wrap uno-gap-2">
          <VBtn
            color="warning"
            variant="tonal"
            :loading="pruning"
            @click="handlePruneImages">
            <template #prepend>
              <JIcon class="i-mdi:broom" />
            </template>
            {{ t('finlistAdminPruneImages') }}
          </VBtn>
          <VBtn
            variant="tonal"
            :loading="loading"
            @click="refreshAll">
            <template #prepend>
              <JIcon class="i-mdi:refresh" />
            </template>
            {{ t('finlistAdminRefresh') }}
          </VBtn>
        </div>
      </VCardText>
    </VCard>

    <!-- Manual Scan Controls + Live Scan Progress -->
    <VCard variant="outlined">
      <VCardTitle class="uno-flex uno-flex-wrap uno-items-center uno-justify-between uno-gap-2">
        <div class="uno-flex uno-items-center uno-gap-2">
          <JIcon class="i-mdi:radar" />
          <span>{{ t('finlistAdminManualScan') }}</span>
        </div>
        <VChip
          size="small"
          :color="scan.running ? 'primary' : 'default'"
          variant="tonal">
          {{ scan.running ? t('finlistAdminScanRunning') : t('finlistAdminScanIdle') }}
        </VChip>
      </VCardTitle>
      <VCardSubtitle>
        {{ t('finlistAdminManualScanHint') }}
      </VCardSubtitle>
      <VCardText class="uno-flex uno-flex-col uno-gap-4">
        <VRow
          dense
          align="center">
          <VCol
            cols="12"
            md="auto">
            <VBtn
              color="primary"
              variant="elevated"
              :disabled="scan.running"
              :loading="startingScan"
              @click="triggerScan('', '')">
              <template #prepend>
                <JIcon class="i-mdi:play" />
              </template>
              {{ t('finlistAdminScanAll') }}
            </VBtn>
          </VCol>
          <VCol
            cols="12"
            sm="6"
            md="4">
            <VSelect
              v-model="selectedLibraryId"
              :items="librarySelectItems"
              :label="t('finlistAdminLibraries')"
              density="compact"
              hide-details
              clearable />
          </VCol>
          <VCol
            cols="12"
            sm="6"
            md="auto">
            <VBtn
              color="secondary"
              variant="tonal"
              :disabled="scan.running || !selectedLibraryId"
              :loading="startingScan"
              @click="triggerScan(selectedLibraryId ?? '', '')">
              {{ t('finlistAdminScanLibrary') }}
            </VBtn>
          </VCol>
          <VCol
            cols="12"
            sm="8"
            md="4">
            <VTextField
              v-model="customScanPath"
              :label="t('finlistAdminScanPath')"
              :placeholder="t('finlistAdminCustomPathPlaceholder')"
              density="compact"
              hide-details
              clearable
              @click:clear="customScanPath = ''" />
          </VCol>
          <VCol
            cols="12"
            sm="4"
            md="auto">
            <VBtn
              color="info"
              variant="tonal"
              :disabled="scan.running || !safeTrim(customScanPath)"
              :loading="startingScan"
              @click="triggerScan(selectedLibraryId ?? '', safeTrim(customScanPath))">
              {{ t('finlistAdminScanPath') }}
            </VBtn>
          </VCol>
        </VRow>

        <!-- Live Progress Box -->
        <VSheet
          rounded
          border
          class="uno-pa-4">
          <div class="uno-mb-2 uno-flex uno-flex-wrap uno-items-center uno-justify-between uno-gap-2">
            <div class="text-subtitle-2 uno-flex uno-items-center uno-gap-2">
              <JIcon class="i-mdi:progress-clock" />
              <span>{{ t('finlistAdminScanProgress') }}</span>
            </div>
            <VBtn
              v-if="scan.running"
              color="error"
              variant="tonal"
              size="small"
              :loading="cancelingScan"
              @click="handleCancelScan">
              <template #prepend>
                <JIcon class="i-mdi:stop-circle-outline" />
              </template>
              {{ t('finlistAdminCancelScan') }}
            </VBtn>
          </div>

          <VProgressLinear
            v-if="scan.running"
            indeterminate
            color="primary"
            rounded
            height="6"
            class="uno-mb-3" />

          <div class="uno-mb-3 uno-flex uno-flex-wrap uno-gap-2">
            <VChip
              size="small"
              variant="tonal">
              {{ t('finlistAdminScannedFiles') }}: {{ scan.scanned_files }}
            </VChip>
            <VChip
              size="small"
              color="success"
              variant="tonal">
              {{ t('finlistAdminAdded') }}: {{ scan.added }}
            </VChip>
            <VChip
              size="small"
              color="info"
              variant="tonal">
              {{ t('finlistAdminUpdated') }}: {{ scan.updated }}
            </VChip>
            <VChip
              size="small"
              variant="tonal">
              {{ t('finlistAdminSkipped') }}: {{ scan.skipped }}
            </VChip>
            <VChip
              size="small"
              color="warning"
              variant="tonal">
              {{ t('finlistAdminDeleted') }}: {{ scan.deleted }}
            </VChip>
            <VChip
              size="small"
              :color="scan.errors.length > 0 ? 'error' : 'default'"
              variant="tonal">
              {{ t('finlistAdminErrors') }}: {{ scan.errors.length }}
            </VChip>
          </div>

          <div class="text-caption text-medium-emphasis uno-flex uno-flex-col uno-gap-1">
            <div v-if="scan.current_library">
              <strong>{{ t('finlistAdminCurrentLibrary') }}:</strong> {{ scan.current_library }}
            </div>
            <div
              v-if="scan.current_path"
              class="uno-truncate uno-font-mono"
              :title="scan.current_path">
              <strong>{{ t('finlistAdminCurrentPath') }}:</strong> {{ scan.current_path }}
            </div>
            <div class="uno-flex uno-flex-wrap uno-gap-4">
              <span v-if="scan.started_at">
                <strong>{{ t('finlistAdminStartedAt') }}:</strong> {{ formatTimestamp(scan.started_at) }}
              </span>
              <span v-if="scan.finished_at && !scan.running">
                <strong>{{ t('finlistAdminFinishedAt') }}:</strong> {{ formatTimestamp(scan.finished_at) }}
              </span>
            </div>
          </div>

          <VAlert
            v-if="scan.errors.length > 0"
            type="error"
            variant="tonal"
            density="compact"
            class="uno-mt-3">
            <div
              v-for="(err, idx) in scan.errors.slice(0, 5)"
              :key="idx"
              class="text-caption uno-font-mono">
              {{ err }}
            </div>
          </VAlert>
        </VSheet>
      </VCardText>
    </VCard>

    <!-- Scan Errors Table -->
    <VCard variant="outlined">
      <VCardTitle class="uno-flex uno-items-center uno-justify-between">
        <div class="uno-flex uno-items-center uno-gap-2">
          <JIcon class="i-mdi:alert-circle-outline" />
          <span>{{ t('finlistAdminScanErrors') }}</span>
          <VChip
            size="x-small"
            :color="scanErrors.length ? 'error' : 'default'"
            variant="tonal">
            {{ scanErrors.length }}
          </VChip>
        </div>
        <VBtn
          size="small"
          variant="tonal"
          @click="ignoredDrawer = !ignoredDrawer">
          <template #prepend>
            <JIcon class="i-mdi:eye-off-outline" />
          </template>
          {{ t('finlistAdminIgnoredPaths') }} ({{ ignoredPaths.length }})
        </VBtn>
      </VCardTitle>
      <VCardText>
        <VTable
          v-if="scanErrors.length > 0"
          density="comfortable">
          <thead>
            <tr>
              <th>{{ t('finlistAdminPath') }}</th>
              <th>{{ t('finlistAdminLibraries') }}</th>
              <th>{{ t('finlistAdminStage') }}</th>
              <th>{{ t('finlistAdminMessage') }}</th>
              <th>{{ t('finlistAdminLastSeen') }}</th>
              <th class="text-right">
                {{ t('finlistAdminActions') }}
              </th>
            </tr>
          </thead>
          <tbody>
            <tr
              v-for="err in scanErrors"
              :key="err.vfs_path">
              <td
                class="text-caption uno-font-mono"
                :title="err.vfs_path">
                {{ err.vfs_path }}
              </td>
              <td>{{ resolveLibraryName(err.library_id) }}</td>
              <td>
                <VChip
                  size="x-small"
                  color="error"
                  variant="tonal">
                  {{ err.stage }}
                </VChip>
              </td>
              <td class="text-caption">
                {{ err.message }}
              </td>
              <td class="text-caption uno-whitespace-nowrap">
                {{ formatTimestamp(err.last_seen) }}
              </td>
              <td class="text-right uno-whitespace-nowrap">
                <VBtn
                  size="x-small"
                  color="primary"
                  variant="tonal"
                  class="uno-mr-1"
                  :disabled="scan.running"
                  @click="triggerScan(err.library_id, err.vfs_path)">
                  {{ t('finlistAdminRetry') }}
                </VBtn>
                <VBtn
                  size="x-small"
                  color="warning"
                  variant="tonal"
                  @click="handleIgnoreError(err)">
                  {{ t('finlistAdminIgnore') }}
                </VBtn>
              </td>
            </tr>
          </tbody>
        </VTable>
        <div
          v-else
          class="text-body-2 text-medium-emphasis text-center uno-py-4">
          {{ t('finlistAdminNoErrors') }}
        </div>
      </VCardText>
    </VCard>

    <!-- Ignored Paths Panel (Toggleable Drawer/Card) -->
    <VExpandTransition>
      <VCard
        v-if="ignoredDrawer || ignoredPaths.length > 0"
        variant="outlined">
        <VCardTitle class="uno-flex uno-items-center uno-justify-between">
          <div class="uno-flex uno-items-center uno-gap-2">
            <JIcon class="i-mdi:eye-off-outline" />
            <span>{{ t('finlistAdminIgnoredPaths') }}</span>
            <VChip
              size="x-small"
              variant="tonal">
              {{ ignoredPaths.length }}
            </VChip>
          </div>
        </VCardTitle>
        <VCardText>
          <VTable
            v-if="ignoredPaths.length > 0"
            density="comfortable">
            <thead>
              <tr>
                <th>{{ t('finlistAdminPath') }}</th>
                <th>{{ t('finlistAdminLibraries') }}</th>
                <th>{{ t('finlistAdminReason') }}</th>
                <th>{{ t('finlistAdminCreatedAt') }}</th>
                <th class="text-right">
                  {{ t('finlistAdminActions') }}
                </th>
              </tr>
            </thead>
            <tbody>
              <tr
                v-for="entry in ignoredPaths"
                :key="entry.vfs_path">
                <td class="text-caption uno-font-mono">
                  {{ entry.vfs_path }}
                </td>
                <td>{{ resolveLibraryName(entry.library_id) }}</td>
                <td class="text-caption">
                  {{ entry.reason || '—' }}
                </td>
                <td class="text-caption uno-whitespace-nowrap">
                  {{ formatTimestamp(entry.created_at) }}
                </td>
                <td class="text-right">
                  <VBtn
                    size="x-small"
                    color="success"
                    variant="tonal"
                    @click="handleRestoreIgnored(entry.vfs_path)">
                    {{ t('finlistAdminRestore') }}
                  </VBtn>
                </td>
              </tr>
            </tbody>
          </VTable>
          <div
            v-else
            class="text-body-2 text-medium-emphasis text-center uno-py-4">
            {{ t('finlistAdminNoIgnored') }}
          </div>
        </VCardText>
      </VCard>
    </VExpandTransition>
  </div>
</template>

<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref, watch } from 'vue';
import { useTranslation } from 'i18next-vue';
import {
  extractErrorMessage,
  finlistAdminApi,
  formatBytes,
  formatTimestamp,
  safeTrim,
  type AdminLibrary,
  type FinlistStatsResponse,
  type IgnoredPathRecord,
  type MediaFilterType,
  type ScanErrorRecord,
  type ScanStatus
} from '#/api/finlist-admin.ts';
import { useSnackbar } from '#/composables/use-snackbar.ts';
import { remote } from '#/plugins/remote/index.ts';

const { libraries } = defineProps<{
  libraries: AdminLibrary[];
}>();

const emit = defineEmits<{
  navigateMedia: [filter: MediaFilterType];
  scanStatusChange: [status: ScanStatus];
}>();

const { t } = useTranslation();

const EMPTY_SCAN: ScanStatus = {
  running: false,
  current_library: '',
  current_path: '',
  started_at: '',
  finished_at: '',
  scanned_files: 0,
  added: 0,
  updated: 0,
  skipped: 0,
  deleted: 0,
  errors: []
};

const loading = ref(false);
const pruning = ref(false);
const startingScan = ref(false);
const cancelingScan = ref(false);
const ignoredDrawer = ref(false);

const stats = ref<FinlistStatsResponse>();
const scan = ref<ScanStatus>({ ...EMPTY_SCAN });
const scanErrors = ref<ScanErrorRecord[]>([]);
const ignoredPaths = ref<IgnoredPathRecord[]>([]);
const selectedLibraryId = ref<string>();
const customScanPath = ref('');
const pollTimer = ref<ReturnType<typeof setInterval>>();

const librarySelectItems = computed(() =>
  libraries.map(lib => ({
    title: lib.name,
    value: lib.id
  }))
);

const metricCards = computed(() => [
  {
    key: 'movies',
    label: t('movies'),
    value: stats.value?.movies ?? 0,
    icon: 'i-mdi:movie-open-outline',
    color: 'primary',
    filter: undefined
  },
  {
    key: 'series',
    label: t('shows'),
    value: stats.value?.series ?? 0,
    icon: 'i-mdi:television-classic',
    color: 'info',
    filter: undefined
  },
  {
    key: 'episodes',
    label: t('finlistAdminEpisodes'),
    value: stats.value?.episodes ?? 0,
    icon: 'i-mdi:playlist-play',
    color: 'secondary',
    filter: undefined
  },
  {
    key: 'missing_images',
    label: t('finlistAdminMissingImages'),
    value: stats.value?.missing_images ?? 0,
    icon: 'i-mdi:image-off-outline',
    color: 'warning',
    filter: 'missing_images' as MediaFilterType
  },
  {
    key: 'incomplete',
    label: t('finlistAdminIncompleteItems'),
    value: stats.value?.incomplete_items ?? 0,
    icon: 'i-mdi:text-box-remove-outline',
    color: 'warning',
    filter: 'incomplete' as MediaFilterType
  },
  {
    key: 'locked',
    label: t('finlistAdminLockedItems'),
    value: stats.value?.locked_items ?? 0,
    icon: 'i-mdi:lock-outline',
    color: 'success',
    filter: 'locked' as MediaFilterType
  }
]);

/**
 * Resolves a library identifier to its display name when available.
 */
function resolveLibraryName(libraryId: string): string {
  if (!libraryId) {
    return '—';
  }

  return libraries.find(lib => lib.id === libraryId)?.name ?? libraryId;
}

/**
 * Normalizes a partial scan payload into a full ScanStatus record.
 */
function applyScanStatus(incoming: Partial<ScanStatus> | undefined): void {
  if (!incoming) {
    return;
  }

  const wasRunning = scan.value.running;
  const next: ScanStatus = {
    running: Boolean(incoming.running),
    current_library: incoming.current_library ?? '',
    current_path: incoming.current_path ?? '',
    started_at: incoming.started_at ?? '',
    finished_at: incoming.finished_at ?? '',
    scanned_files: incoming.scanned_files ?? 0,
    added: incoming.added ?? 0,
    updated: incoming.updated ?? 0,
    skipped: incoming.skipped ?? 0,
    deleted: incoming.deleted ?? 0,
    errors: Array.isArray(incoming.errors) ? incoming.errors : []
  };

  scan.value = next;
  emit('scanStatusChange', next);

  if (next.running) {
    ensurePolling();
  } else {
    stopPolling();

    if (wasRunning) {
      void refreshAll();
    }
  }
}

/**
 * Starts fallback polling while a scan is active in case WebSocket updates lag.
 */
function ensurePolling(): void {
  if (pollTimer.value) {
    return;
  }

  pollTimer.value = setInterval(() => {
    void fetchStatsOnly();
  }, 2000);
}

/**
 * Stops the fallback scan progress timer.
 */
function stopPolling(): void {
  if (!pollTimer.value) {
    return;
  }

  clearInterval(pollTimer.value);
  pollTimer.value = undefined;
}

/**
 * Refreshes stats and scan status without reloading auxiliary tables.
 */
async function fetchStatsOnly(): Promise<void> {
  try {
    const data = await finlistAdminApi.getStats();

    stats.value = data;
    applyScanStatus(data.scan);
  } catch {
    // Ignore transient polling failures
  }
}

/**
 * Loads overview statistics, scan errors, and ignored paths.
 */
async function refreshAll(): Promise<void> {
  loading.value = true;

  try {
    const [statsData, errorsData, ignoredData] = await Promise.all([
      finlistAdminApi.getStats(),
      finlistAdminApi.getScanErrors(),
      finlistAdminApi.getIgnoredPaths()
    ]);

    stats.value = statsData;
    scanErrors.value = errorsData;
    ignoredPaths.value = ignoredData;
    applyScanStatus(statsData.scan);
  } catch (error) {
    useSnackbar(extractErrorMessage(error), 'error');
  } finally {
    loading.value = false;
  }
}

/**
 * Prunes unreferenced orphan image cache files and updates metrics.
 */
async function handlePruneImages(): Promise<void> {
  pruning.value = true;

  try {
    const res = await finlistAdminApi.pruneImages();

    useSnackbar(
      t('finlistAdminPruneSuccess', {
        count: res.removed_files,
        bytes: formatBytes(res.freed_bytes)
      }),
      'success'
    );
    await refreshAll();
  } catch (error) {
    useSnackbar(extractErrorMessage(error), 'error');
  } finally {
    pruning.value = false;
  }
}

/**
 * Triggers a manual scan for all libraries, one library, or a specific VFS subpath.
 */
async function triggerScan(libraryId: string, path: string): Promise<void> {
  startingScan.value = true;

  try {
    await finlistAdminApi.startScan({ library_id: libraryId, path });
    useSnackbar(t('finlistAdminScanStarted'), 'info');
    ensurePolling();
    await fetchStatsOnly();
  } catch (error) {
    useSnackbar(extractErrorMessage(error), 'error');
  } finally {
    startingScan.value = false;
  }
}

/**
 * Requests cancellation of the currently running manual scan.
 */
async function handleCancelScan(): Promise<void> {
  cancelingScan.value = true;

  try {
    await finlistAdminApi.cancelScan();
    useSnackbar(t('finlistAdminScanCanceled'), 'warning');
  } catch (error) {
    useSnackbar(extractErrorMessage(error), 'error');
  } finally {
    cancelingScan.value = false;
  }
}

/**
 * Adds a failing scan path to the ignored list and refreshes tables.
 */
async function handleIgnoreError(err: ScanErrorRecord): Promise<void> {
  try {
    await finlistAdminApi.addIgnoredPath({
      vfs_path: err.vfs_path,
      library_id: err.library_id,
      reason: err.message
    });
    useSnackbar(t('finlistAdminIgnoredAdded'), 'success');
    await refreshAll();
  } catch (error) {
    useSnackbar(extractErrorMessage(error), 'error');
  }
}

/**
 * Removes a path from the ignored list so future scans include it again.
 */
async function handleRestoreIgnored(vfsPath: string): Promise<void> {
  try {
    await finlistAdminApi.removeIgnoredPath(vfsPath);
    useSnackbar(t('finlistAdminIgnoredRestored'), 'success');
    await refreshAll();
  } catch (error) {
    useSnackbar(extractErrorMessage(error), 'error');
  }
}

watch(
  () => remote.socket.message.value,
  (message) => {
    if (message?.MessageType === 'FinlistScanProgress' && message.Data && typeof message.Data === 'object') {
      applyScanStatus(message.Data);
    }
  }
);

onMounted(() => {
  void refreshAll();
});

onUnmounted(() => {
  stopPolling();
});

defineExpose({ refreshAll });
</script>
