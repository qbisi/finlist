<template>
  <template v-if="mediaElementType">
    <Teleport
      :to="videoContainerRef"
      :disabled="!videoContainerRef"
      defer>
      <div class="uno-relative">
        <Component
          :is="mediaElementType"
          v-show="playbackManager.isVideo.value && videoContainerRef"
          ref="mediaElementRef"
          :poster="String(posterUrl)"
          :crossorigin="mediaElementType === 'audio' ? 'anonymous' : undefined"
          autoplay
          playsinline
          :loop="playbackManager.isRepeatingOnce.value"
          :class="{
            'uno-object-fill uno-w-screen': playerElement.state.value.isStretched,
            'uno-h-full uno-max-h-100vh': playbackManager.isVideo.value
          }"
          @loadeddata="onLoadedData"
          @error="onMediaError">
          <template v-if="!playerElement.useCustomSubtitleTrack.value">
            <track
              v-for="sub in playerElement.currentItemVttParsedSubtitleTracks.value"
              :key="`${playbackManager.currentSourceUrl.value}-${sub.srcIndex}`"
              kind="subtitles"
              :label="sub.label"
              :srclang="sub.srcLang"
              :src="sub.src">
          </template>
        </Component>
        <SubtitleTrack
          v-if="playerElement.useCustomSubtitleTrack.value && playerElement.currentExternalSubtitleTrack.value?.parsed" />
      </div>
    </Teleport>
  </template>
</template>

<script setup lang="ts">
import { useClipboard } from '@vueuse/core';
import { computed, nextTick, onScopeDispose, watch } from 'vue';
import { useTranslation } from 'i18next-vue';
import { isNil } from '@jellyfin-vue/shared/validation';
import { PromiseQueue } from '@jellyfin-vue/shared/promises';
import { useSnackbar } from '#/composables/use-snackbar.ts';
import {
  mediaElementRef,
  mediaWebAudio
} from '#/store/index.ts';
import { playbackManager } from '#/store/playback-manager.ts';
import { playerElement, videoContainerRef } from '#/store/player-element.ts';
import { getImageInfo } from '#/utils/images.ts';

const { t } = useTranslation();
const clipboard = useClipboard();
const webAudioQueue = new PromiseQueue();

const mediaElementType = computed<'audio' | 'video' | undefined>(() => {
  if (playbackManager.isAudio.value) {
    return 'audio';
  }

  if (playbackManager.isVideo.value) {
    return 'video';
  }
});

const posterUrl = computed(() =>
  !isNil(playbackManager.currentItem.value)
  && playbackManager.isVideo.value
    ? getImageInfo(playbackManager.currentItem.value, {
      preferBackdrop: true
    }).url
    : undefined
);

/**
 * Suspends WebAudio when no playback is in place
 */
async function detachWebAudio(): Promise<void> {
  const { context, sourceNode } = mediaWebAudio;

  if (context.value) {
    if (sourceNode.value) {
      sourceNode.value.disconnect();
      sourceNode.value = undefined;
    }

    await context.value.close();
    context.value = undefined;
  }
}

/**
 * Resumes WebAudio when playback is in place
 */
async function attachWebAudio(el: HTMLMediaElement): Promise<void> {
  const { context, sourceNode } = mediaWebAudio;

  context.value = new AudioContext();
  sourceNode.value = context.value.createMediaElementSource(el);
  await context.value.resume();
  sourceNode.value.connect(context.value.destination);
}

/**
 * Copies a direct-play stream URL to the clipboard for external players.
 */
async function copyStreamUrl(url: string): Promise<void> {
  if (!clipboard.isSupported.value) {
    useSnackbar(t('clipboardUnsupported'), 'error');

    return;
  }

  try {
    await clipboard.copy(url);
    useSnackbar(t('clipboardSuccess'), 'success');
  } catch {
    useSnackbar(t('clipboardUnsupported'), 'error');
  }
}

/**
 * Called by the media element when the playback is ready
 */
async function onLoadedData(): Promise<void> {
  if (!playbackManager.isVideo.value) {
    return;
  }

  if (mediaElementRef.value) {
    /**
     * Makes the resume start from the correct time
     */
    mediaElementRef.value.currentTime = playbackManager.currentTime.value;
  }

  await playerElement.applyCurrentSubtitle();
}

/**
 * Handles HTMLMediaElement playback errors in Pure Direct Play mode (no backend transcoding).
 */
function onMediaError(): void {
  const el = mediaElementRef.value;
  const failedUrl = playbackManager.currentSourceUrl.value;

  if (!el?.getAttribute('src') || !failedUrl) {
    return;
  }

  const mediaError = el.error;

  if (!mediaError || mediaError.code === MediaError.MEDIA_ERR_ABORTED) {
    return;
  }

  const snackbarOptions = {
    actionLabel: t('copyStreamURL'),
    onAction: () => {
      void copyStreamUrl(failedUrl);
    },
    timeout: 12_000
  };

  if (
    mediaError.code === MediaError.MEDIA_ERR_SRC_NOT_SUPPORTED
    || mediaError.code === MediaError.MEDIA_ERR_DECODE
  ) {
    playbackManager.stop();
    useSnackbar(t('unsupportedDirectPlayFormat'), 'error', snackbarOptions);
  } else if (mediaError.code === MediaError.MEDIA_ERR_NETWORK) {
    useSnackbar(t('networkError'), 'error', snackbarOptions);
  } else {
    playbackManager.stop();
    useSnackbar(t('cantPlayItem'), 'error', snackbarOptions);
  }
}

watch(mediaElementRef, () => {
  void webAudioQueue.add(() => detachWebAudio());

  if (mediaElementRef.value && playbackManager.isAudio.value) {
    void webAudioQueue.add(() => attachWebAudio(mediaElementRef.value!));
  }
});

watch(playbackManager.currentSourceUrl,
  async (newUrl) => {
    /**
     * Ensure element is mounted before setting the source.
     */
    await nextTick();

    if (!mediaElementRef.value) {
      return;
    }

    if (!newUrl) {
      mediaElementRef.value.removeAttribute('src');
      mediaElementRef.value.load();

      return;
    }

    mediaElementRef.value.src = newUrl;
  }
);

onScopeDispose(() => {
  void detachWebAudio();
});
</script>
