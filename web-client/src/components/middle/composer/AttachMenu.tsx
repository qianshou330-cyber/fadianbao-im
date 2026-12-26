import {
  memo, useEffect,
  useMemo, useState,
} from '../../../lib/teact/teact';
import { getActions, getGlobal } from '../../../global';

import type {
  ApiAttachMenuPeerType, ApiContact, ApiFormattedText, ApiLocation, ApiMessage,
} from '../../../api/types';
import { MAIN_THREAD_ID } from '../../../api/types';
import type { GlobalState } from '../../../global/types';
import type { MessageListType, ThemeKey, ThreadId } from '../../../types';

import { useFdbFeatureFlags } from '../../../api/fadianbao/featureFlags';
import {
  CONTENT_TYPES_WITH_PREVIEW, DEBUG_LOG_FILENAME, SUPPORTED_AUDIO_CONTENT_TYPES,
  SUPPORTED_PHOTO_CONTENT_TYPES,
  SUPPORTED_VIDEO_CONTENT_TYPES,
} from '../../../config';
import {
  getMessageAudio, getMessageDocument,
  getMessagePhoto,
  getMessageVideo, getMessageVoice,
} from '../../../global/helpers';
import { selectOldWalletBotId } from '../../../global/selectors';
import { IS_TOUCH_ENV } from '../../../util/browser/windowEnvironment';
import buildClassName from '../../../util/buildClassName';
import { getDebugLogs } from '../../../util/debugConsole';
import { validateFiles } from '../../../util/files';
import { openSystemFilesDialog } from '../../../util/systemFilesDialog';

import useSelector from '../../../hooks/data/useSelector';
import useFlag from '../../../hooks/useFlag';
import useLang from '../../../hooks/useLang';
import useLastCallback from '../../../hooks/useLastCallback';
import useMouseInside from '../../../hooks/useMouseInside';

import Icon from '../../common/icons/Icon';
import Button from '../../ui/Button';
import InputText from '../../ui/InputText';
import Menu from '../../ui/Menu';
import MenuItem from '../../ui/MenuItem';
import MenuSeparator from '../../ui/MenuSeparator';
import Modal from '../../ui/Modal';
import ResponsiveHoverButton from '../../ui/ResponsiveHoverButton';
import AttachBotItem from './AttachBotItem';
import FormattedDateModal from './FormattedDateModal';

import './AttachMenu.scss';

export type OwnProps = {
  chatId: string;
  threadId?: ThreadId;
  isButtonVisible: boolean;
  canAttachMedia: boolean;
  canAttachFiles: boolean;
  canAttachPolls: boolean;
  canAttachToDoLists: boolean;
  canSendPhotos: boolean;
  canSendVideos: boolean;
  canSendDocuments: boolean;
  canSendAudios: boolean;
  isScheduled?: boolean;
  attachBots?: GlobalState['attachMenu']['bots'];
  canSendMoney?: boolean;
  peerType?: ApiAttachMenuPeerType;
  shouldCollectDebugLogs?: boolean;
  theme: ThemeKey;
  canEditMedia?: boolean;
  isRichInputExpanded?: boolean;
  editingMessage?: ApiMessage;
  messageListType: MessageListType;
  paidMessagesStars?: number;
  canInsertDate?: boolean;
  canExpandRichInput?: boolean;
  menuPositionX: 'left' | 'right';
  onFileSelect: (files: File[], shouldSendAsFile?: boolean) => void;
  onDateInsert: (text: ApiFormattedText) => void;
  onTodoListCreate: NoneToVoidFunction;
  onRichInputExpand: NoneToVoidFunction;
  onMenuOpen: NoneToVoidFunction;
  onMenuClose: NoneToVoidFunction;
};

const AttachMenu = ({
  chatId,
  threadId,
  isButtonVisible,
  canAttachMedia,
  canAttachFiles,
  canAttachPolls,
  canAttachToDoLists,
  canSendPhotos,
  canSendVideos,
  canSendDocuments,
  canSendAudios,
  attachBots,
  canSendMoney,
  peerType,
  isScheduled,
  theme,
  shouldCollectDebugLogs,
  canEditMedia,
  isRichInputExpanded,
  editingMessage,
  messageListType,
  paidMessagesStars,
  canInsertDate,
  canExpandRichInput,
  menuPositionX,
  onFileSelect,
  onDateInsert,
  onMenuOpen,
  onMenuClose,
  onTodoListCreate,
  onRichInputExpand,
}: OwnProps) => {
  const {
    openPollModal,
    openMusicPicker,
    updateAttachmentSettings,
    openWalletTransferLink,
    sendMessage,
    showNotification,
  } = getActions();
  const oldWalletBotId = useSelector(selectOldWalletBotId);
  const [isAttachMenuOpen, openAttachMenu, closeAttachMenu] = useFlag();
  const [handleMouseEnter, handleMouseLeave, markMouseInside] = useMouseInside(isAttachMenuOpen, closeAttachMenu);
  const [isDateModalOpen, openDateModal, closeDateModal] = useFlag();
  const [isLocationModalOpen, openLocationModal, closeLocationModal] = useFlag();
  const [isContactModalOpen, openContactModal, closeContactModal] = useFlag();

  const [locLat, setLocLat] = useState('');
  const [locLong, setLocLong] = useState('');
  const [locTitle, setLocTitle] = useState('');
  const [locAddress, setLocAddress] = useState('');
  const [isLocating, setIsLocating] = useState(false);

  const [contactFirstName, setContactFirstName] = useState('');
  const [contactLastName, setContactLastName] = useState('');
  const [contactPhone, setContactPhone] = useState('');

  const { isAllowed } = useFdbFeatureFlags();
  const effectivePhotos = canSendPhotos && isAllowed('allow_send_image');
  const effectiveVideos = canSendVideos && isAllowed('allow_send_video');
  const effectiveDocuments = canSendDocuments && isAllowed('allow_send_file');
  const effectiveAudios = canSendAudios && isAllowed('allow_send_file');
  const effectivePolls = canAttachPolls && isAllowed('allow_create_poll');
  const allowLocationShare = isAllowed('allow_location_share');
  const allowContactShare = isAllowed('allow_contact_share');
  const canSendVideoAndPhoto = effectivePhotos && effectiveVideos;
  const canSendVideoOrPhoto = effectivePhotos || effectiveVideos;

  useEffect(() => {
    if (!allowLocationShare && isLocationModalOpen) {
      closeLocationModal();
    }
  }, [allowLocationShare, isLocationModalOpen, closeLocationModal]);

  useEffect(() => {
    if (!allowContactShare && isContactModalOpen) {
      closeContactModal();
    }
  }, [allowContactShare, isContactModalOpen, closeContactModal]);

  const [isAttachmentBotMenuOpen, markAttachmentBotMenuOpen, unmarkAttachmentBotMenuOpen] = useFlag();
  const isMenuOpen = isAttachMenuOpen || isAttachmentBotMenuOpen;

  const isPhotoOrVideo = editingMessage && editingMessage?.groupedId
    && Boolean(getMessagePhoto(editingMessage)
      || Boolean(getMessageVideo(editingMessage)));
  const isFile = editingMessage && editingMessage?.groupedId && Boolean(getMessageAudio(editingMessage)
    || getMessageVoice(editingMessage) || getMessageDocument(editingMessage));

  useEffect(() => {
    if (isAttachMenuOpen) {
      markMouseInside();
    }
  }, [isAttachMenuOpen, markMouseInside]);

  useEffect(() => {
    if (isMenuOpen) {
      onMenuOpen();
    } else {
      onMenuClose();
    }
  }, [isMenuOpen, onMenuClose, onMenuOpen]);

  const handleToggleAttachMenu = useLastCallback(() => {
    if (isAttachMenuOpen) {
      closeAttachMenu();
    } else {
      openAttachMenu();
    }
  });

  const handleFileSelect = useLastCallback((e: Event, shouldSendAsFile?: boolean) => {
    const { files } = e.target as HTMLInputElement;
    const validatedFiles = validateFiles(files);

    if (validatedFiles?.length) {
      onFileSelect(validatedFiles, shouldSendAsFile);
    }
  });

  const handleQuickSelect = useLastCallback(() => {
    updateAttachmentSettings({ shouldCompress: true });
    openSystemFilesDialog(
      Array.from(canSendVideoAndPhoto ? CONTENT_TYPES_WITH_PREVIEW : (
        effectivePhotos ? SUPPORTED_PHOTO_CONTENT_TYPES : SUPPORTED_VIDEO_CONTENT_TYPES
      )).join(','),
      (e) => handleFileSelect(e),
    );
  });

  const handleDocumentSelect = useLastCallback(() => {
    if (!effectiveDocuments && !effectiveAudios) return;
    updateAttachmentSettings({ shouldCompress: false });
    openSystemFilesDialog(!effectiveDocuments && effectiveAudios
      ? Array.from(SUPPORTED_AUDIO_CONTENT_TYPES).join(',') : (
        '*'
      ), (e) => handleFileSelect(e, true));
  });

  const handleSendLogs = useLastCallback(() => {
    const file = new File([getDebugLogs()], DEBUG_LOG_FILENAME, { type: 'text/plain' });
    onFileSelect([file]);
  });

  const allowMiniApps = isAllowed('allow_mini_apps');
  const bots = useMemo(() => {
    if (!allowMiniApps) return undefined;
    return attachBots
      ? Object.values(attachBots).filter((bot) => {
        if (!peerType || !bot.isForAttachMenu || bot.id === oldWalletBotId) return false;

        if (peerType === 'bots' && bot.id === chatId
          && bot.attachMenuPeerTypes && bot.attachMenuPeerTypes.includes('self')) {
          return true;
        }
        return bot.attachMenuPeerTypes!.includes(peerType);
      })
      : undefined;
  }, [allowMiniApps, attachBots, chatId, peerType, oldWalletBotId]);

  const lang = useLang();

  const handleDateMenuClick = useLastCallback(() => {
    closeAttachMenu();
    openDateModal();
  });

  const handleMusicSelect = useLastCallback(() => {
    closeAttachMenu();
    openMusicPicker({
      chatId, threadId, messageListType, shouldInsertToRichInput: isRichInputExpanded,
    });
  });

  const handlePollCreate = useLastCallback(() => {
    closeAttachMenu();
    openPollModal({ chatId, threadId, messageListType });
  });

  const handleSendGram = useLastCallback(() => {
    closeAttachMenu();
    openWalletTransferLink({ userId: chatId, shouldCloseAfterSend: true });
  });

  const handleRequestBrowserLocation = useLastCallback(() => {
    if (typeof navigator === 'undefined' || !navigator.geolocation) {
      showNotification({ message: '当前浏览器不支持定位，请手动输入经纬度' });
      return;
    }
    setIsLocating(true);
    navigator.geolocation.getCurrentPosition(
      (pos) => {
        setLocLat(pos.coords.latitude.toFixed(6));
        setLocLong(pos.coords.longitude.toFixed(6));
        setIsLocating(false);
      },
      () => {
        setIsLocating(false);
        showNotification({ message: '未能获取当前位置，请检查定位权限或手动输入坐标' });
      },
      { enableHighAccuracy: true, timeout: 8000 },
    );
  });

  const handleLocationMenuClick = useLastCallback(() => {
    closeAttachMenu();
    if (!allowLocationShare) return;
    openLocationModal();
  });

  const handleSubmitLocation = useLastCallback(() => {
    if (!allowLocationShare) {
      closeLocationModal();
      return;
    }
    const latStr = locLat.trim();
    const longStr = locLong.trim();
    if (!latStr || !longStr) {
      showNotification({ message: '请输入有效的纬度（-90~90）与经度（-180~180）' });
      return;
    }
    const lat = Number(latStr);
    const long = Number(longStr);
    if (!Number.isFinite(lat) || !Number.isFinite(long) || lat < -90 || lat > 90 || long < -180 || long > 180) {
      showNotification({ message: '请输入有效的纬度（-90~90）与经度（-180~180）' });
      return;
    }
    const title = locTitle.trim();
    const address = locAddress.trim();
    const location: ApiLocation = (title || address)
      ? {
        mediaType: 'venue',
        geo: { lat, long, accessHash: '0' },
        title: title || address,
        address: address || title,
        provider: '',
        venueId: '',
        venueType: '',
      }
      : {
        mediaType: 'geo',
        geo: { lat, long, accessHash: '0' },
      };
    sendMessage({
      messageList: {
        chatId,
        threadId: threadId ?? MAIN_THREAD_ID,
        type: messageListType,
      },
      location,
    });
    setLocTitle('');
    setLocAddress('');
    closeLocationModal();
  });

  const handleContactMenuClick = useLastCallback(() => {
    closeAttachMenu();
    if (!allowContactShare) return;
    openContactModal();
  });

  const handleSendContactCard = useLastCallback((contact: ApiContact) => {
    if (!allowContactShare) {
      closeContactModal();
      return;
    }
    sendMessage({
      messageList: {
        chatId,
        threadId: threadId ?? MAIN_THREAD_ID,
        type: messageListType,
      },
      contact,
    });
    setContactFirstName('');
    setContactLastName('');
    setContactPhone('');
    closeContactModal();
  });

  const handleSubmitManualContact = useLastCallback(() => {
    const firstName = contactFirstName.trim();
    const lastName = contactLastName.trim();
    const phoneNumber = contactPhone.trim();
    if (!firstName && !phoneNumber) {
      showNotification({ message: '请至少填写联系人姓名或电话号码' });
      return;
    }
    handleSendContactCard({
      mediaType: 'contact',
      firstName: firstName || phoneNumber,
      lastName,
      phoneNumber,
      userId: '0',
    });
  });

  const quickContacts = useMemo(() => {
    if (!isContactModalOpen) return [];
    const global = getGlobal();
    const ids = global.contactList?.userIds || [];
    return ids
      .map((id) => global.users.byId[id])
      .filter((u): u is NonNullable<typeof u> => Boolean(u && !u.isSelf && (u.firstName || u.phoneNumber)))
      .slice(0, 30);
  }, [isContactModalOpen]);

  if (!isButtonVisible && !isDateModalOpen && !isLocationModalOpen && !isContactModalOpen) {
    return undefined;
  }

  return (
    <div className="AttachMenu">
      {isButtonVisible && (
        <>
          {
            editingMessage && canEditMedia && !isRichInputExpanded ? (
              <ResponsiveHoverButton
                id="replace-menu-button"
                className={buildClassName('AttachMenu--button composer-action-button', isAttachMenuOpen && 'activated')}
                round
                color="translucent"
                onActivate={handleToggleAttachMenu}
                ariaLabel={lang('AriaReplaceAttachment')}
                ariaControls="replace-menu-controls"
                hasPopup
              >
                <Icon name="replace" />
              </ResponsiveHoverButton>
            ) : (
              <ResponsiveHoverButton
                id="attach-menu-button"
                testId="attach-button"
                disabled={Boolean(editingMessage && (!isRichInputExpanded || canEditMedia))}
                className={buildClassName('AttachMenu--button composer-action-button', isAttachMenuOpen && 'activated')}
                round
                color="translucent"
                onActivate={handleToggleAttachMenu}
                ariaLabel={lang('AriaAddAttachment')}
                ariaControls="attach-menu-controls"
                hasPopup
              >
                <Icon name="attach" />
              </ResponsiveHoverButton>
            )
          }
          <Menu
            id="attach-menu-controls"
            isOpen={isMenuOpen}
            autoClose
            positionX={menuPositionX}
            positionY="bottom"
            onClose={closeAttachMenu}
            className="AttachMenu--menu fluid"
            onCloseAnimationEnd={closeAttachMenu}
            onMouseEnter={!IS_TOUCH_ENV ? handleMouseEnter : undefined}
            onMouseLeave={!IS_TOUCH_ENV ? handleMouseLeave : undefined}
            noCloseOnBackdrop={!IS_TOUCH_ENV}
            ariaLabelledBy="attach-menu-button"
          >
            {/*
           ** Using ternary operator here causes some attributes from first clause
           ** transferring to the fragment content in the second clause
           */}
            {!canAttachMedia && (
              <MenuItem className="media-disabled" disabled>
                {lang(messageListType === 'scheduled' && paidMessagesStars
                  ? 'DescriptionScheduledPaidMediaNotAllowed'
                  : 'DescriptionRestrictedMedia')}
              </MenuItem>
            )}
            {canAttachMedia && canAttachFiles && (
              <>
                {canSendVideoOrPhoto && !isFile && (
                  <MenuItem icon="media" onClick={handleQuickSelect} testId="attach-media">
                    {lang(canSendVideoAndPhoto ? 'AttachmentMenuPhotoOrVideo'
                      : (effectivePhotos ? 'AttachPhoto' : 'AttachVideo'))}
                  </MenuItem>
                )}
                {((effectiveDocuments || effectiveAudios) && !isPhotoOrVideo)
                  && (
                    <MenuItem icon="document" onClick={handleDocumentSelect} testId="attach-document">
                      {lang(!effectiveDocuments && effectiveAudios ? 'InputAttachPopoverMusic' : 'AttachDocument')}
                    </MenuItem>
                  )}
                {effectiveAudios && !editingMessage && !isPhotoOrVideo && (
                  <MenuItem icon="music-note" onClick={handleMusicSelect} testId="attach-music">
                    {lang('AttachMusic')}
                  </MenuItem>
                )}
                {effectiveDocuments && shouldCollectDebugLogs && (
                  <MenuItem icon="bug" onClick={handleSendLogs}>
                    {lang('DebugSendLogs')}
                  </MenuItem>
                )}
              </>
            )}
            {canAttachMedia && !editingMessage && allowLocationShare && (
              <MenuItem icon="location" onClick={handleLocationMenuClick} testId="attach-location">
                {lang('AttachLocation')}
              </MenuItem>
            )}
            {canAttachMedia && !editingMessage && allowContactShare && (
              <MenuItem icon="user" onClick={handleContactMenuClick} testId="attach-contact">
                {lang('AttachContact')}
              </MenuItem>
            )}
            {effectivePolls && !editingMessage && (
              <MenuItem icon="poll" onClick={handlePollCreate}>{lang('Poll')}</MenuItem>
            )}
            {canAttachToDoLists && isAllowed('allow_todo_lists') && !editingMessage && (
              <MenuItem icon="select" onClick={onTodoListCreate}>{lang('TitleToDoList')}</MenuItem>
            )}
            {canInsertDate && !editingMessage && (
              <MenuItem icon="calendar" onClick={handleDateMenuClick}>{lang('GiftInfoDate')}</MenuItem>
            )}
            {false && canSendMoney && !editingMessage && (
              <MenuItem icon="gram-outline" onClick={handleSendGram}>{lang('WalletSendMoney')}</MenuItem>
            )}

            {!editingMessage && !canEditMedia && !isScheduled && Boolean(bots?.length) && (
              <>
                <MenuSeparator />
                {bots.map((bot) => (
                  <AttachBotItem
                    bot={bot}
                    chatId={chatId}
                    threadId={threadId}
                    theme={theme}
                    onMenuOpened={markAttachmentBotMenuOpen}
                    onMenuClosed={unmarkAttachmentBotMenuOpen}
                  />
                ))}
              </>
            )}
          </Menu>
        </>
      )}
      <FormattedDateModal
        isOpen={isDateModalOpen}
        onClose={closeDateModal}
        onSubmit={onDateInsert}
      />
      <Modal
        isOpen={isLocationModalOpen}
        onClose={closeLocationModal}
        title={lang('AttachLocation')}
        hasCloseButton
      >
        <div className="modal-content">
          <Button
            size="smaller"
            color="secondary"
            isLoading={isLocating}
            onClick={handleRequestBrowserLocation}
            className="mb-3"
          >
            获取当前位置
          </Button>
          <InputText
            label="纬度 (Latitude)"
            value={locLat}
            onChange={(e) => setLocLat(e.currentTarget.value)}
            placeholder="例如 31.2304"
          />
          <InputText
            label="经度 (Longitude)"
            value={locLong}
            onChange={(e) => setLocLong(e.currentTarget.value)}
            placeholder="例如 121.4737"
          />
          <InputText
            label="地点名称（可选）"
            value={locTitle}
            onChange={(e) => setLocTitle(e.currentTarget.value)}
          />
          <InputText
            label="详细地址（可选）"
            value={locAddress}
            onChange={(e) => setLocAddress(e.currentTarget.value)}
          />
          <div className="dialog-buttons mt-3">
            <Button isText onClick={closeLocationModal}>{lang('Cancel')}</Button>
            <Button isText onClick={handleSubmitLocation}>{lang('Send')}</Button>
          </div>
        </div>
      </Modal>
      <Modal
        isOpen={isContactModalOpen}
        onClose={closeContactModal}
        title={lang('AttachContact')}
        hasCloseButton
      >
        <div className="modal-content">
          {quickContacts.length > 0 && (
            <div className="mb-3" style="max-height: 180px; overflow-y: auto;">
              {quickContacts.map((u) => (
                <Button
                  key={u.id}
                  size="smaller"
                  color="translucent"
                  className="mb-1"
                  onClick={() => handleSendContactCard({
                    mediaType: 'contact',
                    firstName: u.firstName || u.phoneNumber || '联系人',
                    lastName: u.lastName || '',
                    phoneNumber: u.phoneNumber || '',
                    userId: u.id,
                  })}
                >
                  {[u.firstName, u.lastName].filter(Boolean).join(' ')}{u.phoneNumber ? ` (${u.phoneNumber})` : ''}
                </Button>
              ))}
            </div>
          )}
          <InputText
            label="姓名"
            value={contactFirstName}
            onChange={(e) => setContactFirstName(e.currentTarget.value)}
          />
          <InputText
            label="备注/姓氏（可选）"
            value={contactLastName}
            onChange={(e) => setContactLastName(e.currentTarget.value)}
          />
          <InputText
            label="电话号码"
            value={contactPhone}
            onChange={(e) => setContactPhone(e.currentTarget.value)}
          />
          <div className="dialog-buttons mt-3">
            <Button isText onClick={closeContactModal}>{lang('Cancel')}</Button>
            <Button isText onClick={handleSubmitManualContact}>{lang('Send')}</Button>
          </div>
        </div>
      </Modal>
    </div>
  );
};

export default memo(AttachMenu);
