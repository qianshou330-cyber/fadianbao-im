package mtproto

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"fadianbao/server/internal/models"
	"fadianbao/server/internal/store"
	"fadianbao/server/internal/wshub"

	"github.com/google/uuid"
	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

// storedDialogFilterMeta persists full MTProto DialogFilter / DialogFilterChatlist flags in Folder.FilterJSON.
type storedDialogFilterMeta struct {
	Contacts        bool                `json:"contacts,omitempty"`
	NonContacts     bool                `json:"non_contacts,omitempty"`
	Groups          bool                `json:"groups,omitempty"`
	Broadcasts      bool                `json:"broadcasts,omitempty"`
	Bots            bool                `json:"bots,omitempty"`
	ExcludeMuted    bool                `json:"exclude_muted,omitempty"`
	ExcludeRead     bool                `json:"exclude_read,omitempty"`
	ExcludeArchived bool                `json:"exclude_archived,omitempty"`
	TitleNoanimate  bool                `json:"title_noanimate,omitempty"`
	HasColor        bool                `json:"has_color,omitempty"`
	Color           int                 `json:"color,omitempty"`
	IsChatlist      bool                `json:"is_chatlist,omitempty"`
	HasMyInvites    bool                `json:"has_my_invites,omitempty"`
	ChatlistSlug    string              `json:"chatlist_slug,omitempty"`
	HiddenUpdateSig string              `json:"hidden_update_sig,omitempty"`
	PinnedPeers     []models.FolderItem `json:"pinned_peers,omitempty"`
	ExcludePeers    []models.FolderItem `json:"exclude_peers,omitempty"`
}

func (g *Gateway) folderItemsToInputPeers(ctx context.Context, items []models.FolderItem) []tg.InputPeerClass {
	if len(items) == 0 {
		return nil
	}
	out := make([]tg.InputPeerClass, 0, len(items))
	for _, it := range items {
		if it.ChannelType == models.ChannelTypeGroup {
			chID := g.idMap.GroupID(ctx, g.store, it.ChannelID)
			out = append(out, &tg.InputPeerChannel{
				ChannelID:  chID,
				AccessHash: g.idMap.AccessHash("channel", chID),
			})
		} else {
			uID := g.idMap.UserID(ctx, g.store, it.ChannelID)
			out = append(out, &tg.InputPeerUser{
				UserID:     uID,
				AccessHash: g.idMap.AccessHash("user", uID),
			})
		}
	}
	return out
}

func (g *Gateway) inputPeersToFolderItems(ctx context.Context, me *models.User, peers []tg.InputPeerClass) []models.FolderItem {
	if len(peers) == 0 {
		return nil
	}
	out := make([]models.FolderItem, 0, len(peers))
	for _, ip := range peers {
		if rp, err := g.resolveInputPeer(ctx, me, ip); err == nil {
			out = append(out, models.FolderItem{
				ChannelID:   rp.TargetID,
				ChannelType: rp.ChannelType,
			})
		}
	}
	return out
}

func (g *Gateway) buildDialogFilterClass(ctx context.Context, f models.Folder, fid int, hasMyInvites bool) tg.DialogFilterClass {
	var meta storedDialogFilterMeta
	if strings.TrimSpace(f.FilterJSON) != "" {
		_ = json.Unmarshal([]byte(f.FilterJSON), &meta)
	}
	inc := g.folderItemsToInputPeers(ctx, f.Items)
	pinned := g.folderItemsToInputPeers(ctx, meta.PinnedPeers)
	excl := g.folderItemsToInputPeers(ctx, meta.ExcludePeers)

	if meta.IsChatlist {
		dfc := &tg.DialogFilterChatlist{
			HasMyInvites:   meta.HasMyInvites || hasMyInvites,
			TitleNoanimate: meta.TitleNoanimate,
			ID:             fid,
			Title:          tg.TextWithEntities{Text: f.Name},
			PinnedPeers:    pinned,
			IncludePeers:   inc,
		}
		if f.IconName != "" {
			dfc.SetEmoticon(f.IconName)
		}
		if meta.HasColor {
			dfc.SetColor(meta.Color)
		}
		return dfc
	}

	df := &tg.DialogFilter{
		Contacts:        meta.Contacts,
		NonContacts:     meta.NonContacts,
		Groups:          meta.Groups,
		Broadcasts:      meta.Broadcasts,
		Bots:            meta.Bots,
		ExcludeMuted:    meta.ExcludeMuted,
		ExcludeRead:     meta.ExcludeRead,
		ExcludeArchived: meta.ExcludeArchived,
		TitleNoanimate:  meta.TitleNoanimate,
		ID:              fid,
		Title:           tg.TextWithEntities{Text: f.Name},
		PinnedPeers:     pinned,
		IncludePeers:    inc,
		ExcludePeers:    excl,
	}
	if f.IconName != "" {
		df.SetEmoticon(f.IconName)
	}
	if meta.HasColor {
		df.SetColor(meta.Color)
	}
	return df
}

func extractChatlistSlug(raw string) string {
	return extractChatlistSlugWithDomain(raw, "")
}

func extractChatlistSlugWithDomain(raw, domain string) string {
	s := strings.TrimSpace(raw)
	prefixes := []string{
		"https://aiwl2027.com/addlist/", "http://aiwl2027.com/addlist/",
		"https://fdb.im/addlist/", "http://fdb.im/addlist/",
		"https://t.me/addlist/", "http://t.me/addlist/",
	}
	if d := strings.TrimSpace(domain); d != "" {
		prefixes = append([]string{
			"https://" + d + "/addlist/", "http://" + d + "/addlist/",
		}, prefixes...)
	}
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			s = strings.TrimPrefix(s, p)
			break
		}
	}
	if idx := strings.LastIndex(s, "/"); idx >= 0 {
		s = s[idx+1:]
	}
	return strings.TrimSpace(s)
}

// decodeReactionKeyR27 decodes "ce:<id>", legacy "custom:<id>", and standard emoji strings.
func decodeReactionKeyR27(key string) tg.ReactionClass {
	trimmed := strings.TrimSpace(key)
	if strings.HasPrefix(trimmed, "custom:") {
		if docID, err := strconv.ParseInt(strings.TrimPrefix(trimmed, "custom:"), 10, 64); err == nil && docID != 0 {
			return &tg.ReactionCustomEmoji{DocumentID: docID}
		}
	}
	return decodeReactionKey(trimmed)
}

type builtinWallpaperDef struct {
	ID            int64
	Slug          string
	Dark          bool
	BgColor       int
	SecondBgColor int
	ThirdBgColor  int
	Rotation      int
	Emoticon      string
}

var builtinWallpapers = []builtinWallpaperDef{
	{ID: 800001, Slug: "fdb_classic_mint", Dark: false, BgColor: 0xDBDDDA, SecondBgColor: 0xE5EDE0, ThirdBgColor: 0xC8DEC5, Rotation: 45, Emoticon: "🌿"},
	{ID: 800002, Slug: "fdb_ocean_blue", Dark: false, BgColor: 0xD4E8F9, SecondBgColor: 0xB8DDF7, ThirdBgColor: 0xE8F3FC, Rotation: 135, Emoticon: "🌊"},
	{ID: 800003, Slug: "fdb_sakura_pink", Dark: false, BgColor: 0xFCE4EC, SecondBgColor: 0xF8BBD0, ThirdBgColor: 0xFFF1F5, Rotation: 45, Emoticon: "🌸"},
	{ID: 800004, Slug: "fdb_obsidian_night", Dark: true, BgColor: 0x0F172A, SecondBgColor: 0x1E293B, ThirdBgColor: 0x090D16, Rotation: 90, Emoticon: "🌙"},
	{ID: 800005, Slug: "fdb_sunset_amber", Dark: false, BgColor: 0xFFF3E0, SecondBgColor: 0xFFE0B2, ThirdBgColor: 0xFFCC80, Rotation: 45, Emoticon: "☀️"},
	{ID: 800006, Slug: "fdb_violet_dusk", Dark: true, BgColor: 0x1E1B4B, SecondBgColor: 0x312E81, ThirdBgColor: 0x17153B, Rotation: 135, Emoticon: "💜"},
}

type builtinChatThemeDef struct {
	ID          int64
	Slug        string
	Title       string
	Emoticon    string
	AccentDay   int
	AccentNight int
	BgDay       int
	BgNight     int
}

var builtinChatThemes = []builtinChatThemeDef{
	{ID: 810001, Slug: "fdb_theme_ocean", Title: "碧海微风", Emoticon: "🌊", AccentDay: 0x0EA5E9, AccentNight: 0x38BDF8, BgDay: 0xE0F2FE, BgNight: 0x0C4A6E},
	{ID: 810002, Slug: "fdb_theme_sakura", Title: "樱花物语", Emoticon: "🌸", AccentDay: 0xEC4899, AccentNight: 0xF472B6, BgDay: 0xFCE7F3, BgNight: 0x500724},
	{ID: 810003, Slug: "fdb_theme_forest", Title: "森系青翠", Emoticon: "🌲", AccentDay: 0x10B981, AccentNight: 0x34D399, BgDay: 0xD1FAE5, BgNight: 0x064E3B},
	{ID: 810004, Slug: "fdb_theme_flame", Title: "炽热晚霞", Emoticon: "🔥", AccentDay: 0xF97316, AccentNight: 0xFB923C, BgDay: 0xFFEDD5, BgNight: 0x431407},
	{ID: 810005, Slug: "fdb_theme_night", Title: "曜石星夜", Emoticon: "🌙", AccentDay: 0x6366F1, AccentNight: 0x818CF8, BgDay: 0xE0E7FF, BgNight: 0x0F172A},
	{ID: 810006, Slug: "fdb_theme_violet", Title: "紫罗兰梦", Emoticon: "💜", AccentDay: 0x8B5CF6, AccentNight: 0xA78BFA, BgDay: 0xEDE9FE, BgNight: 0x2E1065},
}

func buildBuiltinWallPaperNoFile(def builtinWallpaperDef) *tg.WallPaperNoFile {
	ws := tg.WallPaperSettings{
		BackgroundColor:       def.BgColor,
		SecondBackgroundColor: def.SecondBgColor,
		ThirdBackgroundColor:  def.ThirdBgColor,
		Rotation:              def.Rotation,
	}
	ws.SetBackgroundColor(def.BgColor)
	ws.SetSecondBackgroundColor(def.SecondBgColor)
	ws.SetThirdBackgroundColor(def.ThirdBgColor)
	ws.SetRotation(def.Rotation)
	if def.Emoticon != "" {
		ws.SetEmoticon(def.Emoticon)
	}
	wp := &tg.WallPaperNoFile{
		ID:      def.ID,
		Default: def.ID == 800001,
		Dark:    def.Dark,
	}
	wp.SetSettings(ws)
	return wp
}

type storedChatWallpaper struct {
	ID       int64  `json:"id,omitempty"`
	Slug     string `json:"slug,omitempty"`
	Dark     bool   `json:"dark,omitempty"`
	BgColor  int    `json:"bg_color,omitempty"`
	BgColor2 int    `json:"bg_color2,omitempty"`
	BgColor3 int    `json:"bg_color3,omitempty"`
	Rotation int    `json:"rotation,omitempty"`
	Emoticon string `json:"emoticon,omitempty"`
	Blur     bool   `json:"blur,omitempty"`
	Motion   bool   `json:"motion,omitempty"`
}

func chatWallpaperKVKey(uid, targetID string, channelType uint8) string {
	return fmt.Sprintf("chat_wp:%s:%d:%s", uid, channelType, targetID)
}

func (g *Gateway) loadChatWallpaper(ctx context.Context, uid, targetID string, channelType uint8) tg.WallPaperClass {
	if g.store == nil || uid == "" || targetID == "" {
		return nil
	}
	raw, err := g.store.GetSystemKV(ctx, chatWallpaperKVKey(uid, targetID, channelType))
	if err != nil || strings.TrimSpace(raw) == "" {
		return nil
	}
	var sw storedChatWallpaper
	if err := json.Unmarshal([]byte(raw), &sw); err != nil {
		return nil
	}
	if sw.ID == 0 && sw.Slug == "" && sw.BgColor == 0 {
		return nil
	}
	for _, bw := range builtinWallpapers {
		if (sw.ID != 0 && bw.ID == sw.ID) || (sw.Slug != "" && bw.Slug == sw.Slug) {
			return buildBuiltinWallPaperNoFile(bw)
		}
	}
	ws := tg.WallPaperSettings{
		Blur:   sw.Blur,
		Motion: sw.Motion,
	}
	if sw.BgColor != 0 {
		ws.SetBackgroundColor(sw.BgColor)
	}
	if sw.BgColor2 != 0 {
		ws.SetSecondBackgroundColor(sw.BgColor2)
	}
	if sw.BgColor3 != 0 {
		ws.SetThirdBackgroundColor(sw.BgColor3)
	}
	if sw.Rotation != 0 {
		ws.SetRotation(sw.Rotation)
	}
	if sw.Emoticon != "" {
		ws.SetEmoticon(sw.Emoticon)
	}
	id := sw.ID
	if id == 0 {
		id = 800999
	}
	wp := &tg.WallPaperNoFile{
		ID:   id,
		Dark: sw.Dark,
	}
	wp.SetSettings(ws)
	return wp
}

func (g *Gateway) buildWallPaperFromUserModel(ctx context.Context, uw models.UserWallpaper) tg.WallPaperClass {
	for _, bw := range builtinWallpapers {
		if bw.Slug == uw.Slug {
			return buildBuiltinWallPaperNoFile(bw)
		}
	}
	fid := extractMediaFileIDFromURL(uw.URL)
	if fid != "" {
		if mf, err := g.store.GetMediaFile(ctx, fid); err == nil && mf != nil {
			did := g.idMap.FileID(mf.FileID)
			doc := &tg.Document{
				ID:            did,
				AccessHash:    g.idMap.AccessHash("doc", did),
				FileReference: g.buildCDNFileReference(mf.FileID, "raw"),
				Date:          int(mf.CreatedAt.Unix()),
				MimeType:      mf.MimeType,
				Size:          mf.SizeBytes,
				DCID:          g.dcFromCtx(ctx),
				Attributes:    []tg.DocumentAttributeClass{&tg.DocumentAttributeFilename{FileName: mf.FileName}},
			}
			wpID := int64(fnvPositive64("wp", uw.ID, 1_000_000, 820_000))
			return &tg.WallPaper{
				ID:         wpID,
				Creator:    true,
				Dark:       uw.IsDark,
				AccessHash: g.idMap.AccessHash("wp", wpID),
				Slug:       uw.Slug,
				Document:   doc,
			}
		}
	}
	wpID := int64(fnvPositive64("wp", uw.ID, 1_000_000, 820_000))
	wp := &tg.WallPaperNoFile{ID: wpID, Dark: uw.IsDark}
	ws := tg.WallPaperSettings{}
	ws.SetBackgroundColor(0xD4E8F9)
	wp.SetSettings(ws)
	return wp
}

func parseTopicIconColor(hexStr string) int {
	s := strings.TrimPrefix(strings.TrimSpace(hexStr), "#")
	if v, err := strconv.ParseInt(s, 16, 32); err == nil && v > 0 {
		return int(v)
	}
	return 0x6FB9F0
}

func (g *Gateway) mapForumTopic(ctx context.Context, t models.ForumTopic, grp *models.Group, me *models.User, topMsgID int) *tg.ForumTopic {
	topicIntID := g.idMap.MsgID(t.TopicID)
	if topMsgID <= 0 {
		topMsgID = topicIntID
	}
	chID := g.idMap.GroupID(ctx, g.store, grp.GroupID)
	creatorTGID := g.idMap.UserID(ctx, g.store, t.CreatorUID)
	notify := tg.PeerNotifySettings{}
	notify.SetShowPreviews(true)
	ft := &tg.ForumTopic{
		My:              me != nil && t.CreatorUID == me.UID,
		Closed:          t.IsClosed,
		Pinned:          t.IsPinned,
		ID:              topicIntID,
		Date:            int(t.CreatedAt.Unix()),
		Peer:            &tg.PeerChannel{ChannelID: chID},
		Title:           t.Title,
		IconColor:       parseTopicIconColor(t.IconColor),
		TopMessage:      topMsgID,
		ReadInboxMaxID:  topMsgID,
		ReadOutboxMaxID: topMsgID,
		FromID:          &tg.PeerUser{UserID: creatorTGID},
		NotifySettings:  notify,
	}
	if eid, err := strconv.ParseInt(strings.TrimSpace(t.IconEmoji), 10, 64); err == nil && eid > 0 {
		ft.SetIconEmojiID(eid)
	}
	return ft
}

func (g *Gateway) resolveStoryMediaFile(ctx context.Context, st models.UserStory) *models.MediaFile {
	if g.store == nil {
		return nil
	}
	if fid := strings.TrimSpace(st.MediaFileID); fid != "" {
		if mf, err := g.store.GetMediaFile(ctx, fid); err == nil && mf != nil {
			return mf
		}
	}
	if fid := extractMediaFileIDFromURL(st.MediaURL); fid != "" {
		if mf, err := g.store.GetMediaFile(ctx, fid); err == nil && mf != nil {
			return mf
		}
	}
	if idx := strings.Index(st.MediaURL, "/oss-media/"); idx >= 0 {
		key := st.MediaURL[idx+len("/oss-media/"):]
		if q := strings.IndexAny(key, "?#"); q >= 0 {
			key = key[:q]
		}
		key = strings.TrimLeft(strings.TrimSpace(key), "/")
		if key != "" {
			if mf, err := g.store.GetMediaFileByStorageKey(ctx, key); err == nil && mf != nil {
				return mf
			}
		}
	}
	return nil
}

func (g *Gateway) effectiveStoryNoForwards(ctx context.Context, st models.UserStory, viewerUID string) bool {
	if st.NoForwards {
		return true
	}
	if g.store == nil {
		return false
	}
	settings, err := g.store.GetSettings(ctx)
	if err != nil {
		return false
	}
	if !settings.Features.GlobalProtectContent && settings.Features.AllowMediaDownload {
		return false
	}
	if viewerUID != "" && settings.AdminBypassFlags {
		if u, uErr := g.store.GetUserByUID(ctx, viewerUID); uErr == nil && u != nil && models.IsAdminRole(u.Role) {
			return false
		}
	}
	return true
}

func (g *Gateway) canViewerSeeStory(ctx context.Context, st *models.UserStory, viewerUID string) bool {
	if st == nil || viewerUID == "" || g.store == nil {
		return false
	}
	if st.UserUID == viewerUID {
		return true
	}
	viewerIsAdmin := false
	if u, err := g.store.GetUserByUID(ctx, viewerUID); err == nil && u != nil && models.IsAdminRole(u.Role) {
		viewerIsAdmin = true
	}
	if !viewerIsAdmin && !st.IsPinned && !st.ExpiresAt.After(time.Now()) {
		return false
	}
	ownerHasViewer := g.store.HasContact(ctx, st.UserUID, viewerUID)
	isBlocked := g.store.IsBlocked(ctx, st.UserUID, viewerUID)
	var ownerPrefsPtr *models.UserStoryPreferences
	if prefs, err := g.store.GetUserStoryPreferences(ctx, st.UserUID); err == nil {
		ownerPrefsPtr = &prefs
	}
	return store.CanViewerSeeStoryWithPrefs(st, viewerUID, viewerIsAdmin, ownerHasViewer, isBlocked, ownerPrefsPtr)
}

func (g *Gateway) parseStoryPrivacyRules(ctx context.Context, me *models.User, rules []tg.InputPrivacyRuleClass) (string, []string, []string) {
	privacy := "everybody"
	hasExplicitBase := false
	allowSet := make(map[string]struct{})
	blockSet := make(map[string]struct{})
	allowUIDs := make([]string, 0)
	blockUIDs := make([]string, 0)
	addUID := func(dst *[]string, seen map[string]struct{}, uid string) {
		if uid == "" || uid == me.UID {
			return
		}
		if _, dup := seen[uid]; dup {
			return
		}
		seen[uid] = struct{}{}
		*dst = append(*dst, uid)
	}
	resolveInputUsers := func(users []tg.InputUserClass) []string {
		out := make([]string, 0, len(users))
		for _, iu := range users {
			switch v := iu.(type) {
			case *tg.InputUser:
				if uid := g.idMap.ResolveUserUID(ctx, g.store, v.UserID); uid != "" {
					out = append(out, uid)
				}
			case *tg.InputUserSelf:
				out = append(out, me.UID)
			}
		}
		return out
	}
	for _, pr := range rules {
		switch v := pr.(type) {
		case *tg.InputPrivacyValueAllowAll:
			privacy = "everybody"
			hasExplicitBase = true
		case *tg.InputPrivacyValueAllowContacts:
			privacy = "contacts"
			hasExplicitBase = true
		case *tg.InputPrivacyValueAllowCloseFriends:
			privacy = "close_friends"
			hasExplicitBase = true
		case *tg.InputPrivacyValueAllowUsers:
			for _, uid := range resolveInputUsers(v.Users) {
				addUID(&allowUIDs, allowSet, uid)
			}
			if !hasExplicitBase {
				privacy = "selected"
			}
		case *tg.InputPrivacyValueDisallowUsers:
			for _, uid := range resolveInputUsers(v.Users) {
				addUID(&blockUIDs, blockSet, uid)
			}
		case *tg.InputPrivacyValueDisallowAll:
			if !hasExplicitBase {
				privacy = "selected"
			}
		}
	}
	return privacy, allowUIDs, blockUIDs
}

type committedStoryMedia struct {
	MediaFileID string
	ThumbFileID string
	MediaURL    string
	ThumbURL    string
	MediaType   string
	DurationMS  int
	Width       int
	Height      int
}

func (g *Gateway) commitStoryMediaInput(ctx context.Context, me *models.User, mediaIn tg.InputMediaClass, maxVideoSec int) (*committedStoryMedia, error) {
	res := &committedStoryMedia{MediaType: "photo"}
	switch m := mediaIn.(type) {
	case *tg.InputMediaUploadedPhoto:
		mf, w, h, err := g.commitInputFile(ctx, me.UID, m.File, "image", "image/jpeg")
		if err != nil || mf == nil {
			return nil, tgerr.New(400, "STORY_MEDIA_INVALID")
		}
		_ = g.idMap.FileID(mf.FileID)
		res.MediaFileID = mf.FileID
		res.MediaURL = "/api/v1/media/" + mf.FileID
		res.MediaType = "photo"
		if w > 0 {
			res.Width = w
		} else {
			res.Width = mf.Width
		}
		if h > 0 {
			res.Height = h
		} else {
			res.Height = mf.Height
		}
	case *tg.InputMediaUploadedDocument:
		kind := "image"
		if strings.HasPrefix(strings.ToLower(m.MimeType), "video/") {
			kind = "video"
			res.MediaType = "video"
		}
		for _, a := range m.Attributes {
			if va, ok := a.(*tg.DocumentAttributeVideo); ok {
				kind = "video"
				res.MediaType = "video"
				if va.Duration > 0 {
					res.DurationMS = int(math.Round(va.Duration * 1000))
				}
				if va.W > 0 {
					res.Width = va.W
				}
				if va.H > 0 {
					res.Height = va.H
				}
			}
		}
		if res.MediaType == "video" && maxVideoSec > 0 && res.DurationMS > maxVideoSec*1000+999 {
			return nil, tgerr.New(400, "VIDEO_TOO_LONG")
		}
		thumbIn, _ := m.GetThumb()
		mf, w, h, err := g.commitInputFileWithThumb(ctx, me.UID, m.File, thumbIn, kind, m.MimeType)
		if err != nil || mf == nil {
			return nil, tgerr.New(400, "STORY_MEDIA_INVALID")
		}
		_ = g.idMap.FileID(mf.FileID)
		res.MediaFileID = mf.FileID
		res.MediaURL = "/api/v1/media/" + mf.FileID
		if res.DurationMS <= 0 && mf.DurationMS > 0 {
			res.DurationMS = mf.DurationMS
		}
		if res.MediaType == "video" && maxVideoSec > 0 && res.DurationMS > maxVideoSec*1000+999 {
			return nil, tgerr.New(400, "VIDEO_TOO_LONG")
		}
		if res.Width <= 0 {
			if w > 0 {
				res.Width = w
			} else {
				res.Width = mf.Width
			}
		}
		if res.Height <= 0 {
			if h > 0 {
				res.Height = h
			} else {
				res.Height = mf.Height
			}
		}
		if mf.PosterKey != "" || mf.ThumbKey != "" {
			res.ThumbFileID = mf.FileID
			res.ThumbURL = "/api/v1/media/" + mf.FileID + "/poster"
		}
	case *tg.InputMediaPhoto:
		ip, ok := m.ID.(*tg.InputPhoto)
		if !ok || ip.ID == 0 || ip.AccessHash != g.idMap.AccessHash("photo", ip.ID) {
			return nil, tgerr.New(400, "STORY_MEDIA_INVALID")
		}
		goFID := g.idMap.ResolveGoFileID(ip.ID)
		if goFID == "" {
			return nil, tgerr.New(400, "STORY_MEDIA_INVALID")
		}
		mf, err := g.store.GetMediaFile(ctx, goFID)
		if err != nil || mf == nil || (mf.UploaderUID != me.UID && !models.IsAdminRole(me.Role)) {
			return nil, tgerr.New(403, "STORY_MEDIA_INVALID")
		}
		if err := g.checkTTLMediaReuseBlocked(ctx, goFID); err != nil {
			return nil, err
		}
		res.MediaFileID = goFID
		res.MediaURL = "/api/v1/media/" + goFID
		res.MediaType = "photo"
		res.Width = mf.Width
		res.Height = mf.Height
	case *tg.InputMediaDocument:
		idoc, ok := m.ID.(*tg.InputDocument)
		if !ok || idoc.ID == 0 || idoc.AccessHash != g.idMap.AccessHash("doc", idoc.ID) {
			return nil, tgerr.New(400, "STORY_MEDIA_INVALID")
		}
		goFID := g.idMap.ResolveGoFileID(idoc.ID)
		if goFID == "" {
			return nil, tgerr.New(400, "STORY_MEDIA_INVALID")
		}
		mf, err := g.store.GetMediaFile(ctx, goFID)
		if err != nil || mf == nil || (mf.UploaderUID != me.UID && !models.IsAdminRole(me.Role)) {
			return nil, tgerr.New(403, "STORY_MEDIA_INVALID")
		}
		if err := g.checkTTLMediaReuseBlocked(ctx, goFID); err != nil {
			return nil, err
		}
		res.MediaFileID = goFID
		res.MediaURL = "/api/v1/media/" + goFID
		if strings.HasPrefix(strings.ToLower(mf.MimeType), "image/") {
			res.MediaType = "photo"
		} else {
			res.MediaType = "video"
		}
		res.DurationMS = mf.DurationMS
		if res.MediaType == "video" && maxVideoSec > 0 && res.DurationMS > maxVideoSec*1000+999 {
			return nil, tgerr.New(400, "VIDEO_TOO_LONG")
		}
		res.Width = mf.Width
		res.Height = mf.Height
		if mf.PosterKey != "" || mf.ThumbKey != "" {
			res.ThumbFileID = mf.FileID
			res.ThumbURL = "/api/v1/media/" + mf.FileID + "/poster"
		}
	default:
		return nil, tgerr.New(400, "STORY_MEDIA_INVALID")
	}
	return res, nil
}

func (g *Gateway) buildStoryViews(ctx context.Context, st models.UserStory, viewerUID string, userMap map[int64]*tg.User) (tg.StoryViews, bool) {
	isOwnerOrAdmin := st.UserUID == viewerUID
	if !isOwnerOrAdmin && viewerUID != "" && g.store != nil {
		if u, err := g.store.GetUserByUID(ctx, viewerUID); err == nil && u != nil && models.IsAdminRole(u.Role) {
			isOwnerOrAdmin = true
		}
	}
	viewsCount := st.ViewsCount
	reactCount := st.ReactionsCount
	var recentViewers []int64
	var rxCounts []tg.ReactionCount
	if isOwnerOrAdmin && g.store != nil {
		if viewers, err := g.store.ListStoryViewers(ctx, st.StoryID, 100); err == nil {
			if len(viewers) > viewsCount {
				viewsCount = len(viewers)
			}
			rxMap := make(map[string]int)
			rxOrder := make([]string, 0)
			countedReactions := 0
			for _, v := range viewers {
				if v.UID == "" {
					continue
				}
				tgUID := g.idMap.UserID(ctx, g.store, v.UID)
				if len(recentViewers) < 3 && tgUID > 0 {
					recentViewers = append(recentViewers, tgUID)
					if userMap != nil {
						if u, uErr := g.store.GetUserByUID(ctx, v.UID); uErr == nil && u != nil {
							tu := g.mapUser(ctx, u, viewerUID, v.UID == viewerUID)
							userMap[tu.ID] = tu
						}
					}
				}
				if em := strings.TrimSpace(v.Reaction); em != "" {
					countedReactions++
					if _, exists := rxMap[em]; !exists {
						rxOrder = append(rxOrder, em)
					}
					rxMap[em]++
				}
			}
			if countedReactions > reactCount {
				reactCount = countedReactions
			}
			for _, em := range rxOrder {
				rxCounts = append(rxCounts, tg.ReactionCount{
					Reaction: &tg.ReactionEmoji{Emoticon: em},
					Count:    rxMap[em],
				})
			}
		}
	}
	if !isOwnerOrAdmin && viewsCount <= 0 && reactCount <= 0 {
		return tg.StoryViews{}, false
	}
	sv := tg.StoryViews{
		HasViewers: isOwnerOrAdmin && viewsCount > 0,
		ViewsCount: viewsCount,
	}
	if reactCount > 0 {
		sv.SetReactionsCount(reactCount)
	}
	if len(recentViewers) > 0 {
		sv.SetRecentViewers(recentViewers)
	}
	if len(rxCounts) > 0 {
		sv.SetReactions(rxCounts)
	}
	return sv, true
}

func (g *Gateway) fanoutStoryUpdate(ctx context.Context, exclude sessionKey, st *models.UserStory, action string, adminTakedown bool) {
	if st == nil || g.store == nil {
		return
	}
	storyIntID := g.idMap.MsgID(st.StoryID)
	ownerTGID := g.idMap.UserID(ctx, g.store, st.UserUID)
	ownerPeer := &tg.PeerUser{UserID: ownerTGID}
	ownerUser, _ := g.store.GetUserByUID(ctx, st.UserUID)
	now := int(time.Now().Unix())

	targetSet := map[string]struct{}{st.UserUID: {}}
	targets := []string{st.UserUID}
	if contacts, err := g.store.ListContacts(ctx, st.UserUID); err == nil {
		for _, c := range contacts {
			if c.UID != "" {
				if _, dup := targetSet[c.UID]; !dup {
					targetSet[c.UID] = struct{}{}
					targets = append(targets, c.UID)
				}
			}
		}
	}

	if action == "deleted" {
		mtTargets := targets
		if adminTakedown {
			mtTargets = nil
		}
		g.pushUpdatesToUsers(mtTargets, exclude, func(_ context.Context, _ string) tg.UpdatesClass {
			return &tg.Updates{
				Updates: []tg.UpdateClass{
					&tg.UpdateStory{
						Peer:  ownerPeer,
						Story: &tg.StoryItemDeleted{ID: storyIntID},
					},
				},
				Date: now,
			}
		})
	} else {
		g.pushUpdatesToUsers(targets, exclude, func(sessCtx context.Context, viewerUID string) tg.UpdatesClass {
			if viewerUID != st.UserUID && !g.canViewerSeeStory(sessCtx, st, viewerUID) {
				return nil
			}
			var users []tg.UserClass
			if ownerUser != nil {
				users = []tg.UserClass{g.mapUser(sessCtx, ownerUser, viewerUID, viewerUID == st.UserUID)}
			}
			return &tg.Updates{
				Updates: []tg.UpdateClass{
					&tg.UpdateStory{
						Peer:  ownerPeer,
						Story: g.mapStoryItem(sessCtx, *st, viewerUID),
					},
				},
				Users: users,
				Date:  now,
			}
		})
	}

	if g.hub != nil {
		payload, _ := json.Marshal(map[string]any{
			"action":         action,
			"owner_uid":      st.UserUID,
			"story_id":       st.StoryID,
			"story_int_id":   storyIntID,
			"origin":         "mtproto",
			"admin_takedown": adminTakedown,
		})
		evt := wshub.Event{
			Type:      "story.updated",
			FromUID:   st.UserUID,
			Payload:   payload,
			Timestamp: time.Now().UnixMilli(),
		}
		if adminTakedown {
			g.hub.BroadcastAll(evt)
		} else {
			wsTargets := make([]string, 0, len(targets))
			for _, u := range targets {
				if action == "deleted" || u == st.UserUID || g.canViewerSeeStory(ctx, st, u) {
					wsTargets = append(wsTargets, u)
				}
			}
			g.hub.PushToUIDs(wsTargets, evt)
		}
	}
}

func (g *Gateway) mapStoryItem(ctx context.Context, st models.UserStory, viewerUID string) *tg.StoryItem {
	storyIntID := g.idMap.MsgID(st.StoryID)
	dcID := g.dcFromCtx(ctx)
	var media tg.MessageMediaClass = &tg.MessageMediaEmpty{}
	if mf := g.resolveStoryMediaFile(ctx, st); mf != nil {
		if st.MediaType == "video" || strings.HasPrefix(strings.ToLower(mf.MimeType), "video/") {
			did := g.idMap.FileID(mf.FileID)
			w, h := st.Width, st.Height
			if w <= 0 || h <= 0 {
				w, h = mf.Width, mf.Height
			}
			if w <= 0 || h <= 0 {
				w, h = 720, 1280
			}
			durSec := float64(st.DurationMS) / 1000.0
			if durSec <= 0 && mf.DurationMS > 0 {
				durSec = float64(mf.DurationMS) / 1000.0
			}
			if durSec <= 0 {
				durSec = 10
			}
			fileRefVariant := "raw"
			if mf.FastStartReady {
				fileRefVariant = "faststart"
			}
			mimeType := strings.TrimSpace(mf.MimeType)
			if mimeType == "" {
				mimeType = "video/mp4"
			}
			doc := &tg.Document{
				ID:            did,
				AccessHash:    g.idMap.AccessHash("doc", did),
				FileReference: g.buildCDNFileReference(mf.FileID, fileRefVariant),
				Date:          int(mf.CreatedAt.Unix()),
				MimeType:      mimeType,
				Size:          mf.SizeBytes,
				DCID:          dcID,
				Attributes: []tg.DocumentAttributeClass{
					&tg.DocumentAttributeFilename{FileName: mf.FileName},
					&tg.DocumentAttributeVideo{
						SupportsStreaming: mf.FastStartReady,
						Duration:          durSec,
						W:                 w,
						H:                 h,
					},
				},
			}
			thumbs := g.buildThumbPhotoSizes(mf, w, h)
			if len(thumbs) == 0 && st.ThumbFileID != "" && st.ThumbFileID != mf.FileID {
				if tmf, tErr := g.store.GetMediaFile(ctx, st.ThumbFileID); tErr == nil && tmf != nil {
					thumbs = g.buildThumbPhotoSizes(tmf, w, h)
				}
			}
			if len(thumbs) > 0 {
				doc.SetThumbs(thumbs)
			}
			mDoc := &tg.MessageMediaDocument{Document: doc}
			mDoc.SetVideo(true)
			media = mDoc
		} else {
			pid := g.idMap.FileID(mf.FileID)
			w, h := st.Width, st.Height
			if w <= 0 || h <= 0 {
				w, h = mf.Width, mf.Height
			}
			if w <= 0 || h <= 0 {
				w, h = g.getMediaDims(mf.FileID)
			}
			photo := g.buildPhotoForDC(pid, mf.CreatedAt, w, h, int(mf.SizeBytes), dcID)
			if string(photo.FileReference) == "fdb" {
				if ref := g.buildCDNFileReference(mf.FileID, "raw"); len(ref) > 3 {
					photo.FileReference = ref
				}
			}
			media = &tg.MessageMediaPhoto{Photo: photo}
		}
	}

	isOwnerOrAdmin := st.UserUID == viewerUID
	if !isOwnerOrAdmin && viewerUID != "" && g.store != nil {
		if u, err := g.store.GetUserByUID(ctx, viewerUID); err == nil && u != nil && models.IsAdminRole(u.Role) {
			isOwnerOrAdmin = true
		}
	}

	var privacy []tg.PrivacyRuleClass
	if isOwnerOrAdmin {
		switch st.Privacy {
		case "contacts":
			privacy = append(privacy, &tg.PrivacyValueAllowContacts{})
		case "close_friends":
			privacy = append(privacy, &tg.PrivacyValueAllowCloseFriends{})
		case "selected":
			allowTG := make([]int64, 0, len(st.AllowUserIDs))
			for _, uid := range st.AllowUserIDs {
				if id := g.idMap.UserID(ctx, g.store, uid); id > 0 {
					allowTG = append(allowTG, id)
				}
			}
			if len(allowTG) > 0 {
				privacy = append(privacy, &tg.PrivacyValueAllowUsers{Users: allowTG})
			} else {
				privacy = append(privacy, &tg.PrivacyValueDisallowAll{})
			}
		default:
			privacy = append(privacy, &tg.PrivacyValueAllowAll{})
		}
		if len(st.BlockUserIDs) > 0 {
			blockTG := make([]int64, 0, len(st.BlockUserIDs))
			for _, uid := range st.BlockUserIDs {
				if id := g.idMap.UserID(ctx, g.store, uid); id > 0 {
					blockTG = append(blockTG, id)
				}
			}
			if len(blockTG) > 0 {
				privacy = append(privacy, &tg.PrivacyValueDisallowUsers{Users: blockTG})
			}
		}
	}

	item := &tg.StoryItem{
		Pinned:           st.IsPinned || st.IsPinnedToTop,
		Public:           st.Privacy == "everybody" || st.Privacy == "",
		Contacts:         st.Privacy == "contacts",
		CloseFriends:     st.Privacy == "close_friends",
		SelectedContacts: st.Privacy == "selected",
		Noforwards:       g.effectiveStoryNoForwards(ctx, st, viewerUID),
		Edited:           st.IsEdited,
		Out:              st.UserUID == viewerUID,
		ID:               storyIntID,
		Date:             int(st.CreatedAt.Unix()),
		ExpireDate:       int(st.ExpiresAt.Unix()),
		Media:            media,
	}
	if st.UserUID != "" {
		item.SetFromID(&tg.PeerUser{UserID: g.idMap.UserID(ctx, g.store, st.UserUID)})
	}
	if strings.TrimSpace(st.Caption) != "" {
		item.SetCaption(st.Caption)
	}
	if strings.TrimSpace(st.EntitiesJSON) != "" {
		var rawEnts []any
		if json.Unmarshal([]byte(st.EntitiesJSON), &rawEnts) == nil {
			if ents := decodeMessageEntities(rawEnts); len(ents) > 0 {
				item.SetEntities(ents)
			}
		}
	}
	if isOwnerOrAdmin && len(privacy) > 0 {
		item.SetPrivacy(privacy)
	}
	if sv, ok := g.buildStoryViews(ctx, st, viewerUID, nil); ok {
		item.SetViews(sv)
	}
	if strings.TrimSpace(st.MyReaction) != "" {
		item.SetSentReaction(decodeReactionKeyR27(st.MyReaction))
	}
	return item
}

// handleParityRPC handles Round 4 full open-source parity RPCs:
// chatlists.*, forum topics, stories.*, wallpapers/chatThemes, account.updateBirthday, and channels.getAdminLog.
func (g *Gateway) handleParityRPC(r *reqCtx, id uint32) (bin.Encoder, bool, error) {
	switch id {

	// ==================== 1. Shared Folder Links (chatlists.*) ====================

	case tg.ChatlistsExportChatlistInviteRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_shared_folders") {
			return nil, true, tgerr.New(403, "CHATLISTS_DISABLED_BY_ADMIN")
		}
		var req tg.ChatlistsExportChatlistInviteRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		filterID := req.Chatlist.FilterID
		if filterID < 2 {
			return nil, true, tgerr.New(400, "FILTER_ID_INVALID")
		}
		folderID := mtprotoFolderID(me.UID, filterID)
		legacyFolderID := legacyMTProtoFolderID(filterID)
		folders, _ := g.store.ListFolders(r.ctx, me.UID)
		var folder *models.Folder
		for i := range folders {
			if folders[i].ID == folderID {
				folder = &folders[i]
				break
			}
			if folders[i].ID == legacyFolderID && folder == nil {
				folder = &folders[i]
			}
		}
		if folder == nil {
			return nil, true, tgerr.New(400, "FILTER_ID_INVALID")
		}
		folderID = folder.ID
		groupIDs := make([]string, 0)
		seen := map[string]struct{}{}
		tgPeers := make([]tg.PeerClass, 0)
		canExportGroup := func(gid string) bool {
			grp, err := g.store.GetGroup(r.ctx, gid)
			if err != nil || grp == nil {
				return false
			}
			if !g.store.IsGroupMember(r.ctx, gid, me.UID) {
				return false
			}
			if strings.TrimSpace(grp.PublicUsername) != "" {
				return true
			}
			return g.hasGroupAdminRight(r.ctx, grp, me, "invite_users")
		}
		addGroup := func(gid string) bool {
			if gid == "" {
				return false
			}
			if _, dup := seen[gid]; dup {
				return true
			}
			if !canExportGroup(gid) {
				return false
			}
			seen[gid] = struct{}{}
			groupIDs = append(groupIDs, gid)
			tgPeers = append(tgPeers, &tg.PeerChannel{ChannelID: g.idMap.GroupID(r.ctx, g.store, gid)})
			return true
		}
		for _, ip := range req.Peers {
			if rp, err := g.resolveInputPeer(r.ctx, me, ip); err == nil && rp.ChannelType == models.ChannelTypeGroup {
				if !addGroup(rp.TargetID) {
					return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
				}
			}
		}
		if len(groupIDs) == 0 {
			for _, it := range folder.Items {
				if it.ChannelType == models.ChannelTypeGroup {
					addGroup(it.ChannelID)
				}
			}
		}
		if len(groupIDs) == 0 {
			return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
		}
		title := strings.TrimSpace(req.Title)
		if title == "" {
			title = folder.Name
		}
		slug := "cl_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:10]
		inv := &models.ChatlistInvite{
			Slug:      slug,
			OwnerUID:  me.UID,
			FolderID:  folderID,
			Title:     title,
			GroupIDs:  groupIDs,
			CreatedAt: time.Now(),
		}
		if err := g.store.CreateChatlistInvite(r.ctx, inv); err != nil {
			return nil, true, tgerr.New(500, "CHATLIST_EXPORT_FAILED")
		}
		// Mark folder as chatlist with active invites
		var meta storedDialogFilterMeta
		if strings.TrimSpace(folder.FilterJSON) != "" {
			_ = json.Unmarshal([]byte(folder.FilterJSON), &meta)
		}
		meta.IsChatlist = true
		meta.HasMyInvites = true
		if rawMeta, err := json.Marshal(meta); err == nil {
			folder.FilterJSON = string(rawMeta)
			_ = g.store.UpdateFolderFilterJSON(r.ctx, me.UID, folderID, folder.FilterJSON)
		}
		return &tg.ChatlistsExportedChatlistInvite{
			Filter: g.buildDialogFilterClass(r.ctx, *folder, filterID, true),
			Invite: tg.ExportedChatlistInvite{
				Title: title,
				URL:   "https://" + g.cfg.LinkDomain() + "/addlist/" + slug,
				Peers: tgPeers,
			},
		}, true, nil

	case tg.ChatlistsCheckChatlistInviteRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_shared_folders") {
			return nil, true, tgerr.New(403, "SHARED_FOLDERS_DISABLED_BY_ADMIN")
		}
		var req tg.ChatlistsCheckChatlistInviteRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		slug := extractChatlistSlugWithDomain(req.Slug, g.cfg.LinkDomain())
		inv, err := g.store.GetChatlistInvite(r.ctx, slug)
		if err != nil || inv == nil {
			return nil, true, tgerr.New(400, "INVITE_SLUG_EXPIRED")
		}
		var allPeers, alreadyPeers, missingPeers []tg.PeerClass
		var chats []tg.ChatClass
		for _, gid := range inv.GroupIDs {
			grp, err := g.store.GetGroup(r.ctx, gid)
			if err != nil || grp == nil {
				continue
			}
			ch := g.mapChannel(r.ctx, grp, me.UID)
			peer := &tg.PeerChannel{ChannelID: ch.ID}
			allPeers = append(allPeers, peer)
			chats = append(chats, ch)
			if g.store.IsGroupMember(r.ctx, gid, me.UID) {
				alreadyPeers = append(alreadyPeers, peer)
			} else {
				missingPeers = append(missingPeers, peer)
			}
		}
		// Check if user already imported this chatlist slug
		if folders, err := g.store.ListFolders(r.ctx, me.UID); err == nil {
			for _, f := range folders {
				var meta storedDialogFilterMeta
				if strings.TrimSpace(f.FilterJSON) != "" && json.Unmarshal([]byte(f.FilterJSON), &meta) == nil && meta.ChatlistSlug == slug {
					fid := 2
					if parsed, ok := parseMTProtoFolderID(f.ID, me.UID); ok {
						fid = parsed
					}
					return &tg.ChatlistsChatlistInviteAlready{
						FilterID:     fid,
						MissingPeers: missingPeers,
						AlreadyPeers: alreadyPeers,
						Chats:        chats,
					}, true, nil
				}
			}
		}
		return &tg.ChatlistsChatlistInvite{
			Title: tg.TextWithEntities{Text: inv.Title},
			Peers: allPeers,
			Chats: chats,
		}, true, nil

	case tg.ChatlistsJoinChatlistInviteRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_shared_folders") {
			return nil, true, tgerr.New(403, "CHATLISTS_DISABLED_BY_ADMIN")
		}
		var req tg.ChatlistsJoinChatlistInviteRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		slug := extractChatlistSlugWithDomain(req.Slug, g.cfg.LinkDomain())
		inv, err := g.store.GetChatlistInvite(r.ctx, slug)
		if err != nil || inv == nil {
			return nil, true, tgerr.New(400, "INVITE_SLUG_EXPIRED")
		}
		allowedSet := make(map[string]bool, len(inv.GroupIDs))
		for _, gid := range inv.GroupIDs {
			allowedSet[gid] = true
		}
		var targetGIDs []string
		if len(req.Peers) > 0 {
			for _, ip := range req.Peers {
				if rp, err := g.resolveInputPeer(r.ctx, me, ip); err == nil && rp.ChannelType == models.ChannelTypeGroup && allowedSet[rp.TargetID] {
					targetGIDs = append(targetGIDs, rp.TargetID)
				}
			}
		} else {
			targetGIDs = append(targetGIDs, inv.GroupIDs...)
		}
		var chats []tg.ChatClass
		items := make([]models.FolderItem, 0, len(targetGIDs))
		bannedCount := 0
		pendingReqCount := 0
		for _, gid := range targetGIDs {
			grp, err := g.store.GetGroup(r.ctx, gid)
			if err != nil || grp == nil {
				continue
			}
			if !g.store.IsGroupMember(r.ctx, gid, me.UID) {
				if !models.IsAdminRole(me.Role) && g.store.IsGroupBanned(r.ctx, gid, me.UID) {
					bannedCount++
					continue
				}
				if grp.JoinRequestRequired && !g.isGroupManager(r.ctx, grp, me) {
					_ = g.store.CreateGroupJoinRequest(r.ctx, &models.GroupJoinRequest{
						GroupID:    gid,
						UserUID:    me.UID,
						InviteSlug: slug,
						Status:     "pending",
						CreatedAt:  time.Now(),
					})
					pendingReqCount++
					continue
				}
				_ = g.store.AddGroupMembers(r.ctx, gid, []string{me.UID})
				if g.hub != nil {
					g.hub.JoinGroupOnline(me.UID, gid)
				}
				if refreshed, rErr := g.store.GetGroup(r.ctx, gid); rErr == nil && refreshed != nil {
					grp = refreshed
				}
			}
			chats = append(chats, g.mapChannel(r.ctx, grp, me.UID))
			items = append(items, models.FolderItem{ChannelID: gid, ChannelType: models.ChannelTypeGroup})
		}
		if len(items) == 0 && len(targetGIDs) > 0 {
			if bannedCount > 0 && pendingReqCount == 0 {
				return nil, true, tgerr.New(403, "USER_BANNED_IN_CHANNEL")
			}
			if pendingReqCount > 0 {
				return nil, true, tgerr.New(400, "INVITE_REQUEST_SENT")
			}
		}
		// Pick next free folder ID >= 2
		nextFID := 2
		if folders, err := g.store.ListFolders(r.ctx, me.UID); err == nil {
			used := map[int]bool{}
			for _, f := range folders {
				if n, ok := parseMTProtoFolderID(f.ID, me.UID); ok {
					used[n] = true
				}
			}
			for used[nextFID] {
				nextFID++
			}
		}
		folderID := mtprotoFolderID(me.UID, nextFID)
		metaBytes, _ := json.Marshal(storedDialogFilterMeta{
			IsChatlist:   true,
			ChatlistSlug: slug,
		})
		f := &models.Folder{
			ID:         folderID,
			OwnerUID:   me.UID,
			Name:       inv.Title,
			SortOrder:  nextFID,
			FilterJSON: string(metaBytes),
			Items:      items,
			CreatedAt:  time.Now(),
		}
		if err := g.store.CreateFolder(r.ctx, f); err != nil {
			return nil, true, tgerr.New(500, "FILTER_CREATE_FAILED")
		}
		if err := g.store.SetFolderItems(r.ctx, me.UID, folderID, items); err != nil {
			return nil, true, tgerr.New(500, "FILTER_ITEMS_SAVE_FAILED")
		}
		upd := &tg.UpdateDialogFilter{ID: nextFID}
		upd.SetFilter(g.buildDialogFilterClass(r.ctx, *f, nextFID, false))
		nowSec := int(time.Now().Unix())
		resp := &tg.Updates{
			Updates: []tg.UpdateClass{upd},
			Chats:   chats,
			Date:    nowSec,
		}
		g.pushUpdatesToUsers([]string{me.UID}, r.session.key(), func(_ context.Context, _ string) tg.UpdatesClass {
			return resp
		})
		return resp, true, nil

	case tg.ChatlistsGetExportedInvitesRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.ChatlistsGetExportedInvitesRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		folderID := mtprotoFolderID(me.UID, req.Chatlist.FilterID)
		legacyFolderID := legacyMTProtoFolderID(req.Chatlist.FilterID)
		all, _ := g.store.ListChatlistInvites(r.ctx, me.UID)
		var out []tg.ExportedChatlistInvite
		chatMap := map[int64]tg.ChatClass{}
		linkDomain := g.cfg.LinkDomain()
		for _, inv := range all {
			if req.Chatlist.FilterID > 0 && inv.FolderID != "" && inv.FolderID != folderID && inv.FolderID != legacyFolderID {
				continue
			}
			var peers []tg.PeerClass
			for _, gid := range inv.GroupIDs {
				if grp, err := g.store.GetGroup(r.ctx, gid); err == nil && grp != nil {
					ch := g.mapChannel(r.ctx, grp, me.UID)
					chatMap[ch.ID] = ch
					peers = append(peers, &tg.PeerChannel{ChannelID: ch.ID})
				}
			}
			out = append(out, tg.ExportedChatlistInvite{
				Title: inv.Title,
				URL:   "https://" + linkDomain + "/addlist/" + inv.Slug,
				Peers: peers,
			})
		}
		chats := make([]tg.ChatClass, 0, len(chatMap))
		for _, ch := range chatMap {
			chats = append(chats, ch)
		}
		return &tg.ChatlistsExportedInvites{
			Invites: out,
			Chats:   chats,
		}, true, nil

	case tg.ChatlistsDeleteExportedInviteRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.ChatlistsDeleteExportedInviteRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		slug := extractChatlistSlugWithDomain(req.Slug, g.cfg.LinkDomain())
		existing, gErr := g.store.GetChatlistInvite(r.ctx, slug)
		if gErr != nil || existing == nil || existing.OwnerUID != me.UID {
			return nil, true, tgerr.New(400, "INVITE_SLUG_INVALID")
		}
		_ = g.store.DeleteChatlistInvite(r.ctx, me.UID, slug)
		// Clear HasMyInvites if no invites remain for this folder.
		folderID := mtprotoFolderID(me.UID, req.Chatlist.FilterID)
		legacyFolderID := legacyMTProtoFolderID(req.Chatlist.FilterID)
		remaining, _ := g.store.ListChatlistInvites(r.ctx, me.UID)
		stillHas := false
		for _, inv := range remaining {
			if inv.FolderID == folderID || inv.FolderID == legacyFolderID {
				stillHas = true
				break
			}
		}
		if !stillHas {
			if folders, fErr := g.store.ListFolders(r.ctx, me.UID); fErr == nil {
				for _, f := range folders {
					if f.ID == folderID || f.ID == legacyFolderID {
						var meta storedDialogFilterMeta
						if strings.TrimSpace(f.FilterJSON) != "" {
							_ = json.Unmarshal([]byte(f.FilterJSON), &meta)
						}
						if meta.HasMyInvites {
							meta.HasMyInvites = false
							if rawMeta, mErr := json.Marshal(meta); mErr == nil {
								_ = g.store.UpdateFolderFilterJSON(r.ctx, me.UID, f.ID, string(rawMeta))
							}
						}
						break
					}
				}
			}
		}
		return &tg.BoolTrue{}, true, nil

	case tg.ChatlistsLeaveChatlistRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.ChatlistsLeaveChatlistRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		folderID := mtprotoFolderID(me.UID, req.Chatlist.FilterID)
		legacyFolderID := legacyMTProtoFolderID(req.Chatlist.FilterID)
		_ = g.store.DeleteFolder(r.ctx, me.UID, folderID)
		_ = g.store.DeleteFolder(r.ctx, me.UID, legacyFolderID)
		for _, ip := range req.Peers {
			if rp, err := g.resolveInputPeer(r.ctx, me, ip); err == nil && rp.ChannelType == models.ChannelTypeGroup {
				_ = g.store.RemoveGroupMember(r.ctx, rp.TargetID, me.UID)
			}
		}
		leaveResp := &tg.Updates{
			Updates: []tg.UpdateClass{&tg.UpdateDialogFilter{ID: req.Chatlist.FilterID}},
			Date:    int(time.Now().Unix()),
		}
		g.pushUpdatesToUsers([]string{me.UID}, r.session.key(), func(_ context.Context, _ string) tg.UpdatesClass {
			return leaveResp
		})
		return leaveResp, true, nil

	case tg.ChatlistsEditExportedInviteRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_shared_folders") {
			return nil, true, tgerr.New(403, "CHATLISTS_DISABLED_BY_ADMIN")
		}
		var req tg.ChatlistsEditExportedInviteRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		slug := extractChatlistSlugWithDomain(req.Slug, g.cfg.LinkDomain())
		existing, err := g.store.GetChatlistInvite(r.ctx, slug)
		if err != nil || existing == nil || existing.OwnerUID != me.UID {
			return nil, true, tgerr.New(400, "INVITE_SLUG_INVALID")
		}
		newTitle := existing.Title
		if t, ok := req.GetTitle(); ok {
			trimmed := strings.TrimSpace(t)
			if trimmed != "" {
				newTitle = trimmed
			}
		}
		newGroupIDs := existing.GroupIDs
		if inPeers, ok := req.GetPeers(); ok {
			nextGIDs := make([]string, 0, len(inPeers))
			seen := make(map[string]struct{}, len(inPeers))
			for _, ip := range inPeers {
				rp, pErr := g.resolveInputPeer(r.ctx, me, ip)
				if pErr != nil || rp.ChannelType != models.ChannelTypeGroup {
					continue
				}
				gid := rp.TargetID
				if _, dup := seen[gid]; dup {
					continue
				}
				grp, gErr := g.store.GetGroup(r.ctx, gid)
				if gErr != nil || grp == nil || !g.store.IsGroupMember(r.ctx, gid, me.UID) {
					return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
				}
				if strings.TrimSpace(grp.PublicUsername) == "" && !g.hasGroupAdminRight(r.ctx, grp, me, "invite_users") {
					return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
				}
				seen[gid] = struct{}{}
				nextGIDs = append(nextGIDs, gid)
			}
			if len(nextGIDs) == 0 {
				return nil, true, tgerr.New(400, "PEERS_LIST_EMPTY")
			}
			newGroupIDs = nextGIDs
		}
		updatedInv := &models.ChatlistInvite{
			Slug:      existing.Slug,
			OwnerUID:  existing.OwnerUID,
			FolderID:  existing.FolderID,
			Title:     newTitle,
			GroupIDs:  newGroupIDs,
			CreatedAt: existing.CreatedAt,
		}
		if updatedInv.CreatedAt.IsZero() {
			updatedInv.CreatedAt = time.Now()
		}
		if err := g.store.DeleteChatlistInvite(r.ctx, me.UID, slug); err != nil {
			return nil, true, tgerr.New(500, "CHATLIST_EDIT_FAILED")
		}
		if err := g.store.CreateChatlistInvite(r.ctx, updatedInv); err != nil {
			_ = g.store.CreateChatlistInvite(r.ctx, existing)
			return nil, true, tgerr.New(500, "CHATLIST_EDIT_FAILED")
		}
		tgPeers := make([]tg.PeerClass, 0, len(newGroupIDs))
		for _, gid := range newGroupIDs {
			tgPeers = append(tgPeers, &tg.PeerChannel{ChannelID: g.idMap.GroupID(r.ctx, g.store, gid)})
		}
		return &tg.ExportedChatlistInvite{
			Title: newTitle,
			URL:   "https://" + g.cfg.LinkDomain() + "/addlist/" + slug,
			Peers: tgPeers,
		}, true, nil

	case tg.ChatlistsGetLeaveChatlistSuggestionsRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.ChatlistsGetLeaveChatlistSuggestionsRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		folder := g.findMTProtoFolder(r.ctx, me.UID, req.Chatlist.FilterID)
		if folder == nil {
			return &tg.PeerClassVector{Elems: []tg.PeerClass{}}, true, nil
		}
		elems := make([]tg.PeerClass, 0, len(folder.Items))
		seen := make(map[string]struct{}, len(folder.Items))
		for _, it := range folder.Items {
			if it.ChannelType != models.ChannelTypeGroup || it.ChannelID == "" {
				continue
			}
			if _, dup := seen[it.ChannelID]; dup {
				continue
			}
			if !g.store.IsGroupMember(r.ctx, it.ChannelID, me.UID) {
				continue
			}
			seen[it.ChannelID] = struct{}{}
			elems = append(elems, &tg.PeerChannel{ChannelID: g.idMap.GroupID(r.ctx, g.store, it.ChannelID)})
		}
		return &tg.PeerClassVector{Elems: elems}, true, nil

	case tg.ChatlistsGetChatlistUpdatesRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.ChatlistsGetChatlistUpdatesRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_shared_folders") {
			return &tg.ChatlistsChatlistUpdates{}, true, nil
		}
		folder := g.findMTProtoFolder(r.ctx, me.UID, req.Chatlist.FilterID)
		if folder == nil {
			return &tg.ChatlistsChatlistUpdates{}, true, nil
		}
		var meta storedDialogFilterMeta
		if strings.TrimSpace(folder.FilterJSON) != "" {
			_ = json.Unmarshal([]byte(folder.FilterJSON), &meta)
		}
		if strings.TrimSpace(meta.ChatlistSlug) == "" {
			return &tg.ChatlistsChatlistUpdates{}, true, nil
		}
		inv, err := g.store.GetChatlistInvite(r.ctx, meta.ChatlistSlug)
		if err != nil || inv == nil {
			return &tg.ChatlistsChatlistUpdates{}, true, nil
		}
		missingGIDs := g.computeChatlistMissingGIDs(r.ctx, me.UID, folder, inv)
		if len(missingGIDs) == 0 {
			return &tg.ChatlistsChatlistUpdates{}, true, nil
		}
		sig := chatlistMissingSignature(missingGIDs)
		if meta.HiddenUpdateSig != "" && meta.HiddenUpdateSig == sig {
			return &tg.ChatlistsChatlistUpdates{}, true, nil
		}
		missingPeers := make([]tg.PeerClass, 0, len(missingGIDs))
		chats := make([]tg.ChatClass, 0, len(missingGIDs))
		for _, gid := range missingGIDs {
			if grp, gErr := g.store.GetGroup(r.ctx, gid); gErr == nil && grp != nil {
				ch := g.mapChannel(r.ctx, grp, me.UID)
				chats = append(chats, ch)
				missingPeers = append(missingPeers, &tg.PeerChannel{ChannelID: ch.ID})
			}
		}
		return &tg.ChatlistsChatlistUpdates{
			MissingPeers: missingPeers,
			Chats:        chats,
			Users:        []tg.UserClass{},
		}, true, nil

	case tg.ChatlistsJoinChatlistUpdatesRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_shared_folders") {
			return nil, true, tgerr.New(403, "CHATLISTS_DISABLED_BY_ADMIN")
		}
		var req tg.ChatlistsJoinChatlistUpdatesRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		folder := g.findMTProtoFolder(r.ctx, me.UID, req.Chatlist.FilterID)
		if folder == nil {
			return nil, true, tgerr.New(400, "FILTER_ID_INVALID")
		}
		var meta storedDialogFilterMeta
		if strings.TrimSpace(folder.FilterJSON) != "" {
			_ = json.Unmarshal([]byte(folder.FilterJSON), &meta)
		}
		if strings.TrimSpace(meta.ChatlistSlug) == "" {
			return nil, true, tgerr.New(400, "FILTER_NOT_SUPPORTED")
		}
		inv, err := g.store.GetChatlistInvite(r.ctx, meta.ChatlistSlug)
		if err != nil || inv == nil {
			return nil, true, tgerr.New(400, "INVITE_SLUG_EXPIRED")
		}
		allowedSet := make(map[string]bool, len(inv.GroupIDs))
		for _, gid := range inv.GroupIDs {
			allowedSet[gid] = true
		}
		var targetGIDs []string
		if len(req.Peers) > 0 {
			for _, ip := range req.Peers {
				if rp, pErr := g.resolveInputPeer(r.ctx, me, ip); pErr == nil && rp.ChannelType == models.ChannelTypeGroup && allowedSet[rp.TargetID] {
					targetGIDs = append(targetGIDs, rp.TargetID)
				}
			}
		} else {
			targetGIDs = g.computeChatlistMissingGIDs(r.ctx, me.UID, folder, inv)
		}
		existingItems := make(map[string]bool, len(folder.Items))
		mergedItems := append([]models.FolderItem(nil), folder.Items...)
		for _, it := range folder.Items {
			if it.ChannelType == models.ChannelTypeGroup {
				existingItems[it.ChannelID] = true
			}
		}
		var chats []tg.ChatClass
		for _, gid := range targetGIDs {
			grp, gErr := g.store.GetGroup(r.ctx, gid)
			if gErr != nil || grp == nil {
				continue
			}
			if !g.store.IsGroupMember(r.ctx, gid, me.UID) {
				if !models.IsAdminRole(me.Role) && g.store.IsGroupBanned(r.ctx, gid, me.UID) {
					continue
				}
				if grp.JoinRequestRequired && !g.isGroupManager(r.ctx, grp, me) {
					_ = g.store.CreateGroupJoinRequest(r.ctx, &models.GroupJoinRequest{
						GroupID:    gid,
						UserUID:    me.UID,
						InviteSlug: meta.ChatlistSlug,
						Status:     "pending",
						CreatedAt:  time.Now(),
					})
					continue
				}
				_ = g.store.AddGroupMembers(r.ctx, gid, []string{me.UID})
				if g.hub != nil {
					g.hub.JoinGroupOnline(me.UID, gid)
				}
				if refreshed, rErr := g.store.GetGroup(r.ctx, gid); rErr == nil && refreshed != nil {
					grp = refreshed
				}
			}
			chats = append(chats, g.mapChannel(r.ctx, grp, me.UID))
			if !existingItems[gid] {
				existingItems[gid] = true
				mergedItems = append(mergedItems, models.FolderItem{ChannelID: gid, ChannelType: models.ChannelTypeGroup})
			}
		}
		if err := g.store.SetFolderItems(r.ctx, me.UID, folder.ID, mergedItems); err != nil {
			return nil, true, tgerr.New(500, "FILTER_ITEMS_SAVE_FAILED")
		}
		folder.Items = mergedItems
		if meta.HiddenUpdateSig != "" {
			meta.HiddenUpdateSig = ""
			if rawMeta, mErr := json.Marshal(meta); mErr == nil {
				folder.FilterJSON = string(rawMeta)
				_ = g.store.UpdateFolderFilterJSON(r.ctx, me.UID, folder.ID, folder.FilterJSON)
			}
		}
		upd := &tg.UpdateDialogFilter{ID: req.Chatlist.FilterID}
		upd.SetFilter(g.buildDialogFilterClass(r.ctx, *folder, req.Chatlist.FilterID, meta.HasMyInvites))
		resp := &tg.Updates{
			Updates: []tg.UpdateClass{upd},
			Chats:   chats,
			Date:    int(time.Now().Unix()),
		}
		g.pushUpdatesToUsers([]string{me.UID}, r.session.key(), func(_ context.Context, _ string) tg.UpdatesClass {
			return resp
		})
		return resp, true, nil

	case tg.ChatlistsHideChatlistUpdatesRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.ChatlistsHideChatlistUpdatesRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		folder := g.findMTProtoFolder(r.ctx, me.UID, req.Chatlist.FilterID)
		if folder == nil {
			return &tg.BoolTrue{}, true, nil
		}
		var meta storedDialogFilterMeta
		if strings.TrimSpace(folder.FilterJSON) != "" {
			_ = json.Unmarshal([]byte(folder.FilterJSON), &meta)
		}
		if strings.TrimSpace(meta.ChatlistSlug) != "" {
			if inv, iErr := g.store.GetChatlistInvite(r.ctx, meta.ChatlistSlug); iErr == nil && inv != nil {
				missingGIDs := g.computeChatlistMissingGIDs(r.ctx, me.UID, folder, inv)
				sig := chatlistMissingSignature(missingGIDs)
				if sig == "" {
					sig = "dismissed"
				}
				meta.HiddenUpdateSig = sig
				if rawMeta, mErr := json.Marshal(meta); mErr == nil {
					_ = g.store.UpdateFolderFilterJSON(r.ctx, me.UID, folder.ID, string(rawMeta))
				}
			}
		}
		return &tg.BoolTrue{}, true, nil

	// ==================== 2. Forum Topics ====================

	case tg.ChannelsToggleForumRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_forum_topics") {
			return nil, true, tgerr.New(403, "FORUM_DISABLED_BY_ADMIN")
		}
		var req tg.ChannelsToggleForumRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		ic, ok := req.Channel.(*tg.InputChannel)
		if !ok {
			return nil, true, tgerr.New(400, "CHANNEL_INVALID")
		}
		gid := g.idMap.ResolveGroupID(r.ctx, g.store, ic.ChannelID)
		grp, err := g.store.GetGroup(r.ctx, gid)
		if err != nil || grp == nil {
			return nil, true, tgerr.New(400, "CHANNEL_INVALID")
		}
		if !g.hasGroupAdminRight(r.ctx, grp, me, "change_info") {
			return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
		}
		newKind := models.GroupKindGroup
		if req.Enabled {
			newKind = models.GroupKindForum
		}
		updated, err := g.store.UpdateGroupExtra(r.ctx, gid, nil, &newKind, nil)
		if err != nil || updated == nil {
			return nil, true, tgerr.New(500, "FORUM_UPDATE_FAILED")
		}
		_ = g.store.AppendChannelAdminLog(r.ctx, &models.ChannelAdminLog{
			GroupID:   gid,
			ActorUID:  me.UID,
			Action:    "toggle_forum",
			PrevValue: strconv.FormatBool(grp.Kind == models.GroupKindForum),
			NewValue:  strconv.FormatBool(req.Enabled),
		})
		ch := g.mapChannel(r.ctx, updated, me.UID)
		nowSec := int(time.Now().Unix())
		g.pushUpdatesToUsers(g.groupMemberUIDs(r.ctx, gid, updated.MemberUIDs), r.session.key(), func(sessCtx context.Context, viewerUID string) tg.UpdatesClass {
			vch := g.mapChannel(sessCtx, updated, viewerUID)
			return &tg.Updates{
				Updates: []tg.UpdateClass{&tg.UpdateChannel{ChannelID: vch.ID}},
				Chats:   []tg.ChatClass{vch},
				Date:    nowSec,
			}
		})
		return &tg.Updates{
			Updates: []tg.UpdateClass{&tg.UpdateChannel{ChannelID: ch.ID}},
			Chats:   []tg.ChatClass{ch},
			Date:    nowSec,
		}, true, nil

	case tg.MessagesCreateForumTopicRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_forum_topics") {
			return nil, true, tgerr.New(403, "FORUM_DISABLED_BY_ADMIN")
		}
		var req tg.MessagesCreateForumTopicRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		rp, err := g.resolveInputPeer(r.ctx, me, req.Peer)
		if err != nil || rp.ChannelType != models.ChannelTypeGroup {
			return nil, true, tgerr.New(400, "PEER_ID_INVALID")
		}
		grp, err := g.store.GetGroup(r.ctx, rp.TargetID)
		if err != nil || grp == nil {
			return nil, true, tgerr.New(400, "CHANNEL_INVALID")
		}
		if !g.canAccessChannel(r.ctx, me.UID, grp.GroupID, models.ChannelTypeGroup) {
			return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
		}
		isMgr := g.isGroupManager(r.ctx, grp, me)
		if !isMgr {
			if grp.Kind != models.GroupKindForum {
				return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
			}
			if me.IsMuted(time.Now()) {
				return nil, true, tgerr.New(403, "CHAT_WRITE_FORBIDDEN")
			}
			if err := g.checkCanSendBase(r.ctx, me, rp); err != nil {
				return nil, true, err
			}
		}
		title := strings.TrimSpace(req.Title)
		if title == "" {
			return nil, true, tgerr.New(400, "TOPIC_TITLE_EMPTY")
		}
		if !isMgr {
			if err := g.checkAndConsumeSlowMode(r.ctx, me, rp); err != nil {
				return nil, true, err
			}
		}
		iconColor := req.IconColor
		if iconColor == 0 {
			iconColor = 0x6FB9F0
		}
		iconEmoji := ""
		var iconEmojiID int64
		if eid, ok := req.GetIconEmojiID(); ok && eid > 0 {
			iconEmoji = strconv.FormatInt(eid, 10)
			iconEmojiID = eid
		}
		topic := &models.ForumTopic{
			TopicID:       "top_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:10],
			GroupID:       grp.GroupID,
			Title:         title,
			IconEmoji:     iconEmoji,
			IconColor:     fmt.Sprintf("#%06X", iconColor&0xFFFFFF),
			CreatorUID:    me.UID,
			LastMessageAt: time.Now(),
			CreatedAt:     time.Now(),
		}
		if err := g.store.CreateForumTopic(r.ctx, topic); err != nil {
			return nil, true, tgerr.New(500, "TOPIC_CREATE_FAILED")
		}
		topicIntID := g.idMap.MsgID(topic.TopicID)
		ch := g.mapChannel(r.ctx, grp, me.UID)
		meTG := g.mapUser(r.ctx, me, me.UID, true)
		action := &tg.MessageActionTopicCreate{
			Title:     title,
			IconColor: iconColor,
		}
		if iconEmojiID > 0 {
			action.SetIconEmojiID(iconEmojiID)
		}
		svcMsg := &tg.MessageService{
			Out:    true,
			ID:     topicIntID,
			FromID: &tg.PeerUser{UserID: meTG.ID},
			PeerID: &tg.PeerChannel{ChannelID: ch.ID},
			Date:   int(topic.CreatedAt.Unix()),
			Action: action,
		}
		svcMsgID := "svc_topic_" + topic.TopicID
		topicPayloadMap := map[string]any{
			"type":           models.MsgTypeService,
			"message_id":     svcMsgID,
			"tg_msg_id":      topicIntID,
			"from_uid":       me.UID,
			"from_name":      me.Nickname,
			"service_action": "topic_create",
			"topic_id":       topic.TopicID,
			"title":          topic.Title,
			"icon_color":     iconColor,
			"text":           topic.Title,
			"sent_at":        topic.CreatedAt.UTC().Format(time.RFC3339),
		}
		if iconEmojiID > 0 {
			topicPayloadMap["icon_emoji_id"] = iconEmojiID
		}
		topicPayloadRaw, _ := json.Marshal(topicPayloadMap)
		topicAudit := &models.AuditMessage{
			MessageID:   svcMsgID,
			ChannelID:   grp.GroupID,
			ChannelType: models.ChannelTypeGroup,
			FromUID:     me.UID,
			MsgType:     models.MsgTypeService,
			TopicID:     topic.TopicID,
			PayloadJSON: string(topicPayloadRaw),
			TGMsgID:     topicIntID,
			CreatedAt:   topic.CreatedAt.UTC(),
		}
		_ = g.store.SaveAuditMessage(r.ctx, topicAudit)
		pts := g.advanceChannelPtsLogged(r.ctx, grp.GroupID, 1, &models.MTProtoPtsLogEntry{
			Kind:        "topic_create",
			ChannelID:   grp.GroupID,
			ChannelType: models.ChannelTypeGroup,
			MessageID:   svcMsgID,
			TGMsgID:     int64(topicIntID),
			PtsCount:    1,
			PayloadJSON: string(topicPayloadRaw),
		})
		g.markOriginSession(svcMsgID, r.session.key(), pts)
		nowSec := int(time.Now().Unix())
		g.pushUpdatesToUsers(g.groupMemberUIDs(r.ctx, grp.GroupID, grp.MemberUIDs), r.session.key(), func(sessCtx context.Context, viewerUID string) tg.UpdatesClass {
			vch := g.mapChannel(sessCtx, grp, viewerUID)
			vme := g.mapUser(sessCtx, me, viewerUID, viewerUID == me.UID)
			vMsg := &tg.MessageService{
				Out:    viewerUID == me.UID,
				ID:     topicIntID,
				FromID: &tg.PeerUser{UserID: vme.ID},
				PeerID: &tg.PeerChannel{ChannelID: vch.ID},
				Date:   int(topic.CreatedAt.Unix()),
				Action: action,
			}
			return &tg.Updates{
				Updates: []tg.UpdateClass{&tg.UpdateNewChannelMessage{Message: vMsg, Pts: pts, PtsCount: 1}},
				Chats:   []tg.ChatClass{vch},
				Users:   []tg.UserClass{vme},
				Date:    nowSec,
			}
		})
		var upds []tg.UpdateClass
		if req.RandomID != 0 {
			upds = append(upds, &tg.UpdateMessageID{ID: topicIntID, RandomID: req.RandomID})
		}
		upds = append(upds, &tg.UpdateNewChannelMessage{Message: svcMsg, Pts: pts, PtsCount: 1})
		g.broadcastTopicUpdatedWS(grp.GroupID, topic, "")
		return &tg.Updates{
			Updates: upds,
			Chats:   []tg.ChatClass{ch},
			Users:   []tg.UserClass{meTG},
			Date:    nowSec,
		}, true, nil

	case tg.MessagesGetForumTopicsRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesGetForumTopicsRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		rp, err := g.resolveInputPeer(r.ctx, me, req.Peer)
		if err != nil || rp.ChannelType != models.ChannelTypeGroup {
			return nil, true, tgerr.New(400, "PEER_ID_INVALID")
		}
		grp, err := g.store.GetGroup(r.ctx, rp.TargetID)
		if err != nil || grp == nil {
			return nil, true, tgerr.New(400, "CHANNEL_INVALID")
		}
		if !g.canAccessChannel(r.ctx, me.UID, grp.GroupID, models.ChannelTypeGroup) {
			return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
		}
		list, _ := g.store.ListForumTopics(r.ctx, grp.GroupID)
		q := strings.ToLower(strings.TrimSpace(req.Q))
		limit := req.Limit
		if limit <= 0 || limit > 100 {
			limit = 50
		}
		// Compute latest message per topic (supporting both t_ and top_ prefixes)
		latestByTopic := map[string]*models.AuditMessage{}
		if msgs, err := g.store.ListChannelMessages(r.ctx, grp.GroupID, models.ChannelTypeGroup, 200); err == nil {
			for i := range msgs {
				tid := strings.TrimSpace(msgs[i].TopicID)
				if tid == "" {
					tid = "t_general"
				}
				for _, alias := range NormalizeTopicIDAliases(tid) {
					if prev, ok := latestByTopic[alias]; !ok || msgs[i].CreatedAt.After(prev.CreatedAt) {
						mCopy := msgs[i]
						latestByTopic[alias] = &mCopy
					}
				}
			}
		}
		matchedList := make([]models.ForumTopic, 0, len(list))
		for _, t := range list {
			if q != "" && !strings.Contains(strings.ToLower(t.Title), q) {
				continue
			}
			if req.Closed && !t.IsClosed {
				continue
			}
			matchedList = append(matchedList, t)
		}
		totalCount := len(matchedList)
		startIdx := 0
		if req.OffsetTopic != 0 || req.OffsetID != 0 {
			for i, t := range matchedList {
				tidInt := g.idMap.MsgID(t.TopicID)
				topID := tidInt
				if lm, ok := latestByTopic[t.TopicID]; ok && lm.TGMsgID > 0 {
					topID = lm.TGMsgID
				}
				if (req.OffsetTopic != 0 && tidInt == req.OffsetTopic) || (req.OffsetID != 0 && topID == req.OffsetID) {
					startIdx = i + 1
					break
				}
			}
		} else if req.OffsetDate > 0 {
			for startIdx < len(matchedList) {
				ts := int(matchedList[startIdx].LastMessageAt.Unix())
				if ts == 0 {
					ts = int(matchedList[startIdx].CreatedAt.Unix())
				}
				if ts >= req.OffsetDate {
					startIdx++
				} else {
					break
				}
			}
		}
		if startIdx > len(matchedList) {
			startIdx = len(matchedList)
		}
		topics := make([]tg.ForumTopicClass, 0, limit)
		topMsgs := make([]tg.MessageClass, 0, limit)
		userMap := map[int64]*tg.User{}
		for _, t := range matchedList[startIdx:] {
			topMsgID := g.idMap.MsgID(t.TopicID)
			if lm, ok := latestByTopic[t.TopicID]; ok {
				tgM, us, _ := g.mapAuditMessage(r.ctx, lm, me.UID)
				topMsgID = tgM.ID
				topMsgs = append(topMsgs, tgM)
				for _, u := range us {
					if tu, ok := u.(*tg.User); ok {
						userMap[tu.ID] = tu
					}
				}
			}
			topics = append(topics, g.mapForumTopic(r.ctx, t, grp, me, topMsgID))
			if t.CreatorUID != "" {
				if u, err := g.store.GetUserByUID(r.ctx, t.CreatorUID); err == nil && u != nil {
					tu := g.mapUser(r.ctx, u, me.UID, false)
					userMap[tu.ID] = tu
				}
			}
			if len(topics) >= limit {
				break
			}
		}
		ch := g.mapChannel(r.ctx, grp, me.UID)
		return &tg.MessagesForumTopics{
			Count:    totalCount,
			Topics:   topics,
			Messages: topMsgs,
			Chats:    []tg.ChatClass{ch},
			Users:    mapValuesUsers(userMap),
			Pts:      g.currentChannelPts(grp.GroupID),
		}, true, nil

	case tg.MessagesGetForumTopicsByIDRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesGetForumTopicsByIDRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		rp, err := g.resolveInputPeer(r.ctx, me, req.Peer)
		if err != nil || rp.ChannelType != models.ChannelTypeGroup {
			return nil, true, tgerr.New(400, "PEER_ID_INVALID")
		}
		grp, err := g.store.GetGroup(r.ctx, rp.TargetID)
		if err != nil || grp == nil {
			return nil, true, tgerr.New(400, "CHANNEL_INVALID")
		}
		if !g.canAccessChannel(r.ctx, me.UID, grp.GroupID, models.ChannelTypeGroup) {
			return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
		}
		list, _ := g.store.ListForumTopics(r.ctx, grp.GroupID)
		byIntID := map[int]models.ForumTopic{}
		for _, t := range list {
			byIntID[g.idMap.MsgID(t.TopicID)] = t
		}
		topics := make([]tg.ForumTopicClass, 0, len(req.Topics))
		userMap := map[int64]*tg.User{}
		for _, tid := range req.Topics {
			if t, ok := byIntID[tid]; ok {
				topics = append(topics, g.mapForumTopic(r.ctx, t, grp, me, tid))
				if u, err := g.store.GetUserByUID(r.ctx, t.CreatorUID); err == nil && u != nil {
					tu := g.mapUser(r.ctx, u, me.UID, false)
					userMap[tu.ID] = tu
				}
			} else {
				topics = append(topics, &tg.ForumTopicDeleted{ID: tid})
			}
		}
		return &tg.MessagesForumTopics{
			Count:  len(topics),
			Topics: topics,
			Chats:  []tg.ChatClass{g.mapChannel(r.ctx, grp, me.UID)},
			Users:  mapValuesUsers(userMap),
			Pts:    g.currentChannelPts(grp.GroupID),
		}, true, nil

	case tg.MessagesEditForumTopicRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_forum_topics") {
			return nil, true, tgerr.New(403, "FORUM_TOPICS_DISABLED_BY_ADMIN")
		}
		var req tg.MessagesEditForumTopicRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		rp, err := g.resolveInputPeer(r.ctx, me, req.Peer)
		if err != nil || rp.ChannelType != models.ChannelTypeGroup {
			return nil, true, tgerr.New(400, "PEER_ID_INVALID")
		}
		grp, err := g.store.GetGroup(r.ctx, rp.TargetID)
		if err != nil || grp == nil {
			return nil, true, tgerr.New(400, "CHANNEL_INVALID")
		}
		if !g.canAccessChannel(r.ctx, me.UID, grp.GroupID, models.ChannelTypeGroup) {
			return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
		}
		list, _ := g.store.ListForumTopics(r.ctx, grp.GroupID)
		var matched *models.ForumTopic
		for i := range list {
			if g.idMap.MsgID(list[i].TopicID) == req.TopicID {
				matched = &list[i]
				break
			}
		}
		if matched == nil {
			return nil, true, tgerr.New(400, "TOPIC_ID_INVALID")
		}
		if !g.isGroupManager(r.ctx, grp, me) && matched.CreatorUID != me.UID {
			return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
		}
		var titlePtr *string
		if t, ok := req.GetTitle(); ok && strings.TrimSpace(t) != "" {
			trimmed := strings.TrimSpace(t)
			titlePtr = &trimmed
		}
		var closedPtr *bool
		if c, ok := req.GetClosed(); ok {
			closedPtr = &c
		}
		updatedTopic, err := g.store.UpdateForumTopic(r.ctx, grp.GroupID, matched.TopicID, titlePtr, nil, closedPtr)
		if err != nil {
			return nil, true, tgerr.New(500, "TOPIC_EDIT_FAILED")
		}
		g.broadcastTopicUpdatedWS(grp.GroupID, updatedTopic, "")
		ch := g.mapChannel(r.ctx, grp, me.UID)
		nowSec := int(time.Now().Unix())
		g.pushUpdatesToUsers(g.groupMemberUIDs(r.ctx, grp.GroupID, grp.MemberUIDs), r.session.key(), func(sessCtx context.Context, viewerUID string) tg.UpdatesClass {
			vch := g.mapChannel(sessCtx, grp, viewerUID)
			return &tg.Updates{
				Updates: []tg.UpdateClass{&tg.UpdateChannel{ChannelID: vch.ID}},
				Chats:   []tg.ChatClass{vch},
				Date:    nowSec,
			}
		})
		return &tg.Updates{
			Updates: []tg.UpdateClass{&tg.UpdateChannel{ChannelID: ch.ID}},
			Chats:   []tg.ChatClass{ch},
			Date:    nowSec,
		}, true, nil

	case tg.MessagesUpdatePinnedForumTopicRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_forum_topics") {
			return nil, true, tgerr.New(403, "FORUM_TOPICS_DISABLED_BY_ADMIN")
		}
		var req tg.MessagesUpdatePinnedForumTopicRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		rp, err := g.resolveInputPeer(r.ctx, me, req.Peer)
		if err != nil || rp.ChannelType != models.ChannelTypeGroup {
			return nil, true, tgerr.New(400, "PEER_ID_INVALID")
		}
		grp, err := g.store.GetGroup(r.ctx, rp.TargetID)
		if err != nil || grp == nil {
			return nil, true, tgerr.New(400, "CHANNEL_INVALID")
		}
		if !g.isGroupManager(r.ctx, grp, me) {
			return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
		}
		list, _ := g.store.ListForumTopics(r.ctx, grp.GroupID)
		var matched *models.ForumTopic
		for i := range list {
			if g.idMap.MsgID(list[i].TopicID) == req.TopicID {
				matched = &list[i]
				break
			}
		}
		if matched == nil {
			return nil, true, tgerr.New(400, "TOPIC_ID_INVALID")
		}
		pinned := req.Pinned
		updatedTopic, err := g.store.UpdateForumTopic(r.ctx, grp.GroupID, matched.TopicID, nil, &pinned, nil)
		if err != nil {
			return nil, true, tgerr.New(500, "TOPIC_PIN_FAILED")
		}
		g.broadcastTopicUpdatedWS(grp.GroupID, updatedTopic, "")
		ch := g.mapChannel(r.ctx, grp, me.UID)
		nowSec := int(time.Now().Unix())
		g.pushUpdatesToUsers(g.groupMemberUIDs(r.ctx, grp.GroupID, grp.MemberUIDs), r.session.key(), func(sessCtx context.Context, viewerUID string) tg.UpdatesClass {
			vch := g.mapChannel(sessCtx, grp, viewerUID)
			return &tg.Updates{
				Updates: []tg.UpdateClass{&tg.UpdateChannel{ChannelID: vch.ID}},
				Chats:   []tg.ChatClass{vch},
				Date:    nowSec,
			}
		})
		return &tg.Updates{
			Updates: []tg.UpdateClass{&tg.UpdateChannel{ChannelID: ch.ID}},
			Chats:   []tg.ChatClass{ch},
			Date:    nowSec,
		}, true, nil

	case tg.MessagesGetRepliesRequestTypeID:
		return g.handleMessagesGetReplies(r)

	case tg.MessagesDeleteTopicHistoryRequestTypeID:
		return g.handleMessagesDeleteTopicHistory(r)

	case tg.MessagesGetSearchResultsCalendarRequestTypeID:
		return g.handleMessagesGetSearchResultsCalendar(r)

	case tg.MessagesGetSearchResultsPositionsRequestTypeID:
		return g.handleMessagesGetSearchResultsPositions(r)

	// ==================== 3. 24h Stories / Moments (stories.*) ====================

	case tg.StoriesCanSendStoryRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.StoriesCanSendStoryRequest
		_ = req.Decode(r.buf)
		if !g.isFeatureAllowed(r.ctx, me, "allow_stories") {
			return nil, true, tgerr.New(403, "STORIES_DISABLED_BY_ADMIN")
		}
		settings, _ := g.store.GetSettings(r.ctx)
		dailyLimit := models.EffectiveStoryDailyLimit(settings)
		if models.IsAdminRole(me.Role) && settings.AdminBypassFlags {
			return &tg.StoriesCanSendStoryCount{CountRemains: dailyLimit}, true, nil
		}
		used, _ := g.store.CountUserStoriesSince(r.ctx, me.UID, time.Now().UTC().Add(-24*time.Hour))
		remaining := dailyLimit - used
		if remaining <= 0 {
			return nil, true, tgerr.New(420, "STORIES_TOO_MUCH")
		}
		return &tg.StoriesCanSendStoryCount{CountRemains: remaining}, true, nil

	case tg.StoriesSendStoryRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_stories") {
			return nil, true, tgerr.New(403, "STORIES_DISABLED_BY_ADMIN")
		}
		var req tg.StoriesSendStoryRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		settings, _ := g.store.GetSettings(r.ctx)
		isAdminBypass := models.IsAdminRole(me.Role) && settings.AdminBypassFlags
		dailyLimit := models.EffectiveStoryDailyLimit(settings)
		if !isAdminBypass {
			used, _ := g.store.CountUserStoriesSince(r.ctx, me.UID, time.Now().UTC().Add(-24*time.Hour))
			if used >= dailyLimit {
				return nil, true, tgerr.New(420, "STORIES_TOO_MUCH")
			}
		}
		caption := strings.TrimSpace(req.Caption)
		if utf8.RuneCountInString(caption) > models.MaxStoryCaptionRunes {
			return nil, true, tgerr.New(400, "STORY_CAPTION_TOO_LONG")
		}
		maxVideoSec := models.EffectiveStoryMaxVideoSec(settings)
		committed, mediaErr := g.commitStoryMediaInput(r.ctx, me, req.Media, maxVideoSec)
		if mediaErr != nil {
			return nil, true, mediaErr
		}
		privacy, allowUIDs, blockUIDs := g.parseStoryPrivacyRules(r.ctx, me, req.PrivacyRules)
		var entitiesJSON string
		if ents, ok := req.GetEntities(); ok && len(ents) > 0 {
			if raw, mErr := json.Marshal(encodeMessageEntities(ents)); mErr == nil {
				entitiesJSON = string(raw)
			}
		}
		periodSec := 86400
		if p, ok := req.GetPeriod(); ok && p > 0 {
			if p < 3600 {
				p = 86400
			} else if p > 48*3600 {
				p = 48 * 3600
			}
			periodSec = p
		}
		forceNoForwards := !isAdminBypass && (settings.Features.GlobalProtectContent || !settings.Features.AllowMediaDownload)
		noForwards := req.Noforwards || forceNoForwards || settings.StoryDefaultNoForwards
		now := time.Now().UTC()
		st := &models.UserStory{
			StoryID:      "st_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12],
			UserUID:      me.UID,
			MediaURL:     committed.MediaURL,
			MediaFileID:  committed.MediaFileID,
			ThumbURL:     committed.ThumbURL,
			ThumbFileID:  committed.ThumbFileID,
			MediaType:    committed.MediaType,
			DurationMS:   committed.DurationMS,
			Width:        committed.Width,
			Height:       committed.Height,
			Caption:      caption,
			Privacy:      privacy,
			NoForwards:   noForwards,
			EntitiesJSON: entitiesJSON,
			AllowUserIDs: allowUIDs,
			BlockUserIDs: blockUIDs,
			IsPinned:     req.Pinned,
			CreatedAt:    now,
			ExpiresAt:    now.Add(time.Duration(periodSec) * time.Second),
		}
		if err := g.store.CreateStory(r.ctx, st); err != nil {
			return nil, true, tgerr.New(500, "STORY_SEND_FAILED")
		}
		g.idMap.ClearMsgMissCache()
		g.consumeDirectUploadMediaFromInputMedia(me.UID, req.Media)
		st.StoryIntID = g.idMap.MsgID(st.StoryID)
		g.fanoutStoryUpdate(r.ctx, r.session.key(), st, "created", false)
		meTG := g.mapUser(r.ctx, me, me.UID, true)
		item := g.mapStoryItem(r.ctx, *st, me.UID)
		return &tg.Updates{
			Updates: []tg.UpdateClass{
				&tg.UpdateStory{
					Peer:  &tg.PeerUser{UserID: meTG.ID},
					Story: item,
				},
			},
			Users: []tg.UserClass{meTG},
			Date:  int(now.Unix()),
		}, true, nil

	case tg.StoriesEditStoryRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_stories") {
			return nil, true, tgerr.New(403, "STORIES_DISABLED_BY_ADMIN")
		}
		var req tg.StoriesEditStoryRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		goID := g.idMap.ResolveGoMsgID(req.ID)
		if goID == "" {
			return nil, true, tgerr.New(400, "STORY_ID_INVALID")
		}
		st, err := g.store.GetStory(r.ctx, goID)
		if err != nil || st == nil {
			return nil, true, tgerr.New(400, "STORY_ID_INVALID")
		}
		if st.UserUID != me.UID && !models.IsAdminRole(me.Role) {
			return nil, true, tgerr.New(403, "STORY_NOT_FOUND")
		}
		settings, _ := g.store.GetSettings(r.ctx)
		if capVal, ok := req.GetCaption(); ok {
			trimmed := strings.TrimSpace(capVal)
			if utf8.RuneCountInString(trimmed) > models.MaxStoryCaptionRunes {
				return nil, true, tgerr.New(400, "STORY_CAPTION_TOO_LONG")
			}
			st.Caption = trimmed
		}
		if ents, ok := req.GetEntities(); ok {
			if len(ents) == 0 {
				st.EntitiesJSON = ""
			} else if raw, mErr := json.Marshal(encodeMessageEntities(ents)); mErr == nil {
				st.EntitiesJSON = string(raw)
			}
		}
		if rules, ok := req.GetPrivacyRules(); ok {
			privacy, allowUIDs, blockUIDs := g.parseStoryPrivacyRules(r.ctx, me, rules)
			st.Privacy = privacy
			st.AllowUserIDs = allowUIDs
			st.BlockUserIDs = blockUIDs
		}
		if mediaIn, ok := req.GetMedia(); ok && mediaIn != nil {
			committed, mediaErr := g.commitStoryMediaInput(r.ctx, me, mediaIn, models.EffectiveStoryMaxVideoSec(settings))
			if mediaErr != nil {
				return nil, true, mediaErr
			}
			st.MediaURL = committed.MediaURL
			st.MediaFileID = committed.MediaFileID
			st.ThumbURL = committed.ThumbURL
			st.ThumbFileID = committed.ThumbFileID
			st.MediaType = committed.MediaType
			st.DurationMS = committed.DurationMS
			st.Width = committed.Width
			st.Height = committed.Height
		}
		now := time.Now().UTC()
		st.IsEdited = true
		st.EditedAt = &now
		updated, err := g.store.UpdateStory(r.ctx, st)
		if err != nil {
			return nil, true, tgerr.New(500, "STORY_EDIT_FAILED")
		}
		if mediaIn, ok := req.GetMedia(); ok && mediaIn != nil {
			g.consumeDirectUploadMediaFromInputMedia(me.UID, mediaIn)
		}
		if updated != nil {
			st = updated
		}
		g.fanoutStoryUpdate(r.ctx, r.session.key(), st, "updated", false)
		ownerUser := me
		if st.UserUID != me.UID {
			if ou, uErr := g.store.GetUserByUID(r.ctx, st.UserUID); uErr == nil && ou != nil {
				ownerUser = ou
			}
		}
		ownerTG := g.mapUser(r.ctx, ownerUser, me.UID, ownerUser.UID == me.UID)
		item := g.mapStoryItem(r.ctx, *st, me.UID)
		return &tg.Updates{
			Updates: []tg.UpdateClass{
				&tg.UpdateStory{
					Peer:  &tg.PeerUser{UserID: ownerTG.ID},
					Story: item,
				},
			},
			Users: []tg.UserClass{ownerTG},
			Date:  int(now.Unix()),
		}, true, nil

	case tg.StoriesSendReactionRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_stories") {
			return nil, true, tgerr.New(403, "STORIES_DISABLED_BY_ADMIN")
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_reactions") {
			return nil, true, tgerr.New(403, "REACTIONS_DISABLED_BY_ADMIN")
		}
		var req tg.StoriesSendReactionRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		rp, err := g.resolveInputPeer(r.ctx, me, req.Peer)
		if err != nil || rp.ChannelType != models.ChannelTypePerson || rp.TargetID == "" {
			return nil, true, tgerr.New(400, "PEER_ID_INVALID")
		}
		goID := g.idMap.ResolveGoMsgID(req.StoryID)
		if goID == "" {
			return nil, true, tgerr.New(400, "STORY_ID_INVALID")
		}
		st, err := g.store.GetStory(r.ctx, goID)
		if err != nil || st == nil || st.UserUID != rp.TargetID {
			return nil, true, tgerr.New(400, "STORY_ID_INVALID")
		}
		if !g.canViewerSeeStory(r.ctx, st, me.UID) {
			return nil, true, tgerr.New(403, "STORY_NOT_FOUND")
		}
		emoji := ""
		if req.Reaction != nil {
			if rk, ok := encodeReactionKey(req.Reaction); ok {
				emoji = rk
			}
		}
		if err := g.store.ReactStory(r.ctx, goID, me.UID, emoji); err != nil {
			return nil, true, tgerr.New(500, "STORY_REACT_FAILED")
		}
		fresh, fErr := g.store.GetStory(r.ctx, goID)
		if fErr != nil || fresh == nil {
			fresh = st
		}
		fresh.MyReaction = emoji
		ownerTGID := g.idMap.UserID(r.ctx, g.store, fresh.UserUID)
		ownerPeer := &tg.PeerUser{UserID: ownerTGID}
		now := int(time.Now().Unix())
		// Notify story owner & actor's other sessions + WS
		notifyUIDs := []string{fresh.UserUID}
		if me.UID != fresh.UserUID {
			notifyUIDs = append(notifyUIDs, me.UID)
		}
		g.pushUpdatesToUsers(notifyUIDs, r.session.key(), func(sessCtx context.Context, viewerUID string) tg.UpdatesClass {
			stCopy := *fresh
			if viewerUID == me.UID {
				stCopy.MyReaction = emoji
			} else {
				stCopy.MyReaction = ""
			}
			return &tg.Updates{
				Updates: []tg.UpdateClass{
					&tg.UpdateStory{
						Peer:  ownerPeer,
						Story: g.mapStoryItem(sessCtx, stCopy, viewerUID),
					},
				},
				Date: now,
			}
		})
		if g.hub != nil {
			payload, _ := json.Marshal(map[string]any{
				"action":       "reacted",
				"owner_uid":    fresh.UserUID,
				"story_id":     fresh.StoryID,
				"story_int_id": g.idMap.MsgID(fresh.StoryID),
				"origin":       "mtproto",
			})
			g.hub.PushToUIDs(notifyUIDs, wshub.Event{
				Type:      "story.updated",
				FromUID:   me.UID,
				Payload:   payload,
				Timestamp: time.Now().UnixMilli(),
			})
		}
		return &tg.Updates{
			Updates: []tg.UpdateClass{
				&tg.UpdateStory{
					Peer:  ownerPeer,
					Story: g.mapStoryItem(r.ctx, *fresh, me.UID),
				},
			},
			Date: now,
		}, true, nil

	case tg.StoriesGetStoriesByIDRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_stories") {
			return &tg.StoriesStories{Count: 0, Stories: []tg.StoryItemClass{}, Users: []tg.UserClass{}}, true, nil
		}
		var req tg.StoriesGetStoriesByIDRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		rp, err := g.resolveInputPeer(r.ctx, me, req.Peer)
		if err != nil || rp.ChannelType != models.ChannelTypePerson || rp.TargetID == "" {
			return nil, true, tgerr.New(400, "PEER_ID_INVALID")
		}
		targetUID := rp.TargetID
		ids := capDedupIntIDs(req.ID, maxMTProtoBatchIDs)
		items := make([]tg.StoryItemClass, 0, len(ids))
		for _, sid := range ids {
			goID := g.idMap.ResolveGoMsgID(sid)
			if goID == "" {
				continue
			}
			st, sErr := g.store.GetStory(r.ctx, goID)
			if sErr != nil || st == nil || st.UserUID != targetUID {
				continue
			}
			if !g.canViewerSeeStory(r.ctx, st, me.UID) {
				continue
			}
			if v, found, vErr := g.store.GetStoryViewer(r.ctx, goID, me.UID); vErr == nil && found && v != nil {
				st.ViewedByMe = true
				st.MyReaction = v.Reaction
			}
			items = append(items, g.mapStoryItem(r.ctx, *st, me.UID))
		}
		var users []tg.UserClass
		if u, uErr := g.store.GetUserByUID(r.ctx, targetUID); uErr == nil && u != nil {
			users = append(users, g.mapUser(r.ctx, u, me.UID, targetUID == me.UID))
		}
		return &tg.StoriesStories{
			Count:   len(items),
			Stories: items,
			Users:   users,
		}, true, nil

	case tg.StoriesGetStoriesViewsRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.StoriesGetStoriesViewsRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_stories") {
			return &tg.StoriesStoryViews{Views: []tg.StoryViews{}, Users: []tg.UserClass{}}, true, nil
		}
		rp, err := g.resolveInputPeer(r.ctx, me, req.Peer)
		if err != nil || rp.ChannelType != models.ChannelTypePerson || rp.TargetID == "" {
			return nil, true, tgerr.New(400, "PEER_ID_INVALID")
		}
		targetUID := rp.TargetID
		ids := capDedupIntIDs(req.ID, maxMTProtoBatchIDs)
		views := make([]tg.StoryViews, 0, len(ids))
		userMap := make(map[int64]*tg.User)
		for _, sid := range ids {
			goID := g.idMap.ResolveGoMsgID(sid)
			if goID == "" {
				views = append(views, tg.StoryViews{})
				continue
			}
			st, sErr := g.store.GetStory(r.ctx, goID)
			if sErr != nil || st == nil || st.UserUID != targetUID {
				views = append(views, tg.StoryViews{})
				continue
			}
			if st.UserUID != me.UID && !models.IsAdminRole(me.Role) {
				views = append(views, tg.StoryViews{})
				continue
			}
			sv, _ := g.buildStoryViews(r.ctx, *st, me.UID, userMap)
			views = append(views, sv)
		}
		return &tg.StoriesStoryViews{
			Views: views,
			Users: mapValuesUsers(userMap),
		}, true, nil

	case tg.StoriesExportStoryLinkRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_stories") {
			return nil, true, tgerr.New(403, "STORIES_DISABLED_BY_ADMIN")
		}
		var req tg.StoriesExportStoryLinkRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		rp, err := g.resolveInputPeer(r.ctx, me, req.Peer)
		if err != nil || rp.ChannelType != models.ChannelTypePerson || rp.TargetID == "" {
			return nil, true, tgerr.New(400, "PEER_ID_INVALID")
		}
		goID := g.idMap.ResolveGoMsgID(req.ID)
		if goID == "" {
			return nil, true, tgerr.New(400, "STORY_ID_INVALID")
		}
		st, err := g.store.GetStory(r.ctx, goID)
		if err != nil || st == nil || st.UserUID != rp.TargetID {
			return nil, true, tgerr.New(400, "STORY_ID_INVALID")
		}
		if !g.canViewerSeeStory(r.ctx, st, me.UID) {
			return nil, true, tgerr.New(403, "STORY_NOT_FOUND")
		}
		handle := st.UserUID
		if owner, uErr := g.store.GetUserByUID(r.ctx, st.UserUID); uErr == nil && owner != nil && strings.TrimSpace(owner.Username) != "" {
			handle = strings.TrimSpace(owner.Username)
		}
		storyIntID := g.idMap.MsgID(st.StoryID)
		return &tg.ExportedStoryLink{
			Link: fmt.Sprintf("https://%s/u/%s/s/%d", g.cfg.LinkDomain(), handle, storyIntID),
		}, true, nil

	case tg.StoriesDeleteStoriesRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.StoriesDeleteStoriesRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		ids := capDedupIntIDs(req.ID, maxMTProtoBatchIDs)
		deleted := make([]int, 0, len(ids))
		isAdmin := models.IsAdminRole(me.Role)
		for _, sid := range ids {
			goID := g.idMap.ResolveGoMsgID(sid)
			if goID == "" {
				continue
			}
			st, _ := g.store.GetStory(r.ctx, goID)
			if st == nil {
				continue
			}
			ownerUID := st.UserUID
			if ownerUID != me.UID && !isAdmin {
				continue
			}
			if err := g.store.DeleteStory(r.ctx, ownerUID, goID); err == nil {
				deleted = append(deleted, sid)
				g.fanoutStoryUpdate(r.ctx, r.session.key(), st, "deleted", isAdmin && ownerUID != me.UID)
			}
		}
		return &tg.IntVector{Elems: deleted}, true, nil

	case tg.StoriesTogglePinnedRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_stories") {
			return nil, true, tgerr.New(403, "STORIES_DISABLED_BY_ADMIN")
		}
		var req tg.StoriesTogglePinnedRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		ids := capDedupIntIDs(req.ID, maxMTProtoBatchIDs)
		toggled := make([]int, 0, len(ids))
		for _, sid := range ids {
			if goID := g.idMap.ResolveGoMsgID(sid); goID != "" {
				if err := g.store.SetStoryPinned(r.ctx, me.UID, goID, req.Pinned); err == nil {
					toggled = append(toggled, sid)
					if fresh, fErr := g.store.GetStory(r.ctx, goID); fErr == nil && fresh != nil {
						g.fanoutStoryUpdate(r.ctx, r.session.key(), fresh, "updated", false)
					}
				}
			}
		}
		return &tg.IntVector{Elems: toggled}, true, nil

	case tg.StoriesGetAllStoriesRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.StoriesGetAllStoriesRequest
		_ = req.Decode(r.buf)
		uid := me.UID
		if g.store == nil || !g.isFeatureAllowed(r.ctx, me, "allow_stories") {
			return &tg.StoriesAllStories{State: "0"}, true, nil
		}
		list, _ := g.store.ListActiveStories(r.ctx, uid)
		prefs, _ := g.store.GetUserStoryPreferences(r.ctx, uid)
		hiddenSet := make(map[string]bool, len(prefs.HiddenOwnerUIDs))
		for _, h := range prefs.HiddenOwnerUIDs {
			if h != "" && h != uid {
				hiddenSet[h] = true
			}
		}
		byUser := map[string][]models.UserStory{}
		order := make([]string, 0)
		for _, st := range list {
			isHiddenOwner := st.UserUID != uid && hiddenSet[st.UserUID]
			if req.Hidden {
				if !isHiddenOwner {
					continue
				}
			} else if isHiddenOwner {
				continue
			}
			if _, ok := byUser[st.UserUID]; !ok {
				order = append(order, st.UserUID)
			}
			byUser[st.UserUID] = append(byUser[st.UserUID], st)
		}
		peerStories := make([]tg.PeerStories, 0, len(order))
		userMap := map[int64]*tg.User{}
		var latestUnix int64
		for _, ownerUID := range order {
			ownerStories := byUser[ownerUID]
			sort.Slice(ownerStories, func(i, j int) bool { return ownerStories[i].CreatedAt.Before(ownerStories[j].CreatedAt) })
			tgUID := g.idMap.UserID(r.ctx, g.store, ownerUID)
			if u, err := g.store.GetUserByUID(r.ctx, ownerUID); err == nil && u != nil {
				tu := g.mapUser(r.ctx, u, uid, ownerUID == uid)
				if ownerUID != uid && hiddenSet[ownerUID] {
					tu.SetStoriesHidden(true)
				}
				userMap[tu.ID] = tu
				tgUID = tu.ID
			}
			items := make([]tg.StoryItemClass, 0, len(ownerStories))
			maxRead := 0
			for _, st := range ownerStories {
				if ts := st.CreatedAt.Unix(); ts > latestUnix {
					latestUnix = ts
				}
				it := g.mapStoryItem(r.ctx, st, uid)
				items = append(items, it)
				if st.ViewedByMe && it.ID > maxRead {
					maxRead = it.ID
				}
			}
			ps := tg.PeerStories{
				Peer:    &tg.PeerUser{UserID: tgUID},
				Stories: items,
			}
			if maxRead > 0 {
				ps.SetMaxReadID(maxRead)
			}
			peerStories = append(peerStories, ps)
		}
		stateStr := fmt.Sprintf("v1:%d:%d", len(peerStories), latestUnix)
		if req.Next {
			return &tg.StoriesAllStories{
				HasMore:     false,
				Count:       len(peerStories),
				State:       stateStr,
				PeerStories: []tg.PeerStories{},
				Users:       []tg.UserClass{},
			}, true, nil
		}
		if req.State != "" && req.State == stateStr {
			return &tg.StoriesAllStoriesNotModified{State: stateStr}, true, nil
		}
		return &tg.StoriesAllStories{
			Count:       len(peerStories),
			State:       stateStr,
			PeerStories: peerStories,
			Users:       mapValuesUsers(userMap),
		}, true, nil

	case tg.StoriesGetPeerStoriesRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.StoriesGetPeerStoriesRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		rp, err := g.resolveInputPeer(r.ctx, me, req.Peer)
		if err != nil {
			return nil, true, err
		}
		targetUID := rp.TargetID
		if targetUID == "" {
			targetUID = me.UID
		}
		tgUID := g.idMap.UserID(r.ctx, g.store, targetUID)
		var users []tg.UserClass
		if u, err := g.store.GetUserByUID(r.ctx, targetUID); err == nil && u != nil {
			tu := g.mapUser(r.ctx, u, me.UID, targetUID == me.UID)
			tgUID = tu.ID
			users = append(users, tu)
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_stories") {
			return &tg.StoriesPeerStories{
				Stories: tg.PeerStories{Peer: &tg.PeerUser{UserID: tgUID}, Stories: []tg.StoryItemClass{}},
				Users:   users,
			}, true, nil
		}
		list, _ := g.store.ListUserStories(r.ctx, targetUID, me.UID, false)
		sort.Slice(list, func(i, j int) bool { return list[i].CreatedAt.Before(list[j].CreatedAt) })
		items := make([]tg.StoryItemClass, 0, len(list))
		maxRead := 0
		for _, st := range list {
			it := g.mapStoryItem(r.ctx, st, me.UID)
			items = append(items, it)
			if st.ViewedByMe && it.ID > maxRead {
				maxRead = it.ID
			}
		}
		ps := tg.PeerStories{
			Peer:    &tg.PeerUser{UserID: tgUID},
			Stories: items,
		}
		if maxRead > 0 {
			ps.SetMaxReadID(maxRead)
		}
		return &tg.StoriesPeerStories{
			Stories: ps,
			Users:   users,
		}, true, nil

	case tg.StoriesGetPinnedStoriesRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.StoriesGetPinnedStoriesRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		targetUID := me.UID
		if rp, err := g.resolveInputPeer(r.ctx, me, req.Peer); err == nil && rp.TargetID != "" {
			targetUID = rp.TargetID
		}
		var users []tg.UserClass
		if u, err := g.store.GetUserByUID(r.ctx, targetUID); err == nil && u != nil {
			users = append(users, g.mapUser(r.ctx, u, me.UID, targetUID == me.UID))
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_stories") {
			return &tg.StoriesStories{Count: 0, Stories: []tg.StoryItemClass{}, Users: users}, true, nil
		}
		list, _ := g.store.ListPinnedUserStories(r.ctx, targetUID, me.UID)
		visibleGoIDs := make(map[string]bool, len(list))
		for _, st := range list {
			visibleGoIDs[st.StoryID] = true
		}
		total := len(list)
		page := g.paginateStoriesByOffsetID(list, req.OffsetID, req.Limit)
		items := make([]tg.StoryItemClass, 0, len(page))
		for _, st := range page {
			items = append(items, g.mapStoryItem(r.ctx, st, me.UID))
		}
		res := &tg.StoriesStories{
			Count:   total,
			Stories: items,
			Users:   users,
		}
		if topGoIDs, err := g.store.ListPinnedToTopStoryIDs(r.ctx, targetUID); err == nil && len(topGoIDs) > 0 {
			topIntIDs := make([]int, 0, len(topGoIDs))
			for _, goID := range topGoIDs {
				if !visibleGoIDs[goID] {
					continue
				}
				if sid := g.idMap.MsgID(goID); sid > 0 {
					topIntIDs = append(topIntIDs, sid)
				}
			}
			if len(topIntIDs) > 0 {
				res.SetPinnedToTop(topIntIDs)
			}
		}
		return res, true, nil

	case tg.StoriesGetStoriesArchiveRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.StoriesGetStoriesArchiveRequest
		_ = req.Decode(r.buf)
		if !g.isFeatureAllowed(r.ctx, me, "allow_stories") {
			return &tg.StoriesStories{Count: 0, Stories: []tg.StoryItemClass{}, Users: []tg.UserClass{}}, true, nil
		}
		list, _ := g.store.ListUserStories(r.ctx, me.UID, me.UID, true)
		total := len(list)
		page := g.paginateStoriesByOffsetID(list, req.OffsetID, req.Limit)
		items := make([]tg.StoryItemClass, 0, len(page))
		for _, st := range page {
			items = append(items, g.mapStoryItem(r.ctx, st, me.UID))
		}
		return &tg.StoriesStories{
			Count:   total,
			Stories: items,
			Users:   []tg.UserClass{g.mapUser(r.ctx, me, me.UID, true)},
		}, true, nil

	case tg.StoriesReadStoriesRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_stories") {
			return nil, true, tgerr.New(403, "STORIES_DISABLED_BY_ADMIN")
		}
		var req tg.StoriesReadStoriesRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		rp, err := g.resolveInputPeer(r.ctx, me, req.Peer)
		if err != nil {
			return nil, true, err
		}
		list, _ := g.store.ListUserStories(r.ctx, rp.TargetID, me.UID, false)
		readIDs := make([]int, 0)
		maxRead := 0
		for _, st := range list {
			sid := g.idMap.MsgID(st.StoryID)
			if req.MaxID == 0 || sid <= req.MaxID {
				_ = g.store.MarkStoryViewed(r.ctx, st.StoryID, me.UID)
				readIDs = append(readIDs, sid)
				if sid > maxRead {
					maxRead = sid
				}
			}
		}
		if maxRead > 0 {
			ownerPeer := &tg.PeerUser{UserID: g.idMap.UserID(r.ctx, g.store, rp.TargetID)}
			now := int(time.Now().Unix())
			g.pushUpdatesToUsers([]string{me.UID}, r.session.key(), func(_ context.Context, _ string) tg.UpdatesClass {
				return &tg.Updates{
					Updates: []tg.UpdateClass{&tg.UpdateReadStories{Peer: ownerPeer, MaxID: maxRead}},
					Date:    now,
				}
			})
		}
		return &tg.IntVector{Elems: readIDs}, true, nil

	case tg.StoriesIncrementStoryViewsRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_stories") {
			return nil, true, tgerr.New(403, "STORIES_DISABLED_BY_ADMIN")
		}
		var req tg.StoriesIncrementStoryViewsRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		ids := capDedupIntIDs(req.ID, maxMTProtoBatchIDs)
		for _, sid := range ids {
			if goID := g.idMap.ResolveGoMsgID(sid); goID != "" {
				if st, sErr := g.store.GetStory(r.ctx, goID); sErr == nil && st != nil && g.canViewerSeeStory(r.ctx, st, me.UID) {
					_ = g.store.MarkStoryViewed(r.ctx, goID, me.UID)
				}
			}
		}
		return &tg.BoolTrue{}, true, nil

	case tg.StoriesGetStoryViewsListRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.StoriesGetStoryViewsListRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_stories") {
			return &tg.StoriesStoryViewsList{Views: []tg.StoryViewClass{}, Users: []tg.UserClass{}}, true, nil
		}
		goID := g.idMap.ResolveGoMsgID(req.ID)
		if goID == "" {
			return nil, true, tgerr.New(400, "STORY_ID_INVALID")
		}
		st, err := g.store.GetStory(r.ctx, goID)
		if err != nil || st == nil {
			return nil, true, tgerr.New(400, "STORY_ID_INVALID")
		}
		if st.UserUID != me.UID && !models.IsAdminRole(me.Role) {
			return nil, true, tgerr.New(403, "STORY_NOT_FOUND")
		}
		limit := req.Limit
		if limit <= 0 || limit > 100 {
			limit = 50
		}
		allViewers, _ := g.store.ListStoryViewers(r.ctx, goID, 500)
		q := strings.ToLower(strings.TrimSpace(req.Q))
		type viewerRow struct {
			v  models.StoryViewer
			tu *tg.User
		}
		filtered := make([]viewerRow, 0, len(allViewers))
		totalReactions := 0
		for _, v := range allViewers {
			var tu *tg.User
			if u, uErr := g.store.GetUserByUID(r.ctx, v.UID); uErr == nil && u != nil {
				tu = g.mapUser(r.ctx, u, me.UID, false)
				if q != "" {
					hay := strings.ToLower(u.Nickname + " " + u.Username)
					if !strings.Contains(hay, q) {
						continue
					}
				}
			} else if q != "" {
				continue
			}
			if strings.TrimSpace(v.Reaction) != "" {
				totalReactions++
			}
			filtered = append(filtered, viewerRow{v: v, tu: tu})
		}
		if req.ReactionsFirst {
			sort.SliceStable(filtered, func(i, j int) bool {
				ri := strings.TrimSpace(filtered[i].v.Reaction) != ""
				rj := strings.TrimSpace(filtered[j].v.Reaction) != ""
				return ri && !rj
			})
		}
		startIdx := 0
		if off, pErr := strconv.Atoi(strings.TrimSpace(req.Offset)); pErr == nil && off > 0 {
			startIdx = off
		}
		if startIdx > len(filtered) {
			startIdx = len(filtered)
		}
		endIdx := startIdx + limit
		if endIdx > len(filtered) {
			endIdx = len(filtered)
		}
		views := make([]tg.StoryViewClass, 0, endIdx-startIdx)
		userMap := map[int64]*tg.User{}
		for _, row := range filtered[startIdx:endIdx] {
			tgUID := g.idMap.UserID(r.ctx, g.store, row.v.UID)
			if row.tu != nil {
				userMap[row.tu.ID] = row.tu
				tgUID = row.tu.ID
			}
			sv := &tg.StoryView{
				UserID: tgUID,
				Date:   int(row.v.ViewedAt.Unix()),
			}
			if strings.TrimSpace(row.v.Reaction) != "" {
				sv.SetReaction(decodeReactionKeyR27(row.v.Reaction))
			}
			views = append(views, sv)
		}
		res := &tg.StoriesStoryViewsList{
			Count:          len(filtered),
			ViewsCount:     len(filtered),
			ReactionsCount: totalReactions,
			Views:          views,
			Users:          mapValuesUsers(userMap),
		}
		if endIdx < len(filtered) {
			res.SetNextOffset(strconv.Itoa(endIdx))
		}
		return res, true, nil

	case tg.StoriesGetChatsToSendRequestTypeID:
		if _, err := g.requireAuth(r); err != nil {
			return nil, true, err
		}
		var req tg.StoriesGetChatsToSendRequest
		_ = req.Decode(r.buf)
		return &tg.MessagesChats{Chats: []tg.ChatClass{}}, true, nil

	case tg.StoriesTogglePeerStoriesHiddenRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.StoriesTogglePeerStoriesHiddenRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		rp, err := g.resolveInputPeer(r.ctx, me, req.Peer)
		if err != nil {
			return nil, true, err
		}
		if rp.ChannelType != models.ChannelTypePerson || rp.TargetID == "" || rp.TargetID == me.UID {
			return nil, true, tgerr.New(400, "PEER_ID_INVALID")
		}
		if _, err := g.store.SetUserStoryPeerHidden(r.ctx, me.UID, rp.TargetID, req.Hidden); err != nil {
			return nil, true, tgerr.New(500, "STORIES_PREFS_SAVE_FAILED")
		}
		return &tg.BoolTrue{}, true, nil

	case tg.StoriesTogglePinnedToTopRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_stories") {
			return nil, true, tgerr.New(403, "STORIES_DISABLED_BY_ADMIN")
		}
		var req tg.StoriesTogglePinnedToTopRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		targetUID := me.UID
		if req.Peer != nil {
			rp, pErr := g.resolveInputPeer(r.ctx, me, req.Peer)
			if pErr != nil || rp.ChannelType != models.ChannelTypePerson || rp.TargetID == "" {
				return nil, true, tgerr.New(400, "PEER_ID_INVALID")
			}
			if rp.TargetID != me.UID && !models.IsAdminRole(me.Role) {
				return nil, true, tgerr.New(403, "STORY_NOT_FOUND")
			}
			targetUID = rp.TargetID
		}
		desiredInts := capDedupIntIDs(req.ID, 3)
		desiredSet := make(map[string]bool, len(desiredInts))
		desiredGoIDs := make([]string, 0, len(desiredInts))
		for _, sid := range desiredInts {
			goID := g.idMap.ResolveGoMsgID(sid)
			if goID == "" {
				continue
			}
			st, sErr := g.store.GetStory(r.ctx, goID)
			if sErr != nil || st == nil || st.UserUID != targetUID {
				continue
			}
			desiredSet[goID] = true
			desiredGoIDs = append(desiredGoIDs, goID)
		}
		existingTop, _ := g.store.ListPinnedToTopStoryIDs(r.ctx, targetUID)
		for _, oldID := range existingTop {
			if !desiredSet[oldID] {
				_ = g.store.SetStoryPinnedToTop(r.ctx, targetUID, oldID, false)
			}
		}
		for _, goID := range desiredGoIDs {
			_ = g.store.SetStoryPinned(r.ctx, targetUID, goID, true)
			_ = g.store.SetStoryPinnedToTop(r.ctx, targetUID, goID, true)
		}
		return &tg.BoolTrue{}, true, nil

	case tg.StoriesGetStoryReactionsListRequestTypeID:
		if _, err := g.requireAuth(r); err != nil {
			return nil, true, err
		}
		var req tg.StoriesGetStoryReactionsListRequest
		_ = req.Decode(r.buf)
		return &tg.StoriesStoryReactionsList{
			Count:     0,
			Reactions: []tg.StoryReactionClass{},
			Chats:     []tg.ChatClass{},
			Users:     []tg.UserClass{},
		}, true, nil

	case tg.StoriesReportRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_user_reports") {
			return nil, true, tgerr.New(403, "REPORTS_DISABLED_BY_ADMIN")
		}
		var req tg.StoriesReportRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		reason := strings.TrimSpace(string(req.Option))
		if reason == "" {
			reason = "spam"
		}
		ids := capDedupIntIDs(req.ID, 20)
		for _, sid := range ids {
			goID := g.idMap.ResolveGoMsgID(sid)
			if goID == "" {
				continue
			}
			st, sErr := g.store.GetStory(r.ctx, goID)
			if sErr != nil || st == nil || !g.canViewerSeeStory(r.ctx, st, me.UID) {
				continue
			}
			snippet := "[动态] " + st.StoryID
			if strings.TrimSpace(st.Caption) != "" {
				snippet = "[动态] " + strings.TrimSpace(st.Caption)
			}
			if len([]rune(snippet)) > 200 {
				snippet = string([]rune(snippet)[:200]) + "..."
			}
			_ = g.store.CreateModerationReport(r.ctx, &models.ModerationReport{
				ReportID:       "rep_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12],
				ReporterUID:    me.UID,
				TargetUID:      st.UserUID,
				ChannelID:      st.UserUID,
				ChannelType:    models.ChannelTypePerson,
				MessageID:      "story:" + st.StoryID,
				Reason:         reason,
				Comment:        strings.TrimSpace(req.Message),
				MessageSnippet: snippet,
			})
		}
		return &tg.ReportResultReported{}, true, nil

	// ==================== 4. Wallpapers, Chat Themes & Birthday ====================

	case tg.AccountGetWallPapersRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.AccountGetWallPapersRequest
		_ = req.Decode(r.buf)
		if !g.isFeatureAllowed(r.ctx, me, "allow_chat_themes") {
			return &tg.AccountWallPapers{
				Hash:       0,
				Wallpapers: []tg.WallPaperClass{},
			}, true, nil
		}
		out := make([]tg.WallPaperClass, 0, len(builtinWallpapers)+4)
		for _, bw := range builtinWallpapers {
			out = append(out, buildBuiltinWallPaperNoFile(bw))
		}
		if g.store != nil {
			if userWPs, err := g.store.ListUserWallpapers(r.ctx, me.UID); err == nil {
				for _, uw := range userWPs {
					out = append(out, g.buildWallPaperFromUserModel(r.ctx, uw))
				}
			}
		}
		return &tg.AccountWallPapers{
			Hash:       int64(len(out) + 406),
			Wallpapers: out,
		}, true, nil

	case tg.AccountGetWallPaperRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.AccountGetWallPaperRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_chat_themes") {
			return nil, true, tgerr.New(403, "CHAT_THEMES_DISABLED_BY_ADMIN")
		}
		switch wpIn := req.Wallpaper.(type) {
		case *tg.InputWallPaperSlug:
			slug := strings.TrimSpace(wpIn.Slug)
			for _, bw := range builtinWallpapers {
				if bw.Slug == slug {
					return buildBuiltinWallPaperNoFile(bw), true, nil
				}
			}
			if g.store != nil {
				if userWPs, uErr := g.store.ListUserWallpapers(r.ctx, me.UID); uErr == nil {
					for _, uw := range userWPs {
						if strings.TrimSpace(uw.Slug) == slug {
							return g.buildWallPaperFromUserModel(r.ctx, uw), true, nil
						}
					}
				}
			}
		case *tg.InputWallPaper:
			for _, bw := range builtinWallpapers {
				if bw.ID == wpIn.ID {
					return buildBuiltinWallPaperNoFile(bw), true, nil
				}
			}
			if g.store != nil {
				if userWPs, uErr := g.store.ListUserWallpapers(r.ctx, me.UID); uErr == nil {
					for _, uw := range userWPs {
						wpID := int64(fnvPositive64("wp", uw.ID, 1_000_000, 820_000))
						if wpID == wpIn.ID {
							return g.buildWallPaperFromUserModel(r.ctx, uw), true, nil
						}
					}
				}
			}
		case *tg.InputWallPaperNoFile:
			for _, bw := range builtinWallpapers {
				if bw.ID == wpIn.ID {
					return buildBuiltinWallPaperNoFile(bw), true, nil
				}
			}
			if g.store != nil {
				if userWPs, uErr := g.store.ListUserWallpapers(r.ctx, me.UID); uErr == nil {
					for _, uw := range userWPs {
						wpID := int64(fnvPositive64("wp", uw.ID, 1_000_000, 820_000))
						if wpID == wpIn.ID {
							return g.buildWallPaperFromUserModel(r.ctx, uw), true, nil
						}
					}
				}
			}
		}
		return nil, true, tgerr.New(400, "WALLPAPER_INVALID")

	case tg.AccountGetChatThemesRequestTypeID:
		var req tg.AccountGetChatThemesRequest
		_ = req.Decode(r.buf)
		allowThemes := true
		if g.store != nil {
			if uid := r.session.getUserUID(); uid != "" {
				if u, uErr := g.store.GetUserByUID(r.ctx, uid); uErr == nil && u != nil {
					allowThemes = g.isFeatureAllowed(r.ctx, u, "allow_chat_themes")
				} else if sys, sErr := g.store.GetSettings(r.ctx); sErr == nil {
					allowThemes = sys.Features.AllowChatThemes
				}
			} else if sys, sErr := g.store.GetSettings(r.ctx); sErr == nil {
				allowThemes = sys.Features.AllowChatThemes
			}
		}
		if !allowThemes {
			return &tg.AccountThemes{
				Hash:   0,
				Themes: []tg.Theme{},
			}, true, nil
		}
		themes := make([]tg.Theme, 0, len(builtinChatThemes))
		for _, ct := range builtinChatThemes {
			dayWS := tg.WallPaperSettings{}
			dayWS.SetBackgroundColor(ct.BgDay)
			dayWP := &tg.WallPaperNoFile{ID: ct.ID * 10}
			dayWP.SetSettings(dayWS)
			daySet := tg.ThemeSettings{
				BaseTheme:   &tg.BaseThemeClassic{},
				AccentColor: ct.AccentDay,
			}
			daySet.SetWallpaper(dayWP)

			nightWS := tg.WallPaperSettings{}
			nightWS.SetBackgroundColor(ct.BgNight)
			nightWP := &tg.WallPaperNoFile{ID: ct.ID*10 + 1, Dark: true}
			nightWP.SetSettings(nightWS)
			nightSet := tg.ThemeSettings{
				BaseTheme:   &tg.BaseThemeNight{},
				AccentColor: ct.AccentNight,
			}
			nightSet.SetWallpaper(nightWP)

			th := tg.Theme{
				Default:    true,
				ForChat:    true,
				ID:         ct.ID,
				AccessHash: g.idMap.AccessHash("theme", ct.ID),
				Slug:       ct.Slug,
				Title:      ct.Title,
			}
			th.SetEmoticon(ct.Emoticon)
			th.SetSettings([]tg.ThemeSettings{daySet, nightSet})
			themes = append(themes, th)
		}
		const chatThemesHash int64 = 406001
		if req.Hash == chatThemesHash {
			return &tg.AccountThemesNotModified{}, true, nil
		}
		return &tg.AccountThemes{
			Hash:   chatThemesHash,
			Themes: themes,
		}, true, nil

	case tg.MessagesSetChatWallPaperRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_chat_themes") {
			return nil, true, tgerr.New(403, "CHAT_THEMES_DISABLED_BY_ADMIN")
		}
		var req tg.MessagesSetChatWallPaperRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		rp, err := g.resolveInputPeer(r.ctx, me, req.Peer)
		if err != nil {
			return nil, true, err
		}
		if !g.canAccessChannel(r.ctx, me.UID, rp.ChannelKey, rp.ChannelType) {
			return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
		}
		nowUnix := int(time.Now().Unix())
		if req.Revert {
			_ = g.store.SetSystemKV(r.ctx, chatWallpaperKVKey(me.UID, rp.TargetID, rp.ChannelType), "")
			if req.ForBoth && rp.ChannelType == models.ChannelTypePerson && rp.TargetID != me.UID {
				_ = g.store.SetSystemKV(r.ctx, chatWallpaperKVKey(rp.TargetID, me.UID, rp.ChannelType), "")
			}
		} else {
			sw := storedChatWallpaper{}
			if wpIn, ok := req.GetWallpaper(); ok && wpIn != nil {
				switch v := wpIn.(type) {
				case *tg.InputWallPaperSlug:
					sw.Slug = strings.TrimSpace(v.Slug)
				case *tg.InputWallPaper:
					sw.ID = v.ID
				case *tg.InputWallPaperNoFile:
					sw.ID = v.ID
				}
			}
			if s, ok := req.GetSettings(); ok {
				sw.Blur = s.Blur
				sw.Motion = s.Motion
				sw.BgColor = s.BackgroundColor
				sw.BgColor2 = s.SecondBackgroundColor
				sw.BgColor3 = s.ThirdBackgroundColor
				sw.Rotation = s.Rotation
				sw.Emoticon = s.Emoticon
			}
			rawBytes, _ := json.Marshal(sw)
			_ = g.store.SetSystemKV(r.ctx, chatWallpaperKVKey(me.UID, rp.TargetID, rp.ChannelType), string(rawBytes))
			if req.ForBoth && rp.ChannelType == models.ChannelTypePerson && rp.TargetID != me.UID {
				_ = g.store.SetSystemKV(r.ctx, chatWallpaperKVKey(rp.TargetID, me.UID, rp.ChannelType), string(rawBytes))
			}
			if sw.Slug != "" {
				_ = g.store.AddUserWallpaper(r.ctx, &models.UserWallpaper{
					ID:      "wp_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:10],
					UserUID: me.UID,
					Slug:    sw.Slug,
					IsDark:  sw.Dark,
				})
			}
		}
		wpSelf := g.loadChatWallpaper(r.ctx, me.UID, rp.TargetID, rp.ChannelType)
		updSelf := &tg.UpdatePeerWallpaper{Peer: rp.TGPeer}
		if wpSelf != nil {
			updSelf.SetWallpaper(wpSelf)
		}
		var respUsers []tg.UserClass
		var respChats []tg.ChatClass
		if rp.ChannelType == models.ChannelTypeGroup {
			if grp, gErr := g.store.GetGroup(r.ctx, rp.TargetID); gErr == nil && grp != nil {
				respChats = append(respChats, g.mapChannel(r.ctx, grp, me.UID))
			}
		} else if u, uErr := g.store.GetUserByUID(r.ctx, rp.TargetID); uErr == nil && u != nil {
			respUsers = append(respUsers, g.mapUser(r.ctx, u, me.UID, u.UID == me.UID))
		}
		respSelf := &tg.Updates{
			Updates: []tg.UpdateClass{updSelf},
			Users:   respUsers,
			Chats:   respChats,
			Date:    nowUnix,
			Seq:     0,
		}
		g.pushUpdatesToUsers([]string{me.UID}, r.session.key(), func(_ context.Context, _ string) tg.UpdatesClass {
			return respSelf
		})
		if req.ForBoth && rp.ChannelType == models.ChannelTypePerson && rp.TargetID != me.UID {
			g.pushUpdatesToUsers([]string{rp.TargetID}, sessionKey{}, func(sessCtx context.Context, viewerUID string) tg.UpdatesClass {
				meTGForPeer := g.mapUser(sessCtx, me, viewerUID, false)
				updPeer := &tg.UpdatePeerWallpaper{
					Peer:                &tg.PeerUser{UserID: meTGForPeer.ID},
					WallpaperOverridden: wpSelf != nil,
				}
				if wpSelf != nil {
					updPeer.SetWallpaper(wpSelf)
				}
				return &tg.Updates{
					Updates: []tg.UpdateClass{updPeer},
					Users:   []tg.UserClass{meTGForPeer},
					Date:    nowUnix,
					Seq:     0,
				}
			})
		}
		return respSelf, true, nil

	case tg.MessagesSetChatThemeRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_chat_themes") {
			return nil, true, tgerr.New(403, "CHAT_THEMES_DISABLED_BY_ADMIN")
		}
		var req tg.MessagesSetChatThemeRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		rp, err := g.resolveInputPeer(r.ctx, me, req.Peer)
		if err != nil {
			return nil, true, err
		}
		if !g.canAccessChannel(r.ctx, me.UID, rp.ChannelKey, rp.ChannelType) {
			return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
		}
		if rp.ChannelType == models.ChannelTypeGroup {
			if grp, _ := g.store.GetGroup(r.ctx, rp.TargetID); grp != nil && grp.Kind == models.GroupKindChannel && !g.hasGroupAdminRight(r.ctx, grp, me, "change_info") {
				return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
			}
		}
		emoticon := ""
		switch t := req.Theme.(type) {
		case *tg.InputChatTheme:
			emoticon = strings.TrimSpace(t.Emoticon)
		case *tg.InputChatThemeUniqueGift:
			emoticon = strings.TrimSpace(t.Slug)
		case *tg.InputChatThemeEmpty:
			emoticon = ""
		}
		if err := g.store.SetChannelThemeAndTTL(r.ctx, me.UID, rp.TargetID, rp.ChannelType, &emoticon, nil); err != nil {
			return nil, true, tgerr.New(500, "THEME_UPDATE_FAILED")
		}
		if rp.ChannelType == models.ChannelTypeGroup {
			_ = g.store.SetGroupTheme(r.ctx, rp.TargetID, emoticon)
		} else if rp.ChannelType == models.ChannelTypePerson && rp.TargetID != me.UID {
			_ = g.store.SetChannelThemeAndTTL(r.ctx, rp.TargetID, me.UID, rp.ChannelType, &emoticon, nil)
		}
		now := time.Now().UTC()
		svcMsgID := "svc_theme_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
		tgMsgID := g.idMap.MsgID(svcMsgID)
		svcText := "已恢复默认聊天主题"
		if emoticon != "" {
			svcText = fmt.Sprintf("已将聊天主题更换为 %s", emoticon)
		}
		payloadMap := map[string]any{
			"type":           models.MsgTypeService,
			"message_id":     svcMsgID,
			"tg_msg_id":      tgMsgID,
			"from_uid":       me.UID,
			"from_name":      me.Nickname,
			"service_action": "set_chat_theme",
			"theme_emoticon": emoticon,
			"text":           svcText,
			"sent_at":        now.Format(time.RFC3339),
		}
		payloadBytes, _ := json.Marshal(payloadMap)
		audit := &models.AuditMessage{
			MessageID:   svcMsgID,
			ChannelID:   rp.ChannelKey,
			ChannelType: rp.ChannelType,
			FromUID:     me.UID,
			MsgType:     models.MsgTypeService,
			PayloadJSON: string(payloadBytes),
			TGMsgID:     tgMsgID,
			CreatedAt:   now,
		}
		_ = g.store.SaveAuditMessage(r.ctx, audit)
		var pts int
		if rp.ChannelType == models.ChannelTypeGroup {
			pts = g.logChannelPtsMessage(r.ctx, rp.ChannelKey, "new_message", audit)
			g.markOriginSession(svcMsgID, r.session.key(), pts)
		} else {
			unlock := g.lockUserPush(me.UID)
			pts = g.logUserPtsMessage(r.ctx, me.UID, "new_message", audit)
			g.markOriginSession(svcMsgID, r.session.key(), pts)
			unlock()
		}
		if rp.ChannelType == models.ChannelTypeGroup {
			if grpUpdated, gErr := g.store.GetGroup(r.ctx, rp.TargetID); gErr == nil && grpUpdated != nil {
				g.broadcastChannelUpdate(r.ctx, grpUpdated)
			}
		}
		if g.hub != nil {
			_ = g.hub.SendMessage(r.ctx, me.UID, rp.TargetID, rp.ChannelType, payloadBytes)
			wsBody, _ := json.Marshal(map[string]any{
				"channel_id":     rp.TargetID,
				"channel_type":   rp.ChannelType,
				"theme_emoticon": emoticon,
				"actor_uid":      me.UID,
				"origin":         "mtproto",
			})
			var wsUIDs []string
			if rp.ChannelType == models.ChannelTypeGroup {
				wsUIDs = g.groupMemberUIDs(r.ctx, rp.TargetID, nil)
			} else {
				wsUIDs = []string{me.UID}
				if rp.TargetID != me.UID {
					wsUIDs = append(wsUIDs, rp.TargetID)
				}
			}
			if len(wsUIDs) > 0 {
				g.hub.PushToUIDs(wsUIDs, wshub.Event{Type: "channel.theme_updated", Payload: wsBody})
			}
		} else {
			var pushUIDs []string
			if rp.ChannelType == models.ChannelTypeGroup {
				if grp, gErr := g.store.GetGroup(r.ctx, rp.TargetID); gErr == nil && grp != nil {
					pushUIDs = grp.MemberUIDs
				}
			} else {
				pushUIDs = []string{me.UID}
				if rp.TargetID != me.UID {
					pushUIDs = append(pushUIDs, rp.TargetID)
				}
			}
			g.pushUpdatesToUsers(pushUIDs, r.session.key(), func(sessCtx context.Context, viewerUID string) tg.UpdatesClass {
				m, us, cs := g.mapAuditMessageClass(sessCtx, audit, viewerUID)
				var u tg.UpdateClass
				if rp.ChannelType == models.ChannelTypeGroup {
					u = &tg.UpdateNewChannelMessage{Message: m, Pts: pts, PtsCount: 1}
				} else {
					u = &tg.UpdateNewMessage{Message: m, Pts: g.currentUserPts(viewerUID), PtsCount: 1}
				}
				return &tg.Updates{
					Updates: []tg.UpdateClass{u},
					Users:   us,
					Chats:   cs,
					Date:    int(now.Unix()),
					Seq:     0,
				}
			})
		}
		svcMsg, us, cs := g.mapAuditMessageClass(r.ctx, audit, me.UID)
		var upd tg.UpdateClass
		if rp.ChannelType == models.ChannelTypeGroup {
			upd = &tg.UpdateNewChannelMessage{Message: svcMsg, Pts: pts, PtsCount: 1}
		} else {
			upd = &tg.UpdateNewMessage{Message: svcMsg, Pts: pts, PtsCount: 1}
		}
		return &tg.Updates{
			Updates: []tg.UpdateClass{upd},
			Users:   us,
			Chats:   cs,
			Date:    int(now.Unix()),
			Seq:     0,
		}, true, nil

	case tg.AccountUpdateBirthdayRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_change_profile") {
			return nil, true, tgerr.New(403, "PROFILE_EDIT_DISABLED_BY_ADMIN")
		}
		var req tg.AccountUpdateBirthdayRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		bdayStr := ""
		if b, ok := req.GetBirthday(); ok {
			if b.Month < 1 || b.Month > 12 || b.Day < 1 || b.Day > 31 {
				return nil, true, tgerr.New(400, "BIRTHDAY_INVALID")
			}
			yr := 0
			if y, hasY := b.GetYear(); hasY && y >= 1900 && y <= 2100 {
				yr = y
			}
			bdayStr = fmt.Sprintf("%04d-%02d-%02d", yr, b.Month, b.Day)
		}
		if err := g.store.SetUserBirthday(r.ctx, me.UID, bdayStr); err != nil {
			return nil, true, tgerr.New(500, "BIRTHDAY_UPDATE_FAILED")
		}
		g.InvalidateAuthCacheForUser(me.UID)
		return &tg.BoolTrue{}, true, nil

	// ==================== 5. Group Admin Audit Log (channels.getAdminLog) ====================

	case tg.ChannelsGetAdminLogRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.ChannelsGetAdminLogRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		ic, ok := req.Channel.(*tg.InputChannel)
		if !ok {
			return nil, true, tgerr.New(400, "CHANNEL_INVALID")
		}
		gid := g.idMap.ResolveGroupID(r.ctx, g.store, ic.ChannelID)
		grp, err := g.store.GetGroup(r.ctx, gid)
		if err != nil || grp == nil {
			return nil, true, tgerr.New(400, "CHANNEL_INVALID")
		}
		if !g.isGroupManager(r.ctx, grp, me) {
			return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
		}
		limit := req.Limit
		if limit <= 0 || limit > 100 {
			limit = 50
		}
		rawLogs, err := g.store.ListChannelAdminLogs(r.ctx, gid, req.Q, req.MaxID, req.MinID, limit)
		if err != nil {
			return nil, true, tgerr.New(500, "ADMIN_LOG_FAILED")
		}
		// Optional admin UID filter
		adminFilter := map[string]bool{}
		if admins, hasAdmins := req.GetAdmins(); hasAdmins && len(admins) > 0 {
			for _, a := range admins {
				if iu, ok := a.(*tg.InputUser); ok {
					if uid := g.idMap.ResolveUserUID(r.ctx, g.store, iu.UserID); uid != "" {
						adminFilter[uid] = true
					}
				}
			}
		}
		evFilter, hasFilter := req.GetEventsFilter()
		matchFilter := func(act string) bool {
			if !hasFilter {
				return true
			}
			// If all filter flags are false, treat as unfiltered
			anySet := evFilter.Join || evFilter.Leave || evFilter.Invite || evFilter.Ban || evFilter.Unban ||
				evFilter.Kick || evFilter.Unkick || evFilter.Promote || evFilter.Demote || evFilter.Info ||
				evFilter.Settings || evFilter.Pinned || evFilter.Edit || evFilter.Delete || evFilter.Forums
			if !anySet {
				return true
			}
			switch act {
			case "delete_message":
				return evFilter.Delete
			case "edit_message":
				return evFilter.Edit
			case "pin", "unpin":
				return evFilter.Pinned
			case "kick":
				return evFilter.Kick || evFilter.Ban
			case "ban":
				return evFilter.Ban || evFilter.Unban
			case "change_title", "change_about", "change_photo":
				return evFilter.Info || evFilter.Settings
			case "toggle_forum":
				return evFilter.Forums || evFilter.Settings
			case "slow_mode":
				return evFilter.Settings || evFilter.Info
			case "edit_admin":
				return evFilter.Promote || evFilter.Demote
			default:
				return true
			}
		}

		ch := g.mapChannel(r.ctx, grp, me.UID)
		userMap := map[int64]*tg.User{}
		addUser := func(uid string) int64 {
			if uid == "" {
				return 0
			}
			if u, err := g.store.GetUserByUID(r.ctx, uid); err == nil && u != nil {
				tu := g.mapUser(r.ctx, u, me.UID, uid == me.UID)
				userMap[tu.ID] = tu
				return tu.ID
			}
			return g.idMap.UserID(r.ctx, g.store, uid)
		}

		events := make([]tg.ChannelAdminLogEvent, 0, len(rawLogs))
		for _, entry := range rawLogs {
			if len(adminFilter) > 0 && !adminFilter[entry.ActorUID] {
				continue
			}
			if !matchFilter(entry.Action) {
				continue
			}
			actorTGID := addUser(entry.ActorUID)
			var action tg.ChannelAdminLogEventActionClass
			switch entry.Action {
			case "change_title":
				action = &tg.ChannelAdminLogEventActionChangeTitle{
					PrevValue: entry.PrevValue,
					NewValue:  entry.NewValue,
				}
			case "change_about":
				action = &tg.ChannelAdminLogEventActionChangeAbout{
					PrevValue: entry.PrevValue,
					NewValue:  entry.NewValue,
				}
			case "change_photo":
				action = &tg.ChannelAdminLogEventActionChangePhoto{
					PrevPhoto: &tg.PhotoEmpty{ID: 0},
					NewPhoto:  &tg.PhotoEmpty{ID: 0},
				}
			case "delete_message":
				msgText := entry.PrevValue
				if msgText == "" && entry.PayloadJSON != "" {
					var pm map[string]any
					if json.Unmarshal([]byte(entry.PayloadJSON), &pm) == nil {
						msgText, _ = pm["text"].(string)
					}
				}
				fromTGID := addUser(entry.TargetUID)
				if fromTGID == 0 {
					fromTGID = actorTGID
				}
				action = &tg.ChannelAdminLogEventActionDeleteMessage{
					Message: &tg.Message{
						ID:      g.idMap.MsgID(entry.MessageID),
						FromID:  &tg.PeerUser{UserID: fromTGID},
						PeerID:  &tg.PeerChannel{ChannelID: ch.ID},
						Date:    int(entry.CreatedAt.Unix()),
						Message: msgText,
					},
				}
			case "edit_message":
				action = &tg.ChannelAdminLogEventActionEditMessage{
					PrevMessage: &tg.Message{
						ID:      g.idMap.MsgID(entry.MessageID),
						FromID:  &tg.PeerUser{UserID: actorTGID},
						PeerID:  &tg.PeerChannel{ChannelID: ch.ID},
						Date:    int(entry.CreatedAt.Unix()),
						Message: entry.PrevValue,
					},
					NewMessage: &tg.Message{
						ID:      g.idMap.MsgID(entry.MessageID),
						FromID:  &tg.PeerUser{UserID: actorTGID},
						PeerID:  &tg.PeerChannel{ChannelID: ch.ID},
						Date:    int(entry.CreatedAt.Unix()),
						Message: entry.NewValue,
					},
				}
			case "pin", "unpin":
				msgText := ""
				if entry.MessageID != "" {
					if am, err := g.store.GetAuditMessage(r.ctx, entry.MessageID); err == nil && am != nil {
						var pm map[string]any
						if json.Unmarshal([]byte(am.PayloadJSON), &pm) == nil {
							msgText, _ = pm["text"].(string)
						}
					}
				}
				var pinMsg tg.MessageClass = &tg.MessageEmpty{ID: g.idMap.MsgID(entry.MessageID)}
				if entry.Action == "pin" {
					pinMsg = &tg.Message{
						ID:      g.idMap.MsgID(entry.MessageID),
						FromID:  &tg.PeerUser{UserID: actorTGID},
						PeerID:  &tg.PeerChannel{ChannelID: ch.ID},
						Date:    int(entry.CreatedAt.Unix()),
						Message: msgText,
					}
				}
				action = &tg.ChannelAdminLogEventActionUpdatePinned{Message: pinMsg}
			case "kick", "ban":
				targetTGID := addUser(entry.TargetUID)
				br := tg.ChatBannedRights{ViewMessages: entry.Action == "kick", SendMessages: true, UntilDate: 2147483647}
				action = &tg.ChannelAdminLogEventActionParticipantToggleBan{
					PrevParticipant: &tg.ChannelParticipant{UserID: targetTGID, Date: int(entry.CreatedAt.Unix())},
					NewParticipant: &tg.ChannelParticipantBanned{
						Left:         entry.Action == "kick",
						Peer:         &tg.PeerUser{UserID: targetTGID},
						KickedBy:     actorTGID,
						Date:         int(entry.CreatedAt.Unix()),
						BannedRights: br,
					},
				}
			case "toggle_forum":
				action = &tg.ChannelAdminLogEventActionToggleForum{
					NewValue: entry.NewValue == "true",
				}
			case "slow_mode":
				prevSec, _ := strconv.Atoi(strings.TrimSpace(entry.PrevValue))
				newSec, _ := strconv.Atoi(strings.TrimSpace(entry.NewValue))
				action = &tg.ChannelAdminLogEventActionToggleSlowMode{
					PrevValue: prevSec,
					NewValue:  newSec,
				}
			case "edit_admin":
				targetTGID := addUser(entry.TargetUID)
				allowGroupCall := g.isFeatureAllowed(r.ctx, me, "allow_group_call")
				buildPart := func(rawJSON string) tg.ChannelParticipantClass {
					var st struct {
						Role   string          `json:"role"`
						Rights map[string]bool `json:"rights"`
						Rank   string          `json:"rank"`
					}
					_ = json.Unmarshal([]byte(rawJSON), &st)
					switch st.Role {
					case "owner":
						p := &tg.ChannelParticipantCreator{
							UserID:      targetTGID,
							AdminRights: adminRightsFromMap(nil, true, allowGroupCall),
						}
						if st.Rank != "" {
							p.SetRank(st.Rank)
						}
						return p
					case "admin":
						p := &tg.ChannelParticipantAdmin{
							UserID:      targetTGID,
							PromotedBy:  actorTGID,
							Date:        int(entry.CreatedAt.Unix()),
							AdminRights: adminRightsFromMap(st.Rights, false, allowGroupCall),
						}
						if st.Rank != "" {
							p.SetRank(st.Rank)
						}
						return p
					default:
						p := &tg.ChannelParticipant{
							UserID: targetTGID,
							Date:   int(entry.CreatedAt.Unix()),
						}
						if st.Rank != "" {
							p.SetRank(st.Rank)
						}
						return p
					}
				}
				action = &tg.ChannelAdminLogEventActionParticipantToggleAdmin{
					PrevParticipant: buildPart(entry.PrevValue),
					NewParticipant:  buildPart(entry.NewValue),
				}
			default:
				action = &tg.ChannelAdminLogEventActionChangeAbout{
					PrevValue: entry.PrevValue,
					NewValue:  entry.NewValue,
				}
			}
			events = append(events, tg.ChannelAdminLogEvent{
				ID:     entry.ID,
				Date:   int(entry.CreatedAt.Unix()),
				UserID: actorTGID,
				Action: action,
			})
		}
		return &tg.ChannelsAdminLogResults{
			Events: events,
			Chats:  []tg.ChatClass{ch},
			Users:  mapValuesUsers(userMap),
		}, true, nil

	// --- Round 12 P1-S3: Sticker Management RPCs (iOS/Android/Windows sticker picker parity) ---
	case tg.MessagesGetMyStickersRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesGetMyStickersRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		dcID := g.sessionDC(r)
		dbPacks := g.refreshDBStickerCache(r.ctx, me.UID)
		var covered []tg.StickerSetCoveredClass
		for _, pack := range dbPacks {
			if pack.OwnerUID != me.UID || len(pack.Items) == 0 {
				continue
			}
			setID := dbStickerSetID(pack.PackID)
			firstDocID := dbStickerDocID(pack.PackID, pack.Items[0].ID)
			meta := g.buildDBStickerSetMeta(pack, setID, firstDocID, dcID)
			coverDoc := g.buildDBStickerDocument(r.ctx, dbStickerRef{
				DocID:         firstDocID,
				SetID:         setID,
				PackID:        pack.PackID,
				Item:          pack.Items[0],
				IsCustomEmoji: pack.IsCustomEmoji,
			}, dcID)
			covered = append(covered, &tg.StickerSetCovered{Set: meta, Cover: coverDoc})
		}
		return &tg.MessagesMyStickers{Count: len(covered), Sets: covered}, true, nil

	case tg.MessagesInstallStickerSetRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesInstallStickerSetRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		nowSec := int(time.Now().Unix())
		g.pushUpdatesToUsers([]string{me.UID}, r.session.key(), func(_ context.Context, _ string) tg.UpdatesClass {
			return &tg.Updates{
				Updates: []tg.UpdateClass{&tg.UpdateStickerSets{}},
				Date:    nowSec,
			}
		})
		return &tg.MessagesStickerSetInstallResultSuccess{}, true, nil

	case tg.MessagesUninstallStickerSetRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesUninstallStickerSetRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		nowSec := int(time.Now().Unix())
		g.pushUpdatesToUsers([]string{me.UID}, r.session.key(), func(_ context.Context, _ string) tg.UpdatesClass {
			return &tg.Updates{
				Updates: []tg.UpdateClass{&tg.UpdateStickerSets{}},
				Date:    nowSec,
			}
		})
		return &tg.BoolTrue{}, true, nil

	case tg.MessagesReorderStickerSetsRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesReorderStickerSetsRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		nowSec := int(time.Now().Unix())
		g.pushUpdatesToUsers([]string{me.UID}, r.session.key(), func(_ context.Context, _ string) tg.UpdatesClass {
			return &tg.Updates{
				Updates: []tg.UpdateClass{&tg.UpdateStickerSets{}},
				Date:    nowSec,
			}
		})
		return &tg.BoolTrue{}, true, nil

	case tg.MessagesToggleStickerSetsRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesToggleStickerSetsRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		nowSec := int(time.Now().Unix())
		g.pushUpdatesToUsers([]string{me.UID}, r.session.key(), func(_ context.Context, _ string) tg.UpdatesClass {
			return &tg.Updates{
				Updates: []tg.UpdateClass{&tg.UpdateStickerSets{}},
				Date:    nowSec,
			}
		})
		return &tg.BoolTrue{}, true, nil

	case tg.MessagesSearchStickersRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesSearchStickersRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		dcID := g.sessionDC(r)
		q := strings.ToLower(strings.TrimSpace(req.Q))
		emo := strings.TrimSpace(req.Emoticon)
		limit := req.Limit
		if limit <= 0 || limit > 100 {
			limit = 40
		}
		var found []tg.DocumentClass
		var acc uint64
		for _, p := range builtinStickerPacks {
			if req.Emojis {
				continue
			}
			titleMatch := q != "" && (strings.Contains(strings.ToLower(p.Title), q) || strings.Contains(strings.ToLower(p.ShortName), q))
			for _, item := range p.Items {
				if !titleMatch && q != "" && !strings.Contains(strings.ToLower(item.Emoji), q) && !strings.Contains(strings.ToLower(item.FileName), q) {
					continue
				}
				if emo != "" && !strings.Contains(emo, item.Emoji) {
					continue
				}
				found = append(found, g.buildStickerDocument(item, dcID))
				acc = combineInt64Hash(acc, uint64(item.DocID))
				if len(found) >= limit {
					break
				}
			}
			if len(found) >= limit {
				break
			}
		}
		if len(found) < limit {
			for _, pack := range g.refreshDBStickerCache(r.ctx, me.UID) {
				if pack.IsCustomEmoji != req.Emojis {
					continue
				}
				setID := dbStickerSetID(pack.PackID)
				titleMatch := q != "" && strings.Contains(strings.ToLower(pack.Title), q)
				for _, it := range pack.Items {
					if !titleMatch && q != "" && !strings.Contains(strings.ToLower(it.Emoji), q) {
						continue
					}
					if emo != "" && !strings.Contains(emo, it.Emoji) {
						continue
					}
					docID := dbStickerDocID(pack.PackID, it.ID)
					found = append(found, g.buildDBStickerDocument(r.ctx, dbStickerRef{
						DocID:         docID,
						SetID:         setID,
						PackID:        pack.PackID,
						Item:          it,
						IsCustomEmoji: pack.IsCustomEmoji,
					}, dcID))
					acc = combineInt64Hash(acc, uint64(docID))
					if len(found) >= limit {
						break
					}
				}
				if len(found) >= limit {
					break
				}
			}
		}
		return &tg.MessagesFoundStickers{
			Hash:     int64(acc),
			Stickers: found,
		}, true, nil

	// --- Round 12 P1-S3: Benign iOS Layer-236 Startup RPCs (eliminates unhandled RPC log storm) ---
	case tg.AccountGetConnectedBotsRequestTypeID:
		if _, err := g.requireAuth(r); err != nil {
			return nil, true, err
		}
		return &tg.AccountConnectedBots{}, true, nil

	case tg.AccountGetSavedMusicIDsRequestTypeID:
		if _, err := g.requireAuth(r); err != nil {
			return nil, true, err
		}
		var req tg.AccountGetSavedMusicIDsRequest
		_ = req.Decode(r.buf)
		return &tg.AccountSavedMusicIDs{}, true, nil

	case tg.PaymentsGetStarGiftsRequestTypeID:
		if _, err := g.requireAuth(r); err != nil {
			return nil, true, err
		}
		var req tg.PaymentsGetStarGiftsRequest
		_ = req.Decode(r.buf)
		return &tg.PaymentsStarGifts{}, true, nil

	case tg.PaymentsGetStarGiftCollectionsRequestTypeID:
		if _, err := g.requireAuth(r); err != nil {
			return nil, true, err
		}
		var req tg.PaymentsGetStarGiftCollectionsRequest
		_ = req.Decode(r.buf)
		return &tg.PaymentsStarGiftCollections{}, true, nil

	case tg.UsersGetSavedMusicRequestTypeID:
		if _, err := g.requireAuth(r); err != nil {
			return nil, true, err
		}
		var req tg.UsersGetSavedMusicRequest
		_ = req.Decode(r.buf)
		return &tg.UsersSavedMusic{}, true, nil

	case tg.UsersGetSavedMusicByIDRequestTypeID:
		if _, err := g.requireAuth(r); err != nil {
			return nil, true, err
		}
		var req tg.UsersGetSavedMusicByIDRequest
		_ = req.Decode(r.buf)
		return &tg.UsersSavedMusic{}, true, nil

	case tg.CommunitiesGetJoinedCommunitiesRequestTypeID:
		if _, err := g.requireAuth(r); err != nil {
			return nil, true, err
		}
		return &tg.MessagesChats{}, true, nil

	// --- Round 24 [SRV-06]: Layer-236 Spec-Compliant Handlers (zero METHOD_NOT_IMPLEMENTED) ---
	case tg.ContactsGetSponsoredPeersRequestTypeID:
		if _, err := g.requireAuth(r); err != nil {
			return nil, true, err
		}
		var req tg.ContactsGetSponsoredPeersRequest
		_ = req.Decode(r.buf)
		return &tg.ContactsSponsoredPeersEmpty{}, true, nil

	case tg.AccountSaveRingtoneRequestTypeID:
		if _, err := g.requireAuth(r); err != nil {
			return nil, true, err
		}
		var req tg.AccountSaveRingtoneRequest
		_ = req.Decode(r.buf)
		return &tg.BoolTrue{}, true, nil

	case tg.BotsGetBotRecommendationsRequestTypeID:
		if _, err := g.requireAuth(r); err != nil {
			return nil, true, err
		}
		var req tg.BotsGetBotRecommendationsRequest
		_ = req.Decode(r.buf)
		return &tg.UsersUsers{}, true, nil

	case tg.AccountGetPasskeysRequestTypeID:
		if _, err := g.requireAuth(r); err != nil {
			return nil, true, err
		}
		return &tg.AccountPasskeys{}, true, nil

	case tg.StoriesGetAlbumStoriesRequestTypeID:
		if _, err := g.requireAuth(r); err != nil {
			return nil, true, err
		}
		var req tg.StoriesGetAlbumStoriesRequest
		_ = req.Decode(r.buf)
		return &tg.StoriesStories{
			Count:   0,
			Stories: []tg.StoryItemClass{},
			Chats:   []tg.ChatClass{},
			Users:   []tg.UserClass{},
		}, true, nil

	case tg.StoriesActivateStealthModeRequestTypeID:
		if _, err := g.requireAuth(r); err != nil {
			return nil, true, err
		}
		var req tg.StoriesActivateStealthModeRequest
		_ = req.Decode(r.buf)
		return &tg.Updates{
			Updates: []tg.UpdateClass{
				&tg.UpdateStoriesStealthMode{
					StealthMode: tg.StoriesStealthMode{},
				},
			},
			Date: int(time.Now().Unix()),
		}, true, nil

	case tg.StoriesToggleAllStoriesHiddenRequestTypeID:
		if _, err := g.requireAuth(r); err != nil {
			return nil, true, err
		}
		var req tg.StoriesToggleAllStoriesHiddenRequest
		_ = req.Decode(r.buf)
		return &tg.BoolTrue{}, true, nil

	// Round 25 (R25-SRV-18): Clean spec-compliant empty responses for disabled commercial/wallet polling RPCs
	// so native clients never spin in retry storms against HK production logs.
	case tg.WalletGetStateRequestTypeID:
		if _, err := g.requireAuth(r); err != nil {
			return nil, true, err
		}
		var req tg.WalletGetStateRequest
		_ = req.Decode(r.buf)
		return &tg.WalletStateEmpty{}, true, nil

	case tg.WalletTonConnectGetSessionsRequestTypeID:
		if _, err := g.requireAuth(r); err != nil {
			return nil, true, err
		}
		var req tg.WalletTonConnectGetSessionsRequest
		_ = req.Decode(r.buf)
		return &tg.WalletTonConnectSessions{}, true, nil

	case tg.PaymentsGetCurrencyRatesRequestTypeID:
		if _, err := g.requireAuth(r); err != nil {
			return nil, true, err
		}
		var req tg.PaymentsGetCurrencyRatesRequest
		_ = req.Decode(r.buf)
		return &tg.PaymentsCurrencyRates{}, true, nil

	case tg.PaymentsGetPremiumGiftCodeOptionsRequestTypeID:
		if _, err := g.requireAuth(r); err != nil {
			return nil, true, err
		}
		var req tg.PaymentsGetPremiumGiftCodeOptionsRequest
		_ = req.Decode(r.buf)
		return &tg.PremiumGiftCodeOptionVector{}, true, nil
	}

	return nil, false, nil
}

func (g *Gateway) findMTProtoFolder(ctx context.Context, uid string, filterID int) *models.Folder {
	if g.store == nil || uid == "" || filterID <= 0 {
		return nil
	}
	folders, err := g.store.ListFolders(ctx, uid)
	if err != nil {
		return nil
	}
	folderID := mtprotoFolderID(uid, filterID)
	legacyFolderID := legacyMTProtoFolderID(filterID)
	var fallback *models.Folder
	for i := range folders {
		if folders[i].ID == folderID {
			f := folders[i]
			return &f
		}
		if folders[i].ID == legacyFolderID && fallback == nil {
			f := folders[i]
			fallback = &f
		}
	}
	return fallback
}

func (g *Gateway) computeChatlistMissingGIDs(ctx context.Context, uid string, folder *models.Folder, inv *models.ChatlistInvite) []string {
	if inv == nil {
		return nil
	}
	inFolder := make(map[string]bool)
	if folder != nil {
		for _, it := range folder.Items {
			if it.ChannelType == models.ChannelTypeGroup && it.ChannelID != "" {
				inFolder[it.ChannelID] = true
			}
		}
	}
	missing := make([]string, 0)
	seen := make(map[string]bool)
	for _, gid := range inv.GroupIDs {
		if gid == "" || seen[gid] {
			continue
		}
		seen[gid] = true
		if !inFolder[gid] || !g.store.IsGroupMember(ctx, gid, uid) {
			missing = append(missing, gid)
		}
	}
	return missing
}

func chatlistMissingSignature(gids []string) string {
	if len(gids) == 0 {
		return ""
	}
	cp := append([]string(nil), gids...)
	sort.Strings(cp)
	return strings.Join(cp, ",")
}

