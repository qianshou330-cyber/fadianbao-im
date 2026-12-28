package models

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"math/big"
	"sync"
	"time"

	"golang.org/x/crypto/pbkdf2"
)

// TelegramSRP2048PrimeHex is the official 2048-bit Telegram DH safe prime (g=3) verified by gotd/td/crypto.CheckDH.
const TelegramSRP2048PrimeHex = "" +
	"C71CAEB9C6B1C9048E6C522F70F13F73980D40238E3E21C14934D037563D930F" +
	"48198A0AA7C14058229493D22530F4DBFA336F6E0AC925139543AED44CCE7C37" +
	"20FD51F69458705AC68CD4FE6B6B13ABDC9746512969328454F18FAF8C595F64" +
	"2477FE96BB2A941D5BCD1D4AC8CC49880708FA9B378E3C4F3A9060BEE67CF9A4" +
	"A4A695811051907E162753B56B0F6B410DBA74D8A84B2A14B3144E0EF1284754" +
	"FD17ED950D5965B4B9DD46582DB1178D169C6BC465B0D6FF9CA3928FEF5B9AE4" +
	"E418FC15E83EBEA0F87FA9FF5EED70050DED2849F47BF959D956850CE929851F" +
	"0D8115F635B105EE2E4E15D04B2454BF6F4FADF034B10403119CD8E3B92FCC5B"

const TelegramSRPG = 3

var (
	telegramSRPPBytes []byte
	telegramSRPPBig   *big.Int
	telegramSRPGBig   = big.NewInt(TelegramSRPG)
	telegramSRPGBytes [256]byte
	telegramSRPKBig   *big.Int
	telegramSRPXorHG  [32]byte
	srpInitOnce       sync.Once
)

func initTelegramSRPParams() {
	srpInitOnce.Do(func() {
		pBytes, err := hex.DecodeString(TelegramSRP2048PrimeHex)
		if err != nil || len(pBytes) != 256 {
			panic("invalid TelegramSRP2048PrimeHex")
		}
		telegramSRPPBytes = pBytes
		telegramSRPPBig = new(big.Int).SetBytes(pBytes)
		telegramSRPGBig.FillBytes(telegramSRPGBytes[:])

		kh := sha256.New()
		kh.Write(telegramSRPPBytes)
		kh.Write(telegramSRPGBytes[:])
		telegramSRPKBig = new(big.Int).SetBytes(kh.Sum(nil))

		hp := sha256.Sum256(telegramSRPPBytes)
		hg := sha256.Sum256(telegramSRPGBytes[:])
		for i := 0; i < 32; i++ {
			telegramSRPXorHG[i] = hp[i] ^ hg[i]
		}
	})
}

// TelegramSRPPrime returns a fresh copy of the 256-byte Telegram 2FA DH safe prime P.
func TelegramSRPPrime() []byte {
	initTelegramSRPParams()
	out := make([]byte, len(telegramSRPPBytes))
	copy(out, telegramSRPPBytes)
	return out
}

func srpHash(chunks ...[]byte) []byte {
	h := sha256.New()
	for _, c := range chunks {
		h.Write(c)
	}
	return h.Sum(nil)
}

func srpSaltHash(data, salt []byte) []byte {
	return srpHash(salt, data, salt)
}

// TelegramSRPPH2 computes Telegram's PH2(password, salt1, salt2) = SH(PBKDF2-HMAC-SHA512(PH1, salt1, 100000), salt2).
func TelegramSRPPH2(password, salt1, salt2 []byte) []byte {
	ph1 := srpSaltHash(srpSaltHash(password, salt1), salt2)
	dk := pbkdf2.Key(ph1, salt1, 100000, 64, sha512.New)
	return srpSaltHash(dk, salt2)
}

func srpPad256(b []byte) ([256]byte, bool) {
	var out [256]byte
	if len(b) > 256 {
		return out, false
	}
	copy(out[256-len(b):], b)
	return out, true
}

func srpPad256Big(v *big.Int) ([256]byte, bool) {
	if v == nil || v.Sign() < 0 {
		return [256]byte{}, false
	}
	return srpPad256(v.Bytes())
}

// ComputeTelegramSRPVerifier derives the 256-byte SRP password verifier v = g^PH2(password, salt1, salt2) mod p.
func ComputeTelegramSRPVerifier(password, salt1, salt2 []byte) ([]byte, error) {
	initTelegramSRPParams()
	x := new(big.Int).SetBytes(TelegramSRPPH2(password, salt1, salt2))
	v := new(big.Int).Exp(telegramSRPGBig, x, telegramSRPPBig)
	padded, ok := srpPad256Big(v)
	if !ok {
		return nil, errors.New("srp verifier overflow")
	}
	return padded[:], nil
}

// GenerateTelegramSRPSalts generates fresh random salt1 (40 bytes) and salt2 (16 bytes) for REST 2FA setup.
func GenerateTelegramSRPSalts() (salt1, salt2 []byte, err error) {
	salt1 = make([]byte, 40)
	salt2 = make([]byte, 16)
	if _, err = rand.Read(salt1); err != nil {
		return nil, nil, err
	}
	if _, err = rand.Read(salt2); err != nil {
		return nil, nil, err
	}
	return salt1, salt2, nil
}

// VerifyTelegramSRPPlaintextPassword checks a plaintext password (from REST) against a stored User2FAPassword verifier.
func VerifyTelegramSRPPlaintextPassword(pw *User2FAPassword, plaintext string) bool {
	if pw == nil || !pw.Enabled || len(pw.Verifier) == 0 || plaintext == "" {
		return false
	}
	derived, err := ComputeTelegramSRPVerifier([]byte(plaintext), pw.Salt1, pw.Salt2)
	if err != nil {
		return false
	}
	want, ok1 := srpPad256(pw.Verifier)
	got, ok2 := srpPad256(derived)
	if !ok1 || !ok2 {
		return false
	}
	return subtle.ConstantTimeCompare(got[:], want[:]) == 1
}

// ValidateTelegramSRPVerifier checks that a client-supplied SRP verifier v satisfies 1 < v < p - 1.
func ValidateTelegramSRPVerifier(verifier []byte) ([]byte, error) {
	initTelegramSRPParams()
	if len(verifier) == 0 || len(verifier) > 256 {
		return nil, errors.New("invalid verifier length")
	}
	v := new(big.Int).SetBytes(verifier)
	one := big.NewInt(1)
	pMinusOne := new(big.Int).Sub(telegramSRPPBig, one)
	if v.Cmp(one) <= 0 || v.Cmp(pMinusOne) >= 0 {
		return nil, errors.New("verifier out of safe range")
	}
	padded, ok := srpPad256Big(v)
	if !ok {
		return nil, errors.New("verifier pad failed")
	}
	return padded[:], nil
}

// SRPChallenge holds a single-use server-side SRP challenge bound to one user.
type SRPChallenge struct {
	SRPID         int64
	UserUID       string
	SecretB       *big.Int
	SRPB          [256]byte
	Salt1         []byte
	Salt2         []byte
	Verifier      *big.Int
	VerifierBytes [256]byte
	ExpiresAt     time.Time
}

const (
	srpMaxChallengesPerUser = 4
	srpMaxChallengesGlobal  = 8192
)

// SRPChallengeCache stores ephemeral server-side SRP challenges with TTL and strict single-use consumption.
type SRPChallengeCache struct {
	mu     sync.Mutex
	items  map[int64]*SRPChallenge
	byUser map[string][]int64
}

func NewSRPChallengeCache() *SRPChallengeCache {
	return &SRPChallengeCache{
		items:  make(map[int64]*SRPChallenge),
		byUser: make(map[string][]int64),
	}
}

func (c *SRPChallengeCache) removeUserIndexLocked(uid string, srpID int64) {
	if c.byUser == nil || uid == "" {
		return
	}
	ids := c.byUser[uid]
	if len(ids) == 0 {
		return
	}
	out := ids[:0]
	for _, id := range ids {
		if id != srpID {
			out = append(out, id)
		}
	}
	if len(out) == 0 {
		delete(c.byUser, uid)
	} else {
		c.byUser[uid] = out
	}
}

// Issue creates a fresh SRP challenge (srp_id, srp_B) for userUID from their stored 2FA record.
func (c *SRPChallengeCache) Issue(pw *User2FAPassword, ttl time.Duration) (srpID int64, srpB []byte, err error) {
	if c == nil {
		return 0, nil, errors.New("srp cache nil")
	}
	initTelegramSRPParams()
	if pw == nil || !pw.Enabled || len(pw.Verifier) == 0 {
		return 0, nil, errors.New("2fa not enabled")
	}
	if ttl <= 0 {
		ttl = 10 * time.Minute
	}
	paddedV, okV := srpPad256(pw.Verifier)
	if !okV {
		return 0, nil, errors.New("invalid srp verifier length")
	}
	v := new(big.Int).SetBytes(paddedV[:])

	// Random 256-byte server secret b in [2, p-2]
	var bBuf [256]byte
	if _, err := rand.Read(bBuf[:]); err != nil {
		return 0, nil, err
	}
	b := new(big.Int).SetBytes(bBuf[:])
	b.Mod(b, new(big.Int).Sub(telegramSRPPBig, big.NewInt(3)))
	b.Add(b, big.NewInt(2))

	// g_b = g^b mod p; B = (k*v + g_b) mod p
	gb := new(big.Int).Exp(telegramSRPGBig, b, telegramSRPPBig)
	kv := new(big.Int).Mul(telegramSRPKBig, v)
	kv.Mod(kv, telegramSRPPBig)
	bigB := new(big.Int).Add(kv, gb)
	bigB.Mod(bigB, telegramSRPPBig)
	paddedB, ok := srpPad256Big(bigB)
	if !ok {
		return 0, nil, errors.New("srp B overflow")
	}

	var idBuf [8]byte
	if _, err := rand.Read(idBuf[:]); err != nil {
		return 0, nil, err
	}
	srpID = int64(binary.BigEndian.Uint64(idBuf[:]) & 0x7fffffffffffffff)
	if srpID == 0 {
		srpID = time.Now().UnixNano()
	}

	now := time.Now()
	ch := &SRPChallenge{
		SRPID:         srpID,
		UserUID:       pw.UserUID,
		SecretB:       b,
		SRPB:          paddedB,
		Salt1:         append([]byte(nil), pw.Salt1...),
		Salt2:         append([]byte(nil), pw.Salt2...),
		Verifier:      v,
		VerifierBytes: paddedV,
		ExpiresAt:     now.Add(ttl),
	}

	c.mu.Lock()
	if c.items == nil {
		c.items = make(map[int64]*SRPChallenge)
	}
	if c.byUser == nil {
		c.byUser = make(map[string][]int64)
	}
	// Clean expired/stale entries for this user and enforce bounded per-user cap (4)
	rawUserIDs := c.byUser[pw.UserUID]
	userIDs := rawUserIDs[:0]
	for _, id := range rawUserIDs {
		existing, exists := c.items[id]
		if !exists || existing == nil || now.After(existing.ExpiresAt) {
			delete(c.items, id)
			continue
		}
		userIDs = append(userIDs, id)
	}
	for len(userIDs) >= srpMaxChallengesPerUser {
		oldID := userIDs[0]
		delete(c.items, oldID)
		userIDs = userIDs[1:]
	}
	// Persist pruned per-user index before global-cap eviction so removeUserIndexLocked
	// never mutates a backing array aliased by a stale local slice header.
	if len(userIDs) == 0 {
		delete(c.byUser, pw.UserUID)
	} else {
		c.byUser[pw.UserUID] = userIDs
	}
	// Enforce bounded global cap (8192)
	if len(c.items) >= srpMaxChallengesGlobal {
		for k, existing := range c.items {
			if existing == nil || now.After(existing.ExpiresAt) {
				delete(c.items, k)
				if existing != nil {
					c.removeUserIndexLocked(existing.UserUID, k)
				}
			}
		}
		if len(c.items) >= srpMaxChallengesGlobal {
			var oldestID int64
			var oldestUID string
			var oldestExp time.Time
			first := true
			for k, existing := range c.items {
				if existing == nil {
					oldestID = k
					oldestUID = ""
					first = false
					break
				}
				if first || existing.ExpiresAt.Before(oldestExp) {
					oldestID = k
					oldestUID = existing.UserUID
					oldestExp = existing.ExpiresAt
					first = false
				}
			}
			if !first {
				delete(c.items, oldestID)
				c.removeUserIndexLocked(oldestUID, oldestID)
			}
		}
	}
	for {
		if _, collision := c.items[srpID]; !collision && srpID != 0 {
			break
		}
		srpID++
		if srpID <= 0 {
			srpID = 1
		}
	}
	ch.SRPID = srpID
	c.items[srpID] = ch
	c.byUser[pw.UserUID] = append(c.byUser[pw.UserUID], srpID)
	c.mu.Unlock()

	outB := make([]byte, 256)
	copy(outB, paddedB[:])
	return srpID, outB, nil
}

// InvalidateUser deletes all cached SRP challenges belonging to uid.
func (c *SRPChallengeCache) InvalidateUser(uid string) {
	if c == nil || uid == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.byUser == nil {
		return
	}
	ids := c.byUser[uid]
	for _, id := range ids {
		delete(c.items, id)
	}
	delete(c.byUser, uid)
}

// SRPVerifyStatus classifies the outcome of an SRP-6a challenge verification so MTProto
// callers can emit official Telegram 400 SRP_ID_INVALID (missing/expired/consumed/rotated
// challenge) vs 400 PASSWORD_HASH_INVALID (empty/malformed input or wrong password proof).
type SRPVerifyStatus int

const (
	SRPVerifyOK SRPVerifyStatus = iota
	SRPVerifyIDInvalid
	SRPVerifyHashInvalid
)

// VerifyAndConsume atomically consumes srpID and verifies client (A, M1) against the stored challenge
// strictly bound to the caller's live DB 2FA record (Salt1, Salt2, and 256-byte padded Verifier).
func (c *SRPChallengeCache) VerifyAndConsume(userUID string, srpID int64, rec *User2FAPassword, clientA, clientM1 []byte) bool {
	return c.VerifyAndConsumeStatus(userUID, srpID, rec, clientA, clientM1) == SRPVerifyOK
}

// VerifyAndConsumeStatus atomically verifies client (A, M1) against srpID and the caller's live DB
// 2FA record, returning exact typed status:
//   - SRPVerifyHashInvalid: srpID == 0, empty/oversized A, invalid M1 length, A out of safe range (A<=0, A>=p, u==0),
//     or M1 mismatch against a live matching challenge (challenge is consumed on owner's wrong proof).
//   - SRPVerifyIDInvalid: srpID not found, expired, consumed, invalidated, owned by another user (without
//     evicting the victim's entry — zero cross-user existence oracle), or live DB rec missing/disabled/rotated
//     (still evicting the caller's stale entry).
//   - SRPVerifyOK: challenge matched live DB record and M1 verified.
func (c *SRPChallengeCache) VerifyAndConsumeStatus(userUID string, srpID int64, rec *User2FAPassword, clientA, clientM1 []byte) SRPVerifyStatus {
	initTelegramSRPParams()
	if srpID == 0 || len(clientA) == 0 || len(clientA) > 256 || len(clientM1) != 32 {
		return SRPVerifyHashInvalid
	}
	if c == nil || userUID == "" {
		return SRPVerifyIDInvalid
	}
	now := time.Now()
	c.mu.Lock()
	ch, ok := c.items[srpID]
	if ok {
		if ch == nil || now.After(ch.ExpiresAt) {
			delete(c.items, srpID)
			if ch != nil {
				c.removeUserIndexLocked(ch.UserUID, srpID)
			}
			c.mu.Unlock()
			return SRPVerifyIDInvalid
		}
		if ch.UserUID != userUID {
			// NEVER consume/delete another user's active challenge!
			// Return SRPVerifyIDInvalid (identical to not-found -> zero cross-user existence oracle).
			c.mu.Unlock()
			return SRPVerifyIDInvalid
		}
		// Strict single-use consumption ONLY for the rightful challenge owner
		delete(c.items, srpID)
		c.removeUserIndexLocked(ch.UserUID, srpID)
	}
	c.mu.Unlock()

	if !ok {
		return SRPVerifyIDInvalid
	}
	// Live-record binding: reject stale challenges immediately after 2FA rotation or disable+re-enable (MTProto or REST).
	// The caller's stale challenge entry has already been evicted above.
	if rec == nil || !rec.Enabled || len(rec.Verifier) == 0 || rec.UserUID != userUID || ch.UserUID != rec.UserUID {
		return SRPVerifyIDInvalid
	}
	recVerifier, okRV := srpPad256(rec.Verifier)
	if !okRV {
		return SRPVerifyIDInvalid
	}
	if len(ch.Salt1) != len(rec.Salt1) || subtle.ConstantTimeCompare(ch.Salt1, rec.Salt1) != 1 {
		return SRPVerifyIDInvalid
	}
	if len(ch.Salt2) != len(rec.Salt2) || subtle.ConstantTimeCompare(ch.Salt2, rec.Salt2) != 1 {
		return SRPVerifyIDInvalid
	}
	if subtle.ConstantTimeCompare(ch.VerifierBytes[:], recVerifier[:]) != 1 {
		return SRPVerifyIDInvalid
	}
	ga, okA := srpPad256(clientA)
	if !okA {
		return SRPVerifyHashInvalid
	}
	aBig := new(big.Int).SetBytes(ga[:])
	if aBig.Sign() <= 0 || aBig.Cmp(telegramSRPPBig) >= 0 {
		return SRPVerifyHashInvalid
	}
	// u = H(ga || gb)
	u := new(big.Int).SetBytes(srpHash(ga[:], ch.SRPB[:]))
	if u.Sign() <= 0 {
		return SRPVerifyHashInvalid
	}
	// S_b = (A * v^u mod p)^b mod p
	vu := new(big.Int).Exp(ch.Verifier, u, telegramSRPPBig)
	base := new(big.Int).Mul(aBig, vu)
	base.Mod(base, telegramSRPPBig)
	sbBig := new(big.Int).Exp(base, ch.SecretB, telegramSRPPBig)
	sb, okSB := srpPad256Big(sbBig)
	if !okSB {
		return SRPVerifyHashInvalid
	}
	kb := sha256.Sum256(sb[:])
	expectedM1 := srpHash(
		telegramSRPXorHG[:],
		srpHash(ch.Salt1),
		srpHash(ch.Salt2),
		ga[:],
		ch.SRPB[:],
		kb[:],
	)
	if subtle.ConstantTimeCompare(expectedM1, clientM1) != 1 {
		return SRPVerifyHashInvalid
	}
	return SRPVerifyOK
}
