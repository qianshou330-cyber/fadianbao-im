package mtproto

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"image"
	"image/color"
	"image/jpeg"
	"math"
	"net"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"fadianbao/server/internal/api"
	"fadianbao/server/internal/models"
	"fadianbao/server/internal/wshub"
)

// ==================== 1. Official Brand Avatars (777000 / @gif / MiniApp bots) ====================

const (
	brandPhotoID777000      int64 = 8_800_000_001
	brandPhotoIDGifBot      int64 = 8_800_000_002
	brandPhotoIDMiniAppBase int64 = 8_800_001_000
	brandPhotoIDMiniAppMax  int64 = 8_800_999_999
)

type brandAvatarAsset struct {
	JPEGBytes     []byte
	StrippedThumb []byte
}

var (
	brandAvatarOnce     sync.Once
	brandAvatar777000   brandAvatarAsset
	brandAvatarGifBot   brandAvatarAsset
	brandAvatarMiniApp  brandAvatarAsset
)

func initBrandAvatars() {
	brandAvatarOnce.Do(func() {
		brandAvatar777000 = renderBrandBadgeAvatar(
			color.RGBA{R: 37, G: 99, B: 235, A: 255},  // Brand Royal Blue
			color.RGBA{R: 56, G: 189, B: 248, A: 255}, // Sky Cyan highlight
			"bolt",
		)
		brandAvatarGifBot = renderBrandBadgeAvatar(
			color.RGBA{R: 124, G: 58, B: 237, A: 255}, // Vivid Violet
			color.RGBA{R: 236, G: 72, B: 153, A: 255}, // Pink gradient
			"play",
		)
		brandAvatarMiniApp = renderBrandBadgeAvatar(
			color.RGBA{R: 13, G: 148, B: 136, A: 255}, // Teal
			color.RGBA{R: 59, G: 130, B: 246, A: 255}, // Blue gradient
			"grid",
		)
	})
}

// renderBrandBadgeAvatar synthesizes a crisp 256x256 geometric brand avatar JPEG + Telegram StrippedThumb in RAM.
func renderBrandBadgeAvatar(c1, c2 color.RGBA, glyph string) brandAvatarAsset {
	const size = 256
	img := image.NewRGBA(image.Rect(0, 0, size, size))
	cx, cy := float64(size)/2.0, float64(size)/2.0

	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			t := (float64(x) + float64(y)) / (2.0 * float64(size))
			r := uint8(float64(c1.R)*(1-t) + float64(c2.R)*t)
			g := uint8(float64(c1.G)*(1-t) + float64(c2.G)*t)
			b := uint8(float64(c1.B)*(1-t) + float64(c2.B)*t)

			// Subtle concentric glow
			dx, dy := (float64(x)-cx)/float64(size), (float64(y)-cy)/float64(size)
			dist := math.Hypot(dx, dy)
			if dist < 0.42 {
				boost := (0.42 - dist) * 32
				r = clampU8(float64(r) + boost)
				g = clampU8(float64(g) + boost)
				b = clampU8(float64(b) + boost)
			}

			// Crisp white centered geometric emblem
			nx := (float64(x) - cx) / 72.0
			ny := (float64(y) - cy) / 72.0
			drawWhite := false
			switch glyph {
			case "bolt":
				// Lightning / paper-plane hybrid glyph for 发电报 official 777000
				if ny >= -0.85 && ny <= 0.08 {
					// Upper slanted blade: x from (0.15 - 0.55*(ny+0.85)) to (0.55 - 0.45*(ny+0.85))
					left := 0.12 - 0.60*(ny+0.85)
					right := 0.52 - 0.35*(ny+0.85)
					if nx >= left && nx <= right {
						drawWhite = true
					}
				}
				if ny >= -0.08 && ny <= 0.85 {
					left := -0.05 - 0.42*(ny+0.08)
					right := 0.55 - 0.72*(ny+0.08)
					if nx >= left && nx <= right {
						drawWhite = true
					}
				}
			case "play":
				// Play triangle for @gif bot
				if nx >= -0.45 && nx <= 0.65 {
					halfH := 0.65 * (0.65 - nx) / 1.10
					if math.Abs(ny) <= halfH {
						drawWhite = true
					}
				}
			case "grid":
				// 2x2 rounded tiles for MiniApp bots
				ax, ay := math.Abs(nx), math.Abs(ny)
				if ax >= 0.12 && ax <= 0.68 && ay >= 0.12 && ay <= 0.68 {
					drawWhite = true
				}
			}
			if drawWhite {
				r, g, b = 255, 255, 255
			}
			img.SetRGBA(x, y, color.RGBA{R: r, G: g, B: b, A: 255})
		}
	}

	var buf bytes.Buffer
	_ = jpeg.Encode(&buf, img, &jpeg.Options{Quality: 88})
	stripped := api.BuildTelegramStrippedThumb(img)
	return brandAvatarAsset{
		JPEGBytes:     buf.Bytes(),
		StrippedThumb: stripped,
	}
}

func clampU8(v float64) uint8 {
	if v < 0 {
		return 0
	}
	if v > 255 {
		return 255
	}
	return uint8(v)
}

func (g *Gateway) brandUserProfilePhoto(ctx context.Context, photoID int64) *tg.UserProfilePhoto {
	initBrandAvatars()
	up := &tg.UserProfilePhoto{
		PhotoID: photoID,
		DCID:    g.dcFromCtx(ctx),
	}
	if asset, ok := lookupBrandAvatarAsset(photoID); ok && len(asset.StrippedThumb) > 3 {
		up.SetStrippedThumb(asset.StrippedThumb)
	}
	return up
}

func lookupBrandAvatarAsset(photoID int64) (brandAvatarAsset, bool) {
	initBrandAvatars()
	switch {
	case photoID == brandPhotoID777000:
		return brandAvatar777000, true
	case photoID == brandPhotoIDGifBot:
		return brandAvatarGifBot, true
	case photoID >= brandPhotoIDMiniAppBase && photoID <= brandPhotoIDMiniAppMax:
		return brandAvatarMiniApp, true
	default:
		return brandAvatarAsset{}, false
	}
}

// lookupBrandAvatarBytes serves synthetic brand avatars in serveUploadGetFile (zero disk dependency).
func (g *Gateway) lookupBrandAvatarBytes(ctx context.Context, loc tg.InputFileLocationClass) ([]byte, bool) {
	var photoID int64
	switch l := loc.(type) {
	case *tg.InputPeerPhotoFileLocation:
		photoID = l.PhotoID
		if asset, ok := lookupBrandAvatarAsset(photoID); ok {
			return asset.JPEGBytes, true
		}
		if p, ok := l.Peer.(*tg.InputPeerUser); ok {
			switch p.UserID {
			case models.SystemServiceTGID:
				initBrandAvatars()
				return brandAvatar777000.JPEGBytes, true
			case virtualGifBotID:
				initBrandAvatars()
				return brandAvatarGifBot.JPEGBytes, true
			default:
				if p.UserID >= miniAppBotIDBase && p.UserID < miniAppBotIDBase+1_000_000 {
					initBrandAvatars()
					return brandAvatarMiniApp.JPEGBytes, true
				}
			}
		}
	case *tg.InputPhotoFileLocation:
		photoID = l.ID
		if asset, ok := lookupBrandAvatarAsset(photoID); ok {
			return asset.JPEGBytes, true
		}
	}
	return nil, false
}

// ==================== 2. iOS Avatar StrippedThumb, Peer Fallback & Video Avatar Helpers ====================

// avatarStrippedThumb returns Telegram PhotoStrippedSize bytes for a MediaFile from ThumbDataURI
// or by reading the on-disk poster/thumb/original JPEG fallback.
func (g *Gateway) avatarStrippedThumb(ctx context.Context, mf *models.MediaFile) []byte {
	if mf == nil {
		return nil
	}
	if mf.ThumbDataURI != "" {
		if stripped := api.BuildTelegramStrippedThumbFromDataURI(mf.ThumbDataURI); len(stripped) > 3 {
			return stripped
		}
	}
	// Fallback: decode PosterKey -> ThumbKey -> StorageKey (if static image)
	candidates := []string{mf.PosterKey, mf.ThumbKey}
	if !strings.HasPrefix(strings.ToLower(mf.MimeType), "video/") {
		candidates = append(candidates, mf.StorageKey)
	}
	for _, rel := range candidates {
		if rel == "" {
			continue
		}
		absPath, _, ok := g.mediaVariantAbsPath(rel)
		if !ok {
			continue
		}
		if st, sErr := os.Stat(absPath); sErr != nil || st.IsDir() || st.Size() <= 0 || st.Size() > 32<<20 {
			continue
		}
		raw, err := os.ReadFile(absPath)
		if err != nil || len(raw) == 0 {
			continue
		}
		if api.ValidateImageDimensions(raw) != nil {
			continue
		}
		img, _, err := image.Decode(bytes.NewReader(raw))
		if err != nil {
			continue
		}
		if stripped := api.BuildTelegramStrippedThumb(img); len(stripped) > 3 {
			return stripped
		}
	}
	return nil
}

// resolveUserAvatarMeta loads media + video metadata for a user's current AvatarURL.
func (g *Gateway) resolveUserAvatarMeta(ctx context.Context, u *models.User) (fileID string, mf *models.MediaFile, hasVideo bool, videoFileID string, videoStartTS float64, videoEmojiMarkup string) {
	if u == nil {
		return
	}
	fileID = extractMediaFileIDFromURL(u.AvatarURL)
	if g.store != nil {
		if photos, err := g.store.ListUserProfilePhotos(ctx, u.UID); err == nil {
			if fileID == "" {
				// Video-only avatar without static poster: AvatarURL is intentionally empty (never .mp4)
				// so Web <img> never breaks, while MTProto still resolves the primary VideoFileID cleanly.
				// NEVER treat synthetic REST "av_..." PhotoIDs as MediaFile.FileID; prefer URL fileID or VideoFileID!
				for _, pp := range photos {
					if pp.IsPrimary && pp.VideoFileID != "" {
						fileID = extractMediaFileIDFromURL(pp.URL)
						if fileID == "" {
							fileID = strings.TrimSpace(pp.VideoFileID)
						}
						hasVideo = true
						videoFileID = strings.TrimSpace(pp.VideoFileID)
						videoStartTS = pp.VideoStartTS
						videoEmojiMarkup = pp.VideoEmojiMarkup
						break
					}
				}
			}
			if fileID != "" {
				for _, pp := range photos {
					ppURLFID := extractMediaFileIDFromURL(pp.URL)
					exactMatch := ppURLFID == fileID || pp.PhotoID == fileID || pp.VideoFileID == fileID
					if exactMatch || pp.IsPrimary {
						if pp.VideoFileID != "" {
							hasVideo = true
							videoFileID = strings.TrimSpace(pp.VideoFileID)
						}
						if pp.VideoStartTS > 0 {
							videoStartTS = pp.VideoStartTS
						}
						if strings.TrimSpace(pp.VideoEmojiMarkup) != "" {
							hasVideo = true
							videoEmojiMarkup = pp.VideoEmojiMarkup
						}
						if exactMatch {
							break
						}
					}
				}
			}
		}
		if fileID == "" {
			return
		}
		mf, _ = g.getMediaFileCached(ctx, fileID)
		if mf != nil && strings.HasPrefix(strings.ToLower(mf.MimeType), "video/") {
			hasVideo = true
			if videoFileID == "" {
				videoFileID = mf.FileID
			}
		}
	}
	return
}

// resolveAvatarFileIDFromPeer resolves a peer's current avatar file ID when InputPeerPhotoFileLocation.PhotoID misses.
func (g *Gateway) resolveAvatarFileIDFromPeer(ctx context.Context, viewerUID string, peer tg.InputPeerClass) string {
	if g.store == nil || peer == nil {
		return ""
	}
	switch p := peer.(type) {
	case *tg.InputPeerSelf:
		if viewerUID != "" {
			if u, err := g.store.GetUserByUID(ctx, viewerUID); err == nil && u != nil {
				fid, _, _, _, _, _ := g.resolveUserAvatarMeta(ctx, u)
				return fid
			}
		}
	case *tg.InputPeerUser:
		if uid := g.idMap.ResolveUserUID(ctx, g.store, p.UserID); uid != "" {
			if u, err := g.store.GetUserByUID(ctx, uid); err == nil && u != nil {
				fid, _, _, _, _, _ := g.resolveUserAvatarMeta(ctx, u)
				return fid
			}
		}
	case *tg.InputPeerChannel:
		if gid := g.idMap.ResolveGroupID(ctx, g.store, p.ChannelID); gid != "" {
			if grp, err := g.store.GetGroup(ctx, gid); err == nil && grp != nil {
				if fid := extractMediaFileIDFromURL(grp.AvatarURL); fid != "" {
					return fid
				}
				return strings.TrimSpace(grp.VideoFileID)
			}
		}
	}
	return ""
}

// resolveLinkedVideoAvatarFileID finds the video MediaFile associated with a static avatar PhotoID if any.
func (g *Gateway) resolveLinkedVideoAvatarFileID(ctx context.Context, staticFileID string) *models.MediaFile {
	if g.store == nil || staticFileID == "" {
		return nil
	}
	mf, err := g.getMediaFileCached(ctx, staticFileID)
	if err == nil && mf != nil && strings.HasPrefix(strings.ToLower(mf.MimeType), "video/") {
		return mf
	}
	if mf != nil && mf.UploaderUID != "" {
		if photos, err := g.store.ListUserProfilePhotos(ctx, mf.UploaderUID); err == nil {
			for _, pp := range photos {
				if (pp.PhotoID == staticFileID || extractMediaFileIDFromURL(pp.URL) == staticFileID) && pp.VideoFileID != "" {
					if vmf, err := g.getMediaFileCached(ctx, pp.VideoFileID); err == nil && vmf != nil {
						return vmf
					}
				}
			}
		}
	}
	// SRV-09: Single indexed groups query + bounded LIMIT 1 system-message lookup with 60s negative cache
	// (eliminates 500-group sequential scan DoS).
	if g.isVideoAvatarMissCached(staticFileID) {
		return nil
	}
	if vFID, err := g.store.FindGroupVideoAvatarByStaticFileID(ctx, staticFileID); err == nil && strings.TrimSpace(vFID) != "" {
		if vmf, mErr := g.getMediaFileCached(ctx, strings.TrimSpace(vFID)); mErr == nil && vmf != nil {
			return vmf
		}
	}
	g.markVideoAvatarMiss(staticFileID)
	return nil
}

type storedVideoEmojiMarkup struct {
	Kind             string `json:"kind"` // "emoji" | "sticker"
	EmojiID          int64  `json:"emoji_id,omitempty"`
	StickerSetID     int64  `json:"sticker_set_id,omitempty"`
	StickerID        int64  `json:"sticker_id,omitempty"`
	BackgroundColors []int  `json:"background_colors,omitempty"`
}

func encodeVideoEmojiMarkupJSON(v tg.VideoSizeClass) string {
	if v == nil {
		return ""
	}
	var payload storedVideoEmojiMarkup
	switch m := v.(type) {
	case *tg.VideoSizeEmojiMarkup:
		payload = storedVideoEmojiMarkup{
			Kind:             "emoji",
			EmojiID:          m.EmojiID,
			BackgroundColors: m.BackgroundColors,
		}
	case *tg.VideoSizeStickerMarkup:
		payload = storedVideoEmojiMarkup{
			Kind:             "sticker",
			StickerID:        m.StickerID,
			BackgroundColors: m.BackgroundColors,
		}
		if ss, ok := m.Stickerset.(*tg.InputStickerSetID); ok {
			payload.StickerSetID = ss.ID
		}
	default:
		return ""
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return ""
	}
	return string(raw)
}

func decodeVideoEmojiMarkupJSON(raw string) tg.VideoSizeClass {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var p storedVideoEmojiMarkup
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		return nil
	}
	switch p.Kind {
	case "emoji":
		if p.EmojiID != 0 {
			return &tg.VideoSizeEmojiMarkup{
				EmojiID:          p.EmojiID,
				BackgroundColors: p.BackgroundColors,
			}
		}
	case "sticker":
		if p.StickerID != 0 {
			return &tg.VideoSizeStickerMarkup{
				Stickerset:       &tg.InputStickerSetID{ID: p.StickerSetID},
				StickerID:        p.StickerID,
				BackgroundColors: p.BackgroundColors,
			}
		}
	}
	return nil
}

func (g *Gateway) buildAvatarVideoSizes(ctx context.Context, videoFileID string, videoStartTS float64, videoEmojiMarkup string) []tg.VideoSizeClass {
	var out []tg.VideoSizeClass
	if videoFileID != "" {
		w, h := 640, 640
		size := 65536
		if vmf, err := g.getMediaFileCached(ctx, videoFileID); err == nil && vmf != nil {
			if vmf.Width > 0 && vmf.Height > 0 {
				w, h = vmf.Width, vmf.Height
			}
			if vmf.SizeBytes > 0 {
				size = int(vmf.SizeBytes)
			}
		}
		vs := &tg.VideoSize{
			Type: "u",
			W:    w,
			H:    h,
			Size: size,
		}
		if videoStartTS > 0 {
			vs.SetVideoStartTs(videoStartTS)
		}
		out = append(out, vs)
	}
	if em := decodeVideoEmojiMarkupJSON(videoEmojiMarkup); em != nil {
		out = append(out, em)
	}
	return out
}

// ==================== 3. SSRF-Safe messages.getWebPage ====================

func isBlockedSSRFIP(ip net.IP) bool {
	return isStrictBlockedSSRFIP(ip)
}

var (
	ssrfClientOnce   sync.Once
	sharedSSRFClient *http.Client

	webPageRateMu sync.Mutex
	webPageRate   = map[string][]time.Time{}
)

func allowWebPageFetchForUser(uid string) bool {
	if uid == "" {
		return false
	}
	now := time.Now()
	cutoff := now.Add(-time.Minute)
	webPageRateMu.Lock()
	defer webPageRateMu.Unlock()
	if len(webPageRate) > 4096 {
		for k, ts := range webPageRate {
			if len(ts) == 0 || ts[len(ts)-1].Before(cutoff) {
				delete(webPageRate, k)
			}
		}
	}
	hist := webPageRate[uid]
	kept := hist[:0]
	for _, t := range hist {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	if len(kept) >= 20 {
		webPageRate[uid] = kept
		return false
	}
	webPageRate[uid] = append(kept, now)
	return true
}

func ssrfSafeHTTPClient() *http.Client {
	ssrfClientOnce.Do(func() {
		dialer := &net.Dialer{Timeout: 3 * time.Second}
		tr := &http.Transport{
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				host, port, err := net.SplitHostPort(addr)
				if err != nil {
					return nil, err
				}
				ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
				if err != nil || len(ips) == 0 {
					return nil, errors.New("dns lookup failed")
				}
				for _, ipa := range ips {
					if isBlockedSSRFIP(ipa.IP) {
						return nil, fmt.Errorf("ssrf blocked ip: %s", ipa.IP.String())
					}
				}
				return dialer.DialContext(ctx, network, net.JoinHostPort(ips[0].IP.String(), port))
			},
			MaxIdleConns:        16,
			IdleConnTimeout:     15 * time.Second,
			TLSHandshakeTimeout: 3 * time.Second,
		}
		sharedSSRFClient = &http.Client{
			Timeout:   4 * time.Second,
			Transport: tr,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 3 {
					return errors.New("too many redirects")
				}
				scheme := strings.ToLower(req.URL.Scheme)
				if scheme != "http" && scheme != "https" {
					return errors.New("invalid redirect scheme")
				}
				return nil
			},
		}
	})
	return sharedSSRFClient
}

var (
	reHTMLTitle = regexp.MustCompile(`(?is)<title[^>]*>(.*?)</title>`)
	reMetaTag   = regexp.MustCompile(`(?is)<meta\s+[^>]*>`)
	reAttrProp  = regexp.MustCompile(`(?i)\b(?:property|name)\s*=\s*["']([^"']+)["']`)
	reAttrCont  = regexp.MustCompile(`(?i)\bcontent\s*=\s*["']([^"']*)["']`)
)

func parseHTMLOpenGraph(rawHTML string) (title, desc, siteName, imageURL string) {
	if m := reHTMLTitle.FindStringSubmatch(rawHTML); len(m) == 2 {
		title = strings.TrimSpace(html.UnescapeString(m[1]))
	}
	for _, tag := range reMetaTag.FindAllString(rawHTML, 64) {
		pm := reAttrProp.FindStringSubmatch(tag)
		cm := reAttrCont.FindStringSubmatch(tag)
		if len(pm) < 2 || len(cm) < 2 {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(pm[1]))
		val := strings.TrimSpace(html.UnescapeString(cm[1]))
		if val == "" {
			continue
		}
		switch key {
		case "og:title", "twitter:title":
			title = val
		case "og:description", "twitter:description":
			desc = val
		case "description":
			if desc == "" {
				desc = val
			}
		case "og:site_name":
			siteName = val
		case "og:image", "twitter:image":
			if imageURL == "" {
				imageURL = val
			}
		}
	}
	return
}

func (g *Gateway) handleMessagesGetWebPage(ctx context.Context, me *models.User, req *tg.MessagesGetWebPageRequest) *tg.MessagesWebPage {
	dcID := g.dcID
	if dcID <= 0 {
		dcID = 2
	}
	return g.handleMessagesGetWebPageV4618(ctx, me, req, dcID)
}

// ==================== 4. Official Parity RPC Handlers ====================

func (g *Gateway) handlePhotosUpdateProfilePhoto(r *reqCtx) (bin.Encoder, bool, error) {
	me, err := g.requireAuth(r)
	if err != nil {
		return nil, true, err
	}
	if !g.isFeatureAllowed(r.ctx, me, "allow_change_avatar") {
		return nil, true, tgerr.New(403, "AVATAR_EDIT_DISABLED_BY_ADMIN")
	}
	var req tg.PhotosUpdateProfilePhotoRequest
	if err := req.Decode(r.buf); err != nil {
		return nil, true, err
	}

	switch id := req.ID.(type) {
	case *tg.InputPhotoEmpty:
		empty := ""
		_ = g.store.ClearPrimaryProfilePhoto(r.ctx, me.UID)
		updated, err := g.store.UpdateUserProfile(r.ctx, me.UID, nil, nil, &empty, nil)
		if err != nil || updated == nil {
			updated = me
			updated.AvatarURL = ""
		}
		g.broadcastProfileUpdate(r.ctx, updated)
		return &tg.PhotosPhoto{
			Photo: &tg.PhotoEmpty{ID: 0},
			Users: []tg.UserClass{g.mapUser(r.ctx, updated, me.UID, true)},
		}, true, nil

	case *tg.InputPhoto:
		// P0-4 & P1-8: Verify AccessHash and strict photo ownership!
		if id.ID <= 0 || id.AccessHash != g.idMap.AccessHash("photo", id.ID) {
			return nil, true, tgerr.New(400, "PHOTO_ID_INVALID")
		}
		goFID := g.idMap.ResolveGoFileID(id.ID)
		photos, _ := g.store.ListUserProfilePhotos(r.ctx, me.UID)
		var matched *models.UserProfilePhoto
		for i := range photos {
			ppFID := extractMediaFileIDFromURL(photos[i].URL)
			if (goFID != "" && (photos[i].PhotoID == goFID || ppFID == goFID || photos[i].VideoFileID == goFID)) ||
				(ppFID != "" && g.idMap.FileID(ppFID) == id.ID) ||
				(photos[i].VideoFileID != "" && g.idMap.FileID(photos[i].VideoFileID) == id.ID) {
				matched = &photos[i]
				break
			}
		}
		avatarURL := ""
		if matched != nil {
			if uURL, err := g.store.SetPrimaryProfilePhoto(r.ctx, me.UID, matched.PhotoID); err == nil {
				avatarURL = uURL
			} else {
				avatarURL = matched.URL
			}
		} else if goFID != "" {
			mf, mErr := g.store.GetMediaFile(r.ctx, goFID)
			if mErr != nil || mf == nil || mf.UploaderUID != me.UID {
				return nil, true, tgerr.New(403, "PHOTO_ID_INVALID")
			}
			if err := g.checkTTLMediaReuseBlocked(r.ctx, goFID); err != nil {
				return nil, true, err
			}
			avatarURL = "/api/v1/media/" + goFID
		} else {
			return nil, true, tgerr.New(400, "PHOTO_ID_INVALID")
		}
		updated, err := g.store.UpdateUserProfile(r.ctx, me.UID, nil, nil, &avatarURL, nil)
		if err != nil || updated == nil {
			return nil, true, tgerr.New(500, "PHOTO_UPDATE_FAILED")
		}
		g.broadcastProfileUpdate(r.ctx, updated)
		fid := extractMediaFileIDFromURL(avatarURL)
		if fid == "" && matched != nil {
			fid = strings.TrimSpace(matched.VideoFileID)
		}
		w, h := g.getMediaDims(fid)
		if w <= 0 || h <= 0 {
			w, h = 640, 640
		}
		photo := g.buildAvatarPhotoForDC(g.idMap.FileID(fid), time.Now(), w, h, 0, g.sessionDC(r))
		if matched != nil {
			if vs := g.buildAvatarVideoSizes(r.ctx, matched.VideoFileID, matched.VideoStartTS, matched.VideoEmojiMarkup); len(vs) > 0 {
				photo.SetVideoSizes(vs)
			}
		}
		return &tg.PhotosPhoto{
			Photo: photo,
			Users: []tg.UserClass{g.mapUser(r.ctx, updated, me.UID, true)},
		}, true, nil
	}
	return nil, true, tgerr.New(400, "PHOTO_ID_INVALID")
}

func (g *Gateway) handlePhotosUploadContactProfilePhoto(r *reqCtx) (bin.Encoder, bool, error) {
	me, err := g.requireAuth(r)
	if err != nil {
		return nil, true, err
	}
	var req tg.PhotosUploadContactProfilePhotoRequest
	if err := req.Decode(r.buf); err != nil {
		return nil, true, err
	}
	targetUID, _, hashErr := g.checkUserAccessHash(r.ctx, me, req.UserID)
	if hashErr != nil || targetUID == "" {
		return nil, true, tgerr.New(400, "USER_ID_INVALID")
	}
	target, _ := g.store.GetUserByUID(r.ctx, targetUID)
	if target == nil {
		return nil, true, tgerr.New(400, "USER_ID_INVALID")
	}

	var mf *models.MediaFile
	var w, h int
	if videoObj, ok := req.GetVideo(); ok && videoObj != nil {
		mf, w, h, err = g.commitInputFile(r.ctx, me.UID, videoObj, "avatar", "video/mp4")
		if err != nil {
			return nil, true, tgerr.New(400, "VIDEO_FILE_INVALID")
		}
	} else if fileObj, ok := req.GetFile(); ok && fileObj != nil {
		mf, w, h, err = g.commitInputFile(r.ctx, me.UID, fileObj, "avatar", "image/jpeg")
		if err != nil {
			return nil, true, tgerr.New(400, "PHOTO_INVALID")
		}
	}

	if mf == nil {
		// Remove personal custom contact photo
		_ = g.store.SetContactCustomPhoto(r.ctx, me.UID, target.UID, "")
		return &tg.PhotosPhoto{
			Photo: &tg.PhotoEmpty{ID: 0},
			Users: []tg.UserClass{g.mapUser(r.ctx, target, me.UID, false)},
		}, true, nil
	}

	customURL := "/api/v1/media/" + mf.FileID
	if !req.Suggest {
		if sErr := g.store.SetContactCustomPhoto(r.ctx, me.UID, target.UID, customURL); sErr != nil {
			return nil, true, tgerr.New(500, "PHOTO_SAVE_FAILED")
		}
	}
	if videoObj, ok := req.GetVideo(); ok && videoObj != nil {
		g.consumeDirectUploadMedia(me.UID, inputFileIDOf(videoObj))
	}
	if fileObj, ok := req.GetFile(); ok && fileObj != nil {
		g.consumeDirectUploadMedia(me.UID, inputFileIDOf(fileObj))
	}
	if w <= 0 || h <= 0 {
		w, h = 640, 640
	}
	pid := g.idMap.FileID(mf.FileID)
	photo := g.buildAvatarPhotoForDC(pid, mf.CreatedAt, w, h, int(mf.SizeBytes), g.sessionDC(r))
	if strings.HasPrefix(strings.ToLower(mf.MimeType), "video/") {
		startTS, _ := req.GetVideoStartTs()
		vs := g.buildAvatarVideoSizes(r.ctx, mf.FileID, startTS, "")
		if len(vs) > 0 {
			photo.SetVideoSizes(vs)
		}
	}
	return &tg.PhotosPhoto{
		Photo: photo,
		Users: []tg.UserClass{g.mapUser(r.ctx, target, me.UID, false)},
	}, true, nil
}

func (g *Gateway) handleMessagesGetPeerSettings(r *reqCtx) (bin.Encoder, bool, error) {
	me, err := g.requireAuth(r)
	if err != nil {
		return nil, true, err
	}
	var req tg.MessagesGetPeerSettingsRequest
	if err := req.Decode(r.buf); err != nil {
		return nil, true, err
	}
	switch p := req.Peer.(type) {
	case *tg.InputPeerUser:
		if _, _, hashErr := g.checkPeerUserAccessHash(r.ctx, me, p); hashErr != nil {
			return nil, true, tgerr.New(400, "PEER_ID_INVALID")
		}
	case *tg.InputPeerUserFromMessage:
		if _, _, hashErr := g.checkPeerUserAccessHash(r.ctx, me, p); hashErr != nil {
			return nil, true, tgerr.New(400, "PEER_ID_INVALID")
		}
	case *tg.InputPeerChannel:
		if p.AccessHash != g.idMap.AccessHash("channel", p.ChannelID) {
			return nil, true, tgerr.New(400, "CHANNEL_INVALID")
		}
	}
	rp, err := g.resolveInputPeer(r.ctx, me, req.Peer)
	if err != nil {
		return nil, true, err
	}
	if rp.ChannelType == models.ChannelTypeGroup {
		if !g.canAccessChannel(r.ctx, me.UID, rp.ChannelKey, models.ChannelTypeGroup) {
			return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
		}
		var chats []tg.ChatClass
		if grp, err := g.store.GetGroup(r.ctx, rp.TargetID); err == nil && grp != nil {
			chats = append(chats, g.mapChannel(r.ctx, grp, me.UID))
		}
		return &tg.MessagesPeerSettings{
			Settings: tg.PeerSettings{},
			Chats:    chats,
		}, true, nil
	}
	target, err := g.store.GetUserByUID(r.ctx, rp.TargetID)
	if err != nil || target == nil {
		return &tg.MessagesPeerSettings{Settings: tg.PeerSettings{}}, true, nil
	}
	tgTarget := g.mapUser(r.ctx, target, me.UID, target.UID == me.UID)
	ps := g.buildPeerSettings(r.ctx, me, target)
	return &tg.MessagesPeerSettings{
		Settings: ps,
		Users:    []tg.UserClass{tgTarget},
	}, true, nil
}

func (g *Gateway) handleMessagesGetTopReactions(req *tg.MessagesGetTopReactionsRequest) *tg.MessagesReactions {
	emojis := []string{"👍", "❤️", "🔥", "🎉", "😂", "😮", "😢", "🙏", "💯", "👌"}
	limit := req.Limit
	if limit > 0 && limit < len(emojis) {
		emojis = emojis[:limit]
	}
	out := make([]tg.ReactionClass, 0, len(emojis))
	for _, e := range emojis {
		out = append(out, &tg.ReactionEmoji{Emoticon: e})
	}
	return &tg.MessagesReactions{
		Hash:      46010,
		Reactions: out,
	}
}

func (g *Gateway) handleMessagesGetEmojiGroups(reqHash int) tg.MessagesEmojiGroupsClass {
	const groupsHash = 46021
	if reqHash != 0 && reqHash == groupsHash {
		return &tg.MessagesEmojiGroupsNotModified{}
	}
	// P2-3: Use valid embedded custom emoji DocIDs from builtinCustomEmojiPack (909001..909032).
	groups := []tg.EmojiGroupClass{
		&tg.EmojiGroup{
			Title:       "表情",
			IconEmojiID: 909001,
			Emoticons:   []string{"😀", "😂", "🥰", "😎", "🤔", "😮", "😢", "😡"},
		},
		&tg.EmojiGroup{
			Title:       "手势",
			IconEmojiID: 909020,
			Emoticons:   []string{"👍", "👎", "👌", "🙏", "👏", "🤝", "✌️", "💪"},
		},
		&tg.EmojiGroup{
			Title:       "爱心",
			IconEmojiID: 909013,
			Emoticons:   []string{"❤️", "🧡", "💛", "💚", "💙", "💜", "💖", "💔"},
		},
		&tg.EmojiGroup{
			Title:       "庆祝",
			IconEmojiID: 909017,
			Emoticons:   []string{"🎉", "🎊", "🔥", "⭐", "✨", "🏆", "💯", "🎁"},
		},
		&tg.EmojiGroup{
			Title:       "工作",
			IconEmojiID: 909026,
			Emoticons:   []string{"💼", "📌", "✅", "❌", "📝", "📅", "📞", "💡"},
		},
		&tg.EmojiGroup{
			Title:       "自然",
			IconEmojiID: 909015,
			Emoticons:   []string{"☀️", "🌙", "🌈", "🌸", "🍀", "🌊", "⚡", "❄️"},
		},
	}
	return &tg.MessagesEmojiGroups{
		Hash:   groupsHash,
		Groups: groups,
	}
}

func (g *Gateway) handleAccountGetNotifyExceptions(r *reqCtx) (bin.Encoder, bool, error) {
	me, err := g.requireAuth(r)
	if err != nil {
		return nil, true, err
	}
	var req tg.AccountGetNotifyExceptionsRequest
	if err := req.Decode(r.buf); err != nil {
		return nil, true, err
	}
	uid := me.UID
	prefs, err := g.store.ListChannelPrefs(r.ctx, uid)
	if err != nil {
		return &tg.Updates{Date: int(time.Now().Unix())}, true, nil
	}
	now := time.Now()
	var updates []tg.UpdateClass
	userMap := map[int64]*tg.User{}
	chatMap := map[int64]*tg.Channel{}

	peerFilter, hasPeerFilter := req.GetPeer()
	var targetPeerRP *resolvedPeer
	if hasPeerFilter && peerFilter != nil {
		if inp, ok := peerFilter.(*tg.InputNotifyPeer); ok && inp.Peer != nil {
			if rp, pErr := g.resolveInputPeer(r.ctx, me, inp.Peer); pErr == nil && rp != nil {
				targetPeerRP = rp
			} else {
				return &tg.Updates{Date: int(now.Unix())}, true, nil
			}
		}
	}

	for _, p := range prefs {
		isMuted := p.IsMuted || (p.MuteUntil != nil && p.MuteUntil.After(now))
		if !isMuted {
			continue
		}
		if hasPeerFilter && peerFilter != nil {
			switch peerFilter.(type) {
			case *tg.InputNotifyUsers:
				if p.ChannelType != models.ChannelTypePerson {
					continue
				}
			case *tg.InputNotifyChats:
				if p.ChannelType != models.ChannelTypeGroup {
					continue
				}
			case *tg.InputNotifyBroadcasts:
				if p.ChannelType != models.ChannelTypeGroup {
					continue
				}
			case *tg.InputNotifyPeer:
				if targetPeerRP == nil || p.ChannelType != targetPeerRP.ChannelType || p.ChannelID != targetPeerRP.TargetID {
					continue
				}
			}
		}

		ns := tg.PeerNotifySettings{}
		ns.SetShowPreviews(true)
		ns.SetSilent(true)
		if p.MuteUntil != nil && p.MuteUntil.After(now) {
			ns.SetMuteUntil(int(p.MuteUntil.Unix()))
		} else {
			ns.SetMuteUntil(2147483647)
		}

		if p.ChannelType == models.ChannelTypeGroup {
			if grp, err := g.store.GetGroup(r.ctx, p.ChannelID); err == nil && grp != nil {
				if hasPeerFilter && peerFilter != nil {
					if _, isChats := peerFilter.(*tg.InputNotifyChats); isChats && grp.Kind == models.GroupKindChannel {
						continue
					}
					if _, isBroad := peerFilter.(*tg.InputNotifyBroadcasts); isBroad && grp.Kind != models.GroupKindChannel {
						continue
					}
				}
				ch := g.mapChannel(r.ctx, grp, uid)
				chatMap[ch.ID] = ch
				updates = append(updates, &tg.UpdateNotifySettings{
					Peer:           &tg.NotifyPeer{Peer: &tg.PeerChannel{ChannelID: ch.ID}},
					NotifySettings: ns,
				})
			}
		} else {
			if u, err := g.store.GetUserByUID(r.ctx, p.ChannelID); err == nil && u != nil {
				tu := g.mapUser(r.ctx, u, uid, false)
				userMap[tu.ID] = tu
				updates = append(updates, &tg.UpdateNotifySettings{
					Peer:           &tg.NotifyPeer{Peer: &tg.PeerUser{UserID: tu.ID}},
					NotifySettings: ns,
				})
			}
		}
	}
	return &tg.Updates{
		Updates: updates,
		Users:   mapValuesUsers(userMap),
		Chats:   mapValuesChats(chatMap),
		Date:    int(now.Unix()),
	}, true, nil
}

func tgFilterToSearchKind(filter tg.MessagesFilterClass) string {
	if filter == nil {
		return ""
	}
	switch filter.(type) {
	case *tg.InputMessagesFilterEmpty:
		return ""
	case *tg.InputMessagesFilterPhotos:
		return "photo"
	case *tg.InputMessagesFilterVideo:
		return "video"
	case *tg.InputMessagesFilterPhotoVideo:
		return "photo_video"
	case *tg.InputMessagesFilterDocument:
		return "file"
	case *tg.InputMessagesFilterURL:
		return "link"
	case *tg.InputMessagesFilterGif:
		return "gif"
	case *tg.InputMessagesFilterVoice:
		return "voice"
	case *tg.InputMessagesFilterRoundVoice:
		return "round_voice"
	case *tg.InputMessagesFilterRoundVideo:
		return "round_video"
	case *tg.InputMessagesFilterMusic:
		return "audio"
	case *tg.InputMessagesFilterPoll:
		return "polls"
	case *tg.InputMessagesFilterPinned:
		return "pinned"
	case *tg.InputMessagesFilterChatPhotos:
		return "chat_photos"
	case *tg.InputMessagesFilterGeo:
		return "geo"
	case *tg.InputMessagesFilterContacts:
		return "contacts"
	case *tg.InputMessagesFilterPhoneCalls:
		return "phone_calls"
	case *tg.InputMessagesFilterMyMentions:
		return "my_mentions"
	default:
		return ""
	}
}

func containsHTTPURLInText(s string) bool {
	low := strings.ToLower(s)
	return strings.Contains(low, "http://") || strings.Contains(low, "https://")
}

func effectiveAuditMsgType(m models.AuditMessage, pm map[string]any) int {
	if pm != nil {
		if et := int(asFloat(pm["edited_msg_type"])); et > 0 {
			return et
		}
	}
	return m.MsgType
}

// matchSearchFilter checks whether an AuditMessage matches a Telegram MessagesFilterClass.
// For URL filters it strictly inspects extracted text/caption/link_preview and NEVER raw JSON CDN URLs.
func matchSearchFilter(m models.AuditMessage, filter tg.MessagesFilterClass) bool {
	return matchSearchFilterForUser(m, filter, nil, 0)
}

func matchSearchFilterForUser(m models.AuditMessage, filter tg.MessagesFilterClass, me *models.User, meTGID int64) bool {
	if filter == nil {
		return true
	}
	var pm map[string]any
	isJSON := json.Unmarshal([]byte(m.PayloadJSON), &pm) == nil && pm != nil
	msgType := effectiveAuditMsgType(m, pm)
	mimeLower := ""
	fileNameLower := ""
	mediaKind := ""
	isAnimated := false
	isRound := false
	textVal := ""
	captionVal := ""
	if isJSON {
		if s, _ := pm["mime_type"].(string); s != "" {
			mimeLower = strings.ToLower(strings.TrimSpace(s))
		}
		if s, _ := pm["file_name"].(string); s != "" {
			fileNameLower = strings.ToLower(strings.TrimSpace(s))
		}
		if s, _ := pm["media_kind"].(string); s != "" {
			mediaKind = strings.ToLower(strings.TrimSpace(s))
		}
		if b, _ := pm["is_animated"].(bool); b {
			isAnimated = true
		}
		if b, _ := pm["is_gif"].(bool); b {
			isAnimated = true
		}
		if b, _ := pm["round_message"].(bool); b {
			isRound = true
		}
		if b, _ := pm["is_round"].(bool); b {
			isRound = true
		}
		textVal, _ = pm["text"].(string)
		captionVal, _ = pm["caption"].(string)
	}
	isGIF := msgType != models.MsgTypeSticker && (isAnimated || mimeLower == "image/gif" || strings.HasSuffix(fileNameLower, ".gif"))

	switch filter.(type) {
	case *tg.InputMessagesFilterEmpty:
		return true
	case *tg.InputMessagesFilterPhotos:
		return msgType == models.MsgTypeImage
	case *tg.InputMessagesFilterVideo:
		return (msgType == models.MsgTypeVideoNote && !isRound) || (msgType == models.MsgTypeFile && strings.HasPrefix(mimeLower, "video/") && !isGIF)
	case *tg.InputMessagesFilterPhotoVideo:
		return msgType == models.MsgTypeImage || msgType == models.MsgTypeVideoNote || (msgType == models.MsgTypeFile && strings.HasPrefix(mimeLower, "video/") && !isGIF)
	case *tg.InputMessagesFilterDocument:
		return msgType == models.MsgTypeFile && !isGIF && !strings.HasPrefix(mimeLower, "audio/") && !strings.HasPrefix(mimeLower, "video/")
	case *tg.InputMessagesFilterURL:
		lp := strings.TrimSpace(m.LinkPreviewJSON)
		if lp != "" && lp != "{}" && !strings.EqualFold(lp, "null") {
			return true
		}
		if isJSON {
			if rawLP, ok := pm["link_preview"]; ok && rawLP != nil {
				switch v := rawLP.(type) {
				case map[string]any:
					if len(v) > 0 {
						return true
					}
				case string:
					if strings.TrimSpace(v) != "" && strings.TrimSpace(v) != "{}" {
						return true
					}
				}
			}
			return containsHTTPURLInText(textVal) || containsHTTPURLInText(captionVal)
		}
		return containsHTTPURLInText(m.PayloadJSON)
	case *tg.InputMessagesFilterGif:
		return isGIF
	case *tg.InputMessagesFilterVoice:
		return msgType == models.MsgTypeVoice
	case *tg.InputMessagesFilterRoundVoice:
		return msgType == models.MsgTypeVoice || isRound
	case *tg.InputMessagesFilterRoundVideo:
		return isRound
	case *tg.InputMessagesFilterMusic:
		if isJSON {
			if isAud, _ := pm["is_audio"].(bool); isAud && msgType == models.MsgTypeFile {
				return true
			}
		}
		return msgType == models.MsgTypeFile && strings.HasPrefix(mimeLower, "audio/")
	case *tg.InputMessagesFilterPoll:
		return msgType == models.MsgTypePoll
	case *tg.InputMessagesFilterPinned:
		return true
	case *tg.InputMessagesFilterChatPhotos:
		if isJSON {
			svc, _ := pm["service_action"].(string)
			return msgType == models.MsgTypeService && strings.EqualFold(strings.TrimSpace(svc), "chat_edit_photo")
		}
		return false
	case *tg.InputMessagesFilterGeo:
		return mediaKind == "geo" || mediaKind == "geo_live" || mediaKind == "venue"
	case *tg.InputMessagesFilterContacts:
		return mediaKind == "contact"
	case *tg.InputMessagesFilterPhoneCalls:
		return msgType == models.MsgTypeCall
	case *tg.InputMessagesFilterMyMentions:
		if me == nil {
			return false
		}
		combined := strings.ToLower(textVal + " " + captionVal)
		if me.Username != "" && strings.Contains(combined, "@"+strings.ToLower(me.Username)) {
			return true
		}
		if isJSON {
			if rawEnts, ok := pm["entities"].([]any); ok {
				for _, re := range rawEnts {
					em, ok := re.(map[string]any)
					if !ok {
						continue
					}
					et, _ := em["type"].(string)
					if et == "mention_name" || et == "text_mention" {
						if uidVal := asInt64(em["user_id"]); uidVal != 0 && meTGID != 0 && uidVal == meTGID {
							return true
						}
						if uidStr, _ := em["user_uid"].(string); uidStr != "" && uidStr == me.UID {
							return true
						}
					}
				}
			}
		}
		return false
	default:
		return false
	}
}

func isStoreSupportedSearchMediaFilter(mediaFilter string) bool {
	switch strings.ToLower(strings.TrimSpace(mediaFilter)) {
	case "", "photo", "photos", "video", "videos", "media", "photo_video",
		"document", "file", "documents", "audio", "music", "voice",
		"round", "round_video", "round_voice", "gif", "gifs", "animation",
		"poll", "polls", "link", "links", "url", "chat_photos":
		return true
	default:
		return false
	}
}

// isMediaFilterAffectedByEditOrPostFilter reports media filters that can be affected by
// MessagesEditMessage media replacement (payload["edited_msg_type"]) or require MTProto-side
// post-filtering beyond store m.msg_type columns.
func isMediaFilterAffectedByEditOrPostFilter(mediaFilter string) bool {
	switch strings.ToLower(strings.TrimSpace(mediaFilter)) {
	case "photo", "photos", "video", "videos", "media", "photo_video",
		"file", "document", "documents", "audio", "music", "voice",
		"round", "round_video", "round_voice", "gif", "gifs", "animation",
		"geo", "contacts", "phone_calls", "my_mentions":
		return true
	default:
		return false
	}
}

// searchMessagesV34Paginated queries SearchMessagesV34 in Limit: 100 chunks (avoiding the store's
// >100 -> 40-row clamp) using AnchorID + Direction:"before", deduplicating by MessageID.
func (g *Gateway) searchMessagesV34Paginated(ctx context.Context, flt models.MessageSearchFilter, maxScan int) ([]models.AuditMessage, int, error) {
	if maxScan <= 0 {
		maxScan = 1000
	}
	const pageSize = 100
	cur := flt
	if cur.AnchorID != "" && strings.TrimSpace(cur.Direction) == "" {
		cur.Direction = "before"
	}

	collected := make([]models.AuditMessage, 0, min(maxScan, pageSize))
	seen := make(map[string]struct{}, min(maxScan, pageSize))
	storeTotal := 0
	lastAnchor := cur.AnchorID

	for len(collected) < maxScan {
		rem := maxScan - len(collected)
		if rem < pageSize {
			cur.Limit = rem
		} else {
			cur.Limit = pageSize
		}
		page, total, err := g.store.SearchMessagesV34(ctx, cur)
		if err != nil {
			if len(collected) > 0 {
				return collected, storeTotal, nil
			}
			return nil, 0, err
		}
		if storeTotal == 0 && total > 0 {
			storeTotal = total
		}
		if len(page) == 0 {
			break
		}
		added := 0
		for i := range page {
			id := page[i].MessageID
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			collected = append(collected, page[i])
			added++
		}
		if len(page) < cur.Limit || added == 0 {
			break
		}
		nextAnchor := page[len(page)-1].MessageID
		if nextAnchor == "" || nextAnchor == lastAnchor {
			break
		}
		lastAnchor = nextAnchor
		cur.AnchorID = nextAnchor
		cur.BeforeID = ""
		cur.Direction = "before"
	}
	return collected, storeTotal, nil
}

func (g *Gateway) searchMessagesForCalendarOrPositions(
	ctx context.Context,
	me *models.User,
	rp *resolvedPeer,
	filter tg.MessagesFilterClass,
	savedPeerIn tg.InputPeerClass,
	hasSavedPeer bool,
	offsetID int,
	offsetDate int,
	limit int,
) ([]models.AuditMessage, int, error) {
	mediaFilter, isPinned, unsupported := messagesFilterToMediaFilter(filter)
	if unsupported {
		return nil, 0, nil
	}
	var savedPeerKey string
	if hasSavedPeer && savedPeerIn != nil && rp.ChannelType == models.ChannelTypePerson && rp.TargetID == me.UID {
		if sp, err := g.resolveInputPeer(ctx, me, savedPeerIn); err == nil && sp != nil {
			if sp.ChannelType == models.ChannelTypeGroup {
				savedPeerKey = "c:" + sp.TargetID
			} else if sp.TargetID != "" {
				savedPeerKey = "u:" + sp.TargetID
			}
		}
	}

	var candidates []models.AuditMessage
	storeTotal := 0
	storeFilter := mediaFilter
	if isPinned {
		pins, _ := g.store.ListChannelPins(ctx, rp.ChannelKey, rp.ChannelType)
		settings, _ := g.store.GetSettings(ctx)
		retainRecalled := g.shouldRetainRecalledForViewer(ctx, settings, me.UID)
		hiddenCache := map[string]map[string]struct{}{}
		clearCache := map[string]*time.Time{}
		for _, p := range pins {
			if am, err := g.store.GetAuditMessage(ctx, p.MessageID); err == nil && am != nil {
				if am.ChannelID != rp.ChannelKey || am.ChannelType != rp.ChannelType {
					continue
				}
				if am.IsRecalled && !retainRecalled {
					continue
				}
				if g.isAuditHiddenForViewer(ctx, me.UID, am, hiddenCache, clearCache) {
					continue
				}
				candidates = append(candidates, *am)
			}
		}
	} else {
		if !isStoreSupportedSearchMediaFilter(storeFilter) || isMediaFilterAffectedByEditOrPostFilter(storeFilter) {
			storeFilter = ""
		}
		flt := models.MessageSearchFilter{
			UserUID:     me.UID,
			ChannelKey:  rp.ChannelKey,
			ChannelType: rp.ChannelType,
			MediaFilter: storeFilter,
		}
		if offsetDate > 0 {
			t := time.Unix(int64(offsetDate), 0)
			flt.MaxDate = &t
		}
		if offsetID > 0 {
			if anchorGo := g.idMap.ResolveGoMsgID(offsetID); anchorGo != "" {
				flt.AnchorID = anchorGo
				flt.Direction = "before"
			}
		}
		var err error
		candidates, storeTotal, err = g.searchMessagesV34Paginated(ctx, flt, 1000)
		if err != nil {
			return nil, 0, err
		}
	}

	meTGID := g.idMap.UserID(ctx, g.store, me.UID)
	filtered := make([]models.AuditMessage, 0, len(candidates))
	for i := range candidates {
		m := candidates[i]
		if !isPinned && !matchSearchFilterForUser(m, filter, me, meTGID) {
			continue
		}
		if savedPeerKey != "" && savedMessagePeerKey(m.PayloadJSON, me.UID) != savedPeerKey {
			continue
		}
		tgID := m.TGMsgID
		if tgID <= 0 {
			tgID = g.idMap.MsgID(m.MessageID)
		}
		if offsetID > 0 && tgID >= offsetID {
			continue
		}
		if offsetDate > 0 && int(m.CreatedAt.Unix()) > offsetDate {
			continue
		}
		filtered = append(filtered, m)
	}
	total := len(filtered)
	if !isPinned && storeFilter == mediaFilter && savedPeerKey == "" && offsetID == 0 && offsetDate == 0 && len(filtered) == len(candidates) && storeTotal > total {
		total = storeTotal
	}
	if limit > 0 && len(filtered) > limit {
		filtered = filtered[:limit]
	}
	return filtered, total, nil
}

func (g *Gateway) handleMessagesGetSearchResultsCalendar(r *reqCtx) (bin.Encoder, bool, error) {
	me, err := g.requireAuth(r)
	if err != nil {
		return nil, true, err
	}
	var req tg.MessagesGetSearchResultsCalendarRequest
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

	savedPeer, hasSavedPeer := req.GetSavedPeerID()
	matched, totalCount, err := g.searchMessagesForCalendarOrPositions(
		r.ctx, me, rp, req.Filter, savedPeer, hasSavedPeer, req.OffsetID, req.OffsetDate, 1000,
	)
	if err != nil {
		return nil, true, tgerr.New(500, "INTERNAL")
	}

	type dayBucket struct {
		dayStart int
		minMsgID int
		maxMsgID int
		count    int
		sample   models.AuditMessage
	}
	buckets := map[int]*dayBucket{}
	var dayKeys []int
	minDate := 0
	minMsgID := 0

	for _, m := range matched {
		tgID := int(m.TGMsgID)
		if tgID <= 0 {
			tgID = g.idMap.MsgID(m.MessageID)
		}
		ts := int(m.CreatedAt.Unix())
		if minDate == 0 || ts < minDate {
			minDate = ts
		}
		if minMsgID == 0 || tgID < minMsgID {
			minMsgID = tgID
		}
		utc := m.CreatedAt.UTC()
		dayStart := int(time.Date(utc.Year(), utc.Month(), utc.Day(), 0, 0, 0, 0, time.UTC).Unix())
		b, ok := buckets[dayStart]
		if !ok {
			b = &dayBucket{
				dayStart: dayStart,
				minMsgID: tgID,
				maxMsgID: tgID,
				sample:   m,
			}
			buckets[dayStart] = b
			dayKeys = append(dayKeys, dayStart)
		}
		b.count++
		if tgID < b.minMsgID {
			b.minMsgID = tgID
		}
		if tgID > b.maxMsgID {
			b.maxMsgID = tgID
			b.sample = m
		}
	}
	sort.Sort(sort.Reverse(sort.IntSlice(dayKeys)))

	periods := make([]tg.SearchResultsCalendarPeriod, 0, len(dayKeys))
	tgMsgs := make([]tg.MessageClass, 0, len(dayKeys))
	userMap := map[int64]*tg.User{}
	chatMap := map[int64]*tg.Channel{}

	for i, dk := range dayKeys {
		b := buckets[dk]
		periods = append(periods, tg.SearchResultsCalendarPeriod{
			Date:     b.dayStart,
			MinMsgID: b.minMsgID,
			MaxMsgID: b.maxMsgID,
			Count:    b.count,
		})
		if i < 50 {
			tgM, us, cs := g.mapAuditMessage(r.ctx, &b.sample, me.UID)
			tgMsgs = append(tgMsgs, tgM)
			for _, u := range us {
				if tu, ok := u.(*tg.User); ok {
					userMap[tu.ID] = tu
				}
			}
			for _, c := range cs {
				if tc, ok := c.(*tg.Channel); ok {
					chatMap[tc.ID] = tc
				}
			}
		}
	}
	return &tg.MessagesSearchResultsCalendar{
		Count:    totalCount,
		MinDate:  minDate,
		MinMsgID: minMsgID,
		Periods:  periods,
		Messages: tgMsgs,
		Chats:    mapValuesChats(chatMap),
		Users:    mapValuesUsers(userMap),
	}, true, nil
}

func (g *Gateway) handleMessagesGetSearchResultsPositions(r *reqCtx) (bin.Encoder, bool, error) {
	me, err := g.requireAuth(r)
	if err != nil {
		return nil, true, err
	}
	var req tg.MessagesGetSearchResultsPositionsRequest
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

	limit := req.Limit
	if limit <= 0 || limit > 100 {
		limit = 100
	}
	savedPeer, hasSavedPeer := req.GetSavedPeerID()
	allMatched, totalCount, err := g.searchMessagesForCalendarOrPositions(
		r.ctx, me, rp, req.Filter, savedPeer, hasSavedPeer, req.OffsetID, 0, limit,
	)
	if err != nil {
		return nil, true, tgerr.New(500, "INTERNAL")
	}
	positions := make([]tg.SearchResultPosition, 0, len(allMatched))
	for idx, m := range allMatched {
		tgID := int(m.TGMsgID)
		if tgID <= 0 {
			tgID = g.idMap.MsgID(m.MessageID)
		}
		positions = append(positions, tg.SearchResultPosition{
			MsgID:  tgID,
			Date:   int(m.CreatedAt.Unix()),
			Offset: idx,
		})
	}
	return &tg.MessagesSearchResultsPositions{
		Count:     totalCount,
		Positions: positions,
	}, true, nil
}

// ==================== 5. Forum Mode End-to-End (Problem 10) ====================

// NormalizeTopicIDAliases returns all equivalent t_/top_ variants for a topic ID so Web & Native share one thread.
func NormalizeTopicIDAliases(topicID string) []string {
	t := strings.TrimSpace(topicID)
	if t == "" {
		return nil
	}
	seen := map[string]struct{}{}
	out := make([]string, 0, 4)
	add := func(v string) {
		if v == "" {
			return
		}
		if _, ok := seen[v]; !ok {
			seen[v] = struct{}{}
			out = append(out, v)
		}
	}
	add(t)
	if strings.HasPrefix(t, "top_") {
		suffix := strings.TrimPrefix(t, "top_")
		add("t_" + suffix)
	} else if strings.HasPrefix(t, "t_") {
		suffix := strings.TrimPrefix(t, "t_")
		add("top_" + suffix)
	}
	if IsGeneralForumTopicID(t) {
		add("t_general")
		add("top_general")
		add("general")
	}
	return out
}

func IsGeneralForumTopicID(topicID string) bool {
	low := strings.ToLower(strings.TrimSpace(topicID))
	return strings.HasPrefix(low, "t_general") || strings.HasPrefix(low, "top_general") || low == "general" || low == "1"
}

func (g *Gateway) resolveTopicByTopMsgID(ctx context.Context, groupID string, topMsgID int) (topicID string, aliases []string, includeUntagged bool, topic *models.ForumTopic) {
	list, _ := g.store.ListForumTopics(ctx, groupID)
	for i := range list {
		if g.idMap.MsgID(list[i].TopicID) == topMsgID {
			t := list[i]
			return t.TopicID, NormalizeTopicIDAliases(t.TopicID), IsGeneralForumTopicID(t.TopicID), &t
		}
	}
	if topMsgID == 1 {
		for i := range list {
			if IsGeneralForumTopicID(list[i].TopicID) || strings.Contains(strings.ToLower(list[i].Title), "综合") || strings.EqualFold(list[i].Title, "General") {
				t := list[i]
				return t.TopicID, NormalizeTopicIDAliases(t.TopicID), true, &t
			}
		}
		return "t_general", NormalizeTopicIDAliases("t_general"), true, nil
	}
	if goID := g.idMap.ResolveGoMsgID(topMsgID); goID != "" {
		return goID, NormalizeTopicIDAliases(goID), IsGeneralForumTopicID(goID), nil
	}
	fallback := "top_" + strconv.Itoa(topMsgID)
	return fallback, NormalizeTopicIDAliases(fallback), false, nil
}

func (g *Gateway) broadcastTopicUpdatedWS(groupID string, topic *models.ForumTopic, deletedTopicID string) {
	if g.hub == nil || groupID == "" {
		return
	}
	var payloadBytes []byte
	if topic != nil {
		payloadBytes, _ = json.Marshal(topic)
	} else {
		payloadBytes, _ = json.Marshal(map[string]any{
			"group_id": groupID,
			"topic_id": deletedTopicID,
			"deleted":  true,
		})
	}
	g.hub.PushToGroupOnline(groupID, "", wshub.Event{
		Type:        "topic.updated",
		ChannelID:   groupID,
		ChannelType: models.ChannelTypeGroup,
		Payload:     payloadBytes,
		Timestamp:   time.Now().UnixMilli(),
	})
}

func (g *Gateway) handleMessagesGetReplies(r *reqCtx) (bin.Encoder, bool, error) {
	me, err := g.requireAuth(r)
	if err != nil {
		return nil, true, err
	}
	var req tg.MessagesGetRepliesRequest
	if err := req.Decode(r.buf); err != nil {
		return nil, true, err
	}
	rp, err := g.resolveInputPeer(r.ctx, me, req.Peer)
	if err != nil {
		return nil, true, err
	}
	if !g.canReadChannel(r.ctx, me.UID, rp.ChannelKey, rp.ChannelType) {
		return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
	}

	limit := req.Limit
	if limit <= 0 || limit > 100 {
		limit = 50
	}

	var topicID string
	var aliases []string
	var includeUntagged bool
	var matchedTopic *models.ForumTopic
	var grp *models.Group

	if rp.ChannelType == models.ChannelTypeGroup {
		grp, _ = g.store.GetGroup(r.ctx, rp.TargetID)
		// Round 27 (P0-SRV-1): Support broadcast channel & linked discussion post comments!
		if grp != nil {
			var broadcastGrp, discGrp *models.Group
			var postAudit *models.AuditMessage
			postGoID := g.idMap.ResolveGoMsgID(req.MsgID)
			if grp.Kind == models.GroupKindChannel {
				broadcastGrp = grp
				discGrp = g.resolveValidLinkedDiscussionGroup(r.ctx, grp, me.UID, me.Role)
				if postGoID != "" {
					if am, aErr := g.store.GetAuditMessage(r.ctx, postGoID); aErr == nil && am != nil && am.ChannelID == grp.GroupID {
						postAudit = am
					}
				}
			} else if postGoID != "" {
				if linked := g.resolveValidLinkedDiscussionGroup(r.ctx, grp, me.UID, me.Role); linked != nil && linked.Kind == models.GroupKindChannel {
					if am, aErr := g.store.GetAuditMessage(r.ctx, postGoID); aErr == nil && am != nil && am.ChannelID == linked.GroupID {
						broadcastGrp = linked
						discGrp = grp
						postAudit = am
					}
				}
			}

			if broadcastGrp != nil {
				if !g.isFeatureAllowed(r.ctx, me, "allow_channel_comments") {
					return nil, true, tgerr.New(403, "CHANNEL_COMMENTS_DISABLED_BY_ADMIN")
				}
				return g.buildChannelPostCommentsResponse(r.ctx, me, broadcastGrp, discGrp, postAudit, &req, limit)
			}
		}
		topicID, aliases, includeUntagged, matchedTopic = g.resolveTopicByTopMsgID(r.ctx, rp.TargetID, req.MsgID)
	} else {
		topicID = g.idMap.ResolveGoMsgID(req.MsgID)
		aliases = NormalizeTopicIDAliases(topicID)
	}

	settings, _ := g.store.GetSettings(r.ctx)
	retainRecalled := g.shouldRetainRecalledForViewer(r.ctx, settings, me.UID)

	msgs, total, err := g.store.ListChannelMessagesByTGID(r.ctx, models.TGHistoryQuery{
		ChannelID:       rp.ChannelKey,
		ChannelType:     rp.ChannelType,
		OffsetID:        req.OffsetID,
		AddOffset:       req.AddOffset,
		Limit:           limit,
		MaxID:           req.MaxID,
		MinID:           req.MinID,
		TopicID:         topicID,
		TopicAliases:    aliases,
		IncludeUntagged: includeUntagged,
		ViewerUID:       me.UID,
		ExcludeRecalled: !retainRecalled,
	})
	if err != nil {
		return nil, true, tgerr.New(500, "INTERNAL")
	}

	tgMsgs := make([]tg.MessageClass, 0, len(msgs))
	userMap := map[int64]*tg.User{}
	chatMap := map[int64]*tg.Channel{}
	meTG := g.mapUser(r.ctx, me, me.UID, true)
	userMap[meTG.ID] = meTG

	for i := range msgs {
		if msgs[i].IsRecalled && !retainRecalled {
			continue
		}
		tgM, us, cs := g.mapAuditMessage(r.ctx, &msgs[i], me.UID)
		tgMsgs = append(tgMsgs, tgM)
		for _, u := range us {
			if tu, ok := u.(*tg.User); ok {
				userMap[tu.ID] = tu
			}
		}
		for _, c := range cs {
			if tc, ok := c.(*tg.Channel); ok {
				chatMap[tc.ID] = tc
			}
		}
	}

	if rp.ChannelType == models.ChannelTypeGroup && grp != nil {
		ch := g.mapChannel(r.ctx, grp, me.UID)
		chatMap[ch.ID] = ch
		var topics []tg.ForumTopicClass
		if matchedTopic != nil {
			topID := g.idMap.MsgID(matchedTopic.TopicID)
			if len(tgMsgs) > 0 {
				if m0, ok := tgMsgs[0].(*tg.Message); ok && m0.ID > 0 {
					topID = m0.ID
				}
			}
			topics = append(topics, g.mapForumTopic(r.ctx, *matchedTopic, grp, me, topID))
		}
		return &tg.MessagesChannelMessages{
			Inexact:  false,
			Pts:      g.currentChannelPts(grp.GroupID),
			Count:    total,
			Messages: tgMsgs,
			Topics:   topics,
			Chats:    mapValuesChats(chatMap),
			Users:    mapValuesUsers(userMap),
		}, true, nil
	}

	return &tg.MessagesMessages{
		Messages: tgMsgs,
		Chats:    mapValuesChats(chatMap),
		Users:    mapValuesUsers(userMap),
	}, true, nil
}

func (g *Gateway) buildChannelPostCommentsResponse(
	ctx context.Context,
	me *models.User,
	broadcastGrp *models.Group,
	discGrp *models.Group,
	postAudit *models.AuditMessage,
	req *tg.MessagesGetRepliesRequest,
	limit int,
) (bin.Encoder, bool, error) {
	if postAudit == nil {
		return nil, true, tgerr.New(400, "MSG_ID_INVALID")
	}
	discGrp = g.resolveValidLinkedDiscussionGroup(ctx, broadcastGrp, me.UID, me.Role)
	postTGID := g.idMap.MsgID(postAudit.MessageID)
	targetGrp := discGrp
	if targetGrp == nil {
		targetGrp = broadcastGrp
	}
	userMap := map[int64]*tg.User{}
	chatMap := map[int64]*tg.Channel{}
	meTG := g.mapUser(ctx, me, me.UID, true)
	userMap[meTG.ID] = meTG

	bCh := g.mapChannel(ctx, broadcastGrp, me.UID)
	chatMap[bCh.ID] = bCh
	targetCh := bCh
	if discGrp != nil {
		dCh := g.mapChannel(ctx, discGrp, me.UID)
		chatMap[dCh.ID] = dCh
		targetCh = dCh
	}

	settings, _ := g.store.GetSettings(ctx)
	retainRecalled := g.shouldRetainRecalledForViewer(ctx, settings, me.UID)

	type commentItem struct {
		msg       *tg.Message
		createdAt time.Time
	}
	seenIDs := make(map[int]bool)
	seenGoIDs := make(map[string]bool)
	combined := make([]commentItem, 0, 32)

	// 1. Discussion-group replies tagged with this broadcast post.
	if discGrp != nil {
		aliases := []string{postAudit.MessageID, "post:" + postAudit.MessageID, "top_" + strconv.Itoa(postTGID)}
		discMsgs, _, _ := g.store.ListChannelMessagesByTGID(ctx, models.TGHistoryQuery{
			ChannelID:       discGrp.GroupID,
			ChannelType:     models.ChannelTypeGroup,
			Limit:           200,
			TopicID:         postAudit.MessageID,
			TopicAliases:    aliases,
			ViewerUID:       me.UID,
			ExcludeRecalled: !retainRecalled,
		})
		for i := range discMsgs {
			if discMsgs[i].IsRecalled && !retainRecalled {
				continue
			}
			tgM, us, cs := g.mapAuditMessage(ctx, &discMsgs[i], me.UID)
			if seenIDs[tgM.ID] {
				continue
			}
			seenIDs[tgM.ID] = true
			seenGoIDs[discMsgs[i].MessageID] = true
			collectUsersAndChats(userMap, chatMap, us, cs)
			combined = append(combined, commentItem{msg: tgM, createdAt: discMsgs[i].CreatedAt})
		}
	}

	// 2. Store-backed REST/ChannelComment entries for this broadcast post.
	// Strictly gated on a valid bidirectional discussion group where viewer is not banned.
	if discGrp != nil {
		if comments, cErr := g.store.ListChannelComments(ctx, postAudit.MessageID, 200); cErr == nil {
			for _, c := range comments {
				if c.CommentID != "" {
					if seenGoIDs[c.CommentID] {
						continue
					}
					if cmAudit, aErr := g.store.GetAuditMessage(ctx, c.CommentID); aErr == nil && cmAudit != nil && cmAudit.IsRecalled && !retainRecalled {
						continue
					}
				}
				cid := g.idMap.MsgID("comment:" + c.CommentID)
				if seenIDs[cid] {
					continue
				}
				seenIDs[cid] = true
				fromTGID := g.idMap.UserID(ctx, g.store, c.FromUID)
				if c.FromUID != "" {
					if u, uErr := g.store.GetUserByUID(ctx, c.FromUID); uErr == nil && u != nil {
						tu := g.mapUser(ctx, u, me.UID, u.UID == me.UID)
						userMap[tu.ID] = tu
						fromTGID = tu.ID
					}
				}
				rh := &tg.MessageReplyHeader{}
				rh.SetReplyToMsgID(postTGID)
				rh.SetReplyToTopID(postTGID)
				m := &tg.Message{
					ID:      cid,
					Out:     c.FromUID == me.UID,
					FromID:  &tg.PeerUser{UserID: fromTGID},
					PeerID:  &tg.PeerChannel{ChannelID: targetCh.ID},
					ReplyTo: rh,
					Date:    int(c.CreatedAt.Unix()),
					Message: c.Text,
				}
				combined = append(combined, commentItem{msg: m, createdAt: c.CreatedAt})
			}
		}
	}

	// Sort newest-first (standard Telegram getReplies order) and apply OffsetID/MaxID/MinID/Limit.
	sort.Slice(combined, func(i, j int) bool {
		if !combined[i].createdAt.Equal(combined[j].createdAt) {
			return combined[i].createdAt.After(combined[j].createdAt)
		}
		return combined[i].msg.ID > combined[j].msg.ID
	})
	total := len(combined)
	out := make([]tg.MessageClass, 0, min(limit, total))
	for _, item := range combined {
		mid := item.msg.ID
		if req.OffsetID > 0 && mid >= req.OffsetID {
			continue
		}
		if req.MaxID > 0 && mid >= req.MaxID {
			continue
		}
		if req.MinID > 0 && mid <= req.MinID {
			continue
		}
		out = append(out, item.msg)
		if len(out) >= limit {
			break
		}
	}
	return &tg.MessagesChannelMessages{
		Inexact:  false,
		Pts:      g.currentChannelPts(targetGrp.GroupID),
		Count:    total,
		Messages: out,
		Chats:    mapValuesChats(chatMap),
		Users:    mapValuesUsers(userMap),
	}, true, nil
}

func (g *Gateway) handleMessagesDeleteTopicHistory(r *reqCtx) (bin.Encoder, bool, error) {
	me, err := g.requireAuth(r)
	if err != nil {
		return nil, true, err
	}
	var req tg.MessagesDeleteTopicHistoryRequest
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
	if !g.isFeatureAllowed(r.ctx, me, "allow_clear_history") {
		return nil, true, tgerr.New(403, "HISTORY_CLEAR_DISABLED_BY_ADMIN")
	}
	if !g.hasGroupAdminRight(r.ctx, grp, me, "delete_messages") {
		return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
	}
	if !models.IsAdminRole(me.Role) {
		settings, _ := g.store.GetSettings(r.ctx)
		if !settings.Features.AllowMessageRecall || models.EffectiveAntiRecallMode(settings) == models.AntiRecallModeKeepWithNotice {
			return nil, true, tgerr.New(403, "MESSAGE_DELETE_FORBIDDEN")
		}
	}
	topicID, aliases, _, _ := g.resolveTopicByTopMsgID(r.ctx, grp.GroupID, req.TopMsgID)

	deleted, err := g.store.DeleteForumTopicHistory(r.ctx, grp.GroupID, topicID, aliases)
	if err != nil {
		return nil, true, tgerr.New(500, "TOPIC_DELETE_FAILED")
	}
	if !IsGeneralForumTopicID(topicID) {
		_ = g.store.DeleteForumTopic(r.ctx, grp.GroupID, topicID)
	}

	deletedTGIDs := make([]int, 0, len(deleted))
	for _, dm := range deleted {
		if dm.TGMsgID > 0 {
			deletedTGIDs = append(deletedTGIDs, int(dm.TGMsgID))
		} else if tid := g.idMap.LookupMsgID(dm.MessageID); tid > 0 {
			deletedTGIDs = append(deletedTGIDs, tid)
		}
	}

	chID := g.idMap.GroupID(r.ctx, g.store, grp.GroupID)
	// P1-13: Emit canonical Kind="delete_messages" with "tg_ids" so getChannelDifference replays cleanly!
	pts := g.logChannelPtsDelete(r.ctx, grp.GroupID, deletedTGIDs, 1)

	if len(deletedTGIDs) > 0 {
		members, _ := g.store.ListGroupMemberUIDs(r.ctx, grp.GroupID)
		upd := &tg.UpdateDeleteChannelMessages{
			ChannelID: chID,
			Messages:  deletedTGIDs,
			Pts:       pts,
			PtsCount:  1,
		}
		g.pushUpdatesToUsers(members, r.session.key(), func(_ context.Context, _ string) tg.UpdatesClass {
			return &tg.Updates{
				Updates: []tg.UpdateClass{upd},
				Date:    int(time.Now().Unix()),
			}
		})
	}
	g.broadcastTopicUpdatedWS(grp.GroupID, nil, topicID)

	return &tg.MessagesAffectedHistory{
		Pts:      pts,
		PtsCount: 1,
		Offset:   0,
	}, true, nil
}

// ==================== 6. Auto-Inspector Hooks on MTProto Gateway ====================

// ReloadIDMap refreshes the MTProto IDMapper from persistent DB mappings after a repair reindex.
func (g *Gateway) ReloadIDMap(ctx context.Context) {
	if g == nil || g.idMap == nil || g.store == nil {
		return
	}
	g.idMap.SeedFromStore(ctx, g.store)
}

// ReloadSignedRoutesNow forces re-reading SIGNED_ROUTES_FILE regardless of mtime and broadcasts tg.UpdateConfig on success.
func (g *Gateway) ReloadSignedRoutesNow() bool {
	if g == nil {
		return false
	}
	if g.loadSignedRoutesFileForce(true) {
		g.broadcastUpdateConfig()
		return true
	}
	return false
}

// SweepStaleUploadsNow evicts idle in-flight upload buffers (>30 min old), decrements byte counters, and returns count removed.
func (g *Gateway) SweepStaleUploadsNow() int {
	if g == nil {
		return 0
	}
	cutoff := time.Now().Add(-30 * time.Minute)
	removed := 0
	g.uploadsMu.Lock()
	for fid, u := range g.uploads {
		if u == nil {
			delete(g.uploads, fid)
			g.decUserUploadCountLocked(fid.UploaderUID)
			continue
		}
		if u.committing > 0 || u.inFlight > 0 {
			continue
		}
		u.mu.Lock()
		last := u.lastActiveAt
		if last.IsZero() {
			last = u.createdAt
		}
		stale := !last.IsZero() && last.Before(cutoff)
		freed := u.totalBytes
		u.mu.Unlock()
		if stale {
			if freed > 0 {
				g.globalUploadBytes.Add(-freed)
				if g.userUploadBytes != nil && fid.UploaderUID != "" {
					g.userUploadBytes[fid.UploaderUID] -= freed
					if g.userUploadBytes[fid.UploaderUID] <= 0 {
						delete(g.userUploadBytes, fid.UploaderUID)
					}
				}
			}
			u.cleanup()
			delete(g.uploads, fid)
			g.decUserUploadCountLocked(fid.UploaderUID)
			removed++
		}
	}
	g.uploadsMu.Unlock()
	return removed
}

// CheckBuiltinStickersIntegrity verifies all built-in sticker packs have readable embedded .tgs payloads.
func (g *Gateway) CheckBuiltinStickersIntegrity() (checked int, missing []string) {
	for _, pack := range builtinStickerPacks {
		for _, item := range pack.Items {
			checked++
			if raw, ok := lookupBuiltinStickerBytes(item.DocID); !ok || len(raw) == 0 {
				missing = append(missing, fmt.Sprintf("%s:%d", pack.ShortName, item.DocID))
			}
		}
	}
	return checked, missing
}

