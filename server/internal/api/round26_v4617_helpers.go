package api

import (
	"encoding/json"
	"strconv"
	"strings"
)

func boolFromAnyAPI(v any) bool {
	if b, ok := v.(bool); ok {
		return b
	}
	return false
}

func stringFromEffectAny(v any) string {
	switch x := v.(type) {
	case string:
		s := strings.TrimSpace(x)
		if s == "" || s == "0" {
			return ""
		}
		return s
	case float64:
		if x == 0 {
			return ""
		}
		return strconv.FormatInt(int64(x), 10)
	case int64:
		if x == 0 {
			return ""
		}
		return strconv.FormatInt(x, 10)
	case int:
		if x == 0 {
			return ""
		}
		return strconv.Itoa(x)
	case json.Number:
		s := strings.TrimSpace(x.String())
		if s == "" || s == "0" {
			return ""
		}
		return s
	default:
		return ""
	}
}

func parseEffectIDRaw(raw json.RawMessage) string {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" || s == `""` || s == "0" {
		return ""
	}
	var strVal string
	if err := json.Unmarshal(raw, &strVal); err == nil {
		strVal = strings.TrimSpace(strVal)
		if strVal == "" || strVal == "0" {
			return ""
		}
		return strVal
	}
	var intVal int64
	if err := json.Unmarshal(raw, &intVal); err == nil && intVal != 0 {
		return strconv.FormatInt(intVal, 10)
	}
	return ""
}

// normalizeParityMessagePayload harmonizes REST Web A and MTProto payload metadata keys
// (is_round/round_message, has_spoiler/spoiler, ttl_seconds, effect_id, is_silent/silent, schedule_when_online).
func normalizeParityMessagePayload(
	payload map[string]any,
	topIsRound bool,
	topHasSpoiler bool,
	topIsSilent bool,
	topTTLSeconds int,
	topEffectID string,
	topScheduleWhenOnline bool,
) (isRound bool, isSilent bool, mediaTTL int, effectID string, scheduleWhenOnline bool) {
	if payload == nil {
		return topIsRound, topIsSilent, topTTLSeconds, topEffectID, topScheduleWhenOnline
	}
	isRound = topIsRound || boolFromAnyAPI(payload["is_round"]) || boolFromAnyAPI(payload["round_message"])
	if isRound {
		payload["is_round"] = true
		payload["round_message"] = true
	}

	hasSpoiler := topHasSpoiler || boolFromAnyAPI(payload["has_spoiler"]) || boolFromAnyAPI(payload["spoiler"])
	if hasSpoiler {
		payload["has_spoiler"] = true
		payload["spoiler"] = true
	}

	mediaTTL = topTTLSeconds
	if mediaTTL <= 0 {
		mediaTTL = intFromAny(payload["ttl_seconds"])
	}
	if mediaTTL > 0 {
		payload["ttl_seconds"] = mediaTTL
	}

	effectID = strings.TrimSpace(topEffectID)
	if effectID == "" || effectID == "0" {
		effectID = stringFromEffectAny(payload["effect_id"])
	}
	if effectID != "" && effectID != "0" {
		payload["effect_id"] = effectID
	} else {
		effectID = ""
	}

	isSilent = topIsSilent || boolFromAnyAPI(payload["is_silent"]) || boolFromAnyAPI(payload["silent"])
	if isSilent {
		payload["is_silent"] = true
		payload["silent"] = true
	}

	scheduleWhenOnline = topScheduleWhenOnline || boolFromAnyAPI(payload["schedule_when_online"])
	if scheduleWhenOnline {
		payload["schedule_when_online"] = true
	}
	return isRound, isSilent, mediaTTL, effectID, scheduleWhenOnline
}

func (s *Server) isUserCurrentlyOnline(uid string) bool {
	if uid == "" {
		return false
	}
	if s.hub != nil && s.hub.IsOnline(uid) {
		return true
	}
	if s.mtprotoUserOnlineFn != nil && s.mtprotoUserOnlineFn(uid) {
		return true
	}
	return false
}

// folderFilterParityInput captures optional REST ChatFolder filter fields alongside raw filter_json/filters_json.
type folderFilterParityInput struct {
	FilterJSON      json.RawMessage `json:"filter_json"`
	FiltersJSON     json.RawMessage `json:"filters_json"`
	Filters         json.RawMessage `json:"filters"`
	Contacts        *bool           `json:"contacts"`
	NonContacts     *bool           `json:"non_contacts"`
	Groups          *bool           `json:"groups"`
	Channels        *bool           `json:"channels"`
	Broadcasts      *bool           `json:"broadcasts"`
	Bots            *bool           `json:"bots"`
	ExcludeMuted    *bool           `json:"exclude_muted"`
	ExcludeRead     *bool           `json:"exclude_read"`
	ExcludeArchived *bool           `json:"exclude_archived"`
	ExcludedChatIDs []string        `json:"excluded_chat_ids"`
	PinnedChatIDs   []string        `json:"pinned_chat_ids"`
	Emoticon        *string         `json:"emoticon"`
	Color           json.RawMessage `json:"color"`
}

func decodeRawObjectOrStringJSON(raw json.RawMessage) (map[string]any, bool) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil, false
	}
	// If JSON string (e.g. "{\"contacts\":true}"), unwrap first.
	var asStr string
	if err := json.Unmarshal(raw, &asStr); err == nil {
		asStr = strings.TrimSpace(asStr)
		if asStr == "" {
			return map[string]any{}, true
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(asStr), &obj); err == nil && obj != nil {
			return obj, true
		}
		return nil, false
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err == nil && obj != nil {
		return obj, true
	}
	return nil, false
}

// mergeFolderFiltersJSON merges REST folder filter inputs onto any existing FilterJSON while keeping
// MTProto keys (broadcasts, has_color, color) and REST Web A keys (channels, excluded_chat_ids, pinned_chat_ids, emoticon) in sync.
func mergeFolderFiltersJSON(existingJSON string, in folderFilterParityInput) (mergedJSON string, emoticon string, hasChange bool) {
	merged := make(map[string]any)
	if strings.TrimSpace(existingJSON) != "" {
		_ = json.Unmarshal([]byte(existingJSON), &merged)
	}
	if merged == nil {
		merged = make(map[string]any)
	}

	applyObj := func(raw json.RawMessage) {
		if obj, ok := decodeRawObjectOrStringJSON(raw); ok {
			hasChange = true
			for k, v := range obj {
				merged[k] = v
			}
		}
	}
	applyObj(in.FilterJSON)
	applyObj(in.FiltersJSON)
	applyObj(in.Filters)

	if in.Contacts != nil {
		merged["contacts"] = *in.Contacts
		hasChange = true
	}
	if in.NonContacts != nil {
		merged["non_contacts"] = *in.NonContacts
		hasChange = true
	}
	if in.Groups != nil {
		merged["groups"] = *in.Groups
		hasChange = true
	}
	if in.Channels != nil {
		merged["channels"] = *in.Channels
		merged["broadcasts"] = *in.Channels
		hasChange = true
	}
	if in.Broadcasts != nil {
		merged["broadcasts"] = *in.Broadcasts
		merged["channels"] = *in.Broadcasts
		hasChange = true
	}
	if in.Bots != nil {
		merged["bots"] = *in.Bots
		hasChange = true
	}
	if in.ExcludeMuted != nil {
		merged["exclude_muted"] = *in.ExcludeMuted
		hasChange = true
	}
	if in.ExcludeRead != nil {
		merged["exclude_read"] = *in.ExcludeRead
		hasChange = true
	}
	if in.ExcludeArchived != nil {
		merged["exclude_archived"] = *in.ExcludeArchived
		hasChange = true
	}
	if in.ExcludedChatIDs != nil {
		merged["excluded_chat_ids"] = in.ExcludedChatIDs
		hasChange = true
	}
	if in.PinnedChatIDs != nil {
		merged["pinned_chat_ids"] = in.PinnedChatIDs
		hasChange = true
	}
	if in.Emoticon != nil {
		merged["emoticon"] = strings.TrimSpace(*in.Emoticon)
		hasChange = true
	}
	if trimmed := strings.TrimSpace(string(in.Color)); trimmed != "" && trimmed != "null" {
		var colorInt int
		if err := json.Unmarshal(in.Color, &colorInt); err == nil {
			merged["color"] = colorInt
			merged["has_color"] = colorInt >= 0
			hasChange = true
		} else {
			var colorStr string
			if err := json.Unmarshal(in.Color, &colorStr); err == nil {
				merged["color"] = strings.TrimSpace(colorStr)
				hasChange = true
			}
		}
	}

	if !hasChange {
		return existingJSON, "", false
	}

	// Cross-sync channels <-> broadcasts and color -> has_color
	if chVal, ok := merged["channels"].(bool); ok {
		if _, hasB := merged["broadcasts"]; !hasB {
			merged["broadcasts"] = chVal
		}
	} else if brVal, ok := merged["broadcasts"].(bool); ok {
		merged["channels"] = brVal
	}
	if colNum, ok := merged["color"].(float64); ok {
		merged["color"] = int(colNum)
		merged["has_color"] = int(colNum) >= 0
	}
	if emo, ok := merged["emoticon"].(string); ok {
		emoticon = strings.TrimSpace(emo)
	}
	b, _ := json.Marshal(merged)
	return string(b), emoticon, true
}
