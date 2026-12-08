package mtproto

import (
	"embed"
	"fmt"
	"strings"
	"time"

	"github.com/gotd/td/tg"
)

//go:embed stickers_tgs/*.tgs
var builtinStickersFS embed.FS

type builtinStickerDef struct {
	DocID     int64  // 900101..900310 (aligned 1:1 with Web Client BUILTIN_STICKER_BY_ID!)
	SetID     int64  // 9001..9003
	FileName  string // e.g., greeting.tgs
	Emoji     string
	ShortName string
}

type builtinStickerPackDef struct {
	SetID     int64
	ShortName string
	Title     string
	Items     []builtinStickerDef
}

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

func init() {
	builtinStickerByID = make(map[int64]builtinStickerDef, 32)
	builtinStickerByFile = make(map[string]builtinStickerDef, 32)
	builtinStickerBytes = make(map[int64][]byte, 32)
	builtinPackByID = make(map[int64]builtinStickerPackDef, len(builtinStickerPacks))
	builtinPackByShort = make(map[string]builtinStickerPackDef, len(builtinStickerPacks))
	for _, p := range builtinStickerPacks {
		builtinPackByID[p.SetID] = p
		builtinPackByShort[p.ShortName] = p
		for _, item := range p.Items {
			builtinStickerByID[item.DocID] = item
			builtinStickerByFile[item.FileName] = item
			if raw, err := builtinStickersFS.ReadFile("stickers_tgs/" + item.FileName); err == nil {
				builtinStickerBytes[item.DocID] = raw
			}
		}
	}
}

func (g *Gateway) buildStickerDocument(item builtinStickerDef, dcID int) *tg.Document {
	if dcID <= 0 {
		dcID = g.dcID
	}
	raw := builtinStickerBytes[item.DocID]
	setHash := g.idMap.AccessHash("stickerset", item.SetID)
	doc := &tg.Document{
		ID:            item.DocID,
		AccessHash:    g.idMap.AccessHash("sticker", item.DocID),
		FileReference: []byte("fdb-stk"),
		Date:          builtinStickerInstall,
		MimeType:      "application/x-tgsticker",
		Size:          int64(len(raw)),
		DCID:          dcID,
		Attributes: []tg.DocumentAttributeClass{
			&tg.DocumentAttributeImageSize{W: 512, H: 512},
			&tg.DocumentAttributeSticker{
				Alt: item.Emoji,
				Stickerset: &tg.InputStickerSetID{
					ID:         item.SetID,
					AccessHash: setHash,
				},
			},
			&tg.DocumentAttributeFilename{FileName: item.FileName},
		},
	}
	return doc
}

func (g *Gateway) buildStickerSetMeta(p builtinStickerPackDef, dcID int) tg.StickerSet {
	if dcID <= 0 {
		dcID = g.dcID
	}
	s := tg.StickerSet{
		Official:   true,
		ID:         p.SetID,
		AccessHash: g.idMap.AccessHash("stickerset", p.SetID),
		Title:      p.Title,
		ShortName:  p.ShortName,
		Count:      len(p.Items),
		Hash:       int(p.SetID*100 + int64(len(p.Items))),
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
	allItems := make([]builtinStickerDef, 0, 32)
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
		Hash:       909930,
	}
	return &tg.MessagesStickerSet{
		Set:       meta,
		Packs:     packs,
		Documents: docs,
	}
}

func (g *Gateway) resolveStickerSetRequest(in tg.InputStickerSetClass, dcID int) (*tg.MessagesStickerSet, bool) {
	switch s := in.(type) {
	case *tg.InputStickerSetID:
		if p, ok := builtinPackByID[s.ID]; ok {
			return g.buildMessagesStickerSet(p, dcID), true
		}
		if s.ID == 9099 {
			return g.buildAnimatedEmojiStickerSet(dcID), true
		}
	case *tg.InputStickerSetShortName:
		if p, ok := builtinPackByShort[s.ShortName]; ok {
			return g.buildMessagesStickerSet(p, dcID), true
		}
		if s.ShortName == "fadianbao_animated_emoji" {
			return g.buildAnimatedEmojiStickerSet(dcID), true
		}
	case *tg.InputStickerSetAnimatedEmoji:
		return g.buildAnimatedEmojiStickerSet(dcID), true
	case *tg.InputStickerSetDice:
		if p, ok := builtinPackByID[9002]; ok {
			return g.buildMessagesStickerSet(p, dcID), true
		}
	}
	return nil, false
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
