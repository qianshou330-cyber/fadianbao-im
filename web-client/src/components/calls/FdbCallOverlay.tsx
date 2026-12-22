// Official Telegram-style glassmorphic 1v1 WebRTC Audio/Video & Screen Share Call Overlay
import { memo, useEffect, useRef, useState } from '../../lib/teact/teact';

import type { GlobalState } from '../../global/types';

import { useFdbFeatureFlags } from '../../api/fadianbao/featureFlags';
import { type ActiveCallState, webrtcCallManager } from '../../api/fadianbao/webrtcCall';

import useSelector from '../../hooks/data/useSelector';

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
  const [, setTick] = useState(0);
  const remoteVideoRef = useRef<HTMLVideoElement>();
  const localVideoRef = useRef<HTMLVideoElement>();

  useEffect(() => webrtcCallManager.subscribe(setCallState), []);

  useEffect(() => {
    if (callState?.phase !== 'connected') return undefined;
    const id = window.setInterval(() => setTick((t) => t + 1), 1000);
    return () => window.clearInterval(id);
  }, [callState?.phase]);

  useEffect(() => {
    if (remoteVideoRef.current && callState?.remoteStream) {
      remoteVideoRef.current.srcObject = callState.remoteStream;
    }
  }, [callState?.remoteStream]);

  useEffect(() => {
    if (localVideoRef.current && callState?.localStream) {
      localVideoRef.current.srcObject = callState.localStream;
    }
  }, [callState?.localStream]);

  if (isScreenLocked || !callState) return undefined;

  const phaseLabel = callState.error
    || (callState.phase === 'incoming'
      ? (callState.isVideo ? '邀请你视频通话…' : '邀请你语音通话…')
      : callState.phase === 'outgoing'
        ? '正在等待对方接听…'
        : callState.phase === 'connecting'
          ? '正在建立点对点加密通道…'
          : formatElapsed(callState.startedAt));

  return (
    <div
      style="position:fixed;inset:0;z-index:2500;background:rgba(15,23,42,0.88);backdrop-filter:blur(18px);display:flex;flex-direction:column;align-items:center;justify-content:center;color:#fff;padding:max(16px,env(safe-area-inset-top)) 16px max(16px,env(safe-area-inset-bottom));"
      role="dialog"
      aria-label="发电报音视频通话"
    >
      <div style="position:relative;width:100%;max-width:720px;min-height:min(76vh,480px);max-height:92vh;border-radius:24px;overflow:hidden;background:linear-gradient(145deg,#181b22 0%,#0b0d11 100%);box-shadow:0 24px 64px rgba(0,0,0,0.5);display:flex;flex-direction:column;align-items:center;justify-content:space-between;padding:28px 20px 24px;">
        {callState.remoteStream && (
          <video
            ref={remoteVideoRef}
            autoPlay
            playsInline
            style="position:absolute;inset:0;width:100%;height:100%;object-fit:cover;opacity:0.95;"
          />
        )}

        {callState.localStream && callState.isVideo && !callState.isCameraOff && (
          <video
            ref={localVideoRef}
            autoPlay
            muted
            playsInline
            style="position:absolute;bottom:92px;right:14px;width:clamp(88px,24vw,144px);height:clamp(108px,30vw,180px);border-radius:12px;object-fit:cover;border:2px solid rgba(255,255,255,0.38);box-shadow:0 8px 20px rgba(0,0,0,0.45);z-index:3;pointer-events:none;"
          />
        )}

        <div style="position:relative;z-index:2;text-align:center;max-width:100%;padding:0 12px;">
          <div style="width:72px;height:72px;border-radius:50%;margin:0 auto 12px;background:linear-gradient(135deg,#3390ec,#1d6fc2);display:flex;align-items:center;justify-content:center;font-size:30px;font-weight:700;">
            {(callState.peerName || 'U').slice(0, 1).toUpperCase()}
          </div>
          <div style="font-size:22px;font-weight:600;margin-bottom:6px;word-break:break-word;">{callState.peerName}</div>
          <div style="font-size:14px;color:rgba(255,255,255,0.8);">{phaseLabel}</div>
        </div>

        <div style="position:relative;z-index:4;display:flex;align-items:center;gap:12px;flex-wrap:wrap;justify-content:center;width:100%;">
          {callState.phase === 'incoming' ? (
            <>
              <button
                type="button"
                onClick={() => void webrtcCallManager.acceptCall()}
                style="padding:12px 28px;border:none;border-radius:999px;background:#10b981;color:#fff;font-size:15px;font-weight:600;cursor:pointer;"
              >
                接听通话
              </button>
              <button
                type="button"
                onClick={() => webrtcCallManager.hangUp()}
                style="padding:12px 28px;border:none;border-radius:999px;background:#ef4444;color:#fff;font-size:15px;font-weight:600;cursor:pointer;"
              >
                拒接
              </button>
            </>
          ) : (
            <>
              <button
                type="button"
                onClick={() => void webrtcCallManager.toggleMute()}
                style={`padding:11px 18px;border:none;border-radius:999px;background:${callState.isMuted ? '#f59e0b' : 'rgba(255,255,255,0.18)'};color:#fff;font-size:14px;cursor:pointer;`}
              >
                {callState.isMuted ? '已静音' : '静音'}
              </button>
              {callState.isVideo && (
                <button
                  type="button"
                  onClick={() => void webrtcCallManager.toggleCamera()}
                  style={`padding:11px 18px;border:none;border-radius:999px;background:${callState.isCameraOff ? '#f59e0b' : 'rgba(255,255,255,0.18)'};color:#fff;font-size:14px;cursor:pointer;`}
                >
                  {callState.isCameraOff ? '摄像头已关' : '关闭镜头'}
                </button>
              )}
              {isAllowed('allow_screen_share') && (
                <button
                  type="button"
                  onClick={() => void webrtcCallManager.toggleScreenShare()}
                  style={`padding:11px 18px;border:none;border-radius:999px;background:${callState.isScreenSharing ? '#3390ec' : 'rgba(255,255,255,0.18)'};color:#fff;font-size:14px;cursor:pointer;`}
                >
                  {callState.isScreenSharing ? '共享中' : '共享屏幕'}
                </button>
              )}
              <button
                type="button"
                onClick={() => webrtcCallManager.hangUp()}
                style="padding:11px 24px;border:none;border-radius:999px;background:#ef4444;color:#fff;font-size:14px;font-weight:600;cursor:pointer;"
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
