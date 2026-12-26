package sfu

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"
)

const (
	// Version identifies the fadianbao-sfu sidecar protocol and build version.
	Version = "4.6.19"

	// DefaultMaxVoicePerRoom is the locked default voice/total participant cap per room.
	DefaultMaxVoicePerRoom = 30

	// DefaultMaxVideoPerRoom is the locked default concurrent video + presentation publisher cap per room.
	DefaultMaxVideoPerRoom = 9

	// DefaultTelegramAudioRecvSlots is the number of pre-allocated independent outbound audio slots per Telegram peer.
	DefaultTelegramAudioRecvSlots = 8

	// DefaultTelegramVideoRecvSlots is the number of pre-allocated independent outbound video/presentation slots per Telegram peer.
	DefaultTelegramVideoRecvSlots = 9

	// DefaultMediaPort is the single-port UDP/TCP ICE-Lite media mux port.
	DefaultMediaPort = 18810

	// DefaultControlAddr is the default loopback control plane bind address.
	DefaultControlAddr = "127.0.0.1:18811"

	// DefaultControlURL is the default loopback control plane base URL.
	DefaultControlURL = "http://127.0.0.1:18811"

	// DefaultDisconnectGrace is how long a disconnected/failed peer stays before GC.
	DefaultDisconnectGrace = 15 * time.Second

	// DefaultPLICadence is the periodic keyframe request interval for active video publishers.
	DefaultPLICadence = 3 * time.Second

	// HeaderSFUSecret is the shared secret HTTP header protecting /internal/* routes.
	HeaderSFUSecret = "X-SFU-Secret"
)

// Structured error codes shared across the SFU engine, HTTP control server, and Go client.
const (
	ErrCodeParticipantsTooMuch = "GROUPCALL_PARTICIPANTS_TOO_MUCH"
	ErrCodeVideoLimitExceeded  = "VIDEO_LIMIT_EXCEEDED"
	ErrCodeRoomNotFound        = "ROOM_NOT_FOUND"
	ErrCodePeerNotFound        = "PEER_NOT_FOUND"
	ErrCodeInvalidPayload      = "INVALID_PAYLOAD"
	ErrCodeUnauthorized        = "UNAUTHORIZED"
	ErrCodeEngineClosed        = "ENGINE_CLOSED"
	ErrCodeInternal            = "INTERNAL_ERROR"
)

// SFUError carries a machine-readable error code and HTTP status code.
type SFUError struct {
	Code       string `json:"code"`
	StatusCode int    `json:"-"`
	Message    string `json:"error"`
}

func (e *SFUError) Error() string {
	if e == nil {
		return ""
	}
	if e.Message == "" {
		return e.Code
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

// Is allows errors.Is matching against sentinel SFUErrors by error code.
func (e *SFUError) Is(target error) bool {
	var t *SFUError
	if !errors.As(target, &t) || t == nil {
		return false
	}
	return e.Code != "" && e.Code == t.Code
}

// Sentinel errors for callers using errors.Is.
var (
	ErrParticipantsTooMuch = &SFUError{
		Code:       ErrCodeParticipantsTooMuch,
		StatusCode: http.StatusTooManyRequests,
		Message:    "group call participant limit reached",
	}
	ErrVideoLimitExceeded = &SFUError{
		Code:       ErrCodeVideoLimitExceeded,
		StatusCode: http.StatusTooManyRequests,
		Message:    "concurrent video/presentation publisher limit reached",
	}
	ErrRoomNotFound = &SFUError{
		Code:       ErrCodeRoomNotFound,
		StatusCode: http.StatusNotFound,
		Message:    "room not found",
	}
	ErrPeerNotFound = &SFUError{
		Code:       ErrCodePeerNotFound,
		StatusCode: http.StatusNotFound,
		Message:    "peer not found",
	}
	ErrInvalidPayload = &SFUError{
		Code:       ErrCodeInvalidPayload,
		StatusCode: http.StatusBadRequest,
		Message:    "invalid payload",
	}
	ErrUnauthorized = &SFUError{
		Code:       ErrCodeUnauthorized,
		StatusCode: http.StatusUnauthorized,
		Message:    "unauthorized",
	}
	ErrEngineClosed = &SFUError{
		Code:       ErrCodeEngineClosed,
		StatusCode: http.StatusServiceUnavailable,
		Message:    "sfu engine is closed",
	}
)

func wrapSFUError(base *SFUError, format string, args ...any) *SFUError {
	return &SFUError{
		Code:       base.Code,
		StatusCode: base.StatusCode,
		Message:    fmt.Sprintf(format, args...),
	}
}

// ErrorResponse is the JSON body returned on HTTP control-plane errors.
type ErrorResponse struct {
	Code  string `json:"code"`
	Error string `json:"error"`
}

// PeerMode identifies whether a participant signaled via Telegram native DataJSON or WebRTC SDP.
type PeerMode string

const (
	PeerModeTelegram PeerMode = "telegram"
	PeerModeSDP      PeerMode = "sdp"
)

// --- Telegram Native tgcalls GroupJoinPayload / GroupJoinResponsePayload ---
// Matches official tgcalls/group/GroupJoinPayloadInternal.cpp wire JSON schema.

// TGFingerprint represents a DTLS certificate fingerprint in tgcalls JSON.
type TGFingerprint struct {
	Hash        string `json:"hash"`
	Setup       string `json:"setup"`
	Fingerprint string `json:"fingerprint"`
}

// TGSSRCGroup represents a grouped set of video/RTX/simulcast SSRCs (e.g. FID, SIM).
type TGSSRCGroup struct {
	Semantics string   `json:"semantics"`
	Sources   []uint32 `json:"sources"`
}

// parseFlexibleSSRC converts either unsigned uint32 or Telegram's signed int32 JSON numbers into uint32.
func parseFlexibleSSRC(raw json.RawMessage) (uint32, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return 0, nil
	}
	var i64 int64
	if err := json.Unmarshal(raw, &i64); err != nil {
		return 0, err
	}
	if i64 < 0 {
		return uint32(int32(i64)), nil
	}
	return uint32(i64), nil
}

// UnmarshalJSON accepts both uint32 and Telegram C++ signed int32 SSRC values in sources.
func (g *TGSSRCGroup) UnmarshalJSON(data []byte) error {
	var raw struct {
		Semantics string            `json:"semantics"`
		Sources   []json.RawMessage `json:"sources"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	g.Semantics = raw.Semantics
	if raw.Sources != nil {
		g.Sources = make([]uint32, 0, len(raw.Sources))
		for _, s := range raw.Sources {
			v, err := parseFlexibleSSRC(s)
			if err != nil {
				return fmt.Errorf("invalid ssrc-group source: %w", err)
			}
			g.Sources = append(g.Sources, v)
		}
	}
	return nil
}

// TGJoinAudioSection holds optional nested audio metadata sent by some tgcalls builds.
type TGJoinAudioSection struct {
	SSRC uint32 `json:"ssrc,omitempty"`
}

// UnmarshalJSON handles signed/unsigned SSRC values in optional audio sections.
func (a *TGJoinAudioSection) UnmarshalJSON(data []byte) error {
	var raw struct {
		SSRC json.RawMessage `json:"ssrc"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	v, err := parseFlexibleSSRC(raw.SSRC)
	if err != nil {
		return fmt.Errorf("invalid audio ssrc: %w", err)
	}
	a.SSRC = v
	return nil
}

// TGJoinVideoSection holds optional nested video metadata sent by tgcalls clients.
type TGJoinVideoSection struct {
	SSRCGroups []TGSSRCGroup `json:"ssrc-groups,omitempty"`
	Endpoint   string        `json:"endpoint,omitempty"`
	Paused     bool          `json:"paused,omitempty"`
}

// GroupJoinPayload is the incoming JSON inside Telegram's phone.joinGroupCall / phone.joinGroupCallPresentation params.
type GroupJoinPayload struct {
	Ufrag        string              `json:"ufrag"`
	Pwd          string              `json:"pwd"`
	Fingerprints []TGFingerprint     `json:"fingerprints"`
	SSRC         uint32              `json:"ssrc"`
	SSRCGroups   []TGSSRCGroup       `json:"ssrc-groups,omitempty"`
	Audio        *TGJoinAudioSection `json:"audio,omitempty"`
	Video        *TGJoinVideoSection `json:"video,omitempty"`
}

// UnmarshalJSON supports official flat tgcalls JSON (including signed int32 SSRCs)
// as well as clients that wrap ICE/DTLS fields inside a nested "transport" object.
func (p *GroupJoinPayload) UnmarshalJSON(data []byte) error {
	var raw struct {
		Ufrag        string              `json:"ufrag"`
		Pwd          string              `json:"pwd"`
		Fingerprints []TGFingerprint     `json:"fingerprints"`
		SSRC         json.RawMessage     `json:"ssrc"`
		SSRCGroups   []TGSSRCGroup       `json:"ssrc-groups"`
		Audio        *TGJoinAudioSection `json:"audio"`
		Video        *TGJoinVideoSection `json:"video"`
		Transport    *struct {
			Ufrag        string          `json:"ufrag"`
			Pwd          string          `json:"pwd"`
			Fingerprints []TGFingerprint `json:"fingerprints"`
		} `json:"transport"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	p.Ufrag = raw.Ufrag
	p.Pwd = raw.Pwd
	p.Fingerprints = raw.Fingerprints
	if raw.Transport != nil {
		if p.Ufrag == "" {
			p.Ufrag = raw.Transport.Ufrag
		}
		if p.Pwd == "" {
			p.Pwd = raw.Transport.Pwd
		}
		if len(p.Fingerprints) == 0 {
			p.Fingerprints = raw.Transport.Fingerprints
		}
	}
	ssrc, err := parseFlexibleSSRC(raw.SSRC)
	if err != nil {
		return fmt.Errorf("invalid ssrc: %w", err)
	}
	p.SSRC = ssrc
	p.SSRCGroups = raw.SSRCGroups
	p.Audio = raw.Audio
	p.Video = raw.Video
	return nil
}

// TGICECandidate represents a server ICE-Lite candidate in tgcalls JSON format.
type TGICECandidate struct {
	Port       string `json:"port"`
	Protocol   string `json:"protocol"`
	Network    string `json:"network"`
	Generation string `json:"generation"`
	ID         string `json:"id"`
	Component  string `json:"component"`
	Foundation string `json:"foundation"`
	Priority   string `json:"priority"`
	IP         string `json:"ip"`
	Type       string `json:"type"`
	TCPType    string `json:"tcpType,omitempty"`
}

// TGTransportDescription is the "transport" object inside GroupJoinResponsePayload.
type TGTransportDescription struct {
	Ufrag        string           `json:"ufrag"`
	Pwd          string           `json:"pwd"`
	Fingerprints []TGFingerprint  `json:"fingerprints"`
	Candidates   []TGICECandidate `json:"candidates"`
	RTCPMux      bool             `json:"rtcp-mux"`
}

// TGRTCPFeedback represents an rtcp-fb entry in tgcalls media descriptions.
type TGRTCPFeedback struct {
	Type    string `json:"type"`
	Subtype string `json:"subtype,omitempty"`
}

// TGPayloadType represents a codec payload-type entry in tgcalls media descriptions.
type TGPayloadType struct {
	ID         uint8             `json:"id"`
	Name       string            `json:"name"`
	Clockrate  uint32            `json:"clockrate"`
	Channels   uint16            `json:"channels,omitempty"`
	RTCPFBs    []TGRTCPFeedback  `json:"rtcp-fbs,omitempty"`
	Parameters map[string]string `json:"parameters,omitempty"`
}

// TGRTPHeaderExtension represents an rtp-hdrext entry in tgcalls media descriptions.
type TGRTPHeaderExtension struct {
	ID  int    `json:"id"`
	URI string `json:"uri"`
}

// TGMediaDescription describes negotiated audio or video codecs and header extensions for tgcalls.
type TGMediaDescription struct {
	Endpoint     string                 `json:"endpoint,omitempty"`
	PayloadTypes []TGPayloadType        `json:"payload-types"`
	RTPHdrExts   []TGRTPHeaderExtension `json:"rtp-hdrexts,omitempty"`
}

// GroupJoinResponsePayload is the outgoing JSON returned to tgcalls clients on join/presentation.
type GroupJoinResponsePayload struct {
	Transport TGTransportDescription `json:"transport"`
	Audio     *TGMediaDescription    `json:"audio,omitempty"`
	Video     *TGMediaDescription    `json:"video,omitempty"`
}

// --- Loopback Control Plane DTOs ---

// ParticipantState describes the live SFU state of a single participant in a room.
type ParticipantState struct {
	PeerID                 string        `json:"peer_id"`
	UserID                 string        `json:"user_id,omitempty"`
	Mode                   PeerMode      `json:"mode"`
	Muted                  bool          `json:"muted"`
	HasVideo               bool          `json:"has_video"`
	HasPresentation        bool          `json:"has_presentation"`
	Speaking               bool          `json:"speaking"`
	AudioLevel             uint8         `json:"audio_level,omitempty"`
	AudioSSRC              uint32        `json:"audio_ssrc,omitempty"`
	OutboundAudioSSRC      uint32        `json:"outbound_audio_ssrc,omitempty"`
	VideoSSRCs             []uint32      `json:"video_ssrcs,omitempty"`
	VideoSSRCGroups        []TGSSRCGroup `json:"video_ssrc_groups,omitempty"`
	PresentationSSRCs      []uint32      `json:"presentation_ssrcs,omitempty"`
	PresentationSSRCGroups []TGSSRCGroup `json:"presentation_ssrc_groups,omitempty"`
	AudioPackets           uint64        `json:"audio_packets"`
	VideoPackets           uint64        `json:"video_packets"`
	NeedsRenegotiation     bool          `json:"needs_renegotiation,omitempty"`
	ConnectionState        string        `json:"connection_state"`
	JoinedAtUnix           int64         `json:"joined_at_unix"`
	LastActiveUnix         int64         `json:"last_active_unix"`
}

// RoomState describes a live SFU room and its active participants.
type RoomState struct {
	RoomID           string             `json:"room_id"`
	Title            string             `json:"title,omitempty"`
	CreatedAtUnix    int64              `json:"created_at_unix"`
	MaxVoice         int                `json:"max_voice"`
	MaxVideo         int                `json:"max_video"`
	ParticipantCount int                `json:"participant_count"`
	VideoCount       int                `json:"video_count"`
	Participants     []ParticipantState `json:"participants"`
}

// CreateRoomRequest creates (or idempotently fetches) an SFU room.
type CreateRoomRequest struct {
	RoomID   string `json:"room_id"`
	Title    string `json:"title,omitempty"`
	MaxVoice int    `json:"max_voice,omitempty"`
	MaxVideo int    `json:"max_video,omitempty"`
}

// CreateRoomResponse is returned by POST /internal/rooms.
type CreateRoomResponse struct {
	RoomState
}

// GetRoomResponse is returned by GET /internal/rooms/{roomId}.
type GetRoomResponse struct {
	RoomState
}

// DeleteRoomResponse is returned by DELETE /internal/rooms/{roomId}.
type DeleteRoomResponse struct {
	RoomID  string `json:"room_id"`
	Deleted bool   `json:"deleted"`
}

// JoinTelegramPeerRequest joins a native Telegram (tgcalls / TelegramVoip / tg_owt) peer into a room.
// Callers may supply either the parsed Payload struct or the raw ParamsJSON string from MTProto DataJSON.
type JoinTelegramPeerRequest struct {
	PeerID               string           `json:"peer_id"`
	UserID               string           `json:"user_id,omitempty"`
	Muted                bool             `json:"muted,omitempty"`
	HasVideo             bool             `json:"has_video,omitempty"`
	OfferIncludeVideo    bool             `json:"offer_include_video,omitempty"`
	DisallowVideo        bool             `json:"disallow_video,omitempty"`
	DisallowPresentation bool             `json:"disallow_presentation,omitempty"`
	Payload              GroupJoinPayload `json:"payload,omitempty"`
	ParamsJSON           string           `json:"params_json,omitempty"`
}

// JoinTelegramPeerResponse returns the tgcalls GroupJoinResponsePayload (both structured and marshaled JSON).
type JoinTelegramPeerResponse struct {
	RoomID       string                   `json:"room_id"`
	PeerID       string                   `json:"peer_id"`
	Response     GroupJoinResponsePayload `json:"response"`
	ResponseJSON string                   `json:"response_json"`
	Participant  ParticipantState         `json:"participant"`
	Participants []ParticipantState       `json:"participants"`
}

// JoinSDPPeerRequest joins a browser/WebRTC peer using standard SDP offer/answer signaling.
type JoinSDPPeerRequest struct {
	PeerID               string `json:"peer_id"`
	UserID               string `json:"user_id,omitempty"`
	Muted                bool   `json:"muted,omitempty"`
	HasVideo             bool   `json:"has_video,omitempty"`
	HasPresentation      bool   `json:"has_presentation,omitempty"`
	DisallowVideo        bool   `json:"disallow_video,omitempty"`
	DisallowPresentation bool   `json:"disallow_presentation,omitempty"`
	SDP                  string `json:"sdp"`
	Type                 string `json:"type,omitempty"` // defaults to "offer"
}

// JoinSDPPeerResponse returns the SFU's SDP Answer and room participant state.
type JoinSDPPeerResponse struct {
	RoomID             string             `json:"room_id"`
	PeerID             string             `json:"peer_id"`
	SDP                string             `json:"sdp"`
	Type               string             `json:"type"`
	NeedsRenegotiation bool               `json:"needs_renegotiation,omitempty"`
	Participant        ParticipantState   `json:"participant"`
	Participants       []ParticipantState `json:"participants"`
}

// RenegotiateSDPPeerRequest updates an SDP peer's tracks/transceivers.
// Supports three flows:
//   - Type == "offer" (or default when SDP != ""): client-initiated offer -> returns answer.
//   - Type == "request_offer" (or SDP == ""): server-initiated offer -> returns offer for client to answer.
//   - Type == "answer": client answer to a prior server-initiated offer.
type RenegotiateSDPPeerRequest struct {
	PeerID               string `json:"peer_id"`
	SDP                  string `json:"sdp,omitempty"`
	Type                 string `json:"type,omitempty"`
	HasVideo             *bool  `json:"has_video,omitempty"`
	HasPresentation      *bool  `json:"has_presentation,omitempty"`
	DisallowVideo        *bool  `json:"disallow_video,omitempty"`
	DisallowPresentation *bool  `json:"disallow_presentation,omitempty"`
}

// RenegotiateSDPPeerResponse returns the resulting SDP (answer or offer) and updated state.
type RenegotiateSDPPeerResponse struct {
	RoomID             string           `json:"room_id"`
	PeerID             string           `json:"peer_id"`
	SDP                string           `json:"sdp,omitempty"`
	Type               string           `json:"type,omitempty"`
	NeedsRenegotiation bool             `json:"needs_renegotiation,omitempty"`
	Participant        ParticipantState `json:"participant"`
}

// LeavePeerRequest removes a participant from a room.
type LeavePeerRequest struct {
	PeerID string `json:"peer_id"`
}

// LeavePeerResponse confirms removal and returns remaining participant count.
type LeavePeerResponse struct {
	RoomID    string `json:"room_id"`
	PeerID    string `json:"peer_id"`
	Left      bool   `json:"left"`
	Remaining int    `json:"remaining"`
}

// SetPeerMuteRequest sets server-side audio mute enforcement for a participant.
type SetPeerMuteRequest struct {
	PeerID string `json:"peer_id"`
	Muted  bool   `json:"muted"`
}

// SetPeerMuteResponse returns the updated participant state after mute change.
type SetPeerMuteResponse struct {
	RoomID      string           `json:"room_id"`
	PeerID      string           `json:"peer_id"`
	Muted       bool             `json:"muted"`
	Participant ParticipantState `json:"participant"`
}

// UpdatePeerMediaRequest updates active video/presentation publishing state for an existing peer (enforcing maxVideo quota).
type UpdatePeerMediaRequest struct {
	PeerID               string `json:"peer_id"`
	HasVideo             *bool  `json:"has_video,omitempty"`
	HasPresentation      *bool  `json:"has_presentation,omitempty"`
	DisallowVideo        *bool  `json:"disallow_video,omitempty"`
	DisallowPresentation *bool  `json:"disallow_presentation,omitempty"`
}

// UpdatePeerMediaResponse returns the updated participant state after media toggle.
type UpdatePeerMediaResponse struct {
	RoomID          string           `json:"room_id"`
	PeerID          string           `json:"peer_id"`
	HasVideo        bool             `json:"has_video"`
	HasPresentation bool             `json:"has_presentation,omitempty"`
	Participant     ParticipantState `json:"participant"`
}

// JoinPresentationRequest starts (action="join", default) or stops (action="leave") screen-share presentation.
type JoinPresentationRequest struct {
	PeerID               string            `json:"peer_id"`
	Action               string            `json:"action,omitempty"` // "join" (default) or "leave"
	Mode                 PeerMode          `json:"mode,omitempty"`   // "telegram" or "sdp"; defaults to peer's mode
	DisallowPresentation *bool             `json:"disallow_presentation,omitempty"`
	Payload              *GroupJoinPayload `json:"payload,omitempty"`
	ParamsJSON           string            `json:"params_json,omitempty"`
	SDP                  string            `json:"sdp,omitempty"`
}

// JoinPresentationResponse returns presentation transport signaling data and participant state.
type JoinPresentationResponse struct {
	RoomID       string                    `json:"room_id"`
	PeerID       string                    `json:"peer_id"`
	Active       bool                      `json:"active"`
	Response     *GroupJoinResponsePayload `json:"response,omitempty"`
	ResponseJSON string                    `json:"response_json,omitempty"`
	SDP          string                    `json:"sdp,omitempty"`
	Type         string                    `json:"type,omitempty"`
	Participant  ParticipantState          `json:"participant"`
}

// LeavePresentationRequest stops an active screen-share presentation for a peer.
type LeavePresentationRequest struct {
	PeerID string `json:"peer_id"`
}

// LeavePresentationResponse confirms presentation teardown.
type LeavePresentationResponse struct {
	RoomID      string           `json:"room_id"`
	PeerID      string           `json:"peer_id"`
	Active      bool             `json:"active"`
	Participant ParticipantState `json:"participant"`
}

// HealthResponse is returned by GET /healthz on loopback.
type HealthResponse struct {
	Status   string `json:"status"`
	Version  string `json:"version"`
	Rooms    int    `json:"rooms"`
	Peers    int    `json:"peers"`
	UDPPort  int    `json:"udp_port"`
	TCPPort  int    `json:"tcp_port"`
	MaxVoice int    `json:"max_voice"`
	MaxVideo int    `json:"max_video"`
}

// PeerEvent is emitted asynchronously via EngineConfig.OnPeerEvent for room lifecycle notifications.
type PeerEvent struct {
	Type            string `json:"type"` // "joined", "left", "muted", "speaking", "disconnected", "presentation_joined", "presentation_left", "renegotiation_needed"
	RoomID          string `json:"room_id"`
	PeerID          string `json:"peer_id"`
	UserID          string `json:"user_id,omitempty"`
	Muted           bool   `json:"muted,omitempty"`
	Speaking        bool   `json:"speaking,omitempty"`
	HasVideo        bool   `json:"has_video,omitempty"`
	HasPresentation bool   `json:"has_presentation,omitempty"`
	Reason          string `json:"reason,omitempty"`
	TimestampUnix   int64  `json:"timestamp_unix"`
}
