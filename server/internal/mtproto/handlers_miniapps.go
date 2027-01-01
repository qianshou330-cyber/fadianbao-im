package mtproto

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"fadianbao/server/internal/api"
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

func (g *Gateway) buildSignedWebViewResult(ctx context.Context, me *models.User, app *models.MiniApp, withQueryID bool, startParam, platform string) *tg.WebViewResultURL {
	res := g.buildWebViewResult(app, withQueryID)
	baseURL := res.URL
	if me != nil && app != nil && baseURL != "" {
		tgUserID := g.idMap.UserID(ctx, g.store, me.UID)
		if tgUserID <= 0 {
			tgUserID = models.ComputeUserFdbID(me)
		}
		if tgUserID <= 0 {
			tgUserID = models.DeterministicUserTGIDFallback(me.UID)
		}
		firstName := strings.TrimSpace(me.Nickname)
		if firstName == "" {
			firstName = strings.TrimSpace(me.Username)
		}
		plat := strings.TrimSpace(platform)
		if plat == "" {
			plat = "tdesktop"
		}
		var queryID int64
		if withQueryID {
			queryID = res.QueryID
		}
		if initData, ok := api.BuildMiniAppInitData(g.cfg, api.MiniAppInitDataParams{
			AppID:        app.ID,
			TGUserID:     tgUserID,
			FirstName:    firstName,
			Username:     me.Username,
			LanguageCode: "zh-hans",
			QueryID:      queryID,
			StartParam:   startParam,
			Platform:     plat,
		}); ok {
			res.URL = api.AppendMiniAppWebAppDataFragment(baseURL, initData, plat)
		}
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
		sp, _ := req.GetStartParam()
		if api.HasMiniAppControlChars(sp) {
			return nil, true, tgerr.New(400, "START_PARAM_INVALID")
		}
		return g.buildSignedWebViewResult(r.ctx, me, app, false, sp, req.Platform), true, nil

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
		sp, _ := req.GetStartParam()
		if api.HasMiniAppControlChars(sp) {
			return nil, true, tgerr.New(400, "START_PARAM_INVALID")
		}
		return g.buildSignedWebViewResult(r.ctx, me, app, true, sp, req.Platform), true, nil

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
		sp, _ := req.GetStartParam()
		if api.HasMiniAppControlChars(sp) {
			return nil, true, tgerr.New(400, "START_PARAM_INVALID")
		}
		return g.buildSignedWebViewResult(r.ctx, me, app, false, sp, req.Platform), true, nil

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
		sp, _ := req.GetStartParam()
		if api.HasMiniAppControlChars(sp) {
			return nil, true, tgerr.New(400, "START_PARAM_INVALID")
		}
		return g.buildSignedWebViewResult(r.ctx, me, app, false, sp, req.Platform), true, nil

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

	case tg.BotsGetPreviewMediasRequestTypeID:
		if _, err := g.requireAuth(r); err != nil {
			return nil, true, err
		}
		var req tg.BotsGetPreviewMediasRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		return &tg.BotPreviewMediaVector{}, true, nil

	case tg.BotsInvokeWebViewCustomMethodRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_mini_apps") {
			return nil, true, tgerr.New(403, "MINI_APPS_DISABLED_BY_ADMIN")
		}
		var req tg.BotsInvokeWebViewCustomMethodRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		app, ok := g.resolveMiniAppFromInputUser(r.ctx, me, req.Bot)
		if !ok || app == nil {
			return nil, true, tgerr.New(400, "BOT_INVALID")
		}
		res, code, errCode := api.ExecuteMiniAppCloudStorageMethod(
			r.ctx, g.store, me.UID, app.ID, req.CustomMethod, []byte(req.Params.Data),
		)
		if errCode != "" {
			if errCode == "INVALID_PARAMETERS" {
				errCode = "DATA_JSON_INVALID"
			}
			return nil, true, tgerr.New(code, errCode)
		}
		encoded, mErr := json.Marshal(res)
		if mErr != nil {
			return nil, true, tgerr.New(500, "STORAGE_ERROR")
		}
		return &tg.DataJSON{Data: string(encoded)}, true, nil

	case tg.MessagesSendWebViewDataRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_mini_apps") {
			return nil, true, tgerr.New(403, "MINI_APPS_DISABLED_BY_ADMIN")
		}
		var req tg.MessagesSendWebViewDataRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		app, ok := g.resolveMiniAppFromInputUser(r.ctx, me, req.Bot)
		if !ok || app == nil {
			return nil, true, tgerr.New(400, "BOT_INVALID")
		}
		if len(req.Data) > 4096 {
			return nil, true, tgerr.New(400, "DATA_INVALID")
		}
		if len(req.ButtonText) > 256 {
			return nil, true, tgerr.New(400, "BUTTON_TEXT_INVALID")
		}
		upd, sendErr := g.doWithRandomID(r.ctx, me.UID, req.RandomID, func() (tg.UpdatesClass, error) {
			recBytes, _ := json.Marshal(map[string]any{
				"app_id":      app.ID,
				"user_uid":    me.UID,
				"button_text": req.ButtonText,
				"data":        req.Data,
				"received_at": time.Now().UTC().Format(time.RFC3339),
			})
			_ = g.store.SetSystemKV(r.ctx, fmt.Sprintf("miniapp_wvdata:%s:%d", me.UID, app.ID), string(recBytes))
			return &tg.Updates{Date: int(time.Now().Unix())}, nil
		})
		return upd, true, sendErr

	case tg.MessagesGetBotCallbackAnswerRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesGetBotCallbackAnswerRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if len(req.Data) > 256 {
			return nil, true, tgerr.New(400, "DATA_INVALID")
		}
		rp, err := g.resolveInputPeer(r.ctx, me, req.Peer)
		if err != nil {
			return nil, true, err
		}
		if !g.canAccessChannel(r.ctx, me.UID, rp.ChannelKey, rp.ChannelType) {
			return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
		}
		goMsgID := g.idMap.ResolveGoMsgID(req.MsgID)
		if goMsgID == "" {
			return nil, true, tgerr.New(400, "MESSAGE_ID_INVALID")
		}
		orig, err := g.store.GetAuditMessage(r.ctx, goMsgID)
		if err != nil || orig == nil || orig.IsRecalled || orig.ChannelID != rp.ChannelKey || orig.ChannelType != rp.ChannelType {
			return nil, true, tgerr.New(400, "MESSAGE_ID_INVALID")
		}
		ans := &tg.MessagesBotCallbackAnswer{CacheTime: 0}
		dataStr := strings.TrimSpace(string(req.Data))
		switch {
		case strings.HasPrefix(dataStr, "miniapp:"):
			if !g.isFeatureAllowed(r.ctx, me, "allow_mini_apps") {
				return nil, true, tgerr.New(403, "MINI_APPS_DISABLED_BY_ADMIN")
			}
			ref := strings.TrimSpace(strings.TrimPrefix(dataStr, "miniapp:"))
			var app *models.MiniApp
			if appID, pErr := strconv.ParseInt(ref, 10, 64); pErr == nil && appID > 0 {
				cand, gErr := g.store.GetMiniAppByID(r.ctx, appID)
				if gErr == nil && cand != nil && cand.Enabled &&
					(!strings.EqualFold(cand.Visibility, "admin_only") || models.IsAdminRole(me.Role)) {
					app = cand
				}
			} else if ref != "" {
				if cand, gErr := g.store.GetMiniAppBySlug(r.ctx, ref); gErr == nil && cand != nil && cand.Enabled &&
					(!strings.EqualFold(cand.Visibility, "admin_only") || models.IsAdminRole(me.Role)) {
					app = cand
				}
			}
			if app == nil {
				return nil, true, tgerr.New(400, "BOT_INVALID")
			}
			wv := g.buildSignedWebViewResult(r.ctx, me, app, false, "", "tdesktop")
			if wv.URL != "" {
				ans.SetHasURL(true)
				ans.SetURL(wv.URL)
			}
		case strings.HasPrefix(dataStr, "url:"):
			if !g.isFeatureAllowed(r.ctx, me, "allow_mini_apps") {
				return nil, true, tgerr.New(403, "MINI_APPS_DISABLED_BY_ADMIN")
			}
			targetRaw := strings.TrimSpace(strings.TrimPrefix(dataStr, "url:"))
			parsed, uErr := url.Parse(targetRaw)
			if uErr != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Hostname() == "" || parsed.User != nil {
				return nil, true, tgerr.New(400, "URL_INVALID")
			}
			ans.SetHasURL(true)
			ans.SetURL(parsed.String())
		}
		return ans, true, nil

	case tg.MessagesProlongWebViewRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_mini_apps") {
			return nil, true, tgerr.New(403, "MINI_APPS_DISABLED_BY_ADMIN")
		}
		var req tg.MessagesProlongWebViewRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if req.QueryID == 0 {
			return nil, true, tgerr.New(400, "QUERY_ID_INVALID")
		}
		app, ok := g.resolveMiniAppFromInputUser(r.ctx, me, req.Bot)
		if !ok || app == nil {
			return nil, true, tgerr.New(400, "BOT_INVALID")
		}
		return &tg.BoolTrue{}, true, nil

	case tg.BotsCanSendMessageRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.BotsCanSendMessageRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_mini_apps") {
			return &tg.BoolFalse{}, true, nil
		}
		app, ok := g.resolveMiniAppFromInputUser(r.ctx, me, req.Bot)
		if !ok || app == nil {
			return nil, true, tgerr.New(400, "BOT_INVALID")
		}
		if v, kvErr := g.store.GetSystemKV(r.ctx, fmt.Sprintf("miniapp_write_access:%s:%d", me.UID, app.ID)); kvErr == nil && v == "1" {
			return &tg.BoolTrue{}, true, nil
		}
		return &tg.BoolFalse{}, true, nil

	case tg.BotsAllowSendMessageRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_mini_apps") {
			return nil, true, tgerr.New(403, "MINI_APPS_DISABLED_BY_ADMIN")
		}
		var req tg.BotsAllowSendMessageRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		app, ok := g.resolveMiniAppFromInputUser(r.ctx, me, req.Bot)
		if !ok || app == nil {
			return nil, true, tgerr.New(400, "BOT_INVALID")
		}
		_ = g.store.SetSystemKV(r.ctx, fmt.Sprintf("miniapp_write_access:%s:%d", me.UID, app.ID), "1")
		return &tg.Updates{Date: int(time.Now().Unix())}, true, nil

	case tg.BotsCheckDownloadFileParamsRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.BotsCheckDownloadFileParamsRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_mini_apps") ||
			!g.isFeatureAllowed(r.ctx, me, "allow_media_download") ||
			g.isGlobalProtectContentActiveForViewer(r.ctx, me.UID) {
			return &tg.BoolFalse{}, true, nil
		}
		app, ok := g.resolveMiniAppFromInputUser(r.ctx, me, req.Bot)
		if !ok || app == nil {
			return nil, true, tgerr.New(400, "BOT_INVALID")
		}
		if api.HasMiniAppControlChars(req.FileName) || api.HasMiniAppControlChars(req.URL) {
			return &tg.BoolFalse{}, true, nil
		}
		fname := strings.TrimSpace(req.FileName)
		if fname == "" || fname == "." || fname == ".." || len(fname) > 255 || strings.Contains(fname, "..") ||
			strings.ContainsAny(fname, `/\`) {
			return &tg.BoolFalse{}, true, nil
		}
		parsed, uErr := url.Parse(strings.TrimSpace(req.URL))
		if uErr != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Hostname() == "" || parsed.User != nil {
			return &tg.BoolFalse{}, true, nil
		}
		return &tg.BoolTrue{}, true, nil
	}
	return nil, false, nil
}
