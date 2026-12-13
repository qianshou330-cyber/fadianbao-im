import type { FC } from '../../../lib/teact/teact';
import { memo, useState } from '../../../lib/teact/teact';

import { getMediaCdnBaseUrl } from '../../../api/fadianbao/endpointRouter';
import { IS_EMOJI_SUPPORTED } from '../../../util/browser/windowEnvironment';
import buildClassName from '../../../util/buildClassName';
import { LOADED_EMOJIS } from '../../../util/emoji/emoji';

import useLastCallback from '../../../hooks/useLastCallback';

import './EmojiButton.scss';

type OwnProps = {
  emoji: Emoji;
  focus?: boolean;
  onClick: (emoji: string, name: string) => void;
};

let cdnEmojiErrorCount = 0;

const EmojiButton: FC<OwnProps> = ({
  emoji, focus, onClick,
}) => {
  const handleClick = useLastCallback((e: React.MouseEvent<HTMLDivElement, MouseEvent>) => {
    // Preventing safari from losing focus on Composer MessageInput
    e.preventDefault();

    onClick(emoji.native, emoji.id);
  });

  const className = buildClassName(
    'EmojiButton',
    focus && 'focus',
  );

  const localSrc = `./img-apple-64/${emoji.image}.avif`;
  const cdnBase = getMediaCdnBaseUrl();
  const [useLocalFallback, setUseLocalFallback] = useState(false);
  const [hasError, setHasError] = useState(false);
  const [isLoaded, setIsLoaded] = useState(() => LOADED_EMOJIS.has(localSrc));

  const usingCdn = Boolean(cdnBase && !useLocalFallback && cdnEmojiErrorCount < 3);
  const src = usingCdn ? `${cdnBase}/img-apple-64/${emoji.image}.avif` : localSrc;

  const handleLoad = useLastCallback(() => {
    LOADED_EMOJIS.add(localSrc);
    if (!isLoaded) {
      setIsLoaded(true);
    }
  });

  const handleError = useLastCallback(() => {
    if (usingCdn) {
      cdnEmojiErrorCount += 1;
      setUseLocalFallback(true);
      return;
    }
    setHasError(true);
  });

  return (
    <div
      className={className}
      onMouseDown={handleClick}
      title={`:${emoji.names[0]}:`}
      data-testid="emoji-button"
    >
      {IS_EMOJI_SUPPORTED || hasError ? emoji.native : (
        <>
          {!isLoaded && (
            <span className="emoji-native-fallback" aria-hidden="true">
              {emoji.native}
            </span>
          )}
          <img
            src={src}
            className={buildClassName('emoji-img', !isLoaded && 'emoji-img-loading')}
            alt={emoji.native}
            loading="eager"
            decoding="async"
            data-path={localSrc}
            onLoad={handleLoad}
            onError={handleError}
            draggable={false}
          />
        </>
      )}
    </div>
  );
};

export default memo(EmojiButton);
