package models

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"hash/fnv"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

const (
	ServerVersion     = "4.6.17"
	ServerVersionCode = 477
)

// ComputeUserFdbID returns the canonical self-owned numeric ID shared across Web, Desktop, Android, and iOS.
// System account 777000 maps to SystemServiceTGID; regular users with DB ID > 0 map to 100000 + u.ID.
func ComputeUserFdbID(u *User) int64 {
	if u == nil {
		return 0
	}
	if IsSystemUser(u.UID, u.Role) {
		return SystemServiceTGID
	}
	if u.ID > 0 {
		return 100000 + u.ID
	}
	return 0
}

// PopulateUserFdbID fills u.FdbID from u.ID / system status.
func PopulateUserFdbID(u *User) {
	if u == nil {
		return
	}
	if id := ComputeUserFdbID(u); id > 0 {
		u.FdbID = id
	}
}

func fnvPositive64Range(prefix, s string, minVal, span uint64) int64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(prefix))
	_, _ = h.Write([]byte{':'})
	_, _ = h.Write([]byte(s))
	return int64(minVal + (h.Sum64() % span))
}

// DeterministicUserTGIDFallback matches mtproto IDMapper's fallback user ID when DB ID is unavailable.
func DeterministicUserTGIDFallback(uid string) int64 {
	if IsSystemUser(uid, "") {
		return SystemServiceTGID
	}
	if uid == "" {
		return 0
	}
	return fnvPositive64Range("user", uid, 10_000_000, 800_000_000)
}

// DeterministicGroupTGID matches mtproto IDMapper's channel/group ID derivation for a Go group_id.
func DeterministicGroupTGID(groupID string) int64 {
	if groupID == "" {
		return 0
	}
	return fnvPositive64Range("group", groupID, 1_100_000_000, 800_000_000)
}

func isZeroWidthOrFormatRune(r rune) bool {
	switch r {
	case '\u200B', '\u200C', '\u200D', '\u200E', '\u200F',
		'\u2060', '\u2061', '\u2062', '\u2063', '\u2064',
		'\uFEFF', '\u00AD':
		return true
	}
	return unicode.Is(unicode.Cf, r)
}

// NormalizeSearchQuery normalizes user search queries across MTProto and REST:
// NFKC (converts fullwidth ASCII / ＠ / \u3000 to ASCII equivalents) -> strip zero-width/format chars
// -> trim whitespace -> strip leading '@' (and any whitespace after it) -> truncate to 64 runes.
func NormalizeSearchQuery(q string) string {
	if q == "" {
		return ""
	}
	s := norm.NFKC.String(q)
	s = strings.Map(func(r rune) rune {
		if isZeroWidthOrFormatRune(r) {
			return -1
		}
		if r == '\u3000' {
			return ' '
		}
		return r
	}, s)
	s = strings.TrimSpace(s)
	s = strings.TrimLeft(s, "@")
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) > 64 {
		s = TruncateRunes(s, 64)
	}
	return s
}

// ExtractDigits normalizes fullwidth digits via NFKC and returns only ASCII digits '0'..'9'.
func ExtractDigits(s string) string {
	if s == "" {
		return ""
	}
	n := norm.NFKC.String(s)
	var b strings.Builder
	b.Grow(len(n))
	for i := 0; i < len(n); i++ {
		c := n[i]
		if c >= '0' && c <= '9' {
			b.WriteByte(c)
		}
	}
	return b.String()
}

// MatchExactPhone verifies whether storedPhone matches queryPhone (>=7 digits)
// without permitting arbitrary short suffix matching. Only exact digit equality or 11-digit CN mobile
// <-> "86"+11-digit equivalence is permitted.
func MatchExactPhone(storedPhone, queryPhone string) bool {
	qDigits := ExtractDigits(queryPhone)
	if len(qDigits) < 7 {
		return false
	}
	pDigits := ExtractDigits(storedPhone)
	if pDigits == "" {
		return false
	}
	if pDigits == qDigits {
		return true
	}
	if len(qDigits) == 11 && pDigits == "86"+qDigits {
		return true
	}
	if len(pDigits) == 11 && qDigits == "86"+pDigits {
		return true
	}
	return false
}

// CanDiscoverByPhoneRule returns the effective addedByPhone visibility value from a flat
// key->visibility rule map, supporting both canonical "addedByPhone" and legacy "addByPhone".
func CanDiscoverByPhoneRule(rules map[string]string) string {
	if rules == nil {
		return ""
	}
	if v, ok := rules["addedByPhone"]; ok && strings.TrimSpace(v) != "" {
		return strings.ToLower(strings.TrimSpace(v))
	}
	if v, ok := rules["addByPhone"]; ok && strings.TrimSpace(v) != "" {
		return strings.ToLower(strings.TrimSpace(v))
	}
	return ""
}

// GetAddedByPhonePrivacyRule fetches the PrivacyRule for phone discovery, honoring both
// canonical "addedByPhone" and legacy Web alias "addByPhone".
func GetAddedByPhonePrivacyRule(rules map[string]PrivacyRule) (PrivacyRule, bool) {
	if rules == nil {
		return PrivacyRule{}, false
	}
	if r, ok := rules["addedByPhone"]; ok {
		return r, true
	}
	if r, ok := rules["addByPhone"]; ok {
		return r, true
	}
	return PrivacyRule{}, false
}

// IsAllASCIIUnsignedDigits reports whether s is a non-empty string of ASCII digits '0'..'9'.
func IsAllASCIIUnsignedDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// IsQueryExactUserIDMatch reports whether normalized query q exactly identifies user u by UID, DB ID, or FdbID (100000+ID).
func IsQueryExactUserIDMatch(q string, u *User) bool {
	if u == nil {
		return false
	}
	normQ := NormalizeSearchQuery(q)
	if normQ == "" {
		return false
	}
	if u.UID != "" && normQ == u.UID {
		return true
	}
	if IsAllASCIIUnsignedDigits(normQ) {
		if num, err := strconv.ParseInt(normQ, 10, 64); err == nil && num > 0 {
			if u.ID > 0 && (num == u.ID || num == 100000+u.ID) {
				return true
			}
			if u.FdbID > 0 && num == u.FdbID {
				return true
			}
		}
	}
	return false
}

// QueryMatchedOnlyByPhone reports whether search query q matched u ONLY via u.Phone
// (and NOT via exact self-owned ID, username, or nickname).
func QueryMatchedOnlyByPhone(q string, u *User) bool {
	if u == nil {
		return false
	}
	normQ := NormalizeSearchQuery(q)
	if normQ == "" {
		return false
	}
	if IsQueryExactUserIDMatch(normQ, u) {
		return false
	}
	ql := strings.ToLower(normQ)
	if u.Username != "" && strings.Contains(strings.ToLower(u.Username), ql) {
		return false
	}
	if u.Nickname != "" && strings.Contains(strings.ToLower(u.Nickname), ql) {
		return false
	}
	digits := ExtractDigits(normQ)
	if len(digits) >= 7 && MatchExactPhone(u.Phone, digits) {
		return true
	}
	return u.Phone != "" && strings.Contains(strings.ToLower(u.Phone), ql)
}

// EscapeLikePattern escapes PostgreSQL LIKE/ILIKE metacharacters ('\', '%', '_') using '\' as escape char.
func EscapeLikePattern(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

var ErrContactTokenSecretUnconfigured = errors.New("contact token secret is not configured")

// ResolveContactTokenSecret selects the HMAC secret for contact QR tokens:
// prefers jwtSecret / accessHashSecret (never falling back to an empty/hardcoded default).
func ResolveContactTokenSecret(accessHashSecret, jwtSecret string) ([]byte, error) {
	sec := strings.TrimSpace(jwtSecret)
	if sec == "" {
		sec = strings.TrimSpace(accessHashSecret)
	}
	if sec == "" {
		return nil, ErrContactTokenSecretUnconfigured
	}
	return []byte("fdb-contact-token:" + sec), nil
}

// SignContactToken signs an expiring contact QR token shared by MTProto and REST.
func SignContactToken(secret []byte, uid string, exp int64) (string, error) {
	if len(secret) == 0 {
		return "", ErrContactTokenSecretUnconfigured
	}
	uid = strings.TrimSpace(uid)
	if uid == "" {
		return "", errors.New("empty uid")
	}
	body := fmt.Sprintf("%s|%d", uid, exp)
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write([]byte(body))
	sig := mac.Sum(nil)[:16]
	raw := body + "|" + base64.RawURLEncoding.EncodeToString(sig)
	return base64.RawURLEncoding.EncodeToString([]byte(raw)), nil
}

// VerifyContactToken verifies a contact QR token (accepting raw token or full URL forms) and returns target UID.
func VerifyContactToken(secret []byte, token string) (string, bool) {
	if len(secret) == 0 {
		return "", false
	}
	t := strings.TrimSpace(token)
	for _, pfx := range []string{
		"https://aiwl2027.com/contact/", "http://aiwl2027.com/contact/",
		"https://www.aiwl2027.com/contact/", "http://www.aiwl2027.com/contact/",
		"https://t.me/contact/", "http://t.me/contact/",
		"https://telegram.me/contact/", "tg://contact?token=", "fdb://contact?token=",
	} {
		if strings.HasPrefix(t, pfx) {
			t = strings.TrimPrefix(t, pfx)
			break
		}
	}
	if idx := strings.IndexAny(t, "?#&/"); idx >= 0 {
		t = t[:idx]
	}
	rawBytes, err := base64.RawURLEncoding.DecodeString(t)
	if err != nil {
		return "", false
	}
	parts := strings.Split(string(rawBytes), "|")
	if len(parts) != 3 {
		return "", false
	}
	uid := strings.TrimSpace(parts[0])
	exp, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || uid == "" || time.Now().UTC().Unix() > exp {
		return "", false
	}
	gotSig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || len(gotSig) != 16 {
		return "", false
	}
	body := fmt.Sprintf("%s|%d", uid, exp)
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write([]byte(body))
	wantSig := mac.Sum(nil)[:16]
	if !hmac.Equal(gotSig, wantSig) {
		return "", false
	}
	return uid, true
}
