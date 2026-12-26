package sfu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
)

func TestRound28_SFUVersion4619(t *testing.T) {
	if Version != "4.6.19" {
		t.Fatalf("expected sfu.Version=4.6.19, got %q", Version)
	}
	eng := newTestEngine(t, nil)
	if h := eng.Health(); h.Version != "4.6.19" {
		t.Fatalf("expected Health().Version=4.6.19, got %q", h.Version)
	}
}

func TestRound28_SRV04_ConcurrentSamePeerJoinAndStaleRollback(t *testing.T) {
	t.Run("concurrent_same_peer_joins_converge_without_leaking_or_killing_replacement", func(t *testing.T) {
		eng := newTestEngine(t, nil)
		const roomID = "r28-srv04-concurrent"
		if _, err := eng.CreateRoom(CreateRoomRequest{RoomID: roomID}); err != nil {
			t.Fatalf("CreateRoom: %v", err)
		}

		// Pre-create an active publisher so existingPubs attachment loop runs during concurrent joins.
		pubOffer := makeMinimalAudioOfferSDP(t, true)
		if _, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
			PeerID:   "steady-pub",
			UserID:   "steady-pub",
			HasVideo: true,
			SDP:      pubOffer,
		}); err != nil {
			t.Fatalf("JoinSDPPeer steady-pub: %v", err)
		}

		const workers = 10
		validOffers := make([]string, workers)
		for i := 0; i < workers; i++ {
			validOffers[i] = makeMinimalAudioOfferSDP(t, false)
		}

		var wg sync.WaitGroup
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				switch idx % 3 {
				case 0:
					_, _ = eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
						PeerID: "flapping-peer",
						UserID: "flapping-peer",
						SDP:    validOffers[idx],
					})
				case 1:
					// Cancelled context triggers rollback defer racing with replacement peers.
					cctx, cancel := context.WithCancel(context.Background())
					cancel()
					_, _ = eng.JoinSDPPeer(cctx, roomID, JoinSDPPeerRequest{
						PeerID: "flapping-peer",
						UserID: "flapping-peer",
						SDP:    validOffers[idx],
					})
				default:
					_, _ = eng.JoinTelegramPeer(context.Background(), roomID, JoinTelegramPeerRequest{
						PeerID:  "flapping-peer",
						UserID:  "flapping-peer",
						Payload: sampleTGPayload(fmt.Sprintf("r28u%d", idx), "round28_srv04_pwd_24char!", uint32(710000+idx*10), false),
					})
				}
			}(i)
		}
		wg.Wait()

		// Final healthy join must succeed and leave exactly 2 peers in room (steady-pub + flapping-peer).
		finalOffer := makeMinimalAudioOfferSDP(t, false)
		finalResp, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
			PeerID: "flapping-peer",
			UserID: "flapping-peer",
			SDP:    finalOffer,
		})
		if err != nil {
			t.Fatalf("final JoinSDPPeer failed: %v", err)
		}
		if finalResp.SDP == "" {
			t.Fatalf("expected non-empty SDP answer on final join")
		}
		rs, err := eng.GetRoom(roomID)
		if err != nil {
			t.Fatalf("GetRoom: %v", err)
		}
		if rs.ParticipantCount != 2 {
			t.Fatalf("expected 2 participants (steady-pub + flapping-peer), got %d", rs.ParticipantCount)
		}
	})

	t.Run("removePeerFromRoomIfSame_protects_replacement_on_join_failed_and_disconnect_timeout", func(t *testing.T) {
		eng := newTestEngine(t, func(cfg *EngineConfig) {
			cfg.DisconnectGrace = 50 * time.Millisecond
		})
		const roomID = "r28-srv04-ifsame"
		if _, err := eng.CreateRoom(CreateRoomRequest{RoomID: roomID}); err != nil {
			t.Fatalf("CreateRoom: %v", err)
		}

		offer1 := makeMinimalAudioOfferSDP(t, false)
		if _, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
			PeerID: "p1",
			UserID: "p1",
			SDP:    offer1,
		}); err != nil {
			t.Fatalf("join1: %v", err)
		}
		r, err := eng.lookupRoom(roomID)
		if err != nil {
			t.Fatalf("lookupRoom: %v", err)
		}
		r.mu.RLock()
		peer1 := r.peers["p1"]
		r.mu.RUnlock()
		if peer1 == nil {
			t.Fatalf("expected peer1 in room")
		}

		// Replace p1 with healthy peer2.
		offer2 := makeMinimalAudioOfferSDP(t, false)
		if _, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
			PeerID: "p1",
			UserID: "p1",
			SDP:    offer2,
		}); err != nil {
			t.Fatalf("join2: %v", err)
		}
		r.mu.RLock()
		peer2 := r.peers["p1"]
		r.mu.RUnlock()
		if peer2 == nil || peer2 == peer1 {
			t.Fatalf("expected distinct replacement peer2")
		}

		// Stale join_failed rollback with expected=peer1 MUST NOT remove peer2.
		if removed, remaining := eng.removePeerFromRoomIfSame(r, "p1", peer1, "join_failed"); removed || remaining != 1 {
			t.Fatalf("stale join_failed rollback unexpectedly mutated room: removed=%v remaining=%d", removed, remaining)
		}
		// Stale disconnect_timeout GC with expected=peer1 MUST NOT remove peer2.
		if removed, remaining := eng.removePeerFromRoomIfSame(r, "p1", peer1, "disconnect_timeout"); removed || remaining != 1 {
			t.Fatalf("stale disconnect_timeout unexpectedly evicted healthy peer2: removed=%v remaining=%d", removed, remaining)
		}

		// Verify peer2 is still healthy and open.
		r.mu.RLock()
		cur := r.peers["p1"]
		r.mu.RUnlock()
		if cur != peer2 {
			t.Fatalf("healthy replacement peer2 was displaced")
		}
		peer2.mu.Lock()
		p2Closed := peer2.closed
		p2PC := peer2.pc
		peer2.mu.Unlock()
		if p2Closed || p2PC == nil {
			t.Fatalf("expected healthy peer2 open with live PC, got closed=%v pcNil=%v", p2Closed, p2PC == nil)
		}

		// Explicit removePeerFromRoomIfSame with expected=peer2 succeeds cleanly.
		if removed, remaining := eng.removePeerFromRoomIfSame(r, "p1", peer2, "left"); !removed || remaining != 0 {
			t.Fatalf("expected peer2 removal to succeed, got removed=%v remaining=%d", removed, remaining)
		}
	})

	t.Run("detachPeerLocked_marks_closed_atomically_preventing_stale_subscriber_overwrite", func(t *testing.T) {
		eng := newTestEngine(t, nil)
		const roomID = "r28-srv04-detach-closed-race"
		if _, err := eng.CreateRoom(CreateRoomRequest{RoomID: roomID}); err != nil {
			t.Fatalf("CreateRoom: %v", err)
		}

		// 1. Live VP8 publisher steady-pub publishes an active track sp.
		pcPub := newTestClientPC(t)
		vidTr, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, "steady-cam", "steady-cam")
		if err != nil {
			t.Fatalf("NewTrackLocalStaticRTP: %v", err)
		}
		if _, err := pcPub.AddTrack(vidTr); err != nil {
			t.Fatalf("AddTrack: %v", err)
		}
		pubResp, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
			PeerID:   "steady-pub",
			UserID:   "steady-pub",
			HasVideo: true,
			SDP:      makeClientOfferSDP(t, pcPub),
		})
		if err != nil {
			t.Fatalf("JoinSDPPeer steady-pub: %v", err)
		}
		if err := pcPub.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: pubResp.SDP}); err != nil {
			t.Fatalf("SetRemoteDescription steady-pub: %v", err)
		}
		waitForPeerConnected(t, pcPub, 8*time.Second)

		for seq := uint16(1); seq <= 15; seq++ {
			_ = vidTr.WriteRTP(&rtp.Packet{
				Header:  rtp.Header{Version: 2, Marker: true, PayloadType: 100, SequenceNumber: seq, Timestamp: uint32(seq) * 3000},
				Payload: []byte{0x10, 0x00, 0x9D, 0x01, 0x2A, byte(seq)},
			})
			time.Sleep(15 * time.Millisecond)
		}
		time.Sleep(60 * time.Millisecond)

		r, err := eng.lookupRoom(roomID)
		if err != nil {
			t.Fatalf("lookupRoom: %v", err)
		}
		var sp *publishedTrack
		r.mu.RLock()
		steadyPeer := r.peers["steady-pub"]
		r.mu.RUnlock()
		steadyPeer.mu.Lock()
		for _, pub := range steadyPeer.published {
			if pub.kind == webrtc.RTPCodecTypeVideo {
				sp = pub
				break
			}
		}
		steadyPeer.mu.Unlock()
		if sp == nil {
			t.Fatalf("expected active published VP8 track on steady-pub")
		}

		// 2. Join oldP1 as "p1".
		if _, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
			PeerID: "p1",
			UserID: "p1",
			SDP:    makeMinimalAudioOfferSDP(t, false),
		}); err != nil {
			t.Fatalf("join oldP1: %v", err)
		}
		r.mu.RLock()
		oldP1 := r.peers["p1"]
		r.mu.RUnlock()
		if oldP1 == nil {
			t.Fatalf("expected oldP1 in room")
		}

		// 3. Simulate the exact critical window immediately after detachPeerLocked under r.mu.Lock()
		//    and r.mu.Unlock(), BEFORE closePeerConnections(oldP1) executes.
		r.mu.Lock()
		delete(r.peers, "p1")
		removals := eng.detachPeerLocked(r, oldP1)
		r.mu.Unlock()
		eng.executeSenderRemovals(r.id, removals)

		oldP1.mu.Lock()
		closedAfterDetach := oldP1.closed
		oldPCStillPresent := oldP1.pc != nil
		oldP1.mu.Unlock()
		if !closedAfterDetach {
			t.Fatalf("expected detachPeerLocked to mark oldP1.closed=true atomically under r.mu->p.mu")
		}
		if !oldPCStillPresent {
			t.Fatalf("expected oldP1.pc still open prior to closePeerConnections so closePeerConnections actually closes it")
		}

		// 4. Healthy replacement newP1 joins as "p1" and subscribes to sp.
		if _, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
			PeerID: "p1",
			UserID: "p1",
			SDP:    makeMinimalAudioOfferSDP(t, true),
		}); err != nil {
			t.Fatalf("join newP1: %v", err)
		}
		r.mu.RLock()
		newP1 := r.peers["p1"]
		r.mu.RUnlock()
		if newP1 == nil || newP1 == oldP1 {
			t.Fatalf("expected distinct healthy replacement newP1")
		}
		_ = eng.attachPublishedTrackToPeer(r, newP1, sp)

		sp.mu.RLock()
		healthySlot := sp.subscribers["p1"]
		sp.mu.RUnlock()
		if healthySlot == nil {
			t.Fatalf("expected healthySlot registered for replacement newP1 on sp")
		}

		// 5. Stale attachPublishedTrackToPeer(r, oldP1, sp) MUST be rejected and NEVER overwrite healthySlot!
		if attachedStale := eng.attachPublishedTrackToPeer(r, oldP1, sp); attachedStale {
			t.Fatalf("stale detached oldP1 must NOT attach to sp")
		}
		sp.mu.RLock()
		actualSlot := sp.subscribers["p1"]
		sp.mu.RUnlock()
		if actualSlot != healthySlot {
			t.Fatalf("healthy replacement subscription was overwritten! healthy=%p actual=%p", healthySlot, actualSlot)
		}

		// 6. closePeerConnections(oldP1) still closes and nils oldP1.pc even though oldP1.closed is already true,
		//    and repeated calls remain 100% idempotent.
		eng.closePeerConnections(oldP1)
		oldP1.mu.Lock()
		pcAfterClose := oldP1.pc
		oldP1.mu.Unlock()
		if pcAfterClose != nil {
			t.Fatalf("expected closePeerConnections to close and nil oldP1.pc even when oldP1.closed was already true")
		}
		eng.closePeerConnections(oldP1)

		// 7. Verify closeRoom also sets peer.closed=true atomically for remaining peers.
		eng.closeRoom(r)
		newP1.mu.Lock()
		newP1Closed := newP1.closed
		newP1PC := newP1.pc
		newP1.mu.Unlock()
		if !newP1Closed || newP1PC != nil {
			t.Fatalf("expected closeRoom to mark newP1 closed and close PC, got closed=%v pcNil=%v", newP1Closed, newP1PC == nil)
		}
	})

	t.Run("probe_3D_high_concurrency_attach_vs_leave_60_peers_zero_dead_subs_and_prompt_close", func(t *testing.T) {
		eng, err := NewEngine(EngineConfig{
			MediaPort:        0,
			UseEphemeralPort: true,
			PublicIP:         "127.0.0.1",
			MaxVoicePerRoom:  128,
			MaxVideoPerRoom:  9,
			DisconnectGrace:  30 * time.Second,
			PLICadence:       10 * time.Second,
		})
		if err != nil {
			t.Fatalf("NewEngine: %v", err)
		}
		closedByTest := false
		t.Cleanup(func() {
			if !closedByTest {
				_ = eng.Close()
			}
		})

		const roomID = "r28-srv04-probe3d-stress"
		if _, err := eng.CreateRoom(CreateRoomRequest{RoomID: roomID, MaxVoice: 128}); err != nil {
			t.Fatalf("CreateRoom: %v", err)
		}

		// 1. Live VP8 publisher produces an active *publishedTrack (sp).
		pcPub := newTestClientPC(t)
		vidTr, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, "probe3d-cam", "probe3d-cam")
		if err != nil {
			t.Fatalf("NewTrackLocalStaticRTP: %v", err)
		}
		if _, err := pcPub.AddTrack(vidTr); err != nil {
			t.Fatalf("AddTrack: %v", err)
		}
		pubResp, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
			PeerID:   "steady-pub",
			UserID:   "steady-pub",
			HasVideo: true,
			SDP:      makeClientOfferSDP(t, pcPub),
		})
		if err != nil {
			t.Fatalf("JoinSDPPeer steady-pub: %v", err)
		}
		if err := pcPub.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: pubResp.SDP}); err != nil {
			t.Fatalf("SetRemoteDescription steady-pub: %v", err)
		}
		waitForPeerConnected(t, pcPub, 8*time.Second)

		for seq := uint16(1); seq <= 15; seq++ {
			_ = vidTr.WriteRTP(&rtp.Packet{
				Header:  rtp.Header{Version: 2, Marker: true, PayloadType: 100, SequenceNumber: seq, Timestamp: uint32(seq) * 3000},
				Payload: []byte{0x10, 0x00, 0x9D, 0x01, 0x2A, byte(seq)},
			})
			time.Sleep(15 * time.Millisecond)
		}
		time.Sleep(60 * time.Millisecond)

		r, err := eng.lookupRoom(roomID)
		if err != nil {
			t.Fatalf("lookupRoom: %v", err)
		}
		var sp *publishedTrack
		r.mu.RLock()
		steadyPeer := r.peers["steady-pub"]
		r.mu.RUnlock()
		steadyPeer.mu.Lock()
		for _, pub := range steadyPeer.published {
			if pub.kind == webrtc.RTPCodecTypeVideo {
				sp = pub
				break
			}
		}
		steadyPeer.mu.Unlock()
		if sp == nil {
			t.Fatalf("expected active published VP8 track sp on steady-pub")
		}

		// 2. Join 60 audio-only Web A SDP peers (no pre-allocated video standby slots, so attachPublishedTrackToPeer
		//    takes the dynamic createAndAddTrack -> pc.AddTrack path racing LeavePeer -> detachPeerLocked + pc.Close()).
		const numPeers = 60
		subPeers := make([]*peer, numPeers)
		subIDs := make([]string, numPeers)
		audioOnlyOffer := makeMinimalAudioOfferSDP(t, false)
		for i := 0; i < numPeers; i++ {
			pid := fmt.Sprintf("race-sub-%02d", i)
			subIDs[i] = pid
			if _, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
				PeerID: pid,
				UserID: pid,
				SDP:    audioOnlyOffer,
			}); err != nil {
				t.Fatalf("JoinSDPPeer %s: %v", pid, err)
			}
			r.mu.RLock()
			subP := r.peers[pid]
			r.mu.RUnlock()
			if subP == nil {
				t.Fatalf("missing peer %s", pid)
			}
			// Clear initial subscription added during JoinSDPPeer so attachPublishedTrackToPeer genuinely executes
			// dynamic createAndAddTrack during the LeavePeer race!
			subP.mu.Lock()
			if existingSlot, ok := subP.subs[sp.key]; ok {
				subPC := subP.pc
				delete(subP.subs, sp.key)
				sp.removeSubscriber(pid)
				subP.mu.Unlock()
				stopAndRemoveSender(subPC, existingSlot.sender)
			} else {
				subP.mu.Unlock()
			}
			subPeers[i] = subP
		}

		// 3. Synchronized barrier race: 60 attachPublishedTrackToPeer vs 60 LeavePeer simultaneously.
		startCh := make(chan struct{})
		var wg sync.WaitGroup
		for i := 0; i < numPeers; i++ {
			pid := subIDs[i]
			subP := subPeers[i]
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-startCh
				_ = eng.attachPublishedTrackToPeer(r, subP, sp)
			}()
			go func() {
				defer wg.Done()
				<-startCh
				_, _ = eng.LeavePeer(roomID, pid)
			}()
		}
		close(startCh)
		wg.Wait()

		// 4. Assert ZERO dead subscribers leaked on sp.subscribers!
		sp.mu.RLock()
		leakedSubs := len(sp.subscribers)
		leakedKeys := make([]string, 0, leakedSubs)
		for k := range sp.subscribers {
			leakedKeys = append(leakedKeys, k)
		}
		sp.mu.RUnlock()
		if leakedSubs != 0 {
			t.Fatalf("SRV-04 detachPeerLocked ordering leak: %d/%d dead subscribers leaked on sp.subscribers: %v", leakedSubs, numPeers, leakedKeys)
		}

		// 5. Assert Engine.Close() completes promptly (<5s) with ZERO RTPSender.Read deadlock!
		closeDone := make(chan error, 1)
		go func() {
			closeDone <- eng.Close()
		}()
		select {
		case closeErr := <-closeDone:
			closedByTest = true
			if closeErr != nil {
				t.Fatalf("Engine.Close() returned error: %v", closeErr)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("SRV-04 DEADLOCK: Engine.Close() hung >5s waiting on orphaned RTPSender.Read goroutine!")
		}
	})

	t.Run("probe_7_precanceled_ctx_renegotiate_join_and_pres_determinism", func(t *testing.T) {
		eng := newTestEngine(t, nil)
		const roomID = "r28-srv04-probe7-precanceled"
		if _, err := eng.CreateRoom(CreateRoomRequest{RoomID: roomID}); err != nil {
			t.Fatalf("CreateRoom: %v", err)
		}

		// Join a healthy Web A SDP peer.
		pcClient := newTestClientPC(t)
		_, _ = pcClient.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionSendrecv})
		joinResp, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
			PeerID: "reneg-peer",
			UserID: "reneg-peer",
			SDP:    makeClientOfferSDP(t, pcClient),
		})
		if err != nil {
			t.Fatalf("JoinSDPPeer reneg-peer: %v", err)
		}
		if err := pcClient.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: joinResp.SDP}); err != nil {
			t.Fatalf("SetRemoteDescription: %v", err)
		}

		r, err := eng.lookupRoom(roomID)
		if err != nil {
			t.Fatalf("lookupRoom: %v", err)
		}
		r.mu.RLock()
		renegPeer := r.peers["reneg-peer"]
		r.mu.RUnlock()

		// 1. Pre-canceled RenegotiateSDPPeer(request_offer) must return context.Canceled cleanly across 5 iterations
		//    and NEVER wedge pc in have-local-offer signaling state!
		cctx, cancel := context.WithCancel(context.Background())
		cancel()
		tBool := true
		for iter := 0; iter < 5; iter++ {
			_, err := eng.RenegotiateSDPPeer(cctx, roomID, RenegotiateSDPPeerRequest{
				PeerID:   "reneg-peer",
				Type:     "request_offer",
				HasVideo: &tBool,
			})
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("RenegotiateSDPPeer iter %d: expected context.Canceled, got %v", iter, err)
			}
			renegPeer.mu.Lock()
			sigState := renegPeer.pc.SignalingState()
			hasVid := renegPeer.hasVideo
			renegPeer.mu.Unlock()
			if sigState != webrtc.SignalingStateStable {
				t.Fatalf("RenegotiateSDPPeer iter %d mutated signaling state to %s (expected stable)", iter, sigState)
			}
			if hasVid {
				t.Fatalf("RenegotiateSDPPeer iter %d leaked HasVideo=true after rollback", iter)
			}
		}

		// Subsequent valid RenegotiateSDPPeer(request_offer) must succeed cleanly!
		okOffer, err := eng.RenegotiateSDPPeer(context.Background(), roomID, RenegotiateSDPPeerRequest{
			PeerID: "reneg-peer",
			Type:   "request_offer",
		})
		if err != nil || !strings.Contains(okOffer.SDP, "v=0") {
			t.Fatalf("subsequent healthy RenegotiateSDPPeer(request_offer) failed: resp=%+v err=%v", okOffer, err)
		}

		// 2. Pre-canceled JoinSDPPeer & JoinPresentation must deterministically return context.Canceled with zero leak.
		sdpOffer := makeMinimalAudioOfferSDP(t, true)
		for iter := 0; iter < 5; iter++ {
			if _, err := eng.JoinSDPPeer(cctx, roomID, JoinSDPPeerRequest{
				PeerID:   fmt.Sprintf("precanceled-join-%d", iter),
				UserID:   fmt.Sprintf("precanceled-join-%d", iter),
				HasVideo: true,
				SDP:      sdpOffer,
			}); !errors.Is(err, context.Canceled) {
				t.Fatalf("JoinSDPPeer pre-canceled iter %d: expected context.Canceled, got %v", iter, err)
			}
			if _, err := eng.JoinPresentation(cctx, roomID, JoinPresentationRequest{
				PeerID: "reneg-peer",
				Mode:   PeerModeSDP,
				SDP:    sdpOffer,
			}); !errors.Is(err, context.Canceled) {
				t.Fatalf("JoinPresentation pre-canceled iter %d: expected context.Canceled, got %v", iter, err)
			}
		}
		rs, err := eng.GetRoom(roomID)
		if err != nil {
			t.Fatalf("GetRoom: %v", err)
		}
		if rs.ParticipantCount != 1 || rs.VideoCount != 0 {
			t.Fatalf("expected ParticipantCount=1 VideoCount=0 after pre-canceled joins/presentations, got participants=%d video=%d",
				rs.ParticipantCount, rs.VideoCount)
		}
	})

	t.Run("probe_7B_precanceled_JoinSDPPeer_preserves_existing_healthy_peer", func(t *testing.T) {
		var leftEvents atomic.Int32
		eng := newTestEngine(t, func(cfg *EngineConfig) {
			cfg.OnPeerEvent = func(ev PeerEvent) {
				if ev.Type == "left" {
					leftEvents.Add(1)
				}
			}
		})
		const roomID = "r28-srv04-probe7b-sdp"
		if _, err := eng.CreateRoom(CreateRoomRequest{RoomID: roomID}); err != nil {
			t.Fatalf("CreateRoom: %v", err)
		}

		pcHealthy := newTestClientPC(t)
		vidTr, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, "alice-cam", "alice-cam")
		if err != nil {
			t.Fatalf("NewTrackLocalStaticRTP: %v", err)
		}
		if _, err := pcHealthy.AddTrack(vidTr); err != nil {
			t.Fatalf("AddTrack: %v", err)
		}
		joinResp, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
			PeerID:   "healthy-alice",
			UserID:   "healthy-alice",
			HasVideo: true,
			SDP:      makeClientOfferSDP(t, pcHealthy),
		})
		if err != nil {
			t.Fatalf("JoinSDPPeer healthy-alice: %v", err)
		}
		if err := pcHealthy.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: joinResp.SDP}); err != nil {
			t.Fatalf("SetRemoteDescription: %v", err)
		}
		waitForPeerConnected(t, pcHealthy, 8*time.Second)

		var seq uint16 = 1
		for i := 0; i < 10; i++ {
			_ = vidTr.WriteRTP(&rtp.Packet{
				Header:  rtp.Header{Version: 2, Marker: true, PayloadType: 100, SequenceNumber: seq, Timestamp: uint32(seq) * 3000},
				Payload: []byte{0x10, 0x00, 0x9D, 0x01, 0x2A, byte(seq)},
			})
			seq++
			time.Sleep(10 * time.Millisecond)
		}
		time.Sleep(40 * time.Millisecond)

		r, err := eng.lookupRoom(roomID)
		if err != nil {
			t.Fatalf("lookupRoom: %v", err)
		}
		r.mu.RLock()
		healthyPeer := r.peers["healthy-alice"]
		r.mu.RUnlock()
		if healthyPeer == nil {
			t.Fatalf("missing healthy-alice peer")
		}
		healthyPeer.mu.Lock()
		healthyPC := healthyPeer.pc
		healthyPeer.mu.Unlock()
		if healthyPC == nil {
			t.Fatalf("expected non-nil PeerConnection on healthy-alice")
		}
		pktsBefore := healthyPeer.videoPackets.Load()

		// Fire 5 pre-canceled JoinSDPPeer calls targeting the SAME existing peer ID.
		cctx, cancel := context.WithCancel(context.Background())
		cancel()
		staleOffer := makeMinimalAudioOfferSDP(t, false)
		for iter := 0; iter < 5; iter++ {
			_, err := eng.JoinSDPPeer(cctx, roomID, JoinSDPPeerRequest{
				PeerID: "healthy-alice",
				UserID: "healthy-alice",
				SDP:    staleOffer,
			})
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("iter %d: expected context.Canceled, got %v", iter, err)
			}
		}

		rs, err := eng.GetRoom(roomID)
		if err != nil {
			t.Fatalf("GetRoom: %v", err)
		}
		r.mu.RLock()
		curPeer := r.peers["healthy-alice"]
		r.mu.RUnlock()
		healthyPeer.mu.Lock()
		isClosed := healthyPeer.closed
		curPC := healthyPeer.pc
		healthyPeer.mu.Unlock()

		if rs.ParticipantCount != 1 || rs.VideoCount != 1 || curPeer != healthyPeer || isClosed || curPC != healthyPC || healthyPC.ConnectionState() == webrtc.PeerConnectionStateClosed || leftEvents.Load() != 0 {
			t.Fatalf("Probe 7B regression: pre-canceled JoinSDPPeer damaged healthy peer! participants=%d video=%d samePeer=%v closed=%v samePC=%v pcState=%s leftEvents=%d",
				rs.ParticipantCount, rs.VideoCount, curPeer == healthyPeer, isClosed, curPC == healthyPC, healthyPC.ConnectionState(), leftEvents.Load())
		}

		// Confirm live media still flows on healthy-alice after pre-canceled joins.
		for i := 0; i < 12; i++ {
			_ = vidTr.WriteRTP(&rtp.Packet{
				Header:  rtp.Header{Version: 2, Marker: true, PayloadType: 100, SequenceNumber: seq, Timestamp: uint32(seq) * 3000},
				Payload: []byte{0x10, 0x00, 0x9D, 0x01, 0x2A, byte(seq)},
			})
			seq++
			time.Sleep(10 * time.Millisecond)
		}
		time.Sleep(40 * time.Millisecond)
		if pktsAfter := healthyPeer.videoPackets.Load(); pktsAfter <= pktsBefore {
			t.Fatalf("Probe 7B regression: healthy-alice stopped receiving RTP after pre-canceled JoinSDPPeer (before=%d after=%d)", pktsBefore, pktsAfter)
		}
	})

	t.Run("probe_7B_TG_precanceled_JoinTelegramPeer_preserves_existing_healthy_peer", func(t *testing.T) {
		var leftEvents atomic.Int32
		eng := newTestEngine(t, func(cfg *EngineConfig) {
			cfg.OnPeerEvent = func(ev PeerEvent) {
				if ev.Type == "left" {
					leftEvents.Add(1)
				}
			}
		})
		const roomID = "r28-srv04-probe7b-tg"
		if _, err := eng.CreateRoom(CreateRoomRequest{RoomID: roomID}); err != nil {
			t.Fatalf("CreateRoom: %v", err)
		}

		if _, err := eng.JoinTelegramPeer(context.Background(), roomID, JoinTelegramPeerRequest{
			PeerID:   "healthy-tg",
			UserID:   "healthy-tg",
			HasVideo: true,
			Payload:  sampleTGPayload("p7btg", "round28_p7b_tg_pwd_24ch!", 860001, true),
		}); err != nil {
			t.Fatalf("JoinTelegramPeer healthy-tg: %v", err)
		}

		r, err := eng.lookupRoom(roomID)
		if err != nil {
			t.Fatalf("lookupRoom: %v", err)
		}
		r.mu.RLock()
		healthyPeer := r.peers["healthy-tg"]
		r.mu.RUnlock()
		if healthyPeer == nil {
			t.Fatalf("missing healthy-tg peer")
		}
		healthyPeer.mu.Lock()
		healthyPC := healthyPeer.pc
		healthyPeer.mu.Unlock()
		if healthyPC == nil {
			t.Fatalf("expected non-nil PeerConnection on healthy-tg")
		}

		// Fire 5 pre-canceled JoinTelegramPeer calls targeting the SAME existing peer ID.
		cctx, cancel := context.WithCancel(context.Background())
		cancel()
		for iter := 0; iter < 5; iter++ {
			_, err := eng.JoinTelegramPeer(cctx, roomID, JoinTelegramPeerRequest{
				PeerID:   "healthy-tg",
				UserID:   "healthy-tg",
				HasVideo: false,
				Payload:  sampleTGPayload(fmt.Sprintf("p7bc%d", iter), "round28_p7bc_tg_pwd_24ch!", uint32(860100+iter*10), false),
			})
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("iter %d: expected context.Canceled, got %v", iter, err)
			}
		}

		rs, err := eng.GetRoom(roomID)
		if err != nil {
			t.Fatalf("GetRoom: %v", err)
		}
		r.mu.RLock()
		curPeer := r.peers["healthy-tg"]
		r.mu.RUnlock()
		healthyPeer.mu.Lock()
		isClosed := healthyPeer.closed
		curPC := healthyPeer.pc
		healthyPeer.mu.Unlock()

		if rs.ParticipantCount != 1 || rs.VideoCount != 1 || curPeer != healthyPeer || isClosed || curPC != healthyPC || healthyPC.ConnectionState() == webrtc.PeerConnectionStateClosed || leftEvents.Load() != 0 {
			t.Fatalf("Probe 7B-TG regression: pre-canceled JoinTelegramPeer damaged healthy peer! participants=%d video=%d samePeer=%v closed=%v samePC=%v pcState=%s leftEvents=%d",
				rs.ParticipantCount, rs.VideoCount, curPeer == healthyPeer, isClosed, curPC == healthyPC, healthyPC.ConnectionState(), leftEvents.Load())
		}
	})
}

func TestRound28_SRV05_CameraAndPresentationOffDetachAndSlotRelease(t *testing.T) {
	writeVP8 := func(tr *webrtc.TrackLocalStaticRTP, seq uint16, marker byte) {
		_ = tr.WriteRTP(&rtp.Packet{
			Header:  rtp.Header{Version: 2, Marker: true, PayloadType: 100, SequenceNumber: seq, Timestamp: uint32(seq) * 3000},
			Payload: []byte{0x10, 0x00, 0x9D, 0x01, 0x2A, marker, byte(seq)},
		})
	}

	findParticipant := func(rs *RoomState, peerID string) (ParticipantState, bool) {
		for _, ps := range rs.Participants {
			if ps.PeerID == peerID {
				return ps, true
			}
		}
		return ParticipantState{}, false
	}

	t.Run("camera_off_detaches_tracks_frees_tg_9_standby_slots_and_resumes_same_ssrc", func(t *testing.T) {
		var evMu sync.Mutex
		var renegEvents []PeerEvent
		eng := newTestEngine(t, func(cfg *EngineConfig) {
			cfg.OnPeerEvent = func(ev PeerEvent) {
				if ev.Type == "renegotiation_needed" {
					evMu.Lock()
					renegEvents = append(renegEvents, ev)
					evMu.Unlock()
				}
			}
		})
		const roomID = "r28-srv05-cam9"
		if _, err := eng.CreateRoom(CreateRoomRequest{RoomID: roomID}); err != nil {
			t.Fatalf("CreateRoom: %v", err)
		}

		// 1. Join a Telegram receiver with 9 pre-allocated standbyVideo slots.
		if _, err := eng.JoinTelegramPeer(context.Background(), roomID, JoinTelegramPeerRequest{
			PeerID:            "tg-recv",
			UserID:            "tg-recv",
			HasVideo:          false,
			OfferIncludeVideo: true,
			Payload:           sampleTGPayload("tgrcv", "round28_tg_recv_pwd_24ch!", 810001, true),
		}); err != nil {
			t.Fatalf("JoinTelegramPeer tg-recv: %v", err)
		}

		// 2. Join a Web A SDP receiver (audio-only offer so video tracks attach dynamically with !isStandby).
		pcWebRecv := newTestClientPC(t)
		_, _ = pcWebRecv.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly})
		webJoinResp, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
			PeerID: "web-recv",
			UserID: "web-recv",
			SDP:    makeClientOfferSDP(t, pcWebRecv),
		})
		if err != nil {
			t.Fatalf("JoinSDPPeer web-recv: %v", err)
		}
		if err := pcWebRecv.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: webJoinResp.SDP}); err != nil {
			t.Fatalf("pcWebRecv SetRemoteDescription: %v", err)
		}

		// 3. Join 9 live VP8 publishers (pub-1..pub-9) filling all 9 video slots & all 9 tg-recv standbyVideo slots.
		type livePub struct {
			id  string
			pc  *webrtc.PeerConnection
			tr  *webrtc.TrackLocalStaticRTP
			seq uint16
		}
		pubs := make([]*livePub, 0, 10)
		for i := 1; i <= 10; i++ {
			pid := fmt.Sprintf("pub-%d", i)
			pc := newTestClientPC(t)
			tr, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, pid+"-cam", pid+"-cam")
			if err != nil {
				t.Fatalf("NewTrackLocalStaticRTP %s: %v", pid, err)
			}
			if _, err := pc.AddTrack(tr); err != nil {
				t.Fatalf("AddTrack %s: %v", pid, err)
			}
			// pub-1..pub-9 start with HasVideo=true; pub-10 starts with HasVideo=false (voice/standby).
			resp, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
				PeerID:   pid,
				UserID:   pid,
				HasVideo: i <= 9,
				SDP:      makeClientOfferSDP(t, pc),
			})
			if err != nil {
				t.Fatalf("JoinSDPPeer %s: %v", pid, err)
			}
			if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: resp.SDP}); err != nil {
				t.Fatalf("SetRemoteDescription %s: %v", pid, err)
			}
			pubs = append(pubs, &livePub{id: pid, pc: pc, tr: tr, seq: 1})
		}
		for i := 0; i < 10; i++ {
			waitForPeerConnected(t, pubs[i].pc, 8*time.Second)
		}
		// Explicitly mark pub-10 video stopped initially so it doesn't auto-admit before testing quota.
		fBool := false
		tBool := true
		if _, err := eng.UpdatePeerMedia(roomID, UpdatePeerMediaRequest{PeerID: "pub-10", HasVideo: &fBool}); err != nil {
			t.Fatalf("init pub-10 HasVideo=false: %v", err)
		}

		// Pump VP8 on pub-1..pub-9 so all 9 tracks are admitted & bound onto tg-recv's 9 standbyVideo slots.
		for round := 0; round < 20; round++ {
			for i := 0; i < 9; i++ {
				writeVP8(pubs[i].tr, pubs[i].seq, byte(0x10+i))
				pubs[i].seq++
			}
			time.Sleep(15 * time.Millisecond)
		}
		time.Sleep(80 * time.Millisecond)

		r, err := eng.lookupRoom(roomID)
		if err != nil {
			t.Fatalf("lookupRoom: %v", err)
		}
		countTGBoundVideoSlots := func() (int, map[string]bool) {
			r.mu.RLock()
			tgP := r.peers["tg-recv"]
			r.mu.RUnlock()
			bound := 0
			keys := make(map[string]bool)
			tgP.mu.Lock()
			for _, slot := range tgP.standbyVideo {
				slot.mu.Lock()
				if slot.boundPub != nil && slot.boundPubKey != "" {
					bound++
					keys[slot.boundPub.publisherID] = true
				}
				slot.mu.Unlock()
			}
			tgP.mu.Unlock()
			return bound, keys
		}

		boundBefore, boundPubsBefore := countTGBoundVideoSlots()
		if boundBefore != 9 {
			t.Fatalf("expected all 9 tg-recv standbyVideo slots bound, got %d (pubs=%v)", boundBefore, boundPubsBefore)
		}
		if !boundPubsBefore["pub-1"] {
			t.Fatalf("expected pub-1 bound to tg-recv standby slot")
		}

		// Quota is full (9/9): pub-10 turning video on MUST fail with ErrVideoLimitExceeded.
		if _, err := eng.UpdatePeerMedia(roomID, UpdatePeerMediaRequest{PeerID: "pub-10", HasVideo: &tBool}); !errors.Is(err, ErrVideoLimitExceeded) {
			t.Fatalf("expected ErrVideoLimitExceeded for pub-10 at 9/9, got %v", err)
		}

		// Clear recorded renegotiation events before turning pub-1 camera OFF.
		evMu.Lock()
		renegEvents = nil
		evMu.Unlock()

		// 4. pub-1 turns camera OFF via UpdatePeerMedia(HasVideo: &false).
		if resp, err := eng.UpdatePeerMedia(roomID, UpdatePeerMediaRequest{PeerID: "pub-1", HasVideo: &fBool}); err != nil {
			t.Fatalf("UpdatePeerMedia pub-1 HasVideo=false: %v", err)
		} else if resp.HasVideo {
			t.Fatalf("expected pub-1 HasVideo=false after camera off")
		}

		// Verify pub-1 track immediately detached and tg-recv now has 1 FREE standbyVideo slot (8/9).
		boundAfterOff, boundPubsAfterOff := countTGBoundVideoSlots()
		if boundAfterOff != 8 || boundPubsAfterOff["pub-1"] {
			t.Fatalf("expected tg-recv standbyVideo bound=8 without pub-1, got bound=%d pubs=%v", boundAfterOff, boundPubsAfterOff)
		}
		rsOff, _ := eng.GetRoom(roomID)
		ps1BeforeTrailing, _ := findParticipant(rsOff, "pub-1")
		if rsOff.VideoCount != 8 || ps1BeforeTrailing.HasVideo {
			t.Fatalf("expected VideoCount=8 and pub-1 HasVideo=false, got VideoCount=%d HasVideo=%v", rsOff.VideoCount, ps1BeforeTrailing.HasVideo)
		}

		// Verify web-recv received renegotiation_needed with Reason=="track_removed".
		deadline := time.Now().Add(2 * time.Second)
		gotTrackRemoved := false
		for time.Now().Before(deadline) {
			evMu.Lock()
			for _, ev := range renegEvents {
				if ev.PeerID == "web-recv" && ev.Reason == "track_removed" {
					gotTrackRemoved = true
					break
				}
			}
			evMu.Unlock()
			if gotTrackRemoved {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if !gotTrackRemoved {
			t.Fatalf("expected renegotiation_needed(reason=track_removed) for web-recv after pub-1 camera off")
		}

		// 5. Pump trailing VP8 RTP on pub-1's SAME SSRC while HasVideo=false -> MUST be drained (0 VideoPackets growth, stays HasVideo=false, stays unbound).
		for i := 0; i < 20; i++ {
			writeVP8(pubs[0].tr, pubs[0].seq, 0xAA)
			pubs[0].seq++
			time.Sleep(15 * time.Millisecond)
		}
		time.Sleep(60 * time.Millisecond)
		rsDrain, _ := eng.GetRoom(roomID)
		ps1AfterTrailing, _ := findParticipant(rsDrain, "pub-1")
		if ps1AfterTrailing.HasVideo || ps1AfterTrailing.VideoPackets != ps1BeforeTrailing.VideoPackets {
			t.Fatalf("trailing RTP leaked past camera-off gate: HasVideo=%v pktsBefore=%d pktsAfter=%d",
				ps1AfterTrailing.HasVideo, ps1BeforeTrailing.VideoPackets, ps1AfterTrailing.VideoPackets)
		}
		boundStill8, _ := countTGBoundVideoSlots()
		if boundStill8 != 8 {
			t.Fatalf("trailing RTP illegally reclaimed standby slot: bound=%d", boundStill8)
		}

		// 6. pub-10 enables video -> MUST claim quota 9/9 AND claim tg-recv's freed 9th standbyVideo slot!
		if _, err := eng.UpdatePeerMedia(roomID, UpdatePeerMediaRequest{PeerID: "pub-10", HasVideo: &tBool}); err != nil {
			t.Fatalf("pub-10 UpdatePeerMedia(HasVideo=true) after slot release failed: %v", err)
		}
		for i := 0; i < 25; i++ {
			writeVP8(pubs[9].tr, pubs[9].seq, 0xBB)
			pubs[9].seq++
			time.Sleep(15 * time.Millisecond)
		}
		time.Sleep(80 * time.Millisecond)
		boundWith10, pubsWith10 := countTGBoundVideoSlots()
		if boundWith10 != 9 || !pubsWith10["pub-10"] {
			t.Fatalf("expected pub-10 to claim freed 9th standby slot, got bound=%d pubs=%v", boundWith10, pubsWith10)
		}
		rs10, _ := eng.GetRoom(roomID)
		ps10, _ := findParticipant(rs10, "pub-10")
		if ps10.VideoPackets == 0 {
			t.Fatalf("expected pub-10 VideoPackets > 0 after claiming freed slot")
		}

		// 7. Free pub-2's slot and re-enable pub-1 -> pub-1 resumes live VP8 on the SAME SSRC!
		if _, err := eng.UpdatePeerMedia(roomID, UpdatePeerMediaRequest{PeerID: "pub-2", HasVideo: &fBool}); err != nil {
			t.Fatalf("pub-2 HasVideo=false: %v", err)
		}
		if _, err := eng.UpdatePeerMedia(roomID, UpdatePeerMediaRequest{PeerID: "pub-1", HasVideo: &tBool}); err != nil {
			t.Fatalf("pub-1 re-enable HasVideo=true: %v", err)
		}
		for i := 0; i < 25; i++ {
			writeVP8(pubs[0].tr, pubs[0].seq, 0xCC)
			pubs[0].seq++
			time.Sleep(15 * time.Millisecond)
		}
		time.Sleep(80 * time.Millisecond)
		rsResumed, _ := eng.GetRoom(roomID)
		ps1Resumed, _ := findParticipant(rsResumed, "pub-1")
		if !ps1Resumed.HasVideo || ps1Resumed.VideoPackets <= ps1AfterTrailing.VideoPackets {
			t.Fatalf("expected pub-1 same-SSRC resume after HasVideo=true, got HasVideo=%v pktsBefore=%d pktsAfter=%d",
				ps1Resumed.HasVideo, ps1AfterTrailing.VideoPackets, ps1Resumed.VideoPackets)
		}
		_, pubsResumed := countTGBoundVideoSlots()
		if !pubsResumed["pub-1"] {
			t.Fatalf("expected resumed pub-1 to rebind a tg-recv standby slot, got %v", pubsResumed)
		}
	})

	t.Run("presentation_off_via_UpdatePeerMedia_and_LeavePresentation_detaches_and_drains", func(t *testing.T) {
		eng := newTestEngine(t, func(cfg *EngineConfig) {
			cfg.MaxVideoPerRoom = 1
		})
		const roomID = "r28-srv05-pres"
		if _, err := eng.CreateRoom(CreateRoomRequest{RoomID: roomID, MaxVideo: 1}); err != nil {
			t.Fatalf("CreateRoom: %v", err)
		}

		pcPres := newTestClientPC(t)
		presTr, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, "screen-track", "fdb-u-p1-scr")
		if err != nil {
			t.Fatalf("NewTrackLocalStaticRTP: %v", err)
		}
		_, _ = pcPres.AddTrack(presTr)
		resp, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
			PeerID:          "pres-1",
			UserID:          "pres-1",
			HasPresentation: true,
			SDP:             makeClientOfferSDP(t, pcPres),
		})
		if err != nil {
			t.Fatalf("JoinSDPPeer pres-1: %v", err)
		}
		_ = pcPres.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: resp.SDP})
		waitForPeerConnected(t, pcPres, 8*time.Second)

		// Join second peer (voice-only) ready to claim slot once presentation stops.
		if _, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
			PeerID: "peer-2",
			UserID: "peer-2",
			SDP:    makeMinimalAudioOfferSDP(t, true),
		}); err != nil {
			t.Fatalf("JoinSDPPeer peer-2: %v", err)
		}

		var seq uint16 = 1
		for i := 0; i < 20; i++ {
			writeVP8(presTr, seq, 0x55)
			seq++
			time.Sleep(15 * time.Millisecond)
		}
		time.Sleep(60 * time.Millisecond)

		rs1, _ := eng.GetRoom(roomID)
		p1Before, _ := findParticipant(rs1, "pres-1")
		if rs1.VideoCount != 1 || !p1Before.HasPresentation || p1Before.VideoPackets == 0 {
			t.Fatalf("expected active presentation with packets, got VideoCount=%d HasPres=%v pkts=%d",
				rs1.VideoCount, p1Before.HasPresentation, p1Before.VideoPackets)
		}

		// Turn presentation OFF via UpdatePeerMedia(HasPresentation: &false).
		fBool := false
		tBool := true
		if upResp, err := eng.UpdatePeerMedia(roomID, UpdatePeerMediaRequest{
			PeerID:          "pres-1",
			HasPresentation: &fBool,
		}); err != nil {
			t.Fatalf("UpdatePeerMedia HasPresentation=false: %v", err)
		} else if upResp.HasPresentation {
			t.Fatalf("expected HasPresentation=false in response")
		}

		// Pump trailing presentation RTP -> MUST stay drained & VideoCount==0!
		for i := 0; i < 15; i++ {
			writeVP8(presTr, seq, 0x66)
			seq++
			time.Sleep(15 * time.Millisecond)
		}
		time.Sleep(60 * time.Millisecond)
		rs2, _ := eng.GetRoom(roomID)
		p1After, _ := findParticipant(rs2, "pres-1")
		if rs2.VideoCount != 0 || p1After.HasPresentation || p1After.VideoPackets != p1Before.VideoPackets {
			t.Fatalf("presentation trailing RTP leaked: VideoCount=%d HasPres=%v pktsBefore=%d pktsAfter=%d",
				rs2.VideoCount, p1After.HasPresentation, p1Before.VideoPackets, p1After.VideoPackets)
		}

		// peer-2 can now claim the freed quota slot!
		if _, err := eng.UpdatePeerMedia(roomID, UpdatePeerMediaRequest{PeerID: "peer-2", HasVideo: &tBool}); err != nil {
			t.Fatalf("peer-2 failed to claim freed presentation quota slot: %v", err)
		}
		// Release peer-2, re-enable pres-1, then test LeavePresentation teardown too.
		if _, err := eng.UpdatePeerMedia(roomID, UpdatePeerMediaRequest{PeerID: "peer-2", HasVideo: &fBool}); err != nil {
			t.Fatalf("peer-2 video off: %v", err)
		}
		if _, err := eng.UpdatePeerMedia(roomID, UpdatePeerMediaRequest{PeerID: "pres-1", HasPresentation: &tBool}); err != nil {
			t.Fatalf("pres-1 re-enable presentation: %v", err)
		}
		for i := 0; i < 20; i++ {
			writeVP8(presTr, seq, 0x77)
			seq++
			time.Sleep(15 * time.Millisecond)
		}
		time.Sleep(60 * time.Millisecond)
		rs3, _ := eng.GetRoom(roomID)
		p1Resumed, _ := findParticipant(rs3, "pres-1")
		if !p1Resumed.HasPresentation || p1Resumed.VideoPackets <= p1After.VideoPackets {
			t.Fatalf("expected pres-1 same-SSRC presentation resume, got HasPres=%v pkts=%d (prev=%d)",
				p1Resumed.HasPresentation, p1Resumed.VideoPackets, p1After.VideoPackets)
		}
		if _, err := eng.LeavePresentation(roomID, "pres-1"); err != nil {
			t.Fatalf("LeavePresentation: %v", err)
		}
		rs4, _ := eng.GetRoom(roomID)
		p1Left, _ := findParticipant(rs4, "pres-1")
		if rs4.VideoCount != 0 || p1Left.HasPresentation {
			t.Fatalf("expected VideoCount=0 after LeavePresentation, got %d HasPres=%v", rs4.VideoCount, p1Left.HasPresentation)
		}
	})

	t.Run("failed_renegotiate_and_join_presentation_keep_stopped_and_never_resurrect_or_steal_standby", func(t *testing.T) {
		eng := newTestEngine(t, nil)
		const roomID = "r28-srv05-failed-reneg-stopped"
		if _, err := eng.CreateRoom(CreateRoomRequest{RoomID: roomID}); err != nil {
			t.Fatalf("CreateRoom: %v", err)
		}

		// Join Telegram receiver with 9 standbyVideo slots.
		if _, err := eng.JoinTelegramPeer(context.Background(), roomID, JoinTelegramPeerRequest{
			PeerID:            "tg-recv",
			UserID:            "tg-recv",
			HasVideo:          false,
			OfferIncludeVideo: true,
			Payload:           sampleTGPayload("tgrcv2", "round28_tg_recv2_pwd_24c!", 820001, true),
		}); err != nil {
			t.Fatalf("JoinTelegramPeer tg-recv: %v", err)
		}

		r, err := eng.lookupRoom(roomID)
		if err != nil {
			t.Fatalf("lookupRoom: %v", err)
		}
		countTGBound := func() int {
			r.mu.RLock()
			tgP := r.peers["tg-recv"]
			r.mu.RUnlock()
			bound := 0
			tgP.mu.Lock()
			for _, slot := range tgP.standbyVideo {
				slot.mu.Lock()
				if slot.boundPub != nil && slot.boundPubKey != "" {
					bound++
				}
				slot.mu.Unlock()
			}
			tgP.mu.Unlock()
			return bound
		}

		// --- Subcase A: Camera off -> failed RenegotiateSDPPeer(HasVideo: &true) keeps videoStopped=true ---
		pcCam := newTestClientPC(t)
		camTr, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, "cam-stop-tr", "cam-stop-tr")
		if err != nil {
			t.Fatalf("NewTrackLocalStaticRTP cam: %v", err)
		}
		_, _ = pcCam.AddTrack(camTr)
		camResp, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
			PeerID:   "pub-cam",
			UserID:   "pub-cam",
			HasVideo: true,
			SDP:      makeClientOfferSDP(t, pcCam),
		})
		if err != nil {
			t.Fatalf("JoinSDPPeer pub-cam: %v", err)
		}
		_ = pcCam.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: camResp.SDP})
		waitForPeerConnected(t, pcCam, 8*time.Second)

		var camSeq uint16 = 1
		for i := 0; i < 15; i++ {
			writeVP8(camTr, camSeq, 0x31)
			camSeq++
			time.Sleep(15 * time.Millisecond)
		}
		time.Sleep(60 * time.Millisecond)
		if b := countTGBound(); b != 1 {
			t.Fatalf("expected 1 bound tg standby slot for pub-cam, got %d", b)
		}

		fBool := false
		tBool := true
		if _, err := eng.UpdatePeerMedia(roomID, UpdatePeerMediaRequest{PeerID: "pub-cam", HasVideo: &fBool}); err != nil {
			t.Fatalf("pub-cam HasVideo=false: %v", err)
		}
		rsCamOff, _ := eng.GetRoom(roomID)
		camOffState, _ := findParticipant(rsCamOff, "pub-cam")
		if rsCamOff.VideoCount != 0 || camOffState.HasVideo || countTGBound() != 0 {
			t.Fatalf("expected pub-cam cleanly stopped & unbound, got VideoCount=%d HasVideo=%v tgBound=%d", rsCamOff.VideoCount, camOffState.HasVideo, countTGBound())
		}

		// Trigger failed RenegotiateSDPPeer(HasVideo: &true) — setting remote answer in stable signaling state fails!
		if _, err := eng.RenegotiateSDPPeer(context.Background(), roomID, RenegotiateSDPPeerRequest{
			PeerID:   "pub-cam",
			Type:     "answer",
			SDP:      camResp.SDP,
			HasVideo: &tBool,
		}); err == nil {
			t.Fatalf("expected RenegotiateSDPPeer(answer in stable state) to fail")
		}

		// Pump trailing VP8 RTP on pub-cam's same SSRC -> MUST remain drained (zero resurrection, zero standby slot theft)!
		for i := 0; i < 20; i++ {
			writeVP8(camTr, camSeq, 0x32)
			camSeq++
			time.Sleep(15 * time.Millisecond)
		}
		time.Sleep(60 * time.Millisecond)
		rsCamAfter, _ := eng.GetRoom(roomID)
		camAfterState, _ := findParticipant(rsCamAfter, "pub-cam")
		r.mu.RLock()
		camPeer := r.peers["pub-cam"]
		r.mu.RUnlock()
		if !camPeer.videoStopped.Load() || camAfterState.HasVideo || rsCamAfter.VideoCount != 0 || camAfterState.VideoPackets != camOffState.VideoPackets || countTGBound() != 0 {
			t.Fatalf("failed RenegotiateSDPPeer leaked videoStopped! videoStopped=%v HasVideo=%v VideoCount=%d pktsBefore=%d pktsAfter=%d tgBound=%d",
				camPeer.videoStopped.Load(), camAfterState.HasVideo, rsCamAfter.VideoCount, camOffState.VideoPackets, camAfterState.VideoPackets, countTGBound())
		}

		// --- Subcase B: Presentation off -> failed JoinPresentation & failed RenegotiateSDPPeer keep presentationStopped=true ---
		pcPres := newTestClientPC(t)
		presTr, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, "screen-stop-tr", "fdb-u-pres-scr")
		if err != nil {
			t.Fatalf("NewTrackLocalStaticRTP pres: %v", err)
		}
		_, _ = pcPres.AddTrack(presTr)
		presResp, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
			PeerID:          "pub-pres",
			UserID:          "pub-pres",
			HasPresentation: true,
			SDP:             makeClientOfferSDP(t, pcPres),
		})
		if err != nil {
			t.Fatalf("JoinSDPPeer pub-pres: %v", err)
		}
		_ = pcPres.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: presResp.SDP})
		waitForPeerConnected(t, pcPres, 8*time.Second)

		var presSeq uint16 = 1
		for i := 0; i < 15; i++ {
			writeVP8(presTr, presSeq, 0x41)
			presSeq++
			time.Sleep(15 * time.Millisecond)
		}
		time.Sleep(60 * time.Millisecond)

		if _, err := eng.UpdatePeerMedia(roomID, UpdatePeerMediaRequest{PeerID: "pub-pres", HasPresentation: &fBool}); err != nil {
			t.Fatalf("pub-pres HasPresentation=false: %v", err)
		}
		rsPresOff, _ := eng.GetRoom(roomID)
		presOffState, _ := findParticipant(rsPresOff, "pub-pres")
		if rsPresOff.VideoCount != 0 || presOffState.HasPresentation || countTGBound() != 0 {
			t.Fatalf("expected pub-pres cleanly stopped, got VideoCount=%d HasPres=%v tgBound=%d", rsPresOff.VideoCount, presOffState.HasPresentation, countTGBound())
		}

		// Trigger failed JoinPresentation (canceled context) AND failed RenegotiateSDPPeer(HasPresentation: &true).
		cctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := eng.JoinPresentation(cctx, roomID, JoinPresentationRequest{
			PeerID: "pub-pres",
			Mode:   PeerModeSDP,
			SDP:    makeMinimalAudioOfferSDP(t, true),
		}); err == nil {
			t.Fatalf("expected JoinPresentation with canceled context to fail")
		}
		if _, err := eng.RenegotiateSDPPeer(context.Background(), roomID, RenegotiateSDPPeerRequest{
			PeerID:          "pub-pres",
			Type:            "answer",
			SDP:             presResp.SDP,
			HasPresentation: &tBool,
		}); err == nil {
			t.Fatalf("expected RenegotiateSDPPeer(HasPresentation=true, invalid answer) to fail")
		}

		// Pump trailing presentation VP8 RTP -> MUST remain drained (zero resurrection, zero standby slot theft)!
		for i := 0; i < 20; i++ {
			writeVP8(presTr, presSeq, 0x42)
			presSeq++
			time.Sleep(15 * time.Millisecond)
		}
		time.Sleep(60 * time.Millisecond)
		rsPresAfter, _ := eng.GetRoom(roomID)
		presAfterState, _ := findParticipant(rsPresAfter, "pub-pres")
		r.mu.RLock()
		presPeer := r.peers["pub-pres"]
		r.mu.RUnlock()
		if !presPeer.presentationStopped.Load() || presAfterState.HasPresentation || rsPresAfter.VideoCount != 0 || presAfterState.VideoPackets != presOffState.VideoPackets || countTGBound() != 0 {
			t.Fatalf("failed JoinPresentation/Renegotiate leaked presentationStopped! presStopped=%v HasPres=%v VideoCount=%d pktsBefore=%d pktsAfter=%d tgBound=%d",
				presPeer.presentationStopped.Load(), presAfterState.HasPresentation, rsPresAfter.VideoCount, presOffState.VideoPackets, presAfterState.VideoPackets, countTGBound())
		}

		// --- Subcase C: Mid-flight admitted camera track MUST be detached and unbound from tg-recv when rollbackMedia runs ---
		pcGhost := newTestClientPC(t)
		ghostTr, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, "ghost-cam-tr", "ghost-cam-tr")
		if err != nil {
			t.Fatalf("NewTrackLocalStaticRTP ghost: %v", err)
		}
		_, _ = pcGhost.AddTrack(ghostTr)
		ghostResp, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
			PeerID:   "pub-ghost",
			UserID:   "pub-ghost",
			HasVideo: true,
			SDP:      makeClientOfferSDP(t, pcGhost),
		})
		if err != nil {
			t.Fatalf("JoinSDPPeer pub-ghost: %v", err)
		}
		_ = pcGhost.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: ghostResp.SDP})
		waitForPeerConnected(t, pcGhost, 8*time.Second)

		for seq := uint16(1); seq <= 15; seq++ {
			writeVP8(ghostTr, seq, 0x51)
			time.Sleep(15 * time.Millisecond)
		}
		time.Sleep(60 * time.Millisecond)
		if b := countTGBound(); b != 1 {
			t.Fatalf("expected pub-ghost bound to 1 tg standby slot before rollback test, got %d", b)
		}

		// Reproduce the exact mid-flight state where a camera pub is in p.published & bound on tg-recv
		// while a pending upward reservation rolls back in rollbackMedia().
		r.mu.Lock()
		ghostPeer := r.peers["pub-ghost"]
		ghostPeer.mu.Lock()
		ghostPeer.setHasVideoLocked(false)
		ghostPeer.mu.Unlock()
		r.mu.Unlock()

		if _, err := eng.RenegotiateSDPPeer(context.Background(), roomID, RenegotiateSDPPeerRequest{
			PeerID:   "pub-ghost",
			Type:     "answer",
			SDP:      ghostResp.SDP,
			HasVideo: &tBool,
		}); err == nil {
			t.Fatalf("expected pub-ghost failed RenegotiateSDPPeer(answer in stable state) to error")
		}
		ghostPeer.mu.Lock()
		remainingGhostPubs := 0
		for _, pub := range ghostPeer.published {
			if pub.kind == webrtc.RTPCodecTypeVideo && !pub.isPresentation {
				remainingGhostPubs++
			}
		}
		ghostHasVideo := ghostPeer.hasVideo
		ghostPeer.mu.Unlock()
		if ghostHasVideo || remainingGhostPubs != 0 || countTGBound() != 0 {
			t.Fatalf("rollbackMedia left ghost camera track bound! hasVideo=%v remainingPubs=%d tgBound=%d",
				ghostHasVideo, remainingGhostPubs, countTGBound())
		}
	})

	t.Run("multifield_UpdatePeerMedia_atomic_quota_and_disallow_zero_partial_mutation", func(t *testing.T) {
		eng := newTestEngine(t, func(cfg *EngineConfig) {
			cfg.MaxVideoPerRoom = 2
		})
		const roomID = "r28-srv05-atomic-multifield"
		if _, err := eng.CreateRoom(CreateRoomRequest{RoomID: roomID, MaxVideo: 2}); err != nil {
			t.Fatalf("CreateRoom: %v", err)
		}

		// Consume 1 of 2 slots with cam-1 (room now at MaxVideo - 1).
		if _, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
			PeerID:   "cam-1",
			UserID:   "cam-1",
			HasVideo: true,
			SDP:      makeMinimalAudioOfferSDP(t, true),
		}); err != nil {
			t.Fatalf("JoinSDPPeer cam-1: %v", err)
		}
		// Join p2 with HasVideo=false, HasPresentation=false.
		if _, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
			PeerID: "p2",
			UserID: "p2",
			SDP:    makeMinimalAudioOfferSDP(t, true),
		}); err != nil {
			t.Fatalf("JoinSDPPeer p2: %v", err)
		}

		tBool := true
		fBool := false

		// 1. Combined HasVideo=true + HasPresentation=true at MaxVideo-1 (1+2 > 2) -> MUST fail with ErrVideoLimitExceeded and ZERO partial mutation!
		if _, err := eng.UpdatePeerMedia(roomID, UpdatePeerMediaRequest{
			PeerID:          "p2",
			HasVideo:        &tBool,
			HasPresentation: &tBool,
		}); !errors.Is(err, ErrVideoLimitExceeded) {
			t.Fatalf("expected ErrVideoLimitExceeded for multi-field UpdatePeerMedia at MaxVideo-1, got %v", err)
		}
		rs, _ := eng.GetRoom(roomID)
		p2State, _ := findParticipant(rs, "p2")
		if rs.VideoCount != 1 || p2State.HasVideo || p2State.HasPresentation {
			t.Fatalf("non-atomic partial mutation on ErrVideoLimitExceeded! VideoCount=%d HasVideo=%v HasPres=%v",
				rs.VideoCount, p2State.HasVideo, p2State.HasPresentation)
		}

		// 2. Combined HasVideo=true + HasPresentation=true when DisallowPresentation=true -> MUST fail with ErrInvalidPayload and ZERO partial mutation!
		if _, err := eng.UpdatePeerMedia(roomID, UpdatePeerMediaRequest{
			PeerID:               "p2",
			DisallowPresentation: &tBool,
		}); err != nil {
			t.Fatalf("set DisallowPresentation=true: %v", err)
		}
		if _, err := eng.UpdatePeerMedia(roomID, UpdatePeerMediaRequest{
			PeerID:          "p2",
			HasVideo:        &tBool,
			HasPresentation: &tBool,
		}); !errors.Is(err, ErrInvalidPayload) {
			t.Fatalf("expected ErrInvalidPayload when DisallowPresentation=true, got %v", err)
		}
		rs2, _ := eng.GetRoom(roomID)
		p2State2, _ := findParticipant(rs2, "p2")
		if rs2.VideoCount != 1 || p2State2.HasVideo || p2State2.HasPresentation {
			t.Fatalf("non-atomic partial mutation on ErrInvalidPayload! VideoCount=%d HasVideo=%v HasPres=%v",
				rs2.VideoCount, p2State2.HasVideo, p2State2.HasPresentation)
		}

		// 3. Re-allow presentation, enable HasPresentation=true (2/2 full), then atomically swap HasVideo=true + HasPresentation=false at 2/2!
		if _, err := eng.UpdatePeerMedia(roomID, UpdatePeerMediaRequest{
			PeerID:               "p2",
			DisallowPresentation: &fBool,
			HasPresentation:      &tBool,
		}); err != nil {
			t.Fatalf("enable p2 HasPresentation=true: %v", err)
		}
		if _, err := eng.UpdatePeerMedia(roomID, UpdatePeerMediaRequest{
			PeerID:          "p2",
			HasVideo:        &tBool,
			HasPresentation: &fBool,
		}); err != nil {
			t.Fatalf("atomic swap HasVideo=true + HasPresentation=false at 2/2 failed: %v", err)
		}
		rs3, _ := eng.GetRoom(roomID)
		p2State3, _ := findParticipant(rs3, "p2")
		if rs3.VideoCount != 2 || !p2State3.HasVideo || p2State3.HasPresentation {
			t.Fatalf("unexpected state after atomic swap: VideoCount=%d HasVideo=%v HasPres=%v",
				rs3.VideoCount, p2State3.HasVideo, p2State3.HasPresentation)
		}
	})

	// Bad SDP that passes inspectOfferSDP (valid RFC 4566 syntax with m=video) but deterministically
	// fails Pion presPC.SetRemoteDescription (missing ICE/DTLS attributes), exercising JoinPresentation rollback().
	const badPionPresSDP = "v=0\r\n" +
		"o=- 1 1 IN IP4 127.0.0.1\r\n" +
		"s=-\r\n" +
		"t=0 0\r\n" +
		"m=video 9 UDP/TLS/RTP/SAVPF 100\r\n" +
		"c=IN IP4 0.0.0.0\r\n" +
		"a=rtpmap:100 VP8/90000\r\n" +
		"a=sendonly\r\n"

	t.Run("probe_6C1_active_sdp_main_pc_presentation_preserved_on_failed_JoinPresentation", func(t *testing.T) {
		eng := newTestEngine(t, nil)
		const roomID = "r28-srv05-probe6c1"
		if _, err := eng.CreateRoom(CreateRoomRequest{RoomID: roomID}); err != nil {
			t.Fatalf("CreateRoom: %v", err)
		}

		// Join Telegram receiver with 9 standbyVideo slots.
		if _, err := eng.JoinTelegramPeer(context.Background(), roomID, JoinTelegramPeerRequest{
			PeerID:            "tg-recv",
			UserID:            "tg-recv",
			HasVideo:          false,
			OfferIncludeVideo: true,
			Payload:           sampleTGPayload("p6c1tg", "round28_p6c1_tg_pwd_24ch!", 830001, true),
		}); err != nil {
			t.Fatalf("JoinTelegramPeer tg-recv: %v", err)
		}

		// Join Web A peer with live SDP presentation running on main p.pc (p.presentationPC == nil).
		pcPres := newTestClientPC(t)
		presTr, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, "screen-6c1", "fdb-u-webpres-scr")
		if err != nil {
			t.Fatalf("NewTrackLocalStaticRTP: %v", err)
		}
		_, _ = pcPres.AddTrack(presTr)
		resp, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
			PeerID:          "web-pres",
			UserID:          "web-pres",
			HasPresentation: true,
			SDP:             makeClientOfferSDP(t, pcPres),
		})
		if err != nil {
			t.Fatalf("JoinSDPPeer web-pres: %v", err)
		}
		if err := pcPres.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: resp.SDP}); err != nil {
			t.Fatalf("SetRemoteDescription: %v", err)
		}
		waitForPeerConnected(t, pcPres, 8*time.Second)

		var seq uint16 = 1
		for i := 0; i < 15; i++ {
			writeVP8(presTr, seq, 0x61)
			seq++
			time.Sleep(15 * time.Millisecond)
		}
		time.Sleep(60 * time.Millisecond)

		r, _ := eng.lookupRoom(roomID)
		inspectState := func() (presPubs int, tgBound int, presPCNil bool) {
			r.mu.RLock()
			wp := r.peers["web-pres"]
			tgP := r.peers["tg-recv"]
			r.mu.RUnlock()
			wp.mu.Lock()
			presPCNil = wp.presentationPC == nil
			for _, pub := range wp.published {
				if pub.isPresentation {
					presPubs++
				}
			}
			wp.mu.Unlock()
			tgP.mu.Lock()
			for _, slot := range tgP.standbyVideo {
				slot.mu.Lock()
				if slot.boundPub != nil && slot.boundPub.publisherID == "web-pres" {
					tgBound++
				}
				slot.mu.Unlock()
			}
			tgP.mu.Unlock()
			return presPubs, tgBound, presPCNil
		}

		presPubs0, tgBound0, presPCNil0 := inspectState()
		if !presPCNil0 || presPubs0 != 1 || tgBound0 != 1 {
			t.Fatalf("unexpected baseline before failed JoinPresentation: presPCNil=%v presPubs=%d tgBound=%d", presPCNil0, presPubs0, tgBound0)
		}

		// 1. Failed JoinPresentation via canceled ctx MUST preserve healthy Web A SDP main-pc presentation!
		cctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := eng.JoinPresentation(cctx, roomID, JoinPresentationRequest{
			PeerID: "web-pres",
			Mode:   PeerModeSDP,
			SDP:    makeMinimalAudioOfferSDP(t, true),
		}); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled on JoinPresentation, got %v", err)
		}
		rs1, _ := eng.GetRoom(roomID)
		wp1, _ := findParticipant(rs1, "web-pres")
		presPubs1, tgBound1, _ := inspectState()
		if !wp1.HasPresentation || rs1.VideoCount != 1 || presPubs1 != 1 || tgBound1 != 1 {
			t.Fatalf("SRV-05 Probe 6C1 failed (canceled ctx): HasPresentation=%v VideoCount=%d presPubs=%d tgBound=%d",
				wp1.HasPresentation, rs1.VideoCount, presPubs1, tgBound1)
		}

		// 2. Failed JoinPresentation via bad SDP (hitting rollback() after NewPeerConnection) MUST ALSO preserve it!
		if _, err := eng.JoinPresentation(context.Background(), roomID, JoinPresentationRequest{
			PeerID: "web-pres",
			Mode:   PeerModeSDP,
			SDP:    badPionPresSDP,
		}); err == nil {
			t.Fatalf("expected bad SDP JoinPresentation to fail")
		}
		rs2, _ := eng.GetRoom(roomID)
		wp2, _ := findParticipant(rs2, "web-pres")
		presPubs2, tgBound2, _ := inspectState()
		if !wp2.HasPresentation || rs2.VideoCount != 1 || presPubs2 != 1 || tgBound2 != 1 {
			t.Fatalf("SRV-05 Probe 6C1 failed (bad SDP): HasPresentation=%v VideoCount=%d presPubs=%d tgBound=%d",
				wp2.HasPresentation, rs2.VideoCount, presPubs2, tgBound2)
		}

		// 3. Live presentation track MUST continue forwarding packets cleanly after failed JoinPresentation!
		pktsBefore := wp2.VideoPackets
		for i := 0; i < 15; i++ {
			writeVP8(presTr, seq, 0x62)
			seq++
			time.Sleep(15 * time.Millisecond)
		}
		time.Sleep(60 * time.Millisecond)
		rs3, _ := eng.GetRoom(roomID)
		wp3, _ := findParticipant(rs3, "web-pres")
		if wp3.VideoPackets <= pktsBefore {
			t.Fatalf("SRV-05 Probe 6C1: live SDP presentation stopped forwarding after failed JoinPresentation (pktsBefore=%d pktsAfter=%d)",
				pktsBefore, wp3.VideoPackets)
		}
	})

	t.Run("probe_6C2_midflight_draining_pres_track_detached_on_failed_JoinPresentation_rollback", func(t *testing.T) {
		var evMu sync.Mutex
		var renegEvents []PeerEvent
		eng := newTestEngine(t, func(cfg *EngineConfig) {
			cfg.MaxVideoPerRoom = 1
			cfg.OnPeerEvent = func(ev PeerEvent) {
				if ev.Type == "renegotiation_needed" {
					evMu.Lock()
					renegEvents = append(renegEvents, ev)
					evMu.Unlock()
				}
			}
		})
		const roomID = "r28-srv05-probe6c2"
		if _, err := eng.CreateRoom(CreateRoomRequest{RoomID: roomID, MaxVideo: 1}); err != nil {
			t.Fatalf("CreateRoom: %v", err)
		}

		// Join Telegram receiver (9 standbyVideo slots) + Web A receiver (audio-only so dynamic track removal emits renegotiation_needed).
		if _, err := eng.JoinTelegramPeer(context.Background(), roomID, JoinTelegramPeerRequest{
			PeerID:            "tg-recv",
			UserID:            "tg-recv",
			HasVideo:          false,
			OfferIncludeVideo: true,
			Payload:           sampleTGPayload("p6c2tg", "round28_p6c2_tg_pwd_24ch!", 840001, true),
		}); err != nil {
			t.Fatalf("JoinTelegramPeer tg-recv: %v", err)
		}
		pcWebRecv := newTestClientPC(t)
		_, _ = pcWebRecv.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly})
		webRecvResp, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
			PeerID: "web-recv",
			UserID: "web-recv",
			SDP:    makeClientOfferSDP(t, pcWebRecv),
		})
		if err != nil {
			t.Fatalf("JoinSDPPeer web-recv: %v", err)
		}
		_ = pcWebRecv.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: webRecvResp.SDP})

		// Fill room quota (1/1) with blocker so p1's presentation track enters over-quota draining state.
		if _, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
			PeerID:   "blocker",
			UserID:   "blocker",
			HasVideo: true,
			SDP:      makeMinimalAudioOfferSDP(t, true),
		}); err != nil {
			t.Fatalf("JoinSDPPeer blocker: %v", err)
		}

		pcP1 := newTestClientPC(t)
		presTr, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, "screen-6c2", "fdb-u-p1-scr")
		if err != nil {
			t.Fatalf("NewTrackLocalStaticRTP: %v", err)
		}
		_, _ = pcP1.AddTrack(presTr)
		p1Resp, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
			PeerID:          "p1",
			UserID:          "p1",
			HasPresentation: false,
			SDP:             makeClientOfferSDP(t, pcP1),
		})
		if err != nil {
			t.Fatalf("JoinSDPPeer p1: %v", err)
		}
		_ = pcP1.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: p1Resp.SDP})
		waitForPeerConnected(t, pcP1, 8*time.Second)

		// Pump RTP while over-quota so p1 enters runVideoTrackLoop drain path with presentationStopped=false.
		var seq uint16 = 1
		for i := 0; i < 12; i++ {
			writeVP8(presTr, seq, 0x71)
			seq++
			time.Sleep(15 * time.Millisecond)
		}
		time.Sleep(50 * time.Millisecond)

		r, _ := eng.lookupRoom(roomID)
		inspectP1 := func() (presPubs int, tgBound int) {
			r.mu.RLock()
			p1 := r.peers["p1"]
			tgP := r.peers["tg-recv"]
			r.mu.RUnlock()
			p1.mu.Lock()
			for _, pub := range p1.published {
				if pub.isPresentation {
					presPubs++
				}
			}
			p1.mu.Unlock()
			tgP.mu.Lock()
			for _, slot := range tgP.standbyVideo {
				slot.mu.Lock()
				if slot.boundPub != nil && slot.boundPubKey != "" {
					tgBound++
				}
				slot.mu.Unlock()
			}
			tgP.mu.Unlock()
			return presPubs, tgBound
		}

		if pubs0, bound0 := inspectP1(); pubs0 != 0 || bound0 != 0 {
			t.Fatalf("expected p1 draining over-quota with presPubs=0 tgBound=0, got presPubs=%d tgBound=%d", pubs0, bound0)
		}

		// Free blocker quota (VideoCount 1 -> 0).
		fBool := false
		if _, err := eng.UpdatePeerMedia(roomID, UpdatePeerMediaRequest{PeerID: "blocker", HasVideo: &fBool}); err != nil {
			t.Fatalf("blocker video off: %v", err)
		}

		// Pump RTP so p1's draining presentation track admits cleanly into p1.published & binds tg-recv + web-recv.
		for i := 0; i < 15; i++ {
			writeVP8(presTr, seq, 0x72)
			seq++
			time.Sleep(15 * time.Millisecond)
		}
		time.Sleep(60 * time.Millisecond)
		if pubsAdmit, boundAdmit := inspectP1(); pubsAdmit != 1 || boundAdmit != 1 {
			t.Fatalf("expected p1 draining pres track admitted before rollback check, got presPubs=%d tgBound=%d", pubsAdmit, boundAdmit)
		}

		// Deterministically reproduce the exact mid-flight state where JoinPresentation reserved presentation
		// (alreadyPresenting=false -> reservedPres=true) and admitIncomingTrack inserted a presentation track
		// into p1.published & bound tg-recv/web-recv before JoinPresentation fails on bad SDP and executes rollback().
		evMu.Lock()
		renegEvents = nil
		evMu.Unlock()

		r.mu.Lock()
		p1 := r.peers["p1"]
		p1.mu.Lock()
		p1.setHasPresentationLocked(false)
		p1.mu.Unlock()
		r.mu.Unlock()

		if _, err := eng.JoinPresentation(context.Background(), roomID, JoinPresentationRequest{
			PeerID: "p1",
			Mode:   PeerModeSDP,
			SDP:    badPionPresSDP,
		}); err == nil {
			t.Fatalf("expected JoinPresentation(badPionPresSDP) to fail")
		}

		rsAfter, _ := eng.GetRoom(roomID)
		p1After, _ := findParticipant(rsAfter, "p1")
		presPubsAfter, tgBoundAfter := inspectP1()
		if p1After.HasPresentation || rsAfter.VideoCount != 0 || presPubsAfter != 0 || tgBoundAfter != 0 {
			t.Fatalf("SRV-05 Probe 6C2 ghost presentation track leak: HasPresentation=%v VideoCount=%d presPubs=%d tgBound=%d",
				p1After.HasPresentation, rsAfter.VideoCount, presPubsAfter, tgBoundAfter)
		}

		// Verify web-recv received renegotiation_needed(reason=track_removed) from JoinPresentation rollback().
		deadline := time.Now().Add(2 * time.Second)
		gotTrackRemoved := false
		for time.Now().Before(deadline) {
			evMu.Lock()
			for _, ev := range renegEvents {
				if ev.PeerID == "web-recv" && ev.Reason == "track_removed" {
					gotTrackRemoved = true
					break
				}
			}
			evMu.Unlock()
			if gotTrackRemoved {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if !gotTrackRemoved {
			t.Fatalf("SRV-05 Probe 6C2: expected renegotiation_needed(reason=track_removed) for web-recv on JoinPresentation rollback")
		}
	})

	t.Run("probe_6D_JoinPresentation_DisallowPresentation_true_tears_down_active_presenter", func(t *testing.T) {
		eng := newTestEngine(t, nil)
		const roomID = "r28-srv05-probe6d"
		if _, err := eng.CreateRoom(CreateRoomRequest{RoomID: roomID}); err != nil {
			t.Fatalf("CreateRoom: %v", err)
		}

		// Join Telegram receiver to observe standbyVideo slot unbinding.
		if _, err := eng.JoinTelegramPeer(context.Background(), roomID, JoinTelegramPeerRequest{
			PeerID:            "tg-recv",
			UserID:            "tg-recv",
			HasVideo:          false,
			OfferIncludeVideo: true,
			Payload:           sampleTGPayload("p6drx", "round28_p6d_rx_pwd_24cha!", 850001, true),
		}); err != nil {
			t.Fatalf("JoinTelegramPeer tg-recv: %v", err)
		}

		// Part A: Active Telegram presenter (p.presentationPC != nil) receiving JoinPresentation(DisallowPresentation: &true).
		if _, err := eng.JoinTelegramPeer(context.Background(), roomID, JoinTelegramPeerRequest{
			PeerID:  "tg-pres",
			UserID:  "tg-pres",
			Payload: sampleTGPayload("p6dtg", "round28_p6d_tg_pwd_24cha!", 850101, true),
		}); err != nil {
			t.Fatalf("JoinTelegramPeer tg-pres: %v", err)
		}
		presPayload := sampleTGPayload("p6dpr", "round28_p6d_pr_pwd_24cha!", 850201, true)
		if _, err := eng.JoinPresentation(context.Background(), roomID, JoinPresentationRequest{
			PeerID:  "tg-pres",
			Mode:    PeerModeTelegram,
			Payload: &presPayload,
		}); err != nil {
			t.Fatalf("JoinPresentation tg-pres: %v", err)
		}
		r, _ := eng.lookupRoom(roomID)
		r.mu.RLock()
		tgPresPeer := r.peers["tg-pres"]
		r.mu.RUnlock()
		tgPresPeer.mu.Lock()
		oldPresPC := tgPresPeer.presentationPC
		tgPresPeer.mu.Unlock()
		if oldPresPC == nil {
			t.Fatalf("expected non-nil presentationPC on active Telegram presenter")
		}

		tBool := true
		if _, err := eng.JoinPresentation(context.Background(), roomID, JoinPresentationRequest{
			PeerID:               "tg-pres",
			Mode:                 PeerModeTelegram,
			DisallowPresentation: &tBool,
			Payload:              &presPayload,
		}); !errors.Is(err, ErrInvalidPayload) {
			t.Fatalf("expected ErrInvalidPayload on JoinPresentation(DisallowPresentation=true), got %v", err)
		}

		rsA, _ := eng.GetRoom(roomID)
		psA, _ := findParticipant(rsA, "tg-pres")
		tgPresPeer.mu.Lock()
		curPresPC := tgPresPeer.presentationPC
		tgPresPeer.mu.Unlock()
		if psA.HasPresentation || rsA.VideoCount != 0 || curPresPC != nil || oldPresPC.ConnectionState() != webrtc.PeerConnectionStateClosed || !tgPresPeer.disallowPresentation.Load() {
			t.Fatalf("SRV-05 Probe 6D (TG) leak: HasPres=%v VideoCount=%d curPresPCNil=%v oldPresPCState=%s disallow=%v",
				psA.HasPresentation, rsA.VideoCount, curPresPC == nil, oldPresPC.ConnectionState(), tgPresPeer.disallowPresentation.Load())
		}

		// Part B: Active Web A SDP presenter (live track on main p.pc) receiving JoinPresentation(DisallowPresentation: &true).
		pcSDP := newTestClientPC(t)
		sdpPresTr, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, "screen-6d", "fdb-u-sdp6d-scr")
		if err != nil {
			t.Fatalf("NewTrackLocalStaticRTP: %v", err)
		}
		_, _ = pcSDP.AddTrack(sdpPresTr)
		sdpResp, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
			PeerID:          "sdp-pres",
			UserID:          "sdp-pres",
			HasPresentation: true,
			SDP:             makeClientOfferSDP(t, pcSDP),
		})
		if err != nil {
			t.Fatalf("JoinSDPPeer sdp-pres: %v", err)
		}
		_ = pcSDP.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: sdpResp.SDP})
		waitForPeerConnected(t, pcSDP, 8*time.Second)
		for seq := uint16(1); seq <= 15; seq++ {
			writeVP8(sdpPresTr, seq, 0x81)
			time.Sleep(15 * time.Millisecond)
		}
		time.Sleep(60 * time.Millisecond)

		if _, err := eng.JoinPresentation(context.Background(), roomID, JoinPresentationRequest{
			PeerID:               "sdp-pres",
			Mode:                 PeerModeSDP,
			DisallowPresentation: &tBool,
			SDP:                  makeMinimalAudioOfferSDP(t, true),
		}); !errors.Is(err, ErrInvalidPayload) {
			t.Fatalf("expected ErrInvalidPayload on SDP JoinPresentation(DisallowPresentation=true), got %v", err)
		}
		rsB, _ := eng.GetRoom(roomID)
		psB, _ := findParticipant(rsB, "sdp-pres")
		r.mu.RLock()
		sdpPeer := r.peers["sdp-pres"]
		tgRecv := r.peers["tg-recv"]
		r.mu.RUnlock()
		sdpPeer.mu.Lock()
		remPresPubs := 0
		for _, pub := range sdpPeer.published {
			if pub.isPresentation {
				remPresPubs++
			}
		}
		sdpPeer.mu.Unlock()
		tgBound := 0
		tgRecv.mu.Lock()
		for _, slot := range tgRecv.standbyVideo {
			slot.mu.Lock()
			if slot.boundPub != nil && slot.boundPubKey != "" {
				tgBound++
			}
			slot.mu.Unlock()
		}
		tgRecv.mu.Unlock()
		if psB.HasPresentation || rsB.VideoCount != 0 || remPresPubs != 0 || tgBound != 0 {
			t.Fatalf("SRV-05 Probe 6D (SDP) leak: HasPres=%v VideoCount=%d remPresPubs=%d tgBound=%d",
				psB.HasPresentation, rsB.VideoCount, remPresPubs, tgBound)
		}
	})

	t.Run("probe_7C_precanceled_JoinPresentation_racing_healthy_JoinPresentation_never_kills_healthy", func(t *testing.T) {
		eng := newTestEngine(t, nil)
		const roomID = "r28-srv05-probe7c"
		if _, err := eng.CreateRoom(CreateRoomRequest{RoomID: roomID}); err != nil {
			t.Fatalf("CreateRoom: %v", err)
		}
		if _, err := eng.JoinTelegramPeer(context.Background(), roomID, JoinTelegramPeerRequest{
			PeerID:  "tg-alice",
			UserID:  "tg-alice",
			Payload: sampleTGPayload("p7ctg", "round28_p7c_tg_pwd_24ch!", 870001, true),
		}); err != nil {
			t.Fatalf("JoinTelegramPeer tg-alice: %v", err)
		}

		r, err := eng.lookupRoom(roomID)
		if err != nil {
			t.Fatalf("lookupRoom: %v", err)
		}

		cctx, cancel := context.WithCancel(context.Background())
		cancel()

		for attempt := 0; attempt < 5; attempt++ {
			healthyPayload := sampleTGPayload(fmt.Sprintf("p7ch%d", attempt), "round28_p7ch_tg_pwd_24ch!", uint32(871000+attempt*100), true)
			stalePayload := sampleTGPayload(fmt.Sprintf("p7cs%d", attempt), "round28_p7cs_tg_pwd_24ch!", uint32(872000+attempt*100), true)

			startCh := make(chan struct{})
			var wg sync.WaitGroup
			var healthyErr error
			var healthyResp *JoinPresentationResponse
			canceledErrs := make([]error, 4)

			wg.Add(1)
			go func() {
				defer wg.Done()
				<-startCh
				healthyResp, healthyErr = eng.JoinPresentation(context.Background(), roomID, JoinPresentationRequest{
					PeerID:  "tg-alice",
					Mode:    PeerModeTelegram,
					Payload: &healthyPayload,
				})
			}()

			for k := 0; k < len(canceledErrs); k++ {
				idx := k
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-startCh
					if idx > 0 {
						time.Sleep(time.Duration(idx) * time.Millisecond)
					}
					_, canceledErrs[idx] = eng.JoinPresentation(cctx, roomID, JoinPresentationRequest{
						PeerID:  "tg-alice",
						Mode:    PeerModeTelegram,
						Payload: &stalePayload,
					})
				}()
			}

			close(startCh)
			wg.Wait()

			for idx, cerr := range canceledErrs {
				if !errors.Is(cerr, context.Canceled) {
					t.Fatalf("attempt %d canceled worker %d: expected context.Canceled, got %v", attempt, idx, cerr)
				}
			}
			if healthyErr != nil || healthyResp == nil || !healthyResp.Active {
				t.Fatalf("Probe 7C regression: attempt %d healthy JoinPresentation killed by pre-canceled JoinPresentation! resp=%+v err=%v",
					attempt, healthyResp, healthyErr)
			}

			rs, _ := eng.GetRoom(roomID)
			ps, _ := findParticipant(rs, "tg-alice")
			r.mu.RLock()
			tgP := r.peers["tg-alice"]
			r.mu.RUnlock()
			tgP.mu.Lock()
			presPC := tgP.presentationPC
			pendingRes := tgP.pendingPresReserves
			tgP.mu.Unlock()
			if !ps.HasPresentation || rs.VideoCount != 1 || presPC == nil || pendingRes != 0 {
				t.Fatalf("Probe 7C attempt %d invalid post-commit state: HasPres=%v VideoCount=%d presPCNil=%v pendingRes=%d",
					attempt, ps.HasPresentation, rs.VideoCount, presPC == nil, pendingRes)
			}

			if _, err := eng.LeavePresentation(roomID, "tg-alice"); err != nil {
				t.Fatalf("attempt %d LeavePresentation: %v", attempt, err)
			}
			rsAfterLeave, _ := eng.GetRoom(roomID)
			if rsAfterLeave.VideoCount != 0 {
				t.Fatalf("attempt %d expected VideoCount=0 after LeavePresentation, got %d", attempt, rsAfterLeave.VideoCount)
			}
		}
	})

	t.Run("concurrent_renegotiate_pres_true_and_failed_JoinPresentation_preserves_commit_and_releases_on_double_fail", func(t *testing.T) {
		eng := newTestEngine(t, nil)
		const roomID = "r28-srv05-reneg-pres-true-race"
		if _, err := eng.CreateRoom(CreateRoomRequest{RoomID: roomID}); err != nil {
			t.Fatalf("CreateRoom: %v", err)
		}

		// Connect a live Web A SDP presenter with a screen-share track, then turn presentation OFF so presentationStopped=true.
		pcSDP := newTestClientPC(t)
		presTr, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, "screen-race-true", "fdb-u-sdptrue-scr")
		if err != nil {
			t.Fatalf("NewTrackLocalStaticRTP: %v", err)
		}
		_, _ = pcSDP.AddTrack(presTr)
		joinResp, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
			PeerID:          "sdp-alice",
			UserID:          "sdp-alice",
			HasPresentation: true,
			SDP:             makeClientOfferSDP(t, pcSDP),
		})
		if err != nil {
			t.Fatalf("JoinSDPPeer sdp-alice: %v", err)
		}
		if err := pcSDP.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: joinResp.SDP}); err != nil {
			t.Fatalf("SetRemoteDescription: %v", err)
		}
		waitForPeerConnected(t, pcSDP, 8*time.Second)

		var seq uint16 = 1
		for i := 0; i < 12; i++ {
			writeVP8(presTr, seq, 0x91)
			seq++
			time.Sleep(10 * time.Millisecond)
		}
		time.Sleep(50 * time.Millisecond)

		fBool := false
		tBool := true
		if _, err := eng.UpdatePeerMedia(roomID, UpdatePeerMediaRequest{PeerID: "sdp-alice", HasPresentation: &fBool}); err != nil {
			t.Fatalf("UpdatePeerMedia off: %v", err)
		}

		r, err := eng.lookupRoom(roomID)
		if err != nil {
			t.Fatalf("lookupRoom: %v", err)
		}
		r.mu.RLock()
		sdpP := r.peers["sdp-alice"]
		r.mu.RUnlock()

		// 1. Deterministic white-box verification of joinedReserve counter + SSRC/gen preservation:
		//    Simulate an active in-flight RenegotiateSDPPeer(HasPresentation: &true) reservation (pendingPresReserves=1).
		r.mu.Lock()
		sdpP.mu.Lock()
		sdpP.setHasPresentationLocked(true)
		sdpP.pendingPresReserves = 1
		sdpP.pendingPresPrevSSRCs = []uint32{99001}
		sdpP.pendingPresPrevGroups = []TGSSRCGroup{{Semantics: "SIM", Sources: []uint32{99001}}}
		sdpP.presentationGen++
		expectedGen := sdpP.presentationGen
		sdpP.mu.Unlock()
		r.mu.Unlock()

		if _, err := eng.JoinPresentation(context.Background(), roomID, JoinPresentationRequest{
			PeerID: "sdp-alice",
			Mode:   PeerModeSDP,
			SDP:    badPionPresSDP,
		}); err == nil {
			t.Fatalf("expected bad SDP JoinPresentation to fail")
		}

		// Failing JoinPresentation must have joined (1->2) and rolled back (2->1) WITHOUT clearing hasPresentation,
		// WITHOUT bumping presentationGen, and WITHOUT clobbering pendingPresPrevSSRCs/Groups!
		sdpP.mu.Lock()
		gotHasPres := sdpP.hasPresentation
		gotPending := sdpP.pendingPresReserves
		gotGen := sdpP.presentationGen
		gotPrevSSRCs := append([]uint32(nil), sdpP.pendingPresPrevSSRCs...)
		sdpP.mu.Unlock()
		if !gotHasPres || gotPending != 1 || gotGen != expectedGen || len(gotPrevSSRCs) != 1 || gotPrevSSRCs[0] != 99001 {
			t.Fatalf("joinedReserve clobber detected: hasPres=%v pending=%d gen=%d(want %d) prevSSRCs=%v",
				gotHasPres, gotPending, gotGen, expectedGen, gotPrevSSRCs)
		}

		// Reset simulated pending reservation state before running the live concurrent race.
		r.mu.Lock()
		sdpP.mu.Lock()
		sdpP.pendingPresReserves = 0
		sdpP.setHasPresentationLocked(false)
		sdpP.pendingPresPrevSSRCs = nil
		sdpP.pendingPresPrevGroups = nil
		sdpP.presentationSSRCs = nil
		sdpP.presentationSSRCGroups = nil
		sdpP.mu.Unlock()
		r.mu.Unlock()

		// 2. Live concurrent race: RenegotiateSDPPeer(HasPresentation: &true, request_offer) vs burst of failing JoinPresentation(badPionPresSDP).
		for round := 0; round < 3; round++ {
			if _, err := eng.UpdatePeerMedia(roomID, UpdatePeerMediaRequest{PeerID: "sdp-alice", HasPresentation: &fBool}); err != nil {
				t.Fatalf("round %d UpdatePeerMedia off: %v", round, err)
			}
			pktsBefore := sdpP.videoPackets.Load()

			startCh := make(chan struct{})
			var wg sync.WaitGroup
			var renegResp *RenegotiateSDPPeerResponse
			var renegErr error
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-startCh
				renegResp, renegErr = eng.RenegotiateSDPPeer(context.Background(), roomID, RenegotiateSDPPeerRequest{
					PeerID:          "sdp-alice",
					Type:            "request_offer",
					HasPresentation: &tBool,
				})
			}()
			for k := 0; k < 4; k++ {
				delay := time.Duration(k) * time.Millisecond
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-startCh
					if delay > 0 {
						time.Sleep(delay)
					}
					_, _ = eng.JoinPresentation(context.Background(), roomID, JoinPresentationRequest{
						PeerID: "sdp-alice",
						Mode:   PeerModeSDP,
						SDP:    badPionPresSDP,
					})
				}()
			}
			close(startCh)
			wg.Wait()

			if renegErr != nil || renegResp == nil {
				t.Fatalf("round %d RenegotiateSDPPeer(HasPresentation=true) failed: %v", round, renegErr)
			}
			// Complete client answer so pcSDP returns to stable signaling state for the next round.
			if err := pcSDP.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: renegResp.SDP}); err != nil {
				t.Fatalf("round %d pcSDP SetRemoteDescription(offer): %v", round, err)
			}
			ans, err := pcSDP.CreateAnswer(nil)
			if err != nil {
				t.Fatalf("round %d pcSDP CreateAnswer: %v", round, err)
			}
			if err := pcSDP.SetLocalDescription(ans); err != nil {
				t.Fatalf("round %d pcSDP SetLocalDescription: %v", round, err)
			}
			if _, err := eng.RenegotiateSDPPeer(context.Background(), roomID, RenegotiateSDPPeerRequest{
				PeerID: "sdp-alice",
				Type:   "answer",
				SDP:    pcSDP.LocalDescription().SDP,
			}); err != nil {
				t.Fatalf("round %d RenegotiateSDPPeer(answer): %v", round, err)
			}

			rs, _ := eng.GetRoom(roomID)
			ps, _ := findParticipant(rs, "sdp-alice")
			sdpP.mu.Lock()
			pendingAfter := sdpP.pendingPresReserves
			sdpP.mu.Unlock()
			if !ps.HasPresentation || sdpP.presentationStopped.Load() || rs.VideoCount != 1 || pendingAfter != 0 {
				t.Fatalf("round %d RenegotiateSDPPeer commit clobbered by failed JoinPresentation! HasPres=%v stopped=%v VideoCount=%d pending=%d",
					round, ps.HasPresentation, sdpP.presentationStopped.Load(), rs.VideoCount, pendingAfter)
			}

			// Live VP8 RTP must resume flowing cleanly on sdp-alice!
			for i := 0; i < 15; i++ {
				writeVP8(presTr, seq, byte(0xA0+round))
				seq++
				time.Sleep(12 * time.Millisecond)
			}
			time.Sleep(50 * time.Millisecond)
			if pktsAfter := sdpP.videoPackets.Load(); pktsAfter <= pktsBefore {
				t.Fatalf("round %d live presentation track did not resume after commit (before=%d after=%d)", round, pktsBefore, pktsAfter)
			}
		}

		// 3. Double-fail concurrent race: both RenegotiateSDPPeer(HasPresentation: &true, invalid answer in stable state)
		//    AND JoinPresentation(badPionPresSDP) fail concurrently -> quota MUST return to 0 with pendingPresReserves==0!
		if _, err := eng.UpdatePeerMedia(roomID, UpdatePeerMediaRequest{PeerID: "sdp-alice", HasPresentation: &fBool}); err != nil {
			t.Fatalf("reset sdp-alice off: %v", err)
		}
		for round := 0; round < 6; round++ {
			startCh := make(chan struct{})
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-startCh
				_, _ = eng.RenegotiateSDPPeer(context.Background(), roomID, RenegotiateSDPPeerRequest{
					PeerID:          "sdp-alice",
					Type:            "answer",
					SDP:             joinResp.SDP,
					HasPresentation: &tBool,
				})
			}()
			go func() {
				defer wg.Done()
				<-startCh
				_, _ = eng.JoinPresentation(context.Background(), roomID, JoinPresentationRequest{
					PeerID: "sdp-alice",
					Mode:   PeerModeSDP,
					SDP:    badPionPresSDP,
				})
			}()
			close(startCh)
			wg.Wait()

			rs, _ := eng.GetRoom(roomID)
			ps, _ := findParticipant(rs, "sdp-alice")
			sdpP.mu.Lock()
			pending := sdpP.pendingPresReserves
			prevSSRCsLen := len(sdpP.pendingPresPrevSSRCs)
			prevGroupsLen := len(sdpP.pendingPresPrevGroups)
			sdpP.mu.Unlock()
			if ps.HasPresentation || rs.VideoCount != 0 || pending != 0 || prevSSRCsLen != 0 || prevGroupsLen != 0 {
				t.Fatalf("double-fail round %d leaked quota/pending state! HasPres=%v VideoCount=%d pending=%d prevSSRCs=%d prevGroups=%d",
					round, ps.HasPresentation, rs.VideoCount, pending, prevSSRCsLen, prevGroupsLen)
			}
		}
	})

	t.Run("concurrent_renegotiate_pres_false_and_failed_JoinPresentation_commits_off_and_detaches", func(t *testing.T) {
		eng := newTestEngine(t, nil)
		const roomID = "r28-srv05-reneg-pres-false-race"
		if _, err := eng.CreateRoom(CreateRoomRequest{RoomID: roomID}); err != nil {
			t.Fatalf("CreateRoom: %v", err)
		}

		// Join Telegram receiver to observe standbyVideo slot unbinding.
		if _, err := eng.JoinTelegramPeer(context.Background(), roomID, JoinTelegramPeerRequest{
			PeerID:            "tg-recv",
			UserID:            "tg-recv",
			HasVideo:          false,
			OfferIncludeVideo: true,
			Payload:           sampleTGPayload("rpftr", "round28_rpft_rx_pwd_24ch!", 880001, true),
		}); err != nil {
			t.Fatalf("JoinTelegramPeer tg-recv: %v", err)
		}

		pcSDP := newTestClientPC(t)
		presTr, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, "screen-race-false", "fdb-u-sdpfalse-scr")
		if err != nil {
			t.Fatalf("NewTrackLocalStaticRTP: %v", err)
		}
		_, _ = pcSDP.AddTrack(presTr)
		joinResp, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
			PeerID:          "sdp-off",
			UserID:          "sdp-off",
			HasPresentation: true,
			SDP:             makeClientOfferSDP(t, pcSDP),
		})
		if err != nil {
			t.Fatalf("JoinSDPPeer sdp-off: %v", err)
		}
		if err := pcSDP.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: joinResp.SDP}); err != nil {
			t.Fatalf("SetRemoteDescription: %v", err)
		}
		waitForPeerConnected(t, pcSDP, 8*time.Second)

		for seq := uint16(1); seq <= 15; seq++ {
			writeVP8(presTr, seq, 0xB1)
			time.Sleep(12 * time.Millisecond)
		}
		time.Sleep(60 * time.Millisecond)

		r, err := eng.lookupRoom(roomID)
		if err != nil {
			t.Fatalf("lookupRoom: %v", err)
		}
		inspectOff := func() (presPubs int, tgBound int, presGen uint64, hasPres bool, pending int) {
			r.mu.RLock()
			sp := r.peers["sdp-off"]
			tgP := r.peers["tg-recv"]
			r.mu.RUnlock()
			sp.mu.Lock()
			presGen = sp.presentationGen
			hasPres = sp.hasPresentation
			pending = sp.pendingPresReserves
			for _, pub := range sp.published {
				if pub.isPresentation {
					presPubs++
				}
			}
			sp.mu.Unlock()
			tgP.mu.Lock()
			for _, slot := range tgP.standbyVideo {
				slot.mu.Lock()
				if slot.boundPub != nil && slot.boundPub.publisherID == "sdp-off" {
					tgBound++
				}
				slot.mu.Unlock()
			}
			tgP.mu.Unlock()
			return presPubs, tgBound, presGen, hasPres, pending
		}

		pubs0, bound0, gen0, hasPres0, pending0 := inspectOff()
		if !hasPres0 || pubs0 != 1 || bound0 != 1 || pending0 != 0 {
			t.Fatalf("unexpected baseline: hasPres=%v pubs=%d bound=%d pending=%d", hasPres0, pubs0, bound0, pending0)
		}

		// 1. Deterministic check: failed JoinPresentation on an active committed SDP presenter MUST NOT bump presentationGen!
		if _, err := eng.JoinPresentation(context.Background(), roomID, JoinPresentationRequest{
			PeerID: "sdp-off",
			Mode:   PeerModeSDP,
			SDP:    badPionPresSDP,
		}); err == nil {
			t.Fatalf("expected bad SDP JoinPresentation to fail")
		}
		pubs1, bound1, gen1, hasPres1, pending1 := inspectOff()
		if gen1 != gen0 || !hasPres1 || pubs1 != 1 || bound1 != 1 || pending1 != 0 {
			t.Fatalf("failed JoinPresentation on committed presenter mutated presentationGen/state! gen=%d(want %d) hasPres=%v pubs=%d bound=%d pending=%d",
				gen1, gen0, hasPres1, pubs1, bound1, pending1)
		}

		// 2. Concurrent race: RenegotiateSDPPeer(HasPresentation: &false) vs 4 failing JoinPresentation(badPionPresSDP) calls.
		fBool := false
		startCh := make(chan struct{})
		var wg sync.WaitGroup
		var renegErr error
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-startCh
			_, renegErr = eng.RenegotiateSDPPeer(context.Background(), roomID, RenegotiateSDPPeerRequest{
				PeerID:          "sdp-off",
				Type:            "request_offer",
				HasPresentation: &fBool,
			})
		}()
		for k := 0; k < 4; k++ {
			delay := time.Duration(k) * time.Millisecond
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-startCh
				if delay > 0 {
					time.Sleep(delay)
				}
				_, _ = eng.JoinPresentation(context.Background(), roomID, JoinPresentationRequest{
					PeerID: "sdp-off",
					Mode:   PeerModeSDP,
					SDP:    badPionPresSDP,
				})
			}()
		}
		close(startCh)
		wg.Wait()

		if renegErr != nil {
			t.Fatalf("RenegotiateSDPPeer(HasPresentation=false) failed: %v", renegErr)
		}
		rs, _ := eng.GetRoom(roomID)
		ps, _ := findParticipant(rs, "sdp-off")
		pubs2, bound2, _, hasPres2, pending2 := inspectOff()
		r.mu.RLock()
		sp := r.peers["sdp-off"]
		r.mu.RUnlock()
		if ps.HasPresentation || hasPres2 || !sp.presentationStopped.Load() || rs.VideoCount != 0 || pubs2 != 0 || bound2 != 0 || pending2 != 0 {
			t.Fatalf("RenegotiateSDPPeer(HasPresentation=false) invalidated by failed JoinPresentation! HasPres=%v stopped=%v VideoCount=%d pubs=%d bound=%d pending=%d",
				ps.HasPresentation, sp.presentationStopped.Load(), rs.VideoCount, pubs2, bound2, pending2)
		}
	})

	t.Run("concurrent_JoinPresentation_and_agreeing_UpdatePeerMedia_pres_true_commits_cleanly", func(t *testing.T) {
		eng := newTestEngine(t, nil)
		const roomID = "r28-srv05-agreeing-update-media"
		if _, err := eng.CreateRoom(CreateRoomRequest{RoomID: roomID}); err != nil {
			t.Fatalf("CreateRoom: %v", err)
		}

		if _, err := eng.JoinTelegramPeer(context.Background(), roomID, JoinTelegramPeerRequest{
			PeerID:  "tg-agree",
			UserID:  "tg-agree",
			Payload: sampleTGPayload("tgagr", "round28_tgagr_pwd_24char!", 890001, true),
		}); err != nil {
			t.Fatalf("JoinTelegramPeer tg-agree: %v", err)
		}
		if _, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
			PeerID: "sdp-agree",
			UserID: "sdp-agree",
			SDP:    makeMinimalAudioOfferSDP(t, true),
		}); err != nil {
			t.Fatalf("JoinSDPPeer sdp-agree: %v", err)
		}

		r, err := eng.lookupRoom(roomID)
		if err != nil {
			t.Fatalf("lookupRoom: %v", err)
		}
		r.mu.RLock()
		tgP := r.peers["tg-agree"]
		sdpP := r.peers["sdp-agree"]
		r.mu.RUnlock()

		tBool := true
		fBool := false

		// 1. Deterministic white-box verification: agreeing UpdatePeerMedia(HasPresentation: &true) during an
		//    in-flight presentation reservation MUST clear pendingPresReserves & allocate SSRCs WITHOUT bumping presentationGen!
		r.mu.Lock()
		tgP.mu.Lock()
		tgP.setHasPresentationLocked(true)
		tgP.pendingPresReserves = 1
		tgP.presentationSSRCs = nil
		tgP.presentationSSRCGroups = nil
		tgP.presentationStopped.Store(true)
		tgP.presentationGen++
		genBeforeAgree := tgP.presentationGen
		tgP.mu.Unlock()
		r.mu.Unlock()

		if _, err := eng.UpdatePeerMedia(roomID, UpdatePeerMediaRequest{
			PeerID:          "tg-agree",
			HasPresentation: &tBool,
		}); err != nil {
			t.Fatalf("agreeing UpdatePeerMedia(HasPresentation=true): %v", err)
		}
		tgP.mu.Lock()
		genAfterAgree := tgP.presentationGen
		pendingAfterAgree := tgP.pendingPresReserves
		ssrcCountAfterAgree := len(tgP.presentationSSRCs)
		tgP.mu.Unlock()
		if genAfterAgree != genBeforeAgree || pendingAfterAgree != 0 || tgP.presentationStopped.Load() || ssrcCountAfterAgree == 0 {
			t.Fatalf("agreeing UpdatePeerMedia(HasPresentation=true) violated non-bump invariant: gen=%d(want %d) pending=%d stopped=%v ssrcs=%d",
				genAfterAgree, genBeforeAgree, pendingAfterAgree, tgP.presentationStopped.Load(), ssrcCountAfterAgree)
		}

		// Disagreeing UpdatePeerMedia(HasPresentation: &false) MUST still bump presentationGen!
		if _, err := eng.UpdatePeerMedia(roomID, UpdatePeerMediaRequest{
			PeerID:          "tg-agree",
			HasPresentation: &fBool,
		}); err != nil {
			t.Fatalf("disagreeing UpdatePeerMedia(HasPresentation=false): %v", err)
		}
		tgP.mu.Lock()
		genAfterOff := tgP.presentationGen
		tgP.mu.Unlock()
		if genAfterOff <= genAfterAgree {
			t.Fatalf("disagreeing UpdatePeerMedia(HasPresentation=false) failed to bump presentationGen (%d -> %d)", genAfterAgree, genAfterOff)
		}

		// 2. Symmetry check for agreeing UpdatePeerMedia(HasVideo: &true) -> MUST NOT bump videoGen!
		r.mu.Lock()
		sdpP.mu.Lock()
		sdpP.setHasVideoLocked(true)
		sdpP.pendingVideoReserves = 1
		sdpP.videoSSRCs = nil
		sdpP.videoSSRCGroups = nil
		sdpP.videoStopped.Store(true)
		sdpP.videoGen++
		vGenBefore := sdpP.videoGen
		sdpP.mu.Unlock()
		r.mu.Unlock()

		if _, err := eng.UpdatePeerMedia(roomID, UpdatePeerMediaRequest{
			PeerID:   "sdp-agree",
			HasVideo: &tBool,
		}); err != nil {
			t.Fatalf("agreeing UpdatePeerMedia(HasVideo=true): %v", err)
		}
		sdpP.mu.Lock()
		vGenAfter := sdpP.videoGen
		vPendingAfter := sdpP.pendingVideoReserves
		vSSRCsAfter := len(sdpP.videoSSRCs)
		sdpP.mu.Unlock()
		if vGenAfter != vGenBefore || vPendingAfter != 0 || sdpP.videoStopped.Load() || vSSRCsAfter == 0 {
			t.Fatalf("agreeing UpdatePeerMedia(HasVideo=true) violated non-bump invariant: vGen=%d(want %d) pending=%d stopped=%v ssrcs=%d",
				vGenAfter, vGenBefore, vPendingAfter, sdpP.videoStopped.Load(), vSSRCsAfter)
		}
		// Clean up sdp-agree video slot so VideoCount checks below are exact.
		if _, err := eng.UpdatePeerMedia(roomID, UpdatePeerMediaRequest{
			PeerID:   "sdp-agree",
			HasVideo: &fBool,
		}); err != nil {
			t.Fatalf("reset sdp-agree video off: %v", err)
		}
		sdpP.mu.Lock()
		vGenAfterOff := sdpP.videoGen
		sdpP.mu.Unlock()
		if vGenAfterOff <= vGenAfter {
			t.Fatalf("disagreeing UpdatePeerMedia(HasVideo=false) failed to bump videoGen (%d -> %d)", vGenAfter, vGenAfterOff)
		}

		// 3. Live concurrent race across 5 rounds: JoinPresentation racing staggered agreeing UpdatePeerMedia(HasPresentation: &true).
		for round := 0; round < 5; round++ {
			presPayload := sampleTGPayload(fmt.Sprintf("agp%d", round), "round28_agp_tg_pwd_24cha!", uint32(891000+round*100), true)
			startCh := make(chan struct{})
			var wg sync.WaitGroup
			var joinResp *JoinPresentationResponse
			var joinErr error
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-startCh
				joinResp, joinErr = eng.JoinPresentation(context.Background(), roomID, JoinPresentationRequest{
					PeerID:  "tg-agree",
					Mode:    PeerModeTelegram,
					Payload: &presPayload,
				})
			}()
			for k := 0; k < 3; k++ {
				delay := time.Duration(k*2) * time.Millisecond
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-startCh
					if delay > 0 {
						time.Sleep(delay)
					}
					_, _ = eng.UpdatePeerMedia(roomID, UpdatePeerMediaRequest{
						PeerID:          "tg-agree",
						HasPresentation: &tBool,
					})
				}()
			}
			close(startCh)
			wg.Wait()

			if joinErr != nil || joinResp == nil || !joinResp.Active {
				t.Fatalf("round %d agreeing UpdatePeerMedia(HasPresentation=true) aborted JoinPresentation! resp=%+v err=%v",
					round, joinResp, joinErr)
			}
			rs, _ := eng.GetRoom(roomID)
			ps, _ := findParticipant(rs, "tg-agree")
			tgP.mu.Lock()
			presPC := tgP.presentationPC
			pendingRes := tgP.pendingPresReserves
			tgP.mu.Unlock()
			if !ps.HasPresentation || presPC == nil || rs.VideoCount != 1 || pendingRes != 0 {
				t.Fatalf("round %d quota/presPC leak after JoinPresentation + UpdatePeerMedia: HasPres=%v presPCNil=%v VideoCount=%d pending=%d",
					round, ps.HasPresentation, presPC == nil, rs.VideoCount, pendingRes)
			}

			if _, err := eng.LeavePresentation(roomID, "tg-agree"); err != nil {
				t.Fatalf("round %d LeavePresentation: %v", round, err)
			}
			rsAfter, _ := eng.GetRoom(roomID)
			if rsAfter.VideoCount != 0 {
				t.Fatalf("round %d expected VideoCount=0 after LeavePresentation, got %d", round, rsAfter.VideoCount)
			}
		}
	})
}

func TestRound28_SRV08_RenegotiationEventReasonAndWebhookDelivery(t *testing.T) {
	t.Run("webhook_posts_renegotiation_needed_with_secret_and_reason", func(t *testing.T) {
		const secret = "r28-sfu-webhook-test-secret"
		type receivedHook struct {
			secret  string
			payload EventWebhookPayload
		}
		gotCh := make(chan receivedHook, 16)
		hookTS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var p EventWebhookPayload
			_ = json.NewDecoder(r.Body).Decode(&p)
			gotCh <- receivedHook{
				secret:  r.Header.Get(HeaderSFUSecret),
				payload: p,
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}))
		t.Cleanup(hookTS.Close)

		dispatcher := NewEventWebhookDispatcher(context.Background(), EventWebhookConfig{
			URL:          hookTS.URL,
			SharedSecret: secret,
			Timeout:      2 * time.Second,
		})
		t.Cleanup(func() { dispatcher.Close(2 * time.Second) })

		eng := newTestEngine(t, func(cfg *EngineConfig) {
			cfg.OnPeerEvent = func(ev PeerEvent) {
				dispatcher.Dispatch(ev)
			}
		})
		const roomID = "r28-srv08-hook"
		if _, err := eng.CreateRoom(CreateRoomRequest{RoomID: roomID}); err != nil {
			t.Fatalf("CreateRoom: %v", err)
		}

		// Web A receiver joins audio-only (so incoming video triggers dynamic AddTrack -> renegotiation_needed reason=track_added).
		pcRecv := newTestClientPC(t)
		_, _ = pcRecv.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly})
		recvResp, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
			PeerID: "web-sub",
			UserID: "web-sub",
			SDP:    makeClientOfferSDP(t, pcRecv),
		})
		if err != nil {
			t.Fatalf("JoinSDPPeer web-sub: %v", err)
		}
		_ = pcRecv.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: recvResp.SDP})

		// Live publisher joins and sends VP8 RTP.
		pcPub := newTestClientPC(t)
		vidTr, _ := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, "hook-cam", "hook-cam")
		_, _ = pcPub.AddTrack(vidTr)
		pubResp, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
			PeerID:   "pub-hook",
			UserID:   "pub-hook",
			HasVideo: true,
			SDP:      makeClientOfferSDP(t, pcPub),
		})
		if err != nil {
			t.Fatalf("JoinSDPPeer pub-hook: %v", err)
		}
		_ = pcPub.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: pubResp.SDP})
		waitForPeerConnected(t, pcPub, 8*time.Second)

		for seq := uint16(1); seq <= 15; seq++ {
			_ = vidTr.WriteRTP(&rtp.Packet{
				Header:  rtp.Header{Version: 2, Marker: true, PayloadType: 100, SequenceNumber: seq, Timestamp: uint32(seq) * 3000},
				Payload: []byte{0x10, 0x00, 0x9D, 0x01, 0x2A, byte(seq)},
			})
			time.Sleep(15 * time.Millisecond)
		}

		var gotAdded receivedHook
		select {
		case gotAdded = <-gotCh:
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for track_added renegotiation_needed webhook")
		}
		if gotAdded.secret != secret {
			t.Fatalf("expected X-SFU-Secret=%q, got %q", secret, gotAdded.secret)
		}
		if gotAdded.payload.Event != "renegotiation_needed" || gotAdded.payload.RoomID != roomID || gotAdded.payload.PeerID != "web-sub" || gotAdded.payload.Reason == "" {
			t.Fatalf("unexpected webhook payload: %+v", gotAdded.payload)
		}

		// Turn video off -> expect track_removed webhook too.
		fBool := false
		if _, err := eng.UpdatePeerMedia(roomID, UpdatePeerMediaRequest{PeerID: "pub-hook", HasVideo: &fBool}); err != nil {
			t.Fatalf("UpdatePeerMedia off: %v", err)
		}
		deadline := time.Now().Add(3 * time.Second)
		gotRemoved := false
		for time.Now().Before(deadline) {
			select {
			case h := <-gotCh:
				if h.secret == secret && h.payload.Event == "renegotiation_needed" && h.payload.PeerID == "web-sub" && h.payload.Reason == "track_removed" {
					gotRemoved = true
				}
			case <-time.After(50 * time.Millisecond):
			}
			if gotRemoved {
				break
			}
		}
		if !gotRemoved {
			t.Fatalf("expected renegotiation_needed webhook with reason=track_removed")
		}
	})

	t.Run("webhook_dispatcher_nonblocking_on_slow_or_error_endpoint", func(t *testing.T) {
		var hits atomic.Int32
		blockCh := make(chan struct{})
		slowTS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := hits.Add(1)
			if n == 1 {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			select {
			case <-blockCh:
			case <-r.Context().Done():
			}
		}))
		t.Cleanup(func() {
			close(blockCh)
			slowTS.Close()
		})

		d := NewEventWebhookDispatcher(context.Background(), EventWebhookConfig{
			URL:            slowTS.URL,
			SharedSecret:   "sec",
			Timeout:        120 * time.Millisecond,
			MaxConcurrency: 2,
		})
		start := time.Now()
		for i := 0; i < 6; i++ {
			d.Dispatch(PeerEvent{
				Type:   "renegotiation_needed",
				RoomID: "rm",
				PeerID: fmt.Sprintf("p%d", i),
				Reason: "track_added",
			})
		}
		if elapsed := time.Since(start); elapsed > 50*time.Millisecond {
			t.Fatalf("Dispatch blocked caller for %v", elapsed)
		}
		// Unforwarded event types must return false without sending.
		if d.Dispatch(PeerEvent{Type: "speaking", RoomID: "rm", PeerID: "p1"}) {
			t.Fatalf("speaking event must not be forwarded to webhook")
		}
		d.Close(300 * time.Millisecond)
		if hits.Load() == 0 {
			t.Fatalf("expected at least 1 webhook HTTP attempt")
		}
	})
}

func TestRound28_SRV04_ConcurrentJoinSupersededNeverReturnsInternalError(t *testing.T) {
	t.Run("concurrent_join_telegram_same_peer_never_returns_internal_error", func(t *testing.T) {
		eng := newTestEngine(t, nil)
		const roomID = "r28-srv04-tg-race"
		if _, err := eng.CreateRoom(CreateRoomRequest{RoomID: roomID}); err != nil {
			t.Fatalf("CreateRoom: %v", err)
		}

		// Track every peer pointer created so we can verify 0 leaked PeerConnections.
		var seenMu sync.Mutex
		seenPeers := make(map[*peer]struct{})
		recordCurrentPeer := func() {
			r, err := eng.lookupRoom(roomID)
			if err != nil {
				return
			}
			r.mu.RLock()
			cur := r.peers["peer_race_srv04"]
			r.mu.RUnlock()
			if cur != nil {
				seenMu.Lock()
				seenPeers[cur] = struct{}{}
				seenMu.Unlock()
			}
		}

		const waves = 6
		const concurrency = 6
		for wave := 0; wave < waves; wave++ {
			startCh := make(chan struct{})
			var wg sync.WaitGroup
			errs := make([]error, concurrency)
			for i := 0; i < concurrency; i++ {
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					<-startCh
					_, err := eng.JoinTelegramPeer(context.Background(), roomID, JoinTelegramPeerRequest{
						PeerID:            "peer_race_srv04",
						UserID:            "u_race",
						Muted:             false,
						HasVideo:          false,
						OfferIncludeVideo: true,
						Payload: sampleTGPayload(
							fmt.Sprintf("rc%d%d", wave, idx),
							fmt.Sprintf("racepwd_%d_%d_0123456789abc", wave, idx),
							uint32(15000+wave*100+idx),
							false,
						),
					})
					errs[idx] = err
					recordCurrentPeer()
				}(i)
			}
			close(startCh)
			wg.Wait()

			okCount := 0
			for idx, err := range errs {
				if err == nil {
					okCount++
					continue
				}
				if !errors.Is(err, ErrPeerNotFound) {
					t.Fatalf("wave %d worker %d returned unexpected non-ErrPeerNotFound error: %v", wave, idx, err)
				}
			}
			if okCount < 1 {
				t.Fatalf("wave %d expected at least 1 successful JoinTelegramPeer, got 0 (errs=%v)", wave, errs)
			}

			rs, err := eng.GetRoom(roomID)
			if err != nil {
				t.Fatalf("wave %d GetRoom: %v", wave, err)
			}
			if rs.ParticipantCount != 1 || len(rs.Participants) != 1 || rs.Participants[0].PeerID != "peer_race_srv04" {
				t.Fatalf("wave %d expected exact 1 survivor peer_race_srv04, got count=%d participants=%+v", wave, rs.ParticipantCount, rs.Participants)
			}
		}

		// Verify survivor peer is healthy & open, and every superseded peer is closed with nil pc.
		r, err := eng.lookupRoom(roomID)
		if err != nil {
			t.Fatalf("lookupRoom: %v", err)
		}
		r.mu.RLock()
		survivor := r.peers["peer_race_srv04"]
		r.mu.RUnlock()
		if survivor == nil {
			t.Fatalf("expected non-nil survivor peer")
		}
		survivor.mu.Lock()
		survClosed := survivor.closed
		survPC := survivor.pc
		survivor.mu.Unlock()
		if survClosed || survPC == nil || survPC.ConnectionState() == webrtc.PeerConnectionStateClosed {
			t.Fatalf("expected healthy open survivor PC, got closed=%v pcNil=%v", survClosed, survPC == nil)
		}

		seenMu.Lock()
		for p := range seenPeers {
			if p == survivor {
				continue
			}
			p.mu.Lock()
			c := p.closed
			pc := p.pc
			p.mu.Unlock()
			if !c || pc != nil {
				seenMu.Unlock()
				t.Fatalf("leaked superseded peer connection: closed=%v pcNil=%v", c, pc == nil)
			}
		}
		seenMu.Unlock()

		if _, err := eng.DeleteRoom(roomID); err != nil {
			t.Fatalf("DeleteRoom: %v", err)
		}
		if h := eng.Health(); h.Rooms != 0 || h.Peers != 0 {
			t.Fatalf("expected clean engine rooms=0 peers=0 after DeleteRoom, got %+v", h)
		}
	})

	t.Run("concurrent_join_sdp_same_peer_never_returns_internal_error", func(t *testing.T) {
		eng := newTestEngine(t, nil)
		const roomID = "r28-srv04-sdp-race"
		if _, err := eng.CreateRoom(CreateRoomRequest{RoomID: roomID}); err != nil {
			t.Fatalf("CreateRoom: %v", err)
		}

		const concurrency = 6
		offers := make([]string, concurrency)
		for i := 0; i < concurrency; i++ {
			offers[i] = makeMinimalAudioOfferSDP(t, true)
		}

		for wave := 0; wave < 4; wave++ {
			startCh := make(chan struct{})
			var wg sync.WaitGroup
			errs := make([]error, concurrency)
			for i := 0; i < concurrency; i++ {
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					<-startCh
					_, err := eng.JoinSDPPeer(context.Background(), roomID, JoinSDPPeerRequest{
						PeerID: "web_race_srv04",
						UserID: "u_web_race",
						SDP:    offers[idx],
					})
					errs[idx] = err
				}(i)
			}
			close(startCh)
			wg.Wait()

			okCount := 0
			for idx, err := range errs {
				if err == nil {
					okCount++
					continue
				}
				if !errors.Is(err, ErrPeerNotFound) {
					t.Fatalf("wave %d worker %d JoinSDPPeer returned unexpected error: %v", wave, idx, err)
				}
			}
			if okCount < 1 {
				t.Fatalf("wave %d expected at least 1 successful JoinSDPPeer, got 0 (errs=%v)", wave, errs)
			}
			rs, err := eng.GetRoom(roomID)
			if err != nil {
				t.Fatalf("wave %d GetRoom: %v", wave, err)
			}
			if rs.ParticipantCount != 1 || len(rs.Participants) != 1 || rs.Participants[0].PeerID != "web_race_srv04" {
				t.Fatalf("wave %d expected exact 1 survivor web_race_srv04, got %+v", wave, rs)
			}
		}

		if _, err := eng.DeleteRoom(roomID); err != nil {
			t.Fatalf("DeleteRoom: %v", err)
		}
		if h := eng.Health(); h.Rooms != 0 || h.Peers != 0 {
			t.Fatalf("expected clean engine rooms=0 peers=0 after DeleteRoom, got %+v", h)
		}
	})

	t.Run("http_control_plane_concurrent_join_tg_never_returns_500", func(t *testing.T) {
		eng := newTestEngine(t, nil)
		const secret = "r28-srv04-http-secret"
		const roomID = "r28-srv04-http-race"
		if _, err := eng.CreateRoom(CreateRoomRequest{RoomID: roomID}); err != nil {
			t.Fatalf("CreateRoom: %v", err)
		}
		ts := httptest.NewServer(NewHTTPServer(eng, HTTPServerConfig{SharedSecret: secret}).Handler())
		t.Cleanup(ts.Close)

		const waves = 5
		const concurrency = 4
		for wave := 0; wave < waves; wave++ {
			startCh := make(chan struct{})
			var wg sync.WaitGroup
			type httpRes struct {
				status int
				body   string
				err    error
			}
			results := make([]httpRes, concurrency)
			for i := 0; i < concurrency; i++ {
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					payload := JoinTelegramPeerRequest{
						PeerID:            "peer_race_srv04",
						UserID:            "u_race",
						OfferIncludeVideo: true,
						Payload: sampleTGPayload(
							fmt.Sprintf("hr%d%d", wave, idx),
							fmt.Sprintf("http_race_%d_%d_0123456789a", wave, idx),
							uint32(25000+wave*100+idx),
							false,
						),
					}
					raw, _ := json.Marshal(payload)
					<-startCh
					req, reqErr := http.NewRequest(http.MethodPost, ts.URL+"/internal/rooms/"+roomID+"/join-tg", strings.NewReader(string(raw)))
					if reqErr != nil {
						results[idx] = httpRes{err: reqErr}
						return
					}
					req.Header.Set("Content-Type", "application/json")
					req.Header.Set(HeaderSFUSecret, secret)
					resp, doErr := ts.Client().Do(req)
					if doErr != nil {
						results[idx] = httpRes{err: doErr}
						return
					}
					defer resp.Body.Close()
					var m map[string]any
					_ = json.NewDecoder(resp.Body).Decode(&m)
					b, _ := json.Marshal(m)
					results[idx] = httpRes{status: resp.StatusCode, body: string(b)}
				}(i)
			}
			close(startCh)
			wg.Wait()

			okCount := 0
			for idx, res := range results {
				if res.err != nil {
					t.Fatalf("wave %d worker %d HTTP error: %v", wave, idx, res.err)
				}
				if res.status == http.StatusOK {
					okCount++
					continue
				}
				if res.status != http.StatusNotFound || !strings.Contains(res.body, ErrCodePeerNotFound) {
					t.Fatalf("wave %d worker %d returned unexpected status=%d body=%s (MUST be 200 or 404 PEER_NOT_FOUND, never 500 INTERNAL_ERROR)", wave, idx, res.status, res.body)
				}
			}
			if okCount < 1 {
				t.Fatalf("wave %d expected >=1 HTTP 200 survivor, got 0 (%+v)", wave, results)
			}

			rs, err := eng.GetRoom(roomID)
			if err != nil {
				t.Fatalf("wave %d GetRoom: %v", wave, err)
			}
			if rs.ParticipantCount != 1 || len(rs.Participants) != 1 || rs.Participants[0].PeerID != "peer_race_srv04" {
				t.Fatalf("wave %d expected exact 1 survivor peer_race_srv04, got %+v", wave, rs)
			}
		}

		if _, err := eng.DeleteRoom(roomID); err != nil {
			t.Fatalf("DeleteRoom: %v", err)
		}
		if h := eng.Health(); h.Rooms != 0 || h.Peers != 0 {
			t.Fatalf("expected clean engine rooms=0 peers=0 after DeleteRoom, got %+v", h)
		}
	})
}

