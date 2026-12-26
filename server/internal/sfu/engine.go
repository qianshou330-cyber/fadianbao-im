package sfu

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/interceptor"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/pion/sdp/v3"
	"github.com/pion/webrtc/v4"
)

// EngineConfig configures the multi-room Pion WebRTC v4 SFU Engine.
type EngineConfig struct {
	// MediaPort is the single-port UDP + TCP ICE-Lite mux port (default 18810; use 0 for ephemeral test port).
	// Set UseEphemeralPort=true (or leave MediaPort==0 with UseEphemeralPort=true) in tests to bind :0.
	MediaPort int
	// UseEphemeralPort forces binding to port 0 even when MediaPort is 0 (distinguishing test :0 from default 18810).
	UseEphemeralPort bool

	// PublicIP is advertised via NAT 1:1 host candidate mapping when non-empty (e.g. cloud elastic IP or "127.0.0.1").
	PublicIP string

	// MaxVoicePerRoom is the default maximum total/voice participants per room (default 30).
	MaxVoicePerRoom int

	// MaxVideoPerRoom is the default maximum concurrent video + presentation publishers per room (default 9).
	MaxVideoPerRoom int

	// DisconnectGrace is how long a disconnected/failed peer stays before automatic GC (default 15s).
	DisconnectGrace time.Duration

	// PLICadence is how often periodic RTCP PLI keyframe requests are sent to video publishers (default 3s).
	PLICadence time.Duration

	// Optional ICE timeouts (zero uses Pion defaults: 5s disconnected, 25s failed, 2s keepalive).
	ICEDisconnectedTimeout time.Duration
	ICEFailedTimeout       time.Duration
	ICEKeepaliveInterval   time.Duration

	// OnPeerEvent receives async lifecycle notifications (join/leave/mute/speaking/disconnect/presentation/renegotiate).
	OnPeerEvent func(PeerEvent)

	// Logger overrides standard logging when non-nil.
	Logger *log.Logger
}

// Engine is a race-free, single-port ICE-Lite multi-room Pion WebRTC v4 SFU.
type Engine struct {
	cfg EngineConfig

	api         *webrtc.API
	udpConn     *net.UDPConn
	tcpListener *net.TCPListener
	udpMux      ice.UDPMux
	tcpMux      ice.TCPMux
	udpPort     int
	tcpPort     int

	mu     sync.RWMutex
	rooms  map[string]*room
	closed bool

	stopCh  chan struct{}
	wg      sync.WaitGroup
	eventCh chan PeerEvent
	eventWG sync.WaitGroup
}

type room struct {
	id        string
	title     string
	createdAt time.Time
	maxVoice  int
	maxVideo  int

	mu     sync.RWMutex
	peers  map[string]*peer
	closed bool
}

type peer struct {
	id       string
	userID   string
	roomID   string
	mode     PeerMode
	joinedAt time.Time

	// Hot-path atomics avoid lock contention in RTP forwarding loops.
	muted                 atomic.Bool
	disallowVideo         atomic.Bool
	disallowPresentation  atomic.Bool
	hasVideoActive        atomic.Bool
	hasPresentationActive atomic.Bool
	videoStopped          atomic.Bool
	presentationStopped   atomic.Bool
	speaking              atomic.Bool
	audioLevel            atomic.Uint32
	audioPackets          atomic.Uint64
	videoPackets          atomic.Uint64
	lastActiveUnix        atomic.Int64

	mu                     sync.Mutex
	pc                     *webrtc.PeerConnection
	presentationPC         *webrtc.PeerConnection
	videoGen               uint64
	presentationGen        uint64
	pendingVideoReserves   int
	pendingPresReserves    int
	pendingVideoPrevSSRCs  []uint32
	pendingVideoPrevGroups []TGSSRCGroup
	pendingPresPrevSSRCs   []uint32
	pendingPresPrevGroups  []TGSSRCGroup
	hasVideo               bool
	hasPresentation        bool
	audioSSRC              uint32
	outboundAudioSSRC      uint32
	videoSSRCs             []uint32
	videoSSRCGroups        []TGSSRCGroup
	presentationSSRCs      []uint32
	presentationSSRCGroups []TGSSRCGroup
	connectionState        string
	disconnectedSince      time.Time
	needsRenegotiation     bool
	closed                 bool

	standbyAudio []*subSlot
	standbyVideo []*subSlot
	published    map[string]*publishedTrack
	subs         map[string]*subSlot // pubTrack.key -> subSlot
}

// setHasVideoLocked updates hasVideo and its lock-free atomic mirror (caller MUST hold p.mu).
func (p *peer) setHasVideoLocked(v bool) {
	p.hasVideo = v
	p.hasVideoActive.Store(v)
}

// setHasPresentationLocked updates hasPresentation and its lock-free atomic mirror (caller MUST hold p.mu).
func (p *peer) setHasPresentationLocked(v bool) {
	p.hasPresentation = v
	p.hasPresentationActive.Store(v)
}

const videoOrientationExtURI = "urn:3gpp:video-orientation"

type publishedTrack struct {
	key                   string
	publisherID           string
	publisherUserID       string
	kind                  webrtc.RTPCodecType
	isPresentation        bool
	codec                 webrtc.RTPCodecCapability
	ssrc                  uint32
	outboundSSRC          uint32
	audioLevelExtID       uint8
	videoOrientationExtID uint8
	remote                *webrtc.TrackRemote
	pc                    *webrtc.PeerConnection
	detachedForDisallow   atomic.Bool

	mu          sync.RWMutex
	closed      bool
	subscribers map[string]*subSlot // subscriber peerID -> subSlot
}

func (p *publishedTrack) publisherUID() string {
	if p == nil {
		return ""
	}
	if strings.TrimSpace(p.publisherUserID) != "" {
		return p.publisherUserID
	}
	return p.publisherID
}

func extractNegotiatedExtIDs(exts []webrtc.RTPHeaderExtensionParameter) (audioLevelExtID, videoOrientExtID uint8) {
	for _, ext := range exts {
		if ext.ID <= 0 || ext.ID > 255 {
			continue
		}
		switch ext.URI {
		case sdp.AudioLevelURI:
			if audioLevelExtID == 0 {
				audioLevelExtID = uint8(ext.ID)
			}
		case videoOrientationExtURI:
			if videoOrientExtID == 0 {
				videoOrientExtID = uint8(ext.ID)
			}
		}
	}
	return audioLevelExtID, videoOrientExtID
}

func setRemappedExtension(hdr *rtp.Header, dstID uint8, raw []byte) {
	if hdr == nil || dstID == 0 || len(raw) == 0 || len(raw) > 255 {
		return
	}
	cp := append([]byte(nil), raw...)
	if dstID > 14 {
		hdr.Extension = true
		hdr.ExtensionProfile = rtp.ExtensionProfileTwoByte
	}
	if err := hdr.SetExtension(dstID, cp); err != nil {
		hdr.Extension = false
		hdr.ExtensionProfile = 0
		hdr.Extensions = nil
	}
}

func sanitizeAndRemapHeaderExtensions(src *rtp.Header, dst *rtp.Header, kind webrtc.RTPCodecType, srcAudioExtID, srcVideoExtID, dstAudioExtID, dstVideoExtID uint8) {
	dst.Extension = false
	dst.ExtensionProfile = 0
	dst.Extensions = nil
	if src == nil {
		return
	}
	switch kind {
	case webrtc.RTPCodecTypeAudio:
		if srcAudioExtID > 0 && dstAudioExtID > 0 {
			if raw := src.GetExtension(srcAudioExtID); len(raw) > 0 {
				setRemappedExtension(dst, dstAudioExtID, raw)
			}
		}
	case webrtc.RTPCodecTypeVideo:
		if srcVideoExtID > 0 && dstVideoExtID > 0 {
			if raw := src.GetExtension(srcVideoExtID); len(raw) > 0 {
				setRemappedExtension(dst, dstVideoExtID, raw)
			}
		}
	}
}

// tgTrackBinding stores a bound Pion TrackLocalContext for a Telegram peer's outbound slot.
type tgTrackBinding struct {
	id                    string
	ssrc                  uint32
	defaultPT             uint8
	ptByMime              map[string]uint8
	audioLevelExtID       uint8
	videoOrientationExtID uint8
	writeStream           webrtc.TrackLocalWriter
}

// tgDynamicSSRCTrack implements webrtc.TrackLocal for Telegram tgcalls outbound slots so each
// publisher is forwarded on an exclusive pre-allocated slot with its deterministic outbound SSRC
// and pinned tgcalls payload type (Opus 111 / VP8 100 / VP9 102 / H264 104).
type tgDynamicSSRCTrack struct {
	mu       sync.RWMutex
	id       string
	streamID string
	kind     webrtc.RTPCodecType
	codec    webrtc.RTPCodecCapability
	bindings []tgTrackBinding
}

func newTGDynamicSSRCTrack(codec webrtc.RTPCodecCapability, id, streamID string) *tgDynamicSSRCTrack {
	kind := webrtc.RTPCodecTypeAudio
	if strings.HasPrefix(strings.ToLower(codec.MimeType), "video/") {
		kind = webrtc.RTPCodecTypeVideo
	}
	return &tgDynamicSSRCTrack{
		id:       id,
		streamID: streamID,
		kind:     kind,
		codec:    codec,
	}
}

func (t *tgDynamicSSRCTrack) ID() string                       { return t.id }
func (t *tgDynamicSSRCTrack) RID() string                      { return "" }
func (t *tgDynamicSSRCTrack) StreamID() string                 { return t.streamID }
func (t *tgDynamicSSRCTrack) Kind() webrtc.RTPCodecType        { return t.kind }
func (t *tgDynamicSSRCTrack) Codec() webrtc.RTPCodecCapability { return t.codec }

func (t *tgDynamicSSRCTrack) Bind(ctx webrtc.TrackLocalContext) (webrtc.RTPCodecParameters, error) {
	codecs := ctx.CodecParameters()
	var matched webrtc.RTPCodecParameters
	found := false
	for _, cp := range codecs {
		if strings.EqualFold(cp.MimeType, t.codec.MimeType) {
			if t.codec.SDPFmtpLine == "" || strings.EqualFold(cp.SDPFmtpLine, t.codec.SDPFmtpLine) {
				matched = cp
				found = true
				break
			}
			if !found {
				matched = cp
				found = true
			}
		}
	}
	if !found {
		for _, cp := range codecs {
			if strings.EqualFold(cp.MimeType, webrtc.MimeTypeRTX) {
				continue
			}
			matched = cp
			found = true
			break
		}
	}
	if !found {
		return webrtc.RTPCodecParameters{}, webrtc.ErrUnsupportedCodec
	}

	ptByMime := make(map[string]uint8, len(codecs))
	for _, cp := range codecs {
		if strings.EqualFold(cp.MimeType, webrtc.MimeTypeRTX) {
			continue
		}
		mk := strings.ToLower(cp.MimeType)
		// Preserve the first registered preferred profile for each MIME (e.g. H264 42e01f PT 104 before 42001f PT 106).
		if _, exists := ptByMime[mk]; !exists {
			ptByMime[mk] = uint8(cp.PayloadType)
		}
	}

	dstAudioExtID, dstVideoExtID := extractNegotiatedExtIDs(ctx.HeaderExtensions())

	t.mu.Lock()
	t.bindings = append(t.bindings, tgTrackBinding{
		id:                    ctx.ID(),
		ssrc:                  uint32(ctx.SSRC()),
		defaultPT:             uint8(matched.PayloadType),
		ptByMime:              ptByMime,
		audioLevelExtID:       dstAudioExtID,
		videoOrientationExtID: dstVideoExtID,
		writeStream:           ctx.WriteStream(),
	})
	t.mu.Unlock()
	return matched, nil
}

func (t *tgDynamicSSRCTrack) Unbind(ctx webrtc.TrackLocalContext) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	for i := range t.bindings {
		if t.bindings[i].id == ctx.ID() {
			t.bindings = append(t.bindings[:i], t.bindings[i+1:]...)
			return nil
		}
	}
	return nil
}

func (t *tgDynamicSSRCTrack) WriteRTPWithMeta(pkt *rtp.Packet, mimeType string, overrideSSRC uint32, srcAudioLevelExtID, srcVideoOrientExtID uint8) error {
	if pkt == nil {
		return nil
	}
	t.mu.RLock()
	if len(t.bindings) == 0 {
		t.mu.RUnlock()
		return nil
	}
	bindings := append([]tgTrackBinding(nil), t.bindings...)
	t.mu.RUnlock()

	mimeKey := strings.ToLower(mimeType)
	var firstErr error
	for _, b := range bindings {
		hdr := pkt.Header.Clone()
		sanitizeAndRemapHeaderExtensions(&pkt.Header, &hdr, t.kind, srcAudioLevelExtID, srcVideoOrientExtID, b.audioLevelExtID, b.videoOrientationExtID)
		if pt, ok := b.ptByMime[mimeKey]; ok && pt != 0 {
			hdr.PayloadType = pt
		} else {
			hdr.PayloadType = b.defaultPT
		}
		if overrideSSRC != 0 {
			hdr.SSRC = overrideSSRC
		} else {
			hdr.SSRC = b.ssrc
		}
		if pkt.PaddingSize != 0 && hdr.PaddingSize == 0 {
			hdr.PaddingSize = pkt.PaddingSize
		}
		if _, err := b.writeStream.WriteRTP(&hdr, pkt.Payload); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// sdpRTPTrack wraps Pion's TrackLocalStaticRTP to capture negotiated RTP header extension IDs
// per PeerConnection on Bind, stripping raw sender extensions and remapping only audio-level
// (for audio) or video-orientation (for video) to the receiver's negotiated extension IDs.
type sdpRTPTrack struct {
	*webrtc.TrackLocalStaticRTP
	mu                    sync.RWMutex
	audioLevelExtID       uint8
	videoOrientationExtID uint8
}

func newSDPRTPTrack(codec webrtc.RTPCodecCapability, id, streamID string) (*sdpRTPTrack, error) {
	base, err := webrtc.NewTrackLocalStaticRTP(codec, id, streamID)
	if err != nil {
		return nil, err
	}
	return &sdpRTPTrack{TrackLocalStaticRTP: base}, nil
}

func (t *sdpRTPTrack) Bind(ctx webrtc.TrackLocalContext) (webrtc.RTPCodecParameters, error) {
	cp, err := t.TrackLocalStaticRTP.Bind(ctx)
	if err != nil {
		return cp, err
	}
	dstAudioExtID, dstVideoExtID := extractNegotiatedExtIDs(ctx.HeaderExtensions())
	t.mu.Lock()
	t.audioLevelExtID = dstAudioExtID
	t.videoOrientationExtID = dstVideoExtID
	t.mu.Unlock()
	return cp, nil
}

func (t *sdpRTPTrack) WriteRTPWithExt(pkt *rtp.Packet, srcAudioLevelExtID, srcVideoOrientExtID uint8) error {
	if pkt == nil {
		return nil
	}
	t.mu.RLock()
	dstAudioExtID := t.audioLevelExtID
	dstVideoExtID := t.videoOrientationExtID
	t.mu.RUnlock()

	out := pkt.Clone()
	sanitizeAndRemapHeaderExtensions(&pkt.Header, &out.Header, t.Kind(), srcAudioLevelExtID, srcVideoOrientExtID, dstAudioExtID, dstVideoExtID)
	return t.TrackLocalStaticRTP.WriteRTP(out)
}

type subSlot struct {
	mu           sync.Mutex
	subscriberID string
	staticTrack  *sdpRTPTrack        // WebRTC SDP peer outbound track (browser/standard SDP)
	tgTrack      *tgDynamicSSRCTrack // Telegram tgcalls outbound slot (deterministic SSRC + pinned PT)
	sender       *webrtc.RTPSender
	kind         webrtc.RTPCodecType
	isStandby    bool
	boundPubKey  string
	boundPub     *publishedTrack
	outboundSSRC uint32
	codecMime    string
}

func (s *subSlot) writeRTP(pub *publishedTrack, pkt *rtp.Packet) {
	if s == nil || pub == nil || pkt == nil {
		return
	}
	s.mu.Lock()
	if s.boundPub != pub || s.boundPubKey == "" || s.boundPubKey != pub.key {
		s.mu.Unlock()
		return
	}
	tgTr := s.tgTrack
	stTr := s.staticTrack
	ssrc := s.outboundSSRC
	mime := s.codecMime
	s.mu.Unlock()

	if tgTr != nil {
		if ssrc == 0 {
			ssrc = pub.outboundSSRC
		}
		if mime == "" {
			mime = pub.codec.MimeType
		}
		_ = tgTr.WriteRTPWithMeta(pkt, mime, ssrc, pub.audioLevelExtID, pub.videoOrientationExtID)
		return
	}
	if stTr != nil {
		_ = stTr.WriteRTPWithExt(pkt, pub.audioLevelExtID, pub.videoOrientationExtID)
	}
}

// NewEngine initializes the Pion WebRTC v4 MediaEngine, single-port UDP/TCP ICE-Lite muxes,
// and background maintenance workers.
func NewEngine(cfg EngineConfig) (*Engine, error) {
	if cfg.MaxVoicePerRoom <= 0 {
		cfg.MaxVoicePerRoom = DefaultMaxVoicePerRoom
	}
	if cfg.MaxVideoPerRoom <= 0 {
		cfg.MaxVideoPerRoom = DefaultMaxVideoPerRoom
	}
	if cfg.DisconnectGrace <= 0 {
		cfg.DisconnectGrace = DefaultDisconnectGrace
	}
	if cfg.PLICadence <= 0 {
		cfg.PLICadence = DefaultPLICadence
	}
	if cfg.MediaPort == 0 && !cfg.UseEphemeralPort {
		cfg.MediaPort = DefaultMediaPort
	}
	if cfg.MediaPort < 0 || cfg.MediaPort > 65535 {
		return nil, wrapSFUError(ErrInvalidPayload, "invalid media port %d", cfg.MediaPort)
	}
	if cfg.Logger == nil {
		cfg.Logger = log.Default()
	}

	udpConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero, Port: cfg.MediaPort})
	if err != nil {
		return nil, fmt.Errorf("sfu listen udp :%d: %w", cfg.MediaPort, err)
	}
	udpPort := udpConn.LocalAddr().(*net.UDPAddr).Port

	var tcpListener *net.TCPListener
	if cfg.MediaPort > 0 {
		tcpListener, err = net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4zero, Port: cfg.MediaPort})
		if err != nil {
			_ = udpConn.Close()
			return nil, fmt.Errorf("sfu listen tcp :%d: %w", cfg.MediaPort, err)
		}
	} else {
		// Try matching the ephemeral UDP port on TCP first for single-port parity; fall back to :0 if busy.
		tcpListener, err = net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4zero, Port: udpPort})
		if err != nil {
			tcpListener, err = net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4zero, Port: 0})
			if err != nil {
				_ = udpConn.Close()
				return nil, fmt.Errorf("sfu listen ephemeral tcp: %w", err)
			}
		}
	}
	tcpPort := tcpListener.Addr().(*net.TCPAddr).Port

	udpMux := ice.NewUDPMuxDefault(ice.UDPMuxParams{
		UDPConn: udpConn,
	})
	tcpMux := ice.NewTCPMuxDefault(ice.TCPMuxParams{
		Listener:        tcpListener,
		WriteBufferSize: 4 * 1024 * 1024,
	})

	me, err := newSFUMediaEngine()
	if err != nil {
		_ = udpMux.Close()
		_ = tcpMux.Close()
		_ = udpConn.Close()
		_ = tcpListener.Close()
		return nil, fmt.Errorf("sfu init media engine: %w", err)
	}

	ir := &interceptor.Registry{}
	if err := webrtc.RegisterDefaultInterceptors(me, ir); err != nil {
		_ = udpMux.Close()
		_ = tcpMux.Close()
		_ = udpConn.Close()
		_ = tcpListener.Close()
		return nil, fmt.Errorf("sfu register interceptors: %w", err)
	}

	se := webrtc.SettingEngine{}
	se.SetLite(true)
	se.SetNetworkTypes([]webrtc.NetworkType{
		webrtc.NetworkTypeUDP4,
		webrtc.NetworkTypeTCP4,
	})
	se.SetICEUDPMux(udpMux)
	se.SetICETCPMux(tcpMux)

	if cfg.ICEDisconnectedTimeout > 0 || cfg.ICEFailedTimeout > 0 || cfg.ICEKeepaliveInterval > 0 {
		disc := cfg.ICEDisconnectedTimeout
		if disc <= 0 {
			disc = 5 * time.Second
		}
		fail := cfg.ICEFailedTimeout
		if fail <= 0 {
			fail = 25 * time.Second
		}
		ka := cfg.ICEKeepaliveInterval
		if ka <= 0 {
			ka = 2 * time.Second
		}
		se.SetICETimeouts(disc, fail, ka)
	}

	publicIP := strings.TrimSpace(cfg.PublicIP)
	if publicIP != "" {
		se.SetNAT1To1IPs([]string{publicIP}, webrtc.ICECandidateTypeHost)
		if parsedIP := net.ParseIP(publicIP); parsedIP != nil && parsedIP.IsLoopback() {
			se.SetIncludeLoopbackCandidate(true)
		}
	} else {
		se.SetIncludeLoopbackCandidate(true)
	}

	api := webrtc.NewAPI(
		webrtc.WithMediaEngine(me),
		webrtc.WithInterceptorRegistry(ir),
		webrtc.WithSettingEngine(se),
	)

	e := &Engine{
		cfg:         cfg,
		api:         api,
		udpConn:     udpConn,
		tcpListener: tcpListener,
		udpMux:      udpMux,
		tcpMux:      tcpMux,
		udpPort:     udpPort,
		tcpPort:     tcpPort,
		rooms:       make(map[string]*room),
		stopCh:      make(chan struct{}),
	}

	if cfg.OnPeerEvent != nil {
		e.eventCh = make(chan PeerEvent, 256)
		e.eventWG.Add(1)
		go e.eventLoop()
	}

	e.wg.Add(1)
	go e.maintenanceLoop()

	return e, nil
}

func newSFUMediaEngine() (*webrtc.MediaEngine, error) {
	me := &webrtc.MediaEngine{}

	// Opus 48kHz stereo (PT 111) with FEC and transport-cc.
	if err := me.RegisterCodec(webrtc.RTPCodecParameters{
		RTPCodecCapability: webrtc.RTPCodecCapability{
			MimeType:    webrtc.MimeTypeOpus,
			ClockRate:   48000,
			Channels:    2,
			SDPFmtpLine: "minptime=10;useinbandfec=1",
			RTCPFeedback: []webrtc.RTCPFeedback{
				{Type: "transport-cc"},
			},
		},
		PayloadType: 111,
	}, webrtc.RTPCodecTypeAudio); err != nil {
		return nil, err
	}

	videoFeedback := []webrtc.RTCPFeedback{
		{Type: "goog-remb"},
		{Type: "transport-cc"},
		{Type: "ccm", Parameter: "fir"},
		{Type: "nack"},
		{Type: "nack", Parameter: "pli"},
	}

	// Official tgcalls pinned video PT table (P0-SFU-1):
	//   100 VP8/90000   + 101 rtx (apt=100)
	//   102 VP9/90000   + 103 rtx (apt=102)
	//   104 H264 42e01f + 105 rtx (apt=104)
	//   106 H264 42001f + 107 rtx (apt=106) (Safari/mobile fallback)
	if err := me.RegisterCodec(webrtc.RTPCodecParameters{
		RTPCodecCapability: webrtc.RTPCodecCapability{
			MimeType:     webrtc.MimeTypeVP8,
			ClockRate:    90000,
			RTCPFeedback: videoFeedback,
		},
		PayloadType: 100,
	}, webrtc.RTPCodecTypeVideo); err != nil {
		return nil, err
	}
	if err := me.RegisterCodec(webrtc.RTPCodecParameters{
		RTPCodecCapability: webrtc.RTPCodecCapability{
			MimeType:    webrtc.MimeTypeRTX,
			ClockRate:   90000,
			SDPFmtpLine: "apt=100",
		},
		PayloadType: 101,
	}, webrtc.RTPCodecTypeVideo); err != nil {
		return nil, err
	}

	if err := me.RegisterCodec(webrtc.RTPCodecParameters{
		RTPCodecCapability: webrtc.RTPCodecCapability{
			MimeType:     webrtc.MimeTypeVP9,
			ClockRate:    90000,
			SDPFmtpLine:  "profile-id=0",
			RTCPFeedback: videoFeedback,
		},
		PayloadType: 102,
	}, webrtc.RTPCodecTypeVideo); err != nil {
		return nil, err
	}
	if err := me.RegisterCodec(webrtc.RTPCodecParameters{
		RTPCodecCapability: webrtc.RTPCodecCapability{
			MimeType:    webrtc.MimeTypeRTX,
			ClockRate:   90000,
			SDPFmtpLine: "apt=102",
		},
		PayloadType: 103,
	}, webrtc.RTPCodecTypeVideo); err != nil {
		return nil, err
	}

	if err := me.RegisterCodec(webrtc.RTPCodecParameters{
		RTPCodecCapability: webrtc.RTPCodecCapability{
			MimeType:     webrtc.MimeTypeH264,
			ClockRate:    90000,
			SDPFmtpLine:  "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f",
			RTCPFeedback: videoFeedback,
		},
		PayloadType: 104,
	}, webrtc.RTPCodecTypeVideo); err != nil {
		return nil, err
	}
	if err := me.RegisterCodec(webrtc.RTPCodecParameters{
		RTPCodecCapability: webrtc.RTPCodecCapability{
			MimeType:    webrtc.MimeTypeRTX,
			ClockRate:   90000,
			SDPFmtpLine: "apt=104",
		},
		PayloadType: 105,
	}, webrtc.RTPCodecTypeVideo); err != nil {
		return nil, err
	}

	if err := me.RegisterCodec(webrtc.RTPCodecParameters{
		RTPCodecCapability: webrtc.RTPCodecCapability{
			MimeType:     webrtc.MimeTypeH264,
			ClockRate:    90000,
			SDPFmtpLine:  "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42001f",
			RTCPFeedback: videoFeedback,
		},
		PayloadType: 106,
	}, webrtc.RTPCodecTypeVideo); err != nil {
		return nil, err
	}
	if err := me.RegisterCodec(webrtc.RTPCodecParameters{
		RTPCodecCapability: webrtc.RTPCodecCapability{
			MimeType:    webrtc.MimeTypeRTX,
			ClockRate:   90000,
			SDPFmtpLine: "apt=106",
		},
		PayloadType: 107,
	}, webrtc.RTPCodecTypeVideo); err != nil {
		return nil, err
	}

	// Standard RTP header extensions (audio-level, transport-cc, abs-send-time, video-orientation).
	for _, ext := range []struct {
		uri  string
		kind webrtc.RTPCodecType
	}{
		{sdp.AudioLevelURI, webrtc.RTPCodecTypeAudio},
		{sdp.TransportCCURI, webrtc.RTPCodecTypeAudio},
		{sdp.ABSSendTimeURI, webrtc.RTPCodecTypeVideo},
		{sdp.TransportCCURI, webrtc.RTPCodecTypeVideo},
		{"urn:3gpp:video-orientation", webrtc.RTPCodecTypeVideo},
	} {
		if err := me.RegisterHeaderExtension(webrtc.RTPHeaderExtensionCapability{URI: ext.uri}, ext.kind); err != nil {
			return nil, err
		}
	}

	return me, nil
}

// UDPPort returns the bound single-port ICE-Lite UDP mux port.
func (e *Engine) UDPPort() int { return e.udpPort }

// TCPPort returns the bound single-port ICE-Lite TCP mux port.
func (e *Engine) TCPPort() int { return e.tcpPort }

// Health returns a point-in-time health and utilization snapshot.
func (e *Engine) Health() HealthResponse {
	e.mu.RLock()
	roomsSnap := make([]*room, 0, len(e.rooms))
	for _, r := range e.rooms {
		roomsSnap = append(roomsSnap, r)
	}
	e.mu.RUnlock()

	totalPeers := 0
	for _, r := range roomsSnap {
		r.mu.RLock()
		totalPeers += len(r.peers)
		r.mu.RUnlock()
	}

	return HealthResponse{
		Status:   "ok",
		Version:  Version,
		Rooms:    len(roomsSnap),
		Peers:    totalPeers,
		UDPPort:  e.udpPort,
		TCPPort:  e.tcpPort,
		MaxVoice: e.cfg.MaxVoicePerRoom,
		MaxVideo: e.cfg.MaxVideoPerRoom,
	}
}

// Close shuts down all rooms, PeerConnections, background workers, and UDP/TCP mux sockets cleanly.
func (e *Engine) Close() error {
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return nil
	}
	e.closed = true
	roomsToClose := make([]*room, 0, len(e.rooms))
	for id, r := range e.rooms {
		roomsToClose = append(roomsToClose, r)
		delete(e.rooms, id)
	}
	close(e.stopCh)
	e.mu.Unlock()

	for _, r := range roomsToClose {
		e.closeRoom(r)
	}

	// Wait for all track readers, RTCP sender drains, and maintenance loop to exit.
	e.wg.Wait()

	var errs []error
	if e.udpMux != nil {
		if err := e.udpMux.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			errs = append(errs, err)
		}
	}
	if e.udpConn != nil {
		if err := e.udpConn.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			errs = append(errs, err)
		}
	}
	if e.tcpMux != nil {
		if err := e.tcpMux.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			errs = append(errs, err)
		}
	}
	if e.tcpListener != nil {
		if err := e.tcpListener.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			errs = append(errs, err)
		}
	}

	if e.eventCh != nil {
		close(e.eventCh)
		e.eventWG.Wait()
	}

	return errors.Join(errs...)
}

func (e *Engine) emitEvent(ev PeerEvent) {
	if e.eventCh == nil {
		return
	}
	if ev.TimestampUnix == 0 {
		ev.TimestampUnix = time.Now().Unix()
	}
	e.mu.RLock()
	closed := e.closed
	if !closed {
		select {
		case e.eventCh <- ev:
		default:
			// Drop if listener is saturated rather than blocking media paths.
		}
	}
	e.mu.RUnlock()
}

func (e *Engine) eventLoop() {
	defer e.eventWG.Done()
	for ev := range e.eventCh {
		if e.cfg.OnPeerEvent != nil {
			e.cfg.OnPeerEvent(ev)
		}
	}
}

// spawnTracked launches a goroutine tracked by e.wg, rejecting new spawns once Close() has started.
func (e *Engine) spawnTracked(fn func()) bool {
	e.mu.RLock()
	if e.closed {
		e.mu.RUnlock()
		return false
	}
	e.wg.Add(1)
	e.mu.RUnlock()
	go func() {
		defer e.wg.Done()
		fn()
	}()
	return true
}

func (e *Engine) maintenanceLoop() {
	defer e.wg.Done()
	tickInterval := 1 * time.Second
	if e.cfg.DisconnectGrace < tickInterval {
		tickInterval = e.cfg.DisconnectGrace / 3
		if tickInterval < 20*time.Millisecond {
			tickInterval = 20 * time.Millisecond
		}
	}
	ticker := time.NewTicker(tickInterval)
	defer ticker.Stop()

	lastPLI := time.Now()
	for {
		select {
		case <-e.stopCh:
			return
		case now := <-ticker.C:
			sendPLI := now.Sub(lastPLI) >= e.cfg.PLICadence
			if sendPLI {
				lastPLI = now
			}
			e.runMaintenancePass(now, sendPLI)
		}
	}
}

func (e *Engine) runMaintenancePass(now time.Time, sendPLI bool) {
	e.mu.RLock()
	roomsSnap := make([]*room, 0, len(e.rooms))
	for _, r := range e.rooms {
		roomsSnap = append(roomsSnap, r)
	}
	e.mu.RUnlock()

	type expiredPeer struct {
		r      *room
		peerID string
		peer   *peer
	}
	var toEvict []expiredPeer
	var pliTargets []*publishedTrack

	nowUnix := now.Unix()
	for _, r := range roomsSnap {
		r.mu.RLock()
		for _, p := range r.peers {
			// Speaking decay when silent for >= 2s.
			if p.speaking.Load() {
				last := p.lastActiveUnix.Load()
				if last > 0 && nowUnix-last >= 2 {
					if p.speaking.Swap(false) {
						e.emitEvent(PeerEvent{
							Type:     "speaking",
							RoomID:   r.id,
							PeerID:   p.id,
							UserID:   p.userID,
							Speaking: false,
						})
					}
				}
			}

			p.mu.Lock()
			if !p.closed && !p.disconnectedSince.IsZero() && now.Sub(p.disconnectedSince) >= e.cfg.DisconnectGrace {
				toEvict = append(toEvict, expiredPeer{r: r, peerID: p.id, peer: p})
			}
			if sendPLI && !p.closed {
				for _, pub := range p.published {
					if pub.kind == webrtc.RTPCodecTypeVideo {
						pub.mu.RLock()
						hasSubs := len(pub.subscribers) > 0
						pub.mu.RUnlock()
						if hasSubs {
							pliTargets = append(pliTargets, pub)
						}
					}
				}
			}
			p.mu.Unlock()
		}
		r.mu.RUnlock()
	}

	for _, pub := range pliTargets {
		sendRTCPPLI(pub)
	}

	for _, ev := range toEvict {
		if removed, _ := e.removePeerFromRoomIfSame(ev.r, ev.peerID, ev.peer, "disconnect_timeout"); removed {
			e.cfg.Logger.Printf("sfu: gc evicted disconnected peer=%s room=%s", ev.peerID, ev.r.id)
		}
	}
}

// CreateRoom creates an SFU room (idempotent if room_id already exists).
func (e *Engine) CreateRoom(req CreateRoomRequest) (*RoomState, error) {
	roomID := strings.TrimSpace(req.RoomID)
	if roomID == "" {
		return nil, wrapSFUError(ErrInvalidPayload, "room_id is required")
	}

	maxVoice := req.MaxVoice
	if maxVoice <= 0 {
		maxVoice = e.cfg.MaxVoicePerRoom
	}
	maxVideo := req.MaxVideo
	if maxVideo <= 0 {
		maxVideo = e.cfg.MaxVideoPerRoom
	}

	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return nil, ErrEngineClosed
	}
	r, exists := e.rooms[roomID]
	if !exists {
		r = &room{
			id:        roomID,
			title:     strings.TrimSpace(req.Title),
			createdAt: time.Now(),
			maxVoice:  maxVoice,
			maxVideo:  maxVideo,
			peers:     make(map[string]*peer),
		}
		e.rooms[roomID] = r
	}
	e.mu.Unlock()

	st := r.snapshot()
	return &st, nil
}

// GetRoom returns the current live state of a room and its participants.
func (e *Engine) GetRoom(roomID string) (*RoomState, error) {
	r, err := e.lookupRoom(roomID)
	if err != nil {
		return nil, err
	}
	st := r.snapshot()
	return &st, nil
}

// DeleteRoom tears down a room and cleanly closes all its PeerConnections.
func (e *Engine) DeleteRoom(roomID string) (*DeleteRoomResponse, error) {
	roomID = strings.TrimSpace(roomID)
	if roomID == "" {
		return nil, wrapSFUError(ErrInvalidPayload, "room_id is required")
	}

	e.mu.Lock()
	r, ok := e.rooms[roomID]
	if !ok {
		e.mu.Unlock()
		return nil, wrapSFUError(ErrRoomNotFound, "room %q not found", roomID)
	}
	delete(e.rooms, roomID)
	e.mu.Unlock()

	e.closeRoom(r)
	return &DeleteRoomResponse{RoomID: roomID, Deleted: true}, nil
}

func (e *Engine) lookupRoom(roomID string) (*room, error) {
	roomID = strings.TrimSpace(roomID)
	if roomID == "" {
		return nil, wrapSFUError(ErrInvalidPayload, "room_id is required")
	}
	e.mu.RLock()
	defer e.mu.RUnlock()
	if e.closed {
		return nil, ErrEngineClosed
	}
	r, ok := e.rooms[roomID]
	if !ok {
		return nil, wrapSFUError(ErrRoomNotFound, "room %q not found", roomID)
	}
	return r, nil
}

func (e *Engine) closeRoom(r *room) {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	r.closed = true
	peersToClose := make([]*peer, 0, len(r.peers))
	for id, p := range r.peers {
		p.mu.Lock()
		p.closed = true
		p.mu.Unlock()
		peersToClose = append(peersToClose, p)
		delete(r.peers, id)
	}
	r.mu.Unlock()

	for _, p := range peersToClose {
		e.closePeerConnections(p)
	}
}

func (r *room) countVideoStreamsLocked(excludePeerID string) int {
	count := 0
	for id, p := range r.peers {
		if id == excludePeerID {
			continue
		}
		p.mu.Lock()
		if p.hasVideo {
			count++
		}
		if p.hasPresentation {
			count++
		}
		p.mu.Unlock()
	}
	return count
}

func (r *room) snapshot() RoomState {
	r.mu.RLock()
	defer r.mu.RUnlock()

	parts := make([]ParticipantState, 0, len(r.peers))
	videoCount := 0
	for _, p := range r.peers {
		ps := p.snapshot()
		if ps.HasVideo {
			videoCount++
		}
		if ps.HasPresentation {
			videoCount++
		}
		parts = append(parts, ps)
	}
	sort.Slice(parts, func(i, j int) bool {
		if parts[i].JoinedAtUnix == parts[j].JoinedAtUnix {
			return parts[i].PeerID < parts[j].PeerID
		}
		return parts[i].JoinedAtUnix < parts[j].JoinedAtUnix
	})

	return RoomState{
		RoomID:           r.id,
		Title:            r.title,
		CreatedAtUnix:    r.createdAt.Unix(),
		MaxVoice:         r.maxVoice,
		MaxVideo:         r.maxVideo,
		ParticipantCount: len(parts),
		VideoCount:       videoCount,
		Participants:     parts,
	}
}

func cloneSSRCGroups(src []TGSSRCGroup) []TGSSRCGroup {
	if len(src) == 0 {
		return nil
	}
	out := make([]TGSSRCGroup, 0, len(src))
	for _, g := range src {
		out = append(out, TGSSRCGroup{
			Semantics: g.Semantics,
			Sources:   append([]uint32(nil), g.Sources...),
		})
	}
	return out
}

func deterministicRoomSSRC(roomID, peerID, tag string, salt uint32) uint32 {
	sum := sha256.Sum256([]byte(fmt.Sprintf("fdb-sfu-ssrc|%s|%s|%s|%d", roomID, peerID, tag, salt)))
	v := binary.BigEndian.Uint32(sum[:4]) & 0x7fffffff
	if v == 0 {
		v = 1001
	}
	return v
}

func (r *room) allocateUniqueSSRCLocked(preferred uint32, excludePeerID, peerID, tag string, extraForbidden ...uint32) uint32 {
	inUse := func(candidate uint32) bool {
		if candidate == 0 {
			return true
		}
		for _, f := range extraForbidden {
			if f != 0 && candidate == f {
				return true
			}
		}
		for id, other := range r.peers {
			if id == excludePeerID {
				continue
			}
			other.mu.Lock()
			conflict := other.outboundAudioSSRC == candidate ||
				other.audioSSRC == candidate ||
				containsSSRC(other.videoSSRCs, candidate) ||
				containsSSRC(other.presentationSSRCs, candidate)
			if !conflict {
				for _, pub := range other.published {
					if pub != nil && pub.outboundSSRC == candidate {
						conflict = true
						break
					}
				}
			}
			other.mu.Unlock()
			if conflict {
				return true
			}
		}
		return false
	}
	if preferred != 0 && !inUse(preferred) {
		return preferred
	}
	for salt := uint32(0); salt < 1024; salt++ {
		cand := deterministicRoomSSRC(r.id, peerID, tag, salt)
		if !inUse(cand) {
			return cand
		}
	}
	return deterministicRoomSSRC(r.id, peerID, tag, 9999)
}

func (p *peer) snapshot() ParticipantState {
	p.mu.Lock()
	defer p.mu.Unlock()

	var videoSSRCs []uint32
	if len(p.videoSSRCs) > 0 {
		videoSSRCs = append([]uint32(nil), p.videoSSRCs...)
	}
	var presSSRCs []uint32
	if len(p.presentationSSRCs) > 0 {
		presSSRCs = append([]uint32(nil), p.presentationSSRCs...)
	}
	connState := p.connectionState
	if connState == "" {
		connState = webrtc.PeerConnectionStateNew.String()
	}

	return ParticipantState{
		PeerID:                 p.id,
		UserID:                 p.userID,
		Mode:                   p.mode,
		Muted:                  p.muted.Load(),
		HasVideo:               p.hasVideo,
		HasPresentation:        p.hasPresentation,
		Speaking:               p.speaking.Load(),
		AudioLevel:             uint8(p.audioLevel.Load()),
		AudioSSRC:              p.audioSSRC,
		OutboundAudioSSRC:      p.outboundAudioSSRC,
		VideoSSRCs:             videoSSRCs,
		VideoSSRCGroups:        cloneSSRCGroups(p.videoSSRCGroups),
		PresentationSSRCs:      presSSRCs,
		PresentationSSRCGroups: cloneSSRCGroups(p.presentationSSRCGroups),
		AudioPackets:           p.audioPackets.Load(),
		VideoPackets:           p.videoPackets.Load(),
		NeedsRenegotiation:     p.needsRenegotiation,
		ConnectionState:        connState,
		JoinedAtUnix:           p.joinedAt.Unix(),
		LastActiveUnix:         p.lastActiveUnix.Load(),
	}
}

// JoinTelegramPeer translates a Telegram tgcalls GroupJoinPayload JSON into a WebRTC Offer,
// negotiates with Pion ICE-Lite, attaches room tracks, and returns GroupJoinResponsePayload.
func (e *Engine) JoinTelegramPeer(ctx context.Context, roomID string, req JoinTelegramPeerRequest) (*JoinTelegramPeerResponse, error) {
	payload := req.Payload
	if strings.TrimSpace(req.ParamsJSON) != "" {
		if err := json.Unmarshal([]byte(req.ParamsJSON), &payload); err != nil {
			return nil, wrapSFUError(ErrInvalidPayload, "invalid params_json: %v", err)
		}
	}

	videoSSRCGroups := extractVideoSSRCGroups(payload)
	videoSSRCs := extractVideoSSRCs(payload)
	audioSSRC := extractAudioSSRC(payload)
	// P0-SFU-4: offerIncludeVideo controls SDP m=video negotiation ONLY (including pre-allocated
	// simulcast ssrc-groups on voice-only iOS joins); maxVideo quota counts ONLY active video (req.HasVideo).
	offerIncludeVideo := req.OfferIncludeVideo || req.HasVideo || len(videoSSRCs) > 0 || len(collectPayloadSSRCGroups(payload)) > 0 || payload.Video != nil

	offerSDP, err := TelegramJoinPayloadToOfferSDP(payload, TelegramSDPOptions{
		IncludeVideo: offerIncludeVideo,
	})
	if err != nil {
		return nil, err
	}

	answerSDP, p, roomSnap, err := e.joinPeerWithOffer(ctx, roomID, joinOfferParams{
		peerID:               req.PeerID,
		userID:               req.UserID,
		mode:                 PeerModeTelegram,
		muted:                req.Muted,
		hasVideo:             req.HasVideo,
		disallowVideo:        req.DisallowVideo,
		disallowPresentation: req.DisallowPresentation,
		offerSDP:             offerSDP,
		audioSSRC:            audioSSRC,
		videoSSRCs:           videoSSRCs,
		videoSSRCGroups:      videoSSRCGroups,
	})
	if err != nil {
		return nil, err
	}

	tgResp, err := AnswerSDPToTelegramJoinResponse(answerSDP, e.cfg.PublicIP, e.udpPort, e.tcpPort, "v_"+p.id)
	if err != nil {
		if r, lErr := e.lookupRoom(roomID); lErr == nil {
			_, _ = e.removePeerFromRoomIfSame(r, p.id, p, "join_failed")
		} else {
			e.closePeerConnections(p)
		}
		return nil, err
	}
	rawJSON, err := json.Marshal(tgResp)
	if err != nil {
		if r, lErr := e.lookupRoom(roomID); lErr == nil {
			_, _ = e.removePeerFromRoomIfSame(r, p.id, p, "join_failed")
		} else {
			e.closePeerConnections(p)
		}
		return nil, fmt.Errorf("marshal telegram join response: %w", err)
	}

	return &JoinTelegramPeerResponse{
		RoomID:       roomID,
		PeerID:       p.id,
		Response:     tgResp,
		ResponseJSON: string(rawJSON),
		Participant:  p.snapshot(),
		Participants: roomSnap.Participants,
	}, nil
}

// JoinSDPPeer joins a WebRTC SDP peer (e.g. Web A browser or Pion client) into the same SFU room.
func (e *Engine) JoinSDPPeer(ctx context.Context, roomID string, req JoinSDPPeerRequest) (*JoinSDPPeerResponse, error) {
	req.SDP = normalizeSDP(req.SDP)
	if req.SDP == "" {
		return nil, wrapSFUError(ErrInvalidPayload, "sdp is required")
	}
	if req.Type != "" && !strings.EqualFold(req.Type, "offer") {
		return nil, wrapSFUError(ErrInvalidPayload, "join-sdp expects offer SDP, got %q", req.Type)
	}

	summary, err := inspectOfferSDP(req.SDP)
	if err != nil {
		return nil, err
	}

	wantsVideo := req.HasVideo

	var videoSSRCs []uint32
	var videoGroups []TGSSRCGroup
	var presSSRCs []uint32
	var presGroups []TGSSRCGroup

	switch {
	case wantsVideo && req.HasPresentation:
		if len(summary.camVideoSSRCs) > 0 {
			videoSSRCs = append([]uint32(nil), summary.camVideoSSRCs...)
		} else if len(summary.videoSSRCs) > 0 {
			videoSSRCs = []uint32{summary.videoSSRCs[0]}
		}
		if len(summary.presVideoSSRCs) > 0 {
			for _, u := range summary.presVideoSSRCs {
				if !containsSSRC(videoSSRCs, u) {
					presSSRCs = appendUniqueSSRC(presSSRCs, u)
				}
			}
		} else {
			for _, u := range summary.videoSSRCs {
				if !containsSSRC(videoSSRCs, u) {
					presSSRCs = appendUniqueSSRC(presSSRCs, u)
				}
			}
		}
	case wantsVideo:
		videoSSRCs = append([]uint32(nil), summary.videoSSRCs...)
	case req.HasPresentation:
		presSSRCs = append([]uint32(nil), summary.videoSSRCs...)
	}
	if len(videoSSRCs) > 0 {
		videoGroups = []TGSSRCGroup{{Semantics: "SIM", Sources: append([]uint32(nil), videoSSRCs...)}}
	}
	if len(presSSRCs) > 0 {
		presGroups = []TGSSRCGroup{{Semantics: "SIM", Sources: append([]uint32(nil), presSSRCs...)}}
	}

	answerSDP, p, roomSnap, err := e.joinPeerWithOffer(ctx, roomID, joinOfferParams{
		peerID:                 req.PeerID,
		userID:                 req.UserID,
		mode:                   PeerModeSDP,
		muted:                  req.Muted,
		hasVideo:               wantsVideo,
		hasPresentation:        req.HasPresentation,
		disallowVideo:          req.DisallowVideo,
		disallowPresentation:   req.DisallowPresentation,
		offerSDP:               req.SDP,
		audioSSRC:              summary.audioSSRC,
		videoSSRCs:             videoSSRCs,
		videoSSRCGroups:        videoGroups,
		presentationSSRCs:      presSSRCs,
		presentationSSRCGroups: presGroups,
	})
	if err != nil {
		return nil, err
	}

	ps := p.snapshot()
	return &JoinSDPPeerResponse{
		RoomID:             roomID,
		PeerID:             p.id,
		SDP:                answerSDP,
		Type:               webrtc.SDPTypeAnswer.String(),
		NeedsRenegotiation: ps.NeedsRenegotiation,
		Participant:        ps,
		Participants:       roomSnap.Participants,
	}, nil
}

type joinOfferParams struct {
	peerID                 string
	userID                 string
	mode                   PeerMode
	muted                  bool
	hasVideo               bool
	hasPresentation        bool
	disallowVideo          bool
	disallowPresentation   bool
	offerSDP               string
	audioSSRC              uint32
	videoSSRCs             []uint32
	videoSSRCGroups        []TGSSRCGroup
	presentationSSRCs      []uint32
	presentationSSRCGroups []TGSSRCGroup
}

func (e *Engine) joinPeerWithOffer(ctx context.Context, roomID string, params joinOfferParams) (string, *peer, RoomState, error) {
	peerID := strings.TrimSpace(params.peerID)
	if peerID == "" {
		return "", nil, RoomState{}, wrapSFUError(ErrInvalidPayload, "peer_id is required")
	}
	r, err := e.lookupRoom(roomID)
	if err != nil {
		return "", nil, RoomState{}, err
	}

	summary, err := inspectOfferSDP(params.offerSDP)
	if err != nil {
		return "", nil, RoomState{}, err
	}

	if params.disallowVideo {
		params.hasVideo = false
		params.videoSSRCs = nil
		params.videoSSRCGroups = nil
	}
	if params.disallowPresentation {
		params.hasPresentation = false
		params.presentationSSRCs = nil
		params.presentationSSRCGroups = nil
	}

	requestedVideoSlots := 0
	if params.hasVideo {
		requestedVideoSlots++
	}
	if params.hasPresentation {
		requestedVideoSlots++
	}

	// Atomically enforce room voice/video quotas and reserve the peer slot under room.mu.
	newPeer := &peer{
		id:                     peerID,
		userID:                 strings.TrimSpace(params.userID),
		roomID:                 r.id,
		mode:                   params.mode,
		joinedAt:               time.Now(),
		hasVideo:               params.hasVideo,
		hasPresentation:        params.hasPresentation,
		audioSSRC:              params.audioSSRC,
		videoSSRCs:             append([]uint32(nil), params.videoSSRCs...),
		videoSSRCGroups:        cloneSSRCGroups(params.videoSSRCGroups),
		presentationSSRCs:      append([]uint32(nil), params.presentationSSRCs...),
		presentationSSRCGroups: cloneSSRCGroups(params.presentationSSRCGroups),
		connectionState:        webrtc.PeerConnectionStateNew.String(),
		published:              make(map[string]*publishedTrack),
		subs:                   make(map[string]*subSlot),
	}
	newPeer.muted.Store(params.muted)
	newPeer.disallowVideo.Store(params.disallowVideo)
	newPeer.disallowPresentation.Store(params.disallowPresentation)
	newPeer.hasVideoActive.Store(params.hasVideo)
	newPeer.hasPresentationActive.Store(params.hasPresentation)

	var oldPeer *peer
	var oldSendersToRemove []senderRemoval
	var existingPubs []*publishedTrack

	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return "", nil, RoomState{}, err
		}
	}

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return "", nil, RoomState{}, wrapSFUError(ErrRoomNotFound, "room %q is closed", roomID)
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			r.mu.Unlock()
			return "", nil, RoomState{}, err
		}
	}
	prev, replacing := r.peers[peerID]
	if !replacing && len(r.peers) >= r.maxVoice {
		r.mu.Unlock()
		return "", nil, RoomState{}, wrapSFUError(
			ErrParticipantsTooMuch,
			"room %q reached max participants (%d)",
			r.id, r.maxVoice,
		)
	}
	if requestedVideoSlots > 0 {
		currentVideo := r.countVideoStreamsLocked(peerID)
		if currentVideo+requestedVideoSlots > r.maxVideo {
			r.mu.Unlock()
			return "", nil, RoomState{}, wrapSFUError(
				ErrVideoLimitExceeded,
				"room %q reached max concurrent video/presentation publishers (%d)",
				r.id, r.maxVideo,
			)
		}
	}
	if replacing {
		oldPeer = prev
		oldSendersToRemove = e.detachPeerLocked(r, oldPeer)
	}
	// Assign deterministic, room-unique outbound SSRCs (guaranteed distinct from audio SSRC).
	newPeer.outboundAudioSSRC = r.allocateUniqueSSRCLocked(params.audioSSRC, peerID, peerID, "aud")
	if newPeer.audioSSRC == 0 {
		newPeer.audioSSRC = newPeer.outboundAudioSSRC
	}
	if params.hasVideo && len(newPeer.videoSSRCs) == 0 {
		forbidden := append([]uint32{newPeer.audioSSRC, newPeer.outboundAudioSSRC}, newPeer.presentationSSRCs...)
		vssrc := r.allocateUniqueSSRCLocked(0, peerID, peerID, "cam", forbidden...)
		newPeer.videoSSRCs = []uint32{vssrc}
		newPeer.videoSSRCGroups = []TGSSRCGroup{{Semantics: "SIM", Sources: []uint32{vssrc}}}
	}
	if params.hasPresentation && len(newPeer.presentationSSRCs) == 0 {
		forbidden := append([]uint32{newPeer.audioSSRC, newPeer.outboundAudioSSRC}, newPeer.videoSSRCs...)
		pssrc := r.allocateUniqueSSRCLocked(0, peerID, peerID, "scr", forbidden...)
		newPeer.presentationSSRCs = []uint32{pssrc}
		newPeer.presentationSSRCGroups = []TGSSRCGroup{{Semantics: "SIM", Sources: []uint32{pssrc}}}
	}

	// Snapshot already-published tracks from other peers before adding newPeer.
	for otherID, other := range r.peers {
		if otherID == peerID {
			continue
		}
		other.mu.Lock()
		for _, pub := range other.published {
			existingPubs = append(existingPubs, pub)
		}
		other.mu.Unlock()
	}
	r.peers[peerID] = newPeer
	r.mu.Unlock()

	if len(oldSendersToRemove) > 0 {
		e.executeSenderRemovals(r.id, oldSendersToRemove)
	}
	if oldPeer != nil {
		e.closePeerConnections(oldPeer)
	}

	// Roll back reservation if Pion setup/negotiation fails — only if r.peers[peerID] is still newPeer.
	negotiated := false
	defer func() {
		if !negotiated {
			_, _ = e.removePeerFromRoomIfSame(r, peerID, newPeer, "join_failed")
		}
	}()

	waitCtx := ctx
	if waitCtx == nil {
		waitCtx = context.Background()
	}
	if err := waitCtx.Err(); err != nil {
		return "", nil, RoomState{}, err
	}

	pc, err := e.api.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		return "", nil, RoomState{}, fmt.Errorf("create peer connection: %w", err)
	}
	newPeer.mu.Lock()
	if newPeer.closed {
		newPeer.mu.Unlock()
		_ = pc.Close()
		return "", nil, RoomState{}, wrapSFUError(ErrPeerNotFound, "peer %q closed during join", peerID)
	}
	newPeer.pc = pc
	newPeer.mu.Unlock()

	// Pre-bind existing published tracks (and standby slots for immediate zero-renegotiation forwarding)
	// within the Offer's negotiated receive capacity BEFORE SetRemoteDescription.
	var overflowPubs []*publishedTrack
	var videoPubsForPLI []*publishedTrack
	attachedAudio := 0
	attachedVideo := 0
	isTGPeer := params.mode == PeerModeTelegram

	for _, pub := range existingPubs {
		switch pub.kind {
		case webrtc.RTPCodecTypeAudio:
			if attachedAudio < summary.audioRecvSlots {
				var slot *subSlot
				var err error
				if isTGPeer {
					slot, err = e.createAndAddTelegramTrack(pc, newPeer.id, pub.codec, "tg-out-audio", fmt.Sprintf("tg-audio-%d", attachedAudio), true)
				} else {
					streamID := formatWebTrackStreamID(pub.publisherUID(), pub.kind, pub.isPresentation)
					trackID := formatWebTrackID(pub.publisherUID(), pub.kind, pub.isPresentation, pub.outboundSSRC)
					slot, err = e.createAndAddTrack(pc, newPeer.id, pub.codec, streamID, trackID, false)
				}
				if err != nil {
					if isPeerClosed(newPeer) {
						return "", nil, RoomState{}, wrapSFUError(ErrPeerNotFound, "peer %q superseded during join", peerID)
					}
					return "", nil, RoomState{}, fmt.Errorf("attach existing audio track: %w", err)
				}
				slot.boundPubKey = pub.key
				slot.boundPub = pub
				slot.outboundSSRC = pub.outboundSSRC
				slot.codecMime = pub.codec.MimeType
				newPeer.mu.Lock()
				if newPeer.closed {
					newPeer.mu.Unlock()
					stopAndRemoveSender(pc, slot.sender)
					return "", nil, RoomState{}, wrapSFUError(ErrPeerNotFound, "peer %q superseded during join", peerID)
				}
				added := pub.addSubscriber(newPeer.id, slot)
				if added {
					newPeer.subs[pub.key] = slot
					if isTGPeer {
						newPeer.standbyAudio = append(newPeer.standbyAudio, slot)
					}
					attachedAudio++
				} else {
					slot.mu.Lock()
					slot.boundPubKey = ""
					slot.boundPub = nil
					slot.outboundSSRC = 0
					slot.codecMime = ""
					slot.mu.Unlock()
					if isTGPeer {
						newPeer.standbyAudio = append(newPeer.standbyAudio, slot)
						attachedAudio++
					}
				}
				newPeer.mu.Unlock()
				if !added && !isTGPeer {
					stopAndRemoveSender(pc, slot.sender)
				}
			} else {
				overflowPubs = append(overflowPubs, pub)
			}
		case webrtc.RTPCodecTypeVideo:
			if attachedVideo < summary.videoRecvSlots {
				var slot *subSlot
				var err error
				if isTGPeer {
					slot, err = e.createAndAddTelegramTrack(pc, newPeer.id, pub.codec, "tg-out-video", fmt.Sprintf("tg-video-%d", attachedVideo), true)
				} else {
					streamID := formatWebTrackStreamID(pub.publisherUID(), pub.kind, pub.isPresentation)
					trackID := formatWebTrackID(pub.publisherUID(), pub.kind, pub.isPresentation, pub.outboundSSRC)
					slot, err = e.createAndAddTrack(pc, newPeer.id, pub.codec, streamID, trackID, false)
				}
				if err != nil {
					if isPeerClosed(newPeer) {
						return "", nil, RoomState{}, wrapSFUError(ErrPeerNotFound, "peer %q superseded during join", peerID)
					}
					return "", nil, RoomState{}, fmt.Errorf("attach existing video track: %w", err)
				}
				slot.boundPubKey = pub.key
				slot.boundPub = pub
				slot.outboundSSRC = pub.outboundSSRC
				slot.codecMime = pub.codec.MimeType
				newPeer.mu.Lock()
				if newPeer.closed {
					newPeer.mu.Unlock()
					stopAndRemoveSender(pc, slot.sender)
					return "", nil, RoomState{}, wrapSFUError(ErrPeerNotFound, "peer %q superseded during join", peerID)
				}
				added := pub.addSubscriber(newPeer.id, slot)
				if added {
					newPeer.subs[pub.key] = slot
					if isTGPeer {
						newPeer.standbyVideo = append(newPeer.standbyVideo, slot)
					}
					videoPubsForPLI = append(videoPubsForPLI, pub)
					attachedVideo++
				} else {
					slot.mu.Lock()
					slot.boundPubKey = ""
					slot.boundPub = nil
					slot.outboundSSRC = 0
					slot.codecMime = ""
					slot.mu.Unlock()
					if isTGPeer {
						newPeer.standbyVideo = append(newPeer.standbyVideo, slot)
						attachedVideo++
					}
				}
				newPeer.mu.Unlock()
				if !added && !isTGPeer {
					stopAndRemoveSender(pc, slot.sender)
				}
			} else {
				overflowPubs = append(overflowPubs, pub)
			}
		}
	}

	// Pre-allocate standby audio/video tracks for all remaining Offer receive m-lines so that
	// concurrent speakers and video/presentation streams flow immediately on independent slots with zero renegotiation.
	for attachedAudio < summary.audioRecvSlots {
		opusCap := webrtc.RTPCodecCapability{
			MimeType:    webrtc.MimeTypeOpus,
			ClockRate:   48000,
			Channels:    2,
			SDPFmtpLine: "minptime=10;useinbandfec=1",
		}
		var slot *subSlot
		var err error
		if isTGPeer {
			slot, err = e.createAndAddTelegramTrack(pc, newPeer.id, opusCap, "room-"+r.id, fmt.Sprintf("standby-audio-%d", attachedAudio), true)
		} else {
			slot, err = e.createAndAddTrack(pc, newPeer.id, opusCap, "room-"+r.id, fmt.Sprintf("standby-audio-%d", attachedAudio), true)
		}
		if err != nil {
			if isPeerClosed(newPeer) {
				return "", nil, RoomState{}, wrapSFUError(ErrPeerNotFound, "peer %q superseded during join", peerID)
			}
			return "", nil, RoomState{}, fmt.Errorf("attach standby audio track: %w", err)
		}
		newPeer.mu.Lock()
		if newPeer.closed {
			newPeer.mu.Unlock()
			stopAndRemoveSender(pc, slot.sender)
			return "", nil, RoomState{}, wrapSFUError(ErrPeerNotFound, "peer %q superseded during join", peerID)
		}
		newPeer.standbyAudio = append(newPeer.standbyAudio, slot)
		newPeer.mu.Unlock()
		attachedAudio++
	}
	for attachedVideo < summary.videoRecvSlots && summary.preferredVideoCodec.MimeType != "" {
		var slot *subSlot
		var err error
		if isTGPeer {
			slot, err = e.createAndAddTelegramTrack(pc, newPeer.id, summary.preferredVideoCodec, "room-"+r.id, fmt.Sprintf("standby-video-%d", attachedVideo), true)
		} else {
			slot, err = e.createAndAddTrack(pc, newPeer.id, summary.preferredVideoCodec, "room-"+r.id, fmt.Sprintf("standby-video-%d", attachedVideo), true)
		}
		if err != nil {
			if isPeerClosed(newPeer) {
				return "", nil, RoomState{}, wrapSFUError(ErrPeerNotFound, "peer %q superseded during join", peerID)
			}
			return "", nil, RoomState{}, fmt.Errorf("attach standby video track: %w", err)
		}
		newPeer.mu.Lock()
		if newPeer.closed {
			newPeer.mu.Unlock()
			stopAndRemoveSender(pc, slot.sender)
			return "", nil, RoomState{}, wrapSFUError(ErrPeerNotFound, "peer %q superseded during join", peerID)
		}
		newPeer.standbyVideo = append(newPeer.standbyVideo, slot)
		newPeer.mu.Unlock()
		attachedVideo++
	}

	e.wirePeerConnectionHandlers(r, newPeer, pc, false)

	if err := waitCtx.Err(); err != nil {
		return "", nil, RoomState{}, err
	}

	if err := pc.SetRemoteDescription(webrtc.SessionDescription{
		Type: webrtc.SDPTypeOffer,
		SDP:  params.offerSDP,
	}); err != nil {
		if isPeerClosed(newPeer) {
			return "", nil, RoomState{}, wrapSFUError(ErrPeerNotFound, "peer %q superseded during join", peerID)
		}
		return "", nil, RoomState{}, wrapSFUError(ErrInvalidPayload, "set remote offer failed: %v", err)
	}

	answer, err := pc.CreateAnswer(nil)
	if err != nil {
		if isPeerClosed(newPeer) {
			return "", nil, RoomState{}, wrapSFUError(ErrPeerNotFound, "peer %q superseded during join", peerID)
		}
		return "", nil, RoomState{}, fmt.Errorf("create answer failed: %w", err)
	}

	gatherComplete := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(answer); err != nil {
		if isPeerClosed(newPeer) {
			return "", nil, RoomState{}, wrapSFUError(ErrPeerNotFound, "peer %q superseded during join", peerID)
		}
		return "", nil, RoomState{}, fmt.Errorf("set local answer failed: %w", err)
	}

	if err := waitCtx.Err(); err != nil {
		return "", nil, RoomState{}, err
	}
	select {
	case <-gatherComplete:
	case <-waitCtx.Done():
		return "", nil, RoomState{}, waitCtx.Err()
	case <-time.After(5 * time.Second):
		// Proceed with gathered candidates so far.
	}

	localDesc := pc.LocalDescription()
	if localDesc == nil || localDesc.SDP == "" {
		if isPeerClosed(newPeer) {
			return "", nil, RoomState{}, wrapSFUError(ErrPeerNotFound, "peer %q superseded during join", peerID)
		}
		return "", nil, RoomState{}, errors.New("sfu local description unexpectedly empty")
	}
	answerSDP := localDesc.SDP

	// Attach overflow tracks (when more publishers exist than initial Offer m-lines).
	for _, pub := range overflowPubs {
		if e.attachPublishedTrackToPeer(r, newPeer, pub) && pub.kind == webrtc.RTPCodecTypeVideo {
			videoPubsForPLI = append(videoPubsForPLI, pub)
		}
	}

	// Verify newPeer is still the active peer in r before committing negotiation & emitting joined.
	r.mu.RLock()
	newPeer.mu.Lock()
	stillActive := !r.closed && !newPeer.closed && r.peers[peerID] == newPeer
	newPeer.mu.Unlock()
	r.mu.RUnlock()
	if !stillActive {
		return "", nil, RoomState{}, wrapSFUError(ErrPeerNotFound, "peer %q superseded or room closed during join", peerID)
	}

	negotiated = true

	// Immediately trigger PLI keyframes for video streams this new joiner subscribed to.
	for _, pub := range videoPubsForPLI {
		sendRTCPPLI(pub)
	}

	e.emitEvent(PeerEvent{
		Type:            "joined",
		RoomID:          r.id,
		PeerID:          newPeer.id,
		UserID:          newPeer.userID,
		Muted:           newPeer.muted.Load(),
		HasVideo:        params.hasVideo,
		HasPresentation: params.hasPresentation,
	})

	return answerSDP, newPeer, r.snapshot(), nil
}

// upgradeBoundSDPStandbySlots replaces any bound opaque standby ("room-...") tracks on a
// PeerModeSDP subscriber with properly labeled `fdb-u-<uid>-{aud,cam,scr}` tracks before
// SDP offer/answer generation so early-joining Web A peers obtain exact deterministic stream IDs.
func (e *Engine) upgradeBoundSDPStandbySlots(p *peer, pc *webrtc.PeerConnection) (int, []*publishedTrack) {
	if p == nil || pc == nil {
		return 0, nil
	}
	type upgradeItem struct {
		oldSlot *subSlot
		pub     *publishedTrack
	}

	p.mu.Lock()
	if p.closed || p.mode != PeerModeSDP || p.pc != pc {
		p.mu.Unlock()
		return 0, nil
	}
	var items []upgradeItem
	collect := func(list []*subSlot) {
		for _, slot := range list {
			slot.mu.Lock()
			if slot.isStandby && slot.boundPub != nil && slot.boundPubKey != "" {
				items = append(items, upgradeItem{oldSlot: slot, pub: slot.boundPub})
			}
			slot.mu.Unlock()
		}
	}
	collect(p.standbyAudio)
	collect(p.standbyVideo)
	p.mu.Unlock()

	if len(items) == 0 {
		return 0, nil
	}

	removeSlotFromSlice := func(list []*subSlot, target *subSlot) []*subSlot {
		for i, s := range list {
			if s == target {
				return append(list[:i], list[i+1:]...)
			}
		}
		return list
	}

	upgraded := 0
	var videoPubs []*publishedTrack
	for _, it := range items {
		streamID := formatWebTrackStreamID(it.pub.publisherUID(), it.pub.kind, it.pub.isPresentation)
		trackID := formatWebTrackID(it.pub.publisherUID(), it.pub.kind, it.pub.isPresentation, it.pub.outboundSSRC)
		newSlot, err := e.createAndAddTrack(pc, p.id, it.pub.codec, streamID, trackID, false)
		if err != nil {
			continue
		}
		newSlot.boundPubKey = it.pub.key
		newSlot.boundPub = it.pub
		newSlot.outboundSSRC = it.pub.outboundSSRC
		newSlot.codecMime = it.pub.codec.MimeType

		var oldSender *webrtc.RTPSender
		var abortNewSender *webrtc.RTPSender

		p.mu.Lock()
		if p.closed || p.pc != pc {
			abortNewSender = newSlot.sender
			p.mu.Unlock()
			stopAndRemoveSender(pc, abortNewSender)
			continue
		}
		it.oldSlot.mu.Lock()
		stillBound := it.oldSlot.boundPub == it.pub && it.oldSlot.boundPubKey == it.pub.key
		if stillBound {
			it.oldSlot.boundPub = nil
			it.oldSlot.boundPubKey = ""
			it.oldSlot.outboundSSRC = 0
			it.oldSlot.codecMime = ""
			oldSender = it.oldSlot.sender
		}
		it.oldSlot.mu.Unlock()

		if !stillBound {
			abortNewSender = newSlot.sender
			p.mu.Unlock()
			stopAndRemoveSender(pc, abortNewSender)
			continue
		}

		if it.oldSlot.kind == webrtc.RTPCodecTypeAudio {
			p.standbyAudio = removeSlotFromSlice(p.standbyAudio, it.oldSlot)
		} else {
			p.standbyVideo = removeSlotFromSlice(p.standbyVideo, it.oldSlot)
		}

		if !it.pub.addSubscriber(p.id, newSlot) {
			delete(p.subs, it.pub.key)
			abortNewSender = newSlot.sender
			p.mu.Unlock()
			stopAndRemoveSender(pc, oldSender)
			stopAndRemoveSender(pc, abortNewSender)
			continue
		}
		p.subs[it.pub.key] = newSlot
		p.mu.Unlock()

		stopAndRemoveSender(pc, oldSender)
		upgraded++
		if it.pub.kind == webrtc.RTPCodecTypeVideo {
			videoPubs = append(videoPubs, it.pub)
		}
	}
	return upgraded, videoPubs
}

// RenegotiateSDPPeer handles Unified Plan renegotiation for Web/SDP peers:
//   - Type=="offer" (default when SDP!=""): accepts client Offer and returns Answer.
//   - Type=="request_offer" (or SDP==""): creates a server Offer containing all current room tracks.
//   - Type=="answer": applies client Answer to a server-initiated Offer.
func (e *Engine) RenegotiateSDPPeer(ctx context.Context, roomID string, req RenegotiateSDPPeerRequest) (*RenegotiateSDPPeerResponse, error) {
	req.SDP = normalizeSDP(req.SDP)
	peerID := strings.TrimSpace(req.PeerID)
	if peerID == "" {
		return nil, wrapSFUError(ErrInvalidPayload, "peer_id is required")
	}

	reqType := strings.ToLower(strings.TrimSpace(req.Type))
	if reqType == "" {
		if strings.TrimSpace(req.SDP) == "" {
			reqType = "request_offer"
		} else {
			reqType = "offer"
		}
	}
	switch reqType {
	case "request_offer":
	case "answer":
		if strings.TrimSpace(req.SDP) == "" {
			return nil, wrapSFUError(ErrInvalidPayload, "answer sdp is required")
		}
	case "offer":
		if strings.TrimSpace(req.SDP) == "" {
			return nil, wrapSFUError(ErrInvalidPayload, "offer sdp is required")
		}
	default:
		return nil, wrapSFUError(ErrInvalidPayload, "unsupported renegotiation type %q", req.Type)
	}

	var offerSummary offerMediaSummary
	var hasOfferSummary bool
	if reqType == "offer" {
		var sErr error
		offerSummary, sErr = inspectOfferSDP(req.SDP)
		if sErr != nil {
			return nil, sErr
		}
		hasOfferSummary = true
	}

	r, err := e.lookupRoom(roomID)
	if err != nil {
		return nil, err
	}

	var (
		p                  *peer
		pc                 *webrtc.PeerConnection
		hasMediaUpdate     bool
		myVideoGen         uint64
		myPresGen          uint64
		reservedVideo      bool
		joinedVideoReserve bool
		reservedPres       bool
		joinedPresReserve  bool
		prevVideo          bool
		prevPres           bool
		nextVideo          bool
		nextPres           bool
		prevVideoSSRCs     []uint32
		prevVideoGroups    []TGSSRCGroup
		prevPresSSRCs      []uint32
		prevPresGroups     []TGSSRCGroup
		nextVideoSSRCs     []uint32
		nextVideoGroups    []TGSSRCGroup
		nextPresSSRCs      []uint32
		nextPresGroups     []TGSSRCGroup
	)

	var oldPresPC *webrtc.PeerConnection
	var sendersToRemove []senderRemoval
	cleanupDetached := func() {
		e.executeSenderRemovals(r.id, sendersToRemove)
		if oldPresPC != nil {
			_ = oldPresPC.Close()
		}
	}

	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}

	r.mu.Lock()
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			r.mu.Unlock()
			return nil, err
		}
	}
	var ok bool
	p, ok = r.peers[peerID]
	if !ok {
		r.mu.Unlock()
		return nil, wrapSFUError(ErrPeerNotFound, "peer %q not found in room %q", peerID, roomID)
	}

	var detachedPubs []*publishedTrack
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		r.mu.Unlock()
		return nil, wrapSFUError(ErrPeerNotFound, "peer %q is closed", peerID)
	}
	if req.DisallowVideo != nil {
		p.disallowVideo.Store(*req.DisallowVideo)
		if *req.DisallowVideo {
			p.setHasVideoLocked(false)
			p.videoSSRCs = nil
			p.videoSSRCGroups = nil
			p.pendingVideoReserves = 0
			p.pendingVideoPrevSSRCs = nil
			p.pendingVideoPrevGroups = nil
			p.videoGen++
			for key, pub := range p.published {
				if pub.kind == webrtc.RTPCodecTypeVideo && !pub.isPresentation {
					pub.detachedForDisallow.Store(true)
					detachedPubs = append(detachedPubs, pub)
					delete(p.published, key)
				}
			}
		}
	}
	if req.DisallowPresentation != nil {
		p.disallowPresentation.Store(*req.DisallowPresentation)
		if *req.DisallowPresentation {
			p.setHasPresentationLocked(false)
			p.presentationSSRCs = nil
			p.presentationSSRCGroups = nil
			p.pendingPresReserves = 0
			p.pendingPresPrevSSRCs = nil
			p.pendingPresPrevGroups = nil
			p.presentationGen++
			if p.presentationPC != nil {
				oldPresPC = p.presentationPC
				p.presentationPC = nil
			}
			for key, pub := range p.published {
				if pub.isPresentation {
					pub.detachedForDisallow.Store(true)
					detachedPubs = append(detachedPubs, pub)
					delete(p.published, key)
				}
			}
		}
	}
	pc = p.pc
	prevVideo = p.hasVideo
	prevPres = p.hasPresentation
	prevVideoSSRCs = append([]uint32(nil), p.videoSSRCs...)
	prevVideoGroups = cloneSSRCGroups(p.videoSSRCGroups)
	prevPresSSRCs = append([]uint32(nil), p.presentationSSRCs...)
	prevPresGroups = cloneSSRCGroups(p.presentationSSRCGroups)
	audioSSRC := p.audioSSRC
	outboundAudioSSRC := p.outboundAudioSSRC
	p.mu.Unlock()
	if len(detachedPubs) > 0 {
		sendersToRemove = append(sendersToRemove, e.detachPublishedTracksLocked(r, detachedPubs)...)
	}

	if pc == nil {
		r.mu.Unlock()
		cleanupDetached()
		return nil, wrapSFUError(ErrPeerNotFound, "peer %q has no active PeerConnection", peerID)
	}

	if req.HasVideo != nil || req.HasPresentation != nil {
		nextVideo = prevVideo
		nextPres = prevPres
		if req.HasVideo != nil {
			nextVideo = *req.HasVideo && !p.disallowVideo.Load()
		}
		if req.HasPresentation != nil {
			nextPres = *req.HasPresentation && !p.disallowPresentation.Load()
		}
		reservedVideo = !prevVideo && nextVideo
		reservedPres = !prevPres && nextPres

		// Never release downward (true->false) quota before SDP negotiation succeeds:
		// pre-negotiation only reserves upward (!prev && next) quota increases, making
		// VideoCount > maxVideo on rollback mathematically impossible.
		if reservedVideo || reservedPres {
			needed := 0
			if prevVideo || nextVideo {
				needed++
			}
			if prevPres || nextPres {
				needed++
			}
			if r.countVideoStreamsLocked(peerID)+needed > r.maxVideo {
				r.mu.Unlock()
				cleanupDetached()
				return nil, wrapSFUError(
					ErrVideoLimitExceeded,
					"room %q reached max concurrent video/presentation publishers (%d)",
					r.id, r.maxVideo,
				)
			}
		}

		filterValid := func(in []uint32, exclude ...uint32) []uint32 {
			var out []uint32
			for _, u := range in {
				if u == 0 || u == audioSSRC || u == outboundAudioSSRC || containsSSRC(exclude, u) {
					continue
				}
				out = appendUniqueSSRC(out, u)
			}
			return out
		}

		nextVideoSSRCs = append([]uint32(nil), prevVideoSSRCs...)
		nextVideoGroups = cloneSSRCGroups(prevVideoGroups)
		nextPresSSRCs = append([]uint32(nil), prevPresSSRCs...)
		nextPresGroups = cloneSSRCGroups(prevPresGroups)

		if req.HasVideo != nil {
			if !nextVideo {
				nextVideoSSRCs = nil
				nextVideoGroups = nil
			} else {
				var extracted []uint32
				if hasOfferSummary {
					if nextPres && len(offerSummary.camVideoSSRCs) > 0 {
						extracted = filterValid(offerSummary.camVideoSSRCs, nextPresSSRCs...)
					} else if !nextPres {
						extracted = filterValid(offerSummary.videoSSRCs)
					} else {
						extracted = filterValid(offerSummary.videoSSRCs, nextPresSSRCs...)
					}
				}
				if len(extracted) > 0 {
					nextVideoSSRCs = extracted
					nextVideoGroups = []TGSSRCGroup{{Semantics: "SIM", Sources: append([]uint32(nil), extracted...)}}
				} else if len(nextVideoSSRCs) == 0 {
					forbidden := append([]uint32{audioSSRC, outboundAudioSSRC}, nextPresSSRCs...)
					alloc := r.allocateUniqueSSRCLocked(0, peerID, peerID, "cam", forbidden...)
					nextVideoSSRCs = []uint32{alloc}
					nextVideoGroups = []TGSSRCGroup{{Semantics: "SIM", Sources: []uint32{alloc}}}
				}
			}
		}

		if req.HasPresentation != nil {
			if !nextPres {
				nextPresSSRCs = nil
				nextPresGroups = nil
			} else {
				var extracted []uint32
				if hasOfferSummary {
					if len(offerSummary.presVideoSSRCs) > 0 {
						extracted = filterValid(offerSummary.presVideoSSRCs, nextVideoSSRCs...)
					} else if !nextVideo {
						extracted = filterValid(offerSummary.videoSSRCs)
					} else {
						extracted = filterValid(offerSummary.videoSSRCs, nextVideoSSRCs...)
					}
				}
				if len(extracted) > 0 {
					nextPresSSRCs = extracted
					nextPresGroups = []TGSSRCGroup{{Semantics: "SIM", Sources: append([]uint32(nil), extracted...)}}
				} else if len(nextPresSSRCs) == 0 {
					forbidden := append([]uint32{audioSSRC, outboundAudioSSRC}, nextVideoSSRCs...)
					alloc := r.allocateUniqueSSRCLocked(0, peerID, peerID, "scr", forbidden...)
					nextPresSSRCs = []uint32{alloc}
					nextPresGroups = []TGSSRCGroup{{Semantics: "SIM", Sources: []uint32{alloc}}}
				}
			}
		}

		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			r.mu.Unlock()
			cleanupDetached()
			return nil, wrapSFUError(ErrPeerNotFound, "peer %q is closed", peerID)
		}
		if req.HasVideo != nil {
			if reservedVideo {
				p.setHasVideoLocked(true)
				p.videoSSRCs = nextVideoSSRCs
				p.videoSSRCGroups = nextVideoGroups
				p.pendingVideoReserves = 1
				p.pendingVideoPrevSSRCs = prevVideoSSRCs
				p.pendingVideoPrevGroups = prevVideoGroups
				p.videoGen++
				myVideoGen = p.videoGen
			} else if prevVideo && nextVideo && p.pendingVideoReserves > 0 {
				p.pendingVideoReserves++
				joinedVideoReserve = true
				myVideoGen = p.videoGen
			} else {
				myVideoGen = p.videoGen
			}
		}
		if req.HasPresentation != nil {
			if reservedPres {
				p.setHasPresentationLocked(true)
				p.presentationSSRCs = nextPresSSRCs
				p.presentationSSRCGroups = nextPresGroups
				p.pendingPresReserves = 1
				p.pendingPresPrevSSRCs = prevPresSSRCs
				p.pendingPresPrevGroups = prevPresGroups
				p.presentationGen++
				myPresGen = p.presentationGen
			} else if prevPres && nextPres && p.pendingPresReserves > 0 {
				p.pendingPresReserves++
				joinedPresReserve = true
				myPresGen = p.presentationGen
			} else {
				myPresGen = p.presentationGen
			}
		}
		p.mu.Unlock()
		hasMediaUpdate = true
	}
	r.mu.Unlock()
	cleanupDetached()

	rollbackMedia := func() {
		if !hasMediaUpdate || (!reservedVideo && !joinedVideoReserve && !reservedPres && !joinedPresReserve) {
			return
		}
		var rollbackDetached []*publishedTrack
		var rollbackRemovals []senderRemoval
		r.mu.Lock()
		p.mu.Lock()
		if !p.closed {
			if (reservedVideo || joinedVideoReserve) && p.videoGen == myVideoGen && p.pendingVideoReserves > 0 {
				p.pendingVideoReserves--
				if p.pendingVideoReserves == 0 {
					p.setHasVideoLocked(false)
					p.videoSSRCs = p.pendingVideoPrevSSRCs
					p.videoSSRCGroups = p.pendingVideoPrevGroups
					p.pendingVideoPrevSSRCs = nil
					p.pendingVideoPrevGroups = nil
					for key, pub := range p.published {
						if pub.kind == webrtc.RTPCodecTypeVideo && !pub.isPresentation {
							pub.detachedForDisallow.Store(true)
							rollbackDetached = append(rollbackDetached, pub)
							delete(p.published, key)
						}
					}
					p.videoGen++
				}
			}
			if (reservedPres || joinedPresReserve) && p.presentationGen == myPresGen && p.pendingPresReserves > 0 {
				p.pendingPresReserves--
				if p.pendingPresReserves == 0 {
					p.setHasPresentationLocked(false)
					p.presentationSSRCs = p.pendingPresPrevSSRCs
					p.presentationSSRCGroups = p.pendingPresPrevGroups
					p.pendingPresPrevSSRCs = nil
					p.pendingPresPrevGroups = nil
					for key, pub := range p.published {
						if pub.isPresentation {
							pub.detachedForDisallow.Store(true)
							rollbackDetached = append(rollbackDetached, pub)
							delete(p.published, key)
						}
					}
					p.presentationGen++
				}
			}
		}
		p.mu.Unlock()
		if len(rollbackDetached) > 0 {
			rollbackRemovals = e.detachPublishedTracksLocked(r, rollbackDetached)
		}
		r.mu.Unlock()
		if len(rollbackRemovals) > 0 {
			e.executeSenderRemovals(r.id, rollbackRemovals)
		}
	}

	commitMedia := func() {
		if !hasMediaUpdate {
			return
		}
		var commitDetached []*publishedTrack
		var commitRemovals []senderRemoval
		var commitOldPresPC *webrtc.PeerConnection
		r.mu.Lock()
		p.mu.Lock()
		if !p.closed {
			if req.HasVideo != nil && p.videoGen == myVideoGen {
				p.pendingVideoReserves = 0
				p.pendingVideoPrevSSRCs = nil
				p.pendingVideoPrevGroups = nil
				commitVideo := nextVideo && !p.disallowVideo.Load()
				p.setHasVideoLocked(commitVideo)
				if commitVideo {
					p.videoStopped.Store(false)
					p.videoSSRCs = nextVideoSSRCs
					p.videoSSRCGroups = nextVideoGroups
				} else {
					p.videoStopped.Store(true)
					p.videoSSRCs = nil
					p.videoSSRCGroups = nil
					for key, pub := range p.published {
						if pub.kind == webrtc.RTPCodecTypeVideo && !pub.isPresentation {
							pub.detachedForDisallow.Store(true)
							commitDetached = append(commitDetached, pub)
							delete(p.published, key)
						}
					}
				}
				p.videoGen++
			}
			if req.HasPresentation != nil && p.presentationGen == myPresGen {
				p.pendingPresReserves = 0
				p.pendingPresPrevSSRCs = nil
				p.pendingPresPrevGroups = nil
				commitPres := nextPres && !p.disallowPresentation.Load()
				p.setHasPresentationLocked(commitPres)
				if commitPres {
					p.presentationStopped.Store(false)
					p.presentationSSRCs = nextPresSSRCs
					p.presentationSSRCGroups = nextPresGroups
				} else {
					p.presentationStopped.Store(true)
					p.presentationSSRCs = nil
					p.presentationSSRCGroups = nil
					if p.presentationPC != nil {
						commitOldPresPC = p.presentationPC
						p.presentationPC = nil
					}
					for key, pub := range p.published {
						if pub.isPresentation {
							pub.detachedForDisallow.Store(true)
							commitDetached = append(commitDetached, pub)
							delete(p.published, key)
						}
					}
				}
				p.presentationGen++
			}
		}
		p.mu.Unlock()
		if len(commitDetached) > 0 {
			commitRemovals = e.detachPublishedTracksLocked(r, commitDetached)
		}
		r.mu.Unlock()
		e.executeSenderRemovals(r.id, commitRemovals)
		if commitOldPresPC != nil {
			_ = commitOldPresPC.Close()
		}
	}

	waitCtx := ctx
	if waitCtx == nil {
		waitCtx = context.Background()
	}
	if err := waitCtx.Err(); err != nil {
		rollbackMedia()
		return nil, err
	}

	switch reqType {
	case "request_offer":
		_, upgradedVideoPubs := e.upgradeBoundSDPStandbySlots(p, pc)
		if err := waitCtx.Err(); err != nil {
			rollbackMedia()
			return nil, err
		}
		offer, err := pc.CreateOffer(nil)
		if err != nil {
			rollbackMedia()
			if isPeerClosed(p) {
				return nil, wrapSFUError(ErrPeerNotFound, "peer %q superseded during renegotiation", peerID)
			}
			return nil, fmt.Errorf("create renegotiation offer: %w", err)
		}
		gatherComplete := webrtc.GatheringCompletePromise(pc)
		if err := pc.SetLocalDescription(offer); err != nil {
			rollbackMedia()
			if isPeerClosed(p) {
				return nil, wrapSFUError(ErrPeerNotFound, "peer %q superseded during renegotiation", peerID)
			}
			return nil, fmt.Errorf("set local renegotiation offer: %w", err)
		}
		if err := waitCtx.Err(); err != nil {
			rollbackMedia()
			return nil, err
		}
		select {
		case <-gatherComplete:
		case <-waitCtx.Done():
			rollbackMedia()
			return nil, waitCtx.Err()
		case <-time.After(5 * time.Second):
		}
		localDesc := pc.LocalDescription()
		if localDesc == nil {
			rollbackMedia()
			if isPeerClosed(p) {
				return nil, wrapSFUError(ErrPeerNotFound, "peer %q superseded during renegotiation", peerID)
			}
			return nil, errors.New("renegotiation local offer unexpectedly nil")
		}
		for _, vp := range upgradedVideoPubs {
			sendRTCPPLI(vp)
		}
		commitMedia()
		ps := p.snapshot()
		return &RenegotiateSDPPeerResponse{
			RoomID:             r.id,
			PeerID:             peerID,
			SDP:                localDesc.SDP,
			Type:               webrtc.SDPTypeOffer.String(),
			NeedsRenegotiation: ps.NeedsRenegotiation,
			Participant:        ps,
		}, nil

	case "answer":
		if err := pc.SetRemoteDescription(webrtc.SessionDescription{
			Type: webrtc.SDPTypeAnswer,
			SDP:  req.SDP,
		}); err != nil {
			rollbackMedia()
			if isPeerClosed(p) {
				return nil, wrapSFUError(ErrPeerNotFound, "peer %q superseded during renegotiation", peerID)
			}
			return nil, wrapSFUError(ErrInvalidPayload, "set remote renegotiation answer failed: %v", err)
		}
		var videoPubsForPLI []*publishedTrack
		p.mu.Lock()
		p.needsRenegotiation = false
		for _, slot := range p.subs {
			slot.mu.Lock()
			if slot.boundPub != nil && slot.boundPub.kind == webrtc.RTPCodecTypeVideo {
				videoPubsForPLI = append(videoPubsForPLI, slot.boundPub)
			}
			slot.mu.Unlock()
		}
		p.mu.Unlock()
		for _, vp := range videoPubsForPLI {
			sendRTCPPLI(vp)
		}
		commitMedia()
		ps := p.snapshot()
		return &RenegotiateSDPPeerResponse{
			RoomID:             r.id,
			PeerID:             peerID,
			Type:               webrtc.SDPTypeAnswer.String(),
			NeedsRenegotiation: false,
			Participant:        ps,
		}, nil

	case "offer":
		if err := pc.SetRemoteDescription(webrtc.SessionDescription{
			Type: webrtc.SDPTypeOffer,
			SDP:  req.SDP,
		}); err != nil {
			rollbackMedia()
			if isPeerClosed(p) {
				return nil, wrapSFUError(ErrPeerNotFound, "peer %q superseded during renegotiation", peerID)
			}
			return nil, wrapSFUError(ErrInvalidPayload, "set remote renegotiation offer failed: %v", err)
		}
		upgradedCount, upgradedVideoPubs := e.upgradeBoundSDPStandbySlots(p, pc)
		answer, err := pc.CreateAnswer(nil)
		if err != nil {
			rollbackMedia()
			if isPeerClosed(p) {
				return nil, wrapSFUError(ErrPeerNotFound, "peer %q superseded during renegotiation", peerID)
			}
			return nil, fmt.Errorf("create renegotiation answer: %w", err)
		}
		gatherComplete := webrtc.GatheringCompletePromise(pc)
		if err := pc.SetLocalDescription(answer); err != nil {
			rollbackMedia()
			if isPeerClosed(p) {
				return nil, wrapSFUError(ErrPeerNotFound, "peer %q superseded during renegotiation", peerID)
			}
			return nil, fmt.Errorf("set local renegotiation answer: %w", err)
		}
		if err := waitCtx.Err(); err != nil {
			rollbackMedia()
			return nil, err
		}
		select {
		case <-gatherComplete:
		case <-waitCtx.Done():
			rollbackMedia()
			return nil, waitCtx.Err()
		case <-time.After(5 * time.Second):
		}
		localDesc := pc.LocalDescription()
		if localDesc == nil {
			rollbackMedia()
			if isPeerClosed(p) {
				return nil, wrapSFUError(ErrPeerNotFound, "peer %q superseded during renegotiation", peerID)
			}
			return nil, errors.New("renegotiation local answer unexpectedly nil")
		}
		// Check whether all labeled non-standby outbound tracks are negotiated in the Answer SDP;
		// newly added server transceivers that exceeded the client Offer's m-lines still need a follow-up request_offer.
		stillNeedsReneg := false
		p.mu.Lock()
		for _, slot := range p.subs {
			slot.mu.Lock()
			st := slot.staticTrack
			isStandby := slot.isStandby
			slot.mu.Unlock()
			if !isStandby && st != nil && !strings.Contains(localDesc.SDP, st.StreamID()) {
				stillNeedsReneg = true
				break
			}
		}
		p.needsRenegotiation = stillNeedsReneg
		userID := p.userID
		p.mu.Unlock()
		if stillNeedsReneg || upgradedCount > 0 {
			for _, vp := range upgradedVideoPubs {
				sendRTCPPLI(vp)
			}
			if stillNeedsReneg {
				e.emitEvent(PeerEvent{
					Type:   "renegotiation_needed",
					RoomID: r.id,
					PeerID: peerID,
					UserID: userID,
					Reason: "pending_tracks",
				})
			}
		}
		commitMedia()
		ps := p.snapshot()
		return &RenegotiateSDPPeerResponse{
			RoomID:             r.id,
			PeerID:             peerID,
			SDP:                localDesc.SDP,
			Type:               webrtc.SDPTypeAnswer.String(),
			NeedsRenegotiation: ps.NeedsRenegotiation,
			Participant:        ps,
		}, nil
	}
	return nil, wrapSFUError(ErrInvalidPayload, "unsupported renegotiation type %q", req.Type)
}

// SetPeerMute enforces server-side audio drop for a peer (admin mute or self mute).
func (e *Engine) SetPeerMute(roomID, peerID string, muted bool) (*SetPeerMuteResponse, error) {
	peerID = strings.TrimSpace(peerID)
	if peerID == "" {
		return nil, wrapSFUError(ErrInvalidPayload, "peer_id is required")
	}
	r, err := e.lookupRoom(roomID)
	if err != nil {
		return nil, err
	}

	r.mu.RLock()
	p, ok := r.peers[peerID]
	r.mu.RUnlock()
	if !ok {
		return nil, wrapSFUError(ErrPeerNotFound, "peer %q not found in room %q", peerID, roomID)
	}

	p.muted.Store(muted)
	if muted {
		p.speaking.Store(false)
	}
	ps := p.snapshot()

	e.emitEvent(PeerEvent{
		Type:     "muted",
		RoomID:   r.id,
		PeerID:   p.id,
		UserID:   p.userID,
		Muted:    muted,
		Speaking: ps.Speaking,
	})

	return &SetPeerMuteResponse{
		RoomID:      r.id,
		PeerID:      p.id,
		Muted:       muted,
		Participant: ps,
	}, nil
}

// UpdatePeerMedia toggles active camera video / presentation publishing for an existing peer while atomically
// enforcing the room's maxVideo=9 concurrent publisher quota and detaching stopped tracks immediately.
func (e *Engine) UpdatePeerMedia(roomID string, req UpdatePeerMediaRequest) (*UpdatePeerMediaResponse, error) {
	peerID := strings.TrimSpace(req.PeerID)
	if peerID == "" {
		return nil, wrapSFUError(ErrInvalidPayload, "peer_id is required")
	}
	r, err := e.lookupRoom(roomID)
	if err != nil {
		return nil, err
	}

	var oldPresPC *webrtc.PeerConnection
	var sendersToRemove []senderRemoval
	cleanupDetached := func() {
		e.executeSenderRemovals(r.id, sendersToRemove)
		if oldPresPC != nil {
			_ = oldPresPC.Close()
		}
	}

	r.mu.Lock()
	p, ok := r.peers[peerID]
	if !ok {
		r.mu.Unlock()
		return nil, wrapSFUError(ErrPeerNotFound, "peer %q not found in room %q", peerID, roomID)
	}
	if req.DisallowVideo != nil || req.DisallowPresentation != nil {
		var detachedPubs []*publishedTrack
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			r.mu.Unlock()
			return nil, wrapSFUError(ErrPeerNotFound, "peer %q is closed", peerID)
		}
		if req.DisallowVideo != nil {
			p.disallowVideo.Store(*req.DisallowVideo)
			if *req.DisallowVideo {
				p.setHasVideoLocked(false)
				p.videoSSRCs = nil
				p.videoSSRCGroups = nil
				p.pendingVideoReserves = 0
				p.pendingVideoPrevSSRCs = nil
				p.pendingVideoPrevGroups = nil
				p.videoGen++
				for key, pub := range p.published {
					if pub.kind == webrtc.RTPCodecTypeVideo && !pub.isPresentation {
						pub.detachedForDisallow.Store(true)
						detachedPubs = append(detachedPubs, pub)
						delete(p.published, key)
					}
				}
			}
		}
		if req.DisallowPresentation != nil {
			p.disallowPresentation.Store(*req.DisallowPresentation)
			if *req.DisallowPresentation {
				p.setHasPresentationLocked(false)
				p.presentationSSRCs = nil
				p.presentationSSRCGroups = nil
				p.pendingPresReserves = 0
				p.pendingPresPrevSSRCs = nil
				p.pendingPresPrevGroups = nil
				p.presentationGen++
				if p.presentationPC != nil {
					oldPresPC = p.presentationPC
					p.presentationPC = nil
				}
				for key, pub := range p.published {
					if pub.isPresentation {
						pub.detachedForDisallow.Store(true)
						detachedPubs = append(detachedPubs, pub)
						delete(p.published, key)
					}
				}
			}
		}
		p.mu.Unlock()
		if len(detachedPubs) > 0 {
			sendersToRemove = append(sendersToRemove, e.detachPublishedTracksLocked(r, detachedPubs)...)
		}
	}
	if req.HasVideo != nil || req.HasPresentation != nil {
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			r.mu.Unlock()
			cleanupDetached()
			return nil, wrapSFUError(ErrPeerNotFound, "peer %q is closed", peerID)
		}
		if req.HasVideo != nil && *req.HasVideo && p.disallowVideo.Load() {
			p.mu.Unlock()
			r.mu.Unlock()
			cleanupDetached()
			return nil, wrapSFUError(ErrInvalidPayload, "video publishing is disallowed for peer %q", peerID)
		}
		if req.HasPresentation != nil && *req.HasPresentation && p.disallowPresentation.Load() {
			p.mu.Unlock()
			r.mu.Unlock()
			cleanupDetached()
			return nil, wrapSFUError(ErrInvalidPayload, "presentation publishing is disallowed for peer %q", peerID)
		}
		currentlyVideo := p.hasVideo
		currentlyPres := p.hasPresentation
		p.mu.Unlock()

		finalVideo := currentlyVideo
		if req.HasVideo != nil {
			finalVideo = *req.HasVideo
		}
		finalPres := currentlyPres
		if req.HasPresentation != nil {
			finalPres = *req.HasPresentation
		}
		enablingVideo := !currentlyVideo && finalVideo
		enablingPres := !currentlyPres && finalPres
		if enablingVideo || enablingPres {
			needed := 0
			if finalVideo {
				needed++
			}
			if finalPres {
				needed++
			}
			if r.countVideoStreamsLocked(peerID)+needed > r.maxVideo {
				r.mu.Unlock()
				cleanupDetached()
				return nil, wrapSFUError(
					ErrVideoLimitExceeded,
					"room %q reached max concurrent video/presentation publishers (%d)",
					r.id, r.maxVideo,
				)
			}
		}
	}
	if req.HasVideo != nil {
		wantVideo := *req.HasVideo
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			r.mu.Unlock()
			cleanupDetached()
			return nil, wrapSFUError(ErrPeerNotFound, "peer %q is closed", peerID)
		}
		currentlyVideo := p.hasVideo
		audioSSRC := p.audioSSRC
		outboundAudioSSRC := p.outboundAudioSSRC
		hasVideoSSRCs := len(p.videoSSRCs) > 0
		existingPresSSRCs := append([]uint32(nil), p.presentationSSRCs...)
		p.mu.Unlock()

		var allocVideoSSRC uint32
		if wantVideo && !hasVideoSSRCs {
			forbidden := append([]uint32{audioSSRC, outboundAudioSSRC}, existingPresSSRCs...)
			allocVideoSSRC = r.allocateUniqueSSRCLocked(0, peerID, peerID, "cam", forbidden...)
		}
		var vidDetached []*publishedTrack
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			r.mu.Unlock()
			cleanupDetached()
			return nil, wrapSFUError(ErrPeerNotFound, "peer %q is closed", peerID)
		}
		bumpGen := wantVideo != currentlyVideo
		clearPending := bumpGen || p.pendingVideoReserves > 0
		p.setHasVideoLocked(wantVideo)
		if !wantVideo {
			p.videoStopped.Store(true)
			for key, pub := range p.published {
				if pub.kind == webrtc.RTPCodecTypeVideo && !pub.isPresentation {
					pub.detachedForDisallow.Store(true)
					vidDetached = append(vidDetached, pub)
					delete(p.published, key)
					bumpGen = true
				}
			}
		} else {
			p.videoStopped.Store(false)
			if allocVideoSSRC != 0 && len(p.videoSSRCs) == 0 {
				p.videoSSRCs = []uint32{allocVideoSSRC}
				p.videoSSRCGroups = []TGSSRCGroup{{Semantics: "SIM", Sources: []uint32{allocVideoSSRC}}}
			}
		}
		if clearPending || bumpGen {
			p.pendingVideoReserves = 0
			p.pendingVideoPrevSSRCs = nil
			p.pendingVideoPrevGroups = nil
		}
		if bumpGen {
			p.videoGen++
		}
		p.mu.Unlock()
		if len(vidDetached) > 0 {
			sendersToRemove = append(sendersToRemove, e.detachPublishedTracksLocked(r, vidDetached)...)
		}
	}
	if req.HasPresentation != nil {
		wantPres := *req.HasPresentation
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			r.mu.Unlock()
			cleanupDetached()
			return nil, wrapSFUError(ErrPeerNotFound, "peer %q is closed", peerID)
		}
		currentlyPres := p.hasPresentation
		audioSSRC := p.audioSSRC
		outboundAudioSSRC := p.outboundAudioSSRC
		hasPresSSRCs := len(p.presentationSSRCs) > 0
		existingVideoSSRCs := append([]uint32(nil), p.videoSSRCs...)
		p.mu.Unlock()

		var allocPresSSRC uint32
		if wantPres && !hasPresSSRCs {
			forbidden := append([]uint32{audioSSRC, outboundAudioSSRC}, existingVideoSSRCs...)
			allocPresSSRC = r.allocateUniqueSSRCLocked(0, peerID, peerID, "scr", forbidden...)
		}
		var presDetached []*publishedTrack
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			r.mu.Unlock()
			cleanupDetached()
			return nil, wrapSFUError(ErrPeerNotFound, "peer %q is closed", peerID)
		}
		bumpGen := wantPres != currentlyPres
		clearPending := bumpGen || p.pendingPresReserves > 0
		p.setHasPresentationLocked(wantPres)
		if !wantPres {
			p.presentationStopped.Store(true)
			p.presentationSSRCs = nil
			p.presentationSSRCGroups = nil
			if p.presentationPC != nil {
				oldPresPC = p.presentationPC
				p.presentationPC = nil
				bumpGen = true
			}
			for key, pub := range p.published {
				if pub.isPresentation {
					pub.detachedForDisallow.Store(true)
					presDetached = append(presDetached, pub)
					delete(p.published, key)
					bumpGen = true
				}
			}
		} else {
			p.presentationStopped.Store(false)
			if allocPresSSRC != 0 && len(p.presentationSSRCs) == 0 {
				p.presentationSSRCs = []uint32{allocPresSSRC}
				p.presentationSSRCGroups = []TGSSRCGroup{{Semantics: "SIM", Sources: []uint32{allocPresSSRC}}}
			}
		}
		if clearPending || bumpGen {
			p.pendingPresReserves = 0
			p.pendingPresPrevSSRCs = nil
			p.pendingPresPrevGroups = nil
		}
		if bumpGen {
			p.presentationGen++
		}
		p.mu.Unlock()
		if len(presDetached) > 0 {
			sendersToRemove = append(sendersToRemove, e.detachPublishedTracksLocked(r, presDetached)...)
		}
	}
	r.mu.Unlock()
	cleanupDetached()

	ps := p.snapshot()
	return &UpdatePeerMediaResponse{
		RoomID:          r.id,
		PeerID:          p.id,
		HasVideo:        ps.HasVideo,
		HasPresentation: ps.HasPresentation,
		Participant:     ps,
	}, nil
}

// JoinPresentation attaches a dedicated screen-share/presentation stream for an existing peer,
// enforcing the room's 9-publisher video+presentation quota atomically.
func (e *Engine) JoinPresentation(ctx context.Context, roomID string, req JoinPresentationRequest) (*JoinPresentationResponse, error) {
	if strings.EqualFold(strings.TrimSpace(req.Action), "leave") {
		leaveResp, err := e.LeavePresentation(roomID, req.PeerID)
		if err != nil {
			return nil, err
		}
		return &JoinPresentationResponse{
			RoomID:      leaveResp.RoomID,
			PeerID:      leaveResp.PeerID,
			Active:      false,
			Participant: leaveResp.Participant,
		}, nil
	}

	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}

	peerID := strings.TrimSpace(req.PeerID)
	if peerID == "" {
		return nil, wrapSFUError(ErrInvalidPayload, "peer_id is required")
	}
	r, err := e.lookupRoom(roomID)
	if err != nil {
		return nil, err
	}

	// 1. Read peer metadata and validate/build presentation Offer SDP BEFORE closing any existing
	//    presentation PeerConnection or mutating quota state.
	r.mu.RLock()
	p, ok := r.peers[peerID]
	if !ok {
		r.mu.RUnlock()
		return nil, wrapSFUError(ErrPeerNotFound, "peer %q not found in room %q", peerID, roomID)
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		r.mu.RUnlock()
		return nil, wrapSFUError(ErrPeerNotFound, "peer %q is closed", peerID)
	}
	peerMode := p.mode
	mainAudioSSRC := p.audioSSRC
	mainOutboundAudioSSRC := p.outboundAudioSSRC
	p.mu.Unlock()
	r.mu.RUnlock()

	mode := req.Mode
	if mode == "" {
		mode = peerMode
	}

	var offerSDP string
	var presSSRCs []uint32
	var presGroups []TGSSRCGroup

	switch mode {
	case PeerModeTelegram:
		var payload GroupJoinPayload
		if strings.TrimSpace(req.ParamsJSON) != "" {
			if err := json.Unmarshal([]byte(req.ParamsJSON), &payload); err != nil {
				return nil, wrapSFUError(ErrInvalidPayload, "invalid presentation params_json: %v", err)
			}
		} else if req.Payload != nil {
			payload = *req.Payload
		} else {
			return nil, wrapSFUError(ErrInvalidPayload, "telegram presentation requires payload or params_json")
		}
		presGroups, presSSRCs = extractPresentationSSRCGroups(payload, mainAudioSSRC)
		offerSDP, err = TelegramJoinPayloadToOfferSDP(payload, TelegramSDPOptions{
			IncludeVideo: true,
			Presentation: true,
		})
		if err != nil {
			return nil, err
		}
	case PeerModeSDP:
		if strings.TrimSpace(req.SDP) == "" {
			return nil, wrapSFUError(ErrInvalidPayload, "sdp presentation requires sdp")
		}
		summary, sErr := inspectOfferSDP(req.SDP)
		if sErr != nil {
			return nil, sErr
		}
		for _, v := range summary.videoSSRCs {
			if v != 0 && v != mainAudioSSRC && v != mainOutboundAudioSSRC {
				presSSRCs = appendUniqueSSRC(presSSRCs, v)
			}
		}
		if len(presSSRCs) > 0 {
			presGroups = []TGSSRCGroup{{Semantics: "SIM", Sources: append([]uint32(nil), presSSRCs...)}}
		}
		offerSDP = normalizeSDP(req.SDP)
	default:
		return nil, wrapSFUError(ErrInvalidPayload, "unsupported presentation mode %q", mode)
	}

	// 2. Atomically enforce maxVideo=9 quota and reserve presentation slot with monotonic presentationGen.
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil, wrapSFUError(ErrRoomNotFound, "room %q is closed", roomID)
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			r.mu.Unlock()
			return nil, err
		}
	}
	p, ok = r.peers[peerID]
	if !ok {
		r.mu.Unlock()
		return nil, wrapSFUError(ErrPeerNotFound, "peer %q not found in room %q", peerID, roomID)
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		r.mu.Unlock()
		return nil, wrapSFUError(ErrPeerNotFound, "peer %q is closed", peerID)
	}
	if req.DisallowPresentation != nil {
		p.disallowPresentation.Store(*req.DisallowPresentation)
		if *req.DisallowPresentation {
			var disallowOldPresPC *webrtc.PeerConnection
			var disallowDetached []*publishedTrack
			p.setHasPresentationLocked(false)
			p.presentationSSRCs = nil
			p.presentationSSRCGroups = nil
			p.pendingPresReserves = 0
			p.pendingPresPrevSSRCs = nil
			p.pendingPresPrevGroups = nil
			p.presentationGen++
			if p.presentationPC != nil {
				disallowOldPresPC = p.presentationPC
				p.presentationPC = nil
			}
			for key, pub := range p.published {
				if pub.isPresentation {
					pub.detachedForDisallow.Store(true)
					disallowDetached = append(disallowDetached, pub)
					delete(p.published, key)
				}
			}
			p.mu.Unlock()
			var disallowRemovals []senderRemoval
			if len(disallowDetached) > 0 {
				disallowRemovals = e.detachPublishedTracksLocked(r, disallowDetached)
			}
			r.mu.Unlock()
			e.executeSenderRemovals(r.id, disallowRemovals)
			if disallowOldPresPC != nil {
				_ = disallowOldPresPC.Close()
			}
			return nil, wrapSFUError(ErrInvalidPayload, "presentation publishing is disallowed for peer %q", peerID)
		}
	}
	if p.disallowPresentation.Load() {
		p.mu.Unlock()
		r.mu.Unlock()
		return nil, wrapSFUError(ErrInvalidPayload, "presentation publishing is disallowed for peer %q", peerID)
	}
	alreadyPresenting := p.hasPresentation
	prevPendingPresReserves := p.pendingPresReserves
	freshReserve := !alreadyPresenting
	joinedReserve := alreadyPresenting && prevPendingPresReserves > 0
	reservedPres := freshReserve || joinedReserve
	peerHasVideo := p.hasVideo
	mainAudioSSRC = p.audioSSRC
	mainOutboundAudioSSRC = p.outboundAudioSSRC
	existingVideoSSRCs := append([]uint32(nil), p.videoSSRCs...)
	p.mu.Unlock()

	if !alreadyPresenting {
		currentVideo := r.countVideoStreamsLocked(peerID)
		if peerHasVideo {
			currentVideo++
		}
		if currentVideo+1 > r.maxVideo {
			r.mu.Unlock()
			return nil, wrapSFUError(
				ErrVideoLimitExceeded,
				"room %q reached max concurrent video/presentation publishers (%d)",
				r.id, r.maxVideo,
			)
		}
	}

	if len(presSSRCs) == 0 {
		forbidden := append([]uint32{mainAudioSSRC, mainOutboundAudioSSRC}, existingVideoSSRCs...)
		fallbackPres := r.allocateUniqueSSRCLocked(0, peerID, peerID, "scr", forbidden...)
		presSSRCs = []uint32{fallbackPres}
		presGroups = []TGSSRCGroup{{Semantics: "SIM", Sources: []uint32{fallbackPres}}}
	}

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		r.mu.Unlock()
		return nil, wrapSFUError(ErrPeerNotFound, "peer %q is closed", peerID)
	}
	// Keep any existing live presentation intact (whether on p.presentationPC OR main p.pc
	// for Web A SDP) until the replacement presPC negotiates and commits successfully, so
	// failed re-joins never disrupt active screen-shares.
	p.setHasPresentationLocked(true)
	var myGen uint64
	switch {
	case freshReserve:
		p.pendingPresReserves = 1
		p.pendingPresPrevSSRCs = nil
		p.pendingPresPrevGroups = nil
		p.presentationGen++
		myGen = p.presentationGen
	case joinedReserve:
		// Join the existing in-flight reservation (RenegotiateSDPPeer or concurrent JoinPresentation)
		// without clobbering pendingPresReserves, pendingPresPrevSSRCs/Groups, or presentationGen.
		p.pendingPresReserves++
		myGen = p.presentationGen
	default:
		// Already presenting on a committed presentation (p.presentationPC or main p.pc):
		// capture current presentationGen WITHOUT pre-incrementing so a failed/canceled JoinPresentation
		// never invalidates a concurrent RenegotiateSDPPeer(HasPresentation: &false).
		p.pendingPresReserves = 0
		myGen = p.presentationGen
	}
	p.mu.Unlock()
	r.mu.Unlock()

	// Release presentation quota and detach any mid-flight admitted presentation tracks on failure
	// ONLY when this call reserved or joined an uncommitted presentation reservation, our generation
	// is still active, no live presentationPC exists, and this rollback releases the last pending reserve.
	rollback := func() {
		if !reservedPres {
			return
		}
		var rollbackDetached []*publishedTrack
		var rollbackRemovals []senderRemoval
		r.mu.Lock()
		p.mu.Lock()
		if !p.closed && p.presentationGen == myGen && p.presentationPC == nil && p.pendingPresReserves > 0 {
			p.pendingPresReserves--
			if p.pendingPresReserves == 0 {
				p.setHasPresentationLocked(false)
				p.presentationSSRCs = p.pendingPresPrevSSRCs
				p.presentationSSRCGroups = p.pendingPresPrevGroups
				p.pendingPresPrevSSRCs = nil
				p.pendingPresPrevGroups = nil
				for key, pub := range p.published {
					if pub.isPresentation {
						pub.detachedForDisallow.Store(true)
						rollbackDetached = append(rollbackDetached, pub)
						delete(p.published, key)
					}
				}
				p.presentationGen++
			}
		}
		p.mu.Unlock()
		if len(rollbackDetached) > 0 {
			rollbackRemovals = e.detachPublishedTracksLocked(r, rollbackDetached)
		}
		r.mu.Unlock()
		if len(rollbackRemovals) > 0 {
			e.executeSenderRemovals(r.id, rollbackRemovals)
		}
	}

	waitCtx := ctx
	if waitCtx == nil {
		waitCtx = context.Background()
	}
	if err := waitCtx.Err(); err != nil {
		rollback()
		return nil, err
	}

	presPC, err := e.api.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		rollback()
		return nil, fmt.Errorf("create presentation peer connection: %w", err)
	}

	e.wirePeerConnectionHandlers(r, p, presPC, true)

	if err := waitCtx.Err(); err != nil {
		_ = presPC.Close()
		rollback()
		return nil, err
	}

	if err := presPC.SetRemoteDescription(webrtc.SessionDescription{
		Type: webrtc.SDPTypeOffer,
		SDP:  offerSDP,
	}); err != nil {
		_ = presPC.Close()
		rollback()
		return nil, wrapSFUError(ErrInvalidPayload, "set presentation remote offer failed: %v", err)
	}
	answer, err := presPC.CreateAnswer(nil)
	if err != nil {
		_ = presPC.Close()
		rollback()
		return nil, fmt.Errorf("create presentation answer: %w", err)
	}
	gatherComplete := webrtc.GatheringCompletePromise(presPC)
	if err := presPC.SetLocalDescription(answer); err != nil {
		_ = presPC.Close()
		rollback()
		return nil, fmt.Errorf("set presentation local answer: %w", err)
	}

	if err := waitCtx.Err(); err != nil {
		_ = presPC.Close()
		rollback()
		return nil, err
	}
	select {
	case <-gatherComplete:
	case <-waitCtx.Done():
		_ = presPC.Close()
		rollback()
		return nil, waitCtx.Err()
	case <-time.After(5 * time.Second):
	}

	localDesc := presPC.LocalDescription()
	if localDesc == nil || localDesc.SDP == "" {
		_ = presPC.Close()
		rollback()
		return nil, errors.New("presentation local answer unexpectedly empty")
	}

	resp := &JoinPresentationResponse{
		RoomID: r.id,
		PeerID: p.id,
		Active: true,
	}
	if mode == PeerModeTelegram {
		tgResp, err := AnswerSDPToTelegramJoinResponse(localDesc.SDP, e.cfg.PublicIP, e.udpPort, e.tcpPort, "p_"+p.id)
		if err != nil {
			_ = presPC.Close()
			rollback()
			return nil, err
		}
		rawJSON, err := json.Marshal(tgResp)
		if err != nil {
			_ = presPC.Close()
			rollback()
			return nil, fmt.Errorf("marshal presentation telegram response: %w", err)
		}
		resp.Response = &tgResp
		resp.ResponseJSON = string(rawJSON)
	} else {
		resp.SDP = localDesc.SDP
		resp.Type = webrtc.SDPTypeAnswer.String()
	}

	// 3. Commit under r.mu -> p.mu verifying our generation was not cancelled by LeavePresentation
	//    or superseded by a newer JoinPresentation (prevents maxVideo=9 overflow), and close any
	//    superseded oldPresPC ONLY AFTER commit succeeds.
	var oldPresPC *webrtc.PeerConnection
	r.mu.Lock()
	p.mu.Lock()
	if r.closed || p.closed || r.peers[peerID] != p || p.presentationGen != myGen || !p.hasPresentation {
		p.mu.Unlock()
		r.mu.Unlock()
		_ = presPC.Close()
		return nil, wrapSFUError(ErrPeerNotFound, "peer %q presentation join cancelled or superseded", peerID)
	}
	oldPresPC = p.presentationPC
	p.presentationPC = presPC
	p.presentationStopped.Store(false)
	p.setHasPresentationLocked(true)
	p.pendingPresReserves = 0
	p.pendingPresPrevSSRCs = nil
	p.pendingPresPrevGroups = nil
	p.presentationSSRCs = append([]uint32(nil), presSSRCs...)
	p.presentationSSRCGroups = cloneSSRCGroups(presGroups)
	p.presentationGen++
	p.mu.Unlock()
	r.mu.Unlock()

	if oldPresPC != nil && oldPresPC != presPC {
		_ = oldPresPC.Close()
	}

	resp.Participant = p.snapshot()
	e.emitEvent(PeerEvent{
		Type:            "presentation_joined",
		RoomID:          r.id,
		PeerID:          p.id,
		UserID:          p.userID,
		HasVideo:        resp.Participant.HasVideo,
		HasPresentation: true,
	})
	return resp, nil
}

// LeavePresentation stops a peer's active screen-share/presentation stream and frees its video quota slot.
func (e *Engine) LeavePresentation(roomID, peerID string) (*LeavePresentationResponse, error) {
	peerID = strings.TrimSpace(peerID)
	if peerID == "" {
		return nil, wrapSFUError(ErrInvalidPayload, "peer_id is required")
	}
	r, err := e.lookupRoom(roomID)
	if err != nil {
		return nil, err
	}

	var presPC *webrtc.PeerConnection
	var presPubs []*publishedTrack

	r.mu.Lock()
	p, ok := r.peers[peerID]
	if !ok {
		r.mu.Unlock()
		return nil, wrapSFUError(ErrPeerNotFound, "peer %q not found in room %q", peerID, roomID)
	}
	p.mu.Lock()
	presPC = p.presentationPC
	p.presentationPC = nil
	p.presentationGen++
	p.pendingPresReserves = 0
	p.pendingPresPrevSSRCs = nil
	p.pendingPresPrevGroups = nil
	p.setHasPresentationLocked(false)
	p.presentationStopped.Store(true)
	p.presentationSSRCs = nil
	p.presentationSSRCGroups = nil
	for key, pub := range p.published {
		if pub.isPresentation {
			pub.detachedForDisallow.Store(true)
			presPubs = append(presPubs, pub)
			delete(p.published, key)
		}
	}
	p.mu.Unlock()
	sendersToRemove := e.detachPublishedTracksLocked(r, presPubs)
	r.mu.Unlock()

	e.executeSenderRemovals(r.id, sendersToRemove)
	if presPC != nil {
		_ = presPC.Close()
	}

	ps := p.snapshot()
	e.emitEvent(PeerEvent{
		Type:            "presentation_left",
		RoomID:          r.id,
		PeerID:          p.id,
		UserID:          p.userID,
		HasVideo:        ps.HasVideo,
		HasPresentation: false,
	})

	return &LeavePresentationResponse{
		RoomID:      r.id,
		PeerID:      p.id,
		Active:      false,
		Participant: ps,
	}, nil
}

// LeavePeer removes a participant from a room, detaches subscriptions, and closes its PeerConnections.
func (e *Engine) LeavePeer(roomID, peerID string) (*LeavePeerResponse, error) {
	peerID = strings.TrimSpace(peerID)
	if peerID == "" {
		return nil, wrapSFUError(ErrInvalidPayload, "peer_id is required")
	}
	r, err := e.lookupRoom(roomID)
	if err != nil {
		return nil, err
	}

	removed, remaining := e.removePeerFromRoom(r, peerID, "left")
	if !removed {
		return nil, wrapSFUError(ErrPeerNotFound, "peer %q not found in room %q", peerID, roomID)
	}
	return &LeavePeerResponse{
		RoomID:    r.id,
		PeerID:    peerID,
		Left:      true,
		Remaining: remaining,
	}, nil
}

type senderRemoval struct {
	pc     *webrtc.PeerConnection
	sender *webrtc.RTPSender
	peerID string
	userID string
}

func stopAndRemoveSender(pc *webrtc.PeerConnection, sender *webrtc.RTPSender) {
	if sender == nil {
		return
	}
	if pc != nil {
		_ = pc.RemoveTrack(sender)
	}
	_ = sender.Stop() // idempotent; unblocks RTPSender.Read even when pc already closed and RemoveTrack returns ErrConnectionClosed
}

func (e *Engine) executeSenderRemovals(roomID string, removals []senderRemoval) {
	if len(removals) == 0 {
		return
	}
	var notified map[string]struct{}
	for _, rem := range removals {
		stopAndRemoveSender(rem.pc, rem.sender)
		if rem.peerID == "" {
			continue
		}
		if notified == nil {
			notified = make(map[string]struct{}, len(removals))
		}
		if _, dup := notified[rem.peerID]; dup {
			continue
		}
		notified[rem.peerID] = struct{}{}
		e.emitEvent(PeerEvent{
			Type:   "renegotiation_needed",
			RoomID: roomID,
			PeerID: rem.peerID,
			UserID: rem.userID,
			Reason: "track_removed",
		})
	}
}

func (e *Engine) removePeerFromRoom(r *room, peerID, reason string) (bool, int) {
	return e.removePeerFromRoomIfSame(r, peerID, nil, reason)
}

func (e *Engine) removePeerFromRoomIfSame(r *room, peerID string, expected *peer, reason string) (bool, int) {
	var target *peer
	var sendersToRemove []senderRemoval
	remaining := 0

	r.mu.Lock()
	p, ok := r.peers[peerID]
	if ok && (expected == nil || p == expected) {
		target = p
		delete(r.peers, peerID)
		sendersToRemove = e.detachPeerLocked(r, p)
	} else {
		ok = false
	}
	remaining = len(r.peers)
	r.mu.Unlock()

	if !ok {
		if expected != nil {
			// Idempotently close expected's PCs (safe no-op if already closed by replacement or closeRoom).
			e.closePeerConnections(expected)
		}
		return false, remaining
	}

	e.executeSenderRemovals(r.id, sendersToRemove)
	e.closePeerConnections(target)

	evType := "left"
	if reason == "disconnect_timeout" {
		evType = "disconnected"
	}
	if reason != "join_failed" {
		e.emitEvent(PeerEvent{
			Type:   evType,
			RoomID: r.id,
			PeerID: target.id,
			UserID: target.userID,
			Reason: reason,
		})
	}
	return true, remaining
}

func (e *Engine) detachPeerLocked(r *room, target *peer) []senderRemoval {
	// 1. Mark target.closed = true and collect target's published tracks FIRST under r.mu -> target.mu.
	//    Because every pub.addSubscriber(target.id, ...) holds target.mu and aborts when target.closed
	//    is true, marking target.closed before scanning other peers mathematically guarantees Step 2
	//    removes 100% of target's subscriptions with zero dead subscriber leaks while strictly
	//    preserving the r.mu -> peer.mu -> pub.mu lock hierarchy.
	target.mu.Lock()
	target.closed = true
	pubs := make([]*publishedTrack, 0, len(target.published))
	for k, pub := range target.published {
		pubs = append(pubs, pub)
		delete(target.published, k)
	}
	target.subs = make(map[string]*subSlot)
	target.mu.Unlock()

	// 2. Remove target as a subscriber from every other peer's published tracks.
	for _, other := range r.peers {
		if other.id == target.id {
			continue
		}
		other.mu.Lock()
		for _, pub := range other.published {
			pub.removeSubscriber(target.id)
		}
		other.mu.Unlock()
	}

	// 3. Detach all tracks published by target from all subscribers.
	return e.detachPublishedTracksLocked(r, pubs)
}

func (e *Engine) detachPublishedTracksLocked(r *room, pubs []*publishedTrack) []senderRemoval {
	var removals []senderRemoval
	for _, pub := range pubs {
		pub.mu.Lock()
		pub.closed = true
		subs := pub.subscribers
		pub.subscribers = make(map[string]*subSlot)
		pub.mu.Unlock()

		for subPeerID, slot := range subs {
			subPeer, ok := r.peers[subPeerID]
			if !ok {
				continue
			}
			subPeer.mu.Lock()
			delete(subPeer.subs, pub.key)
			slot.mu.Lock()
			if slot.isStandby {
				// Release standby slot back to idle pool if it was bound exclusively to this pub.
				if slot.boundPubKey == pub.key {
					slot.boundPubKey = ""
					slot.boundPub = nil
					slot.outboundSSRC = 0
					slot.codecMime = ""
				}
			} else if subPeer.pc != nil && slot.sender != nil {
				removals = append(removals, senderRemoval{
					pc:     subPeer.pc,
					sender: slot.sender,
					peerID: subPeer.id,
					userID: subPeer.userID,
				})
				subPeer.needsRenegotiation = true
			}
			slot.mu.Unlock()
			subPeer.mu.Unlock()
		}
	}
	return removals
}

func isPeerClosed(p *peer) bool {
	if p == nil {
		return true
	}
	p.mu.Lock()
	closed := p.closed
	p.mu.Unlock()
	return closed
}

func (e *Engine) closePeerConnections(p *peer) {
	p.mu.Lock()
	p.closed = true
	pc := p.pc
	presPC := p.presentationPC
	p.pc = nil
	p.presentationPC = nil
	p.mu.Unlock()

	if pc != nil {
		_ = pc.Close()
	}
	if presPC != nil {
		_ = presPC.Close()
	}
}

func (e *Engine) wirePeerConnectionHandlers(r *room, p *peer, pc *webrtc.PeerConnection, isPresentation bool) {
	pc.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		if isPresentation {
			return
		}
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			return
		}
		p.connectionState = state.String()
		switch state {
		case webrtc.PeerConnectionStateConnected:
			p.disconnectedSince = time.Time{}
			p.lastActiveUnix.Store(time.Now().Unix())
		case webrtc.PeerConnectionStateDisconnected, webrtc.PeerConnectionStateFailed, webrtc.PeerConnectionStateClosed:
			if p.disconnectedSince.IsZero() {
				p.disconnectedSince = time.Now()
			}
		}
		p.mu.Unlock()
	})

	pc.OnTrack(func(remote *webrtc.TrackRemote, receiver *webrtc.RTPReceiver) {
		e.handleIncomingTrack(r, p, pc, remote, receiver, isPresentation)
	})
}

func looksLikePresentationTrack(streamID, trackID string) bool {
	combined := strings.ToLower(streamID + " " + trackID)
	return strings.Contains(combined, "screen") ||
		strings.Contains(combined, "presentation") ||
		strings.Contains(combined, "-scr") ||
		strings.HasSuffix(combined, "scr")
}

func ssrcInAdvertised(ssrc uint32, groups []TGSSRCGroup, flat []uint32) bool {
	if ssrc == 0 {
		return false
	}
	if containsSSRC(flat, ssrc) {
		return true
	}
	for _, g := range groups {
		if containsSSRC(g.Sources, ssrc) {
			return true
		}
	}
	return false
}

func firstAdvertisedSSRC(groups []TGSSRCGroup, flat []uint32) uint32 {
	for _, s := range flat {
		if s != 0 {
			return s
		}
	}
	for _, g := range groups {
		for _, s := range g.Sources {
			if s != 0 {
				return s
			}
		}
	}
	return 0
}

func (e *Engine) handleIncomingTrack(r *room, p *peer, pc *webrtc.PeerConnection, remote *webrtc.TrackRemote, receiver *webrtc.RTPReceiver, isPresentation bool) {
	// Extract sender's negotiated RTP header extension IDs for cross-PeerConnection stripping & remapping.
	var srcAudioLevelExtID, srcVideoOrientExtID uint8
	if receiver != nil {
		srcAudioLevelExtID, srcVideoOrientExtID = extractNegotiatedExtIDs(receiver.GetParameters().HeaderExtensions)
	}

	pub, otherPeers, waitPres, needsDrain, overQuota := e.admitIncomingTrack(
		r, p, pc, remote, receiver, isPresentation, srcAudioLevelExtID, srcVideoOrientExtID, true,
	)
	if needsDrain {
		// BUG-I4-2 / BUG-I5-A: Do NOT return without reading remote.ReadRTP(), because Pion only fires OnTrack once
		// per SSRC. Drain and discard packets while disallowed or over maxVideo quota (0 quota, 0 VideoPackets,
		// 0 forwarding) and re-run full admission on each packet once permitted / a video slot opens.
		e.spawnTracked(func() {
			e.runVideoTrackLoop(r, p, pc, remote, receiver, isPresentation, srcAudioLevelExtID, srcVideoOrientExtID, nil, waitPres, overQuota)
		})
		return
	}
	if pub == nil {
		return
	}

	for _, other := range otherPeers {
		e.attachPublishedTrackToPeer(r, other, pub)
	}

	if pub.kind == webrtc.RTPCodecTypeVideo {
		sendRTCPPLI(pub)
		e.spawnTracked(func() {
			e.runVideoTrackLoop(r, p, pc, remote, receiver, isPresentation, srcAudioLevelExtID, srcVideoOrientExtID, pub, false, false)
		})
		return
	}

	e.spawnTracked(func() {
		e.readTrackLoop(r, p, pub, srcAudioLevelExtID)
	})
}

func (e *Engine) admitIncomingTrack(
	r *room,
	p *peer,
	pc *webrtc.PeerConnection,
	remote *webrtc.TrackRemote,
	receiver *webrtc.RTPReceiver,
	isPresentation bool,
	srcAudioLevelExtID uint8,
	srcVideoOrientExtID uint8,
	logOverQuota bool,
) (pub *publishedTrack, otherPeers []*peer, waitPres bool, needsDrain bool, overQuota bool) {
	kind := remote.Kind()
	codec := remote.Codec().RTPCodecCapability
	ssrc := uint32(remote.SSRC())
	pubKey := fmt.Sprintf("%s:%s:%s:%s:%d", p.id, kind.String(), remote.StreamID(), remote.ID(), ssrc)

	// Single r.mu -> p.mu critical section covering SDP video track classification, duplicate/3rd-track
	// suppression, DisallowVideo/DisallowPresentation enforcement, maxVideo=9 quota, deterministic
	// outbound SSRC assignment, and p.published insertion (eliminating races between concurrent OnTrack callbacks).
	r.mu.Lock()
	p.mu.Lock()
	if r.closed || p.closed || r.peers[p.id] != p || (pc != p.pc && pc != p.presentationPC) {
		p.mu.Unlock()
		r.mu.Unlock()
		return nil, nil, false, false, false
	}

	if kind == webrtc.RTPCodecTypeVideo {
		// Unconditionally scan existing live video tracks on this peer (ignoring same-track simulcast RIDs
		// and stale tracks from an already-superseded presentationPC) so a 2nd non-"screen" UUID track
		// (e.g. Chrome getDisplayMedia()) can NEVER bypass DisallowPresentation=true or maxVideo=9.
		remoteRID := remote.RID()
		remoteID := remote.ID()
		hasExistingCam := false
		hasExistingPres := false
		for _, existing := range p.published {
			if existing.kind != webrtc.RTPCodecTypeVideo {
				continue
			}
			if existing.pc != p.pc && existing.pc != p.presentationPC {
				continue
			}
			if remoteRID != "" && existing.remote != nil && existing.remote.ID() == remoteID {
				continue
			}
			if existing.isPresentation {
				hasExistingPres = true
			} else {
				hasExistingCam = true
			}
		}

		// For Web A SDP peers sending both camera and screen-share over one PeerConnection,
		// classify screen-share / 2nd video tracks as presentation unconditionally (no p.hasPresentation gate).
		if !isPresentation && p.mode == PeerModeSDP {
			if looksLikePresentationTrack(remote.StreamID(), remoteID) || (p.hasPresentation && !p.hasVideo && !hasExistingPres) || hasExistingCam {
				isPresentation = true
			}
		}

		// Cap each peer to at most 1 camera + 1 presentation video stream (excluding simulcast RIDs of the same track).
		if isPresentation && hasExistingPres {
			p.mu.Unlock()
			r.mu.Unlock()
			e.cfg.Logger.Printf("sfu: dropping duplicate/3rd+ presentation video track peer=%s room=%s track=%s", p.id, r.id, remoteID)
			return nil, nil, false, false, false
		}

		if (!isPresentation && (p.disallowVideo.Load() || p.videoStopped.Load())) ||
			(isPresentation && (p.disallowPresentation.Load() || p.presentationStopped.Load())) {
			p.mu.Unlock()
			r.mu.Unlock()
			e.cfg.Logger.Printf("sfu: draining disallowed/stopped video/presentation track peer=%s room=%s presentation=%v", p.id, r.id, isPresentation)
			return nil, nil, isPresentation, true, false
		}

		alreadyVideo := p.hasVideo
		alreadyPres := p.hasPresentation
		needQuota := (!isPresentation && !alreadyVideo) || (isPresentation && !alreadyPres)
		if needQuota {
			p.mu.Unlock()
			current := r.countVideoStreamsLocked(p.id)
			if alreadyVideo {
				current++
			}
			if alreadyPres {
				current++
			}
			if current+1 > r.maxVideo {
				r.mu.Unlock()
				if logOverQuota {
					e.cfg.Logger.Printf("sfu: draining over-quota video/presentation track peer=%s room=%s presentation=%v", p.id, r.id, isPresentation)
				}
				return nil, nil, isPresentation, true, true
			}
			p.mu.Lock()
			if p.closed || (pc != p.pc && pc != p.presentationPC) {
				p.mu.Unlock()
				r.mu.Unlock()
				return nil, nil, false, false, false
			}
			if isPresentation {
				p.setHasPresentationLocked(true)
				p.pendingPresReserves = 0
				p.pendingPresPrevSSRCs = nil
				p.pendingPresPrevGroups = nil
				p.presentationGen++
			} else {
				p.setHasVideoLocked(true)
				p.pendingVideoReserves = 0
				p.pendingVideoPrevSSRCs = nil
				p.pendingVideoPrevGroups = nil
				p.videoGen++
			}
		}
	}
	var outboundSSRC uint32
	switch {
	case kind == webrtc.RTPCodecTypeAudio && isPresentation:
		// Allocate a distinct room-unique SSRC for presentation/screen-share system audio so it NEVER collides
		// with the peer's main microphone outboundAudioSSRC on the same SRTP session.
		forbidden := make([]uint32, 0, 2+len(p.videoSSRCs)+len(p.presentationSSRCs))
		forbidden = append(forbidden, p.audioSSRC, p.outboundAudioSSRC)
		forbidden = append(forbidden, p.videoSSRCs...)
		forbidden = append(forbidden, p.presentationSSRCs...)
		p.mu.Unlock()
		alloc := r.allocateUniqueSSRCLocked(ssrc, p.id, p.id, "scr-aud", forbidden...)
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			r.mu.Unlock()
			return nil, nil, false, false, false
		}
		outboundSSRC = alloc
	case kind == webrtc.RTPCodecTypeAudio:
		if p.audioSSRC == 0 {
			p.audioSSRC = ssrc
		}
		if p.outboundAudioSSRC == 0 {
			p.mu.Unlock()
			alloc := r.allocateUniqueSSRCLocked(ssrc, p.id, p.id, "aud")
			p.mu.Lock()
			if p.closed {
				p.mu.Unlock()
				r.mu.Unlock()
				return nil, nil, false, false, false
			}
			if p.outboundAudioSSRC == 0 {
				p.outboundAudioSSRC = alloc
			}
		}
		outboundSSRC = p.outboundAudioSSRC
	case kind == webrtc.RTPCodecTypeVideo && isPresentation:
		// Check pre-advertised presentation SSRCs/groups BEFORE mutating so wire RTP SSRC strictly
		// matches MTProto Presentation.SourceGroups!
		if len(p.presentationSSRCs) > 0 || len(p.presentationSSRCGroups) > 0 {
			if ssrc != 0 && ssrc != p.audioSSRC && ssrc != p.outboundAudioSSRC &&
				ssrcInAdvertised(ssrc, p.presentationSSRCGroups, p.presentationSSRCs) {
				outboundSSRC = ssrc
			} else {
				outboundSSRC = firstAdvertisedSSRC(p.presentationSSRCGroups, p.presentationSSRCs)
			}
		} else {
			pref := ssrc
			if pref == p.audioSSRC || pref == p.outboundAudioSSRC {
				pref = 0
			}
			forbidden := append([]uint32{p.audioSSRC, p.outboundAudioSSRC}, p.videoSSRCs...)
			p.mu.Unlock()
			alloc := r.allocateUniqueSSRCLocked(pref, p.id, p.id, "scr", forbidden...)
			p.mu.Lock()
			if p.closed {
				p.mu.Unlock()
				r.mu.Unlock()
				return nil, nil, false, false, false
			}
			if len(p.presentationSSRCs) == 0 && len(p.presentationSSRCGroups) == 0 {
				p.presentationSSRCs = []uint32{alloc}
				p.presentationSSRCGroups = []TGSSRCGroup{{Semantics: "SIM", Sources: []uint32{alloc}}}
				outboundSSRC = alloc
			} else if ssrc != 0 && ssrc != p.audioSSRC && ssrc != p.outboundAudioSSRC &&
				ssrcInAdvertised(ssrc, p.presentationSSRCGroups, p.presentationSSRCs) {
				outboundSSRC = ssrc
			} else {
				outboundSSRC = firstAdvertisedSSRC(p.presentationSSRCGroups, p.presentationSSRCs)
			}
		}
	case kind == webrtc.RTPCodecTypeVideo:
		// Check pre-advertised camera video SSRCs/groups BEFORE mutating so wire RTP SSRC strictly
		// matches MTProto Video.SourceGroups!
		if len(p.videoSSRCs) > 0 || len(p.videoSSRCGroups) > 0 {
			if ssrc != 0 && ssrc != p.audioSSRC && ssrc != p.outboundAudioSSRC &&
				ssrcInAdvertised(ssrc, p.videoSSRCGroups, p.videoSSRCs) {
				outboundSSRC = ssrc
			} else {
				outboundSSRC = firstAdvertisedSSRC(p.videoSSRCGroups, p.videoSSRCs)
			}
		} else {
			pref := ssrc
			if pref == p.audioSSRC || pref == p.outboundAudioSSRC {
				pref = 0
			}
			forbidden := append([]uint32{p.audioSSRC, p.outboundAudioSSRC}, p.presentationSSRCs...)
			p.mu.Unlock()
			alloc := r.allocateUniqueSSRCLocked(pref, p.id, p.id, "cam", forbidden...)
			p.mu.Lock()
			if p.closed {
				p.mu.Unlock()
				r.mu.Unlock()
				return nil, nil, false, false, false
			}
			if len(p.videoSSRCs) == 0 && len(p.videoSSRCGroups) == 0 {
				p.videoSSRCs = []uint32{alloc}
				p.videoSSRCGroups = []TGSSRCGroup{{Semantics: "SIM", Sources: []uint32{alloc}}}
				outboundSSRC = alloc
			} else if ssrc != 0 && ssrc != p.audioSSRC && ssrc != p.outboundAudioSSRC &&
				ssrcInAdvertised(ssrc, p.videoSSRCGroups, p.videoSSRCs) {
				outboundSSRC = ssrc
			} else {
				outboundSSRC = firstAdvertisedSSRC(p.videoSSRCGroups, p.videoSSRCs)
			}
		}
	}

	pub = &publishedTrack{
		key:                   pubKey,
		publisherID:           p.id,
		publisherUserID:       p.userID,
		kind:                  kind,
		isPresentation:        isPresentation,
		codec:                 codec,
		ssrc:                  ssrc,
		outboundSSRC:          outboundSSRC,
		audioLevelExtID:       srcAudioLevelExtID,
		videoOrientationExtID: srcVideoOrientExtID,
		remote:                remote,
		pc:                    pc,
		subscribers:           make(map[string]*subSlot),
	}
	p.published[pub.key] = pub
	p.mu.Unlock()

	otherPeers = make([]*peer, 0, len(r.peers))
	for id, other := range r.peers {
		if id != p.id {
			otherPeers = append(otherPeers, other)
		}
	}
	r.mu.Unlock()
	return pub, otherPeers, false, false, false
}

func (e *Engine) runVideoTrackLoop(
	r *room,
	p *peer,
	pc *webrtc.PeerConnection,
	remote *webrtc.TrackRemote,
	receiver *webrtc.RTPReceiver,
	initialIsPres bool,
	srcAudioLevelExtID uint8,
	srcVideoOrientExtID uint8,
	pub *publishedTrack,
	waitPres bool,
	initialLoggedOverQuota bool,
) {
	var pendingPkt *rtp.Packet
	loggedOverQuota := initialLoggedOverQuota
	for {
		if pub != nil {
			reDrain, nextWaitPres, nextPkt := e.readVideoTrackLoop(r, p, pub, pendingPkt)
			pendingPkt = nil
			pub = nil
			if !reDrain {
				return
			}
			waitPres = nextWaitPres
			pendingPkt = nextPkt
			loggedOverQuota = false
		}

		// Drain and discard RTP packets while disallowed or over maxVideo quota without consuming quota,
		// mutating SSRCs, incrementing VideoPackets, or forwarding. Exits cleanly on EOF/error/room/peer/pc close.
		var pkt *rtp.Packet
		if pendingPkt != nil {
			pkt = pendingPkt
			pendingPkt = nil
		} else {
			var err error
			pkt, _, err = remote.ReadRTP()
			if err != nil {
				return
			}
		}

		r.mu.RLock()
		rClosed := r.closed || r.peers[p.id] != p
		r.mu.RUnlock()
		if rClosed {
			return
		}
		p.mu.Lock()
		inactive := p.closed || (pc != p.pc && pc != p.presentationPC)
		p.mu.Unlock()
		if inactive {
			return
		}

		if (!waitPres && (p.disallowVideo.Load() || p.videoStopped.Load())) ||
			(waitPres && (p.disallowPresentation.Load() || p.presentationStopped.Load())) {
			loggedOverQuota = false
			continue
		}

		// Disallow is false: re-run full admission path under r.mu -> p.mu and forward this packet once admitted.
		admittedPub, otherPeers, nextWaitPres, needsDrain, overQuota := e.admitIncomingTrack(
			r, p, pc, remote, receiver, initialIsPres, srcAudioLevelExtID, srcVideoOrientExtID, !loggedOverQuota,
		)
		if needsDrain {
			waitPres = nextWaitPres
			loggedOverQuota = overQuota
			continue
		}
		if admittedPub == nil {
			return
		}
		loggedOverQuota = false
		for _, other := range otherPeers {
			e.attachPublishedTrackToPeer(r, other, admittedPub)
		}
		sendRTCPPLI(admittedPub)
		pub = admittedPub
		pendingPkt = pkt
	}
}

func (e *Engine) readVideoTrackLoop(r *room, publisher *peer, pub *publishedTrack, firstPkt *rtp.Packet) (reDrain bool, waitPres bool, pendingPkt *rtp.Packet) {
	defer func() {
		r.mu.Lock()
		publisher.mu.Lock()
		if publisher.published[pub.key] == pub {
			delete(publisher.published, pub.key)
		}
		publisher.mu.Unlock()
		removals := e.detachPublishedTracksLocked(r, []*publishedTrack{pub})
		r.mu.Unlock()
		e.executeSenderRemovals(r.id, removals)
	}()

	for {
		var pkt *rtp.Packet
		if firstPkt != nil {
			pkt = firstPkt
			firstPkt = nil
		} else {
			var err error
			pkt, _, err = pub.remote.ReadRTP()
			if err != nil {
				return false, false, nil
			}
		}

		videoBlocked := !pub.isPresentation && (publisher.disallowVideo.Load() || publisher.videoStopped.Load() || !publisher.hasVideoActive.Load())
		presBlocked := pub.isPresentation && (publisher.disallowPresentation.Load() || publisher.presentationStopped.Load() || !publisher.hasPresentationActive.Load())
		if pub.detachedForDisallow.Load() {
			if videoBlocked || presBlocked {
				return true, pub.isPresentation, nil
			}
			return true, pub.isPresentation, pkt
		}

		if videoBlocked || presBlocked {
			continue
		}

		publisher.videoPackets.Add(1)
		publisher.lastActiveUnix.Store(time.Now().Unix())
		pub.fanOut(pkt)
	}
}

func (e *Engine) attachPublishedTrackToPeer(r *room, subPeer *peer, pub *publishedTrack) bool {
	subPeer.mu.Lock()
	if subPeer.closed || subPeer.pc == nil {
		subPeer.mu.Unlock()
		return false
	}
	if _, already := subPeer.subs[pub.key]; already {
		subPeer.mu.Unlock()
		return true
	}

	// 1. Claim an unclaimed pre-negotiated standby slot (zero-renegotiation fast path,
	//    guaranteed exclusive 1-publisher-per-slot with zero Opus multiplexing!).
	var standbyList []*subSlot
	if pub.kind == webrtc.RTPCodecTypeAudio {
		standbyList = subPeer.standbyAudio
	} else if pub.kind == webrtc.RTPCodecTypeVideo {
		standbyList = subPeer.standbyVideo
	}
	for _, slot := range standbyList {
		slot.mu.Lock()
		free := slot.boundPubKey == "" && slot.boundPub == nil
		codecMatches := false
		if slot.tgTrack != nil {
			// tgDynamicSSRCTrack supports all pinned codecs negotiated for its kind (Opus 111; VP8 100 / VP9 102 / H264 104).
			codecMatches = slot.kind == pub.kind
		} else if slot.staticTrack != nil {
			codecMatches = strings.EqualFold(slot.staticTrack.Codec().MimeType, pub.codec.MimeType)
		}
		if free && codecMatches {
			slot.boundPubKey = pub.key
			slot.boundPub = pub
			slot.outboundSSRC = pub.outboundSSRC
			slot.codecMime = pub.codec.MimeType
			isSDPStandby := slot.isStandby && subPeer.mode == PeerModeSDP
			slot.mu.Unlock()

			// Maintain atomic ownership under subPeer.mu (lock order: subPeer.mu -> pub.mu).
			if !pub.addSubscriber(subPeer.id, slot) {
				slot.mu.Lock()
				if slot.boundPub == pub {
					slot.boundPubKey = ""
					slot.boundPub = nil
					slot.outboundSSRC = 0
					slot.codecMime = ""
				}
				slot.mu.Unlock()
				subPeer.mu.Unlock()
				return false
			}
			subPeer.subs[pub.key] = slot
			var emitReneg bool
			var userID string
			if isSDPStandby {
				// Early-joining Web A peer gets immediate RTP on standby AND renegotiation signal
				// so RenegotiateSDPPeer upgrades the opaque "room-..." slot to deterministic fdb-u-<uid>-{aud,cam,scr}.
				subPeer.needsRenegotiation = true
				emitReneg = true
				userID = subPeer.userID
			}
			subPeer.mu.Unlock()
			if emitReneg {
				e.emitEvent(PeerEvent{
					Type:   "renegotiation_needed",
					RoomID: r.id,
					PeerID: subPeer.id,
					UserID: userID,
					Reason: "standby_upgrade",
				})
			}
			return true
		}
		slot.mu.Unlock()
	}

	// 2. For Telegram tgcalls peers when all pre-allocated audio slots are full (>8 simultaneous tracks),
	//    reclaim an idle/silent publisher's slot exclusively rather than ever multiplexing two Opus streams.
	if subPeer.mode == PeerModeTelegram && pub.kind == webrtc.RTPCodecTypeAudio && len(subPeer.standbyAudio) > 0 {
		for attempt := 0; attempt < 3; attempt++ {
			if attempt > 0 {
				subPeer.mu.Lock()
				if subPeer.closed || subPeer.pc == nil {
					subPeer.mu.Unlock()
					return false
				}
				if _, already := subPeer.subs[pub.key]; already {
					subPeer.mu.Unlock()
					return true
				}
				// Claim any slot freed during a retry window before scanning for victims.
				for _, slot := range subPeer.standbyAudio {
					slot.mu.Lock()
					if slot.boundPubKey == "" && slot.boundPub == nil {
						slot.boundPubKey = pub.key
						slot.boundPub = pub
						slot.outboundSSRC = pub.outboundSSRC
						slot.codecMime = pub.codec.MimeType
						slot.mu.Unlock()
						if !pub.addSubscriber(subPeer.id, slot) {
							slot.mu.Lock()
							if slot.boundPub == pub {
								slot.boundPubKey = ""
								slot.boundPub = nil
								slot.outboundSSRC = 0
								slot.codecMime = ""
							}
							slot.mu.Unlock()
							subPeer.mu.Unlock()
							return false
						}
						subPeer.subs[pub.key] = slot
						subPeer.mu.Unlock()
						return true
					}
					slot.mu.Unlock()
				}
			}

			type candidate struct {
				slot   *subSlot
				oldPub *publishedTrack
				pubID  string
			}
			cands := make([]candidate, 0, len(subPeer.standbyAudio))
			for _, slot := range subPeer.standbyAudio {
				slot.mu.Lock()
				if slot.boundPub != nil && slot.boundPubKey != "" {
					cands = append(cands, candidate{slot: slot, oldPub: slot.boundPub, pubID: slot.boundPub.publisherID})
				}
				slot.mu.Unlock()
			}
			subPeer.mu.Unlock()

			var victim *candidate
			var victimLastActive int64
			r.mu.RLock()
			for i := range cands {
				owner := r.peers[cands[i].pubID]
				if owner == nil || owner.muted.Load() || !owner.speaking.Load() {
					var la int64
					if owner != nil {
						la = owner.lastActiveUnix.Load()
					}
					if victim == nil || la < victimLastActive {
						v := cands[i]
						victim = &v
						victimLastActive = la
					}
				}
			}
			r.mu.RUnlock()

			if victim == nil {
				// All pre-allocated Telegram audio slots are currently held by active speakers; do not corrupt Opus state.
				return false
			}

			subPeer.mu.Lock()
			if subPeer.closed || subPeer.pc == nil {
				subPeer.mu.Unlock()
				return false
			}
			if _, already := subPeer.subs[pub.key]; already {
				subPeer.mu.Unlock()
				return true
			}
			victim.slot.mu.Lock()
			if victim.slot.boundPub != victim.oldPub || victim.slot.boundPubKey != victim.oldPub.key {
				// Another concurrent reclaimer already claimed or freed this slot; retry without evicting a fresh active speaker.
				victim.slot.mu.Unlock()
				subPeer.mu.Unlock()
				continue
			}
			prevPub := victim.slot.boundPub
			prevKey := victim.slot.boundPubKey
			victim.slot.boundPubKey = pub.key
			victim.slot.boundPub = pub
			victim.slot.outboundSSRC = pub.outboundSSRC
			victim.slot.codecMime = pub.codec.MimeType
			victim.slot.mu.Unlock()

			// Atomically detach prevPub and attach pub while holding subPeer.mu (lock order: subPeer.mu -> pub.mu).
			if prevKey != "" {
				delete(subPeer.subs, prevKey)
			}
			if prevPub != nil {
				prevPub.removeSubscriber(subPeer.id)
			}
			if !pub.addSubscriber(subPeer.id, victim.slot) {
				victim.slot.mu.Lock()
				if victim.slot.boundPub == pub {
					victim.slot.boundPubKey = ""
					victim.slot.boundPub = nil
					victim.slot.outboundSSRC = 0
					victim.slot.codecMime = ""
				}
				victim.slot.mu.Unlock()
				subPeer.mu.Unlock()
				return false
			}
			subPeer.subs[pub.key] = victim.slot
			subPeer.mu.Unlock()
			return true
		}
		return false
	}

	if subPeer.mode == PeerModeTelegram {
		// Telegram clients do not perform SDP renegotiation; wait until a pre-allocated slot frees up.
		subPeer.mu.Unlock()
		return false
	}

	pc := subPeer.pc
	subPeer.mu.Unlock()

	// 3. For Web A / SDP peers: dynamically attach a new TrackLocalStaticRTP with deterministic
	//    Web A stream ID `fdb-u-<uid>-{aud,cam,scr}` and signal renegotiation.
	streamID := formatWebTrackStreamID(pub.publisherUID(), pub.kind, pub.isPresentation)
	trackID := formatWebTrackID(pub.publisherUID(), pub.kind, pub.isPresentation, pub.outboundSSRC)
	slot, err := e.createAndAddTrack(pc, subPeer.id, pub.codec, streamID, trackID, false)
	if err != nil {
		return false
	}
	slot.boundPubKey = pub.key
	slot.boundPub = pub
	slot.outboundSSRC = pub.outboundSSRC
	slot.codecMime = pub.codec.MimeType

	subPeer.mu.Lock()
	if subPeer.closed {
		subPeer.mu.Unlock()
		stopAndRemoveSender(pc, slot.sender)
		return false
	}
	if _, already := subPeer.subs[pub.key]; already {
		subPeer.mu.Unlock()
		stopAndRemoveSender(pc, slot.sender)
		return true
	}
	if !pub.addSubscriber(subPeer.id, slot) {
		subPeer.mu.Unlock()
		stopAndRemoveSender(pc, slot.sender)
		return false
	}
	subPeer.subs[pub.key] = slot
	subPeer.needsRenegotiation = true
	userID := subPeer.userID
	subPeer.mu.Unlock()

	e.emitEvent(PeerEvent{
		Type:   "renegotiation_needed",
		RoomID: r.id,
		PeerID: subPeer.id,
		UserID: userID,
		Reason: "track_added",
	})
	return true
}

func (e *Engine) createAndAddTrack(pc *webrtc.PeerConnection, subscriberID string, codec webrtc.RTPCodecCapability, streamID, trackID string, isStandby bool) (*subSlot, error) {
	safeStreamID := sanitizeTrackToken(streamID, "sfu-stream")
	safeTrackID := sanitizeTrackToken(trackID, "sfu-track")
	localTrack, err := newSDPRTPTrack(codec, safeTrackID, safeStreamID)
	if err != nil {
		return nil, err
	}
	sender, err := pc.AddTrack(localTrack)
	if err != nil {
		return nil, err
	}
	if pc.ConnectionState() == webrtc.PeerConnectionStateClosed || pc.SignalingState() == webrtc.SignalingStateClosed {
		_ = sender.Stop()
		return nil, webrtc.ErrConnectionClosed
	}

	// Drain RTCP feedback from the sender so NACK/PLI/REMB interceptors never stall.
	if !e.spawnTracked(func() {
		buf := make([]byte, 1500)
		for {
			if _, _, err := sender.Read(buf); err != nil {
				return
			}
		}
	}) {
		stopAndRemoveSender(pc, sender)
		return nil, ErrEngineClosed
	}

	kind := webrtc.RTPCodecTypeAudio
	if strings.HasPrefix(strings.ToLower(codec.MimeType), "video/") {
		kind = webrtc.RTPCodecTypeVideo
	}
	return &subSlot{
		subscriberID: subscriberID,
		staticTrack:  localTrack,
		sender:       sender,
		kind:         kind,
		isStandby:    isStandby,
	}, nil
}

func (e *Engine) createAndAddTelegramTrack(pc *webrtc.PeerConnection, subscriberID string, codec webrtc.RTPCodecCapability, streamID, trackID string, isStandby bool) (*subSlot, error) {
	safeStreamID := sanitizeTrackToken(streamID, "tg-stream")
	safeTrackID := sanitizeTrackToken(trackID, "tg-track")
	localTrack := newTGDynamicSSRCTrack(codec, safeTrackID, safeStreamID)
	sender, err := pc.AddTrack(localTrack)
	if err != nil {
		return nil, err
	}
	if pc.ConnectionState() == webrtc.PeerConnectionStateClosed || pc.SignalingState() == webrtc.SignalingStateClosed {
		_ = sender.Stop()
		return nil, webrtc.ErrConnectionClosed
	}

	if !e.spawnTracked(func() {
		buf := make([]byte, 1500)
		for {
			if _, _, err := sender.Read(buf); err != nil {
				return
			}
		}
	}) {
		stopAndRemoveSender(pc, sender)
		return nil, ErrEngineClosed
	}

	return &subSlot{
		subscriberID: subscriberID,
		tgTrack:      localTrack,
		sender:       sender,
		kind:         localTrack.Kind(),
		isStandby:    isStandby,
	}, nil
}

func (e *Engine) readTrackLoop(r *room, publisher *peer, pub *publishedTrack, audioLevelExtID uint8) {
	defer func() {
		// Remove ended track from publisher and subscribers cleanly.
		r.mu.Lock()
		publisher.mu.Lock()
		if publisher.published[pub.key] == pub {
			delete(publisher.published, pub.key)
		}
		publisher.mu.Unlock()
		removals := e.detachPublishedTracksLocked(r, []*publishedTrack{pub})
		r.mu.Unlock()
		e.executeSenderRemovals(r.id, removals)
	}()

	for {
		pkt, _, err := pub.remote.ReadRTP()
		if err != nil {
			if !errors.Is(err, io.EOF) {
				// Normal teardown when PeerConnection closes.
			}
			return
		}

		if pub.kind == webrtc.RTPCodecTypeAudio {
			if pub.isPresentation && (publisher.disallowPresentation.Load() || publisher.presentationStopped.Load() || !publisher.hasPresentationActive.Load()) {
				continue
			}
			// Server-side audio mute enforcement: drop audio packets at SFU level while keeping socket drained.
			if publisher.muted.Load() {
				if publisher.speaking.Swap(false) {
					e.emitEvent(PeerEvent{
						Type:     "speaking",
						RoomID:   r.id,
						PeerID:   publisher.id,
						UserID:   publisher.userID,
						Speaking: false,
					})
				}
				continue
			}

			publisher.audioPackets.Add(1)
			publisher.lastActiveUnix.Store(time.Now().Unix())
			e.updateAudioSpeakerState(r, publisher, pub, pkt, audioLevelExtID)
		} else {
			if (!pub.isPresentation && (publisher.disallowVideo.Load() || publisher.videoStopped.Load() || !publisher.hasVideoActive.Load())) ||
				(pub.isPresentation && (publisher.disallowPresentation.Load() || publisher.presentationStopped.Load() || !publisher.hasPresentationActive.Load())) {
				continue
			}
			publisher.videoPackets.Add(1)
			publisher.lastActiveUnix.Store(time.Now().Unix())
		}

		pub.fanOut(pkt)
	}
}

func (e *Engine) updateAudioSpeakerState(r *room, publisher *peer, pub *publishedTrack, pkt *rtp.Packet, audioLevelExtID uint8) {
	isVoice := false
	parsedExt := false

	if audioLevelExtID > 0 {
		if raw := pkt.GetExtension(audioLevelExtID); len(raw) > 0 {
			var ale rtp.AudioLevelExtension
			if err := ale.Unmarshal(raw); err == nil {
				parsedExt = true
				publisher.audioLevel.Store(uint32(ale.Level))
				// RFC 6464: 0 is loudest (0 dBov), 127 is digital silence.
				isVoice = ale.Voice && ale.Level < 120
			}
		}
	}
	if !parsedExt {
		// Fallback to non-DTX packet cadence when client omits ssrc-audio-level extension.
		isVoice = len(pkt.Payload) > 3
	}

	prev := publisher.speaking.Swap(isVoice)
	if prev != isVoice {
		e.emitEvent(PeerEvent{
			Type:     "speaking",
			RoomID:   r.id,
			PeerID:   publisher.id,
			UserID:   publisher.userID,
			Speaking: isVoice,
		})
		// If this speaker just became active and had been evicted from a crowded Telegram peer's slots, re-attach.
		if isVoice && pub != nil {
			r.mu.RLock()
			var tgPeers []*peer
			for id, other := range r.peers {
				if id != publisher.id && other.mode == PeerModeTelegram {
					tgPeers = append(tgPeers, other)
				}
			}
			r.mu.RUnlock()
			for _, other := range tgPeers {
				e.attachPublishedTrackToPeer(r, other, pub)
			}
		}
	}
}

func (p *publishedTrack) addSubscriber(peerID string, slot *subSlot) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return false
	}
	p.subscribers[peerID] = slot
	return true
}

func (p *publishedTrack) removeSubscriber(peerID string) {
	p.mu.Lock()
	delete(p.subscribers, peerID)
	p.mu.Unlock()
}

func (p *publishedTrack) fanOut(pkt *rtp.Packet) {
	p.mu.RLock()
	if len(p.subscribers) == 0 {
		p.mu.RUnlock()
		return
	}
	slots := make([]*subSlot, 0, len(p.subscribers))
	for _, s := range p.subscribers {
		slots = append(slots, s)
	}
	p.mu.RUnlock()

	for _, slot := range slots {
		slot.writeRTP(p, pkt)
	}
}

func sendRTCPPLI(pub *publishedTrack) {
	if pub == nil || pub.pc == nil || pub.ssrc == 0 {
		return
	}
	_ = pub.pc.WriteRTCP([]rtcp.Packet{
		&rtcp.PictureLossIndication{MediaSSRC: pub.ssrc},
	})
}

func appendUniqueSSRC(list []uint32, ssrc uint32) []uint32 {
	if ssrc == 0 {
		return list
	}
	for _, existing := range list {
		if existing == ssrc {
			return list
		}
	}
	return append(list, ssrc)
}

// formatWebTrackStreamID formats deterministic Web A stream IDs matching groupCallMesh.ts:
//   - audio:        fdb-u-<uid>-aud
//   - camera video: fdb-u-<uid>-cam
//   - screen share: fdb-u-<uid>-scr
func formatWebTrackStreamID(uid string, kind webrtc.RTPCodecType, isPresentation bool) string {
	suffix := "aud"
	if kind == webrtc.RTPCodecTypeVideo {
		if isPresentation {
			suffix = "scr"
		} else {
			suffix = "cam"
		}
	}
	cleanUID := sanitizeTrackToken(uid, "peer")
	maxUIDLen := 64 - len("fdb-u-") - 1 - len(suffix)
	if len(cleanUID) > maxUIDLen {
		cleanUID = cleanUID[:maxUIDLen]
	}
	return fmt.Sprintf("fdb-u-%s-%s", cleanUID, suffix)
}

func formatWebTrackID(uid string, kind webrtc.RTPCodecType, isPresentation bool, ssrc uint32) string {
	base := formatWebTrackStreamID(uid, kind, isPresentation)
	if ssrc == 0 {
		return base
	}
	prefix := fmt.Sprintf("t%x-", ssrc)
	if len(prefix)+len(base) <= 64 {
		return prefix + base
	}
	return base
}

func sanitizeTrackToken(raw, fallback string) string {
	var b strings.Builder
	for _, ch := range raw {
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '-' || ch == '_' {
			b.WriteRune(ch)
		} else {
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		return fallback
	}
	if len(out) > 64 {
		return out[:64]
	}
	return out
}
