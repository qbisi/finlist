<template>
  <div class="uno-flex uno-flex-col uno-gap-4">
    <!-- Filter & Search Controls -->
    <VCard variant="outlined">
      <VCardText class="uno-flex uno-flex-col uno-gap-3">
        <div class="uno-flex uno-flex-wrap uno-items-center uno-justify-between uno-gap-2">
          <VBtnToggle
            v-model="filter"
            mandatory
            density="compact"
            color="primary"
            variant="outlined"
            @update:model-value="resetAndLoad">
            <VBtn value="all">
              {{ t('finlistAdminFilterAll') }}
            </VBtn>
            <VBtn value="missing_images">
              {{ t('finlistAdminFilterMissingImages') }}
            </VBtn>
            <VBtn value="incomplete">
              {{ t('finlistAdminFilterIncomplete') }}
            </VBtn>
            <VBtn value="locked">
              {{ t('finlistAdminFilterLocked') }}
            </VBtn>
          </VBtnToggle>

          <VBtn
            size="small"
            variant="tonal"
            :loading="loading"
            @click="loadMedia">
            <template #prepend>
              <JIcon class="i-mdi:refresh" />
            </template>
            {{ t('finlistAdminRefresh') }}
          </VBtn>
        </div>

        <VRow
          dense
          align="center">
          <VCol
            cols="12"
            sm="6"
            md="5">
            <VTextField
              v-model="searchQuery"
              :placeholder="t('finlistAdminSearchPlaceholder')"
              density="compact"
              hide-details
              clearable
              @click:clear="searchQuery = ''"
              @update:model-value="scheduleSearch" />
          </VCol>
          <VCol
            cols="6"
            sm="3"
            md="4">
            <VSelect
              v-model="selectedLibraryId"
              :items="libraryOptions"
              :label="t('finlistAdminLibraries')"
              density="compact"
              hide-details
              @update:model-value="resetAndLoad" />
          </VCol>
          <VCol
            cols="6"
            sm="3"
            md="3">
            <VSelect
              v-model="selectedType"
              :items="typeOptions"
              :label="t('type')"
              density="compact"
              hide-details
              @update:model-value="resetAndLoad" />
          </VCol>
        </VRow>
      </VCardText>
    </VCard>

    <!-- Paginated Media Curation Table -->
    <VCard variant="outlined">
      <VProgressLinear
        v-if="loading"
        indeterminate
        color="primary" />

      <VCardText class="pa-3">
        <VTable
          v-if="items.length > 0"
          density="comfortable"
          class="admin-media-table">
          <thead>
            <tr>
              <th>{{ t('finlistAdminName') }}</th>
              <th class="col-type">
                {{ t('type') }}
              </th>
              <th class="col-year">
                {{ t('finlistAdminYear') }}
              </th>
              <th class="col-status">
                {{ t('finlistAdminStatus') }}
              </th>
              <th class="col-size">
                {{ t('finlistAdminSize') }}
              </th>
              <th class="col-actions text-right">
                {{ t('finlistAdminActions') }}
              </th>
            </tr>
          </thead>
          <tbody>
            <tr
              v-for="item in items"
              :key="item.id">
              <td>
                <div class="d-flex align-center ga-3 uno-py-1">
                  <VAvatar
                    rounded="sm"
                    size="40"
                    color="surface"
                    class="flex-shrink-0">
                    <img
                      v-if="item.has_primary"
                      :src="getItemImageUrl(item.id, 'Primary', item.primary_tag)"
                      :alt="item.name"
                      class="uno-h-full uno-w-full uno-object-cover">
                    <JIcon
                      v-else
                      class="i-mdi:image-off-outline text-medium-emphasis" />
                  </VAvatar>
                  <div class="flex-1-1 uno-min-w-0">
                    <div
                      class="text-body-2 font-weight-medium uno-truncate"
                      :title="item.name">
                      {{ item.name }}
                    </div>
                    <div
                      v-if="item.original_title && item.original_title !== item.name"
                      class="text-caption text-medium-emphasis uno-truncate"
                      :title="item.original_title">
                      {{ item.original_title }}
                    </div>
                    <div
                      v-if="item.vfs_path"
                      class="text-caption text-medium-emphasis uno-truncate uno-font-mono"
                      :title="item.vfs_path">
                      {{ item.vfs_path }}
                    </div>
                  </div>
                </div>
              </td>
              <td>
                <VChip
                  size="x-small"
                  color="info"
                  variant="tonal">
                  {{ item.type }}
                </VChip>
              </td>
              <td class="text-body-2">
                {{ item.year || '—' }}
              </td>
              <td>
                <div class="uno-flex uno-flex-wrap uno-gap-1">
                  <VChip
                    v-if="!item.has_primary"
                    size="x-small"
                    color="warning"
                    variant="tonal">
                    {{ t('finlistAdminMissingPoster') }}
                  </VChip>
                  <VChip
                    v-if="!item.has_backdrop"
                    size="x-small"
                    color="warning"
                    variant="outlined">
                    {{ t('finlistAdminMissingBackdrop') }}
                  </VChip>
                  <VChip
                    v-if="item.locked_fields?.length"
                    size="x-small"
                    color="success"
                    variant="tonal">
                    {{ t('finlistAdminLocked') }} ({{ item.locked_fields.length }})
                  </VChip>
                  <VChip
                    v-if="item.subtitle_count > 0"
                    size="x-small"
                    variant="tonal">
                    SUB {{ item.subtitle_count }}
                  </VChip>
                </div>
              </td>
              <td class="text-caption uno-whitespace-nowrap">
                <div>{{ item.size ? formatBytes(item.size) : '—' }}</div>
                <div class="text-medium-emphasis">
                  {{ item.container || '' }}
                  {{ item.runtime_ticks ? `· ${formatRuntimeTicks(item.runtime_ticks)}` : '' }}
                </div>
              </td>
              <td class="text-right uno-whitespace-nowrap">
                <VBtn
                  size="small"
                  color="primary"
                  variant="tonal"
                  class="text-none"
                  @click="editingItemId = item.id">
                  <template #prepend>
                    <JIcon class="i-mdi:pencil-outline" />
                  </template>
                  {{ t('finlistAdminEditItem') }}
                </VBtn>
              </td>
            </tr>
          </tbody>
        </VTable>

        <div
          v-else-if="!loading"
          class="text-body-2 text-medium-emphasis text-center uno-py-8">
          {{ t('finlistAdminNoMedia') }}
        </div>

        <!-- Pagination Footer -->
        <div
          v-if="total > 0"
          class="uno-flex uno-flex-wrap uno-items-center uno-justify-between uno-gap-2 uno-pt-4">
          <div class="text-caption text-medium-emphasis">
            {{
              t('finlistAdminPaginationSummary', {
                from: offset + 1,
                to: Math.min(offset + limit, total),
                total
              })
            }}
          </div>
          <div class="uno-flex uno-gap-2">
            <VBtn
              size="small"
              variant="tonal"
              :disabled="offset === 0 || loading"
              @click="prevPage">
              <JIcon class="i-mdi:chevron-left" />
            </VBtn>
            <VBtn
              size="small"
              variant="tonal"
              :disabled="offset + limit >= total || loading"
              @click="nextPage">
              <JIcon class="i-mdi:chevron-right" />
            </VBtn>
          </div>
        </div>
      </VCardText>
    </VCard>

    <!-- Local Item Editor Dialog (No TMDB Identify) -->
    <AdminItemEditorDialog
      :item-id="editingItemId"
      @close="editingItemId = ''"
      @saved="loadMedia" />
  </div>
</template>

<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref } from 'vue';
import { useTranslation } from 'i18next-vue';
import {
  extractErrorMessage,
  finlistAdminApi,
  formatBytes,
  formatRuntimeTicks,
  getItemImageUrl,
  safeTrim,
  type AdminLibrary,
  type AdminMediaItem,
  type MediaFilterType
} from '#/api/finlist-admin.ts';
import { useSnackbar } from '#/composables/use-snackbar.ts';

const { libraries } = defineProps<{
  libraries: AdminLibrary[];
}>();

const { t } = useTranslation();

const limit = 50;
const offset = ref(0);
const total = ref(0);
const items = ref<AdminMediaItem[]>([]);
const loading = ref(false);

const filter = ref<MediaFilterType>('all');
const selectedLibraryId = ref('');
const selectedType = ref('');
const searchQuery = ref('');
const editingItemId = ref('');
const searchTimer = ref<ReturnType<typeof setTimeout>>();

const libraryOptions = computed(() => [
  { title: t('finlistAdminAllLibraries'), value: '' },
  ...libraries.map(lib => ({
    title: lib.name,
    value: lib.id
  }))
]);

const typeOptions = computed(() => [
  { title: t('finlistAdminAllTypes'), value: '' },
  { title: 'Movie', value: 'Movie' },
  { title: 'Series', value: 'Series' },
  { title: 'Season', value: 'Season' },
  { title: 'Episode', value: 'Episode' }
]);

/**
 * Loads the current page of media items matching active filters.
 */
async function loadMedia(): Promise<void> {
  loading.value = true;

  try {
    const data = await finlistAdminApi.getMedia({
      libraryId: selectedLibraryId.value,
      type: selectedType.value,
      filter: filter.value,
      q: safeTrim(searchQuery.value),
      offset: offset.value,
      limit
    });

    total.value = data.total;
    items.value = data.items;
  } catch (error) {
    useSnackbar(extractErrorMessage(error), 'error');
  } finally {
    loading.value = false;
  }
}

/**
 * Resets pagination to the first page and reloads media items.
 */
function resetAndLoad(): void {
  offset.value = 0;
  void loadMedia();
}

/**
 * Debounces search input changes before triggering a backend query.
 */
function scheduleSearch(): void {
  if (searchTimer.value) {
    clearTimeout(searchTimer.value);
  }

  searchTimer.value = setTimeout(() => {
    resetAndLoad();
  }, 300);
}

/**
 * Moves pagination to the previous page.
 */
function prevPage(): void {
  offset.value = Math.max(0, offset.value - limit);
  void loadMedia();
}

/**
 * Moves pagination to the next page.
 */
function nextPage(): void {
  if (offset.value + limit >= total.value) {
    return;
  }

  offset.value += limit;
  void loadMedia();
}

/**
 * Applies a quick problem filter (called when jumping from Overview stat cards).
 */
function applyFilter(nextFilter: MediaFilterType): void {
  filter.value = nextFilter;
  resetAndLoad();
}

onMounted(() => {
  void loadMedia();
});

onUnmounted(() => {
  if (searchTimer.value) {
    clearTimeout(searchTimer.value);
  }
});

defineExpose({ applyFilter, loadMedia });
</script>

<style scoped>
.admin-media-table :deep(table) {
  width: 100%;
  min-width: 820px;
  table-layout: fixed;
}

.admin-media-table :deep(th),
.admin-media-table :deep(td) {
  padding-inline: 10px !important;
}

.admin-media-table :deep(.col-type) {
  width: 84px;
}

.admin-media-table :deep(.col-year) {
  width: 60px;
}

.admin-media-table :deep(.col-status) {
  width: 168px;
}

.admin-media-table :deep(.col-size) {
  width: 116px;
}

.admin-media-table :deep(.col-actions) {
  width: 164px;
}
</style>
