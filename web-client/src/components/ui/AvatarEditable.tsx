import type { ChangeEvent } from 'react';
import {
  memo, useCallback, useEffect, useState,
} from '../../lib/teact/teact';

import type { ApiAvatarUpload, ApiPhoto } from '../../api/types';
import { ApiMediaFormat } from '../../api/types';

import { getActions } from '../../global';
import { useFdbFeatureFlags } from '../../api/fadianbao/featureFlags';
import { SUPPORTED_AVATAR_CONTENT_TYPES, SUPPORTED_VIDEO_CONTENT_TYPES } from '../../config';
import { getVideoProfilePhotoMediaHash, getVideoProfilePhotoStartTs } from '../../global/helpers';
import buildClassName from '../../util/buildClassName';

import useLang from '../../hooks/useLang';
import useLastCallback from '../../hooks/useLastCallback';
import useMedia from '../../hooks/useMedia';

import Icon from '../common/icons/Icon';
import AvatarEditor from './AvatarEditor';
import OptimizedVideo from './OptimizedVideo';
import VideoAvatarTrimModal from './VideoAvatarTrimModal';

import './AvatarEditable.scss';

const MAX_VIDEO_AVATAR_BYTES = 100 * 1024 * 1024;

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
  const { showNotification } = getActions();
  const [selectedFile, setSelectedFile] = useState<File | undefined>();
  const [trimVideoFile, setTrimVideoFile] = useState<File | undefined>();
  const [selectedAvatar, setSelectedAvatar] = useState<SelectedAvatar | undefined>();

  const lang = useLang();
  const fdbFlags = useFdbFeatureFlags();
  const allowVideoAvatar = fdbFlags.isAllowed('allow_video_avatar');
  const acceptTypes = allowVideoAvatar
    ? SUPPORTED_AVATAR_CONTENT_TYPES
    : SUPPORTED_AVATAR_CONTENT_TYPES.split(',')
      .map((s) => s.trim())
      .filter((s) => !s.startsWith('video/') && !/\.(mp4|webm|mov)$/i.test(s))
      .join(', ');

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
    setTrimVideoFile(undefined);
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
      if (!allowVideoAvatar) {
        showNotification({ message: '管理员已关闭动态视频头像功能' });
        return;
      }
      const canUseMediaEditor = SUPPORTED_VIDEO_CONTENT_TYPES.has(picked.type)
        && typeof VideoEncoder !== 'undefined';
      if (!canUseMediaEditor) {
        if (picked.size <= MAX_VIDEO_AVATAR_BYTES) {
          setTrimVideoFile(picked);
        }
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

  const handleTrimModalClose = useCallback(() => {
    setTrimVideoFile(undefined);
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
          disabled={disabled}
          onChange={handleSelectFile}
          accept={acceptTypes}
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
      <VideoAvatarTrimModal
        file={trimVideoFile}
        isForForum={isForForum}
        onConfirm={handleAvatarChange}
        onClose={handleTrimModalClose}
      />
    </div>
  );
};

export default memo(AvatarEditable);
