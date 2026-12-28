package models

import (
	"crypto/rand"
	"fmt"
	"testing"
	"time"

	gotdsrp "github.com/gotd/td/crypto/srp"
)

func makeTest2FARecord(t *testing.T, uid, password string) *User2FAPassword {
	t.Helper()
	salt1, salt2, err := GenerateTelegramSRPSalts()
	if err != nil {
		t.Fatalf("GenerateTelegramSRPSalts: %v", err)
	}
	verifier, err := ComputeTelegramSRPVerifier([]byte(password), salt1, salt2)
	if err != nil {
		t.Fatalf("ComputeTelegramSRPVerifier: %v", err)
	}
	return &User2FAPassword{
		UserUID:  uid,
		Salt1:    salt1,
		Salt2:    salt2,
		Verifier: verifier,
		Hint:     "hint-" + uid,
		Enabled:  true,
	}
}

func solveTestSRPChallenge(t *testing.T, rec *User2FAPassword, password string, srpB []byte) (a, m1 []byte) {
	t.Helper()
	cli := gotdsrp.NewSRP(rand.Reader)
	var rndA [256]byte
	if _, err := rand.Read(rndA[:]); err != nil {
		t.Fatalf("rand.Read: %v", err)
	}
	ans, err := cli.Hash([]byte(password), srpB, rndA[:], gotdsrp.Input{
		Salt1: rec.Salt1,
		Salt2: rec.Salt2,
		G:     TelegramSRPG,
		P:     TelegramSRPPrime(),
	})
	if err != nil {
		t.Fatalf("gotdsrp.Hash: %v", err)
	}
	return ans.A, ans.M1
}

func TestSRPChallengeCache_LiveRecordBindingAndInvalidateUser(t *testing.T) {
	cache := NewSRPChallengeCache()
	aliceOld := makeTest2FARecord(t, "u_alice", "OldPass#2026")
	bobRec := makeTest2FARecord(t, "u_bob", "BobPass#2026")

	// 1. Live matching record succeeds once and rejects replay.
	idOK, bOK, err := cache.Issue(aliceOld, 5*time.Minute)
	if err != nil {
		t.Fatalf("Issue(aliceOld): %v", err)
	}
	aOK, m1OK := solveTestSRPChallenge(t, aliceOld, "OldPass#2026", bOK)
	if !cache.VerifyAndConsume("u_alice", idOK, aliceOld, aOK, m1OK) {
		t.Fatalf("expected valid challenge with matching live record to pass")
	}
	if cache.VerifyAndConsume("u_alice", idOK, aliceOld, aOK, m1OK) {
		t.Fatalf("SECURITY REGRESSION: replayed SRP challenge succeeded")
	}

	// 2. Stale Salt1 mismatch MUST be rejected AND evicted.
	idSalt1, bSalt1, err := cache.Issue(aliceOld, 5*time.Minute)
	if err != nil {
		t.Fatalf("Issue(salt1): %v", err)
	}
	aSalt1, m1Salt1 := solveTestSRPChallenge(t, aliceOld, "OldPass#2026", bSalt1)
	mutSalt1 := *aliceOld
	mutSalt1.Salt1 = append([]byte(nil), aliceOld.Salt1...)
	mutSalt1.Salt1[0] ^= 0x01
	if cache.VerifyAndConsume("u_alice", idSalt1, &mutSalt1, aSalt1, m1Salt1) {
		t.Fatalf("SECURITY REGRESSION: stale Salt1 accepted")
	}
	if cache.VerifyAndConsume("u_alice", idSalt1, aliceOld, aSalt1, m1Salt1) {
		t.Fatalf("SECURITY REGRESSION: mismatched stale Salt1 challenge was not evicted")
	}

	// 3. Stale Salt2 mismatch (including length change) MUST be rejected AND evicted.
	idSalt2, bSalt2, err := cache.Issue(aliceOld, 5*time.Minute)
	if err != nil {
		t.Fatalf("Issue(salt2): %v", err)
	}
	aSalt2, m1Salt2 := solveTestSRPChallenge(t, aliceOld, "OldPass#2026", bSalt2)
	mutSalt2 := *aliceOld
	mutSalt2.Salt2 = append(append([]byte(nil), aliceOld.Salt2...), 0xaa)
	if cache.VerifyAndConsume("u_alice", idSalt2, &mutSalt2, aSalt2, m1Salt2) {
		t.Fatalf("SECURITY REGRESSION: stale Salt2 accepted")
	}
	if cache.VerifyAndConsume("u_alice", idSalt2, aliceOld, aSalt2, m1Salt2) {
		t.Fatalf("SECURITY REGRESSION: mismatched stale Salt2 challenge was not evicted")
	}

	// 4. Stale Verifier mismatch (same salts, rotated verifier) MUST be rejected AND evicted.
	idVer, bVer, err := cache.Issue(aliceOld, 5*time.Minute)
	if err != nil {
		t.Fatalf("Issue(verifier): %v", err)
	}
	aVer, m1Ver := solveTestSRPChallenge(t, aliceOld, "OldPass#2026", bVer)
	newV, err := ComputeTelegramSRPVerifier([]byte("NewPass#2026"), aliceOld.Salt1, aliceOld.Salt2)
	if err != nil {
		t.Fatalf("ComputeTelegramSRPVerifier(NewPass): %v", err)
	}
	mutVer := *aliceOld
	mutVer.Verifier = newV
	if cache.VerifyAndConsume("u_alice", idVer, &mutVer, aVer, m1Ver) {
		t.Fatalf("SECURITY REGRESSION: stale Verifier accepted after password rotation")
	}
	if cache.VerifyAndConsume("u_alice", idVer, aliceOld, aVer, m1Ver) {
		t.Fatalf("SECURITY REGRESSION: mismatched stale Verifier challenge was not evicted")
	}

	// 5. Disabled record, nil record, and mismatched rec.UserUID MUST be rejected AND evicted.
	for _, tc := range []struct {
		name string
		rec  *User2FAPassword
	}{
		{"nil_record", nil},
		{"disabled_record", &User2FAPassword{
			UserUID: aliceOld.UserUID, Salt1: aliceOld.Salt1, Salt2: aliceOld.Salt2,
			Verifier: aliceOld.Verifier, Enabled: false,
		}},
		{"empty_verifier", &User2FAPassword{
			UserUID: aliceOld.UserUID, Salt1: aliceOld.Salt1, Salt2: aliceOld.Salt2,
			Verifier: nil, Enabled: true,
		}},
		{"wrong_user_uid", &User2FAPassword{
			UserUID: "u_other", Salt1: aliceOld.Salt1, Salt2: aliceOld.Salt2,
			Verifier: aliceOld.Verifier, Enabled: true,
		}},
	} {
		idCase, bCase, iErr := cache.Issue(aliceOld, 5*time.Minute)
		if iErr != nil {
			t.Fatalf("Issue(%s): %v", tc.name, iErr)
		}
		aCase, m1Case := solveTestSRPChallenge(t, aliceOld, "OldPass#2026", bCase)
		if cache.VerifyAndConsume("u_alice", idCase, tc.rec, aCase, m1Case) {
			t.Fatalf("SECURITY REGRESSION (%s): VerifyAndConsume returned true", tc.name)
		}
		if cache.VerifyAndConsume("u_alice", idCase, aliceOld, aCase, m1Case) {
			t.Fatalf("SECURITY REGRESSION (%s): rejected stale challenge was not evicted", tc.name)
		}
	}

	// 6. Cross-user attempt with nil or other rec MUST NOT evict rightful owner's challenge.
	idBobGuard, bBobGuard, err := cache.Issue(bobRec, 5*time.Minute)
	if err != nil {
		t.Fatalf("Issue(bobGuard): %v", err)
	}
	aBobGuard, m1BobGuard := solveTestSRPChallenge(t, bobRec, "BobPass#2026", bBobGuard)
	if cache.VerifyAndConsume("u_alice", idBobGuard, aliceOld, aBobGuard, m1BobGuard) {
		t.Fatalf("SECURITY REGRESSION: cross-user VerifyAndConsume succeeded")
	}
	if !cache.VerifyAndConsume("u_bob", idBobGuard, bobRec, aBobGuard, m1BobGuard) {
		t.Fatalf("SECURITY REGRESSION: cross-user attempt evicted Bob's active challenge")
	}

	// 7. InvalidateUser(uid) evicts ALL of Alice's active challenges without affecting Bob's challenges.
	idA1, bA1, err := cache.Issue(aliceOld, 5*time.Minute)
	if err != nil {
		t.Fatalf("Issue(A1): %v", err)
	}
	idA2, bA2, err := cache.Issue(aliceOld, 5*time.Minute)
	if err != nil {
		t.Fatalf("Issue(A2): %v", err)
	}
	idB1, bB1, err := cache.Issue(bobRec, 5*time.Minute)
	if err != nil {
		t.Fatalf("Issue(B1): %v", err)
	}
	aA1, m1A1 := solveTestSRPChallenge(t, aliceOld, "OldPass#2026", bA1)
	aA2, m1A2 := solveTestSRPChallenge(t, aliceOld, "OldPass#2026", bA2)
	aB1, m1B1 := solveTestSRPChallenge(t, bobRec, "BobPass#2026", bB1)

	cache.InvalidateUser("u_alice")

	if cache.VerifyAndConsume("u_alice", idA1, aliceOld, aA1, m1A1) {
		t.Fatalf("SECURITY REGRESSION: Alice challenge #1 survived InvalidateUser")
	}
	if cache.VerifyAndConsume("u_alice", idA2, aliceOld, aA2, m1A2) {
		t.Fatalf("SECURITY REGRESSION: Alice challenge #2 survived InvalidateUser")
	}
	if !cache.VerifyAndConsume("u_bob", idB1, bobRec, aB1, m1B1) {
		t.Fatalf("REGRESSION: InvalidateUser(u_alice) evicted Bob's challenge")
	}
}

func TestSRPChallengeCache_VerifyAndConsumeStatusAndGlobalCapNonAliasing(t *testing.T) {
	// 1. Nil receiver Issue must return clean error without panic.
	var nilCache *SRPChallengeCache
	if _, _, err := nilCache.Issue(makeTest2FARecord(t, "u_nil", "Pass#1"), time.Minute); err == nil {
		t.Fatalf("expected error from (*SRPChallengeCache)(nil).Issue")
	}

	cache := NewSRPChallengeCache()
	alice := makeTest2FARecord(t, "u_alice_s", "AlicePass#2026")
	bob := makeTest2FARecord(t, "u_bob_s", "BobPass#2026")

	// 2. Valid challenge -> SRPVerifyOK, then replayed -> SRPVerifyIDInvalid.
	idOK, bOK, err := cache.Issue(alice, 5*time.Minute)
	if err != nil {
		t.Fatalf("Issue(alice): %v", err)
	}
	aOK, m1OK := solveTestSRPChallenge(t, alice, "AlicePass#2026", bOK)
	if st := cache.VerifyAndConsumeStatus(alice.UserUID, idOK, alice, aOK, m1OK); st != SRPVerifyOK {
		t.Fatalf("expected SRPVerifyOK, got %v", st)
	}
	if st := cache.VerifyAndConsumeStatus(alice.UserUID, idOK, alice, aOK, m1OK); st != SRPVerifyIDInvalid {
		t.Fatalf("expected SRPVerifyIDInvalid on replay, got %v", st)
	}

	// 3. Missing srpID, nil cache, expired srpID, invalidated srpID -> SRPVerifyIDInvalid.
	if st := cache.VerifyAndConsumeStatus(alice.UserUID, 999999999, alice, aOK, m1OK); st != SRPVerifyIDInvalid {
		t.Fatalf("expected SRPVerifyIDInvalid for missing srpID, got %v", st)
	}
	if st := nilCache.VerifyAndConsumeStatus(alice.UserUID, idOK, alice, aOK, m1OK); st != SRPVerifyIDInvalid {
		t.Fatalf("expected SRPVerifyIDInvalid for nil cache, got %v", st)
	}
	idExp, bExp, err := cache.Issue(alice, time.Minute)
	if err != nil {
		t.Fatalf("Issue(exp): %v", err)
	}
	aExp, m1Exp := solveTestSRPChallenge(t, alice, "AlicePass#2026", bExp)
	cache.mu.Lock()
	cache.items[idExp].ExpiresAt = time.Now().Add(-time.Second)
	cache.mu.Unlock()
	if st := cache.VerifyAndConsumeStatus(alice.UserUID, idExp, alice, aExp, m1Exp); st != SRPVerifyIDInvalid {
		t.Fatalf("expected SRPVerifyIDInvalid for expired srpID, got %v", st)
	}
	idInv, bInv, err := cache.Issue(alice, 5*time.Minute)
	if err != nil {
		t.Fatalf("Issue(inv): %v", err)
	}
	aInv, m1Inv := solveTestSRPChallenge(t, alice, "AlicePass#2026", bInv)
	cache.InvalidateUser(alice.UserUID)
	if st := cache.VerifyAndConsumeStatus(alice.UserUID, idInv, alice, aInv, m1Inv); st != SRPVerifyIDInvalid {
		t.Fatalf("expected SRPVerifyIDInvalid after InvalidateUser, got %v", st)
	}

	// 4. Cross-user srpID -> SRPVerifyIDInvalid WITHOUT evicting victim's entry!
	idBob, bBob, err := cache.Issue(bob, 5*time.Minute)
	if err != nil {
		t.Fatalf("Issue(bob): %v", err)
	}
	aBob, m1Bob := solveTestSRPChallenge(t, bob, "BobPass#2026", bBob)
	if st := cache.VerifyAndConsumeStatus(alice.UserUID, idBob, alice, aBob, m1Bob); st != SRPVerifyIDInvalid {
		t.Fatalf("expected SRPVerifyIDInvalid for cross-user srpID, got %v", st)
	}
	if st := cache.VerifyAndConsumeStatus(bob.UserUID, idBob, bob, aBob, m1Bob); st != SRPVerifyOK {
		t.Fatalf("expected victim Bob's challenge to remain intact (SRPVerifyOK), got %v", st)
	}

	// 5. Rotated live DB rec -> SRPVerifyIDInvalid AND evicts caller's stale entry.
	idRot, bRot, err := cache.Issue(alice, 5*time.Minute)
	if err != nil {
		t.Fatalf("Issue(rot): %v", err)
	}
	aRot, m1Rot := solveTestSRPChallenge(t, alice, "AlicePass#2026", bRot)
	aliceNew := makeTest2FARecord(t, alice.UserUID, "AliceNewPass#2026")
	if st := cache.VerifyAndConsumeStatus(alice.UserUID, idRot, aliceNew, aRot, m1Rot); st != SRPVerifyIDInvalid {
		t.Fatalf("expected SRPVerifyIDInvalid on rotated live DB rec, got %v", st)
	}
	if st := cache.VerifyAndConsumeStatus(alice.UserUID, idRot, alice, aRot, m1Rot); st != SRPVerifyIDInvalid {
		t.Fatalf("expected rotated stale challenge to be evicted (SRPVerifyIDInvalid), got %v", st)
	}

	// 6. Malformed inputs -> SRPVerifyHashInvalid (srpID==0, empty/oversized A, bad M1 len).
	if st := cache.VerifyAndConsumeStatus(alice.UserUID, 0, alice, aOK, m1OK); st != SRPVerifyHashInvalid {
		t.Fatalf("expected SRPVerifyHashInvalid for srpID==0, got %v", st)
	}
	if st := cache.VerifyAndConsumeStatus(alice.UserUID, idOK, alice, nil, m1OK); st != SRPVerifyHashInvalid {
		t.Fatalf("expected SRPVerifyHashInvalid for empty A, got %v", st)
	}
	if st := cache.VerifyAndConsumeStatus(alice.UserUID, idOK, alice, make([]byte, 257), m1OK); st != SRPVerifyHashInvalid {
		t.Fatalf("expected SRPVerifyHashInvalid for oversized A (257B), got %v", st)
	}
	if st := cache.VerifyAndConsumeStatus(alice.UserUID, idOK, alice, aOK, make([]byte, 31)); st != SRPVerifyHashInvalid {
		t.Fatalf("expected SRPVerifyHashInvalid for short M1 (31B), got %v", st)
	}
	if st := cache.VerifyAndConsumeStatus(alice.UserUID, idOK, alice, aOK, make([]byte, 33)); st != SRPVerifyHashInvalid {
		t.Fatalf("expected SRPVerifyHashInvalid for oversized M1 (33B), got %v", st)
	}

	// 7. Wrong M1 on live matching challenge -> SRPVerifyHashInvalid AND consumes challenge.
	idWrong, bWrong, err := cache.Issue(alice, 5*time.Minute)
	if err != nil {
		t.Fatalf("Issue(wrong): %v", err)
	}
	aWrong, m1Wrong := solveTestSRPChallenge(t, alice, "AlicePass#2026", bWrong)
	badM1 := append([]byte(nil), m1Wrong...)
	badM1[0] ^= 0xff
	if st := cache.VerifyAndConsumeStatus(alice.UserUID, idWrong, alice, aWrong, badM1); st != SRPVerifyHashInvalid {
		t.Fatalf("expected SRPVerifyHashInvalid for wrong M1, got %v", st)
	}
	if st := cache.VerifyAndConsumeStatus(alice.UserUID, idWrong, alice, aWrong, m1Wrong); st != SRPVerifyIDInvalid {
		t.Fatalf("expected wrong-M1 challenge to be consumed (SRPVerifyIDInvalid on retry), got %v", st)
	}

	// 8. Invalid A (A == 0 and A == p -> A % p == 0) -> SRPVerifyHashInvalid AND consumes challenge.
	for _, tc := range []struct {
		name string
		a    []byte
	}{
		{"zero_A", make([]byte, 256)},
		{"prime_p_A", TelegramSRPPrime()},
	} {
		idBadA, _, err := cache.Issue(alice, 5*time.Minute)
		if err != nil {
			t.Fatalf("Issue(%s): %v", tc.name, err)
		}
		if st := cache.VerifyAndConsumeStatus(alice.UserUID, idBadA, alice, tc.a, m1OK); st != SRPVerifyHashInvalid {
			t.Fatalf("expected SRPVerifyHashInvalid for %s, got %v", tc.name, st)
		}
		if st := cache.VerifyAndConsumeStatus(alice.UserUID, idBadA, alice, aOK, m1OK); st != SRPVerifyIDInvalid {
			t.Fatalf("expected %s challenge to be consumed (SRPVerifyIDInvalid), got %v", tc.name, st)
		}
	}

	// 9. Global-cap (8192) eviction when oldest entry belongs to the issuing user:
	// MUST NOT alias backing array, duplicate existing IDs, or resurrect evicted IDs!
	assertUniqueMatchingByUser := func(label string, capCache *SRPChallengeCache, uid string, evictedID int64, wantLen int) {
		t.Helper()
		capCache.mu.Lock()
		defer capCache.mu.Unlock()
		ids := capCache.byUser[uid]
		if len(ids) != wantLen {
			t.Fatalf("%s: expected len(byUser[%s])=%d, got %d (%v)", label, uid, wantLen, len(ids), ids)
		}
		seen := make(map[int64]bool, len(ids))
		for _, id := range ids {
			if id == evictedID {
				t.Fatalf("%s: evicted srpID %d resurrected in byUser[%s]=%v", label, evictedID, uid, ids)
			}
			if seen[id] {
				t.Fatalf("%s: duplicate srpID %d in byUser[%s]=%v", label, id, uid, ids)
			}
			seen[id] = true
			if _, ok := capCache.items[id]; !ok {
				t.Fatalf("%s: byUser[%s] references missing items[%d]", label, uid, id)
			}
		}
	}

	// Subcase 9a: issuing user holds 3 entries [10, 20, 30] where 10 is globally oldest at cap 8192.
	capCacheA := NewSRPChallengeCache()
	now := time.Now()
	capCacheA.mu.Lock()
	capCacheA.items[10] = &SRPChallenge{SRPID: 10, UserUID: alice.UserUID, ExpiresAt: now.Add(1 * time.Minute)}
	capCacheA.items[20] = &SRPChallenge{SRPID: 20, UserUID: alice.UserUID, ExpiresAt: now.Add(5 * time.Minute)}
	capCacheA.items[30] = &SRPChallenge{SRPID: 30, UserUID: alice.UserUID, ExpiresAt: now.Add(6 * time.Minute)}
	capCacheA.byUser[alice.UserUID] = []int64{10, 20, 30}
	for i := 0; i < srpMaxChallengesGlobal-3; i++ {
		fid := int64(10000 + i)
		fuid := fmt.Sprintf("u_fill_%d", i)
		capCacheA.items[fid] = &SRPChallenge{SRPID: fid, UserUID: fuid, ExpiresAt: now.Add(10 * time.Minute)}
		capCacheA.byUser[fuid] = []int64{fid}
	}
	capCacheA.mu.Unlock()

	newIDA, _, err := capCacheA.Issue(alice, 5*time.Minute)
	if err != nil {
		t.Fatalf("capCacheA.Issue: %v", err)
	}
	if newIDA == 10 || newIDA == 20 || newIDA == 30 {
		t.Fatalf("unexpected colliding srpID %d", newIDA)
	}
	assertUniqueMatchingByUser("global_cap_len3", capCacheA, alice.UserUID, 10, 3)

	// Subcase 9b: issuing user holds 1 entry [10] which is globally oldest at cap 8192.
	capCacheB := NewSRPChallengeCache()
	capCacheB.mu.Lock()
	capCacheB.items[10] = &SRPChallenge{SRPID: 10, UserUID: alice.UserUID, ExpiresAt: now.Add(1 * time.Minute)}
	capCacheB.byUser[alice.UserUID] = []int64{10}
	for i := 0; i < srpMaxChallengesGlobal-1; i++ {
		fid := int64(20000 + i)
		fuid := fmt.Sprintf("u_fillb_%d", i)
		capCacheB.items[fid] = &SRPChallenge{SRPID: fid, UserUID: fuid, ExpiresAt: now.Add(10 * time.Minute)}
		capCacheB.byUser[fuid] = []int64{fid}
	}
	capCacheB.mu.Unlock()

	if _, _, err := capCacheB.Issue(alice, 5*time.Minute); err != nil {
		t.Fatalf("capCacheB.Issue: %v", err)
	}
	assertUniqueMatchingByUser("global_cap_len1", capCacheB, alice.UserUID, 10, 1)
}

