// Native 1v1 WebRTC Audio/Video & Screen Sharing Call Manager
// Signaled over FaDianBao Go `/api/v1/calls/signal` + `/ws` `call.signal` events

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
  private pendingOffer: RTCSessionDescriptionInit | undefined;
  private pendingCandidates: RTCIceCandidateInit[] = [];
  private sendSignal?: SignalSender;
  private fetchIce?: IceFetcher;

  configure(sendSignal: SignalSender, fetchIce: IceFetcher) {
    this.sendSignal = sendSignal;
    this.fetchIce = fetchIce;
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

  private async createPeerConnection(peerUid: string, callId: string): Promise<RTCPeerConnection> {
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
      ev.streams[0]?.getTracks().forEach((t) => remoteStream.addTrack(t));
      if (!ev.streams.length && ev.track) {
        remoteStream.addTrack(ev.track);
      }
      if (this.state && this.state.callId === callId) {
        this.emit({ ...this.state, remoteStream });
      }
    };

    pc.onicecandidate = (ev) => {
      if (ev.candidate && this.sendSignal) {
        void this.sendSignal(peerUid, {
          call_id: callId,
          signal_type: 'ice',
          candidate: ev.candidate.toJSON(),
        });
      }
    };

    pc.onconnectionstatechange = () => {
      if (!this.state || this.state.callId !== callId) return;
      if (pc.connectionState === 'connected') {
        this.emit({
          ...this.state,
          phase: 'connected',
          startedAt: this.state.startedAt || Date.now(),
        });
      } else if (pc.connectionState === 'failed' || pc.connectionState === 'disconnected') {
        this.cleanup('通话连接已断开');
      }
    };

    this.pc = pc;
    return pc;
  }

  async startCall(peerUid: string, peerTgId: string, peerName: string, isVideo: boolean) {
    if (this.state && this.state.phase !== 'idle' && this.state.phase !== 'ended') {
      return;
    }
    const callId = `call_${Date.now()}_${Math.random().toString(36).slice(2, 8)}`;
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
      if (!this.state || this.state.callId !== callId) {
        localStream.getTracks().forEach((t) => t.stop());
        return;
      }
      this.emit({ ...this.state, localStream });

      const pc = await this.createPeerConnection(peerUid, callId);
      localStream.getTracks().forEach((track) => pc.addTrack(track, localStream));

      const offer = await pc.createOffer();
      await pc.setLocalDescription(offer);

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
      this.cleanup(`无法获取麦克风/摄像头权限：${err?.message || err}`);
    }
  }

  handleIncomingSignal(fromUid: string, fromTgId: string, fromName: string, payload: Record<string, any>) {
    const signalType = payload.signal_type || payload.type;
    const callId = String(payload.call_id || `call_${Date.now()}`);

    if (signalType === 'offer') {
      if (this.state && this.state.phase !== 'idle' && this.state.phase !== 'ended') {
        void this.sendSignal?.(fromUid, { call_id: callId, signal_type: 'busy' });
        return;
      }
      this.pendingOffer = { type: 'offer', sdp: payload.sdp };
      this.pendingCandidates = [];
      this.emit({
        callId,
        peerUid: fromUid,
        peerTgId: fromTgId,
        peerName: fromName || fromUid,
        isVideo: Boolean(payload.is_video),
        isScreenSharing: false,
        isMuted: false,
        isCameraOff: !payload.is_video,
        phase: 'incoming',
      });
      return;
    }

    if (signalType === 'answer' && this.pc && this.state?.callId === callId) {
      void this.pc.setRemoteDescription({ type: 'answer', sdp: payload.sdp }).then(async () => {
        for (const c of this.pendingCandidates) {
          await this.pc?.addIceCandidate(c).catch(() => undefined);
        }
        this.pendingCandidates = [];
        if (this.state) {
          this.emit({ ...this.state, phase: 'connecting' });
        }
      });
      return;
    }

    if (signalType === 'ice' && payload.candidate) {
      if (this.pc && this.pc.remoteDescription) {
        void this.pc.addIceCandidate(payload.candidate).catch(() => undefined);
      } else {
        this.pendingCandidates.push(payload.candidate);
      }
      return;
    }

    if (signalType === 'hangup' || signalType === 'reject' || signalType === 'busy') {
      if (this.state?.callId === callId) {
        this.cleanup(signalType === 'busy' ? '对方正在通话中' : '对方已结束通话');
      }
    }
  }

  async acceptCall() {
    if (!this.state || this.state.phase !== 'incoming' || !this.pendingOffer) return;
    const { callId, peerUid, isVideo } = this.state;
    this.emit({ ...this.state, phase: 'connecting' });

    try {
      const localStream = await navigator.mediaDevices.getUserMedia({
        audio: true,
        video: isVideo ? { width: 1280, height: 720 } : false,
      });
      this.emit({ ...this.state!, localStream });

      const pc = await this.createPeerConnection(peerUid, callId);
      localStream.getTracks().forEach((track) => pc.addTrack(track, localStream));

      await pc.setRemoteDescription(this.pendingOffer);
      for (const c of this.pendingCandidates) {
        await pc.addIceCandidate(c).catch(() => undefined);
      }
      this.pendingCandidates = [];

      const answer = await pc.createAnswer();
      await pc.setLocalDescription(answer);

      if (this.sendSignal) {
        await this.sendSignal(peerUid, {
          call_id: callId,
          signal_type: 'answer',
          sdp: answer.sdp,
          type: answer.type,
        });
      }
    } catch (err: any) {
      this.cleanup(`接听失败：${err?.message || err}`);
    }
  }

  async toggleMute() {
    if (!this.state?.localStream) return;
    const nextMuted = !this.state.isMuted;
    this.state.localStream.getAudioTracks().forEach((t) => {
      t.enabled = !nextMuted;
    });
    this.emit({ ...this.state, isMuted: nextMuted });
  }

  async toggleCamera() {
    if (!this.state?.localStream) return;
    const nextOff = !this.state.isCameraOff;
    this.state.localStream.getVideoTracks().forEach((t) => {
      t.enabled = !nextOff;
    });
    this.emit({ ...this.state, isCameraOff: nextOff });
  }

  async toggleScreenShare() {
    if (!this.state || !this.pc) return;
    if (this.state.isScreenSharing) {
      this.emit({ ...this.state, isScreenSharing: false });
      return;
    }
    try {
      const screenStream = await navigator.mediaDevices.getDisplayMedia({ video: true });
      const screenTrack = screenStream.getVideoTracks()[0];
      const sender = this.pc.getSenders().find((s) => s.track?.kind === 'video');
      if (sender && screenTrack) {
        await sender.replaceTrack(screenTrack);
      } else if (screenTrack) {
        this.pc.addTrack(screenTrack, screenStream);
      }
      screenTrack.onended = () => {
        if (this.state) {
          this.emit({ ...this.state, isScreenSharing: false });
        }
      };
      this.emit({ ...this.state, isScreenSharing: true, isVideo: true });
    } catch {
      // user cancelled screen picker
    }
  }

  hangUp(reason?: string) {
    if (this.state && this.sendSignal) {
      const signalType = this.state.phase === 'incoming' ? 'reject' : 'hangup';
      void this.sendSignal(this.state.peerUid, {
        call_id: this.state.callId,
        signal_type: signalType,
      });
    }
    this.cleanup(reason);
  }

  private cleanup(error?: string) {
    this.state?.localStream?.getTracks().forEach((t) => t.stop());
    this.pc?.close();
    this.pc = undefined;
    this.pendingOffer = undefined;
    this.pendingCandidates = [];
    if (error && this.state) {
      const ended = { ...this.state, phase: 'ended' as const, error };
      this.emit(ended);
      window.setTimeout(() => {
        if (this.state === ended) this.emit(undefined);
      }, 2200);
    } else {
      this.emit(undefined);
    }
  }
}

export const webrtcCallManager = new FdbWebRTCCallManager();
