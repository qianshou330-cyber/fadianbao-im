import type { ChangeEvent } from 'react';
import {
  memo, useEffect, useMemo, useRef, useState,
} from '../../lib/teact/teact';

import type { ApiAvatarUpload } from '../../api/types';

import buildClassName from '../../util/buildClassName';

import useLastCallback from '../../hooks/useLastCallback';

import Button from './Button';
import Modal from './Modal';

import './VideoAvatarTrimModal.scss';

const MIN_TRIM_DURATION = 1;
const MAX_TRIM_DURATION = 10;

interface OwnProps {
  file?: File;
  isForForum?: boolean;
  onConfirm: (avatar: ApiAvatarUpload) => void;
  onClose: NoneToVoidFunction;
}

function formatSec(sec: number): string {
  const safe = Math.max(0, Number.isFinite(sec) ? sec : 0);
  const mins = Math.floor(safe / 60);
  const rem = safe - mins * 60;
  const whole = Math.floor(rem);
  const tenths = Math.floor((rem - whole) * 10 + 1e-6);
  return `${String(mins).padStart(2, '0')}:${String(whole).padStart(2, '0')}.${tenths}`;
}

async function captureCoverFrameAt(videoFile: File, targetSec: number): Promise<File> {
  const objectUrl = URL.createObjectURL(videoFile);
  try {
    const video = document.createElement('video');
    video.muted = true;
    video.playsInline = true;
    video.preload = 'auto';
    video.src = objectUrl;

    await new Promise<void>((resolve, reject) => {
      const timeout = window.setTimeout(() => reject(new Error('timeout')), 6000);
      video.onloadeddata = () => {
        window.clearTimeout(timeout);
        resolve();
      };
      video.onerror = () => {
        window.clearTimeout(timeout);
        reject(new Error('decode_error'));
      };
    });

    const duration = Number.isFinite(video.duration) && video.duration > 0 ? video.duration : 0;
    const clampedSec = duration > 0 ? Math.min(Math.max(0, targetSec), Math.max(0, duration - 0.05)) : 0;
    if (clampedSec > 0.05) {
      await new Promise<void>((resolve) => {
        const timeout = window.setTimeout(() => resolve(), 2000);
        const onSeeked = () => {
          window.clearTimeout(timeout);
          video.removeEventListener('seeked', onSeeked);
          resolve();
        };
        video.addEventListener('seeked', onSeeked);
        try {
          video.currentTime = clampedSec;
        } catch {
          window.clearTimeout(timeout);
          resolve();
        }
      });
    }

    const vw = video.videoWidth || 512;
    const vh = video.videoHeight || 512;
    const crop = Math.min(vw, vh);
    const side = Math.min(640, Math.max(256, crop));
    const sx = (vw - crop) / 2;
    const sy = (vh - crop) / 2;

    const canvas = document.createElement('canvas');
    canvas.width = side;
    canvas.height = side;
    const ctx = canvas.getContext('2d');
    if (ctx) {
      ctx.drawImage(video, sx, sy, crop, crop, 0, 0, side, side);
    }

    const blob = await new Promise<Blob | null>((resolve) => canvas.toBlob(resolve, 'image/jpeg', 0.88));
    if (blob) {
      return new File([blob], 'avatar-cover.jpg', { type: 'image/jpeg' });
    }
  } catch {
    // Fallback placeholder JPEG if browser cannot decode locally
  } finally {
    URL.revokeObjectURL(objectUrl);
  }

  const fallbackCanvas = document.createElement('canvas');
  fallbackCanvas.width = 256;
  fallbackCanvas.height = 256;
  const fctx = fallbackCanvas.getContext('2d');
  if (fctx) {
    fctx.fillStyle = '#3390ec';
    fctx.fillRect(0, 0, 256, 256);
  }
  const fallbackBlob = await new Promise<Blob | null>((resolve) => fallbackCanvas.toBlob(resolve, 'image/jpeg', 0.85));
  return new File([fallbackBlob || videoFile], 'avatar-cover.jpg', { type: 'image/jpeg' });
}

const VideoAvatarTrimModal = ({
  file,
  isForForum,
  onConfirm,
  onClose,
}: OwnProps) => {
  const videoRef = useRef<HTMLVideoElement>();
  const [duration, setDuration] = useState(0);
  const [startSec, setStartSec] = useState(0);
  const [endSec, setEndSec] = useState(MAX_TRIM_DURATION);
  const [coverSec, setCoverSec] = useState(0);
  const [isPlaying, setIsPlaying] = useState(true);
  const [isSubmitting, setIsSubmitting] = useState(false);

  const objectUrl = useMemo(() => (file ? URL.createObjectURL(file) : undefined), [file]);

  useEffect(() => {
    if (!objectUrl) return undefined;
    return () => {
      URL.revokeObjectURL(objectUrl);
    };
  }, [objectUrl]);

  useEffect(() => {
    setDuration(0);
    setStartSec(0);
    setEndSec(MAX_TRIM_DURATION);
    setCoverSec(0);
    setIsPlaying(true);
    setIsSubmitting(false);
  }, [file]);

  const handleLoadedMetadata = useLastCallback((e: React.SyntheticEvent<HTMLVideoElement>) => {
    const vid = e.currentTarget;
    const rawDur = Number.isFinite(vid.duration) && vid.duration > 0 ? vid.duration : MAX_TRIM_DURATION;
    const nextEnd = Math.min(rawDur, MAX_TRIM_DURATION);
    setDuration(rawDur);
    setStartSec(0);
    setEndSec(Number(nextEnd.toFixed(1)));
    setCoverSec(0);
    vid.currentTime = 0;
    void vid.play().catch(() => {
      setIsPlaying(false);
    });
  });

  const handleTimeUpdate = useLastCallback((e: React.SyntheticEvent<HTMLVideoElement>) => {
    const vid = e.currentTarget;
    if (!isPlaying) return;
    if (vid.currentTime >= endSec - 0.05 || vid.currentTime < startSec - 0.1) {
      vid.currentTime = startSec;
    }
  });

  const maxStart = duration > MIN_TRIM_DURATION ? Math.max(0, Number((duration - MIN_TRIM_DURATION).toFixed(1))) : 0;

  const handleStartChange = useLastCallback((e: ChangeEvent<HTMLInputElement>) => {
    const raw = Number(e.target.value);
    const nextStart = Math.max(0, Math.min(maxStart, raw));
    let nextEnd = endSec;
    const minEnd = Math.min(duration || MAX_TRIM_DURATION, nextStart + MIN_TRIM_DURATION);
    const maxEnd = Math.min(duration || MAX_TRIM_DURATION, nextStart + MAX_TRIM_DURATION);
    if (nextEnd < minEnd) nextEnd = minEnd;
    if (nextEnd > maxEnd) nextEnd = maxEnd;
    const nextCover = Math.min(Math.max(coverSec, nextStart), nextEnd);

    setStartSec(Number(nextStart.toFixed(1)));
    setEndSec(Number(nextEnd.toFixed(1)));
    setCoverSec(Number(nextCover.toFixed(1)));
    if (videoRef.current) {
      videoRef.current.currentTime = nextStart;
    }
  });

  const handleEndChange = useLastCallback((e: ChangeEvent<HTMLInputElement>) => {
    const raw = Number(e.target.value);
    const effectiveDur = duration || MAX_TRIM_DURATION;
    const minEnd = Math.min(effectiveDur, startSec + MIN_TRIM_DURATION);
    const maxEnd = Math.min(effectiveDur, startSec + MAX_TRIM_DURATION);
    const nextEnd = Math.max(minEnd, Math.min(maxEnd, raw));
    const nextCover = Math.min(Math.max(coverSec, startSec), nextEnd);

    setEndSec(Number(nextEnd.toFixed(1)));
    setCoverSec(Number(nextCover.toFixed(1)));
    if (videoRef.current && videoRef.current.currentTime > nextEnd) {
      videoRef.current.currentTime = startSec;
    }
  });

  const handleCoverChange = useLastCallback((e: ChangeEvent<HTMLInputElement>) => {
    const raw = Number(e.target.value);
    const nextCover = Math.max(startSec, Math.min(endSec, raw));
    setCoverSec(Number(nextCover.toFixed(1)));
    if (videoRef.current) {
      videoRef.current.pause();
      setIsPlaying(false);
      videoRef.current.currentTime = nextCover;
    }
  });

  const handleTogglePlay = useLastCallback(() => {
    const vid = videoRef.current;
    if (!vid) return;
    if (vid.paused) {
      if (vid.currentTime < startSec || vid.currentTime >= endSec - 0.05) {
        vid.currentTime = startSec;
      }
      void vid.play().then(() => setIsPlaying(true)).catch(() => setIsPlaying(false));
    } else {
      vid.pause();
      setIsPlaying(false);
    }
  });

  const handleSubmit = useLastCallback(async () => {
    if (!file || isSubmitting) return;
    setIsSubmitting(true);
    try {
      const clampedStart = Math.max(0, Number(startSec.toFixed(2)));
      const clampedEnd = Math.max(
        clampedStart + Math.min(MIN_TRIM_DURATION, duration || MIN_TRIM_DURATION),
        Math.min(clampedStart + MAX_TRIM_DURATION, Number(endSec.toFixed(2))),
      );
      const clampedCover = Math.max(clampedStart, Math.min(clampedEnd, Number(coverSec.toFixed(2))));
      const coverFile = await captureCoverFrameAt(file, clampedCover);
      onConfirm({
        file: coverFile,
        video: file,
        videoStartTs: Math.max(0, Number((clampedCover - clampedStart).toFixed(2))),
        videoTrimStartSec: clampedStart,
        videoTrimEndSec: clampedEnd,
        videoCoverSec: clampedCover,
      });
    } finally {
      setIsSubmitting(false);
    }
  });

  const selectedDuration = Math.max(0, endSec - startSec);
  const safeMaxEnd = Math.max(
    Math.min(duration || MAX_TRIM_DURATION, startSec + MAX_TRIM_DURATION),
    startSec + 0.1,
  );
  const safeMinEnd = Math.min(safeMaxEnd, startSec + Math.min(MIN_TRIM_DURATION, duration || MIN_TRIM_DURATION));

  return (
    <Modal
      isOpen={Boolean(file)}
      onClose={onClose}
      className="VideoAvatarTrimModal"
      title="截取动态视频头像"
      hasCloseButton
    >
      <div className="video-avatar-trim-body">
        <div
          className={buildClassName('video-avatar-preview-frame', isForForum && 'is-forum')}
          onClick={handleTogglePlay}
          role="button"
          tabIndex={0}
          title={isPlaying ? '点击暂停预览' : '点击播放预览'}
        >
          {objectUrl && (
            <video
              ref={videoRef}
              src={objectUrl}
              className="video-avatar-preview-el"
              muted
              playsInline
              loop={false}
              preload="auto"
              onLoadedMetadata={handleLoadedMetadata}
              onTimeUpdate={handleTimeUpdate}
            />
          )}
          <span className="video-avatar-play-pill">
            {isPlaying ? '预览播放中（静音）' : '已暂停 · 点击播放'}
          </span>
        </div>

        <div className="video-avatar-trim-summary" data-testid="video-avatar-trim-range">
          <span>截取区间：{formatSec(startSec)} - {formatSec(endSec)}</span>
          <strong>{selectedDuration.toFixed(1)}s</strong>
        </div>

        <div className="video-avatar-trim-controls">
          <label className="video-avatar-slider-row">
            <span className="slider-label">开始时间</span>
            <input
              type="range"
              min={0}
              max={Math.max(0.1, maxStart)}
              step={0.1}
              value={startSec}
              disabled={maxStart <= 0}
              onChange={handleStartChange}
              data-testid="video-avatar-start-slider"
            />
            <span className="slider-val">{formatSec(startSec)}</span>
          </label>

          <label className="video-avatar-slider-row">
            <span className="slider-label">结束时间</span>
            <input
              type="range"
              min={safeMinEnd}
              max={safeMaxEnd}
              step={0.1}
              value={Math.min(Math.max(endSec, safeMinEnd), safeMaxEnd)}
              disabled={safeMaxEnd <= safeMinEnd}
              onChange={handleEndChange}
              data-testid="video-avatar-end-slider"
            />
            <span className="slider-val">{formatSec(endSec)}</span>
          </label>

          <label className="video-avatar-slider-row">
            <span className="slider-label">静态封面帧</span>
            <input
              type="range"
              min={startSec}
              max={Math.max(startSec + 0.1, endSec)}
              step={0.1}
              value={Math.min(Math.max(coverSec, startSec), endSec)}
              disabled={endSec <= startSec}
              onChange={handleCoverChange}
              data-testid="video-avatar-cover-slider"
            />
            <span className="slider-val">{formatSec(coverSec)}</span>
          </label>
        </div>

        <p className="video-avatar-trim-hint">
          支持截取 1~10 秒片段，上传后服务端将自动居中 1:1 裁剪、静音转码并生成高清静态封面。
        </p>

        <div className="video-avatar-trim-actions">
          <Button
            color="translucent"
            size="smaller"
            onClick={onClose}
            disabled={isSubmitting}
          >
            取消
          </Button>
          <Button
            color="primary"
            size="smaller"
            isLoading={isSubmitting}
            onClick={handleSubmit}
            data-testid="video-avatar-trim-confirm"
          >
            确认并上传
          </Button>
        </div>
      </div>
    </Modal>
  );
};

export default memo(VideoAvatarTrimModal);
