package store

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"fadianbao/server/internal/models"

	"github.com/jackc/pgx/v5"
)

func defaultSeedMiniApp() *models.MiniApp {
	now := time.Now().UTC()
	return &models.MiniApp{
		ID:               1,
		Slug:             "xwl1287",
		Title:            "应用中心",
		ShortName:        "应用中心",
		BotUsername:      "xwl1287_app_bot",
		URL:              "https://xwl1287.com",
		IconEmoji:        "🚀",
		IconSVG:          "",
		Description:      "发电报官方应用中心",
		Enabled:          true,
		ShowInSideMenu:   true,
		ShowInAttachMenu: true,
		OpenMode:         "inline_webview",
		Visibility:       "all",
		SortOrder:        10,
		UseCompatProxy:   true,
		AllowInsecureSSL: false,
		CreatedAt:        now,
		UpdatedAt:        now,
	}
}

func defaultSystemServiceUser() *models.User {
	return &models.User{
		ID:             0,
		UID:            models.SystemServiceUID,
		Username:       models.SystemServiceUsername,
		Phone:          "",
		Nickname:       models.SystemServiceNickname,
		Bio:            "发电报官方系统安全与服务通知账号",
		PasswordHash:   "!system_no_login!",
		Role:           models.RoleSystem,
		Status:         "active",
		OnlinePrivacy:  "nobody",
		UsernameLocked: true,
		CreatedAt:      time.Now().UTC(),
	}
}

func normalizeMiniAppDefaults(app *models.MiniApp) {
	app.Slug = strings.TrimSpace(app.Slug)
	app.Title = strings.TrimSpace(app.Title)
	app.ShortName = strings.TrimSpace(app.ShortName)
	if app.ShortName == "" {
		app.ShortName = app.Title
	}
	app.BotUsername = strings.TrimPrefix(strings.TrimSpace(app.BotUsername), "@")
	app.URL = strings.TrimSpace(app.URL)
	app.IconEmoji = strings.TrimSpace(app.IconEmoji)
	if app.IconEmoji == "" {
		app.IconEmoji = "🚀"
	}
	app.IconSVG = strings.TrimSpace(app.IconSVG)
	app.Description = strings.TrimSpace(app.Description)
	switch strings.ToLower(strings.TrimSpace(app.OpenMode)) {
	case "fullscreen_webview", "external_browser", "inline_webview":
		app.OpenMode = strings.ToLower(strings.TrimSpace(app.OpenMode))
	default:
		app.OpenMode = "inline_webview"
	}
	switch strings.ToLower(strings.TrimSpace(app.Visibility)) {
	case "admin_only":
		app.Visibility = "admin_only"
	default:
		app.Visibility = "all"
	}
	if app.SortOrder == 0 {
		app.SortOrder = 10
	}
}

// ============================================================================
// MemoryStore v4.2 Implementations (Mini Apps & Push Device Tokens)
// ============================================================================

func (m *MemoryStore) ensureSeedMiniAppsLocked() {
	if m.miniApps == nil {
		m.miniApps = make(map[int64]*models.MiniApp)
		seed := defaultSeedMiniApp()
		m.miniApps[seed.ID] = seed
		if m.nextMiniAppID < 2 {
			m.nextMiniAppID = 2
		}
	}
}

func (m *MemoryStore) ListMiniApps(_ context.Context, includeDisabled bool) ([]models.MiniApp, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]models.MiniApp, 0, len(m.miniApps))
	for _, app := range m.miniApps {
		if app == nil {
			continue
		}
		if !includeDisabled && !app.Enabled {
			continue
		}
		out = append(out, *app)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].SortOrder != out[j].SortOrder {
			return out[i].SortOrder < out[j].SortOrder
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

func (m *MemoryStore) GetMiniAppByID(_ context.Context, id int64) (*models.MiniApp, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	app, ok := m.miniApps[id]
	if !ok || app == nil {
		return nil, ErrNotFound
	}
	cp := *app
	return &cp, nil
}

func (m *MemoryStore) GetMiniAppBySlug(_ context.Context, slug string) (*models.MiniApp, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	want := strings.ToLower(strings.TrimSpace(slug))
	for _, app := range m.miniApps {
		if app != nil && strings.ToLower(app.Slug) == want {
			cp := *app
			return &cp, nil
		}
	}
	return nil, ErrNotFound
}

func (m *MemoryStore) GetMiniAppByBotUsername(_ context.Context, botUsername string) (*models.MiniApp, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	want := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(botUsername), "@"))
	for _, app := range m.miniApps {
		if app != nil && strings.ToLower(app.BotUsername) == want {
			cp := *app
			return &cp, nil
		}
	}
	return nil, ErrNotFound
}

func (m *MemoryStore) CreateMiniApp(_ context.Context, app *models.MiniApp) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensureSeedMiniAppsLocked()
	normalizeMiniAppDefaults(app)
	lowSlug := strings.ToLower(app.Slug)
	lowBot := strings.ToLower(app.BotUsername)
	for _, ex := range m.miniApps {
		if ex == nil {
			continue
		}
		if strings.ToLower(ex.Slug) == lowSlug || strings.ToLower(ex.BotUsername) == lowBot {
			return ErrConflict
		}
	}
	now := time.Now().UTC()
	if m.nextMiniAppID <= 0 {
		m.nextMiniAppID = 2
	}
	app.ID = m.nextMiniAppID
	m.nextMiniAppID++
	app.CreatedAt = now
	app.UpdatedAt = now
	cp := *app
	m.miniApps[app.ID] = &cp
	return nil
}

func (m *MemoryStore) UpdateMiniApp(_ context.Context, app *models.MiniApp) (*models.MiniApp, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.miniApps[app.ID]
	if !ok || cur == nil {
		return nil, ErrNotFound
	}
	normalizeMiniAppDefaults(app)
	lowSlug := strings.ToLower(app.Slug)
	lowBot := strings.ToLower(app.BotUsername)
	for id, ex := range m.miniApps {
		if id == app.ID || ex == nil {
			continue
		}
		if strings.ToLower(ex.Slug) == lowSlug || strings.ToLower(ex.BotUsername) == lowBot {
			return nil, ErrConflict
		}
	}
	app.CreatedAt = cur.CreatedAt
	app.UpdatedAt = time.Now().UTC()
	cp := *app
	m.miniApps[app.ID] = &cp
	out := cp
	return &out, nil
}

func (m *MemoryStore) DeleteMiniApp(_ context.Context, id int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.miniApps[id]; !ok {
		return ErrNotFound
	}
	delete(m.miniApps, id)
	return nil
}

func pushTokenKey(uid string, tokenType int, token string) string {
	return fmt.Sprintf("%s:%d:%s", uid, tokenType, token)
}

func (m *MemoryStore) UpsertPushDeviceToken(_ context.Context, tok *models.PushDeviceToken) error {
	if tok == nil || strings.TrimSpace(tok.UID) == "" || strings.TrimSpace(tok.Token) == "" {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.pushTokens == nil {
		m.pushTokens = make(map[string]*models.PushDeviceToken)
	}
	k := pushTokenKey(tok.UID, tok.TokenType, tok.Token)
	now := time.Now().UTC()
	if ex, ok := m.pushTokens[k]; ok && ex != nil {
		ex.AppSandbox = tok.AppSandbox
		if len(tok.Secret) > 0 {
			ex.Secret = append([]byte(nil), tok.Secret...)
		}
		if tok.DeviceModel != "" {
			ex.DeviceModel = tok.DeviceModel
		}
		if tok.SystemVersion != "" {
			ex.SystemVersion = tok.SystemVersion
		}
		ex.UpdatedAt = now
		tok.ID = ex.ID
		tok.UpdatedAt = now
		return nil
	}
	m.nextPushTokenID++
	cp := *tok
	cp.ID = m.nextPushTokenID
	if len(tok.Secret) > 0 {
		cp.Secret = append([]byte(nil), tok.Secret...)
	}
	cp.UpdatedAt = now
	m.pushTokens[k] = &cp
	tok.ID = cp.ID
	tok.UpdatedAt = now
	return nil
}

func (m *MemoryStore) DeletePushDeviceToken(_ context.Context, uid string, tokenType int, token string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.pushTokens == nil {
		return nil
	}
	delete(m.pushTokens, pushTokenKey(uid, tokenType, token))
	return nil
}

func (m *MemoryStore) ListPushDeviceTokens(_ context.Context, uid string) ([]models.PushDeviceToken, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]models.PushDeviceToken, 0)
	for _, tok := range m.pushTokens {
		if tok != nil && tok.UID == uid {
			cp := *tok
			if len(tok.Secret) > 0 {
				cp.Secret = append([]byte(nil), tok.Secret...)
			}
			out = append(out, cp)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UpdatedAt.After(out[j].UpdatedAt) })
	return out, nil
}

// ============================================================================
// PostgresStore v4.2 Implementations (Mini Apps & Push Device Tokens)
// ============================================================================

func (s *PostgresStore) ListMiniApps(ctx context.Context, includeDisabled bool) ([]models.MiniApp, error) {
	q := `
		SELECT id, slug, title, short_name, bot_username, url,
		       COALESCE(icon_emoji, '🚀'), COALESCE(icon_svg, ''), COALESCE(description, ''),
		       enabled, show_in_side_menu, show_in_attach_menu,
		       COALESCE(open_mode, 'inline_webview'), COALESCE(visibility, 'all'),
		       sort_order, COALESCE(use_compat_proxy, TRUE), COALESCE(allow_insecure_ssl, FALSE),
		       created_at, updated_at
		FROM mini_apps`
	if !includeDisabled {
		q += ` WHERE enabled = TRUE`
	}
	q += ` ORDER BY sort_order ASC, id ASC`
	rows, err := s.pool.Query(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]models.MiniApp, 0)
	for rows.Next() {
		var a models.MiniApp
		if err := rows.Scan(
			&a.ID, &a.Slug, &a.Title, &a.ShortName, &a.BotUsername, &a.URL,
			&a.IconEmoji, &a.IconSVG, &a.Description,
			&a.Enabled, &a.ShowInSideMenu, &a.ShowInAttachMenu,
			&a.OpenMode, &a.Visibility,
			&a.SortOrder, &a.UseCompatProxy, &a.AllowInsecureSSL,
			&a.CreatedAt, &a.UpdatedAt,
		); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *PostgresStore) scanSingleMiniApp(ctx context.Context, whereSQL string, arg any) (*models.MiniApp, error) {
	var a models.MiniApp
	err := s.pool.QueryRow(ctx, `
		SELECT id, slug, title, short_name, bot_username, url,
		       COALESCE(icon_emoji, '🚀'), COALESCE(icon_svg, ''), COALESCE(description, ''),
		       enabled, show_in_side_menu, show_in_attach_menu,
		       COALESCE(open_mode, 'inline_webview'), COALESCE(visibility, 'all'),
		       sort_order, COALESCE(use_compat_proxy, TRUE), COALESCE(allow_insecure_ssl, FALSE),
		       created_at, updated_at
		FROM mini_apps
		WHERE `+whereSQL+`
		LIMIT 1
	`, arg).Scan(
		&a.ID, &a.Slug, &a.Title, &a.ShortName, &a.BotUsername, &a.URL,
		&a.IconEmoji, &a.IconSVG, &a.Description,
		&a.Enabled, &a.ShowInSideMenu, &a.ShowInAttachMenu,
		&a.OpenMode, &a.Visibility,
		&a.SortOrder, &a.UseCompatProxy, &a.AllowInsecureSSL,
		&a.CreatedAt, &a.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &a, err
}

func (s *PostgresStore) GetMiniAppByID(ctx context.Context, id int64) (*models.MiniApp, error) {
	return s.scanSingleMiniApp(ctx, "id = $1", id)
}

func (s *PostgresStore) GetMiniAppBySlug(ctx context.Context, slug string) (*models.MiniApp, error) {
	return s.scanSingleMiniApp(ctx, "LOWER(slug) = LOWER($1)", strings.TrimSpace(slug))
}

func (s *PostgresStore) GetMiniAppByBotUsername(ctx context.Context, botUsername string) (*models.MiniApp, error) {
	return s.scanSingleMiniApp(ctx, "LOWER(bot_username) = LOWER($1)", strings.TrimPrefix(strings.TrimSpace(botUsername), "@"))
}

func (s *PostgresStore) CreateMiniApp(ctx context.Context, app *models.MiniApp) error {
	normalizeMiniAppDefaults(app)
	err := s.pool.QueryRow(ctx, `
		INSERT INTO mini_apps (
			slug, title, short_name, bot_username, url, icon_emoji, icon_svg, description,
			enabled, show_in_side_menu, show_in_attach_menu, open_mode, visibility, sort_order,
			use_compat_proxy, allow_insecure_ssl
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16)
		RETURNING id, created_at, updated_at
	`, app.Slug, app.Title, app.ShortName, app.BotUsername, app.URL, app.IconEmoji, app.IconSVG, app.Description,
		app.Enabled, app.ShowInSideMenu, app.ShowInAttachMenu, app.OpenMode, app.Visibility, app.SortOrder,
		app.UseCompatProxy, app.AllowInsecureSSL,
	).Scan(&app.ID, &app.CreatedAt, &app.UpdatedAt)
	if isUniqueViolation(err) {
		return ErrConflict
	}
	return err
}

func (s *PostgresStore) UpdateMiniApp(ctx context.Context, app *models.MiniApp) (*models.MiniApp, error) {
	normalizeMiniAppDefaults(app)
	var out models.MiniApp
	err := s.pool.QueryRow(ctx, `
		UPDATE mini_apps
		SET slug = $2, title = $3, short_name = $4, bot_username = $5, url = $6,
		    icon_emoji = $7, icon_svg = $8, description = $9,
		    enabled = $10, show_in_side_menu = $11, show_in_attach_menu = $12,
		    open_mode = $13, visibility = $14, sort_order = $15,
		    use_compat_proxy = $16, allow_insecure_ssl = $17, updated_at = NOW()
		WHERE id = $1
		RETURNING id, slug, title, short_name, bot_username, url,
		          icon_emoji, icon_svg, description,
		          enabled, show_in_side_menu, show_in_attach_menu,
		          open_mode, visibility, sort_order, use_compat_proxy, allow_insecure_ssl,
		          created_at, updated_at
	`, app.ID, app.Slug, app.Title, app.ShortName, app.BotUsername, app.URL,
		app.IconEmoji, app.IconSVG, app.Description,
		app.Enabled, app.ShowInSideMenu, app.ShowInAttachMenu,
		app.OpenMode, app.Visibility, app.SortOrder,
		app.UseCompatProxy, app.AllowInsecureSSL,
	).Scan(
		&out.ID, &out.Slug, &out.Title, &out.ShortName, &out.BotUsername, &out.URL,
		&out.IconEmoji, &out.IconSVG, &out.Description,
		&out.Enabled, &out.ShowInSideMenu, &out.ShowInAttachMenu,
		&out.OpenMode, &out.Visibility, &out.SortOrder, &out.UseCompatProxy, &out.AllowInsecureSSL,
		&out.CreatedAt, &out.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if isUniqueViolation(err) {
		return nil, ErrConflict
	}
	return &out, err
}

func (s *PostgresStore) DeleteMiniApp(ctx context.Context, id int64) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM mini_apps WHERE id = $1`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *PostgresStore) UpsertPushDeviceToken(ctx context.Context, tok *models.PushDeviceToken) error {
	if tok == nil || strings.TrimSpace(tok.UID) == "" || strings.TrimSpace(tok.Token) == "" {
		return nil
	}
	return s.pool.QueryRow(ctx, `
		INSERT INTO push_device_tokens (uid, token_type, token, app_sandbox, secret, device_model, system_version, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, NOW())
		ON CONFLICT (uid, token_type, token) DO UPDATE SET
			app_sandbox = EXCLUDED.app_sandbox,
			secret = COALESCE(EXCLUDED.secret, push_device_tokens.secret),
			device_model = CASE WHEN EXCLUDED.device_model <> '' THEN EXCLUDED.device_model ELSE push_device_tokens.device_model END,
			system_version = CASE WHEN EXCLUDED.system_version <> '' THEN EXCLUDED.system_version ELSE push_device_tokens.system_version END,
			updated_at = NOW()
		RETURNING id, updated_at
	`, tok.UID, tok.TokenType, tok.Token, tok.AppSandbox, tok.Secret, tok.DeviceModel, tok.SystemVersion).
		Scan(&tok.ID, &tok.UpdatedAt)
}

func (s *PostgresStore) DeletePushDeviceToken(ctx context.Context, uid string, tokenType int, token string) error {
	_, err := s.pool.Exec(ctx, `
		DELETE FROM push_device_tokens
		WHERE uid = $1 AND token_type = $2 AND token = $3
	`, uid, tokenType, token)
	return err
}

func (s *PostgresStore) ListPushDeviceTokens(ctx context.Context, uid string) ([]models.PushDeviceToken, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, uid, token_type, token, app_sandbox, secret, COALESCE(device_model, ''), COALESCE(system_version, ''), updated_at
		FROM push_device_tokens
		WHERE uid = $1
		ORDER BY updated_at DESC
	`, uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]models.PushDeviceToken, 0)
	for rows.Next() {
		var t models.PushDeviceToken
		if err := rows.Scan(&t.ID, &t.UID, &t.TokenType, &t.Token, &t.AppSandbox, &t.Secret, &t.DeviceModel, &t.SystemVersion, &t.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}
