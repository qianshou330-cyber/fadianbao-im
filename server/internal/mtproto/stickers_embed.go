package mtproto

import (
	"bytes"
	"compress/gzip"
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"fadianbao/server/internal/models"

	"github.com/gotd/td/tg"
)

//go:embed stickers_tgs/*.tgs
var builtinStickersFS embed.FS

// Telegram SvgHelper compressed vector path lookup table (64 chars -> byte 192..255).
// Identical across Telegram Android (SvgHelper.java), iOS (unpackPathData), and Desktop.
const tgSVGPathLUT = "AACAAAAHAAALMAAAQASTAVAAAZaacaaaahaaalmaaaqastava.az0123456789-,"

var defaultStickerVectorThumb []byte

func encodeTelegramSVGPath(pathBody string) []byte {
	out := make([]byte, 0, len(pathBody))
	for i := 0; i < len(pathBody); i++ {
		idx := strings.IndexByte(tgSVGPathLUT, pathBody[i])
		if idx >= 0 {
			out = append(out, byte(192+idx))
		}
	}
	return out
}

// decodeTelegramSVGPath mirrors Telegram Android's SvgHelper.decompress for verification in tests.
func decodeTelegramSVGPath(raw []byte) string {
	var sb strings.Builder
	sb.WriteByte('M')
	for _, b := range raw {
		if b >= 192 {
			sb.WriteByte(tgSVGPathLUT[int(b)-192])
		} else {
			if b >= 128 {
				sb.WriteByte(',')
			} else if b >= 64 {
				sb.WriteByte('-')
			}
			sb.WriteString(strconv.Itoa(int(b & 63)))
		}
	}
	sb.WriteByte('z')
	return sb.String()
}

type builtinStickerDef struct {
	DocID         int64
	SetID         int64
	FileName      string
	Emoji         string
	ShortName     string
	IsCustomEmoji bool
}

type builtinStickerPackDef struct {
	SetID         int64
	ShortName     string
	Title         string
	IsCustomEmoji bool
	Items         []builtinStickerDef
}

// 9 themed Chinese animated sticker packs (195 unique 512x512 60fps .tgs stickers).
// Existing DocIDs 900101..900110, 900201..900210, 900301..900310 are strictly preserved.
var builtinStickerPacks = []builtinStickerPackDef{
	{
		SetID:     9001,
		ShortName: "fadianbao_official_anim",
		Title:     "发电报官方动态",
		Items: []builtinStickerDef{
			{DocID: 900101, SetID: 9001, FileName: "greeting.tgs", Emoji: "👋", ShortName: "fadianbao_official_anim"},
			{DocID: 900102, SetID: 9001, FileName: "hello_status.tgs", Emoji: "😊", ShortName: "fadianbao_official_anim"},
			{DocID: 900103, SetID: 9001, FileName: "sparkles_emoji.tgs", Emoji: "✨", ShortName: "fadianbao_official_anim"},
			{DocID: 900104, SetID: 9001, FileName: "reaction_effect.tgs", Emoji: "❤️", ShortName: "fadianbao_official_anim"},
			{DocID: 900105, SetID: 9001, FileName: "cake.tgs", Emoji: "🎂", ShortName: "fadianbao_official_anim"},
			{DocID: 900106, SetID: 9001, FileName: "diamond.tgs", Emoji: "💎", ShortName: "fadianbao_official_anim"},
			{DocID: 900107, SetID: 9001, FileName: "winners.tgs", Emoji: "🏆", ShortName: "fadianbao_official_anim"},
			{DocID: 900108, SetID: 9001, FileName: "robot.tgs", Emoji: "🤖", ShortName: "fadianbao_official_anim"},
			{DocID: 900109, SetID: 9001, FileName: "palette.tgs", Emoji: "🎨", ShortName: "fadianbao_official_anim"},
			{DocID: 900110, SetID: 9001, FileName: "writing.tgs", Emoji: "✍️", ShortName: "fadianbao_official_anim"},
			{DocID: 900112, SetID: 9001, FileName: "golden_key.tgs", Emoji: "🔑", ShortName: "fadianbao_official_anim"},
			{DocID: 900113, SetID: 9001, FileName: "crystal_gem.tgs", Emoji: "💠", ShortName: "fadianbao_official_anim"},
			{DocID: 900114, SetID: 9001, FileName: "five_stars.tgs", Emoji: "🌟", ShortName: "fadianbao_official_anim"},
		},
	},
	{
		SetID:     9002,
		ShortName: "fadianbao_games_anim",
		Title:     "趣味游戏动画",
		Items: []builtinStickerDef{
			{DocID: 900201, SetID: 9002, FileName: "dice_6.tgs", Emoji: "🎲", ShortName: "fadianbao_games_anim"},
			{DocID: 900202, SetID: 9002, FileName: "dice_idle.tgs", Emoji: "🎯", ShortName: "fadianbao_games_anim"},
			{DocID: 900203, SetID: 9002, FileName: "dart_idle.tgs", Emoji: "🏹", ShortName: "fadianbao_games_anim"},
			{DocID: 900204, SetID: 9002, FileName: "bball_idle.tgs", Emoji: "🏀", ShortName: "fadianbao_games_anim"},
			{DocID: 900205, SetID: 9002, FileName: "fball_idle.tgs", Emoji: "⚽", ShortName: "fadianbao_games_anim"},
			{DocID: 900206, SetID: 9002, FileName: "slot_pull.tgs", Emoji: "🎰", ShortName: "fadianbao_games_anim"},
			{DocID: 900207, SetID: 9002, FileName: "dog_empty.tgs", Emoji: "🐶", ShortName: "fadianbao_games_anim"},
			{DocID: 900208, SetID: 9002, FileName: "sleep.tgs", Emoji: "😴", ShortName: "fadianbao_games_anim"},
			{DocID: 900209, SetID: 9002, FileName: "hours.tgs", Emoji: "⏰", ShortName: "fadianbao_games_anim"},
			{DocID: 900210, SetID: 9002, FileName: "stats.tgs", Emoji: "📊", ShortName: "fadianbao_games_anim"},
			{DocID: 900211, SetID: 9002, FileName: "bowling_idle.tgs", Emoji: "🎳", ShortName: "fadianbao_games_anim"},
			{DocID: 900212, SetID: 9002, FileName: "anvil_drop.tgs", Emoji: "🔨", ShortName: "fadianbao_games_anim"},
			{DocID: 900213, SetID: 9002, FileName: "noto_bullseye.tgs", Emoji: "🎯", ShortName: "fadianbao_games_anim"},
		},
	},
	{
		SetID:     9003,
		ShortName: "fadianbao_actions_anim",
		Title:     "快捷互动特效",
		Items: []builtinStickerDef{
			{DocID: 900301, SetID: 9003, FileName: "stop.tgs", Emoji: "🛑", ShortName: "fadianbao_actions_anim"},
			{DocID: 900302, SetID: 9003, FileName: "toast_pin.tgs", Emoji: "📌", ShortName: "fadianbao_actions_anim"},
			{DocID: 900303, SetID: 9003, FileName: "toast_unpin.tgs", Emoji: "📍", ShortName: "fadianbao_actions_anim"},
			{DocID: 900304, SetID: 9003, FileName: "toast_saved.tgs", Emoji: "🔖", ShortName: "fadianbao_actions_anim"},
			{DocID: 900305, SetID: 9003, FileName: "toast_copy.tgs", Emoji: "📋", ShortName: "fadianbao_actions_anim"},
			{DocID: 900306, SetID: 9003, FileName: "toast_forward.tgs", Emoji: "↪️", ShortName: "fadianbao_actions_anim"},
			{DocID: 900307, SetID: 9003, FileName: "toast_archived.tgs", Emoji: "📦", ShortName: "fadianbao_actions_anim"},
			{DocID: 900308, SetID: 9003, FileName: "toast_mute.tgs", Emoji: "🔇", ShortName: "fadianbao_actions_anim"},
			{DocID: 900309, SetID: 9003, FileName: "toast_unmute.tgs", Emoji: "🔔", ShortName: "fadianbao_actions_anim"},
			{DocID: 900310, SetID: 9003, FileName: "toast_delete.tgs", Emoji: "🗑️", ShortName: "fadianbao_actions_anim"},
			{DocID: 900311, SetID: 9003, FileName: "star_effect2.tgs", Emoji: "⭐", ShortName: "fadianbao_actions_anim"},
			{DocID: 900312, SetID: 9003, FileName: "star_effect3.tgs", Emoji: "🌠", ShortName: "fadianbao_actions_anim"},
			{DocID: 900313, SetID: 9003, FileName: "star_burst.tgs", Emoji: "💫", ShortName: "fadianbao_actions_anim"},
			{DocID: 900314, SetID: 9003, FileName: "flame_burn.tgs", Emoji: "🔥", ShortName: "fadianbao_actions_anim"},
			{DocID: 900315, SetID: 9003, FileName: "flame_pop.tgs", Emoji: "💥", ShortName: "fadianbao_actions_anim"},
			{DocID: 900316, SetID: 9003, FileName: "congrats_burst.tgs", Emoji: "🎉", ShortName: "fadianbao_actions_anim"},
			{DocID: 900317, SetID: 9003, FileName: "giveaway_win.tgs", Emoji: "🎊", ShortName: "fadianbao_actions_anim"},
			{DocID: 900318, SetID: 9003, FileName: "gift_sparkle.tgs", Emoji: "🎁", ShortName: "fadianbao_actions_anim"},
		},
	},
	{
		SetID:     9004,
		ShortName: "fadianbao_utya_duck",
		Title:     "官方萌鸭动图",
		Items: []builtinStickerDef{
			{DocID: 900401, SetID: 9004, FileName: "utya_party.tgs", Emoji: "🥳", ShortName: "fadianbao_utya_duck"},
			{DocID: 900402, SetID: 9004, FileName: "utya_saved.tgs", Emoji: "⭐", ShortName: "fadianbao_utya_duck"},
			{DocID: 900403, SetID: 9004, FileName: "utya_shrug.tgs", Emoji: "🤷", ShortName: "fadianbao_utya_duck"},
			{DocID: 900404, SetID: 9004, FileName: "utya_thinking.tgs", Emoji: "🤔", ShortName: "fadianbao_utya_duck"},
			{DocID: 900405, SetID: 9004, FileName: "utya_call.tgs", Emoji: "📞", ShortName: "fadianbao_utya_duck"},
			{DocID: 900406, SetID: 9004, FileName: "utya_photo.tgs", Emoji: "📸", ShortName: "fadianbao_utya_duck"},
			{DocID: 900407, SetID: 9004, FileName: "utya_draw.tgs", Emoji: "🖌️", ShortName: "fadianbao_utya_duck"},
			{DocID: 900408, SetID: 9004, FileName: "utya_live.tgs", Emoji: "📡", ShortName: "fadianbao_utya_duck"},
			{DocID: 900409, SetID: 9004, FileName: "utya_lock.tgs", Emoji: "🔒", ShortName: "fadianbao_utya_duck"},
			{DocID: 900410, SetID: 9004, FileName: "utya_secret.tgs", Emoji: "🕵️", ShortName: "fadianbao_utya_duck"},
			{DocID: 900411, SetID: 9004, FileName: "utya_schedule.tgs", Emoji: "📅", ShortName: "fadianbao_utya_duck"},
			{DocID: 900412, SetID: 9004, FileName: "utya_phone.tgs", Emoji: "📱", ShortName: "fadianbao_utya_duck"},
			{DocID: 900413, SetID: 9004, FileName: "utya_newborn.tgs", Emoji: "🐣", ShortName: "fadianbao_utya_duck"},
			{DocID: 900414, SetID: 9004, FileName: "utya_cache.tgs", Emoji: "🧹", ShortName: "fadianbao_utya_duck"},
			{DocID: 900415, SetID: 9004, FileName: "cop_duck.tgs", Emoji: "👮", ShortName: "fadianbao_utya_duck"},
		},
	},
	{
		SetID:     9005,
		ShortName: "fadianbao_classic_faces",
		Title:     "经典黄脸动图",
		Items: []builtinStickerDef{
			{DocID: 900501, SetID: 9005, FileName: "noto_joy.tgs", Emoji: "😂", ShortName: "fadianbao_classic_faces"},
			{DocID: 900502, SetID: 9005, FileName: "noto_rofl.tgs", Emoji: "🤣", ShortName: "fadianbao_classic_faces"},
			{DocID: 900503, SetID: 9005, FileName: "noto_grinning.tgs", Emoji: "😀", ShortName: "fadianbao_classic_faces"},
			{DocID: 900504, SetID: 9005, FileName: "noto_grin.tgs", Emoji: "😁", ShortName: "fadianbao_classic_faces"},
			{DocID: 900505, SetID: 9005, FileName: "noto_laughing.tgs", Emoji: "😆", ShortName: "fadianbao_classic_faces"},
			{DocID: 900506, SetID: 9005, FileName: "noto_sweat_smile.tgs", Emoji: "😅", ShortName: "fadianbao_classic_faces"},
			{DocID: 900507, SetID: 9005, FileName: "noto_blush.tgs", Emoji: "😊", ShortName: "fadianbao_classic_faces"},
			{DocID: 900508, SetID: 9005, FileName: "noto_innocent.tgs", Emoji: "😇", ShortName: "fadianbao_classic_faces"},
			{DocID: 900509, SetID: 9005, FileName: "noto_wink.tgs", Emoji: "😉", ShortName: "fadianbao_classic_faces"},
			{DocID: 900510, SetID: 9005, FileName: "noto_relieved.tgs", Emoji: "😌", ShortName: "fadianbao_classic_faces"},
			{DocID: 900511, SetID: 9005, FileName: "noto_heart_eyes.tgs", Emoji: "😍", ShortName: "fadianbao_classic_faces"},
			{DocID: 900512, SetID: 9005, FileName: "noto_smiling_hearts.tgs", Emoji: "🥰", ShortName: "fadianbao_classic_faces"},
			{DocID: 900513, SetID: 9005, FileName: "noto_kiss.tgs", Emoji: "😘", ShortName: "fadianbao_classic_faces"},
			{DocID: 900514, SetID: 9005, FileName: "noto_yum.tgs", Emoji: "😋", ShortName: "fadianbao_classic_faces"},
			{DocID: 900515, SetID: 9005, FileName: "noto_wink_tongue.tgs", Emoji: "😜", ShortName: "fadianbao_classic_faces"},
			{DocID: 900516, SetID: 9005, FileName: "noto_zany.tgs", Emoji: "🤪", ShortName: "fadianbao_classic_faces"},
			{DocID: 900517, SetID: 9005, FileName: "noto_raised_eyebrow.tgs", Emoji: "🤨", ShortName: "fadianbao_classic_faces"},
			{DocID: 900518, SetID: 9005, FileName: "noto_nerd.tgs", Emoji: "🤓", ShortName: "fadianbao_classic_faces"},
			{DocID: 900519, SetID: 9005, FileName: "noto_sunglasses.tgs", Emoji: "😎", ShortName: "fadianbao_classic_faces"},
			{DocID: 900520, SetID: 9005, FileName: "noto_star_struck.tgs", Emoji: "🤩", ShortName: "fadianbao_classic_faces"},
			{DocID: 900521, SetID: 9005, FileName: "noto_partying.tgs", Emoji: "🥳", ShortName: "fadianbao_classic_faces"},
			{DocID: 900522, SetID: 9005, FileName: "noto_smirk.tgs", Emoji: "😏", ShortName: "fadianbao_classic_faces"},
			{DocID: 900523, SetID: 9005, FileName: "noto_pensive.tgs", Emoji: "😔", ShortName: "fadianbao_classic_faces"},
			{DocID: 900524, SetID: 9005, FileName: "noto_pleading.tgs", Emoji: "🥺", ShortName: "fadianbao_classic_faces"},
			{DocID: 900525, SetID: 9005, FileName: "noto_cry.tgs", Emoji: "😢", ShortName: "fadianbao_classic_faces"},
			{DocID: 900526, SetID: 9005, FileName: "noto_sob.tgs", Emoji: "😭", ShortName: "fadianbao_classic_faces"},
			{DocID: 900527, SetID: 9005, FileName: "noto_scream.tgs", Emoji: "😱", ShortName: "fadianbao_classic_faces"},
			{DocID: 900528, SetID: 9005, FileName: "noto_flushed.tgs", Emoji: "😳", ShortName: "fadianbao_classic_faces"},
			{DocID: 900529, SetID: 9005, FileName: "noto_mind_blown.tgs", Emoji: "🤯", ShortName: "fadianbao_classic_faces"},
			{DocID: 900530, SetID: 9005, FileName: "noto_rage.tgs", Emoji: "😡", ShortName: "fadianbao_classic_faces"},
			{DocID: 900531, SetID: 9005, FileName: "noto_triumph.tgs", Emoji: "😤", ShortName: "fadianbao_classic_faces"},
			{DocID: 900532, SetID: 9005, FileName: "noto_thinking.tgs", Emoji: "🤔", ShortName: "fadianbao_classic_faces"},
			{DocID: 900533, SetID: 9005, FileName: "noto_giggle.tgs", Emoji: "🤭", ShortName: "fadianbao_classic_faces"},
			{DocID: 900534, SetID: 9005, FileName: "noto_shush.tgs", Emoji: "🤫", ShortName: "fadianbao_classic_faces"},
			{DocID: 900535, SetID: 9005, FileName: "noto_hug.tgs", Emoji: "🤗", ShortName: "fadianbao_classic_faces"},
			{DocID: 900536, SetID: 9005, FileName: "noto_roll_eyes.tgs", Emoji: "🙄", ShortName: "fadianbao_classic_faces"},
			{DocID: 900537, SetID: 9005, FileName: "noto_sleeping.tgs", Emoji: "😴", ShortName: "fadianbao_classic_faces"},
			{DocID: 900538, SetID: 9005, FileName: "noto_yawn.tgs", Emoji: "🥱", ShortName: "fadianbao_classic_faces"},
			{DocID: 900539, SetID: 9005, FileName: "noto_mask.tgs", Emoji: "😷", ShortName: "fadianbao_classic_faces"},
			{DocID: 900540, SetID: 9005, FileName: "noto_cowboy.tgs", Emoji: "🤠", ShortName: "fadianbao_classic_faces"},
			{DocID: 900541, SetID: 9005, FileName: "noto_clown.tgs", Emoji: "🤡", ShortName: "fadianbao_classic_faces"},
			{DocID: 900542, SetID: 9005, FileName: "noto_ghost.tgs", Emoji: "👻", ShortName: "fadianbao_classic_faces"},
			{DocID: 900543, SetID: 9005, FileName: "noto_alien.tgs", Emoji: "👽", ShortName: "fadianbao_classic_faces"},
			{DocID: 900544, SetID: 9005, FileName: "noto_poop.tgs", Emoji: "💩", ShortName: "fadianbao_classic_faces"},
		},
	},
	{
		SetID:     9006,
		ShortName: "fadianbao_love_gestures",
		Title:     "心动爱意与点赞",
		Items: []builtinStickerDef{
			{DocID: 900601, SetID: 9006, FileName: "noto_red_heart.tgs", Emoji: "❤️", ShortName: "fadianbao_love_gestures"},
			{DocID: 900602, SetID: 9006, FileName: "noto_orange_heart.tgs", Emoji: "🧡", ShortName: "fadianbao_love_gestures"},
			{DocID: 900603, SetID: 9006, FileName: "noto_sparkling_heart.tgs", Emoji: "💖", ShortName: "fadianbao_love_gestures"},
			{DocID: 900604, SetID: 9006, FileName: "noto_two_hearts.tgs", Emoji: "💕", ShortName: "fadianbao_love_gestures"},
			{DocID: 900605, SetID: 9006, FileName: "noto_revolving_hearts.tgs", Emoji: "💞", ShortName: "fadianbao_love_gestures"},
			{DocID: 900606, SetID: 9006, FileName: "noto_broken_heart.tgs", Emoji: "💔", ShortName: "fadianbao_love_gestures"},
			{DocID: 900607, SetID: 9006, FileName: "noto_kiss_mark.tgs", Emoji: "💋", ShortName: "fadianbao_love_gestures"},
			{DocID: 900608, SetID: 9006, FileName: "noto_gift_heart.tgs", Emoji: "💝", ShortName: "fadianbao_love_gestures"},
			{DocID: 900609, SetID: 9006, FileName: "love_letter.tgs", Emoji: "💌", ShortName: "fadianbao_love_gestures"},
			{DocID: 900610, SetID: 9006, FileName: "noto_rose.tgs", Emoji: "🌹", ShortName: "fadianbao_love_gestures"},
			{DocID: 900611, SetID: 9006, FileName: "noto_thumbs_up.tgs", Emoji: "👍", ShortName: "fadianbao_love_gestures"},
			{DocID: 900612, SetID: 9006, FileName: "noto_thumbs_down.tgs", Emoji: "👎", ShortName: "fadianbao_love_gestures"},
			{DocID: 900613, SetID: 9006, FileName: "noto_clap.tgs", Emoji: "👏", ShortName: "fadianbao_love_gestures"},
			{DocID: 900614, SetID: 9006, FileName: "noto_raised_hands.tgs", Emoji: "🙌", ShortName: "fadianbao_love_gestures"},
			{DocID: 900615, SetID: 9006, FileName: "noto_pray.tgs", Emoji: "🙏", ShortName: "fadianbao_love_gestures"},
			{DocID: 900616, SetID: 9006, FileName: "noto_handshake.tgs", Emoji: "🤝", ShortName: "fadianbao_love_gestures"},
			{DocID: 900617, SetID: 9006, FileName: "noto_ok_hand.tgs", Emoji: "👌", ShortName: "fadianbao_love_gestures"},
			{DocID: 900618, SetID: 9006, FileName: "noto_victory.tgs", Emoji: "✌️", ShortName: "fadianbao_love_gestures"},
			{DocID: 900619, SetID: 9006, FileName: "noto_crossed_fingers.tgs", Emoji: "🤞", ShortName: "fadianbao_love_gestures"},
			{DocID: 900620, SetID: 9006, FileName: "noto_rock_on.tgs", Emoji: "🤘", ShortName: "fadianbao_love_gestures"},
			{DocID: 900621, SetID: 9006, FileName: "noto_muscle.tgs", Emoji: "💪", ShortName: "fadianbao_love_gestures"},
			{DocID: 900622, SetID: 9006, FileName: "noto_fist.tgs", Emoji: "👊", ShortName: "fadianbao_love_gestures"},
			{DocID: 900623, SetID: 9006, FileName: "noto_wave.tgs", Emoji: "👋", ShortName: "fadianbao_love_gestures"},
			{DocID: 900624, SetID: 9006, FileName: "raised_hand.tgs", Emoji: "✋", ShortName: "fadianbao_love_gestures"},
			{DocID: 900625, SetID: 9006, FileName: "noto_eyes.tgs", Emoji: "👀", ShortName: "fadianbao_love_gestures"},
			{DocID: 900626, SetID: 9006, FileName: "noto_see_no_evil.tgs", Emoji: "🙈", ShortName: "fadianbao_love_gestures"},
		},
	},
	{
		SetID:     9007,
		ShortName: "fadianbao_wealth_party",
		Title:     "暴富庆祝与烟花",
		Items: []builtinStickerDef{
			{DocID: 900701, SetID: 9007, FileName: "noto_money_mouth.tgs", Emoji: "🤑", ShortName: "fadianbao_wealth_party"},
			{DocID: 900702, SetID: 9007, FileName: "noto_money_wings.tgs", Emoji: "💸", ShortName: "fadianbao_wealth_party"},
			{DocID: 900703, SetID: 9007, FileName: "earn_coins.tgs", Emoji: "🪙", ShortName: "fadianbao_wealth_party"},
			{DocID: 900704, SetID: 9007, FileName: "noto_gem.tgs", Emoji: "💎", ShortName: "fadianbao_wealth_party"},
			{DocID: 900705, SetID: 9007, FileName: "noto_crown.tgs", Emoji: "👑", ShortName: "fadianbao_wealth_party"},
			{DocID: 900706, SetID: 9007, FileName: "noto_trophy.tgs", Emoji: "🏆", ShortName: "fadianbao_wealth_party"},
			{DocID: 900707, SetID: 9007, FileName: "noto_100.tgs", Emoji: "💯", ShortName: "fadianbao_wealth_party"},
			{DocID: 900708, SetID: 9007, FileName: "noto_fire.tgs", Emoji: "🔥", ShortName: "fadianbao_wealth_party"},
			{DocID: 900709, SetID: 9007, FileName: "noto_sparkles.tgs", Emoji: "✨", ShortName: "fadianbao_wealth_party"},
			{DocID: 900710, SetID: 9007, FileName: "noto_glowing_star.tgs", Emoji: "🌟", ShortName: "fadianbao_wealth_party"},
			{DocID: 900711, SetID: 9007, FileName: "noto_zap.tgs", Emoji: "⚡", ShortName: "fadianbao_wealth_party"},
			{DocID: 900712, SetID: 9007, FileName: "noto_rocket.tgs", Emoji: "🚀", ShortName: "fadianbao_wealth_party"},
			{DocID: 900713, SetID: 9007, FileName: "boost_power.tgs", Emoji: "⚡", ShortName: "fadianbao_wealth_party"},
			{DocID: 900714, SetID: 9007, FileName: "noto_tada.tgs", Emoji: "🎉", ShortName: "fadianbao_wealth_party"},
			{DocID: 900715, SetID: 9007, FileName: "noto_confetti.tgs", Emoji: "🎊", ShortName: "fadianbao_wealth_party"},
			{DocID: 900716, SetID: 9007, FileName: "noto_fireworks.tgs", Emoji: "🎆", ShortName: "fadianbao_wealth_party"},
			{DocID: 900717, SetID: 9007, FileName: "noto_balloon.tgs", Emoji: "🎈", ShortName: "fadianbao_wealth_party"},
			{DocID: 900718, SetID: 9007, FileName: "noto_gift.tgs", Emoji: "🎁", ShortName: "fadianbao_wealth_party"},
			{DocID: 900719, SetID: 9007, FileName: "gift_box.tgs", Emoji: "🎀", ShortName: "fadianbao_wealth_party"},
			{DocID: 900720, SetID: 9007, FileName: "gift_surprise.tgs", Emoji: "🎁", ShortName: "fadianbao_wealth_party"},
			{DocID: 900721, SetID: 9007, FileName: "noto_birthday.tgs", Emoji: "🎂", ShortName: "fadianbao_wealth_party"},
			{DocID: 900722, SetID: 9007, FileName: "noto_champagne.tgs", Emoji: "🍾", ShortName: "fadianbao_wealth_party"},
			{DocID: 900723, SetID: 9007, FileName: "noto_beers.tgs", Emoji: "🍻", ShortName: "fadianbao_wealth_party"},
			{DocID: 900724, SetID: 9007, FileName: "noto_clinking_glasses.tgs", Emoji: "🥂", ShortName: "fadianbao_wealth_party"},
		},
	},
	{
		SetID:     9008,
		ShortName: "fadianbao_pets_daily",
		Title:     "好奇小猴与萌宠",
		Items: []builtinStickerDef{
			{DocID: 900801, SetID: 9008, FileName: "monkey_idle1.tgs", Emoji: "🐒", ShortName: "fadianbao_pets_daily"},
			{DocID: 900802, SetID: 9008, FileName: "monkey_idle2.tgs", Emoji: "🐵", ShortName: "fadianbao_pets_daily"},
			{DocID: 900803, SetID: 9008, FileName: "monkey_curious.tgs", Emoji: "🧐", ShortName: "fadianbao_pets_daily"},
			{DocID: 900804, SetID: 9008, FileName: "monkey_peek.tgs", Emoji: "🫣", ShortName: "fadianbao_pets_daily"},
			{DocID: 900805, SetID: 9008, FileName: "monkey_shy.tgs", Emoji: "🙈", ShortName: "fadianbao_pets_daily"},
			{DocID: 900806, SetID: 9008, FileName: "monkey_watch.tgs", Emoji: "👀", ShortName: "fadianbao_pets_daily"},
			{DocID: 900807, SetID: 9008, FileName: "noto_cat.tgs", Emoji: "🐱", ShortName: "fadianbao_pets_daily"},
			{DocID: 900808, SetID: 9008, FileName: "noto_panda.tgs", Emoji: "🐼", ShortName: "fadianbao_pets_daily"},
			{DocID: 900809, SetID: 9008, FileName: "noto_bear.tgs", Emoji: "🐻", ShortName: "fadianbao_pets_daily"},
			{DocID: 900810, SetID: 9008, FileName: "noto_fox.tgs", Emoji: "🦊", ShortName: "fadianbao_pets_daily"},
			{DocID: 900811, SetID: 9008, FileName: "noto_lion.tgs", Emoji: "🦁", ShortName: "fadianbao_pets_daily"},
			{DocID: 900812, SetID: 9008, FileName: "noto_frog.tgs", Emoji: "🐸", ShortName: "fadianbao_pets_daily"},
			{DocID: 900813, SetID: 9008, FileName: "noto_unicorn.tgs", Emoji: "🦄", ShortName: "fadianbao_pets_daily"},
			{DocID: 900814, SetID: 9008, FileName: "noto_penguin.tgs", Emoji: "🐧", ShortName: "fadianbao_pets_daily"},
			{DocID: 900815, SetID: 9008, FileName: "noto_owl.tgs", Emoji: "🦉", ShortName: "fadianbao_pets_daily"},
			{DocID: 900816, SetID: 9008, FileName: "noto_hatching_chick.tgs", Emoji: "🐣", ShortName: "fadianbao_pets_daily"},
			{DocID: 900817, SetID: 9008, FileName: "noto_peacock.tgs", Emoji: "🦚", ShortName: "fadianbao_pets_daily"},
			{DocID: 900818, SetID: 9008, FileName: "noto_turtle.tgs", Emoji: "🐢", ShortName: "fadianbao_pets_daily"},
			{DocID: 900819, SetID: 9008, FileName: "noto_octopus.tgs", Emoji: "🐙", ShortName: "fadianbao_pets_daily"},
			{DocID: 900820, SetID: 9008, FileName: "noto_butterfly.tgs", Emoji: "🦋", ShortName: "fadianbao_pets_daily"},
			{DocID: 900821, SetID: 9008, FileName: "noto_bee.tgs", Emoji: "🐝", ShortName: "fadianbao_pets_daily"},
			{DocID: 900822, SetID: 9008, FileName: "noto_cherry_blossom.tgs", Emoji: "🌸", ShortName: "fadianbao_pets_daily"},
			{DocID: 900823, SetID: 9008, FileName: "noto_four_leaf_clover.tgs", Emoji: "🍀", ShortName: "fadianbao_pets_daily"},
			{DocID: 900824, SetID: 9008, FileName: "noto_rainbow.tgs", Emoji: "🌈", ShortName: "fadianbao_pets_daily"},
			{DocID: 900825, SetID: 9008, FileName: "noto_sun_face.tgs", Emoji: "🌞", ShortName: "fadianbao_pets_daily"},
			{DocID: 900826, SetID: 9008, FileName: "noto_coffee.tgs", Emoji: "☕", ShortName: "fadianbao_pets_daily"},
			{DocID: 900827, SetID: 9008, FileName: "noto_wine.tgs", Emoji: "🍷", ShortName: "fadianbao_pets_daily"},
			{DocID: 900828, SetID: 9008, FileName: "noto_burger.tgs", Emoji: "🍔", ShortName: "fadianbao_pets_daily"},
			{DocID: 900829, SetID: 9008, FileName: "noto_pizza.tgs", Emoji: "🍕", ShortName: "fadianbao_pets_daily"},
			{DocID: 900830, SetID: 9008, FileName: "noto_ramen.tgs", Emoji: "🍜", ShortName: "fadianbao_pets_daily"},
			{DocID: 900831, SetID: 9008, FileName: "noto_donut.tgs", Emoji: "🍩", ShortName: "fadianbao_pets_daily"},
			{DocID: 900832, SetID: 9008, FileName: "noto_strawberry.tgs", Emoji: "🍓", ShortName: "fadianbao_pets_daily"},
		},
	},
	{
		SetID:     9009,
		ShortName: "fadianbao_work_social",
		Title:     "职场日常与打招呼",
		Items: []builtinStickerDef{
			{DocID: 900901, SetID: 9009, FileName: "wave_hi.tgs", Emoji: "👋", ShortName: "fadianbao_work_social"},
			{DocID: 900902, SetID: 9009, FileName: "magic_link.tgs", Emoji: "🔗", ShortName: "fadianbao_work_social"},
			{DocID: 900903, SetID: 9009, FileName: "chat_group.tgs", Emoji: "💬", ShortName: "fadianbao_work_social"},
			{DocID: 900904, SetID: 9009, FileName: "clean_broom.tgs", Emoji: "🧹", ShortName: "fadianbao_work_social"},
			{DocID: 900905, SetID: 9009, FileName: "ban_hammer.tgs", Emoji: "⚖️", ShortName: "fadianbao_work_social"},
			{DocID: 900906, SetID: 9009, FileName: "timer_clock.tgs", Emoji: "⏱️", ShortName: "fadianbao_work_social"},
			{DocID: 900907, SetID: 9009, FileName: "sandclock.tgs", Emoji: "⏳", ShortName: "fadianbao_work_social"},
			{DocID: 900908, SetID: 9009, FileName: "police_car.tgs", Emoji: "🚓", ShortName: "fadianbao_work_social"},
			{DocID: 900909, SetID: 9009, FileName: "noto_notes.tgs", Emoji: "🎶", ShortName: "fadianbao_work_social"},
			{DocID: 900910, SetID: 9009, FileName: "noto_bell.tgs", Emoji: "🔔", ShortName: "fadianbao_work_social"},
		},
	},
}

// Custom Emoji Pack (SetID=9090, StickerSet.Emojis=true) for inline custom emojis (S4).
var builtinCustomEmojiPack = builtinStickerPackDef{
	SetID:         9090,
	ShortName:     "fadianbao_custom_emojis",
	Title:         "发电报动态表情",
	IsCustomEmoji: true,
	Items: []builtinStickerDef{
		{DocID: 909001, SetID: 9090, FileName: "noto_joy.tgs", Emoji: "😂", ShortName: "fadianbao_custom_emojis", IsCustomEmoji: true},
		{DocID: 909002, SetID: 9090, FileName: "noto_rofl.tgs", Emoji: "🤣", ShortName: "fadianbao_custom_emojis", IsCustomEmoji: true},
		{DocID: 909003, SetID: 9090, FileName: "noto_heart_eyes.tgs", Emoji: "😍", ShortName: "fadianbao_custom_emojis", IsCustomEmoji: true},
		{DocID: 909004, SetID: 9090, FileName: "noto_smiling_hearts.tgs", Emoji: "🥰", ShortName: "fadianbao_custom_emojis", IsCustomEmoji: true},
		{DocID: 909005, SetID: 9090, FileName: "noto_sunglasses.tgs", Emoji: "😎", ShortName: "fadianbao_custom_emojis", IsCustomEmoji: true},
		{DocID: 909006, SetID: 9090, FileName: "noto_partying.tgs", Emoji: "🥳", ShortName: "fadianbao_custom_emojis", IsCustomEmoji: true},
		{DocID: 909007, SetID: 9090, FileName: "noto_sob.tgs", Emoji: "😭", ShortName: "fadianbao_custom_emojis", IsCustomEmoji: true},
		{DocID: 909008, SetID: 9090, FileName: "noto_rage.tgs", Emoji: "😡", ShortName: "fadianbao_custom_emojis", IsCustomEmoji: true},
		{DocID: 909009, SetID: 9090, FileName: "noto_thinking.tgs", Emoji: "🤔", ShortName: "fadianbao_custom_emojis", IsCustomEmoji: true},
		{DocID: 909010, SetID: 9090, FileName: "noto_mind_blown.tgs", Emoji: "🤯", ShortName: "fadianbao_custom_emojis", IsCustomEmoji: true},
		{DocID: 909011, SetID: 9090, FileName: "noto_pleading.tgs", Emoji: "🥺", ShortName: "fadianbao_custom_emojis", IsCustomEmoji: true},
		{DocID: 909012, SetID: 9090, FileName: "noto_hug.tgs", Emoji: "🤗", ShortName: "fadianbao_custom_emojis", IsCustomEmoji: true},
		{DocID: 909013, SetID: 9090, FileName: "noto_red_heart.tgs", Emoji: "❤️", ShortName: "fadianbao_custom_emojis", IsCustomEmoji: true},
		{DocID: 909014, SetID: 9090, FileName: "noto_sparkling_heart.tgs", Emoji: "💖", ShortName: "fadianbao_custom_emojis", IsCustomEmoji: true},
		{DocID: 909015, SetID: 9090, FileName: "noto_fire.tgs", Emoji: "🔥", ShortName: "fadianbao_custom_emojis", IsCustomEmoji: true},
		{DocID: 909016, SetID: 9090, FileName: "noto_100.tgs", Emoji: "💯", ShortName: "fadianbao_custom_emojis", IsCustomEmoji: true},
		{DocID: 909017, SetID: 9090, FileName: "noto_tada.tgs", Emoji: "🎉", ShortName: "fadianbao_custom_emojis", IsCustomEmoji: true},
		{DocID: 909018, SetID: 9090, FileName: "noto_rocket.tgs", Emoji: "🚀", ShortName: "fadianbao_custom_emojis", IsCustomEmoji: true},
		{DocID: 909019, SetID: 9090, FileName: "noto_sparkles.tgs", Emoji: "✨", ShortName: "fadianbao_custom_emojis", IsCustomEmoji: true},
		{DocID: 909020, SetID: 9090, FileName: "noto_thumbs_up.tgs", Emoji: "👍", ShortName: "fadianbao_custom_emojis", IsCustomEmoji: true},
		{DocID: 909021, SetID: 9090, FileName: "noto_clap.tgs", Emoji: "👏", ShortName: "fadianbao_custom_emojis", IsCustomEmoji: true},
		{DocID: 909022, SetID: 9090, FileName: "noto_pray.tgs", Emoji: "🙏", ShortName: "fadianbao_custom_emojis", IsCustomEmoji: true},
		{DocID: 909023, SetID: 9090, FileName: "noto_handshake.tgs", Emoji: "🤝", ShortName: "fadianbao_custom_emojis", IsCustomEmoji: true},
		{DocID: 909024, SetID: 9090, FileName: "noto_money_mouth.tgs", Emoji: "🤑", ShortName: "fadianbao_custom_emojis", IsCustomEmoji: true},
		{DocID: 909025, SetID: 9090, FileName: "noto_gem.tgs", Emoji: "💎", ShortName: "fadianbao_custom_emojis", IsCustomEmoji: true},
		{DocID: 909026, SetID: 9090, FileName: "noto_crown.tgs", Emoji: "👑", ShortName: "fadianbao_custom_emojis", IsCustomEmoji: true},
		{DocID: 909027, SetID: 9090, FileName: "noto_trophy.tgs", Emoji: "🏆", ShortName: "fadianbao_custom_emojis", IsCustomEmoji: true},
		{DocID: 909028, SetID: 9090, FileName: "noto_cat.tgs", Emoji: "🐱", ShortName: "fadianbao_custom_emojis", IsCustomEmoji: true},
		{DocID: 909029, SetID: 9090, FileName: "noto_panda.tgs", Emoji: "🐼", ShortName: "fadianbao_custom_emojis", IsCustomEmoji: true},
		{DocID: 909030, SetID: 9090, FileName: "noto_coffee.tgs", Emoji: "☕", ShortName: "fadianbao_custom_emojis", IsCustomEmoji: true},
		{DocID: 909031, SetID: 9090, FileName: "noto_beers.tgs", Emoji: "🍻", ShortName: "fadianbao_custom_emojis", IsCustomEmoji: true},
		{DocID: 909032, SetID: 9090, FileName: "utya_party.tgs", Emoji: "🦆", ShortName: "fadianbao_custom_emojis", IsCustomEmoji: true},
	},
}

// Official Telegram InputStickerSetDice packs for all 6 games (🎲 🎯 🏀 ⚽ 🎳 🎰).
// Slot Machine 🎰 strictly matches official Telegram 21-document sequential layout (indices 0..20)!
var builtinDicePacks = map[string]builtinStickerPackDef{
	"🎰": {
		SetID:     9091,
		ShortName: "fadianbao_dice_slot",
		Title:     "幸运老虎机",
		Items: []builtinStickerDef{
			{DocID: 909100, SetID: 9091, FileName: "slot_back.tgs", Emoji: "#", ShortName: "fadianbao_dice_slot"},
			{DocID: 909101, SetID: 9091, FileName: "slot_back_win.tgs", Emoji: "1", ShortName: "fadianbao_dice_slot"},
			{DocID: 909102, SetID: 9091, FileName: "slot_pull.tgs", Emoji: "2", ShortName: "fadianbao_dice_slot"},
			{DocID: 909103, SetID: 9091, FileName: "slot_l_7_win.tgs", Emoji: "3", ShortName: "fadianbao_dice_slot"},
			{DocID: 909104, SetID: 9091, FileName: "slot_l_7.tgs", Emoji: "4", ShortName: "fadianbao_dice_slot"},
			{DocID: 909105, SetID: 9091, FileName: "slot_l_bar.tgs", Emoji: "5", ShortName: "fadianbao_dice_slot"},
			{DocID: 909106, SetID: 9091, FileName: "slot_l_berries.tgs", Emoji: "6", ShortName: "fadianbao_dice_slot"},
			{DocID: 909107, SetID: 9091, FileName: "slot_l_lemon.tgs", Emoji: "7", ShortName: "fadianbao_dice_slot"},
			{DocID: 909108, SetID: 9091, FileName: "slot_l_spin.tgs", Emoji: "8", ShortName: "fadianbao_dice_slot"},
			{DocID: 909109, SetID: 9091, FileName: "slot_m_7_win.tgs", Emoji: "9", ShortName: "fadianbao_dice_slot"},
			{DocID: 909110, SetID: 9091, FileName: "slot_m_7.tgs", Emoji: "10", ShortName: "fadianbao_dice_slot"},
			{DocID: 909111, SetID: 9091, FileName: "slot_m_bar.tgs", Emoji: "11", ShortName: "fadianbao_dice_slot"},
			{DocID: 909112, SetID: 9091, FileName: "slot_m_berries.tgs", Emoji: "12", ShortName: "fadianbao_dice_slot"},
			{DocID: 909113, SetID: 9091, FileName: "slot_m_lemon.tgs", Emoji: "13", ShortName: "fadianbao_dice_slot"},
			{DocID: 909114, SetID: 9091, FileName: "slot_m_spin.tgs", Emoji: "14", ShortName: "fadianbao_dice_slot"},
			{DocID: 909115, SetID: 9091, FileName: "slot_r_7_win.tgs", Emoji: "15", ShortName: "fadianbao_dice_slot"},
			{DocID: 909116, SetID: 9091, FileName: "slot_r_7.tgs", Emoji: "16", ShortName: "fadianbao_dice_slot"},
			{DocID: 909117, SetID: 9091, FileName: "slot_r_bar.tgs", Emoji: "17", ShortName: "fadianbao_dice_slot"},
			{DocID: 909118, SetID: 9091, FileName: "slot_r_berries.tgs", Emoji: "18", ShortName: "fadianbao_dice_slot"},
			{DocID: 909119, SetID: 9091, FileName: "slot_r_lemon.tgs", Emoji: "19", ShortName: "fadianbao_dice_slot"},
			{DocID: 909120, SetID: 9091, FileName: "slot_r_spin.tgs", Emoji: "20", ShortName: "fadianbao_dice_slot"},
		},
	},
	"🎲": {
		SetID:     9092,
		ShortName: "fadianbao_dice_cube",
		Title:     "幸运骰子",
		Items: []builtinStickerDef{
			{DocID: 909200, SetID: 9092, FileName: "dice_idle.tgs", Emoji: "#", ShortName: "fadianbao_dice_cube"},
			{DocID: 909201, SetID: 9092, FileName: "dice_6.tgs", Emoji: "1", ShortName: "fadianbao_dice_cube"},
			{DocID: 909202, SetID: 9092, FileName: "dice_6.tgs", Emoji: "2", ShortName: "fadianbao_dice_cube"},
			{DocID: 909203, SetID: 9092, FileName: "dice_6.tgs", Emoji: "3", ShortName: "fadianbao_dice_cube"},
			{DocID: 909204, SetID: 9092, FileName: "dice_6.tgs", Emoji: "4", ShortName: "fadianbao_dice_cube"},
			{DocID: 909205, SetID: 9092, FileName: "dice_6.tgs", Emoji: "5", ShortName: "fadianbao_dice_cube"},
			{DocID: 909206, SetID: 9092, FileName: "dice_6.tgs", Emoji: "6", ShortName: "fadianbao_dice_cube"},
		},
	},
	"🎯": {
		SetID:     9093,
		ShortName: "fadianbao_dice_dart",
		Title:     "飞镖靶心",
		Items: []builtinStickerDef{
			{DocID: 909300, SetID: 9093, FileName: "dart_idle.tgs", Emoji: "#", ShortName: "fadianbao_dice_dart"},
			{DocID: 909301, SetID: 9093, FileName: "dart_idle.tgs", Emoji: "1", ShortName: "fadianbao_dice_dart"},
			{DocID: 909302, SetID: 9093, FileName: "dart_idle.tgs", Emoji: "2", ShortName: "fadianbao_dice_dart"},
			{DocID: 909303, SetID: 9093, FileName: "dart_idle.tgs", Emoji: "3", ShortName: "fadianbao_dice_dart"},
			{DocID: 909304, SetID: 9093, FileName: "dart_idle.tgs", Emoji: "4", ShortName: "fadianbao_dice_dart"},
			{DocID: 909305, SetID: 9093, FileName: "noto_bullseye.tgs", Emoji: "5", ShortName: "fadianbao_dice_dart"},
			{DocID: 909306, SetID: 9093, FileName: "noto_bullseye.tgs", Emoji: "6", ShortName: "fadianbao_dice_dart"},
		},
	},
	"🏀": {
		SetID:     9094,
		ShortName: "fadianbao_dice_basketball",
		Title:     "趣味投篮",
		Items: []builtinStickerDef{
			{DocID: 909400, SetID: 9094, FileName: "bball_idle.tgs", Emoji: "#", ShortName: "fadianbao_dice_basketball"},
			{DocID: 909401, SetID: 9094, FileName: "bball_idle.tgs", Emoji: "1", ShortName: "fadianbao_dice_basketball"},
			{DocID: 909402, SetID: 9094, FileName: "bball_idle.tgs", Emoji: "2", ShortName: "fadianbao_dice_basketball"},
			{DocID: 909403, SetID: 9094, FileName: "bball_idle.tgs", Emoji: "3", ShortName: "fadianbao_dice_basketball"},
			{DocID: 909404, SetID: 9094, FileName: "winners.tgs", Emoji: "4", ShortName: "fadianbao_dice_basketball"},
			{DocID: 909405, SetID: 9094, FileName: "winners.tgs", Emoji: "5", ShortName: "fadianbao_dice_basketball"},
		},
	},
	"⚽": {
		SetID:     9095,
		ShortName: "fadianbao_dice_football",
		Title:     "点球射门",
		Items: []builtinStickerDef{
			{DocID: 909500, SetID: 9095, FileName: "fball_idle.tgs", Emoji: "#", ShortName: "fadianbao_dice_football"},
			{DocID: 909501, SetID: 9095, FileName: "fball_idle.tgs", Emoji: "1", ShortName: "fadianbao_dice_football"},
			{DocID: 909502, SetID: 9095, FileName: "fball_idle.tgs", Emoji: "2", ShortName: "fadianbao_dice_football"},
			{DocID: 909503, SetID: 9095, FileName: "winners.tgs", Emoji: "3", ShortName: "fadianbao_dice_football"},
			{DocID: 909504, SetID: 9095, FileName: "winners.tgs", Emoji: "4", ShortName: "fadianbao_dice_football"},
			{DocID: 909505, SetID: 9095, FileName: "winners.tgs", Emoji: "5", ShortName: "fadianbao_dice_football"},
		},
	},
	"🎳": {
		SetID:     9096,
		ShortName: "fadianbao_dice_bowling",
		Title:     "保龄球大作战",
		Items: []builtinStickerDef{
			{DocID: 909600, SetID: 9096, FileName: "bowling_idle.tgs", Emoji: "#", ShortName: "fadianbao_dice_bowling"},
			{DocID: 909601, SetID: 9096, FileName: "bowling_idle.tgs", Emoji: "1", ShortName: "fadianbao_dice_bowling"},
			{DocID: 909602, SetID: 9096, FileName: "bowling_idle.tgs", Emoji: "2", ShortName: "fadianbao_dice_bowling"},
			{DocID: 909603, SetID: 9096, FileName: "bowling_idle.tgs", Emoji: "3", ShortName: "fadianbao_dice_bowling"},
			{DocID: 909604, SetID: 9096, FileName: "bowling_idle.tgs", Emoji: "4", ShortName: "fadianbao_dice_bowling"},
			{DocID: 909605, SetID: 9096, FileName: "bowling_idle.tgs", Emoji: "5", ShortName: "fadianbao_dice_bowling"},
			{DocID: 909606, SetID: 9096, FileName: "winners.tgs", Emoji: "6", ShortName: "fadianbao_dice_bowling"},
		},
	},
}

var (
	builtinStickerByID    map[int64]builtinStickerDef
	builtinStickerByFile  map[string]builtinStickerDef
	builtinStickerBytes   map[int64][]byte
	builtinPackByID       map[int64]builtinStickerPackDef
	builtinPackByShort    map[string]builtinStickerPackDef
	builtinStickerInstall = int(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Unix())
)

type dbStickerRef struct {
	DocID         int64
	SetID         int64
	PackID        string
	Item          models.StickerItem
	IsCustomEmoji bool
}

const reactionCenterSetID int64 = 9050

var (
	defaultCenterReactionVectorThumb []byte
	reactionCenterFiles              map[string][]byte
)

// buildCenteredReactionTGS wraps an existing 512x512 gzipped Lottie (.tgs) composition inside a
// single Precomp layer scaled to scalePct% (50%) and centered at (w/2, h/2). Wrapping via a Precomp
// asset preserves every original layer's ind, parent, track matte (tt/td), masksProperties, and nested
// assets verbatim across tdesktop, Android, iOS, and Web A rlottie engines.
func buildCenteredReactionTGS(srcGzip []byte, scalePct float64) ([]byte, error) {
	if len(srcGzip) == 0 {
		return nil, fmt.Errorf("empty source tgs")
	}
	gr, err := gzip.NewReader(bytes.NewReader(srcGzip))
	if err != nil {
		return nil, fmt.Errorf("gzip open: %w", err)
	}
	rawJSON, err := io.ReadAll(gr)
	_ = gr.Close()
	if err != nil {
		return nil, fmt.Errorf("gzip read: %w", err)
	}

	var doc map[string]any
	if err := json.Unmarshal(rawJSON, &doc); err != nil {
		return nil, fmt.Errorf("json unmarshal: %w", err)
	}
	origLayers, ok := doc["layers"].([]any)
	if !ok || len(origLayers) == 0 {
		return nil, fmt.Errorf("missing lottie layers")
	}

	w := 512.0
	if v, ok := doc["w"].(float64); ok && v > 0 {
		w = v
	}
	h := 512.0
	if v, ok := doc["h"].(float64); ok && v > 0 {
		h = v
	}
	ip := 0.0
	if v, ok := doc["ip"].(float64); ok {
		ip = v
	}
	op := 60.0
	if v, ok := doc["op"].(float64); ok && v > ip {
		op = v
	}

	existingIDs := make(map[string]struct{}, 8)
	var assets []any
	if rawAssets, ok := doc["assets"].([]any); ok {
		assets = make([]any, len(rawAssets), len(rawAssets)+1)
		copy(assets, rawAssets)
		for _, a := range rawAssets {
			if am, ok := a.(map[string]any); ok {
				if idStr, ok := am["id"].(string); ok {
					existingIDs[idStr] = struct{}{}
				}
			}
		}
	} else {
		assets = make([]any, 0, 1)
	}

	refID := "fdb_center_src"
	for idx := 2; ; idx++ {
		if _, taken := existingIDs[refID]; !taken {
			break
		}
		refID = fmt.Sprintf("fdb_center_src_%d", idx)
	}
	assets = append(assets, map[string]any{
		"id":     refID,
		"layers": origLayers,
	})
	doc["assets"] = assets

	cx := w / 2.0
	cy := h / 2.0
	doc["layers"] = []any{
		map[string]any{
			"ddd":   0,
			"ind":   1,
			"ty":    0,
			"nm":    "fdb_center_wrap",
			"refId": refID,
			"sr":    1,
			"ks": map[string]any{
				"o": map[string]any{"a": 0, "k": 100},
				"r": map[string]any{"a": 0, "k": 0},
				"p": map[string]any{"a": 0, "k": []float64{cx, cy, 0}},
				"a": map[string]any{"a": 0, "k": []float64{cx, cy, 0}},
				"s": map[string]any{"a": 0, "k": []float64{scalePct, scalePct, 100}},
			},
			"ao": 0,
			"w":  w,
			"h":  h,
			"ip": ip,
			"op": op,
			"st": ip,
			"bm": 0,
		},
	}

	outJSON, err := json.Marshal(doc)
	if err != nil {
		return nil, fmt.Errorf("json marshal: %w", err)
	}
	var buf bytes.Buffer
	gw, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if err != nil {
		return nil, fmt.Errorf("gzip writer: %w", err)
	}
	if _, err := gw.Write(outJSON); err != nil {
		_ = gw.Close()
		return nil, fmt.Errorf("gzip write: %w", err)
	}
	if err := gw.Close(); err != nil {
		return nil, fmt.Errorf("gzip close: %w", err)
	}
	return buf.Bytes(), nil
}

type reactionOverlayFS struct {
	base fs.FS
}

func (o reactionOverlayFS) Open(name string) (fs.File, error) {
	if data, ok := reactionCenterFiles[name]; ok {
		return &memStickerFile{name: name, data: data, r: bytes.NewReader(data)}, nil
	}
	return o.base.Open(name)
}

func (o reactionOverlayFS) ReadFile(name string) ([]byte, error) {
	if data, ok := reactionCenterFiles[name]; ok {
		return append([]byte(nil), data...), nil
	}
	return fs.ReadFile(o.base, name)
}

type memStickerFile struct {
	name string
	data []byte
	r    *bytes.Reader
}

func (f *memStickerFile) Stat() (fs.FileInfo, error) {
	return memStickerFileInfo{name: f.name, size: int64(len(f.data))}, nil
}
func (f *memStickerFile) Read(p []byte) (int, error) { return f.r.Read(p) }
func (f *memStickerFile) Close() error               { return nil }

type memStickerFileInfo struct {
	name string
	size int64
}

func (fi memStickerFileInfo) Name() string       { return fi.name }
func (fi memStickerFileInfo) Size() int64        { return fi.size }
func (fi memStickerFileInfo) Mode() fs.FileMode  { return 0o444 }
func (fi memStickerFileInfo) ModTime() time.Time { return time.Unix(int64(builtinStickerInstall), 0).UTC() }
func (fi memStickerFileInfo) IsDir() bool        { return false }
func (fi memStickerFileInfo) Sys() any           { return nil }

func init() {
	// Smooth 512x512 circular vector outline for .tgs PhotoPathSize thumbs (required by Android isAnimatedStickerDocument).
	defaultStickerVectorThumb = encodeTelegramSVGPath("256,64C362,64,448,150,448,256C448,362,362,448,256,448C150,448,64,362,64,256C64,150,150,64,256,64")
	// 50%-centered circular SVG outline matching the 50%-scaled center_icon safe area.
	defaultCenterReactionVectorThumb = encodeTelegramSVGPath("256,160C309,160,352,203,352,256C352,309,309,352,256,352C203,352,160,309,160,256C160,203,203,160,256,160")

	builtinStickerByID = make(map[int64]builtinStickerDef, 320)
	builtinStickerByFile = make(map[string]builtinStickerDef, 256)
	builtinStickerBytes = make(map[int64][]byte, 320)
	builtinPackByID = make(map[int64]builtinStickerPackDef, len(builtinStickerPacks)+8)
	builtinPackByShort = make(map[string]builtinStickerPackDef, len(builtinStickerPacks)+8)
	reactionCenterFiles = make(map[string][]byte, len(builtinReactionsList))

	registerPack := func(p builtinStickerPackDef, registerByFile bool) {
		builtinPackByID[p.SetID] = p
		builtinPackByShort[p.ShortName] = p
		for _, item := range p.Items {
			builtinStickerByID[item.DocID] = item
			if registerByFile {
				if _, exists := builtinStickerByFile[item.FileName]; !exists {
					builtinStickerByFile[item.FileName] = item
				}
			}
			if raw, err := builtinStickersFS.ReadFile("stickers_tgs/" + item.FileName); err == nil {
				builtinStickerBytes[item.DocID] = raw
			}
		}
	}

	for _, p := range builtinStickerPacks {
		registerPack(p, true)
	}
	registerPack(builtinCustomEmojiPack, false)
	for _, dp := range builtinDicePacks {
		registerPack(dp, false)
	}

	// Pre-generate canonical 50%-centered reaction center_icon .tgs payloads (DocIDs 905001..905018).
	for _, r := range builtinReactionsList {
		if r.CenterDocID == 0 {
			continue
		}
		srcRaw := builtinStickerBytes[r.DocID]
		if len(srcRaw) == 0 {
			continue
		}
		centeredRaw, err := buildCenteredReactionTGS(srcRaw, 50.0)
		if err != nil || len(centeredRaw) == 0 {
			continue
		}
		fname := fmt.Sprintf("%d.tgs", r.CenterDocID)
		builtinStickerByID[r.CenterDocID] = builtinStickerDef{
			DocID:     r.CenterDocID,
			SetID:     reactionCenterSetID,
			FileName:  fname,
			Emoji:     r.Emoji,
			ShortName: "fadianbao_reaction_centers",
		}
		builtinStickerBytes[r.CenterDocID] = centeredRaw
		reactionCenterFiles[fname] = centeredRaw
	}
}

// BuiltinStickersFS returns the sub-filesystem rooted at stickers_tgs/ (plus generated 9050xx.tgs
// centered reaction center_icon assets) for HTTP serving via /api/v1/stickers/builtin/{file}.
func BuiltinStickersFS() fs.FS {
	sub, err := fs.Sub(builtinStickersFS, "stickers_tgs")
	if err != nil {
		return reactionOverlayFS{base: builtinStickersFS}
	}
	return reactionOverlayFS{base: sub}
}

// BuiltinStickerPacksForAPI returns built-in animated sticker packs formatted for Web/Admin HTTP APIs.
func BuiltinStickerPacksForAPI() []models.StickerPack {
	out := make([]models.StickerPack, 0, len(builtinStickerPacks)+1)
	convert := func(p builtinStickerPackDef) models.StickerPack {
		items := make([]models.StickerItem, 0, len(p.Items))
		for _, it := range p.Items {
			items = append(items, models.StickerItem{
				ID:       strconv.FormatInt(it.DocID, 10),
				Emoji:    it.Emoji,
				Format:   "tgs",
				MediaURL: "/api/v1/stickers/builtin/" + it.FileName,
				FileName: it.FileName,
			})
		}
		return models.StickerPack{
			PackID:        "builtin_" + p.ShortName,
			OwnerUID:      "system",
			Title:         p.Title,
			ShortName:     p.ShortName,
			IsPublic:      true,
			IsCustomEmoji: p.IsCustomEmoji,
			Items:         items,
			CreatedAt:     time.Unix(int64(builtinStickerInstall), 0).UTC(),
		}
	}
	for _, p := range builtinStickerPacks {
		out = append(out, convert(p))
	}
	out = append(out, convert(builtinCustomEmojiPack))
	return out
}

func (g *Gateway) buildStickerDocument(item builtinStickerDef, dcID int) *tg.Document {
	if dcID <= 0 {
		dcID = g.dcID
	}
	raw := builtinStickerBytes[item.DocID]
	setHash := g.idMap.AccessHash("stickerset", item.SetID)
	var attrs []tg.DocumentAttributeClass
	if item.IsCustomEmoji {
		attrs = []tg.DocumentAttributeClass{
			&tg.DocumentAttributeImageSize{W: 512, H: 512},
			&tg.DocumentAttributeCustomEmoji{
				Free: true,
				Alt:  item.Emoji,
				Stickerset: &tg.InputStickerSetID{
					ID:         item.SetID,
					AccessHash: setHash,
				},
			},
			&tg.DocumentAttributeFilename{FileName: item.FileName},
		}
	} else {
		var stickerSet tg.InputStickerSetClass = &tg.InputStickerSetID{
			ID:         item.SetID,
			AccessHash: setHash,
		}
		if item.SetID == reactionCenterSetID {
			stickerSet = &tg.InputStickerSetEmpty{}
		}
		attrs = []tg.DocumentAttributeClass{
			&tg.DocumentAttributeImageSize{W: 512, H: 512},
			&tg.DocumentAttributeSticker{
				Alt:        item.Emoji,
				Stickerset: stickerSet,
			},
			&tg.DocumentAttributeFilename{FileName: item.FileName},
		}
	}
	doc := &tg.Document{
		ID:            item.DocID,
		AccessHash:    g.idMap.AccessHash("sticker", item.DocID),
		FileReference: []byte("fdb-stk"),
		Date:          builtinStickerInstall,
		MimeType:      "application/x-tgsticker",
		Size:          int64(len(raw)),
		DCID:          dcID,
		Attributes:    attrs,
	}
	// Mandatory Telegram compressed SVG vector outline thumb so Android MessageObject.isAnimatedStickerDocument
	// (!document.thumbs.isEmpty()) renders .tgs as native 60fps animated stickers!
	vecThumb := defaultStickerVectorThumb
	if item.SetID == reactionCenterSetID && len(defaultCenterReactionVectorThumb) > 0 {
		vecThumb = defaultCenterReactionVectorThumb
	}
	if len(vecThumb) > 0 {
		doc.SetThumbs([]tg.PhotoSizeClass{
			&tg.PhotoPathSize{
				Type:  "j",
				Bytes: append([]byte(nil), vecThumb...),
			},
		})
	}
	return doc
}

const builtinStickerPackRevision = 11 // Round 10b: restored Lottie x-axes/easings + Frame-0 visibility across all 282 stickers

func builtinPackContentHash(p builtinStickerPackDef) int {
	h := fnv.New32a()
	_, _ = h.Write([]byte(fmt.Sprintf("v%d:%d:%s:%d;", builtinStickerPackRevision, p.SetID, p.ShortName, len(p.Items))))
	for _, it := range p.Items {
		_, _ = h.Write([]byte(fmt.Sprintf("%d:%s:", it.DocID, it.FileName)))
		if raw := builtinStickerBytes[it.DocID]; len(raw) > 0 {
			_, _ = h.Write(raw)
		}
	}
	v := int(h.Sum32() & 0x7fffffff)
	if v == 0 {
		v = int(p.SetID*1000 + int64(len(p.Items)) + builtinStickerPackRevision)
	}
	return v
}

func (g *Gateway) buildStickerSetMeta(p builtinStickerPackDef, dcID int) tg.StickerSet {
	if dcID <= 0 {
		dcID = g.dcID
	}
	s := tg.StickerSet{
		Official:   true,
		Emojis:     p.IsCustomEmoji,
		ID:         p.SetID,
		AccessHash: g.idMap.AccessHash("stickerset", p.SetID),
		Title:      p.Title,
		ShortName:  p.ShortName,
		Count:      len(p.Items),
		Hash:       builtinPackContentHash(p),
	}
	s.SetInstalledDate(builtinStickerInstall)
	s.SetThumbDCID(dcID)
	if len(p.Items) > 0 {
		s.SetThumbDocumentID(p.Items[0].DocID)
	}
	return s
}

func (g *Gateway) buildAllStickerSets(dcID int) []tg.StickerSet {
	out := make([]tg.StickerSet, 0, len(builtinStickerPacks))
	for _, p := range builtinStickerPacks {
		out = append(out, g.buildStickerSetMeta(p, dcID))
	}
	return out
}

func dbStickerSetID(packID string) int64 {
	return fnvPositive64("dbstickerset", packID, 800_000_000, 100_000_000)
}

func dbStickerDocID(packID, itemID string) int64 {
	return fnvPositive64("dbsticker", packID+":"+itemID, 8_000_000_000, 1_000_000_000)
}

func dbStickerShortName(pack models.StickerPack) string {
	sn := strings.TrimSpace(pack.ShortName)
	if sn != "" {
		return sn
	}
	clean := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' {
			return r
		}
		return '_'
	}, pack.PackID)
	if clean == "" {
		clean = "pack"
	}
	return "fdb_db_" + clean
}

func stickerMimeAndFilename(item models.StickerItem) (mimeType, fileName string, isTGS, isVideo bool) {
	fmtLower := strings.ToLower(strings.TrimSpace(item.Format))
	if fmtLower == "" {
		low := strings.ToLower(item.MediaURL + " " + item.FileName)
		switch {
		case strings.Contains(low, ".tgs"):
			fmtLower = "tgs"
		case strings.Contains(low, ".webm"):
			fmtLower = "webm"
		case strings.Contains(low, ".gif"):
			fmtLower = "gif"
		case strings.Contains(low, ".png"):
			fmtLower = "png"
		default:
			fmtLower = "webp"
		}
	}
	fileName = strings.TrimSpace(item.FileName)
	switch fmtLower {
	case "tgs", "lottie_json":
		mimeType = "application/x-tgsticker"
		isTGS = true
		if fileName == "" {
			fileName = item.ID + ".tgs"
		}
	case "webm":
		mimeType = "video/webm"
		isVideo = true
		if fileName == "" {
			fileName = item.ID + ".webm"
		}
	case "gif":
		mimeType = "image/gif"
		if fileName == "" {
			fileName = item.ID + ".gif"
		}
	case "png":
		mimeType = "image/png"
		if fileName == "" {
			fileName = item.ID + ".png"
		}
	default:
		mimeType = "image/webp"
		if fileName == "" {
			fileName = item.ID + ".webp"
		}
	}
	return mimeType, fileName, isTGS, isVideo
}

func (g *Gateway) readDBStickerBytes(ctx context.Context, item models.StickerItem) ([]byte, string) {
	u := strings.TrimSpace(item.MediaURL)
	if idx := strings.Index(u, "/api/v1/stickers/builtin/"); idx >= 0 {
		fname := strings.TrimSpace(u[idx+len("/api/v1/stickers/builtin/"):])
		if q := strings.IndexAny(fname, "?#/"); q >= 0 {
			fname = fname[:q]
		}
		if raw, err := builtinStickersFS.ReadFile("stickers_tgs/" + fname); err == nil {
			return raw, "application/x-tgsticker"
		}
	}
	if fid := extractMediaFileIDFromURL(u); fid != "" && g.store != nil {
		if mf, err := g.store.GetMediaFile(ctx, fid); err == nil && mf != nil {
			mediaDir := g.cfg.MediaDir
			if mediaDir == "" {
				mediaDir = "./media"
			}
			fullPath := filepath.Join(mediaDir, filepath.FromSlash(mf.StorageKey))
			if raw, err := os.ReadFile(fullPath); err == nil {
				return raw, mf.MimeType
			}
			if g.apiSrv != nil && strings.TrimSpace(mf.StorageKey) != "" {
				if raw, oErr := g.apiSrv.ReadMediaBytesFromOSS(ctx, mf.StorageKey, 4<<20); oErr == nil && len(raw) > 0 {
					return raw, mf.MimeType
				}
			}
		}
	}
	return nil, ""
}

func (g *Gateway) buildDBStickerDocument(ctx context.Context, ref dbStickerRef, dcID int) *tg.Document {
	if dcID <= 0 {
		dcID = g.dcID
	}
	mimeType, fileName, isTGS, isVideo := stickerMimeAndFilename(ref.Item)
	var sizeBytes int64
	if raw, detectedMime := g.readDBStickerBytes(ctx, ref.Item); len(raw) > 0 {
		sizeBytes = int64(len(raw))
		if detectedMime != "" && !isTGS && !isVideo {
			mimeType = detectedMime
		}
	}
	if sizeBytes <= 0 {
		sizeBytes = 4096
	}
	emoji := strings.TrimSpace(ref.Item.Emoji)
	if emoji == "" {
		emoji = "😀"
	}
	setHash := g.idMap.AccessHash("stickerset", ref.SetID)
	attrs := []tg.DocumentAttributeClass{
		&tg.DocumentAttributeImageSize{W: 512, H: 512},
	}
	if isVideo {
		attrs = append(attrs, &tg.DocumentAttributeVideo{Duration: 3, W: 512, H: 512})
	}
	if ref.IsCustomEmoji {
		attrs = append(attrs, &tg.DocumentAttributeCustomEmoji{
			Free: true,
			Alt:  emoji,
			Stickerset: &tg.InputStickerSetID{
				ID:         ref.SetID,
				AccessHash: setHash,
			},
		})
	} else {
		attrs = append(attrs, &tg.DocumentAttributeSticker{
			Alt: emoji,
			Stickerset: &tg.InputStickerSetID{
				ID:         ref.SetID,
				AccessHash: setHash,
			},
		})
	}
	attrs = append(attrs, &tg.DocumentAttributeFilename{FileName: fileName})
	doc := &tg.Document{
		ID:            ref.DocID,
		AccessHash:    g.idMap.AccessHash("sticker", ref.DocID),
		FileReference: []byte("fdb-dbstk"),
		Date:          builtinStickerInstall,
		MimeType:      mimeType,
		Size:          sizeBytes,
		DCID:          dcID,
		Attributes:    attrs,
	}
	if isTGS && len(defaultStickerVectorThumb) > 0 {
		doc.SetThumbs([]tg.PhotoSizeClass{
			&tg.PhotoPathSize{
				Type:  "j",
				Bytes: append([]byte(nil), defaultStickerVectorThumb...),
			},
		})
	}
	return doc
}

func (g *Gateway) buildDBStickerSetMeta(pack models.StickerPack, setID int64, firstDocID int64, dcID int) tg.StickerSet {
	if dcID <= 0 {
		dcID = g.dcID
	}
	installed := int(pack.CreatedAt.Unix())
	if installed <= 0 {
		installed = builtinStickerInstall
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(pack.PackID))
	_, _ = h.Write([]byte("|"))
	_, _ = h.Write([]byte(pack.Title))
	for _, it := range pack.Items {
		_, _ = h.Write([]byte("|"))
		_, _ = h.Write([]byte(it.ID))
		_, _ = h.Write([]byte(":"))
		_, _ = h.Write([]byte(it.Emoji))
		_, _ = h.Write([]byte(":"))
		_, _ = h.Write([]byte(it.MediaURL))
	}
	setHash := int(h.Sum32() & 0x7fffffff)
	if setHash == 0 {
		setHash = 1
	}
	s := tg.StickerSet{
		Official:   pack.IsPublic,
		Emojis:     pack.IsCustomEmoji,
		ID:         setID,
		AccessHash: g.idMap.AccessHash("stickerset", setID),
		Title:      pack.Title,
		ShortName:  dbStickerShortName(pack),
		Count:      len(pack.Items),
		Hash:       setHash,
	}
	s.SetInstalledDate(installed)
	s.SetThumbDCID(dcID)
	if firstDocID > 0 {
		s.SetThumbDocumentID(firstDocID)
	}
	return s
}

func (g *Gateway) buildDBMessagesStickerSet(ctx context.Context, pack models.StickerPack, dcID int) *tg.MessagesStickerSet {
	setID := dbStickerSetID(pack.PackID)
	docs := make([]tg.DocumentClass, 0, len(pack.Items))
	packs := make([]tg.StickerPack, 0, len(pack.Items))
	var firstDocID int64
	g.dbStickerMu.Lock()
	g.dbStickerBySetID[setID] = pack
	g.dbStickerByShort[strings.ToLower(dbStickerShortName(pack))] = pack
	for _, it := range pack.Items {
		docID := dbStickerDocID(pack.PackID, it.ID)
		if firstDocID == 0 {
			firstDocID = docID
		}
		ref := dbStickerRef{
			DocID:         docID,
			SetID:         setID,
			PackID:        pack.PackID,
			Item:          it,
			IsCustomEmoji: pack.IsCustomEmoji,
		}
		g.dbStickerByDocID[docID] = ref
		emoji := strings.TrimSpace(it.Emoji)
		if emoji == "" {
			emoji = "😀"
		}
		packs = append(packs, tg.StickerPack{
			Emoticon:  emoji,
			Documents: []int64{docID},
		})
	}
	g.dbStickerMu.Unlock()
	for _, it := range pack.Items {
		docID := dbStickerDocID(pack.PackID, it.ID)
		ref := dbStickerRef{
			DocID:         docID,
			SetID:         setID,
			PackID:        pack.PackID,
			Item:          it,
			IsCustomEmoji: pack.IsCustomEmoji,
		}
		docs = append(docs, g.buildDBStickerDocument(ctx, ref, dcID))
	}
	return &tg.MessagesStickerSet{
		Set:       g.buildDBStickerSetMeta(pack, setID, firstDocID, dcID),
		Packs:     packs,
		Documents: docs,
	}
}

func (g *Gateway) refreshDBStickerCache(ctx context.Context, userUID string) []models.StickerPack {
	if g.store == nil {
		return nil
	}
	dbPacks, err := g.store.ListStickerPacks(ctx, userUID)
	if err != nil {
		return nil
	}
	g.dbStickerMu.Lock()
	for _, pack := range dbPacks {
		setID := dbStickerSetID(pack.PackID)
		g.dbStickerBySetID[setID] = pack
		g.dbStickerByShort[strings.ToLower(dbStickerShortName(pack))] = pack
		for _, it := range pack.Items {
			docID := dbStickerDocID(pack.PackID, it.ID)
			g.dbStickerByDocID[docID] = dbStickerRef{
				DocID:         docID,
				SetID:         setID,
				PackID:        pack.PackID,
				Item:          it,
				IsCustomEmoji: pack.IsCustomEmoji,
			}
		}
	}
	g.dbStickerMu.Unlock()
	return dbPacks
}

func (g *Gateway) buildAllStickerSetsMerged(ctx context.Context, userUID string, dcID int, customEmojiOnly bool) ([]tg.StickerSet, int64) {
	var sets []tg.StickerSet
	if customEmojiOnly {
		sets = append(sets, g.buildStickerSetMeta(builtinCustomEmojiPack, dcID))
	} else {
		sets = append(sets, g.buildAllStickerSets(dcID)...)
	}
	dbPacks := g.refreshDBStickerCache(ctx, userUID)
	for _, pack := range dbPacks {
		if pack.IsCustomEmoji != customEmojiOnly || len(pack.Items) == 0 {
			continue
		}
		setID := dbStickerSetID(pack.PackID)
		firstDocID := dbStickerDocID(pack.PackID, pack.Items[0].ID)
		sets = append(sets, g.buildDBStickerSetMeta(pack, setID, firstDocID, dcID))
	}
	return sets, computeStickerSetsHash(sets)
}

// combineInt64Hash implements Telegram's official 64-bit xorshift rolling hash used by
// messages.getAllStickers / Telegram-iOS SynchronizeInstalledStickerPacksOperation.
func combineInt64Hash(acc uint64, val uint64) uint64 {
	acc ^= acc >> 21
	acc ^= acc << 35
	acc ^= acc >> 4
	acc += val
	return acc
}

func computeStickerSetsHash(sets []tg.StickerSet) int64 {
	var acc uint64
	for _, s := range sets {
		acc = combineInt64Hash(acc, uint64(uint32(s.Hash)))
	}
	return int64(acc)
}

func (g *Gateway) buildMessagesStickerSet(p builtinStickerPackDef, dcID int) *tg.MessagesStickerSet {
	docs := make([]tg.DocumentClass, 0, len(p.Items))
	packs := make([]tg.StickerPack, 0, len(p.Items))
	for _, item := range p.Items {
		docs = append(docs, g.buildStickerDocument(item, dcID))
		packs = append(packs, tg.StickerPack{
			Emoticon:  item.Emoji,
			Documents: []int64{item.DocID},
		})
	}
	return &tg.MessagesStickerSet{
		Set:       g.buildStickerSetMeta(p, dcID),
		Packs:     packs,
		Documents: docs,
	}
}

func (g *Gateway) buildAnimatedEmojiStickerSet(dcID int) *tg.MessagesStickerSet {
	allItems := make([]builtinStickerDef, 0, 200)
	for _, p := range builtinStickerPacks {
		allItems = append(allItems, p.Items...)
	}
	setID := int64(9099)
	setHash := g.idMap.AccessHash("stickerset", setID)
	docs := make([]tg.DocumentClass, 0, len(allItems))
	packs := make([]tg.StickerPack, 0, len(allItems))
	for _, item := range allItems {
		docs = append(docs, g.buildStickerDocument(item, dcID))
		packs = append(packs, tg.StickerPack{
			Emoticon:  item.Emoji,
			Documents: []int64{item.DocID},
		})
	}
	meta := tg.StickerSet{
		Official:   true,
		ID:         setID,
		AccessHash: setHash,
		Title:      "发电报动态大表情",
		ShortName:  "fadianbao_animated_emoji",
		Count:      len(allItems),
		Hash:       909900 + len(allItems) + builtinStickerPackRevision*10000,
	}
	return &tg.MessagesStickerSet{
		Set:       meta,
		Packs:     packs,
		Documents: docs,
	}
}

func (g *Gateway) resolveStickerSetRequest(ctx context.Context, userUID string, in tg.InputStickerSetClass, dcID int) (*tg.MessagesStickerSet, bool) {
	switch s := in.(type) {
	case *tg.InputStickerSetID:
		if p, ok := builtinPackByID[s.ID]; ok {
			return g.buildMessagesStickerSet(p, dcID), true
		}
		if s.ID == 9099 {
			return g.buildAnimatedEmojiStickerSet(dcID), true
		}
		g.refreshDBStickerCache(ctx, userUID)
		g.dbStickerMu.RLock()
		pack, ok := g.dbStickerBySetID[s.ID]
		g.dbStickerMu.RUnlock()
		if ok {
			return g.buildDBMessagesStickerSet(ctx, pack, dcID), true
		}
	case *tg.InputStickerSetShortName:
		if p, ok := builtinPackByShort[s.ShortName]; ok {
			return g.buildMessagesStickerSet(p, dcID), true
		}
		if s.ShortName == "fadianbao_animated_emoji" {
			return g.buildAnimatedEmojiStickerSet(dcID), true
		}
		g.refreshDBStickerCache(ctx, userUID)
		g.dbStickerMu.RLock()
		pack, ok := g.dbStickerByShort[strings.ToLower(strings.TrimSpace(s.ShortName))]
		g.dbStickerMu.RUnlock()
		if ok {
			return g.buildDBMessagesStickerSet(ctx, pack, dcID), true
		}
	case *tg.InputStickerSetAnimatedEmoji:
		return g.buildAnimatedEmojiStickerSet(dcID), true
	case *tg.InputStickerSetDice:
		emo := strings.TrimSpace(s.Emoticon)
		if dp, ok := builtinDicePacks[emo]; ok {
			return g.buildMessagesStickerSet(dp, dcID), true
		}
		if dp, ok := builtinDicePacks["🎲"]; ok {
			return g.buildMessagesStickerSet(dp, dcID), true
		}
	case *tg.InputStickerSetEmojiDefaultStatuses, *tg.InputStickerSetEmojiGenericAnimations, *tg.InputStickerSetEmojiChannelDefaultStatuses:
		return g.buildMessagesStickerSet(builtinCustomEmojiPack, dcID), true
	}
	return nil, false
}

func (g *Gateway) lookupAnyStickerDocument(ctx context.Context, userUID string, docID int64, dcID int) (*tg.Document, bool) {
	if item, ok := builtinStickerByID[docID]; ok {
		return g.buildStickerDocument(item, dcID), true
	}
	g.dbStickerMu.RLock()
	ref, ok := g.dbStickerByDocID[docID]
	g.dbStickerMu.RUnlock()
	if !ok {
		g.refreshDBStickerCache(ctx, userUID)
		g.dbStickerMu.RLock()
		ref, ok = g.dbStickerByDocID[docID]
		g.dbStickerMu.RUnlock()
	}
	if ok {
		return g.buildDBStickerDocument(ctx, ref, dcID), true
	}
	return nil, false
}

func (g *Gateway) lookupDBStickerBytes(ctx context.Context, docID int64) ([]byte, bool) {
	g.dbStickerMu.RLock()
	ref, ok := g.dbStickerByDocID[docID]
	g.dbStickerMu.RUnlock()
	if !ok {
		g.refreshDBStickerCache(ctx, "")
		g.dbStickerMu.RLock()
		ref, ok = g.dbStickerByDocID[docID]
		g.dbStickerMu.RUnlock()
	}
	if !ok {
		return nil, false
	}
	raw, _ := g.readDBStickerBytes(ctx, ref.Item)
	return raw, len(raw) > 0
}

func lookupBuiltinStickerBytes(docID int64) ([]byte, bool) {
	b, ok := builtinStickerBytes[docID]
	return b, ok && len(b) > 0
}

func lookupBuiltinStickerByPayload(payload map[string]any) (builtinStickerDef, bool) {
	if rawID, ok := payload["sticker_id"]; ok {
		switch v := rawID.(type) {
		case string:
			var id int64
			if _, err := fmt.Sscanf(strings.TrimSpace(v), "%d", &id); err == nil {
				if item, ok := builtinStickerByID[id]; ok {
					return item, true
				}
			}
		case float64:
			if item, ok := builtinStickerByID[int64(v)]; ok {
				return item, true
			}
		}
	}
	if u, _ := payload["sticker_url"].(string); u != "" {
		parts := strings.Split(strings.TrimSpace(u), "/")
		fname := parts[len(parts)-1]
		if item, ok := builtinStickerByFile[fname]; ok {
			return item, true
		}
	}
	return builtinStickerDef{}, false
}
