package mtproto

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"fadianbao/server/internal/models"
	"fadianbao/server/internal/sfu"
	"fadianbao/server/internal/wshub"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

type persistedPeerSSRCs struct {
	OutboundAudioSSRC      uint32            `json:"outbound_audio_ssrc,omitempty"`
	VideoSSRCs             []uint32          `json:"video_ssrcs,omitempty"`
	VideoSSRCGroups        []sfu.TGSSRCGroup `json:"video_ssrc_groups,omitempty"`
	PresentationSSRCs      []uint32          `json:"presentation_ssrcs,omitempty"`
	PresentationSSRCGroups []sfu.TGSSRCGroup `json:"presentation_ssrc_groups,omitempty"`
}

type mtGroupCallPeerMeta struct {
	UID                    string
	Source                 int
	OutboundAudioSSRC      uint32
	VideoSSRCs             []uint32
	VideoSSRCGroups        []sfu.TGSSRCGroup
	PresentationSource     int
	PresentationSSRCs      []uint32
	PresentationSSRCGroups []sfu.TGSSRCGroup
	Muted                  bool
	CanSelfUnmute          bool
	RaiseHandRating        int64
	VideoJoined            bool
	VideoOn                bool
	VideoPaused            bool
	Presenting             bool
	PresentationPaused     bool
	Volume                 int
	VolumeByAdmin          bool
	JoinedAt               int
	ActiveDate             int
}

type mtGroupCallMeta struct {
	CallID          string
	IntID           int64
	AccessHash      int64
	GroupID         string
	Title           string
	JoinMuted       bool
	MessagesEnabled bool
	ScheduleDate    int
	InviteHash      string
	Version         int
	CreatedAt       int
	Peers           map[string]*mtGroupCallPeerMeta
}

func deterministicGroupCallID(callID string) int64 {
	sum := sha256.Sum256([]byte("fdb-groupcall-id|" + callID))
	v := int64(binary.BigEndian.Uint64(sum[:8]) & 0x7fffffffffffffff)
	if v == 0 {
		v = 1
	}
	return v
}

func deterministicPeerSSRC(callID, uid string) int {
	sum := sha256.Sum256([]byte("fdb-ssrc|" + callID + "|" + uid))
	v := int(binary.BigEndian.Uint32(sum[:4]) & 0x7fffffff)
	if v == 0 {
		v = 1001
	}
	return v
}

func deterministicNonAudioSSRC(seed, uid string, audioSSRC uint32) uint32 {
	for salt := 0; salt < 32; salt++ {
		key := seed
		if salt > 0 {
			key = fmt.Sprintf("%s#%d", seed, salt)
		}
		cand := uint32(deterministicPeerSSRC(key, uid))
		if cand != 0 && cand != audioSSRC {
			return cand
		}
	}
	cand := audioSSRC ^ 0x10001
	if cand == 0 || cand == audioSSRC {
		cand = 2001
	}
	return cand
}

func encodePersistedPeerSSRCs(pm *mtGroupCallPeerMeta) string {
	if pm == nil {
		return ""
	}
	payload := persistedPeerSSRCs{
		OutboundAudioSSRC:      pm.OutboundAudioSSRC,
		VideoSSRCs:             pm.VideoSSRCs,
		VideoSSRCGroups:        pm.VideoSSRCGroups,
		PresentationSSRCs:      pm.PresentationSSRCs,
		PresentationSSRCGroups: pm.PresentationSSRCGroups,
	}
	if payload.OutboundAudioSSRC == 0 && len(payload.VideoSSRCs) == 0 && len(payload.VideoSSRCGroups) == 0 &&
		len(payload.PresentationSSRCs) == 0 && len(payload.PresentationSSRCGroups) == 0 {
		return ""
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return ""
	}
	return string(raw)
}

func decodePersistedPeerSSRCs(raw string) persistedPeerSSRCs {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return persistedPeerSSRCs{}
	}
	if strings.HasPrefix(raw, "[") {
		var flat []uint32
		if err := json.Unmarshal([]byte(raw), &flat); err == nil {
			return persistedPeerSSRCs{VideoSSRCs: flat}
		}
		return persistedPeerSSRCs{}
	}
	var parsed persistedPeerSSRCs
	if err := json.Unmarshal([]byte(raw), &parsed); err == nil {
		return parsed
	}
	return persistedPeerSSRCs{}
}

func cloneMTSSRCGroups(src []sfu.TGSSRCGroup) []sfu.TGSSRCGroup {
	if len(src) == 0 {
		return nil
	}
	out := make([]sfu.TGSSRCGroup, 0, len(src))
	for _, g := range src {
		out = append(out, sfu.TGSSRCGroup{
			Semantics: g.Semantics,
			Sources:   append([]uint32(nil), g.Sources...),
		})
	}
	return out
}

func filterNonAudioSSRCs(ssrcs []uint32, audioSSRC uint32) []uint32 {
	if len(ssrcs) == 0 {
		return nil
	}
	seen := make(map[uint32]struct{}, len(ssrcs))
	out := make([]uint32, 0, len(ssrcs))
	for _, s := range ssrcs {
		if s == 0 || (audioSSRC != 0 && s == audioSSRC) {
			continue
		}
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}

func filterNonAudioSSRCGroups(groups []sfu.TGSSRCGroup, audioSSRC uint32) []sfu.TGSSRCGroup {
	if len(groups) == 0 {
		return nil
	}
	out := make([]sfu.TGSSRCGroup, 0, len(groups))
	for _, g := range groups {
		sem := strings.ToUpper(strings.TrimSpace(g.Semantics))
		if sem == "" {
			sem = "SIM"
		}
		clean := filterNonAudioSSRCs(g.Sources, audioSSRC)
		if len(clean) == 0 {
			continue
		}
		out = append(out, sfu.TGSSRCGroup{
			Semantics: sem,
			Sources:   clean,
		})
	}
	return out
}

func collectMTJoinSSRCGroups(payload sfu.GroupJoinPayload, audioSSRC uint32) ([]sfu.TGSSRCGroup, []uint32) {
	var raw []sfu.TGSSRCGroup
	raw = append(raw, payload.SSRCGroups...)
	if payload.Video != nil {
		raw = append(raw, payload.Video.SSRCGroups...)
	}
	groups := filterNonAudioSSRCGroups(raw, audioSSRC)
	var flat []uint32
	seen := make(map[uint32]struct{})
	for _, g := range groups {
		for _, s := range g.Sources {
			if _, ok := seen[s]; !ok {
				seen[s] = struct{}{}
				flat = append(flat, s)
			}
		}
	}
	return groups, flat
}

func buildTGVideoSourceGroups(groups []sfu.TGSSRCGroup, ssrcs []uint32, audioSSRC uint32, fallbackSeed, uid string) ([]tg.GroupCallParticipantVideoSourceGroup, []uint32) {
	cleanGroups := filterNonAudioSSRCGroups(groups, audioSSRC)
	if len(cleanGroups) == 0 {
		cleanSSRCs := filterNonAudioSSRCs(ssrcs, audioSSRC)
		if len(cleanSSRCs) == 0 {
			cleanSSRCs = []uint32{deterministicNonAudioSSRC(fallbackSeed, uid, audioSSRC)}
		}
		cleanGroups = []sfu.TGSSRCGroup{{
			Semantics: "SIM",
			Sources:   cleanSSRCs,
		}}
	}
	tgGroups := make([]tg.GroupCallParticipantVideoSourceGroup, 0, len(cleanGroups))
	allSSRCs := make([]uint32, 0, len(cleanGroups)*2)
	seen := make(map[uint32]struct{})
	for _, g := range cleanGroups {
		ints := make([]int, 0, len(g.Sources))
		for _, s := range g.Sources {
			ints = append(ints, int(int32(s)))
			if _, ok := seen[s]; !ok {
				seen[s] = struct{}{}
				allSSRCs = append(allSSRCs, s)
			}
		}
		if len(ints) > 0 {
			tgGroups = append(tgGroups, tg.GroupCallParticipantVideoSourceGroup{
				Semantics: g.Semantics,
				Sources:   ints,
			})
		}
	}
	return tgGroups, allSSRCs
}

func clampGroupCallVolume(v int) int {
	if v < 1 {
		return 1
	}
	if v > 20000 {
		return 20000
	}
	return v
}

func (g *Gateway) groupCallAccessHash(callIntID int64) int64 {
	return g.idMap.AccessHash("group_call", callIntID)
}

func (g *Gateway) groupCallSFUClient() *sfu.Client {
	if g.apiSrv == nil {
		return nil
	}
	c := g.apiSrv.SFUClient()
	if c == nil || !c.Enabled() {
		return nil
	}
	return c
}

func hydratePeerMetaFromStore(gc *models.GroupCall, p models.GroupCallParticipant) *mtGroupCallPeerMeta {
	ssrcBlob := decodePersistedPeerSSRCs(p.VideoSSRCsJSON)
	src := p.Source
	if src == 0 && ssrcBlob.OutboundAudioSSRC != 0 {
		src = int(int32(ssrcBlob.OutboundAudioSSRC))
	}
	if src == 0 {
		src = deterministicPeerSSRC(gc.CallID, p.UID)
	}
	audioU32 := uint32(int32(src))
	outAudio := ssrcBlob.OutboundAudioSSRC
	if outAudio == 0 {
		outAudio = audioU32
	}
	vol := p.Volume
	if vol <= 0 {
		vol = 10000
	}
	joinedAt := int(p.JoinedAt.Unix())
	if joinedAt <= 0 {
		joinedAt = int(time.Now().Unix())
	}
	presSrc := p.PresentationSource
	if presSrc != 0 && uint32(int32(presSrc)) == audioU32 {
		presSrc = 0
	}
	presSSRCs := filterNonAudioSSRCs(ssrcBlob.PresentationSSRCs, audioU32)
	if presSrc != 0 && len(presSSRCs) == 0 {
		presSSRCs = []uint32{uint32(int32(presSrc))}
	}
	if presSrc == 0 && len(presSSRCs) > 0 {
		presSrc = int(int32(presSSRCs[0]))
	}
	return &mtGroupCallPeerMeta{
		UID:                    p.UID,
		Source:                 src,
		OutboundAudioSSRC:      outAudio,
		VideoSSRCs:             filterNonAudioSSRCs(ssrcBlob.VideoSSRCs, audioU32),
		VideoSSRCGroups:        filterNonAudioSSRCGroups(ssrcBlob.VideoSSRCGroups, audioU32),
		PresentationSource:     presSrc,
		PresentationSSRCs:      presSSRCs,
		PresentationSSRCGroups: filterNonAudioSSRCGroups(ssrcBlob.PresentationSSRCGroups, audioU32),
		Muted:                  p.IsMuted,
		CanSelfUnmute:          p.CanSelfUnmute || !p.IsMuted,
		RaiseHandRating:        p.RaiseHandRating,
		VideoOn:                p.IsVideoOn,
		VideoPaused:            p.VideoPaused,
		Presenting:             p.IsPresenting,
		PresentationPaused:     p.PresentationPaused,
		Volume:                 vol,
		JoinedAt:               joinedAt,
		ActiveDate:             joinedAt,
	}
}

// loadGroupCallMessagesEnabled loads per-call comment state strictly outside groupCallsMu.
// Returns (enabled, hasExplicitOverride). Defaults to settings.Features.AllowGroupCallComments when no KV override exists.
func (g *Gateway) loadGroupCallMessagesEnabled(ctx context.Context, callID string) (bool, bool) {
	if g == nil || g.store == nil || callID == "" {
		return false, false
	}
	if val, err := g.store.GetSystemKV(ctx, "group_call_msgs_enabled:"+callID); err == nil && strings.TrimSpace(val) != "" {
		v := strings.TrimSpace(val)
		return v == "true" || v == "1", true
	}
	if settings, err := g.store.GetSettings(ctx); err == nil {
		return settings.Features.AllowGroupCallComments, false
	}
	return false, false
}

func (g *Gateway) syncGroupCallMetaFromStoreLocked(meta *mtGroupCallMeta, gc *models.GroupCall, msgsEnabled bool, hasExplicit bool) map[string]int {
	if meta == nil || gc == nil {
		return nil
	}
	if gc.Title != "" {
		meta.Title = gc.Title
	}
	meta.JoinMuted = gc.JoinMuted
	if hasExplicit {
		meta.MessagesEnabled = msgsEnabled
	}
	if gc.Version > meta.Version {
		meta.Version = gc.Version
	}
	if meta.Peers == nil {
		meta.Peers = make(map[string]*mtGroupCallPeerMeta, len(gc.Participants))
	}
	storeUIDs := make(map[string]struct{}, len(gc.Participants))
	for _, p := range gc.Participants {
		storeUIDs[p.UID] = struct{}{}
		hydrated := hydratePeerMetaFromStore(gc, p)
		if prev := meta.Peers[p.UID]; prev != nil {
			hydrated.VolumeByAdmin = prev.VolumeByAdmin
			hydrated.VideoJoined = prev.VideoJoined
			if prev.ActiveDate > hydrated.ActiveDate {
				hydrated.ActiveDate = prev.ActiveDate
			}
		}
		meta.Peers[p.UID] = hydrated
	}
	var leftPeers map[string]int
	for uid, prev := range meta.Peers {
		if _, alive := storeUIDs[uid]; !alive {
			if leftPeers == nil {
				leftPeers = make(map[string]int)
			}
			src := 0
			if prev != nil {
				src = prev.Source
			}
			leftPeers[uid] = src
			delete(meta.Peers, uid)
		}
	}
	return leftPeers
}

func (g *Gateway) ensureAndSyncGroupCallMetaLocked(gc *models.GroupCall, msgsEnabled bool, hasExplicit bool) (*mtGroupCallMeta, map[string]int) {
	if g.groupCallByID == nil {
		g.groupCallByID = make(map[int64]*mtGroupCallMeta)
	}
	if g.groupCallByCallID == nil {
		g.groupCallByCallID = make(map[string]*mtGroupCallMeta)
	}
	if existing, ok := g.groupCallByCallID[gc.CallID]; ok && existing != nil {
		leftPeers := g.syncGroupCallMetaFromStoreLocked(existing, gc, msgsEnabled, hasExplicit)
		g.groupCallByID[existing.IntID] = existing
		return existing, leftPeers
	}
	intID := gc.IntID
	if intID == 0 {
		intID = deterministicGroupCallID(gc.CallID)
	}
	ver := gc.Version
	if ver <= 0 {
		ver = 1
	}
	m := &mtGroupCallMeta{
		CallID:          gc.CallID,
		IntID:           intID,
		AccessHash:      g.groupCallAccessHash(intID),
		GroupID:         gc.GroupID,
		Title:           gc.Title,
		JoinMuted:       gc.JoinMuted,
		MessagesEnabled: msgsEnabled,
		Version:         ver,
		CreatedAt:       int(gc.CreatedAt.Unix()),
		Peers:           make(map[string]*mtGroupCallPeerMeta, len(gc.Participants)),
	}
	if m.CreatedAt <= 0 {
		m.CreatedAt = int(time.Now().Unix())
	}
	for _, p := range gc.Participants {
		m.Peers[p.UID] = hydratePeerMetaFromStore(gc, p)
	}
	g.groupCallByID[intID] = m
	g.groupCallByCallID[gc.CallID] = m
	return m, nil
}

func (g *Gateway) ensureGroupCallMetaLocked(gc *models.GroupCall, msgsEnabled bool, hasExplicit bool) *mtGroupCallMeta {
	m, _ := g.ensureAndSyncGroupCallMetaLocked(gc, msgsEnabled, hasExplicit)
	return m
}

func (g *Gateway) persistGroupCallMeta(ctx context.Context, meta *mtGroupCallMeta, gc *models.GroupCall) {
	if meta == nil || gc == nil {
		return
	}
	g.groupCallsMu.RLock()
	toSave := *gc
	toSave.IntID = meta.IntID
	if meta.Title != "" {
		toSave.Title = meta.Title
	}
	toSave.JoinMuted = meta.JoinMuted
	if meta.Version > 0 {
		toSave.Version = meta.Version
	}
	hasAnyVideo := toSave.IsVideo
	for _, pm := range meta.Peers {
		if pm != nil && (pm.VideoOn || pm.Presenting) {
			hasAnyVideo = true
			break
		}
	}
	toSave.IsVideo = hasAnyVideo
	g.groupCallsMu.RUnlock()
	_ = g.store.SaveGroupCallMeta(ctx, &toSave)
}

func (g *Gateway) persistGroupCallParticipantMeta(ctx context.Context, callID string, pm *mtGroupCallPeerMeta, isHandRaised bool) {
	if pm == nil || callID == "" || pm.UID == "" {
		return
	}
	vol := pm.Volume
	if vol <= 0 {
		vol = 10000
	}
	joinedAt := time.Unix(int64(pm.JoinedAt), 0).UTC()
	if pm.JoinedAt <= 0 {
		joinedAt = time.Now().UTC()
	}
	_ = g.store.UpsertGroupCallParticipantMeta(ctx, &models.GroupCallParticipant{
		CallID:             callID,
		UID:                pm.UID,
		IsMuted:            pm.Muted,
		IsHandRaised:       isHandRaised,
		IsPresenting:       pm.Presenting,
		IsVideoOn:          pm.VideoOn,
		Source:             pm.Source,
		VideoSSRCsJSON:     encodePersistedPeerSSRCs(pm),
		PresentationSource: pm.PresentationSource,
		VideoPaused:        pm.VideoPaused,
		PresentationPaused: pm.PresentationPaused,
		CanSelfUnmute:      pm.CanSelfUnmute,
		RaiseHandRating:    pm.RaiseHandRating,
		Volume:             vol,
		JoinedAt:           joinedAt,
	})
}

func (g *Gateway) lookupGroupCallMeta(ctx context.Context, input tg.InputGroupCallClass) (*mtGroupCallMeta, *models.GroupCall, error) {
	in, ok := input.(*tg.InputGroupCall)
	if !ok || in == nil || in.ID == 0 {
		return nil, nil, tgerr.New(400, "GROUPCALL_INVALID")
	}
	g.groupCallsMu.RLock()
	meta := g.groupCallByID[in.ID]
	g.groupCallsMu.RUnlock()

	if meta == nil {
		// P0-SFU-5: Hydrate persisted active group call from store after server restart!
		gc, err := g.store.GetGroupCallByIntID(ctx, in.ID)
		if err != nil || gc == nil || !gc.IsActive {
			return nil, nil, tgerr.New(400, "GROUPCALL_INVALID")
		}
		expectedAH := g.groupCallAccessHash(in.ID)
		if in.AccessHash != 0 && in.AccessHash != expectedAH {
			return nil, nil, tgerr.New(400, "GROUPCALL_INVALID")
		}
		msgsEnabled, hasOverride := g.loadGroupCallMessagesEnabled(ctx, gc.CallID)
		g.groupCallsMu.Lock()
		meta = g.ensureGroupCallMetaLocked(gc, msgsEnabled, hasOverride)
		g.groupCallsMu.Unlock()
		return meta, gc, nil
	}
	if in.AccessHash != 0 && in.AccessHash != meta.AccessHash {
		return nil, nil, tgerr.New(400, "GROUPCALL_INVALID")
	}
	gc, err := g.store.GetGroupCall(ctx, meta.CallID)
	if err != nil || gc == nil || !gc.IsActive {
		return nil, nil, tgerr.New(400, "GROUPCALL_INVALID")
	}
	msgsEnabled, hasOverride := g.loadGroupCallMessagesEnabled(ctx, gc.CallID)
	g.groupCallsMu.Lock()
	g.syncGroupCallMetaFromStoreLocked(meta, gc, msgsEnabled, hasOverride)
	g.groupCallsMu.Unlock()
	return meta, gc, nil
}

func (g *Gateway) buildActiveChannelInputGroupCall(ctx context.Context, groupID string) *tg.InputGroupCall {
	gc, err := g.store.GetActiveGroupCallByGroup(ctx, groupID)
	if err != nil || gc == nil || !gc.IsActive {
		return nil
	}
	msgsEnabled, hasOverride := g.loadGroupCallMessagesEnabled(ctx, gc.CallID)
	g.groupCallsMu.Lock()
	meta := g.ensureGroupCallMetaLocked(gc, msgsEnabled, hasOverride)
	id, ah := meta.IntID, meta.AccessHash
	g.groupCallsMu.Unlock()
	if gc.IntID == 0 {
		g.persistGroupCallMeta(ctx, meta, gc)
	}
	return &tg.InputGroupCall{ID: id, AccessHash: ah}
}

func (g *Gateway) buildTGGroupCallObject(ctx context.Context, meta *mtGroupCallMeta, gc *models.GroupCall, viewer *models.User, grp *models.Group) *tg.GroupCall {
	// Optional live enrichment from fadianbao-sfu so Web A + native stream counts remain authoritative.
	sfuByUID := map[string]sfu.ParticipantState{}
	if sc := g.groupCallSFUClient(); sc != nil {
		if rm, err := sc.GetRoom(ctx, gc.CallID); err == nil && rm != nil {
			for _, sp := range rm.Participants {
				key := sp.UserID
				if key == "" {
					key = sp.PeerID
				}
				sfuByUID[key] = sp
			}
		}
	}

	g.groupCallsMu.RLock()
	title := meta.Title
	if title == "" {
		title = gc.Title
	}
	joinMuted := meta.JoinMuted
	messagesEnabled := meta.MessagesEnabled
	scheduleDate := meta.ScheduleDate
	version := meta.Version
	if gc.Version > version {
		version = gc.Version
	}
	intID := meta.IntID
	ah := meta.AccessHash
	g.groupCallsMu.RUnlock()

	allowVideo := g.isFeatureAllowed(ctx, viewer, "allow_video_call")
	allowScreen := g.isFeatureAllowed(ctx, viewer, "allow_screen_share")

	// Count ONLY actively streaming camera/presentation streams from authoritative Store + live SFU state
	// (never voice-only VideoJoined peers and never stale in-memory meta.Peers cache).
	unmutedVideo := 0
	for _, p := range gc.Participants {
		sp, hasSFU := sfuByUID[p.UID]
		if allowVideo && (p.IsVideoOn || (hasSFU && sp.HasVideo)) {
			unmutedVideo++
		}
		if allowScreen && (p.IsPresenting || (hasSFU && sp.HasPresentation)) {
			unmutedVideo++
		}
	}

	isMgr := viewer != nil && grp != nil && g.isGroupManager(ctx, grp, viewer)
	allowComments := g.isFeatureAllowed(ctx, viewer, "allow_group_call") && g.isFeatureAllowed(ctx, viewer, "allow_group_call_comments")
	canStartVideo := allowVideo || allowScreen
	partCount := len(gc.Participants)
	if partCount < gc.ParticipantCount {
		partCount = gc.ParticipantCount
	}
	out := &tg.GroupCall{
		JoinMuted:                joinMuted,
		CanChangeJoinMuted:       isMgr,
		CanStartVideo:            canStartVideo,
		Creator:                  viewer != nil && gc.CreatorUID == viewer.UID,
		MessagesEnabled:          allowComments && messagesEnabled,
		CanChangeMessagesEnabled: allowComments && isMgr,
		ID:                       intID,
		AccessHash:               ah,
		ParticipantsCount:        partCount,
		StreamDCID:               g.dcID,
		UnmutedVideoLimit:        9,
		Version:                  version,
	}
	out.SetUnmutedVideoCount(unmutedVideo)
	if title != "" {
		out.SetTitle(title)
	}
	if scheduleDate > 0 {
		out.SetScheduleDate(scheduleDate)
	}
	return out
}

type builtGroupCallParticipant struct {
	gp      tg.GroupCallParticipant
	uid     string
	tgUID   int64
	sources map[uint32]struct{}
}

func (g *Gateway) buildTGGroupCallParticipantsDetailed(ctx context.Context, meta *mtGroupCallMeta, gc *models.GroupCall, viewer *models.User) ([]builtGroupCallParticipant, map[int64]*tg.User, int) {
	// Optional live enrichment from fadianbao-sfu (speaking / SSRC state)
	sfuByUID := map[string]sfu.ParticipantState{}
	if sc := g.groupCallSFUClient(); sc != nil {
		if rm, err := sc.GetRoom(ctx, gc.CallID); err == nil && rm != nil {
			for _, sp := range rm.Participants {
				key := sp.UserID
				if key == "" {
					key = sp.PeerID
				}
				sfuByUID[key] = sp
			}
		}
	}

	g.groupCallsMu.RLock()
	version := meta.Version
	if gc.Version > version {
		version = gc.Version
	}
	peersSnap := make(map[string]mtGroupCallPeerMeta, len(meta.Peers))
	for k, v := range meta.Peers {
		if v != nil {
			peersSnap[k] = *v
		}
	}
	g.groupCallsMu.RUnlock()

	viewerUID := ""
	if viewer != nil {
		viewerUID = viewer.UID
	}
	// P0-SFU-2: VideoJoined is decoupled from IsVideoOn so native Windows & iOS keep
	// camera/screen-share buttons enabled on voice-only joins whenever features are enabled.
	allowVideo := g.isFeatureAllowed(ctx, viewer, "allow_video_call")
	allowScreen := g.isFeatureAllowed(ctx, viewer, "allow_screen_share")
	allowVideoOrScreen := allowVideo || allowScreen

	out := make([]builtGroupCallParticipant, 0, len(gc.Participants))
	usersMap := map[int64]*tg.User{}
	for _, p := range gc.Participants {
		tgUID := g.idMap.UserID(ctx, g.store, p.UID)
		if u, err := g.store.GetUserByUID(ctx, p.UID); err == nil && u != nil {
			tu := g.mapUser(ctx, u, viewerUID, u.UID == viewerUID)
			usersMap[tu.ID] = tu
			tgUID = tu.ID
		}
		pm, hasPM := peersSnap[p.UID]
		sp, hasSFU := sfuByUID[p.UID]
		persistedSSRCs := decodePersistedPeerSSRCs(p.VideoSSRCsJSON)
		hasPersistedBlob := strings.TrimSpace(p.VideoSSRCsJSON) != ""

		src := p.Source
		if src == 0 && persistedSSRCs.OutboundAudioSSRC != 0 {
			src = int(int32(persistedSSRCs.OutboundAudioSSRC))
		}
		if src == 0 && hasSFU {
			if sp.OutboundAudioSSRC != 0 {
				src = int(int32(sp.OutboundAudioSSRC))
			} else if sp.AudioSSRC != 0 {
				src = int(int32(sp.AudioSSRC))
			}
		}
		if src == 0 && hasPM && pm.Source != 0 {
			src = pm.Source
		}
		if src == 0 {
			src = deterministicPeerSSRC(gc.CallID, p.UID)
		}
		audioSSRCU32 := uint32(int32(src))

		joinedAt := int(p.JoinedAt.Unix())
		if joinedAt <= 0 && hasPM {
			joinedAt = pm.JoinedAt
		}
		if joinedAt <= 0 {
			joinedAt = int(time.Now().Unix())
		}

		canSelfUnmute := p.CanSelfUnmute || !p.IsMuted

		gp := tg.GroupCallParticipant{
			Muted:         p.IsMuted,
			CanSelfUnmute: canSelfUnmute,
			Self:          p.UID == viewerUID,
			VideoJoined:   allowVideoOrScreen,
			Peer:          &tg.PeerUser{UserID: tgUID},
			Date:          joinedAt,
			Source:        src,
		}

		vol := p.Volume
		if vol <= 0 && hasPM && pm.Volume > 0 {
			vol = pm.Volume
		}
		if vol > 0 {
			gp.SetVolume(clampGroupCallVolume(vol))
		}
		if hasPM && pm.VolumeByAdmin {
			gp.VolumeByAdmin = true
		}

		if hasSFU && sp.LastActiveUnix > 0 {
			gp.SetActiveDate(int(sp.LastActiveUnix))
		} else if hasPM && pm.ActiveDate > 0 {
			gp.SetActiveDate(pm.ActiveDate)
		}

		if p.IsHandRaised {
			rating := p.RaiseHandRating
			if rating <= 0 && hasPM {
				rating = pm.RaiseHandRating
			}
			if rating <= 0 {
				rating = time.Now().UnixNano()
			}
			gp.SetRaiseHandRating(rating)
		}

		// Index ONLY authoritative outbound wire SSRCs so a colliding inbound sp.AudioSSRC never
		// pollutes another participant's unique OutboundAudioSSRC in PhoneGetGroupParticipants(sources:).
		sourceSet := map[uint32]struct{}{
			audioSSRCU32: {},
		}
		if persistedSSRCs.OutboundAudioSSRC != 0 {
			sourceSet[persistedSSRCs.OutboundAudioSSRC] = struct{}{}
		}
		if hasSFU && sp.OutboundAudioSSRC != 0 {
			sourceSet[sp.OutboundAudioSSRC] = struct{}{}
		} else if hasSFU && sp.AudioSSRC != 0 {
			sourceSet[sp.AudioSSRC] = struct{}{}
		}
		if !hasSFU && !hasPersistedBlob && hasPM && pm.OutboundAudioSSRC != 0 {
			sourceSet[pm.OutboundAudioSSRC] = struct{}{}
		}

		// Collect candidate real video SSRCs (always excluding audioSSRCU32), preferring live SFU -> persisted Store -> cache.
		var videoGroups []sfu.TGSSRCGroup
		var videoSSRCs []uint32
		if hasSFU && len(sp.VideoSSRCGroups) > 0 {
			videoGroups = sp.VideoSSRCGroups
		} else if len(persistedSSRCs.VideoSSRCGroups) > 0 {
			videoGroups = persistedSSRCs.VideoSSRCGroups
		} else if !hasSFU && !hasPersistedBlob && hasPM && len(pm.VideoSSRCGroups) > 0 {
			videoGroups = pm.VideoSSRCGroups
		}
		if hasSFU && len(sp.VideoSSRCs) > 0 {
			videoSSRCs = sp.VideoSSRCs
		} else if len(persistedSSRCs.VideoSSRCs) > 0 {
			videoSSRCs = persistedSSRCs.VideoSSRCs
		} else if !hasSFU && !hasPersistedBlob && hasPM && len(pm.VideoSSRCs) > 0 {
			videoSSRCs = pm.VideoSSRCs
		}
		for _, vs := range filterNonAudioSSRCs(videoSSRCs, audioSSRCU32) {
			sourceSet[vs] = struct{}{}
		}
		for _, vg := range filterNonAudioSSRCGroups(videoGroups, audioSSRCU32) {
			for _, vs := range vg.Sources {
				sourceSet[vs] = struct{}{}
			}
		}

		// P0-SFU-3: Populate gp.Video ONLY when IsVideoOn is genuinely true (and allowed), using REAL video SSRCs.
		isVideoOn := allowVideo && (p.IsVideoOn || (hasSFU && sp.HasVideo))
		if isVideoOn {
			tgVideoGroups, resolvedVideoSSRCs := buildTGVideoSourceGroups(videoGroups, videoSSRCs, audioSSRCU32, gc.CallID+"|video", p.UID)
			for _, vs := range resolvedVideoSSRCs {
				sourceSet[vs] = struct{}{}
			}
			gp.SetVideo(tg.GroupCallParticipantVideo{
				Paused:       p.VideoPaused,
				Endpoint:     "v_" + p.UID,
				SourceGroups: tgVideoGroups,
			})
		}

		// Collect candidate real presentation SSRCs (always excluding audioSSRCU32), preferring live SFU -> persisted Store -> cache.
		var presGroups []sfu.TGSSRCGroup
		var presSSRCs []uint32
		if hasSFU && len(sp.PresentationSSRCGroups) > 0 {
			presGroups = sp.PresentationSSRCGroups
		} else if len(persistedSSRCs.PresentationSSRCGroups) > 0 {
			presGroups = persistedSSRCs.PresentationSSRCGroups
		} else if !hasSFU && !hasPersistedBlob && hasPM && len(pm.PresentationSSRCGroups) > 0 {
			presGroups = pm.PresentationSSRCGroups
		}
		if hasSFU && len(sp.PresentationSSRCs) > 0 {
			presSSRCs = sp.PresentationSSRCs
		} else if len(persistedSSRCs.PresentationSSRCs) > 0 {
			presSSRCs = persistedSSRCs.PresentationSSRCs
		} else if !hasSFU && !hasPersistedBlob && hasPM && len(pm.PresentationSSRCs) > 0 {
			presSSRCs = pm.PresentationSSRCs
		}
		if len(presSSRCs) == 0 {
			if p.PresentationSource != 0 && uint32(int32(p.PresentationSource)) != audioSSRCU32 {
				presSSRCs = []uint32{uint32(int32(p.PresentationSource))}
			} else if !hasSFU && !hasPersistedBlob && hasPM && pm.PresentationSource != 0 && uint32(int32(pm.PresentationSource)) != audioSSRCU32 {
				presSSRCs = []uint32{uint32(int32(pm.PresentationSource))}
			}
		}
		for _, ps := range filterNonAudioSSRCs(presSSRCs, audioSSRCU32) {
			sourceSet[ps] = struct{}{}
		}
		for _, pg := range filterNonAudioSSRCGroups(presGroups, audioSSRCU32) {
			for _, ps := range pg.Sources {
				sourceSet[ps] = struct{}{}
			}
		}

		// P0-SFU-3: Populate gp.Presentation ONLY when IsPresenting is genuinely true (and allowed), using REAL presentation SSRCs.
		isPresenting := allowScreen && (p.IsPresenting || (hasSFU && sp.HasPresentation))
		if isPresenting {
			tgPresGroups, resolvedPresSSRCs := buildTGVideoSourceGroups(presGroups, presSSRCs, audioSSRCU32, gc.CallID+"|pres", p.UID)
			for _, ps := range resolvedPresSSRCs {
				sourceSet[ps] = struct{}{}
			}
			gp.SetPresentation(tg.GroupCallParticipantVideo{
				Paused:       p.PresentationPaused,
				Endpoint:     "p_" + p.UID,
				SourceGroups: tgPresGroups,
			})
		}

		out = append(out, builtGroupCallParticipant{
			gp:      gp,
			uid:     p.UID,
			tgUID:   tgUID,
			sources: sourceSet,
		})
	}
	return out, usersMap, version
}

func (g *Gateway) buildTGGroupCallParticipants(ctx context.Context, meta *mtGroupCallMeta, gc *models.GroupCall, viewer *models.User) ([]tg.GroupCallParticipant, []tg.UserClass, int) {
	detailed, usersMap, ver := g.buildTGGroupCallParticipantsDetailed(ctx, meta, gc, viewer)
	parts := make([]tg.GroupCallParticipant, 0, len(detailed))
	for _, d := range detailed {
		parts = append(parts, d.gp)
	}
	return parts, mapValuesUsers(usersMap), ver
}

func reqSessionKey(r *reqCtx) sessionKey {
	if r == nil || r.session == nil {
		return sessionKey{}
	}
	return sessionKey{
		authKeyID: uint64(r.session.AuthKeyID64),
		sessionID: r.session.SessionID,
	}
}

func (g *Gateway) resolveGroupPeer(ctx context.Context, me *models.User, peer tg.InputPeerClass) (string, *models.Group, error) {
	rp, err := g.resolveInputPeer(ctx, me, peer)
	if err != nil || rp == nil || rp.ChannelType != models.ChannelTypeGroup || rp.TargetID == "" {
		return "", nil, tgerr.New(400, "PEER_ID_INVALID")
	}
	grp, err := g.store.GetGroup(ctx, rp.TargetID)
	if err != nil || grp == nil {
		return "", nil, tgerr.New(400, "CHANNEL_INVALID")
	}
	return rp.TargetID, grp, nil
}

func (g *Gateway) broadcastMTGroupCallUpdate(ctx context.Context, exclude sessionKey, grp *models.Group, meta *mtGroupCallMeta, gc *models.GroupCall, discarded bool, durationSec int) {
	if grp == nil {
		return
	}
	uids := g.groupMemberUIDs(ctx, grp.GroupID, nil)
	if len(uids) == 0 {
		return
	}
	chanTGID := g.idMap.GroupID(ctx, g.store, grp.GroupID)
	peer := &tg.PeerChannel{ChannelID: chanTGID}
	g.pushUpdatesToUsers(uids, exclude, func(sessCtx context.Context, targetUID string) tg.UpdatesClass {
		u, _ := g.store.GetUserByUID(sessCtx, targetUID)
		var callObj tg.GroupCallClass
		if discarded {
			callObj = &tg.GroupCallDiscarded{
				ID:         meta.IntID,
				AccessHash: meta.AccessHash,
				Duration:   durationSec,
			}
		} else {
			callObj = g.buildTGGroupCallObject(sessCtx, meta, gc, u, grp)
		}
		var chats []tg.ChatClass
		if u != nil {
			if ch := g.mapChannel(sessCtx, grp, u.UID); ch != nil {
				chats = append(chats, ch)
			}
		}
		return &tg.Updates{
			Updates: []tg.UpdateClass{
				&tg.UpdateGroupCall{
					Peer: peer,
					Call: callObj,
				},
			},
			Chats: chats,
			Date:  int(time.Now().Unix()),
		}
	})
}

func (g *Gateway) broadcastMTGroupCallParticipants(ctx context.Context, exclude sessionKey, grp *models.Group, meta *mtGroupCallMeta, gc *models.GroupCall, leftUID string, leftSource int) {
	var leftPeers map[string]int
	if leftUID != "" {
		leftPeers = map[string]int{leftUID: leftSource}
	}
	g.broadcastMTGroupCallParticipantsWithLeft(ctx, exclude, grp, meta, gc, leftPeers)
}

func (g *Gateway) broadcastMTGroupCallParticipantsWithLeft(ctx context.Context, exclude sessionKey, grp *models.Group, meta *mtGroupCallMeta, gc *models.GroupCall, leftPeers map[string]int) {
	if grp == nil {
		return
	}
	uids := g.groupMemberUIDs(ctx, grp.GroupID, nil)
	if len(uids) == 0 {
		return
	}
	inCall := &tg.InputGroupCall{ID: meta.IntID, AccessHash: meta.AccessHash}
	g.pushUpdatesToUsers(uids, exclude, func(sessCtx context.Context, targetUID string) tg.UpdatesClass {
		u, _ := g.store.GetUserByUID(sessCtx, targetUID)
		parts, users, ver := g.buildTGGroupCallParticipants(sessCtx, meta, gc, u)
		if len(leftPeers) > 0 {
			seenUserIDs := make(map[int64]struct{}, len(users))
			for _, uc := range users {
				if tu, ok := uc.(*tg.User); ok && tu != nil {
					seenUserIDs[tu.ID] = struct{}{}
				}
			}
			nowSec := int(time.Now().Unix())
			for leftUID, leftSource := range leftPeers {
				if leftUID == "" {
					continue
				}
				leftTGID := g.idMap.UserID(sessCtx, g.store, leftUID)
				if lu, err := g.store.GetUserByUID(sessCtx, leftUID); err == nil && lu != nil {
					tu := g.mapUser(sessCtx, lu, targetUID, lu.UID == targetUID)
					leftTGID = tu.ID
					if _, dup := seenUserIDs[tu.ID]; !dup {
						seenUserIDs[tu.ID] = struct{}{}
						users = append(users, tu)
					}
				}
				src := leftSource
				if src == 0 {
					src = deterministicPeerSSRC(gc.CallID, leftUID)
				}
				parts = append(parts, tg.GroupCallParticipant{
					Left:   true,
					Self:   leftUID == targetUID,
					Peer:   &tg.PeerUser{UserID: leftTGID},
					Date:   nowSec,
					Source: src,
				})
			}
		}
		return &tg.Updates{
			Updates: []tg.UpdateClass{
				&tg.UpdateGroupCallParticipants{
					Call:         inCall,
					Participants: parts,
					Version:      ver,
				},
			},
			Users: users,
			Date:  int(time.Now().Unix()),
		}
	})
}

// pushHubGroupCallEvent notifies Web A (via wshub.Hub) of MTProto-originated group call state changes.
// MUST be called strictly outside g.groupCallsMu; carries origin="mtproto" to prevent MTProto bridge echo loops.
func (g *Gateway) pushHubGroupCallEvent(ctx context.Context, eventType string, grp *models.Group, gc *models.GroupCall) {
	if g.hub == nil || gc == nil {
		return
	}
	groupID := gc.GroupID
	if groupID == "" && grp != nil {
		groupID = grp.GroupID
	}
	if groupID == "" {
		return
	}
	uids := g.groupMemberUIDs(ctx, groupID, nil)
	if len(uids) == 0 {
		return
	}
	payload, err := json.Marshal(map[string]any{
		"call":   gc,
		"origin": "mtproto",
	})
	if err != nil {
		return
	}
	g.hub.PushToUIDs(uids, wshub.Event{
		Type:        eventType,
		ChannelID:   groupID,
		ChannelType: models.ChannelTypeGroup,
		Payload:     payload,
		Timestamp:   time.Now().UnixMilli(),
	})
}

func mapSFUErrorToTG(err error) error {
	var se *sfu.SFUError
	if errors.As(err, &se) {
		switch se.Code {
		case sfu.ErrCodeParticipantsTooMuch:
			return tgerr.New(400, "GROUPCALL_PARTICIPANTS_TOO_MUCH")
		case sfu.ErrCodeVideoLimitExceeded:
			return tgerr.New(400, "GROUPCALL_VIDEO_TOO_MUCH")
		case sfu.ErrCodeRoomNotFound:
			return tgerr.New(400, "GROUPCALL_INVALID")
		case sfu.ErrCodePeerNotFound:
			return tgerr.New(400, "GROUPCALL_JOIN_MISSING")
		case sfu.ErrCodeInvalidPayload:
			return tgerr.New(400, "DATA_JSON_INVALID")
		}
	}
	return tgerr.New(503, "GROUPCALL_SFU_UNAVAILABLE")
}

// handleGroupCallsRPC implements all 14 official Telegram MTProto phone.*GroupCall RPCs
// backed by fadianbao-sfu (Go Pion Telegram-Native SFU) and unified with Web A group calls.
func (g *Gateway) handleGroupCallsRPC(r *reqCtx, id uint32) (bin.Encoder, bool, error) {
	switch id {
	case tg.PhoneCreateGroupCallRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.PhoneCreateGroupCallRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_group_call") {
			return nil, true, tgerr.New(403, "GROUPCALL_FORBIDDEN")
		}
		gid, grp, err := g.resolveGroupPeer(r.ctx, me, req.Peer)
		if err != nil {
			return nil, true, err
		}
		if !models.IsAdminRole(me.Role) {
			if !g.store.IsGroupMember(r.ctx, gid, me.UID) || g.store.IsGroupBanned(r.ctx, gid, me.UID) {
				return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
			}
			if grp.Kind == models.GroupKindChannel && !g.isGroupManager(r.ctx, grp, me) {
				return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
			}
		}
		title := strings.TrimSpace(req.Title)
		if title == "" {
			title = grp.Name + " 语音房"
		}
		gc, err := g.store.CreateOrGetGroupCall(r.ctx, gid, me.UID, title, false)
		if err != nil {
			return nil, true, tgerr.New(500, "GROUPCALL_CREATE_FAILED")
		}
		schedDate, hasSchedDate := req.GetScheduleDate()
		msgsEnabled, hasOverride := g.loadGroupCallMessagesEnabled(r.ctx, gc.CallID)
		g.groupCallsMu.Lock()
		meta := g.ensureGroupCallMetaLocked(gc, msgsEnabled, hasOverride)
		meta.Title = title
		if hasSchedDate && schedDate > 0 {
			meta.ScheduleDate = schedDate
		}
		meta.Version++
		g.groupCallsMu.Unlock()

		// Persist GroupCall IntID, Title, JoinMuted, Version, IsActive to Postgres/store.
		g.persistGroupCallMeta(r.ctx, meta, gc)
		if refreshed, rErr := g.store.GetGroupCall(r.ctx, gc.CallID); rErr == nil && refreshed != nil {
			gc = refreshed
		}

		if sc := g.groupCallSFUClient(); sc != nil {
			_, _ = sc.CreateRoom(r.ctx, sfu.CreateRoomRequest{RoomID: gc.CallID, Title: title})
		}
		g.broadcastMTGroupCallUpdate(r.ctx, reqSessionKey(r), grp, meta, gc, false, 0)
		g.pushHubGroupCallEvent(r.ctx, "group_call.updated", grp, gc)
		chanTGID := g.idMap.GroupID(r.ctx, g.store, gid)
		callObj := g.buildTGGroupCallObject(r.ctx, meta, gc, me, grp)
		var chats []tg.ChatClass
		if ch := g.mapChannel(r.ctx, grp, me.UID); ch != nil {
			chats = append(chats, ch)
		}
		return &tg.Updates{
			Updates: []tg.UpdateClass{
				&tg.UpdateGroupCall{
					Peer: &tg.PeerChannel{ChannelID: chanTGID},
					Call: callObj,
				},
			},
			Chats: chats,
			Date:  int(time.Now().Unix()),
		}, true, nil

	case tg.PhoneGetGroupCallRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.PhoneGetGroupCallRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		meta, gc, err := g.lookupGroupCallMeta(r.ctx, req.Call)
		if err != nil {
			return nil, true, err
		}
		grp, _ := g.store.GetGroup(r.ctx, gc.GroupID)
		if grp != nil && !models.IsAdminRole(me.Role) && (!g.store.IsGroupMember(r.ctx, grp.GroupID, me.UID) || g.store.IsGroupBanned(r.ctx, grp.GroupID, me.UID)) {
			return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
		}
		parts, users, _ := g.buildTGGroupCallParticipants(r.ctx, meta, gc, me)
		var chats []tg.ChatClass
		if grp != nil {
			if ch := g.mapChannel(r.ctx, grp, me.UID); ch != nil {
				chats = append(chats, ch)
			}
		}
		return &tg.PhoneGroupCall{
			Call:         g.buildTGGroupCallObject(r.ctx, meta, gc, me, grp),
			Participants: parts,
			Chats:        chats,
			Users:        users,
		}, true, nil

	case tg.PhoneJoinGroupCallRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.PhoneJoinGroupCallRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_group_call") {
			return nil, true, tgerr.New(403, "GROUPCALL_FORBIDDEN")
		}
		meta, gc, err := g.lookupGroupCallMeta(r.ctx, req.Call)
		if err != nil {
			return nil, true, err
		}
		grp, _ := g.store.GetGroup(r.ctx, gc.GroupID)
		if grp != nil && !models.IsAdminRole(me.Role) && (!g.store.IsGroupMember(r.ctx, grp.GroupID, me.UID) || g.store.IsGroupBanned(r.ctx, grp.GroupID, me.UID)) {
			return nil, true, tgerr.New(403, "GROUPCALL_FORBIDDEN")
		}
		allowVideo := g.isFeatureAllowed(r.ctx, me, "allow_video_call")
		allowScreen := g.isFeatureAllowed(r.ctx, me, "allow_screen_share")
		videoJoined := allowVideo || allowScreen
		wantVideo := !req.VideoStopped && allowVideo

		var parsedPayload sfu.GroupJoinPayload
		rawParams := strings.TrimSpace(req.Params.Data)
		if rawParams != "" {
			_ = json.Unmarshal([]byte(rawParams), &parsedPayload)
		}
		src := int(int32(parsedPayload.SSRC))
		if src == 0 && parsedPayload.Audio != nil && parsedPayload.Audio.SSRC != 0 {
			src = int(int32(parsedPayload.Audio.SSRC))
		}
		if src == 0 {
			src = deterministicPeerSSRC(gc.CallID, me.UID)
		}

		isMgrOrAdmin := (grp != nil && g.isGroupManager(r.ctx, grp, me)) || models.IsAdminRole(me.Role)
		g.groupCallsMu.RLock()
		joinMuted := gc.JoinMuted || meta.JoinMuted
		g.groupCallsMu.RUnlock()
		wasAdminMuted := false
		for _, sp := range gc.Participants {
			if sp.UID == me.UID && sp.IsMuted && !sp.CanSelfUnmute {
				wasAdminMuted = true
				break
			}
		}
		forceMuted := !isMgrOrAdmin && (joinMuted || wasAdminMuted)
		effectiveMuted := req.Muted || forceMuted
		canSelfUnmute := isMgrOrAdmin || (!joinMuted && !wasAdminMuted)

		var connRespJSON string
		sc := g.groupCallSFUClient()
		if sc == nil {
			return nil, true, tgerr.New(503, "GROUPCALL_SFU_UNAVAILABLE")
		}
		_, _ = sc.CreateRoom(r.ctx, sfu.CreateRoomRequest{RoomID: gc.CallID, Title: gc.Title})
		joinResp, sfuErr := sc.JoinTelegramPeer(r.ctx, gc.CallID, sfu.JoinTelegramPeerRequest{
			PeerID:               me.UID,
			UserID:               me.UID,
			Muted:                effectiveMuted,
			HasVideo:             wantVideo,
			OfferIncludeVideo:    true,
			DisallowVideo:        !allowVideo,
			DisallowPresentation: !allowScreen,
			ParamsJSON:           rawParams,
		})
		if sfuErr != nil {
			return nil, true, mapSFUErrorToTG(sfuErr)
		}
		connRespJSON = joinResp.ResponseJSON

		outAudioSSRC := joinResp.Participant.OutboundAudioSSRC
		if outAudioSSRC == 0 {
			outAudioSSRC = joinResp.Participant.AudioSSRC
		}
		if outAudioSSRC != 0 {
			src = int(int32(outAudioSSRC))
		} else {
			outAudioSSRC = uint32(int32(src))
		}

		videoGroups := filterNonAudioSSRCGroups(joinResp.Participant.VideoSSRCGroups, outAudioSSRC)
		videoSSRCs := filterNonAudioSSRCs(joinResp.Participant.VideoSSRCs, outAudioSSRC)
		if len(videoGroups) == 0 && len(videoSSRCs) == 0 {
			videoGroups, videoSSRCs = collectMTJoinSSRCGroups(parsedPayload, outAudioSSRC)
		}

		updated, err := g.store.JoinGroupCall(r.ctx, gc.CallID, me.UID, effectiveMuted, wantVideo)
		if err != nil {
			_, _ = sc.LeavePeer(r.ctx, gc.CallID, sfu.LeavePeerRequest{PeerID: me.UID})
			return nil, true, tgerr.New(500, "GROUPCALL_JOIN_FAILED")
		}
		nowUnix := int(time.Now().Unix())
		g.groupCallsMu.Lock()
		pm := &mtGroupCallPeerMeta{
			UID:               me.UID,
			Source:            src,
			OutboundAudioSSRC: outAudioSSRC,
			VideoSSRCs:        videoSSRCs,
			VideoSSRCGroups:   cloneMTSSRCGroups(videoGroups),
			Muted:             effectiveMuted,
			CanSelfUnmute:     canSelfUnmute,
			VideoJoined:       videoJoined,
			VideoOn:           wantVideo,
			Volume:            10000,
			JoinedAt:          nowUnix,
			ActiveDate:        nowUnix,
		}
		meta.Peers[me.UID] = pm
		meta.Version++
		ver := meta.Version
		pmCopy := *pm
		g.groupCallsMu.Unlock()

		g.persistGroupCallParticipantMeta(r.ctx, gc.CallID, &pmCopy, false)
		g.persistGroupCallMeta(r.ctx, meta, updated)
		if refreshed, rErr := g.store.GetGroupCall(r.ctx, gc.CallID); rErr == nil && refreshed != nil {
			updated = refreshed
		}

		g.broadcastMTGroupCallParticipants(r.ctx, reqSessionKey(r), grp, meta, updated, "", 0)
		g.pushHubGroupCallEvent(r.ctx, "group_call.updated", grp, updated)
		parts, users, _ := g.buildTGGroupCallParticipants(r.ctx, meta, updated, me)
		var chats []tg.ChatClass
		if grp != nil {
			if ch := g.mapChannel(r.ctx, grp, me.UID); ch != nil {
				chats = append(chats, ch)
			}
		}
		chanTGID := g.idMap.GroupID(r.ctx, g.store, gc.GroupID)
		return &tg.Updates{
			Updates: []tg.UpdateClass{
				&tg.UpdateGroupCallConnection{
					Presentation: false,
					Params:       tg.DataJSON{Data: connRespJSON},
				},
				&tg.UpdateGroupCall{
					Peer: &tg.PeerChannel{ChannelID: chanTGID},
					Call: g.buildTGGroupCallObject(r.ctx, meta, updated, me, grp),
				},
				&tg.UpdateGroupCallParticipants{
					Call:         &tg.InputGroupCall{ID: meta.IntID, AccessHash: meta.AccessHash},
					Participants: parts,
					Version:      ver,
				},
			},
			Chats: chats,
			Users: users,
			Date:  nowUnix,
		}, true, nil

	case tg.PhoneLeaveGroupCallRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.PhoneLeaveGroupCallRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		meta, gc, err := g.lookupGroupCallMeta(r.ctx, req.Call)
		if err != nil {
			return &tg.Updates{Date: int(time.Now().Unix())}, true, nil
		}
		grp, _ := g.store.GetGroup(r.ctx, gc.GroupID)
		inCall := false
		for _, sp := range gc.Participants {
			if sp.UID == me.UID {
				inCall = true
				break
			}
		}
		if !inCall {
			if grp != nil && !models.IsAdminRole(me.Role) && (!g.store.IsGroupMember(r.ctx, grp.GroupID, me.UID) || g.store.IsGroupBanned(r.ctx, grp.GroupID, me.UID)) {
				return nil, true, tgerr.New(403, "GROUPCALL_FORBIDDEN")
			}
			return &tg.Updates{Date: int(time.Now().Unix())}, true, nil
		}
		if sc := g.groupCallSFUClient(); sc != nil {
			_, _ = sc.LeavePeer(r.ctx, gc.CallID, sfu.LeavePeerRequest{PeerID: me.UID})
		}
		g.groupCallsMu.Lock()
		leftSrc := req.Source
		if pm := meta.Peers[me.UID]; pm != nil {
			if leftSrc == 0 {
				leftSrc = pm.Source
			}
			delete(meta.Peers, me.UID)
		}
		meta.Version++
		g.groupCallsMu.Unlock()

		updated, _ := g.store.LeaveGroupCall(r.ctx, gc.CallID, me.UID)
		nowSec := int(time.Now().Unix())
		if updated != nil && !updated.IsActive {
			if sc := g.groupCallSFUClient(); sc != nil {
				_, _ = sc.DeleteRoom(r.ctx, gc.CallID)
			}
			g.persistGroupCallMeta(r.ctx, meta, updated)
			g.groupCallsMu.Lock()
			delete(g.groupCallByID, meta.IntID)
			delete(g.groupCallByCallID, meta.CallID)
			g.groupCallsMu.Unlock()
			dur := nowSec - meta.CreatedAt
			if dur < 0 {
				dur = 0
			}
			g.broadcastMTGroupCallUpdate(r.ctx, reqSessionKey(r), grp, meta, updated, true, dur)
			g.pushHubGroupCallEvent(r.ctx, "group_call.ended", grp, updated)
			var chats []tg.ChatClass
			if grp != nil {
				if ch := g.mapChannel(r.ctx, grp, me.UID); ch != nil {
					chats = append(chats, ch)
				}
			}
			return &tg.Updates{
				Updates: []tg.UpdateClass{
					&tg.UpdateGroupCall{
						Peer: &tg.PeerChannel{ChannelID: g.idMap.GroupID(r.ctx, g.store, gc.GroupID)},
						Call: &tg.GroupCallDiscarded{
							ID:         meta.IntID,
							AccessHash: meta.AccessHash,
							Duration:   dur,
						},
					},
				},
				Chats: chats,
				Date:  nowSec,
			}, true, nil
		} else if updated != nil {
			g.persistGroupCallMeta(r.ctx, meta, updated)
			g.broadcastMTGroupCallParticipants(r.ctx, reqSessionKey(r), grp, meta, updated, me.UID, leftSrc)
			g.pushHubGroupCallEvent(r.ctx, "group_call.updated", grp, updated)
			src := leftSrc
			if src == 0 {
				src = deterministicPeerSSRC(gc.CallID, me.UID)
			}
			meTG := g.mapUser(r.ctx, me, me.UID, true)
			g.groupCallsMu.RLock()
			ver := meta.Version
			g.groupCallsMu.RUnlock()
			return &tg.Updates{
				Updates: []tg.UpdateClass{
					&tg.UpdateGroupCallParticipants{
						Call: &tg.InputGroupCall{ID: meta.IntID, AccessHash: meta.AccessHash},
						Participants: []tg.GroupCallParticipant{
							{
								Left:   true,
								Self:   true,
								Peer:   &tg.PeerUser{UserID: meTG.ID},
								Date:   nowSec,
								Source: src,
							},
						},
						Version: ver,
					},
				},
				Users: []tg.UserClass{meTG},
				Date:  nowSec,
			}, true, nil
		}
		return &tg.Updates{Date: nowSec}, true, nil

	case tg.PhoneDiscardGroupCallRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.PhoneDiscardGroupCallRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		meta, gc, err := g.lookupGroupCallMeta(r.ctx, req.Call)
		if err != nil {
			return nil, true, err
		}
		grp, _ := g.store.GetGroup(r.ctx, gc.GroupID)
		if grp != nil && !models.IsAdminRole(me.Role) && (!g.store.IsGroupMember(r.ctx, grp.GroupID, me.UID) || g.store.IsGroupBanned(r.ctx, grp.GroupID, me.UID)) {
			return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
		}
		if gc.CreatorUID != me.UID && (grp == nil || !g.isGroupManager(r.ctx, grp, me)) && !models.IsAdminRole(me.Role) {
			return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
		}
		if sc := g.groupCallSFUClient(); sc != nil {
			_, _ = sc.DeleteRoom(r.ctx, gc.CallID)
		}
		_ = g.store.EndGroupCall(r.ctx, gc.CallID)
		now := time.Now().UTC()
		gc.IsActive = false
		gc.EndedAt = &now
		g.persistGroupCallMeta(r.ctx, meta, gc)
		g.groupCallsMu.Lock()
		delete(g.groupCallByID, meta.IntID)
		delete(g.groupCallByCallID, meta.CallID)
		g.groupCallsMu.Unlock()

		dur := int(time.Now().Unix()) - meta.CreatedAt
		if dur < 0 {
			dur = 0
		}
		g.broadcastMTGroupCallUpdate(r.ctx, reqSessionKey(r), grp, meta, gc, true, dur)
		g.pushHubGroupCallEvent(r.ctx, "group_call.ended", grp, gc)
		chanTGID := g.idMap.GroupID(r.ctx, g.store, gc.GroupID)
		return &tg.Updates{
			Updates: []tg.UpdateClass{
				&tg.UpdateGroupCall{
					Peer: &tg.PeerChannel{ChannelID: chanTGID},
					Call: &tg.GroupCallDiscarded{
						ID:         meta.IntID,
						AccessHash: meta.AccessHash,
						Duration:   dur,
					},
				},
			},
			Date: int(time.Now().Unix()),
		}, true, nil

	case tg.PhoneGetGroupParticipantsRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.PhoneGetGroupParticipantsRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		meta, gc, err := g.lookupGroupCallMeta(r.ctx, req.Call)
		if err != nil {
			return nil, true, err
		}
		grp, _ := g.store.GetGroup(r.ctx, gc.GroupID)
		if grp != nil && !models.IsAdminRole(me.Role) && (!g.store.IsGroupMember(r.ctx, grp.GroupID, me.UID) || g.store.IsGroupBanned(r.ctx, grp.GroupID, me.UID)) {
			return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
		}

		detailed, allUsersMap, ver := g.buildTGGroupCallParticipantsDetailed(r.ctx, meta, gc, me)
		var matched []builtGroupCallParticipant
		nextOffset := ""
		totalCount := len(detailed)

		if len(req.Sources) > 0 {
			// P0-SFU-3: Deterministic SSRC lookup across audio, outbound audio, video, and presentation SSRCs.
			wantSources := make(map[uint32]struct{}, len(req.Sources))
			for _, s := range req.Sources {
				if s != 0 {
					wantSources[uint32(int32(s))] = struct{}{}
				}
			}
			for _, d := range detailed {
				hit := false
				for ws := range wantSources {
					if _, ok := d.sources[ws]; ok {
						hit = true
						break
					}
				}
				if hit {
					matched = append(matched, d)
				}
			}
			totalCount = len(matched)
		} else if len(req.IDs) > 0 {
			wantUIDs := make(map[string]struct{}, len(req.IDs))
			for _, ip := range req.IDs {
				if rp, rErr := g.resolveInputPeer(r.ctx, me, ip); rErr == nil && rp != nil && rp.ChannelType == models.ChannelTypePerson && rp.TargetID != "" {
					wantUIDs[rp.TargetID] = struct{}{}
				}
			}
			for _, d := range detailed {
				if _, ok := wantUIDs[d.uid]; ok {
					matched = append(matched, d)
				}
			}
			totalCount = len(matched)
		} else {
			start := 0
			if off := strings.TrimSpace(req.Offset); off != "" {
				if n, pErr := strconv.Atoi(off); pErr == nil && n > 0 {
					start = n
				}
			}
			if start > len(detailed) {
				start = len(detailed)
			}
			end := len(detailed)
			if req.Limit > 0 && start+req.Limit < end {
				end = start + req.Limit
				nextOffset = strconv.Itoa(end)
			}
			matched = detailed[start:end]
		}

		parts := make([]tg.GroupCallParticipant, 0, len(matched))
		filteredUsers := make(map[int64]*tg.User, len(matched))
		for _, d := range matched {
			parts = append(parts, d.gp)
			if u, ok := allUsersMap[d.tgUID]; ok && u != nil {
				filteredUsers[d.tgUID] = u
			}
		}

		var chats []tg.ChatClass
		if grp != nil {
			if ch := g.mapChannel(r.ctx, grp, me.UID); ch != nil {
				chats = append(chats, ch)
			}
		}
		return &tg.PhoneGroupParticipants{
			Count:        totalCount,
			Participants: parts,
			NextOffset:   nextOffset,
			Chats:        chats,
			Users:        mapValuesUsers(filteredUsers),
			Version:      ver,
		}, true, nil

	case tg.PhoneEditGroupCallParticipantRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.PhoneEditGroupCallParticipantRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_group_call") {
			return nil, true, tgerr.New(403, "GROUPCALL_FORBIDDEN")
		}
		meta, gc, err := g.lookupGroupCallMeta(r.ctx, req.Call)
		if err != nil {
			return nil, true, err
		}
		grp, _ := g.store.GetGroup(r.ctx, gc.GroupID)
		if grp != nil && !models.IsAdminRole(me.Role) && (!g.store.IsGroupMember(r.ctx, grp.GroupID, me.UID) || g.store.IsGroupBanned(r.ctx, grp.GroupID, me.UID)) {
			return nil, true, tgerr.New(403, "GROUPCALL_FORBIDDEN")
		}
		targetUID := me.UID
		if req.Participant != nil {
			if _, isEmpty := req.Participant.(*tg.InputPeerEmpty); !isEmpty {
				rp, rErr := g.resolveInputPeer(r.ctx, me, req.Participant)
				if rErr != nil || rp == nil || rp.ChannelType != models.ChannelTypePerson || rp.TargetID == "" {
					return nil, true, tgerr.New(400, "USER_ID_INVALID")
				}
				targetUID = rp.TargetID
			}
		}
		isMgrOrAdmin := (grp != nil && g.isGroupManager(r.ctx, grp, me)) || models.IsAdminRole(me.Role)
		onlyVolumeEdit := req.Flags.Has(1) && !req.Flags.Has(0) && !req.Flags.Has(2) && !req.Flags.Has(3) && !req.Flags.Has(4) && !req.Flags.Has(5)
		if targetUID != me.UID && !isMgrOrAdmin && !onlyVolumeEdit {
			return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
		}

		var existingP models.GroupCallParticipant
		targetInCall := false
		for _, sp := range gc.Participants {
			if sp.UID == targetUID {
				existingP = sp
				targetInCall = true
				break
			}
		}
		if !targetInCall {
			return nil, true, tgerr.New(400, "USER_NOT_PARTICIPANT")
		}
		// SRV-07: Non-admin editing another participant's playback volume is strictly local-only;
		// acknowledge without mutating shared pm.Volume, persisting to store, bumping Version, or broadcasting.
		if targetUID != me.UID && !isMgrOrAdmin && onlyVolumeEdit {
			return &tg.Updates{Date: int(time.Now().Unix())}, true, nil
		}

		var mutedPtr, handPtr, videoPtr *bool
		if req.Flags.Has(0) {
			v := req.Muted
			mutedPtr = &v
		}
		// SRV-06: Enforce admin mute / join_muted (can_self_unmute=false) against non-admin self-unmute.
		if mutedPtr != nil && !*mutedPtr && targetUID == me.UID && !isMgrOrAdmin && existingP.IsMuted && !existingP.CanSelfUnmute {
			return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
		}
		if req.Flags.Has(2) {
			v := req.RaiseHand
			handPtr = &v
		}
		targetUser := me
		if targetUID != me.UID {
			if tu, uErr := g.store.GetUserByUID(r.ctx, targetUID); uErr == nil && tu != nil {
				targetUser = tu
			}
		}
		disallowVideo := !g.isFeatureAllowed(r.ctx, targetUser, "allow_video_call")
		if req.Flags.Has(3) {
			v := !req.VideoStopped
			if v && (!g.isFeatureAllowed(r.ctx, me, "allow_video_call") || disallowVideo) {
				if sc := g.groupCallSFUClient(); sc != nil && disallowVideo {
					dTrue := true
					_, _ = sc.UpdatePeerMedia(r.ctx, gc.CallID, sfu.UpdatePeerMediaRequest{
						PeerID:        targetUID,
						DisallowVideo: &dTrue,
					})
				}
				return nil, true, tgerr.New(403, "VIDEO_CALL_FORBIDDEN")
			}
			videoPtr = &v
		}

		// Enforce SFU maxVideo=9 quota and refresh peer disallowVideo flag live on video toggle.
		var sfuUpdatedPeer *sfu.ParticipantState
		if videoPtr != nil {
			if sc := g.groupCallSFUClient(); sc != nil {
				if medResp, sfuErr := sc.UpdatePeerMedia(r.ctx, gc.CallID, sfu.UpdatePeerMediaRequest{
					PeerID:        targetUID,
					HasVideo:      videoPtr,
					DisallowVideo: &disallowVideo,
				}); sfuErr != nil {
					var se *sfu.SFUError
					if errors.As(sfuErr, &se) && se.Code == sfu.ErrCodeVideoLimitExceeded {
						return nil, true, mapSFUErrorToTG(sfuErr)
					}
				} else if medResp != nil {
					ps := medResp.Participant
					sfuUpdatedPeer = &ps
				}
			}
		}

		updated, err := g.store.UpdateGroupCallParticipant(r.ctx, gc.CallID, targetUID, mutedPtr, handPtr, nil, videoPtr)
		if err != nil {
			return nil, true, tgerr.New(400, "USER_NOT_PARTICIPANT")
		}

		// Locate authoritative store participant row; reject if absent so volume/pause-only edits
		// can NEVER upsert a phantom non-participant row into PostgresStore.
		var storeP models.GroupCallParticipant
		for _, sp := range updated.Participants {
			if sp.UID == targetUID {
				storeP = sp
				break
			}
		}
		if storeP.UID == "" {
			return nil, true, tgerr.New(400, "USER_NOT_PARTICIPANT")
		}

		if mutedPtr != nil {
			if sc := g.groupCallSFUClient(); sc != nil {
				_, _ = sc.SetPeerMute(r.ctx, gc.CallID, sfu.SetPeerMuteRequest{PeerID: targetUID, Muted: *mutedPtr})
			}
		}

		g.groupCallsMu.Lock()
		hydrated := hydratePeerMetaFromStore(updated, storeP)
		if prevPM := meta.Peers[targetUID]; prevPM != nil {
			hydrated.VolumeByAdmin = prevPM.VolumeByAdmin
			hydrated.VideoJoined = prevPM.VideoJoined
			if prevPM.ActiveDate > hydrated.ActiveDate {
				hydrated.ActiveDate = prevPM.ActiveDate
			}
		}
		pm := hydrated
		meta.Peers[targetUID] = pm
		if mutedPtr != nil {
			pm.Muted = *mutedPtr
			if targetUID != me.UID && *mutedPtr {
				pm.CanSelfUnmute = false
			} else if !*mutedPtr {
				pm.CanSelfUnmute = true
			}
		}
		if req.Flags.Has(1) {
			pm.Volume = clampGroupCallVolume(req.Volume)
			if targetUID != me.UID && isMgrOrAdmin {
				pm.VolumeByAdmin = true
			}
		}
		if handPtr != nil {
			if *handPtr {
				pm.RaiseHandRating = time.Now().UnixNano()
			} else {
				pm.RaiseHandRating = 0
			}
		}
		if videoPtr != nil {
			pm.VideoOn = *videoPtr
			if sfuUpdatedPeer != nil {
				audioU32 := uint32(int32(pm.Source))
				if len(sfuUpdatedPeer.VideoSSRCs) > 0 {
					pm.VideoSSRCs = filterNonAudioSSRCs(sfuUpdatedPeer.VideoSSRCs, audioU32)
				}
				if len(sfuUpdatedPeer.VideoSSRCGroups) > 0 {
					pm.VideoSSRCGroups = filterNonAudioSSRCGroups(sfuUpdatedPeer.VideoSSRCGroups, audioU32)
				}
			}
		}
		if req.Flags.Has(4) {
			pm.VideoPaused = req.VideoPaused
		}
		if req.Flags.Has(5) {
			pm.PresentationPaused = req.PresentationPaused
		}
		meta.Version++
		ver := meta.Version
		pmCopy := *pm
		g.groupCallsMu.Unlock()

		isHandRaised := storeP.IsHandRaised
		if handPtr != nil {
			isHandRaised = *handPtr
		}
		g.persistGroupCallParticipantMeta(r.ctx, gc.CallID, &pmCopy, isHandRaised)
		g.persistGroupCallMeta(r.ctx, meta, updated)
		if refreshed, rErr := g.store.GetGroupCall(r.ctx, gc.CallID); rErr == nil && refreshed != nil {
			updated = refreshed
		}

		g.broadcastMTGroupCallParticipants(r.ctx, reqSessionKey(r), grp, meta, updated, "", 0)
		g.pushHubGroupCallEvent(r.ctx, "group_call.updated", grp, updated)
		parts, users, _ := g.buildTGGroupCallParticipants(r.ctx, meta, updated, me)
		return &tg.Updates{
			Updates: []tg.UpdateClass{
				&tg.UpdateGroupCallParticipants{
					Call:         &tg.InputGroupCall{ID: meta.IntID, AccessHash: meta.AccessHash},
					Participants: parts,
					Version:      ver,
				},
			},
			Users: users,
			Date:  int(time.Now().Unix()),
		}, true, nil

	case tg.PhoneEditGroupCallTitleRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.PhoneEditGroupCallTitleRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		meta, gc, err := g.lookupGroupCallMeta(r.ctx, req.Call)
		if err != nil {
			return nil, true, err
		}
		grp, _ := g.store.GetGroup(r.ctx, gc.GroupID)
		if grp != nil && !models.IsAdminRole(me.Role) && (!g.store.IsGroupMember(r.ctx, grp.GroupID, me.UID) || g.store.IsGroupBanned(r.ctx, grp.GroupID, me.UID)) {
			return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
		}
		if gc.CreatorUID != me.UID && (grp == nil || !g.isGroupManager(r.ctx, grp, me)) && !models.IsAdminRole(me.Role) {
			return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
		}
		newTitle := strings.TrimSpace(req.Title)
		if err := g.store.UpdateGroupCallTitle(r.ctx, gc.CallID, newTitle); err != nil {
			return nil, true, tgerr.New(400, "GROUPCALL_INVALID")
		}
		g.groupCallsMu.Lock()
		meta.Title = newTitle
		meta.Version++
		g.groupCallsMu.Unlock()
		gc.Title = newTitle
		if refreshed, rErr := g.store.GetGroupCall(r.ctx, gc.CallID); rErr == nil && refreshed != nil {
			gc = refreshed
		}
		g.broadcastMTGroupCallUpdate(r.ctx, reqSessionKey(r), grp, meta, gc, false, 0)
		g.pushHubGroupCallEvent(r.ctx, "group_call.updated", grp, gc)
		return &tg.Updates{
			Updates: []tg.UpdateClass{
				&tg.UpdateGroupCall{
					Peer: &tg.PeerChannel{ChannelID: g.idMap.GroupID(r.ctx, g.store, gc.GroupID)},
					Call: g.buildTGGroupCallObject(r.ctx, meta, gc, me, grp),
				},
			},
			Date: int(time.Now().Unix()),
		}, true, nil

	case tg.PhoneToggleGroupCallSettingsRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.PhoneToggleGroupCallSettingsRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		meta, gc, err := g.lookupGroupCallMeta(r.ctx, req.Call)
		if err != nil {
			return nil, true, err
		}
		grp, _ := g.store.GetGroup(r.ctx, gc.GroupID)
		if grp != nil && !models.IsAdminRole(me.Role) && (!g.store.IsGroupMember(r.ctx, grp.GroupID, me.UID) || g.store.IsGroupBanned(r.ctx, grp.GroupID, me.UID)) {
			return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
		}
		if gc.CreatorUID != me.UID && (grp == nil || !g.isGroupManager(r.ctx, grp, me)) && !models.IsAdminRole(me.Role) {
			return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
		}
		if req.Flags.Has(0) {
			if err := g.store.UpdateGroupCallJoinMuted(r.ctx, gc.CallID, req.JoinMuted); err != nil {
				return nil, true, tgerr.New(400, "GROUPCALL_INVALID")
			}
		}
		allowComments := g.isFeatureAllowed(r.ctx, me, "allow_group_call_comments")
		var persistedMsgsEnabled *bool
		var newInviteHash string
		if req.ResetInviteHash {
			buf := make([]byte, 16)
			_, _ = rand.Read(buf)
			newInviteHash = hex.EncodeToString(buf)
		}
		g.groupCallsMu.Lock()
		if req.Flags.Has(0) {
			meta.JoinMuted = req.JoinMuted
		}
		if newInviteHash != "" {
			meta.InviteHash = newInviteHash
		}
		if req.Flags.Has(2) {
			if allowComments {
				meta.MessagesEnabled = req.MessagesEnabled
				v := req.MessagesEnabled
				persistedMsgsEnabled = &v
			} else {
				meta.MessagesEnabled = false
				v := false
				persistedMsgsEnabled = &v
			}
		} else if !allowComments {
			meta.MessagesEnabled = false
		}
		meta.Version++
		g.groupCallsMu.Unlock()
		if persistedMsgsEnabled != nil && g.store != nil {
			_ = g.store.SetSystemKV(r.ctx, "group_call_msgs_enabled:"+gc.CallID, strconv.FormatBool(*persistedMsgsEnabled))
		}
		if newInviteHash != "" && g.store != nil {
			_ = g.store.SetSystemKV(r.ctx, "group_call_invite_hash:"+gc.CallID, newInviteHash)
		}
		if refreshed, rErr := g.store.GetGroupCall(r.ctx, gc.CallID); rErr == nil && refreshed != nil {
			gc = refreshed
		}
		g.broadcastMTGroupCallUpdate(r.ctx, reqSessionKey(r), grp, meta, gc, false, 0)
		g.pushHubGroupCallEvent(r.ctx, "group_call.updated", grp, gc)
		return &tg.Updates{
			Updates: []tg.UpdateClass{
				&tg.UpdateGroupCall{
					Peer: &tg.PeerChannel{ChannelID: g.idMap.GroupID(r.ctx, g.store, gc.GroupID)},
					Call: g.buildTGGroupCallObject(r.ctx, meta, gc, me, grp),
				},
			},
			Date: int(time.Now().Unix()),
		}, true, nil

	case tg.PhoneCheckGroupCallRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.PhoneCheckGroupCallRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		meta, gc, err := g.lookupGroupCallMeta(r.ctx, req.Call)
		if err != nil {
			return nil, true, err
		}
		grp, _ := g.store.GetGroup(r.ctx, gc.GroupID)
		if grp != nil && !models.IsAdminRole(me.Role) && (!g.store.IsGroupMember(r.ctx, grp.GroupID, me.UID) || g.store.IsGroupBanned(r.ctx, grp.GroupID, me.UID)) {
			return nil, true, tgerr.New(403, "GROUPCALL_FORBIDDEN")
		}
		g.groupCallsMu.RLock()
		pm := meta.Peers[me.UID]
		var active []int
		if pm != nil {
			ownSources := map[uint32]struct{}{}
			if pm.Source != 0 {
				ownSources[uint32(int32(pm.Source))] = struct{}{}
			}
			if pm.OutboundAudioSSRC != 0 {
				ownSources[pm.OutboundAudioSSRC] = struct{}{}
			}
			if pm.VideoOn {
				for _, vs := range pm.VideoSSRCs {
					ownSources[vs] = struct{}{}
				}
			}
			if pm.Presenting {
				if pm.PresentationSource != 0 {
					ownSources[uint32(int32(pm.PresentationSource))] = struct{}{}
				}
				for _, ps := range pm.PresentationSSRCs {
					ownSources[ps] = struct{}{}
				}
			}
			for _, s := range req.Sources {
				if _, ok := ownSources[uint32(int32(s))]; ok {
					active = append(active, s)
				}
			}
		}
		g.groupCallsMu.RUnlock()
		if pm == nil {
			return nil, true, tgerr.New(400, "GROUPCALL_JOIN_MISSING")
		}
		return &tg.IntVector{Elems: active}, true, nil

	case tg.PhoneJoinGroupCallPresentationRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.PhoneJoinGroupCallPresentationRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_group_call") {
			return nil, true, tgerr.New(403, "GROUPCALL_FORBIDDEN")
		}
		meta, gc, err := g.lookupGroupCallMeta(r.ctx, req.Call)
		if err != nil {
			return nil, true, err
		}
		grp, _ := g.store.GetGroup(r.ctx, gc.GroupID)
		if grp != nil && !models.IsAdminRole(me.Role) && (!g.store.IsGroupMember(r.ctx, grp.GroupID, me.UID) || g.store.IsGroupBanned(r.ctx, grp.GroupID, me.UID)) {
			return nil, true, tgerr.New(403, "GROUPCALL_FORBIDDEN")
		}
		inCall := false
		for _, sp := range gc.Participants {
			if sp.UID == me.UID {
				inCall = true
				break
			}
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_screen_share") {
			if inCall {
				if sc := g.groupCallSFUClient(); sc != nil {
					dTrue := true
					_, _ = sc.UpdatePeerMedia(r.ctx, gc.CallID, sfu.UpdatePeerMediaRequest{
						PeerID:               me.UID,
						DisallowPresentation: &dTrue,
					})
				}
			}
			return nil, true, tgerr.New(403, "SCREEN_SHARE_FORBIDDEN")
		}
		if !inCall {
			return nil, true, tgerr.New(400, "USER_NOT_PARTICIPANT")
		}
		sc := g.groupCallSFUClient()
		if sc == nil {
			return nil, true, tgerr.New(503, "GROUPCALL_SFU_UNAVAILABLE")
		}
		rawParams := strings.TrimSpace(req.Params.Data)
		var parsed sfu.GroupJoinPayload
		if rawParams != "" {
			_ = json.Unmarshal([]byte(rawParams), &parsed)
		}
		disallowScreen := false
		presResp, sfuErr := sc.JoinPresentation(r.ctx, gc.CallID, sfu.JoinPresentationRequest{
			PeerID:               me.UID,
			Action:               "join",
			Mode:                 sfu.PeerModeTelegram,
			DisallowPresentation: &disallowScreen,
			ParamsJSON:           rawParams,
		})
		if sfuErr != nil {
			return nil, true, mapSFUErrorToTG(sfuErr)
		}
		presTrue := true
		updated, uErr := g.store.UpdateGroupCallParticipant(r.ctx, gc.CallID, me.UID, nil, nil, &presTrue, nil)
		if uErr != nil || updated == nil {
			_, _ = sc.LeavePresentation(r.ctx, gc.CallID, sfu.LeavePresentationRequest{PeerID: me.UID})
			return nil, true, tgerr.New(400, "USER_NOT_PARTICIPANT")
		}
		var storeP models.GroupCallParticipant
		for _, sp := range updated.Participants {
			if sp.UID == me.UID {
				storeP = sp
				break
			}
		}
		if storeP.UID == "" {
			_, _ = sc.LeavePresentation(r.ctx, gc.CallID, sfu.LeavePresentationRequest{PeerID: me.UID})
			return nil, true, tgerr.New(400, "USER_NOT_PARTICIPANT")
		}

		// P0-SFU-3 & NEW-F3: Hydrate from authoritative Store participant (never clobbering
		// Web A Source/IsVideoOn/VideoSSRCs when meta.Peers[me.UID] is nil) and extract REAL
		// presentation video SSRCs without polluting Presentation with main audio SSRC.
		g.groupCallsMu.Lock()
		hydrated := hydratePeerMetaFromStore(updated, storeP)
		if prevPM := meta.Peers[me.UID]; prevPM != nil {
			hydrated.VolumeByAdmin = prevPM.VolumeByAdmin
			hydrated.VideoJoined = prevPM.VideoJoined
			if prevPM.ActiveDate > hydrated.ActiveDate {
				hydrated.ActiveDate = prevPM.ActiveDate
			}
		}
		pm := hydrated
		meta.Peers[me.UID] = pm
		audioU32 := uint32(int32(pm.Source))
		presGroups := filterNonAudioSSRCGroups(presResp.Participant.PresentationSSRCGroups, audioU32)
		presSSRCs := filterNonAudioSSRCs(presResp.Participant.PresentationSSRCs, audioU32)
		if len(presGroups) == 0 && len(presSSRCs) == 0 {
			presGroups, presSSRCs = collectMTJoinSSRCGroups(parsed, audioU32)
		}
		if len(presSSRCs) == 0 {
			fallbackPres := deterministicNonAudioSSRC(gc.CallID+"|pres", me.UID, audioU32)
			presSSRCs = []uint32{fallbackPres}
			presGroups = []sfu.TGSSRCGroup{{Semantics: "SIM", Sources: []uint32{fallbackPres}}}
		}
		presSrc := int(int32(presSSRCs[0]))
		pm.Presenting = true
		pm.PresentationPaused = false
		pm.PresentationSource = presSrc
		pm.PresentationSSRCs = presSSRCs
		pm.PresentationSSRCGroups = cloneMTSSRCGroups(presGroups)
		meta.Version++
		ver := meta.Version
		pmCopy := *pm
		g.groupCallsMu.Unlock()

		g.persistGroupCallParticipantMeta(r.ctx, gc.CallID, &pmCopy, storeP.IsHandRaised)
		g.persistGroupCallMeta(r.ctx, meta, updated)
		if refreshed, rErr := g.store.GetGroupCall(r.ctx, gc.CallID); rErr == nil && refreshed != nil {
			updated = refreshed
		}

		g.broadcastMTGroupCallParticipants(r.ctx, reqSessionKey(r), grp, meta, updated, "", 0)
		g.pushHubGroupCallEvent(r.ctx, "group_call.updated", grp, updated)
		parts, users, _ := g.buildTGGroupCallParticipants(r.ctx, meta, updated, me)
		return &tg.Updates{
			Updates: []tg.UpdateClass{
				&tg.UpdateGroupCallConnection{
					Presentation: true,
					Params:       tg.DataJSON{Data: presResp.ResponseJSON},
				},
				&tg.UpdateGroupCallParticipants{
					Call:         &tg.InputGroupCall{ID: meta.IntID, AccessHash: meta.AccessHash},
					Participants: parts,
					Version:      ver,
				},
			},
			Users: users,
			Date:  int(time.Now().Unix()),
		}, true, nil

	case tg.PhoneLeaveGroupCallPresentationRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.PhoneLeaveGroupCallPresentationRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		meta, gc, err := g.lookupGroupCallMeta(r.ctx, req.Call)
		if err != nil {
			return &tg.Updates{Date: int(time.Now().Unix())}, true, nil
		}
		grp, _ := g.store.GetGroup(r.ctx, gc.GroupID)
		if grp != nil && !models.IsAdminRole(me.Role) && (!g.store.IsGroupMember(r.ctx, grp.GroupID, me.UID) || g.store.IsGroupBanned(r.ctx, grp.GroupID, me.UID)) {
			return nil, true, tgerr.New(403, "GROUPCALL_FORBIDDEN")
		}
		inCall := false
		for _, sp := range gc.Participants {
			if sp.UID == me.UID {
				inCall = true
				break
			}
		}
		if !inCall {
			return nil, true, tgerr.New(400, "USER_NOT_PARTICIPANT")
		}
		if sc := g.groupCallSFUClient(); sc != nil {
			_, _ = sc.LeavePresentation(r.ctx, gc.CallID, sfu.LeavePresentationRequest{PeerID: me.UID})
		}
		presFalse := false
		updated, uErr := g.store.UpdateGroupCallParticipant(r.ctx, gc.CallID, me.UID, nil, nil, &presFalse, nil)
		if uErr != nil || updated == nil {
			return nil, true, tgerr.New(400, "USER_NOT_PARTICIPANT")
		}
		var storeP models.GroupCallParticipant
		for _, sp := range updated.Participants {
			if sp.UID == me.UID {
				storeP = sp
				break
			}
		}
		if storeP.UID == "" {
			return nil, true, tgerr.New(400, "USER_NOT_PARTICIPANT")
		}
		g.groupCallsMu.Lock()
		hydrated := hydratePeerMetaFromStore(updated, storeP)
		if prevPM := meta.Peers[me.UID]; prevPM != nil {
			hydrated.VolumeByAdmin = prevPM.VolumeByAdmin
			hydrated.VideoJoined = prevPM.VideoJoined
			if prevPM.ActiveDate > hydrated.ActiveDate {
				hydrated.ActiveDate = prevPM.ActiveDate
			}
		}
		pm := hydrated
		pm.Presenting = false
		pm.PresentationPaused = false
		pm.PresentationSource = 0
		pm.PresentationSSRCs = nil
		pm.PresentationSSRCGroups = nil
		meta.Peers[me.UID] = pm
		meta.Version++
		ver := meta.Version
		pmCopy := *pm
		g.groupCallsMu.Unlock()

		g.persistGroupCallParticipantMeta(r.ctx, gc.CallID, &pmCopy, storeP.IsHandRaised)
		g.persistGroupCallMeta(r.ctx, meta, updated)
		if refreshed, rErr := g.store.GetGroupCall(r.ctx, gc.CallID); rErr == nil && refreshed != nil {
			updated = refreshed
		}

		g.broadcastMTGroupCallParticipants(r.ctx, reqSessionKey(r), grp, meta, updated, "", 0)
		g.pushHubGroupCallEvent(r.ctx, "group_call.updated", grp, updated)
		parts, users, _ := g.buildTGGroupCallParticipants(r.ctx, meta, updated, me)
		return &tg.Updates{
			Updates: []tg.UpdateClass{
				&tg.UpdateGroupCallParticipants{
					Call:         &tg.InputGroupCall{ID: meta.IntID, AccessHash: meta.AccessHash},
					Participants: parts,
					Version:      ver,
				},
			},
			Users: users,
			Date:  int(time.Now().Unix()),
		}, true, nil

	case tg.PhoneGetGroupCallJoinAsRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.PhoneGetGroupCallJoinAsRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		meTG := g.mapUser(r.ctx, me, me.UID, true)
		return &tg.PhoneJoinAsPeers{
			Peers: []tg.PeerClass{&tg.PeerUser{UserID: meTG.ID}},
			Users: []tg.UserClass{meTG},
		}, true, nil

	case tg.PhoneSaveDefaultGroupCallJoinAsRequestTypeID:
		if _, err := g.requireAuth(r); err != nil {
			return nil, true, err
		}
		var req tg.PhoneSaveDefaultGroupCallJoinAsRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		return &tg.BoolTrue{}, true, nil
	}
	return nil, false, nil
}

var _ = sync.RWMutex{}
var _ = fmt.Sprintf
