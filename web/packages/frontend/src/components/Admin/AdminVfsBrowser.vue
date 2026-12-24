<template>
  <div class="uno-flex uno-flex-col uno-gap-3">
    <!-- Navigation Bar & Breadcrumbs -->
    <div class="uno-flex uno-flex-wrap uno-items-center uno-gap-2">
      <VBtn
        size="small"
        variant="tonal"
        :disabled="currentPath === '/'"
        @click="navigateUp">
        <JIcon class="i-mdi:arrow-up" />
      </VBtn>
      <VBtn
        size="small"
        variant="tonal"
        :loading="loading"
        @click="loadDirectory(currentPath)">
        <JIcon class="i-mdi:refresh" />
      </VBtn>

      <div class="uno-flex uno-flex-1 uno-flex-wrap uno-items-center uno-gap-1">
        <VChip
          size="small"
          variant="tonal"
          class="uno-cursor-pointer"
          @click="loadDirectory('/')">
          /
        </VChip>
        <template
          v-for="crumb in breadcrumbs"
          :key="crumb.path">
          <JIcon class="i-mdi:chevron-right text-medium-emphasis" />
          <VChip
            size="small"
            variant="tonal"
            class="uno-cursor-pointer"
            @click="loadDirectory(crumb.path)">
            {{ crumb.label }}
          </VChip>
        </template>
      </div>

      <VBtn
        v-if="selectable && currentPath !== '/'"
        size="small"
        :color="isPathSelected(currentPath) ? 'success' : 'primary'"
        variant="tonal"
        @click="emit('togglePath', currentPath)">
        <template #prepend>
          <JIcon :class="isPathSelected(currentPath) ? 'i-mdi:check' : 'i-mdi:plus'" />
        </template>
        {{ t('finlistAdminSelectPath') }}: {{ currentPath }}
      </VBtn>
    </div>

    <!-- Directory Entries Table -->
    <VProgressLinear
      v-if="loading"
      indeterminate
      color="primary" />

    <VTable
      v-if="sortedEntries.length > 0"
      density="compact">
      <thead>
        <tr>
          <th>{{ t('finlistAdminName') }}</th>
          <th>{{ t('finlistAdminStatus') }}</th>
          <th>{{ t('finlistAdminSize') }}</th>
          <th>{{ t('finlistAdminTime') }}</th>
          <th class="text-right">
            {{ t('finlistAdminActions') }}
          </th>
        </tr>
      </thead>
      <tbody>
        <tr
          v-for="entry in sortedEntries"
          :key="entry.path">
          <td>
            <div class="uno-flex uno-items-center uno-gap-2">
              <JIcon
                :class="
                  entry.is_dir
                    ? 'i-mdi:folder text-amber'
                    : entry.is_video
                      ? 'i-mdi:filmstrip text-primary'
                      : 'i-mdi:file-outline text-medium-emphasis'
                " />
              <button
                v-if="entry.is_dir"
                type="button"
                class="text-body-2 font-weight-medium uno-cursor-pointer uno-text-left"
                @click="loadDirectory(entry.path)">
                {{ entry.name }}
              </button>
              <span
                v-else
                class="text-body-2 uno-font-mono">
                {{ entry.name }}
              </span>
            </div>
          </td>
          <td>
            <div class="uno-flex uno-flex-wrap uno-gap-1">
              <VChip
                v-if="entry.indexed"
                size="x-small"
                color="success"
                variant="tonal">
                {{ t('finlistAdminIndexed') }}
              </VChip>
              <VChip
                v-if="entry.ignored"
                size="x-small"
                color="warning"
                variant="tonal">
                {{ t('finlistAdminIgnored') }}
              </VChip>
            </div>
          </td>
          <td class="text-caption uno-whitespace-nowrap">
            {{ entry.is_dir ? '—' : formatBytes(entry.size) }}
          </td>
          <td class="text-caption uno-whitespace-nowrap">
            {{ formatTimestamp(entry.mod_time) }}
          </td>
          <td class="text-right uno-whitespace-nowrap">
            <VBtn
              v-if="selectable && entry.is_dir"
              size="x-small"
              :color="isPathSelected(entry.path) ? 'success' : 'primary'"
              variant="tonal"
              class="uno-mr-1"
              @click="emit('togglePath', entry.path)">
              <template #prepend>
                <JIcon :class="isPathSelected(entry.path) ? 'i-mdi:check' : 'i-mdi:plus'" />
              </template>
              {{ t('finlistAdminSelectPath') }}
            </VBtn>
            <VBtn
              v-if="!entry.is_dir && entry.is_video"
              size="x-small"
              color="info"
              variant="tonal"
              :loading="probingPath === entry.path"
              @click="handleProbeVideo(entry.path)">
              <template #prepend>
                <JIcon class="i-mdi:stethoscope" />
              </template>
              {{ t('finlistAdminProbeVideo') }}
            </VBtn>
          </td>
        </tr>
      </tbody>
    </VTable>

    <div
      v-else-if="!loading"
      class="text-body-2 text-medium-emphasis text-center uno-py-6">
      {{ t('finlistAdminEmptyDirectory') }}
    </div>

    <!-- Sparse Probe Result Dialog -->
    <VDialog
      v-model="probeDialog"
      max-width="820">
      <VCard v-if="probeResult">
        <VCardTitle class="uno-flex uno-items-center uno-justify-between">
          <div class="uno-flex uno-items-center uno-gap-2">
            <JIcon class="i-mdi:stethoscope" />
            <span>{{ t('finlistAdminProbeResult') }}</span>
          </div>
          <VChip
            size="small"
            :color="probeResult.must_proxy ? 'warning' : 'success'"
            variant="tonal">
            {{ probeResult.must_proxy ? t('finlistAdminMustProxy') : t('finlistAdminDirectPlay302') }}
          </VChip>
        </VCardTitle>
        <VCardSubtitle class="uno-font-mono">
          {{ probeResult.path }}
        </VCardSubtitle>
        <VCardText class="uno-flex uno-flex-col uno-gap-4">
          <VRow dense>
            <VCol
              cols="6"
              sm="4"
              md="2">
              <div class="text-caption text-medium-emphasis">
                {{ t('finlistAdminContainer') }}
              </div>
              <div class="text-subtitle-2 font-weight-bold">
                {{ probeResult.container || '—' }}
              </div>
            </VCol>
            <VCol
              cols="6"
              sm="4"
              md="2">
              <div class="text-caption text-medium-emphasis">
                {{ t('finlistAdminDuration') }}
              </div>
              <div class="text-subtitle-2 font-weight-bold">
                {{ formatRuntimeTicks(probeResult.runtime_ticks) }}
              </div>
            </VCol>
            <VCol
              cols="6"
              sm="4"
              md="2">
              <div class="text-caption text-medium-emphasis">
                {{ t('finlistAdminBitrate') }}
              </div>
              <div class="text-subtitle-2 font-weight-bold">
                {{ probeResult.bitrate ? `${Math.round(probeResult.bitrate / 1000)} kbps` : '—' }}
              </div>
            </VCol>
            <VCol
              cols="6"
              sm="4"
              md="2">
              <div class="text-caption text-medium-emphasis">
                {{ t('finlistAdminRangeRequests') }}
              </div>
              <div class="text-subtitle-2 font-weight-bold">
                {{ probeResult.range_requests }}
              </div>
            </VCol>
            <VCol
              cols="6"
              sm="4"
              md="2">
              <div class="text-caption text-medium-emphasis">
                {{ t('finlistAdminBytesRead') }}
              </div>
              <div class="text-subtitle-2 font-weight-bold">
                {{ formatBytes(probeResult.bytes_read) }}
              </div>
            </VCol>
            <VCol
              cols="6"
              sm="4"
              md="2">
              <div class="text-caption text-medium-emphasis">
                {{ t('finlistAdminProbeDuration') }}
              </div>
              <div class="text-subtitle-2 font-weight-bold">
                {{ probeResult.duration_ms }} ms
              </div>
            </VCol>
          </VRow>

          <div v-if="probeResult.streams?.length">
            <div class="text-subtitle-2 uno-mb-2">
              {{ t('finlistAdminStreams') }} ({{ probeResult.streams.length }})
            </div>
            <VTable density="compact">
              <thead>
                <tr>
                  <th>#</th>
                  <th>{{ t('type') }}</th>
                  <th>Codec</th>
                  <th>{{ t('finlistAdminLanguage') }}</th>
                  <th>Details</th>
                </tr>
              </thead>
              <tbody>
                <tr
                  v-for="(stream, idx) in probeResult.streams"
                  :key="idx">
                  <td>{{ stream.Index ?? stream.index ?? idx }}</td>
                  <td>
                    <VChip
                      size="x-small"
                      variant="tonal">
                      {{ stream.Type ?? stream.type ?? '—' }}
                    </VChip>
                  </td>
                  <td class="text-caption uno-font-mono">
                    {{ stream.Codec ?? stream.codec ?? '—' }}
                  </td>
                  <td class="text-caption">
                    {{ stream.Language ?? stream.language ?? '—' }}
                  </td>
                  <td class="text-caption">
                    {{ formatStreamSummary(stream) }}
                  </td>
                </tr>
              </tbody>
            </VTable>
          </div>

          <div v-if="probeResult.chapters?.length">
            <div class="text-subtitle-2 uno-mb-1">
              {{ t('finlistAdminChapters') }} ({{ probeResult.chapters.length }})
            </div>
            <div class="uno-flex uno-flex-wrap uno-gap-1">
              <VChip
                v-for="(ch, idx) in probeResult.chapters.slice(0, 20)"
                :key="idx"
                size="x-small"
                variant="tonal">
                {{ formatRuntimeTicks(ch.StartPositionTicks ?? ch.start_position_ticks) }}
                {{ ch.Name ?? ch.name ?? '' }}
              </VChip>
            </div>
          </div>
        </VCardText>
        <VCardActions>
          <VSpacer />
          <VBtn
            variant="tonal"
            @click="probeDialog = false">
            {{ t('close') }}
          </VBtn>
        </VCardActions>
      </VCard>
    </VDialog>
  </div>
</template>

<script setup lang="ts">
import { computed, onMounted, ref } from 'vue';
import { useTranslation } from 'i18next-vue';
import {
  extractErrorMessage,
  finlistAdminApi,
  formatBytes,
  formatRuntimeTicks,
  formatTimestamp,
  type MediaStreamRecord,
  type VfsEntry,
  type VfsProbeResult
} from '#/api/finlist-admin.ts';
import { useSnackbar } from '#/composables/use-snackbar.ts';

const {
  selectable,
  selectedPaths = [],
  initialPath = '/'
} = defineProps<{
  selectable?: boolean;
  selectedPaths?: string[];
  initialPath?: string;
}>();

const emit = defineEmits<{
  togglePath: [path: string];
}>();

const { t } = useTranslation();

const currentPath = ref(initialPath);
const entries = ref<VfsEntry[]>([]);
const loading = ref(false);
const probingPath = ref('');
const probeDialog = ref(false);
const probeResult = ref<VfsProbeResult>();

const breadcrumbs = computed(() => {
  const parts = currentPath.value.split('/').filter(Boolean);
  let acc = '';

  return parts.map((segment) => {
    acc += `/${segment}`;

    return { label: segment, path: acc };
  });
});

const sortedEntries = computed(() =>
  entries.value.toSorted((a, b) => {
    if (a.is_dir !== b.is_dir) {
      return a.is_dir ? -1 : 1;
    }

    return a.name.localeCompare(b.name);
  })
);

/**
 * Checks whether a VFS folder path is currently included in selectedPaths.
 */
function isPathSelected(path: string): boolean {
  return selectedPaths.includes(path);
}

/**
 * Formats a concise technical summary for a probed media stream.
 */
function formatStreamSummary(stream: MediaStreamRecord): string {
  const parts: string[] = [];
  const width = stream.Width ?? stream.width;
  const height = stream.Height ?? stream.height;
  const channels = stream.Channels ?? stream.channels;
  const title = stream.DisplayTitle ?? stream.display_title ?? stream.Title ?? stream.title;

  if (width && height) {
    parts.push(`${width}x${height}`);
  }

  if (channels) {
    parts.push(`${channels}ch`);
  }

  if (title) {
    parts.push(title);
  }

  return parts.join(' · ') || '—';
}

/**
 * Navigates to the parent directory of the current VFS path.
 */
function navigateUp(): void {
  const parts = currentPath.value.split('/').filter(Boolean);

  parts.pop();
  void loadDirectory(parts.length > 0 ? `/${parts.join('/')}` : '/');
}

/**
 * Loads read-only directory entries for the specified VFS path.
 */
async function loadDirectory(path: string): Promise<void> {
  loading.value = true;

  try {
    const data = await finlistAdminApi.listVfs(path || '/');

    currentPath.value = data.path || '/';
    entries.value = Array.isArray(data.entries) ? data.entries : [];
  } catch (error) {
    useSnackbar(extractErrorMessage(error), 'error');
  } finally {
    loading.value = false;
  }
}

/**
 * Runs a single-file sparse mediastub probe and opens the diagnostic dialog.
 */
async function handleProbeVideo(vfsPath: string): Promise<void> {
  probingPath.value = vfsPath;

  try {
    probeResult.value = await finlistAdminApi.probeVfs(vfsPath);
    probeDialog.value = true;
  } catch (error) {
    useSnackbar(extractErrorMessage(error), 'error');
  } finally {
    probingPath.value = '';
  }
}

onMounted(() => {
  void loadDirectory(initialPath);
});

defineExpose({ loadDirectory });
</script>
