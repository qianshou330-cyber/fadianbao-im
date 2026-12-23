package sfu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/pion/sdp/v3"
	"github.com/pion/webrtc/v4"
)

const testFingerprintSHA256 = "00:11:22:33:44:55:66:77:88:99:AA:BB:CC:DD:EE:FF:00:11:22:33:44:55:66:77:88:99:AA:BB:CC:DD:EE:FF"

func newTestEngine(t *testing.T, mutate func(*EngineConfig)) *Engine {
	t.Helper()
	cfg := EngineConfig{
		MediaPort:        0,
		UseEphemeralPort: true,
		PublicIP:         "127.0.0.1",
		MaxVoicePerRoom:  DefaultMaxVoicePerRoom,
		MaxVideoPerRoom:  DefaultMaxVideoPerRoom,
	}
	if mutate != nil {
		mutate(&cfg)
	}
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatalf("NewEngine failed: %v", err)
	}
	t.Cleanup(func() {
		if err := eng.Close(); err != nil {
			t.Errorf("Engine.Close error: %v", err)
		}
	})
	return eng
}

func newTestClientPC(t *testing.T) *webrtc.PeerConnection {
	t.Helper()
	me, err := newSFUMediaEngine()
	if err != nil {
		t.Fatalf("newSFUMediaEngine failed: %v", err)
	}
	se := webrtc.SettingEngine{}
	se.SetIncludeLoopbackCandidate(true)
	se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4, webrtc.NetworkTypeTCP4})
	api := webrtc.NewAPI(webrtc.WithMediaEngine(me), webrtc.WithSettingEngine(se))
	pc, err := api.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatalf("client NewPeerConnection failed: %v", err)
	}
	t.Cleanup(func() {
		_ = pc.Close()
	})
	return pc
}

func makeClientOfferSDP(t *testing.T, pc *webrtc.PeerConnection) string {
	t.Helper()
	offer, err := pc.CreateOffer(nil)
	if err != nil {
		t.Fatalf("client CreateOffer failed: %v", err)
	}
	gather := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(offer); err != nil {
		t.Fatalf("client SetLocalDescription failed: %v", err)
	}
	select {
	case <-gather:
	case <-time.After(3 * time.Second):
	}
	return pc.LocalDescription().SDP
}

func makeMinimalAudioOfferSDP(t *testing.T, withVideo bool) string {
	t.Helper()
	pc := newTestClientPC(t)
	if _, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio, webrtc.RTPTransceiverInit{
		Direction: webrtc.RTPTransceiverDirectionSendrecv,
	}); err != nil {
		t.Fatalf("AddTransceiver audio failed: %v", err)
	}
	if withVideo {
		if _, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{
			Direction: webrtc.RTPTransceiverDirectionSendrecv,
		}); err != nil {
			t.Fatalf("AddTransceiver video failed: %v", err)
		}
	}
	return makeClientOfferSDP(t, pc)
}

func sampleTGPayload(ufrag, pwd string, ssrc uint32, withVideo bool) GroupJoinPayload {
	p := GroupJoinPayload{
		Ufrag: ufrag,
		Pwd:   pwd,
		Fingerprints: []TGFingerprint{
			{
				Hash:        "sha-256",
				Setup:       "active",
				Fingerprint: testFingerprintSHA256,
			},
		},
		SSRC: ssrc,
	}
	if withVideo {
		p.SSRCGroups = []TGSSRCGroup{
			{Semantics: "SIM", Sources: []uint32{ssrc + 100, ssrc + 101}},
			{Semantics: "FID", Sources: []uint32{ssrc + 100, ssrc + 200}},
		}
	}
	return p
}

func waitForPeerConnected(t *testing.T, pc *webrtc.PeerConnection, timeout time.Duration) {
	t.Helper()
	if pc.ConnectionState() == webrtc.PeerConnectionStateConnected {
		return
	}
	ch := make(chan struct{}, 1)
	pc.OnConnectionStateChange(func(s webrtc.PeerConnectionState) {
		if s == webrtc.PeerConnectionStateConnected {
			select {
			case ch <- struct{}{}:
			default:
			}
		}
	})
	if pc.ConnectionState() == webrtc.PeerConnectionStateConnected {
		return
	}
	select {
	case <-ch:
	case <-time.After(timeout):
		t.Fatalf("timed out waiting for PeerConnection connected (state=%s)", pc.ConnectionState())
	}
}

// 1. Telegram DataJSON -> Offer SDP -> Pion Answer -> Telegram GroupJoinResponsePayload round-trip validation.
func TestTelegramSDPTranslationRoundTrip(t *testing.T) {
	eng := newTestEngine(t, nil)
	if _, err := eng.CreateRoom(CreateRoomRequest{RoomID: "tg-roundtrip"}); err != nil {
		t.Fatalf("CreateRoom failed: %v", err)
	}

	t.Run("audio_only_with_signed_int32_ssrc", func(t *testing.T) {
		// Telegram Android/iOS often encode uint32 SSRCs with high bit set as negative int32 in JSON.
		rawJSON := fmt.Sprintf(`{
			"ufrag": "tgu1",
			"pwd": "telegram_ice_password_24ch",
			"fingerprints": [{"hash": "sha-256", "setup": "active", "fingerprint": "%s"}],
			"ssrc": -100000
		}`, testFingerprintSHA256)

		var parsedPayload GroupJoinPayload
		if err := json.Unmarshal([]byte(rawJSON), &parsedPayload); err != nil {
			t.Fatalf("Unmarshal signed SSRC failed: %v", err)
		}
		negSSRC := int32(-100000)
		expectedSSRC := uint32(negSSRC)
		if parsedPayload.SSRC != expectedSSRC {
			t.Fatalf("expected SSRC %d, got %d", expectedSSRC, parsedPayload.SSRC)
		}

		offerSDP, err := TelegramJoinPayloadToOfferSDP(parsedPayload, TelegramSDPOptions{SessionID: 42})
		if err != nil {
			t.Fatalf("TelegramJoinPayloadToOfferSDP failed: %v", err)
		}
		for _, want := range []string{
			"a=ice-ufrag:tgu1",
			"a=ice-pwd:telegram_ice_password_24ch",
			"a=setup:active",
			"a=rtpmap:111 opus/48000/2",
			"a=rtcp-mux",
			sdp.AudioLevelURI,
			sdp.TransportCCURI,
			fmt.Sprintf("a=ssrc:%d ", expectedSSRC),
		} {
			if !strings.Contains(offerSDP, want) {
				t.Fatalf("offer SDP missing %q:\n%s", want, offerSDP)
			}
		}
		if strings.Contains(offerSDP, "m=video") {
			t.Fatalf("audio-only offer SDP should not contain m=video")
		}

		joinResp, err := eng.JoinTelegramPeer(context.Background(), "tg-roundtrip", JoinTelegramPeerRequest{
			PeerID:     "tg-audio-1",
			UserID:     "u-audio-1",
			ParamsJSON: rawJSON,
		})
		if err != nil {
			t.Fatalf("JoinTelegramPeer failed: %v", err)
		}

		// Verify wire JSON round-trip.
		var wire GroupJoinResponsePayload
		if err := json.Unmarshal([]byte(joinResp.ResponseJSON), &wire); err != nil {
			t.Fatalf("unmarshal ResponseJSON failed: %v", err)
		}
		if wire.Transport.Ufrag == "" || wire.Transport.Pwd == "" {
			t.Fatalf("missing transport ICE credentials: %+v", wire.Transport)
		}
		if !wire.Transport.RTCPMux {
			t.Fatalf("expected transport.rtcp-mux == true")
		}
		if len(wire.Transport.Fingerprints) == 0 {
			t.Fatalf("expected transport fingerprints")
		}
		if wire.Transport.Fingerprints[0].Hash != "sha-256" || wire.Transport.Fingerprints[0].Setup != "passive" || wire.Transport.Fingerprints[0].Fingerprint == "" {
			t.Fatalf("unexpected answer fingerprint: %+v", wire.Transport.Fingerprints[0])
		}

		var sawUDP, sawTCP bool
		for _, c := range wire.Transport.Candidates {
			if c.IP != "127.0.0.1" || c.Type != "host" || c.Component != "1" {
				t.Fatalf("unexpected candidate fields: %+v", c)
			}
			switch c.Protocol {
			case "udp":
				if c.Port != fmt.Sprintf("%d", eng.UDPPort()) {
					t.Fatalf("UDP candidate port mismatch: got %s want %d", c.Port, eng.UDPPort())
				}
				sawUDP = true
			case "tcp":
				if c.Port != fmt.Sprintf("%d", eng.TCPPort()) || c.TCPType != "passive" {
					t.Fatalf("TCP candidate mismatch: %+v (want port %d passive)", c, eng.TCPPort())
				}
				sawTCP = true
			}
		}
		if !sawUDP || !sawTCP {
			t.Fatalf("expected both UDP and TCP passive candidates, got %+v", wire.Transport.Candidates)
		}

		if wire.Audio == nil || len(wire.Audio.PayloadTypes) == 0 {
			t.Fatalf("expected negotiated audio section in response")
		}
		var sawOpus bool
		for _, pt := range wire.Audio.PayloadTypes {
			if strings.EqualFold(pt.Name, "opus") && pt.ID == 111 && pt.Clockrate == 48000 && pt.Channels == 2 {
				sawOpus = true
			}
		}
		if !sawOpus {
			t.Fatalf("expected opus 111/48000/2 in audio payload-types: %+v", wire.Audio.PayloadTypes)
		}
		if wire.Video != nil {
			t.Fatalf("expected nil video section on audio-only join, got %+v", wire.Video)
		}
	})

	t.Run("audio_and_video_with_ssrc_groups", func(t *testing.T) {
		payload := sampleTGPayload("tgv1", "telegram_video_password_24", 55001, true)
		offerSDP, err := TelegramJoinPayloadToOfferSDP(payload, TelegramSDPOptions{})
		if err != nil {
			t.Fatalf("TelegramJoinPayloadToOfferSDP failed: %v", err)
		}
		for _, want := range []string{
			"a=group:BUNDLE 0 1",
			"m=video ",
			"a=rtpmap:100 VP8/90000",
			"a=fmtp:101 apt=100",
			"a=rtpmap:102 VP9/90000",
			"a=fmtp:103 apt=102",
			"a=rtpmap:104 H264/90000",
			"a=fmtp:105 apt=104",
			"a=ssrc-group:SIM 55101 55102",
			"a=ssrc-group:FID 55101 55201",
		} {
			if !strings.Contains(offerSDP, want) {
				t.Fatalf("video offer SDP missing %q:\n%s", want, offerSDP)
			}
		}

		resp, err := eng.JoinTelegramPeer(context.Background(), "tg-roundtrip", JoinTelegramPeerRequest{
			PeerID:   "tg-video-1",
			UserID:   "u-video-1",
			HasVideo: true,
			Payload:  payload,
		})
		if err != nil {
			t.Fatalf("JoinTelegramPeer video failed: %v", err)
		}
		if resp.Response.Audio == nil || resp.Response.Video == nil {
			t.Fatalf("expected both audio and video descriptions in response: %+v", resp.Response)
		}
		if resp.Response.Video.Endpoint != "v_tg-video-1" {
			t.Fatalf("expected video.endpoint=v_tg-video-1, got %q", resp.Response.Video.Endpoint)
		}
		var sawVP8, sawVP9, sawH264, sawRTX bool
		for _, pt := range resp.Response.Video.PayloadTypes {
			switch strings.ToUpper(pt.Name) {
			case "VP8":
				if pt.ID == 100 {
					sawVP8 = true
				}
			case "VP9":
				if pt.ID == 102 {
					sawVP9 = true
				}
			case "H264":
				if pt.ID == 104 {
					sawH264 = true
				}
			case "RTX":
				sawRTX = true
			}
		}
		if !sawVP8 || !sawVP9 || !sawH264 || !sawRTX {
			t.Fatalf("expected pinned VP8(100), VP9(102), H264(104), RTX in video payload-types: %+v", resp.Response.Video.PayloadTypes)
		}
		if !resp.Participant.HasVideo || len(resp.Participant.VideoSSRCs) < 3 {
			t.Fatalf("expected HasVideo=true and video SSRCs populated: %+v", resp.Participant)
		}
	})

	t.Run("rejects_invalid_and_injection_payloads", func(t *testing.T) {
		bad := sampleTGPayload("bad\r\na=injected:1", "valid_pwd_24_characters!!", 100, false)
		if _, err := TelegramJoinPayloadToOfferSDP(bad, TelegramSDPOptions{}); !errors.Is(err, ErrInvalidPayload) {
			t.Fatalf("expected ErrInvalidPayload on CRLF injection, got %v", err)
		}
		empty := GroupJoinPayload{}
		if _, err := TelegramJoinPayloadToOfferSDP(empty, TelegramSDPOptions{}); !errors.Is(err, ErrInvalidPayload) {
			t.Fatalf("expected ErrInvalidPayload on empty payload, got %v", err)
		}
	})
}

// 2. Real Live 2-Peer WebRTC RTP Forwarding + Server-Side Audio Mute Enforcement Test.
func TestLiveTwoPeerWebRTCRTPForwardingAndServerMute(t *testing.T) {
	eng := newTestEngine(t, nil)
	const roomID = "live-rtp-room"
	if _, err := eng.CreateRoom(CreateRoomRequest{RoomID: roomID}); err != nil {
		t.Fatalf("CreateRoom failed: %v", err)
	}

	// Peer A: real Pion client with an outbound Opus track.
	pcA := newTestClientPC(t)
	trackA, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{
		MimeType:    webrtc.MimeTypeOpus,
		ClockRate:   48000,
		Channels:    2,
		SDPFmtpLine: "minptime=10;useinbandfec=1",
	}, "audio-a", "stream-a")
	if err != nil {
		t.Fatalf("NewTrackLocalStaticRTP failed: %v", err)
	}
	if _, err := pcA.AddTrack(trackA); err != nil {
		t.Fatalf("pcA.AddTrack failed: %v", err)
	}
	offerA := makeClientOfferSDP(t, pcA)
	joinA, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
		PeerID: "peer-a",
		UserID: "user-a",
		SDP:    offerA,
	})
	if err != nil {
		t.Fatalf("JoinSDPPeer A failed: %v", err)
	}
	if err := pcA.SetRemoteDescription(webrtc.SessionDescription{
		Type: webrtc.SDPTypeAnswer,
		SDP:  joinA.SDP,
	}); err != nil {
		t.Fatalf("pcA SetRemoteDescription failed: %v", err)
	}

	// Peer B: real Pion client subscribing to room audio via OnTrack.
	pcB := newTestClientPC(t)
	if _, err := pcB.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio, webrtc.RTPTransceiverInit{
		Direction: webrtc.RTPTransceiverDirectionSendrecv,
	}); err != nil {
		t.Fatalf("pcB AddTransceiver failed: %v", err)
	}

	receivedMarkers := make(chan byte, 256)
	var mutedMarkerCount atomic.Int64
	pcB.OnTrack(func(remote *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		for {
			pkt, _, err := remote.ReadRTP()
			if err != nil {
				return
			}
			if len(pkt.Payload) >= 4 {
				marker := pkt.Payload[3]
				if marker == 0xBB {
					mutedMarkerCount.Add(1)
				}
				select {
				case receivedMarkers <- marker:
				default:
				}
			}
		}
	})

	offerB := makeClientOfferSDP(t, pcB)
	joinB, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
		PeerID: "peer-b",
		UserID: "user-b",
		SDP:    offerB,
	})
	if err != nil {
		t.Fatalf("JoinSDPPeer B failed: %v", err)
	}
	if err := pcB.SetRemoteDescription(webrtc.SessionDescription{
		Type: webrtc.SDPTypeAnswer,
		SDP:  joinB.SDP,
	}); err != nil {
		t.Fatalf("pcB SetRemoteDescription failed: %v", err)
	}

	waitForPeerConnected(t, pcA, 8*time.Second)
	waitForPeerConnected(t, pcB, 8*time.Second)

	// Send real Opus-framed RTP packets continuously from Peer A with switchable payload markers.
	var currentMarker atomic.Uint32
	currentMarker.Store(0xAA)
	stopSending := make(chan struct{})
	var sendWG sync.WaitGroup
	sendWG.Add(1)
	go func() {
		defer sendWG.Done()
		var seq uint16 = 1
		var ts uint32 = 960
		aleBytes, _ := (rtp.AudioLevelExtension{Voice: true, Level: 12}).Marshal()
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stopSending:
				return
			case <-ticker.C:
				m := byte(currentMarker.Load())
				pkt := &rtp.Packet{
					Header: rtp.Header{
						Version:        2,
						PayloadType:    111,
						SequenceNumber: seq,
						Timestamp:      ts,
						SSRC:           0x12345678,
					},
					Payload: []byte{0xF8, 0xFF, 0xFE, m, byte(seq), byte(seq >> 8)},
				}
				_ = pkt.SetExtension(1, aleBytes)
				_ = trackA.WriteRTP(pkt)
				seq++
				ts += 960
			}
		}
	}()
	defer func() {
		close(stopSending)
		sendWG.Wait()
	}()

	// Phase 1: Unmuted -> Peer B must receive Peer A's 0xAA Opus RTP packets over live DTLS-SRTP.
	waitForMarker := func(want byte, count int, timeout time.Duration) {
		t.Helper()
		got := 0
		deadline := time.After(timeout)
		for got < count {
			select {
			case m := <-receivedMarkers:
				if m == want {
					got++
				}
			case <-deadline:
				t.Fatalf("timed out waiting for %d packets with marker 0x%02X (got %d)", count, want, got)
			}
		}
	}

	waitForMarker(0xAA, 5, 5*time.Second)

	// Verify active speaker telemetry on SFU for Peer A.
	rs, err := eng.GetRoom(roomID)
	if err != nil {
		t.Fatalf("GetRoom failed: %v", err)
	}
	var foundA *ParticipantState
	for i := range rs.Participants {
		if rs.Participants[i].PeerID == "peer-a" {
			foundA = &rs.Participants[i]
		}
	}
	if foundA == nil || foundA.AudioPackets == 0 || !foundA.Speaking || foundA.LastActiveUnix == 0 {
		t.Fatalf("expected active speaker stats for peer-a, got %+v", foundA)
	}

	// Phase 2: Server-side mute Peer A -> SFU MUST drop audio packets so Peer B receives ZERO 0xBB packets!
	muteResp, err := eng.SetPeerMute(roomID, "peer-a", true)
	if err != nil {
		t.Fatalf("SetPeerMute(true) failed: %v", err)
	}
	if !muteResp.Muted || !muteResp.Participant.Muted || muteResp.Participant.Speaking {
		t.Fatalf("unexpected mute response: %+v", muteResp)
	}

	// Wait a short beat for in-flight 0xAA packets to drain, then switch Peer A to 0xBB while muted.
	time.Sleep(60 * time.Millisecond)
	mutedMarkerCount.Store(0)
	currentMarker.Store(0xBB)
	time.Sleep(400 * time.Millisecond)
	if gotMuted := mutedMarkerCount.Load(); gotMuted != 0 {
		t.Fatalf("expected 0 audio packets forwarded while peer-a is server-muted, got %d", gotMuted)
	}

	// Phase 3: Unmute Peer A -> Peer B immediately resumes receiving 0xCC packets!
	if _, err := eng.SetPeerMute(roomID, "peer-a", false); err != nil {
		t.Fatalf("SetPeerMute(false) failed: %v", err)
	}
	currentMarker.Store(0xCC)
	waitForMarker(0xCC, 5, 5*time.Second)
}

// 3. Cross-Mode Join Test: Telegram DataJSON peer + Web SDP peer in the SAME room, presentation join/leave, renegotiation, teardown.
func TestCrossModeTelegramAndWebSDPSameRoomAndPresentation(t *testing.T) {
	eng := newTestEngine(t, nil)
	const roomID = "cross-platform-room"
	if _, err := eng.CreateRoom(CreateRoomRequest{RoomID: roomID, Title: "All Hands"}); err != nil {
		t.Fatalf("CreateRoom failed: %v", err)
	}

	// 1. Native Telegram peer joins via raw ParamsJSON.
	tgRaw, err := json.Marshal(sampleTGPayload("tgx1", "cross_platform_tg_pwd_24", 77001, true))
	if err != nil {
		t.Fatalf("marshal tg payload: %v", err)
	}
	tgJoin, err := eng.JoinTelegramPeer(context.Background(), roomID, JoinTelegramPeerRequest{
		PeerID:     "tg-android-1",
		UserID:     "u-1001",
		HasVideo:   true,
		ParamsJSON: string(tgRaw),
	})
	if err != nil {
		t.Fatalf("JoinTelegramPeer failed: %v", err)
	}
	if tgJoin.Participant.Mode != PeerModeTelegram || !tgJoin.Participant.HasVideo {
		t.Fatalf("unexpected tg participant state: %+v", tgJoin.Participant)
	}

	// 2. Web browser SDP peer joins the EXACT SAME ROOM.
	webPC := newTestClientPC(t)
	if _, err := webPC.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio, webrtc.RTPTransceiverInit{
		Direction: webrtc.RTPTransceiverDirectionSendrecv,
	}); err != nil {
		t.Fatalf("webPC AddTransceiver audio: %v", err)
	}
	webOffer := makeClientOfferSDP(t, webPC)
	webJoin, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
		PeerID: "web-chrome-2",
		UserID: "u-1002",
		SDP:    webOffer,
	})
	if err != nil {
		t.Fatalf("JoinSDPPeer failed: %v", err)
	}
	if err := webPC.SetRemoteDescription(webrtc.SessionDescription{
		Type: webrtc.SDPTypeAnswer,
		SDP:  webJoin.SDP,
	}); err != nil {
		t.Fatalf("webPC SetRemoteDescription failed: %v", err)
	}

	// Verify both cross-platform peers are in the same room.
	roomState, err := eng.GetRoom(roomID)
	if err != nil {
		t.Fatalf("GetRoom failed: %v", err)
	}
	if roomState.ParticipantCount != 2 || roomState.VideoCount != 1 {
		t.Fatalf("expected 2 participants and 1 video stream, got %+v", roomState)
	}

	// 3. Telegram peer starts screen-share presentation.
	presPayload := sampleTGPayload("tgp1", "presentation_tg_pwd_24ch", 88001, true)
	presJoin, err := eng.JoinPresentation(context.Background(), roomID, JoinPresentationRequest{
		PeerID:  "tg-android-1",
		Payload: &presPayload,
	})
	if err != nil {
		t.Fatalf("JoinPresentation failed: %v", err)
	}
	if !presJoin.Active || !presJoin.Participant.HasPresentation || presJoin.Response == nil || presJoin.Response.Video == nil || !presJoin.Response.Transport.RTCPMux {
		t.Fatalf("unexpected JoinPresentation response: %+v", presJoin)
	}
	if len(presJoin.Participant.PresentationSSRCs) == 0 {
		t.Fatalf("expected PresentationSSRCs populated")
	}

	// Room video count should now reflect camera + presentation = 2.
	roomState, _ = eng.GetRoom(roomID)
	if roomState.VideoCount != 2 {
		t.Fatalf("expected VideoCount=2 (camera + presentation), got %d", roomState.VideoCount)
	}

	// 4. Telegram peer stops presentation.
	presLeave, err := eng.LeavePresentation(roomID, "tg-android-1")
	if err != nil {
		t.Fatalf("LeavePresentation failed: %v", err)
	}
	if presLeave.Active || presLeave.Participant.HasPresentation || len(presLeave.Participant.PresentationSSRCs) != 0 {
		t.Fatalf("expected presentation cleared: %+v", presLeave)
	}

	// 5. Web SDP peer performs server-initiated renegotiation (request_offer -> answer) AND client-initiated renegotiation.
	srvOfferResp, err := eng.RenegotiateSDPPeer(context.Background(), roomID, RenegotiateSDPPeerRequest{
		PeerID: "web-chrome-2",
		Type:   "request_offer",
	})
	if err != nil {
		t.Fatalf("RenegotiateSDPPeer request_offer failed: %v", err)
	}
	if srvOfferResp.Type != "offer" || srvOfferResp.SDP == "" {
		t.Fatalf("expected server offer SDP, got %+v", srvOfferResp)
	}
	if err := webPC.SetRemoteDescription(webrtc.SessionDescription{
		Type: webrtc.SDPTypeOffer,
		SDP:  srvOfferResp.SDP,
	}); err != nil {
		t.Fatalf("webPC SetRemoteDescription(server offer) failed: %v", err)
	}
	webAnswer, err := webPC.CreateAnswer(nil)
	if err != nil {
		t.Fatalf("webPC CreateAnswer failed: %v", err)
	}
	if err := webPC.SetLocalDescription(webAnswer); err != nil {
		t.Fatalf("webPC SetLocalDescription(answer) failed: %v", err)
	}
	if _, err := eng.RenegotiateSDPPeer(context.Background(), roomID, RenegotiateSDPPeerRequest{
		PeerID: "web-chrome-2",
		Type:   "answer",
		SDP:    webAnswer.SDP,
	}); err != nil {
		t.Fatalf("RenegotiateSDPPeer answer failed: %v", err)
	}

	// Client-initiated renegotiation adding video.
	if _, err := webPC.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{
		Direction: webrtc.RTPTransceiverDirectionSendrecv,
	}); err != nil {
		t.Fatalf("webPC AddTransceiver video: %v", err)
	}
	reOffer := makeClientOfferSDP(t, webPC)
	hasVid := true
	reAns, err := eng.RenegotiateSDPPeer(context.Background(), roomID, RenegotiateSDPPeerRequest{
		PeerID:   "web-chrome-2",
		Type:     "offer",
		SDP:      reOffer,
		HasVideo: &hasVid,
	})
	if err != nil {
		t.Fatalf("RenegotiateSDPPeer client offer failed: %v", err)
	}
	if reAns.Type != "answer" || reAns.SDP == "" || !reAns.Participant.HasVideo {
		t.Fatalf("unexpected client-offer renegotiate response: %+v", reAns)
	}

	// 6. Clean leave & room teardown.
	l1, err := eng.LeavePeer(roomID, "tg-android-1")
	if err != nil || !l1.Left || l1.Remaining != 1 {
		t.Fatalf("LeavePeer tg-android-1 unexpected: resp=%+v err=%v", l1, err)
	}
	l2, err := eng.LeavePeer(roomID, "web-chrome-2")
	if err != nil || !l2.Left || l2.Remaining != 0 {
		t.Fatalf("LeavePeer web-chrome-2 unexpected: resp=%+v err=%v", l2, err)
	}
	del, err := eng.DeleteRoom(roomID)
	if err != nil || !del.Deleted {
		t.Fatalf("DeleteRoom unexpected: resp=%+v err=%v", del, err)
	}
	if _, err := eng.GetRoom(roomID); !errors.Is(err, ErrRoomNotFound) {
		t.Fatalf("expected ErrRoomNotFound after DeleteRoom, got %v", err)
	}
}

// 4. Quota Tests: 30-participant voice limit & 9-publisher video+presentation limit enforcement.
func TestRoomQuotaEnforcement30VoiceAnd9Video(t *testing.T) {
	eng := newTestEngine(t, nil)

	t.Run("max_30_voice_participants", func(t *testing.T) {
		const roomID = "quota-voice-30"
		rs, err := eng.CreateRoom(CreateRoomRequest{RoomID: roomID})
		if err != nil {
			t.Fatalf("CreateRoom failed: %v", err)
		}
		if rs.MaxVoice != 30 || rs.MaxVideo != 9 {
			t.Fatalf("expected default quotas 30/9, got %d/%d", rs.MaxVoice, rs.MaxVideo)
		}

		// Join 30 voice-only peers (mix of Telegram and SDP).
		audioOffer := makeMinimalAudioOfferSDP(t, false)
		for i := 1; i <= 30; i++ {
			peerID := fmt.Sprintf("voice-peer-%02d", i)
			if i%2 == 0 {
				_, err = eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
					PeerID: peerID,
					SDP:    audioOffer,
				})
			} else {
				_, err = eng.JoinTelegramPeer(context.Background(), roomID, JoinTelegramPeerRequest{
					PeerID:  peerID,
					Payload: sampleTGPayload(fmt.Sprintf("vf%02d", i), "voice_quota_password_24ch", uint32(1000+i), false),
				})
			}
			if err != nil {
				t.Fatalf("peer %d/30 join failed unexpectedly: %v", i, err)
			}
		}

		// 31st peer MUST fail with GROUPCALL_PARTICIPANTS_TOO_MUCH (429).
		_, err = eng.JoinTelegramPeer(context.Background(), roomID, JoinTelegramPeerRequest{
			PeerID:  "voice-peer-31",
			Payload: sampleTGPayload("vf31", "voice_quota_password_24ch", 1031, false),
		})
		if !errors.Is(err, ErrParticipantsTooMuch) {
			t.Fatalf("expected ErrParticipantsTooMuch for 31st peer, got %v", err)
		}
		var sfuErr *SFUError
		if !errors.As(err, &sfuErr) || sfuErr.StatusCode != http.StatusTooManyRequests || sfuErr.Code != ErrCodeParticipantsTooMuch {
			t.Fatalf("expected 429 GROUPCALL_PARTICIPANTS_TOO_MUCH, got %+v", sfuErr)
		}

		// After 1 peer leaves, the 31st peer succeeds.
		if _, err := eng.LeavePeer(roomID, "voice-peer-01"); err != nil {
			t.Fatalf("LeavePeer failed: %v", err)
		}
		if _, err := eng.JoinTelegramPeer(context.Background(), roomID, JoinTelegramPeerRequest{
			PeerID:  "voice-peer-31",
			Payload: sampleTGPayload("vf31", "voice_quota_password_24ch", 1031, false),
		}); err != nil {
			t.Fatalf("expected 31st peer to succeed after slot freed, got %v", err)
		}
		_, _ = eng.DeleteRoom(roomID)
	})

	t.Run("max_9_video_and_presentation_publishers", func(t *testing.T) {
		const roomID = "quota-video-9"
		if _, err := eng.CreateRoom(CreateRoomRequest{RoomID: roomID}); err != nil {
			t.Fatalf("CreateRoom failed: %v", err)
		}

		// 7 camera video peers + 2 audio peers who start presentation = 9 active video/presentation streams.
		for i := 1; i <= 7; i++ {
			_, err := eng.JoinTelegramPeer(context.Background(), roomID, JoinTelegramPeerRequest{
				PeerID:   fmt.Sprintf("cam-peer-%d", i),
				HasVideo: true,
				Payload:  sampleTGPayload(fmt.Sprintf("vc%02d", i), "video_quota_password_24ch", uint32(2000+i*10), true),
			})
			if err != nil {
				t.Fatalf("cam peer %d/7 failed: %v", i, err)
			}
		}
		for i := 1; i <= 2; i++ {
			pid := fmt.Sprintf("pres-peer-%d", i)
			if _, err := eng.JoinTelegramPeer(context.Background(), roomID, JoinTelegramPeerRequest{
				PeerID:  pid,
				Payload: sampleTGPayload(fmt.Sprintf("pa%02d", i), "video_quota_password_24ch", uint32(3000+i*10), false),
			}); err != nil {
				t.Fatalf("pres peer %d audio join failed: %v", i, err)
			}
			pres := sampleTGPayload(fmt.Sprintf("ps%02d", i), "video_quota_password_24ch", uint32(4000+i*10), true)
			if _, err := eng.JoinPresentation(context.Background(), roomID, JoinPresentationRequest{
				PeerID:  pid,
				Payload: &pres,
			}); err != nil {
				t.Fatalf("pres peer %d JoinPresentation failed: %v", i, err)
			}
		}

		// 10th video publisher MUST fail with VIDEO_LIMIT_EXCEEDED (429).
		_, err := eng.JoinTelegramPeer(context.Background(), roomID, JoinTelegramPeerRequest{
			PeerID:   "cam-peer-over",
			HasVideo: true,
			Payload:  sampleTGPayload("vco1", "video_quota_password_24ch", 5000, true),
		})
		if !errors.Is(err, ErrVideoLimitExceeded) {
			t.Fatalf("expected ErrVideoLimitExceeded for 10th video publisher, got %v", err)
		}
		var sfuErr *SFUError
		if !errors.As(err, &sfuErr) || sfuErr.StatusCode != http.StatusTooManyRequests || sfuErr.Code != ErrCodeVideoLimitExceeded {
			t.Fatalf("expected 429 VIDEO_LIMIT_EXCEEDED, got %+v", sfuErr)
		}

		// Voice-only 10th participant MUST still succeed!
		if _, err := eng.JoinTelegramPeer(context.Background(), roomID, JoinTelegramPeerRequest{
			PeerID:  "voice-only-10",
			Payload: sampleTGPayload("vo10", "video_quota_password_24ch", 6000, false),
		}); err != nil {
			t.Fatalf("voice-only 10th participant should succeed under 9-video cap, got %v", err)
		}

		// Voice-only peer trying to start 10th presentation MUST fail with VIDEO_LIMIT_EXCEEDED!
		overPres := sampleTGPayload("po10", "video_quota_password_24ch", 6500, true)
		if _, err := eng.JoinPresentation(context.Background(), roomID, JoinPresentationRequest{
			PeerID:  "voice-only-10",
			Payload: &overPres,
		}); !errors.Is(err, ErrVideoLimitExceeded) {
			t.Fatalf("expected ErrVideoLimitExceeded on 10th presentation, got %v", err)
		}

		// After pres-peer-1 stops presenting, voice-only-10 can now start presentation!
		if _, err := eng.LeavePresentation(roomID, "pres-peer-1"); err != nil {
			t.Fatalf("LeavePresentation failed: %v", err)
		}
		if _, err := eng.JoinPresentation(context.Background(), roomID, JoinPresentationRequest{
			PeerID:  "voice-only-10",
			Payload: &overPres,
		}); err != nil {
			t.Fatalf("expected presentation to succeed after slot freed, got %v", err)
		}
		_, _ = eng.DeleteRoom(roomID)
	})
}

// 5. HTTP Control Server + sfu.Client E2E Test.
func TestHTTPControlServerAndClientE2E(t *testing.T) {
	const secret = "unit-test-loopback-secret-999"
	eng := newTestEngine(t, nil)
	httpSrv := NewHTTPServer(eng, HTTPServerConfig{SharedSecret: secret})
	ts := httptest.NewServer(httpSrv.Handler())
	defer ts.Close()

	// Disabled client check.
	disabled := NewClient("", "")
	if disabled.Enabled() {
		t.Fatalf("expected empty NewClient to have Enabled()==false")
	}
	var nilClient *Client
	if nilClient.Enabled() {
		t.Fatalf("expected nil Client to have Enabled()==false")
	}

	// Open GET /healthz must succeed WITHOUT X-SFU-Secret.
	noAuthClient := NewClient(ts.URL, "")
	if !noAuthClient.Enabled() {
		t.Fatalf("expected URL-configured client Enabled()==true")
	}
	health, err := noAuthClient.Health(context.Background())
	if err != nil {
		t.Fatalf("GET /healthz without secret failed: %v", err)
	}
	if health.Status != "ok" || health.Version != Version || health.MaxVoice != 30 || health.MaxVideo != 9 || health.UDPPort != eng.UDPPort() || health.TCPPort != eng.TCPPort() {
		t.Fatalf("unexpected /healthz payload: %+v", health)
	}

	// Protected /internal/* endpoints MUST reject missing or wrong X-SFU-Secret with 401.
	if _, err := noAuthClient.CreateRoom(context.Background(), CreateRoomRequest{RoomID: "unauth-room"}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized without secret, got %v", err)
	}
	wrongClient := NewClient(ts.URL, "wrong-secret")
	if _, err := wrongClient.CreateRoom(context.Background(), CreateRoomRequest{RoomID: "unauth-room"}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized with wrong secret, got %v", err)
	}

	// Authenticated client exercises full room lifecycle over loopback HTTP/JSON.
	client := NewClient(ts.URL, secret)
	ctx := context.Background()

	const roomID = "http-e2e-room"
	room, err := client.CreateRoom(ctx, CreateRoomRequest{RoomID: roomID, Title: "HTTP E2E", MaxVoice: 2, MaxVideo: 1})
	if err != nil {
		t.Fatalf("client.CreateRoom failed: %v", err)
	}
	if room.RoomID != roomID || room.MaxVoice != 2 || room.MaxVideo != 1 {
		t.Fatalf("unexpected CreateRoom response: %+v", room)
	}

	tgResp, err := client.JoinTelegramPeer(ctx, roomID, JoinTelegramPeerRequest{
		PeerID:   "http-tg-1",
		UserID:   "u1",
		HasVideo: true,
		Payload:  sampleTGPayload("htg1", "http_e2e_tg_password_24ch", 91001, true),
	})
	if err != nil {
		t.Fatalf("client.JoinTelegramPeer failed: %v", err)
	}
	if !tgResp.Response.Transport.RTCPMux || tgResp.Response.Audio == nil || tgResp.Response.Video == nil {
		t.Fatalf("unexpected JoinTelegramPeer HTTP response: %+v", tgResp)
	}

	// 2nd video peer should return HTTP 429 VIDEO_LIMIT_EXCEEDED through sfu.Client!
	if _, err := client.JoinTelegramPeer(ctx, roomID, JoinTelegramPeerRequest{
		PeerID:   "http-tg-video-over",
		HasVideo: true,
		Payload:  sampleTGPayload("htg2", "http_e2e_tg_password_24ch", 91002, true),
	}); !errors.Is(err, ErrVideoLimitExceeded) {
		t.Fatalf("expected ErrVideoLimitExceeded over HTTP, got %v", err)
	}

	// 2nd voice-only SDP peer succeeds.
	sdpOffer := makeMinimalAudioOfferSDP(t, false)
	sdpResp, err := client.JoinSDPPeer(ctx, roomID, JoinSDPPeerRequest{
		PeerID: "http-sdp-2",
		UserID: "u2",
		SDP:    sdpOffer,
	})
	if err != nil {
		t.Fatalf("client.JoinSDPPeer failed: %v", err)
	}
	if sdpResp.Type != "answer" || !strings.Contains(sdpResp.SDP, "v=0") {
		t.Fatalf("unexpected JoinSDPPeer response: %+v", sdpResp)
	}

	// 3rd peer exceeds MaxVoice=2 -> HTTP 429 GROUPCALL_PARTICIPANTS_TOO_MUCH!
	if _, err := client.JoinSDPPeer(ctx, roomID, JoinSDPPeerRequest{
		PeerID: "http-sdp-3",
		SDP:    sdpOffer,
	}); !errors.Is(err, ErrParticipantsTooMuch) {
		t.Fatalf("expected ErrParticipantsTooMuch over HTTP, got %v", err)
	}

	// Mute & unmute via HTTP.
	muteResp, err := client.SetPeerMute(ctx, roomID, SetPeerMuteRequest{PeerID: "http-tg-1", Muted: true})
	if err != nil || !muteResp.Muted {
		t.Fatalf("client.SetPeerMute failed: resp=%+v err=%v", muteResp, err)
	}

	// Renegotiate via HTTP (server offer request).
	renegResp, err := client.RenegotiateSDPPeer(ctx, roomID, RenegotiateSDPPeerRequest{
		PeerID: "http-sdp-2",
		Type:   "request_offer",
	})
	if err != nil || renegResp.Type != "offer" || renegResp.SDP == "" {
		t.Fatalf("client.RenegotiateSDPPeer failed: resp=%+v err=%v", renegResp, err)
	}

	// GetRoom & Health reflect 1 room, 2 peers.
	gotRoom, err := client.GetRoom(ctx, roomID)
	if err != nil || gotRoom.ParticipantCount != 2 {
		t.Fatalf("client.GetRoom failed: room=%+v err=%v", gotRoom, err)
	}
	health, err = client.Health(ctx)
	if err != nil || health.Rooms != 1 || health.Peers != 2 {
		t.Fatalf("unexpected health after joins: %+v err=%v", health, err)
	}

	// Leave peer, start/stop presentation (after video slot freed), delete room.
	if _, err := client.LeavePeer(ctx, roomID, LeavePeerRequest{PeerID: "http-tg-1"}); err != nil {
		t.Fatalf("client.LeavePeer failed: %v", err)
	}
	presOffer := makeMinimalAudioOfferSDP(t, true)
	presResp, err := client.JoinPresentation(ctx, roomID, JoinPresentationRequest{
		PeerID: "http-sdp-2",
		Mode:   PeerModeSDP,
		SDP:    presOffer,
	})
	if err != nil || !presResp.Active || presResp.SDP == "" {
		t.Fatalf("client.JoinPresentation failed: resp=%+v err=%v", presResp, err)
	}
	leavePresResp, err := client.LeavePresentation(ctx, roomID, LeavePresentationRequest{PeerID: "http-sdp-2"})
	if err != nil || leavePresResp.Active {
		t.Fatalf("client.LeavePresentation failed: resp=%+v err=%v", leavePresResp, err)
	}

	delResp, err := client.DeleteRoom(ctx, roomID)
	if err != nil || !delResp.Deleted {
		t.Fatalf("client.DeleteRoom failed: resp=%+v err=%v", delResp, err)
	}
	if _, err := client.GetRoom(ctx, roomID); !errors.Is(err, ErrRoomNotFound) {
		t.Fatalf("expected ErrRoomNotFound after delete, got %v", err)
	}
}

// 6. Disconnected/Failed Peer Automatic GC & Zero Goroutine Leak Verification.
func TestDisconnectedPeerGarbageCollectionAndCleanClose(t *testing.T) {
	baseGoroutines := runtime.NumGoroutine()

	disconnectedCh := make(chan PeerEvent, 8)
	eng, err := NewEngine(EngineConfig{
		MediaPort:              0,
		UseEphemeralPort:       true,
		PublicIP:               "127.0.0.1",
		DisconnectGrace:        120 * time.Millisecond,
		ICEDisconnectedTimeout: 250 * time.Millisecond,
		ICEFailedTimeout:       500 * time.Millisecond,
		ICEKeepaliveInterval:   80 * time.Millisecond,
		OnPeerEvent: func(ev PeerEvent) {
			if ev.Type == "disconnected" {
				select {
				case disconnectedCh <- ev:
				default:
				}
			}
		},
	})
	if err != nil {
		t.Fatalf("NewEngine failed: %v", err)
	}

	const roomID = "gc-room"
	if _, err := eng.CreateRoom(CreateRoomRequest{RoomID: roomID}); err != nil {
		t.Fatalf("CreateRoom failed: %v", err)
	}

	clientPC := newTestClientPC(t)
	if _, err := clientPC.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio, webrtc.RTPTransceiverInit{
		Direction: webrtc.RTPTransceiverDirectionSendrecv,
	}); err != nil {
		t.Fatalf("AddTransceiver failed: %v", err)
	}
	offer := makeClientOfferSDP(t, clientPC)
	joinResp, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
		PeerID: "ghost-peer",
		UserID: "u-ghost",
		SDP:    offer,
	})
	if err != nil {
		t.Fatalf("JoinSDPPeer failed: %v", err)
	}
	if err := clientPC.SetRemoteDescription(webrtc.SessionDescription{
		Type: webrtc.SDPTypeAnswer,
		SDP:  joinResp.SDP,
	}); err != nil {
		t.Fatalf("SetRemoteDescription failed: %v", err)
	}
	waitForPeerConnected(t, clientPC, 8*time.Second)

	// Abruptly close client PC without calling LeavePeer; SFU must detect disconnect and GC after DisconnectGrace.
	_ = clientPC.Close()

	select {
	case ev := <-disconnectedCh:
		if ev.RoomID != roomID || ev.PeerID != "ghost-peer" {
			t.Fatalf("unexpected disconnect event: %+v", ev)
		}
	case <-time.After(6 * time.Second):
		rs, _ := eng.GetRoom(roomID)
		t.Fatalf("timed out waiting for disconnected peer GC; room state=%+v", rs)
	}

	rs, err := eng.GetRoom(roomID)
	if err != nil {
		t.Fatalf("GetRoom failed: %v", err)
	}
	if rs.ParticipantCount != 0 {
		t.Fatalf("expected 0 participants after GC, got %d", rs.ParticipantCount)
	}

	if err := eng.Close(); err != nil {
		t.Fatalf("Engine.Close failed: %v", err)
	}

	// Give Pion internal socket teardown goroutines a brief moment to settle, then verify bounded goroutine count.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if runtime.NumGoroutine() <= baseGoroutines+6 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	afterGoroutines := runtime.NumGoroutine()
	if afterGoroutines > baseGoroutines+12 {
		t.Fatalf("possible goroutine leak after Engine.Close: before=%d after=%d", baseGoroutines, afterGoroutines)
	}
}

// 7. Concurrent 35-Goroutine Quota Join Race Safety Test.
func TestConcurrentQuotaJoinRaceSafety(t *testing.T) {
	eng := newTestEngine(t, nil)
	const roomID = "concurrent-quota-room"
	if _, err := eng.CreateRoom(CreateRoomRequest{RoomID: roomID}); err != nil {
		t.Fatalf("CreateRoom failed: %v", err)
	}

	const totalAttempts = 35
	var okCount atomic.Int32
	var quotaErrCount atomic.Int32
	var otherErrCount atomic.Int32

	var wg sync.WaitGroup
	wg.Add(totalAttempts)
	for i := 0; i < totalAttempts; i++ {
		idx := i
		go func() {
			defer wg.Done()
			_, err := eng.JoinTelegramPeer(context.Background(), roomID, JoinTelegramPeerRequest{
				PeerID:  fmt.Sprintf("race-peer-%02d", idx),
				Payload: sampleTGPayload(fmt.Sprintf("rp%02d", idx), "concurrent_quota_pwd_24ch", uint32(70000+idx), false),
			})
			switch {
			case err == nil:
				okCount.Add(1)
			case errors.Is(err, ErrParticipantsTooMuch):
				quotaErrCount.Add(1)
			default:
				otherErrCount.Add(1)
				t.Errorf("unexpected error for peer %d: %v", idx, err)
			}
		}()
	}
	wg.Wait()

	if okCount.Load() != 30 || quotaErrCount.Load() != 5 || otherErrCount.Load() != 0 {
		t.Fatalf("expected 30 ok / 5 quota-rejected / 0 other, got %d / %d / %d",
			okCount.Load(), quotaErrCount.Load(), otherErrCount.Load())
	}
}

// 8. Live Video RTP Forwarding + RTCP PictureLossIndication (PLI) Test.
func TestLiveVideoRTPForwardingAndRTCPPLI(t *testing.T) {
	eng := newTestEngine(t, func(cfg *EngineConfig) {
		cfg.PLICadence = 200 * time.Millisecond
	})
	const roomID = "live-video-pli-room"
	if _, err := eng.CreateRoom(CreateRoomRequest{RoomID: roomID}); err != nil {
		t.Fatalf("CreateRoom failed: %v", err)
	}

	// Peer A publishes VP8 video and listens for RTCP PLI on its RTPSender.
	pcA := newTestClientPC(t)
	videoTrackA, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{
		MimeType:  webrtc.MimeTypeVP8,
		ClockRate: 90000,
	}, "video-a", "stream-video-a")
	if err != nil {
		t.Fatalf("NewTrackLocalStaticRTP VP8 failed: %v", err)
	}
	senderA, err := pcA.AddTrack(videoTrackA)
	if err != nil {
		t.Fatalf("pcA.AddTrack VP8 failed: %v", err)
	}

	pliReceived := make(chan struct{}, 1)
	go func() {
		for {
			pkts, _, err := senderA.ReadRTCP()
			if err != nil {
				return
			}
			for _, p := range pkts {
				if _, isPLI := p.(*rtcp.PictureLossIndication); isPLI {
					select {
					case pliReceived <- struct{}{}:
					default:
					}
				}
			}
		}
	}()

	offerA := makeClientOfferSDP(t, pcA)
	joinA, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
		PeerID:   "vid-peer-a",
		HasVideo: true,
		SDP:      offerA,
	})
	if err != nil {
		t.Fatalf("JoinSDPPeer vid-peer-a failed: %v", err)
	}
	if err := pcA.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: joinA.SDP}); err != nil {
		t.Fatalf("pcA SetRemoteDescription failed: %v", err)
	}

	// Peer B subscribes to video.
	pcB := newTestClientPC(t)
	if _, err := pcB.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{
		Direction: webrtc.RTPTransceiverDirectionRecvonly,
	}); err != nil {
		t.Fatalf("pcB AddTransceiver video failed: %v", err)
	}
	videoPktCh := make(chan []byte, 64)
	pcB.OnTrack(func(remote *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		if remote.Kind() != webrtc.RTPCodecTypeVideo {
			return
		}
		for {
			pkt, _, err := remote.ReadRTP()
			if err != nil {
				return
			}
			select {
			case videoPktCh <- append([]byte(nil), pkt.Payload...):
			default:
			}
		}
	})
	offerB := makeClientOfferSDP(t, pcB)
	joinB, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
		PeerID: "vid-peer-b",
		SDP:    offerB,
	})
	if err != nil {
		t.Fatalf("JoinSDPPeer vid-peer-b failed: %v", err)
	}
	if err := pcB.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: joinB.SDP}); err != nil {
		t.Fatalf("pcB SetRemoteDescription failed: %v", err)
	}

	waitForPeerConnected(t, pcA, 8*time.Second)
	waitForPeerConnected(t, pcB, 8*time.Second)

	stopSend := make(chan struct{})
	var sendWG sync.WaitGroup
	sendWG.Add(1)
	go func() {
		defer sendWG.Done()
		var seq uint16 = 1
		var ts uint32 = 3000
		ticker := time.NewTicker(33 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stopSend:
				return
			case <-ticker.C:
				// Minimal VP8 keyframe payload descriptor (0x10) + marker bytes.
				pkt := &rtp.Packet{
					Header: rtp.Header{
						Version:        2,
						Marker:         true,
						PayloadType:    100,
						SequenceNumber: seq,
						Timestamp:      ts,
						SSRC:           0x87654321,
					},
					Payload: []byte{0x10, 0x00, 0x9D, 0x01, 0x2A, 0xDE, 0xAD},
				}
				_ = videoTrackA.WriteRTP(pkt)
				seq++
				ts += 3000
			}
		}
	}()
	defer func() {
		close(stopSend)
		sendWG.Wait()
	}()

	// Assert Peer B receives forwarded VP8 video RTP packets.
	received := 0
	deadline := time.After(5 * time.Second)
	for received < 3 {
		select {
		case payload := <-videoPktCh:
			if len(payload) >= 7 && payload[5] == 0xDE && payload[6] == 0xAD {
				received++
			}
		case <-deadline:
			t.Fatalf("timed out waiting for forwarded VP8 video RTP packets (got %d)", received)
		}
	}

	// Assert Peer A receives RTCP PictureLossIndication from SFU.
	select {
	case <-pliReceived:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for RTCP PLI on video publisher")
	}
}
