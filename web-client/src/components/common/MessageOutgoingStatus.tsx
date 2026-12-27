import { memo } from '../../lib/teact/teact';

import type { ApiMessageOutgoingStatus } from '../../api/types';

import buildClassName from '../../util/buildClassName';

import Transition from '../ui/Transition';
import Icon from './icons/Icon';

import './MessageOutgoingStatus.scss';

type OwnProps = {
  status: ApiMessageOutgoingStatus;
  onFailedClick?: React.EventHandler<React.SyntheticEvent<HTMLDivElement>>;
  failedTitle?: string;
};

enum Keys {
  failed, pending, succeeded, read,
}

const DEFAULT_FAILED_TITLE = '点击重发';

const MessageOutgoingStatus = ({ status, onFailedClick, failedTitle }: OwnProps) => {
  const isInteractiveFailed = status === 'failed' && Boolean(onFailedClick);
  const title = failedTitle || DEFAULT_FAILED_TITLE;

  const handleFailedClick = (e: React.MouseEvent<HTMLDivElement>) => {
    if (!onFailedClick) return;
    e.stopPropagation();
    onFailedClick(e);
  };

  const handleFailedKeyDown = (e: React.KeyboardEvent<HTMLDivElement>) => {
    if (!onFailedClick) return;
    if (e.key === 'Enter' || e.key === ' ') {
      e.preventDefault();
      e.stopPropagation();
      onFailedClick(e);
    }
  };

  return (
    <div className="MessageOutgoingStatus" data-testid="message-status" data-status={status}>
      <Transition name="reveal" activeKey={Keys[status]} noHeavyAnimation shouldCleanup>
        {status === 'failed' ? (
          <div
            className={buildClassName(
              'MessageOutgoingStatus--failed',
              isInteractiveFailed && 'MessageOutgoingStatus--clickable',
            )}
            role={isInteractiveFailed ? 'button' : undefined}
            tabIndex={isInteractiveFailed ? 0 : undefined}
            title={isInteractiveFailed ? title : undefined}
            aria-label={isInteractiveFailed ? title : undefined}
            onClick={isInteractiveFailed ? handleFailedClick : undefined}
            onKeyDown={isInteractiveFailed ? handleFailedKeyDown : undefined}
          >
            <Icon name="message-failed" />
          </div>
        ) : <Icon name={status === 'succeeded' ? 'check' : `message-${status}`} />}
      </Transition>
    </div>
  );
};

export default memo(MessageOutgoingStatus);
