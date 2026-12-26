import { memo, useEffect, useRef } from '../../../lib/teact/teact';
import { getActions, getGlobal } from '../../../global';

import type { TabState } from '../../../global/types';

import { hasMessageTtl, isOwnMessage } from '../../../global/helpers';
import { selectChatMessage, selectTheme } from '../../../global/selectors';
import buildClassName from '../../../util/buildClassName';

import useCurrentOrPrev from '../../../hooks/useCurrentOrPrev';
import useLang from '../../../hooks/useLang';
import useLastCallback from '../../../hooks/useLastCallback';
import useShowTransitionDeprecated from '../../../hooks/useShowTransitionDeprecated';

import Audio from '../../common/Audio';
import RoundVideo from '../../middle/message/RoundVideo';
import Button from '../../ui/Button';

import styles from './OneTimeMediaModal.module.scss';

export type OwnProps = {
  modal: TabState['oneTimeMediaModal'];
};

const OneTimeMediaModal = ({
  modal,
}: OwnProps) => {
  const {
    closeOneTimeMediaModal,
    markMessagesRead,
  } = getActions();

  const lang = useLang();
  const message = useCurrentOrPrev(modal?.message, true);
  const markedKeyRef = useRef<string>();

  useEffect(() => {
    const activeMsg = modal?.message;
    if (!activeMsg || isOwnMessage(activeMsg) || !hasMessageTtl(activeMsg)) {
      return;
    }
    const key = `${activeMsg.chatId}:${activeMsg.id}`;
    if (markedKeyRef.current === key) return;
    const latest = selectChatMessage(getGlobal(), activeMsg.chatId, activeMsg.id);
    if (latest && latest.content.action?.type === 'expired') {
      markedKeyRef.current = key;
      return;
    }
    markedKeyRef.current = key;
    markMessagesRead({
      chatId: activeMsg.chatId,
      messageIds: [activeMsg.id],
    });
  }, [modal?.message, markMessagesRead]);

  const {
    shouldRender,
    transitionClassNames,
  } = useShowTransitionDeprecated(Boolean(modal));

  const handlePlayVoice = useLastCallback(() => {
    return undefined;
  });

  const handleClose = useLastCallback(() => {
    closeOneTimeMediaModal();
  });

  if (!shouldRender || !message) {
    return undefined;
  }

  const isOwn = isOwnMessage(message);
  const theme = selectTheme(getGlobal());
  const closeBtnTitle = isOwn ? lang('Close') : lang('ChatVoiceSingleDeleteAndClose');

  function renderMedia() {
    if (!message?.content) {
      return undefined;
    }
    const { voice, video } = message.content;
    if (voice) {
      return (
        <Audio
          className={styles.voice}
          theme={theme}
          message={message}
          variant="oneTimeModal"
          autoPlay
          onPlay={handlePlayVoice}
          onPause={handleClose}
        />
      );
    } else if (video?.isRound) {
      return (
        <RoundVideo
          className={styles.video}
          message={message}
          origin="oneTimeModal"
          onStop={handleClose}
        />
      );
    }
    return undefined;
  }

  return (
    <div className={buildClassName(styles.root, transitionClassNames)}>
      {renderMedia()}
      <div className={styles.footer}>
        <Button
          faded
          onClick={handleClose}
          pill
          size="smaller"
          color={theme === 'dark' ? 'dark' : 'secondary'}
          className={styles.closeBtn}
        >
          {closeBtnTitle}
        </Button>
      </div>
    </div>
  );
};

export default memo(OneTimeMediaModal);
