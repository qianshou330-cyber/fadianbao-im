import { memo, useMemo, useRef } from '../../../lib/teact/teact';

import type { ObserveFn } from '../../../hooks/useIntersectionObserver';

import { EMOJI_SIZE_PICKER } from '../../../config';
import buildClassName from '../../../util/buildClassName';
import windowSize from '../../../util/windowSize';
import { REM } from '../../common/helpers/mediaDimensions';

import useAppLayout from '../../../hooks/useAppLayout';
import { useIsIntersecting } from '../../../hooks/useIntersectionObserver';
import useLang from '../../../hooks/useLang';
import useMediaTransitionDeprecated from '../../../hooks/useMediaTransitionDeprecated';

import EmojiButton from './EmojiButton';

const EMOJIS_PER_ROW_ON_DESKTOP = 8;
const EMOJI_MARGIN = 0.625 * REM;
const EMOJI_VERTICAL_MARGIN = 0.25 * REM;
const EMOJI_VERTICAL_MARGIN_MOBILE = 0.5 * REM;
const MOBILE_CONTAINER_PADDING = 0.5 * REM;
const CHUNK_SIZE = 48;

type ChunkProps = {
  names: string[];
  allEmojis: AllEmojis;
  observeIntersection: ObserveFn;
  forceRender: boolean;
  height: number;
  className: string;
  dir?: 'rtl';
  onEmojiSelect: (emoji: string, name: string) => void;
};

const EmojiChunk = memo(({
  names, allEmojis, observeIntersection, forceRender, height, className, dir, onEmojiSelect,
}: ChunkProps) => {
  const chunkRef = useRef<HTMLDivElement>();
  const isChunkIntersecting = useIsIntersecting(chunkRef, forceRender ? undefined : observeIntersection);
  const visible = forceRender || isChunkIntersecting;

  return (
    <div
      ref={chunkRef}
      className={className}
      style={`height: ${height}px;`}
      dir={dir}
    >
      {visible && names.map((name) => {
        const emoji = allEmojis[name];
        if (!emoji) return undefined;
        const displayedEmoji = 'id' in emoji ? emoji : emoji[1];
        return (
          <EmojiButton
            key={displayedEmoji.id}
            emoji={displayedEmoji}
            onClick={onEmojiSelect}
          />
        );
      })}
    </div>
  );
});

type OwnProps = {
  category: EmojiCategory;
  sectionId: string;
  title: string;
  allEmojis: AllEmojis;
  observeIntersection: ObserveFn;
  shouldRender: boolean;
  onEmojiSelect: (emoji: string, name: string) => void;
};

const EmojiCategory = ({
  category, sectionId, title, allEmojis, observeIntersection, shouldRender, onEmojiSelect,
}: OwnProps) => {
  const ref = useRef<HTMLDivElement>();

  const isIntersecting = useIsIntersecting(ref, observeIntersection);
  const shouldRenderContent = shouldRender || isIntersecting;

  const transitionClassNames = useMediaTransitionDeprecated(shouldRenderContent);

  const lang = useLang();
  const { isMobile } = useAppLayout();

  const emojisPerRow = isMobile
    ? Math.floor(
      (windowSize.get().width - MOBILE_CONTAINER_PADDING + EMOJI_MARGIN) / (EMOJI_SIZE_PICKER + EMOJI_MARGIN),
    )
    : EMOJIS_PER_ROW_ON_DESKTOP;
  const rowHeight = EMOJI_SIZE_PICKER + (isMobile ? EMOJI_VERTICAL_MARGIN_MOBILE : EMOJI_VERTICAL_MARGIN);
  const height = Math.ceil(category.emojis.length / emojisPerRow) * rowHeight;

  const chunks = useMemo(() => {
    const result: string[][] = [];
    for (let i = 0; i < category.emojis.length; i += CHUNK_SIZE) {
      result.push(category.emojis.slice(i, i + CHUNK_SIZE));
    }
    return result;
  }, [category.emojis]);

  const containerClassName = buildClassName('symbol-set-container', transitionClassNames);
  const dir = lang.isRtl ? 'rtl' : undefined;

  return (
    <div
      ref={ref}
      key={category.id}
      id={sectionId}
      className="symbol-set"
    >
      <div className="symbol-set-header">
        <p className="symbol-set-name" dir="auto">
          {title}
        </p>
      </div>
      {shouldRenderContent ? chunks.map((chunkNames, chunkIdx) => {
        const chunkHeight = Math.ceil(chunkNames.length / emojisPerRow) * rowHeight;
        return (
          <EmojiChunk
            key={`${category.id}-${chunkIdx}`}
            names={chunkNames}
            allEmojis={allEmojis}
            observeIntersection={observeIntersection}
            forceRender={shouldRenderContent}
            height={chunkHeight}
            className={containerClassName}
            dir={dir}
            onEmojiSelect={onEmojiSelect}
          />
        );
      }) : (
        <div
          className={containerClassName}
          style={`height: ${height}px;`}
          dir={dir}
        />
      )}
    </div>
  );
};

export default memo(EmojiCategory);
