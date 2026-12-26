// Native 1v1 WebRTC Audio/Video & Screen Sharing Call Manager
// Signaled over FaDianBao Go `/api/v1/calls/signal` + `/ws` `call.signal` events

import { fdbFeatureFlags } from './featureFlags';

export type CallPhase = 'idle' | 'outgoing' | 'incoming' | 'connecting' | 'connected' | 'ended';

export interface ActiveCallState {
  callId: string;
  peerUid: string;
  peerTgId: string;
  peerName: string;
  isVideo: boolean;
  isScreenSharing: boolean;
  isMuted: boolean;
  isCameraOff: boolean;
  phase: CallPhase;
  startedAt?: number;
  error?: string;
  localStream?: MediaStream;
  remoteStream?: MediaStream;
}

type Listener = (state: ActiveCallState | undefined) => void;
type SignalSender = (targetUid: string, payload: Record<string, any>) => Promise<void>;
type IceFetcher = () => Promise<RTCIceServer[]>;

class FdbWebRTCCallManager {
  private state: ActiveCallState | undefined;
  private listeners = new Set<Listener>();
  private pc: RTCPeerConnection | undefined;
  private screenStream: MediaStream | undefined;
  private screenAddedSender: RTCRtpSender | undefined;
  private wasVideoBeforeScreenShare = false;
  private pendingOffer: RTCSessionDescriptionInit | undefined;
  private pendingCandidates: RTCIceCandidateInit[] = [];
  private sendSignal?: SignalSender;
  private fetchIce?: IceFetcher;
  private iceGraceTimer: number | undefined;
  private endedDismissTimer: number | undefined;
  private iceRestartAttempted = false;

  configure(sendSignal: SignalSender, fetchIce: IceFetcher) {
    this.sendSignal = sendSignal;
    this.fetchIce = fetchIce;
  }

  private isCallActive(callId: string, expectedPc?: RTCPeerConnection): boolean {
    if (
      !this.state
      || this.state.callId !== callId
      || this.state.phase === 'ended'
      || this.state.phase === 'idle'
    ) {
      return false;
    }
    if (expectedPc !== undefined && this.pc !== expectedPc) {
      return false;
    }
    return true;
  }

  private clearIceGraceTimer() {
    if (this.iceGraceTimer !== undefined) {
      window.clearTimeout(this.iceGraceTimer);
      this.iceGraceTimer = undefined;
    }
  }

  private clearEndedDismissTimer() {
    if (this.endedDismissTimer !== undefined) {
      window.clearTimeout(this.endedDismissTimer);
      this.endedDismissTimer = undefined;
    }
  }

  private triggerIceGracePeriod(pc: RTCPeerConnection, peerUid: string, callId: string) {
    if (!this.isCallActive(callId, pc)) return;
    if (this.iceGraceTimer !== undefined) return;

    if (!this.iceRestartAttempted) {
      this.iceRestartAttempted = true;
      try {
        if (typeof pc.restartIce === 'function') {
          pc.restartIce();
        }
      } catch {
        // ignore restartIce error
      }
      if (pc.signalingState === 'stable' && this.sendSignal) {
        void (async () => {
          try {
            const offer = await pc.createOffer({ iceRestart: true });
            if (!this.isCallActive(callId, pc) || !this.state) return;
            await pc.setLocalDescription(offer);
            if (!this.isCallActive(callId, pc) || !this.state) return;
            await this.sendSignal?.(peerUid, {
              call_id: callId,
              signal_type: 'offer',
              renegotiate: true,
              ice_restart: true,
              is_video: this.state.isVideo || this.state.isScreenSharing,
              screen: this.state.isScreenSharing,
              sdp: offer.sdp,
              type: offer.type,
            });
          } catch {
            // ignore transient ice restart offer failure
          }
        })();
      }
    }

    this.iceGraceTimer = window.setTimeout(() => {
      this.iceGraceTimer = undefined;
      if (!this.isCallActive(callId, pc)) return;
      const stillBroken = pc.iceConnectionState === 'disconnected'
        || pc.iceConnectionState === 'failed'
        || pc.connectionState === 'disconnected'
        || pc.connectionState === 'failed';
      if (stillBroken) {
        this.cleanup('通话连接已断开');
      }
    }, 5000);
  }

  subscribe(fn: Listener): () => void {
    this.listeners.add(fn);
    fn(this.state);
    return () => {
      this.listeners.delete(fn);
    };
  }

  getState() {
    return this.state;
  }

  private emit(next: ActiveCallState | undefined) {
    this.state = next;
    this.listeners.forEach((fn) => fn(next));
  }

  private async renegotiate() {
    if (!this.pc || !this.state || !this.sendSignal) return;
    const pc = this.pc;
    const callId = this.state.callId;
    if (!this.isCallActive(callId, pc)) return;
    try {
      const offer = await pc.createOffer();
      if (!this.isCallActive(callId, pc) || !this.state) return;
      await pc.setLocalDescription(offer);
      if (!this.isCallActive(callId, pc) || !this.state) return;
      await this.sendSignal(this.state.peerUid, {
        call_id: this.state.callId,
        signal_type: 'offer',
        renegotiate: true,
        is_video: this.state.isVideo || this.state.isScreenSharing,
        screen: this.state.isScreenSharing,
        sdp: offer.sdp,
        type: offer.type,
      });
    } catch {
      // ignore transient renegotiation errors if peer already disconnected
    }
  }

  private async createPeerConnection(peerUid: string, callId: string): Promise<RTCPeerConnection> {
    if (this.isCallActive(callId)) {
      this.clearIceGraceTimer();
      this.iceRestartAttempted = false;
    }
    let iceServers: RTCIceServer[] = [
      { urls: 'stun:stun.miwifi.com:3478' },
      { urls: 'stun:stun.qq.com:3478' },
      { urls: 'stun:stun.chat.bilibili.com:3478' },
    ];
    if (this.fetchIce) {
      try {
        const remoteIce = await this.fetchIce();
        if (remoteIce?.length) iceServers = remoteIce;
      } catch {
        // fallback to default STUN
      }
    }

    const pc = new RTCPeerConnection({ iceServers });
    const remoteStream = new MediaStream();

    pc.ontrack = (ev) => {
      if (!this.isCallActive(callId, pc) || !this.state) return;
      ev.streams[0]?.getTracks().forEach((t) => {
        if (!remoteStream.getTracks().some((existing) => existing.id === t.id)) {
          remoteStream.addTrack(t);
        }
      });
      if (!ev.streams.length && ev.track && !remoteStream.getTracks().some((existing) => existing.id === ev.track.id)) {
        remoteStream.addTrack(ev.track);
      }
      this.emit({ ...this.state, remoteStream });
    };

    pc.onicecandidate = (ev) => {
      if (!this.isCallActive(callId, pc)) return;
      if (ev.candidate && this.sendSignal) {
        void this.sendSignal(peerUid, {
          call_id: callId,
          signal_type: 'ice',
          candidate: ev.candidate.toJSON(),
        }).catch(() => undefined);
      }
    };

    pc.oniceconnectionstatechange = () => {
      if (!this.isCallActive(callId, pc) || !this.state) return;
      if (pc.iceConnectionState === 'connected' || pc.iceConnectionState === 'completed') {
        this.clearIceGraceTimer();
        this.iceRestartAttempted = false;
        this.emit({
          ...this.state,
          phase: 'connected',
          startedAt: this.state.startedAt || Date.now(),
        });
      } else if (pc.iceConnectionState === 'disconnected') {
        this.triggerIceGracePeriod(pc, peerUid, callId);
      } else if (pc.iceConnectionState === 'failed') {
        if (!this.iceRestartAttempted) {
          this.triggerIceGracePeriod(pc, peerUid, callId);
        } else {
          this.cleanup('通话连接已断开');
        }
      }
    };

    pc.onconnectionstatechange = () => {
      if (!this.isCallActive(callId, pc) || !this.state) return;
      if (pc.connectionState === 'connected') {
        this.clearIceGraceTimer();
        this.iceRestartAttempted = false;
        this.emit({
          ...this.state,
          phase: 'connected',
          startedAt: this.state.startedAt || Date.now(),
        });
      } else if (pc.connectionState === 'disconnected') {
        this.triggerIceGracePeriod(pc, peerUid, callId);
      } else if (pc.connectionState === 'failed') {
        if (!this.iceRestartAttempted) {
          this.triggerIceGracePeriod(pc, peerUid, callId);
        } else {
          this.cleanup('通话连接已断开');
        }
      }
    };

    if (this.isCallActive(callId)) {
      this.pc = pc;
    }
    return pc;
  }

  async startCall(peerUid: string, peerTgId: string, peerName: string, isVideo: boolean) {
    if (isVideo ? !fdbFeatureFlags.isAllowed('allow_video_call') : !fdbFeatureFlags.isAllowed('allow_voice_call')) {
      return;
    }
    if (this.state && this.state.phase !== 'idle' && this.state.phase !== 'ended') {
      return;
    }
    this.clearEndedDismissTimer();
    const callId = `call_${Date.now()}_${Math.random().toString(36).slice(2, 8)}`;
    this.pendingOffer = undefined;
    this.pendingCandidates = [];
    this.emit({
      callId,
      peerUid,
      peerTgId,
      peerName,
      isVideo,
      isScreenSharing: false,
      isMuted: false,
      isCameraOff: !isVideo,
      phase: 'outgoing',
    });

    try {
      const localStream = await navigator.mediaDevices.getUserMedia({
        audio: true,
        video: isVideo ? { width: 1280, height: 720 } : false,
      });
      if (!this.isCallActive(callId) || !this.state) {
        localStream.getTracks().forEach((t) => t.stop());
        return;
      }
      if (isVideo && (this.state.isCameraOff || !fdbFeatureFlags.isAllowed('allow_video_call'))) {
        localStream.getVideoTracks().forEach((track) => {
          track.enabled = false;
        });
        if (!this.state.isCameraOff) {
          this.emit({ ...this.state, isCameraOff: true });
        }
      }
      this.emit({ ...this.state, localStream });

      const pc = await this.createPeerConnection(peerUid, callId);
      if (!this.isCallActive(callId, pc) || !this.state) {
        localStream.getTracks().forEach((track) => track.stop());
        try { pc.close(); } catch { /* ignore */ }
        return;
      }
      if (isVideo && (this.state.isCameraOff || !fdbFeatureFlags.isAllowed('allow_video_call'))) {
        localStream.getVideoTracks().forEach((track) => {
          track.enabled = false;
        });
        if (!this.state.isCameraOff) {
          this.emit({ ...this.state, isCameraOff: true });
        }
      }
      localStream.getTracks().forEach((track) => pc.addTrack(track, localStream));

      const offer = await pc.createOffer();
      if (!this.isCallActive(callId, pc)) {
        try { pc.close(); } catch { /* ignore */ }
        return;
      }
      await pc.setLocalDescription(offer);
      if (!this.isCallActive(callId, pc)) {
        try { pc.close(); } catch { /* ignore */ }
        return;
      }

      if (this.sendSignal) {
        await this.sendSignal(peerUid, {
          call_id: callId,
          signal_type: 'offer',
          is_video: isVideo,
          sdp: offer.sdp,
          type: offer.type,
        });
      }
    } catch (err: any) {
      if (this.isCallActive(callId)) {
        this.cleanup(`无法获取麦克风/摄像头权限：${err?.message || err}`);
      }
    }
  }

  handleIncomingSignal(fromUid: string, fromTgId: string, fromName: string, payload: Record<string, any>) {
    const signalType = payload.signal_type || payload.type;
    const callId = String(payload.call_id || `call_${Date.now()}`);

    if (signalType === 'offer') {
      // Handle mid-call SDP renegotiation (e.g. peer started/stopped screen share on an audio-only call)
      if (
        this.pc
        && this.isCallActive(callId)
        && this.state
        && (this.state.phase === 'connected' || this.state.phase === 'connecting')
      ) {
        const pc = this.pc;
        void (async () => {
          try {
            await pc.setRemoteDescription({ type: 'offer', sdp: payload.sdp });
            if (!this.isCallActive(callId, pc)) return;
            while (this.pendingCandidates.length > 0) {
              if (!this.isCallActive(callId, pc)) return;
              const c = this.pendingCandidates.shift()!;
              await pc.addIceCandidate(c).catch(() => undefined);
            }
            if (!this.isCallActive(callId, pc)) return;
            const answer = await pc.createAnswer();
            if (!this.isCallActive(callId, pc)) return;
            await pc.setLocalDescription(answer);
            if (!this.isCallActive(callId, pc)) return;
            if (this.sendSignal) {
              await this.sendSignal(fromUid, {
                call_id: callId,
                signal_type: 'answer',
                renegotiate: true,
                sdp: answer.sdp,
                type: answer.type,
              });
            }
          } catch {
            // ignore renegotiation errors
          }
        })();
        return;
      }

      if (payload.renegotiate) {
        return;
      }
      if (this.state && this.state.callId === callId && this.state.phase === 'ended') {
        return;
      }

      const incomingIsVideo = Boolean(payload.is_video);
      const isAllowed = incomingIsVideo
        ? fdbFeatureFlags.isAllowed('allow_video_call')
        : fdbFeatureFlags.canAcceptIncomingVoiceCall();
      if (!isAllowed) {
        void this.sendSignal?.(fromUid, { call_id: callId, signal_type: 'reject' }).catch(() => undefined);
        return;
      }

      if (this.state && this.state.phase !== 'idle' && this.state.phase !== 'ended') {
        void this.sendSignal?.(fromUid, { call_id: callId, signal_type: 'busy' }).catch(() => undefined);
        return;
      }
      this.clearEndedDismissTimer();
      this.pendingOffer = { type: 'offer', sdp: payload.sdp };
      this.pendingCandidates = [];
      this.emit({
        callId,
        peerUid: fromUid,
        peerTgId: fromTgId,
        peerName: fromName || fromUid,
        isVideo: incomingIsVideo,
        isScreenSharing: false,
        isMuted: false,
        isCameraOff: !incomingIsVideo,
        phase: 'incoming',
      });
      return;
    }

    if (signalType === 'answer' && this.pc && this.isCallActive(callId)) {
      const pc = this.pc;
      void pc.setRemoteDescription({ type: 'answer', sdp: payload.sdp }).then(async () => {
        if (!this.isCallActive(callId, pc)) return;
        while (this.pendingCandidates.length > 0) {
          if (!this.isCallActive(callId, pc)) return;
          const c = this.pendingCandidates.shift()!;
          await pc.addIceCandidate(c).catch(() => undefined);
        }
        if (!this.isCallActive(callId, pc) || !this.state) return;
        if (this.state.phase !== 'connected') {
          this.emit({ ...this.state, phase: 'connecting' });
        }
      }).catch(() => undefined);
      return;
    }

    if (signalType === 'ice' && payload.candidate) {
      if (!this.isCallActive(callId)) return;
      if (this.pc && this.pc.remoteDescription) {
        void this.pc.addIceCandidate(payload.candidate).catch(() => undefined);
      } else {
        this.pendingCandidates.push(payload.candidate);
      }
      return;
    }

    if (signalType === 'hangup' || signalType === 'reject' || signalType === 'busy') {
      if (this.isCallActive(callId)) {
        this.cleanup(signalType === 'busy' ? '对方正在通话中' : '对方已结束通话');
      }
    }
  }

  async acceptCall() {
    if (!this.state || this.state.phase !== 'incoming' || !this.pendingOffer) return;
    const { callId, peerUid, isVideo } = this.state;
    const offer = this.pendingOffer;
    if (isVideo ? !fdbFeatureFlags.isAllowed('allow_video_call') : !fdbFeatureFlags.canAcceptIncomingVoiceCall()) {
      this.hangUp();
      return;
    }
    this.emit({ ...this.state, phase: 'connecting' });

    try {
      const localStream = await navigator.mediaDevices.getUserMedia({
        audio: true,
        video: isVideo ? { width: 1280, height: 720 } : false,
      });
      if (!this.isCallActive(callId) || !this.state) {
        localStream.getTracks().forEach((track) => track.stop());
        return;
      }
      if (isVideo && (this.state.isCameraOff || !fdbFeatureFlags.isAllowed('allow_video_call'))) {
        localStream.getVideoTracks().forEach((track) => {
          track.enabled = false;
        });
        if (!this.state.isCameraOff) {
          this.emit({ ...this.state, isCameraOff: true });
        }
      }
      this.emit({ ...this.state, localStream });

      const pc = await this.createPeerConnection(peerUid, callId);
      if (!this.isCallActive(callId, pc) || !this.state) {
        localStream.getTracks().forEach((track) => track.stop());
        try { pc.close(); } catch { /* ignore */ }
        return;
      }
      if (isVideo && (this.state.isCameraOff || !fdbFeatureFlags.isAllowed('allow_video_call'))) {
        localStream.getVideoTracks().forEach((track) => {
          track.enabled = false;
        });
        if (!this.state.isCameraOff) {
          this.emit({ ...this.state, isCameraOff: true });
        }
      }
      localStream.getTracks().forEach((track) => pc.addTrack(track, localStream));

      await pc.setRemoteDescription(offer);
      if (!this.isCallActive(callId, pc)) {
        try { pc.close(); } catch { /* ignore */ }
        return;
      }
      while (this.pendingCandidates.length > 0) {
        if (!this.isCallActive(callId, pc)) {
          try { pc.close(); } catch { /* ignore */ }
          return;
        }
        const c = this.pendingCandidates.shift()!;
        await pc.addIceCandidate(c).catch(() => undefined);
      }
      if (!this.isCallActive(callId, pc)) {
        try { pc.close(); } catch { /* ignore */ }
        return;
      }

      const answer = await pc.createAnswer();
      if (!this.isCallActive(callId, pc)) {
        try { pc.close(); } catch { /* ignore */ }
        return;
      }
      await pc.setLocalDescription(answer);
      if (!this.isCallActive(callId, pc)) {
        try { pc.close(); } catch { /* ignore */ }
        return;
      }

      if (this.sendSignal) {
        await this.sendSignal(peerUid, {
          call_id: callId,
          signal_type: 'answer',
          sdp: answer.sdp,
          type: answer.type,
        });
      }
    } catch (err: any) {
      if (this.isCallActive(callId)) {
        this.cleanup(`接听失败：${err?.message || err}`);
      }
    }
  }

  async toggleMute() {
    if (!this.state || this.state.phase === 'ended' || this.state.phase === 'idle' || !this.state.localStream) return;
    const nextMuted = !this.state.isMuted;
    this.state.localStream.getAudioTracks().forEach((t) => {
      t.enabled = !nextMuted;
    });
    this.emit({ ...this.state, isMuted: nextMuted });
  }

  async toggleCamera() {
    if (!this.state || this.state.phase === 'ended' || this.state.phase === 'idle' || !this.state.localStream) return;
    const nextOff = !this.state.isCameraOff;
    if (!nextOff && !fdbFeatureFlags.isAllowed('allow_video_call')) {
      return;
    }
    this.state.localStream.getVideoTracks().forEach((t) => {
      t.enabled = !nextOff;
    });
    this.emit({ ...this.state, isCameraOff: nextOff });
  }

  public disableCamera() {
    if (!this.state || this.state.phase === 'ended' || this.state.phase === 'idle') return;
    this.state.localStream?.getVideoTracks().forEach((t) => {
      t.enabled = false;
    });
    if (!this.state.isCameraOff) {
      this.emit({ ...this.state, isCameraOff: true });
    }
  }

  public async stopScreenShare() {
    if (this.screenStream) {
      this.screenStream.getTracks().forEach((t) => {
        t.onended = null;
        t.stop();
      });
      this.screenStream = undefined;
    }

    if (!this.state || !this.pc || !this.isCallActive(this.state.callId, this.pc)) {
      this.screenAddedSender = undefined;
      return;
    }

    const callId = this.state.callId;
    const pc = this.pc;
    const cameraTrack = this.state.localStream?.getVideoTracks().find((t) => t.readyState === 'live');
    const videoSender = this.screenAddedSender
      || pc.getSenders().find((s) => s.track?.kind === 'video');

    let needsRenegotiation = false;
    if (videoSender) {
      if (cameraTrack) {
        await videoSender.replaceTrack(cameraTrack).catch(() => undefined);
      } else if (this.screenAddedSender && videoSender === this.screenAddedSender) {
        try {
          pc.removeTrack(videoSender);
          needsRenegotiation = true;
        } catch {
          await videoSender.replaceTrack(null).catch(() => undefined);
        }
      } else {
        await videoSender.replaceTrack(null).catch(() => undefined);
      }
    }

    if (!this.isCallActive(callId, pc) || !this.state) {
      return;
    }
    this.screenAddedSender = undefined;

    const restoredIsVideo = Boolean(cameraTrack) || this.wasVideoBeforeScreenShare;
    this.emit({
      ...this.state,
      isScreenSharing: false,
      isVideo: restoredIsVideo,
    });

    if (needsRenegotiation) {
      await this.renegotiate();
    }
  }

  async toggleScreenShare() {
    if (!this.state || !this.pc || !this.isCallActive(this.state.callId, this.pc)) return;
    if (this.state.isScreenSharing) {
      await this.stopScreenShare();
      return;
    }
    if (!fdbFeatureFlags.isAllowed('allow_screen_share')) {
      return;
    }
    const callId = this.state.callId;
    const pc = this.pc;
    let acquiredScreenStream: MediaStream | undefined;
    try {
      const screenStream = await navigator.mediaDevices.getDisplayMedia({ video: true });
      acquiredScreenStream = screenStream;
      const screenTrack = screenStream.getVideoTracks()[0];
      if (
        !screenTrack
        || !this.isCallActive(callId, pc)
        || !this.state
        || this.state.isScreenSharing
        || this.screenStream
        || !fdbFeatureFlags.isAllowed('allow_screen_share')
      ) {
        screenStream.getTracks().forEach((t) => t.stop());
        return;
      }

      this.screenStream = screenStream;
      this.wasVideoBeforeScreenShare = this.state.isVideo;

      const existingVideoSender = pc.getSenders().find((s) => s.track?.kind === 'video');
      let addedNewTrack = false;
      if (existingVideoSender) {
        this.screenAddedSender = undefined;
        await existingVideoSender.replaceTrack(screenTrack);
      } else {
        this.screenAddedSender = pc.addTrack(screenTrack, screenStream);
        addedNewTrack = true;
      }

      if (
        this.screenStream !== screenStream
        || !this.isCallActive(callId, pc)
        || !this.state
      ) {
        screenStream.getTracks().forEach((t) => {
          t.onended = null;
          t.stop();
        });
        if (this.screenStream === screenStream) {
          this.screenStream = undefined;
        }
        return;
      }

      if (!fdbFeatureFlags.isAllowed('allow_screen_share')) {
        await this.stopScreenShare();
        return;
      }

      screenTrack.onended = () => {
        if (this.screenStream === screenStream) {
          void this.stopScreenShare();
        }
      };

      this.emit({ ...this.state, isScreenSharing: true, isVideo: true });

      if (addedNewTrack) {
        await this.renegotiate();
      }
    } catch {
      if (acquiredScreenStream) {
        acquiredScreenStream.getTracks().forEach((t) => {
          t.onended = null;
          t.stop();
        });
        if (this.screenStream === acquiredScreenStream) {
          this.screenStream = undefined;
        }
      }
    }
  }

  hangUp(reason?: string) {
    if (
      this.state
      && this.state.phase !== 'ended'
      && this.state.phase !== 'idle'
      && this.sendSignal
    ) {
      const signalType = this.state.phase === 'incoming' ? 'reject' : 'hangup';
      void this.sendSignal(this.state.peerUid, {
        call_id: this.state.callId,
        signal_type: signalType,
      }).catch(() => undefined);
    }
    this.cleanup(reason);
  }

  private cleanup(error?: string) {
    this.clearIceGraceTimer();
    this.clearEndedDismissTimer();
    this.iceRestartAttempted = false;
    if (this.screenStream) {
      this.screenStream.getTracks().forEach((t) => {
        t.onended = null;
        t.stop();
      });
      this.screenStream = undefined;
    }
    this.screenAddedSender = undefined;
    this.wasVideoBeforeScreenShare = false;
    this.state?.localStream?.getTracks().forEach((t) => t.stop());
    this.pc?.close();
    this.pc = undefined;
    this.pendingOffer = undefined;
    this.pendingCandidates = [];
    if (error && this.state) {
      const ended: ActiveCallState = {
        ...this.state,
        phase: 'ended',
        error,
        localStream: undefined,
        remoteStream: undefined,
        isScreenSharing: false,
      };
      this.emit(ended);
      this.endedDismissTimer = window.setTimeout(() => {
        this.endedDismissTimer = undefined;
        if (this.state === ended) this.emit(undefined);
      }, 2200);
    } else {
      this.emit(undefined);
    }
  }
}

export const webrtcCallManager = new FdbWebRTCCallManager();
