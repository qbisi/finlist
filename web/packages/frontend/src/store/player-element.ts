/**
 * This store handles the state of the local player.
 *
 * In the other part, playbackManager is suited to handle the playback state in
 * an agnostic way, regardless of where the media is being played (remotely or locally)
 */
import ASSSUB from 'assjs';
import { PgsRenderer } from 'libpgs';
import pgssubWorker from 'libpgs/dist/libpgs.worker.js?url';
import { computed, nextTick, shallowRef, watch } from 'vue';
import { SubtitleDeliveryMethod } from '@jellyfin/sdk/lib/generated-client/models/subtitle-delivery-method';
import { computedAsync, useFullscreen } from '@vueuse/core';
import { MediaStreamType } from '@jellyfin/sdk/lib/generated-client';
import { isNil, sealed } from '@jellyfin-vue/shared/validation';
import { playbackManager } from './playback-manager.ts';
import { mediaElementRef } from '#/store/index.ts';
import { CommonStore } from '#/store/super/common-store.ts';
import { router } from '#/plugins/router/index.ts';
import { remote } from '#/plugins/remote/index.ts';
import type { ParsedSubtitleTrack } from '#/plugins/workers/generic/subtitles.ts';
import { runGenericWorkerFunc } from '#/plugins/workers/index.ts';
import { subtitleSettings } from '#/store/settings/subtitle.ts';

/**
 * == INTERFACES AND TYPES ==
 */
/**
 * TODO: Provide option for the user to select if subtitles should be rendered by the browser or transcoded in server
 * That option must take into account if transcoding is enabled in server (and user has permission to use it as well)
 */
interface SubtitleExternalTrack extends PlaybackExternalTrack {
  parsed?: ParsedSubtitleTrack;
}
interface PlayerElementState {
  isStretched: boolean;
  currentExternalSubtitleTrack?: SubtitleExternalTrack;
}
interface PlaybackTrack {
  label: string;
  src?: string;
  srcLang?: string;
  srcIndex: number;
  type: SubtitleDeliveryMethod;
  codec?: string;
}

export interface PlaybackExternalTrack extends PlaybackTrack {
  src: string;
  codec: string;
}

export const videoContainerRef = shallowRef<HTMLDivElement>();

/**
 * == CLASS CONSTRUCTOR ==
 */
@sealed
class PlayerElementStore extends CommonStore<PlayerElementState, 'isStretched' | 'currentExternalSubtitleTrack'> {
  /**
   * == NON REACTIVE STATE ==
   * Reactive state is defined in the super() constructor
   */
  private readonly _fullscreenVideoRoute = '/playback/video';
  private readonly _cleanups = new Set<() => void>();
  private _asssub: ASSSUB | undefined;
  private _pgssub: PgsRenderer | undefined;

  private readonly _buildSubtitleUrl = (deliveryUrl: string | null | undefined): string | undefined => {
    if (!remote.sdk.api?.basePath || !deliveryUrl) {
      return;
    }

    const baseUrl = `${remote.sdk.api.basePath}${deliveryUrl}`;
    const token = remote.auth.currentUserToken.value;

    if (!token || baseUrl.includes('api_key=')) {
      return baseUrl;
    }

    const separator = baseUrl.includes('?') ? '&' : '?';

    return `${baseUrl}${separator}api_key=${encodeURIComponent(token)}`;
  };

  /**
   * Logic for applying custom subtitle track.
   *
   * Returns false if subtitle delivery method isn't external
   * or if device is iOS/Android without Fullscreen API.
   */
  public readonly useCustomSubtitleTrack = computed(() =>
    !isNil(playbackManager.currentSubtitleTrack.value)
    && subtitleSettings.state.value.enabled
    && playbackManager.currentSubtitleTrack.value.DeliveryMethod === SubtitleDeliveryMethod.External
    /**
     * If useFullscreen isn't supported we can assume the media player is Safari iOS
     * in this case we wouldn't apply a custom subtitle track, since it cannot
     * be rendered in Safari iOS's fullscreen element
     */
    && useFullscreen().isSupported.value
  );

  public readonly currentItemParsedSubtitleTracks = computed(() =>
    playbackManager.currentPlaybackMediaSource.value?.MediaStreams?.filter(
      sub =>
        sub.Type === MediaStreamType.Subtitle
        && (sub.DeliveryMethod === SubtitleDeliveryMethod.Encode
          || sub.DeliveryMethod === SubtitleDeliveryMethod.External)
    )
      .map(
        (stream, index) => ({
          ...stream,
          srcIndex: stream.Index ?? index
        })
      )
      .map(sub => ({
        label: sub.DisplayTitle ?? 'Undefined',
        src:
          sub.DeliveryMethod === SubtitleDeliveryMethod.External
            ? this._buildSubtitleUrl(sub.DeliveryUrl)
            : undefined,
        srcLang: sub.Language ?? undefined,
        type: sub.DeliveryMethod ?? SubtitleDeliveryMethod.Drop,
        srcIndex: sub.srcIndex,
        codec: sub.Codec?.toLowerCase()
      }))
  );

  /**
   * Filters the external subtitle tracks
   */
  public readonly currentItemExternalParsedSubtitleTracks = computed<PlaybackExternalTrack[] | undefined>(() =>
    this.currentItemParsedSubtitleTracks.value
      ?.filter(sub => !isNil(sub.codec) && !isNil(sub.src))
      .map(sub => ({
        ...sub,
        src: sub.src!,
        codec: sub.codec!
      }))
  );

  public readonly currentItemVttParsedSubtitleTracks = computed(() =>
    this.currentItemExternalParsedSubtitleTracks.value?.filter(
      sub =>
        sub.codec === 'vtt'
        || sub.codec === 'srt'
        || sub.codec === 'subrip'
    )
  );

  public readonly currentItemAssParsedSubtitleTracks = computed(() =>
    this.currentItemExternalParsedSubtitleTracks.value?.filter(
      sub =>
        sub.codec === 'ass'
        || sub.codec === 'ssa'
    )
  );

  public readonly currentItemPgsParsedSubtitleTracks = computed(() =>
    this.currentItemExternalParsedSubtitleTracks.value?.filter(
      sub => sub.codec === 'pgssub'
    )
  );

  private readonly _usingVtt = computed(() =>
    this.currentItemVttParsedSubtitleTracks.value?.some(s => s.srcIndex === playbackManager.currentSubtitleTrack.value?.Index)
  );

  private readonly _usingAss = computed(() =>
    this.currentItemAssParsedSubtitleTracks.value?.some(s => s.srcIndex === playbackManager.currentSubtitleTrack.value?.Index)
  );

  private readonly _usingPgs = computed(() =>
    this.currentItemPgsParsedSubtitleTracks.value?.some(s => s.srcIndex === playbackManager.currentSubtitleTrack.value?.Index)
  );

  public readonly currentExternalSubtitleTrack = computedAsync<SubtitleExternalTrack | undefined>(async () => {
    const el = this.currentItemExternalParsedSubtitleTracks.value?.find(
      sub => sub.srcIndex === playbackManager.currentSubtitleTrack.value?.Index
    );

    if (!el) {
      return;
    }

    const track: SubtitleExternalTrack = { ...el };

    if (this.useCustomSubtitleTrack.value && this._usingVtt.value) {
      track.parsed = await runGenericWorkerFunc('parseVttFile')(track.src);
    }

    return track;
  });

  /**
   * == ACTIONS ==
   */
  public readonly toggleFullscreenVideoPlayer = async (): Promise<void> => {
    if (router.currentRoute.value.fullPath === this._fullscreenVideoRoute) {
      router.back();
    } else {
      await router.push(this._fullscreenVideoRoute);
    }
  };

  private readonly _fetchSubtitleTrack = async (trackSrc: string) => {
    const axios = remote.sdk.api?.axiosInstance;

    return {
      [trackSrc]: (await axios!.get<string>(trackSrc, { responseType: 'text' })).data
    };
  };

  /**
   * Applies SSA (SubStation Alpha) subtitles to the media element.
   */
  private readonly _applySsaSubtitles = async (): Promise<void> => {
    if (!(mediaElementRef.value
      && this.currentExternalSubtitleTrack.value
      && (mediaElementRef.value instanceof HTMLVideoElement))) {
      return;
    }

    this._clear();

    const trackSrc = this.currentExternalSubtitleTrack.value.src;
    const subtitleTrackPayload = await this._fetchSubtitleTrack(trackSrc);

    if (subtitleTrackPayload[trackSrc]) {
      /**
       * video_width works better with ultrawide monitors
       */
      this._asssub = new ASSSUB(
        subtitleTrackPayload[trackSrc],
        mediaElementRef.value,
        { resampling: 'video_width' }
      );

      this._cleanups.add(() => {
        this._asssub?.destroy();
        this._asssub = undefined;
      });
    }
  };

  private readonly _applyPgsSubtitles = (): void => {
    const trackSrc = this.currentExternalSubtitleTrack.value?.src;

    if (trackSrc) {
      if (
        !this._pgssub
        && mediaElementRef.value instanceof HTMLVideoElement
        && this.currentExternalSubtitleTrack.value
      ) {
        this._pgssub = new PgsRenderer({
          video: mediaElementRef.value,
          subUrl: trackSrc,
          workerUrl: pgssubWorker
        });

        this._cleanups.add(() => {
          this._pgssub?.dispose();
          this._pgssub = undefined;
        });
      } else if (this._pgssub) {
        this._pgssub.loadFromUrl(trackSrc);
      }
    }
  };

  /**
   * Applies VTT (WebVTT) subtitles to the media element.
   */
  private readonly _applyVttSubtitles = () => {
    if (!(mediaElementRef.value
      && this.currentExternalSubtitleTrack.value)) {
      return;
    }

    const subtitleTrack = this.currentExternalSubtitleTrack.value;
    const vttTrackIndex = this.currentItemVttParsedSubtitleTracks.value?.findIndex(
      sub => sub.srcIndex === subtitleTrack.srcIndex
    ) ?? -1;

    /**
     * Check if client is able to display custom subtitle track
     * otherwise show native same-origin subtitle track
     */
    if (
      !this.useCustomSubtitleTrack.value
      && vttTrackIndex >= 0
      && !isNil(mediaElementRef.value.textTracks[vttTrackIndex])
    ) {
      mediaElementRef.value.textTracks[vttTrackIndex].mode = 'showing';
    }
  };

  /**
   * Applies the current subtitle from the playbackManager store
   *
   * It first disables all the VTT and SSA subtitles
   * then filters the streams by codec and passes
   * to the function to apply that codec
   */
  public readonly applyCurrentSubtitle = async (): Promise<void> => {
    if (!mediaElementRef.value) {
      return;
    }

    /**
     * Clear VTT and SSA subs first
     */
    for (const textTrack of mediaElementRef.value.textTracks) {
      if (textTrack.mode !== 'disabled') {
        textTrack.mode = 'disabled';
      }
    }

    this._clear();

    await nextTick();

    /**
     * If selected external track exists,
     * check which subtitle codec is being used and apply
     */
    if (this.currentExternalSubtitleTrack.value) {
      if (this._usingPgs.value) {
        this._applyPgsSubtitles();
      } else if (this._usingVtt.value) {
        this._applyVttSubtitles();
      } else if (this._usingAss.value) {
        await this._applySsaSubtitles();
      }
    }
  };

  /**
   * Disposes all the subtitle resources
   */
  private readonly _clear = () => {
    for (const func of this._cleanups) {
      func();
    }

    this._cleanups.clear();
  };

  public constructor() {
    super({
      storeKey: 'playerElement',
      defaultState: () => ({
        isStretched: false
      }),
      resetOnLogout: true
    });

    /**
     * * Move user to the fullscreen page when starting video playback by default
     * * Move user out of the fullscreen pages when playback is over
     */
    watch(playbackManager.isVideo,
      async () => {
        await this.toggleFullscreenVideoPlayer();
      }
    );

    /**
     * We need to destroy ASS/PGS renderers so the canvas can be recreated in the other view
     */
    watch(videoContainerRef, () => {
      if (!videoContainerRef.value) {
        this._clear();
      }
    }, { flush: 'sync' });

    watch([playbackManager.currentSubtitleTrack, this.currentExternalSubtitleTrack, videoContainerRef], async (newVal) => {
      if (newVal[2]) {
        await this.applyCurrentSubtitle();
      }
    }, { flush: 'post' });
  }
}

export const playerElement = new PlayerElementStore();
