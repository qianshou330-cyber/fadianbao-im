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
  call_id?: string;
  group_id?: string;
  from_uid?: string;
  to_uid?: string;
  peer_id?: string;
  reason?: string;
  signal_type: 'offer' | 'answer' | 'ice' | 'speaking' | 'sfu_renegotiate';
  payload?: any;
}

export interface GroupCallSfuJoinResponse {
  sfu_enabled?: boolean;
  sdp_answer?: string;
  answer?: string;
  sdp?: string;
  ice_servers?: RTCIceServer[];
}

export interface GroupCallSfuOptions {
  hasVideo?: boolean;
  hasPresentation?: boolean;
}

type SignalSender = (callId: string, toUid: string, signalType: string, payload: any) => Promise<void>;
type IceServerFetcher = () => Promise<RTCIceServer[]>;
type UidResolver = (tgId: string) => string | undefined;
type TgIdResolver = (uid: string) => string;
type SfuJoiner = (
  groupId: string,
  sdpOffer: string,
  callId: string,
  opts?: GroupCallSfuOptions,
) => Promise<GroupCallSfuJoinResponse | undefined>;
type SfuRenegotiator = (
  groupId: string,
  sdpOffer: string,
  callId: string,
  opts?: GroupCallSfuOptions,
) => Promise<GroupCallSfuJoinResponse | undefined>;

export interface ParsedSfuTrackAttribution {
  uid?: string;
  slot: 'audio' | 'video' | 'presentation';
}

export function parseSfuTrackAttribution(
  streamId: string,
  trackId: string,
  trackKind: string,
): ParsedSfuTrackAttribution {
  const defaultSlot: 'audio' | 'video' = trackKind === 'audio' ? 'audio' : 'video';
  const candidates = [streamId, trackId].map((s) => String(s || '').trim()).filter(Boolean);

  // Format 1: explicit FaDianBao SFU labels `fdb-u-<uid>-cam` / `fdb-u-<uid>-scr` / `fdb-u-<uid>-aud`
  for (const raw of candidates) {
    const fdbMatch = raw.match(/^fdb-u-(.+)-(cam|scr|aud)(?:$|[/:,\s])/i)
      || raw.match(/fdb-u-(.+?)-(cam|scr|aud)(?:$|[/:,\s])/i);
    if (fdbMatch) {
      const uid = fdbMatch[1].trim();
      const suffix = fdbMatch[2].toLowerCase();
      const slot = suffix === 'aud' ? 'audio' : (suffix === 'scr' ? 'presentation' : 'video');
      if (uid) return { uid, slot };
    }
  }

  // Format 2: Pion SFU track key `<uid>:<kind>:<origStream>:<origTrack>:<ssrc>`
  for (const raw of candidates) {
    const pionMatch = raw.match(/^([^:\s]+):(audio|video|presentation|screen|cam|scr):(.*)$/i);
    if (pionMatch) {
      const uid = pionMatch[1].trim();
      const kindSeg = pionMatch[2].toLowerCase();
      const restLower = pionMatch[3].toLowerCase();
      let slot: 'audio' | 'video' | 'presentation' = defaultSlot;
      if (kindSeg === 'audio') {
        slot = 'audio';
      } else if (
        kindSeg === 'presentation'
        || kindSeg === 'screen'
        || kindSeg === 'scr'
        || /(?:^|[-_:/])(scr|screen|presentation)(?:$|[-_:/])/.test(restLower)
      ) {
        slot = 'presentation';
      } else {
        slot = 'video';
      }
      if (uid && !/^(?:standby|room)$/i.test(uid)) {
        return { uid, slot };
      }
    }
  }

  // Format 3: Pion SFU streamID equal directly to publisher UID (e.g. `u_alice`)
  const cleanStream = String(streamId || '').trim();
  const isOpaque = !cleanStream
    || /^(?:standby|room|default)[-_]/i.test(cleanStream)
    || /^\{?[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\}?$/i.test(cleanStream);
  if (!isOpaque && /^u_[a-zA-Z0-9_-]+$/.test(cleanStream)) {
    const isPresentationTrack = /(?:^|[-_:/])(scr|screen|presentation)(?:$|[-_:/])/i.test(trackId);
    return {
      uid: cleanStream,
      slot: trackKind === 'audio' ? 'audio' : (isPresentationTrack ? 'presentation' : 'video'),
    };
  }

  return { slot: defaultSlot };
}

interface PeerMeshSession {
  peerUid: string;
  peerTgId: string;
  pc: RTCPeerConnection;
  remoteStream: MediaStream;
  audioEl?: HTMLAudioElement;
}

interface RemoteAudioAnalyserEntry {
  stream: MediaStream;
  source: MediaStreamAudioSourceNode;
  analyser: AnalyserNode;
  buf: Uint8Array<ArrayBuffer>;
  wasSpeaking: boolean;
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
  private renegotiateSfuFn?: SfuRenegotiator;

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
  private sfuAudioElByTgId = new Map<string, HTMLAudioElement>();
  private volumeByTgId = new Map<string, number>();
  private isSfuMode = false;
  private knownParticipantTgIds: string[] = [];
  private onApiUpdate?: (update: any) => void;
  private speakingInterval?: number;
  private audioCtx?: AudioContext;
  private analyser?: AnalyserNode;
  private localBuf?: Uint8Array<ArrayBuffer>;
  private localWasSpeaking = false;
  private remoteAnalysersByTgId = new Map<string, RemoteAudioAnalyserEntry>();
  private localSourceId = 10001;
  private sessionGen = 0;
  private audioReqGen = 0;
  private videoReqGen = 0;
  private isRenegotiatingSfu = false;
  private pendingSfuRenegotiate = false;

  public configure(opts: {
    sendSignal: SignalSender;
    fetchIceServers: IceServerFetcher;
    tgToUid: UidResolver;
    uidToTg: TgIdResolver;
    joinSfu?: SfuJoiner;
    renegotiateSfu?: SfuRenegotiator;
  }) {
    this.sendSignal = opts.sendSignal;
    this.fetchIceServers = opts.fetchIceServers;
    this.tgToUid = opts.tgToUid;
    this.uidToTg = opts.uidToTg;
    this.joinSfu = opts.joinSfu;
    this.renegotiateSfuFn = opts.renegotiateSfu;
  }

  public setActiveCallContext(callId: string, localUid: string, localTgId: string, groupId?: string) {
    if (this.activeCallId && callId && this.activeCallId !== callId) {
      this.sessionGen += 1;
      this.audioReqGen += 1;
      this.videoReqGen += 1;
      this.isRenegotiatingSfu = false;
      this.pendingSfuRenegotiate = false;
    }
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

  private syncLocalTracksOnPc(pc: RTCPeerConnection) {
    const desired = new Map<string, { track: MediaStreamTrack; stream: MediaStream }>();
    if (this.localStream) {
      this.localStream.getTracks().forEach((t) => {
        if (t.readyState !== 'ended') {
          desired.set(t.id, { track: t, stream: this.localStream! });
        }
      });
    }
    if (this.screenStream) {
      this.screenStream.getTracks().forEach((t) => {
        if (t.readyState !== 'ended') {
          desired.set(t.id, { track: t, stream: this.screenStream! });
        }
      });
    }

    const activeSenderTrackIds = new Set<string>();
    const senders = typeof pc.getSenders === 'function' ? pc.getSenders() : [];
    for (const sender of senders) {
      const track = sender?.track;
      if (!track) continue;
      if (!desired.has(track.id)) {
        try {
          pc.removeTrack(sender);
        } catch {
          // ignore sender removal errors
        }
      } else {
        activeSenderTrackIds.add(track.id);
      }
    }

    desired.forEach(({ track, stream }, trackId) => {
      if (!activeSenderTrackIds.has(trackId)) {
        try {
          pc.addTrack(track, stream);
        } catch {
          // ignore duplicate/add track race
        }
      }
    });
  }

  private resolveSfuTargetTgId(
    attr: ParsedSfuTrackAttribution,
    streamId: string,
    trackId: string,
    trackKind: string,
  ): string {
    if (attr.uid) {
      return this.uidToTg ? this.uidToTg(attr.uid) : attr.uid;
    }

    // Substring match against known remote participant UIDs / tgIds
    const combinedIds = `${streamId} ${trackId}`;
    for (const tgId of this.knownParticipantTgIds) {
      if (!tgId || tgId === this.localTgId) continue;
      const uid = this.tgToUid ? this.tgToUid(tgId) : tgId;
      if ((uid && combinedIds.includes(uid)) || combinedIds.includes(tgId)) {
        return tgId;
      }
    }

    // Fallback ONLY for genuinely opaque/standby IDs: pick an unassigned remote participant
    // NEVER overwrite or collapse distinct remote video streams onto an already-occupied first user!
    const remoteParticipants = this.knownParticipantTgIds.filter((id) => id && id !== this.localTgId);
    if (trackKind === 'video') {
      const slotKey = attr.slot === 'presentation' ? 'presentation' : 'video';
      const unassigned = remoteParticipants.find((id) => {
        const b = this.remoteStreamsByTgId.get(id);
        return !b || !b[slotKey];
      });
      if (unassigned) return unassigned;
      return streamId || trackId;
    }

    const unassignedAudio = remoteParticipants.find((id) => !this.remoteStreamsByTgId.get(id)?.audio);
    if (unassignedAudio) return unassignedAudio;
    return streamId || trackId || remoteParticipants[0] || '';
  }

  private removeSfuAudioElement(tgId: string) {
    const prev = this.sfuAudioElByTgId.get(tgId);
    if (prev) {
      try {
        prev.pause?.();
        prev.srcObject = null;
        prev.remove();
      } catch {
        // ignore
      }
      this.sfuAudioElByTgId.delete(tgId);
      this.sfuAudioEls = this.sfuAudioEls.filter((el) => el !== prev);
    }
  }

  public attachSfuRemoteTrack(ev: RTCTrackEvent) {
    const incomingStream = ev.streams?.[0] || new MediaStream([ev.track]);
    const streamId = incomingStream.id || '';
    const trackId = ev.track?.id || '';
    const attr = parseSfuTrackAttribution(streamId, trackId, ev.track.kind);
    const targetTgId = this.resolveSfuTargetTgId(attr, streamId, trackId, ev.track.kind);

    // Ignore loopback/self echo tracks
    if (!targetTgId || (this.localTgId && targetTgId === this.localTgId)) {
      return;
    }

    const bucket = this.remoteStreamsByTgId.get(targetTgId) || {};
    let assignedSlot: 'audio' | 'video' | 'presentation' = attr.slot;

    if (ev.track.kind === 'audio') {
      assignedSlot = 'audio';
      bucket.audio = incomingStream;
      if (typeof document !== 'undefined') {
        this.removeSfuAudioElement(targetTgId);
        const el = document.createElement('audio');
        el.autoplay = true;
        (el as any).playsInline = true;
        el.muted = this.isSpeakerMuted;
        el.volume = this.volumeByTgId.get(targetTgId) ?? 1;
        el.srcObject = incomingStream;
        el.play?.()?.catch(() => undefined);
        this.sfuAudioElByTgId.set(targetTgId, el);
        this.sfuAudioEls.push(el);
      }
      this.attachRemoteAudioAnalyser(targetTgId, incomingStream);
    } else if (ev.track.kind === 'video') {
      if (attr.slot === 'presentation') {
        assignedSlot = 'presentation';
        bucket.presentation = incomingStream;
      } else if (bucket.video && bucket.video.id !== incomingStream.id && !attr.uid) {
        assignedSlot = 'presentation';
        bucket.presentation = incomingStream;
      } else {
        assignedSlot = 'video';
        bucket.video = incomingStream;
      }
    }
    this.remoteStreamsByTgId.set(targetTgId, bucket);
    this.emitStreamsUpdate(targetTgId);

    const cleanupSlot = () => {
      const cur = this.remoteStreamsByTgId.get(targetTgId);
      if (cur && cur[assignedSlot] === incomingStream) {
        cur[assignedSlot] = undefined;
        if (!cur.audio && !cur.video && !cur.presentation) {
          this.remoteStreamsByTgId.delete(targetTgId);
        }
        if (assignedSlot === 'audio') {
          this.detachRemoteAudioAnalyser(targetTgId);
          this.removeSfuAudioElement(targetTgId);
        }
        this.emitStreamsUpdate(targetTgId);
      }
    };
    ev.track.onended = cleanupSlot;
    ev.track.onmute = () => {
      // Transient ICE/network mutes happen in real browsers: keep video/presentation buckets intact.
      if (assignedSlot === 'audio') {
        const cur = this.remoteStreamsByTgId.get(targetTgId);
        if (cur?.audio !== incomingStream) return;
        const entry = this.remoteAnalysersByTgId.get(targetTgId);
        if (entry?.wasSpeaking) {
          entry.wasSpeaking = false;
          if (this.activeCallId && this.onApiUpdate) {
            this.onApiUpdate({
              '@type': 'updateGroupCallParticipants',
              groupCallId: this.activeCallId,
              participants: [{
                id: targetTgId,
                isSelf: false,
                isMuted: false,
                amplitude: 0,
              }],
            });
          }
        }
      }
    };
    ev.track.onunmute = () => {
      if (ev.track.readyState === 'ended') return;
      const cur = this.remoteStreamsByTgId.get(targetTgId) || {};
      if (cur[assignedSlot] && cur[assignedSlot] !== incomingStream) return;
      cur[assignedSlot] = incomingStream;
      this.remoteStreamsByTgId.set(targetTgId, cur);
      if (assignedSlot === 'audio') {
        if (!this.remoteAnalysersByTgId.has(targetTgId)) {
          this.attachRemoteAudioAnalyser(targetTgId, incomingStream);
        }
      }
    };
  }

  public async tryJoinSfu(groupId?: string): Promise<boolean> {
    const gid = groupId || this.activeGroupId;
    if (!gid || !this.joinSfu) return false;
    this.activeGroupId = gid;
    if (this.sfuPc && this.isSfuMode) return true;

    const gen = this.sessionGen;

    if (this.fetchIceServers) {
      this.iceServers = await this.fetchIceServers().catch(() => DEFAULT_CN_ICE_SERVERS);
      if (gen !== this.sessionGen || !this.activeGroupId) return false;
      if (this.sfuPc && this.isSfuMode) return true;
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
      if (gen !== this.sessionGen) return;
      this.attachSfuRemoteTrack(ev);
    };

    try {
      const offer = await pc.createOffer({ offerToReceiveAudio: true, offerToReceiveVideo: true });
      if (gen !== this.sessionGen) {
        try { pc.close(); } catch { /* ignore */ }
        return false;
      }
      await pc.setLocalDescription(offer);
      if (gen !== this.sessionGen) {
        try { pc.close(); } catch { /* ignore */ }
        return false;
      }
      await this.waitForIceGathering(pc, 1200);
      if (gen !== this.sessionGen) {
        try { pc.close(); } catch { /* ignore */ }
        return false;
      }
      const localSdp = pc.localDescription?.sdp || offer.sdp || '';
      const res = await this.joinSfu(gid, localSdp, this.activeCallId, {
        hasVideo: this.isVideoEnabled,
        hasPresentation: this.isPresentationEnabled,
      });
      if (gen !== this.sessionGen) {
        try { pc.close(); } catch { /* ignore */ }
        return false;
      }
      const answerSdp = String(res?.sdp_answer || res?.answer || res?.sdp || '').trim();
      if (!res || res.sfu_enabled === false || !answerSdp) {
        pc.close();
        if (gen === this.sessionGen) {
          this.isSfuMode = false;
        }
        return false;
      }
      await pc.setRemoteDescription({ type: 'answer', sdp: answerSdp });
      if (gen !== this.sessionGen) {
        try { pc.close(); } catch { /* ignore */ }
        return false;
      }
      if (this.sfuPc && this.sfuPc !== pc) {
        try { pc.close(); } catch { /* ignore */ }
        return this.isSfuMode;
      }
      this.sfuPc = pc;
      this.isSfuMode = true;
      // Close any existing P2P mesh sessions once SFU transport is active
      Array.from(this.peers.entries()).forEach(([uid, sess]) => this.closePeer(uid, sess));
      this.emitConnectionState('connected');
      return true;
    } catch {
      try { pc.close(); } catch { /* ignore */ }
      if (gen === this.sessionGen) {
        this.isSfuMode = false;
      }
      return false;
    }
  }

  public async renegotiateSfu() {
    if (!this.isSfuMode || !this.sfuPc || (!this.renegotiateSfuFn && !this.joinSfu) || !this.activeGroupId) return;
    if (this.isRenegotiatingSfu) {
      this.pendingSfuRenegotiate = true;
      return;
    }
    const gen = this.sessionGen;
    const pc = this.sfuPc;
    this.isRenegotiatingSfu = true;
    try {
      this.syncLocalTracksOnPc(pc);
      const offer = await pc.createOffer({ offerToReceiveAudio: true, offerToReceiveVideo: true });
      if (gen !== this.sessionGen || this.sfuPc !== pc) return;
      await pc.setLocalDescription(offer);
      if (gen !== this.sessionGen || this.sfuPc !== pc) return;
      await this.waitForIceGathering(pc, 1000);
      if (gen !== this.sessionGen || this.sfuPc !== pc) return;
      const localSdp = pc.localDescription?.sdp || offer.sdp || '';
      const opts: GroupCallSfuOptions = {
        hasVideo: this.isVideoEnabled,
        hasPresentation: this.isPresentationEnabled,
      };
      let res: GroupCallSfuJoinResponse | undefined;
      if (this.renegotiateSfuFn) {
        res = await this.renegotiateSfuFn(this.activeGroupId, localSdp, this.activeCallId, opts).catch(() => undefined);
      }
      if (gen !== this.sessionGen || this.sfuPc !== pc) return;
      if ((!res || res.sfu_enabled === false || (!res.sdp_answer && !res.answer && !res.sdp)) && this.joinSfu) {
        res = await this.joinSfu(this.activeGroupId, localSdp, this.activeCallId, opts).catch(() => undefined);
      }
      if (gen !== this.sessionGen || this.sfuPc !== pc) return;
      const answerSdp = String(res?.sdp_answer || res?.answer || res?.sdp || '').trim();
      if (answerSdp && pc.signalingState === 'have-local-offer') {
        await pc.setRemoteDescription({ type: 'answer', sdp: answerSdp });
      }
    } catch {
      // ignore transient SFU renegotiation error
    } finally {
      if (gen === this.sessionGen && this.sfuPc === pc) {
        this.isRenegotiatingSfu = false;
        if (this.pendingSfuRenegotiate && this.isSfuMode) {
          this.pendingSfuRenegotiate = false;
          void this.renegotiateSfu();
        } else {
          this.pendingSfuRenegotiate = false;
        }
      }
    }
  }

  public async join(
    userId: string,
    _audioContext: AudioContext,
    _audioElement: HTMLAudioElement,
    onUpdate: (update: any) => void,
  ): Promise<JoinGroupCallPayload | undefined> {
    this.sessionGen += 1;
    this.audioReqGen += 1;
    this.videoReqGen += 1;
    const gen = this.sessionGen;
    this.isRenegotiatingSfu = false;
    this.pendingSfuRenegotiate = false;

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
      if (gen !== this.sessionGen) return undefined;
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
        if (gen !== this.sessionGen) {
          stream.getTracks().forEach((t) => t.stop());
          return undefined;
        }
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
      if (gen !== this.sessionGen) return undefined;
      // Listen-only fallback when microphone is unavailable (e.g., desktop without mic or headless test)
      this.localStream = undefined;
    }

    if (gen !== this.sessionGen) return undefined;

    // Notify Telegram Web A UI immediately that transport is connected
    this.emitConnectionState('connected');
    this.emitStreamsUpdate(this.localTgId);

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

  private emitStreamsUpdate(userId?: string) {
    if (!userId || !this.activeCallId || !this.onApiUpdate) return;
    try {
      this.onApiUpdate({
        '@type': 'updateGroupCallStreams',
        userId,
        hasAudioStream: this.isStreamEnabled('audio', userId),
        hasVideoStream: this.isStreamEnabled('video', userId),
        hasPresentationStream: this.isStreamEnabled('presentation', userId),
      });
    } catch {
      // ignore
    }
  }

  private ensureAudioContext(): AudioContext | undefined {
    if (this.audioCtx) return this.audioCtx;
    if (typeof window === 'undefined') return undefined;
    try {
      const AudioCtx = window.AudioContext || (window as any).webkitAudioContext;
      if (!AudioCtx) return undefined;
      this.audioCtx = new AudioCtx();
      return this.audioCtx;
    } catch {
      return undefined;
    }
  }

  private ensureSpeakingInterval() {
    if (this.speakingInterval || typeof window === 'undefined') return;
    this.speakingInterval = window.setInterval(() => {
      if (!this.onApiUpdate || !this.activeCallId) return;
      const updates: any[] = [];

      if (this.analyser && this.localBuf && this.isAudioEnabled) {
        this.analyser.getByteFrequencyData(this.localBuf);
        let sum = 0;
        for (let i = 0; i < this.localBuf.length; i += 1) sum += this.localBuf[i];
        const avg = sum / this.localBuf.length;
        if (avg > 14) {
          this.localWasSpeaking = true;
          updates.push({
            id: this.localTgId,
            isSelf: true,
            isMuted: false,
            amplitude: Math.min(1, avg / 90),
            source: this.localSourceId,
          });
        } else if (this.localWasSpeaking) {
          this.localWasSpeaking = false;
          updates.push({
            id: this.localTgId,
            isSelf: true,
            isMuted: false,
            amplitude: 0,
            source: this.localSourceId,
          });
        }
      }

      this.remoteAnalysersByTgId.forEach((entry, tgId) => {
        try {
          entry.analyser.getByteFrequencyData(entry.buf);
          let sum = 0;
          for (let i = 0; i < entry.buf.length; i += 1) sum += entry.buf[i];
          const avg = sum / entry.buf.length;
          if (avg > 14) {
            entry.wasSpeaking = true;
            updates.push({
              id: tgId,
              isSelf: false,
              isMuted: false,
              amplitude: Math.min(1, avg / 90),
            });
          } else if (entry.wasSpeaking) {
            entry.wasSpeaking = false;
            updates.push({
              id: tgId,
              isSelf: false,
              isMuted: false,
              amplitude: 0,
            });
          }
        } catch {
          // ignore transient analyser read errors
        }
      });

      if (updates.length > 0) {
        this.onApiUpdate({
          '@type': 'updateGroupCallParticipants',
          groupCallId: this.activeCallId,
          participants: updates,
        });
      }
    }, 250);
  }

  private attachRemoteAudioAnalyser(tgId: string, stream: MediaStream) {
    if (!tgId || tgId === this.localTgId) return;
    this.detachRemoteAudioAnalyser(tgId);
    const ctx = this.ensureAudioContext();
    if (!ctx || typeof ctx.createMediaStreamSource !== 'function') return;
    try {
      const source = ctx.createMediaStreamSource(stream);
      const analyser = ctx.createAnalyser();
      analyser.fftSize = 256;
      source.connect(analyser);
      const buf = new Uint8Array(analyser.frequencyBinCount);
      this.remoteAnalysersByTgId.set(tgId, {
        stream,
        source,
        analyser,
        buf,
        wasSpeaking: false,
      });
      this.ensureSpeakingInterval();
    } catch {
      // ignore audio context errors in restricted environments
    }
  }

  private detachRemoteAudioAnalyser(tgId: string) {
    const entry = this.remoteAnalysersByTgId.get(tgId);
    if (!entry) return;
    const wasSpeaking = entry.wasSpeaking;
    entry.wasSpeaking = false;
    try {
      entry.source.disconnect();
      entry.analyser.disconnect();
    } catch {
      // ignore
    }
    this.remoteAnalysersByTgId.delete(tgId);
    if (wasSpeaking && this.activeCallId && this.onApiUpdate) {
      this.onApiUpdate({
        '@type': 'updateGroupCallParticipants',
        groupCallId: this.activeCallId,
        participants: [{
          id: tgId,
          isSelf: false,
          isMuted: false,
          amplitude: 0,
        }],
      });
    }
    if (!this.analyser && this.remoteAnalysersByTgId.size === 0 && this.speakingInterval) {
      window.clearInterval(this.speakingInterval);
      this.speakingInterval = undefined;
    }
  }

  private startSpeakingMonitor(stream: MediaStream) {
    const ctx = this.ensureAudioContext();
    if (!ctx) return;
    try {
      const source = ctx.createMediaStreamSource(stream);
      this.analyser = ctx.createAnalyser();
      this.analyser.fftSize = 256;
      source.connect(this.analyser);
      this.localBuf = new Uint8Array(this.analyser.frequencyBinCount);
      this.localWasSpeaking = false;
      this.ensureSpeakingInterval();
    } catch {
      // ignore audio context errors in restricted environments
    }
  }

  private stopSpeakingMonitor() {
    if (this.speakingInterval) {
      window.clearInterval(this.speakingInterval);
      this.speakingInterval = undefined;
    }
    this.remoteAnalysersByTgId.forEach((entry) => {
      try {
        entry.source.disconnect();
        entry.analyser.disconnect();
      } catch {
        // ignore
      }
    });
    this.remoteAnalysersByTgId.clear();
    if (this.audioCtx) {
      this.audioCtx.close().catch(() => undefined);
      this.audioCtx = undefined;
    }
    this.analyser = undefined;
    this.localBuf = undefined;
    this.localWasSpeaking = false;
  }

  public async syncParticipants(participants: GroupCallParticipant[]) {
    if (!this.activeCallId || !this.localUid) return;
    const gen = this.sessionGen;
    const activeTgIds = new Set<string>(
      participants
        .filter((p) => p.id && !p.isLeft)
        .map((p) => p.id),
    );
    this.knownParticipantTgIds = Array.from(activeTgIds);

    // Prune departed remote participants in both SFU and P2P modes (Pion standby tracks can outlive peer leave)
    const trackedRemoteTgIds = new Set<string>([
      ...this.remoteStreamsByTgId.keys(),
      ...this.remoteAnalysersByTgId.keys(),
      ...this.sfuAudioElByTgId.keys(),
    ]);
    for (const tgId of trackedRemoteTgIds) {
      if (!tgId || tgId === this.localTgId) continue;
      if (!activeTgIds.has(tgId)) {
        this.detachRemoteAudioAnalyser(tgId);
        this.removeSfuAudioElement(tgId);
        this.remoteStreamsByTgId.delete(tgId);
        this.emitStreamsUpdate(tgId);
      }
    }

    // When connected to unified fadianbao-sfu, media flows via single SFU PeerConnection (no P2P mesh glare)
    if (this.isSfuMode && this.sfuPc) return;

    const activePeerUids = new Set<string>();

    for (const p of participants) {
      if (gen !== this.sessionGen) return;
      if (!p.id || p.id === this.localTgId || p.isLeft) continue;
      const peerUid = this.tgToUid ? this.tgToUid(p.id) : p.id;
      if (!peerUid || peerUid === this.localUid) continue;
      activePeerUids.add(peerUid);

      // Deterministic Mesh initiator rule: lexicographically smaller UID sends the Offer (prevents WebRTC glare!)
      if (!this.peers.has(peerUid) && this.peers.size < 8) {
        const shouldInitiate = this.localUid < peerUid;
        await this.ensurePeerConnection(peerUid, p.id, shouldInitiate);
        if (gen !== this.sessionGen) return;
      }
    }

    if (gen !== this.sessionGen) return;

    // Clean up departed peers
    for (const [uid, sess] of this.peers.entries()) {
      if (!activePeerUids.has(uid)) {
        this.closePeer(uid, sess);
      }
    }
  }

  private async ensurePeerConnection(peerUid: string, peerTgId: string, initiateOffer: boolean): Promise<PeerMeshSession | undefined> {
    const existing = this.peers.get(peerUid);
    if (existing) return existing;

    const gen = this.sessionGen;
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
      if (gen !== this.sessionGen) return;
      if (ev.candidate && this.sendSignal && this.activeCallId) {
        void this.sendSignal(this.activeCallId, peerUid, 'ice', ev.candidate.toJSON()).catch(() => undefined);
      }
    };

    pc.ontrack = (ev) => {
      if (gen !== this.sessionGen) return;
      const incomingStream = ev.streams?.[0] || remoteStream;
      if (typeof remoteStream.getTrackById === 'function' && !remoteStream.getTrackById(ev.track.id)) {
        remoteStream.addTrack(ev.track);
      }
      const bucket = this.remoteStreamsByTgId.get(peerTgId) || {};
      let assignedSlot: 'audio' | 'video' | 'presentation' = ev.track.kind === 'audio' ? 'audio' : 'video';
      if (ev.track.kind === 'audio') {
        assignedSlot = 'audio';
        bucket.audio = incomingStream;
        if (typeof document !== 'undefined') {
          if (!sess.audioEl) {
            const el = document.createElement('audio');
            el.autoplay = true;
            (el as any).playsInline = true;
            el.muted = this.isSpeakerMuted;
            el.volume = this.volumeByTgId.get(peerTgId) ?? 1;
            sess.audioEl = el;
          }
          sess.audioEl.srcObject = incomingStream;
          sess.audioEl.play?.()?.catch(() => undefined);
        }
        this.attachRemoteAudioAnalyser(peerTgId, incomingStream);
      } else if (ev.track.kind === 'video') {
        if (bucket.video && bucket.video.id !== incomingStream.id) {
          assignedSlot = 'presentation';
          bucket.presentation = incomingStream;
        } else {
          assignedSlot = 'video';
          bucket.video = incomingStream;
        }
      }
      this.remoteStreamsByTgId.set(peerTgId, bucket);
      this.emitStreamsUpdate(peerTgId);

      ev.track.onended = () => {
        try {
          remoteStream.removeTrack?.(ev.track);
        } catch {
          // ignore
        }
        const cur = this.remoteStreamsByTgId.get(peerTgId);
        if (cur && cur[assignedSlot] === incomingStream) {
          cur[assignedSlot] = undefined;
          if (!cur.audio && !cur.video && !cur.presentation) {
            this.remoteStreamsByTgId.delete(peerTgId);
          }
          if (assignedSlot === 'audio') {
            this.detachRemoteAudioAnalyser(peerTgId);
            if (sess.audioEl) {
              try {
                sess.audioEl.pause?.();
                sess.audioEl.srcObject = null;
                sess.audioEl.remove();
              } catch {
                // ignore
              }
              sess.audioEl = undefined;
            }
          }
          this.emitStreamsUpdate(peerTgId);
        }
      };
    };

    if (initiateOffer && this.sendSignal && this.activeCallId) {
      try {
        const offer = await pc.createOffer({ offerToReceiveAudio: true, offerToReceiveVideo: true });
        if (gen !== this.sessionGen) {
          this.closePeer(peerUid, sess);
          return undefined;
        }
        await pc.setLocalDescription(offer);
        if (gen !== this.sessionGen) {
          this.closePeer(peerUid, sess);
          return undefined;
        }
        await this.sendSignal(this.activeCallId, peerUid, 'offer', offer);
      } catch {
        // ignore negotiation failure
      }
    }

    if (gen !== this.sessionGen) {
      this.closePeer(peerUid, sess);
      return undefined;
    }

    return sess;
  }

  public async handleSignal(msg: GroupCallSignalMessage) {
    if (msg?.signal_type === 'sfu_renegotiate') {
      if (!this.activeCallId) return;
      if (msg.call_id && msg.call_id !== this.activeCallId) return;
      if (msg.group_id && this.activeGroupId && msg.group_id !== this.activeGroupId) return;
      if (this.isSfuMode && this.sfuPc) {
        await this.renegotiateSfu();
      }
      return;
    }

    if (!msg?.from_uid || msg.from_uid === this.localUid) return;
    if (this.activeCallId && msg.call_id && msg.call_id !== this.activeCallId) return;

    const gen = this.sessionGen;
    const peerTgId = this.uidToTg ? this.uidToTg(msg.from_uid) : msg.from_uid;
    const sess = await this.ensurePeerConnection(msg.from_uid, peerTgId, false);
    if (!sess || gen !== this.sessionGen) return;
    const { pc } = sess;

    try {
      if (msg.signal_type === 'offer' && msg.payload) {
        await pc.setRemoteDescription(new RTCSessionDescription(msg.payload));
        if (gen !== this.sessionGen) return;
        const answer = await pc.createAnswer();
        if (gen !== this.sessionGen) return;
        await pc.setLocalDescription(answer);
        if (gen !== this.sessionGen) return;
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
    const gen = this.sessionGen;

    if (streamType === 'audio') {
      this.audioReqGen += 1;
      const reqGen = this.audioReqGen;
      const next = value !== undefined ? value : !this.isAudioEnabled;
      this.isAudioEnabled = next;
      const liveAudioTracks = this.localStream?.getAudioTracks?.().filter((t) => t.readyState !== 'ended') || [];
      if (next && liveAudioTracks.length === 0 && typeof navigator !== 'undefined' && navigator.mediaDevices?.getUserMedia) {
        try {
          const audioStream = await navigator.mediaDevices.getUserMedia({
            audio: {
              echoCancellation: true,
              noiseSuppression: true,
              autoGainControl: true,
            },
            video: false,
          });
          if (gen !== this.sessionGen || reqGen !== this.audioReqGen || !this.isAudioEnabled) {
            audioStream.getTracks().forEach((t) => t.stop());
            return gen === this.sessionGen ? this.isAudioEnabled : false;
          }
          if (!this.localStream) {
            this.localStream = audioStream;
          } else {
            this.localStream.getAudioTracks?.().forEach((t) => {
              try { t.stop(); } catch { /* ignore */ }
              try { this.localStream?.removeTrack(t); } catch { /* ignore */ }
            });
            audioStream.getAudioTracks().forEach((t) => {
              this.localStream!.addTrack(t);
            });
          }
          if (this.localTgId) {
            const bucket = this.remoteStreamsByTgId.get(this.localTgId) || {};
            bucket.audio = this.localStream;
            this.remoteStreamsByTgId.set(this.localTgId, bucket);
          }
          this.startSpeakingMonitor(audioStream);
          this.renegotiateAllPeers();
        } catch {
          if (gen === this.sessionGen && reqGen === this.audioReqGen) {
            this.isAudioEnabled = false;
            this.emitStreamsUpdate(this.localTgId);
          }
          return gen === this.sessionGen ? this.isAudioEnabled : false;
        }
      }
      if (gen !== this.sessionGen || reqGen !== this.audioReqGen) {
        return gen === this.sessionGen ? this.isAudioEnabled : false;
      }
      this.localStream?.getAudioTracks?.().forEach((t) => {
        t.enabled = this.isAudioEnabled;
      });
      if (!this.isAudioEnabled && this.localWasSpeaking) {
        this.localWasSpeaking = false;
        if (this.activeCallId && this.onApiUpdate && this.localTgId) {
          this.onApiUpdate({
            '@type': 'updateGroupCallParticipants',
            groupCallId: this.activeCallId,
            participants: [{
              id: this.localTgId,
              isSelf: true,
              isMuted: true,
              amplitude: 0,
              source: this.localSourceId,
            }],
          });
        }
      }
      this.emitStreamsUpdate(this.localTgId);
      return this.isAudioEnabled;
    }

    if (streamType === 'video') {
      this.videoReqGen += 1;
      const reqGen = this.videoReqGen;
      const next = value !== undefined ? value : !this.isVideoEnabled;
      if (next && !fdbFeatureFlags.isAllowed('allow_video_call')) {
        this.isVideoEnabled = false;
        this.emitStreamsUpdate(this.localTgId);
        return false;
      }
      this.isVideoEnabled = next;
      if (next && typeof navigator !== 'undefined' && navigator.mediaDevices?.getUserMedia) {
        try {
          const camStream = await navigator.mediaDevices.getUserMedia({ video: { width: 640, height: 480 } });
          if (gen !== this.sessionGen || reqGen !== this.videoReqGen || !this.isVideoEnabled) {
            camStream.getTracks().forEach((t) => t.stop());
            return gen === this.sessionGen ? this.isVideoEnabled : false;
          }
          if (!fdbFeatureFlags.isAllowed('allow_video_call')) {
            camStream.getTracks().forEach((t) => t.stop());
            this.isVideoEnabled = false;
            this.emitStreamsUpdate(this.localTgId);
            return false;
          }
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
          if (gen === this.sessionGen && reqGen === this.videoReqGen) {
            this.isVideoEnabled = false;
            this.emitStreamsUpdate(this.localTgId);
          }
          return gen === this.sessionGen ? this.isVideoEnabled : false;
        }
      } else if (!next && this.localStream) {
        this.localStream.getVideoTracks().forEach((t) => {
          t.stop();
          this.localStream?.removeTrack(t);
        });
        const bucket = this.remoteStreamsByTgId.get(this.localTgId);
        if (bucket) bucket.video = undefined;
        this.renegotiateAllPeers();
      }
      if (gen === this.sessionGen && reqGen === this.videoReqGen) {
        this.emitStreamsUpdate(this.localTgId);
      }
      return gen === this.sessionGen ? this.isVideoEnabled : false;
    }

    if (streamType === 'presentation') {
      const next = value !== undefined ? value : !this.isPresentationEnabled;
      if (!next) {
        this.stopScreenShare(true);
      }
      return this.isPresentationEnabled;
    }

    return false;
  }

  public async startSharingScreen(): Promise<JoinGroupCallPayload | undefined> {
    if (!fdbFeatureFlags.isAllowed('allow_screen_share')) {
      return undefined;
    }
    const gen = this.sessionGen;
    try {
      if (typeof navigator === 'undefined' || !navigator.mediaDevices?.getDisplayMedia) return undefined;
      const stream = await navigator.mediaDevices.getDisplayMedia({ video: true, audio: false });
      if (gen !== this.sessionGen || !fdbFeatureFlags.isAllowed('allow_screen_share')) {
        stream.getTracks().forEach((t) => t.stop());
        return undefined;
      }
      if (this.screenStream && this.screenStream !== stream) {
        this.screenStream.getTracks().forEach((t) => {
          t.onended = null;
          t.stop();
        });
      }
      this.screenStream = stream;
      this.isPresentationEnabled = true;
      const bucket = this.remoteStreamsByTgId.get(this.localTgId) || {};
      bucket.presentation = stream;
      this.remoteStreamsByTgId.set(this.localTgId, bucket);

      const track = stream.getVideoTracks()[0];
      if (track) {
        track.onended = () => {
          if (this.screenStream === stream) {
            this.stopScreenShare(true);
          }
        };
      }
      this.renegotiateAllPeers();
      this.emitStreamsUpdate(this.localTgId);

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

  public stopScreenShare(shouldRenegotiate = true) {
    const hadScreen = Boolean(this.screenStream || this.isPresentationEnabled);
    this.isPresentationEnabled = false;
    if (this.screenStream) {
      this.screenStream.getTracks().forEach((t) => {
        t.onended = null;
        t.stop();
      });
      this.screenStream = undefined;
    }
    const bucket = this.remoteStreamsByTgId.get(this.localTgId);
    if (bucket) bucket.presentation = undefined;
    if (hadScreen) {
      this.emitStreamsUpdate(this.localTgId);
    }
    if (shouldRenegotiate && hadScreen && this.activeCallId) {
      this.renegotiateAllPeers();
    }
  }

  private renegotiateAllPeers() {
    if (this.isSfuMode && this.sfuPc) {
      void this.renegotiateSfu();
      return;
    }
    if (!this.sendSignal || !this.activeCallId) return;
    const gen = this.sessionGen;
    const callId = this.activeCallId;
    this.peers.forEach(async (sess, peerUid) => {
      try {
        if (gen !== this.sessionGen) return;
        this.syncLocalTracksOnPc(sess.pc);
        const offer = await sess.pc.createOffer();
        if (gen !== this.sessionGen) return;
        await sess.pc.setLocalDescription(offer);
        if (gen !== this.sessionGen) return;
        await this.sendSignal!(callId, peerUid, 'offer', offer);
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
    const clamped = Math.max(0, Math.min(1, Number.isFinite(volume) ? volume : 1));
    this.volumeByTgId.set(userId, clamped);
    const sfuAudioEl = this.sfuAudioElByTgId.get(userId);
    if (sfuAudioEl) {
      sfuAudioEl.volume = clamped;
    }
    const uid = this.tgToUid ? this.tgToUid(userId) : userId;
    const sess = uid ? this.peers.get(uid) : undefined;
    if (sess?.audioEl) {
      sess.audioEl.volume = clamped;
    }
  }

  public getSfuAudioElement(userId: string): HTMLAudioElement | undefined {
    return this.sfuAudioElByTgId.get(userId);
  }

  public toggleSpeaker(): boolean {
    this.isSpeakerMuted = !this.isSpeakerMuted;
    this.peers.forEach((sess) => {
      if (sess.audioEl) sess.audioEl.muted = this.isSpeakerMuted;
    });
    this.sfuAudioElByTgId.forEach((el) => {
      el.muted = this.isSpeakerMuted;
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
    this.detachRemoteAudioAnalyser(sess.peerTgId);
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
    this.sessionGen += 1;
    this.audioReqGen += 1;
    this.videoReqGen += 1;
    this.isRenegotiatingSfu = false;
    this.pendingSfuRenegotiate = false;
    this.stopSpeakingMonitor();
    this.stopScreenShare(false);
    if (this.localStream) {
      this.localStream.getTracks().forEach((t) => t.stop());
      this.localStream = undefined;
    }
    if (this.sfuPc) {
      try { this.sfuPc.close(); } catch { /* ignore */ }
      this.sfuPc = undefined;
    }
    this.sfuAudioElByTgId.forEach((el) => {
      el.srcObject = null;
      el.remove();
    });
    this.sfuAudioElByTgId.clear();
    this.sfuAudioEls.forEach((el) => {
      el.srcObject = null;
      el.remove();
    });
    this.sfuAudioEls = [];
    this.volumeByTgId.clear();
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
