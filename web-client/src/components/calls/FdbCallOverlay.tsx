// Official Telegram-style dark frosted-glass 1v1 WebRTC Audio/Video & Screen Share Call Overlay
import { memo, useCallback, useEffect, useRef, useState } from '../../lib/teact/teact';

import type { GlobalState } from '../../global/types';

import { useFdbFeatureFlags } from '../../api/fadianbao/featureFlags';
import { type ActiveCallState, webrtcCallManager } from '../../api/fadianbao/webrtcCall';
import { selectPeer } from '../../global/selectors';

import useSelector from '../../hooks/data/useSelector';

import Avatar from '../common/Avatar';
import Icon from '../common/icons/Icon';

function selectIsScreenLocked(global: GlobalState) {
  return Boolean(global.passcode?.isScreenLocked);
}

function formatElapsed(startedAt?: number) {
  if (!startedAt) return '00:00';
  const total = Math.max(0, Math.floor((Date.now() - startedAt) / 1000));
  const mins = String(Math.floor(total / 60)).padStart(2, '0');
  const secs = String(total % 60).padStart(2, '0');
  return `${mins}:${secs}`;
}

const FdbCallOverlay = () => {
  const isScreenLocked = useSelector(selectIsScreenLocked);
  const { isAllowed } = useFdbFeatureFlags();
  const [callState, setCallState] = useState<ActiveCallState | undefined>(() => webrtcCallManager.getState());
  const [isMinimized, setIsMinimized] = useState(false);
  const [, setTick] = useState(0);
  const remoteVideoRef = useRef<HTMLVideoElement>();
  const localVideoRef = useRef<HTMLVideoElement>();

  const peer = useSelector(useCallback(
    (global: GlobalState) => (callState?.peerTgId ? selectPeer(global, callState.peerTgId) : undefined),
    [callState?.peerTgId],
  ));

  useEffect(() => webrtcCallManager.subscribe(setCallState), []);

  useEffect(() => {
    if (!callState || callState.phase === 'incoming') {
      setIsMinimized(false);
    }
  }, [callState?.callId, callState?.phase]);

  useEffect(() => {
    if (callState?.phase !== 'connected') return undefined;
    const id = window.setInterval(() => setTick((t) => t + 1), 1000);
    return () => window.clearInterval(id);
  }, [callState?.phase]);

  useEffect(() => {
    if (remoteVideoRef.current && callState?.remoteStream) {
      if (remoteVideoRef.current.srcObject !== callState.remoteStream) {
        remoteVideoRef.current.srcObject = callState.remoteStream;
      }
      remoteVideoRef.current.play().catch(() => undefined);
    }
  }, [callState?.remoteStream, isMinimized]);

  useEffect(() => {
    if (localVideoRef.current && callState?.localStream) {
      if (localVideoRef.current.srcObject !== callState.localStream) {
        localVideoRef.current.srcObject = callState.localStream;
      }
      localVideoRef.current.play().catch(() => undefined);
    }
  }, [callState?.localStream, isMinimized, callState?.isCameraOff]);

  if (isScreenLocked || !callState) return undefined;

  const hasRemoteVideoTrack = Boolean(
    callState.remoteStream?.getVideoTracks().some((t) => t.readyState === 'live' && t.enabled),
  );
  const phaseLabel = callState.error
    || (callState.phase === 'incoming'
      ? (callState.isVideo ? '邀请你视频通话…' : '邀请你语音通话…')
      : callState.phase === 'outgoing'
        ? '正在等待对方接听…'
        : callState.phase === 'connecting'
          ? '正在建立端到端加密通道…'
          : formatElapsed(callState.startedAt));

  if (isMinimized) {
    return (
      <>
        {callState.remoteStream && (
          <video
            ref={remoteVideoRef}
            autoPlay
            playsInline
            style="position:fixed;width:1px;height:1px;opacity:0;pointer-events:none;z-index:-1;"
          />
        )}
        <div
          role="dialog"
          aria-label="最小化通话浮窗"
          onClick={() => setIsMinimized(false)}
          style={
            'position:fixed;top:max(14px,env(safe-area-inset-top));right:16px;z-index:2500;'
            + 'display:flex;align-items:center;gap:10px;padding:8px 12px 8px 10px;border-radius:999px;'
            + 'background:rgba(16,20,30,0.86);backdrop-filter:blur(22px) saturate(160%);'
            + '-webkit-backdrop-filter:blur(22px) saturate(160%);'
            + 'border:1px solid rgba(255,255,255,0.16);box-shadow:0 12px 32px rgba(0,0,0,0.42);'
            + 'color:#fff;cursor:pointer;max-width:min(340px,calc(100vw - 32px));'
          }
        >
          {peer ? (
            <Avatar peer={peer} size="small" />
          ) : (
            <div style="width:34px;height:34px;border-radius:50%;background:linear-gradient(135deg,#3390ec,#1d6fc2);display:flex;align-items:center;justify-content:center;font-size:14px;font-weight:700;flex-shrink:0;">
              {(callState.peerName || 'U').slice(0, 1).toUpperCase()}
            </div>
          )}
          <div style="min-width:0;flex:1;margin-right:4px;">
            <div style="font-size:13px;font-weight:600;white-space:nowrap;overflow:hidden;text-overflow:ellipsis;">
              {callState.peerName}
            </div>
            <div style="font-size:11px;color:#4ade80;font-variant-numeric:tabular-nums;">
              {phaseLabel}
            </div>
          </div>
          <button
            type="button"
            aria-label={callState.isMuted ? '取消静音' : '静音'}
            onClick={(e) => {
              e.stopPropagation();
              void webrtcCallManager.toggleMute();
            }}
            style={`width:32px;height:32px;border:none;border-radius:50%;display:flex;align-items:center;justify-content:center;background:${callState.isMuted ? '#f59e0b' : 'rgba(255,255,255,0.16)'};color:#fff;cursor:pointer;flex-shrink:0;`}
          >
            <Icon name={callState.isMuted ? 'mute' : 'microphone'} />
          </button>
          <button
            type="button"
            aria-label="挂断通话"
            onClick={(e) => {
              e.stopPropagation();
              webrtcCallManager.hangUp();
            }}
            style="width:32px;height:32px;border:none;border-radius:50%;display:flex;align-items:center;justify-content:center;background:#ef4444;color:#fff;cursor:pointer;flex-shrink:0;"
          >
            <Icon name="phone-discard" />
          </button>
        </div>
      </>
    );
  }

  return (
    <div
      style={
        'position:fixed;inset:0;z-index:2500;background:rgba(7,10,18,0.78);'
        + 'backdrop-filter:blur(28px) saturate(160%);-webkit-backdrop-filter:blur(28px) saturate(160%);'
        + 'display:flex;flex-direction:column;align-items:center;justify-content:center;color:#fff;'
        + 'padding:max(16px,env(safe-area-inset-top)) 16px max(16px,env(safe-area-inset-bottom));'
      }
      role="dialog"
      aria-label="发电报音视频通话"
    >
      <div
        style={
          'position:relative;width:100%;max-width:740px;min-height:min(78vh,520px);max-height:92vh;'
          + 'border-radius:28px;overflow:hidden;'
          + 'background:radial-gradient(circle at 20% 15%,rgba(51,144,236,0.28),transparent 52%),'
          + 'radial-gradient(circle at 80% 85%,rgba(124,58,237,0.24),transparent 52%),'
          + 'linear-gradient(155deg,rgba(22,27,38,0.94) 0%,rgba(10,13,20,0.97) 100%);'
          + 'border:1px solid rgba(255,255,255,0.14);box-shadow:0 28px 80px rgba(0,0,0,0.58);'
          + 'display:flex;flex-direction:column;align-items:center;justify-content:space-between;padding:20px 22px 26px;'
        }
      >
        {callState.remoteStream && (
          <video
            ref={remoteVideoRef}
            autoPlay
            playsInline
            style={`position:absolute;inset:0;width:100%;height:100%;object-fit:cover;opacity:${hasRemoteVideoTrack ? '0.96' : '0'};pointer-events:none;`}
          />
        )}

        {callState.localStream && callState.isVideo && !callState.isCameraOff && (
          <video
            ref={localVideoRef}
            autoPlay
            muted
            playsInline
            style="position:absolute;bottom:104px;right:18px;width:clamp(92px,24vw,152px);height:clamp(116px,30vw,192px);border-radius:16px;object-fit:cover;border:2px solid rgba(255,255,255,0.42);box-shadow:0 10px 28px rgba(0,0,0,0.48);z-index:3;pointer-events:none;"
          />
        )}

        <div style="position:relative;z-index:3;width:100%;display:flex;align-items:center;justify-content:space-between;">
          <div style="display:flex;align-items:center;gap:6px;padding:5px 12px;border-radius:999px;background:rgba(0,0,0,0.34);backdrop-filter:blur(10px);font-size:12px;color:rgba(255,255,255,0.86);">
            <Icon name="lock" />
            <span>{callState.isVideo ? '加密视频通话' : '加密语音通话'}</span>
          </div>
          {callState.phase !== 'incoming' && (
            <button
              type="button"
              onClick={() => setIsMinimized(true)}
              aria-label="最小化通话窗口"
              style="padding:6px 14px;border:1px solid rgba(255,255,255,0.18);border-radius:999px;background:rgba(255,255,255,0.12);backdrop-filter:blur(10px);color:#fff;font-size:12px;cursor:pointer;"
            >
              收起浮窗
            </button>
          )}
        </div>

        <div style="position:relative;z-index:2;text-align:center;max-width:100%;padding:8px 16px;">
          {!hasRemoteVideoTrack && (
            <div style="display:flex;justify-content:center;margin:0 auto 14px;">
              {peer ? (
                <div style="padding:4px;border-radius:50%;background:rgba(255,255,255,0.14);box-shadow:0 12px 32px rgba(0,0,0,0.35);">
                  <Avatar peer={peer} size="giant" />
                </div>
              ) : (
                <div style="width:90px;height:90px;border-radius:50%;background:linear-gradient(135deg,#3390ec,#1d6fc2);display:flex;align-items:center;justify-content:center;font-size:34px;font-weight:700;box-shadow:0 12px 32px rgba(0,0,0,0.35);">
                  {(callState.peerName || 'U').slice(0, 1).toUpperCase()}
                </div>
              )}
            </div>
          )}
          <div style="font-size:24px;font-weight:600;margin-bottom:6px;word-break:break-word;text-shadow:0 2px 12px rgba(0,0,0,0.45);">
            {callState.peerName}
          </div>
          <div style="font-size:14px;color:rgba(255,255,255,0.84);font-variant-numeric:tabular-nums;text-shadow:0 1px 8px rgba(0,0,0,0.45);">
            {phaseLabel}
          </div>
        </div>

        <div
          style={
            'position:relative;z-index:4;display:flex;align-items:center;gap:12px;flex-wrap:wrap;justify-content:center;'
            + 'padding:12px 18px;border-radius:999px;background:rgba(15,19,28,0.58);'
            + 'backdrop-filter:blur(16px);border:1px solid rgba(255,255,255,0.12);'
          }
        >
          {callState.phase === 'incoming' ? (
            <>
              <button
                type="button"
                onClick={() => void webrtcCallManager.acceptCall()}
                style="padding:12px 28px;border:none;border-radius:999px;background:#10b981;color:#fff;font-size:15px;font-weight:600;cursor:pointer;box-shadow:0 6px 20px rgba(16,185,129,0.4);"
              >
                接听通话
              </button>
              <button
                type="button"
                onClick={() => webrtcCallManager.hangUp()}
                style="padding:12px 28px;border:none;border-radius:999px;background:#ef4444;color:#fff;font-size:15px;font-weight:600;cursor:pointer;box-shadow:0 6px 20px rgba(239,68,68,0.4);"
              >
                拒接
              </button>
            </>
          ) : (
            <>
              <button
                type="button"
                onClick={() => void webrtcCallManager.toggleMute()}
                style={`padding:11px 18px;border:none;border-radius:999px;background:${callState.isMuted ? '#f59e0b' : 'rgba(255,255,255,0.16)'};color:#fff;font-size:14px;cursor:pointer;`}
              >
                {callState.isMuted ? '已静音' : '静音'}
              </button>
              {callState.isVideo && (isAllowed('allow_video_call') || !callState.isCameraOff) && (
                <button
                  type="button"
                  onClick={() => void webrtcCallManager.toggleCamera()}
                  style={`padding:11px 18px;border:none;border-radius:999px;background:${callState.isCameraOff ? '#f59e0b' : 'rgba(255,255,255,0.16)'};color:#fff;font-size:14px;cursor:pointer;`}
                >
                  {callState.isCameraOff ? '摄像头已关' : '关闭镜头'}
                </button>
              )}
              {isAllowed('allow_screen_share') && (
                <button
                  type="button"
                  onClick={() => void webrtcCallManager.toggleScreenShare()}
                  style={`padding:11px 18px;border:none;border-radius:999px;background:${callState.isScreenSharing ? '#3390ec' : 'rgba(255,255,255,0.16)'};color:#fff;font-size:14px;cursor:pointer;`}
                >
                  {callState.isScreenSharing ? '共享中' : '共享屏幕'}
                </button>
              )}
              <button
                type="button"
                onClick={() => webrtcCallManager.hangUp()}
                style="padding:11px 24px;border:none;border-radius:999px;background:#ef4444;color:#fff;font-size:14px;font-weight:600;cursor:pointer;box-shadow:0 6px 20px rgba(239,68,68,0.38);"
              >
                挂断
              </button>
            </>
          )}
        </div>
      </div>
    </div>
  );
};

export default memo(FdbCallOverlay);
