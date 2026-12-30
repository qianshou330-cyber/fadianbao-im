package mtproto

import (
	"context"
	"sort"
	"strconv"
	"strings"
	"time"

	"fadianbao/server/internal/api"

	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

// validateMTProtoMessageAndEntities enforces the same Round 13 (v4.6.4) anti-bomb limits
// as REST: text<=4096 runes, caption<=1024 runes, entities<=100 with UTF-16 offset/length
// bounds checking, and text_url scheme allowlist (http/https/fdb/mailto).
func validateMTProtoMessageAndEntities(text string, hasMedia bool, entities []tg.MessageEntityClass) error {
	if code, _ := api.ValidateMessageLength(text, hasMedia); code != "" {
		return tgerr.New(400, "MESSAGE_TOO_LONG")
	}
	if len(entities) == 0 {
		return nil
	}
	if len(entities) > api.MaxMessageEntities {
		return tgerr.New(400, "MESSAGE_TOO_LONG")
	}
	textLen16 := api.UTF16Len(text)
	for _, e := range entities {
		if e == nil {
			continue
		}
		off := e.GetOffset()
		length := e.GetLength()
		if off < 0 || length <= 0 || (textLen16 > 0 && off+length > textLen16) || (textLen16 == 0 && length > 0) {
			return tgerr.New(400, "MESSAGE_TOO_LONG")
		}
		if tu, ok := e.(*tg.MessageEntityTextURL); ok {
			if strings.TrimSpace(tu.URL) == "" || !api.ValidateTextURLScheme(tu.URL) {
				return tgerr.New(400, "MESSAGE_TOO_LONG")
			}
		}
	}
	return nil
}

// encodeMessageEntities serializes MTProto MessageEntityClass items into JSON-friendly maps
// stored in AuditMessage payload["entities"] so rich formatting survives persistence & reload.
func encodeMessageEntities(entities []tg.MessageEntityClass) []map[string]any {
	if len(entities) == 0 {
		return nil
	}
	out := make([]map[string]any, 0, len(entities))
	for _, e := range entities {
		switch v := e.(type) {
		case *tg.MessageEntityBold:
			out = append(out, map[string]any{"t": "bold", "o": v.Offset, "l": v.Length})
		case *tg.MessageEntityItalic:
			out = append(out, map[string]any{"t": "italic", "o": v.Offset, "l": v.Length})
		case *tg.MessageEntityCode:
			out = append(out, map[string]any{"t": "code", "o": v.Offset, "l": v.Length})
		case *tg.MessageEntityPre:
			out = append(out, map[string]any{"t": "pre", "o": v.Offset, "l": v.Length, "lang": v.Language})
		case *tg.MessageEntityTextURL:
			out = append(out, map[string]any{"t": "text_url", "o": v.Offset, "l": v.Length, "url": v.URL})
		case *tg.MessageEntityMention:
			out = append(out, map[string]any{"t": "mention", "o": v.Offset, "l": v.Length})
		case *tg.MessageEntityMentionName:
			out = append(out, map[string]any{"t": "mention_name", "o": v.Offset, "l": v.Length, "uid": v.UserID})
		case *tg.InputMessageEntityMentionName:
			var uid int64
			if iu, ok := v.UserID.(*tg.InputUser); ok {
				uid = iu.UserID
			}
			out = append(out, map[string]any{"t": "mention_name", "o": v.Offset, "l": v.Length, "uid": uid})
		case *tg.MessageEntitySpoiler:
			out = append(out, map[string]any{"t": "spoiler", "o": v.Offset, "l": v.Length})
		case *tg.MessageEntityBlockquote:
			out = append(out, map[string]any{"t": "blockquote", "o": v.Offset, "l": v.Length, "collapsed": v.Collapsed})
		case *tg.MessageEntityStrike:
			out = append(out, map[string]any{"t": "strike", "o": v.Offset, "l": v.Length})
		case *tg.MessageEntityUnderline:
			out = append(out, map[string]any{"t": "underline", "o": v.Offset, "l": v.Length})
		case *tg.MessageEntityHashtag:
			out = append(out, map[string]any{"t": "hashtag", "o": v.Offset, "l": v.Length})
		case *tg.MessageEntityURL:
			out = append(out, map[string]any{"t": "url", "o": v.Offset, "l": v.Length})
		case *tg.MessageEntityEmail:
			out = append(out, map[string]any{"t": "email", "o": v.Offset, "l": v.Length})
		case *tg.MessageEntityCustomEmoji:
			out = append(out, map[string]any{"t": "custom_emoji", "o": v.Offset, "l": v.Length, "doc_id": v.DocumentID})
		case *tg.MessageEntityFormattedDate:
			out = append(out, map[string]any{
				"t":           "formatted_date",
				"o":           v.Offset,
				"l":           v.Length,
				"date":        v.Date,
				"relative":    v.Relative,
				"short_time":  v.ShortTime,
				"long_time":   v.LongTime,
				"short_date":  v.ShortDate,
				"long_date":   v.LongDate,
				"day_of_week": v.DayOfWeek,
			})
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// decodeMessageEntities reconstructs MTProto MessageEntityClass items from payload["entities"].
// Supports both compact MTProto keys (t/o/l/uid/doc_id/url/lang) and verbose Web A keys
// (type/offset/length/user_id/document_id/url/language) for 100% cross-client rich entity parity.
func decodeMessageEntities(raw any) []tg.MessageEntityClass {
	arr, ok := raw.([]any)
	if !ok || len(arr) == 0 {
		return nil
	}
	out := make([]tg.MessageEntityClass, 0, len(arr))
	for _, item := range arr {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		typ, _ := m["t"].(string)
		if typ == "" {
			typ, _ = m["type"].(string)
		}
		typ = strings.ToLower(strings.TrimSpace(typ))
		var off, length int
		if v, has := m["o"]; has && v != nil {
			off = int(asFloat(v))
		} else if v, has := m["offset"]; has && v != nil {
			off = int(asFloat(v))
		}
		if v, has := m["l"]; has && v != nil {
			length = int(asFloat(v))
		} else if v, has := m["length"]; has && v != nil {
			length = int(asFloat(v))
		}
		if off < 0 || length <= 0 {
			continue
		}
		switch typ {
		case "bold", "messageentitybold":
			out = append(out, &tg.MessageEntityBold{Offset: off, Length: length})
		case "italic", "messageentityitalic":
			out = append(out, &tg.MessageEntityItalic{Offset: off, Length: length})
		case "code", "messageentitycode":
			out = append(out, &tg.MessageEntityCode{Offset: off, Length: length})
		case "pre", "messageentitypre":
			lang, _ := m["lang"].(string)
			if lang == "" {
				lang, _ = m["language"].(string)
			}
			out = append(out, &tg.MessageEntityPre{Offset: off, Length: length, Language: lang})
		case "text_url", "texturl", "messageentitytexturl":
			u, _ := m["url"].(string)
			if strings.TrimSpace(u) != "" && api.ValidateTextURLScheme(u) {
				out = append(out, &tg.MessageEntityTextURL{Offset: off, Length: length, URL: u})
			}
		case "mention", "messageentitymention":
			out = append(out, &tg.MessageEntityMention{Offset: off, Length: length})
		case "mention_name", "mentionname", "messageentitymentionname":
			uid := asInt64(m["uid"])
			if uid <= 0 {
				uid = asInt64(m["user_id"])
			}
			if uid <= 0 {
				uid = asInt64(m["userId"])
			}
			if uid > 0 {
				out = append(out, &tg.MessageEntityMentionName{Offset: off, Length: length, UserID: uid})
			}
		case "spoiler", "messageentityspoiler":
			out = append(out, &tg.MessageEntitySpoiler{Offset: off, Length: length})
		case "blockquote", "messageentityblockquote":
			collapsed, _ := m["collapsed"].(bool)
			out = append(out, &tg.MessageEntityBlockquote{Offset: off, Length: length, Collapsed: collapsed})
		case "strike", "strikethrough", "messageentitystrike":
			out = append(out, &tg.MessageEntityStrike{Offset: off, Length: length})
		case "underline", "messageentityunderline":
			out = append(out, &tg.MessageEntityUnderline{Offset: off, Length: length})
		case "hashtag", "messageentityhashtag":
			out = append(out, &tg.MessageEntityHashtag{Offset: off, Length: length})
		case "url", "messageentityurl":
			out = append(out, &tg.MessageEntityURL{Offset: off, Length: length})
		case "email", "messageentityemail":
			out = append(out, &tg.MessageEntityEmail{Offset: off, Length: length})
		case "custom_emoji", "customemoji", "messageentitycustomemoji":
			docID := asInt64(m["doc_id"])
			if docID <= 0 {
				docID = asInt64(m["document_id"])
			}
			if docID <= 0 {
				docID = asInt64(m["documentId"])
			}
			if docID > 0 {
				out = append(out, &tg.MessageEntityCustomEmoji{Offset: off, Length: length, DocumentID: docID})
			}
		case "formatted_date", "formatteddate", "messageentityformatteddate":
			dateVal := int(asFloat(m["date"]))
			if dateVal <= 0 {
				dateVal = int(asFloat(m["formattedDate"]))
			}
			rel, _ := m["relative"].(bool)
			st, _ := m["short_time"].(bool)
			if !st {
				st, _ = m["shortTime"].(bool)
			}
			lt, _ := m["long_time"].(bool)
			if !lt {
				lt, _ = m["longTime"].(bool)
			}
			sd, _ := m["short_date"].(bool)
			if !sd {
				sd, _ = m["shortDate"].(bool)
			}
			ld, _ := m["long_date"].(bool)
			if !ld {
				ld, _ = m["longDate"].(bool)
			}
			dow, _ := m["day_of_week"].(bool)
			if !dow {
				dow, _ = m["dayOfWeek"].(bool)
			}
			out = append(out, &tg.MessageEntityFormattedDate{
				Relative:  rel,
				ShortTime: st,
				LongTime:  lt,
				ShortDate: sd,
				LongDate:  ld,
				DayOfWeek: dow,
				Offset:    off,
				Length:    length,
				Date:      dateVal,
			})
		}
	}
	return out
}

type builtinReactionDef struct {
	Emoji       string
	Title       string
	DocID       int64
	CenterDocID int64
	AroundDocID int64
}

// Canonical 18 standard reactions aligned 1:1 with official Telegram MTProto reaction protocol:
//   - DocID (900xxx): full-bleed 512x512 animated Noto .tgs for picker (SelectAnimation/AppearAnimation/StaticIcon/ActivateAnimation)
//   - CenterDocID (9050xx): 50%-scaled centered 512x512 Lottie Precomp .tgs for message bubble pill CenterIcon
//     (required by tdesktop 32px/18px slot, Android ImageLoader 2x lastreactframe, iOS 2.0x ReactionIconView, Web A 1.9x multiplier)
//   - AroundDocID: thematic burst animation for AroundAnimation/EffectAnimation
var builtinReactionsList = []builtinReactionDef{
	{Emoji: "👍", Title: "赞", DocID: 900611, CenterDocID: 905001, AroundDocID: 900313},
	{Emoji: "❤️", Title: "红心", DocID: 900601, CenterDocID: 905002, AroundDocID: 900104},
	{Emoji: "🔥", Title: "火热", DocID: 900708, CenterDocID: 905003, AroundDocID: 900314},
	{Emoji: "😂", Title: "大笑", DocID: 900501, CenterDocID: 905004, AroundDocID: 900316},
	{Emoji: "😮", Title: "惊讶", DocID: 900527, CenterDocID: 905005, AroundDocID: 900313},
	{Emoji: "😢", Title: "难过", DocID: 900525, CenterDocID: 905006, AroundDocID: 900313},
	{Emoji: "🎉", Title: "庆祝", DocID: 900714, CenterDocID: 905007, AroundDocID: 900316},
	{Emoji: "👏", Title: "鼓掌", DocID: 900613, CenterDocID: 905008, AroundDocID: 900316},
	{Emoji: "🙏", Title: "感谢", DocID: 900615, CenterDocID: 905009, AroundDocID: 900103},
	{Emoji: "👎", Title: "踩", DocID: 900612, CenterDocID: 905010, AroundDocID: 900313},
	{Emoji: "💯", Title: "满分", DocID: 900707, CenterDocID: 905011, AroundDocID: 900313},
	{Emoji: "👌", Title: "OK", DocID: 900617, CenterDocID: 905012, AroundDocID: 900103},
	{Emoji: "🤝", Title: "合作", DocID: 900616, CenterDocID: 905013, AroundDocID: 900103},
	{Emoji: "😍", Title: "喜欢", DocID: 900511, CenterDocID: 905014, AroundDocID: 900104},
	{Emoji: "🤯", Title: "震撼", DocID: 900529, CenterDocID: 905015, AroundDocID: 900315},
	{Emoji: "⭐", Title: "星标", DocID: 900311, CenterDocID: 905016, AroundDocID: 900313},
	{Emoji: "💎", Title: "钻石", DocID: 900704, CenterDocID: 905017, AroundDocID: 900103},
	{Emoji: "❤️‍🔥", Title: "炽热", DocID: 900104, CenterDocID: 905018, AroundDocID: 900314},
}

const fdbAvailableReactionsHash = 400202

func (g *Gateway) buildAvailableReactions(dcID int, clientHash int) tg.MessagesAvailableReactionsClass {
	if clientHash == fdbAvailableReactionsHash {
		return &tg.MessagesAvailableReactionsNotModified{}
	}
	if dcID <= 0 {
		dcID = g.dcID
	}
	defaultEffectItem := builtinStickerByID[900313]
	list := make([]tg.AvailableReaction, 0, len(builtinReactionsList))
	for _, r := range builtinReactionsList {
		item, ok := builtinStickerByID[r.DocID]
		if !ok {
			item = builtinStickerByID[900611]
		}
		doc := g.buildStickerDocument(item, dcID)

		aroundItem, okAround := builtinStickerByID[r.AroundDocID]
		if !okAround {
			aroundItem = defaultEffectItem
		}
		aroundDoc := g.buildStickerDocument(aroundItem, dcID)

		centerItem, okCenter := builtinStickerByID[r.CenterDocID]
		if !okCenter {
			centerItem = item
		}
		centerDoc := g.buildStickerDocument(centerItem, dcID)

		ar := tg.AvailableReaction{
			Reaction:          r.Emoji,
			Title:             r.Title,
			StaticIcon:        doc,
			AppearAnimation:   doc,
			SelectAnimation:   doc,
			ActivateAnimation: doc,
			EffectAnimation:   aroundDoc,
		}
		ar.SetAroundAnimation(aroundDoc)
		ar.SetCenterIcon(centerDoc)
		list = append(list, ar)
	}
	return &tg.MessagesAvailableReactions{
		Hash:      fdbAvailableReactionsHash,
		Reactions: list,
	}
}

// encodeReactionKey encodes a Telegram ReactionClass into the store's string representation:
// standard emoji stays verbatim, custom emoji is encoded as "ce:<documentID>".
func encodeReactionKey(r tg.ReactionClass) (string, bool) {
	switch v := r.(type) {
	case *tg.ReactionEmoji:
		emo := strings.TrimSpace(v.Emoticon)
		if emo == "" {
			return "", false
		}
		return emo, true
	case *tg.ReactionCustomEmoji:
		if v.DocumentID == 0 {
			return "", false
		}
		return "ce:" + strconv.FormatInt(v.DocumentID, 10), true
	default:
		return "", false
	}
}

// decodeReactionKey decodes a stored reaction key back into a Telegram ReactionClass.
func decodeReactionKey(key string) tg.ReactionClass {
	trimmed := strings.TrimSpace(key)
	if strings.HasPrefix(trimmed, "ce:") {
		if docID, err := strconv.ParseInt(strings.TrimPrefix(trimmed, "ce:"), 10, 64); err == nil && docID != 0 {
			return &tg.ReactionCustomEmoji{DocumentID: docID}
		}
	}
	return &tg.ReactionEmoji{Emoticon: key}
}

func (g *Gateway) buildMessageReactions(ctx context.Context, goMsgID, viewerUID string) tg.MessageReactions {
	if g.store == nil || goMsgID == "" {
		return tg.MessageReactions{}
	}
	rm, err := g.store.GetReactions(ctx, goMsgID)
	if err != nil || len(rm) == 0 {
		return tg.MessageReactions{}
	}
	emojis := make([]string, 0, len(rm))
	for emoji, uids := range rm {
		if len(uids) > 0 {
			emojis = append(emojis, emoji)
		}
	}
	if len(emojis) == 0 {
		return tg.MessageReactions{}
	}
	sort.Strings(emojis)

	results := make([]tg.ReactionCount, 0, len(emojis))
	recent := make([]tg.MessagePeerReaction, 0, 8)
	now := int(time.Now().Unix())
	chosenIdx := 1
	for _, emoji := range emojis {
		uids := rm[emoji]
		reactObj := decodeReactionKey(emoji)
		rc := tg.ReactionCount{
			Reaction: reactObj,
			Count:    len(uids),
		}
		for _, uid := range uids {
			isMy := viewerUID != "" && uid == viewerUID
			if isMy {
				rc.SetChosenOrder(chosenIdx)
				chosenIdx++
			}
			if len(recent) < 10 {
				mpr := tg.MessagePeerReaction{
					My:       isMy,
					PeerID:   &tg.PeerUser{UserID: g.idMap.UserID(ctx, g.store, uid)},
					Date:     now,
					Reaction: reactObj,
				}
				recent = append(recent, mpr)
			}
		}
		results = append(results, rc)
	}
	mr := tg.MessageReactions{
		CanSeeList: true,
		Results:    results,
	}
	if len(recent) > 0 {
		mr.SetRecentReactions(recent)
	}
	return mr
}

