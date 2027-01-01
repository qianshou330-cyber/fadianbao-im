import '../../../global/actions/calls';

import {
  memo, useEffect, useMemo, useRef, useState,
} from '../../../lib/teact/teact';
import { getActions, withGlobal } from '../../../global';

import type {
  GroupCallConnectionState, GroupCallParticipant as TypeGroupCallParticipant,
} from '../../../lib/vibecalls';
import type { VideoParticipant } from './hooks/useGroupCallVideoLayout';

import { fdbClient, type GroupCallCommentItem } from '../../../api/fadianbao/client';
import { useFdbFeatureFlags } from '../../../api/fadianbao/featureFlags';
import { dispatchFdbMethod } from '../../../api/fadianbao/methods';
import { IS_SCREENSHARE_SUPPORTED } from '../../../lib/vibecalls';
import { selectChat, selectTabState } from '../../../global/selectors';
import {
  selectCanInviteToActiveGroupCall,
  selectGroupCall,
  selectGroupCallParticipant,
  selectIsAdminInActiveGroupCall,
} from '../../../global/selectors/calls';
import buildClassName from '../../../util/buildClassName';
import { compact } from '../../../util/iteratees';

import useAppLayout from '../../../hooks/useAppLayout';
import useFlag from '../../../hooks/useFlag';
import { useIntersectionObserver, useIsIntersecting } from '../../../hooks/useIntersectionObserver';
import useLang from '../../../hooks/useLang';
import useLastCallback from '../../../hooks/useLastCallback';
import { useFullscreenStatus } from '../../../hooks/window/useFullscreen';
import useGroupCallVideoLayout from './hooks/useGroupCallVideoLayout';

import Button from '../../ui/Button';
import Checkbox from '../../ui/Checkbox';
import FloatingActionButton from '../../ui/FloatingActionButton';
import Modal from '../../ui/Modal';
import GroupCallParticipantList from './GroupCallParticipantList';
import GroupCallParticipantVideo from './GroupCallParticipantVideo';
import MicrophoneButton from './MicrophoneButton';

import styles from './GroupCall.module.scss';

const INTERSECTION_THROTTLE = 200;

export type OwnProps = {
  groupCallId: string;
};

type StateProps = {
  isCallPanelVisible: boolean;
  connectionState: GroupCallConnectionState;
  title?: string;
  meParticipant?: TypeGroupCallParticipant;
  participantsCount?: number;
  isAdmin: boolean;
  participants: Record<string, TypeGroupCallParticipant>;
  canInvite: boolean;
};

const GroupCall = ({
  groupCallId,
  isCallPanelVisible,
  connectionState,
  participantsCount = 0,
  title,
  meParticipant,
  isAdmin,
  participants,
  canInvite,
}: OwnProps & StateProps) => {
  const {
    toggleGroupCallVideo,
    toggleGroupCallPresentation,
    leaveGroupCall,
    toggleGroupCallPanel,
    connectToActiveGroupCall,
    playGroupCallSound,
    createGroupCallInviteLink,
  } = getActions();

  const lang = useLang();
  const containerRef = useRef<HTMLDivElement>();

  const primaryVideoContainerRef = useRef<HTMLDivElement>();
  const secondaryVideoContainerRef = useRef<HTMLDivElement>();

  const panelScrollTriggerRef = useRef<HTMLDivElement>();
  const panelRef = useRef<HTMLDivElement>();

  const [isLeaving, setIsLeaving] = useState(false);
  const isOpen = !isCallPanelVisible && !isLeaving;

  const { observe } = useIntersectionObserver({
    rootRef: panelRef,
    throttleMs: INTERSECTION_THROTTLE,
    isDisabled: !isOpen,
  });

  const hasScrolled = !useIsIntersecting(panelScrollTriggerRef, isOpen ? observe : undefined);

  const { isMobile, isLandscape } = useAppLayout();

  const [isFullscreen, openFullscreen, closeFullscreen] = useFlag();
  const [isSidebarOpen, openSidebar, closeSidebar] = useFlag(true);
  const isLandscapeLayout = Boolean(isFullscreen && isLandscape);
  const isAppFullscreen = useFullscreenStatus();

  const firstPresentation = useMemo(() => {
    return Object.values(participants).find(({ presentation }) => presentation);
  }, [participants]);
  const videoParticipants = useMemo(() => Object.values(participants)
    .filter(({ video, presentation }) => video || presentation)
    .flatMap(({ id, video, presentation }) => compact([
      video ? {
        id,
        type: 'video' as const,
      } : undefined,
      presentation ? {
        id,
        type: 'screen' as const,
      } : undefined,
    ])),
  [participants]);
  const hasVideoParticipants = videoParticipants.length > 0;

  const groupCallTitle = title || lang('VoipGroupVoiceChat');
  const membersString = lang('Participants', {
    count: lang.number(participantsCount),
  }, { pluralValue: participantsCount });

  const [isConfirmLeaveModalOpen, openConfirmLeaveModal, closeConfirmLeaveModal] = useFlag();
  const [isEndGroupCallModal, setIsEndGroupCallModal] = useState(false);
  const [shouldEndGroupCall, setShouldEndGroupCall] = useState(false);

  const fdbFlags = useFdbFeatureFlags();
  const allowGroupCall = fdbFlags.isAllowed('allow_group_call');
  const allowVideoCall = fdbFlags.isAllowed('allow_video_call');
  const allowScreenShare = fdbFlags.isAllowed('allow_screen_share');
  const allowGroupCallComments = fdbFlags.isAllowed('allow_group_call_comments');

  const [isCommentsOpen, setIsCommentsOpen] = useState(false);
  const [commentDraft, setCommentDraft] = useState('');
  const [isSendingComment, setIsSendingComment] = useState(false);
  const [comments, setComments] = useState<GroupCallCommentItem[]>(() => (
    allowGroupCallComments ? fdbClient.getGroupCallComments(groupCallId) : []
  ));

  const hasVideo = meParticipant?.hasVideoStream;
  const hasPresentation = meParticipant?.hasPresentationStream;
  const hasAudioStream = meParticipant?.hasAudioStream;
  const isConnecting = connectionState !== 'connected';
  const canSelfUnmute = meParticipant?.canSelfUnmute;
  const canRequestToSpeak = !canSelfUnmute && !hasAudioStream;

  useEffect(() => {
    if (!allowGroupCallComments || !groupCallId) {
      setIsCommentsOpen(false);
      setCommentDraft('');
      setComments([]);
      return undefined;
    }
    let cancelled = false;
    setComments(fdbClient.getGroupCallComments(groupCallId));
    const unsubscribe = fdbClient.subscribeGroupCallComments((updatedCallId, nextComments) => {
      if (!cancelled && updatedCallId === groupCallId) {
        setComments(nextComments);
      }
    });
    void dispatchFdbMethod('fetchGroupCallComments', [{ callId: groupCallId, limit: 60 }])
      .then(() => {
        if (!cancelled) {
          setComments(fdbClient.getGroupCallComments(groupCallId));
        }
      })
      .catch(() => undefined);
    return () => {
      cancelled = true;
      unsubscribe();
    };
  }, [allowGroupCallComments, groupCallId]);

  useEffect(() => {
    if (!allowGroupCall) {
      closeConfirmLeaveModal();
      leaveGroupCall({ shouldDiscard: false });
      return;
    }
    if (!allowVideoCall && hasVideo) {
      toggleGroupCallVideo({ value: false });
    }
    if (!allowScreenShare && hasPresentation) {
      toggleGroupCallPresentation({ value: false });
    }
  }, [
    allowGroupCall, allowVideoCall, allowScreenShare,
    hasVideo, hasPresentation, closeConfirmLeaveModal,
    leaveGroupCall, toggleGroupCallVideo, toggleGroupCallPresentation,
  ]);

  useEffect(() => {
    if (connectionState === 'connected') {
      playGroupCallSound({ sound: 'join' });
    } else if (connectionState === 'reconnecting') {
      playGroupCallSound({ sound: 'connecting' });
    }
  }, [connectionState]);

  const handleCloseConfirmLeaveModal = useLastCallback(() => {
    closeConfirmLeaveModal();
    setIsEndGroupCallModal(false);
  });

  const handleToggleFullscreen = useLastCallback(() => {
    if (!containerRef.current || isMobile) return;

    if (isFullscreen) {
      closeFullscreen();
    } else {
      openFullscreen();
    }
  });

  const handleToggleSidebar = useLastCallback(() => {
    if (isSidebarOpen) {
      closeSidebar();
    } else {
      openSidebar();
    }
  });

  const handleToggleGroupCallPanel = useLastCallback(() => {
    toggleGroupCallPanel();
  });

  const handleInviteMember = useLastCallback(() => {
    createGroupCallInviteLink();
  });

  const handleClickVideo = useLastCallback(() => {
    if (!hasVideo && !allowVideoCall) return;
    toggleGroupCallVideo();
  });

  useEffect(() => {
    connectToActiveGroupCall();
  }, [connectToActiveGroupCall, groupCallId]);

  const handleLeaveGroupCall = useLastCallback(() => {
    if (isAdmin && !isConfirmLeaveModalOpen) {
      openConfirmLeaveModal();
      return;
    }
    playGroupCallSound({ sound: 'leave' });
    setIsLeaving(true);
    closeConfirmLeaveModal();
  });

  const handleCloseAnimationEnd = useLastCallback(() => {
    if (!isLeaving) return;

    leaveGroupCall({
      shouldDiscard: shouldEndGroupCall,
    });
  });

  const handleToggleGroupCallPresentation = useLastCallback(() => {
    if (!hasPresentation && !allowScreenShare) return;
    toggleGroupCallPresentation();
  });

  const handleToggleComments = useLastCallback(() => {
    if (!allowGroupCallComments) return;
    setIsCommentsOpen((prev) => !prev);
  });

  const handleSendCommentText = useLastCallback(async (rawText: string) => {
    if (!allowGroupCallComments || isSendingComment) return;
    const text = rawText.trim();
    if (!text) return;
    setIsSendingComment(true);
    try {
      const res = await dispatchFdbMethod('sendGroupCallMessage', [{
        call: { id: groupCallId },
        message: { text },
      }]);
      if (res !== false && rawText === commentDraft) {
        setCommentDraft('');
      }
    } catch (err: any) {
      fdbClient.showToast(String(err?.data?.message || err?.message || '发送评论失败'));
    } finally {
      setIsSendingComment(false);
    }
  });

  const handleCommentSubmit = useLastCallback((e: React.FormEvent<HTMLFormElement>) => {
    e.preventDefault();
    void handleSendCommentText(commentDraft);
  });

  const handleDeleteComment = useLastCallback(async (commentId: string, commentFromUid?: string) => {
    const isOwnComment = Boolean(fdbClient.currentUser?.uid) && commentFromUid === fdbClient.currentUser?.uid;
    if (!isAdmin && !isOwnComment) return;
    try {
      await dispatchFdbMethod('deleteGroupCallMessages', [{
        call: { id: groupCallId },
        messageIds: [commentId],
      }]);
    } catch (err: any) {
      fdbClient.showToast(String(err?.data?.message || err?.message || '删除评论失败'));
    }
  });

  const canPinVideo = videoParticipants.length > 1 && !isMobile;
  const isLandscapeWithVideos = isLandscapeLayout && hasVideoParticipants;
  const [pinnedVideo, setPinnedVideo] = useState<VideoParticipant | undefined>(undefined);
  const {
    videoLayout,
    panelOffset,
  } = useGroupCallVideoLayout({
    primaryContainerRef: primaryVideoContainerRef,
    secondaryContainerRef: secondaryVideoContainerRef,
    videoParticipants,
    isLandscapeLayout,
    pinnedVideo,
  });

  const handleSetPinnedVideo = useLastCallback((video: VideoParticipant | undefined) => {
    setPinnedVideo(video);
    if (video && !isFullscreen) {
      openFullscreen();
    }
  });

  const handleOpenFirstPresentation = useLastCallback(() => {
    if (!firstPresentation) return;

    setPinnedVideo({
      id: firstPresentation.id,
      type: 'screen',
    });
  });

  useEffect(handleOpenFirstPresentation, [handleOpenFirstPresentation, Boolean(firstPresentation)]);

  useEffect(() => {
    if (!pinnedVideo) return;
    if (!videoParticipants.some((l) => l.type === pinnedVideo.type && l.id === pinnedVideo.id)) {
      setPinnedVideo(undefined);
    }
  }, [pinnedVideo, videoLayout, videoParticipants]);

  return (
    <Modal
      isOpen={isOpen}
      onClose={toggleGroupCallPanel}
      className={buildClassName(
        styles.root,
        (isFullscreen || isMobile) && styles.fullscreen,
        isAppFullscreen && styles.appFullscreen,
        isLandscapeLayout && styles.landscape,
        !hasVideoParticipants && styles.noVideoParticipants,
        !isLandscapeLayout && styles.portrait,
        !isSidebarOpen && isLandscapeWithVideos && styles.noSidebar,
      )}
      dialogRef={containerRef}
      onCloseAnimationEnd={handleCloseAnimationEnd}
    >
      {isLandscapeWithVideos && (
        <div className={styles.videos}>
          <div className={styles.videosHeader}>
            {!isMobile && (
              <Button
                round
                size="smaller"
                color="translucent"
                onClick={handleToggleFullscreen}
                className={buildClassName(styles.headerButton, styles.firstButton)}
                ariaLabel={lang(isFullscreen ? 'AccExitFullscreen' : 'AccSwitchToFullscreen')}
                iconName={isFullscreen ? 'smallscreen' : 'fullscreen'}
              />
            )}

            <h3 className={buildClassName(styles.title, styles.bigger)}>
              {title || lang('VoipGroupVoiceChat')}
            </h3>

            {isLandscapeWithVideos && !isSidebarOpen && (
              <Button
                round
                size="smaller"
                color="translucent"
                className={buildClassName(styles.headerButton, styles.videosHeaderLastButton)}
                onClick={handleToggleSidebar}
                ariaLabel={lang('AccDescrExpandPanel')}
                iconName="sidebar"
              />
            )}
          </div>

          <div
            className={styles.videosContent}
            ref={primaryVideoContainerRef}
          />
        </div>
      )}

      <div className={styles.panelWrapper} ref={panelRef}>
        <div className={buildClassName(styles.panel, 'custom-scroll')}>
          <div className={styles.panelScrollTrigger} ref={panelScrollTriggerRef} />

          <div className={buildClassName(styles.panelHeader, hasScrolled && styles.scrolled)}>
            {!isLandscapeWithVideos && !isMobile && (
              <Button
                round
                size="smaller"
                color="translucent"
                ripple={!isMobile}
                className={buildClassName(
                  styles.firstButton,
                  styles.headerButton,
                )}
                onClick={handleToggleFullscreen}
                ariaLabel={lang('AccSwitchToFullscreen')}
                iconName="fullscreen"
              />
            )}

            {isMobile && (
              <Button
                round
                size="smaller"
                color="translucent"
                onClick={handleToggleGroupCallPanel}
                className={buildClassName(styles.headerButton, styles.firstButton)}
                ariaLabel={lang('Close')}
                iconName="close"
              />
            )}

            {isLandscapeWithVideos && (
              <Button
                round
                size="smaller"
                ripple={!isMobile}
                className={buildClassName(
                  styles.firstButton,
                  styles.headerButton,
                )}
                color="translucent"
                onClick={handleToggleSidebar}
                ariaLabel={lang('AccDescrCollapsePanel')}
                iconName="sidebar"
              />
            )}

            <div className={styles.panelHeaderText}>
              <h3 className={buildClassName(styles.title, isLandscapeWithVideos && styles.bigger)}>
                {isLandscapeWithVideos ? membersString : groupCallTitle}
              </h3>
              {!isLandscapeWithVideos && (
                <span className={styles.subtitle}>
                  {membersString}
                </span>
              )}
            </div>

            {!isLandscapeWithVideos && canInvite && (
              <Button
                round
                size="smaller"
                ripple={!isMobile}
                className={buildClassName(
                  styles.lastButton,
                  styles.headerButton,
                )}
                color="translucent"
                onClick={handleInviteMember}
                ariaLabel={lang('VoipGroupInviteMember')}
                iconName="add-user"
              />
            )}
          </div>

          <div className={styles.participants}>
            <div
              className={styles.participantVideos}
              ref={secondaryVideoContainerRef}
              style={`height: ${panelOffset}px;`}
            >
              {videoLayout.map((layout) => {
                const participant = participants[layout.participantId];
                if (!layout.isRemounted || !participant) {
                  return (
                    <div
                      teactOrderKey={layout.orderKey}
                      key={`${layout.participantId}_${layout.type}`}
                    />
                  );
                }

                return (
                  <GroupCallParticipantVideo
                    teactOrderKey={layout.orderKey}
                    key={`${layout.participantId}_${layout.type}`}
                    layout={layout}
                    canPin={canPinVideo}
                    setPinned={handleSetPinnedVideo}
                    pinnedVideo={pinnedVideo}
                    participant={participant}
                  />
                );
              })}
            </div>
            <GroupCallParticipantList
              panelOffset={panelOffset}
              isLandscape={isLandscapeWithVideos}
            />
          </div>
        </div>

        <FloatingActionButton
          key="add-participant"
          isShown={isLandscapeWithVideos && canInvite}
          onClick={handleInviteMember}
          className={styles.addParticipantButton}
          ariaLabel={lang('VoipGroupInviteMember')}
          iconName="add-user-filled"
        />
      </div>

      <div className={styles.mainVideoContainer}>
        {videoLayout.map((layout) => {
          const participant = participants[layout.participantId];
          if (layout.isRemounted || !participant) {
            return (
              <div
                teactOrderKey={layout.orderKey}
                key={`${layout.participantId}_${layout.type}`}
              />
            );
          }
          return (
            <GroupCallParticipantVideo
              teactOrderKey={layout.orderKey}
              key={`${layout.participantId}_${layout.type}`}
              layout={layout}
              canPin={canPinVideo}
              setPinned={handleSetPinnedVideo}
              pinnedVideo={pinnedVideo}
              participant={participant}
              className={styles.video}
            />
          );
        })}
      </div>

      {allowGroupCallComments && isCommentsOpen && (
        <div className={styles.commentsOverlay}>
          <div className={styles.commentsHeader}>
            <span className={styles.commentsTitle}>实时弹幕 ({comments.length})</span>
            <Button
              round
              size="tiny"
              color="translucent"
              iconName="close"
              ariaLabel={lang('Close')}
              onClick={handleToggleComments}
            />
          </div>
          <div className={buildClassName(styles.commentsList, 'custom-scroll')}>
            {comments.length === 0 ? (
              <div className={styles.commentsEmpty}>发送一条弹幕或快捷表情互动吧</div>
            ) : comments.map((comment) => (
              <div key={comment.id} className={styles.commentItem}>
                <div className={styles.commentBody}>
                  <span className={styles.commentAuthor}>
                    {comment.fromName}
                    {comment.fromAdmin ? ' · 管理员' : ''}
                  </span>
                  <span className={buildClassName(styles.commentText, comment.isEmojiOnly && styles.commentEmoji)}>
                    {comment.text}
                  </span>
                </div>
                {(isAdmin || (Boolean(fdbClient.currentUser?.uid) && comment.fromUid === fdbClient.currentUser?.uid)) && (
                  <Button
                    round
                    size="tiny"
                    color="translucent"
                    iconName="delete"
                    ariaLabel="删除弹幕"
                    onClick={() => handleDeleteComment(comment.id, comment.fromUid)}
                  />
                )}
              </div>
            ))}
          </div>
          <div className={styles.commentQuickEmojis}>
            {['👏', '🔥', '❤️', '😂', '👍'].map((emoji) => (
              <button
                key={emoji}
                type="button"
                className={styles.commentQuickEmojiButton}
                disabled={isSendingComment}
                onClick={() => handleSendCommentText(emoji)}
              >
                {emoji}
              </button>
            ))}
          </div>
          <form className={styles.commentForm} onSubmit={handleCommentSubmit}>
            <input
              type="text"
              className={styles.commentInput}
              placeholder="发送实时弹幕..."
              maxLength={200}
              value={commentDraft}
              onInput={(e) => setCommentDraft((e.target as HTMLInputElement).value)}
              disabled={isSendingComment}
            />
            <Button
              round
              size="tiny"
              color="primary"
              type="submit"
              iconName="send"
              ariaLabel="发送弹幕"
              disabled={isSendingComment || !commentDraft.trim()}
            />
          </form>
        </div>
      )}

      <div className={styles.actions}>
        {allowVideoCall && (
          <Button
            round
            size="default"
            ripple
            className={buildClassName(
              styles.actionButton,
              !hasAudioStream && styles.muted,
              canRequestToSpeak && styles.canRequestToSpeak,
            )}
            onClick={handleClickVideo}
            ariaLabel={lang(hasVideo ? 'CallStopVideo' : 'CallStartVideo')}
            disabled={isConnecting}
            iconName={!hasVideo ? 'video-stop' : 'video'}
          />
        )}

        {allowScreenShare && (
          <Button
            round
            size="default"
            ripple
            className={buildClassName(
              styles.actionButton,
              !hasAudioStream && styles.muted,
              canRequestToSpeak && styles.canRequestToSpeak,
            )}
            onClick={handleToggleGroupCallPresentation}
            ariaLabel={lang(hasPresentation ? 'GroupCallScreenShareStop' : 'VoipChatStartScreenCapture')}
            disabled={isConnecting || !IS_SCREENSHARE_SUPPORTED}
            iconName={!hasPresentation ? 'share-screen-stop' : 'share-screen'}
          />
        )}

        <MicrophoneButton className={styles.actionButton} />

        {allowGroupCallComments && (
          <Button
            round
            size="default"
            ripple
            className={buildClassName(
              styles.actionButton,
              isCommentsOpen && styles.commentsActiveButton,
            )}
            onClick={handleToggleComments}
            ariaLabel="实时弹幕"
            iconName="comments"
          />
        )}

        <Button
          round
          size="default"
          ripple
          className={buildClassName(
            styles.actionButton,
            styles.destructive,
          )}
          onClick={handleLeaveGroupCall}
          ariaLabel={lang('VoipGroupLeave')}
          iconName="close"
        />
      </div>

      <Modal
        isOpen={isConfirmLeaveModalOpen}
        onClose={handleCloseConfirmLeaveModal}
        className="error"
        title={lang(isEndGroupCallModal ? 'VoipGroupEndAlertTitle' : 'VoipGroupLeaveAlertTitle')}
      >
        <p>{lang(isEndGroupCallModal ? 'VoipGroupEndAlertText' : 'VoipGroupLeaveAlertText')}</p>
        {!isEndGroupCallModal && (
          <Checkbox
            className="dialog-checkbox"
            label={lang('VoipGroupEndChat')}
            checked={shouldEndGroupCall}
            onCheck={setShouldEndGroupCall}
          />
        )}
        <div className="dialog-buttons">
          <Button isText className="confirm-dialog-button" onClick={handleLeaveGroupCall}>
            {lang(isEndGroupCallModal ? 'VoipGroupEnd' : 'VoipGroupLeave')}
          </Button>
          <Button isText className="confirm-dialog-button" onClick={handleCloseConfirmLeaveModal}>
            {lang('Cancel')}
          </Button>
        </div>
      </Modal>
    </Modal>
  );
};

export default memo(withGlobal<OwnProps>(
  (global, { groupCallId }): Complete<StateProps> => {
    const {
      connectionState, title, participants, participantsCount, chatId,
    } = selectGroupCall(global, groupCallId) || {};

    const chat = chatId ? selectChat(global, chatId) : undefined;

    return {
      connectionState,
      title: title || chat?.title,
      participantsCount,
      meParticipant: selectGroupCallParticipant(global, groupCallId, global.currentUserId!),
      isCallPanelVisible: Boolean(selectTabState(global).isCallPanelVisible),
      isAdmin: selectIsAdminInActiveGroupCall(global),
      participants,
      canInvite: selectCanInviteToActiveGroupCall(global),
    };
  },
)(GroupCall));
