package sfu

import (
	"context"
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
	muted          atomic.Bool
	speaking       atomic.Bool
	audioLevel     atomic.Uint32
	audioPackets   atomic.Uint64
	videoPackets   atomic.Uint64
	lastActiveUnix atomic.Int64

	mu                 sync.Mutex
	pc                 *webrtc.PeerConnection
	presentationPC     *webrtc.PeerConnection
	hasVideo           bool
	hasPresentation    bool
	audioSSRC          uint32
	videoSSRCs         []uint32
	presentationSSRCs  []uint32
	connectionState    string
	disconnectedSince  time.Time
	needsRenegotiation bool
	closed             bool

	standbyAudio []*subSlot
	standbyVideo []*subSlot
	published    map[string]*publishedTrack
	subs         map[string]*subSlot // pubTrack.key -> subSlot
}

type publishedTrack struct {
	key            string
	publisherID    string
	kind           webrtc.RTPCodecType
	isPresentation bool
	codec          webrtc.RTPCodecCapability
	ssrc           uint32
	remote         *webrtc.TrackRemote
	pc             *webrtc.PeerConnection

	mu          sync.RWMutex
	subscribers map[string]*subSlot // subscriber peerID -> subSlot
}

type subSlot struct {
	mu           sync.Mutex
	subscriberID string
	track        *webrtc.TrackLocalStaticRTP
	sender       *webrtc.RTPSender
	kind         webrtc.RTPCodecType
	isStandby    bool
	boundPubKey  string
	sharedTG     bool
	lastPubKey   string
	nextSeq      uint16
	lastTS       uint32
	initialized  bool
}

func (s *subSlot) writeRTP(pubKey string, pkt *rtp.Packet) {
	if s == nil || s.track == nil || pkt == nil {
		return
	}
	out := pkt.Clone()

	s.mu.Lock()
	if s.sharedTG {
		if !s.initialized {
			s.initialized = true
			s.lastPubKey = pubKey
			s.nextSeq = out.Header.SequenceNumber + 1
			s.lastTS = out.Header.Timestamp
		} else if s.lastPubKey != pubKey {
			// Smooth sequence & timestamp continuity when multiplexing speakers into one tgcalls audio m-line.
			s.lastPubKey = pubKey
			out.Header.SequenceNumber = s.nextSeq
			s.nextSeq++
			s.lastTS += 960 // 20ms @ 48kHz Opus frame step
			out.Header.Timestamp = s.lastTS
		} else {
			out.Header.SequenceNumber = s.nextSeq
			s.nextSeq++
			s.lastTS = out.Header.Timestamp
		}
	}
	s.mu.Unlock()

	_ = s.track.WriteRTP(out)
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

	// VP8 (PT 96) + RTX (PT 97).
	if err := me.RegisterCodec(webrtc.RTPCodecParameters{
		RTPCodecCapability: webrtc.RTPCodecCapability{
			MimeType:     webrtc.MimeTypeVP8,
			ClockRate:    90000,
			RTCPFeedback: videoFeedback,
		},
		PayloadType: 96,
	}, webrtc.RTPCodecTypeVideo); err != nil {
		return nil, err
	}
	if err := me.RegisterCodec(webrtc.RTPCodecParameters{
		RTPCodecCapability: webrtc.RTPCodecCapability{
			MimeType:    webrtc.MimeTypeRTX,
			ClockRate:   90000,
			SDPFmtpLine: "apt=96",
		},
		PayloadType: 97,
	}, webrtc.RTPCodecTypeVideo); err != nil {
		return nil, err
	}

	// H264 Constrained Baseline (PT 102) + RTX (PT 103).
	if err := me.RegisterCodec(webrtc.RTPCodecParameters{
		RTPCodecCapability: webrtc.RTPCodecCapability{
			MimeType:     webrtc.MimeTypeH264,
			ClockRate:    90000,
			SDPFmtpLine:  "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f",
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

	// H264 Baseline 42001f (PT 104) + RTX (PT 105) for mobile/Safari fallback.
	if err := me.RegisterCodec(webrtc.RTPCodecParameters{
		RTPCodecCapability: webrtc.RTPCodecCapability{
			MimeType:     webrtc.MimeTypeH264,
			ClockRate:    90000,
			SDPFmtpLine:  "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42001f",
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
				toEvict = append(toEvict, expiredPeer{r: r, peerID: p.id})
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
		if removed, _ := e.removePeerFromRoom(ev.r, ev.peerID, "disconnect_timeout"); removed {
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
		PeerID:             p.id,
		UserID:             p.userID,
		Mode:               p.mode,
		Muted:              p.muted.Load(),
		HasVideo:           p.hasVideo,
		HasPresentation:    p.hasPresentation,
		Speaking:           p.speaking.Load(),
		AudioLevel:         uint8(p.audioLevel.Load()),
		AudioSSRC:          p.audioSSRC,
		VideoSSRCs:         videoSSRCs,
		PresentationSSRCs:  presSSRCs,
		AudioPackets:       p.audioPackets.Load(),
		VideoPackets:       p.videoPackets.Load(),
		NeedsRenegotiation: p.needsRenegotiation,
		ConnectionState:    connState,
		JoinedAtUnix:       p.joinedAt.Unix(),
		LastActiveUnix:     p.lastActiveUnix.Load(),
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

	videoSSRCs := extractVideoSSRCs(payload)
	audioSSRC := extractAudioSSRC(payload)
	wantsVideo := req.HasVideo || len(videoSSRCs) > 0 || len(collectPayloadSSRCGroups(payload)) > 0 || payload.Video != nil

	offerSDP, err := TelegramJoinPayloadToOfferSDP(payload, TelegramSDPOptions{
		IncludeVideo: wantsVideo,
	})
	if err != nil {
		return nil, err
	}

	answerSDP, p, roomSnap, err := e.joinPeerWithOffer(ctx, roomID, joinOfferParams{
		peerID:     req.PeerID,
		userID:     req.UserID,
		mode:       PeerModeTelegram,
		muted:      req.Muted,
		hasVideo:   wantsVideo,
		offerSDP:   offerSDP,
		audioSSRC:  audioSSRC,
		videoSSRCs: videoSSRCs,
	})
	if err != nil {
		return nil, err
	}

	tgResp, err := AnswerSDPToTelegramJoinResponse(answerSDP, e.cfg.PublicIP, e.udpPort, e.tcpPort)
	if err != nil {
		_, _ = e.LeavePeer(roomID, p.id)
		return nil, err
	}
	rawJSON, err := json.Marshal(tgResp)
	if err != nil {
		_, _ = e.LeavePeer(roomID, p.id)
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
	if !wantsVideo && !req.HasPresentation && summary.hasSendVideo {
		wantsVideo = true
	}

	answerSDP, p, roomSnap, err := e.joinPeerWithOffer(ctx, roomID, joinOfferParams{
		peerID:          req.PeerID,
		userID:          req.UserID,
		mode:            PeerModeSDP,
		muted:           req.Muted,
		hasVideo:        wantsVideo,
		hasPresentation: req.HasPresentation,
		offerSDP:        req.SDP,
		audioSSRC:       summary.audioSSRC,
		videoSSRCs:      summary.videoSSRCs,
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
	peerID          string
	userID          string
	mode            PeerMode
	muted           bool
	hasVideo        bool
	hasPresentation bool
	offerSDP        string
	audioSSRC       uint32
	videoSSRCs      []uint32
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

	requestedVideoSlots := 0
	if params.hasVideo {
		requestedVideoSlots++
	}
	if params.hasPresentation {
		requestedVideoSlots++
	}

	// Atomically enforce room voice/video quotas and reserve the peer slot under room.mu.
	newPeer := &peer{
		id:              peerID,
		userID:          strings.TrimSpace(params.userID),
		roomID:          r.id,
		mode:            params.mode,
		joinedAt:        time.Now(),
		hasVideo:        params.hasVideo,
		hasPresentation: params.hasPresentation,
		audioSSRC:       params.audioSSRC,
		videoSSRCs:      append([]uint32(nil), params.videoSSRCs...),
		connectionState: webrtc.PeerConnectionStateNew.String(),
		published:       make(map[string]*publishedTrack),
		subs:            make(map[string]*subSlot),
	}
	newPeer.muted.Store(params.muted)

	var oldPeer *peer
	var existingPubs []*publishedTrack

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return "", nil, RoomState{}, wrapSFUError(ErrRoomNotFound, "room %q is closed", roomID)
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
		e.detachPeerLocked(r, oldPeer)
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

	if oldPeer != nil {
		e.closePeerConnections(oldPeer)
	}

	// Roll back reservation if Pion setup/negotiation fails.
	negotiated := false
	defer func() {
		if !negotiated {
			_, _ = e.removePeerFromRoom(r, peerID, "join_failed")
		}
	}()

	pc, err := e.api.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		return "", nil, RoomState{}, fmt.Errorf("create peer connection: %w", err)
	}
	newPeer.mu.Lock()
	newPeer.pc = pc
	newPeer.mu.Unlock()

	// Pre-bind existing published tracks (and standby slots for immediate zero-renegotiation forwarding)
	// within the Offer's negotiated receive capacity BEFORE SetRemoteDescription.
	var overflowPubs []*publishedTrack
	var videoPubsForPLI []*publishedTrack
	attachedAudio := 0
	attachedVideo := 0

	for _, pub := range existingPubs {
		switch pub.kind {
		case webrtc.RTPCodecTypeAudio:
			if attachedAudio < summary.audioRecvSlots {
				slot, err := e.createAndAddTrack(pc, newPeer.id, pub.codec, pub.publisherID, pub.key, false)
				if err != nil {
					return "", nil, RoomState{}, fmt.Errorf("attach existing audio track: %w", err)
				}
				slot.boundPubKey = pub.key
				newPeer.mu.Lock()
				newPeer.subs[pub.key] = slot
				newPeer.mu.Unlock()
				pub.addSubscriber(newPeer.id, slot)
				attachedAudio++
			} else {
				overflowPubs = append(overflowPubs, pub)
			}
		case webrtc.RTPCodecTypeVideo:
			if attachedVideo < summary.videoRecvSlots {
				slot, err := e.createAndAddTrack(pc, newPeer.id, pub.codec, pub.publisherID, pub.key, false)
				if err != nil {
					return "", nil, RoomState{}, fmt.Errorf("attach existing video track: %w", err)
				}
				slot.boundPubKey = pub.key
				newPeer.mu.Lock()
				newPeer.subs[pub.key] = slot
				newPeer.mu.Unlock()
				pub.addSubscriber(newPeer.id, slot)
				videoPubsForPLI = append(videoPubsForPLI, pub)
				attachedVideo++
			} else {
				overflowPubs = append(overflowPubs, pub)
			}
		}
	}

	// Pre-allocate standby audio/video tracks for any remaining Offer receive m-lines so that
	// when another peer starts sending RTP shortly after, packets flow immediately with zero renegotiation.
	for attachedAudio < summary.audioRecvSlots {
		opusCap := webrtc.RTPCodecCapability{
			MimeType:    webrtc.MimeTypeOpus,
			ClockRate:   48000,
			Channels:    2,
			SDPFmtpLine: "minptime=10;useinbandfec=1",
		}
		slot, err := e.createAndAddTrack(pc, newPeer.id, opusCap, "room-"+r.id, fmt.Sprintf("standby-audio-%d", attachedAudio), true)
		if err != nil {
			return "", nil, RoomState{}, fmt.Errorf("attach standby audio track: %w", err)
		}
		newPeer.mu.Lock()
		newPeer.standbyAudio = append(newPeer.standbyAudio, slot)
		newPeer.mu.Unlock()
		attachedAudio++
	}
	for attachedVideo < summary.videoRecvSlots && summary.preferredVideoCodec.MimeType != "" {
		slot, err := e.createAndAddTrack(pc, newPeer.id, summary.preferredVideoCodec, "room-"+r.id, fmt.Sprintf("standby-video-%d", attachedVideo), true)
		if err != nil {
			return "", nil, RoomState{}, fmt.Errorf("attach standby video track: %w", err)
		}
		newPeer.mu.Lock()
		newPeer.standbyVideo = append(newPeer.standbyVideo, slot)
		newPeer.mu.Unlock()
		attachedVideo++
	}

	e.wirePeerConnectionHandlers(r, newPeer, pc, false)

	if err := pc.SetRemoteDescription(webrtc.SessionDescription{
		Type: webrtc.SDPTypeOffer,
		SDP:  params.offerSDP,
	}); err != nil {
		return "", nil, RoomState{}, wrapSFUError(ErrInvalidPayload, "set remote offer failed: %v", err)
	}

	answer, err := pc.CreateAnswer(nil)
	if err != nil {
		return "", nil, RoomState{}, fmt.Errorf("create answer failed: %w", err)
	}

	gatherComplete := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(answer); err != nil {
		return "", nil, RoomState{}, fmt.Errorf("set local answer failed: %w", err)
	}

	waitCtx := ctx
	if waitCtx == nil {
		waitCtx = context.Background()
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
		return "", nil, RoomState{}, errors.New("sfu local description unexpectedly empty")
	}
	answerSDP := localDesc.SDP

	// Attach overflow tracks (when more publishers exist than initial Offer m-lines).
	for _, pub := range overflowPubs {
		if e.attachPublishedTrackToPeer(r, newPeer, pub) && pub.kind == webrtc.RTPCodecTypeVideo {
			videoPubsForPLI = append(videoPubsForPLI, pub)
		}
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
	r, err := e.lookupRoom(roomID)
	if err != nil {
		return nil, err
	}

	r.mu.Lock()
	p, ok := r.peers[peerID]
	if !ok {
		r.mu.Unlock()
		return nil, wrapSFUError(ErrPeerNotFound, "peer %q not found in room %q", peerID, roomID)
	}
	if req.HasVideo != nil || req.HasPresentation != nil {
		p.mu.Lock()
		nextVideo := p.hasVideo
		nextPres := p.hasPresentation
		if req.HasVideo != nil {
			nextVideo = *req.HasVideo
		}
		if req.HasPresentation != nil {
			nextPres = *req.HasPresentation
		}
		needed := 0
		if nextVideo {
			needed++
		}
		if nextPres {
			needed++
		}
		p.mu.Unlock()

		if needed > 0 && r.countVideoStreamsLocked(peerID)+needed > r.maxVideo {
			r.mu.Unlock()
			return nil, wrapSFUError(
				ErrVideoLimitExceeded,
				"room %q reached max concurrent video/presentation publishers (%d)",
				r.id, r.maxVideo,
			)
		}
		p.mu.Lock()
		p.hasVideo = nextVideo
		p.hasPresentation = nextPres
		p.mu.Unlock()
	}
	p.mu.Lock()
	pc := p.pc
	p.mu.Unlock()
	r.mu.Unlock()

	if pc == nil {
		return nil, wrapSFUError(ErrPeerNotFound, "peer %q has no active PeerConnection", peerID)
	}

	reqType := strings.ToLower(strings.TrimSpace(req.Type))
	if reqType == "" {
		if strings.TrimSpace(req.SDP) == "" {
			reqType = "request_offer"
		} else {
			reqType = "offer"
		}
	}

	waitCtx := ctx
	if waitCtx == nil {
		waitCtx = context.Background()
	}

	switch reqType {
	case "request_offer":
		offer, err := pc.CreateOffer(nil)
		if err != nil {
			return nil, fmt.Errorf("create renegotiation offer: %w", err)
		}
		gatherComplete := webrtc.GatheringCompletePromise(pc)
		if err := pc.SetLocalDescription(offer); err != nil {
			return nil, fmt.Errorf("set local renegotiation offer: %w", err)
		}
		select {
		case <-gatherComplete:
		case <-waitCtx.Done():
			return nil, waitCtx.Err()
		case <-time.After(5 * time.Second):
		}
		localDesc := pc.LocalDescription()
		if localDesc == nil {
			return nil, errors.New("renegotiation local offer unexpectedly nil")
		}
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
		if strings.TrimSpace(req.SDP) == "" {
			return nil, wrapSFUError(ErrInvalidPayload, "answer sdp is required")
		}
		if err := pc.SetRemoteDescription(webrtc.SessionDescription{
			Type: webrtc.SDPTypeAnswer,
			SDP:  req.SDP,
		}); err != nil {
			return nil, wrapSFUError(ErrInvalidPayload, "set remote renegotiation answer failed: %v", err)
		}
		p.mu.Lock()
		p.needsRenegotiation = false
		p.mu.Unlock()
		ps := p.snapshot()
		return &RenegotiateSDPPeerResponse{
			RoomID:             r.id,
			PeerID:             peerID,
			Type:               webrtc.SDPTypeAnswer.String(),
			NeedsRenegotiation: false,
			Participant:        ps,
		}, nil

	case "offer":
		if strings.TrimSpace(req.SDP) == "" {
			return nil, wrapSFUError(ErrInvalidPayload, "offer sdp is required")
		}
		if err := pc.SetRemoteDescription(webrtc.SessionDescription{
			Type: webrtc.SDPTypeOffer,
			SDP:  req.SDP,
		}); err != nil {
			return nil, wrapSFUError(ErrInvalidPayload, "set remote renegotiation offer failed: %v", err)
		}
		answer, err := pc.CreateAnswer(nil)
		if err != nil {
			return nil, fmt.Errorf("create renegotiation answer: %w", err)
		}
		gatherComplete := webrtc.GatheringCompletePromise(pc)
		if err := pc.SetLocalDescription(answer); err != nil {
			return nil, fmt.Errorf("set local renegotiation answer: %w", err)
		}
		select {
		case <-gatherComplete:
		case <-waitCtx.Done():
			return nil, waitCtx.Err()
		case <-time.After(5 * time.Second):
		}
		localDesc := pc.LocalDescription()
		if localDesc == nil {
			return nil, errors.New("renegotiation local answer unexpectedly nil")
		}
		p.mu.Lock()
		p.needsRenegotiation = false
		p.mu.Unlock()
		ps := p.snapshot()
		return &RenegotiateSDPPeerResponse{
			RoomID:             r.id,
			PeerID:             peerID,
			SDP:                localDesc.SDP,
			Type:               webrtc.SDPTypeAnswer.String(),
			NeedsRenegotiation: false,
			Participant:        ps,
		}, nil

	default:
		return nil, wrapSFUError(ErrInvalidPayload, "unsupported renegotiation type %q", req.Type)
	}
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

	peerID := strings.TrimSpace(req.PeerID)
	if peerID == "" {
		return nil, wrapSFUError(ErrInvalidPayload, "peer_id is required")
	}
	r, err := e.lookupRoom(roomID)
	if err != nil {
		return nil, err
	}

	r.mu.Lock()
	p, ok := r.peers[peerID]
	if !ok {
		r.mu.Unlock()
		return nil, wrapSFUError(ErrPeerNotFound, "peer %q not found in room %q", peerID, roomID)
	}
	p.mu.Lock()
	alreadyPresenting := p.hasPresentation
	peerHasVideo := p.hasVideo
	peerMode := p.mode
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
	// Reserve presentation slot atomically before SDP negotiation.
	p.mu.Lock()
	oldPresPC := p.presentationPC
	p.presentationPC = nil
	p.hasPresentation = true
	p.mu.Unlock()
	r.mu.Unlock()

	if oldPresPC != nil {
		_ = oldPresPC.Close()
	}

	mode := req.Mode
	if mode == "" {
		mode = peerMode
	}

	var offerSDP string
	var presSSRCs []uint32

	rollback := func() {
		p.mu.Lock()
		if !alreadyPresenting {
			p.hasPresentation = false
			p.presentationSSRCs = nil
		}
		p.mu.Unlock()
	}

	switch mode {
	case PeerModeTelegram:
		var payload GroupJoinPayload
		if strings.TrimSpace(req.ParamsJSON) != "" {
			if err := json.Unmarshal([]byte(req.ParamsJSON), &payload); err != nil {
				rollback()
				return nil, wrapSFUError(ErrInvalidPayload, "invalid presentation params_json: %v", err)
			}
		} else if req.Payload != nil {
			payload = *req.Payload
		} else {
			rollback()
			return nil, wrapSFUError(ErrInvalidPayload, "telegram presentation requires payload or params_json")
		}
		presSSRCs = extractVideoSSRCs(payload)
		offerSDP, err = TelegramJoinPayloadToOfferSDP(payload, TelegramSDPOptions{
			IncludeVideo: true,
			Presentation: true,
		})
		if err != nil {
			rollback()
			return nil, err
		}
	case PeerModeSDP:
		if strings.TrimSpace(req.SDP) == "" {
			rollback()
			return nil, wrapSFUError(ErrInvalidPayload, "sdp presentation requires sdp")
		}
		summary, err := inspectOfferSDP(req.SDP)
		if err != nil {
			rollback()
			return nil, err
		}
		presSSRCs = summary.videoSSRCs
		offerSDP = req.SDP
	default:
		rollback()
		return nil, wrapSFUError(ErrInvalidPayload, "unsupported presentation mode %q", mode)
	}

	presPC, err := e.api.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		rollback()
		return nil, fmt.Errorf("create presentation peer connection: %w", err)
	}

	e.wirePeerConnectionHandlers(r, p, presPC, true)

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

	waitCtx := ctx
	if waitCtx == nil {
		waitCtx = context.Background()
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

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		_ = presPC.Close()
		return nil, wrapSFUError(ErrPeerNotFound, "peer %q closed during presentation join", peerID)
	}
	p.presentationPC = presPC
	p.hasPresentation = true
	p.presentationSSRCs = append([]uint32(nil), presSSRCs...)
	p.mu.Unlock()

	resp := &JoinPresentationResponse{
		RoomID: r.id,
		PeerID: p.id,
		Active: true,
	}

	if mode == PeerModeTelegram {
		tgResp, err := AnswerSDPToTelegramJoinResponse(localDesc.SDP, e.cfg.PublicIP, e.udpPort, e.tcpPort)
		if err != nil {
			_, _ = e.LeavePresentation(r.id, p.id)
			return nil, err
		}
		rawJSON, err := json.Marshal(tgResp)
		if err != nil {
			_, _ = e.LeavePresentation(r.id, p.id)
			return nil, fmt.Errorf("marshal presentation telegram response: %w", err)
		}
		resp.Response = &tgResp
		resp.ResponseJSON = string(rawJSON)
	} else {
		resp.SDP = localDesc.SDP
		resp.Type = webrtc.SDPTypeAnswer.String()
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
	p.hasPresentation = false
	p.presentationSSRCs = nil
	for key, pub := range p.published {
		if pub.isPresentation {
			presPubs = append(presPubs, pub)
			delete(p.published, key)
		}
	}
	p.mu.Unlock()
	sendersToRemove := e.detachPublishedTracksLocked(r, presPubs)
	r.mu.Unlock()

	for _, rem := range sendersToRemove {
		_ = rem.pc.RemoveTrack(rem.sender)
	}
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
}

func (e *Engine) removePeerFromRoom(r *room, peerID, reason string) (bool, int) {
	var target *peer
	var sendersToRemove []senderRemoval
	remaining := 0

	r.mu.Lock()
	p, ok := r.peers[peerID]
	if ok {
		target = p
		delete(r.peers, peerID)
		sendersToRemove = e.detachPeerLocked(r, p)
	}
	remaining = len(r.peers)
	r.mu.Unlock()

	if !ok {
		return false, remaining
	}

	for _, rem := range sendersToRemove {
		_ = rem.pc.RemoveTrack(rem.sender)
	}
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
	// 1. Remove target as a subscriber from every other peer's published tracks.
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

	// 2. Collect all tracks published by target and detach them from all subscribers.
	target.mu.Lock()
	pubs := make([]*publishedTrack, 0, len(target.published))
	for k, pub := range target.published {
		pubs = append(pubs, pub)
		delete(target.published, k)
	}
	target.subs = make(map[string]*subSlot)
	target.mu.Unlock()

	return e.detachPublishedTracksLocked(r, pubs)
}

func (e *Engine) detachPublishedTracksLocked(r *room, pubs []*publishedTrack) []senderRemoval {
	var removals []senderRemoval
	for _, pub := range pubs {
		pub.mu.Lock()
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
					slot.sharedTG = false
				}
			} else if subPeer.pc != nil && slot.sender != nil {
				removals = append(removals, senderRemoval{pc: subPeer.pc, sender: slot.sender})
				subPeer.needsRenegotiation = true
			}
			slot.mu.Unlock()
			subPeer.mu.Unlock()
		}
	}
	return removals
}

func (e *Engine) closePeerConnections(p *peer) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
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

func (e *Engine) handleIncomingTrack(r *room, p *peer, pc *webrtc.PeerConnection, remote *webrtc.TrackRemote, receiver *webrtc.RTPReceiver, isPresentation bool) {
	kind := remote.Kind()
	codec := remote.Codec().RTPCodecCapability
	ssrc := uint32(remote.SSRC())

	// Enforce video quota if a peer starts sending unexpected video media.
	if kind == webrtc.RTPCodecTypeVideo && !isPresentation {
		r.mu.Lock()
		p.mu.Lock()
		alreadyVideo := p.hasVideo
		alreadyPres := p.hasPresentation
		p.mu.Unlock()
		if !alreadyVideo {
			current := r.countVideoStreamsLocked(p.id)
			if alreadyPres {
				current++
			}
			if current+1 > r.maxVideo {
				r.mu.Unlock()
				e.cfg.Logger.Printf("sfu: dropping over-quota video track peer=%s room=%s", p.id, r.id)
				return
			}
			p.mu.Lock()
			p.hasVideo = true
			p.mu.Unlock()
		}
		r.mu.Unlock()
	}

	pubKey := fmt.Sprintf("%s:%s:%s:%s:%d", p.id, kind.String(), remote.StreamID(), remote.ID(), ssrc)
	pub := &publishedTrack{
		key:            pubKey,
		publisherID:    p.id,
		kind:           kind,
		isPresentation: isPresentation,
		codec:          codec,
		ssrc:           ssrc,
		remote:         remote,
		pc:             pc,
		subscribers:    make(map[string]*subSlot),
	}

	// Register published track and snapshot other peers in the room.
	r.mu.RLock()
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		r.mu.RUnlock()
		return
	}
	p.published[pub.key] = pub
	switch {
	case kind == webrtc.RTPCodecTypeAudio && p.audioSSRC == 0:
		p.audioSSRC = ssrc
	case kind == webrtc.RTPCodecTypeVideo && isPresentation:
		p.presentationSSRCs = appendUniqueSSRC(p.presentationSSRCs, ssrc)
	case kind == webrtc.RTPCodecTypeVideo:
		p.videoSSRCs = appendUniqueSSRC(p.videoSSRCs, ssrc)
	}
	p.mu.Unlock()

	otherPeers := make([]*peer, 0, len(r.peers))
	for id, other := range r.peers {
		if id != p.id {
			otherPeers = append(otherPeers, other)
		}
	}
	r.mu.RUnlock()

	for _, other := range otherPeers {
		e.attachPublishedTrackToPeer(r, other, pub)
	}

	if kind == webrtc.RTPCodecTypeVideo {
		sendRTCPPLI(pub)
	}

	// Determine negotiated RFC 6464 audio-level header extension ID for active speaker detection.
	var audioLevelExtID uint8
	if kind == webrtc.RTPCodecTypeAudio && receiver != nil {
		for _, ext := range receiver.GetParameters().HeaderExtensions {
			if ext.URI == sdp.AudioLevelURI && ext.ID > 0 && ext.ID <= 255 {
				audioLevelExtID = uint8(ext.ID)
				break
			}
		}
	}

	e.spawnTracked(func() {
		e.readTrackLoop(r, p, pub, audioLevelExtID)
	})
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

	// 1. Try to claim an unclaimed pre-negotiated standby slot (zero-renegotiation fast path!).
	var standbyList []*subSlot
	if pub.kind == webrtc.RTPCodecTypeAudio {
		standbyList = subPeer.standbyAudio
	} else if pub.kind == webrtc.RTPCodecTypeVideo {
		standbyList = subPeer.standbyVideo
	}
	for _, slot := range standbyList {
		slot.mu.Lock()
		free := slot.boundPubKey == ""
		codecMatches := strings.EqualFold(slot.track.Codec().MimeType, pub.codec.MimeType)
		if free && codecMatches {
			slot.boundPubKey = pub.key
			slot.sharedTG = false
			slot.mu.Unlock()
			subPeer.subs[pub.key] = slot
			subPeer.mu.Unlock()
			pub.addSubscriber(subPeer.id, slot)
			return true
		}
		slot.mu.Unlock()
	}

	// 2. For Telegram tgcalls peers (single non-renegotiating audio m-line), multiplex additional
	//    audio speakers smoothly onto the peer's existing bound audio slot.
	if subPeer.mode == PeerModeTelegram && pub.kind == webrtc.RTPCodecTypeAudio {
		var targetSlot *subSlot
		if len(subPeer.standbyAudio) > 0 {
			targetSlot = subPeer.standbyAudio[0]
		} else {
			for _, existing := range subPeer.subs {
				if existing.kind == webrtc.RTPCodecTypeAudio {
					targetSlot = existing
					break
				}
			}
		}
		if targetSlot != nil {
			targetSlot.mu.Lock()
			targetSlot.sharedTG = true
			targetSlot.mu.Unlock()
			subPeer.subs[pub.key] = targetSlot
			subPeer.mu.Unlock()
			pub.addSubscriber(subPeer.id, targetSlot)
			return true
		}
	}

	pc := subPeer.pc
	subPeer.mu.Unlock()

	// 3. Dynamically attach a new TrackLocalStaticRTP to the subscriber's PeerConnection and signal renegotiation.
	slot, err := e.createAndAddTrack(pc, subPeer.id, pub.codec, pub.publisherID, pub.key, false)
	if err != nil {
		return false
	}
	slot.boundPubKey = pub.key

	subPeer.mu.Lock()
	if subPeer.closed {
		subPeer.mu.Unlock()
		_ = pc.RemoveTrack(slot.sender)
		return false
	}
	subPeer.subs[pub.key] = slot
	subPeer.needsRenegotiation = true
	userID := subPeer.userID
	subPeer.mu.Unlock()

	pub.addSubscriber(subPeer.id, slot)

	e.emitEvent(PeerEvent{
		Type:   "renegotiation_needed",
		RoomID: r.id,
		PeerID: subPeer.id,
		UserID: userID,
	})
	return true
}

func (e *Engine) createAndAddTrack(pc *webrtc.PeerConnection, subscriberID string, codec webrtc.RTPCodecCapability, streamID, trackID string, isStandby bool) (*subSlot, error) {
	safeStreamID := sanitizeTrackToken(streamID, "sfu-stream")
	safeTrackID := sanitizeTrackToken(trackID, "sfu-track")
	localTrack, err := webrtc.NewTrackLocalStaticRTP(codec, safeTrackID, safeStreamID)
	if err != nil {
		return nil, err
	}
	sender, err := pc.AddTrack(localTrack)
	if err != nil {
		return nil, err
	}

	// Drain RTCP feedback from the sender so NACK/PLI/REMB interceptors never stall.
	e.spawnTracked(func() {
		buf := make([]byte, 1500)
		for {
			if _, _, err := sender.Read(buf); err != nil {
				return
			}
		}
	})

	kind := webrtc.RTPCodecTypeAudio
	if strings.HasPrefix(strings.ToLower(codec.MimeType), "video/") {
		kind = webrtc.RTPCodecTypeVideo
	}
	return &subSlot{
		subscriberID: subscriberID,
		track:        localTrack,
		sender:       sender,
		kind:         kind,
		isStandby:    isStandby,
	}, nil
}

func (e *Engine) readTrackLoop(r *room, publisher *peer, pub *publishedTrack, audioLevelExtID uint8) {
	defer func() {
		// Remove ended track from publisher and subscribers cleanly.
		r.mu.Lock()
		publisher.mu.Lock()
		delete(publisher.published, pub.key)
		publisher.mu.Unlock()
		removals := e.detachPublishedTracksLocked(r, []*publishedTrack{pub})
		r.mu.Unlock()
		for _, rem := range removals {
			_ = rem.pc.RemoveTrack(rem.sender)
		}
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
			e.updateAudioSpeakerState(r, publisher, pkt, audioLevelExtID)
		} else {
			publisher.videoPackets.Add(1)
			publisher.lastActiveUnix.Store(time.Now().Unix())
		}

		pub.fanOut(pkt)
	}
}

func (e *Engine) updateAudioSpeakerState(r *room, publisher *peer, pkt *rtp.Packet, audioLevelExtID uint8) {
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
	}
}

func (p *publishedTrack) addSubscriber(peerID string, slot *subSlot) {
	p.mu.Lock()
	p.subscribers[peerID] = slot
	p.mu.Unlock()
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
		slot.writeRTP(p.key, pkt)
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
