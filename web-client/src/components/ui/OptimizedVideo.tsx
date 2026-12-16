import type { ElementRef } from '../../lib/teact/teact';
import {
  memo, useEffect, useMemo, useRef, useState,
} from '../../lib/teact/teact';

import { ApiMediaFormat } from '../../api/types';

import * as mediaLoader from '../../util/mediaLoader';
import {
  buildMediaCdnFallbackUrls,
  recordMediaCdnFailure,
  recordMediaCdnSuccess,
} from '../../api/fadianbao/endpointRouter';

import useBuffering from '../../hooks/useBuffering';
import useLastCallback from '../../hooks/useLastCallback';
import useSyncEffect from '../../hooks/useSyncEffect';
import useVideoCleanup from '../../hooks/useVideoCleanup';
import useVideoAutoPause from '../middle/message/hooks/useVideoAutoPause';

type VideoProps = React.DetailedHTMLProps<React.VideoHTMLAttributes<HTMLVideoElement>, HTMLVideoElement>;

type OwnProps =
  {
    ref?: ElementRef<HTMLVideoElement>;
    isPriority?: boolean;
    canPlay: boolean;
    mediaHash?: string;
    children?: React.ReactNode;
    onReady?: NoneToVoidFunction;
    onBroken?: NoneToVoidFunction;
    onEffectiveSrcChange?: (src?: string) => void;
  }
  & VideoProps;

function OptimizedVideo({
  ref,
  isPriority,
  canPlay,
  mediaHash,
  children,
  onReady,
  onBroken,
  onEffectiveSrcChange,
  onTimeUpdate,
  src,
  ...restProps
}: OwnProps) {
  const localRef = useRef<HTMLVideoElement>();
  if (!ref) {
    ref = localRef;
  }

  const [fallbackSrc, setFallbackSrc] = useState<string | undefined>();
  const triedSrcsRef = useRef<Set<string>>(new Set());
  const blobFallbackAttemptedRef = useRef(false);
  const fallbackSeqRef = useRef(0);
  const effectiveSrc = fallbackSrc || src;

  useEffect(() => {
    fallbackSeqRef.current += 1;
    blobFallbackAttemptedRef.current = false;
    setFallbackSrc(undefined);
    triedSrcsRef.current = new Set(src ? [src] : []);
  }, [src, mediaHash]);

  useEffect(() => {
    onEffectiveSrcChange?.(effectiveSrc);
  }, [effectiveSrc, onEffectiveSrcChange]);

  const { handlePlaying: handlePlayingForAutoPause } = useVideoAutoPause(ref, canPlay, isPriority);

  const isReadyRef = useRef(false);
  const handleReady = useLastCallback(() => {
    if (!isReadyRef.current) {
      onReady?.();
      isReadyRef.current = true;
    }
  });

  const triggerNextFallbackOrAuthBlob = useLastCallback((
    failedUrl: string,
    reason: string,
    onFallbackExhausted?: () => void,
  ): boolean => {
    if (!failedUrl || !/^https?:\/\//i.test(failedUrl)) return false;
    recordMediaCdnFailure(failedUrl, reason);
    triedSrcsRef.current.add(failedUrl);
    const candidates = buildMediaCdnFallbackUrls(src || failedUrl);
    const nextUrl = candidates.find((cand) => !triedSrcsRef.current.has(cand));
    if (nextUrl) {
      triedSrcsRef.current.add(nextUrl);
      setFallbackSrc(nextUrl);
      return true;
    }
    const resolvedHash = mediaHash || mediaLoader.findMediaHashByUrl(src || failedUrl);
    if (resolvedHash && !blobFallbackAttemptedRef.current) {
      blobFallbackAttemptedRef.current = true;
      const seq = fallbackSeqRef.current;
      void mediaLoader.fetch(resolvedHash, ApiMediaFormat.BlobUrl)
        .then((blobUrl) => {
          if (fallbackSeqRef.current !== seq) return;
          if (typeof blobUrl === 'string' && blobUrl && blobUrl !== failedUrl) {
            setFallbackSrc(blobUrl);
          } else {
            onFallbackExhausted?.();
          }
        })
        .catch(() => {
          if (fallbackSeqRef.current !== seq) return;
          onFallbackExhausted?.();
        });
      return true;
    }
    return false;
  });

  // 9s first-frame load watchdog for direct HTTP/HTTPS <video> streams to auto-failover on silent drop
  useEffect(() => {
    isReadyRef.current = false;
    if (!effectiveSrc || !/^https?:\/\//i.test(effectiveSrc)) {
      return undefined;
    }
    const timer = window.setTimeout(() => {
      const video = ref.current;
      if (isReadyRef.current || (video && video.readyState >= 2)) {
        return;
      }
      triggerNextFallbackOrAuthBlob(effectiveSrc, 'video_first_frame_timeout');
    }, 9000);
    return () => window.clearTimeout(timer);
  }, [effectiveSrc, ref, triggerNextFallbackOrAuthBlob]);

  // This is only needed for browsers not allowing autoplay
  const { isBuffered, bufferingHandlers } = useBuffering(true, onTimeUpdate, onBroken);
  const {
    onPlaying: handlePlayingForBuffering,
    onLoadedData: handleLoadedDataForBuffering,
    ...otherBufferingHandlers
  } = bufferingHandlers;
  useSyncEffect(([prevIsBuffered]) => {
    if (prevIsBuffered === undefined) {
      return;
    }

    handleReady();
  }, [isBuffered, handleReady]);

  const handlePlaying = useLastCallback((e) => {
    if (effectiveSrc && /^https?:\/\//i.test(effectiveSrc)) {
      recordMediaCdnSuccess(effectiveSrc);
    }
    handlePlayingForAutoPause();
    handlePlayingForBuffering(e);
    handleReady();
    restProps.onPlaying?.(e);
  });

  const handleLoadedData = useLastCallback((e: React.SyntheticEvent<HTMLVideoElement>) => {
    if (effectiveSrc && /^https?:\/\//i.test(effectiveSrc)) {
      recordMediaCdnSuccess(effectiveSrc);
    }
    handleLoadedDataForBuffering(e);
    handleReady();
    restProps.onLoadedData?.(e);
  });

  const handleError = useLastCallback((e: React.SyntheticEvent<HTMLVideoElement>) => {
    const failedUrl = effectiveSrc || '';
    if (triggerNextFallbackOrAuthBlob(failedUrl, 'video_playback_error', () => {
      restProps.onError?.(e);
    })) {
      return;
    }
    restProps.onError?.(e);
  });

  const mergedOtherBufferingHandlers = useMemo(() => {
    const mergedHandlers: Record<string, AnyFunction> = {};
    Object.keys(otherBufferingHandlers).forEach((keyString) => {
      const key = keyString as keyof typeof otherBufferingHandlers;
      mergedHandlers[key] = (event: Event) => {
        restProps[key as keyof typeof restProps]?.(event);
        otherBufferingHandlers[key]?.(event);
      };
    });

    return mergedHandlers;
  }, [otherBufferingHandlers, restProps]);

  useVideoCleanup(ref, mergedOtherBufferingHandlers);

  return (

    <video
      ref={ref}
      autoPlay
      crossOrigin="anonymous"
      {...restProps}
      src={effectiveSrc}
      {...mergedOtherBufferingHandlers}
      onLoadedData={handleLoadedData}
      onPlaying={handlePlaying}
      onError={handleError}
    >
      {children}
    </video>
  );
}

export default memo(OptimizedVideo);
