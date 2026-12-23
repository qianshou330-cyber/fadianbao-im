package sfu

import (
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/pion/sdp/v3"
	"github.com/pion/webrtc/v4"
)

// TelegramSDPOptions customizes Telegram GroupJoinPayload -> Offer SDP translation.
type TelegramSDPOptions struct {
	// IncludeVideo forces a video m-line even when payload has no ssrc-groups yet.
	IncludeVideo bool
	// Presentation indicates this join is for a screen-share/presentation stream.
	Presentation bool
	// SessionID optionally overrides the SDP origin session ID (defaults to UnixNano).
	SessionID uint64
	// AudioRecvSlots overrides pre-allocated audio receive m-lines (0 uses DefaultTelegramAudioRecvSlots, or 1 for Presentation).
	AudioRecvSlots int
	// VideoRecvSlots overrides pre-allocated video receive m-lines when IncludeVideo is true (0 uses DefaultTelegramVideoRecvSlots, or 1 for Presentation).
	VideoRecvSlots int
}

func containsSDPControlChars(s string) bool {
	return strings.ContainsAny(s, "\r\n\x00")
}

func normalizeSetup(setup string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(setup))
	if s == "" {
		return "actpass", nil
	}
	switch s {
	case "active", "passive", "actpass":
		return s, nil
	default:
		return "", wrapSFUError(ErrInvalidPayload, "unsupported DTLS setup %q", setup)
	}
}

func collectPayloadSSRCGroups(payload GroupJoinPayload) []TGSSRCGroup {
	var groups []TGSSRCGroup
	seen := make(map[string]struct{})
	addGroup := func(g TGSSRCGroup) {
		sem := strings.ToUpper(strings.TrimSpace(g.Semantics))
		if sem == "" || len(g.Sources) == 0 || containsSDPControlChars(sem) {
			return
		}
		var parts []string
		validSources := make([]uint32, 0, len(g.Sources))
		for _, src := range g.Sources {
			if src == 0 {
				continue
			}
			validSources = append(validSources, src)
			parts = append(parts, strconv.FormatUint(uint64(src), 10))
		}
		if len(validSources) == 0 {
			return
		}
		key := sem + ":" + strings.Join(parts, ",")
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		groups = append(groups, TGSSRCGroup{
			Semantics: sem,
			Sources:   validSources,
		})
	}
	for _, g := range payload.SSRCGroups {
		addGroup(g)
	}
	if payload.Video != nil {
		for _, g := range payload.Video.SSRCGroups {
			addGroup(g)
		}
	}
	return groups
}

func extractAudioSSRC(payload GroupJoinPayload) uint32 {
	if payload.SSRC != 0 {
		return payload.SSRC
	}
	if payload.Audio != nil && payload.Audio.SSRC != 0 {
		return payload.Audio.SSRC
	}
	return 0
}

func extractVideoSSRCGroups(payload GroupJoinPayload) []TGSSRCGroup {
	audioSSRC := extractAudioSSRC(payload)
	rawGroups := collectPayloadSSRCGroups(payload)
	if len(rawGroups) == 0 {
		return nil
	}
	out := make([]TGSSRCGroup, 0, len(rawGroups))
	for _, g := range rawGroups {
		filtered := make([]uint32, 0, len(g.Sources))
		for _, src := range g.Sources {
			if src == 0 || src == audioSSRC {
				continue
			}
			filtered = append(filtered, src)
		}
		if len(filtered) == 0 {
			continue
		}
		out = append(out, TGSSRCGroup{
			Semantics: g.Semantics,
			Sources:   filtered,
		})
	}
	return out
}

func extractVideoSSRCs(payload GroupJoinPayload) []uint32 {
	groups := extractVideoSSRCGroups(payload)
	seen := make(map[uint32]struct{})
	var out []uint32
	for _, g := range groups {
		for _, src := range g.Sources {
			if _, ok := seen[src]; ok {
				continue
			}
			seen[src] = struct{}{}
			out = append(out, src)
		}
	}
	return out
}

// extractPresentationSSRCGroups extracts real screen-share video SSRC groups & flat SSRCs,
// excluding mainAudioSSRC (the peer's main voice SSRC) while preserving primary presentation
// video SSRCs even when a client repeats the primary video SSRC in payload.SSRC.
func extractPresentationSSRCGroups(payload GroupJoinPayload, mainAudioSSRC uint32) ([]TGSSRCGroup, []uint32) {
	rawGroups := collectPayloadSSRCGroups(payload)
	var groups []TGSSRCGroup
	var ssrcs []uint32
	seen := make(map[uint32]struct{})
	for _, g := range rawGroups {
		filtered := make([]uint32, 0, len(g.Sources))
		for _, src := range g.Sources {
			if src == 0 || (mainAudioSSRC != 0 && src == mainAudioSSRC) {
				continue
			}
			filtered = append(filtered, src)
			if _, ok := seen[src]; !ok {
				seen[src] = struct{}{}
				ssrcs = append(ssrcs, src)
			}
		}
		if len(filtered) > 0 {
			groups = append(groups, TGSSRCGroup{
				Semantics: g.Semantics,
				Sources:   filtered,
			})
		}
	}
	return groups, ssrcs
}

func containsSSRC(list []uint32, target uint32) bool {
	if target == 0 {
		return false
	}
	for _, v := range list {
		if v == target {
			return true
		}
	}
	return false
}

// selectUnifiedPlanVideoSSRCs picks the primary media SSRC plus any associated FID/FEC-FR repair SSRCs
// so a single Unified Plan m=video section declares exactly one track while preserving SIM groups.
func selectUnifiedPlanVideoSSRCs(groups []TGSSRCGroup, allVideoSSRCs []uint32) []uint32 {
	if len(allVideoSSRCs) == 0 {
		return nil
	}
	repairSet := make(map[uint32]uint32) // repairSSRC -> baseSSRC
	for _, g := range groups {
		if (g.Semantics == "FID" || g.Semantics == "FEC-FR") && len(g.Sources) >= 2 {
			repairSet[g.Sources[1]] = g.Sources[0]
		}
	}

	// Choose the first non-repair SSRC as the primary Unified Plan video SSRC.
	var primary uint32
	for _, src := range allVideoSSRCs {
		if _, isRepair := repairSet[src]; !isRepair {
			primary = src
			break
		}
	}
	if primary == 0 {
		primary = allVideoSSRCs[0]
	}

	selected := []uint32{primary}
	seen := map[uint32]struct{}{primary: {}}
	for _, g := range groups {
		if (g.Semantics == "FID" || g.Semantics == "FEC-FR") && len(g.Sources) >= 2 && g.Sources[0] == primary {
			rep := g.Sources[1]
			if _, ok := seen[rep]; !ok && rep != 0 {
				seen[rep] = struct{}{}
				selected = append(selected, rep)
			}
		}
	}
	return selected
}

// TelegramJoinPayloadToOfferSDP converts an incoming Telegram tgcalls GroupJoinPayload JSON
// into a valid RFC 4566 WebRTC Offer SDP suitable for Pion PeerConnection.SetRemoteDescription.
func TelegramJoinPayloadToOfferSDP(payload GroupJoinPayload, opts TelegramSDPOptions) (string, error) {
	ufrag := strings.TrimSpace(payload.Ufrag)
	pwd := strings.TrimSpace(payload.Pwd)
	if ufrag == "" || pwd == "" {
		return "", wrapSFUError(ErrInvalidPayload, "telegram join payload requires non-empty ufrag and pwd")
	}
	if containsSDPControlChars(ufrag) || containsSDPControlChars(pwd) {
		return "", wrapSFUError(ErrInvalidPayload, "telegram join payload ICE credentials contain invalid characters")
	}
	if len(payload.Fingerprints) == 0 {
		return "", wrapSFUError(ErrInvalidPayload, "telegram join payload requires at least one DTLS fingerprint")
	}

	setup, err := normalizeSetup(payload.Fingerprints[0].Setup)
	if err != nil {
		return "", err
	}

	fps := make([]TGFingerprint, 0, len(payload.Fingerprints))
	for _, fp := range payload.Fingerprints {
		h := strings.ToLower(strings.TrimSpace(fp.Hash))
		v := strings.TrimSpace(fp.Fingerprint)
		if h == "" || v == "" {
			return "", wrapSFUError(ErrInvalidPayload, "telegram join payload fingerprint missing hash or value")
		}
		if containsSDPControlChars(h) || containsSDPControlChars(v) {
			return "", wrapSFUError(ErrInvalidPayload, "telegram join payload fingerprint contains invalid characters")
		}
		fps = append(fps, TGFingerprint{Hash: h, Setup: setup, Fingerprint: v})
	}

	audioSSRC := extractAudioSSRC(payload)
	var ssrcGroups []TGSSRCGroup
	var videoSSRCs []uint32
	if opts.Presentation {
		ssrcGroups, videoSSRCs = extractPresentationSSRCGroups(payload, 0)
		// Avoid duplicating the same SSRC across m=audio and m=video in BUNDLE when a presentation
		// payload echoes the primary video SSRC in top-level payload.SSRC.
		if containsSSRC(videoSSRCs, audioSSRC) {
			audioSSRC = 0
		}
	} else {
		ssrcGroups = extractVideoSSRCGroups(payload)
		videoSSRCs = extractVideoSSRCs(payload)
	}
	includeVideo := opts.IncludeVideo || opts.Presentation || len(ssrcGroups) > 0 || len(collectPayloadSSRCGroups(payload)) > 0 || payload.Video != nil

	audioSlots := opts.AudioRecvSlots
	if audioSlots <= 0 {
		if opts.Presentation {
			audioSlots = 1
		} else {
			audioSlots = DefaultTelegramAudioRecvSlots
		}
	}
	videoSlots := opts.VideoRecvSlots
	if !includeVideo {
		videoSlots = 0
	} else if videoSlots <= 0 {
		if opts.Presentation {
			videoSlots = 1
		} else {
			videoSlots = DefaultTelegramVideoRecvSlots
		}
	}

	sessID := opts.SessionID
	if sessID == 0 {
		sessID = uint64(time.Now().UnixNano())
	}

	cname := fmt.Sprintf("tg-%d", audioSSRC)
	if audioSSRC == 0 {
		cname = fmt.Sprintf("tg-%d", sessID%1_000_000_000)
	}
	streamID := "tg-stream-" + cname
	if opts.Presentation {
		streamID = "tg-screen-" + cname
	}

	totalMids := audioSlots + videoSlots
	bundleMids := make([]string, 0, totalMids)
	for i := 0; i < totalMids; i++ {
		bundleMids = append(bundleMids, strconv.Itoa(i))
	}

	var b strings.Builder
	writeLine := func(line string) {
		b.WriteString(line)
		b.WriteString("\r\n")
	}

	writeCommonTransport := func(mid int) {
		writeLine("c=IN IP4 0.0.0.0")
		writeLine("a=rtcp:9 IN IP4 0.0.0.0")
		writeLine("a=ice-ufrag:" + ufrag)
		writeLine("a=ice-pwd:" + pwd)
		writeLine("a=ice-options:trickle")
		for _, fp := range fps {
			writeLine(fmt.Sprintf("a=fingerprint:%s %s", fp.Hash, fp.Fingerprint))
		}
		writeLine("a=setup:" + setup)
		writeLine(fmt.Sprintf("a=mid:%d", mid))
	}

	writeAudioCodecAttrs := func() {
		writeLine("a=extmap:1 " + sdp.AudioLevelURI)
		writeLine("a=extmap:3 " + sdp.TransportCCURI)
		writeLine("a=rtcp-mux")
		writeLine("a=rtpmap:111 opus/48000/2")
		writeLine("a=rtcp-fb:111 transport-cc")
		writeLine("a=fmtp:111 minptime=10;useinbandfec=1")
	}

	// Official tgcalls pinned video PT table:
	//   100 VP8/90000   + 101 rtx (apt=100)
	//   102 VP9/90000   + 103 rtx (apt=102)
	//   104 H264 42e01f + 105 rtx (apt=104)
	//   106 H264 42001f + 107 rtx (apt=106) (Safari/mobile fallback)
	writeVideoCodecAttrs := func() {
		writeLine("a=extmap:2 " + sdp.ABSSendTimeURI)
		writeLine("a=extmap:3 " + sdp.TransportCCURI)
		writeLine("a=extmap:4 urn:3gpp:video-orientation")
		writeLine("a=rtcp-mux")
		writeLine("a=rtcp-rsize")
		writeLine("a=rtpmap:100 VP8/90000")
		writeLine("a=rtcp-fb:100 goog-remb")
		writeLine("a=rtcp-fb:100 transport-cc")
		writeLine("a=rtcp-fb:100 ccm fir")
		writeLine("a=rtcp-fb:100 nack")
		writeLine("a=rtcp-fb:100 nack pli")
		writeLine("a=rtpmap:101 rtx/90000")
		writeLine("a=fmtp:101 apt=100")
		writeLine("a=rtpmap:102 VP9/90000")
		writeLine("a=rtcp-fb:102 goog-remb")
		writeLine("a=rtcp-fb:102 transport-cc")
		writeLine("a=rtcp-fb:102 ccm fir")
		writeLine("a=rtcp-fb:102 nack")
		writeLine("a=rtcp-fb:102 nack pli")
		writeLine("a=fmtp:102 profile-id=0")
		writeLine("a=rtpmap:103 rtx/90000")
		writeLine("a=fmtp:103 apt=102")
		writeLine("a=rtpmap:104 H264/90000")
		writeLine("a=rtcp-fb:104 goog-remb")
		writeLine("a=rtcp-fb:104 transport-cc")
		writeLine("a=rtcp-fb:104 ccm fir")
		writeLine("a=rtcp-fb:104 nack")
		writeLine("a=rtcp-fb:104 nack pli")
		writeLine("a=fmtp:104 level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f")
		writeLine("a=rtpmap:105 rtx/90000")
		writeLine("a=fmtp:105 apt=104")
		writeLine("a=rtpmap:106 H264/90000")
		writeLine("a=rtcp-fb:106 goog-remb")
		writeLine("a=rtcp-fb:106 transport-cc")
		writeLine("a=rtcp-fb:106 ccm fir")
		writeLine("a=rtcp-fb:106 nack")
		writeLine("a=rtcp-fb:106 nack pli")
		writeLine("a=fmtp:106 level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42001f")
		writeLine("a=rtpmap:107 rtx/90000")
		writeLine("a=fmtp:107 apt=106")
	}

	// Session description
	writeLine("v=0")
	writeLine(fmt.Sprintf("o=- %d 2 IN IP4 127.0.0.1", sessID))
	writeLine("s=-")
	writeLine("t=0 0")
	writeLine("a=group:BUNDLE " + strings.Join(bundleMids, " "))
	writeLine("a=msid-semantic: WMS *")

	nextMid := 0

	// Primary Media section 0: Audio (Opus 111 / 48000/2, sendrecv)
	writeLine("m=audio 9 UDP/TLS/RTP/SAVPF 111")
	writeCommonTransport(nextMid)
	nextMid++
	writeLine("a=sendrecv")
	writeAudioCodecAttrs()
	if audioSSRC != 0 {
		writeLine(fmt.Sprintf("a=ssrc:%d cname:%s", audioSSRC, cname))
		writeLine(fmt.Sprintf("a=ssrc:%d msid:%s tg-audio-%d", audioSSRC, streamID, audioSSRC))
		writeLine(fmt.Sprintf("a=ssrc:%d mslabel:%s", audioSSRC, streamID))
		writeLine(fmt.Sprintf("a=ssrc:%d label:tg-audio-%d", audioSSRC, audioSSRC))
	}

	// Primary Media section 1 (when video negotiated): Video / Presentation (pinned tgcalls PT table, sendrecv)
	if includeVideo {
		writeLine("m=video 9 UDP/TLS/RTP/SAVPF 100 101 102 103 104 105 106 107")
		writeCommonTransport(nextMid)
		nextMid++
		writeLine("a=sendrecv")
		writeVideoCodecAttrs()

		for _, g := range ssrcGroups {
			parts := make([]string, 0, len(g.Sources))
			for _, src := range g.Sources {
				parts = append(parts, strconv.FormatUint(uint64(src), 10))
			}
			writeLine(fmt.Sprintf("a=ssrc-group:%s %s", g.Semantics, strings.Join(parts, " ")))
		}
		trackID := "tg-video"
		if opts.Presentation {
			trackID = "tg-presentation"
		}
		writeLine(fmt.Sprintf("a=msid:%s %s", streamID, trackID))

		// Unified Plan allows a single primary media SSRC (plus its FID/FEC-FR repair SSRCs)
		// per m=video section; additional simulcast layers are declared via ssrc-group:SIM above.
		for _, vssrc := range selectUnifiedPlanVideoSSRCs(ssrcGroups, videoSSRCs) {
			writeLine(fmt.Sprintf("a=ssrc:%d cname:%s", vssrc, cname))
			writeLine(fmt.Sprintf("a=ssrc:%d msid:%s %s", vssrc, streamID, trackID))
		}
	}

	// Pre-allocated independent recvonly audio slots so multiple concurrent speakers never collide on one Opus stream.
	for i := 1; i < audioSlots; i++ {
		writeLine("m=audio 9 UDP/TLS/RTP/SAVPF 111")
		writeCommonTransport(nextMid)
		nextMid++
		writeLine("a=recvonly")
		writeAudioCodecAttrs()
	}

	// Pre-allocated independent recvonly video/presentation slots (up to maxVideo=9 concurrent video streams).
	for i := 1; i < videoSlots; i++ {
		writeLine("m=video 9 UDP/TLS/RTP/SAVPF 100 101 102 103 104 105 106 107")
		writeCommonTransport(nextMid)
		nextMid++
		writeLine("a=recvonly")
		writeVideoCodecAttrs()
	}

	rawSDP := b.String()
	var parsed sdp.SessionDescription
	if err := parsed.UnmarshalString(rawSDP); err != nil {
		return "", wrapSFUError(ErrInvalidPayload, "generated offer SDP failed validation: %v", err)
	}
	return rawSDP, nil
}

// AnswerSDPToTelegramJoinResponse converts Pion's Answer SDP plus the SFU's single-port
// ICE-Lite UDP/TCP mux endpoints into an official Telegram tgcalls GroupJoinResponsePayload.
// Optional videoEndpoint (e.g. "v_<peerID>" or "p_<peerID>") populates resp.Video.Endpoint when video is negotiated.
func AnswerSDPToTelegramJoinResponse(answerSDP, publicIP string, udpPort, tcpPort int, videoEndpoint ...string) (GroupJoinResponsePayload, error) {
	var parsed sdp.SessionDescription
	if err := parsed.UnmarshalString(answerSDP); err != nil {
		return GroupJoinResponsePayload{}, wrapSFUError(ErrInvalidPayload, "invalid answer SDP: %v", err)
	}

	ufrag, _ := parsed.Attribute("ice-ufrag")
	pwd, _ := parsed.Attribute("ice-pwd")
	setup, _ := parsed.Attribute("setup")
	var fingerprints []TGFingerprint
	var fallbackIP string

	collectFP := func(attrs []sdp.Attribute) {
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
			case "setup":
				if setup == "" {
					setup = a.Value
				}
			case "fingerprint":
				parts := strings.Fields(a.Value)
				if len(parts) >= 2 {
					fingerprints = append(fingerprints, TGFingerprint{
						Hash:        strings.ToLower(parts[0]),
						Fingerprint: parts[1],
					})
				}
			case "candidate":
				if fallbackIP == "" {
					// candidate:<foundation> <component> <protocol> <priority> <ip> <port> typ <type> ...
					fields := strings.Fields(a.Value)
					if len(fields) >= 5 {
						ip := net.ParseIP(fields[4])
						if ip != nil && ip.To4() != nil {
							fallbackIP = fields[4]
						}
					}
				}
			}
		}
	}

	collectFP(parsed.Attributes)
	for _, md := range parsed.MediaDescriptions {
		if len(fingerprints) == 0 || ufrag == "" || pwd == "" || setup == "" || fallbackIP == "" {
			prevFPCount := len(fingerprints)
			collectFP(md.Attributes)
			// Deduplicate identical fingerprints across BUNDLE media sections.
			if prevFPCount > 0 && len(fingerprints) > prevFPCount {
				fingerprints = fingerprints[:prevFPCount]
			}
		}
	}

	if ufrag == "" || pwd == "" {
		return GroupJoinResponsePayload{}, wrapSFUError(ErrInvalidPayload, "answer SDP missing ice-ufrag or ice-pwd")
	}
	if len(fingerprints) == 0 {
		return GroupJoinResponsePayload{}, wrapSFUError(ErrInvalidPayload, "answer SDP missing DTLS fingerprint")
	}
	if setup == "" {
		setup = "passive"
	}
	for i := range fingerprints {
		fingerprints[i].Setup = setup
	}

	candIP := strings.TrimSpace(publicIP)
	if candIP == "" {
		candIP = fallbackIP
	}
	if candIP == "" {
		candIP = "127.0.0.1"
	}

	candidates := make([]TGICECandidate, 0, 2)
	if udpPort > 0 {
		candidates = append(candidates, TGICECandidate{
			Port:       strconv.Itoa(udpPort),
			Protocol:   "udp",
			Network:    "1",
			Generation: "0",
			ID:         "1",
			Component:  "1",
			Foundation: "1",
			Priority:   "2130706431",
			IP:         candIP,
			Type:       "host",
		})
	}
	if tcpPort > 0 {
		candidates = append(candidates, TGICECandidate{
			Port:       strconv.Itoa(tcpPort),
			Protocol:   "tcp",
			Network:    "1",
			Generation: "0",
			ID:         "2",
			Component:  "1",
			Foundation: "2",
			Priority:   "1518280447",
			IP:         candIP,
			Type:       "host",
			TCPType:    "passive",
		})
	}

	resp := GroupJoinResponsePayload{
		Transport: TGTransportDescription{
			Ufrag:        ufrag,
			Pwd:          pwd,
			Fingerprints: fingerprints,
			Candidates:   candidates,
			RTCPMux:      true,
		},
	}

	for _, md := range parsed.MediaDescriptions {
		switch strings.ToLower(md.MediaName.Media) {
		case "audio":
			if resp.Audio == nil {
				resp.Audio = extractTGMediaDescription(md)
			}
		case "video":
			if resp.Video == nil {
				resp.Video = extractTGMediaDescription(md)
			}
		}
	}

	if resp.Video != nil && len(videoEndpoint) > 0 {
		if ep := strings.TrimSpace(videoEndpoint[0]); ep != "" {
			resp.Video.Endpoint = ep
		}
	}

	return resp, nil
}

func extractTGMediaDescription(md *sdp.MediaDescription) *TGMediaDescription {
	ptOrder := make([]uint8, 0, len(md.MediaName.Formats))
	ptMap := make(map[uint8]*TGPayloadType, len(md.MediaName.Formats))
	for _, f := range md.MediaName.Formats {
		v, err := strconv.ParseUint(f, 10, 8)
		if err != nil {
			continue
		}
		pt := uint8(v)
		ptOrder = append(ptOrder, pt)
		ptMap[pt] = &TGPayloadType{ID: pt}
	}

	var exts []TGRTPHeaderExtension
	for _, attr := range md.Attributes {
		switch attr.Key {
		case "rtpmap":
			// <pt> <name>/<clockrate>[/<channels>]
			fields := strings.SplitN(attr.Value, " ", 2)
			if len(fields) != 2 {
				continue
			}
			v, err := strconv.ParseUint(fields[0], 10, 8)
			if err != nil {
				continue
			}
			entry, ok := ptMap[uint8(v)]
			if !ok {
				continue
			}
			codecParts := strings.Split(fields[1], "/")
			if len(codecParts) >= 2 {
				entry.Name = codecParts[0]
				if cr, err := strconv.ParseUint(codecParts[1], 10, 32); err == nil {
					entry.Clockrate = uint32(cr)
				}
				if len(codecParts) >= 3 {
					if ch, err := strconv.ParseUint(codecParts[2], 10, 16); err == nil {
						entry.Channels = uint16(ch)
					}
				}
			}
		case "fmtp":
			// <pt> k1=v1;k2=v2
			fields := strings.SplitN(attr.Value, " ", 2)
			if len(fields) != 2 {
				continue
			}
			v, err := strconv.ParseUint(fields[0], 10, 8)
			if err != nil {
				continue
			}
			entry, ok := ptMap[uint8(v)]
			if !ok {
				continue
			}
			params := parseFMTPParams(fields[1])
			if len(params) > 0 {
				entry.Parameters = params
			}
		case "rtcp-fb":
			// <pt> <type>[ <subtype>]
			fields := strings.Fields(attr.Value)
			if len(fields) < 2 {
				continue
			}
			v, err := strconv.ParseUint(fields[0], 10, 8)
			if err != nil {
				continue
			}
			entry, ok := ptMap[uint8(v)]
			if !ok {
				continue
			}
			fb := TGRTCPFeedback{Type: fields[1]}
			if len(fields) >= 3 {
				fb.Subtype = fields[2]
			}
			entry.RTCPFBs = append(entry.RTCPFBs, fb)
		case "extmap":
			// <id>[/<direction>] <uri>
			fields := strings.Fields(attr.Value)
			if len(fields) < 2 {
				continue
			}
			idPart := strings.SplitN(fields[0], "/", 2)[0]
			id, err := strconv.Atoi(idPart)
			if err != nil {
				continue
			}
			exts = append(exts, TGRTPHeaderExtension{
				ID:  id,
				URI: fields[1],
			})
		}
	}

	pts := make([]TGPayloadType, 0, len(ptOrder))
	for _, id := range ptOrder {
		if entry := ptMap[id]; entry != nil && entry.Name != "" {
			pts = append(pts, *entry)
		}
	}

	return &TGMediaDescription{
		PayloadTypes: pts,
		RTPHdrExts:   exts,
	}
}

func parseFMTPParams(raw string) map[string]string {
	params := make(map[string]string)
	for _, token := range strings.Split(raw, ";") {
		token = strings.TrimSpace(token)
		if token == "" {
			continue
		}
		kv := strings.SplitN(token, "=", 2)
		if len(kv) == 2 {
			params[strings.TrimSpace(kv[0])] = strings.TrimSpace(kv[1])
		} else {
			params[kv[0]] = ""
		}
	}
	return params
}

// offerMediaSummary summarizes an incoming Offer SDP so the SFU can pre-bind
// standby/existing outbound tracks cleanly before calling SetRemoteDescription.
type offerMediaSummary struct {
	audioRecvSlots      int
	videoRecvSlots      int
	hasSendAudio        bool
	hasSendVideo        bool
	preferredVideoCodec webrtc.RTPCodecCapability
	audioSSRC           uint32
	videoSSRCs          []uint32
	camVideoSSRCs       []uint32
	presVideoSSRCs      []uint32
	videoSSRCGroups     []TGSSRCGroup
}

func normalizeSDP(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	s = strings.ReplaceAll(s, "\n", "\r\n")
	if !strings.HasSuffix(s, "\r\n") {
		s += "\r\n"
	}
	return s
}

func inspectOfferSDP(offerSDP string) (offerMediaSummary, error) {
	offerSDP = normalizeSDP(offerSDP)
	var parsed sdp.SessionDescription
	if err := parsed.UnmarshalString(offerSDP); err != nil {
		return offerMediaSummary{}, wrapSFUError(ErrInvalidPayload, "invalid offer SDP: %v", err)
	}

	var summary offerMediaSummary
	videoSSRCSeen := make(map[uint32]struct{})
	camSSRCSeen := make(map[uint32]struct{})
	presSSRCSeen := make(map[uint32]struct{})

	for _, md := range parsed.MediaDescriptions {
		media := strings.ToLower(md.MediaName.Media)
		// RFC 4566 default direction is sendrecv if omitted.
		dir := "sendrecv"
		for _, a := range md.Attributes {
			switch a.Key {
			case "sendrecv", "sendonly", "recvonly", "inactive":
				dir = a.Key
			}
		}
		clientCanRecv := dir == "sendrecv" || dir == "recvonly"
		clientCanSend := dir == "sendrecv" || dir == "sendonly"

		switch media {
		case "audio":
			if clientCanRecv {
				summary.audioRecvSlots++
			}
			if clientCanSend {
				summary.hasSendAudio = true
			}
			for _, a := range md.Attributes {
				if a.Key == "ssrc" && summary.audioSSRC == 0 {
					fields := strings.Fields(a.Value)
					if len(fields) > 0 {
						if v, err := strconv.ParseUint(fields[0], 10, 32); err == nil {
							summary.audioSSRC = uint32(v)
						}
					}
				}
			}
		case "video":
			if clientCanRecv {
				summary.videoRecvSlots++
			}
			if clientCanSend {
				summary.hasSendVideo = true
			}
			if summary.preferredVideoCodec.MimeType == "" {
				for _, a := range md.Attributes {
					if a.Key == "rtpmap" {
						lower := strings.ToLower(a.Value)
						switch {
						case strings.Contains(lower, " vp8/"):
							summary.preferredVideoCodec = webrtc.RTPCodecCapability{
								MimeType:  webrtc.MimeTypeVP8,
								ClockRate: 90000,
							}
						case strings.Contains(lower, " vp9/"):
							summary.preferredVideoCodec = webrtc.RTPCodecCapability{
								MimeType:    webrtc.MimeTypeVP9,
								ClockRate:   90000,
								SDPFmtpLine: "profile-id=0",
							}
						case strings.Contains(lower, " h264/"):
							summary.preferredVideoCodec = webrtc.RTPCodecCapability{
								MimeType:    webrtc.MimeTypeH264,
								ClockRate:   90000,
								SDPFmtpLine: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f",
							}
						}
					}
					if summary.preferredVideoCodec.MimeType != "" {
						break
					}
				}
			}
			if !clientCanSend {
				continue
			}

			repairSSRCs := make(map[uint32]struct{})
			var mdAllSSRCs []uint32
			mdAllSeen := make(map[uint32]struct{})
			isPresSection := false

			for _, a := range md.Attributes {
				switch a.Key {
				case "msid":
					fields := strings.Fields(a.Value)
					if len(fields) >= 2 {
						if looksLikePresentationTrack(fields[0], fields[1]) {
							isPresSection = true
						}
					} else if len(fields) == 1 && looksLikePresentationTrack(fields[0], "") {
						isPresSection = true
					}
				case "ssrc-group":
					fields := strings.Fields(a.Value)
					if len(fields) >= 2 {
						sem := strings.ToUpper(strings.TrimSpace(fields[0]))
						sources := make([]uint32, 0, len(fields)-1)
						for _, rawSrc := range fields[1:] {
							if v, err := strconv.ParseUint(rawSrc, 10, 32); err == nil && v != 0 {
								sources = append(sources, uint32(v))
							}
						}
						if len(sources) > 0 {
							summary.videoSSRCGroups = append(summary.videoSSRCGroups, TGSSRCGroup{
								Semantics: sem,
								Sources:   sources,
							})
							if (sem == "FID" || sem == "FEC-FR") && len(sources) >= 2 {
								for _, rep := range sources[1:] {
									repairSSRCs[rep] = struct{}{}
								}
							}
						}
					}
				case "ssrc":
					fields := strings.Fields(a.Value)
					if len(fields) > 0 {
						if v, err := strconv.ParseUint(fields[0], 10, 32); err == nil && v != 0 {
							u := uint32(v)
							if _, ok := mdAllSeen[u]; !ok {
								mdAllSeen[u] = struct{}{}
								mdAllSSRCs = append(mdAllSSRCs, u)
							}
						}
						if len(fields) >= 2 && strings.HasPrefix(strings.ToLower(fields[1]), "msid:") {
							streamTok := strings.TrimPrefix(fields[1], "msid:")
							trackTok := ""
							if len(fields) >= 3 {
								trackTok = fields[2]
							}
							if looksLikePresentationTrack(streamTok, trackTok) {
								isPresSection = true
							}
						}
					}
				}
			}

			mdPrimary := make([]uint32, 0, len(mdAllSSRCs))
			for _, u := range mdAllSSRCs {
				if _, isRepair := repairSSRCs[u]; !isRepair {
					mdPrimary = append(mdPrimary, u)
				}
			}
			if len(mdPrimary) == 0 && len(mdAllSSRCs) > 0 {
				mdPrimary = mdAllSSRCs[:1]
			}
			for _, u := range mdPrimary {
				if _, ok := videoSSRCSeen[u]; !ok {
					videoSSRCSeen[u] = struct{}{}
					summary.videoSSRCs = append(summary.videoSSRCs, u)
				}
				if isPresSection {
					if _, ok := presSSRCSeen[u]; !ok {
						presSSRCSeen[u] = struct{}{}
						summary.presVideoSSRCs = append(summary.presVideoSSRCs, u)
					}
				} else {
					if _, ok := camSSRCSeen[u]; !ok {
						camSSRCSeen[u] = struct{}{}
						summary.camVideoSSRCs = append(summary.camVideoSSRCs, u)
					}
				}
			}
		}
	}

	if summary.audioSSRC != 0 {
		filterOut := func(in []uint32) []uint32 {
			if len(in) == 0 {
				return nil
			}
			out := make([]uint32, 0, len(in))
			for _, u := range in {
				if u != 0 && u != summary.audioSSRC {
					out = append(out, u)
				}
			}
			return out
		}
		summary.videoSSRCs = filterOut(summary.videoSSRCs)
		summary.camVideoSSRCs = filterOut(summary.camVideoSSRCs)
		summary.presVideoSSRCs = filterOut(summary.presVideoSSRCs)
		if len(summary.videoSSRCGroups) > 0 {
			cleanGroups := make([]TGSSRCGroup, 0, len(summary.videoSSRCGroups))
			for _, g := range summary.videoSSRCGroups {
				srcs := filterOut(g.Sources)
				if len(srcs) > 0 {
					cleanGroups = append(cleanGroups, TGSSRCGroup{
						Semantics: g.Semantics,
						Sources:   srcs,
					})
				}
			}
			summary.videoSSRCGroups = cleanGroups
		}
	}

	return summary, nil
}
