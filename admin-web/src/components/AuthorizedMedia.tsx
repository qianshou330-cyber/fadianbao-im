import React, { useEffect, useState } from 'react';
import { Download, Film, ImageOff, Loader2 } from 'lucide-react';
import type { AdminApiClient } from '../api';

export interface AuthorizedMediaUrlState {
  url: string;
  loading: boolean;
  error: string;
}

/**
 * Resolves a media URL using Authorization: Bearer header -> Blob Object URL when protected,
 * or directly strips any query token for public/signed CDN URLs.
 * Automatically calls URL.revokeObjectURL on unmount or URL change.
 */
export function useAuthorizedMediaUrl(
  client: AdminApiClient,
  rawUrl?: string,
): AuthorizedMediaUrlState {
  const [state, setState] = useState<AuthorizedMediaUrlState>({
    url: '',
    loading: false,
    error: '',
  });

  useEffect(() => {
    const trimmed = (rawUrl || '').trim();
    if (!trimmed) {
      setState({ url: '', loading: false, error: '' });
      return undefined;
    }

    const cleanUrl = client.resolveAssetUrl(trimmed);
    if (!cleanUrl) {
      setState({ url: '', loading: false, error: '' });
      return undefined;
    }

    // Local blob/data URLs or signed/public CDN URLs do not require Bearer fetch
    if (!client.requiresBearerAuth(cleanUrl)) {
      setState({ url: cleanUrl, loading: false, error: '' });
      return undefined;
    }

    let cancelled = false;
    let createdObjectUrl = '';
    const controller = new AbortController();

    setState({ url: '', loading: true, error: '' });
    client
      .fetchAuthorizedBlob(cleanUrl, controller.signal)
      .then(({ blob }) => {
        if (cancelled) return;
        createdObjectUrl = URL.createObjectURL(blob);
        setState({ url: createdObjectUrl, loading: false, error: '' });
      })
      .catch((err) => {
        if (cancelled || (err instanceof DOMException && err.name === 'AbortError')) return;
        setState({
          url: '',
          loading: false,
          error: err instanceof Error ? err.message : '媒体加载失败',
        });
      });

    return () => {
      cancelled = true;
      controller.abort();
      if (createdObjectUrl) {
        URL.revokeObjectURL(createdObjectUrl);
      }
    };
  }, [client, rawUrl]);

  return state;
}

export interface AuthorizedMediaProps {
  client: AdminApiClient;
  src?: string;
  posterSrc?: string;
  kind?: 'image' | 'video' | 'avatar';
  alt?: string;
  className?: string;
  containerClassName?: string;
  videoControls?: boolean;
  autoPlay?: boolean;
  loop?: boolean;
  muted?: boolean;
  playsInline?: boolean;
  showDownload?: boolean;
  downloadFileName?: string;
  fallback?: React.ReactNode;
  onClick?: () => void;
}

/**
 * Bearer-authenticated image/video preview component.
 * Never embeds JWT tokens in DOM URLs; revokes Object URLs on unmount/change.
 */
export default function AuthorizedMedia({
  client,
  src,
  posterSrc,
  kind = 'image',
  alt = '媒体预览',
  className = 'w-full h-full object-cover',
  containerClassName = '',
  videoControls = true,
  autoPlay = false,
  loop = false,
  muted = false,
  playsInline = true,
  showDownload = false,
  downloadFileName,
  fallback,
  onClick,
}: AuthorizedMediaProps) {
  const media = useAuthorizedMediaUrl(client, src);
  const poster = useAuthorizedMediaUrl(client, kind === 'video' ? posterSrc : undefined);
  const [downloading, setDownloading] = useState(false);

  const handleDownload = async (e: React.MouseEvent) => {
    e.stopPropagation();
    if (!src || downloading) return;
    setDownloading(true);
    try {
      await client.downloadAuthorizedMedia(src, downloadFileName || (kind === 'video' ? 'video.mp4' : 'media'));
    } catch {
      // Ignore transient download errors silently in button state
    } finally {
      setDownloading(false);
    }
  };

  if (!src || !src.trim()) {
    return fallback ? <>{fallback}</> : null;
  }

  if (media.loading) {
    return (
      <div
        className={`flex items-center justify-center bg-slate-950/70 text-slate-500 ${containerClassName || className}`}
      >
        <Loader2 className="w-4 h-4 animate-spin" />
      </div>
    );
  }

  if (media.error || !media.url) {
    if (fallback) return <>{fallback}</>;
    return (
      <div
        title={media.error || '媒体无法加载'}
        className={`flex flex-col items-center justify-center gap-1 bg-slate-950/80 text-slate-500 text-[11px] p-2 ${containerClassName || className}`}
      >
        {kind === 'video' ? <Film className="w-4 h-4" /> : <ImageOff className="w-4 h-4" />}
        <span className="truncate max-w-full">{media.error || '预览不可用'}</span>
      </div>
    );
  }

  const downloadButton = showDownload ? (
    <button
      type="button"
      onClick={(e) => void handleDownload(e)}
      disabled={downloading}
      title="安全下载媒体文件"
      className="absolute bottom-2 right-2 z-10 p-1.5 rounded-lg bg-black/70 hover:bg-black/85 border border-white/15 text-slate-200 hover:text-white cursor-pointer disabled:opacity-50"
    >
      <Download className={`w-3.5 h-3.5 ${downloading ? 'animate-pulse' : ''}`} />
    </button>
  ) : null;

  if (kind === 'video') {
    return (
      <div className={`relative overflow-hidden ${containerClassName || 'w-full h-full'}`}>
        <video
          src={media.url}
          poster={poster.url || undefined}
          controls={videoControls}
          autoPlay={autoPlay}
          loop={loop}
          muted={muted}
          playsInline={playsInline}
          preload="metadata"
          className={className}
        />
        {downloadButton}
      </div>
    );
  }

  if (showDownload) {
    return (
      <div className={`relative overflow-hidden ${containerClassName || 'w-full h-full'}`}>
        <img
          src={media.url}
          alt={alt}
          onClick={onClick}
          className={className}
        />
        {downloadButton}
      </div>
    );
  }

  return (
    <img
      src={media.url}
      alt={alt}
      onClick={onClick}
      className={className}
    />
  );
}

/**
 * Authenticated download trigger button (fetches with Authorization: Bearer header, never puts JWT in href).
 */
export function AuthorizedDownloadButton({
  client,
  url,
  fileName,
  label = '下载文件',
  className = 'text-sky-400 hover:text-sky-300 inline-flex items-center gap-1 shrink-0 cursor-pointer disabled:opacity-50',
  onError,
}: {
  client: AdminApiClient;
  url: string;
  fileName?: string;
  label?: string;
  className?: string;
  onError?: (msg: string) => void;
}) {
  const [busy, setBusy] = useState(false);

  const handleClick = async () => {
    if (!url || busy) return;
    setBusy(true);
    try {
      await client.downloadAuthorizedMedia(url, fileName || 'download');
    } catch (err) {
      onError?.(err instanceof Error ? err.message : '文件下载失败');
    } finally {
      setBusy(false);
    }
  };

  return (
    <button
      type="button"
      disabled={busy || !url}
      onClick={() => void handleClick()}
      className={className}
    >
      <Download className={`w-3.5 h-3.5 ${busy ? 'animate-pulse' : ''}`} />
      <span>{busy ? '下载中…' : label}</span>
    </button>
  );
}
