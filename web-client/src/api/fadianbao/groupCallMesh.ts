// Built-in Zero-Extra-Server WebRTC Mesh Engine (2~8 peers Audio / Video / Screen Share)
// Seamlessly powers official Web Client `components/calls/group/` UI while remaining LiveKit SFU upgrade-ready.
import type {
  GroupCallConnectionData,
  GroupCallParticipant,
  JoinGroupCallPayload,
  StreamType,
} from '../../lib/vibecalls/types';
import { fdbFeatureFlags } from './featureFlags';

export interface GroupCallSignalMessage {
  call_id: string;
  from_uid: string;
  to_uid: string;
  signal_type: 'offer' | 'answer' | 'ice' | 'speaking';
  payload: any;
}

export interface GroupCallSfuJoinResponse {
  sfu_enabled?: boolean;
  sdp_answer?: string;
  answer?: string;
  sdp?: string;
  ice_servers?: RTCIceServer[];
}

type SignalSender = (callId: string, toUid: string, signalType: string, payload: any) => Promise<void>;
type IceServerFetcher = () => Promise<RTCIceServer[]>;
type UidResolver = (tgId: string) => string | undefined;
type TgIdResolver = (uid: string) => string;
type SfuJoiner = (groupId: string, sdpOffer: string, callId: string) => Promise<GroupCallSfuJoinResponse | undefined>;

interface PeerMeshSession {
  peerUid: string;
  peerTgId: string;
  pc: RTCPeerConnection;
  remoteStream: MediaStream;
  audioEl?: HTMLAudioElement;
}

const DEFAULT_CN_ICE_SERVERS: RTCIceServer[] = [
  { urls: 'stun:stun.miwifi.com:3478' },
  { urls: 'stun:stun.qq.com:3478' },
  { urls: 'stun:stun.chat.bilibili.com:3478' },
];

class FdbGroupCallMeshManager {
  private sendSignal?: SignalSender;
  private fetchIceServers?: IceServerFetcher;
  private tgToUid?: UidResolver;
  private uidToTg?: TgIdResolver;
  private joinSfu?: SfuJoiner;

  private activeCallId = '';
  private activeGroupId = '';
  private localTgId = '';
  private localUid = '';
  private localStream?: MediaStream;
  private screenStream?: MediaStream;
  private isAudioEnabled = true;
  private isVideoEnabled = false;
  private isPresentationEnabled = false;
  private isSpeakerMuted = false;
  private iceServers: RTCIceServer[] = DEFAULT_CN_ICE_SERVERS;
  private peers = new Map<string, PeerMeshSession>(); // keyed by peerUid
  private remoteStreamsByTgId = new Map<string, { audio?: MediaStream; video?: MediaStream; presentation?: MediaStream }>();
  private sfuPc?: RTCPeerConnection;
  private sfuAudioEls: HTMLAudioElement[] = [];
  private isSfuMode = false;
  private knownParticipantTgIds: string[] = [];
  private onApiUpdate?: (update: any) => void;
  private speakingInterval?: number;
  private audioCtx?: AudioContext;
  private analyser?: AnalyserNode;
  private localSourceId = 10001;

  public configure(opts: {
    sendSignal: SignalSender;
    fetchIceServers: IceServerFetcher;
    tgToUid: UidResolver;
    uidToTg: TgIdResolver;
    joinSfu?: SfuJoiner;
  }) {
    this.sendSignal = opts.sendSignal;
    this.fetchIceServers = opts.fetchIceServers;
    this.tgToUid = opts.tgToUid;
    this.uidToTg = opts.uidToTg;
    this.joinSfu = opts.joinSfu;
  }

  public setActiveCallContext(callId: string, localUid: string, localTgId: string, groupId?: string) {
    this.activeCallId = callId;
    this.localUid = localUid;
    this.localTgId = localTgId;
    if (groupId !== undefined) {
      this.activeGroupId = groupId;
    }
  }

  public getActiveCallId(): string {
    return this.activeCallId;
  }

  public isUsingSfu(): boolean {
    return this.isSfuMode;
  }

  private waitForIceGathering(pc: RTCPeerConnection, timeoutMs = 1500): Promise<void> {
    if (pc.iceGatheringState === 'complete') return Promise.resolve();
    return new Promise((resolve) => {
      const done = () => {
        pc.removeEventListener('icegatheringstatechange', onState);
        window.clearTimeout(timer);
        resolve();
      };
      const onState = () => {
        if (pc.iceGatheringState === 'complete') done();
      };
      const timer = window.setTimeout(done, timeoutMs);
      pc.addEventListener('icegatheringstatechange', onState);
    });
  }

  private attachSfuRemoteTrack(ev: RTCTrackEvent) {
    const incomingStream = ev.streams?.[0] || new MediaStream([ev.track]);
    if (ev.track.kind === 'audio' && typeof document !== 'undefined') {
      const el = document.createElement('audio');
      el.autoplay = true;
      (el as any).playsInline = true;
      el.muted = this.isSpeakerMuted;
      el.srcObject = incomingStream;
      el.play().catch(() => undefined);
      this.sfuAudioEls.push(el);
    }
    // Map track/stream ID to participant tgId if encoded (e.g. uid prefix), else attach to first remote participant
    let targetTgId = '';
    const streamId = incomingStream.id || '';
    for (const tgId of this.knownParticipantTgIds) {
      if (tgId === this.localTgId) continue;
      const uid = this.tgToUid ? this.tgToUid(tgId) : tgId;
      if ((uid && streamId.includes(uid)) || streamId.includes(tgId)) {
        targetTgId = tgId;
        break;
      }
    }
    if (!targetTgId) {
      targetTgId = this.knownParticipantTgIds.find((id) => id && id !== this.localTgId) || streamId;
    }
    if (targetTgId) {
      const bucket = this.remoteStreamsByTgId.get(targetTgId) || {};
      if (ev.track.kind === 'audio') {
        bucket.audio = incomingStream;
      } else if (ev.track.kind === 'video') {
        if (bucket.video && bucket.video.id !== incomingStream.id) {
          bucket.presentation = incomingStream;
        } else {
          bucket.video = incomingStream;
        }
      }
      this.remoteStreamsByTgId.set(targetTgId, bucket);
    }
  }

  public async tryJoinSfu(groupId?: string): Promise<boolean> {
    const gid = groupId || this.activeGroupId;
    if (!gid || !this.joinSfu) return false;
    this.activeGroupId = gid;
    if (this.sfuPc && this.isSfuMode) return true;

    if (this.fetchIceServers) {
      this.iceServers = await this.fetchIceServers().catch(() => DEFAULT_CN_ICE_SERVERS);
    }

    const pc = new RTCPeerConnection({ iceServers: this.iceServers });
    let hasAudioSender = false;
    let hasVideoSender = false;
    if (this.localStream) {
      this.localStream.getTracks().forEach((track) => {
        if (track.kind === 'audio') hasAudioSender = true;
        if (track.kind === 'video') hasVideoSender = true;
        pc.addTrack(track, this.localStream!);
      });
    }
    if (this.screenStream) {
      this.screenStream.getTracks().forEach((track) => {
        if (track.kind === 'video') hasVideoSender = true;
        pc.addTrack(track, this.screenStream!);
      });
    }
    if (!hasAudioSender) {
      pc.addTransceiver('audio', { direction: 'recvonly' });
    }
    if (!hasVideoSender) {
      pc.addTransceiver('video', { direction: 'recvonly' });
    }

    pc.ontrack = (ev) => {
      this.attachSfuRemoteTrack(ev);
    };

    try {
      const offer = await pc.createOffer({ offerToReceiveAudio: true, offerToReceiveVideo: true });
      await pc.setLocalDescription(offer);
      await this.waitForIceGathering(pc, 1200);
      const localSdp = pc.localDescription?.sdp || offer.sdp || '';
      const res = await this.joinSfu(gid, localSdp, this.activeCallId);
      const answerSdp = String(res?.sdp_answer || res?.answer || res?.sdp || '').trim();
      if (!res || res.sfu_enabled === false || !answerSdp) {
        pc.close();
        this.isSfuMode = false;
        return false;
      }
      await pc.setRemoteDescription({ type: 'answer', sdp: answerSdp });
      this.sfuPc = pc;
      this.isSfuMode = true;
      // Close any existing P2P mesh sessions once SFU transport is active
      Array.from(this.peers.entries()).forEach(([uid, sess]) => this.closePeer(uid, sess));
      this.emitConnectionState('connected');
      return true;
    } catch {
      try { pc.close(); } catch { /* ignore */ }
      this.isSfuMode = false;
      return false;
    }
  }

  private async renegotiateSfu() {
    if (!this.isSfuMode || !this.sfuPc || !this.joinSfu || !this.activeGroupId) return;
    const pc = this.sfuPc;
    try {
      const existingTrackIds = new Set(pc.getSenders().map((s) => s.track?.id).filter(Boolean));
      if (this.localStream) {
        this.localStream.getTracks().forEach((t) => {
          if (!existingTrackIds.has(t.id)) pc.addTrack(t, this.localStream!);
        });
      }
      if (this.screenStream) {
        this.screenStream.getTracks().forEach((t) => {
          if (!existingTrackIds.has(t.id)) pc.addTrack(t, this.screenStream!);
        });
      }
      const offer = await pc.createOffer({ offerToReceiveAudio: true, offerToReceiveVideo: true });
      await pc.setLocalDescription(offer);
      await this.waitForIceGathering(pc, 1000);
      const res = await this.joinSfu(this.activeGroupId, pc.localDescription?.sdp || offer.sdp || '', this.activeCallId);
      const answerSdp = String(res?.sdp_answer || res?.answer || res?.sdp || '').trim();
      if (answerSdp && pc.signalingState === 'have-local-offer') {
        await pc.setRemoteDescription({ type: 'answer', sdp: answerSdp });
      }
    } catch {
      // ignore transient SFU renegotiation error
    }
  }

  public async join(
    userId: string,
    _audioContext: AudioContext,
    _audioElement: HTMLAudioElement,
    onUpdate: (update: any) => void,
  ): Promise<JoinGroupCallPayload> {
    this.localTgId = userId;
    if (this.tgToUid) {
      this.localUid = this.tgToUid(userId) || this.localUid || userId;
    }
    this.onApiUpdate = onUpdate;
    this.isAudioEnabled = false; // Join muted by default matching official Telegram UX
    this.isVideoEnabled = false;
    this.isPresentationEnabled = false;
    this.localSourceId = Math.floor(10000 + Math.random() * 89999);

    if (this.fetchIceServers) {
      this.iceServers = await this.fetchIceServers().catch(() => DEFAULT_CN_ICE_SERVERS);
    }

    // Attempt microphone acquisition gracefully (allow listen-only rooms without mic hardware/permission!)
    try {
      if (typeof navigator !== 'undefined' && navigator.mediaDevices?.getUserMedia) {
        const stream = await navigator.mediaDevices.getUserMedia({
          audio: {
            echoCancellation: true,
            noiseSuppression: true,
            autoGainControl: true,
          },
          video: false,
        });
        stream.getAudioTracks().forEach((t) => {
          t.enabled = false;
        });
        this.localStream = stream;
        this.remoteStreamsByTgId.set(this.localTgId, {
          audio: stream,
        });
        this.startSpeakingMonitor(stream);
      }
    } catch {
      // Listen-only fallback when microphone is unavailable (e.g., desktop without mic or headless test)
      this.localStream = undefined;
    }

    // Notify Telegram Web A UI immediately that transport is connected
    this.emitConnectionState('connected');

    return {
      ufrag: `fdb_${this.localSourceId}`,
      pwd: `mesh_${Date.now()}`,
      fingerprints: [],
      ssrc: this.localSourceId,
      'ssrc-groups': [],
    };
  }

  private emitConnectionState(connectionState: 'connected' | 'connecting' | 'reconnecting' | 'disconnected' | 'discarded') {
    if (!this.onApiUpdate) return;
    try {
      this.onApiUpdate({
        '@type': 'updateGroupCallConnectionState',
        connectionState,
      });
    } catch {
      // ignore
    }
  }

  private startSpeakingMonitor(stream: MediaStream) {
    this.stopSpeakingMonitor();
    try {
      const AudioCtx = window.AudioContext || (window as any).webkitAudioContext;
      if (!AudioCtx) return;
      this.audioCtx = new AudioCtx();
      const source = this.audioCtx.createMediaStreamSource(stream);
      this.analyser = this.audioCtx.createAnalyser();
      this.analyser.fftSize = 256;
      source.connect(this.analyser);
      const buf = new Uint8Array(this.analyser.frequencyBinCount);
      this.speakingInterval = window.setInterval(() => {
        if (!this.analyser || !this.isAudioEnabled) return;
        this.analyser.getByteFrequencyData(buf);
        let sum = 0;
        for (let i = 0; i < buf.length; i += 1) sum += buf[i];
        const avg = sum / buf.length;
        if (avg > 14 && this.onApiUpdate && this.activeCallId) {
          this.onApiUpdate({
            '@type': 'updateGroupCallParticipants',
            groupCallId: this.activeCallId,
            participants: [{
              id: this.localTgId,
              isSelf: true,
              isMuted: false,
              amplitude: Math.min(1, avg / 90),
              source: this.localSourceId,
            }],
          });
        }
      }, 250);
    } catch {
      // ignore audio context errors in restricted environments
    }
  }

  private stopSpeakingMonitor() {
    if (this.speakingInterval) {
      window.clearInterval(this.speakingInterval);
      this.speakingInterval = undefined;
    }
    if (this.audioCtx) {
      this.audioCtx.close().catch(() => undefined);
      this.audioCtx = undefined;
    }
    this.analyser = undefined;
  }

  public async syncParticipants(participants: GroupCallParticipant[]) {
    if (!this.activeCallId || !this.localUid) return;
    this.knownParticipantTgIds = participants
      .filter((p) => p.id && !p.isLeft)
      .map((p) => p.id);
    // When connected to unified fadianbao-sfu, media flows via single SFU PeerConnection (no P2P mesh glare)
    if (this.isSfuMode && this.sfuPc) return;

    const activePeerUids = new Set<string>();

    for (const p of participants) {
      if (!p.id || p.id === this.localTgId || p.isLeft) continue;
      const peerUid = this.tgToUid ? this.tgToUid(p.id) : p.id;
      if (!peerUid || peerUid === this.localUid) continue;
      activePeerUids.add(peerUid);

      // Deterministic Mesh initiator rule: lexicographically smaller UID sends the Offer (prevents WebRTC glare!)
      if (!this.peers.has(peerUid) && this.peers.size < 8) {
        const shouldInitiate = this.localUid < peerUid;
        await this.ensurePeerConnection(peerUid, p.id, shouldInitiate);
      }
    }

    // Clean up departed peers
    for (const [uid, sess] of this.peers.entries()) {
      if (!activePeerUids.has(uid)) {
        this.closePeer(uid, sess);
      }
    }
  }

  private async ensurePeerConnection(peerUid: string, peerTgId: string, initiateOffer: boolean): Promise<PeerMeshSession> {
    const existing = this.peers.get(peerUid);
    if (existing) return existing;

    const pc = new RTCPeerConnection({ iceServers: this.iceServers });
    const remoteStream = new MediaStream();
    const sess: PeerMeshSession = { peerUid, peerTgId, pc, remoteStream };
    this.peers.set(peerUid, sess);

    if (this.localStream) {
      this.localStream.getTracks().forEach((track) => {
        pc.addTrack(track, this.localStream!);
      });
    }
    if (this.screenStream) {
      this.screenStream.getTracks().forEach((track) => {
        pc.addTrack(track, this.screenStream!);
      });
    }

    pc.onicecandidate = (ev) => {
      if (ev.candidate && this.sendSignal && this.activeCallId) {
        void this.sendSignal(this.activeCallId, peerUid, 'ice', ev.candidate.toJSON()).catch(() => undefined);
      }
    };

    pc.ontrack = (ev) => {
      const incomingStream = ev.streams?.[0] || remoteStream;
      if (!remoteStream.getTrackById(ev.track.id)) {
        remoteStream.addTrack(ev.track);
      }
      const bucket = this.remoteStreamsByTgId.get(peerTgId) || {};
      if (ev.track.kind === 'audio') {
        bucket.audio = incomingStream;
        if (typeof document !== 'undefined') {
          if (!sess.audioEl) {
            const el = document.createElement('audio');
            el.autoplay = true;
            (el as any).playsInline = true;
            el.muted = this.isSpeakerMuted;
            sess.audioEl = el;
          }
          sess.audioEl.srcObject = incomingStream;
          sess.audioEl.play().catch(() => undefined);
        }
      } else if (ev.track.kind === 'video') {
        if (bucket.video && bucket.video.id !== incomingStream.id) {
          bucket.presentation = incomingStream;
        } else {
          bucket.video = incomingStream;
        }
      }
      this.remoteStreamsByTgId.set(peerTgId, bucket);
    };

    if (initiateOffer && this.sendSignal && this.activeCallId) {
      try {
        const offer = await pc.createOffer({ offerToReceiveAudio: true, offerToReceiveVideo: true });
        await pc.setLocalDescription(offer);
        await this.sendSignal(this.activeCallId, peerUid, 'offer', offer);
      } catch {
        // ignore negotiation failure
      }
    }

    return sess;
  }

  public async handleSignal(msg: GroupCallSignalMessage) {
    if (!msg?.from_uid || msg.from_uid === this.localUid) return;
    if (this.activeCallId && msg.call_id && msg.call_id !== this.activeCallId) return;

    const peerTgId = this.uidToTg ? this.uidToTg(msg.from_uid) : msg.from_uid;
    const sess = await this.ensurePeerConnection(msg.from_uid, peerTgId, false);
    const { pc } = sess;

    try {
      if (msg.signal_type === 'offer' && msg.payload) {
        await pc.setRemoteDescription(new RTCSessionDescription(msg.payload));
        const answer = await pc.createAnswer();
        await pc.setLocalDescription(answer);
        if (this.sendSignal && this.activeCallId) {
          await this.sendSignal(this.activeCallId, msg.from_uid, 'answer', answer);
        }
      } else if (msg.signal_type === 'answer' && msg.payload) {
        if (pc.signalingState === 'have-local-offer') {
          await pc.setRemoteDescription(new RTCSessionDescription(msg.payload));
        }
      } else if (msg.signal_type === 'ice' && msg.payload) {
        await pc.addIceCandidate(new RTCIceCandidate(msg.payload));
      }
    } catch {
      // ignore transient ICE/SDP race
    }
  }

  public async toggleStream(streamType: StreamType, value?: boolean): Promise<boolean> {
    if (streamType === 'audio') {
      const next = value !== undefined ? value : !this.isAudioEnabled;
      this.isAudioEnabled = next;
      if (next && !this.localStream && navigator.mediaDevices?.getUserMedia) {
        try {
          this.localStream = await navigator.mediaDevices.getUserMedia({ audio: true, video: false });
          this.renegotiateAllPeers();
          this.startSpeakingMonitor(this.localStream);
        } catch {
          // mic unavailable
        }
      }
      this.localStream?.getAudioTracks().forEach((t) => {
        t.enabled = next;
      });
      return next;
    }

    if (streamType === 'video') {
      const next = value !== undefined ? value : !this.isVideoEnabled;
      this.isVideoEnabled = next;
      if (next && navigator.mediaDevices?.getUserMedia) {
        try {
          const camStream = await navigator.mediaDevices.getUserMedia({ video: { width: 640, height: 480 } });
          const track = camStream.getVideoTracks()[0];
          if (track) {
            if (!this.localStream) this.localStream = new MediaStream();
            this.localStream.getVideoTracks().forEach((t) => { t.stop(); this.localStream?.removeTrack(t); });
            this.localStream.addTrack(track);
            const bucket = this.remoteStreamsByTgId.get(this.localTgId) || {};
            bucket.video = new MediaStream([track]);
            this.remoteStreamsByTgId.set(this.localTgId, bucket);
            this.renegotiateAllPeers();
          }
        } catch {
          this.isVideoEnabled = false;
        }
      } else if (!next && this.localStream) {
        this.localStream.getVideoTracks().forEach((t) => {
          t.stop();
          this.localStream?.removeTrack(t);
        });
        const bucket = this.remoteStreamsByTgId.get(this.localTgId);
        if (bucket) bucket.video = undefined;
      }
      return this.isVideoEnabled;
    }

    if (streamType === 'presentation') {
      const next = value !== undefined ? value : !this.isPresentationEnabled;
      if (!next) {
        this.stopScreenShare();
      }
      return this.isPresentationEnabled;
    }

    return false;
  }

  public async startSharingScreen(): Promise<JoinGroupCallPayload | undefined> {
    if (!fdbFeatureFlags.isAllowed('allow_screen_share')) {
      return undefined;
    }
    try {
      if (!navigator.mediaDevices?.getDisplayMedia) return undefined;
      const stream = await navigator.mediaDevices.getDisplayMedia({ video: true, audio: false });
      this.screenStream = stream;
      this.isPresentationEnabled = true;
      const bucket = this.remoteStreamsByTgId.get(this.localTgId) || {};
      bucket.presentation = stream;
      this.remoteStreamsByTgId.set(this.localTgId, bucket);

      const track = stream.getVideoTracks()[0];
      if (track) {
        track.onended = () => this.stopScreenShare();
      }
      this.renegotiateAllPeers();

      return {
        ufrag: `fdb_scr_${this.localSourceId}`,
        pwd: `mesh_scr_${Date.now()}`,
        fingerprints: [],
        ssrc: this.localSourceId + 1,
        'ssrc-groups': [],
      };
    } catch {
      return undefined;
    }
  }

  private stopScreenShare() {
    this.isPresentationEnabled = false;
    if (this.screenStream) {
      this.screenStream.getTracks().forEach((t) => t.stop());
      this.screenStream = undefined;
    }
    const bucket = this.remoteStreamsByTgId.get(this.localTgId);
    if (bucket) bucket.presentation = undefined;
  }

  private renegotiateAllPeers() {
    if (this.isSfuMode && this.sfuPc) {
      void this.renegotiateSfu();
      return;
    }
    if (!this.sendSignal || !this.activeCallId) return;
    this.peers.forEach(async (sess, peerUid) => {
      try {
        const existingTrackIds = new Set(sess.pc.getSenders().map((s) => s.track?.id).filter(Boolean));
        if (this.localStream) {
          this.localStream.getTracks().forEach((t) => {
            if (!existingTrackIds.has(t.id)) sess.pc.addTrack(t, this.localStream!);
          });
        }
        if (this.screenStream) {
          this.screenStream.getTracks().forEach((t) => {
            if (!existingTrackIds.has(t.id)) sess.pc.addTrack(t, this.screenStream!);
          });
        }
        const offer = await sess.pc.createOffer();
        await sess.pc.setLocalDescription(offer);
        await this.sendSignal!(this.activeCallId, peerUid, 'offer', offer);
      } catch {
        // ignore
      }
    });
  }

  public isStreamEnabled(streamType: StreamType, userId?: string): boolean {
    if (!userId || userId === this.localTgId) {
      if (streamType === 'audio') return this.isAudioEnabled;
      if (streamType === 'video') return this.isVideoEnabled;
      if (streamType === 'presentation') return this.isPresentationEnabled;
    }
    const bucket = userId ? this.remoteStreamsByTgId.get(userId) : undefined;
    if (!bucket) return false;
    return Boolean(bucket[streamType]);
  }

  public getUserStreams(userId: string) {
    return this.remoteStreamsByTgId.get(userId) || {};
  }

  public setVolume(userId: string, volume: number) {
    const uid = this.tgToUid ? this.tgToUid(userId) : userId;
    const sess = uid ? this.peers.get(uid) : undefined;
    if (sess?.audioEl) {
      sess.audioEl.volume = Math.max(0, Math.min(1, volume));
    }
  }

  public toggleSpeaker(): boolean {
    this.isSpeakerMuted = !this.isSpeakerMuted;
    this.peers.forEach((sess) => {
      if (sess.audioEl) sess.audioEl.muted = this.isSpeakerMuted;
    });
    this.sfuAudioEls.forEach((el) => {
      el.muted = this.isSpeakerMuted;
    });
    return this.isSpeakerMuted;
  }

  public handleConnectionData(_data: GroupCallConnectionData, _isPresentation: boolean) {
    this.emitConnectionState('connected');
  }

  private closePeer(uid: string, sess: PeerMeshSession) {
    try {
      sess.pc.close();
    } catch {
      // ignore
    }
    if (sess.audioEl) {
      sess.audioEl.srcObject = null;
      sess.audioEl.remove();
    }
    this.peers.delete(uid);
    this.remoteStreamsByTgId.delete(sess.peerTgId);
  }

  public leave() {
    this.stopSpeakingMonitor();
    this.stopScreenShare();
    if (this.localStream) {
      this.localStream.getTracks().forEach((t) => t.stop());
      this.localStream = undefined;
    }
    if (this.sfuPc) {
      try { this.sfuPc.close(); } catch { /* ignore */ }
      this.sfuPc = undefined;
    }
    this.sfuAudioEls.forEach((el) => {
      el.srcObject = null;
      el.remove();
    });
    this.sfuAudioEls = [];
    this.isSfuMode = false;
    this.activeGroupId = '';
    this.knownParticipantTgIds = [];
    Array.from(this.peers.entries()).forEach(([uid, sess]) => this.closePeer(uid, sess));
    this.peers.clear();
    this.remoteStreamsByTgId.clear();
    this.activeCallId = '';
    this.isAudioEnabled = false;
    this.isVideoEnabled = false;
    this.isPresentationEnabled = false;
    this.emitConnectionState('disconnected');
  }
}

export const groupCallMesh = new FdbGroupCallMeshManager();
