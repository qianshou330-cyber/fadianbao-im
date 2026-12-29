package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"fadianbao/server/internal/models"
	"fadianbao/server/migrations"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

const defaultSettingsCacheTTL = 5 * time.Second
const defaultStoryOwnersCacheTTL = 3 * time.Second

type PostgresStore struct {
	pool             *pgxpool.Pool
	settingsMu       sync.RWMutex
	settingsCached   models.SystemSettings
	settingsCachedAt time.Time
	settingsCacheTTL time.Duration
	settingsCacheHit bool
	settingsLoader   func(ctx context.Context) (models.SystemSettings, error) // optional test seam

	storyOwnersMu  sync.RWMutex
	storyOwnersSet map[string]struct{}
	storyOwnersAt  time.Time
}

func (s *PostgresStore) invalidateActiveStoryOwnersCache() {
	if s == nil {
		return
	}
	s.storyOwnersMu.Lock()
	s.storyOwnersSet = nil
	s.storyOwnersAt = time.Time{}
	s.storyOwnersMu.Unlock()
}

func deepCopySystemSettings(in models.SystemSettings) models.SystemSettings {
	out := in
	if len(in.MediaCDNURLs) > 0 {
		out.MediaCDNURLs = append([]string(nil), in.MediaCDNURLs...)
	} else if in.MediaCDNURLs != nil {
		out.MediaCDNURLs = []string{}
	}
	effSN := models.EffectiveEnableScreenshotNotify(in)
	out.EnableScreenshotNotify = &effSN
	out.Features.EnableScreenshotNotify = effSN
	effDirectOSS := models.EffectiveDirectOSSUploadEnabled(in)
	out.DirectOSSUploadEnabled = &effDirectOSS
	effAIFallback := models.EffectiveAIFallbackToTranslate(in)
	out.AIFallbackToTranslate = &effAIFallback
	out.AIDailyLimit = models.EffectiveAIDailyLimit(in)
	out.AIRPMLimit = models.EffectiveAIRPMLimit(in)
	out.AIAPIKeyConfigured = strings.TrimSpace(in.AIAPIKey) != ""
	return out
}

func (s *PostgresStore) invalidateSettingsCache() {
	if s == nil {
		return
	}
	s.settingsMu.Lock()
	s.settingsCacheHit = false
	s.settingsCachedAt = time.Time{}
	s.settingsMu.Unlock()
}

func NewPostgresStore(ctx context.Context, databaseURL string) (*PostgresStore, error) {
	cfg, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, err
	}
	if cfg.MaxConns < 50 {
		cfg.MaxConns = 50
	}
	if cfg.MinConns < 5 {
		cfg.MinConns = 5
	}
	cfg.MaxConnLifetime = 30 * time.Minute
	cfg.MaxConnIdleTime = 5 * time.Minute
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return &PostgresStore{
		pool:             pool,
		settingsCacheTTL: defaultSettingsCacheTTL,
	}, nil
}

func (s *PostgresStore) Close() {
	s.pool.Close()
}

func (s *PostgresStore) InitSchema(ctx context.Context) error {
	if _, err := s.pool.Exec(ctx, migrations.InitSQL); err != nil {
		return fmt.Errorf("init schema: %w", err)
	}
	if _, err := s.pool.Exec(ctx, migrations.V2SQL); err != nil {
		return fmt.Errorf("init v2 schema: %w", err)
	}
	if _, err := s.pool.Exec(ctx, migrations.V22SQL); err != nil {
		return fmt.Errorf("init v2.2 schema: %w", err)
	}
	if _, err := s.pool.Exec(ctx, migrations.V30SQL); err != nil {
		return fmt.Errorf("init v3.0 schema: %w", err)
	}
	if _, err := s.pool.Exec(ctx, migrations.V31SQL); err != nil {
		return fmt.Errorf("init v3.1 schema: %w", err)
	}
	if _, err := s.pool.Exec(ctx, migrations.V32SQL); err != nil {
		return fmt.Errorf("init v3.2 schema: %w", err)
	}
	if _, err := s.pool.Exec(ctx, migrations.V33SQL); err != nil {
		return fmt.Errorf("init v3.3 schema: %w", err)
	}
	if _, err := s.pool.Exec(ctx, migrations.V34SQL); err != nil {
		return fmt.Errorf("init v3.4 schema: %w", err)
	}
	if _, err := s.pool.Exec(ctx, `ALTER TABLE app_releases ADD COLUMN IF NOT EXISTS fallback_url TEXT NOT NULL DEFAULT ''`); err != nil {
		return fmt.Errorf("init v3.4.1 schema: %w", err)
	}
	if _, err := s.pool.Exec(ctx, `
		ALTER TABLE users ADD COLUMN IF NOT EXISTS invited_by_uid TEXT NOT NULL DEFAULT '';
		ALTER TABLE users ADD COLUMN IF NOT EXISTS invited_by_code TEXT NOT NULL DEFAULT '';
		CREATE TABLE IF NOT EXISTS mtproto_auth_keys (
			auth_key_id BIGINT PRIMARY KEY,
			auth_key BYTEA NOT NULL,
			perm_auth_key_id BIGINT NOT NULL DEFAULT 0,
			user_uid TEXT NOT NULL DEFAULT '',
			layer INT NOT NULL DEFAULT 236,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		);
		ALTER TABLE mtproto_auth_keys ADD COLUMN IF NOT EXISTS perm_auth_key_id BIGINT NOT NULL DEFAULT 0;
		CREATE INDEX IF NOT EXISTS idx_mtproto_auth_keys_user_uid ON mtproto_auth_keys(user_uid);
		CREATE INDEX IF NOT EXISTS idx_mtproto_auth_keys_perm_id ON mtproto_auth_keys(perm_auth_key_id);
		CREATE TABLE IF NOT EXISTS mtproto_msg_ids (
			tg_msg_id SERIAL PRIMARY KEY,
			message_id TEXT UNIQUE NOT NULL
		);
		SELECT setval(
			pg_get_serial_sequence('mtproto_msg_ids', 'tg_msg_id'),
			GREATEST((SELECT COALESCE(MAX(tg_msg_id), 1000) FROM mtproto_msg_ids), 1000)
		);
		INSERT INTO mtproto_msg_ids (message_id)
		SELECT message_id FROM message_audit_logs
		WHERE message_id NOT IN (SELECT message_id FROM mtproto_msg_ids)
		ORDER BY created_at ASC, message_id ASC
		ON CONFLICT (message_id) DO NOTHING;
		INSERT INTO mtproto_msg_ids (message_id)
		SELECT story_id FROM user_stories
		WHERE story_id NOT IN (SELECT message_id FROM mtproto_msg_ids)
		ORDER BY created_at ASC, story_id ASC
		ON CONFLICT (message_id) DO NOTHING;
		CREATE TABLE IF NOT EXISTS mtproto_file_ids (
			tg_file_id BIGINT PRIMARY KEY,
			file_id TEXT UNIQUE NOT NULL
		);
		CREATE UNIQUE INDEX IF NOT EXISTS idx_users_phone_unique ON users(phone) WHERE phone <> '';
		ALTER TABLE user_sessions ADD COLUMN IF NOT EXISTS system_version TEXT NOT NULL DEFAULT '';
		ALTER TABLE user_sessions ADD COLUMN IF NOT EXISTS app_version TEXT NOT NULL DEFAULT '';
		ALTER TABLE groups ADD COLUMN IF NOT EXISTS default_banned_rights_json TEXT NOT NULL DEFAULT '';
		ALTER TABLE group_members ADD COLUMN IF NOT EXISTS banned_rights_json TEXT NOT NULL DEFAULT '';
		ALTER TABLE group_members ADD COLUMN IF NOT EXISTS banned_until TIMESTAMPTZ;
		ALTER TABLE polls ADD COLUMN IF NOT EXISTS is_quiz BOOLEAN NOT NULL DEFAULT FALSE;
		ALTER TABLE polls ADD COLUMN IF NOT EXISTS correct_option INT NOT NULL DEFAULT -1;
		ALTER TABLE polls ADD COLUMN IF NOT EXISTS solution TEXT NOT NULL DEFAULT '';
		ALTER TABLE polls ADD COLUMN IF NOT EXISTS close_period INT NOT NULL DEFAULT 0;
		ALTER TABLE polls ADD COLUMN IF NOT EXISTS close_date TIMESTAMPTZ;
		ALTER TABLE sticker_packs ADD COLUMN IF NOT EXISTS short_name TEXT NOT NULL DEFAULT '';
		ALTER TABLE sticker_packs ADD COLUMN IF NOT EXISTS is_custom_emoji BOOLEAN NOT NULL DEFAULT FALSE;
		ALTER TABLE folders ADD COLUMN IF NOT EXISTS filter_json TEXT NOT NULL DEFAULT '';
		CREATE TABLE IF NOT EXISTS channel_admin_logs (
			id BIGSERIAL PRIMARY KEY,
			group_id TEXT NOT NULL,
			actor_uid TEXT NOT NULL,
			action TEXT NOT NULL,
			target_uid TEXT NOT NULL DEFAULT '',
			message_id TEXT NOT NULL DEFAULT '',
			prev_value TEXT NOT NULL DEFAULT '',
			new_value TEXT NOT NULL DEFAULT '',
			payload_json TEXT NOT NULL DEFAULT '',
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		);
		CREATE INDEX IF NOT EXISTS idx_channel_admin_logs_group_id ON channel_admin_logs(group_id, id DESC);
	`); err != nil {
		return fmt.Errorf("init v3.4.2/v4.0.6 schema: %w", err)
	}
	if _, err := s.pool.Exec(ctx, migrations.V41SQL); err != nil {
		return fmt.Errorf("init v4.1 schema: %w", err)
	}
	if _, err := s.pool.Exec(ctx, migrations.V42SQL); err != nil {
		return fmt.Errorf("init v4.2 schema: %w", err)
	}
	if _, err := s.pool.Exec(ctx, migrations.V43SQL); err != nil {
		return fmt.Errorf("init v4.3 schema: %w", err)
	}
	if _, err := s.pool.Exec(ctx, migrations.V44TelemetrySQL); err != nil {
		return fmt.Errorf("init v4.4 telemetry schema: %w", err)
	}
	if _, err := s.pool.Exec(ctx, migrations.V44MiniAppSQL); err != nil {
		return fmt.Errorf("init v4.4 miniapp hosting schema: %w", err)
	}
	if _, err := s.pool.Exec(ctx, migrations.V45SessionSecuritySQL); err != nil {
		return fmt.Errorf("init v4.5 session security schema: %w", err)
	}
	if _, err := s.pool.Exec(ctx, migrations.V45ServiceNotificationsSQL); err != nil {
		return fmt.Errorf("init v4.5 service notifications schema: %w", err)
	}
	if _, err := s.pool.Exec(ctx, migrations.V46PtsLogAndInspectorSQL); err != nil {
		return fmt.Errorf("init v4.6 pts_log and inspector schema: %w", err)
	}
	if _, err := s.pool.Exec(ctx, migrations.V462LocalDeletesAndSecuritySQL); err != nil {
		return fmt.Errorf("init v4.6.2 local deletes and security schema: %w", err)
	}
	if _, err := s.pool.Exec(ctx, migrations.V463MediaOSSAndAvatarVideoSQL); err != nil {
		return fmt.Errorf("init v4.6.3 media oss and avatar video schema: %w", err)
	}
	if _, err := s.pool.Exec(ctx, migrations.V464MediaDerivativeSizesSQL); err != nil {
		return fmt.Errorf("init v4.6.4 media derivative sizes schema: %w", err)
	}
	if _, err := s.pool.Exec(ctx, migrations.V465LocalEvictedSQL); err != nil {
		return fmt.Errorf("init v4.6.5 media local evicted schema: %w", err)
	}
	if _, err := s.pool.Exec(ctx, migrations.V467StoriesFullParitySQL); err != nil {
		return fmt.Errorf("init v4.6.7 stories full parity schema: %w", err)
	}
	if _, err := s.pool.Exec(ctx, migrations.V468Round17ScreenshotAndStoryPrefsSQL); err != nil {
		return fmt.Errorf("init v4.6.8 screenshot & story prefs schema: %w", err)
	}
	if _, err := s.pool.Exec(ctx, migrations.V4610Round19IntegrityAndIndexesSQL); err != nil {
		return fmt.Errorf("init v4.6.10 round19 integrity & indexes schema: %w", err)
	}
	if _, err := s.pool.Exec(ctx, migrations.V4612Round21MiniAppDefaultURLAndInlineSQL); err != nil {
		return fmt.Errorf("init v4.6.12 round21 miniapp default url & inline schema: %w", err)
	}
	if _, err := s.pool.Exec(ctx, migrations.V4615Round24TTLIndexesAndCleanupSQL); err != nil {
		return fmt.Errorf("init v4.6.15 round24 ttl, indexes & cleanup schema: %w", err)
	}
	if _, err := s.pool.Exec(ctx, migrations.V4616Round25AuxiliarySessionsSQL); err != nil {
		return fmt.Errorf("init v4.6.16 round25 auxiliary sessions schema: %w", err)
	}
	if _, err := s.pool.Exec(ctx, migrations.V4618Round27ParitySQL); err != nil {
		return fmt.Errorf("init v4.6.18 round27 parity schema: %w", err)
	}
	if _, err := s.pool.Exec(ctx, migrations.V4621Round29BlogParityAndAISQL); err != nil {
		return fmt.Errorf("init v4.6.21 round29 blog parity and ai schema: %w", err)
	}
	if _, err := s.pool.Exec(ctx, migrations.V4622Round30ParityFixesSQL); err != nil {
		return fmt.Errorf("init v4.6.22 round30 parity fixes schema: %w", err)
	}
	defaults := DefaultSettings()
	featBytes, _ := json.Marshal(defaults.Features)
	pairs := map[string]string{
		"registration_mode":              defaults.RegistrationMode,
		"anti_recall_policy":             defaults.AntiRecallPolicy,
		"anti_recall_mode":               defaults.AntiRecallMode,
		"broadcast_policy":               defaults.BroadcastPolicy,
		"admin_bypass_flags":             strconv.FormatBool(defaults.AdminBypassFlags),
		"invite_greeting_template":       defaults.InviteGreetingTemplate,
		"features_json":                  string(featBytes),
		"group_message_retention_days":   strconv.Itoa(defaults.GroupMessageRetentionDays),
		"private_message_retention_days": strconv.Itoa(defaults.PrivateMessageRetentionDays),
		"login_logo_tgs_url":             defaults.LoginLogoTgsURL,
		"voice_call_policy":              defaults.VoiceCallPolicy,
		"story_daily_limit":              strconv.Itoa(defaults.StoryDailyLimit),
		"story_max_video_sec":            strconv.Itoa(defaults.StoryMaxVideoSec),
		"story_archive_retention_days":   strconv.Itoa(defaults.StoryArchiveRetentionDays),
		"story_default_noforwards":       strconv.FormatBool(defaults.StoryDefaultNoForwards),
		"enable_screenshot_notify":       strconv.FormatBool(models.EffectiveEnableScreenshotNotify(defaults)),
		"direct_oss_upload_enabled":      strconv.FormatBool(models.EffectiveDirectOSSUploadEnabled(defaults)),
	}
	for k, v := range pairs {
		_, err := s.pool.Exec(ctx,
			`INSERT INTO system_settings (key, value) VALUES ($1, $2) ON CONFLICT (key) DO NOTHING`, k, v)
		if err != nil {
			return err
		}
	}
	s.invalidateSettingsCache()
	return nil
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

func (s *PostgresStore) CreateUser(ctx context.Context, u *models.User) error {
	if u.OnlinePrivacy == "" {
		u.OnlinePrivacy = "everyone"
	}
	err := s.pool.QueryRow(ctx, `
		INSERT INTO users (uid, username, phone, nickname, avatar_url, bio, online_privacy, password_hash, role, status, invited_by_uid, invited_by_code, username_locked)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
		RETURNING id, created_at
	`, u.UID, u.Username, u.Phone, u.Nickname, u.AvatarURL, u.Bio, u.OnlinePrivacy, u.PasswordHash, u.Role, u.Status, u.InvitedByUID, u.InvitedByCode, u.UsernameLocked).
		Scan(&u.ID, &u.CreatedAt)
	if isUniqueViolation(err) {
		return ErrConflict
	}
	if err == nil {
		models.PopulateUserFdbID(u)
	}
	return err
}

func (s *PostgresStore) GetUserByUsernameOrPhone(ctx context.Context, login string) (*models.User, error) {
	var u models.User
	err := s.pool.QueryRow(ctx, `
		SELECT id, uid, username, phone, nickname, avatar_url, bio, birthday, online_privacy,
		       account_ttl_days, COALESCE(session_ttl_days, 365), default_history_ttl_sec, default_reaction,
		       disabled_reason, last_seen_at, invited_by_uid, invited_by_code, password_hash, role, status, created_at, username_locked, username_changed_at, muted_until, muted_reason, admin_remark
		FROM users
		WHERE LOWER(username) = LOWER($1) OR (phone <> '' AND phone = $1)
		LIMIT 1
	`, login).Scan(&u.ID, &u.UID, &u.Username, &u.Phone, &u.Nickname, &u.AvatarURL, &u.Bio, &u.Birthday, &u.OnlinePrivacy,
		&u.AccountTTLDays, &u.SessionTTLDays, &u.DefaultHistoryTTLSec, &u.DefaultReaction,
		&u.DisabledReason, &u.LastSeenAt, &u.InvitedByUID, &u.InvitedByCode, &u.PasswordHash, &u.Role, &u.Status, &u.CreatedAt, &u.UsernameLocked, &u.UsernameChangedAt, &u.MutedUntil, &u.MutedReason, &u.AdminRemark)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err == nil {
		models.PopulateUserFdbID(&u)
	}
	return &u, err
}

func (s *PostgresStore) GetUserByUID(ctx context.Context, uid string) (*models.User, error) {
	var u models.User
	err := s.pool.QueryRow(ctx, `
		SELECT id, uid, username, phone, nickname, avatar_url, bio, birthday, online_privacy,
		       account_ttl_days, COALESCE(session_ttl_days, 365), default_history_ttl_sec, default_reaction,
		       disabled_reason, last_seen_at, invited_by_uid, invited_by_code, password_hash, role, status, created_at, username_locked, username_changed_at, muted_until, muted_reason, admin_remark
		FROM users WHERE uid = $1 LIMIT 1
	`, uid).Scan(&u.ID, &u.UID, &u.Username, &u.Phone, &u.Nickname, &u.AvatarURL, &u.Bio, &u.Birthday, &u.OnlinePrivacy,
		&u.AccountTTLDays, &u.SessionTTLDays, &u.DefaultHistoryTTLSec, &u.DefaultReaction,
		&u.DisabledReason, &u.LastSeenAt, &u.InvitedByUID, &u.InvitedByCode, &u.PasswordHash, &u.Role, &u.Status, &u.CreatedAt, &u.UsernameLocked, &u.UsernameChangedAt, &u.MutedUntil, &u.MutedReason, &u.AdminRemark)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err == nil {
		models.PopulateUserFdbID(&u)
	}
	return &u, err
}

func (s *PostgresStore) ListUsers(ctx context.Context, query string, limit int) ([]models.User, error) {
	normQ := models.NormalizeSearchQuery(query)
	if limit <= 0 {
		limit = 50
	} else if normQ != "" && limit > 200 {
		limit = 200
	} else if limit > 10000 {
		limit = 10000
	}
	var rows pgx.Rows
	var err error
	if normQ == "" {
		rows, err = s.pool.Query(ctx, `
			SELECT id, uid, username, phone, nickname, avatar_url, bio, online_privacy, disabled_reason, last_seen_at, invited_by_uid, invited_by_code, role, status, created_at, username_locked, username_changed_at, muted_until, muted_reason, admin_remark
			FROM users WHERE role <> 'system' AND uid <> 'sys_777000' AND status = 'active' ORDER BY id DESC LIMIT $1
		`, limit)
	} else {
		escaped := models.EscapeLikePattern(normQ)
		likeContains := "%" + escaped + "%"
		likePrefix := escaped + "%"
		var numID int64
		if models.IsAllASCIIUnsignedDigits(normQ) {
			if parsed, pErr := strconv.ParseInt(normQ, 10, 64); pErr == nil && parsed > 0 {
				numID = parsed
			}
		}
		digits := models.ExtractDigits(normQ)
		phoneExact := ""
		phoneAlt := ""
		if len(digits) >= 7 {
			phoneExact = digits
			if len(digits) == 11 {
				phoneAlt = "86" + digits
			} else if len(digits) == 13 && strings.HasPrefix(digits, "86") {
				phoneAlt = digits[2:]
			} else {
				phoneAlt = digits
			}
		}
		rows, err = s.pool.Query(ctx, `
			SELECT id, uid, username, phone, nickname, avatar_url, bio, online_privacy, disabled_reason, last_seen_at, invited_by_uid, invited_by_code, role, status, created_at, username_locked, username_changed_at, muted_until, muted_reason, admin_remark
			FROM users
			WHERE role <> 'system'
			  AND uid <> 'sys_777000'
			  AND status = 'active'
			  AND (
				uid = $1
				OR ($2::BIGINT > 0 AND (id = $2 OR (100000 + id) = $2))
				OR LOWER(username) = LOWER($1)
				OR username ILIKE $3 ESCAPE '\'
				OR nickname ILIKE $3 ESCAPE '\'
				OR ($4 <> '' AND phone <> '' AND LTRIM(phone, '+') IN ($4, $5))
			  )
			ORDER BY
			  CASE
				WHEN uid = $1 OR ($2::BIGINT > 0 AND (id = $2 OR (100000 + id) = $2)) OR LOWER(username) = LOWER($1) THEN 0
				WHEN username ILIKE $6 ESCAPE '\' THEN 1
				ELSE 2
			  END ASC,
			  id DESC
			LIMIT $7
		`, normQ, numID, likeContains, phoneExact, phoneAlt, likePrefix, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]models.User, 0)
	for rows.Next() {
		var u models.User
		if err := rows.Scan(&u.ID, &u.UID, &u.Username, &u.Phone, &u.Nickname, &u.AvatarURL, &u.Bio, &u.OnlinePrivacy, &u.DisabledReason, &u.LastSeenAt, &u.InvitedByUID, &u.InvitedByCode, &u.Role, &u.Status, &u.CreatedAt, &u.UsernameLocked, &u.UsernameChangedAt, &u.MutedUntil, &u.MutedReason, &u.AdminRemark); err != nil {
			return nil, err
		}
		models.PopulateUserFdbID(&u)
		out = append(out, u)
	}
	return out, rows.Err()
}

func (s *PostgresStore) CreateInviteCode(ctx context.Context, inv *models.InviteCode) error {
	err := s.pool.QueryRow(ctx, `
		INSERT INTO invite_codes (code, created_by, max_uses, used_count, enabled, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6)
		RETURNING created_at
	`, inv.Code, inv.CreatedBy, inv.MaxUses, inv.UsedCount, inv.Enabled, inv.ExpiresAt).Scan(&inv.CreatedAt)
	if isUniqueViolation(err) {
		return ErrConflict
	}
	return err
}

func (s *PostgresStore) GetInviteCode(ctx context.Context, code string) (*models.InviteCode, error) {
	var inv models.InviteCode
	err := s.pool.QueryRow(ctx, `
		SELECT i.code, i.created_by, COALESCE(u.username, ''), COALESCE(u.nickname, ''),
		       i.max_uses, i.used_count, i.enabled, i.expires_at, i.created_at
		FROM invite_codes i
		LEFT JOIN users u ON u.uid = i.created_by
		WHERE UPPER(i.code) = UPPER($1)
		LIMIT 1
	`, strings.TrimSpace(code)).Scan(&inv.Code, &inv.CreatedBy, &inv.OwnerUsername, &inv.OwnerNickname,
		&inv.MaxUses, &inv.UsedCount, &inv.Enabled, &inv.ExpiresAt, &inv.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &inv, err
}

func (s *PostgresStore) ListInviteCodes(ctx context.Context) ([]models.InviteCode, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT i.code, i.created_by, COALESCE(u.username, ''), COALESCE(u.nickname, ''),
		       i.max_uses, i.used_count, i.enabled, i.expires_at, i.created_at
		FROM invite_codes i
		LEFT JOIN users u ON u.uid = i.created_by
		ORDER BY i.created_at DESC LIMIT 200
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]models.InviteCode, 0)
	for rows.Next() {
		var inv models.InviteCode
		if err := rows.Scan(&inv.Code, &inv.CreatedBy, &inv.OwnerUsername, &inv.OwnerNickname,
			&inv.MaxUses, &inv.UsedCount, &inv.Enabled, &inv.ExpiresAt, &inv.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, inv)
	}
	return out, rows.Err()
}

func (s *PostgresStore) ListInviteCodesByCreator(ctx context.Context, creatorUID string) ([]models.InviteCode, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT i.code, i.created_by, COALESCE(u.username, ''), COALESCE(u.nickname, ''),
		       i.max_uses, i.used_count, i.enabled, i.expires_at, i.created_at
		FROM invite_codes i
		LEFT JOIN users u ON u.uid = i.created_by
		WHERE i.created_by = $1
		ORDER BY i.enabled DESC, i.created_at ASC
	`, creatorUID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]models.InviteCode, 0)
	for rows.Next() {
		var inv models.InviteCode
		if err := rows.Scan(&inv.Code, &inv.CreatedBy, &inv.OwnerUsername, &inv.OwnerNickname,
			&inv.MaxUses, &inv.UsedCount, &inv.Enabled, &inv.ExpiresAt, &inv.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, inv)
	}
	return out, rows.Err()
}

func (s *PostgresStore) EnsureAdminInviteCode(ctx context.Context, adminUID string) (*models.InviteCode, error) {
	list, err := s.ListInviteCodesByCreator(ctx, adminUID)
	if err != nil {
		return nil, err
	}
	for i := range list {
		inv := list[i]
		if !inv.Enabled || inv.UsedCount >= inv.MaxUses {
			continue
		}
		if inv.ExpiresAt != nil && inv.ExpiresAt.Before(time.Now()) {
			continue
		}
		if isSixDigitCode(inv.Code) {
			return &inv, nil
		}
	}
	for attempt := 0; attempt < 20; attempt++ {
		code := generateSixDigitCode()
		inv := &models.InviteCode{
			Code:      code,
			CreatedBy: adminUID,
			MaxUses:   999999,
			Enabled:   true,
		}
		if err := s.CreateInviteCode(ctx, inv); err != nil {
			if errors.Is(err, ErrConflict) {
				continue
			}
			return nil, err
		}
		if loaded, err := s.GetInviteCode(ctx, code); err == nil {
			return loaded, nil
		}
		return inv, nil
	}
	return nil, errors.New("failed to generate unique 6-digit invite code")
}

func (s *PostgresStore) ConsumeInviteCode(ctx context.Context, code string) error {
	tag, err := s.pool.Exec(ctx, `
		UPDATE invite_codes
		SET used_count = used_count + 1
		WHERE UPPER(code) = UPPER($1)
		  AND enabled = TRUE
		  AND used_count < max_uses
		  AND (expires_at IS NULL OR expires_at > NOW())
	`, strings.TrimSpace(code))
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *PostgresStore) GetSettings(ctx context.Context) (models.SystemSettings, error) {
	ttl := s.settingsCacheTTL
	if ttl <= 0 {
		ttl = defaultSettingsCacheTTL
	}
	s.settingsMu.RLock()
	if s.settingsCacheHit && time.Since(s.settingsCachedAt) < ttl {
		cached := deepCopySystemSettings(s.settingsCached)
		s.settingsMu.RUnlock()
		return cached, nil
	}
	s.settingsMu.RUnlock()

	var out models.SystemSettings
	var err error
	if s.settingsLoader != nil {
		out, err = s.settingsLoader(ctx)
	} else {
		out, err = s.loadSettingsFromDB(ctx)
	}
	if err != nil {
		return out, err
	}
	out.VoiceCallPolicy = models.EffectiveVoiceCallPolicy(out)
	out.Features.VoiceCallPolicy = out.VoiceCallPolicy
	out.AntiRecallMode = models.EffectiveAntiRecallMode(out)
	out.Features.AntiRecallMode = out.AntiRecallMode
	out.StoryDailyLimit = models.EffectiveStoryDailyLimit(out)
	out.StoryMaxVideoSec = models.EffectiveStoryMaxVideoSec(out)
	out.StoryArchiveRetentionDays = models.EffectiveStoryArchiveRetentionDays(out)

	s.settingsMu.Lock()
	s.settingsCached = deepCopySystemSettings(out)
	s.settingsCachedAt = time.Now()
	s.settingsCacheHit = true
	s.settingsMu.Unlock()
	return deepCopySystemSettings(out), nil
}

func (s *PostgresStore) loadSettingsFromDB(ctx context.Context) (models.SystemSettings, error) {
	rows, err := s.pool.Query(ctx, `SELECT key, value FROM system_settings`)
	if err != nil {
		return DefaultSettings(), err
	}
	defer rows.Close()
	kv := make(map[string]string, 32)
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return DefaultSettings(), err
		}
		kv[k] = v
	}
	if err := rows.Err(); err != nil {
		return DefaultSettings(), err
	}
	return ApplySettingsKVMap(kv), nil
}

// ApplySettingsKVMap overlays persisted system_settings key/value rows on top of DefaultSettings().
// In particular, features_json is always unmarshaled on top of models.DefaultFeatureFlags() so
// legacy 49-flag production rows retain every persisted flag while newly added flags inherit safe defaults.
func ApplySettingsKVMap(kv map[string]string) models.SystemSettings {
	out := DefaultSettings()
	for k, v := range kv {
		switch k {
		case "registration_mode":
			out.RegistrationMode = v
		case "anti_recall_policy":
			out.AntiRecallPolicy = v
		case "anti_recall_mode":
			if strings.TrimSpace(v) != "" {
				out.AntiRecallMode = models.NormalizeAntiRecallMode(v)
			}
		case "broadcast_policy":
			out.BroadcastPolicy = v
		case "admin_bypass_flags":
			out.AdminBypassFlags = v == "true" || v == "1"
		case "invite_greeting_template":
			if strings.TrimSpace(v) != "" {
				out.InviteGreetingTemplate = v
			}
		case "features_json":
			if f, err := models.UnmarshalFeatureFlagsWithDefaults([]byte(v)); err == nil {
				out.Features = f
			}
		case "translate_api_url":
			out.TranslateAPIURL = v
		case "translate_api_key":
			out.TranslateAPIKey = v
		case "translate_model":
			out.TranslateModel = v
		case "group_message_retention_days":
			if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n >= 0 {
				out.GroupMessageRetentionDays = n
			}
		case "private_message_retention_days":
			if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n >= 0 {
				out.PrivateMessageRetentionDays = n
			}
		case "sms_enabled":
			out.SMSEnabled = v == "true" || v == "1"
		case "sms_gateway_url":
			out.SMSGatewayURL = v
		case "sms_status_url":
			out.SMSStatusURL = v
		case "sms_call_url":
			out.SMSCallURL = v
		case "sms_userid":
			out.SMSUserID = v
		case "sms_account":
			out.SMSAccount = v
		case "sms_password":
			out.SMSPassword = v
		case "sms_template":
			out.SMSTemplate = v
		case "sms_extno":
			out.SMSExtNo = v
		case "login_logo_tgs_url":
			out.LoginLogoTgsURL = v
		case "voice_call_policy":
			if strings.TrimSpace(v) != "" {
				out.VoiceCallPolicy = models.NormalizeVoiceCallPolicy(v)
			}
		case "media_cdn_urls_json":
			if strings.TrimSpace(v) != "" {
				var urls []string
				if err := json.Unmarshal([]byte(v), &urls); err == nil {
					out.MediaCDNURLs = urls
				}
			}
		case "media_cdn_direct_oss_enabled":
			out.MediaCDNDirectOSSEnabled = v == "true" || v == "1"
		case "story_daily_limit":
			if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n > 0 {
				out.StoryDailyLimit = models.ClampStoryDailyLimit(n)
			}
		case "story_max_video_sec":
			if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n > 0 {
				out.StoryMaxVideoSec = models.ClampStoryMaxVideoSec(n)
			}
		case "story_archive_retention_days":
			if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n > 0 {
				out.StoryArchiveRetentionDays = models.ClampStoryArchiveRetentionDays(n)
			}
		case "story_default_noforwards":
			out.StoryDefaultNoForwards = v == "true" || v == "1"
		case "enable_screenshot_notify":
			b := v == "true" || v == "1"
			out.EnableScreenshotNotify = &b
		case "direct_oss_upload_enabled":
			b := v == "true" || v == "1"
			out.DirectOSSUploadEnabled = &b
		case "oss_upload_endpoint":
			out.OSSUploadEndpoint = strings.TrimSpace(v)
		case "ai_api_url":
			out.AIAPIURL = strings.TrimSpace(v)
		case "ai_api_key":
			out.AIAPIKey = strings.TrimSpace(v)
		case "ai_model":
			out.AIModel = strings.TrimSpace(v)
		case "ai_fallback_to_translate":
			b := v == "true" || v == "1"
			out.AIFallbackToTranslate = &b
		case "ai_daily_limit":
			if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n > 0 {
				out.AIDailyLimit = models.ClampAIDailyLimit(n)
			}
		case "ai_rpm_limit":
			if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n > 0 {
				out.AIRPMLimit = models.ClampAIRPMLimit(n)
			}
		}
	}
	effSN := models.EffectiveEnableScreenshotNotify(out)
	out.EnableScreenshotNotify = &effSN
	out.Features.EnableScreenshotNotify = effSN
	effDirectOSS := models.EffectiveDirectOSSUploadEnabled(out)
	out.DirectOSSUploadEnabled = &effDirectOSS
	effAIFallback := models.EffectiveAIFallbackToTranslate(out)
	out.AIFallbackToTranslate = &effAIFallback
	out.AIDailyLimit = models.EffectiveAIDailyLimit(out)
	out.AIRPMLimit = models.EffectiveAIRPMLimit(out)
	out.AIAPIKeyConfigured = strings.TrimSpace(out.AIAPIKey) != ""
	return out
}

func (s *PostgresStore) UpdateSettings(ctx context.Context, set models.SystemSettings) error {
	set.VoiceCallPolicy = models.EffectiveVoiceCallPolicy(set)
	set.Features.VoiceCallPolicy = set.VoiceCallPolicy
	set.AntiRecallMode = models.EffectiveAntiRecallMode(set)
	set.Features.AntiRecallMode = set.AntiRecallMode
	set.StoryDailyLimit = models.EffectiveStoryDailyLimit(set)
	set.StoryMaxVideoSec = models.EffectiveStoryMaxVideoSec(set)
	set.StoryArchiveRetentionDays = models.EffectiveStoryArchiveRetentionDays(set)
	effSN := models.EffectiveEnableScreenshotNotify(set)
	set.EnableScreenshotNotify = &effSN
	set.Features.EnableScreenshotNotify = effSN
	effDirectOSS := models.EffectiveDirectOSSUploadEnabled(set)
	set.DirectOSSUploadEnabled = &effDirectOSS
	effAIFallback := models.EffectiveAIFallbackToTranslate(set)
	set.AIFallbackToTranslate = &effAIFallback
	set.AIDailyLimit = models.EffectiveAIDailyLimit(set)
	set.AIRPMLimit = models.EffectiveAIRPMLimit(set)
	featBytes, _ := json.Marshal(set.Features)
	cdnURLsBytes, _ := json.Marshal(set.MediaCDNURLs)
	if len(set.MediaCDNURLs) == 0 {
		cdnURLsBytes = []byte("[]")
	}
	groupDays := set.GroupMessageRetentionDays
	if groupDays < 0 {
		groupDays = 0
	}
	privateDays := set.PrivateMessageRetentionDays
	if privateDays < 0 {
		privateDays = 0
	}
	pairs := map[string]string{
		"registration_mode":              set.RegistrationMode,
		"anti_recall_policy":             set.AntiRecallPolicy,
		"anti_recall_mode":               set.AntiRecallMode,
		"broadcast_policy":               set.BroadcastPolicy,
		"admin_bypass_flags":             strconv.FormatBool(set.AdminBypassFlags),
		"invite_greeting_template":       set.InviteGreetingTemplate,
		"features_json":                  string(featBytes),
		"translate_api_url":              set.TranslateAPIURL,
		"translate_api_key":              set.TranslateAPIKey,
		"translate_model":                set.TranslateModel,
		"group_message_retention_days":   strconv.Itoa(groupDays),
		"private_message_retention_days": strconv.Itoa(privateDays),
		"sms_enabled":                    strconv.FormatBool(set.SMSEnabled),
		"sms_gateway_url":                set.SMSGatewayURL,
		"sms_status_url":                 set.SMSStatusURL,
		"sms_call_url":                   set.SMSCallURL,
		"sms_userid":                     set.SMSUserID,
		"sms_account":                    set.SMSAccount,
		"sms_password":                   set.SMSPassword,
		"sms_template":                   set.SMSTemplate,
		"sms_extno":                      set.SMSExtNo,
		"login_logo_tgs_url":             set.LoginLogoTgsURL,
		"voice_call_policy":              set.VoiceCallPolicy,
		"media_cdn_urls_json":            string(cdnURLsBytes),
		"media_cdn_direct_oss_enabled":   strconv.FormatBool(set.MediaCDNDirectOSSEnabled),
		"story_daily_limit":              strconv.Itoa(set.StoryDailyLimit),
		"story_max_video_sec":            strconv.Itoa(set.StoryMaxVideoSec),
		"story_archive_retention_days":   strconv.Itoa(set.StoryArchiveRetentionDays),
		"story_default_noforwards":       strconv.FormatBool(set.StoryDefaultNoForwards),
		"enable_screenshot_notify":       strconv.FormatBool(effSN),
		"direct_oss_upload_enabled":      strconv.FormatBool(effDirectOSS),
		"oss_upload_endpoint":            strings.TrimSpace(set.OSSUploadEndpoint),
		"ai_api_url":                     strings.TrimSpace(set.AIAPIURL),
		"ai_api_key":                     strings.TrimSpace(set.AIAPIKey),
		"ai_model":                       strings.TrimSpace(set.AIModel),
		"ai_fallback_to_translate":       strconv.FormatBool(effAIFallback),
		"ai_daily_limit":                 strconv.Itoa(set.AIDailyLimit),
		"ai_rpm_limit":                   strconv.Itoa(set.AIRPMLimit),
	}
	allowEmpty := map[string]bool{
		"features_json":       true,
		"translate_api_url":   true,
		"translate_api_key":   true,
		"translate_model":     true,
		"sms_gateway_url":     true,
		"sms_status_url":      true,
		"sms_call_url":        true,
		"sms_userid":          true,
		"sms_account":         true,
		"sms_password":        true,
		"sms_template":        true,
		"sms_extno":           true,
		"login_logo_tgs_url":  true,
		"media_cdn_urls_json": true,
		"oss_upload_endpoint": true,
		"ai_api_url":          true,
		"ai_api_key":          true,
		"ai_model":            true,
	}
	if s.pool == nil {
		s.invalidateSettingsCache()
		return nil
	}
	for k, v := range pairs {
		if v == "" && !allowEmpty[k] {
			continue
		}
		_, err := s.pool.Exec(ctx, `
			INSERT INTO system_settings (key, value, updated_at)
			VALUES ($1, $2, NOW())
			ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value, updated_at = NOW()
		`, k, v)
		if err != nil {
			s.invalidateSettingsCache()
			return err
		}
	}
	s.invalidateSettingsCache()
	return nil
}

func (s *PostgresStore) AddFriend(ctx context.Context, userUID, peerUID, remark string) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO friendships (user_uid, peer_uid, remark) VALUES ($1, $2, $3)
		ON CONFLICT (user_uid, peer_uid) DO UPDATE
		SET remark = CASE WHEN EXCLUDED.remark <> '' THEN EXCLUDED.remark ELSE friendships.remark END,
		    updated_at = NOW()
	`, userUID, peerUID, remark)
	return err
}

func (s *PostgresStore) IsFriend(ctx context.Context, userUID, peerUID string) bool {
	return s.HasContact(ctx, userUID, peerUID)
}

func (s *PostgresStore) ListContacts(ctx context.Context, userUID string) ([]models.Contact, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT u.id, u.uid, u.username, u.phone, u.nickname, u.avatar_url, u.bio, u.role, f.remark, f.note, u.last_seen_at,
		       EXISTS(SELECT 1 FROM friendships f2 WHERE f2.user_uid = f.peer_uid AND f2.peer_uid = f.user_uid) AS is_mutual
		FROM friendships f
		JOIN users u ON u.uid = f.peer_uid
		WHERE f.user_uid = $1
		ORDER BY f.created_at DESC
		LIMIT 5000
	`, userUID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]models.Contact, 0)
	for rows.Next() {
		var c models.Contact
		var dbID int64
		if err := rows.Scan(&dbID, &c.UID, &c.Username, &c.Phone, &c.Nickname, &c.AvatarURL, &c.Bio, &c.Role, &c.Remark, &c.Note, &c.LastSeenAt, &c.IsMutualContact); err != nil {
			return nil, err
		}
		if dbID > 0 {
			c.FdbID = 100000 + dbID
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *PostgresStore) CreateGroup(ctx context.Context, g *models.Group) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	kind := g.Kind
	if kind == "" {
		kind = models.GroupKindGroup
	}
	allowRank := true
	if strings.TrimSpace(g.DefaultBannedRightsJSON) != "" {
		var br map[string]any
		if json.Unmarshal([]byte(g.DefaultBannedRightsJSON), &br) == nil {
			if er, ok := br["edit_rank"].(bool); ok && er {
				allowRank = false
			}
		}
	}
	if err := tx.QueryRow(ctx, `
		INSERT INTO groups (group_id, name, kind, description, avatar_url, owner_uid, announcement, invite_slug, slow_mode_sec, is_muted_all, protect_content, default_banned_rights_json, allow_member_edit_rank, member_count)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)
		RETURNING created_at, COALESCE(allow_member_edit_rank, TRUE)
	`, g.GroupID, g.Name, kind, g.Description, g.AvatarURL, g.OwnerUID, g.Announcement, g.InviteSlug, g.SlowModeSec, g.IsMutedAll, g.ProtectContent, g.DefaultBannedRightsJSON, allowRank, len(g.MemberUIDs)).Scan(&g.CreatedAt, &g.AllowMemberEditRank); err != nil {
		return err
	}
	for _, uid := range g.MemberUIDs {
		role := "member"
		if uid == g.OwnerUID {
			role = "owner"
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO group_members (group_id, user_uid, role) VALUES ($1, $2, $3)
			ON CONFLICT DO NOTHING
		`, g.GroupID, uid, role); err != nil {
			return err
		}
	}
	g.MemberCount = len(g.MemberUIDs)
	return tx.Commit(ctx)
}

func (s *PostgresStore) AddGroupMembers(ctx context.Context, groupID string, memberUIDs []string) error {
	if len(memberUIDs) == 0 {
		return nil
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var ownerUID, pendingUID string
	_ = tx.QueryRow(ctx, `SELECT COALESCE(owner_uid, ''), COALESCE(pending_creator_uid, '') FROM groups WHERE group_id = $1 FOR UPDATE`, groupID).Scan(&ownerUID, &pendingUID)
	added := 0
	ownerRejoined := false
	for _, uid := range memberUIDs {
		role := "member"
		if ownerUID != "" && uid == ownerUID {
			role = "owner"
			if pendingUID != "" {
				ownerRejoined = true
			}
		}
		tag, err := tx.Exec(ctx, `
			INSERT INTO group_members (group_id, user_uid, role) VALUES ($1, $2, $3)
			ON CONFLICT (group_id, user_uid) DO UPDATE SET role = CASE WHEN EXCLUDED.role = 'owner' THEN 'owner' ELSE group_members.role END
		`, groupID, uid, role)
		if err != nil {
			return err
		}
		added += int(tag.RowsAffected())
		_, _ = tx.Exec(ctx, `DELETE FROM user_left_groups WHERE user_uid = $1 AND group_id = $2`, uid, groupID)
	}
	if ownerRejoined {
		_, _ = tx.Exec(ctx, `UPDATE groups SET pending_creator_uid = '', pending_creator_at = NULL WHERE group_id = $1`, groupID)
	}
	if added > 0 {
		_, _ = tx.Exec(ctx, `UPDATE groups SET member_count = (SELECT COUNT(*) FROM group_members WHERE group_id = $1) WHERE group_id = $1`, groupID)
	}
	return tx.Commit(ctx)
}

// ListGroupsForUser returns group summaries with member_count ONLY (zero 50k full-member query!).
func (s *PostgresStore) ListGroupsForUser(ctx context.Context, userUID string) ([]models.Group, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT g.group_id, g.name, g.kind, g.description, g.avatar_url,
		       COALESCE(g.video_file_id,''), COALESCE(g.video_start_ts,0), COALESCE(g.video_emoji_markup::text,''),
		       g.owner_uid,
		       g.announcement, g.invite_slug, g.public_username, g.slow_mode_sec, COALESCE(g.history_ttl_sec, 0), g.is_muted_all, g.protect_content,
		       g.participants_hidden, g.signatures_enabled, g.join_request_required,
		       g.pre_history_hidden, g.enabled_reactions_json, g.linked_discussion_group_id,
		       g.join_to_send, g.view_forum_as_messages, COALESCE(g.default_banned_rights_json, ''),
		       COALESCE(g.allow_member_edit_rank, TRUE), COALESCE(g.pending_creator_uid, ''), g.pending_creator_at,
		       COALESCE(g.theme_emoticon, ''),
		       g.member_count, g.created_at
		FROM groups g
		JOIN group_members gm ON gm.group_id = g.group_id
		WHERE gm.user_uid = $1
		ORDER BY g.created_at DESC
	`, userUID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	groups := make([]models.Group, 0)
	for rows.Next() {
		var g models.Group
		if err := rows.Scan(&g.GroupID, &g.Name, &g.Kind, &g.Description, &g.AvatarURL,
			&g.VideoFileID, &g.VideoStartTS, &g.VideoEmojiMarkup,
			&g.OwnerUID,
			&g.Announcement, &g.InviteSlug, &g.PublicUsername, &g.SlowModeSec, &g.HistoryTTLSec, &g.IsMutedAll, &g.ProtectContent,
			&g.ParticipantsHidden, &g.SignaturesEnabled, &g.JoinRequestRequired,
			&g.PreHistoryHidden, &g.EnabledReactionsJSON, &g.LinkedDiscussionGroupID,
			&g.JoinToSend, &g.ViewForumAsMessages, &g.DefaultBannedRightsJSON,
			&g.AllowMemberEditRank, &g.PendingCreatorUID, &g.PendingCreatorAt,
			&g.ThemeEmoticon,
			&g.MemberCount, &g.CreatedAt); err != nil {
			return nil, err
		}
		groups = append(groups, g)
	}
	return groups, rows.Err()
}

func (s *PostgresStore) GetGroup(ctx context.Context, groupID string) (*models.Group, error) {
	var g models.Group
	var bannedRaw string
	err := s.pool.QueryRow(ctx, `
		SELECT group_id, name, kind, description, avatar_url,
		       COALESCE(video_file_id,''), COALESCE(video_start_ts,0), COALESCE(video_emoji_markup::text,''),
		       owner_uid, announcement,
		       invite_slug, public_username, slow_mode_sec, COALESCE(history_ttl_sec, 0), is_muted_all, protect_content,
		       participants_hidden, signatures_enabled, join_request_required,
		       pre_history_hidden, enabled_reactions_json, linked_discussion_group_id,
		       join_to_send, view_forum_as_messages, COALESCE(default_banned_rights_json, ''),
		       COALESCE(allow_member_edit_rank, TRUE), COALESCE(pending_creator_uid, ''), pending_creator_at,
		       COALESCE(theme_emoticon, ''),
		       COALESCE(banned_uids_json, '[]'), member_count, created_at
		FROM groups WHERE group_id = $1
	`, groupID).Scan(&g.GroupID, &g.Name, &g.Kind, &g.Description, &g.AvatarURL,
		&g.VideoFileID, &g.VideoStartTS, &g.VideoEmojiMarkup,
		&g.OwnerUID, &g.Announcement,
		&g.InviteSlug, &g.PublicUsername, &g.SlowModeSec, &g.HistoryTTLSec, &g.IsMutedAll, &g.ProtectContent,
		&g.ParticipantsHidden, &g.SignaturesEnabled, &g.JoinRequestRequired,
		&g.PreHistoryHidden, &g.EnabledReactionsJSON, &g.LinkedDiscussionGroupID,
		&g.JoinToSend, &g.ViewForumAsMessages, &g.DefaultBannedRightsJSON,
		&g.AllowMemberEditRank, &g.PendingCreatorUID, &g.PendingCreatorAt,
		&g.ThemeEmoticon,
		&bannedRaw, &g.MemberCount, &g.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	g.BannedUIDs = decodeBannedUIDsJSON(bannedRaw)
	if g.MemberCount <= 200 {
		rows, err := s.pool.Query(ctx, `SELECT user_uid FROM group_members WHERE group_id = $1 LIMIT 200`, groupID)
		if err == nil {
			for rows.Next() {
				var uid string
				if rows.Scan(&uid) == nil {
					g.MemberUIDs = append(g.MemberUIDs, uid)
				}
			}
			rows.Close()
		}
	}
	return &g, nil
}

// SaveAuditMessage persists message_audit_logs and allocates a monotonic mtproto_msg_ids
// row atomically in a single DB transaction so top_message and tg_msg_id never invert or go missing.
func (s *PostgresStore) SaveAuditMessage(ctx context.Context, m *models.AuditMessage) error {
	if m.EditHistoryJSON == "" {
		m.EditHistoryJSON = "[]"
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	err = tx.QueryRow(ctx, `
		INSERT INTO message_audit_logs (message_id, channel_id, channel_type, topic_id, from_uid, msg_type, payload_json, edit_history_json, expires_at, link_preview_json)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		ON CONFLICT (message_id) DO NOTHING
		RETURNING created_at
	`, m.MessageID, m.ChannelID, m.ChannelType, m.TopicID, m.FromUID, m.MsgType, m.PayloadJSON, m.EditHistoryJSON, m.ExpiresAt, m.LinkPreviewJSON).Scan(&m.CreatedAt)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if errors.Is(err, pgx.ErrNoRows) {
		var exFrom, exCh string
		var exChType uint8
		if qErr := tx.QueryRow(ctx, `SELECT from_uid, channel_id, channel_type, created_at FROM message_audit_logs WHERE message_id = $1`, m.MessageID).Scan(&exFrom, &exCh, &exChType, &m.CreatedAt); qErr != nil {
			return qErr
		}
		if exFrom != m.FromUID || exCh != m.ChannelID || exChType != m.ChannelType {
			return ErrConflict
		}
	}
	var tgID int
	err = tx.QueryRow(ctx, `
		INSERT INTO mtproto_msg_ids (message_id) VALUES ($1)
		ON CONFLICT (message_id) DO UPDATE SET message_id = EXCLUDED.message_id
		RETURNING tg_msg_id
	`, m.MessageID).Scan(&tgID)
	if err != nil {
		return err
	}
	m.TGMsgID = tgID
	return tx.Commit(ctx)
}

func (s *PostgresStore) GetAuditMessage(ctx context.Context, messageID string) (*models.AuditMessage, error) {
	var m models.AuditMessage
	err := s.pool.QueryRow(ctx, `
		SELECT a.message_id, a.channel_id, a.channel_type, a.topic_id, a.from_uid, a.msg_type, a.payload_json,
		       a.is_edited, a.edit_history_json, a.is_recalled, a.recalled_by, a.recalled_at, a.expires_at,
		       a.views_count, a.comment_count, a.link_preview_json, COALESCE(m.tg_msg_id, 0), a.created_at
		FROM message_audit_logs a
		LEFT JOIN mtproto_msg_ids m ON m.message_id = a.message_id
		WHERE a.message_id = $1
	`, messageID).Scan(&m.MessageID, &m.ChannelID, &m.ChannelType, &m.TopicID, &m.FromUID, &m.MsgType, &m.PayloadJSON,
		&m.IsEdited, &m.EditHistoryJSON, &m.IsRecalled, &m.RecalledBy, &m.RecalledAt, &m.ExpiresAt,
		&m.ViewsCount, &m.CommentCount, &m.LinkPreviewJSON, &m.TGMsgID, &m.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &m, err
}

func (s *PostgresStore) MarkMessageEdited(ctx context.Context, messageID, newPayloadJSON, editHistoryJSON string) error {
	linkPreviewJSON := deriveLinkPreviewJSONFromPayload(newPayloadJSON)
	tag, err := s.pool.Exec(ctx, `
		UPDATE message_audit_logs
		SET payload_json = $2, is_edited = TRUE, edit_history_json = $3, link_preview_json = $4
		WHERE message_id = $1
	`, messageID, newPayloadJSON, editHistoryJSON, linkPreviewJSON)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *PostgresStore) MarkMessageRecalled(ctx context.Context, messageID, recalledBy string) error {
	tag, err := s.pool.Exec(ctx, `
		UPDATE message_audit_logs
		SET is_recalled = TRUE, recalled_by = $2, recalled_at = NOW()
		WHERE message_id = $1
	`, messageID, recalledBy)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *PostgresStore) ListChannelMessages(ctx context.Context, channelID string, channelType uint8, limit int) ([]models.AuditMessage, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.pool.Query(ctx, `
		SELECT a.message_id, a.channel_id, a.channel_type, a.topic_id, a.from_uid, a.msg_type, a.payload_json,
		       a.is_edited, a.edit_history_json, a.is_recalled, a.recalled_by, a.recalled_at, COALESCE(m.tg_msg_id, 0), a.created_at
		FROM message_audit_logs a
		LEFT JOIN mtproto_msg_ids m ON m.message_id = a.message_id
		WHERE a.channel_id = $1 AND a.channel_type = $2
		ORDER BY COALESCE(m.tg_msg_id, 0) DESC, a.created_at DESC LIMIT $3
	`, channelID, channelType, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]models.AuditMessage, 0)
	for rows.Next() {
		var m models.AuditMessage
		if err := rows.Scan(&m.MessageID, &m.ChannelID, &m.ChannelType, &m.TopicID, &m.FromUID, &m.MsgType, &m.PayloadJSON,
			&m.IsEdited, &m.EditHistoryJSON, &m.IsRecalled, &m.RecalledBy, &m.RecalledAt, &m.TGMsgID, &m.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	// Reverse to chronological ascending
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, rows.Err()
}

func (s *PostgresStore) ListRecalledMessages(ctx context.Context, limit int) ([]models.AuditMessage, error) {
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	rows, err := s.pool.Query(ctx, `
		SELECT message_id, channel_id, channel_type, from_uid, msg_type, payload_json,
		       is_edited, edit_history_json, is_recalled, recalled_by, recalled_at, created_at
		FROM message_audit_logs
		WHERE is_recalled = TRUE
		ORDER BY recalled_at DESC LIMIT $1
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]models.AuditMessage, 0)
	for rows.Next() {
		var m models.AuditMessage
		if err := rows.Scan(&m.MessageID, &m.ChannelID, &m.ChannelType, &m.FromUID, &m.MsgType, &m.PayloadJSON,
			&m.IsEdited, &m.EditHistoryJSON, &m.IsRecalled, &m.RecalledBy, &m.RecalledAt, &m.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *PostgresStore) CreateFolder(ctx context.Context, f *models.Folder) error {
	if f.FilterJSON == "" && f.FiltersJSON != "" {
		f.FilterJSON = f.FiltersJSON
	}
	f.FiltersJSON = f.FilterJSON
	return s.pool.QueryRow(ctx, `
		INSERT INTO folders (id, owner_uid, name, color_hex, icon_name, sort_order, filter_json)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		RETURNING created_at
	`, f.ID, f.OwnerUID, f.Name, f.ColorHex, f.IconName, f.SortOrder, f.FilterJSON).Scan(&f.CreatedAt)
}

func (s *PostgresStore) UpdateFolder(ctx context.Context, ownerUID, folderID, name, colorHex, iconName string, sortOrder int) error {
	tag, err := s.pool.Exec(ctx, `
		UPDATE folders SET name = $3, color_hex = $4, icon_name = $5, sort_order = $6
		WHERE id = $1 AND owner_uid = $2
	`, folderID, ownerUID, name, colorHex, iconName, sortOrder)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *PostgresStore) DeleteFolder(ctx context.Context, ownerUID, folderID string) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM folders WHERE id = $1 AND owner_uid = $2`, folderID, ownerUID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *PostgresStore) SetFolderItems(ctx context.Context, ownerUID, folderID string, items []models.FolderItem) error {
	var exists bool
	if err := s.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM folders WHERE id = $1 AND owner_uid = $2)`, folderID, ownerUID).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return ErrNotFound
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `DELETE FROM folder_items WHERE folder_id = $1`, folderID); err != nil {
		return err
	}
	for _, it := range items {
		if _, err := tx.Exec(ctx, `
			INSERT INTO folder_items (folder_id, channel_id, channel_type) VALUES ($1, $2, $3)
			ON CONFLICT DO NOTHING
		`, folderID, it.ChannelID, it.ChannelType); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func (s *PostgresStore) ListFolders(ctx context.Context, ownerUID string) ([]models.Folder, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, owner_uid, name, color_hex, icon_name, sort_order, COALESCE(filter_json, ''), created_at
		FROM folders WHERE owner_uid = $1 ORDER BY sort_order ASC, created_at ASC
	`, ownerUID)
	if err != nil {
		return nil, err
	}
	folders := make([]models.Folder, 0)
	folderIdx := make(map[string]int)
	folderIDs := make([]string, 0)
	for rows.Next() {
		var f models.Folder
		if err := rows.Scan(&f.ID, &f.OwnerUID, &f.Name, &f.ColorHex, &f.IconName, &f.SortOrder, &f.FilterJSON, &f.CreatedAt); err != nil {
			rows.Close()
			return nil, err
		}
		f.FiltersJSON = f.FilterJSON
		f.Items = make([]models.FolderItem, 0)
		folderIdx[f.ID] = len(folders)
		folderIDs = append(folderIDs, f.ID)
		folders = append(folders, f)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	if len(folderIDs) == 0 {
		return folders, nil
	}
	iRows, err := s.pool.Query(ctx, `SELECT folder_id, channel_id, channel_type FROM folder_items WHERE folder_id = ANY($1)`, folderIDs)
	if err != nil {
		return nil, err
	}
	defer iRows.Close()
	for iRows.Next() {
		var fid string
		var it models.FolderItem
		if err := iRows.Scan(&fid, &it.ChannelID, &it.ChannelType); err != nil {
			return nil, err
		}
		if pos, ok := folderIdx[fid]; ok {
			folders[pos].Items = append(folders[pos].Items, it)
		}
	}
	return folders, iRows.Err()
}

func (s *PostgresStore) CreateQuickReply(ctx context.Context, qr *models.QuickReply) error {
	return s.pool.QueryRow(ctx, `
		INSERT INTO quick_replies (id, owner_uid, category, title, content)
		VALUES ($1, $2, $3, $4, $5) RETURNING created_at
	`, qr.ID, qr.OwnerUID, qr.Category, qr.Title, qr.Content).Scan(&qr.CreatedAt)
}

func (s *PostgresStore) ListQuickReplies(ctx context.Context, ownerUID string) ([]models.QuickReply, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, owner_uid, category, title, content, created_at
		FROM quick_replies WHERE owner_uid = $1 ORDER BY created_at DESC
	`, ownerUID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]models.QuickReply, 0)
	for rows.Next() {
		var qr models.QuickReply
		if err := rows.Scan(&qr.ID, &qr.OwnerUID, &qr.Category, &qr.Title, &qr.Content, &qr.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, qr)
	}
	return out, rows.Err()
}

func (s *PostgresStore) DeleteQuickReply(ctx context.Context, ownerUID, id string) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM quick_replies WHERE id = $1 AND owner_uid = $2`, id, ownerUID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *PostgresStore) CreateBroadcastTask(ctx context.Context, task *models.BroadcastTask, targets []models.BroadcastTarget) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := tx.QueryRow(ctx, `
		INSERT INTO broadcast_tasks (id, owner_uid, title, template_text, media_file_id, media_type, throttle_ms, status, total_count)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		RETURNING created_at
	`, task.ID, task.OwnerUID, task.Title, task.TemplateText, task.MediaFileID, task.MediaType, task.ThrottleMS, task.Status, len(targets)).Scan(&task.CreatedAt); err != nil {
		return err
	}
	for i := range targets {
		targets[i].TaskID = task.ID
		if err := tx.QueryRow(ctx, `
			INSERT INTO broadcast_targets (task_id, channel_id, channel_type, target_name, rendered_text, status)
			VALUES ($1, $2, $3, $4, $5, $6) RETURNING id
		`, task.ID, targets[i].ChannelID, targets[i].ChannelType, targets[i].TargetName, targets[i].RenderedText, targets[i].Status).Scan(&targets[i].ID); err != nil {
			return err
		}
	}
	task.TotalCount = len(targets)
	task.Targets = targets
	return tx.Commit(ctx)
}

func (s *PostgresStore) ListBroadcastTasks(ctx context.Context, ownerUID string, limit int) ([]models.BroadcastTask, error) {
	if limit <= 0 || limit > 100 {
		limit = 30
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id, owner_uid, title, template_text, media_file_id, media_type, throttle_ms, status,
		       total_count, sent_count, failed_count, created_at, completed_at
		FROM broadcast_tasks WHERE owner_uid = $1 ORDER BY created_at DESC LIMIT $2
	`, ownerUID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]models.BroadcastTask, 0)
	for rows.Next() {
		var t models.BroadcastTask
		if err := rows.Scan(&t.ID, &t.OwnerUID, &t.Title, &t.TemplateText, &t.MediaFileID, &t.MediaType, &t.ThrottleMS, &t.Status,
			&t.TotalCount, &t.SentCount, &t.FailedCount, &t.CreatedAt, &t.CompletedAt); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *PostgresStore) GetBroadcastTask(ctx context.Context, ownerUID, taskID string) (*models.BroadcastTask, error) {
	var t models.BroadcastTask
	err := s.pool.QueryRow(ctx, `
		SELECT id, owner_uid, title, template_text, media_file_id, media_type, throttle_ms, status,
		       total_count, sent_count, failed_count, created_at, completed_at
		FROM broadcast_tasks WHERE id = $1 AND owner_uid = $2
	`, taskID, ownerUID).Scan(&t.ID, &t.OwnerUID, &t.Title, &t.TemplateText, &t.MediaFileID, &t.MediaType, &t.ThrottleMS, &t.Status,
		&t.TotalCount, &t.SentCount, &t.FailedCount, &t.CreatedAt, &t.CompletedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id, task_id, channel_id, channel_type, target_name, rendered_text, status, error_message, sent_at
		FROM broadcast_targets WHERE task_id = $1 ORDER BY id ASC
	`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var tg models.BroadcastTarget
		if err := rows.Scan(&tg.ID, &tg.TaskID, &tg.ChannelID, &tg.ChannelType, &tg.TargetName, &tg.RenderedText, &tg.Status, &tg.ErrorMessage, &tg.SentAt); err != nil {
			return nil, err
		}
		t.Targets = append(t.Targets, tg)
	}
	return &t, rows.Err()
}

func (s *PostgresStore) UpdateBroadcastTarget(ctx context.Context, targetID int64, status, errMsg string) error {
	var sentAt *time.Time
	if status == "sent" {
		now := time.Now()
		sentAt = &now
	}
	_, err := s.pool.Exec(ctx, `
		UPDATE broadcast_targets SET status = $2, error_message = $3, sent_at = $4 WHERE id = $1
	`, targetID, status, errMsg, sentAt)
	return err
}

func (s *PostgresStore) UpdateBroadcastTaskStats(ctx context.Context, taskID, status string, sentCount, failedCount int, done bool) error {
	if done {
		_, err := s.pool.Exec(ctx, `
			UPDATE broadcast_tasks SET status = $2, sent_count = $3, failed_count = $4, completed_at = NOW() WHERE id = $1
		`, taskID, status, sentCount, failedCount)
		return err
	}
	_, err := s.pool.Exec(ctx, `
		UPDATE broadcast_tasks SET status = $2, sent_count = $3, failed_count = $4 WHERE id = $1
	`, taskID, status, sentCount, failedCount)
	return err
}

func (s *PostgresStore) SaveMediaFile(ctx context.Context, mf *models.MediaFile) error {
	return s.pool.QueryRow(ctx, `
		INSERT INTO media_files (
			file_id, uploader_uid, kind, file_name, mime_type, size_bytes, sha256, storage_key,
			transcoded_key, thumb_key, preview_key, poster_key,
			thumb_size_bytes, preview_size_bytes, poster_size_bytes,
			oss_synced, local_evicted, thumb_data_uri, width, height, faststart_ready, duration_ms
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22)
		RETURNING created_at
	`, mf.FileID, mf.UploaderUID, mf.Kind, mf.FileName, mf.MimeType, mf.SizeBytes, mf.SHA256, mf.StorageKey,
		mf.TranscodedKey, mf.ThumbKey, mf.PreviewKey, mf.PosterKey,
		mf.ThumbSizeBytes, mf.PreviewSizeBytes, mf.PosterSizeBytes,
		mf.OSSSynced, mf.LocalEvicted, mf.ThumbDataURI, mf.Width, mf.Height, mf.FastStartReady, mf.DurationMS).Scan(&mf.CreatedAt)
}

func (s *PostgresStore) GetMediaFile(ctx context.Context, fileID string) (*models.MediaFile, error) {
	var mf models.MediaFile
	err := s.pool.QueryRow(ctx, `
		SELECT file_id, uploader_uid, kind, file_name, mime_type, size_bytes, sha256, storage_key,
		       COALESCE(transcoded_key,''), COALESCE(thumb_key,''), COALESCE(preview_key,''), COALESCE(poster_key,''),
		       COALESCE(thumb_size_bytes,0), COALESCE(preview_size_bytes,0), COALESCE(poster_size_bytes,0),
		       COALESCE(oss_synced,FALSE), COALESCE(local_evicted,FALSE),
		       COALESCE(thumb_data_uri,''), COALESCE(width,0), COALESCE(height,0), COALESCE(faststart_ready,FALSE),
		       duration_ms, created_at
		FROM media_files WHERE file_id = $1
	`, fileID).Scan(
		&mf.FileID, &mf.UploaderUID, &mf.Kind, &mf.FileName, &mf.MimeType, &mf.SizeBytes, &mf.SHA256, &mf.StorageKey,
		&mf.TranscodedKey, &mf.ThumbKey, &mf.PreviewKey, &mf.PosterKey,
		&mf.ThumbSizeBytes, &mf.PreviewSizeBytes, &mf.PosterSizeBytes,
		&mf.OSSSynced, &mf.LocalEvicted,
		&mf.ThumbDataURI, &mf.Width, &mf.Height, &mf.FastStartReady,
		&mf.DurationMS, &mf.CreatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &mf, err
}

func (s *PostgresStore) CreateRelease(ctx context.Context, rel *models.AppRelease) error {
	return s.pool.QueryRow(ctx, `
		INSERT INTO app_releases (platform, version_name, version_code, download_url, fallback_url, sha256, changelog, force_update)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		RETURNING id, published_at
	`, rel.Platform, rel.VersionName, rel.VersionCode, rel.DownloadURL, rel.FallbackURL, rel.SHA256, rel.Changelog, rel.ForceUpdate).Scan(&rel.ID, &rel.PublishedAt)
}

func (s *PostgresStore) GetLatestRelease(ctx context.Context, platform string) (*models.AppRelease, error) {
	var rel models.AppRelease
	err := s.pool.QueryRow(ctx, `
		SELECT id, platform, version_name, version_code, download_url, COALESCE(fallback_url, ''), sha256, changelog, force_update, published_at
		FROM app_releases WHERE platform = $1 ORDER BY version_code DESC, id DESC LIMIT 1
	`, platform).Scan(&rel.ID, &rel.Platform, &rel.VersionName, &rel.VersionCode, &rel.DownloadURL, &rel.FallbackURL, &rel.SHA256, &rel.Changelog, &rel.ForceUpdate, &rel.PublishedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &rel, err
}

func (s *PostgresStore) UpsertMTProtoAuthKey(ctx context.Context, k *models.MTProtoAuthKey) error {
	if k.Layer <= 0 {
		k.Layer = 236
	}
	return s.pool.QueryRow(ctx, `
		INSERT INTO mtproto_auth_keys (auth_key_id, auth_key, perm_auth_key_id, is_temp, user_uid, layer, expires_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, NOW())
		ON CONFLICT (auth_key_id) DO UPDATE SET
			auth_key = EXCLUDED.auth_key,
			perm_auth_key_id = CASE WHEN EXCLUDED.perm_auth_key_id <> 0 THEN EXCLUDED.perm_auth_key_id ELSE mtproto_auth_keys.perm_auth_key_id END,
			is_temp = mtproto_auth_keys.is_temp OR EXCLUDED.is_temp,
			user_uid = CASE WHEN EXCLUDED.user_uid <> '' THEN EXCLUDED.user_uid ELSE mtproto_auth_keys.user_uid END,
			layer = EXCLUDED.layer,
			expires_at = COALESCE(EXCLUDED.expires_at, mtproto_auth_keys.expires_at),
			updated_at = NOW()
		RETURNING updated_at
	`, k.AuthKeyID, k.AuthKey, k.PermAuthKeyID, k.IsTemp, k.UserUID, k.Layer, k.ExpiresAt).Scan(&k.UpdatedAt)
}

func (s *PostgresStore) GetMTProtoAuthKey(ctx context.Context, authKeyID int64) (*models.MTProtoAuthKey, error) {
	var k models.MTProtoAuthKey
	err := s.pool.QueryRow(ctx, `
		SELECT auth_key_id, auth_key, perm_auth_key_id, COALESCE(is_temp, FALSE), user_uid, layer, expires_at, updated_at
		FROM mtproto_auth_keys WHERE auth_key_id = $1
	`, authKeyID).Scan(&k.AuthKeyID, &k.AuthKey, &k.PermAuthKeyID, &k.IsTemp, &k.UserUID, &k.Layer, &k.ExpiresAt, &k.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &k, err
}

func (s *PostgresStore) BindMTProtoAuthKeyUser(ctx context.Context, authKeyID int64, userUID string, layer int) error {
	if layer <= 0 {
		layer = 236
	}
	_, err := s.pool.Exec(ctx, `
		UPDATE mtproto_auth_keys SET user_uid = $2, layer = $3, updated_at = NOW()
		WHERE auth_key_id = $1
	`, authKeyID, userUID, layer)
	return err
}

func (s *PostgresStore) BindMTProtoTempKey(ctx context.Context, tempAuthKeyID, permAuthKeyID int64) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE mtproto_auth_keys SET perm_auth_key_id = $2, updated_at = NOW()
		WHERE auth_key_id = $1
	`, tempAuthKeyID, permAuthKeyID)
	return err
}

func (s *PostgresStore) DeleteMTProtoAuthKey(ctx context.Context, authKeyID int64) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM mtproto_auth_keys WHERE auth_key_id = $1`, authKeyID)
	return err
}

func (s *PostgresStore) UnbindMTProtoKeysByPermID(ctx context.Context, permAuthKeyID int64) error {
	if permAuthKeyID == 0 {
		return nil
	}
	_, err := s.pool.Exec(ctx, `
		UPDATE mtproto_auth_keys SET user_uid = '', updated_at = NOW()
		WHERE auth_key_id = $1 OR perm_auth_key_id = $1
	`, permAuthKeyID)
	return err
}

func (s *PostgresStore) UnbindMTProtoKeysByUser(ctx context.Context, userUID string) error {
	if userUID == "" {
		return nil
	}
	_, err := s.pool.Exec(ctx, `
		UPDATE mtproto_auth_keys SET user_uid = '', updated_at = NOW()
		WHERE user_uid = $1
	`, userUID)
	return err
}

func (s *PostgresStore) GetOrCreateMTProtoMsgID(ctx context.Context, goMsgID string) (int, error) {
	if goMsgID == "" {
		return 0, nil
	}
	var id int
	if err := s.pool.QueryRow(ctx, `SELECT tg_msg_id FROM mtproto_msg_ids WHERE message_id = $1`, goMsgID).Scan(&id); err == nil {
		return id, nil
	}
	_, _ = s.pool.Exec(ctx, `INSERT INTO mtproto_msg_ids (message_id) VALUES ($1) ON CONFLICT (message_id) DO NOTHING`, goMsgID)
	err := s.pool.QueryRow(ctx, `SELECT tg_msg_id FROM mtproto_msg_ids WHERE message_id = $1`, goMsgID).Scan(&id)
	return id, err
}

func (s *PostgresStore) LookupMTProtoMsgID(ctx context.Context, goMsgID string) (int, error) {
	if goMsgID == "" {
		return 0, ErrNotFound
	}
	var id int
	err := s.pool.QueryRow(ctx, `SELECT tg_msg_id FROM mtproto_msg_ids WHERE message_id = $1`, goMsgID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrNotFound
	}
	return id, err
}

func (s *PostgresStore) ResolveMTProtoMsgID(ctx context.Context, tgMsgID int) (string, error) {
	var msgID string
	err := s.pool.QueryRow(ctx, `SELECT message_id FROM mtproto_msg_ids WHERE tg_msg_id = $1`, tgMsgID).Scan(&msgID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	return msgID, err
}

func (s *PostgresStore) UpsertMTProtoFileID(ctx context.Context, tgFileID int64, goFileID string) error {
	if tgFileID == 0 || goFileID == "" {
		return nil
	}
	_, err := s.pool.Exec(ctx, `
		INSERT INTO mtproto_file_ids (tg_file_id, file_id) VALUES ($1, $2)
		ON CONFLICT DO NOTHING
	`, tgFileID, goFileID)
	return err
}

func (s *PostgresStore) ResolveMTProtoFileID(ctx context.Context, tgFileID int64) (string, error) {
	var fileID string
	err := s.pool.QueryRow(ctx, `SELECT file_id FROM mtproto_file_ids WHERE tg_file_id = $1`, tgFileID).Scan(&fileID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	return fileID, err
}

func (s *PostgresStore) ListMTProtoIDMappings(ctx context.Context) (map[string]int, map[string]int64, []string, error) {
	msgMap := make(map[string]int)
	if rows, err := s.pool.Query(ctx, `SELECT message_id, tg_msg_id FROM mtproto_msg_ids ORDER BY tg_msg_id ASC`); err == nil {
		for rows.Next() {
			var mid string
			var tid int
			if rows.Scan(&mid, &tid) == nil {
				msgMap[mid] = tid
			}
		}
		rows.Close()
	}
	fileMap := make(map[string]int64)
	if rows, err := s.pool.Query(ctx, `SELECT file_id, tg_file_id FROM mtproto_file_ids`); err == nil {
		for rows.Next() {
			var fid string
			var tid int64
			if rows.Scan(&fid, &tid) == nil {
				fileMap[fid] = tid
			}
		}
		rows.Close()
	}
	var mediaIDs []string
	if rows, err := s.pool.Query(ctx, `SELECT file_id FROM media_files`); err == nil {
		for rows.Next() {
			var fid string
			if rows.Scan(&fid) == nil {
				mediaIDs = append(mediaIDs, fid)
			}
		}
		rows.Close()
	}
	return msgMap, fileMap, mediaIDs, nil
}

func (s *PostgresStore) DeleteUser(ctx context.Context, uid string) error {
	if uid == "" {
		return ErrNotFound
	}
	_, _ = s.pool.Exec(ctx, `UPDATE mtproto_auth_keys SET user_uid = '', updated_at = NOW() WHERE user_uid = $1`, uid)
	_, _ = s.pool.Exec(ctx, `DELETE FROM user_sessions WHERE uid = $1`, uid)
	_, _ = s.pool.Exec(ctx, `DELETE FROM friendships WHERE user_uid = $1 OR peer_uid = $1`, uid)
	_, _ = s.pool.Exec(ctx, `DELETE FROM group_members WHERE user_uid = $1`, uid)
	_, _ = s.pool.Exec(ctx, `DELETE FROM invite_codes WHERE created_by = $1`, uid)
	_, _ = s.pool.Exec(ctx, `DELETE FROM user_blocks WHERE user_uid = $1 OR target_uid = $1`, uid)
	_, _ = s.pool.Exec(ctx, `DELETE FROM user_channel_prefs WHERE user_uid = $1`, uid)
	_, _ = s.pool.Exec(ctx, `DELETE FROM user_drafts WHERE user_uid = $1`, uid)
	_, _ = s.pool.Exec(ctx, `DELETE FROM user_2fa_passwords WHERE user_uid = $1`, uid)
	_, _ = s.pool.Exec(ctx, `DELETE FROM ai_compose_tones WHERE owner_uid = $1`, uid)
	_, _ = s.pool.Exec(ctx, `DELETE FROM ai_usage_daily WHERE user_uid = $1`, uid)
	_, _ = s.pool.Exec(ctx, `DELETE FROM ai_chat_styles WHERE user_uid = $1`, uid)
	tag, err := s.pool.Exec(ctx, `DELETE FROM users WHERE uid = $1`, uid)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *PostgresStore) CountChannelMessages(ctx context.Context, channelID string, channelType uint8) (int, error) {
	var cnt int
	err := s.pool.QueryRow(ctx, `SELECT COUNT(*)::int FROM message_audit_logs WHERE channel_id = $1 AND channel_type = $2`, channelID, channelType).Scan(&cnt)
	return cnt, err
}

func (s *PostgresStore) MaxMTProtoMsgID(ctx context.Context) (int, error) {
	var maxID int
	err := s.pool.QueryRow(ctx, `SELECT COALESCE(MAX(tg_msg_id), 1000)::int FROM mtproto_msg_ids`).Scan(&maxID)
	return maxID, err
}

func (s *PostgresStore) ListChannelMessagesAfterTGID(ctx context.Context, channelID string, channelType uint8, afterTGID int, limit int) ([]models.AuditMessage, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.pool.Query(ctx, `
		SELECT a.message_id, a.channel_id, a.channel_type, a.topic_id, a.from_uid, a.msg_type, a.payload_json,
		       a.is_edited, a.edit_history_json, a.is_recalled, a.recalled_by, a.recalled_at, a.expires_at,
		       a.views_count, a.comment_count, a.link_preview_json, m.tg_msg_id, a.created_at
		FROM message_audit_logs a
		JOIN mtproto_msg_ids m ON m.message_id = a.message_id
		WHERE a.channel_id = $1 AND a.channel_type = $2 AND m.tg_msg_id > $3
		ORDER BY m.tg_msg_id ASC
		LIMIT $4
	`, channelID, channelType, afterTGID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]models.AuditMessage, 0, limit)
	for rows.Next() {
		var m models.AuditMessage
		if err := rows.Scan(&m.MessageID, &m.ChannelID, &m.ChannelType, &m.TopicID, &m.FromUID, &m.MsgType, &m.PayloadJSON,
			&m.IsEdited, &m.EditHistoryJSON, &m.IsRecalled, &m.RecalledBy, &m.RecalledAt, &m.ExpiresAt,
			&m.ViewsCount, &m.CommentCount, &m.LinkPreviewJSON, &m.TGMsgID, &m.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *PostgresStore) IsGroupMember(ctx context.Context, groupID, uid string) bool {
	if groupID == "" || uid == "" {
		return false
	}
	var ok bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM group_members WHERE group_id = $1 AND user_uid = $2)`, groupID, uid).Scan(&ok)
	return err == nil && ok
}

func (s *PostgresStore) ListGroupMemberUIDs(ctx context.Context, groupID string) ([]string, error) {
	rows, err := s.pool.Query(ctx, `SELECT user_uid FROM group_members WHERE group_id = $1 ORDER BY joined_at ASC`, groupID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]string, 0)
	for rows.Next() {
		var uid string
		if err := rows.Scan(&uid); err != nil {
			return nil, err
		}
		out = append(out, uid)
	}
	return out, rows.Err()
}

func (s *PostgresStore) ListAllUsersForSync(ctx context.Context, limit int) ([]models.User, error) {
	if limit <= 0 || limit > 50000 {
		limit = 20000
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id, uid, username, phone, nickname, avatar_url, bio, online_privacy, disabled_reason, last_seen_at, invited_by_uid, invited_by_code, role, status, created_at, username_locked, username_changed_at, muted_until, muted_reason, admin_remark
		FROM users ORDER BY id ASC LIMIT $1
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]models.User, 0)
	for rows.Next() {
		var u models.User
		if err := rows.Scan(&u.ID, &u.UID, &u.Username, &u.Phone, &u.Nickname, &u.AvatarURL, &u.Bio, &u.OnlinePrivacy, &u.DisabledReason, &u.LastSeenAt, &u.InvitedByUID, &u.InvitedByCode, &u.Role, &u.Status, &u.CreatedAt, &u.UsernameLocked, &u.UsernameChangedAt, &u.MutedUntil, &u.MutedReason, &u.AdminRemark); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

