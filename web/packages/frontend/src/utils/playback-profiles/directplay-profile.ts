/**
 * @deprecated - Check #/utils/playback-profiles/index
 */

import {
  type DirectPlayProfile,
  DlnaProfileType
} from '@jellyfin/sdk/lib/generated-client';
import { getSupportedMP4VideoCodecs } from './helpers/mp4-video-formats.ts';
import { getSupportedMP4AudioCodecs } from './helpers/mp4-audio-formats.ts';
import { hasMkvSupport } from './helpers/transcoding-formats.ts';
import { getSupportedWebMAudioCodecs } from './helpers/webm-audio-formats.ts';
import { getSupportedWebMVideoCodecs } from './helpers/webm-video-formats.ts';

/**
 * Returns a valid DirectPlayProfile for the current platform.
 *
 * @param videoTestElement - A HTML video element for testing codecs
 * @returns An array of direct play profiles for the current platform.
 */
export function getDirectPlayProfiles(
  videoTestElement: HTMLVideoElement
): DirectPlayProfile[] {
  const DirectPlayProfiles: DirectPlayProfile[] = [];

  const webmVideoCodecs = getSupportedWebMVideoCodecs(videoTestElement);
  const webmAudioCodecs = getSupportedWebMAudioCodecs(videoTestElement);

  const mp4VideoCodecs = getSupportedMP4VideoCodecs(videoTestElement);
  const mp4AudioCodecs = getSupportedMP4AudioCodecs(videoTestElement);

  if (webmVideoCodecs.length) {
    DirectPlayProfiles.push({
      Container: 'webm',
      Type: DlnaProfileType.Video,
      VideoCodec: webmVideoCodecs.join(','),
      AudioCodec: webmAudioCodecs.join(',')
    });
  }

  if (mp4VideoCodecs.length) {
    DirectPlayProfiles.push({
      Container: 'mp4,m4v',
      Type: DlnaProfileType.Video,
      VideoCodec: mp4VideoCodecs.join(','),
      AudioCodec: mp4AudioCodecs.join(',')
    });
  }

  const mkvVideoCodecs = [...new Set([...mp4VideoCodecs, ...webmVideoCodecs])];
  const mkvAudioCodecs = [...new Set([...mp4AudioCodecs, ...webmAudioCodecs])];

  if (hasMkvSupport(videoTestElement) && mkvVideoCodecs.length) {
    DirectPlayProfiles.push({
      Container: 'mkv',
      Type: DlnaProfileType.Video,
      VideoCodec: mkvVideoCodecs.join(','),
      AudioCodec: mkvAudioCodecs.join(',')
    });
  }

  return DirectPlayProfiles;
}
