package mtproto

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"hash/fnv"
	"strings"
	"sync"
	"time"

	"fadianbao/server/internal/models"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

const (
	miniAppBotIDBase     int64 = 880_000_000
	miniAppBotIDMax      int64 = 885_000_000
	miniAppIconDocIDBase int64 = 885_000_000
	miniAppIconDocIDMax  int64 = 895_000_000
)

// defaultMiniAppIconSVG is a crisp Telegram-compatible monochrome 24x24 rounded app-grid vector icon.
const defaultMiniAppIconSVG = `<svg xmlns="http://www.w3.org/2000/svg" width="24" height="24" viewBox="0 0 24 24" fill="none"><rect x="3" y="3" width="7.5" height="7.5" rx="2.2" fill="#FFFFFF"/><rect x="13.5" y="3" width="7.5" height="7.5" rx="2.2" fill="#FFFFFF"/><rect x="3" y="13.5" width="7.5" height="7.5" rx="2.2" fill="#FFFFFF"/><rect x="13.5" y="13.5" width="7.5" height="7.5" rx="2.2" fill="#FFFFFF"/></svg>`

// defaultMiniAppIconLottieJSON is a minimal valid Lottie v5.7.4 vector animation for .tgs icon slots.
const defaultMiniAppIconLottieJSON = `{"v":"5.7.4","fr":60,"ip":0,"op":60,"w":24,"h":24,"nm":"app_center","ddd":0,"assets":[],"layers":[{"ddd":0,"ind":1,"ty":4,"nm":"grid","sr":1,"ks":{"o":{"a":0,"k":100},"r":{"a":0,"k":0},"p":{"a":0,"k":[12,12,0]},"a":{"a":0,"k":[0,0,0]},"s":{"a":0,"k":[100,100,100]}},"ao":0,"shapes":[{"ty":"rc","d":1,"s":{"a":0,"k":[16,16]},"p":{"a":0,"k":[0,0]},"r":{"a":0,"k":4},"nm":"box"},{"ty":"fl","c":{"a":0,"k":[1,1,1,1]},"o":{"a":0,"k":100},"nm":"fill"}],"ip":0,"op":60,"st":0}]}`

var (
	defaultMiniAppTGSOnce  sync.Once
	defaultMiniAppTGSBytes []byte
)

func getDefaultMiniAppTGSBytes() []byte {
	defaultMiniAppTGSOnce.Do(func() {
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		_, _ = gz.Write([]byte(defaultMiniAppIconLottieJSON))
		_ = gz.Close()
		defaultMiniAppTGSBytes = buf.Bytes()
	})
	return defaultMiniAppTGSBytes
}

func miniAppBotID(appID int64) int64 {
	return miniAppBotIDBase + appID
}

func parseMiniAppBotID(tgID int64) (int64, bool) {
	if tgID > miniAppBotIDBase && tgID < miniAppBotIDMax {
		return tgID - miniAppBotIDBase, true
	}
	return 0, false
}

func miniAppIconDocID(appID int64, animated bool) int64 {
	slot := int64(1)
	if animated {
		slot = 2
	}
	return miniAppIconDocIDBase + appID*10 + slot
}

func miniAppSVGBytes(app models.MiniApp) []byte {
	s := strings.TrimSpace(app.IconSVG)
	if strings.HasPrefix(s, "<svg") && strings.Contains(s, "</svg>") {
		return []byte(s)
	}
	return []byte(defaultMiniAppIconSVG)
}

func (g *Gateway) visibleMiniAppsForUser(ctx context.Context, me *models.User) []models.MiniApp {
	if g.store == nil {
		return nil
	}
	if me != nil {
		if !g.isFeatureAllowed(ctx, me, "allow_mini_apps") {
			return nil
		}
	} else if sys, sErr := g.store.GetSettings(ctx); sErr == nil && !sys.Features.AllowMiniApps {
		return nil
	}
	apps, err := g.store.ListMiniApps(ctx, false)
	if err != nil || len(apps) == 0 {
		return nil
	}
	isAdmin := me != nil && models.IsAdminRole(me.Role)
	out := make([]models.MiniApp, 0, len(apps))
	for _, app := range apps {
		if !app.Enabled {
			continue
		}
		if strings.EqualFold(app.Visibility, "admin_only") && !isAdmin {
			continue
		}
		out = append(out, app)
	}
	return out
}

func (g *Gateway) resolveMiniAppByBotID(ctx context.Context, me *models.User, botID int64) (*models.MiniApp, bool) {
	appID, ok := parseMiniAppBotID(botID)
	if !ok || g.store == nil {
		return nil, false
	}
	app, err := g.store.GetMiniAppByID(ctx, appID)
	if err != nil || app == nil || !app.Enabled {
		return nil, false
	}
	if strings.EqualFold(app.Visibility, "admin_only") && (me == nil || !models.IsAdminRole(me.Role)) {
		return nil, false
	}
	return app, true
}

func (g *Gateway) resolveMiniAppByUsername(ctx context.Context, me *models.User, username string) (*models.MiniApp, bool) {
	if g.store == nil {
		return nil, false
	}
	uname := strings.TrimPrefix(strings.TrimSpace(username), "@")
	if uname == "" {
		return nil, false
	}
	app, err := g.store.GetMiniAppByBotUsername(ctx, uname)
	if err != nil || app == nil || !app.Enabled {
		return nil, false
	}
	if strings.EqualFold(app.Visibility, "admin_only") && (me == nil || !models.IsAdminRole(me.Role)) {
		return nil, false
	}
	return app, true
}

func (g *Gateway) resolveMiniAppFromInputUser(ctx context.Context, me *models.User, inUser tg.InputUserClass) (*models.MiniApp, bool) {
	switch v := inUser.(type) {
	case *tg.InputUser:
		return g.resolveMiniAppByBotID(ctx, me, v.UserID)
	case *tg.InputUserFromMessage:
		return g.resolveMiniAppByBotID(ctx, me, v.UserID)
	default:
		return nil, false
	}
}

func (g *Gateway) resolveMiniAppFromInputBotApp(ctx context.Context, me *models.User, inApp tg.InputBotAppClass) (*models.MiniApp, bool) {
	if g.store == nil {
		return nil, false
	}
	isAdmin := me != nil && models.IsAdminRole(me.Role)
	switch v := inApp.(type) {
	case *tg.InputBotAppID:
		app, err := g.store.GetMiniAppByID(ctx, v.ID)
		if err != nil || app == nil || !app.Enabled {
			return nil, false
		}
		if strings.EqualFold(app.Visibility, "admin_only") && !isAdmin {
			return nil, false
		}
		return app, true
	case *tg.InputBotAppShortName:
		if app, ok := g.resolveMiniAppFromInputUser(ctx, me, v.BotID); ok {
			return app, true
		}
		if app, err := g.store.GetMiniAppBySlug(ctx, strings.TrimSpace(v.ShortName)); err == nil && app != nil && app.Enabled {
			if !strings.EqualFold(app.Visibility, "admin_only") || isAdmin {
				return app, true
			}
		}
		for _, app := range g.visibleMiniAppsForUser(ctx, me) {
			if strings.EqualFold(app.ShortName, strings.TrimSpace(v.ShortName)) || strings.EqualFold(app.Slug, strings.TrimSpace(v.ShortName)) {
				cp := app
				return &cp, true
			}
		}
	}
	return nil, false
}

func (g *Gateway) buildMiniAppBotUser(ctx context.Context, app models.MiniApp) *tg.User {
	botID := miniAppBotID(app.ID)
	u := &tg.User{
		ID:                botID,
		AccessHash:        g.idMap.AccessHash("user", botID),
		Bot:               true,
		BotAttachMenu:     app.ShowInAttachMenu || app.ShowInSideMenu,
		AttachMenuEnabled: true,
		BotHasMainApp:     true,
		Verified:          true,
		FirstName:         app.Title,
		Username:          app.BotUsername,
		BotInfoVersion:    1,
	}
	u.SetAccessHash(u.AccessHash)
	u.SetFirstName(app.Title)
	u.SetUsername(app.BotUsername)
	u.SetBotInfoVersion(1)
	u.SetPhoto(g.brandUserProfilePhoto(ctx, brandPhotoIDMiniAppBase+app.ID))
	u.SetStatus(&tg.UserStatusEmpty{})
	return u
}

func (g *Gateway) buildMiniAppFullUser(ctx context.Context, app models.MiniApp) *tg.UsersUserFull {
	botUser := g.buildMiniAppBotUser(ctx, app)
	desc := strings.TrimSpace(app.Description)
	if desc == "" {
		desc = app.Title + " · 发电报官方小程序"
	}
	botInfo := tg.BotInfo{
		UserID:      botUser.ID,
		Description: desc,
	}
	botInfo.SetDescription(desc)
	botInfo.SetMenuButton(&tg.BotMenuButton{
		Text: "打开" + app.Title,
		URL:  app.URL,
	})
	notify := tg.PeerNotifySettings{}
	notify.SetShowPreviews(true)
	full := tg.UserFull{
		ID:                  botUser.ID,
		About:               desc,
		CanPinMessage:       false,
		PhoneCallsAvailable: false,
		VideoCallsAvailable: false,
		NotifySettings:      notify,
		Settings:            tg.PeerSettings{},
	}
	full.SetAbout(desc)
	full.SetBotInfo(botInfo)
	return &tg.UsersUserFull{
		FullUser: full,
		Users:    []tg.UserClass{botUser},
	}
}

func (g *Gateway) buildMiniAppIconDocument(app models.MiniApp, animated bool, dcID int) *tg.Document {
	docID := miniAppIconDocID(app.ID, animated)
	var data []byte
	var mimeType, fileName string
	var attrs []tg.DocumentAttributeClass
	if animated {
		data = getDefaultMiniAppTGSBytes()
		mimeType = "application/x-tgsticker"
		fileName = fmt.Sprintf("miniapp_%d.tgs", app.ID)
		attrs = []tg.DocumentAttributeClass{
			&tg.DocumentAttributeFilename{FileName: fileName},
			&tg.DocumentAttributeImageSize{W: 24, H: 24},
		}
	} else {
		data = miniAppSVGBytes(app)
		mimeType = "image/svg+xml"
		fileName = fmt.Sprintf("miniapp_%d.svg", app.ID)
		attrs = []tg.DocumentAttributeClass{
			&tg.DocumentAttributeFilename{FileName: fileName},
			&tg.DocumentAttributeImageSize{W: 24, H: 24},
		}
	}
	dateUnix := int(app.UpdatedAt.Unix())
	if dateUnix <= 0 {
		dateUnix = int(time.Now().Unix())
	}
	return &tg.Document{
		ID:            docID,
		AccessHash:    g.idMap.AccessHash("doc", docID),
		FileReference: []byte("fdb_miniapp_icon"),
		Date:          dateUnix,
		MimeType:      mimeType,
		Size:          int64(len(data)),
		DCID:          dcID,
		Attributes:    attrs,
	}
}

// buildMiniAppAttachMenuIcons attaches all 5 standard Telegram platform icon slots so tdesktop
// (window_main_menu_helpers.cpp:301 bot.media != nil), Android, iOS, and macOS all render the entry.
func (g *Gateway) buildMiniAppAttachMenuIcons(app models.MiniApp, dcID int) []tg.AttachMenuBotIcon {
	staticDoc := g.buildMiniAppIconDocument(app, false, dcID)
	animDoc := g.buildMiniAppIconDocument(app, true, dcID)
	return []tg.AttachMenuBotIcon{
		{Name: "default_static", Icon: staticDoc},
		{Name: "android_side_menu", Icon: staticDoc},
		{Name: "ios_static", Icon: staticDoc},
		{Name: "macos_side_menu", Icon: staticDoc},
		{Name: "ios_animated", Icon: animDoc},
	}
}

func (g *Gateway) buildAttachMenuBot(app models.MiniApp, dcID int) tg.AttachMenuBot {
	botID := miniAppBotID(app.ID)
	shortName := strings.TrimSpace(app.ShortName)
	if shortName == "" {
		shortName = app.Title
	}
	showSide := app.ShowInSideMenu
	showAttach := app.ShowInAttachMenu
	if !showSide && !showAttach {
		showSide = true
	}
	entry := tg.AttachMenuBot{
		Inactive:         false,
		HasSettings:      false,
		ShowInAttachMenu: showAttach,
		ShowInSideMenu:   showSide,
		BotID:            botID,
		ShortName:        shortName,
		Icons:            g.buildMiniAppAttachMenuIcons(app, dcID),
	}
	entry.SetPeerTypes([]tg.AttachMenuPeerTypeClass{
		&tg.AttachMenuPeerTypeSameBotPM{},
		&tg.AttachMenuPeerTypeBotPM{},
		&tg.AttachMenuPeerTypePM{},
		&tg.AttachMenuPeerTypeChat{},
		&tg.AttachMenuPeerTypeBroadcast{},
	})
	return entry
}

// lookupMiniAppIconBytes serves synthetic SVG / TGS Mini App icons in upload.getFile.
func (g *Gateway) lookupMiniAppIconBytes(ctx context.Context, docID int64) ([]byte, tg.StorageFileTypeClass, bool) {
	if docID < miniAppIconDocIDBase || docID >= miniAppIconDocIDMax || g.store == nil {
		return nil, nil, false
	}
	rel := docID - miniAppIconDocIDBase
	appID := rel / 10
	slot := rel % 10
	if appID <= 0 || (slot != 1 && slot != 2) {
		return nil, nil, false
	}
	app, err := g.store.GetMiniAppByID(ctx, appID)
	if err != nil || app == nil {
		return nil, nil, false
	}
	if slot == 2 {
		return getDefaultMiniAppTGSBytes(), &tg.StorageFilePartial{}, true
	}
	return miniAppSVGBytes(*app), &tg.StorageFilePartial{}, true
}

func computeAttachMenuBotsHash(apps []models.MiniApp) int64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte("fdb_attach_menu_v2"))
	for _, app := range apps {
		_, _ = fmt.Fprintf(h, "|%d|%s|%s|%s|%s|%s|%t|%t|%s|%d|%t|%t|%d",
			app.ID, app.Slug, app.Title, app.ShortName, app.BotUsername, app.URL,
			app.ShowInSideMenu, app.ShowInAttachMenu, app.OpenMode, app.SortOrder,
			app.UseCompatProxy, app.AllowInsecureSSL, app.UpdatedAt.UnixNano())
	}
	v := int64(h.Sum64() & 0x7FFFFFFFFFFFFFFF)
	if v == 0 {
		v = 1
	}
	return v
}

func randomQueryID() int64 {
	var b [8]byte
	_, _ = rand.Read(b[:])
	v := int64(binary.LittleEndian.Uint64(b[:]) & 0x7FFFFFFFFFFFFFFF)
	if v == 0 {
		v = time.Now().UnixNano()
	}
	return v
}

func (g *Gateway) resolveMiniAppSandboxURL(relOrAbs string) string {
	u := strings.TrimSpace(relOrAbs)
	if u == "" || !strings.HasPrefix(u, "/") {
		return u
	}
	base := strings.TrimRight(strings.TrimSpace(g.cfg.MiniAppSandboxBaseURL), "/")
	if base == "" {
		base = strings.TrimRight(strings.TrimSpace(g.cfg.PublicAPIURL), "/")
	}
	if base != "" {
		return base + u
	}
	return u
}

func (g *Gateway) resolveMiniAppLaunchURL(app *models.MiniApp) string {
	if app == nil {
		return ""
	}
	mode := strings.ToLower(strings.TrimSpace(app.RouteMode))
	proxyPath := fmt.Sprintf("/api/v1/mini-apps/%d/proxy/", app.ID)
	hostedPath := fmt.Sprintf("/api/v1/mini-apps/%d/hosted/v%d/index.html", app.ID, app.CurrentPkgVersion)
	switch {
	case app.HostingMode == "oss_static" && app.CurrentPkgVersion > 0:
		return g.resolveMiniAppSandboxURL(hostedPath)
	case mode == "proxy_only":
		return g.resolveMiniAppSandboxURL(proxyPath)
	case mode == "cdn_first" && strings.TrimSpace(app.FallbackURL) != "":
		return g.resolveMiniAppSandboxURL(app.FallbackURL)
	default:
		return g.resolveMiniAppSandboxURL(app.URL)
	}
}

func (g *Gateway) buildWebViewResult(app *models.MiniApp, withQueryID bool) *tg.WebViewResultURL {
	isFullscreen := app != nil && (strings.EqualFold(app.OpenMode, "fullscreen") ||
		strings.EqualFold(app.OpenMode, "fullscreen_webview"))
	res := &tg.WebViewResultURL{
		Fullsize:   isFullscreen,
		Fullscreen: isFullscreen,
		URL:        g.resolveMiniAppLaunchURL(app),
	}
	if withQueryID {
		res.SetQueryID(randomQueryID())
	}
	return res
}

func (g *Gateway) handleMiniAppsRPC(r *reqCtx, id uint32) (bin.Encoder, bool, error) {
	switch id {
	case tg.MessagesGetAttachMenuBotsRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesGetAttachMenuBotsRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		apps := g.visibleMiniAppsForUser(r.ctx, me)
		hash := computeAttachMenuBotsHash(apps)
		if req.Hash != 0 && req.Hash == hash {
			return &tg.AttachMenuBotsNotModified{}, true, nil
		}
		dcID := g.sessionDC(r)
		bots := make([]tg.AttachMenuBot, 0, len(apps))
		users := make([]tg.UserClass, 0, len(apps))
		for _, app := range apps {
			if !app.ShowInSideMenu && !app.ShowInAttachMenu {
				continue
			}
			bots = append(bots, g.buildAttachMenuBot(app, dcID))
			users = append(users, g.buildMiniAppBotUser(r.ctx, app))
		}
		return &tg.AttachMenuBots{
			Hash:  hash,
			Bots:  bots,
			Users: users,
		}, true, nil

	case tg.MessagesGetAttachMenuBotRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_mini_apps") {
			return nil, true, tgerr.New(403, "MINI_APPS_DISABLED_BY_ADMIN")
		}
		var req tg.MessagesGetAttachMenuBotRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		app, ok := g.resolveMiniAppFromInputUser(r.ctx, me, req.Bot)
		if !ok {
			return nil, true, tgerr.New(400, "BOT_INVALID")
		}
		dcID := g.sessionDC(r)
		return &tg.AttachMenuBotsBot{
			Bot:   g.buildAttachMenuBot(*app, dcID),
			Users: []tg.UserClass{g.buildMiniAppBotUser(r.ctx, *app)},
		}, true, nil

	case tg.MessagesRequestSimpleWebViewRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_mini_apps") {
			return nil, true, tgerr.New(403, "MINI_APPS_DISABLED_BY_ADMIN")
		}
		var req tg.MessagesRequestSimpleWebViewRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		app, ok := g.resolveMiniAppFromInputUser(r.ctx, me, req.Bot)
		if !ok {
			if rawURL, hasURL := req.GetURL(); hasURL && strings.TrimSpace(rawURL) != "" {
				for _, cand := range g.visibleMiniAppsForUser(r.ctx, me) {
					if strings.EqualFold(cand.URL, strings.TrimSpace(rawURL)) {
						cp := cand
						app = &cp
						ok = true
						break
					}
				}
			}
		}
		if !ok || app == nil {
			return nil, true, tgerr.New(400, "BOT_INVALID")
		}
		return g.buildWebViewResult(app, false), true, nil

	case tg.MessagesRequestWebViewRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_mini_apps") {
			return nil, true, tgerr.New(403, "MINI_APPS_DISABLED_BY_ADMIN")
		}
		var req tg.MessagesRequestWebViewRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		app, ok := g.resolveMiniAppFromInputUser(r.ctx, me, req.Bot)
		if !ok || app == nil {
			return nil, true, tgerr.New(400, "BOT_INVALID")
		}
		return g.buildWebViewResult(app, true), true, nil

	case tg.MessagesRequestMainWebViewRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_mini_apps") {
			return nil, true, tgerr.New(403, "MINI_APPS_DISABLED_BY_ADMIN")
		}
		var req tg.MessagesRequestMainWebViewRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		app, ok := g.resolveMiniAppFromInputUser(r.ctx, me, req.Bot)
		if !ok || app == nil {
			return nil, true, tgerr.New(400, "BOT_INVALID")
		}
		return g.buildWebViewResult(app, false), true, nil

	case tg.MessagesRequestAppWebViewRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_mini_apps") {
			return nil, true, tgerr.New(403, "MINI_APPS_DISABLED_BY_ADMIN")
		}
		var req tg.MessagesRequestAppWebViewRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		app, ok := g.resolveMiniAppFromInputBotApp(r.ctx, me, req.App)
		if !ok || app == nil {
			return nil, true, tgerr.New(400, "BOT_APP_INVALID")
		}
		return g.buildWebViewResult(app, false), true, nil

	case tg.MessagesToggleBotInAttachMenuRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_mini_apps") {
			return nil, true, tgerr.New(403, "MINI_APPS_DISABLED_BY_ADMIN")
		}
		var req tg.MessagesToggleBotInAttachMenuRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		return &tg.BoolTrue{}, true, nil

	case tg.MessagesGetBotAppRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_mini_apps") {
			return nil, true, tgerr.New(403, "MINI_APPS_DISABLED_BY_ADMIN")
		}
		var req tg.MessagesGetBotAppRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		app, ok := g.resolveMiniAppFromInputBotApp(r.ctx, me, req.App)
		if !ok || app == nil {
			return nil, true, tgerr.New(400, "BOT_APP_INVALID")
		}
		botApp := &tg.BotApp{
			ID:          app.ID,
			AccessHash:  g.idMap.AccessHash("bot_app", app.ID),
			ShortName:   app.ShortName,
			Title:       app.Title,
			Description: app.Description,
			Photo:       &tg.PhotoEmpty{},
			Hash:        computeAttachMenuBotsHash([]models.MiniApp{*app}),
		}
		return &tg.MessagesBotApp{
			Inactive: false,
			App:      botApp,
		}, true, nil

	case tg.BotsGetPopularAppBotsRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.BotsGetPopularAppBotsRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		apps := g.visibleMiniAppsForUser(r.ctx, me)
		users := make([]tg.UserClass, 0, len(apps))
		for _, app := range apps {
			users = append(users, g.buildMiniAppBotUser(r.ctx, app))
		}
		return &tg.BotsPopularAppBots{Users: users}, true, nil
	}
	return nil, false, nil
}
