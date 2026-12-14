import type { ElementRef } from '../../lib/teact/teact';
import { useEffect, useState } from '../../lib/teact/teact';
import { getActions } from '../../global';

import { IS_MOBILE } from '../../util/browser/windowEnvironment';
import useLastCallback from '../useLastCallback';

const NOTIFICATION_DURATION = 8000;

export default function useUnsupportedMedia(
  ref: ElementRef<HTMLVideoElement>,
  shouldDisableNotification?: boolean,
  isDisabled?: boolean,
  resetKey?: string,
  canReportError?: () => boolean,
) {
  const { showNotification } = getActions();
  const [isUnsupported, setIsUnsupported] = useState(false);

  useEffect(() => {
    setIsUnsupported(false);
  }, [resetKey]);

  const handleUnsupported = useLastCallback(() => {
    setIsUnsupported(true);
    if (shouldDisableNotification) return;

    showNotification({
      message: {
        key: IS_MOBILE ? 'VideoUnsupportedMobile' : 'VideoUnsupportedDesktop',
        options: { withNodes: true, withMarkdown: true, renderTextFilters: ['br', 'links'] },
      },
      duration: NOTIFICATION_DURATION,
    });
  });

  const onError = useLastCallback((event: Event) => {
    const target = event.currentTarget as HTMLVideoElement;
    const { error } = target;
    if (!error) return;
    if (canReportError && !canReportError()) return;

    // https://developer.mozilla.org/en-US/docs/Web/API/MediaError/code
    if (error.code === 3 || error.code === 4) {
      handleUnsupported();
    }
  });

  const onLoadedData = useLastCallback(() => {
    setIsUnsupported(false);
  });

  const onCanPlay = useLastCallback((event: Event) => {
    const target = event.currentTarget as HTMLVideoElement;

    if (!target.videoHeight || !target.videoWidth) {
      handleUnsupported();
    } else {
      setIsUnsupported(false);
    }
  });

  useEffect(() => {
    if (isDisabled) return undefined;

    const { current } = ref;
    if (!current) {
      return undefined;
    }

    current.addEventListener('error', onError);
    current.addEventListener('canplay', onCanPlay);
    current.addEventListener('loadeddata', onLoadedData);

    return () => {
      current.removeEventListener('error', onError);
      current.removeEventListener('canplay', onCanPlay);
      current.removeEventListener('loadeddata', onLoadedData);
    };
  }, [isDisabled, ref]);

  return isUnsupported;
}
