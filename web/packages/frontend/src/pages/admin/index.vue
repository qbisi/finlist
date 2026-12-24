<template>
  <VContainer
    fluid
    class="uno-mx-auto uno-max-w-7xl uno-py-4">
    <!-- Header -->
    <div class="uno-mb-4 uno-flex uno-flex-wrap uno-items-center uno-justify-between uno-gap-3">
      <div>
        <h1 class="text-h4 font-weight-bold uno-flex uno-items-center uno-gap-2">
          <JIcon class="i-mdi:tune-variant text-primary" />
          <span>{{ t('finlistAdminTitle') }}</span>
        </h1>
        <div class="text-body-2 text-medium-emphasis">
          {{ t('finlistAdminDescription') }}
        </div>
      </div>

      <div class="uno-flex uno-items-center uno-gap-2">
        <VChip
          v-if="liveScan?.running"
          color="primary"
          variant="tonal"
          class="uno-cursor-pointer"
          @click="activeTab = 'overview'">
          <template #prepend>
            <VProgressCircular
              indeterminate
              :size="16"
              :width="2"
              class="uno-mr-2" />
          </template>
          {{ t('finlistAdminScanRunning') }} ({{ liveScan.scanned_files }})
        </VChip>
      </div>
    </div>

    <!-- Navigation Tabs -->
    <VCard
      variant="outlined"
      class="uno-mb-4">
      <VTabs
        v-model="activeTab"
        color="primary"
        density="comfortable"
        show-arrows>
        <VTab
          value="overview"
          class="admin-tab px-3 text-none">
          <JIcon class="i-mdi:view-dashboard-outline uno-mr-1.5" />
          {{ t('finlistAdminTabOverview') }}
        </VTab>
        <VTab
          value="libraries"
          class="admin-tab px-3 text-none">
          <JIcon class="i-mdi:folder-multiple-outline uno-mr-1.5" />
          {{ t('finlistAdminTabLibraries') }}
        </VTab>
        <VTab
          value="mounts"
          class="admin-tab px-3 text-none">
          <JIcon class="i-mdi:cloud-outline uno-mr-1.5" />
          {{ t('finlistAdminTabMounts') }}
        </VTab>
        <VTab
          value="media"
          class="admin-tab px-3 text-none">
          <JIcon class="i-mdi:filmstrip-box-multiple uno-mr-1.5" />
          {{ t('finlistAdminTabMedia') }}
        </VTab>
        <VTab
          value="diagnostics"
          class="admin-tab px-3 text-none">
          <JIcon class="i-mdi:stethoscope uno-mr-1.5" />
          {{ t('finlistAdminTabDiagnostics') }}
        </VTab>
      </VTabs>
    </VCard>

    <!-- Tab Panels -->
    <VWindow
      v-model="activeTab"
      :touch="false">
      <VWindowItem value="overview">
        <AdminOverviewTab
          ref="overviewRef"
          :libraries="libraries"
          @navigate-media="handleNavigateMedia"
          @scan-status-change="liveScan = $event" />
      </VWindowItem>

      <VWindowItem value="libraries">
        <AdminLibrariesTab
          :libraries="libraries"
          :loading="loadingLibraries"
          @refresh="loadLibraries"
          @scan-started="handleScanStartedFromLibraries" />
      </VWindowItem>

      <VWindowItem value="mounts">
        <AdminMountsTab />
      </VWindowItem>

      <VWindowItem value="media">
        <AdminMediaTab
          ref="mediaRef"
          :libraries="libraries" />
      </VWindowItem>

      <VWindowItem value="diagnostics">
        <AdminDiagnosticsTab />
      </VWindowItem>
    </VWindow>
  </VContainer>
</template>

<script setup lang="ts">
import { nextTick, onMounted, ref } from 'vue';
import { useTranslation } from 'i18next-vue';
import {
  extractErrorMessage,
  finlistAdminApi,
  type AdminLibrary,
  type MediaFilterType,
  type ScanStatus
} from '#/api/finlist-admin.ts';
import type AdminMediaTab from '#/components/Admin/AdminMediaTab.vue';
import type AdminOverviewTab from '#/components/Admin/AdminOverviewTab.vue';
import { usePageTitle } from '#/composables/page-title.ts';
import { useSnackbar } from '#/composables/use-snackbar.ts';

definePage({
  meta: {
    admin: true,
    layout: {
      transition: {}
    }
  }
});

const { t } = useTranslation();

usePageTitle(() => t('finlistAdminTitle'));

const activeTab = ref<'overview' | 'libraries' | 'mounts' | 'media' | 'diagnostics'>('overview');
const libraries = ref<AdminLibrary[]>([]);
const loadingLibraries = ref(false);
const liveScan = ref<ScanStatus>();

const overviewRef = ref<InstanceType<typeof AdminOverviewTab>>();
const mediaRef = ref<InstanceType<typeof AdminMediaTab>>();

/**
 * Loads the shared list of configured and panel-managed libraries.
 */
async function loadLibraries(): Promise<void> {
  loadingLibraries.value = true;

  try {
    libraries.value = await finlistAdminApi.getLibraries();
  } catch (error) {
    useSnackbar(extractErrorMessage(error), 'error');
  } finally {
    loadingLibraries.value = false;
  }
}

/**
 * Switches to the Media Curation tab with the requested problem filter active.
 */
async function handleNavigateMedia(filter: MediaFilterType): Promise<void> {
  activeTab.value = 'media';
  await nextTick();
  mediaRef.value?.applyFilter(filter);
}

/**
 * Switches back to Overview and refreshes scan status when a library scan starts.
 */
async function handleScanStartedFromLibraries(): Promise<void> {
  activeTab.value = 'overview';
  await nextTick();
  await overviewRef.value?.refreshAll();
}

onMounted(() => {
  void loadLibraries();
});
</script>

<style scoped>
.admin-tab {
  min-width: 0;
  letter-spacing: normal;
}
</style>
