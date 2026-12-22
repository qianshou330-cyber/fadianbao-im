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

func extractVideoSSRCs(payload GroupJoinPayload) []uint32 {
	audioSSRC := extractAudioSSRC(payload)
	groups := collectPayloadSSRCGroups(payload)
	seen := make(map[uint32]struct{})
	var out []uint32
	for _, g := range groups {
		for _, src := range g.Sources {
			if src == 0 || src == audioSSRC {
				continue
			}
			if _, ok := seen[src]; ok {
				continue
			}
			seen[src] = struct{}{}
			out = append(out, src)
		}
	}
	return out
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
	ssrcGroups := collectPayloadSSRCGroups(payload)
	videoSSRCs := extractVideoSSRCs(payload)
	includeVideo := opts.IncludeVideo || opts.Presentation || len(ssrcGroups) > 0 || payload.Video != nil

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

	var b strings.Builder
	writeLine := func(line string) {
		b.WriteString(line)
		b.WriteString("\r\n")
	}

	// Session description
	writeLine("v=0")
	writeLine(fmt.Sprintf("o=- %d 2 IN IP4 127.0.0.1", sessID))
	writeLine("s=-")
	writeLine("t=0 0")
	if includeVideo {
		writeLine("a=group:BUNDLE 0 1")
	} else {
		writeLine("a=group:BUNDLE 0")
	}
	writeLine("a=msid-semantic: WMS *")

	// Media section 0: Audio (Opus 111 / 48000/2)
	writeLine("m=audio 9 UDP/TLS/RTP/SAVPF 111")
	writeLine("c=IN IP4 0.0.0.0")
	writeLine("a=rtcp:9 IN IP4 0.0.0.0")
	writeLine("a=ice-ufrag:" + ufrag)
	writeLine("a=ice-pwd:" + pwd)
	writeLine("a=ice-options:trickle")
	for _, fp := range fps {
		writeLine(fmt.Sprintf("a=fingerprint:%s %s", fp.Hash, fp.Fingerprint))
	}
	writeLine("a=setup:" + setup)
	writeLine("a=mid:0")
	writeLine("a=extmap:1 " + sdp.AudioLevelURI)
	writeLine("a=extmap:3 " + sdp.TransportCCURI)
	writeLine("a=sendrecv")
	writeLine("a=rtcp-mux")
	writeLine("a=rtpmap:111 opus/48000/2")
	writeLine("a=rtcp-fb:111 transport-cc")
	writeLine("a=fmtp:111 minptime=10;useinbandfec=1")
	if audioSSRC != 0 {
		writeLine(fmt.Sprintf("a=ssrc:%d cname:%s", audioSSRC, cname))
		writeLine(fmt.Sprintf("a=ssrc:%d msid:%s tg-audio-%d", audioSSRC, streamID, audioSSRC))
		writeLine(fmt.Sprintf("a=ssrc:%d mslabel:%s", audioSSRC, streamID))
		writeLine(fmt.Sprintf("a=ssrc:%d label:tg-audio-%d", audioSSRC, audioSSRC))
	}

	// Media section 1 (optional): Video / Presentation (VP8 + H264 + RTX)
	if includeVideo {
		writeLine("m=video 9 UDP/TLS/RTP/SAVPF 96 97 102 103")
		writeLine("c=IN IP4 0.0.0.0")
		writeLine("a=rtcp:9 IN IP4 0.0.0.0")
		writeLine("a=ice-ufrag:" + ufrag)
		writeLine("a=ice-pwd:" + pwd)
		writeLine("a=ice-options:trickle")
		for _, fp := range fps {
			writeLine(fmt.Sprintf("a=fingerprint:%s %s", fp.Hash, fp.Fingerprint))
		}
		writeLine("a=setup:" + setup)
		writeLine("a=mid:1")
		writeLine("a=extmap:2 " + sdp.ABSSendTimeURI)
		writeLine("a=extmap:3 " + sdp.TransportCCURI)
		writeLine("a=extmap:4 urn:3gpp:video-orientation")
		writeLine("a=sendrecv")
		writeLine("a=rtcp-mux")
		writeLine("a=rtcp-rsize")
		writeLine("a=rtpmap:96 VP8/90000")
		writeLine("a=rtcp-fb:96 goog-remb")
		writeLine("a=rtcp-fb:96 transport-cc")
		writeLine("a=rtcp-fb:96 ccm fir")
		writeLine("a=rtcp-fb:96 nack")
		writeLine("a=rtcp-fb:96 nack pli")
		writeLine("a=rtpmap:97 rtx/90000")
		writeLine("a=fmtp:97 apt=96")
		writeLine("a=rtpmap:102 H264/90000")
		writeLine("a=rtcp-fb:102 goog-remb")
		writeLine("a=rtcp-fb:102 transport-cc")
		writeLine("a=rtcp-fb:102 ccm fir")
		writeLine("a=rtcp-fb:102 nack")
		writeLine("a=rtcp-fb:102 nack pli")
		writeLine("a=fmtp:102 level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f")
		writeLine("a=rtpmap:103 rtx/90000")
		writeLine("a=fmtp:103 apt=102")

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

	rawSDP := b.String()
	var parsed sdp.SessionDescription
	if err := parsed.UnmarshalString(rawSDP); err != nil {
		return "", wrapSFUError(ErrInvalidPayload, "generated offer SDP failed validation: %v", err)
	}
	return rawSDP, nil
}

// AnswerSDPToTelegramJoinResponse converts Pion's Answer SDP plus the SFU's single-port
// ICE-Lite UDP/TCP mux endpoints into an official Telegram tgcalls GroupJoinResponsePayload.
func AnswerSDPToTelegramJoinResponse(answerSDP, publicIP string, udpPort, tcpPort int) (GroupJoinResponsePayload, error) {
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
			for _, a := range md.Attributes {
				if a.Key == "ssrc" {
					fields := strings.Fields(a.Value)
					if len(fields) > 0 {
						if v, err := strconv.ParseUint(fields[0], 10, 32); err == nil && v != 0 {
							u := uint32(v)
							if _, ok := videoSSRCSeen[u]; !ok {
								videoSSRCSeen[u] = struct{}{}
								summary.videoSSRCs = append(summary.videoSSRCs, u)
							}
						}
					}
				}
			}
		}
	}

	return summary, nil
}
