import type { ChangeEvent } from 'react';
import {
  memo, useCallback, useEffect, useState,
} from '../../lib/teact/teact';

import type { ApiAvatarUpload, ApiPhoto } from '../../api/types';
import { ApiMediaFormat } from '../../api/types';

import { SUPPORTED_AVATAR_CONTENT_TYPES, SUPPORTED_VIDEO_CONTENT_TYPES } from '../../config';
import { getVideoProfilePhotoMediaHash, getVideoProfilePhotoStartTs } from '../../global/helpers';
import buildClassName from '../../util/buildClassName';

import useLang from '../../hooks/useLang';
import useLastCallback from '../../hooks/useLastCallback';
import useMedia from '../../hooks/useMedia';

import Icon from '../common/icons/Icon';
import AvatarEditor from './AvatarEditor';
import OptimizedVideo from './OptimizedVideo';

import './AvatarEditable.scss';

const MAX_VIDEO_AVATAR_BYTES = 20 * 1024 * 1024;

async function extractVideoAvatarCover(videoFile: File): Promise<File> {
  const objectUrl = URL.createObjectURL(videoFile);
  try {
    const video = document.createElement('video');
    video.muted = true;
    video.playsInline = true;
    video.preload = 'auto';
    video.src = objectUrl;

    await new Promise<void>((resolve, reject) => {
      const timeout = window.setTimeout(() => reject(new Error('timeout')), 5000);
      video.onloadeddata = () => {
        window.clearTimeout(timeout);
        resolve();
      };
      video.onerror = () => {
        window.clearTimeout(timeout);
        reject(new Error('decode_error'));
      };
    });

    const side = Math.min(640, Math.max(160, Math.min(video.videoWidth || 512, video.videoHeight || 512)));
    const canvas = document.createElement('canvas');
    canvas.width = side;
    canvas.height = side;
    const ctx = canvas.getContext('2d');
    if (ctx) {
      const vw = video.videoWidth || side;
      const vh = video.videoHeight || side;
      const crop = Math.min(vw, vh);
      const sx = (vw - crop) / 2;
      const sy = (vh - crop) / 2;
      ctx.drawImage(video, sx, sy, crop, crop, 0, 0, side, side);
    }

    const blob = await new Promise<Blob | null>((resolve) => canvas.toBlob(resolve, 'image/jpeg', 0.88));
    if (blob) {
      return new File([blob], 'avatar-cover.jpg', { type: 'image/jpeg' });
    }
  } catch {
    // Fallback to a clean dark placeholder JPEG if browser cannot decode the frame locally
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

interface OwnProps {
  title?: string;
  disabled?: boolean;
  isLoading?: boolean;
  isForForum?: boolean;
  isOwn?: boolean;
  currentAvatarHash?: string;
  currentAvatarPhoto?: ApiPhoto;
  onChange: (avatar: ApiAvatarUpload) => void;
}

type SelectedAvatar = {
  blobUrl: string;
  videoUrl?: string;
  videoStartTs?: number;
  replacedAvatarHash?: string;
};

const AvatarEditable = ({
  title,
  disabled,
  isLoading,
  isForForum,
  isOwn,
  currentAvatarHash,
  currentAvatarPhoto,
  onChange,
}: OwnProps) => {
  const [selectedFile, setSelectedFile] = useState<File | undefined>();
  const [selectedAvatar, setSelectedAvatar] = useState<SelectedAvatar | undefined>();

  const lang = useLang();

  const currentAvatarBlobUrl = useMedia(currentAvatarHash, false, ApiMediaFormat.BlobUrl);
  const currentAvatarPhotoUrl = useMedia(
    currentAvatarPhoto && getVideoProfilePhotoMediaHash(currentAvatarPhoto), false, ApiMediaFormat.BlobUrl,
  );
  const isSelectedAvatarReplaced = selectedAvatar && selectedAvatar.replacedAvatarHash !== currentAvatarHash
    && (!currentAvatarHash || currentAvatarBlobUrl);
  const isSelectedAvatarShown = selectedAvatar && !isSelectedAvatarReplaced;
  const blobUrl = isSelectedAvatarShown ? selectedAvatar.blobUrl : currentAvatarBlobUrl;
  const videoUrl = isSelectedAvatarShown
    ? selectedAvatar.videoUrl
    : (currentAvatarBlobUrl ? currentAvatarPhotoUrl : undefined);
  const videoStartTs = isSelectedAvatarShown
    ? selectedAvatar.videoStartTs
    : (currentAvatarPhoto && getVideoProfilePhotoStartTs(currentAvatarPhoto));

  useEffect(() => (selectedAvatar ? () => {
    URL.revokeObjectURL(selectedAvatar.blobUrl);
    if (selectedAvatar.videoUrl) URL.revokeObjectURL(selectedAvatar.videoUrl);
  } : undefined), [selectedAvatar]);

  const handleAvatarChange = useLastCallback((avatar: ApiAvatarUpload) => {
    setSelectedFile(undefined);
    setSelectedAvatar({
      blobUrl: URL.createObjectURL(avatar.file),
      videoUrl: avatar.video && URL.createObjectURL(avatar.video),
      videoStartTs: avatar.videoStartTs,
      replacedAvatarHash: currentAvatarHash,
    });
    onChange(avatar);
  });

  function handleSelectFile(event: ChangeEvent<HTMLInputElement>) {
    const target = event.target;

    if (!target?.files?.[0]) {
      return;
    }

    const picked = target.files[0];
    target.value = '';

    const isVideoFile = picked.type.startsWith('video/') || /\.(mp4|webm|mov)$/i.test(picked.name);
    if (isVideoFile) {
      const canUseMediaEditor = SUPPORTED_VIDEO_CONTENT_TYPES.has(picked.type)
        && typeof VideoEncoder !== 'undefined';
      if (!canUseMediaEditor && picked.size <= MAX_VIDEO_AVATAR_BYTES) {
        void extractVideoAvatarCover(picked).then((coverFile) => {
          handleAvatarChange({
            file: coverFile,
            video: picked,
            videoStartTs: 0,
          });
        });
        return;
      }
    }

    setSelectedFile(picked);
  }

  const handleVideoLoadedMetadata = useLastCallback((e: React.SyntheticEvent<HTMLVideoElement>) => {
    if (videoStartTs) e.currentTarget.currentTime = videoStartTs;
  });

  const handleModalClose = useCallback(() => {
    setSelectedFile(undefined);
  }, []);

  const labelClassName = buildClassName(
    'avatar-label',
    blobUrl && 'filled',
    disabled && 'disabled',
    isLoading && 'loading',
    isForForum && 'rounded-square',
  );

  return (
    <div className="AvatarEditable">
      <label
        className={labelClassName}
        role="button"
        tabIndex={0}
        title={title || lang('ChangeYourProfilePicture')}
      >
        <input
          className="avatar-input"
          type="file"
          onChange={handleSelectFile}
          accept={SUPPORTED_AVATAR_CONTENT_TYPES}
        />
        <Icon name="camera-add" />
        {blobUrl && <img className="avatar-image" src={blobUrl} draggable={false} alt="" />}
        {videoUrl && (
          <OptimizedVideo
            canPlay
            src={videoUrl}
            className="avatar-video"
            muted
            loop
            disablePictureInPicture
            playsInline
            onLoadedMetadata={handleVideoLoadedMetadata}
          />
        )}
      </label>
      <AvatarEditor
        file={selectedFile}
        isForForum={isForForum}
        isOwn={isOwn}
        onChange={handleAvatarChange}
        onClose={handleModalClose}
      />
    </div>
  );
};

export default memo(AvatarEditable);
