import type { ElementRef } from '../../lib/teact/teact';
import {
  memo, useEffect, useMemo, useRef, useState,
} from '../../lib/teact/teact';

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
    children?: React.ReactNode;
    onReady?: NoneToVoidFunction;
    onBroken?: NoneToVoidFunction;
  }
  & VideoProps;

function OptimizedVideo({
  ref,
  isPriority,
  canPlay,
  children,
  onReady,
  onBroken,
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
  const effectiveSrc = fallbackSrc || src;

  useEffect(() => {
    setFallbackSrc(undefined);
    triedSrcsRef.current = new Set(src ? [src] : []);
  }, [src]);

  const { handlePlaying: handlePlayingForAutoPause } = useVideoAutoPause(ref, canPlay, isPriority);

  const isReadyRef = useRef(false);
  const handleReady = useLastCallback(() => {
    if (!isReadyRef.current) {
      onReady?.();
      isReadyRef.current = true;
    }
  });

  // This is only needed for browsers not allowing autoplay
  const { isBuffered, bufferingHandlers } = useBuffering(true, onTimeUpdate, onBroken);
  const { onPlaying: handlePlayingForBuffering, ...otherBufferingHandlers } = bufferingHandlers;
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

  const handleError = useLastCallback((e: React.SyntheticEvent<HTMLVideoElement>) => {
    const failedUrl = effectiveSrc || '';
    if (failedUrl && /^https?:\/\//i.test(failedUrl)) {
      recordMediaCdnFailure(failedUrl, 'video_playback_error');
      triedSrcsRef.current.add(failedUrl);
      const candidates = buildMediaCdnFallbackUrls(src || failedUrl);
      const nextUrl = candidates.find((cand) => !triedSrcsRef.current.has(cand));
      if (nextUrl) {
        triedSrcsRef.current.add(nextUrl);
        setFallbackSrc(nextUrl);
        return;
      }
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
      onPlaying={handlePlaying}
      onError={handleError}
    >
      {children}
    </video>
  );
}

export default memo(OptimizedVideo);
