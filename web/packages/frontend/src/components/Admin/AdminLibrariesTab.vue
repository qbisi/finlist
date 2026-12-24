<template>
  <div class="uno-flex uno-flex-col uno-gap-4">
    <!-- Libraries Management Card -->
    <VCard variant="outlined">
      <VCardTitle class="uno-flex uno-flex-wrap uno-items-center uno-justify-between uno-gap-2">
        <div class="uno-flex uno-items-center uno-gap-2">
          <JIcon class="i-mdi:folder-multiple-outline" />
          <span>{{ t('finlistAdminLibraries') }}</span>
        </div>
        <div class="uno-flex uno-gap-2">
          <VBtn
            color="primary"
            variant="elevated"
            size="small"
            @click="openCreateDialog">
            <template #prepend>
              <JIcon class="i-mdi:plus" />
            </template>
            {{ t('finlistAdminCreateLibrary') }}
          </VBtn>
          <VBtn
            variant="tonal"
            size="small"
            :loading="loading"
            @click="emit('refresh')">
            <JIcon class="i-mdi:refresh" />
          </VBtn>
        </div>
      </VCardTitle>

      <VCardText>
        <VTable
          v-if="libraries.length > 0"
          density="comfortable">
          <thead>
            <tr>
              <th>{{ t('finlistAdminLibraryName') }}</th>
              <th>{{ t('type') }}</th>
              <th>Source</th>
              <th>{{ t('finlistAdminVfsPaths') }}</th>
              <th>{{ t('finlistAdminScanConcurrency') }}</th>
              <th class="text-right">
                {{ t('finlistAdminActions') }}
              </th>
            </tr>
          </thead>
          <tbody>
            <tr
              v-for="lib in libraries"
              :key="lib.id">
              <td class="font-weight-medium">
                {{ lib.name }}
              </td>
              <td>
                <VChip
                  size="x-small"
                  color="info"
                  variant="tonal">
                  {{
                    lib.collection_type === 'movies'
                      ? t('finlistAdminCollectionMovies')
                      : t('finlistAdminCollectionTvShows')
                  }}
                </VChip>
              </td>
              <td>
                <VChip
                  size="x-small"
                  :color="lib.source === 'panel' ? 'primary' : 'secondary'"
                  variant="tonal">
                  {{
                    lib.source === 'panel'
                      ? t('finlistAdminSourcePanel')
                      : t('finlistAdminSourceConfig')
                  }}
                </VChip>
              </td>
              <td>
                <div class="uno-flex uno-flex-wrap uno-gap-1">
                  <VChip
                    v-for="vfsPath in lib.vfs_paths"
                    :key="vfsPath"
                    size="x-small"
                    variant="outlined"
                    class="uno-font-mono">
                    {{ vfsPath }}
                  </VChip>
                </div>
              </td>
              <td>
                <VChip
                  size="x-small"
                  variant="tonal">
                  {{ lib.scan_concurrency || 2 }}
                </VChip>
              </td>
              <td class="text-right uno-whitespace-nowrap">
                <VBtn
                  size="x-small"
                  color="primary"
                  variant="tonal"
                  class="uno-mr-1"
                  @click="handleScanLibrary(lib)">
                  <JIcon class="i-mdi:radar" />
                  <VTooltip>{{ t('finlistAdminScanLibrary') }}</VTooltip>
                </VBtn>
                <VBtn
                  v-if="lib.source === 'panel'"
                  size="x-small"
                  variant="tonal"
                  class="uno-mr-1"
                  @click="openEditDialog(lib)">
                  <JIcon class="i-mdi:pencil-outline" />
                  <VTooltip>{{ t('finlistAdminEditLibrary') }}</VTooltip>
                </VBtn>
                <VBtn
                  v-if="lib.source === 'panel'"
                  size="x-small"
                  color="error"
                  variant="tonal"
                  @click="deletingLibrary = lib">
                  <JIcon class="i-mdi:delete-outline" />
                  <VTooltip>{{ t('finlistAdminDeleteLibrary') }}</VTooltip>
                </VBtn>
                <span
                  v-if="lib.source === 'config'"
                  class="text-caption text-medium-emphasis uno-ml-1">
                  {{ t('finlistAdminLibraryConfigReadOnly') }}
                </span>
              </td>
            </tr>
          </tbody>
        </VTable>
        <div
          v-else
          class="text-body-2 text-medium-emphasis text-center uno-py-4">
          —
        </div>
      </VCardText>
    </VCard>

    <!-- Read-Only VFS Directory Browser & Sparse Probe -->
    <VCard variant="outlined">
      <VCardTitle class="uno-flex uno-items-center uno-gap-2">
        <JIcon class="i-mdi:file-tree-outline" />
        <span>{{ t('finlistAdminVfsBrowser') }}</span>
      </VCardTitle>
      <VCardText>
        <AdminVfsBrowser />
      </VCardText>
    </VCard>

    <!-- Create / Edit Panel Library Dialog -->
    <VDialog
      v-model="formDialog"
      max-width="680">
      <VCard>
        <VCardTitle>
          {{ editingLibrary ? t('finlistAdminEditLibrary') : t('finlistAdminCreateLibrary') }}
        </VCardTitle>
        <VCardText class="uno-flex uno-flex-col uno-gap-4">
          <VTextField
            v-model="form.name"
            :label="t('finlistAdminLibraryName')"
            density="comfortable"
            hide-details="auto" />

          <VSelect
            v-model="form.collection_type"
            :items="collectionTypeItems"
            :label="t('finlistAdminCollectionType')"
            :disabled="Boolean(editingLibrary)"
            density="comfortable"
            hide-details="auto" />

          <div>
            <div class="text-body-2 uno-mb-1">
              {{ t('finlistAdminScanConcurrency') }}: <strong>{{ form.scan_concurrency }}</strong>
            </div>
            <VSlider
              v-model="form.scan_concurrency"
              :min="1"
              :max="8"
              :step="1"
              show-ticks="always"
              color="primary"
              hide-details />
          </div>

          <div>
            <div class="uno-mb-2 uno-flex uno-items-center uno-justify-between">
              <span class="text-body-2">{{ t('finlistAdminSelectedPaths') }}</span>
              <VBtn
                size="small"
                color="info"
                variant="tonal"
                @click="vfsPickerDialog = true">
                <template #prepend>
                  <JIcon class="i-mdi:folder-search-outline" />
                </template>
                {{ t('finlistAdminBrowseVfs') }}
              </VBtn>
            </div>

            <div class="uno-mb-2 uno-flex uno-gap-2">
              <VTextField
                v-model="manualPathInput"
                :placeholder="t('finlistAdminCustomPathPlaceholder')"
                density="compact"
                hide-details
                @keyup.enter="addManualPath" />
              <VBtn
                color="secondary"
                variant="tonal"
                :disabled="!manualPathInput.trim()"
                @click="addManualPath">
                {{ t('finlistAdminAddPath') }}
              </VBtn>
            </div>

            <div class="uno-flex uno-flex-wrap uno-gap-1">
              <VChip
                v-for="vfsPath in form.vfs_paths"
                :key="vfsPath"
                closable
                size="small"
                color="primary"
                variant="tonal"
                class="uno-font-mono"
                @click:close="toggleFormPath(vfsPath)">
                {{ vfsPath }}
              </VChip>
            </div>
          </div>
        </VCardText>
        <VCardActions>
          <VSpacer />
          <VBtn
            variant="text"
            @click="formDialog = false">
            {{ t('cancel') }}
          </VBtn>
          <VBtn
            color="primary"
            variant="elevated"
            :loading="saving"
            :disabled="!form.name.trim() || form.vfs_paths.length === 0"
            @click="handleSaveLibrary">
            {{ t('save') }}
          </VBtn>
        </VCardActions>
      </VCard>
    </VDialog>

    <!-- VFS Path Picker Modal -->
    <VDialog
      v-model="vfsPickerDialog"
      max-width="860">
      <VCard>
        <VCardTitle>{{ t('finlistAdminVfsPickerTitle') }}</VCardTitle>
        <VCardText>
          <AdminVfsBrowser
            selectable
            :selected-paths="form.vfs_paths"
            @toggle-path="toggleFormPath" />
        </VCardText>
        <VCardActions>
          <VSpacer />
          <VBtn
            color="primary"
            variant="elevated"
            @click="vfsPickerDialog = false">
            {{ t('confirm') }}
          </VBtn>
        </VCardActions>
      </VCard>
    </VDialog>

    <!-- Delete Confirmation Dialog -->
    <VDialog
      :model-value="Boolean(deletingLibrary)"
      max-width="460"
      @update:model-value="!$event && (deletingLibrary = undefined)">
      <VCard v-if="deletingLibrary">
        <VCardTitle>{{ t('finlistAdminDeleteLibrary') }}</VCardTitle>
        <VCardText>
          {{ t('finlistAdminDeleteLibraryConfirm', { name: deletingLibrary.name }) }}
        </VCardText>
        <VCardActions>
          <VSpacer />
          <VBtn
            variant="text"
            @click="deletingLibrary = undefined">
            {{ t('cancel') }}
          </VBtn>
          <VBtn
            color="error"
            variant="elevated"
            :loading="deleting"
            @click="handleDeleteLibrary">
            {{ t('delete') }}
          </VBtn>
        </VCardActions>
      </VCard>
    </VDialog>
  </div>
</template>

<script setup lang="ts">
import { computed, reactive, ref } from 'vue';
import { useTranslation } from 'i18next-vue';
import {
  extractErrorMessage,
  finlistAdminApi,
  type AdminLibrary,
  type LibraryCollectionType
} from '#/api/finlist-admin.ts';
import { useSnackbar } from '#/composables/use-snackbar.ts';

defineProps<{
  libraries: AdminLibrary[];
  loading: boolean;
}>();

const emit = defineEmits<{
  refresh: [];
  scanStarted: [];
}>();

const { t } = useTranslation();

const formDialog = ref(false);
const vfsPickerDialog = ref(false);
const saving = ref(false);
const deleting = ref(false);
const editingLibrary = ref<AdminLibrary>();
const deletingLibrary = ref<AdminLibrary>();
const manualPathInput = ref('');

const form = reactive<{
  name: string;
  collection_type: LibraryCollectionType;
  vfs_paths: string[];
  scan_concurrency: number;
}>({
  name: '',
  collection_type: 'movies',
  vfs_paths: [],
  scan_concurrency: 2
});

const collectionTypeItems = computed(() => [
  { title: t('finlistAdminCollectionMovies'), value: 'movies' },
  { title: t('finlistAdminCollectionTvShows'), value: 'tvshows' }
]);

/**
 * Opens the modal configured to create a new panel library.
 */
function openCreateDialog(): void {
  editingLibrary.value = undefined;
  form.name = '';
  form.collection_type = 'movies';
  form.vfs_paths = [];
  form.scan_concurrency = 2;
  manualPathInput.value = '';
  formDialog.value = true;
}

/**
 * Opens the modal populated with an existing panel library for editing.
 */
function openEditDialog(library: AdminLibrary): void {
  editingLibrary.value = library;
  form.name = library.name;
  form.collection_type = library.collection_type;
  form.vfs_paths = [...library.vfs_paths];
  form.scan_concurrency = library.scan_concurrency || 2;
  manualPathInput.value = '';
  formDialog.value = true;
}

/**
 * Toggles a VFS path in or out of the current library form selection.
 */
function toggleFormPath(vfsPath: string): void {
  const idx = form.vfs_paths.indexOf(vfsPath);

  if (idx === -1) {
    form.vfs_paths.push(vfsPath);
  } else {
    form.vfs_paths.splice(idx, 1);
  }
}

/**
 * Appends a manually typed VFS path to the library form.
 */
function addManualPath(): void {
  const cleaned = manualPathInput.value.trim();

  if (!cleaned) {
    return;
  }

  const normalized = cleaned.startsWith('/') ? cleaned : `/${cleaned}`;

  if (!form.vfs_paths.includes(normalized)) {
    form.vfs_paths.push(normalized);
  }

  manualPathInput.value = '';
}

/**
 * Persists a newly created or updated panel library.
 */
async function handleSaveLibrary(): Promise<void> {
  saving.value = true;

  try {
    if (editingLibrary.value) {
      await finlistAdminApi.updateLibrary(editingLibrary.value.id, {
        name: form.name.trim(),
        vfs_paths: [...form.vfs_paths],
        scan_concurrency: form.scan_concurrency
      });
      useSnackbar(t('finlistAdminLibraryUpdated'), 'success');
    } else {
      await finlistAdminApi.createLibrary({
        name: form.name.trim(),
        collection_type: form.collection_type,
        vfs_paths: [...form.vfs_paths],
        scan_concurrency: form.scan_concurrency
      });
      useSnackbar(t('finlistAdminLibraryCreated'), 'success');
    }

    formDialog.value = false;
    emit('refresh');
  } catch (error) {
    useSnackbar(extractErrorMessage(error), 'error');
  } finally {
    saving.value = false;
  }
}

/**
 * Deletes the selected panel library after confirmation.
 */
async function handleDeleteLibrary(): Promise<void> {
  if (!deletingLibrary.value) {
    return;
  }

  deleting.value = true;

  try {
    await finlistAdminApi.deleteLibrary(deletingLibrary.value.id);
    useSnackbar(t('finlistAdminLibraryDeleted'), 'success');
    deletingLibrary.value = undefined;
    emit('refresh');
  } catch (error) {
    useSnackbar(extractErrorMessage(error), 'error');
  } finally {
    deleting.value = false;
  }
}

/**
 * Starts a manual scan targeting a single library.
 */
async function handleScanLibrary(library: AdminLibrary): Promise<void> {
  try {
    await finlistAdminApi.startScan({ library_id: library.id, path: '' });
    useSnackbar(t('finlistAdminScanStarted'), 'info');
    emit('scanStarted');
  } catch (error) {
    useSnackbar(extractErrorMessage(error), 'error');
  }
}
</script>
