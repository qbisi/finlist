<template>
  <div class="uno-flex uno-flex-col uno-gap-4">
    <div class="uno-flex uno-items-center uno-justify-between">
      <div class="text-subtitle-1 font-weight-medium uno-flex uno-items-center uno-gap-2">
        <JIcon class="i-mdi:cloud-outline" />
        <span>{{ t('finlistAdminTabMounts') }}</span>
      </div>
      <VBtn
        size="small"
        variant="tonal"
        :loading="loading"
        @click="loadMounts">
        <template #prepend>
          <JIcon class="i-mdi:refresh" />
        </template>
        {{ t('finlistAdminRefresh') }}
      </VBtn>
    </div>

    <VRow
      v-if="mounts.length > 0"
      dense>
      <VCol
        v-for="mount in mounts"
        :key="mount.Name"
        cols="12"
        md="6"
        lg="4">
        <VCard
          variant="outlined"
          class="uno-h-full uno-flex uno-flex-col">
          <VCardTitle class="d-flex flex-wrap align-center justify-space-between ga-2 text-wrap overflow-visible">
            <div class="d-flex align-center ga-2 flex-1-1 uno-min-w-0">
              <JIcon
                :class="getMountIcon(mount.Type)"
                class="flex-shrink-0" />
              <span class="text-break uno-min-w-0">{{ mount.Name }}</span>
            </div>
            <VChip
              size="small"
              :color="getMountStatusColor(mount)"
              variant="tonal"
              class="flex-shrink-0">
              {{ getMountStatusLabel(mount) }}
            </VChip>
          </VCardTitle>

          <VCardSubtitle class="uno-font-mono">
            {{ mount.MountPath }}
          </VCardSubtitle>

          <VCardText class="uno-flex-1">
            <div class="uno-flex uno-flex-wrap uno-gap-1">
              <VChip
                size="x-small"
                color="primary"
                variant="tonal">
                {{ mount.Type }}
              </VChip>
              <VChip
                v-if="mount.Region"
                size="x-small"
                variant="tonal">
                {{ mount.Region }}
              </VChip>
              <VChip
                v-if="mount.CloudType"
                size="x-small"
                variant="tonal">
                {{ mount.CloudType }}
              </VChip>
              <VChip
                v-if="mount.IsSharePoint"
                size="x-small"
                color="info"
                variant="tonal">
                SharePoint
              </VChip>
            </div>
            <div
              v-if="mount.ClientID"
              class="text-caption text-medium-emphasis uno-mt-2 uno-truncate uno-font-mono"
              :title="mount.ClientID">
              Client ID: {{ mount.ClientID }}
            </div>
          </VCardText>

          <VDivider />

          <VCardActions class="uno-flex uno-justify-end uno-gap-2">
            <VBtn
              size="small"
              variant="tonal"
              :loading="clearingMount === mount.Name"
              @click="handleClearCache(mount)">
              <template #prepend>
                <JIcon class="i-mdi:cached" />
              </template>
              {{ t('finlistAdminClearCache') }}
            </VBtn>
            <VBtn
              v-if="isAuthCapable(mount)"
              size="small"
              :color="mount.Authorized ? 'secondary' : 'primary'"
              variant="elevated"
              @click="openAuthDialog(mount)">
              <template #prepend>
                <JIcon class="i-mdi:key-variant" />
              </template>
              {{ t('finlistAdminAuthorize') }}
            </VBtn>
          </VCardActions>
        </VCard>
      </VCol>
    </VRow>

    <VCard
      v-else-if="!loading"
      variant="outlined">
      <VCardText class="text-center text-medium-emphasis uno-py-8">
        {{ t('finlistAdminMountsEmpty') }}
      </VCardText>
    </VCard>

    <!-- Web Mode-1 & Fallback Token Authorization Dialog -->
    <VDialog
      :model-value="Boolean(activeMount)"
      max-width="560"
      @update:model-value="!$event && closeAuthDialog()">
      <VCard v-if="activeMount">
        <VCardTitle class="d-flex flex-wrap align-center justify-space-between ga-2 text-wrap">
          <span class="text-break uno-min-w-0">{{ t('finlistAdminAuthDialogTitle', { name: activeMount.Name }) }}</span>
          <VChip
            size="x-small"
            color="primary"
            variant="tonal"
            class="flex-shrink-0">
            {{ activeMount.Type }}
          </VChip>
        </VCardTitle>

        <VTabs
          v-model="authTab"
          density="compact"
          color="primary">
          <VTab value="web">
            {{ t('finlistAdminAuthWebTab') }}
          </VTab>
          <VTab value="manual">
            {{ t('finlistAdminAuthManualTab') }}
          </VTab>
        </VTabs>

        <VDivider />

        <VCardText>
          <VWindow v-model="authTab">
            <!-- Web Mode-1 Tab -->
            <VWindowItem value="web">
              <div class="uno-flex uno-flex-col uno-gap-4 uno-py-2">
                <!-- GDrive optional redirect URI before starting -->
                <div
                  v-if="isGdrive(activeMount) && !authSession"
                  class="uno-flex uno-flex-col uno-gap-3">
                  <VTextField
                    v-model="gdriveRedirectUri"
                    :label="t('finlistAdminAuthRedirectUri')"
                    density="compact"
                    hide-details />
                  <VBtn
                    color="primary"
                    variant="elevated"
                    :loading="startingAuth"
                    @click="startWebAuth">
                    {{ t('finlistAdminAuthStart') }}
                  </VBtn>
                </div>

                <!-- Loading indicator when starting 189pc / onedrive -->
                <div
                  v-else-if="startingAuth"
                  class="uno-flex uno-justify-center uno-py-8">
                  <VProgressCircular
                    indeterminate
                    color="primary"
                    :size="36"
                    :width="3" />
                </div>

                <!-- Active Session View -->
                <template v-else-if="authSession">
                  <!-- Status badge -->
                  <div class="uno-flex uno-items-center uno-justify-between">
                    <VChip
                      size="small"
                      :color="authStatusColor"
                      variant="tonal">
                      {{ authStatusLabel }}
                    </VChip>
                    <VBtn
                      size="x-small"
                      variant="tonal"
                      :loading="startingAuth"
                      @click="startWebAuth">
                      {{ t('finlistAdminAuthRestart') }}
                    </VBtn>
                  </div>

                  <!-- 189pc QR Code -->
                  <div
                    v-if="authSession.qr_data_url || authSession.qr_image_url"
                    class="uno-flex uno-flex-col uno-items-center uno-gap-3">
                    <div class="uno-rounded uno-bg-white uno-pa-3">
                      <img
                        :src="authSession.qr_data_url || authSession.qr_image_url"
                        alt="Cloud189 Login QR Code"
                        class="uno-block uno-h-52 uno-w-52">
                    </div>
                    <div class="text-body-2 text-center text-medium-emphasis">
                      {{ t('finlistAdminAuthQrHint') }}
                    </div>
                  </div>

                  <!-- OneDrive Device Code -->
                  <div
                    v-if="authSession.user_code || authSession.verification_uri"
                    class="uno-flex uno-flex-col uno-gap-3">
                    <div class="text-body-2 text-medium-emphasis">
                      {{ t('finlistAdminAuthDeviceHint') }}
                    </div>
                    <VSheet
                      rounded
                      border
                      class="uno-flex uno-items-center uno-justify-between uno-gap-2 uno-pa-3">
                      <span class="text-h5 font-weight-bold uno-font-mono">
                        {{ authSession.user_code }}
                      </span>
                      <VBtn
                        size="small"
                        color="primary"
                        variant="tonal"
                        @click="copyUserCode(authSession.user_code)">
                        <template #prepend>
                          <JIcon class="i-mdi:content-copy" />
                        </template>
                        {{ t('finlistAdminAuthCopyCode') }}
                      </VBtn>
                    </VSheet>
                    <VBtn
                      v-if="authSession.verification_uri"
                      color="primary"
                      variant="elevated"
                      :href="authSession.verification_uri"
                      target="_blank"
                      rel="noopener noreferrer">
                      <template #prepend>
                        <JIcon class="i-mdi:open-in-new" />
                      </template>
                      {{ t('finlistAdminAuthOpenVerification') }}
                    </VBtn>
                  </div>

                  <!-- GDrive Auth URL + Callback Paste -->
                  <div
                    v-if="authSession.auth_url"
                    class="uno-flex uno-flex-col uno-gap-3">
                    <div class="text-body-2 text-medium-emphasis">
                      {{ t('finlistAdminAuthCallbackHint') }}
                    </div>
                    <VBtn
                      color="primary"
                      variant="elevated"
                      :href="authSession.auth_url"
                      target="_blank"
                      rel="noopener noreferrer">
                      <template #prepend>
                        <JIcon class="i-mdi:open-in-new" />
                      </template>
                      {{ t('finlistAdminAuthOpenGoogle') }}
                    </VBtn>
                    <VTextarea
                      v-model="gdriveCallbackInput"
                      :label="t('finlistAdminAuthCallbackUrl')"
                      rows="3"
                      density="compact"
                      hide-details />
                    <VBtn
                      color="success"
                      variant="elevated"
                      :loading="submittingToken"
                      :disabled="!gdriveCallbackInput.trim()"
                      @click="submitGdriveCallback">
                      {{ t('finlistAdminAuthSubmitCallback') }}
                    </VBtn>
                  </div>

                  <VAlert
                    v-if="authSession.message && !authSession.error"
                    type="info"
                    variant="tonal"
                    density="compact">
                    {{ authSession.message }}
                  </VAlert>

                  <VAlert
                    v-if="authSession.error"
                    type="error"
                    variant="tonal"
                    density="compact">
                    {{ authSession.error }}
                  </VAlert>
                </template>

                <VAlert
                  v-else-if="authStartError"
                  type="error"
                  variant="tonal"
                  density="compact">
                  {{ authStartError }}
                </VAlert>
              </div>
            </VWindowItem>

            <!-- Fallback Paste Token Tab -->
            <VWindowItem value="manual">
              <div class="uno-flex uno-flex-col uno-gap-3 uno-py-2">
                <VTextarea
                  v-model="manualToken.refreshToken"
                  :label="t('finlistAdminAuthManualRefreshToken')"
                  rows="2"
                  density="compact"
                  hide-details />
                <VTextarea
                  v-model="manualToken.accessToken"
                  :label="t('finlistAdminAuthManualAccessToken')"
                  rows="2"
                  density="compact"
                  hide-details />
                <VTextField
                  v-model="manualToken.code"
                  :label="t('finlistAdminAuthManualCode')"
                  density="compact"
                  hide-details />
                <VTextField
                  v-model="manualToken.redirectUri"
                  :label="t('finlistAdminAuthManualRedirectUri')"
                  density="compact"
                  hide-details />
                <VBtn
                  color="primary"
                  variant="elevated"
                  :loading="submittingToken"
                  :disabled="!hasManualTokenInput"
                  @click="submitManualToken">
                  {{ t('finlistAdminAuthSubmitToken') }}
                </VBtn>
              </div>
            </VWindowItem>
          </VWindow>
        </VCardText>

        <VCardActions>
          <VSpacer />
          <VBtn
            variant="text"
            @click="closeAuthDialog">
            {{ t('close') }}
          </VBtn>
        </VCardActions>
      </VCard>
    </VDialog>
  </div>
</template>

<script setup lang="ts">
import { computed, onMounted, onUnmounted, reactive, ref } from 'vue';
import { useTranslation } from 'i18next-vue';
import {
  extractErrorMessage,
  finlistAdminApi,
  type AdminMount,
  type MountAuthSession
} from '#/api/finlist-admin.ts';
import { useSnackbar } from '#/composables/use-snackbar.ts';

const { t } = useTranslation();

const mounts = ref<AdminMount[]>([]);
const loading = ref(false);
const clearingMount = ref('');

const activeMount = ref<AdminMount>();
const authTab = ref<'web' | 'manual'>('web');
const authSession = ref<MountAuthSession>();
const authStartError = ref('');
const startingAuth = ref(false);
const submittingToken = ref(false);
const gdriveRedirectUri = ref('');
const gdriveCallbackInput = ref('');

const manualToken = reactive({
  refreshToken: '',
  accessToken: '',
  code: '',
  redirectUri: ''
});

const authPollTimer = ref<ReturnType<typeof setInterval>>();

const hasManualTokenInput = computed(() =>
  Boolean(
    manualToken.refreshToken.trim()
    || manualToken.accessToken.trim()
    || manualToken.code.trim()
  )
);

const normalizedStatus = computed(() => (authSession.value?.status ?? '').toLowerCase());

const authStatusColor = computed(() => {
  switch (normalizedStatus.value) {
    case 'authorized':
    case 'success':
    case 'completed': {
      return 'success';
    }
    case 'scanned':
    case 'confirming':
    case 'awaiting_callback': {
      return 'info';
    }
    case 'expired':
    case 'failed':
    case 'error': {
      return 'error';
    }
    default: {
      return 'warning';
    }
  }
});

const authStatusLabel = computed(() => {
  switch (normalizedStatus.value) {
    case 'authorized':
    case 'success':
    case 'completed': {
      return t('finlistAdminAuthStatusAuthorized');
    }
    case 'scanned':
    case 'confirming': {
      return t('finlistAdminAuthStatusScanned');
    }
    case 'awaiting_callback': {
      return t('finlistAdminAuthOpenGoogle');
    }
    case 'expired': {
      return t('finlistAdminAuthExpired');
    }
    case 'failed':
    case 'error': {
      return t('finlistAdminAuthFailed');
    }
    default: {
      return t('finlistAdminAuthStatusWaiting');
    }
  }
});

/**
 * Checks whether a mount uses an OAuth or QR provider that supports web authorization.
 */
function isAuthCapable(mount: AdminMount): boolean {
  const kind = mount.Type.toLowerCase();

  return mount.NeedsAuth || ['189pc', 'onedrive', 'gdrive'].includes(kind);
}

/**
 * Checks whether a mount is a Google Drive mount.
 */
function isGdrive(mount: AdminMount): boolean {
  return mount.Type.toLowerCase() === 'gdrive';
}

/**
 * Returns an appropriate MDI icon class for the mount driver type.
 */
function getMountIcon(type: string): string {
  switch (type.toLowerCase()) {
    case '189pc': {
      return 'i-mdi:cloud-sync-outline';
    }
    case 'onedrive': {
      return 'i-mdi:microsoft-onedrive';
    }
    case 'gdrive': {
      return 'i-mdi:google-drive';
    }
    case 'alias': {
      return 'i-mdi:link-variant';
    }
    default: {
      return 'i-mdi:harddisk';
    }
  }
}

/**
 * Determines the badge color for a mount card.
 */
function getMountStatusColor(mount: AdminMount): string {
  if (mount.Authorized) {
    return 'success';
  }

  return mount.NeedsAuth ? 'warning' : 'info';
}

/**
 * Determines the localized status label for a mount card.
 */
function getMountStatusLabel(mount: AdminMount): string {
  if (mount.Authorized) {
    return t('finlistAdminAuthorized');
  }

  return t(mount.NeedsAuth ? 'finlistAdminNeedsAuth' : 'finlistAdminNoAuthNeeded');
}

/**
 * Stops active auth session polling if running.
 */
function stopAuthPolling(): void {
  if (!authPollTimer.value) {
    return;
  }

  clearInterval(authPollTimer.value);
  authPollTimer.value = undefined;
}

/**
 * Loads all configured mounts from the backend.
 */
async function loadMounts(): Promise<void> {
  loading.value = true;

  try {
    mounts.value = await finlistAdminApi.getMounts();
  } catch (error) {
    useSnackbar(extractErrorMessage(error), 'error');
  } finally {
    loading.value = false;
  }
}

/**
 * Clears cached directory listings and direct URLs for a mount.
 */
async function handleClearCache(mount: AdminMount): Promise<void> {
  clearingMount.value = mount.Name;

  try {
    await finlistAdminApi.clearMountCache(mount.Name);
    useSnackbar(t('finlistAdminClearCacheSuccess', { name: mount.Name }), 'success');
  } catch (error) {
    useSnackbar(extractErrorMessage(error), 'error');
  } finally {
    clearingMount.value = '';
  }
}

/**
 * Opens the authorization dialog for a mount and auto-starts QR/device sessions.
 */
function openAuthDialog(mount: AdminMount): void {
  stopAuthPolling();
  activeMount.value = mount;
  authTab.value = 'web';
  authSession.value = undefined;
  authStartError.value = '';
  gdriveRedirectUri.value = '';
  gdriveCallbackInput.value = '';
  manualToken.refreshToken = '';
  manualToken.accessToken = '';
  manualToken.code = '';
  manualToken.redirectUri = '';

  if (!isGdrive(mount)) {
    void startWebAuth();
  }
}

/**
 * Closes the authorization dialog and halts polling.
 */
function closeAuthDialog(): void {
  stopAuthPolling();
  activeMount.value = undefined;
  authSession.value = undefined;
}

/**
 * Initiates a Mode-1 web authorization session for the active mount.
 */
async function startWebAuth(): Promise<void> {
  if (!activeMount.value) {
    return;
  }

  stopAuthPolling();
  startingAuth.value = true;
  authStartError.value = '';

  try {
    const session = await finlistAdminApi.startMountAuth(
      activeMount.value.Name,
      gdriveRedirectUri.value.trim() || undefined
    );

    authSession.value = session;

    if (session.session_id && !session.auth_url) {
      authPollTimer.value = setInterval(() => {
        void pollWebAuth();
      }, 1500);
    }
  } catch (error) {
    authStartError.value = extractErrorMessage(error);
  } finally {
    startingAuth.value = false;
  }
}

/**
 * Polls the backend for updates on an active QR or device-code session.
 */
async function pollWebAuth(): Promise<void> {
  if (!activeMount.value || !authSession.value?.session_id) {
    stopAuthPolling();

    return;
  }

  try {
    const updated = await finlistAdminApi.pollMountAuth(
      activeMount.value.Name,
      authSession.value.session_id
    );

    authSession.value = updated;

    const status = updated.status.toLowerCase();

    if (['authorized', 'success', 'completed'].includes(status)) {
      stopAuthPolling();
      useSnackbar(t('finlistAdminAuthSuccess'), 'success');
      await loadMounts();
    } else if (['expired', 'failed', 'error'].includes(status)) {
      stopAuthPolling();
    }
  } catch (error) {
    stopAuthPolling();
    authStartError.value = extractErrorMessage(error);
  }
}

/**
 * Extracts an OAuth code from either a pasted callback URL or raw code string.
 */
function extractCodeFromCallback(input: string): string {
  const trimmed = input.trim();

  try {
    const parsed = new URL(trimmed);
    const code = parsed.searchParams.get('code');

    if (code) {
      return code;
    }
  } catch {
    // Raw code string pasted directly
  }

  return trimmed;
}

/**
 * Exchanges a pasted Google Drive callback URL or code via POST /token.
 */
async function submitGdriveCallback(): Promise<void> {
  if (!activeMount.value) {
    return;
  }

  submittingToken.value = true;

  try {
    const code = extractCodeFromCallback(gdriveCallbackInput.value);
    const redirectUri = (authSession.value?.redirect_uri ?? '').trim() || gdriveRedirectUri.value.trim();

    await finlistAdminApi.submitMountToken(activeMount.value.Name, {
      Code: code,
      RedirectURI: redirectUri || undefined
    });
    useSnackbar(t('finlistAdminAuthSuccess'), 'success');
    await loadMounts();
    closeAuthDialog();
  } catch (error) {
    useSnackbar(extractErrorMessage(error), 'error');
  } finally {
    submittingToken.value = false;
  }
}

/**
 * Submits manually pasted OAuth credentials via POST /token.
 */
async function submitManualToken(): Promise<void> {
  if (!activeMount.value) {
    return;
  }

  submittingToken.value = true;

  try {
    await finlistAdminApi.submitMountToken(activeMount.value.Name, {
      RefreshToken: manualToken.refreshToken.trim() || undefined,
      AccessToken: manualToken.accessToken.trim() || undefined,
      Code: manualToken.code.trim() || undefined,
      RedirectURI: manualToken.redirectUri.trim() || undefined
    });
    useSnackbar(t('finlistAdminAuthSuccess'), 'success');
    await loadMounts();
    closeAuthDialog();
  } catch (error) {
    useSnackbar(extractErrorMessage(error), 'error');
  } finally {
    submittingToken.value = false;
  }
}

/**
 * Copies the OneDrive device code to the system clipboard.
 */
async function copyUserCode(code: string): Promise<void> {
  try {
    await navigator.clipboard.writeText(code);
    useSnackbar(t('finlistAdminAuthCodeCopied'), 'success');
  } catch (error) {
    useSnackbar(extractErrorMessage(error), 'error');
  }
}

onMounted(() => {
  void loadMounts();
});

onUnmounted(() => {
  stopAuthPolling();
});

defineExpose({ loadMounts });
</script>
