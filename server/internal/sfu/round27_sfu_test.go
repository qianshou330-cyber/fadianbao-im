package sfu

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/interceptor"
	"github.com/pion/rtp"
	"github.com/pion/sdp/v3"
	"github.com/pion/webrtc/v4"
)

func sampleIOSSimulcastTGPayload(ufrag, pwd string, audioSSRC uint32) GroupJoinPayload {
	// Official iOS tgcalls sends 6 pre-allocated simulcast/repair ssrc-groups even on voice-only join.
	v1 := audioSSRC + 100
	v2 := audioSSRC + 101
	v3 := audioSSRC + 102
	r1 := audioSSRC + 200
	r2 := audioSSRC + 201
	r3 := audioSSRC + 202
	f1 := audioSSRC + 300
	f2 := audioSSRC + 301
	return GroupJoinPayload{
		Ufrag: ufrag,
		Pwd:   pwd,
		Fingerprints: []TGFingerprint{
			{
				Hash:        "sha-256",
				Setup:       "active",
				Fingerprint: testFingerprintSHA256,
			},
		},
		SSRC: audioSSRC,
		Video: &TGJoinVideoSection{
			SSRCGroups: []TGSSRCGroup{
				{Semantics: "SIM", Sources: []uint32{v1, v2, v3}},
				{Semantics: "FID", Sources: []uint32{v1, r1}},
				{Semantics: "FID", Sources: []uint32{v2, r2}},
				{Semantics: "FID", Sources: []uint32{v3, r3}},
				{Semantics: "FEC-FR", Sources: []uint32{v1, f1}},
				{Semantics: "FEC-FR", Sources: []uint32{v2, f2}},
			},
		},
	}
}

//  1. P0-SFU-1 & P0-SFU-2: Pinned tgcalls PT table (111 / 100-101 / 102-103 / 104-105 / 106-107)
//     with ZERO stale VP8=96 or H264=102 conflicts, plus video.endpoint on voice-only & presentation joins.
func TestRound27PinnedTGCallsPTTableAndVideoEndpoint(t *testing.T) {
	eng := newTestEngine(t, nil)
	const roomID = "r27-pt-endpoint"
	if _, err := eng.CreateRoom(CreateRoomRequest{RoomID: roomID}); err != nil {
		t.Fatalf("CreateRoom failed: %v", err)
	}

	voicePayload := sampleTGPayload("r27pt1", "round27_pinned_pt_pwd_24ch", 41001, false)
	offerSDP, err := TelegramJoinPayloadToOfferSDP(voicePayload, TelegramSDPOptions{IncludeVideo: true})
	if err != nil {
		t.Fatalf("TelegramJoinPayloadToOfferSDP failed: %v", err)
	}

	for _, want := range []string{
		"a=rtpmap:111 opus/48000/2",
		"a=fmtp:111 minptime=10;useinbandfec=1",
		"a=rtcp-fb:111 transport-cc",
		"a=rtpmap:100 VP8/90000",
		"a=rtpmap:101 rtx/90000",
		"a=fmtp:101 apt=100",
		"a=rtpmap:102 VP9/90000",
		"a=fmtp:102 profile-id=0",
		"a=rtpmap:103 rtx/90000",
		"a=fmtp:103 apt=102",
		"a=rtpmap:104 H264/90000",
		"a=fmtp:104 level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f",
		"a=rtpmap:105 rtx/90000",
		"a=fmtp:105 apt=104",
		"a=rtpmap:106 H264/90000",
		"a=fmtp:106 level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42001f",
		"a=rtpmap:107 rtx/90000",
		"a=fmtp:107 apt=106",
	} {
		if !strings.Contains(offerSDP, want) {
			t.Fatalf("offer SDP missing %q:\n%s", want, offerSDP)
		}
	}
	for _, forbidden := range []string{
		"a=rtpmap:96 VP8",
		"a=rtpmap:97 rtx",
		"a=fmtp:97 apt=96",
		"a=rtpmap:102 H264",
	} {
		if strings.Contains(offerSDP, forbidden) {
			t.Fatalf("offer SDP contains stale/conflicting codec %q:\n%s", forbidden, offerSDP)
		}
	}

	// Voice-only join with OfferIncludeVideo=true MUST negotiate m=video and populate video.endpoint="v_<peerID>"
	// while keeping Participant.HasVideo=false (zero video quota consumed).
	joinResp, err := eng.JoinTelegramPeer(context.Background(), roomID, JoinTelegramPeerRequest{
		PeerID:            "u_ios_voice",
		UserID:            "u_ios_voice",
		HasVideo:          false,
		OfferIncludeVideo: true,
		Payload:           voicePayload,
	})
	if err != nil {
		t.Fatalf("JoinTelegramPeer voice-only with OfferIncludeVideo failed: %v", err)
	}
	if joinResp.Participant.HasVideo {
		t.Fatalf("expected HasVideo=false on voice-only join, got true")
	}
	if joinResp.Response.Video == nil {
		t.Fatalf("expected non-nil Response.Video when OfferIncludeVideo=true")
	}
	if joinResp.Response.Video.Endpoint != "v_u_ios_voice" {
		t.Fatalf("expected video.endpoint=v_u_ios_voice, got %q", joinResp.Response.Video.Endpoint)
	}

	// Verify pinned PT map in AnswerSDPToTelegramJoinResponse JSON.
	ptByID := make(map[uint8]TGPayloadType, len(joinResp.Response.Video.PayloadTypes))
	for _, pt := range joinResp.Response.Video.PayloadTypes {
		ptByID[pt.ID] = pt
	}
	if _, has96 := ptByID[96]; has96 {
		t.Fatalf("stale PT 96 must not appear in response video payload-types: %+v", joinResp.Response.Video.PayloadTypes)
	}
	if pt, ok := ptByID[100]; !ok || !strings.EqualFold(pt.Name, "VP8") {
		t.Fatalf("expected PT 100=VP8, got %+v", pt)
	}
	if pt, ok := ptByID[101]; !ok || !strings.EqualFold(pt.Name, "rtx") || pt.Parameters["apt"] != "100" {
		t.Fatalf("expected PT 101=rtx(apt=100), got %+v", pt)
	}
	if pt, ok := ptByID[102]; !ok || !strings.EqualFold(pt.Name, "VP9") || pt.Parameters["profile-id"] != "0" {
		t.Fatalf("expected PT 102=VP9(profile-id=0), got %+v", pt)
	}
	if pt, ok := ptByID[103]; !ok || !strings.EqualFold(pt.Name, "rtx") || pt.Parameters["apt"] != "102" {
		t.Fatalf("expected PT 103=rtx(apt=102), got %+v", pt)
	}
	if pt, ok := ptByID[104]; !ok || !strings.EqualFold(pt.Name, "H264") || pt.Parameters["profile-level-id"] != "42e01f" {
		t.Fatalf("expected PT 104=H264(42e01f), got %+v", pt)
	}
	if pt, ok := ptByID[105]; !ok || !strings.EqualFold(pt.Name, "rtx") || pt.Parameters["apt"] != "104" {
		t.Fatalf("expected PT 105=rtx(apt=104), got %+v", pt)
	}

	// Verify presentation join populates video.endpoint="p_<peerID>" and real non-audio PresentationSSRCs.
	presPayload := sampleTGPayload("r27pr1", "round27_pres_pwd_24chars!!", 99001, true)
	presResp, err := eng.JoinPresentation(context.Background(), roomID, JoinPresentationRequest{
		PeerID:  "u_ios_voice",
		Payload: &presPayload,
	})
	if err != nil {
		t.Fatalf("JoinPresentation failed: %v", err)
	}
	if presResp.Response == nil || presResp.Response.Video == nil {
		t.Fatalf("expected presentation Response.Video")
	}
	if presResp.Response.Video.Endpoint != "p_u_ios_voice" {
		t.Fatalf("expected presentation video.endpoint=p_u_ios_voice, got %q", presResp.Response.Video.Endpoint)
	}
	for _, ps := range presResp.Participant.PresentationSSRCs {
		if ps == 41001 {
			t.Fatalf("presentation SSRC must never equal main audio SSRC 41001")
		}
	}
}

//  2. P0-SFU-4: 12 voice-only iOS peers each sending 6 simulcast ssrc-groups MUST ALL join cleanly
//     without consuming maxVideo=9 quota, while a 10th active HasVideo=true publisher IS rejected.
func TestRound27DecoupledOfferIncludeVideoFromMaxVideo9Quota(t *testing.T) {
	eng := newTestEngine(t, nil)
	const roomID = "r27-ios-simulcast-quota"
	if _, err := eng.CreateRoom(CreateRoomRequest{RoomID: roomID}); err != nil {
		t.Fatalf("CreateRoom failed: %v", err)
	}

	// Join 12 voice-only iOS peers with 6 simulcast ssrc-groups each and HasVideo=false.
	for i := 1; i <= 12; i++ {
		pid := fmt.Sprintf("ios-voice-%02d", i)
		payload := sampleIOSSimulcastTGPayload(fmt.Sprintf("ios%02d", i), "ios_simulcast_password_24", uint32(500000+i*1000))
		resp, err := eng.JoinTelegramPeer(context.Background(), roomID, JoinTelegramPeerRequest{
			PeerID:            pid,
			UserID:            pid,
			HasVideo:          false,
			OfferIncludeVideo: true,
			Payload:           payload,
		})
		if err != nil {
			t.Fatalf("voice-only iOS peer %d/12 failed unexpectedly: %v", i, err)
		}
		if resp.Participant.HasVideo {
			t.Fatalf("voice-only iOS peer %d should have HasVideo=false", i)
		}
		if resp.Response.Video == nil || resp.Response.Video.Endpoint != "v_"+pid {
			t.Fatalf("voice-only iOS peer %d expected negotiated video.endpoint=v_%s, got %+v", i, pid, resp.Response.Video)
		}
		if len(resp.Participant.VideoSSRCGroups) != 6 {
			t.Fatalf("expected 6 preserved simulcast ssrc-groups for %s, got %d", pid, len(resp.Participant.VideoSSRCGroups))
		}
	}

	rs, err := eng.GetRoom(roomID)
	if err != nil {
		t.Fatalf("GetRoom failed: %v", err)
	}
	if rs.ParticipantCount != 12 || rs.VideoCount != 0 {
		t.Fatalf("expected 12 voice participants and 0 active video streams, got %d / %d", rs.ParticipantCount, rs.VideoCount)
	}

	// Enable active video on 9 peers via UpdatePeerMedia -> all 9 succeed!
	tTrue := true
	tFalse := false
	for i := 1; i <= 9; i++ {
		pid := fmt.Sprintf("ios-voice-%02d", i)
		upd, err := eng.UpdatePeerMedia(roomID, UpdatePeerMediaRequest{PeerID: pid, HasVideo: &tTrue})
		if err != nil {
			t.Fatalf("UpdatePeerMedia(true) %d/9 failed: %v", i, err)
		}
		if !upd.HasVideo || !upd.Participant.HasVideo {
			t.Fatalf("expected HasVideo=true for %s", pid)
		}
	}

	// 10th active video toggle via UpdatePeerMedia MUST fail with ErrVideoLimitExceeded!
	if _, err := eng.UpdatePeerMedia(roomID, UpdatePeerMediaRequest{PeerID: "ios-voice-10", HasVideo: &tTrue}); !errors.Is(err, ErrVideoLimitExceeded) {
		t.Fatalf("expected ErrVideoLimitExceeded on 10th UpdatePeerMedia(true), got %v", err)
	}
	// 10th active video join via JoinTelegramPeer(HasVideo: true) MUST also fail with ErrVideoLimitExceeded!
	if _, err := eng.JoinTelegramPeer(context.Background(), roomID, JoinTelegramPeerRequest{
		PeerID:            "ios-cam-over",
		HasVideo:          true,
		OfferIncludeVideo: true,
		Payload:           sampleIOSSimulcastTGPayload("camo1", "ios_simulcast_password_24", 699000),
	}); !errors.Is(err, ErrVideoLimitExceeded) {
		t.Fatalf("expected ErrVideoLimitExceeded on 10th active video join, got %v", err)
	}

	// Turning off 1 active video publisher frees a slot for peer 10!
	if _, err := eng.UpdatePeerMedia(roomID, UpdatePeerMediaRequest{PeerID: "ios-voice-01", HasVideo: &tFalse}); err != nil {
		t.Fatalf("UpdatePeerMedia(false) failed: %v", err)
	}
	if _, err := eng.UpdatePeerMedia(roomID, UpdatePeerMediaRequest{PeerID: "ios-voice-10", HasVideo: &tTrue}); err != nil {
		t.Fatalf("expected peer 10 UpdatePeerMedia(true) to succeed after slot freed, got %v", err)
	}
}

// buildSyntheticTGAnswerSDP mirrors tgcalls's local Answer SDP construction from GroupJoinResponsePayload
// plus known remote speaker audio SSRCs so a real Pion PeerConnection acts as a live tgcalls receiver.
func buildSyntheticTGAnswerSDP(t *testing.T, resp GroupJoinResponsePayload, clientOfferSDP string, expectedSpeakerSSRCs []uint32) string {
	t.Helper()
	var parsedOffer sdp.SessionDescription
	if err := parsedOffer.UnmarshalString(clientOfferSDP); err != nil {
		t.Fatalf("parse client offer SDP: %v", err)
	}
	if len(resp.Transport.Fingerprints) == 0 || len(resp.Transport.Candidates) == 0 {
		t.Fatalf("response missing fingerprints or candidates: %+v", resp.Transport)
	}
	fp := resp.Transport.Fingerprints[0]
	var udpCand TGICECandidate
	for _, c := range resp.Transport.Candidates {
		if c.Protocol == "udp" {
			udpCand = c
			break
		}
	}
	if udpCand.IP == "" {
		t.Fatalf("no UDP candidate in response: %+v", resp.Transport.Candidates)
	}

	var mids []string
	for i := range parsedOffer.MediaDescriptions {
		mids = append(mids, strconv.Itoa(i))
	}

	var b strings.Builder
	wl := func(line string) {
		b.WriteString(line)
		b.WriteString("\r\n")
	}
	wl("v=0")
	wl("o=- 7777777 2 IN IP4 127.0.0.1")
	wl("s=-")
	wl("t=0 0")
	wl("a=ice-lite")
	wl("a=group:BUNDLE " + strings.Join(mids, " "))
	wl("a=msid-semantic: WMS *")

	for i, md := range parsedOffer.MediaDescriptions {
		mid := strconv.Itoa(i)
		if v, ok := md.Attribute("mid"); ok {
			mid = v
		}
		wl("m=audio 9 UDP/TLS/RTP/SAVPF 111")
		wl("c=IN IP4 " + udpCand.IP)
		wl("a=rtcp:9 IN IP4 0.0.0.0")
		wl("a=ice-ufrag:" + resp.Transport.Ufrag)
		wl("a=ice-pwd:" + resp.Transport.Pwd)
		wl(fmt.Sprintf("a=fingerprint:%s %s", fp.Hash, fp.Fingerprint))
		wl("a=setup:" + fp.Setup)
		wl("a=mid:" + mid)
		wl("a=extmap:1 " + sdp.AudioLevelURI)
		wl("a=extmap:3 " + sdp.TransportCCURI)
		if i == 0 {
			wl("a=sendrecv")
		} else {
			wl("a=sendonly")
		}
		wl("a=rtcp-mux")
		wl("a=rtpmap:111 opus/48000/2")
		wl("a=rtcp-fb:111 transport-cc")
		wl("a=fmtp:111 minptime=10;useinbandfec=1")
		if i == 0 {
			wl(fmt.Sprintf("a=candidate:%s 1 udp %s %s %s typ host", udpCand.Foundation, udpCand.Priority, udpCand.IP, udpCand.Port))
		}
		if i < len(expectedSpeakerSSRCs) && expectedSpeakerSSRCs[i] != 0 {
			ssrc := expectedSpeakerSSRCs[i]
			wl(fmt.Sprintf("a=ssrc:%d cname:spk-%d", ssrc, ssrc))
			wl(fmt.Sprintf("a=ssrc:%d msid:tg-remote-%d tg-track-%d", ssrc, ssrc, ssrc))
		}
	}
	return b.String()
}

func extractTGJoinFromOfferSDP(t *testing.T, offerSDP string, ssrc uint32) GroupJoinPayload {
	t.Helper()
	var parsed sdp.SessionDescription
	if err := parsed.UnmarshalString(offerSDP); err != nil {
		t.Fatalf("parse offer: %v", err)
	}
	var ufrag, pwd, fpHash, fpVal string
	scanAttrs := func(attrs []sdp.Attribute) {
		for _, a := range attrs {
			switch a.Key {
			case "ice-ufrag":
				if ufrag == "" {
					ufrag = a.Value
				}
			case "ice-pwd":
				if pwd == "" {
					pwd = a.Value
				}
			case "fingerprint":
				parts := strings.Fields(a.Value)
				if len(parts) >= 2 && fpHash == "" {
					fpHash = strings.ToLower(parts[0])
					fpVal = parts[1]
				}
			}
		}
	}
	scanAttrs(parsed.Attributes)
	for _, md := range parsed.MediaDescriptions {
		scanAttrs(md.Attributes)
	}
	return GroupJoinPayload{
		Ufrag: ufrag,
		Pwd:   pwd,
		Fingerprints: []TGFingerprint{
			{Hash: fpHash, Setup: "active", Fingerprint: fpVal},
		},
		SSRC: ssrc,
	}
}

//  3. P0-SFU-3: Multi-speaker concurrent Opus forwarding on distinct pre-allocated outbound slots
//     over live DTLS-SRTP with deterministic per-speaker SSRC mapping and ZERO Opus collision.
func TestRound27MultiSpeakerConcurrentOpusZeroCollision(t *testing.T) {
	eng := newTestEngine(t, nil)
	const roomID = "r27-multi-speaker-opus"
	if _, err := eng.CreateRoom(CreateRoomRequest{RoomID: roomID}); err != nil {
		t.Fatalf("CreateRoom failed: %v", err)
	}

	// Join Speaker 1 and Speaker 2 as real Pion Opus senders.
	makeSpeaker := func(peerID, userID string) (*webrtc.PeerConnection, *webrtc.TrackLocalStaticRTP, uint32) {
		pc := newTestClientPC(t)
		tr, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{
			MimeType:    webrtc.MimeTypeOpus,
			ClockRate:   48000,
			Channels:    2,
			SDPFmtpLine: "minptime=10;useinbandfec=1",
		}, "aud-"+peerID, "stream-"+peerID)
		if err != nil {
			t.Fatalf("NewTrackLocalStaticRTP %s: %v", peerID, err)
		}
		if _, err := pc.AddTrack(tr); err != nil {
			t.Fatalf("AddTrack %s: %v", peerID, err)
		}
		offer := makeClientOfferSDP(t, pc)
		joinResp, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
			PeerID: peerID,
			UserID: userID,
			SDP:    offer,
		})
		if err != nil {
			t.Fatalf("JoinSDPPeer %s: %v", peerID, err)
		}
		if err := pc.SetRemoteDescription(webrtc.SessionDescription{
			Type: webrtc.SDPTypeAnswer,
			SDP:  joinResp.SDP,
		}); err != nil {
			t.Fatalf("SetRemoteDescription %s: %v", peerID, err)
		}
		if joinResp.Participant.OutboundAudioSSRC == 0 {
			t.Fatalf("expected non-zero deterministic OutboundAudioSSRC for %s", peerID)
		}
		return pc, tr, joinResp.Participant.OutboundAudioSSRC
	}

	pcSpk1, trSpk1, ssrc1 := makeSpeaker("spk-1", "u_alice")
	pcSpk2, trSpk2, ssrc2 := makeSpeaker("spk-2", "u_bob")
	if ssrc1 == ssrc2 {
		t.Fatalf("expected distinct OutboundAudioSSRC for spk-1 and spk-2, both got %d", ssrc1)
	}

	// Join a live Telegram tgcalls-style subscriber PC expecting TWO separate SSRC-demuxed Opus streams.
	pcTG := newTestClientPC(t)
	if _, err := pcTG.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio, webrtc.RTPTransceiverInit{
		Direction: webrtc.RTPTransceiverDirectionSendrecv,
	}); err != nil {
		t.Fatalf("pcTG transceiver 0: %v", err)
	}
	if _, err := pcTG.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio, webrtc.RTPTransceiverInit{
		Direction: webrtc.RTPTransceiverDirectionRecvonly,
	}); err != nil {
		t.Fatalf("pcTG transceiver 1: %v", err)
	}

	var mu sync.Mutex
	markersBySSRC := map[uint32]map[byte]int{}
	var spk1CleanCount, spk2CleanCount atomic.Int32
	pcTG.OnTrack(func(remote *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		gotSSRC := uint32(remote.SSRC())
		for {
			pkt, _, err := remote.ReadRTP()
			if err != nil {
				return
			}
			if len(pkt.Payload) >= 4 {
				marker := pkt.Payload[3]
				mu.Lock()
				if markersBySSRC[gotSSRC] == nil {
					markersBySSRC[gotSSRC] = map[byte]int{}
				}
				markersBySSRC[gotSSRC][marker]++
				mu.Unlock()
				if gotSSRC == ssrc1 && marker == 0x11 {
					spk1CleanCount.Add(1)
				}
				if gotSSRC == ssrc2 && marker == 0x22 {
					spk2CleanCount.Add(1)
				}
			}
		}
	})

	tgClientOffer := makeClientOfferSDP(t, pcTG)
	tgPayload := extractTGJoinFromOfferSDP(t, tgClientOffer, 777001)
	tgJoin, err := eng.JoinTelegramPeer(context.Background(), roomID, JoinTelegramPeerRequest{
		PeerID:  "tg-listener",
		UserID:  "u_tg_listener",
		Payload: tgPayload,
	})
	if err != nil {
		t.Fatalf("JoinTelegramPeer tg-listener failed: %v", err)
	}
	synthAnswer := buildSyntheticTGAnswerSDP(t, tgJoin.Response, tgClientOffer, []uint32{ssrc1, ssrc2})
	if err := pcTG.SetRemoteDescription(webrtc.SessionDescription{
		Type: webrtc.SDPTypeAnswer,
		SDP:  synthAnswer,
	}); err != nil {
		t.Fatalf("pcTG SetRemoteDescription synthetic tgcalls answer failed: %v", err)
	}

	waitForPeerConnected(t, pcSpk1, 8*time.Second)
	waitForPeerConnected(t, pcSpk2, 8*time.Second)
	waitForPeerConnected(t, pcTG, 8*time.Second)

	// Simultaneously stream Opus packets from BOTH speakers!
	stop := make(chan struct{})
	var wg sync.WaitGroup
	pump := func(tr *webrtc.TrackLocalStaticRTP, marker byte, initSeq uint16) {
		defer wg.Done()
		seq := initSeq
		ts := uint32(960)
		aleBytes, _ := (rtp.AudioLevelExtension{Voice: true, Level: 10}).Marshal()
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				pkt := &rtp.Packet{
					Header: rtp.Header{
						Version:        2,
						PayloadType:    111,
						SequenceNumber: seq,
						Timestamp:      ts,
					},
					Payload: []byte{0xF8, 0xFF, 0xFE, marker, byte(seq), byte(seq >> 8)},
				}
				_ = pkt.SetExtension(1, aleBytes)
				_ = tr.WriteRTP(pkt)
				seq++
				ts += 960
			}
		}
	}
	wg.Add(2)
	go pump(trSpk1, 0x11, 1000)
	go pump(trSpk2, 0x22, 2000)
	defer func() {
		close(stop)
		wg.Wait()
	}()

	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		if spk1CleanCount.Load() >= 5 && spk2CleanCount.Load() >= 5 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if spk1CleanCount.Load() < 5 || spk2CleanCount.Load() < 5 {
		mu.Lock()
		t.Fatalf("timed out waiting for concurrent multi-SSRC Opus packets; spk1=%d spk2=%d map=%+v",
			spk1CleanCount.Load(), spk2CleanCount.Load(), markersBySSRC)
		mu.Unlock()
	}

	// Strictly verify ZERO cross-speaker Opus collision on either SSRC!
	mu.Lock()
	if markersBySSRC[ssrc1][0x22] != 0 || markersBySSRC[ssrc2][0x11] != 0 {
		t.Fatalf("detected Opus SSRC collision across concurrent speakers: %+v", markersBySSRC)
	}
	mu.Unlock()

	// Verify inside SFU that tg-listener pre-allocated >= 8 audio slots and assigned 2 distinct subSlots.
	r, err := eng.lookupRoom(roomID)
	if err != nil {
		t.Fatalf("lookupRoom: %v", err)
	}
	r.mu.RLock()
	tgPeer := r.peers["tg-listener"]
	r.mu.RUnlock()
	tgPeer.mu.Lock()
	slotCount := len(tgPeer.standbyAudio)
	distinctSlots := map[*subSlot]struct{}{}
	for _, s := range tgPeer.subs {
		if s.kind == webrtc.RTPCodecTypeAudio {
			distinctSlots[s] = struct{}{}
		}
	}
	tgPeer.mu.Unlock()
	if slotCount < DefaultTelegramAudioRecvSlots {
		t.Fatalf("expected >= %d pre-allocated audio slots, got %d", DefaultTelegramAudioRecvSlots, slotCount)
	}
	if len(distinctSlots) != 2 {
		t.Fatalf("expected 2 distinct exclusive outbound audio slots for 2 speakers, got %d", len(distinctSlots))
	}
}

//  4. P0-SFU-3: Deterministic Web A Stream IDs (`fdb-u-<uid>-aud`, `fdb-u-<uid>-cam`, `fdb-u-<uid>-scr`)
//     forwarded to Web A SDP peers for audio, camera video, and screen-share presentation.
func TestRound27WebAStreamIDsCamScrAud(t *testing.T) {
	eng := newTestEngine(t, nil)
	const roomID = "r27-weba-stream-ids"
	if _, err := eng.CreateRoom(CreateRoomRequest{RoomID: roomID}); err != nil {
		t.Fatalf("CreateRoom failed: %v", err)
	}

	// Publisher Alice publishes live audio + camera video + presentation video.
	pcAlice := newTestClientPC(t)
	audTrack, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{
		MimeType:    webrtc.MimeTypeOpus,
		ClockRate:   48000,
		Channels:    2,
		SDPFmtpLine: "minptime=10;useinbandfec=1",
	}, "alice-aud", "alice-stream")
	if err != nil {
		t.Fatalf("audTrack: %v", err)
	}
	camTrack, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{
		MimeType:  webrtc.MimeTypeVP8,
		ClockRate: 90000,
	}, "alice-cam", "alice-stream")
	if err != nil {
		t.Fatalf("camTrack: %v", err)
	}
	if _, err := pcAlice.AddTrack(audTrack); err != nil {
		t.Fatalf("AddTrack aud: %v", err)
	}
	if _, err := pcAlice.AddTrack(camTrack); err != nil {
		t.Fatalf("AddTrack cam: %v", err)
	}
	offerAlice := makeClientOfferSDP(t, pcAlice)
	joinAlice, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
		PeerID:   "u_alice",
		UserID:   "u_alice",
		HasVideo: true,
		SDP:      offerAlice,
	})
	if err != nil {
		t.Fatalf("JoinSDPPeer Alice: %v", err)
	}
	if err := pcAlice.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: joinAlice.SDP}); err != nil {
		t.Fatalf("pcAlice SetRemoteDescription: %v", err)
	}

	// Alice also starts screen-share presentation.
	pcAlicePres := newTestClientPC(t)
	scrTrack, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{
		MimeType:  webrtc.MimeTypeVP8,
		ClockRate: 90000,
	}, "alice-scr", "alice-screen-stream")
	if err != nil {
		t.Fatalf("scrTrack: %v", err)
	}
	if _, err := pcAlicePres.AddTrack(scrTrack); err != nil {
		t.Fatalf("AddTrack scr: %v", err)
	}
	offerPres := makeClientOfferSDP(t, pcAlicePres)
	presResp, err := eng.JoinPresentation(context.Background(), roomID, JoinPresentationRequest{
		PeerID: "u_alice",
		Mode:   PeerModeSDP,
		SDP:    offerPres,
	})
	if err != nil {
		t.Fatalf("JoinPresentation Alice: %v", err)
	}
	if err := pcAlicePres.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: presResp.SDP}); err != nil {
		t.Fatalf("pcAlicePres SetRemoteDescription: %v", err)
	}

	waitForPeerConnected(t, pcAlice, 8*time.Second)
	waitForPeerConnected(t, pcAlicePres, 8*time.Second)

	// Send RTP on all 3 tracks so SFU OnTrack registers audio, camera, and screen-share published tracks.
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		var seq uint16 = 1
		var ts uint32 = 960
		ticker := time.NewTicker(25 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				_ = audTrack.WriteRTP(&rtp.Packet{
					Header:  rtp.Header{Version: 2, PayloadType: 111, SequenceNumber: seq, Timestamp: ts},
					Payload: []byte{0xF8, 0xFF, 0xFE, 0x01},
				})
				_ = camTrack.WriteRTP(&rtp.Packet{
					Header:  rtp.Header{Version: 2, Marker: true, PayloadType: 100, SequenceNumber: seq, Timestamp: ts * 3},
					Payload: []byte{0x10, 0x00, 0x9D, 0x01, 0x2A, 0xCA, 0xFE},
				})
				_ = scrTrack.WriteRTP(&rtp.Packet{
					Header:  rtp.Header{Version: 2, Marker: true, PayloadType: 100, SequenceNumber: seq, Timestamp: ts * 3},
					Payload: []byte{0x10, 0x00, 0x9D, 0x01, 0x2A, 0x5C, 0xEE},
				})
				seq++
				ts += 960
			}
		}
	}()
	defer func() {
		close(stop)
		wg.Wait()
	}()

	// Wait until SFU has registered all 3 published tracks for u_alice.
	r, _ := eng.lookupRoom(roomID)
	waitDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(waitDeadline) {
		r.mu.RLock()
		ap := r.peers["u_alice"]
		r.mu.RUnlock()
		ap.mu.Lock()
		nPub := len(ap.published)
		ap.mu.Unlock()
		if nPub >= 3 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	// Now Web A Peer Bob joins with 1 audio + 2 video recv transceivers and inspects his Answer SDP msid lines.
	pcBob := newTestClientPC(t)
	_, _ = pcBob.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly})
	_, _ = pcBob.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly})
	_, _ = pcBob.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly})
	offerBob := makeClientOfferSDP(t, pcBob)

	joinBob, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
		PeerID: "u_bob",
		UserID: "u_bob",
		SDP:    offerBob,
	})
	if err != nil {
		t.Fatalf("JoinSDPPeer Bob: %v", err)
	}

	combinedSDP := joinBob.SDP
	if joinBob.NeedsRenegotiation {
		if reOffer, rErr := eng.RenegotiateSDPPeer(context.Background(), roomID, RenegotiateSDPPeerRequest{
			PeerID: "u_bob",
			Type:   "request_offer",
		}); rErr == nil {
			combinedSDP += "\n" + reOffer.SDP
		}
	}

	for _, wantStreamID := range []string{
		"fdb-u-u_alice-aud",
		"fdb-u-u_alice-cam",
		"fdb-u-u_alice-scr",
	} {
		if !strings.Contains(combinedSDP, wantStreamID) {
			t.Fatalf("expected Web A SDP to contain deterministic StreamID %q:\n%s", wantStreamID, combinedSDP)
		}
	}

	// Also verify UpdatePeerMedia over HTTP control plane via sfu.Client.
	rawCheck, _ := json.Marshal(joinAlice.Participant)
	if !strings.Contains(string(rawCheck), `"outbound_audio_ssrc"`) {
		t.Fatalf("expected outbound_audio_ssrc serialized in ParticipantState JSON: %s", string(rawCheck))
	}
}

//  5. D1: Pre-advertised video/presentation SSRC alignment, FID/FEC-FR RTX exclusion,
//     presentation-only JoinSDPPeer routing, no implicit video promotion, and RenegotiateSDPPeer SSRC + rollback.
func TestRound27PreAdvertisedVideoSSRCAlignmentAndFIDExclusion(t *testing.T) {
	t.Run("inspectOfferSDP_excludes_FID_and_FECFR_repair_ssrcs", func(t *testing.T) {
		rawSDP := strings.Join([]string{
			"v=0",
			"o=- 12345 2 IN IP4 127.0.0.1",
			"s=-",
			"t=0 0",
			"a=group:BUNDLE 0 1",
			"m=audio 9 UDP/TLS/RTP/SAVPF 111",
			"c=IN IP4 0.0.0.0",
			"a=mid:0",
			"a=sendrecv",
			"a=rtpmap:111 opus/48000/2",
			"a=ssrc:11111 cname:test",
			"m=video 9 UDP/TLS/RTP/SAVPF 100 101",
			"c=IN IP4 0.0.0.0",
			"a=mid:1",
			"a=sendrecv",
			"a=rtpmap:100 VP8/90000",
			"a=rtpmap:101 rtx/90000",
			"a=fmtp:101 apt=100",
			"a=ssrc-group:SIM 22221 22223",
			"a=ssrc-group:FID 22221 22222",
			"a=ssrc-group:FID 22223 22224",
			"a=ssrc-group:FEC-FR 22221 22225",
			"a=ssrc:22221 cname:test",
			"a=ssrc:22222 cname:test",
			"a=ssrc:22223 cname:test",
			"a=ssrc:22224 cname:test",
			"a=ssrc:22225 cname:test",
			"",
		}, "\r\n")

		summary, err := inspectOfferSDP(rawSDP)
		if err != nil {
			t.Fatalf("inspectOfferSDP: %v", err)
		}
		if len(summary.videoSSRCs) != 2 || summary.videoSSRCs[0] != 22221 || summary.videoSSRCs[1] != 22223 {
			t.Fatalf("expected only primary non-repair video SSRCs [22221 22223], got %v", summary.videoSSRCs)
		}
	})

	t.Run("JoinSDPPeer_no_implicit_video_and_pres_only_routing", func(t *testing.T) {
		eng := newTestEngine(t, nil)
		const roomID = "r27-d1-join-routing"
		if _, err := eng.CreateRoom(CreateRoomRequest{RoomID: roomID}); err != nil {
			t.Fatalf("CreateRoom: %v", err)
		}

		// 1) Offer with sendrecv video track, but HasVideo=false & HasPresentation=false -> MUST stay HasVideo=false!
		pcVoice := newTestClientPC(t)
		audTr, _ := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}, "a1", "s1")
		vidTr, _ := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, "v1", "s1")
		_, _ = pcVoice.AddTrack(audTr)
		_, _ = pcVoice.AddTrack(vidTr)
		offerVoice := makeClientOfferSDP(t, pcVoice)

		respVoice, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
			PeerID:          "web-voice-only",
			UserID:          "web-voice-only",
			HasVideo:        false,
			HasPresentation: false,
			SDP:             offerVoice,
		})
		if err != nil {
			t.Fatalf("JoinSDPPeer voice-only: %v", err)
		}
		if respVoice.Participant.HasVideo || len(respVoice.Participant.VideoSSRCs) != 0 {
			t.Fatalf("expected HasVideo=false and empty VideoSSRCs, got hasVideo=%v ssrcs=%v",
				respVoice.Participant.HasVideo, respVoice.Participant.VideoSSRCs)
		}

		// 2) Presentation-only JoinSDPPeer(HasVideo=false, HasPresentation=true) puts SDP video SSRCs in PresentationSSRCs!
		pcPres := newTestClientPC(t)
		scrTr, _ := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, "scr-1", "screen-1")
		_, _ = pcPres.AddTrack(scrTr)
		offerPres := makeClientOfferSDP(t, pcPres)
		sumPres, err := inspectOfferSDP(offerPres)
		if err != nil || len(sumPres.videoSSRCs) == 0 {
			t.Fatalf("expected SDP video SSRC in pres offer: sum=%+v err=%v", sumPres, err)
		}

		respPres, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
			PeerID:          "web-pres-only",
			UserID:          "web-pres-only",
			HasVideo:        false,
			HasPresentation: true,
			SDP:             offerPres,
		})
		if err != nil {
			t.Fatalf("JoinSDPPeer pres-only: %v", err)
		}
		if respPres.Participant.HasVideo || len(respPres.Participant.VideoSSRCs) != 0 {
			t.Fatalf("expected empty camera video state on pres-only join, got %+v", respPres.Participant)
		}
		if !respPres.Participant.HasPresentation || !containsSSRC(respPres.Participant.PresentationSSRCs, sumPres.videoSSRCs[0]) {
			t.Fatalf("expected PresentationSSRCs to contain SDP video SSRC %d, got %v",
				sumPres.videoSSRCs[0], respPres.Participant.PresentationSSRCs)
		}

		// 3) RenegotiateSDPPeer rollback on invalid SDP leaves VideoCount and HasVideo untouched!
		tTrue := true
		if _, err := eng.RenegotiateSDPPeer(context.Background(), roomID, RenegotiateSDPPeerRequest{
			PeerID:   "web-voice-only",
			Type:     "offer",
			SDP:      "not-valid-sdp",
			HasVideo: &tTrue,
		}); err == nil {
			t.Fatalf("expected error on invalid renegotiate SDP")
		}
		rs, _ := eng.GetRoom(roomID)
		if rs.VideoCount != 1 { // only web-pres-only
			t.Fatalf("expected VideoCount=1 after failed renegotiate rollback, got %d", rs.VideoCount)
		}

		// 4) Valid RenegotiateSDPPeer(offer, HasVideo=true) populates VideoSSRCs; HasVideo=false clears them!
		_ = pcVoice.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: respVoice.SDP})
		reOffer := makeClientOfferSDP(t, pcVoice)
		reResp, err := eng.RenegotiateSDPPeer(context.Background(), roomID, RenegotiateSDPPeerRequest{
			PeerID:   "web-voice-only",
			Type:     "offer",
			SDP:      reOffer,
			HasVideo: &tTrue,
		})
		if err != nil {
			t.Fatalf("RenegotiateSDPPeer(HasVideo=true): %v", err)
		}
		if !reResp.Participant.HasVideo || len(reResp.Participant.VideoSSRCs) == 0 {
			t.Fatalf("expected VideoSSRCs populated on renegotiate(HasVideo=true), got %+v", reResp.Participant)
		}
		_ = pcVoice.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: reResp.SDP})

		tFalse := false
		reOffer2 := makeClientOfferSDP(t, pcVoice)
		reResp2, err := eng.RenegotiateSDPPeer(context.Background(), roomID, RenegotiateSDPPeerRequest{
			PeerID:   "web-voice-only",
			Type:     "offer",
			SDP:      reOffer2,
			HasVideo: &tFalse,
		})
		if err != nil {
			t.Fatalf("RenegotiateSDPPeer(HasVideo=false): %v", err)
		}
		if reResp2.Participant.HasVideo || len(reResp2.Participant.VideoSSRCs) != 0 {
			t.Fatalf("expected VideoSSRCs cleared on renegotiate(HasVideo=false), got %+v", reResp2.Participant)
		}
	})

	t.Run("live_outbound_video_ssrc_matches_pre_advertised_source_group", func(t *testing.T) {
		eng := newTestEngine(t, nil)
		const roomID = "r27-d1-pre-advertised"
		if _, err := eng.CreateRoom(CreateRoomRequest{RoomID: roomID}); err != nil {
			t.Fatalf("CreateRoom: %v", err)
		}

		// Publisher joins with HasVideo=false (voice-only) while carrying a video transceiver,
		// then toggles HasVideo=true via UpdatePeerMedia -> SFU pre-advertises synthetic S_synth!
		pcPub := newTestClientPC(t)
		vidTr, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, "cam-a", "stream-a")
		if err != nil {
			t.Fatalf("vidTr: %v", err)
		}
		_, _ = pcPub.AddTrack(vidTr)
		offerPub := makeClientOfferSDP(t, pcPub)

		joinPub, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
			PeerID:   "pub-a",
			UserID:   "pub-a",
			HasVideo: false,
			SDP:      offerPub,
		})
		if err != nil {
			t.Fatalf("JoinSDPPeer pub-a: %v", err)
		}
		if err := pcPub.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: joinPub.SDP}); err != nil {
			t.Fatalf("pcPub SetRemoteDescription: %v", err)
		}

		// Pre-advertise S_synth via UpdatePeerMedia BEFORE RTP arrives!
		tTrue := true
		upd, err := eng.UpdatePeerMedia(roomID, UpdatePeerMediaRequest{PeerID: "pub-a", HasVideo: &tTrue})
		if err != nil {
			t.Fatalf("UpdatePeerMedia: %v", err)
		}
		if len(upd.Participant.VideoSSRCs) == 0 {
			t.Fatalf("expected synthetic pre-advertised video SSRC")
		}
		preAdvertisedSSRC := upd.Participant.VideoSSRCs[0]

		waitForPeerConnected(t, pcPub, 8*time.Second)

		// Pump real VP8 RTP packets (whose raw Pion sender SSRC differs from preAdvertisedSSRC!).
		stop := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			var seq uint16 = 1
			var ts uint32 = 3000
			ticker := time.NewTicker(25 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-stop:
					return
				case <-ticker.C:
					_ = vidTr.WriteRTP(&rtp.Packet{
						Header:  rtp.Header{Version: 2, Marker: true, PayloadType: 100, SequenceNumber: seq, Timestamp: ts},
						Payload: []byte{0x10, 0x00, 0x9D, 0x01, 0x2A, 0xAA, 0xBB},
					})
					seq++
					ts += 3000
				}
			}
		}()
		defer func() {
			close(stop)
			wg.Wait()
		}()

		// Wait for handleIncomingTrack to register the published video track and verify outboundSSRC == preAdvertisedSSRC!
		r, _ := eng.lookupRoom(roomID)
		deadline := time.Now().Add(5 * time.Second)
		var gotOutbound uint32
		var gotRaw uint32
		for time.Now().Before(deadline) {
			r.mu.RLock()
			ap := r.peers["pub-a"]
			r.mu.RUnlock()
			ap.mu.Lock()
			for _, pub := range ap.published {
				if pub.kind == webrtc.RTPCodecTypeVideo {
					gotOutbound = pub.outboundSSRC
					gotRaw = pub.ssrc
					break
				}
			}
			ap.mu.Unlock()
			if gotOutbound != 0 {
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
		if gotOutbound == 0 {
			t.Fatalf("timed out waiting for video publishedTrack")
		}
		if gotOutbound != preAdvertisedSSRC {
			t.Fatalf("SSRC MISMATCH: raw=%d preAdvertised=%d outboundSSRC=%d (must equal preAdvertisedSSRC!)",
				gotRaw, preAdvertisedSSRC, gotOutbound)
		}
		// Ensure VideoSSRCs / VideoSSRCGroups were NOT polluted with unadvertised raw SSRC.
		rs, _ := eng.GetRoom(roomID)
		if len(rs.Participants) != 1 || len(rs.Participants[0].VideoSSRCs) != 1 || rs.Participants[0].VideoSSRCs[0] != preAdvertisedSSRC {
			t.Fatalf("expected VideoSSRCs to stay [%d], got %v", preAdvertisedSSRC, rs.Participants[0].VideoSSRCs)
		}
	})
}

type captureRTPWriter struct {
	mu      sync.Mutex
	headers []rtp.Header
	pkts    []rtp.Packet
}

func (w *captureRTPWriter) WriteRTP(header *rtp.Header, payload []byte) (int, error) {
	w.mu.Lock()
	h := header.Clone()
	w.headers = append(w.headers, h)
	w.pkts = append(w.pkts, rtp.Packet{Header: h, Payload: append([]byte(nil), payload...)})
	w.mu.Unlock()
	return len(payload), nil
}

func (w *captureRTPWriter) Write(b []byte) (int, error) { return len(b), nil }

type mockTrackLocalCtx struct {
	id     string
	ssrc   webrtc.SSRC
	codecs []webrtc.RTPCodecParameters
	exts   []webrtc.RTPHeaderExtensionParameter
	writer webrtc.TrackLocalWriter
}

func (m *mockTrackLocalCtx) CodecParameters() []webrtc.RTPCodecParameters           { return m.codecs }
func (m *mockTrackLocalCtx) HeaderExtensions() []webrtc.RTPHeaderExtensionParameter { return m.exts }
func (m *mockTrackLocalCtx) SSRC() webrtc.SSRC                                      { return m.ssrc }
func (m *mockTrackLocalCtx) SSRCRetransmission() webrtc.SSRC                        { return 0 }
func (m *mockTrackLocalCtx) SSRCForwardErrorCorrection() webrtc.SSRC                { return 0 }
func (m *mockTrackLocalCtx) WriteStream() webrtc.TrackLocalWriter                   { return m.writer }
func (m *mockTrackLocalCtx) ID() string                                             { return m.id }
func (m *mockTrackLocalCtx) RTCPReader() interceptor.RTCPReader                     { return nil }

//  6. D2: Cross-mode RTP header extension stripping & remapping (tgcalls extmap:4 video-orientation
//     never collides with Chrome extmap:4 sdes:mid; sdes:mid/abs-send-time/transport-cc stripped).
func TestRound27CrossModeRTPHeaderExtensionStripAndRemap(t *testing.T) {
	t.Run("unit_tg_and_sdp_tracks_strip_and_remap_extensions", func(t *testing.T) {
		// 1) tgDynamicSSRCTrack: Chrome sender sends ext 4 = sdes:mid ("0"), ext 7 = video-orientation (0x03),
		//    ext 2 = abs-send-time; tgcalls receiver negotiated ext 4 = video-orientation.
		tgWriter := &captureRTPWriter{}
		tgTrack := newTGDynamicSSRCTrack(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, "tg-v0", "tg-s")
		_, err := tgTrack.Bind(&mockTrackLocalCtx{
			id:   "b-tg-v",
			ssrc: 7001,
			codecs: []webrtc.RTPCodecParameters{
				{RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, PayloadType: 100},
			},
			exts: []webrtc.RTPHeaderExtensionParameter{
				{ID: 2, URI: sdp.ABSSendTimeURI},
				{ID: 3, URI: sdp.TransportCCURI},
				{ID: 4, URI: videoOrientationExtURI},
			},
			writer: tgWriter,
		})
		if err != nil {
			t.Fatalf("tgTrack.Bind: %v", err)
		}

		inPkt := &rtp.Packet{
			Header:  rtp.Header{Version: 2, PayloadType: 96, SequenceNumber: 10, Timestamp: 9000, SSRC: 111},
			Payload: []byte{0x10, 0x00, 0x01},
		}
		_ = inPkt.SetExtension(4, []byte("mid0"))  // Chrome sdes:mid on colliding ID 4!
		_ = inPkt.SetExtension(2, []byte{1, 2, 3}) // abs-send-time
		_ = inPkt.SetExtension(3, []byte{0, 1})    // transport-cc
		_ = inPkt.SetExtension(7, []byte{0x03})    // Chrome video-orientation on ID 7

		if err := tgTrack.WriteRTPWithMeta(inPkt, webrtc.MimeTypeVP8, 8888, 0, 7); err != nil {
			t.Fatalf("WriteRTPWithMeta: %v", err)
		}
		if len(tgWriter.headers) != 1 {
			t.Fatalf("expected 1 written packet, got %d", len(tgWriter.headers))
		}
		gotHdr := tgWriter.headers[0]
		if gotHdr.SSRC != 8888 || gotHdr.PayloadType != 100 {
			t.Fatalf("expected SSRC=8888 PT=100, got SSRC=%d PT=%d", gotHdr.SSRC, gotHdr.PayloadType)
		}
		if got := gotHdr.GetExtension(4); len(got) != 1 || got[0] != 0x03 {
			t.Fatalf("expected video-orientation remapped to ext 4 with [0x03], got %x", got)
		}
		for _, stripped := range []uint8{1, 2, 3, 7} {
			if raw := gotHdr.GetExtension(stripped); len(raw) != 0 {
				t.Fatalf("expected extension ID %d stripped, got %x", stripped, raw)
			}
		}

		// 2) sdpRTPTrack: tgcalls sender sends ext 4 = video-orientation (0x01), ext 2 = abs-send-time;
		//    Chrome receiver negotiated ext 4 = sdes:mid and ext 9 = video-orientation!
		sdpWriter := &captureRTPWriter{}
		sdpTrack, err := newSDPRTPTrack(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, "sdp-v0", "fdb-u-u1-cam")
		if err != nil {
			t.Fatalf("newSDPRTPTrack: %v", err)
		}
		_, err = sdpTrack.Bind(&mockTrackLocalCtx{
			id:   "b-sdp-v",
			ssrc: 9001,
			codecs: []webrtc.RTPCodecParameters{
				{RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, PayloadType: 96},
			},
			exts: []webrtc.RTPHeaderExtensionParameter{
				{ID: 4, URI: sdp.SDESMidURI},
				{ID: 9, URI: videoOrientationExtURI},
			},
			writer: sdpWriter,
		})
		if err != nil {
			t.Fatalf("sdpTrack.Bind: %v", err)
		}

		tgInPkt := &rtp.Packet{
			Header:  rtp.Header{Version: 2, PayloadType: 100, SequenceNumber: 11, Timestamp: 12000, SSRC: 222},
			Payload: []byte{0x10, 0x00, 0x02},
		}
		_ = tgInPkt.SetExtension(4, []byte{0x01})    // tgcalls video-orientation on ID 4
		_ = tgInPkt.SetExtension(2, []byte{9, 8, 7}) // abs-send-time
		_ = tgInPkt.SetExtension(3, []byte{0, 5})    // transport-cc

		if err := sdpTrack.WriteRTPWithExt(tgInPkt, 0, 4); err != nil {
			t.Fatalf("sdpTrack.WriteRTPWithExt: %v", err)
		}
		if len(sdpWriter.headers) != 1 {
			t.Fatalf("expected 1 written packet to Chrome sdpTrack, got %d", len(sdpWriter.headers))
		}
		chromeHdr := sdpWriter.headers[0]
		if raw4 := chromeHdr.GetExtension(4); len(raw4) != 0 {
			t.Fatalf("COLLISION BUG: raw ext 4 leaked into Chrome sdes:mid slot: %x", raw4)
		}
		if raw9 := chromeHdr.GetExtension(9); len(raw9) != 1 || raw9[0] != 0x01 {
			t.Fatalf("expected video-orientation remapped to Chrome ext 9 [0x01], got %x", raw9)
		}
		for _, stripped := range []uint8{2, 3} {
			if raw := chromeHdr.GetExtension(stripped); len(raw) != 0 {
				t.Fatalf("expected ext %d stripped on Chrome output, got %x", stripped, raw)
			}
		}

		// 3) Audio extension remapping: sender ext 1 -> receiver ext 15 (RFC 8285 two-byte profile!).
		audWriter := &captureRTPWriter{}
		audTrack, _ := newSDPRTPTrack(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}, "sdp-a0", "fdb-u-u1-aud")
		_, err = audTrack.Bind(&mockTrackLocalCtx{
			id:     "b-sdp-a",
			ssrc:   9002,
			codecs: []webrtc.RTPCodecParameters{{RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}, PayloadType: 111}},
			exts: []webrtc.RTPHeaderExtensionParameter{
				{ID: 1, URI: sdp.SDESMidURI},
				{ID: 15, URI: sdp.AudioLevelURI},
			},
			writer: audWriter,
		})
		if err != nil {
			t.Fatalf("audTrack.Bind: %v", err)
		}
		audIn := &rtp.Packet{
			Header:  rtp.Header{Version: 2, PayloadType: 111, SequenceNumber: 1, Timestamp: 960, SSRC: 333},
			Payload: []byte{0xF8, 0xFF, 0xFE},
		}
		_ = audIn.SetExtension(1, []byte{0x8A}) // audio-level on sender ext 1
		_ = audIn.SetExtension(3, []byte{0, 2}) // transport-cc
		if err := audTrack.WriteRTPWithExt(audIn, 1, 0); err != nil {
			t.Fatalf("audTrack.WriteRTPWithExt: %v", err)
		}
		gotAudHdr := audWriter.headers[0]
		if raw1 := gotAudHdr.GetExtension(1); len(raw1) != 0 {
			t.Fatalf("sender ext 1 leaked into receiver sdes:mid slot: %x", raw1)
		}
		if raw15 := gotAudHdr.GetExtension(15); len(raw15) != 1 || raw15[0] != 0x8A {
			t.Fatalf("expected audio-level remapped to two-byte ext 15 [0x8a], got %x", raw15)
		}
	})

	t.Run("live_dtls_srtp_extension_remap_and_strip", func(t *testing.T) {
		eng := newTestEngine(t, nil)
		const roomID = "r27-d2-live-ext"
		if _, err := eng.CreateRoom(CreateRoomRequest{RoomID: roomID}); err != nil {
			t.Fatalf("CreateRoom: %v", err)
		}

		// Custom client PC builder registering video-orientation at an explicit different extmap ID.
		newClientWithExtOrder := func(videoExts []string) *webrtc.PeerConnection {
			me := &webrtc.MediaEngine{}
			_ = me.RegisterCodec(webrtc.RTPCodecParameters{
				RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000},
				PayloadType:        100,
			}, webrtc.RTPCodecTypeVideo)
			for _, uri := range videoExts {
				_ = me.RegisterHeaderExtension(webrtc.RTPHeaderExtensionCapability{URI: uri}, webrtc.RTPCodecTypeVideo)
			}
			se := webrtc.SettingEngine{}
			se.SetIncludeLoopbackCandidate(true)
			se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4, webrtc.NetworkTypeTCP4})
			api := webrtc.NewAPI(webrtc.WithMediaEngine(me), webrtc.WithSettingEngine(se))
			pc, err := api.NewPeerConnection(webrtc.Configuration{})
			if err != nil {
				t.Fatalf("NewPeerConnection: %v", err)
			}
			t.Cleanup(func() { _ = pc.Close() })
			return pc
		}

		// Sender: ext 1=abs-send-time, ext 2=transport-cc, ext 3=sdes:mid, ext 4=video-orientation (tgcalls-like)
		pcSender := newClientWithExtOrder([]string{
			sdp.ABSSendTimeURI,
			sdp.TransportCCURI,
			sdp.SDESMidURI,
			videoOrientationExtURI,
		})
		sendTr, _ := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, "v-send", "s-send")
		_, _ = pcSender.AddTrack(sendTr)
		offerSend := makeClientOfferSDP(t, pcSender)
		joinSend, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
			PeerID:   "ext-sender",
			UserID:   "ext-sender",
			HasVideo: true,
			SDP:      offerSend,
		})
		if err != nil {
			t.Fatalf("JoinSDPPeer sender: %v", err)
		}
		if err := pcSender.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: joinSend.SDP}); err != nil {
			t.Fatalf("pcSender SetRemoteDescription: %v", err)
		}

		// Receiver: ext 1=video-orientation, ext 2=abs-send-time, ext 3=transport-cc, ext 4=sdes:mid (Chrome collision!)
		pcRecv := newClientWithExtOrder([]string{
			videoOrientationExtURI,
			sdp.ABSSendTimeURI,
			sdp.TransportCCURI,
			sdp.SDESMidURI,
		})
		_, _ = pcRecv.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly})
		gotHdrCh := make(chan rtp.Header, 32)
		pcRecv.OnTrack(func(remote *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
			for {
				pkt, _, err := remote.ReadRTP()
				if err != nil {
					return
				}
				select {
				case gotHdrCh <- pkt.Header.Clone():
				default:
				}
			}
		})
		offerRecv := makeClientOfferSDP(t, pcRecv)
		joinRecv, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
			PeerID: "ext-recv",
			UserID: "ext-recv",
			SDP:    offerRecv,
		})
		if err != nil {
			t.Fatalf("JoinSDPPeer recv: %v", err)
		}
		if err := pcRecv.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: joinRecv.SDP}); err != nil {
			t.Fatalf("pcRecv SetRemoteDescription: %v", err)
		}

		waitForPeerConnected(t, pcSender, 8*time.Second)
		waitForPeerConnected(t, pcRecv, 8*time.Second)

		stop := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			var seq uint16 = 1
			var ts uint32 = 3000
			ticker := time.NewTicker(25 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-stop:
					return
				case <-ticker.C:
					pkt := &rtp.Packet{
						Header:  rtp.Header{Version: 2, Marker: true, PayloadType: 100, SequenceNumber: seq, Timestamp: ts},
						Payload: []byte{0x10, 0x00, 0x9D, 0x01, 0x2A, 0xCC},
					}
					_ = pkt.SetExtension(4, []byte{0x02}) // video-orientation on sender ext 4
					_ = pkt.SetExtension(1, []byte{1, 2, 3})
					_ = pkt.SetExtension(3, []byte("mid0"))
					_ = sendTr.WriteRTP(pkt)
					seq++
					ts += 3000
				}
			}
		}()
		defer func() {
			close(stop)
			wg.Wait()
		}()

		select {
		case h := <-gotHdrCh:
			if raw4 := h.GetExtension(4); len(raw4) != 0 {
				t.Fatalf("LIVE COLLISION BUG: sender ext 4 leaked into receiver's ext 4 (sdes:mid): %x", raw4)
			}
			if raw3 := h.GetExtension(3); len(raw3) != 0 {
				t.Fatalf("sender ext 3 leaked into receiver: %x", raw3)
			}
			if raw1 := h.GetExtension(1); len(raw1) != 1 || raw1[0] != 0x02 {
				t.Fatalf("expected video-orientation remapped to receiver ext 1 [0x02], got %x", raw1)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for forwarded video packet with remapped header extension")
		}
	})
}

//  7. D3: Concurrent >8 audio slot reclamation stress test under -race:
//     ZERO dual-owner subSlot violations and ZERO cross-SSRC Opus packet leakage!
func TestRound27ConcurrentSlotReclamationZeroDualOwner(t *testing.T) {
	eng := newTestEngine(t, nil)
	const roomID = "r27-d3-reclaim-race"
	if _, err := eng.CreateRoom(CreateRoomRequest{RoomID: roomID}); err != nil {
		t.Fatalf("CreateRoom: %v", err)
	}

	tgJoin, err := eng.JoinTelegramPeer(context.Background(), roomID, JoinTelegramPeerRequest{
		PeerID:  "tg-sub",
		UserID:  "tg-sub",
		Payload: sampleTGPayload("d3tg", "d3_reclaim_race_pwd_24ch!", 900001, false),
	})
	if err != nil || tgJoin == nil {
		t.Fatalf("JoinTelegramPeer tg-sub: %v", err)
	}

	r, _ := eng.lookupRoom(roomID)
	r.mu.RLock()
	tgPeer := r.peers["tg-sub"]
	r.mu.RUnlock()

	// Attach capture writers on all 8 pre-allocated Telegram audio slots so we can also audit live writes!
	writers := make([]*captureRTPWriter, len(tgPeer.standbyAudio))
	for i, slot := range tgPeer.standbyAudio {
		w := &captureRTPWriter{}
		writers[i] = w
		_, err := slot.tgTrack.Bind(&mockTrackLocalCtx{
			id:     fmt.Sprintf("reclaim-bind-%d", i),
			ssrc:   webrtc.SSRC(50000 + i),
			codecs: []webrtc.RTPCodecParameters{{RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}, PayloadType: 111}},
			writer: w,
		})
		if err != nil {
			t.Fatalf("Bind slot %d: %v", i, err)
		}
	}

	// Create 16 peer publishers with distinct outbound SSRCs and payload markers.
	const numPubs = 16
	pubs := make([]*publishedTrack, numPubs)
	peers := make([]*peer, numPubs)
	ssrcToMarker := make(map[uint32]byte, numPubs)
	for i := 0; i < numPubs; i++ {
		pid := fmt.Sprintf("rp-%02d", i+1)
		outSSRC := uint32(910000 + i + 1)
		ssrcToMarker[outSSRC] = byte(0x40 + i)
		p := &peer{
			id:                pid,
			userID:            pid,
			roomID:            roomID,
			mode:              PeerModeTelegram,
			outboundAudioSSRC: outSSRC,
			published:         make(map[string]*publishedTrack),
			subs:              make(map[string]*subSlot),
		}
		p.lastActiveUnix.Store(int64(100 + i))
		pub := &publishedTrack{
			key:             fmt.Sprintf("%s:audio:s:t:%d", pid, outSSRC),
			publisherID:     pid,
			publisherUserID: pid,
			kind:            webrtc.RTPCodecTypeAudio,
			codec:           webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2},
			ssrc:            outSSRC,
			outboundSSRC:    outSSRC,
			subscribers:     make(map[string]*subSlot),
		}
		p.published[pub.key] = pub
		peers[i] = p
		pubs[i] = pub
		r.mu.Lock()
		r.peers[pid] = p
		r.mu.Unlock()
	}

	// Concurrently pump packets from ALL 16 publishers while racing >8 slot reclamation 120 times!
	stopPump := make(chan struct{})
	var pumpWG sync.WaitGroup
	for i := 0; i < numPubs; i++ {
		idx := i
		pumpWG.Add(1)
		go func() {
			defer pumpWG.Done()
			marker := byte(0x40 + idx)
			var seq uint16 = 1
			for {
				select {
				case <-stopPump:
					return
				default:
					pubs[idx].fanOut(&rtp.Packet{
						Header:  rtp.Header{Version: 2, PayloadType: 111, SequenceNumber: seq, Timestamp: uint32(seq) * 960},
						Payload: []byte{0xF8, 0xFF, 0xFE, marker},
					})
					seq++
					time.Sleep(time.Millisecond)
				}
			}
		}()
	}

	for iter := 0; iter < 120; iter++ {
		// Mark half silent/idle and race the other half to reclaim simultaneously.
		for i := 0; i < numPubs; i++ {
			peers[i].speaking.Store((i+iter)%2 == 0)
			peers[i].lastActiveUnix.Store(int64(1000 + iter*10 + i))
		}
		var wg sync.WaitGroup
		for i := 0; i < numPubs; i++ {
			idx := (i + iter) % numPubs
			wg.Add(1)
			go func() {
				defer wg.Done()
				eng.attachPublishedTrackToPeer(r, tgPeer, pubs[idx])
			}()
		}
		wg.Wait()

		// Invariant check: NO two publishers may simultaneously own the same *subSlot!
		slotOwners := map[*subSlot][]string{}
		for _, pub := range pubs {
			pub.mu.RLock()
			if s, ok := pub.subscribers["tg-sub"]; ok && s != nil {
				slotOwners[s] = append(slotOwners[s], pub.publisherID)
			}
			pub.mu.RUnlock()
		}
		for s, owners := range slotOwners {
			if len(owners) > 1 {
				close(stopPump)
				pumpWG.Wait()
				t.Fatalf("DUAL-OWNER SLOT VIOLATION (iter=%d): slot %p owned simultaneously by %v", iter, s, owners)
			}
		}
	}

	close(stopPump)
	pumpWG.Wait()

	// Audit EVERY written RTP packet across all 8 slots: zero cross-SSRC Opus payload bleed!
	totalWritten := 0
	for slotIdx, w := range writers {
		w.mu.Lock()
		for _, pkt := range w.pkts {
			totalWritten++
			wantMarker, ok := ssrcToMarker[pkt.Header.SSRC]
			if !ok {
				w.mu.Unlock()
				t.Fatalf("slot %d wrote unknown SSRC %d", slotIdx, pkt.Header.SSRC)
			}
			if len(pkt.Payload) < 4 || pkt.Payload[3] != wantMarker {
				w.mu.Unlock()
				t.Fatalf("CROSS-SSRC OPUS CORRUPTION on slot %d: SSRC=%d expected marker 0x%02x got payload=%x",
					slotIdx, pkt.Header.SSRC, wantMarker, pkt.Payload)
			}
		}
		w.mu.Unlock()
	}
	if totalWritten == 0 {
		t.Fatalf("expected >0 packets written during reclamation stress test")
	}
}

//  8. D4 & D6: maxVideo=9 quota races (concurrent JoinPresentation/LeavePresentation never > 9,
//     failed re-JoinPresentation 0 leak, Web A SDP screen-share quota enforcement) & unique presentation audio SSRC.
func TestRound27MaxVideo9QuotaRacesAndPresentationAudioSSRC(t *testing.T) {
	t.Run("concurrent_join_leave_presentation_never_exceeds_maxVideo9", func(t *testing.T) {
		eng := newTestEngine(t, nil)
		const roomID = "r27-d4-pres-race"
		if _, err := eng.CreateRoom(CreateRoomRequest{RoomID: roomID}); err != nil {
			t.Fatalf("CreateRoom: %v", err)
		}

		// Fill 8 camera publishers + 2 voice-only peers (peer-9, peer-10).
		for i := 1; i <= 8; i++ {
			if _, err := eng.JoinTelegramPeer(context.Background(), roomID, JoinTelegramPeerRequest{
				PeerID:   fmt.Sprintf("cam-%d", i),
				HasVideo: true,
				Payload:  sampleTGPayload(fmt.Sprintf("c%02d", i), "d4_quota_race_pwd_24ch!!", uint32(81000+i*10), true),
			}); err != nil {
				t.Fatalf("cam-%d join: %v", i, err)
			}
		}
		for i := 9; i <= 10; i++ {
			if _, err := eng.JoinTelegramPeer(context.Background(), roomID, JoinTelegramPeerRequest{
				PeerID:            fmt.Sprintf("peer-%d", i),
				HasVideo:          false,
				OfferIncludeVideo: true,
				Payload:           sampleTGPayload(fmt.Sprintf("p%02d", i), "d4_quota_race_pwd_24ch!!", uint32(81000+i*10), false),
			}); err != nil {
				t.Fatalf("peer-%d join: %v", i, err)
			}
		}

		tTrue := true
		tFalse := false
		for iter := 0; iter < 15; iter++ {
			presPayload := sampleTGPayload(fmt.Sprintf("pr%02d", iter), "d4_quota_race_pwd_24ch!!", uint32(95000+iter*10), true)
			var wg sync.WaitGroup
			wg.Add(3)
			go func() {
				defer wg.Done()
				_, _ = eng.JoinPresentation(context.Background(), roomID, JoinPresentationRequest{
					PeerID:  "peer-9",
					Payload: &presPayload,
				})
			}()
			go func() {
				defer wg.Done()
				time.Sleep(time.Duration(iter%5) * time.Millisecond)
				_, _ = eng.LeavePresentation(roomID, "peer-9")
			}()
			go func() {
				defer wg.Done()
				time.Sleep(time.Duration((iter+2)%5) * time.Millisecond)
				_, _ = eng.UpdatePeerMedia(roomID, UpdatePeerMediaRequest{PeerID: "peer-10", HasVideo: &tTrue})
			}()
			wg.Wait()

			rs, err := eng.GetRoom(roomID)
			if err != nil {
				t.Fatalf("GetRoom: %v", err)
			}
			if rs.VideoCount > 9 {
				t.Fatalf("QUOTA OVERFLOW (iter=%d): VideoCount=%d > maxVideo=9!", iter, rs.VideoCount)
			}

			// Reset peer-9 and peer-10 for next iteration.
			_, _ = eng.LeavePresentation(roomID, "peer-9")
			_, _ = eng.UpdatePeerMedia(roomID, UpdatePeerMediaRequest{PeerID: "peer-10", HasVideo: &tFalse})
		}
	})

	t.Run("failed_rejoin_presentation_zero_leak", func(t *testing.T) {
		eng := newTestEngine(t, nil)
		const roomID = "r27-d4-rejoin-leak"
		if _, err := eng.CreateRoom(CreateRoomRequest{RoomID: roomID}); err != nil {
			t.Fatalf("CreateRoom: %v", err)
		}
		if _, err := eng.JoinTelegramPeer(context.Background(), roomID, JoinTelegramPeerRequest{
			PeerID:  "p1",
			Payload: sampleTGPayload("rj01", "d4_rejoin_leak_pwd_24ch!", 61001, false),
		}); err != nil {
			t.Fatalf("JoinTelegramPeer p1: %v", err)
		}
		pres1 := sampleTGPayload("rjp1", "d4_rejoin_leak_pwd_24ch!", 62001, true)
		if _, err := eng.JoinPresentation(context.Background(), roomID, JoinPresentationRequest{
			PeerID:  "p1",
			Payload: &pres1,
		}); err != nil {
			t.Fatalf("initial JoinPresentation: %v", err)
		}

		// 1) Invalid payload re-JoinPresentation MUST NOT tear down existing healthy presentationPC!
		if _, err := eng.JoinPresentation(context.Background(), roomID, JoinPresentationRequest{
			PeerID:     "p1",
			ParamsJSON: "{invalid-json",
		}); !errors.Is(err, ErrInvalidPayload) {
			t.Fatalf("expected ErrInvalidPayload, got %v", err)
		}
		r, _ := eng.lookupRoom(roomID)
		r.mu.RLock()
		p1 := r.peers["p1"]
		r.mu.RUnlock()
		p1.mu.Lock()
		hasPres := p1.hasPresentation
		presPC := p1.presentationPC
		p1.mu.Unlock()
		if !hasPres || presPC == nil {
			t.Fatalf("invalid payload re-JoinPresentation should preserve healthy existing presentation (hasPres=%v pc=%v)", hasPres, presPC)
		}

		// 2) Valid payload re-JoinPresentation failing during negotiation (cancelled ctx) MUST preserve
		//    the healthy live oldPresPC (BUG-I2-2) with VideoCount staying 1!
		cancelledCtx, cancel := context.WithCancel(context.Background())
		cancel()
		pres2 := sampleTGPayload("rjp2", "d4_rejoin_leak_pwd_24ch!", 63001, true)
		if _, err := eng.JoinPresentation(cancelledCtx, roomID, JoinPresentationRequest{
			PeerID:  "p1",
			Payload: &pres2,
		}); err == nil {
			t.Fatalf("expected error on cancelled re-JoinPresentation")
		}
		p1.mu.Lock()
		stillHasPres := p1.hasPresentation
		stillPresPC := p1.presentationPC
		p1.mu.Unlock()
		if !stillHasPres || stillPresPC != presPC || presPC.ConnectionState() == webrtc.PeerConnectionStateClosed {
			t.Fatalf("BUG-I2-2: cancelled re-JoinPresentation must keep live oldPresPC intact (hasPres=%v samePC=%v state=%s)",
				stillHasPres, stillPresPC == presPC, presPC.ConnectionState())
		}
		rs, _ := eng.GetRoom(roomID)
		if rs.VideoCount != 1 {
			t.Fatalf("expected VideoCount=1 (preserved p1 presentation), got %d", rs.VideoCount)
		}

		// 3) Failed INITIAL JoinPresentation (cancelled ctx on non-presenting peer p2) MUST release quota (0 leak)!
		if _, err := eng.JoinTelegramPeer(context.Background(), roomID, JoinTelegramPeerRequest{
			PeerID:  "p2",
			Payload: sampleTGPayload("rj02", "d4_rejoin_leak_pwd_24ch!", 64001, false),
		}); err != nil {
			t.Fatalf("JoinTelegramPeer p2: %v", err)
		}
		presInit := sampleTGPayload("rjp3", "d4_rejoin_leak_pwd_24ch!", 65001, true)
		if _, err := eng.JoinPresentation(cancelledCtx, roomID, JoinPresentationRequest{
			PeerID:  "p2",
			Payload: &presInit,
		}); err == nil {
			t.Fatalf("expected error on cancelled initial JoinPresentation")
		}
		rs, _ = eng.GetRoom(roomID)
		if rs.VideoCount != 1 {
			t.Fatalf("QUOTA LEAK: failed initial JoinPresentation left VideoCount=%d (want 1)", rs.VideoCount)
		}
	})

	t.Run("sdp_screen_share_quota_bypass_blocked_at_9_of_9", func(t *testing.T) {
		eng := newTestEngine(t, nil)
		const roomID = "r27-d4-sdp-scr-quota"
		if _, err := eng.CreateRoom(CreateRoomRequest{RoomID: roomID}); err != nil {
			t.Fatalf("CreateRoom: %v", err)
		}
		for i := 1; i <= 9; i++ {
			if _, err := eng.JoinTelegramPeer(context.Background(), roomID, JoinTelegramPeerRequest{
				PeerID:   fmt.Sprintf("v-%d", i),
				HasVideo: true,
				Payload:  sampleTGPayload(fmt.Sprintf("v%02d", i), "d4_sdp_scr_quota_pwd_24!", uint32(71000+i*10), true),
			}); err != nil {
				t.Fatalf("v-%d join: %v", i, err)
			}
		}

		// 10th SDP peer joins with HasVideo=false, HasPresentation=false, then pumps a screen-share VP8 track!
		pcRogue := newTestClientPC(t)
		scrTr, _ := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, "rogue-scr", "rogue-screen-stream")
		_, _ = pcRogue.AddTrack(scrTr)
		offerRogue := makeClientOfferSDP(t, pcRogue)
		joinRogue, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
			PeerID:          "rogue-10",
			UserID:          "rogue-10",
			HasVideo:        false,
			HasPresentation: false,
			SDP:             offerRogue,
		})
		if err != nil {
			t.Fatalf("rogue-10 voice join should succeed: %v", err)
		}
		if err := pcRogue.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: joinRogue.SDP}); err != nil {
			t.Fatalf("pcRogue SetRemoteDescription: %v", err)
		}
		waitForPeerConnected(t, pcRogue, 8*time.Second)

		for seq := uint16(1); seq <= 15; seq++ {
			_ = scrTr.WriteRTP(&rtp.Packet{
				Header:  rtp.Header{Version: 2, Marker: true, PayloadType: 100, SequenceNumber: seq, Timestamp: uint32(seq) * 3000},
				Payload: []byte{0x10, 0x00, 0x9D, 0x01, 0x2A, 0xEE},
			})
			time.Sleep(20 * time.Millisecond)
		}
		time.Sleep(150 * time.Millisecond)

		r, _ := eng.lookupRoom(roomID)
		r.mu.RLock()
		rp := r.peers["rogue-10"]
		r.mu.RUnlock()
		rp.mu.Lock()
		pubVid := 0
		for _, pub := range rp.published {
			if pub.kind == webrtc.RTPCodecTypeVideo {
				pubVid++
			}
		}
		hasPres := rp.hasPresentation
		rp.mu.Unlock()
		rs, _ := eng.GetRoom(roomID)
		if pubVid != 0 || hasPres || rs.VideoCount != 9 {
			t.Fatalf("SDP SCREEN-SHARE QUOTA BYPASS: pubVid=%d hasPres=%v roomVideoCount=%d (want 0, false, 9)", pubVid, hasPres, rs.VideoCount)
		}
	})

	t.Run("presentation_audio_gets_distinct_room_unique_ssrc", func(t *testing.T) {
		eng := newTestEngine(t, nil)
		const roomID = "r27-d6-pres-aud"
		if _, err := eng.CreateRoom(CreateRoomRequest{RoomID: roomID}); err != nil {
			t.Fatalf("CreateRoom: %v", err)
		}

		// Main PC with Opus mic track.
		pcMain := newTestClientPC(t)
		micTr, _ := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}, "mic-1", "s-main")
		_, _ = pcMain.AddTrack(micTr)
		offerMain := makeClientOfferSDP(t, pcMain)
		joinMain, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
			PeerID: "u-share",
			UserID: "u-share",
			SDP:    offerMain,
		})
		if err != nil {
			t.Fatalf("JoinSDPPeer u-share: %v", err)
		}
		_ = pcMain.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: joinMain.SDP})

		// Presentation PC carrying system audio + screen video!
		pcPres := newTestClientPC(t)
		sysAudTr, _ := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}, "sys-aud", "s-pres")
		scrTr, _ := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, "scr-v", "s-pres")
		_, _ = pcPres.AddTrack(sysAudTr)
		_, _ = pcPres.AddTrack(scrTr)
		offerPres := makeClientOfferSDP(t, pcPres)
		presResp, err := eng.JoinPresentation(context.Background(), roomID, JoinPresentationRequest{
			PeerID: "u-share",
			Mode:   PeerModeSDP,
			SDP:    offerPres,
		})
		if err != nil {
			t.Fatalf("JoinPresentation: %v", err)
		}
		_ = pcPres.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: presResp.SDP})

		waitForPeerConnected(t, pcMain, 8*time.Second)
		waitForPeerConnected(t, pcPres, 8*time.Second)

		stop := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			var seq uint16 = 1
			ticker := time.NewTicker(20 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-stop:
					return
				case <-ticker.C:
					_ = micTr.WriteRTP(&rtp.Packet{Header: rtp.Header{Version: 2, PayloadType: 111, SequenceNumber: seq, Timestamp: uint32(seq) * 960}, Payload: []byte{0xF8, 0xFF, 0xFE, 0x01}})
					_ = sysAudTr.WriteRTP(&rtp.Packet{Header: rtp.Header{Version: 2, PayloadType: 111, SequenceNumber: seq, Timestamp: uint32(seq) * 960}, Payload: []byte{0xF8, 0xFF, 0xFE, 0x02}})
					_ = scrTr.WriteRTP(&rtp.Packet{Header: rtp.Header{Version: 2, Marker: true, PayloadType: 100, SequenceNumber: seq, Timestamp: uint32(seq) * 3000}, Payload: []byte{0x10, 0x00, 0x9D, 0x01, 0x2A}})
					seq++
				}
			}
		}()
		defer func() {
			close(stop)
			wg.Wait()
		}()

		r, _ := eng.lookupRoom(roomID)
		deadline := time.Now().Add(5 * time.Second)
		var mainAudSSRC, presAudSSRC uint32
		for time.Now().Before(deadline) {
			r.mu.RLock()
			up := r.peers["u-share"]
			r.mu.RUnlock()
			up.mu.Lock()
			for _, pub := range up.published {
				if pub.kind == webrtc.RTPCodecTypeAudio {
					if pub.isPresentation {
						presAudSSRC = pub.outboundSSRC
					} else {
						mainAudSSRC = pub.outboundSSRC
					}
				}
			}
			up.mu.Unlock()
			if mainAudSSRC != 0 && presAudSSRC != 0 {
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
		if mainAudSSRC == 0 || presAudSSRC == 0 {
			t.Fatalf("timed out waiting for main + presentation audio tracks (main=%d pres=%d)", mainAudSSRC, presAudSSRC)
		}
		if presAudSSRC == mainAudSSRC {
			t.Fatalf("PRESENTATION AUDIO SSRC COLLISION: mainAudSSRC == presAudSSRC == %d", mainAudSSRC)
		}
	})
}

//  9. D5: Early-joining Web A (PeerModeSDP) subscriber joins an empty room first, then Alice joins
//     and publishes audio + camera + screen-share; after renegotiation Bob receives LIVE RTP on exact
//     deterministic StreamIDs `fdb-u-u_alice-aud`, `fdb-u-u_alice-cam`, `fdb-u-u_alice-scr`.
func TestRound27EarlyJoiningWebADeterministicStreamIDs(t *testing.T) {
	renegEvents := make(chan PeerEvent, 32)
	eng := newTestEngine(t, func(cfg *EngineConfig) {
		cfg.OnPeerEvent = func(ev PeerEvent) {
			if ev.Type == "renegotiation_needed" && ev.PeerID == "u_bob" {
				select {
				case renegEvents <- ev:
				default:
				}
			}
		}
	})
	const roomID = "r27-d5-early-weba"
	if _, err := eng.CreateRoom(CreateRoomRequest{RoomID: roomID}); err != nil {
		t.Fatalf("CreateRoom: %v", err)
	}

	// 1. Web A Peer Bob joins EMPTY room FIRST with 1 audio recvonly + 1 video recvonly transceiver.
	pcBob := newTestClientPC(t)
	_, _ = pcBob.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly})
	_, _ = pcBob.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly})

	var mu sync.Mutex
	pktCountByStream := map[string]int{}
	pcBob.OnTrack(func(remote *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		sid := remote.StreamID()
		for {
			if _, _, err := remote.ReadRTP(); err != nil {
				return
			}
			mu.Lock()
			pktCountByStream[sid]++
			mu.Unlock()
		}
	})

	offerBob := makeClientOfferSDP(t, pcBob)
	joinBob, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
		PeerID: "u_bob",
		UserID: "u_bob",
		SDP:    offerBob,
	})
	if err != nil {
		t.Fatalf("JoinSDPPeer Bob: %v", err)
	}
	if err := pcBob.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: joinBob.SDP}); err != nil {
		t.Fatalf("pcBob SetRemoteDescription: %v", err)
	}

	// 2. Alice joins AFTER Bob and publishes audio + camera + presentation video!
	pcAlice := newTestClientPC(t)
	audTr, _ := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2, SDPFmtpLine: "minptime=10;useinbandfec=1"}, "a-aud", "a-stream")
	camTr, _ := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, "a-cam", "a-stream")
	_, _ = pcAlice.AddTrack(audTr)
	_, _ = pcAlice.AddTrack(camTr)
	offerAlice := makeClientOfferSDP(t, pcAlice)
	joinAlice, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
		PeerID:   "u_alice",
		UserID:   "u_alice",
		HasVideo: true,
		SDP:      offerAlice,
	})
	if err != nil {
		t.Fatalf("JoinSDPPeer Alice: %v", err)
	}
	_ = pcAlice.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: joinAlice.SDP})

	pcAlicePres := newTestClientPC(t)
	scrTr, _ := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, "a-scr", "a-screen")
	_, _ = pcAlicePres.AddTrack(scrTr)
	offerPres := makeClientOfferSDP(t, pcAlicePres)
	presResp, err := eng.JoinPresentation(context.Background(), roomID, JoinPresentationRequest{
		PeerID: "u_alice",
		Mode:   PeerModeSDP,
		SDP:    offerPres,
	})
	if err != nil {
		t.Fatalf("JoinPresentation Alice: %v", err)
	}
	_ = pcAlicePres.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: presResp.SDP})

	waitForPeerConnected(t, pcBob, 8*time.Second)
	waitForPeerConnected(t, pcAlice, 8*time.Second)
	waitForPeerConnected(t, pcAlicePres, 8*time.Second)

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		var seq uint16 = 1
		var ts uint32 = 960
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				_ = audTr.WriteRTP(&rtp.Packet{Header: rtp.Header{Version: 2, PayloadType: 111, SequenceNumber: seq, Timestamp: ts}, Payload: []byte{0xF8, 0xFF, 0xFE, 0x11}})
				_ = camTr.WriteRTP(&rtp.Packet{Header: rtp.Header{Version: 2, Marker: true, PayloadType: 100, SequenceNumber: seq, Timestamp: ts * 3}, Payload: []byte{0x10, 0x00, 0x9D, 0x01, 0x2A, 0xCA}})
				_ = scrTr.WriteRTP(&rtp.Packet{Header: rtp.Header{Version: 2, Marker: true, PayloadType: 100, SequenceNumber: seq, Timestamp: ts * 3}, Payload: []byte{0x10, 0x00, 0x9D, 0x01, 0x2A, 0x5C}})
				seq++
				ts += 960
			}
		}
	}()
	defer func() {
		close(stop)
		wg.Wait()
	}()

	// Wait until SFU has registered all 3 Alice tracks and signalled renegotiation_needed to Bob!
	r, _ := eng.lookupRoom(roomID)
	waitDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(waitDeadline) {
		r.mu.RLock()
		ap := r.peers["u_alice"]
		bp := r.peers["u_bob"]
		r.mu.RUnlock()
		ap.mu.Lock()
		nPub := len(ap.published)
		ap.mu.Unlock()
		bp.mu.Lock()
		nSubs := len(bp.subs)
		needsReneg := bp.needsRenegotiation
		bp.mu.Unlock()
		if nPub >= 3 && nSubs >= 3 && needsReneg {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	select {
	case <-renegEvents:
	case <-time.After(3 * time.Second):
		t.Fatalf("expected renegotiation_needed event for early-joining Web A peer Bob")
	}

	// 3. Bob performs server-initiated renegotiation (request_offer -> answer) which upgrades standby slots!
	srvOffer, err := eng.RenegotiateSDPPeer(context.Background(), roomID, RenegotiateSDPPeerRequest{
		PeerID: "u_bob",
		Type:   "request_offer",
	})
	if err != nil {
		t.Fatalf("RenegotiateSDPPeer request_offer: %v", err)
	}
	if err := pcBob.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: srvOffer.SDP}); err != nil {
		t.Fatalf("pcBob SetRemoteDescription(srvOffer): %v", err)
	}
	bobAns, err := pcBob.CreateAnswer(nil)
	if err != nil {
		t.Fatalf("pcBob CreateAnswer: %v", err)
	}
	if err := pcBob.SetLocalDescription(bobAns); err != nil {
		t.Fatalf("pcBob SetLocalDescription(ans): %v", err)
	}
	if _, err := eng.RenegotiateSDPPeer(context.Background(), roomID, RenegotiateSDPPeerRequest{
		PeerID: "u_bob",
		Type:   "answer",
		SDP:    bobAns.SDP,
	}); err != nil {
		t.Fatalf("RenegotiateSDPPeer answer: %v", err)
	}

	// 4. Assert Bob receives live RTP on ALL THREE deterministic StreamIDs!
	wantStreams := []string{"fdb-u-u_alice-aud", "fdb-u-u_alice-cam", "fdb-u-u_alice-scr"}
	rtpDeadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(rtpDeadline) {
		mu.Lock()
		allGood := true
		for _, ws := range wantStreams {
			if pktCountByStream[ws] < 3 {
				allGood = false
				break
			}
		}
		mu.Unlock()
		if allGood {
			return
		}
		time.Sleep(30 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	t.Fatalf("early-joining Web A subscriber missing deterministic StreamIDs; got pktCountByStream=%v", pktCountByStream)
}

//  10. Iter 3 Surgical Regressions: BUG-I2-1 (RenegotiateSDPPeer rollback never exceeds 9/9),
//     BUG-I2-2 (semantically invalid re-JoinPresentation keeps live oldPresPC intact),
//     NEW-F1 (DisallowVideo / DisallowPresentation drops live incoming VP8 RTP with 0 forwarded packets).
func TestRound27Iter3Regression_SFUSurgicalFixes(t *testing.T) {
	t.Run("BUG_I2_1_RenegotiateSDPPeer_rollback_never_exceeds_maxVideo_9", func(t *testing.T) {
		eng := newTestEngine(t, nil)
		const roomID = "r27-i3-bug-i2-1"
		if _, err := eng.CreateRoom(CreateRoomRequest{RoomID: roomID}); err != nil {
			t.Fatalf("CreateRoom: %v", err)
		}

		// Fill 8/9 slots with Telegram video peers + 9th slot with SDP peer "sdp-9" + 10th voice-only peer "tg-10".
		for i := 1; i <= 8; i++ {
			pid := fmt.Sprintf("tg-%d", i)
			if _, err := eng.JoinTelegramPeer(context.Background(), roomID, JoinTelegramPeerRequest{
				PeerID:            pid,
				UserID:            pid,
				HasVideo:          true,
				OfferIncludeVideo: true,
				Payload:           sampleTGPayload(fmt.Sprintf("i3q%d", i), "iter3_quota_password_24ch", uint32(910000+i*100), true),
			}); err != nil {
				t.Fatalf("join %s: %v", pid, err)
			}
		}

		pc9 := newTestClientPC(t)
		vid9, _ := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, "cam-9", "cam-9")
		_, _ = pc9.AddTrack(vid9)
		offer9 := makeClientOfferSDP(t, pc9)
		join9, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
			PeerID:   "sdp-9",
			UserID:   "sdp-9",
			HasVideo: true,
			SDP:      offer9,
		})
		if err != nil {
			t.Fatalf("JoinSDPPeer sdp-9: %v", err)
		}
		if err := pc9.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: join9.SDP}); err != nil {
			t.Fatalf("pc9 SetRemoteDescription: %v", err)
		}

		if _, err := eng.JoinTelegramPeer(context.Background(), roomID, JoinTelegramPeerRequest{
			PeerID:            "tg-10",
			UserID:            "tg-10",
			HasVideo:          false,
			OfferIncludeVideo: true,
			Payload:           sampleTGPayload("i3q10", "iter3_quota_password_24ch", 911000, true),
		}); err != nil {
			t.Fatalf("join tg-10: %v", err)
		}

		// Semantically invalid SDP offer (passes inspectOfferSDP RFC 4566 parse, fails Pion SetRemoteDescription).
		badSemOffer := strings.Join([]string{
			"v=0",
			"o=- 1 1 IN IP4 127.0.0.1",
			"s=-",
			"t=0 0",
			"m=video 9 UDP/TLS/RTP/SAVPF 100",
			"c=IN IP4 0.0.0.0",
			"a=sendrecv",
			"a=rtpmap:100 VP8/90000",
			"",
		}, "\r\n")

		var maxObserved atomic.Int64
		stopMon := make(chan struct{})
		var monWG sync.WaitGroup
		monWG.Add(1)
		go func() {
			defer monWG.Done()
			for {
				select {
				case <-stopMon:
					return
				default:
					if rs, err := eng.GetRoom(roomID); err == nil {
						vc := int64(rs.VideoCount)
						for {
							cur := maxObserved.Load()
							if vc <= cur || maxObserved.CompareAndSwap(cur, vc) {
								break
							}
						}
					}
				}
			}
		}()

		tFalse := false
		tTrue := true

		// Phase A: 30 concurrent iterations of failing "answer" downward renegotiation on sdp-9 vs UpdatePeerMedia(tg-10, true).
		for iter := 0; iter < 30; iter++ {
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				// Wrong-state answer fails pc.SetRemoteDescription -> triggers rollbackMedia while keeping PC stable.
				_, _ = eng.RenegotiateSDPPeer(context.Background(), roomID, RenegotiateSDPPeerRequest{
					PeerID:   "sdp-9",
					Type:     "answer",
					SDP:      join9.SDP,
					HasVideo: &tFalse,
				})
			}()
			go func() {
				defer wg.Done()
				_, _ = eng.UpdatePeerMedia(roomID, UpdatePeerMediaRequest{
					PeerID:   "tg-10",
					HasVideo: &tTrue,
				})
			}()
			wg.Wait()
			if rs, err := eng.GetRoom(roomID); err == nil && rs.VideoCount > 9 {
				close(stopMon)
				monWG.Wait()
				t.Fatalf("QUOTA OVERFLOW BUG (answer iter=%d): VideoCount=%d > 9!", iter, rs.VideoCount)
			}
		}

		// Valid downward RenegotiateSDPPeer(HasVideo=false) MUST commit cleanly and free the 9th slot!
		validReOffer := makeClientOfferSDP(t, pc9)
		reResp, err := eng.RenegotiateSDPPeer(context.Background(), roomID, RenegotiateSDPPeerRequest{
			PeerID:   "sdp-9",
			Type:     "offer",
			SDP:      validReOffer,
			HasVideo: &tFalse,
		})
		if err != nil {
			close(stopMon)
			monWG.Wait()
			t.Fatalf("valid RenegotiateSDPPeer(HasVideo=false): %v", err)
		}
		if reResp.Participant.HasVideo || len(reResp.Participant.VideoSSRCs) != 0 {
			close(stopMon)
			monWG.Wait()
			t.Fatalf("expected HasVideo=false & cleared VideoSSRCs after commit, got %+v", reResp.Participant)
		}

		// Phase B: Re-claim 9th slot via sdp-9b and hammer failing "offer" downward renegotiation vs UpdatePeerMedia(tg-10, true).
		pc9b := newTestClientPC(t)
		vid9b, _ := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, "cam-9b", "cam-9b")
		_, _ = pc9b.AddTrack(vid9b)
		offer9b := makeClientOfferSDP(t, pc9b)
		join9b, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
			PeerID:   "sdp-9b",
			UserID:   "sdp-9b",
			HasVideo: true,
			SDP:      offer9b,
		})
		if err != nil {
			close(stopMon)
			monWG.Wait()
			t.Fatalf("JoinSDPPeer sdp-9b: %v", err)
		}
		_ = pc9b.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: join9b.SDP})

		for iter := 0; iter < 30; iter++ {
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				_, _ = eng.RenegotiateSDPPeer(context.Background(), roomID, RenegotiateSDPPeerRequest{
					PeerID:   "sdp-9b",
					Type:     "offer",
					SDP:      badSemOffer,
					HasVideo: &tFalse,
				})
			}()
			go func() {
				defer wg.Done()
				_, _ = eng.UpdatePeerMedia(roomID, UpdatePeerMediaRequest{
					PeerID:   "tg-10",
					HasVideo: &tTrue,
				})
			}()
			wg.Wait()
			if rs, err := eng.GetRoom(roomID); err == nil && rs.VideoCount > 9 {
				close(stopMon)
				monWG.Wait()
				t.Fatalf("QUOTA OVERFLOW BUG (offer iter=%d): VideoCount=%d > 9!", iter, rs.VideoCount)
			}
		}

		close(stopMon)
		monWG.Wait()

		if got := maxObserved.Load(); got > 9 {
			t.Fatalf("QUOTA OVERFLOW BUG: maxObserved VideoCount=%d > 9!", got)
		}
		rs, _ := eng.GetRoom(roomID)
		if rs.VideoCount != 9 {
			t.Fatalf("expected VideoCount=9 after failed downward renegotiations, got %d", rs.VideoCount)
		}
		// Leaving sdp-9b frees slot 9 for tg-10.
		if _, err := eng.LeavePeer(roomID, "sdp-9b"); err != nil {
			t.Fatalf("LeavePeer sdp-9b: %v", err)
		}
		if _, err := eng.UpdatePeerMedia(roomID, UpdatePeerMediaRequest{PeerID: "tg-10", HasVideo: &tTrue}); err != nil {
			t.Fatalf("expected tg-10 to claim freed 9th slot, got %v", err)
		}
	})

	t.Run("BUG_I2_2_semantically_invalid_re_JoinPresentation_preserves_live_oldPresPC", func(t *testing.T) {
		eng := newTestEngine(t, nil)
		const roomID = "r27-i3-bug-i2-2"
		if _, err := eng.CreateRoom(CreateRoomRequest{RoomID: roomID}); err != nil {
			t.Fatalf("CreateRoom: %v", err)
		}

		if _, err := eng.JoinTelegramPeer(context.Background(), roomID, JoinTelegramPeerRequest{
			PeerID:            "p-pres",
			UserID:            "p-pres",
			HasVideo:          false,
			OfferIncludeVideo: true,
			Payload:           sampleTGPayload("i3p1", "iter3_pres_password_24ch!", 920001, false),
		}); err != nil {
			t.Fatalf("JoinTelegramPeer p-pres: %v", err)
		}
		if _, err := eng.JoinTelegramPeer(context.Background(), roomID, JoinTelegramPeerRequest{
			PeerID:            "p-idle",
			UserID:            "p-idle",
			HasVideo:          false,
			OfferIncludeVideo: true,
			Payload:           sampleTGPayload("i3p2", "iter3_pres_password_24ch!", 920002, false),
		}); err != nil {
			t.Fatalf("JoinTelegramPeer p-idle: %v", err)
		}

		// Start a valid live presentation on p-pres.
		validPresPayload := sampleTGPayload("i3pr1", "iter3_pres_password_24ch!", 921001, true)
		if _, err := eng.JoinPresentation(context.Background(), roomID, JoinPresentationRequest{
			PeerID:  "p-pres",
			Payload: &validPresPayload,
		}); err != nil {
			t.Fatalf("initial JoinPresentation failed: %v", err)
		}

		r, _ := eng.lookupRoom(roomID)
		r.mu.RLock()
		pp := r.peers["p-pres"]
		r.mu.RUnlock()
		pp.mu.Lock()
		origPresPC := pp.presentationPC
		pp.mu.Unlock()
		if origPresPC == nil {
			t.Fatalf("expected non-nil presentationPC after valid JoinPresentation")
		}

		// Syntactically valid RFC 4566 SDP (passes inspectOfferSDP) that fails Pion SetRemoteDescription (no ICE/DTLS).
		semInvalidSDP := strings.Join([]string{
			"v=0",
			"o=- 42 1 IN IP4 127.0.0.1",
			"s=-",
			"t=0 0",
			"m=video 9 UDP/TLS/RTP/SAVPF 100",
			"c=IN IP4 0.0.0.0",
			"a=sendonly",
			"a=rtpmap:100 VP8/90000",
			"",
		}, "\r\n")

		// 1) Re-JoinPresentation with semantically invalid SDP MUST fail AND keep origPresPC alive!
		if _, err := eng.JoinPresentation(context.Background(), roomID, JoinPresentationRequest{
			PeerID: "p-pres",
			Mode:   PeerModeSDP,
			SDP:    semInvalidSDP,
		}); !errors.Is(err, ErrInvalidPayload) {
			t.Fatalf("expected ErrInvalidPayload on semantically invalid re-JoinPresentation, got %v", err)
		}

		pp.mu.Lock()
		curPresPC := pp.presentationPC
		curHasPres := pp.hasPresentation
		curSSRCs := append([]uint32(nil), pp.presentationSSRCs...)
		pp.mu.Unlock()

		if curPresPC != origPresPC {
			t.Fatalf("BUG-I2-2: healthy oldPresPC was replaced/cleared on failed re-JoinPresentation!")
		}
		if origPresPC.ConnectionState() == webrtc.PeerConnectionStateClosed {
			t.Fatalf("BUG-I2-2: healthy oldPresPC was CLOSED before SetRemoteDescription validation!")
		}
		if !curHasPres || len(curSSRCs) == 0 {
			t.Fatalf("BUG-I2-2: expected hasPresentation=true & SSRCs preserved, got hasPres=%v ssrcs=%v", curHasPres, curSSRCs)
		}

		// 2) Failed INITIAL JoinPresentation with the same semantically invalid SDP on p-idle MUST release quota (0 leak)!
		if _, err := eng.JoinPresentation(context.Background(), roomID, JoinPresentationRequest{
			PeerID: "p-idle",
			Mode:   PeerModeSDP,
			SDP:    semInvalidSDP,
		}); !errors.Is(err, ErrInvalidPayload) {
			t.Fatalf("expected ErrInvalidPayload on invalid initial JoinPresentation, got %v", err)
		}
		rs, _ := eng.GetRoom(roomID)
		if rs.VideoCount != 1 {
			t.Fatalf("expected VideoCount=1 (only p-pres, 0 leak from failed p-idle), got %d", rs.VideoCount)
		}
	})

	t.Run("NEW_F1_DisallowVideo_and_DisallowPresentation_drop_live_VP8_RTP", func(t *testing.T) {
		eng := newTestEngine(t, nil)
		const roomID = "r27-i3-new-f1"
		if _, err := eng.CreateRoom(CreateRoomRequest{RoomID: roomID}); err != nil {
			t.Fatalf("CreateRoom: %v", err)
		}

		// Receiver peer sub-1 with audio + video recv slots.
		pcSub := newTestClientPC(t)
		_, _ = pcSub.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly})
		_, _ = pcSub.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly})
		_, _ = pcSub.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly})

		var subAudioPkts, subVideoPkts atomic.Int64
		pcSub.OnTrack(func(remote *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
			for {
				if _, _, err := remote.ReadRTP(); err != nil {
					return
				}
				if remote.Kind() == webrtc.RTPCodecTypeAudio {
					subAudioPkts.Add(1)
				} else {
					subVideoPkts.Add(1)
				}
			}
		})

		subOffer := makeClientOfferSDP(t, pcSub)
		subResp, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
			PeerID: "sub-1",
			UserID: "sub-1",
			SDP:    subOffer,
		})
		if err != nil {
			t.Fatalf("JoinSDPPeer sub-1: %v", err)
		}
		if err := pcSub.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: subResp.SDP}); err != nil {
			t.Fatalf("pcSub SetRemoteDescription: %v", err)
		}

		// Sender peer pub-blocked joins with DisallowVideo=true, DisallowPresentation=true,
		// while carrying live Opus audio + sendable camera VP8 + sendable screen VP8 tracks!
		pcPub := newTestClientPC(t)
		audTr, _ := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}, "aud-1", "aud-1")
		camTr, _ := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, "cam-1", "cam-1")
		scrTr, _ := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, "screen-1", "screen-1")
		_, _ = pcPub.AddTrack(audTr)
		_, _ = pcPub.AddTrack(camTr)
		_, _ = pcPub.AddTrack(scrTr)

		pubOffer := makeClientOfferSDP(t, pcPub)
		pubResp, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
			PeerID:               "pub-blocked",
			UserID:               "pub-blocked",
			HasVideo:             false,
			HasPresentation:      false,
			DisallowVideo:        true,
			DisallowPresentation: true,
			SDP:                  pubOffer,
		})
		if err != nil {
			t.Fatalf("JoinSDPPeer pub-blocked: %v", err)
		}
		if err := pcPub.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: pubResp.SDP}); err != nil {
			t.Fatalf("pcPub SetRemoteDescription: %v", err)
		}

		waitForPeerConnected(t, pcSub, 8*time.Second)
		waitForPeerConnected(t, pcPub, 8*time.Second)

		// Pump 25 packets of audio + cam VP8 + screen VP8!
		for i := uint16(1); i <= 25; i++ {
			_ = audTr.WriteRTP(&rtp.Packet{
				Header:  rtp.Header{Version: 2, PayloadType: 111, SequenceNumber: i, Timestamp: uint32(i) * 960},
				Payload: []byte{0xF8, 0xFF, 0xFE, 0x22, 0x33},
			})
			_ = camTr.WriteRTP(&rtp.Packet{
				Header:  rtp.Header{Version: 2, Marker: true, PayloadType: 100, SequenceNumber: i, Timestamp: uint32(i) * 3000},
				Payload: []byte{0x10, 0x00, 0x9D, 0x01, 0x2A, 0xCA, 0xFE},
			})
			_ = scrTr.WriteRTP(&rtp.Packet{
				Header:  rtp.Header{Version: 2, Marker: true, PayloadType: 100, SequenceNumber: i, Timestamp: uint32(i) * 3000},
				Payload: []byte{0x10, 0x00, 0x9D, 0x01, 0x2A, 0x5C, 0xEE},
			})
			time.Sleep(15 * time.Millisecond)
		}

		// Wait until audio packets definitely flow through SFU to sub-1 (proving live media path).
		deadline := time.Now().Add(4 * time.Second)
		for time.Now().Before(deadline) && subAudioPkts.Load() < 5 {
			time.Sleep(20 * time.Millisecond)
		}
		if subAudioPkts.Load() < 5 {
			t.Fatalf("expected audio RTP to flow to sub-1, got %d", subAudioPkts.Load())
		}

		rs, _ := eng.GetRoom(roomID)
		var blockedState ParticipantState
		for _, ps := range rs.Participants {
			if ps.PeerID == "pub-blocked" {
				blockedState = ps
				break
			}
		}
		if blockedState.HasVideo || blockedState.HasPresentation || len(blockedState.VideoSSRCs) != 0 || len(blockedState.PresentationSSRCs) != 0 {
			t.Fatalf("NEW-F1 BYPASS: disallowed video/presentation track promoted SFU state: %+v", blockedState)
		}
		if blockedState.VideoPackets != 0 {
			t.Fatalf("NEW-F1 BYPASS: expected VideoPackets=0, got %d", blockedState.VideoPackets)
		}
		if got := subVideoPkts.Load(); got != 0 {
			t.Fatalf("NEW-F1 BYPASS: expected 0 forwarded video RTP packets to sub-1, got %d", got)
		}
	})
}

// 11. Iter 4 Surgical Regressions:
//   - BUG-I3-1: Asymmetric DisallowVideo=false/DisallowPresentation=true + maxVideo=9 + 3rd-track cap
//     against Chrome getDisplayMedia() non-"screen" UUID 2nd/3rd video tracks.
//   - BUG-I3-2 / R2-I3-1: Independent videoGen/presentationGen + uncommitted reservation refcounts
//     (0 quota leak on double-failing upward RenegotiateSDPPeer, 0 silent downward commit drops
//     when racing against LeavePresentation).
//   - BUG-I3-3 / R2-I3-2: UpdatePeerMedia & JoinPresentation enforce DisallowVideo/DisallowPresentation
//     and refresh flags live mid-call when explicit pointers are supplied.
func TestRound27Iter4Regression_SFUSurgicalFixes(t *testing.T) {
	t.Run("BUG_I3_1_asymmetric_DisallowPresentation_and_maxVideo_9_UUID_second_video_track", func(t *testing.T) {
		// Part A: Asymmetric DisallowVideo=false, DisallowPresentation=true with camera VP8 + Chrome UUID 2nd VP8.
		t.Run("asymmetric_DisallowPresentation_blocks_UUID_second_track", func(t *testing.T) {
			eng := newTestEngine(t, nil)
			const roomID = "r27-i4-bug-i3-1a"
			if _, err := eng.CreateRoom(CreateRoomRequest{RoomID: roomID}); err != nil {
				t.Fatalf("CreateRoom: %v", err)
			}

			pcSub := newTestClientPC(t)
			_, _ = pcSub.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly})
			_, _ = pcSub.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly})
			_, _ = pcSub.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly})

			var subAudGot, camGot, uuidScreenGot atomic.Int64
			pcSub.OnTrack(func(remote *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
				for {
					pkt, _, err := remote.ReadRTP()
					if err != nil {
						return
					}
					if remote.Kind() == webrtc.RTPCodecTypeAudio {
						subAudGot.Add(1)
					} else if len(pkt.Payload) >= 6 {
						switch pkt.Payload[5] {
						case 0xCA:
							camGot.Add(1)
						case 0x5C:
							uuidScreenGot.Add(1)
						}
					}
				}
			})

			subOffer := makeClientOfferSDP(t, pcSub)
			subResp, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
				PeerID: "sub-1",
				UserID: "sub-1",
				SDP:    subOffer,
			})
			if err != nil {
				t.Fatalf("JoinSDPPeer sub-1: %v", err)
			}
			if err := pcSub.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: subResp.SDP}); err != nil {
				t.Fatalf("pcSub SetRemoteDescription: %v", err)
			}

			// Publisher carries Opus + camera VP8 + Chrome getDisplayMedia() random-UUID VP8 (NO "screen" substring!).
			pcPub := newTestClientPC(t)
			audTr, _ := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}, "a1111111-1111-4000-8000-000000000001", "s1111111-1111-4000-8000-000000000001")
			camTr, _ := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, "b2222222-2222-4000-8000-000000000002", "s2222222-2222-4000-8000-000000000002")
			uuidScrTr, _ := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, "c3333333-3333-4000-8000-000000000003", "s3333333-3333-4000-8000-000000000003")
			_, _ = pcPub.AddTrack(audTr)
			_, _ = pcPub.AddTrack(camTr)
			_, _ = pcPub.AddTrack(uuidScrTr)

			pubOffer := makeClientOfferSDP(t, pcPub)
			pubResp, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
				PeerID:               "pub-asym",
				UserID:               "pub-asym",
				HasVideo:             true,
				HasPresentation:      false,
				DisallowVideo:        false,
				DisallowPresentation: true,
				SDP:                  pubOffer,
			})
			if err != nil {
				t.Fatalf("JoinSDPPeer pub-asym: %v", err)
			}
			if err := pcPub.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: pubResp.SDP}); err != nil {
				t.Fatalf("pcPub SetRemoteDescription: %v", err)
			}

			waitForPeerConnected(t, pcSub, 8*time.Second)
			waitForPeerConnected(t, pcPub, 8*time.Second)

			// Phase 1: Establish camera track first so camera RTP flows cleanly to sub-1.
			var seq uint16 = 1
			for i := 0; i < 20; i++ {
				_ = audTr.WriteRTP(&rtp.Packet{
					Header:  rtp.Header{Version: 2, PayloadType: 111, SequenceNumber: seq, Timestamp: uint32(seq) * 960},
					Payload: []byte{0xF8, 0xFF, 0xFE, 0x01, 0x02},
				})
				_ = camTr.WriteRTP(&rtp.Packet{
					Header:  rtp.Header{Version: 2, Marker: true, PayloadType: 100, SequenceNumber: seq, Timestamp: uint32(seq) * 3000},
					Payload: []byte{0x10, 0x00, 0x9D, 0x01, 0x2A, 0xCA, 0x01},
				})
				seq++
				time.Sleep(15 * time.Millisecond)
			}
			camDeadline := time.Now().Add(4 * time.Second)
			for time.Now().Before(camDeadline) && camGot.Load() < 5 {
				_ = camTr.WriteRTP(&rtp.Packet{
					Header:  rtp.Header{Version: 2, Marker: true, PayloadType: 100, SequenceNumber: seq, Timestamp: uint32(seq) * 3000},
					Payload: []byte{0x10, 0x00, 0x9D, 0x01, 0x2A, 0xCA, 0x01},
				})
				seq++
				time.Sleep(20 * time.Millisecond)
			}
			if camGot.Load() < 5 {
				t.Fatalf("expected allowed camera VP8 RTP to reach sub-1, got camGot=%d", camGot.Load())
			}

			// Phase 2: Attempt to inject 2nd Chrome UUID screen-share VP8 track while DisallowPresentation=true.
			for i := 0; i < 30; i++ {
				_ = camTr.WriteRTP(&rtp.Packet{
					Header:  rtp.Header{Version: 2, Marker: true, PayloadType: 100, SequenceNumber: seq, Timestamp: uint32(seq) * 3000},
					Payload: []byte{0x10, 0x00, 0x9D, 0x01, 0x2A, 0xCA, 0x02},
				})
				_ = uuidScrTr.WriteRTP(&rtp.Packet{
					Header:  rtp.Header{Version: 2, Marker: true, PayloadType: 100, SequenceNumber: seq, Timestamp: uint32(seq) * 3000},
					Payload: []byte{0x10, 0x00, 0x9D, 0x01, 0x2A, 0x5C, 0x99},
				})
				seq++
				time.Sleep(15 * time.Millisecond)
			}
			time.Sleep(120 * time.Millisecond)

			r, _ := eng.lookupRoom(roomID)
			r.mu.RLock()
			pubPeer := r.peers["pub-asym"]
			r.mu.RUnlock()
			pubPeer.mu.Lock()
			pubVidTracks := 0
			for _, pub := range pubPeer.published {
				if pub.kind == webrtc.RTPCodecTypeVideo {
					pubVidTracks++
				}
			}
			pubPeer.mu.Unlock()

			rs, _ := eng.GetRoom(roomID)
			if uuidScreenGot.Load() != 0 || pubVidTracks != 1 || rs.VideoCount != 1 {
				t.Fatalf("BUG-I3-1 BYPASS: asymmetric DisallowPresentation=true leaked UUID 2nd track! camGot=%d uuidScreenGot=%d pubVidTracks=%d VideoCount=%d",
					camGot.Load(), uuidScreenGot.Load(), pubVidTracks, rs.VideoCount)
			}
		})

		// Part B: At 9/9 maxVideo quota, peer 9 sending camera + 2nd Chrome UUID VP8 MUST be blocked (pubVidTracks==1, VideoCount==9).
		t.Run("maxVideo_9_blocks_UUID_second_track_and_caps_3rd_track", func(t *testing.T) {
			eng := newTestEngine(t, nil)
			const roomID = "r27-i4-bug-i3-1b"
			if _, err := eng.CreateRoom(CreateRoomRequest{RoomID: roomID}); err != nil {
				t.Fatalf("CreateRoom: %v", err)
			}

			for i := 1; i <= 8; i++ {
				pid := fmt.Sprintf("tg-%d", i)
				if _, err := eng.JoinTelegramPeer(context.Background(), roomID, JoinTelegramPeerRequest{
					PeerID:            pid,
					UserID:            pid,
					HasVideo:          true,
					OfferIncludeVideo: true,
					Payload:           sampleTGPayload(fmt.Sprintf("i4q%d", i), "iter4_quota_password_24ch", uint32(940000+i*100), true),
				}); err != nil {
					t.Fatalf("join %s: %v", pid, err)
				}
			}

			pc9 := newTestClientPC(t)
			cam9, _ := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, "d1111111-1111-4000-8000-000000000001", "u1111111-1111-4000-8000-000000000001")
			extra9, _ := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, "d2222222-2222-4000-8000-000000000002", "u2222222-2222-4000-8000-000000000002")
			_, _ = pc9.AddTrack(cam9)
			_, _ = pc9.AddTrack(extra9)

			offer9 := makeClientOfferSDP(t, pc9)
			join9, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
				PeerID:          "sdp-9",
				UserID:          "sdp-9",
				HasVideo:        true,
				HasPresentation: false,
				SDP:             offer9,
			})
			if err != nil {
				t.Fatalf("JoinSDPPeer sdp-9: %v", err)
			}
			if err := pc9.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: join9.SDP}); err != nil {
				t.Fatalf("pc9 SetRemoteDescription: %v", err)
			}
			waitForPeerConnected(t, pc9, 8*time.Second)

			// Pump BOTH tracks simultaneously to also stress concurrent OnTrack classification atomicity!
			for seq := uint16(1); seq <= 35; seq++ {
				_ = cam9.WriteRTP(&rtp.Packet{
					Header:  rtp.Header{Version: 2, Marker: true, PayloadType: 100, SequenceNumber: seq, Timestamp: uint32(seq) * 3000},
					Payload: []byte{0x10, 0x00, 0x9D, 0x01, 0x2A, 0xCA},
				})
				_ = extra9.WriteRTP(&rtp.Packet{
					Header:  rtp.Header{Version: 2, Marker: true, PayloadType: 100, SequenceNumber: seq, Timestamp: uint32(seq) * 3000},
					Payload: []byte{0x10, 0x00, 0x9D, 0x01, 0x2A, 0x5C},
				})
				time.Sleep(15 * time.Millisecond)
			}
			time.Sleep(120 * time.Millisecond)

			r, _ := eng.lookupRoom(roomID)
			r.mu.RLock()
			p9 := r.peers["sdp-9"]
			r.mu.RUnlock()
			p9.mu.Lock()
			pubVidTracks := 0
			for _, pub := range p9.published {
				if pub.kind == webrtc.RTPCodecTypeVideo {
					pubVidTracks++
				}
			}
			hasPres := p9.hasPresentation
			p9.mu.Unlock()

			rs, _ := eng.GetRoom(roomID)
			if pubVidTracks != 1 || hasPres || rs.VideoCount != 9 {
				t.Fatalf("BUG-I3-1 QUOTA BYPASS at 9/9: sdp-9 pubVidTracks=%d (want 1), hasPres=%v (want false), VideoCount=%d (want 9)",
					pubVidTracks, hasPres, rs.VideoCount)
			}

			// Also verify a peer under quota sending 3 distinct non-simulcast UUID video tracks is capped to 2 (1 cam + 1 pres).
			const roomID3 = "r27-i4-bug-i3-1c"
			if _, err := eng.CreateRoom(CreateRoomRequest{RoomID: roomID3}); err != nil {
				t.Fatalf("CreateRoom3: %v", err)
			}
			pc3 := newTestClientPC(t)
			t1, _ := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, "e1111111-1111-4000-8000-000000000001", "v1")
			t2, _ := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, "e2222222-2222-4000-8000-000000000002", "v2")
			t3, _ := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, "e3333333-3333-4000-8000-000000000003", "v3")
			_, _ = pc3.AddTrack(t1)
			_, _ = pc3.AddTrack(t2)
			_, _ = pc3.AddTrack(t3)
			offer3 := makeClientOfferSDP(t, pc3)
			join3, err := eng.JoinSDPPeer(context.Background(), roomID3, JoinSDPPeerRequest{
				PeerID:   "sdp-3trk",
				UserID:   "sdp-3trk",
				HasVideo: true,
				SDP:      offer3,
			})
			if err != nil {
				t.Fatalf("JoinSDPPeer sdp-3trk: %v", err)
			}
			if err := pc3.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: join3.SDP}); err != nil {
				t.Fatalf("pc3 SetRemoteDescription: %v", err)
			}
			waitForPeerConnected(t, pc3, 8*time.Second)

			for seq := uint16(1); seq <= 35; seq++ {
				pkt := &rtp.Packet{
					Header:  rtp.Header{Version: 2, Marker: true, PayloadType: 100, SequenceNumber: seq, Timestamp: uint32(seq) * 3000},
					Payload: []byte{0x10, 0x00, 0x9D, 0x01, 0x2A, 0xAA},
				}
				_ = t1.WriteRTP(pkt)
				_ = t2.WriteRTP(pkt)
				_ = t3.WriteRTP(pkt)
				time.Sleep(15 * time.Millisecond)
			}
			time.Sleep(120 * time.Millisecond)

			r3, _ := eng.lookupRoom(roomID3)
			r3.mu.RLock()
			p3 := r3.peers["sdp-3trk"]
			r3.mu.RUnlock()
			p3.mu.Lock()
			pub3Vid := 0
			for _, pub := range p3.published {
				if pub.kind == webrtc.RTPCodecTypeVideo {
					pub3Vid++
				}
			}
			p3.mu.Unlock()
			rs3, _ := eng.GetRoom(roomID3)
			if pub3Vid != 2 || rs3.VideoCount != 2 {
				t.Fatalf("BUG-I3-1 3RD-TRACK CAP FAILED: expected strictly 2 video tracks (1 cam + 1 pres) & VideoCount=2, got pub3Vid=%d VideoCount=%d",
					pub3Vid, rs3.VideoCount)
			}
		})
	})

	t.Run("BUG_I3_2_RenegotiateSDPPeer_double_failing_upward_0_leak_and_concurrent_LeavePresentation_commit", func(t *testing.T) {
		// Part A: Double-failing concurrent upward RenegotiateSDPPeer(Type="answer", HasVideo=&true) at 8/9 quota
		// + concurrent failing HasVideo=&true vs failing HasVideo=&false MUST leak 0 slots (VideoCount==8, tg-10 succeeds).
		t.Run("double_failing_upward_renegotiate_leaks_0_quota", func(t *testing.T) {
			eng := newTestEngine(t, nil)
			const roomID = "r27-i4-bug-i3-2a"
			if _, err := eng.CreateRoom(CreateRoomRequest{RoomID: roomID}); err != nil {
				t.Fatalf("CreateRoom: %v", err)
			}

			for i := 1; i <= 8; i++ {
				pid := fmt.Sprintf("tg-%d", i)
				if _, err := eng.JoinTelegramPeer(context.Background(), roomID, JoinTelegramPeerRequest{
					PeerID:            pid,
					UserID:            pid,
					HasVideo:          true,
					OfferIncludeVideo: true,
					Payload:           sampleTGPayload(fmt.Sprintf("i4g%d", i), "iter4_gen_password_24ch!!", uint32(950000+i*100), true),
				}); err != nil {
					t.Fatalf("join %s: %v", pid, err)
				}
			}

			pc9 := newTestClientPC(t)
			aud9, _ := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}, "a9", "a9")
			_, _ = pc9.AddTrack(aud9)
			offer9 := makeClientOfferSDP(t, pc9)
			join9, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
				PeerID:   "sdp-9",
				UserID:   "sdp-9",
				HasVideo: false,
				SDP:      offer9,
			})
			if err != nil {
				t.Fatalf("JoinSDPPeer sdp-9: %v", err)
			}
			if err := pc9.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: join9.SDP}); err != nil {
				t.Fatalf("pc9 SetRemoteDescription: %v", err)
			}

			if _, err := eng.JoinTelegramPeer(context.Background(), roomID, JoinTelegramPeerRequest{
				PeerID:            "tg-10",
				UserID:            "tg-10",
				HasVideo:          false,
				OfferIncludeVideo: true,
				Payload:           sampleTGPayload("i4g10", "iter4_gen_password_24ch!!", 951000, true),
			}); err != nil {
				t.Fatalf("join tg-10: %v", err)
			}

			tTrue := true
			tFalse := false

			// 20 iterations: double-failing upward answer(HasVideo=true) x2 AND upward(true) vs failing downward(false).
			for iter := 0; iter < 20; iter++ {
				var err1, err2 error
				var wg sync.WaitGroup
				wg.Add(2)
				go func() {
					defer wg.Done()
					_, err1 = eng.RenegotiateSDPPeer(context.Background(), roomID, RenegotiateSDPPeerRequest{
						PeerID:   "sdp-9",
						Type:     "answer",
						SDP:      join9.SDP,
						HasVideo: &tTrue,
					})
				}()
				go func() {
					defer wg.Done()
					want := tTrue
					if iter%2 == 1 {
						want = tFalse
					}
					_, err2 = eng.RenegotiateSDPPeer(context.Background(), roomID, RenegotiateSDPPeerRequest{
						PeerID:   "sdp-9",
						Type:     "answer",
						SDP:      join9.SDP,
						HasVideo: &want,
					})
				}()
				wg.Wait()

				if !errors.Is(err1, ErrInvalidPayload) || !errors.Is(err2, ErrInvalidPayload) {
					t.Fatalf("iter=%d expected both failing answers to return ErrInvalidPayload, got err1=%v err2=%v", iter, err1, err2)
				}
				rs, _ := eng.GetRoom(roomID)
				if rs.VideoCount != 8 {
					t.Fatalf("BUG-I3-2 QUOTA LEAK at iter=%d: VideoCount=%d (want 8)", iter, rs.VideoCount)
				}
				for _, ps := range rs.Participants {
					if ps.PeerID == "sdp-9" && ps.HasVideo {
						t.Fatalf("BUG-I3-2 QUOTA LEAK at iter=%d: sdp-9.HasVideo stuck true!", iter)
					}
				}
			}

			// Slot 9 MUST remain free for tg-10!
			if resp10, err := eng.UpdatePeerMedia(roomID, UpdatePeerMediaRequest{
				PeerID:   "tg-10",
				HasVideo: &tTrue,
			}); err != nil || !resp10.HasVideo {
				t.Fatalf("BUG-I3-2 QUOTA LEAK: tg-10 could not claim slot 9: err=%v resp=%+v", err, resp10)
			}
			rs, _ := eng.GetRoom(roomID)
			if rs.VideoCount != 9 {
				t.Fatalf("expected VideoCount=9 after tg-10 claimed slot 9, got %d", rs.VideoCount)
			}
		})

		// Part B: Concurrent valid downward RenegotiateSDPPeer(Type="offer", HasVideo=&false) + LeavePresentation
		// MUST NEVER silently drop camera release (Participant.HasVideo == false on every iteration).
		t.Run("concurrent_valid_downward_renegotiate_and_LeavePresentation_never_drops_commit", func(t *testing.T) {
			eng := newTestEngine(t, nil)
			const roomID = "r27-i4-bug-i3-2b"
			if _, err := eng.CreateRoom(CreateRoomRequest{RoomID: roomID}); err != nil {
				t.Fatalf("CreateRoom: %v", err)
			}

			pc := newTestClientPC(t)
			camTr, _ := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, "cam-b", "cam-b")
			_, _ = pc.AddTrack(camTr)
			initOffer := makeClientOfferSDP(t, pc)
			joinResp, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
				PeerID:   "sdp-both",
				UserID:   "sdp-both",
				HasVideo: true,
				SDP:      initOffer,
			})
			if err != nil {
				t.Fatalf("JoinSDPPeer: %v", err)
			}
			if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: joinResp.SDP}); err != nil {
				t.Fatalf("pc SetRemoteDescription: %v", err)
			}

			tTrue := true
			tFalse := false

			for iter := 0; iter < 30; iter++ {
				// Ensure camera is active and presentation is joined before each race iteration.
				if _, err := eng.UpdatePeerMedia(roomID, UpdatePeerMediaRequest{
					PeerID:   "sdp-both",
					HasVideo: &tTrue,
				}); err != nil {
					t.Fatalf("iter=%d UpdatePeerMedia(true): %v", iter, err)
				}
				presPayload := sampleTGPayload(fmt.Sprintf("pr%02d", iter), "iter4_pres_race_pwd_24ch!", uint32(960000+iter*10), true)
				if _, err := eng.JoinPresentation(context.Background(), roomID, JoinPresentationRequest{
					PeerID:  "sdp-both",
					Mode:    PeerModeTelegram,
					Payload: &presPayload,
				}); err != nil {
					t.Fatalf("iter=%d JoinPresentation: %v", iter, err)
				}

				reOffer := makeClientOfferSDP(t, pc)

				var reResp *RenegotiateSDPPeerResponse
				var reErr, leaveErr error
				var wg sync.WaitGroup
				wg.Add(2)
				go func() {
					defer wg.Done()
					reResp, reErr = eng.RenegotiateSDPPeer(context.Background(), roomID, RenegotiateSDPPeerRequest{
						PeerID:   "sdp-both",
						Type:     "offer",
						SDP:      reOffer,
						HasVideo: &tFalse,
					})
				}()
				go func() {
					defer wg.Done()
					_, leaveErr = eng.LeavePresentation(roomID, "sdp-both")
				}()
				wg.Wait()

				if reErr != nil {
					t.Fatalf("iter=%d valid downward RenegotiateSDPPeer failed: %v", iter, reErr)
				}
				if leaveErr != nil {
					t.Fatalf("iter=%d LeavePresentation failed: %v", iter, leaveErr)
				}
				if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: reResp.SDP}); err != nil {
					t.Fatalf("iter=%d pc SetRemoteDescription(reResp): %v", iter, err)
				}
				if reResp.Participant.HasVideo {
					t.Fatalf("BUG-I3-2 SILENT COMMIT DROP at iter=%d: RenegotiateSDPPeer(HasVideo=false) returned err=nil yet Participant.HasVideo is STILL TRUE!", iter)
				}
				rs, _ := eng.GetRoom(roomID)
				if rs.VideoCount != 0 {
					t.Fatalf("BUG-I3-2 at iter=%d: expected VideoCount=0 after HasVideo=false + LeavePresentation, got %d", iter, rs.VideoCount)
				}
			}
		})
	})

	t.Run("BUG_I3_3_UpdatePeerMedia_and_JoinPresentation_Disallow_enforcement_and_midcall_refresh", func(t *testing.T) {
		eng := newTestEngine(t, nil)
		const roomID = "r27-i4-bug-i3-3"
		if _, err := eng.CreateRoom(CreateRoomRequest{RoomID: roomID}); err != nil {
			t.Fatalf("CreateRoom: %v", err)
		}

		// Peer joins with DisallowVideo=true and DisallowPresentation=true.
		if _, err := eng.JoinTelegramPeer(context.Background(), roomID, JoinTelegramPeerRequest{
			PeerID:               "tg-locked",
			UserID:               "tg-locked",
			HasVideo:             false,
			OfferIncludeVideo:    true,
			DisallowVideo:        true,
			DisallowPresentation: true,
			Payload:              sampleTGPayload("i4lk", "iter4_lock_password_24ch!", 970001, true),
		}); err != nil {
			t.Fatalf("JoinTelegramPeer tg-locked: %v", err)
		}

		tTrue := true
		tFalse := false

		// 1) UpdatePeerMedia(HasVideo=&true) without clearing DisallowVideo MUST fail with ErrInvalidPayload & VideoCount==0!
		if _, err := eng.UpdatePeerMedia(roomID, UpdatePeerMediaRequest{
			PeerID:   "tg-locked",
			HasVideo: &tTrue,
		}); !errors.Is(err, ErrInvalidPayload) {
			t.Fatalf("BUG-I3-3 BYPASS: expected ErrInvalidPayload on UpdatePeerMedia(HasVideo=true) with DisallowVideo=true, got %v", err)
		}

		// 2) JoinPresentation without clearing DisallowPresentation MUST fail with ErrInvalidPayload & VideoCount==0!
		presPayload := sampleTGPayload("i4lp", "iter4_lock_password_24ch!", 970101, true)
		if _, err := eng.JoinPresentation(context.Background(), roomID, JoinPresentationRequest{
			PeerID:  "tg-locked",
			Mode:    PeerModeTelegram,
			Payload: &presPayload,
		}); !errors.Is(err, ErrInvalidPayload) {
			t.Fatalf("BUG-I3-3 BYPASS: expected ErrInvalidPayload on JoinPresentation with DisallowPresentation=true, got %v", err)
		}

		rs, _ := eng.GetRoom(roomID)
		if rs.VideoCount != 0 {
			t.Fatalf("BUG-I3-3 BYPASS: expected VideoCount=0 after rejected UpdatePeerMedia/JoinPresentation, got %d", rs.VideoCount)
		}

		// 3) Passing DisallowVideo=&false refreshes & permits mid-call!
		medResp, err := eng.UpdatePeerMedia(roomID, UpdatePeerMediaRequest{
			PeerID:        "tg-locked",
			HasVideo:      &tTrue,
			DisallowVideo: &tFalse,
		})
		if err != nil {
			t.Fatalf("expected UpdatePeerMedia(HasVideo=true, DisallowVideo=false) to succeed mid-call, got %v", err)
		}
		if !medResp.HasVideo {
			t.Fatalf("expected HasVideo=true after mid-call DisallowVideo=false refresh")
		}

		// 4) Passing DisallowPresentation=&false refreshes & permits mid-call!
		presResp, err := eng.JoinPresentation(context.Background(), roomID, JoinPresentationRequest{
			PeerID:               "tg-locked",
			Mode:                 PeerModeTelegram,
			DisallowPresentation: &tFalse,
			Payload:              &presPayload,
		})
		if err != nil {
			t.Fatalf("expected JoinPresentation(DisallowPresentation=false) to succeed mid-call, got %v", err)
		}
		if !presResp.Active || !presResp.Participant.HasPresentation {
			t.Fatalf("expected Active=true & HasPresentation=true after mid-call DisallowPresentation=false refresh, got %+v", presResp)
		}

		rsAfter, _ := eng.GetRoom(roomID)
		if rsAfter.VideoCount != 2 {
			t.Fatalf("expected VideoCount=2 after mid-call unlock of camera + presentation, got %d", rsAfter.VideoCount)
		}
	})
}

// 12. Iter 5 Surgical Regressions:
//   - BUG-I4-2: handleIncomingTrack drains disallowed video/presentation RTP without killing Pion's
//     single-shot OnTrack SSRC, then re-runs admission and resumes live VP8 on the SAME SSRC once
//     disallowVideo/disallowPresentation flips to false (plus clean exit on peer/engine close).
//   - BUG-I4-3: UpdatePeerMedia (DisallowVideo / DisallowPresentation) and RenegotiateSDPPeer
//     immediately clear hasVideo/hasPresentation + SSRCs + pending reserves + bump gen, detach
//     live tracks, close presentationPC strictly outside locks, and free maxVideo=9 quota.
func TestRound27Iter5Regression_SFUSurgicalFixes(t *testing.T) {
	t.Run("BUG_I4_2_blocked_VP8_drained_then_midcall_enable_resumes_same_SSRC_and_clean_exit", func(t *testing.T) {
		eng := newTestEngine(t, nil)
		const roomID = "r27-i5-bug-i4-2"
		if _, err := eng.CreateRoom(CreateRoomRequest{RoomID: roomID}); err != nil {
			t.Fatalf("CreateRoom: %v", err)
		}

		// Receiver sub joins with pre-negotiated recvonly audio + video standby slots (zero renegotiation needed).
		pcSub := newTestClientPC(t)
		_, _ = pcSub.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly})
		_, _ = pcSub.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly})
		var subAudGot, subVidGot atomic.Int64
		pcSub.OnTrack(func(remote *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
			for {
				if _, _, err := remote.ReadRTP(); err != nil {
					return
				}
				if remote.Kind() == webrtc.RTPCodecTypeAudio {
					subAudGot.Add(1)
				} else {
					subVidGot.Add(1)
				}
			}
		})
		subResp, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
			PeerID: "sub-1",
			UserID: "sub-1",
			SDP:    makeClientOfferSDP(t, pcSub),
		})
		if err != nil {
			t.Fatalf("JoinSDPPeer sub-1: %v", err)
		}
		if err := pcSub.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: subResp.SDP}); err != nil {
			t.Fatalf("pcSub SetRemoteDescription: %v", err)
		}

		// Publisher pub joins with DisallowVideo=true, HasVideo=false, carrying Opus + VP8 tracks.
		pcPub := newTestClientPC(t)
		audTr, _ := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}, "i5-aud", "i5-aud")
		vidTr, _ := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, "i5-cam", "i5-cam")
		_, _ = pcPub.AddTrack(audTr)
		_, _ = pcPub.AddTrack(vidTr)
		pubResp, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
			PeerID:        "pub-1",
			UserID:        "pub-1",
			HasVideo:      false,
			DisallowVideo: true,
			SDP:           makeClientOfferSDP(t, pcPub),
		})
		if err != nil {
			t.Fatalf("JoinSDPPeer pub-1: %v", err)
		}
		if err := pcPub.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: pubResp.SDP}); err != nil {
			t.Fatalf("pcPub SetRemoteDescription: %v", err)
		}

		waitForPeerConnected(t, pcSub, 8*time.Second)
		waitForPeerConnected(t, pcPub, 8*time.Second)

		var seq uint16 = 1
		pumpPair := func(count int, withAudio bool) {
			for i := 0; i < count; i++ {
				if withAudio {
					_ = audTr.WriteRTP(&rtp.Packet{
						Header:  rtp.Header{Version: 2, PayloadType: 111, SequenceNumber: seq, Timestamp: uint32(seq) * 960},
						Payload: []byte{0xF8, 0xFF, 0xFE, 0x11, 0x22},
					})
				}
				_ = vidTr.WriteRTP(&rtp.Packet{
					Header:  rtp.Header{Version: 2, Marker: true, PayloadType: 100, SequenceNumber: seq, Timestamp: uint32(seq) * 3000},
					Payload: []byte{0x10, 0x00, 0x9D, 0x01, 0x2A, 0xCA, byte(seq)},
				})
				seq++
				time.Sleep(15 * time.Millisecond)
			}
		}

		// Phase 1: Pump Opus + VP8 while DisallowVideo=true -> VP8 MUST be drained (0 quota, 0 VideoPackets, 0 forwarding, 0 published video tracks).
		pumpPair(30, true)
		deadline := time.Now().Add(4 * time.Second)
		for time.Now().Before(deadline) && subAudGot.Load() < 5 {
			pumpPair(5, true)
		}
		if subAudGot.Load() < 5 {
			t.Fatalf("expected live Opus audio during Phase 1, got subAudGot=%d", subAudGot.Load())
		}
		time.Sleep(100 * time.Millisecond)

		r, _ := eng.lookupRoom(roomID)
		r.mu.RLock()
		pubPeer := r.peers["pub-1"]
		r.mu.RUnlock()
		pubPeer.mu.Lock()
		pubVidTracks := 0
		for _, pub := range pubPeer.published {
			if pub.kind == webrtc.RTPCodecTypeVideo {
				pubVidTracks++
			}
		}
		pubPeer.mu.Unlock()

		rs1, _ := eng.GetRoom(roomID)
		var ps1 ParticipantState
		for _, ps := range rs1.Participants {
			if ps.PeerID == "pub-1" {
				ps1 = ps
			}
		}
		if rs1.VideoCount != 0 || ps1.HasVideo || ps1.VideoPackets != 0 || subVidGot.Load() != 0 || pubVidTracks != 0 {
			t.Fatalf("Phase 1 disallowed VP8 leaked: VideoCount=%d HasVideo=%v VideoPackets=%d subVidGot=%d pubVidTracks=%d",
				rs1.VideoCount, ps1.HasVideo, ps1.VideoPackets, subVidGot.Load(), pubVidTracks)
		}

		// Phase 2: Mid-call enable without rejoin -> UpdatePeerMedia(HasVideo=true, DisallowVideo=false)!
		tTrue := true
		tFalse := false
		if _, err := eng.UpdatePeerMedia(roomID, UpdatePeerMediaRequest{
			PeerID:        "pub-1",
			HasVideo:      &tTrue,
			DisallowVideo: &tFalse,
		}); err != nil {
			t.Fatalf("mid-call UpdatePeerMedia(HasVideo=true, DisallowVideo=false): %v", err)
		}

		// Phase 3: Pump VP8 on the EXACT SAME TrackLocal/SSRC -> live VP8 MUST resume immediately!
		resumeDeadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(resumeDeadline) && subVidGot.Load() < 5 {
			pumpPair(5, false)
		}
		rs2, _ := eng.GetRoom(roomID)
		var ps2 ParticipantState
		for _, ps := range rs2.Participants {
			if ps.PeerID == "pub-1" {
				ps2 = ps
			}
		}
		if subVidGot.Load() < 5 || ps2.VideoPackets < 5 || !ps2.HasVideo || rs2.VideoCount != 1 {
			t.Fatalf("BUG-I4-2 DEFECT: mid-call enable failed to resume live VP8 on same SSRC! subVidGot=%d VideoPackets=%d HasVideo=%v VideoCount=%d",
				subVidGot.Load(), ps2.VideoPackets, ps2.HasVideo, rs2.VideoCount)
		}

		// Phase 4: Mid-call re-disable via DisallowVideo=true (HasVideo: nil) -> halts RTP & frees quota immediately!
		if _, err := eng.UpdatePeerMedia(roomID, UpdatePeerMediaRequest{
			PeerID:        "pub-1",
			DisallowVideo: &tTrue,
		}); err != nil {
			t.Fatalf("mid-call UpdatePeerMedia(DisallowVideo=true): %v", err)
		}
		time.Sleep(80 * time.Millisecond)
		frozenSubVid := subVidGot.Load()
		rs3, _ := eng.GetRoom(roomID)
		var ps3 ParticipantState
		for _, ps := range rs3.Participants {
			if ps.PeerID == "pub-1" {
				ps3 = ps
			}
		}
		if rs3.VideoCount != 0 || ps3.HasVideo || len(ps3.VideoSSRCs) != 0 {
			t.Fatalf("BUG-I4-3 DEFECT: DisallowVideo=true did not clear quota/SSRCs: VideoCount=%d ps=%+v", rs3.VideoCount, ps3)
		}
		frozenSFUVid := ps3.VideoPackets
		pumpPair(25, false)
		time.Sleep(100 * time.Millisecond)
		rs4, _ := eng.GetRoom(roomID)
		var ps4 ParticipantState
		for _, ps := range rs4.Participants {
			if ps.PeerID == "pub-1" {
				ps4 = ps
			}
		}
		if subVidGot.Load() != frozenSubVid || ps4.VideoPackets != frozenSFUVid || rs4.VideoCount != 0 {
			t.Fatalf("mid-call DisallowVideo=true did not halt live VP8: subVid %d->%d sfuVid %d->%d VideoCount=%d",
				frozenSubVid, subVidGot.Load(), frozenSFUVid, ps4.VideoPackets, rs4.VideoCount)
		}

		// Phase 5: Second mid-call re-enable -> SAME SSRC resumes live VP8 cleanly again!
		if _, err := eng.UpdatePeerMedia(roomID, UpdatePeerMediaRequest{
			PeerID:        "pub-1",
			HasVideo:      &tTrue,
			DisallowVideo: &tFalse,
		}); err != nil {
			t.Fatalf("second mid-call enable: %v", err)
		}
		resume2Deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(resume2Deadline) && subVidGot.Load() < frozenSubVid+5 {
			pumpPair(5, false)
		}
		if subVidGot.Load() < frozenSubVid+5 {
			t.Fatalf("second mid-call re-enable failed to resume live VP8: frozen=%d now=%d", frozenSubVid, subVidGot.Load())
		}

		// Phase 6: Put peer back into disallow drain and verify LeavePeer/Engine.Close exits cleanly with zero goroutine hang!
		if _, err := eng.UpdatePeerMedia(roomID, UpdatePeerMediaRequest{
			PeerID:        "pub-1",
			DisallowVideo: &tTrue,
		}); err != nil {
			t.Fatalf("third DisallowVideo=true: %v", err)
		}
		pumpPair(5, false)
		if _, err := eng.LeavePeer(roomID, "pub-1"); err != nil {
			t.Fatalf("LeavePeer pub-1: %v", err)
		}
	})

	t.Run("BUG_I4_3_UpdatePeerMedia_and_RenegotiateSDPPeer_Disallow_frees_quota_and_closes_presPC", func(t *testing.T) {
		eng := newTestEngine(t, nil)
		const roomID = "r27-i5-bug-i4-3"
		if _, err := eng.CreateRoom(CreateRoomRequest{RoomID: roomID}); err != nil {
			t.Fatalf("CreateRoom: %v", err)
		}

		// Part A: 9 active camera peers (9/9 quota) + 10th voice-only peer.
		for i := 1; i <= 9; i++ {
			pid := fmt.Sprintf("cam-%d", i)
			if _, err := eng.JoinTelegramPeer(context.Background(), roomID, JoinTelegramPeerRequest{
				PeerID:            pid,
				UserID:            pid,
				HasVideo:          true,
				OfferIncludeVideo: true,
				Payload:           sampleTGPayload(fmt.Sprintf("i5c%d", i), "iter5_quota_password_24ch", uint32(980000+i*100), true),
			}); err != nil {
				t.Fatalf("join %s: %v", pid, err)
			}
		}
		if _, err := eng.JoinTelegramPeer(context.Background(), roomID, JoinTelegramPeerRequest{
			PeerID:            "scr-10",
			UserID:            "scr-10",
			HasVideo:          false,
			OfferIncludeVideo: true,
			Payload:           sampleTGPayload("i5s10", "iter5_quota_password_24ch", 981000, false),
		}); err != nil {
			t.Fatalf("join scr-10: %v", err)
		}
		rsFull, _ := eng.GetRoom(roomID)
		if rsFull.VideoCount != 9 {
			t.Fatalf("expected VideoCount=9, got %d", rsFull.VideoCount)
		}

		// Latch DisallowVideo=true (HasVideo: nil) on all 9 camera peers -> VideoCount MUST drop to 0!
		tTrue := true
		for i := 1; i <= 9; i++ {
			pid := fmt.Sprintf("cam-%d", i)
			resp, err := eng.UpdatePeerMedia(roomID, UpdatePeerMediaRequest{
				PeerID:        pid,
				DisallowVideo: &tTrue,
			})
			if err != nil {
				t.Fatalf("UpdatePeerMedia(DisallowVideo=true) %s: %v", pid, err)
			}
			if resp.HasVideo || resp.Participant.HasVideo || len(resp.Participant.VideoSSRCs) != 0 {
				t.Fatalf("expected HasVideo=false & empty VideoSSRCs for %s, got %+v", pid, resp.Participant)
			}
		}
		rsZero, _ := eng.GetRoom(roomID)
		if rsZero.VideoCount != 0 {
			t.Fatalf("BUG-I4-3 QUOTA STARVATION: expected VideoCount=0 after 9 DisallowVideo=true, got %d", rsZero.VideoCount)
		}

		// Allowed screen-share JoinPresentation for scr-10 MUST now succeed!
		presPayload := sampleTGPayload("i5p10", "iter5_quota_password_24ch", 981500, true)
		if _, err := eng.JoinPresentation(context.Background(), roomID, JoinPresentationRequest{
			PeerID:  "scr-10",
			Mode:    PeerModeTelegram,
			Payload: &presPayload,
		}); err != nil {
			t.Fatalf("BUG-I4-3: allowed JoinPresentation failed after 9 camera peers disallowed: %v", err)
		}

		// Part B: Latch DisallowPresentation=true on scr-10 via UpdatePeerMedia -> clears HasPresentation, closes presPC, frees quota!
		r, _ := eng.lookupRoom(roomID)
		r.mu.RLock()
		p10 := r.peers["scr-10"]
		r.mu.RUnlock()
		p10.mu.Lock()
		oldPresPC := p10.presentationPC
		p10.mu.Unlock()
		if oldPresPC == nil {
			t.Fatalf("expected non-nil presentationPC on scr-10 before DisallowPresentation=true")
		}

		updPres, err := eng.UpdatePeerMedia(roomID, UpdatePeerMediaRequest{
			PeerID:               "scr-10",
			DisallowPresentation: &tTrue,
		})
		if err != nil {
			t.Fatalf("UpdatePeerMedia(DisallowPresentation=true): %v", err)
		}
		if updPres.Participant.HasPresentation || len(updPres.Participant.PresentationSSRCs) != 0 {
			t.Fatalf("expected HasPresentation=false & empty PresentationSSRCs, got %+v", updPres.Participant)
		}
		p10.mu.Lock()
		curPresPC := p10.presentationPC
		p10.mu.Unlock()
		if curPresPC != nil {
			t.Fatalf("expected p10.presentationPC == nil after DisallowPresentation=true")
		}
		if oldPresPC.ConnectionState() != webrtc.PeerConnectionStateClosed {
			t.Fatalf("expected oldPresPC closed outside locks, got state=%s", oldPresPC.ConnectionState())
		}
		rsAfterPres, _ := eng.GetRoom(roomID)
		if rsAfterPres.VideoCount != 0 {
			t.Fatalf("expected VideoCount=0 after DisallowPresentation=true, got %d", rsAfterPres.VideoCount)
		}
		// Subsequent direct JoinPresentation without DisallowPresentation=false MUST be rejected!
		if _, err := eng.JoinPresentation(context.Background(), roomID, JoinPresentationRequest{
			PeerID:  "scr-10",
			Mode:    PeerModeTelegram,
			Payload: &presPayload,
		}); !errors.Is(err, ErrInvalidPayload) {
			t.Fatalf("expected ErrInvalidPayload on JoinPresentation after DisallowPresentation=true latch, got %v", err)
		}

		// Part C: RenegotiateSDPPeer with DisallowVideo=&true / DisallowPresentation=&true (with HasVideo==nil / HasPresentation==nil)
		// immediately frees camera + presentation quota & SSRCs!
		const roomID2 = "r27-i5-bug-i4-3-reneg"
		if _, err := eng.CreateRoom(CreateRoomRequest{RoomID: roomID2}); err != nil {
			t.Fatalf("CreateRoom2: %v", err)
		}
		pcSDP := newTestClientPC(t)
		v1, _ := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, "cam-reneg", "cam-reneg")
		v2, _ := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, "screen-reneg", "screen-reneg")
		_, _ = pcSDP.AddTrack(v1)
		_, _ = pcSDP.AddTrack(v2)
		joinSDP, err := eng.JoinSDPPeer(context.Background(), roomID2, JoinSDPPeerRequest{
			PeerID:          "sdp-1",
			UserID:          "sdp-1",
			HasVideo:        true,
			HasPresentation: true,
			SDP:             makeClientOfferSDP(t, pcSDP),
		})
		if err != nil {
			t.Fatalf("JoinSDPPeer sdp-1: %v", err)
		}
		if err := pcSDP.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: joinSDP.SDP}); err != nil {
			t.Fatalf("pcSDP SetRemoteDescription: %v", err)
		}
		rsPre, _ := eng.GetRoom(roomID2)
		if rsPre.VideoCount != 2 {
			t.Fatalf("expected VideoCount=2 before RenegotiateSDPPeer disallow, got %d", rsPre.VideoCount)
		}
		reResp, err := eng.RenegotiateSDPPeer(context.Background(), roomID2, RenegotiateSDPPeerRequest{
			PeerID:               "sdp-1",
			Type:                 "request_offer",
			DisallowVideo:        &tTrue,
			DisallowPresentation: &tTrue,
		})
		if err != nil {
			t.Fatalf("RenegotiateSDPPeer(DisallowVideo=true, DisallowPresentation=true): %v", err)
		}
		if reResp.Participant.HasVideo || reResp.Participant.HasPresentation ||
			len(reResp.Participant.VideoSSRCs) != 0 || len(reResp.Participant.PresentationSSRCs) != 0 {
			t.Fatalf("expected camera+presentation cleared on RenegotiateSDPPeer disallow, got %+v", reResp.Participant)
		}
		rsPost, _ := eng.GetRoom(roomID2)
		if rsPost.VideoCount != 0 {
			t.Fatalf("expected VideoCount=0 after RenegotiateSDPPeer disallow, got %d", rsPost.VideoCount)
		}
	})
}

type syncLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// 13. Iter 6 Surgical Regressions:
//   - BUG-I5-A: Over-quota video/presentation tracks stay alive draining RTP (0 quota, 0 VideoPackets,
//     0 forwarding, deduplicated log) instead of killing Pion's single-shot OnTrack SSRC, and immediately
//     admit & resume live VP8 on the SAME SSRC once a video slot opens (9/9 -> 8/9).
//   - BUG-I5-B: Web A (PeerModeSDP) dual-track camera disallow followed by routine RenegotiateSDPPeer
//     (DisallowVideo=&false, HasVideo=nil) while live screen-share stays active resumes camera cleanly
//     without misclassifying it as a duplicate presentation track.
func TestRound27Iter6Regression_OverQuotaDrainAndDualTrackWakeup(t *testing.T) {
	findParticipant := func(rs *RoomState, peerID string) (ParticipantState, bool) {
		for _, ps := range rs.Participants {
			if ps.PeerID == peerID {
				return ps, true
			}
		}
		return ParticipantState{}, false
	}

	writeVP8 := func(tr *webrtc.TrackLocalStaticRTP, seq uint16, marker byte) {
		_ = tr.WriteRTP(&rtp.Packet{
			Header:  rtp.Header{Version: 2, Marker: true, PayloadType: 100, SequenceNumber: seq, Timestamp: uint32(seq) * 3000},
			Payload: []byte{0x10, 0x00, 0x9D, 0x01, 0x2A, marker, byte(seq)},
		})
	}

	t.Run("BUG_I5_A_Probe2A_DisallowFalseAt9_StaysDrained_LogsOnce_ThenSameSSRCResumesAt8", func(t *testing.T) {
		var logBuf syncLogBuffer
		eng := newTestEngine(t, func(cfg *EngineConfig) {
			cfg.Logger = log.New(&logBuf, "", 0)
		})
		const roomID = "r27-i6-probe2a"
		if _, err := eng.CreateRoom(CreateRoomRequest{RoomID: roomID}); err != nil {
			t.Fatalf("CreateRoom: %v", err)
		}

		// Receiver sub joins with recvonly video standby slot.
		pcSub := newTestClientPC(t)
		_, _ = pcSub.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly})
		var subVid atomic.Int64
		pcSub.OnTrack(func(remote *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
			for {
				if _, _, err := remote.ReadRTP(); err != nil {
					return
				}
				if remote.Kind() == webrtc.RTPCodecTypeVideo {
					subVid.Add(1)
				}
			}
		})
		subResp, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
			PeerID: "sub-2a",
			UserID: "sub-2a",
			SDP:    makeClientOfferSDP(t, pcSub),
		})
		if err != nil {
			t.Fatalf("JoinSDPPeer sub-2a: %v", err)
		}
		if err := pcSub.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: subResp.SDP}); err != nil {
			t.Fatalf("pcSub SetRemoteDescription: %v", err)
		}

		// Blocked publisher joins with DisallowVideo=true and VP8 track.
		pcPub := newTestClientPC(t)
		vidTr, _ := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, "p2a-cam", "p2a-cam")
		_, _ = pcPub.AddTrack(vidTr)
		pubResp, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
			PeerID:        "pub-blocked",
			UserID:        "pub-blocked",
			HasVideo:      false,
			DisallowVideo: true,
			SDP:           makeClientOfferSDP(t, pcPub),
		})
		if err != nil {
			t.Fatalf("JoinSDPPeer pub-blocked: %v", err)
		}
		if err := pcPub.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: pubResp.SDP}); err != nil {
			t.Fatalf("pcPub SetRemoteDescription: %v", err)
		}

		waitForPeerConnected(t, pcSub, 8*time.Second)
		waitForPeerConnected(t, pcPub, 8*time.Second)

		var seq uint16 = 1
		pump := func(n int) {
			for i := 0; i < n; i++ {
				writeVP8(vidTr, seq, 0x2A)
				seq++
				time.Sleep(15 * time.Millisecond)
			}
		}

		// Phase 1: Drain blocked VP8 while DisallowVideo=true.
		pump(20)
		time.Sleep(80 * time.Millisecond)
		rs1, _ := eng.GetRoom(roomID)
		ps1, _ := findParticipant(rs1, "pub-blocked")
		if rs1.VideoCount != 0 || ps1.HasVideo || ps1.VideoPackets != 0 || subVid.Load() != 0 {
			t.Fatalf("Phase 1 drain leak: VideoCount=%d HasVideo=%v VideoPackets=%d subVid=%d",
				rs1.VideoCount, ps1.HasVideo, ps1.VideoPackets, subVid.Load())
		}

		// Phase 2: Fill room to 9/9 quota.
		for i := 1; i <= 9; i++ {
			pid := fmt.Sprintf("cam-%d", i)
			if _, err := eng.JoinTelegramPeer(context.Background(), roomID, JoinTelegramPeerRequest{
				PeerID:            pid,
				UserID:            pid,
				HasVideo:          true,
				OfferIncludeVideo: true,
				Payload:           sampleTGPayload(fmt.Sprintf("p2a%d", i), "iter6_probe2a_pwd_24ch!!", uint32(991000+i*100), true),
			}); err != nil {
				t.Fatalf("join %s: %v", pid, err)
			}
		}

		// Flip DisallowVideo=false at 9/9 -> MUST stay blocked/drained at 9/9 and log over-quota ONCE!
		tFalse := false
		if _, err := eng.UpdatePeerMedia(roomID, UpdatePeerMediaRequest{
			PeerID:        "pub-blocked",
			DisallowVideo: &tFalse,
		}); err != nil {
			t.Fatalf("UpdatePeerMedia(DisallowVideo=false): %v", err)
		}
		pump(35)
		time.Sleep(100 * time.Millisecond)

		rs2, _ := eng.GetRoom(roomID)
		ps2, _ := findParticipant(rs2, "pub-blocked")
		if rs2.VideoCount != 9 || ps2.HasVideo || ps2.VideoPackets != 0 || subVid.Load() != 0 {
			t.Fatalf("Phase 2 over-quota violation at 9/9: VideoCount=%d HasVideo=%v VideoPackets=%d subVid=%d",
				rs2.VideoCount, ps2.HasVideo, ps2.VideoPackets, subVid.Load())
		}
		oqLogs := strings.Count(logBuf.String(), "over-quota")
		if oqLogs != 1 {
			t.Fatalf("expected deduplicated over-quota log count == 1 after 35 frames at 9/9, got %d (logs:\n%s)", oqLogs, logBuf.String())
		}

		// Phase 3: Free 1 slot (9/9 -> 8/9) -> SAME SSRC MUST immediately admit & resume live VP8!
		if _, err := eng.LeavePeer(roomID, "cam-9"); err != nil {
			t.Fatalf("LeavePeer cam-9: %v", err)
		}
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) && subVid.Load() < 5 {
			pump(5)
		}
		rs3, _ := eng.GetRoom(roomID)
		ps3, _ := findParticipant(rs3, "pub-blocked")
		if subVid.Load() < 5 || ps3.VideoPackets < 5 || !ps3.HasVideo || rs3.VideoCount != 9 {
			t.Fatalf("BUG-I5-A Probe2A FAILED: same SSRC failed to resume after slot freed! subVid=%d VideoPackets=%d HasVideo=%v VideoCount=%d",
				subVid.Load(), ps3.VideoPackets, ps3.HasVideo, rs3.VideoCount)
		}
	})

	t.Run("BUG_I5_A_Probe2B_HasVideoTrueRejectedAt9_ThenRetryAt8_ResumesSameSSRC_ZeroZombieQuota", func(t *testing.T) {
		eng := newTestEngine(t, nil)
		const roomID = "r27-i6-probe2b"
		if _, err := eng.CreateRoom(CreateRoomRequest{RoomID: roomID}); err != nil {
			t.Fatalf("CreateRoom: %v", err)
		}

		pcSub := newTestClientPC(t)
		_, _ = pcSub.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly})
		var subVid atomic.Int64
		pcSub.OnTrack(func(remote *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
			for {
				if _, _, err := remote.ReadRTP(); err != nil {
					return
				}
				if remote.Kind() == webrtc.RTPCodecTypeVideo {
					subVid.Add(1)
				}
			}
		})
		subResp, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
			PeerID: "sub-2b",
			UserID: "sub-2b",
			SDP:    makeClientOfferSDP(t, pcSub),
		})
		if err != nil {
			t.Fatalf("JoinSDPPeer sub-2b: %v", err)
		}
		if err := pcSub.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: subResp.SDP}); err != nil {
			t.Fatalf("pcSub SetRemoteDescription: %v", err)
		}

		pcPub := newTestClientPC(t)
		vidTr, _ := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, "p2b-cam", "p2b-cam")
		_, _ = pcPub.AddTrack(vidTr)
		pubResp, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
			PeerID:        "pub-2b",
			UserID:        "pub-2b",
			HasVideo:      false,
			DisallowVideo: true,
			SDP:           makeClientOfferSDP(t, pcPub),
		})
		if err != nil {
			t.Fatalf("JoinSDPPeer pub-2b: %v", err)
		}
		if err := pcPub.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: pubResp.SDP}); err != nil {
			t.Fatalf("pcPub SetRemoteDescription: %v", err)
		}

		waitForPeerConnected(t, pcSub, 8*time.Second)
		waitForPeerConnected(t, pcPub, 8*time.Second)

		var seq uint16 = 1
		pump := func(n int) {
			for i := 0; i < n; i++ {
				writeVP8(vidTr, seq, 0x2B)
				seq++
				time.Sleep(15 * time.Millisecond)
			}
		}

		pump(15)
		for i := 1; i <= 9; i++ {
			pid := fmt.Sprintf("cam2b-%d", i)
			if _, err := eng.JoinTelegramPeer(context.Background(), roomID, JoinTelegramPeerRequest{
				PeerID:            pid,
				UserID:            pid,
				HasVideo:          true,
				OfferIncludeVideo: true,
				Payload:           sampleTGPayload(fmt.Sprintf("p2b%d", i), "iter6_probe2b_pwd_24ch!!", uint32(992000+i*100), true),
			}); err != nil {
				t.Fatalf("join %s: %v", pid, err)
			}
		}

		// Attempt UpdatePeerMedia(HasVideo=true, DisallowVideo=false) at 9/9 -> MUST fail with ErrVideoLimitExceeded!
		tTrue := true
		tFalse := false
		if _, err := eng.UpdatePeerMedia(roomID, UpdatePeerMediaRequest{
			PeerID:        "pub-2b",
			HasVideo:      &tTrue,
			DisallowVideo: &tFalse,
		}); !errors.Is(err, ErrVideoLimitExceeded) {
			t.Fatalf("expected ErrVideoLimitExceeded at 9/9, got %v", err)
		}

		// Pump at 9/9 -> stays drained without killing runVideoTrackLoop.
		pump(25)
		time.Sleep(80 * time.Millisecond)
		rsAt9, _ := eng.GetRoom(roomID)
		psAt9, _ := findParticipant(rsAt9, "pub-2b")
		if rsAt9.VideoCount != 9 || psAt9.HasVideo || psAt9.VideoPackets != 0 || subVid.Load() != 0 {
			t.Fatalf("expected drained state at 9/9: VideoCount=%d HasVideo=%v VideoPackets=%d subVid=%d",
				rsAt9.VideoCount, psAt9.HasVideo, psAt9.VideoPackets, subVid.Load())
		}

		// Free 1 slot (9/9 -> 8/9) and retry UpdatePeerMedia(HasVideo=true, DisallowVideo=false) -> live VP8 resumes!
		if _, err := eng.LeavePeer(roomID, "cam2b-9"); err != nil {
			t.Fatalf("LeavePeer cam2b-9: %v", err)
		}
		if _, err := eng.UpdatePeerMedia(roomID, UpdatePeerMediaRequest{
			PeerID:        "pub-2b",
			HasVideo:      &tTrue,
			DisallowVideo: &tFalse,
		}); err != nil {
			t.Fatalf("retry UpdatePeerMedia at 8/9 failed: %v", err)
		}
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) && subVid.Load() < 5 {
			pump(5)
		}
		rsAfter, _ := eng.GetRoom(roomID)
		psAfter, _ := findParticipant(rsAfter, "pub-2b")
		if subVid.Load() < 5 || psAfter.VideoPackets < 5 || !psAfter.HasVideo || rsAfter.VideoCount != 9 {
			t.Fatalf("BUG-I5-A Probe2B ZOMBIE QUOTA: UpdatePeerMedia succeeded yet same SSRC dead! subVid=%d VideoPackets=%d HasVideo=%v VideoCount=%d",
				subVid.Load(), psAfter.VideoPackets, psAfter.HasVideo, rsAfter.VideoCount)
		}
	})

	t.Run("BUG_I5_A_Edge2_InitialOnTrackAt9of9_DrainsOnce_ThenRecoversAt8", func(t *testing.T) {
		var logBuf syncLogBuffer
		eng := newTestEngine(t, func(cfg *EngineConfig) {
			cfg.Logger = log.New(&logBuf, "", 0)
		})
		const roomID = "r27-i6-edge2"
		if _, err := eng.CreateRoom(CreateRoomRequest{RoomID: roomID}); err != nil {
			t.Fatalf("CreateRoom: %v", err)
		}

		pcSub := newTestClientPC(t)
		_, _ = pcSub.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly})
		var subVid atomic.Int64
		pcSub.OnTrack(func(remote *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
			for {
				if _, _, err := remote.ReadRTP(); err != nil {
					return
				}
				if remote.Kind() == webrtc.RTPCodecTypeVideo {
					subVid.Add(1)
				}
			}
		})
		subResp, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
			PeerID: "sub-e2",
			UserID: "sub-e2",
			SDP:    makeClientOfferSDP(t, pcSub),
		})
		if err != nil {
			t.Fatalf("JoinSDPPeer sub-e2: %v", err)
		}
		if err := pcSub.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: subResp.SDP}); err != nil {
			t.Fatalf("pcSub SetRemoteDescription: %v", err)
		}

		// Fill room to 9/9 BEFORE late-pub joins and fires initial OnTrack!
		for i := 1; i <= 9; i++ {
			pid := fmt.Sprintf("e2-cam-%d", i)
			if _, err := eng.JoinTelegramPeer(context.Background(), roomID, JoinTelegramPeerRequest{
				PeerID:            pid,
				UserID:            pid,
				HasVideo:          true,
				OfferIncludeVideo: true,
				Payload:           sampleTGPayload(fmt.Sprintf("e2c%d", i), "iter6_edge2_pwd_24ch!!!!", uint32(993000+i*100), true),
			}); err != nil {
				t.Fatalf("join %s: %v", pid, err)
			}
		}

		pcLate := newTestClientPC(t)
		vidTr, _ := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, "late-cam", "late-cam")
		_, _ = pcLate.AddTrack(vidTr)
		lateResp, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
			PeerID:        "late-pub",
			UserID:        "late-pub",
			HasVideo:      false,
			DisallowVideo: false,
			SDP:           makeClientOfferSDP(t, pcLate),
		})
		if err != nil {
			t.Fatalf("JoinSDPPeer late-pub: %v", err)
		}
		if err := pcLate.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: lateResp.SDP}); err != nil {
			t.Fatalf("pcLate SetRemoteDescription: %v", err)
		}

		waitForPeerConnected(t, pcSub, 8*time.Second)
		waitForPeerConnected(t, pcLate, 8*time.Second)

		var seq uint16 = 1
		pump := func(n int) {
			for i := 0; i < n; i++ {
				writeVP8(vidTr, seq, 0xE2)
				seq++
				time.Sleep(15 * time.Millisecond)
			}
		}

		// Initial OnTrack fires at 9/9 -> MUST spawn drain loop, stay at 0 packets, and log over-quota ONCE!
		pump(30)
		time.Sleep(100 * time.Millisecond)
		rsAt9, _ := eng.GetRoom(roomID)
		psAt9, _ := findParticipant(rsAt9, "late-pub")
		if rsAt9.VideoCount != 9 || psAt9.HasVideo || psAt9.VideoPackets != 0 || subVid.Load() != 0 {
			t.Fatalf("Edge2 initial OnTrack leaked at 9/9: VideoCount=%d HasVideo=%v VideoPackets=%d subVid=%d",
				rsAt9.VideoCount, psAt9.HasVideo, psAt9.VideoPackets, subVid.Load())
		}
		oqLogs := strings.Count(logBuf.String(), "over-quota")
		if oqLogs != 1 {
			t.Fatalf("Edge2 expected deduplicated over-quota log count == 1, got %d (logs:\n%s)", oqLogs, logBuf.String())
		}

		// Free 1 slot and enable late-pub -> SAME SSRC MUST recover cleanly!
		if _, err := eng.LeavePeer(roomID, "e2-cam-9"); err != nil {
			t.Fatalf("LeavePeer e2-cam-9: %v", err)
		}
		tTrue := true
		if _, err := eng.UpdatePeerMedia(roomID, UpdatePeerMediaRequest{
			PeerID:   "late-pub",
			HasVideo: &tTrue,
		}); err != nil {
			t.Fatalf("UpdatePeerMedia late-pub at 8/9: %v", err)
		}
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) && subVid.Load() < 5 {
			pump(5)
		}
		rsAfter, _ := eng.GetRoom(roomID)
		psAfter, _ := findParticipant(rsAfter, "late-pub")
		if subVid.Load() < 5 || psAfter.VideoPackets < 5 || !psAfter.HasVideo || rsAfter.VideoCount != 9 {
			t.Fatalf("BUG-I5-A Edge2 FAILED: initial over-quota OnTrack failed to recover! subVid=%d VideoPackets=%d HasVideo=%v VideoCount=%d",
				subVid.Load(), psAfter.VideoPackets, psAfter.HasVideo, rsAfter.VideoCount)
		}
	})

	t.Run("BUG_I5_A_Probe2C_ConcurrentTwoDrainedPeersRaceAt8of9_NeverExceeds9_LoserRecovers", func(t *testing.T) {
		eng := newTestEngine(t, nil)
		const roomID = "r27-i6-probe2c"
		if _, err := eng.CreateRoom(CreateRoomRequest{RoomID: roomID}); err != nil {
			t.Fatalf("CreateRoom: %v", err)
		}

		for i := 1; i <= 8; i++ {
			pid := fmt.Sprintf("cam2c-%d", i)
			if _, err := eng.JoinTelegramPeer(context.Background(), roomID, JoinTelegramPeerRequest{
				PeerID:            pid,
				UserID:            pid,
				HasVideo:          true,
				OfferIncludeVideo: true,
				Payload:           sampleTGPayload(fmt.Sprintf("p2c%d", i), "iter6_probe2c_pwd_24ch!!", uint32(994000+i*100), true),
			}); err != nil {
				t.Fatalf("join %s: %v", pid, err)
			}
		}

		joinDrainedRacer := func(peerID string) (*webrtc.PeerConnection, *webrtc.TrackLocalStaticRTP) {
			pc := newTestClientPC(t)
			tr, _ := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, peerID+"-cam", peerID+"-cam")
			_, _ = pc.AddTrack(tr)
			resp, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
				PeerID:        peerID,
				UserID:        peerID,
				HasVideo:      false,
				DisallowVideo: true,
				SDP:           makeClientOfferSDP(t, pc),
			})
			if err != nil {
				t.Fatalf("JoinSDPPeer %s: %v", peerID, err)
			}
			if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: resp.SDP}); err != nil {
				t.Fatalf("%s SetRemoteDescription: %v", peerID, err)
			}
			waitForPeerConnected(t, pc, 8*time.Second)
			return pc, tr
		}

		_, trA := joinDrainedRacer("racer-A")
		_, trB := joinDrainedRacer("racer-B")

		stopPump := make(chan struct{})
		var pumpWG sync.WaitGroup
		startPump := func(tr *webrtc.TrackLocalStaticRTP, marker byte) {
			pumpWG.Add(1)
			go func() {
				defer pumpWG.Done()
				var seq uint16 = 1
				ticker := time.NewTicker(15 * time.Millisecond)
				defer ticker.Stop()
				for {
					select {
					case <-stopPump:
						return
					case <-ticker.C:
						writeVP8(tr, seq, marker)
						seq++
					}
				}
			}()
		}
		startPump(trA, 0xA1)
		startPump(trB, 0xB2)
		defer func() {
			close(stopPump)
			pumpWG.Wait()
		}()

		time.Sleep(200 * time.Millisecond)
		tFalse := false
		var raceWG sync.WaitGroup
		raceWG.Add(2)
		go func() {
			defer raceWG.Done()
			_, _ = eng.UpdatePeerMedia(roomID, UpdatePeerMediaRequest{PeerID: "racer-A", DisallowVideo: &tFalse})
		}()
		go func() {
			defer raceWG.Done()
			_, _ = eng.UpdatePeerMedia(roomID, UpdatePeerMediaRequest{PeerID: "racer-B", DisallowVideo: &tFalse})
		}()
		raceWG.Wait()

		// Wait for exactly 1 winner to claim slot 9 while never exceeding maxVideo=9!
		var winnerID, loserID string
		deadline := time.Now().Add(4 * time.Second)
		for time.Now().Before(deadline) {
			rs, _ := eng.GetRoom(roomID)
			if rs.VideoCount > 9 {
				t.Fatalf("QUOTA OVERFLOW in Probe2C: VideoCount=%d > 9", rs.VideoCount)
			}
			psA, _ := findParticipant(rs, "racer-A")
			psB, _ := findParticipant(rs, "racer-B")
			if psA.HasVideo && psB.HasVideo {
				t.Fatalf("QUOTA OVERFLOW: both racers admitted at 8/9!")
			}
			if psA.HasVideo && psA.VideoPackets >= 5 {
				winnerID, loserID = "racer-A", "racer-B"
				break
			}
			if psB.HasVideo && psB.VideoPackets >= 5 {
				winnerID, loserID = "racer-B", "racer-A"
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
		if winnerID == "" {
			t.Fatalf("timed out waiting for a winner among racer-A/racer-B at 8/9")
		}
		// Keep loser draining over-quota for a short interval to confirm it stays alive & blocked.
		time.Sleep(150 * time.Millisecond)
		rsMid, _ := eng.GetRoom(roomID)
		psLoserMid, _ := findParticipant(rsMid, loserID)
		if rsMid.VideoCount != 9 || psLoserMid.HasVideo || psLoserMid.VideoPackets != 0 {
			t.Fatalf("loser %s violated quota while room at 9/9: VideoCount=%d HasVideo=%v VideoPackets=%d",
				loserID, rsMid.VideoCount, psLoserMid.HasVideo, psLoserMid.VideoPackets)
		}

		// Free cam2c-8 -> loser MUST recover immediately on its SAME SSRC!
		if _, err := eng.LeavePeer(roomID, "cam2c-8"); err != nil {
			t.Fatalf("LeavePeer cam2c-8: %v", err)
		}
		recoverDeadline := time.Now().Add(4 * time.Second)
		for time.Now().Before(recoverDeadline) {
			rs, _ := eng.GetRoom(roomID)
			psLoser, _ := findParticipant(rs, loserID)
			if psLoser.HasVideo && psLoser.VideoPackets >= 5 && rs.VideoCount == 9 {
				return
			}
			time.Sleep(25 * time.Millisecond)
		}
		rsEnd, _ := eng.GetRoom(roomID)
		psLoserEnd, _ := findParticipant(rsEnd, loserID)
		t.Fatalf("BUG-I5-A Probe2C FAILED: loser %s failed to recover after slot freed! VideoCount=%d HasVideo=%v VideoPackets=%d",
			loserID, rsEnd.VideoCount, psLoserEnd.HasVideo, psLoserEnd.VideoPackets)
	})

	t.Run("BUG_I5_B_WebADualTrack_CameraDisallowThenRenegNilHasVideo_WhileScreenShareActive", func(t *testing.T) {
		eng := newTestEngine(t, nil)
		const roomID = "r27-i6-bug-i5-b"
		if _, err := eng.CreateRoom(CreateRoomRequest{RoomID: roomID}); err != nil {
			t.Fatalf("CreateRoom: %v", err)
		}

		// Receiver sub joins with 2 pre-negotiated recvonly video standby slots (camera + screen-share).
		pcSub := newTestClientPC(t)
		_, _ = pcSub.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly})
		_, _ = pcSub.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly})
		var camGot, scrGot atomic.Int64
		pcSub.OnTrack(func(remote *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
			for {
				pkt, _, err := remote.ReadRTP()
				if err != nil {
					return
				}
				if len(pkt.Payload) >= 6 {
					switch pkt.Payload[5] {
					case 0xCA:
						camGot.Add(1)
					case 0x5C:
						scrGot.Add(1)
					}
				}
			}
		})
		subResp, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
			PeerID: "sub-dual",
			UserID: "sub-dual",
			SDP:    makeClientOfferSDP(t, pcSub),
		})
		if err != nil {
			t.Fatalf("JoinSDPPeer sub-dual: %v", err)
		}
		if err := pcSub.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: subResp.SDP}); err != nil {
			t.Fatalf("pcSub SetRemoteDescription: %v", err)
		}

		// Web A (PeerModeSDP) publisher joins with camera ("cam-1") + screen-share ("screen-1") on one PC.
		pcPub := newTestClientPC(t)
		camTr, _ := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, "cam-1", "cam-1")
		scrTr, _ := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, "screen-1", "screen-1")
		_, _ = pcPub.AddTrack(camTr)
		_, _ = pcPub.AddTrack(scrTr)
		pubResp, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
			PeerID:          "pub-dual",
			UserID:          "pub-dual",
			HasVideo:        true,
			HasPresentation: true,
			SDP:             makeClientOfferSDP(t, pcPub),
		})
		if err != nil {
			t.Fatalf("JoinSDPPeer pub-dual: %v", err)
		}
		if err := pcPub.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: pubResp.SDP}); err != nil {
			t.Fatalf("pcPub SetRemoteDescription: %v", err)
		}

		waitForPeerConnected(t, pcSub, 8*time.Second)
		waitForPeerConnected(t, pcPub, 8*time.Second)

		var seq uint16 = 1
		pumpBoth := func(n int) {
			for i := 0; i < n; i++ {
				writeVP8(camTr, seq, 0xCA)
				writeVP8(scrTr, seq, 0x5C)
				seq++
				time.Sleep(15 * time.Millisecond)
			}
		}

		// Phase 1: Both camera and screen-share flow live (VideoCount=2).
		d1 := time.Now().Add(5 * time.Second)
		for time.Now().Before(d1) && (camGot.Load() < 5 || scrGot.Load() < 5) {
			pumpBoth(5)
		}
		if camGot.Load() < 5 || scrGot.Load() < 5 {
			t.Fatalf("Phase 1 dual-track live failed: camGot=%d scrGot=%d", camGot.Load(), scrGot.Load())
		}

		// Phase 2: Admin disables camera only (DisallowVideo=true) while screen-share stays active!
		tTrue := true
		if _, err := eng.UpdatePeerMedia(roomID, UpdatePeerMediaRequest{
			PeerID:        "pub-dual",
			DisallowVideo: &tTrue,
		}); err != nil {
			t.Fatalf("UpdatePeerMedia(DisallowVideo=true): %v", err)
		}
		time.Sleep(80 * time.Millisecond)
		frozenCam := camGot.Load()
		preScr := scrGot.Load()

		rs2, _ := eng.GetRoom(roomID)
		ps2, _ := findParticipant(rs2, "pub-dual")
		if rs2.VideoCount != 1 || ps2.HasVideo || !ps2.HasPresentation {
			t.Fatalf("Phase 2 expected camera cleared & presentation kept: VideoCount=%d HasVideo=%v HasPresentation=%v",
				rs2.VideoCount, ps2.HasVideo, ps2.HasPresentation)
		}

		// Pump both: camera MUST stay frozen while screen-share continues streaming uninterrupted!
		d2 := time.Now().Add(3 * time.Second)
		for time.Now().Before(d2) && scrGot.Load() < preScr+5 {
			pumpBoth(5)
		}
		if camGot.Load() != frozenCam || scrGot.Load() < preScr+5 {
			t.Fatalf("Phase 2 isolation failed: cam %d->%d (want frozen), scr %d->%d (want >=+5)",
				frozenCam, camGot.Load(), preScr, scrGot.Load())
		}

		// Phase 3: Routine RenegotiateSDPPeer(request_offer, DisallowVideo=&false, HasVideo=nil)
		// (matching api/sfu_bridge.go) while screen-share is STILL active!
		// Camera MUST wake cleanly as camera (NOT be misclassified & killed as duplicate presentation).
		tFalse := false
		reResp, err := eng.RenegotiateSDPPeer(context.Background(), roomID, RenegotiateSDPPeerRequest{
			PeerID:        "pub-dual",
			Type:          "request_offer",
			DisallowVideo: &tFalse,
		})
		if err != nil {
			t.Fatalf("RenegotiateSDPPeer(request_offer, DisallowVideo=false, HasVideo=nil): %v", err)
		}
		if reResp.SDP == "" {
			t.Fatalf("expected non-empty server offer SDP on request_offer")
		}
		// Complete SDP handshake cleanly (and verify camera wakes cleanly on next RTP packets).
		if err := pcPub.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: reResp.SDP}); err != nil {
			t.Fatalf("pcPub SetRemoteDescription(reResp offer): %v", err)
		}
		ans, err := pcPub.CreateAnswer(nil)
		if err != nil {
			t.Fatalf("pcPub CreateAnswer: %v", err)
		}
		if err := pcPub.SetLocalDescription(ans); err != nil {
			t.Fatalf("pcPub SetLocalDescription(ans): %v", err)
		}
		if _, err := eng.RenegotiateSDPPeer(context.Background(), roomID, RenegotiateSDPPeerRequest{
			PeerID:        "pub-dual",
			Type:          "answer",
			SDP:           ans.SDP,
			DisallowVideo: &tFalse,
		}); err != nil {
			t.Fatalf("RenegotiateSDPPeer(answer): %v", err)
		}

		preScr3 := scrGot.Load()
		d3 := time.Now().Add(5 * time.Second)
		for time.Now().Before(d3) && (camGot.Load() < frozenCam+5 || scrGot.Load() < preScr3+5) {
			pumpBoth(5)
		}
		rs3, _ := eng.GetRoom(roomID)
		ps3, _ := findParticipant(rs3, "pub-dual")
		if camGot.Load() < frozenCam+5 || scrGot.Load() < preScr3+5 || !ps3.HasVideo || !ps3.HasPresentation || rs3.VideoCount != 2 {
			t.Fatalf("BUG-I5-B FAILED: dual-track camera killed or failed to resume while screen-share active! cam %d->%d scr %d->%d HasVideo=%v HasPresentation=%v VideoCount=%d",
				frozenCam, camGot.Load(), preScr3, scrGot.Load(), ps3.HasVideo, ps3.HasPresentation, rs3.VideoCount)
		}
	})
}
