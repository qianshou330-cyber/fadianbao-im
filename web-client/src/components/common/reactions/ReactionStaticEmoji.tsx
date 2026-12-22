import type { FC } from '../../../lib/teact/teact';
import { memo, useMemo } from '../../../lib/teact/teact';

import type { ApiAvailableReaction, ApiReaction } from '../../../api/types';
import type { ObserveFn } from '../../../hooks/useIntersectionObserver';

import { isSameReaction } from '../../../global/helpers';
import buildClassName from '../../../util/buildClassName';

import useThumbnail from '../../../hooks/media/useThumbnail';
import useMedia from '../../../hooks/useMedia';
import useMediaTransition from '../../../hooks/useMediaTransition';

import CustomEmoji from '../CustomEmoji';
import Icon from '../icons/Icon';

import './ReactionStaticEmoji.scss';

import blankUrl from '../../../assets/blank.png';

type OwnProps = {
  reaction: ApiReaction;
  availableReactions?: ApiAvailableReaction[];
  className?: string;
  size?: number;
  withIconHeart?: boolean;
  observeIntersection?: ObserveFn;
};

function normalizeEmoji(emoticon?: string): string {
  return emoticon ? emoticon.replace(/\uFE0F/g, '') : '';
}

const ReactionStaticEmoji: FC<OwnProps> = ({
  reaction,
  availableReactions,
  className,
  size,
  withIconHeart,
  observeIntersection,
}) => {
  const availableReaction = useMemo(() => (
    availableReactions?.find((available) => (
      isSameReaction(available.reaction, reaction)
      || (
        reaction.type === 'emoji'
        && available.reaction.type === 'emoji'
        && normalizeEmoji(available.reaction.emoticon) === normalizeEmoji(reaction.emoticon)
      )
    ))
  ), [availableReactions, reaction]);
  const staticIcon = availableReaction?.staticIcon;
  const staticIconId = staticIcon?.id;
  const mediaHash = staticIconId ? `document${staticIconId}` : undefined;
  const cacheBuster = availableReaction?.isLocalCache ? 0 : 1;
  const mediaData = useMedia(mediaHash, false, undefined, undefined, cacheBuster);
  const thumbDataUri = useThumbnail(staticIcon?.thumbnail);

  const { ref: thumbRef } = useMediaTransition<HTMLImageElement>({
    hasMediaData: Boolean(thumbDataUri && !mediaData),
  });
  const { ref: mediaRef } = useMediaTransition<HTMLImageElement>({
    hasMediaData: Boolean(mediaData),
  });

  const normalizedEmoticon = reaction.type === 'emoji' ? normalizeEmoji(reaction.emoticon) : '';
  const shouldApplySizeFix = reaction.type === 'emoji' && normalizedEmoticon === '🦄';
  const shouldReplaceWithHeartIcon = withIconHeart && reaction.type === 'emoji' && normalizedEmoticon === '❤';

  if (reaction.type === 'custom') {
    return (
      <CustomEmoji
        documentId={reaction.documentId}
        className={buildClassName('ReactionStaticEmoji', className)}
        size={size}
        observeIntersectionForPlaying={observeIntersection}
      />
    );
  }

  if (shouldReplaceWithHeartIcon) {
    return (
      <Icon name="heart" className="ReactionStaticEmoji" style={`font-size: ${size}px; width: ${size}px`} />
    );
  }

  const hasResolvedImage = Boolean(mediaData || thumbDataUri);

  if (reaction.type === 'emoji' && !hasResolvedImage) {
    const emojiFontSize = size ? `${Math.max(12, Math.round(size * 0.85))}px` : '0.92em';
    return (
      <span
        className={buildClassName('ReactionStaticEmoji', 'emoji-fallback', className)}
        style={size
          ? `width: ${size}px; height: ${size}px; font-size: ${emojiFontSize};`
          : `font-size: ${emojiFontSize};`}
        aria-label={availableReaction?.title || reaction.emoticon}
      >
        {reaction.emoticon}
      </span>
    );
  }

  return (
    <div
      className={buildClassName('ReactionStaticEmoji', className)}
      style={size ? `width: ${size}px; height: ${size}px` : undefined}
    >
      {thumbDataUri && (
        <img
          ref={thumbRef}
          className="thumb"
          src={thumbDataUri}
          alt=""
          draggable={false}
        />
      )}
      <img
        ref={mediaRef}
        className={buildClassName('media', shouldApplySizeFix && 'with-unicorn-fix')}
        src={mediaData || blankUrl}
        alt={availableReaction?.title || (reaction.type === 'emoji' ? reaction.emoticon : '')}
        draggable={false}
      />
    </div>
  );
};

export default memo(ReactionStaticEmoji);
