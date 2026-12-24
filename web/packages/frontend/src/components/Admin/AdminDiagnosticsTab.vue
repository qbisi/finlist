<template>
  <div class="uno-flex uno-flex-col uno-gap-4">
    <!-- HTTP Compat Diagnostics Logs Card -->
    <VCard variant="outlined">
      <VCardTitle class="uno-flex uno-flex-wrap uno-items-center uno-justify-between uno-gap-2">
        <div class="uno-flex uno-items-center uno-gap-2">
          <JIcon class="i-mdi:bug-outline" />
          <span>{{ t('finlistAdminHttpCompatLogs') }}</span>
          <VChip
            size="x-small"
            variant="tonal">
            {{ logs.length }}
          </VChip>
        </div>
        <div class="uno-flex uno-items-center uno-gap-3">
          <VSwitch
            v-model="autoRefresh"
            :label="t('finlistAdminAutoRefresh')"
            density="compact"
            color="primary"
            hide-details />
          <VBtn
            size="small"
            variant="tonal"
            :loading="loadingLogs"
            @click="loadLogs">
            <template #prepend>
              <JIcon class="i-mdi:refresh" />
            </template>
            {{ t('finlistAdminRefresh') }}
          </VBtn>
        </div>
      </VCardTitle>

      <VCardText class="uno-flex uno-flex-col uno-gap-3">
        <VRow
          dense
          align="center">
          <VCol
            cols="6"
            sm="4"
            md="3">
            <VSelect
              v-model="statusFilter"
              :items="statusFilterOptions"
              :label="t('finlistAdminStatusFilter')"
              density="compact"
              hide-details
              @update:model-value="loadLogs" />
          </VCol>
          <VCol
            cols="6"
            sm="4"
            md="4">
            <VTextField
              v-model="clientFilter"
              :label="t('finlistAdminClientFilter')"
              density="compact"
              hide-details
              clearable
              @keyup.enter="loadLogs"
              @click:clear="clientFilter = ''; loadLogs()" />
          </VCol>
          <VCol
            cols="6"
            sm="4"
            md="2">
            <VSelect
              v-model="logLimit"
              :items="[50, 100, 200, 300]"
              :label="t('finlistAdminLimit')"
              density="compact"
              hide-details
              @update:model-value="loadLogs" />
          </VCol>
          <VCol
            cols="6"
            sm="12"
            md="3"
            class="text-right">
            <VBtn
              color="primary"
              variant="tonal"
              size="small"
              @click="loadLogs">
              {{ t('filter') }}
            </VBtn>
          </VCol>
        </VRow>

        <VTable
          v-if="logs.length > 0"
          density="compact">
          <thead>
            <tr>
              <th>{{ t('finlistAdminTime') }}</th>
              <th>{{ t('finlistAdminStatus') }}</th>
              <th>{{ t('finlistAdminMethod') }}</th>
              <th>{{ t('finlistAdminPath') }}</th>
              <th>{{ t('finlistAdminQuery') }}</th>
              <th>{{ t('finlistAdminClientName') }}</th>
              <th>{{ t('finlistAdminRemoteAddr') }}</th>
            </tr>
          </thead>
          <tbody>
            <tr
              v-for="(entry, idx) in logs"
              :key="`${entry.time}-${idx}`">
              <td class="text-caption uno-whitespace-nowrap">
                {{ formatTimestamp(entry.time) }}
              </td>
              <td>
                <VChip
                  size="x-small"
                  :color="entry.status >= 500 ? 'error' : 'warning'"
                  variant="tonal">
                  {{ entry.status }}
                </VChip>
              </td>
              <td class="text-caption uno-font-mono">
                {{ entry.method }}
              </td>
              <td class="text-caption uno-font-mono">
                {{ entry.path }}
              </td>
              <td class="text-caption text-medium-emphasis uno-font-mono">
                {{ entry.query || '—' }}
              </td>
              <td class="text-caption">
                <div>{{ entry.client || '—' }}</div>
                <div
                  v-if="entry.device"
                  class="text-medium-emphasis">
                  {{ entry.device }}
                </div>
              </td>
              <td class="text-caption uno-font-mono">
                {{ entry.remote_addr || '—' }}
              </td>
            </tr>
          </tbody>
        </VTable>

        <div
          v-else-if="!loadingLogs"
          class="text-body-2 text-medium-emphasis text-center uno-py-6">
          {{ t('finlistAdminNoLogs') }}
        </div>
      </VCardText>
    </VCard>

    <!-- Active Device Sessions Card -->
    <VCard variant="outlined">
      <VCardTitle class="uno-flex uno-items-center uno-justify-between">
        <div class="uno-flex uno-items-center uno-gap-2">
          <JIcon class="i-mdi:devices" />
          <span>{{ t('finlistAdminSessions') }}</span>
          <VChip
            size="x-small"
            variant="tonal">
            {{ sessions.length }}
          </VChip>
        </div>
        <VBtn
          size="small"
          variant="tonal"
          :loading="loadingSessions"
          @click="loadSessions">
          <template #prepend>
            <JIcon class="i-mdi:refresh" />
          </template>
          {{ t('finlistAdminRefresh') }}
        </VBtn>
      </VCardTitle>

      <VCardText>
        <VTable
          v-if="sessions.length > 0"
          density="comfortable">
          <thead>
            <tr>
              <th>{{ t('finlistAdminClientName') }}</th>
              <th>{{ t('finlistAdminDevice') }}</th>
              <th>{{ t('finlistAdminTokenPrefix') }}</th>
              <th>{{ t('finlistAdminLastActivity') }}</th>
              <th>{{ t('finlistAdminCreatedAt') }}</th>
              <th class="text-right">
                {{ t('finlistAdminActions') }}
              </th>
            </tr>
          </thead>
          <tbody>
            <tr
              v-for="session in sessions"
              :key="session.token_prefix">
              <td>
                <span class="font-weight-medium">{{ session.client_name || '—' }}</span>
                <span
                  v-if="session.client_version"
                  class="text-caption text-medium-emphasis uno-ml-1">
                  {{ session.client_version }}
                </span>
              </td>
              <td>
                <div>{{ session.device_name || '—' }}</div>
                <div class="text-caption text-medium-emphasis uno-font-mono">
                  {{ session.device_id }}
                </div>
              </td>
              <td class="text-caption uno-font-mono">
                {{ session.token_prefix }}
              </td>
              <td class="text-caption uno-whitespace-nowrap">
                {{ formatTimestamp(session.last_activity) }}
              </td>
              <td class="text-caption uno-whitespace-nowrap">
                {{ formatTimestamp(session.created_at) }}
              </td>
              <td class="text-right">
                <VBtn
                  size="x-small"
                  color="error"
                  variant="tonal"
                  @click="revokingSession = session">
                  {{ t('finlistAdminRevoke') }}
                </VBtn>
              </td>
            </tr>
          </tbody>
        </VTable>

        <div
          v-else-if="!loadingSessions"
          class="text-body-2 text-medium-emphasis text-center uno-py-6">
          {{ t('finlistAdminNoSessions') }}
        </div>
      </VCardText>
    </VCard>

    <!-- Revoke Session Confirmation Dialog -->
    <VDialog
      :model-value="Boolean(revokingSession)"
      max-width="460"
      @update:model-value="!$event && (revokingSession = undefined)">
      <VCard v-if="revokingSession">
        <VCardTitle>{{ t('finlistAdminRevoke') }}</VCardTitle>
        <VCardText>
          {{
            t('finlistAdminRevokeConfirm', {
              prefix: revokingSession.token_prefix,
              client: revokingSession.client_name || 'Unknown',
              device: revokingSession.device_name || revokingSession.device_id
            })
          }}
        </VCardText>
        <VCardActions>
          <VSpacer />
          <VBtn
            variant="text"
            @click="revokingSession = undefined">
            {{ t('cancel') }}
          </VBtn>
          <VBtn
            color="error"
            variant="elevated"
            :loading="revoking"
            @click="handleRevokeSession">
            {{ t('finlistAdminRevoke') }}
          </VBtn>
        </VCardActions>
      </VCard>
    </VDialog>
  </div>
</template>

<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref, watch } from 'vue';
import { useTranslation } from 'i18next-vue';
import {
  extractErrorMessage,
  finlistAdminApi,
  formatTimestamp,
  safeTrim,
  type AdminSession,
  type DiagnosticLogEntry
} from '#/api/finlist-admin.ts';
import { useSnackbar } from '#/composables/use-snackbar.ts';

const { t } = useTranslation();

const logs = ref<DiagnosticLogEntry[]>([]);
const sessions = ref<AdminSession[]>([]);
const loadingLogs = ref(false);
const loadingSessions = ref(false);
const revoking = ref(false);
const revokingSession = ref<AdminSession>();

const statusFilter = ref('');
const clientFilter = ref('');
const logLimit = ref(200);
const autoRefresh = ref(false);
const refreshTimer = ref<ReturnType<typeof setInterval>>();

const statusFilterOptions = computed(() => [
  { title: t('finlistAdminFilterAll'), value: '' },
  { title: '4xx', value: '4xx' },
  { title: '5xx', value: '5xx' },
  { title: '400', value: '400' },
  { title: '401', value: '401' },
  { title: '404', value: '404' },
  { title: '500', value: '500' }
]);

/**
 * Fetches sanitized HTTP compat error logs matching current filter controls.
 */
async function loadLogs(): Promise<void> {
  loadingLogs.value = true;

  try {
    logs.value = await finlistAdminApi.getDiagnosticLogs({
      status: statusFilter.value,
      client: safeTrim(clientFilter.value),
      limit: logLimit.value
    });
  } catch (error) {
    useSnackbar(extractErrorMessage(error), 'error');
  } finally {
    loadingLogs.value = false;
  }
}

/**
 * Fetches currently active device sessions.
 */
async function loadSessions(): Promise<void> {
  loadingSessions.value = true;

  try {
    sessions.value = await finlistAdminApi.getSessions();
  } catch (error) {
    useSnackbar(extractErrorMessage(error), 'error');
  } finally {
    loadingSessions.value = false;
  }
}

/**
 * Revokes the selected device session after confirmation.
 */
async function handleRevokeSession(): Promise<void> {
  if (!revokingSession.value) {
    return;
  }

  revoking.value = true;

  try {
    await finlistAdminApi.revokeSession(revokingSession.value.token_prefix);
    useSnackbar(t('finlistAdminRevokeSuccess'), 'success');
    revokingSession.value = undefined;
    await loadSessions();
  } catch (error) {
    useSnackbar(extractErrorMessage(error), 'error');
  } finally {
    revoking.value = false;
  }
}

/**
 * Clears the optional live diagnostics refresh interval.
 */
function clearRefreshTimer(): void {
  if (!refreshTimer.value) {
    return;
  }

  clearInterval(refreshTimer.value);
  refreshTimer.value = undefined;
}

watch(autoRefresh, (enabled) => {
  clearRefreshTimer();

  if (enabled) {
    refreshTimer.value = setInterval(() => {
      void loadLogs();
    }, 5000);
  }
});

onMounted(() => {
  void Promise.all([loadLogs(), loadSessions()]);
});

onUnmounted(() => {
  clearRefreshTimer();
});

defineExpose({ loadLogs, loadSessions });
</script>
