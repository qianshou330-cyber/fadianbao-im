import type {
  GroupCallConnectionData,
  GroupCallParticipant,
  JoinGroupCallPayload,
  StreamType,
} from './types';

import { groupCallMesh } from '../../api/fadianbao/groupCallMesh';

export {
  getDevices,
  switchCameraInput,
  toggleNoiseSuppression,
} from './group/groupCall';

export function joinGroupCall(
  userId: string,
  audioContext: AudioContext,
  audioElement: HTMLAudioElement,
  onUpdate: (update: any) => void,
): Promise<JoinGroupCallPayload | undefined> {
  return groupCallMesh.join(userId, audioContext, audioElement, onUpdate);
}

export function leaveGroupCall() {
  groupCallMesh.leave();
}

export function toggleStream(streamType: StreamType, value?: boolean) {
  return groupCallMesh.toggleStream(streamType, value);
}

export function startSharingScreen(): Promise<JoinGroupCallPayload | undefined> {
  return groupCallMesh.startSharingScreen();
}

export function getUserStreams(userId: string) {
  return groupCallMesh.getUserStreams(userId);
}

export function setVolume(userId: string, volume: number) {
  groupCallMesh.setVolume(userId, volume);
}

export function isStreamEnabled(streamType: StreamType, userId?: string) {
  return groupCallMesh.isStreamEnabled(streamType, userId);
}

export function toggleSpeaker() {
  return groupCallMesh.toggleSpeaker();
}

export function handleUpdateGroupCallParticipants(updatedParticipants: GroupCallParticipant[]) {
  return groupCallMesh.syncParticipants(updatedParticipants);
}

export function handleUpdateGroupCallConnection(data: GroupCallConnectionData, isPresentation: boolean) {
  return groupCallMesh.handleConnectionData(data, isPresentation);
}

export {
  joinPhoneCall, processSignalingMessage, getStreams, toggleStreamP2p, stopPhoneCall, switchCameraInputP2p,
} from './phone/phoneCall';
export * from './phone/signalingMessages';
export {
  IS_SCREENSHARE_SUPPORTED, THRESHOLD,
} from './utils';
export * from './types';
