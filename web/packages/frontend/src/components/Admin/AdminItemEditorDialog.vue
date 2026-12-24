<template>
  <VDialog
    :model-value="Boolean(itemId)"
    max-width="960"
    scrollable
    @update:model-value="!$event && emit('close')">
    <VCard>
      <VCardTitle class="uno-flex uno-items-center uno-justify-between uno-gap-2">
        <div class="uno-min-w-0 uno-flex uno-items-center uno-gap-2">
          <JIcon class="i-mdi:pencil-box-outline" />
          <span class="uno-truncate">{{ detail?.item.name || t('finlistAdminEditItem') }}</span>
          <VChip
            v-if="detail?.item.type"
            size="x-small"
            color="info"
            variant="tonal">
            {{ detail.item.type }}
          </VChip>
        </div>
        <VBtn
          size="small"
          color="info"
          variant="tonal"
          :loading="reprobing"
          :disabled="loading"
          @click="handleReprobe">
          <template #prepend>
            <JIcon class="i-mdi:refresh" />
          </template>
          {{ t('finlistAdminReprobe') }}
        </VBtn>
      </VCardTitle>

      <VDivider />

      <VCardText>
        <div
          v-if="loading"
          class="uno-flex uno-justify-center uno-py-12">
          <VProgressCircular
            indeterminate
            color="primary"
            :size="36"
            :width="3" />
        </div>

        <div
          v-else-if="detail"
          class="uno-flex uno-flex-col uno-gap-6">
          <!-- Metadata Form -->
          <VRow dense>
            <VCol
              cols="12"
              md="6">
              <VTextField
                v-model="form.name"
                :label="t('finlistAdminName')"
                density="compact"
                hide-details="auto" />
            </VCol>
            <VCol
              cols="12"
              md="6">
              <VTextField
                v-model="form.original_title"
                :label="t('finlistAdminOriginalTitle')"
                density="compact"
                hide-details="auto" />
            </VCol>
            <VCol
              cols="12"
              md="6">
              <VTextField
                v-model="form.sort_name"
                :label="t('finlistAdminSortName')"
                density="compact"
                hide-details="auto" />
            </VCol>
            <VCol
              cols="6"
              md="3">
              <VTextField
                v-model.number="form.year"
                type="number"
                :label="t('finlistAdminYear')"
                density="compact"
                hide-details="auto" />
            </VCol>
            <VCol
              cols="6"
              md="3">
              <VTextField
                v-model="form.premiere_date"
                :label="t('finlistAdminPremiereDate')"
                placeholder="YYYY-MM-DD"
                density="compact"
                hide-details="auto" />
            </VCol>
            <VCol
              cols="6"
              md="3">
              <VTextField
                v-model="form.official_rating"
                :label="t('finlistAdminOfficialRating')"
                density="compact"
                hide-details="auto" />
            </VCol>
            <VCol
              cols="6"
              md="3">
              <VTextField
                v-model.number="form.community_rating"
                type="number"
                step="0.1"
                :label="t('finlistAdminCommunityRating')"
                density="compact"
                hide-details="auto" />
            </VCol>
            <VCol
              v-if="isEpisodeOrSeason"
              cols="6"
              md="3">
              <VTextField
                v-model.number="form.season_number"
                type="number"
                :label="t('finlistAdminSeasonNumber')"
                density="compact"
                hide-details="auto" />
            </VCol>
            <VCol
              v-if="isEpisode"
              cols="6"
              md="3">
              <VTextField
                v-model.number="form.episode_number"
                type="number"
                :label="t('finlistAdminEpisodeNumber')"
                density="compact"
                hide-details="auto" />
            </VCol>
            <VCol cols="12">
              <VCombobox
                v-model="form.genres"
                :label="t('finlistAdminGenres')"
                multiple
                chips
                closable-chips
                density="compact"
                hide-details="auto" />
            </VCol>
            <VCol cols="12">
              <VTextarea
                v-model="form.overview"
                :label="t('finlistAdminOverview')"
                rows="3"
                density="compact"
                hide-details="auto" />
            </VCol>
          </VRow>

          <!-- Field Locks -->
          <VSheet
            rounded
            border
            class="uno-pa-3">
            <div class="uno-mb-2 uno-flex uno-flex-wrap uno-items-center uno-justify-between uno-gap-2">
              <div>
                <div class="text-subtitle-2 uno-flex uno-items-center uno-gap-1">
                  <JIcon class="i-mdi:lock-outline" />
                  <span>{{ t('finlistAdminLockedFields') }}</span>
                </div>
                <div class="text-caption text-medium-emphasis">
                  {{ t('finlistAdminLockedFieldsHint') }}
                </div>
              </div>
              <VBtn
                size="x-small"
                color="warning"
                variant="tonal"
                :loading="unlocking"
                :disabled="form.locked_fields.length === 0"
                @click="handleUnlockAll">
                <template #prepend>
                  <JIcon class="i-mdi:lock-open-outline" />
                </template>
                {{ t('finlistAdminUnlockAll') }}
              </VBtn>
            </div>
            <div class="uno-flex uno-flex-wrap uno-gap-1">
              <VChip
                v-for="field in lockableFieldList"
                :key="field"
                size="small"
                :color="form.locked_fields.includes(field) ? 'success' : 'default'"
                :variant="form.locked_fields.includes(field) ? 'tonal' : 'outlined'"
                class="uno-cursor-pointer"
                @click="toggleLockedField(field)">
                <template #prepend>
                  <JIcon
                    :class="form.locked_fields.includes(field) ? 'i-mdi:lock' : 'i-mdi:lock-open-variant-outline'"
                    class="uno-mr-1" />
                </template>
                {{ field }}
              </VChip>
            </div>
          </VSheet>

          <!-- Local Custom Artwork Upload (NO TMDB) -->
          <VSheet
            rounded
            border
            class="uno-pa-3">
            <div class="text-subtitle-2 uno-mb-1">
              {{ t('finlistAdminCustomArtwork') }}
            </div>
            <div class="text-caption text-medium-emphasis uno-mb-3">
              {{ t('finlistAdminCustomArtworkHint') }}
            </div>
            <VRow dense>
              <VCol
                cols="12"
                sm="5">
                <div class="uno-flex uno-items-center uno-gap-3">
                  <VSheet
                    rounded
                    border
                    width="84"
                    height="120"
                    class="uno-flex uno-shrink-0 uno-items-center uno-justify-center uno-overflow-hidden">
                    <img
                      v-if="primaryImage"
                      :src="getItemImageUrl(detail.item.id, 'Primary', primaryImage.tag, imageBust)"
                      alt="Primary Poster"
                      class="uno-h-full uno-w-full uno-object-cover">
                    <JIcon
                      v-else
                      class="i-mdi:image-off-outline text-medium-emphasis" />
                  </VSheet>
                  <div class="uno-flex uno-flex-col uno-gap-2">
                    <div class="text-body-2 font-weight-medium">
                      {{ t('finlistAdminPrimaryPoster') }}
                    </div>
                    <VChip
                      v-if="primaryImage?.is_locked"
                      size="x-small"
                      color="success"
                      variant="tonal">
                      {{ t('finlistAdminLocked') }}
                    </VChip>
                    <VBtn
                      size="small"
                      color="primary"
                      variant="tonal"
                      :loading="uploadingType === 'Primary'"
                      @click="triggerFilePicker('Primary')">
                      <template #prepend>
                        <JIcon class="i-mdi:upload" />
                      </template>
                      {{ t('finlistAdminUploadPrimary') }}
                    </VBtn>
                  </div>
                </div>
              </VCol>

              <VCol
                cols="12"
                sm="7">
                <div class="uno-flex uno-items-center uno-gap-3">
                  <VSheet
                    rounded
                    border
                    width="160"
                    height="90"
                    class="uno-flex uno-shrink-0 uno-items-center uno-justify-center uno-overflow-hidden">
                    <img
                      v-if="backdropImage"
                      :src="getItemImageUrl(detail.item.id, 'Backdrop', backdropImage.tag, imageBust)"
                      alt="Backdrop"
                      class="uno-h-full uno-w-full uno-object-cover">
                    <JIcon
                      v-else
                      class="i-mdi:image-off-outline text-medium-emphasis" />
                  </VSheet>
                  <div class="uno-flex uno-flex-col uno-gap-2">
                    <div class="text-body-2 font-weight-medium">
                      {{ t('finlistAdminBackdrop') }}
                    </div>
                    <VChip
                      v-if="backdropImage?.is_locked"
                      size="x-small"
                      color="success"
                      variant="tonal">
                      {{ t('finlistAdminLocked') }}
                    </VChip>
                    <VBtn
                      size="small"
                      color="primary"
                      variant="tonal"
                      :loading="uploadingType === 'Backdrop'"
                      @click="triggerFilePicker('Backdrop')">
                      <template #prepend>
                        <JIcon class="i-mdi:upload" />
                      </template>
                      {{ t('finlistAdminUploadBackdrop') }}
                    </VBtn>
                  </div>
                </div>
              </VCol>
            </VRow>

            <input
              ref="fileInputRef"
              type="file"
              accept="image/*"
              class="uno-hidden"
              @change="handleFileSelected">
          </VSheet>

          <!-- Media File & Streams Info -->
          <VSheet
            v-if="detail.media_file"
            rounded
            border
            class="uno-pa-3">
            <div class="text-subtitle-2 uno-mb-2">
              {{ t('finlistAdminMediaFile') }}
            </div>
            <div class="text-caption uno-mb-2 uno-font-mono">
              {{ detail.media_file.vfs_path }}
            </div>
            <div class="uno-mb-3 uno-flex uno-flex-wrap uno-gap-2">
              <VChip
                size="x-small"
                variant="tonal">
                {{ detail.media_file.container || '—' }}
              </VChip>
              <VChip
                size="x-small"
                variant="tonal">
                {{ formatBytes(detail.media_file.size) }}
              </VChip>
              <VChip
                size="x-small"
                variant="tonal">
                {{ formatRuntimeTicks(detail.item.runtime_ticks) }}
              </VChip>
              <VChip
                v-if="detail.media_file.bitrate"
                size="x-small"
                variant="tonal">
                {{ Math.round(detail.media_file.bitrate / 1000) }} kbps
              </VChip>
            </div>
            <div
              v-if="detail.media_file.streams?.length"
              class="uno-flex uno-flex-wrap uno-gap-1">
              <VChip
                v-for="(stream, idx) in detail.media_file.streams"
                :key="idx"
                size="x-small"
                variant="outlined">
                {{ stream.Type ?? stream.type }}: {{ stream.Codec ?? stream.codec }}
                {{ stream.Width && stream.Height ? `${stream.Width}x${stream.Height}` : '' }}
                {{ stream.Language ?? stream.language ? `(${stream.Language ?? stream.language})` : '' }}
              </VChip>
            </div>
          </VSheet>

          <!-- External Subtitles Editor -->
          <VSheet
            rounded
            border
            class="uno-pa-3">
            <div class="text-subtitle-2 uno-mb-2">
              {{ t('finlistAdminSubtitles') }} ({{ subtitleDrafts.length }})
            </div>
            <VTable
              v-if="subtitleDrafts.length > 0"
              density="compact">
              <thead>
                <tr>
                  <th>{{ t('finlistAdminPath') }}</th>
                  <th>{{ t('finlistAdminLanguage') }}</th>
                  <th>Title</th>
                  <th>{{ t('finlistAdminDefault') }}</th>
                  <th>{{ t('finlistAdminForced') }}</th>
                  <th class="text-right">
                    {{ t('finlistAdminActions') }}
                  </th>
                </tr>
              </thead>
              <tbody>
                <tr
                  v-for="sub in subtitleDrafts"
                  :key="sub.id">
                  <td
                    class="text-caption uno-font-mono"
                    :title="sub.vfs_path">
                    {{ sub.vfs_path.split('/').pop() || sub.vfs_path }} ({{ sub.format }})
                  </td>
                  <td>
                    <VTextField
                      v-model="sub.language"
                      density="compact"
                      variant="underlined"
                      hide-details
                      class="uno-min-w-20" />
                  </td>
                  <td>
                    <VTextField
                      v-model="sub.title"
                      density="compact"
                      variant="underlined"
                      hide-details
                      class="uno-min-w-32" />
                  </td>
                  <td>
                    <VCheckbox
                      v-model="sub.is_default"
                      density="compact"
                      hide-details />
                  </td>
                  <td>
                    <VCheckbox
                      v-model="sub.is_forced"
                      density="compact"
                      hide-details />
                  </td>
                  <td class="text-right">
                    <VBtn
                      size="x-small"
                      color="primary"
                      variant="tonal"
                      :loading="savingSubtitleId === sub.id"
                      @click="handleSaveSubtitle(sub)">
                      {{ t('save') }}
                    </VBtn>
                  </td>
                </tr>
              </tbody>
            </VTable>
            <div
              v-else
              class="text-caption text-medium-emphasis">
              {{ t('finlistAdminNoSubtitles') }}
            </div>
          </VSheet>
        </div>
      </VCardText>

      <VDivider />

      <VCardActions>
        <VSpacer />
        <VBtn
          variant="text"
          @click="emit('close')">
          {{ t('close') }}
        </VBtn>
        <VBtn
          color="primary"
          variant="elevated"
          :loading="saving"
          :disabled="loading || !detail"
          @click="handleSaveMetadata">
          {{ t('save') }}
        </VBtn>
      </VCardActions>
    </VCard>
  </VDialog>
</template>

<script setup lang="ts">
import { computed, reactive, ref, watch } from 'vue';
import { useTranslation } from 'i18next-vue';
import {
  extractErrorMessage,
  finlistAdminApi,
  formatBytes,
  formatRuntimeTicks,
  getItemImageUrl,
  type AdminItemDetail,
  type AdminSubtitleRecord,
  type UpdateItemRequest
} from '#/api/finlist-admin.ts';
import { useSnackbar } from '#/composables/use-snackbar.ts';

const { itemId } = defineProps<{
  itemId: string;
}>();

const emit = defineEmits<{
  close: [];
  saved: [];
}>();

const { t } = useTranslation();

const loading = ref(false);
const saving = ref(false);
const unlocking = ref(false);
const reprobing = ref(false);
const uploadingType = ref<'Primary' | 'Backdrop' | ''>('');
const savingSubtitleId = ref('');
const imageBust = ref(Date.now());

const detail = ref<AdminItemDetail>();
const subtitleDrafts = ref<AdminSubtitleRecord[]>([]);
const fileInputRef = ref<HTMLInputElement>();
const pendingUploadType = ref<'Primary' | 'Backdrop'>('Primary');

const form = reactive({
  name: '',
  original_title: '',
  sort_name: '',
  year: 0,
  premiere_date: '',
  overview: '',
  official_rating: '',
  community_rating: 0,
  season_number: 0,
  episode_number: 0,
  genres: [] as string[],
  locked_fields: [] as string[]
});

const lockableFieldList = [
  'name',
  'original_title',
  'sort_name',
  'year',
  'premiere_date',
  'overview',
  'official_rating',
  'community_rating',
  'genres',
  'season_number',
  'episode_number'
];

const lockTouched = ref(false);
const explicitlyUnlocked = ref(new Set<string>());

const isEpisode = computed(() => detail.value?.item.type === 'Episode');
const isEpisodeOrSeason = computed(() =>
  detail.value?.item.type === 'Episode' || detail.value?.item.type === 'Season'
);
const primaryImage = computed(() =>
  detail.value?.images.find(img => img.image_type === 'Primary')
);
const backdropImage = computed(() =>
  detail.value?.images.find(img => img.image_type === 'Backdrop')
);

/**
 * Populates reactive form state from a loaded AdminItemDetail response.
 */
function hydrateForm(data: AdminItemDetail): void {
  form.name = data.item.name;
  form.original_title = data.item.original_title;
  form.sort_name = data.item.sort_name;
  form.year = data.item.year;
  form.premiere_date = data.item.premiere_date;
  form.overview = data.item.overview;
  form.official_rating = data.item.official_rating;
  form.community_rating = data.item.community_rating;
  form.season_number = data.item.season_number;
  form.episode_number = data.item.episode_number;
  form.genres = [...data.genres];
  form.locked_fields = [...data.item.locked_fields];
  lockTouched.value = false;
  explicitlyUnlocked.value = new Set<string>();
  subtitleDrafts.value = data.subtitles.map(sub => ({ ...sub }));
}

/**
 * Fetches complete item curation details from the backend.
 */
async function loadItemDetail(id: string): Promise<void> {
  loading.value = true;

  try {
    const data = await finlistAdminApi.getItemDetail(id);

    detail.value = data;
    hydrateForm(data);
    imageBust.value = Date.now();
  } catch (error) {
    useSnackbar(extractErrorMessage(error), 'error');
  } finally {
    loading.value = false;
  }
}

/**
 * Toggles a single metadata field name in locked_fields and tracks explicit unlock choices.
 */
function toggleLockedField(field: string): void {
  lockTouched.value = true;

  const idx = form.locked_fields.indexOf(field);

  if (idx === -1) {
    form.locked_fields.push(field);
    explicitlyUnlocked.value.delete(field);
  } else {
    form.locked_fields.splice(idx, 1);
    explicitlyUnlocked.value.add(field);
  }
}

/**
 * Checks whether two string arrays contain the exact same ordered elements.
 */
function areStringListsEqual(a: string[], b: string[]): boolean {
  return a.length === b.length && a.every((val, idx) => val === b[idx]);
}

/**
 * Applies changed numeric metadata fields to the patch object and records edited field names.
 */
function applyNumericFieldDiffs(
  patch: UpdateItemRequest,
  changed: string[],
  orig: AdminItemDetail['item']
): void {
  const numericFields: {
    key: 'year' | 'community_rating' | 'season_number' | 'episode_number';
    enabled: boolean;
  }[] = [
    { key: 'year', enabled: true },
    { key: 'community_rating', enabled: true },
    { key: 'season_number', enabled: isEpisodeOrSeason.value },
    { key: 'episode_number', enabled: isEpisode.value }
  ];

  for (const { key, enabled } of numericFields) {
    if (!enabled) {
      continue;
    }

    const nextValue = form[key] || 0;

    if (nextValue === orig[key]) {
      continue;
    }

    patch[key] = nextValue;
    changed.push(key);
  }
}

/**
 * Builds a minimal PATCH payload containing only edited fields and explicit lock overrides.
 */
function buildMetadataPatch(current: AdminItemDetail): UpdateItemRequest {
  const patch: UpdateItemRequest = {};
  const changed: string[] = [];
  const orig = current.item;

  const stringFields = [
    'name',
    'original_title',
    'sort_name',
    'premiere_date',
    'overview',
    'official_rating'
  ] as const;

  for (const key of stringFields) {
    if (form[key] === orig[key]) {
      continue;
    }

    patch[key] = form[key];
    changed.push(key);
  }

  applyNumericFieldDiffs(patch, changed, orig);

  if (!areStringListsEqual(form.genres, current.genres)) {
    patch.genres = [...form.genres];
    changed.push('genres');
  }

  if (lockTouched.value) {
    const merged = new Set(form.locked_fields);

    for (const field of changed) {
      if (!explicitlyUnlocked.value.has(field)) {
        merged.add(field);
      }
    }

    patch.locked_fields = [...merged];
  }

  return patch;
}

/**
 * Saves edited metadata fields and lock settings via PATCH /items/{id}.
 */
async function handleSaveMetadata(): Promise<void> {
  if (!detail.value) {
    return;
  }

  const patch = buildMetadataPatch(detail.value);

  if (Object.keys(patch).length === 0) {
    useSnackbar(t('finlistAdminItemSaved'), 'success');

    return;
  }

  saving.value = true;

  try {
    await finlistAdminApi.updateItem(detail.value.item.id, patch);
    useSnackbar(t('finlistAdminItemSaved'), 'success');
    await loadItemDetail(detail.value.item.id);
    emit('saved');
  } catch (error) {
    useSnackbar(extractErrorMessage(error), 'error');
  } finally {
    saving.value = false;
  }
}

/**
 * Clears all locked metadata fields on this item.
 */
async function handleUnlockAll(): Promise<void> {
  if (!detail.value) {
    return;
  }

  unlocking.value = true;

  try {
    await finlistAdminApi.updateItem(detail.value.item.id, { unlock_all: true });
    useSnackbar(t('finlistAdminUnlockedSuccess'), 'success');
    await loadItemDetail(detail.value.item.id);
    emit('saved');
  } catch (error) {
    useSnackbar(extractErrorMessage(error), 'error');
  } finally {
    unlocking.value = false;
  }
}

/**
 * Re-runs ffprobe and sidecar NFO sync on this item.
 */
async function handleReprobe(): Promise<void> {
  if (!detail.value) {
    return;
  }

  reprobing.value = true;

  try {
    await finlistAdminApi.reprobeItem(detail.value.item.id);
    useSnackbar(t('finlistAdminReprobeSuccess'), 'success');
    await loadItemDetail(detail.value.item.id);
    emit('saved');
  } catch (error) {
    useSnackbar(extractErrorMessage(error), 'error');
  } finally {
    reprobing.value = false;
  }
}

/**
 * Opens the hidden native file picker for uploading Primary or Backdrop artwork.
 */
function triggerFilePicker(imageType: 'Primary' | 'Backdrop'): void {
  pendingUploadType.value = imageType;
  fileInputRef.value?.click();
}

/**
 * Uploads the chosen local image file for Primary or Backdrop artwork.
 */
async function handleFileSelected(event: Event): Promise<void> {
  const input = event.target as HTMLInputElement;
  const file = input.files?.[0];

  input.value = '';

  if (!file || !detail.value) {
    return;
  }

  uploadingType.value = pendingUploadType.value;

  try {
    await finlistAdminApi.uploadItemImage(
      detail.value.item.id,
      pendingUploadType.value,
      file
    );
    useSnackbar(
      t('finlistAdminImageUploaded', { type: pendingUploadType.value }),
      'success'
    );
    await loadItemDetail(detail.value.item.id);
    emit('saved');
  } catch (error) {
    useSnackbar(extractErrorMessage(error), 'error');
  } finally {
    uploadingType.value = '';
  }
}

/**
 * Persists language/title/default/forced updates on an external subtitle record.
 */
async function handleSaveSubtitle(sub: AdminSubtitleRecord): Promise<void> {
  savingSubtitleId.value = sub.id;

  try {
    await finlistAdminApi.updateSubtitle(sub.id, {
      language: sub.language,
      title: sub.title,
      is_default: sub.is_default,
      is_forced: sub.is_forced
    });
    useSnackbar(t('finlistAdminSubtitleSaved'), 'success');
    emit('saved');
  } catch (error) {
    useSnackbar(extractErrorMessage(error), 'error');
  } finally {
    savingSubtitleId.value = '';
  }
}

watch(
  () => itemId,
  (nextId) => {
    if (nextId) {
      void loadItemDetail(nextId);
    } else {
      detail.value = undefined;
    }
  },
  { immediate: true }
);
</script>
