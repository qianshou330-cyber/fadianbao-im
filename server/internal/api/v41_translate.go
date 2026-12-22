package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"fadianbao/server/internal/models"
)

// TranslateEntity describes a Telegram/UTF-16 message formatting entity preserved across translation.
type TranslateEntity struct {
	Type       string `json:"type"`
	Offset     int    `json:"offset"` // UTF-16 code units
	Length     int    `json:"length"` // UTF-16 code units
	URL        string `json:"url,omitempty"`
	Language   string `json:"language,omitempty"`
	UserID     int64  `json:"user_id,omitempty"`
	DocumentID int64  `json:"document_id,omitempty"`
	Collapsed  bool   `json:"collapsed,omitempty"`
}

// TranslateItem represents one message text with optional UTF-16 formatting entities.
type TranslateItem struct {
	Text     string            `json:"text"`
	Entities []TranslateEntity `json:"entities,omitempty"`
}

const (
	translateMaxConcurrency   = 4
	translateLLMMaxRunes      = 1500
	translateMyMemoryMaxBytes = 450
)

func isVerbatimEntityType(t string) bool {
	switch strings.ToLower(strings.TrimSpace(t)) {
	case "code", "pre", "url", "email", "mention", "hashtag", "cashtag", "bot_command", "phone", "custom_emoji":
		return true
	default:
		return false
	}
}

// utf16ToByteTable maps each UTF-16 code unit index [0..lenUTF16] to its UTF-8 byte offset in s.
func utf16ToByteTable(s string) []int {
	u16Len := 0
	for _, r := range s {
		if r >= 0x10000 {
			u16Len += 2
		} else {
			u16Len++
		}
	}
	tbl := make([]int, u16Len+1)
	pos := 0
	for byteIdx, r := range s {
		tbl[pos] = byteIdx
		if r >= 0x10000 {
			tbl[pos+1] = byteIdx
			pos += 2
		} else {
			pos++
		}
	}
	tbl[u16Len] = len(s)
	return tbl
}

// utf16LenOf returns the length of s in UTF-16 code units.
func utf16LenOf(s string) int {
	n := 0
	for _, r := range s {
		if r >= 0x10000 {
			n += 2
		} else {
			n++
		}
	}
	return n
}

// splitTextIntoChunks splits s into ordered chunks obeying maxRunes and/or maxBytes,
// preferring paragraph (\n\n), line (\n), sentence (。！？.!?), and word boundaries.
func splitTextIntoChunks(s string, maxRunes, maxBytes int) []string {
	if s == "" {
		return nil
	}
	fits := func(seg string) bool {
		if maxRunes > 0 && utf8.RuneCountInString(seg) > maxRunes {
			return false
		}
		if maxBytes > 0 && len(seg) > maxBytes {
			return false
		}
		return true
	}
	if fits(s) {
		return []string{s}
	}

	var chunks []string
	rem := s
	for len(rem) > 0 {
		if fits(rem) {
			chunks = append(chunks, rem)
			break
		}
		// Find maximum valid UTF-8 byte index that satisfies both maxRunes and maxBytes.
		limitByte := 0
		runes := 0
		for byteIdx, r := range rem {
			sz := utf8.RuneLen(r)
			if maxRunes > 0 && runes+1 > maxRunes {
				break
			}
			if maxBytes > 0 && byteIdx+sz > maxBytes {
				break
			}
			limitByte = byteIdx + sz
			runes++
		}
		if limitByte <= 0 {
			// Single rune exceeds maxBytes; take at least one rune to guarantee progress.
			_, sz := utf8.DecodeRuneInString(rem)
			if sz <= 0 {
				break
			}
			limitByte = sz
		}

		window := rem[:limitByte]
		splitAt := findNaturalSplitPoint(window)
		if splitAt <= 0 {
			splitAt = limitByte
		}
		// Avoid splitting inside an entity marker tag like <e12>, </e12>, or ⟦E12⟧.
		splitAt = avoidMarkerSplit(rem, splitAt)
		if splitAt <= 0 {
			splitAt = limitByte
		}
		chunks = append(chunks, rem[:splitAt])
		rem = rem[splitAt:]
	}
	return chunks
}

func findNaturalSplitPoint(window string) int {
	minUseful := len(window) / 3
	// 1. Paragraph break
	if idx := strings.LastIndex(window, "\n\n"); idx >= minUseful {
		return idx + 2
	}
	// 2. Single newline
	if idx := strings.LastIndexByte(window, '\n'); idx >= minUseful {
		return idx + 1
	}
	// 3. Sentence endings (Chinese & English)
	best := -1
	for _, sep := range []string{"。", "！", "？", ". ", "! ", "? ", "；", "; "} {
		if idx := strings.LastIndex(window, sep); idx >= minUseful && idx+len(sep) > best {
			best = idx + len(sep)
		}
	}
	if best > 0 {
		return best
	}
	// 4. Space
	if idx := strings.LastIndexByte(window, ' '); idx >= minUseful {
		return idx + 1
	}
	return len(window)
}

func avoidMarkerSplit(s string, pos int) int {
	if pos <= 0 || pos >= len(s) {
		return pos
	}
	// Check if an unclosed '<' or '⟦' starts shortly before pos and closes after pos.
	searchStart := pos - 16
	if searchStart < 0 {
		searchStart = 0
	}
	seg := s[searchStart:pos]
	if lt := strings.LastIndexByte(seg, '<'); lt >= 0 {
		if strings.IndexByte(seg[lt:], '>') < 0 {
			return searchStart + lt
		}
	}
	if br := strings.LastIndex(seg, "⟦"); br >= 0 {
		if !strings.Contains(seg[br:], "⟧") {
			return searchStart + br
		}
	}
	return pos
}

type preparedEntity struct {
	idx      int
	entity   TranslateEntity
	startB   int
	endB     int
	verbatim bool
	rawText  string
	token    string
}

var (
	reOpenTag   = regexp.MustCompile(`(?i)<\s*e\s*(\d+)\s*>`)
	reCloseTag  = regexp.MustCompile(`(?i)<\s*/\s*e\s*(\d+)\s*>`)
	reVerbatimP = regexp.MustCompile(`⟦\s*[Ee]\s*(\d+)\s*⟧`)
)

// encodeEntitiesForTranslation replaces verbatim entities (code, pre, url, mention...) with
// immutable placeholders and wraps inline formatting entities (bold, italic, text_url...) in
// lightweight numbered tags so translators preserve formatting spans.
func encodeEntitiesForTranslation(text string, entities []TranslateEntity) (string, []preparedEntity) {
	if len(entities) == 0 || text == "" {
		return text, nil
	}
	tbl := utf16ToByteTable(text)
	maxU16 := len(tbl) - 1

	prepped := make([]preparedEntity, 0, len(entities))
	for _, e := range entities {
		if e.Length <= 0 || e.Offset < 0 || e.Offset >= maxU16 {
			continue
		}
		endU16 := e.Offset + e.Length
		if endU16 > maxU16 {
			endU16 = maxU16
		}
		sb, eb := tbl[e.Offset], tbl[endU16]
		if sb >= eb || sb < 0 || eb > len(text) {
			continue
		}
		pe := preparedEntity{
			entity:   e,
			startB:   sb,
			endB:     eb,
			verbatim: isVerbatimEntityType(e.Type),
			rawText:  text[sb:eb],
		}
		prepped = append(prepped, pe)
	}
	if len(prepped) == 0 {
		return text, nil
	}

	// Sort by start ascending, longer spans first (proper nesting order).
	sort.SliceStable(prepped, func(i, j int) bool {
		if prepped[i].startB != prepped[j].startB {
			return prepped[i].startB < prepped[j].startB
		}
		return prepped[i].endB > prepped[j].endB
	})

	// Drop partially overlapping entities (keep cleanly nested / disjoint spans).
	// Also skip inline entities nested inside a verbatim entity (verbatim text isn't translated).
	kept := make([]preparedEntity, 0, len(prepped))
	var stack []preparedEntity
	for _, cand := range prepped {
		for len(stack) > 0 && stack[len(stack)-1].endB <= cand.startB {
			stack = stack[:len(stack)-1]
		}
		conflict := false
		for _, parent := range stack {
			if cand.endB > parent.endB || parent.verbatim {
				conflict = true
				break
			}
		}
		if conflict {
			continue
		}
		cand.idx = len(kept)
		if cand.verbatim {
			cand.token = fmt.Sprintf("⟦E%d⟧", cand.idx)
		}
		kept = append(kept, cand)
		stack = append(stack, cand)
	}
	if len(kept) == 0 {
		return text, nil
	}

	// Emit marked-up string in a single linear pass using boundary events.
	type markerEv struct {
		pos   int
		isEnd bool
		idx   int
	}
	events := make([]markerEv, 0, len(kept)*2)
	for _, pe := range kept {
		events = append(events, markerEv{pos: pe.startB, isEnd: false, idx: pe.idx})
		events = append(events, markerEv{pos: pe.endB, isEnd: true, idx: pe.idx})
	}
	sort.SliceStable(events, func(i, j int) bool {
		if events[i].pos != events[j].pos {
			return events[i].pos < events[j].pos
		}
		// Closes before opens at the same boundary; for nested closes, inner (higher idx) closes first;
		// for nested opens, outer (lower idx) opens first.
		if events[i].isEnd != events[j].isEnd {
			return events[i].isEnd
		}
		if events[i].isEnd {
			return events[i].idx > events[j].idx
		}
		return events[i].idx < events[j].idx
	})

	var out strings.Builder
	out.Grow(len(text) + len(kept)*12)
	cursor := 0
	skipUntil := -1
	for _, ev := range events {
		if ev.pos > cursor {
			if skipUntil < 0 {
				out.WriteString(text[cursor:ev.pos])
			}
			cursor = ev.pos
		}
		pe := kept[ev.idx]
		if pe.verbatim {
			if !ev.isEnd {
				out.WriteString(pe.token)
				skipUntil = pe.endB
			} else if skipUntil == pe.endB {
				skipUntil = -1
			}
			continue
		}
		if skipUntil >= 0 {
			continue
		}
		if !ev.isEnd {
			fmt.Fprintf(&out, "<e%d>", pe.idx)
		} else {
			fmt.Fprintf(&out, "</e%d>", pe.idx)
		}
	}
	if cursor < len(text) && skipUntil < 0 {
		out.WriteString(text[cursor:])
	}
	return out.String(), kept
}

// decodeTranslatedEntities strips marker tags / restores verbatim placeholders and
// computes exact UTF-16 entity offsets in the translated string.
func decodeTranslatedEntities(translated string, prepped []preparedEntity) (string, []TranslateEntity) {
	if len(prepped) == 0 {
		return translated, nil
	}

	type tokenMatch struct {
		start int
		end   int
		kind  string // "open" | "close" | "verbatim"
		idx   int
	}
	var matches []tokenMatch
	for _, loc := range reOpenTag.FindAllStringSubmatchIndex(translated, -1) {
		if idx, err := strconv.Atoi(translated[loc[2]:loc[3]]); err == nil && idx >= 0 && idx < len(prepped) {
			matches = append(matches, tokenMatch{start: loc[0], end: loc[1], kind: "open", idx: idx})
		}
	}
	for _, loc := range reCloseTag.FindAllStringSubmatchIndex(translated, -1) {
		if idx, err := strconv.Atoi(translated[loc[2]:loc[3]]); err == nil && idx >= 0 && idx < len(prepped) {
			matches = append(matches, tokenMatch{start: loc[0], end: loc[1], kind: "close", idx: idx})
		}
	}
	for _, loc := range reVerbatimP.FindAllStringSubmatchIndex(translated, -1) {
		if idx, err := strconv.Atoi(translated[loc[2]:loc[3]]); err == nil && idx >= 0 && idx < len(prepped) {
			matches = append(matches, tokenMatch{start: loc[0], end: loc[1], kind: "verbatim", idx: idx})
		}
	}
	sort.Slice(matches, func(i, j int) bool { return matches[i].start < matches[j].start })

	var clean strings.Builder
	clean.Grow(len(translated))
	openStartU16 := make(map[int]int)
	var outEntities []TranslateEntity

	cur := 0
	u16Pos := 0
	appendPlain := func(seg string) {
		if seg == "" {
			return
		}
		clean.WriteString(seg)
		u16Pos += utf16LenOf(seg)
	}

	for _, m := range matches {
		if m.start < cur {
			continue
		}
		appendPlain(translated[cur:m.start])
		cur = m.end
		pe := prepped[m.idx]
		switch m.kind {
		case "verbatim":
			if pe.verbatim {
				startU16 := u16Pos
				appendPlain(pe.rawText)
				e := pe.entity
				e.Offset = startU16
				e.Length = u16Pos - startU16
				if e.Length > 0 {
					outEntities = append(outEntities, e)
				}
			}
		case "open":
			if !pe.verbatim {
				openStartU16[m.idx] = u16Pos
			}
		case "close":
			if startU16, ok := openStartU16[m.idx]; ok {
				delete(openStartU16, m.idx)
				if u16Pos > startU16 {
					e := pe.entity
					e.Offset = startU16
					e.Length = u16Pos - startU16
					outEntities = append(outEntities, e)
				}
			}
		}
	}
	if cur < len(translated) {
		appendPlain(translated[cur:])
	}

	// Sort output entities by offset ASC, length DESC.
	sort.SliceStable(outEntities, func(i, j int) bool {
		if outEntities[i].Offset != outEntities[j].Offset {
			return outEntities[i].Offset < outEntities[j].Offset
		}
		return outEntities[i].Length > outEntities[j].Length
	})
	return clean.String(), outEntities
}

// translateTextChunked translates a single string, splitting long text into chunks
// tailored to the active provider (LLM <= 1500 runes, MyMemory <= 450 UTF-8 bytes)
// with bounded concurrency.
func translateTextChunked(ctx context.Context, apiURL, apiKey, model, text, targetLang string) (string, string) {
	return translateTextChunkedWithDialer(ctx, apiURL, apiKey, model, text, targetLang, nil)
}

func translateTextChunkedWithDialer(ctx context.Context, apiURL, apiKey, model, text, targetLang string, dialFn translateDialFunc) (string, string) {
	if strings.TrimSpace(text) == "" {
		return text, "builtin"
	}
	wantUpstream := strings.TrimSpace(apiURL) != "" || isGeminiProvider(apiURL, apiKey)
	maxRunes := translateLLMMaxRunes
	maxBytes := 0
	if !wantUpstream {
		maxRunes = translateLLMMaxRunes
	}

	chunks := splitTextIntoChunks(text, maxRunes, maxBytes)
	if len(chunks) <= 1 {
		res, prov := translateSingleChunkWithMyMemorySplit(ctx, apiURL, apiKey, model, text, targetLang, dialFn)
		return res, prov
	}

	results := make([]string, len(chunks))
	providers := make([]string, len(chunks))
	sem := make(chan struct{}, translateMaxConcurrency)
	var wg sync.WaitGroup
	for i, ch := range chunks {
		wg.Add(1)
		sem <- struct{}{}
		go func(idx int, part string) {
			defer wg.Done()
			defer func() { <-sem }()
			r, p := translateSingleChunkWithMyMemorySplit(ctx, apiURL, apiKey, model, part, targetLang, dialFn)
			results[idx] = r
			providers[idx] = p
		}(i, ch)
	}
	wg.Wait()

	prov := "builtin"
	for _, p := range providers {
		if p != "" && p != "builtin" {
			prov = p
			break
		}
	}
	return strings.Join(results, ""), prov
}

// translateSingleChunkWithMyMemorySplit executes upstream translation and if it falls back
// to MyMemory (whose API caps queries at 500 bytes), automatically sub-chunks to <= 450 UTF-8 bytes.
func translateSingleChunkWithMyMemorySplit(ctx context.Context, apiURL, apiKey, model, chunk, targetLang string, dialFn translateDialFunc) (string, string) {
	if strings.TrimSpace(chunk) == "" {
		return chunk, "builtin"
	}
	// Preserve leading/trailing whitespace around the chunk so paragraph breaks survive joining.
	trimmed := strings.TrimSpace(chunk)
	leadIdx := strings.Index(chunk, trimmed)
	lead := ""
	trail := ""
	if leadIdx >= 0 {
		lead = chunk[:leadIdx]
		trail = chunk[leadIdx+len(trimmed):]
	}

	wantUpstream := strings.TrimSpace(apiURL) != "" || isGeminiProvider(apiURL, apiKey)
	if wantUpstream {
		prov := detectTranslateProviderName(apiURL, apiKey)
		res, err := translateWithUpstreamWithDialer(ctx, apiURL, apiKey, model, trimmed, targetLang, dialFn)
		if err == nil && strings.TrimSpace(res) != "" {
			return lead + strings.TrimSpace(res) + trail, prov
		}
		if err != nil && strings.Contains(err.Error(), errGeminiGeoBlocked.Error()) {
			if mm, ok := translateMyMemoryChunked(ctx, trimmed, targetLang); ok {
				return lead + mm + trail, "mymemory"
			}
		}
		fb, _ := translateWithBuiltin(trimmed, targetLang)
		return lead + fb + trail, "builtin"
	}
	fb, _ := translateWithBuiltin(trimmed, targetLang)
	return lead + fb + trail, "builtin"
}

func translateMyMemoryChunked(ctx context.Context, text, targetLang string) (string, bool) {
	subChunks := splitTextIntoChunks(text, 0, translateMyMemoryMaxBytes)
	if len(subChunks) == 0 {
		return text, true
	}
	out := make([]string, len(subChunks))
	okFlags := make([]bool, len(subChunks))
	sem := make(chan struct{}, translateMaxConcurrency)
	var wg sync.WaitGroup
	for i, sc := range subChunks {
		wg.Add(1)
		sem <- struct{}{}
		go func(idx int, part string) {
			defer wg.Done()
			defer func() { <-sem }()
			if strings.TrimSpace(part) == "" {
				out[idx] = part
				okFlags[idx] = true
				return
			}
			mm, err := translateWithMyMemory(ctx, part, targetLang)
			if err == nil && strings.TrimSpace(mm) != "" {
				out[idx] = mm
				okFlags[idx] = true
			}
		}(i, sc)
	}
	wg.Wait()
	for _, ok := range okFlags {
		if !ok {
			return "", false
		}
	}
	return strings.Join(out, " "), true
}

// TranslateRichItems translates a batch of TranslateItem values with 4-way bounded concurrency,
// preserving UTF-16 entity offsets and chunking long texts transparently.
func (s *Server) TranslateRichItems(ctx context.Context, items []TranslateItem, targetLang string) ([]TranslateItem, string) {
	if len(items) == 0 {
		return []TranslateItem{}, "builtin"
	}
	settings, _ := s.store.GetSettings(ctx)
	results := make([]TranslateItem, len(items))
	providers := make([]string, len(items))

	sem := make(chan struct{}, translateMaxConcurrency)
	var wg sync.WaitGroup
	for i, it := range items {
		wg.Add(1)
		sem <- struct{}{}
		go func(idx int, item TranslateItem) {
			defer wg.Done()
			defer func() { <-sem }()
			if strings.TrimSpace(item.Text) == "" {
				results[idx] = TranslateItem{Text: item.Text}
				providers[idx] = "builtin"
				return
			}
			marked, prepped := encodeEntitiesForTranslation(item.Text, item.Entities)
			translatedMarked, prov := translateTextChunkedWithDialer(ctx, settings.TranslateAPIURL, settings.TranslateAPIKey, settings.TranslateModel, marked, targetLang, s.proxyDialContext)
			cleanText, restoredEntities := decodeTranslatedEntities(translatedMarked, prepped)
			results[idx] = TranslateItem{
				Text:     cleanText,
				Entities: restoredEntities,
			}
			providers[idx] = prov
		}(i, it)
	}
	wg.Wait()

	engine := "builtin"
	for _, p := range providers {
		if p != "" && p != "builtin" {
			engine = p
			break
		}
	}
	return results, engine
}

func (s *Server) handleTranslateMessageV41(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_message_translate") {
		return
	}
	if claims := getClaims(r.Context()); claims != nil && !models.IsAdminRole(claims.Role) {
		if !allowSlidingWindowRate(&s.translateRateMu, &s.translateRateMap, claims.UID, 30, time.Minute) {
			writeErr(w, http.StatusTooManyRequests, "翻译请求过于频繁，请稍后再试")
			return
		}
	}
	var req struct {
		Texts      []string        `json:"texts"`
		Text       string          `json:"text"`
		Items      []TranslateItem `json:"items"`
		TargetLang string          `json:"target_lang"`
		To         string          `json:"to"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	targetLang := strings.TrimSpace(req.To)
	if targetLang == "" {
		targetLang = strings.TrimSpace(req.TargetLang)
	}
	if targetLang == "" {
		targetLang = "zh-CN"
	}

	var items []TranslateItem
	if len(req.Items) > 0 {
		items = req.Items
	} else if len(req.Texts) > 0 {
		items = make([]TranslateItem, len(req.Texts))
		for i, t := range req.Texts {
			items[i] = TranslateItem{Text: t}
		}
	} else if strings.TrimSpace(req.Text) != "" {
		items = []TranslateItem{{Text: req.Text}}
	}

	if len(items) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{
			"translations": []string{},
			"results":      []TranslateItem{},
			"engine":       "builtin",
		})
		return
	}
	if len(items) > 20 {
		items = items[:20]
	}
	const (
		maxTranslateItemRunes  = 8000
		maxTranslateTotalRunes = 20000
	)
	totalRunes := 0
	for i := range items {
		rc := utf8.RuneCountInString(items[i].Text)
		if rc > maxTranslateItemRunes {
			writeErr(w, http.StatusBadRequest, "单条翻译文本超出长度限制（最多 8000 字符）")
			return
		}
		totalRunes += rc
		if totalRunes > maxTranslateTotalRunes {
			writeErr(w, http.StatusBadRequest, "批量翻译文本总长度超出限制（最多 20000 字符）")
			return
		}
	}

	results, engine := s.TranslateRichItems(r.Context(), items, targetLang)
	translations := make([]string, len(results))
	for i, res := range results {
		translations[i] = res.Text
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"translations": translations,
		"text":         translations[0],
		"results":      results,
		"engine":       engine,
	})
}
