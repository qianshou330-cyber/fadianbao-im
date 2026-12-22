import { memo } from '../../../../lib/teact/teact';

import type { ApiAvailableReaction, ApiReaction } from '../../../../api/types';

import buildClassName from '../../../../util/buildClassName';
import { REM } from '../../../common/helpers/mediaDimensions';

import useFlag from '../../../../hooks/useFlag';
import useMedia from '../../../../hooks/useMedia';

import AnimatedSticker from '../../../common/AnimatedSticker';
import Icon from '../../../common/icons/Icon';

import styles from './ReactionSelectorReaction.module.scss';

const REACTION_SIZE = 2 * REM;

type OwnProps = {
  reaction: ApiAvailableReaction;
  isReady?: boolean;
  chosen?: boolean;
  noAppearAnimation?: boolean;
  isLocked?: boolean;
  onToggleReaction: (reaction: ApiReaction) => void;
};

const ReactionSelectorReaction = ({
  reaction,
  isReady,
  noAppearAnimation,
  chosen,
  isLocked,
  onToggleReaction,
}: OwnProps) => {
  const mediaAppearData = useMedia(`sticker${reaction.appearAnimation?.id}`, !isReady || noAppearAnimation);
  const mediaData = useMedia(`document${reaction.selectAnimation?.id}`, !isReady || noAppearAnimation);
  const staticIconData = useMedia(`document${reaction.staticIcon?.id}`, !noAppearAnimation);
  const [isAnimationLoaded, markAnimationLoaded] = useFlag();

  const [isFirstPlay, , unmarkIsFirstPlay] = useFlag(true);
  const [isActivated, activate, deactivate] = useFlag();

  function handleClick() {
    onToggleReaction(reaction.reaction);
  }

  const hasStaticIcon = Boolean(staticIconData);
  const hasAppearTgs = Boolean(reaction.appearAnimation?.id && mediaAppearData);
  const hasSelectTgs = Boolean(reaction.selectAnimation?.id && mediaData);
  const isShowingAnimated = !noAppearAnimation && (hasAppearTgs || isAnimationLoaded || (!isFirstPlay && hasSelectTgs));
  const shouldShowFallbackEmoji = noAppearAnimation ? !hasStaticIcon : !isShowingAnimated;

  return (
    <div
      className={buildClassName(styles.root, chosen && styles.chosen)}
      data-testid="reaction-option"
      onClick={handleClick}
      onMouseEnter={isReady && !isFirstPlay ? activate : undefined}
    >
      {noAppearAnimation && hasStaticIcon && (
        <img
          className={styles.staticIcon}
          src={staticIconData}
          alt={reaction.reaction.emoticon}
          draggable={false}
        />
      )}
      {!isAnimationLoaded && !noAppearAnimation && Boolean(reaction.appearAnimation?.id) && (
        <AnimatedSticker
          key={reaction.appearAnimation?.id}
          tgsUrl={mediaAppearData}
          play={isFirstPlay}
          noLoop
          size={REACTION_SIZE}
          onEnded={unmarkIsFirstPlay}
          forceAlways
        />
      )}
      {!isFirstPlay && !noAppearAnimation && Boolean(reaction.selectAnimation?.id) && (
        <AnimatedSticker
          key={reaction.selectAnimation?.id}
          tgsUrl={mediaData}
          play={isActivated}
          noLoop
          size={REACTION_SIZE}
          onLoad={markAnimationLoaded}
          onEnded={deactivate}
          forceAlways
        />
      )}
      {shouldShowFallbackEmoji && (
        <span className={styles.fallbackEmoji} aria-label={reaction.title || reaction.reaction.emoticon}>
          {reaction.reaction.emoticon}
        </span>
      )}
      {isLocked && (
        <Icon className={styles.lock} name="lock-filled" />
      )}
    </div>
  );
};

export default memo(ReactionSelectorReaction);
