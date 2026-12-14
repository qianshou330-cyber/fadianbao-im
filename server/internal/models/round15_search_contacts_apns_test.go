package models

import (
	"testing"
	"time"
)

func TestRound15ModelsUsernameAndQueryNormalization(t *testing.T) {
	// IsValidUsername: must start with ASCII letter, length 5..32, [a-zA-Z0-9_] only.
	valid := []string{"test01", "admin", "Alice_123", "A1234", "a" + "0123456789012345678901234567890"}
	for _, u := range valid {
		if !IsValidUsername(u) {
			t.Errorf("expected IsValidUsername(%q) = true", u)
		}
	}
	invalid := []string{
		"", "abc", "abcd", "13800138000", "012345", "_alice1", "alice-12", "alice.12",
		"测试用户名", "a" + "012345678901234567890123456789012",
	}
	for _, u := range invalid {
		if IsValidUsername(u) {
			t.Errorf("expected IsValidUsername(%q) = false", u)
		}
	}

	// NormalizeSearchQuery: NFKC fullwidth ASCII/＠, \u3000, zero-width chars, leading @, 64 rune cap.
	cases := []struct {
		in   string
		want string
	}{
		{"  ＠Ａｌｉｃｅ＿０１\u3000", "Alice_01"},
		{"@@test\u200b01\u200d\ufeff", "test01"},
		{"\u3000  １００００５  \u3000", "100005"},
		{"   @@@   ", ""},
	}
	for _, tc := range cases {
		if got := NormalizeSearchQuery(tc.in); got != tc.want {
			t.Errorf("NormalizeSearchQuery(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	longQ := ""
	for i := 0; i < 80; i++ {
		longQ += "测"
	}
	if got := []rune(NormalizeSearchQuery(longQ)); len(got) != 64 {
		t.Fatalf("expected NormalizeSearchQuery to cap at 64 runes, got %d", len(got))
	}

	// CanDiscoverByPhoneRule supports both addedByPhone and legacy addByPhone.
	if got := CanDiscoverByPhoneRule(map[string]string{"addedByPhone": "contacts"}); got != "contacts" {
		t.Fatalf("expected contacts for addedByPhone, got %q", got)
	}
	if got := CanDiscoverByPhoneRule(map[string]string{"addByPhone": "nobody"}); got != "nobody" {
		t.Fatalf("expected nobody for legacy addByPhone, got %q", got)
	}
	if got := CanDiscoverByPhoneRule(map[string]string{"addedByPhone": "contacts", "addByPhone": "nobody"}); got != "contacts" {
		t.Fatalf("expected addedByPhone to take precedence over addByPhone, got %q", got)
	}
	if got := CanDiscoverByPhoneRule(nil); got != "" {
		t.Fatalf("expected empty string when unset, got %q", got)
	}

	// Exact phone matching (P0-2): reject <7 digits and arbitrary suffixes, allow exact and CN 11 <-> 86+11.
	if MatchExactPhone("+8613800138000", "8000") {
		t.Fatal("4-digit suffix must not match phone")
	}
	if MatchExactPhone("+8613800138000", "138000") {
		t.Fatal("6-digit suffix must not match phone")
	}
	if MatchExactPhone("+8613800138000", "0138000") {
		t.Fatal("7-digit suffix must not match 11-digit phone")
	}
	if !MatchExactPhone("+8613800138000", "13800138000") {
		t.Fatal("11-digit CN phone must match +8613800138000")
	}
	if !MatchExactPhone("13800138000", "+86 138-0013-8000") {
		t.Fatal("+86 formatted phone must match 11-digit stored CN phone")
	}

	// Exact self-owned FdbID exempt from QueryMatchedOnlyByPhone.
	u := &User{ID: 42, UID: "u_alice", Username: "alice01", Nickname: "Alice", Phone: "+8613800100042"}
	PopulateUserFdbID(u)
	if u.FdbID != 100042 {
		t.Fatalf("expected FdbID=100042, got %d", u.FdbID)
	}
	if !IsQueryExactUserIDMatch("100042", u) || !IsQueryExactUserIDMatch("u_alice", u) {
		t.Fatal("expected exact FdbID and UID match")
	}
	if QueryMatchedOnlyByPhone("100042", u) {
		t.Fatal("exact FdbID match must be exempt from QueryMatchedOnlyByPhone")
	}
	if !QueryMatchedOnlyByPhone("13800100042", u) {
		t.Fatal("exact phone match must report QueryMatchedOnlyByPhone=true")
	}

	// EscapeLikePattern
	if got := EscapeLikePattern(`a%b_c\d`); got != `a\%b\_c\\d` {
		t.Fatalf("unexpected EscapeLikePattern: %q", got)
	}

	// Shared HMAC Contact Token sign/verify
	if _, err := ResolveContactTokenSecret("", ""); err == nil {
		t.Fatal("expected error when both secrets are empty")
	}
	sec, err := ResolveContactTokenSecret("ah-sec", "jwt-sec")
	if err != nil {
		t.Fatalf("ResolveContactTokenSecret: %v", err)
	}
	tok, err := SignContactToken(sec, "u_bob", time.Now().UTC().Add(5*time.Minute).Unix())
	if err != nil || tok == "" {
		t.Fatalf("SignContactToken failed: %v", err)
	}
	if uid, ok := VerifyContactToken(sec, "https://aiwl2027.com/contact/"+tok); !ok || uid != "u_bob" {
		t.Fatalf("VerifyContactToken failed: uid=%q ok=%v", uid, ok)
	}
	if _, ok := VerifyContactToken(sec, tok+"tampered"); ok {
		t.Fatal("tampered contact token must fail verification")
	}
	expiredTok, _ := SignContactToken(sec, "u_bob", time.Now().UTC().Add(-10*time.Second).Unix())
	if _, ok := VerifyContactToken(sec, expiredTok); ok {
		t.Fatal("expired contact token must fail verification")
	}
}
