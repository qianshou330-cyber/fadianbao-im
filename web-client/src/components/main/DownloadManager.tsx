import { memo, useEffect } from '../../lib/teact/teact';
import { getActions, getGlobal, withGlobal } from '../../global';

import type { TabState } from '../../global/types';
import { ApiMediaFormat } from '../../api/types';

import { selectChat, selectChatMessage, selectTabState, selectUserFullInfo } from '../../global/selectors';
import { fdbFeatureFlags } from '../../api/fadianbao/featureFlags';
import { IS_OPFS_SUPPORTED, IS_SERVICE_WORKER_SUPPORTED, MAX_BUFFER_SIZE } from '../../util/browser/windowEnvironment';
import download from '../../util/download';
import generateUniqueId from '../../util/generateUniqueId';
import * as mediaLoader from '../../util/mediaLoader';

import useLastCallback from '../../hooks/useLastCallback';
import useRunDebounced from '../../hooks/useRunDebounced';

type StateProps = {
  activeDownloads: TabState['activeDownloads'];
};

const GLOBAL_UPDATE_DEBOUNCE = 1000;
// A larger saved file is downloaded again when saved again, instead of staying in memory for the session
const MAX_KEPT_DOWNLOAD_SIZE = 50 * 1024 * 1024;

const processedHashes = new Set<string>();
const downloadedHashes = new Set<string>();

function isDownloadForbiddenForMetadata(metadata: TabState['activeDownloads'][string]): boolean {
  if (!fdbFeatureFlags.isAllowed('allow_media_download') || fdbFeatureFlags.isAllowed('global_protect_content')) {
    return true;
  }
  const { originChatId, originMessageId } = metadata;
  if (!originChatId) return false;
  const global = getGlobal();
  const chat = selectChat(global, originChatId);
  if (chat?.isProtected) return true;
  const userFull = selectUserFullInfo(global, originChatId);
  if (userFull?.noForwardsMyEnabled || userFull?.noForwardsPeerEnabled) return true;
  if (originMessageId) {
    const msg = selectChatMessage(global, originChatId, originMessageId);
    if (msg?.isProtected) return true;
  }
  return false;
}

const DownloadManager = ({
  activeDownloads,
}: StateProps) => {
  const { cancelMediaHashDownloads, showNotification } = getActions();

  const runDebounced = useRunDebounced(GLOBAL_UPDATE_DEBOUNCE, true);

  const handleMediaDownloaded = useLastCallback((hash: string) => {
    downloadedHashes.add(hash);
    runDebounced(() => {
      if (downloadedHashes.size) {
        cancelMediaHashDownloads({ mediaHashes: Array.from(downloadedHashes) });
        downloadedHashes.clear();
      }
    });
  });

  useEffect(() => {
    if (!Object.keys(activeDownloads).length) {
      processedHashes.clear();
      return;
    }

    Object.entries(activeDownloads).forEach(([mediaHash, metadata]) => {
      if (processedHashes.has(mediaHash)) {
        return;
      }
      processedHashes.add(mediaHash);

      // Respect chat noforwards / protected content / download-forbidden policy
      if (isDownloadForbiddenForMetadata(metadata)) {
        showNotification({
          message: '当前会话已开启内容保护，禁止下载保存媒体文件',
        });
        handleMediaDownloaded(mediaHash);
        return;
      }

      const { size, filename, format: mediaFormat } = metadata;
      // Only downloads read `?download` hashes, while `document{id}` is shared with the media viewer
      const releaseOnSave = size > MAX_KEPT_DOWNLOAD_SIZE && mediaHash.endsWith('?download')
        ? () => mediaLoader.release(mediaHash)
        : undefined;

      const mediaData = mediaLoader.getFromMemory(mediaHash);

      if (mediaData) {
        if (mediaFormat === ApiMediaFormat.DownloadUrl && /^https?:\/\//i.test(mediaData)) {
          try {
            const directUrl = new URL(mediaData, window.document.baseURI);
            directUrl.searchParams.delete('token');
            if (directUrl.pathname.includes('/api/v1/media/')) {
              directUrl.searchParams.set('download', '1');
            }
            download(directUrl.toString(), filename, releaseOnSave);
            handleMediaDownloaded(mediaHash);
            return;
          } catch {
            // fall through
          }
        }
        download(mediaData, filename, releaseOnSave);
        handleMediaDownloaded(mediaHash);
        return;
      }

      if (size > MAX_BUFFER_SIZE && !IS_OPFS_SUPPORTED && !IS_SERVICE_WORKER_SUPPORTED) {
        showNotification({
          message: { key: 'DownloadSizeUnsupported' },
        });
        handleMediaDownloaded(mediaHash);
        return;
      }

      const handleProgress = () => {
        const currentDownloads = selectTabState(getGlobal()).activeDownloads;
        if (!currentDownloads[mediaHash]) {
          mediaLoader.cancelProgress(handleProgress);
        }
      };

      mediaLoader.fetch(mediaHash, mediaFormat, handleProgress, generateUniqueId()).then(async (result) => {
        if (mediaFormat === ApiMediaFormat.DownloadUrl && result) {
          const url = new URL(result, window.document.baseURI);
          // Never pass Bearer tokens into SW URLs; for direct media URLs use `download=1` attachment mode
          url.searchParams.delete('token');
          const isSwDownloadRoute = url.origin === window.location.origin && url.pathname.includes('/download/');
          if (isSwDownloadRoute) {
            url.searchParams.set('filename', encodeURIComponent(filename));
            const signedUrl = await mediaLoader.signDownloadUrl(url.toString());
            const downloadWindow = signedUrl ? window.open(signedUrl) : undefined;

            downloadWindow?.addEventListener('beforeunload', () => {
              showNotification({
                message: { key: 'DownloadKeepAppOpen' },
              });
            }, { once: true });
          } else {
            if (url.pathname.includes('/api/v1/media/')) {
              url.searchParams.set('download', '1');
            }
            download(url.toString(), filename, releaseOnSave);
          }
        } else if (result) {
          download(result, filename, releaseOnSave);
        }

        handleMediaDownloaded(mediaHash);
      });
    });
  }, [activeDownloads]);

  return undefined;
};

export default memo(withGlobal(
  (global): Complete<StateProps> => {
    const activeDownloads = selectTabState(global).activeDownloads;

    return {
      activeDownloads,
    };
  },
)(DownloadManager));
