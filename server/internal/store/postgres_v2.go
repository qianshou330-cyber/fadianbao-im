package store

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"fadianbao/server/internal/models"

	"github.com/jackc/pgx/v5"
)

func (s *PostgresStore) SetPinnedMessage(ctx context.Context, pin *models.PinnedMessage) error {
	return s.pool.QueryRow(ctx, `
		INSERT INTO pinned_messages (channel_id, channel_type, message_id, preview_text, pinned_by, pinned_at)
		VALUES ($1, $2, $3, $4, $5, NOW())
		ON CONFLICT (channel_id, channel_type) DO UPDATE
		SET message_id = EXCLUDED.message_id,
		    preview_text = EXCLUDED.preview_text,
		    pinned_by = EXCLUDED.pinned_by,
		    pinned_at = NOW()
		RETURNING pinned_at
	`, pin.ChannelID, pin.ChannelType, pin.MessageID, pin.PreviewText, pin.PinnedBy).Scan(&pin.PinnedAt)
}

func (s *PostgresStore) ClearPinnedMessage(ctx context.Context, channelID string, channelType uint8) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM pinned_messages WHERE channel_id = $1 AND channel_type = $2`, channelID, channelType)
	return err
}

func (s *PostgresStore) GetPinnedMessage(ctx context.Context, channelID string, channelType uint8) (*models.PinnedMessage, error) {
	var p models.PinnedMessage
	err := s.pool.QueryRow(ctx, `
		SELECT channel_id, channel_type, message_id, preview_text, pinned_by, pinned_at
		FROM pinned_messages WHERE channel_id = $1 AND channel_type = $2
	`, channelID, channelType).Scan(&p.ChannelID, &p.ChannelType, &p.MessageID, &p.PreviewText, &p.PinnedBy, &p.PinnedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &p, err
}

func (s *PostgresStore) ToggleReaction(ctx context.Context, messageID, userUID, emoji string) (map[string][]string, error) {
	tag, err := s.pool.Exec(ctx, `
		DELETE FROM message_reactions WHERE message_id = $1 AND user_uid = $2 AND emoji = $3
	`, messageID, userUID, emoji)
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() == 0 {
		if _, err := s.pool.Exec(ctx, `
			INSERT INTO message_reactions (message_id, user_uid, emoji) VALUES ($1, $2, $3)
			ON CONFLICT DO NOTHING
		`, messageID, userUID, emoji); err != nil {
			return nil, err
		}
	}
	return s.GetReactions(ctx, messageID)
}

func (s *PostgresStore) GetReactions(ctx context.Context, messageID string) (map[string][]string, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT emoji, user_uid FROM message_reactions WHERE message_id = $1 ORDER BY created_at ASC
	`, messageID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string][]string)
	for rows.Next() {
		var emoji, uid string
		if err := rows.Scan(&emoji, &uid); err != nil {
			return nil, err
		}
		out[emoji] = append(out[emoji], uid)
	}
	return out, rows.Err()
}

func (s *PostgresStore) CreatePoll(ctx context.Context, poll *models.Poll) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	correctOpt := poll.CorrectOption
	if !poll.IsQuiz {
		correctOpt = -1
	}
	if err := tx.QueryRow(ctx, `
		INSERT INTO polls (poll_id, message_id, channel_id, channel_type, creator_uid, question, allow_multiple, is_anonymous, is_quiz, correct_option, solution, close_period, close_date)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
		RETURNING created_at
	`, poll.PollID, poll.MessageID, poll.ChannelID, poll.ChannelType, poll.CreatorUID, poll.Question, poll.AllowMultiple, poll.IsAnonymous, poll.IsQuiz, correctOpt, poll.Solution, poll.ClosePeriod, poll.CloseDate).Scan(&poll.CreatedAt); err != nil {
		return err
	}
	for i, opt := range poll.Options {
		if _, err := tx.Exec(ctx, `
			INSERT INTO poll_options (poll_id, option_index, option_text) VALUES ($1, $2, $3)
		`, poll.PollID, i, opt.Text); err != nil {
			return err
		}
		poll.Options[i].Index = i
		poll.Options[i].VoterUIDs = []string{}
	}
	if poll.IsQuiz && poll.CorrectOption >= 0 && len(poll.CorrectAnswers) == 0 {
		poll.CorrectAnswers = []int{poll.CorrectOption}
	}
	return tx.Commit(ctx)
}

func (s *PostgresStore) GetPoll(ctx context.Context, pollID string) (*models.Poll, error) {
	var p models.Poll
	err := s.pool.QueryRow(ctx, `
		SELECT poll_id, message_id, channel_id, channel_type, creator_uid, question, allow_multiple, is_anonymous, is_closed,
		       COALESCE(is_quiz, FALSE), COALESCE(correct_option, -1), COALESCE(solution, ''), COALESCE(close_period, 0), close_date, created_at
		FROM polls WHERE poll_id = $1
	`, pollID).Scan(&p.PollID, &p.MessageID, &p.ChannelID, &p.ChannelType, &p.CreatorUID, &p.Question, &p.AllowMultiple, &p.IsAnonymous, &p.IsClosed,
		&p.IsQuiz, &p.CorrectOption, &p.Solution, &p.ClosePeriod, &p.CloseDate, &p.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if p.IsQuiz && p.CorrectOption >= 0 {
		p.CorrectAnswers = []int{p.CorrectOption}
	}
	optRows, err := s.pool.Query(ctx, `
		SELECT option_index, option_text FROM poll_options WHERE poll_id = $1 ORDER BY option_index ASC
	`, pollID)
	if err != nil {
		return nil, err
	}
	for optRows.Next() {
		var opt models.PollOption
		if err := optRows.Scan(&opt.Index, &opt.Text); err != nil {
			optRows.Close()
			return nil, err
		}
		opt.VoterUIDs = []string{}
		p.Options = append(p.Options, opt)
	}
	optRows.Close()

	voteRows, err := s.pool.Query(ctx, `
		SELECT user_uid, option_index FROM poll_votes WHERE poll_id = $1
	`, pollID)
	if err != nil {
		return nil, err
	}
	defer voteRows.Close()
	voters := make(map[string]bool)
	p.UserVotes = make(map[string][]int)
	for voteRows.Next() {
		var uid string
		var idx int
		if err := voteRows.Scan(&uid, &idx); err != nil {
			return nil, err
		}
		voters[uid] = true
		if idx >= 0 && idx < len(p.Options) {
			p.UserVotes[uid] = append(p.UserVotes[uid], idx)
			p.Options[idx].VoteCount++
			if !p.IsAnonymous {
				p.Options[idx].VoterUIDs = append(p.Options[idx].VoterUIDs, uid)
			}
		}
	}
	p.TotalVoters = len(voters)
	return &p, voteRows.Err()
}

func (s *PostgresStore) VotePoll(ctx context.Context, pollID, userUID string, optionIndices []int) (*models.Poll, error) {
	p, err := s.GetPoll(ctx, pollID)
	if err != nil {
		return nil, err
	}
	if p.IsClosed || (p.CloseDate != nil && !p.CloseDate.IsZero() && time.Now().After(*p.CloseDate)) {
		return p, ErrPollClosed
	}
	if p.IsQuiz && len(p.UserVotes[userUID]) > 0 {
		return p, ErrPollRevoteNotAllowed
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `DELETE FROM poll_votes WHERE poll_id = $1 AND user_uid = $2`, pollID, userUID); err != nil {
		return nil, err
	}
	limit := len(optionIndices)
	if !p.AllowMultiple && limit > 1 {
		limit = 1
	}
	for i := 0; i < limit; i++ {
		idx := optionIndices[i]
		if idx < 0 || idx >= len(p.Options) {
			continue
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO poll_votes (poll_id, user_uid, option_index) VALUES ($1, $2, $3)
			ON CONFLICT DO NOTHING
		`, pollID, userUID, idx); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return s.GetPoll(ctx, pollID)
}

func (s *PostgresStore) ClosePoll(ctx context.Context, pollID, _ string) (*models.Poll, error) {
	tag, err := s.pool.Exec(ctx, `UPDATE polls SET is_closed = TRUE WHERE poll_id = $1`, pollID)
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() == 0 {
		return nil, ErrNotFound
	}
	return s.GetPoll(ctx, pollID)
}

func (s *PostgresStore) CreateScheduledMessage(ctx context.Context, sm *models.ScheduledMessage) error {
	return s.pool.QueryRow(ctx, `
		INSERT INTO scheduled_messages (id, owner_uid, channel_id, channel_type, payload_json, send_at, status)
		VALUES ($1, $2, $3, $4, $5, $6, 'pending')
		RETURNING created_at
	`, sm.ID, sm.OwnerUID, sm.ChannelID, sm.ChannelType, sm.PayloadJSON, sm.SendAt).Scan(&sm.CreatedAt)
}

func (s *PostgresStore) ListScheduledMessages(ctx context.Context, ownerUID string) ([]models.ScheduledMessage, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, owner_uid, channel_id, channel_type, payload_json, send_at, status, error_message, created_at, sent_at
		FROM scheduled_messages
		WHERE owner_uid = $1 AND status = 'pending'
		ORDER BY send_at ASC LIMIT 100
	`, ownerUID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]models.ScheduledMessage, 0)
	for rows.Next() {
		var sm models.ScheduledMessage
		if err := rows.Scan(&sm.ID, &sm.OwnerUID, &sm.ChannelID, &sm.ChannelType, &sm.PayloadJSON, &sm.SendAt, &sm.Status, &sm.ErrorMessage, &sm.CreatedAt, &sm.SentAt); err != nil {
			return nil, err
		}
		out = append(out, sm)
	}
	return out, rows.Err()
}

func (s *PostgresStore) CancelScheduledMessage(ctx context.Context, ownerUID, id string) error {
	tag, err := s.pool.Exec(ctx, `
		UPDATE scheduled_messages SET status = 'cancelled' WHERE id = $1 AND owner_uid = $2 AND status = 'pending'
	`, id, ownerUID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *PostgresStore) ListDueScheduledMessages(ctx context.Context, limit int) ([]models.ScheduledMessage, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id, owner_uid, channel_id, channel_type, payload_json, send_at, status, error_message, created_at, sent_at
		FROM scheduled_messages
		WHERE status = 'pending' AND send_at <= NOW()
		ORDER BY send_at ASC LIMIT $1
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]models.ScheduledMessage, 0)
	for rows.Next() {
		var sm models.ScheduledMessage
		if err := rows.Scan(&sm.ID, &sm.OwnerUID, &sm.ChannelID, &sm.ChannelType, &sm.PayloadJSON, &sm.SendAt, &sm.Status, &sm.ErrorMessage, &sm.CreatedAt, &sm.SentAt); err != nil {
			return nil, err
		}
		out = append(out, sm)
	}
	return out, rows.Err()
}

func (s *PostgresStore) MarkScheduledMessageResult(ctx context.Context, id, status, errMsg string) error {
	var sentAt *time.Time
	if status == "sent" {
		now := time.Now()
		sentAt = &now
	}
	_, err := s.pool.Exec(ctx, `
		UPDATE scheduled_messages SET status = $2, error_message = $3, sent_at = $4 WHERE id = $1
	`, id, status, errMsg, sentAt)
	return err
}

func (s *PostgresStore) UpsertChannelPref(ctx context.Context, pref models.ChannelPref) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO user_channel_prefs (
			user_uid, channel_id, channel_type,
			is_muted, mute_until, is_archived, is_pinned, marked_unread,
			auto_delete_ttl_sec, protect_content, theme_emoticon, history_ttl_sec, updated_at
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, NOW())
		ON CONFLICT (user_uid, channel_id, channel_type) DO UPDATE
		SET is_muted = EXCLUDED.is_muted,
		    mute_until = EXCLUDED.mute_until,
		    is_archived = EXCLUDED.is_archived,
		    is_pinned = EXCLUDED.is_pinned,
		    marked_unread = EXCLUDED.marked_unread,
		    auto_delete_ttl_sec = EXCLUDED.auto_delete_ttl_sec,
		    protect_content = EXCLUDED.protect_content,
		    theme_emoticon = EXCLUDED.theme_emoticon,
		    history_ttl_sec = EXCLUDED.history_ttl_sec,
		    updated_at = NOW()
	`, pref.UserUID, pref.ChannelID, pref.ChannelType,
		pref.IsMuted, pref.MuteUntil, pref.IsArchived, pref.IsPinned, pref.MarkedUnread,
		pref.AutoDeleteTTLSec, pref.ProtectContent, pref.ThemeEmoticon, pref.HistoryTTLSec)
	return err
}

func (s *PostgresStore) ListChannelPrefs(ctx context.Context, userUID string) ([]models.ChannelPref, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT user_uid, channel_id, channel_type,
		       is_muted, mute_until, is_archived, is_pinned, marked_unread,
		       COALESCE(auto_delete_ttl_sec, 0), COALESCE(protect_content, FALSE),
		       COALESCE(theme_emoticon, ''), COALESCE(history_ttl_sec, 0)
		FROM user_channel_prefs WHERE user_uid = $1
	`, userUID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]models.ChannelPref, 0)
	for rows.Next() {
		var p models.ChannelPref
		if err := rows.Scan(
			&p.UserUID, &p.ChannelID, &p.ChannelType,
			&p.IsMuted, &p.MuteUntil, &p.IsArchived, &p.IsPinned, &p.MarkedUnread,
			&p.AutoDeleteTTLSec, &p.ProtectContent, &p.ThemeEmoticon, &p.HistoryTTLSec,
		); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *PostgresStore) UpsertStickerPack(ctx context.Context, pack *models.StickerPack) error {
	raw, _ := json.Marshal(pack.Items)
	if pack.CreatedAt.IsZero() {
		pack.CreatedAt = time.Now()
	}
	tag, err := s.pool.Exec(ctx, `
		INSERT INTO sticker_packs (pack_id, owner_uid, title, short_name, is_public, is_custom_emoji, items_json, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		ON CONFLICT (pack_id) DO UPDATE
		SET owner_uid = CASE WHEN sticker_packs.owner_uid = '' THEN EXCLUDED.owner_uid ELSE sticker_packs.owner_uid END,
		    title = EXCLUDED.title,
		    short_name = EXCLUDED.short_name,
		    is_public = EXCLUDED.is_public,
		    is_custom_emoji = EXCLUDED.is_custom_emoji,
		    items_json = EXCLUDED.items_json
		WHERE sticker_packs.owner_uid = '' OR sticker_packs.owner_uid = EXCLUDED.owner_uid
	`, pack.PackID, pack.OwnerUID, pack.Title, pack.ShortName, pack.IsPublic, pack.IsCustomEmoji, string(raw), pack.CreatedAt)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrForbidden
	}
	return nil
}

func (s *PostgresStore) ListStickerPacks(ctx context.Context, userUID string) ([]models.StickerPack, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT pack_id, owner_uid, title, COALESCE(short_name, ''), is_public, COALESCE(is_custom_emoji, FALSE), items_json, created_at
		FROM sticker_packs
		WHERE is_public = TRUE OR owner_uid = $1
		ORDER BY created_at ASC
	`, userUID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]models.StickerPack, 0)
	for rows.Next() {
		var p models.StickerPack
		var itemsRaw string
		if err := rows.Scan(&p.PackID, &p.OwnerUID, &p.Title, &p.ShortName, &p.IsPublic, &p.IsCustomEmoji, &itemsRaw, &p.CreatedAt); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(itemsRaw), &p.Items)
		if p.Items == nil {
			p.Items = []models.StickerItem{}
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *PostgresStore) DeleteStickerPack(ctx context.Context, ownerUID, packID string) error {
	var err error
	if ownerUID == "" {
		_, err = s.pool.Exec(ctx, `DELETE FROM sticker_packs WHERE pack_id = $1`, packID)
	} else {
		tag, e := s.pool.Exec(ctx, `DELETE FROM sticker_packs WHERE pack_id = $1 AND owner_uid = $2`, packID, ownerUID)
		err = e
		if err == nil && tag.RowsAffected() == 0 {
			return ErrNotFound
		}
	}
	return err
}
