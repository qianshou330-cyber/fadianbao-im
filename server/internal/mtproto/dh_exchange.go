package mtproto

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/clock"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/exchange"
	"github.com/gotd/td/mt"
	"github.com/gotd/td/proto"
	"github.com/gotd/td/proto/codec"
	"github.com/gotd/td/transport"
)

const (
	dhExchangeTotalTimeout  = 15 * time.Second
	dhExchangeStepTimeout   = 15 * time.Second
	maxDHMsgsAckSkip        = 3
	maxDHResPQRetries       = 2
	maxDHConcurrentNonces   = maxDHResPQRetries + 1 // 3 concurrent nonces: Perm + Temp + MediaTemp (4th unprogressed req_pq rejected)
	maxDHTotalReqPQPerBatch = 6
	dhOfficialPrimeHex      = "C71CAEB9C6B1C9048E6C522F70F13F73980D40238E3E21C14934D037563D930F" +
		"48198A0AA7C14058229493D22530F4DBFA336F6E0AC925139543AED44CCE7C37" +
		"20FD51F69458705AC68CD4FE6B6B13ABDC9746512969328454F18FAF8C595F64" +
		"2477FE96BB2A941D5BCD1D4AC8CC49880708FA9B378E3C4F3A9060BEE67CF9A4" +
		"A4A695811051907E162753B56B0F6B410DBA74D8A84B2A14B3144E0EF1284754" +
		"FD17ED950D5965B4B9DD46582DB1178D169C6BC465B0D6FF9CA3928FEF5B9AE4" +
		"E418FC15E83EBEA0F87FA9FF5EED70050DED2849F47BF959D956850CE929851F" +
		"0D8115F635B105EE2E4E15D04B2454BF6F4FADF034B10403119CD8E3B92FCC5B"
)

var dhOfficialPrime = func() *big.Int {
	raw, err := hex.DecodeString(dhOfficialPrimeHex)
	if err != nil {
		panic(err)
	}
	return new(big.Int).SetBytes(raw)
}()

// dhSafetyMin = 2^(2048-64) per MTProto 2.0 DH safety specification.
var dhSafetyMin = new(big.Int).Lsh(big.NewInt(1), 2048-64)

// isSafeDHPublicValue verifies 2^(2048-64) < val < p - 2^(2048-64).
func isSafeDHPublicValue(val, p *big.Int) bool {
	if val == nil || p == nil {
		return false
	}
	if val.Cmp(dhSafetyMin) <= 0 {
		return false
	}
	upper := new(big.Int).Sub(p, dhSafetyMin)
	return val.Cmp(upper) < 0
}

// isUnencryptedMsgsAck detects unencrypted TL_msgs_ack (0x62d6b459) packets
// sent by Android tgnet (Handshake::sendAckRequest) during and immediately after DH exchange.
func isUnencryptedMsgsAck(raw []byte) bool {
	if len(raw) < 24 {
		return false
	}
	if binary.LittleEndian.Uint64(raw[:8]) != 0 {
		return false
	}
	return binary.LittleEndian.Uint32(raw[20:24]) == mt.MsgsAckTypeID
}

// normalizeClientDC normalizes MTProto DC identifiers from obfs2 headers or
// PQInnerDataDC/PQInnerDataTempDC. Android tgnet uses negative DC IDs for
// media temp auth keys (HandshakeTypeMediaTemp) and +10000 offsets in test mode.
func normalizeClientDC(dc int) int {
	if dc < 0 {
		dc = -dc
	}
	if dc > 10000 {
		dc -= 10000
	}
	if dc < 1 || dc > 5 {
		return 0
	}
	return dc
}

type dhExchangeResult struct {
	Key          crypto.AuthKey
	ServerSalt   int64
	NegotiatedDC int
	IsTemp       bool
	ExpiresIn    int
}

type dhReqPQ struct {
	Type  uint32
	Nonce bin.Int128
}

func (r *dhReqPQ) Decode(b *bin.Buffer) error {
	var (
		legacy mt.ReqPqRequest
		multi  mt.ReqPqMultiRequest
	)
	id, err := b.PeekID()
	if err != nil {
		return err
	}
	r.Type = id
	switch id {
	case legacy.TypeID():
		if err := legacy.Decode(b); err != nil {
			return err
		}
		r.Nonce = legacy.Nonce
		return nil
	case multi.TypeID():
		if err := multi.Decode(b); err != nil {
			return err
		}
		r.Nonce = multi.Nonce
		return nil
	default:
		return bin.NewUnexpectedID(id)
	}
}

type dhUnencryptedMsg struct {
	Type   uint32
	Req    dhReqPQ
	DH     mt.ReqDHParamsRequest
	Client mt.SetClientDHParamsRequest
}

func (m *dhUnencryptedMsg) Decode(b *bin.Buffer) error {
	id, err := b.PeekID()
	if err != nil {
		return err
	}
	m.Type = id
	switch id {
	case mt.ReqPqRequestTypeID, mt.ReqPqMultiRequestTypeID:
		return m.Req.Decode(b)
	case mt.ReqDHParamsRequestTypeID:
		return m.DH.Decode(b)
	case mt.SetClientDHParamsRequestTypeID:
		return m.Client.Decode(b)
	default:
		return bin.NewUnexpectedID(id)
	}
}

type dhStage uint8

const (
	dhStageWaitReqDH dhStage = iota + 1
	dhStageWaitSetClient
)

var errDHRateLimitExceeded = errors.New("dh rate limit exceeded")

type dhPendingState struct {
	nonce        bin.Int128
	serverNonce  bin.Int128
	newNonce     bin.Int256
	stage        dhStage
	retries      int
	createdAt    time.Time
	negotiatedDC int
	isTemp       bool
	expiresIn    int
	a            *big.Int
	aesKey       []byte
	aesIV        []byte
}

// connDHState persists in-flight multi-nonce DH handshakes across interleaved encrypted frames
// on a single TCP connection (e.g. Android tgnet sending auth.bindTempAuthKey on Temp while
// MediaTemp DH is still in flight on the same socket). Owned exclusively by handleRawConn goroutine.
type connDHState struct {
	states            map[bin.Int128]*dhPendingState
	unprogressedReqPQ int
	lastReqPQAt       time.Time
}

func (s *connDHState) pruneExpired(now time.Time) {
	if s == nil {
		return
	}
	for k, st := range s.states {
		if !st.createdAt.IsZero() && now.Sub(st.createdAt) > dhExchangeTotalTimeout {
			delete(s.states, k)
		}
	}
	if len(s.states) == 0 && !s.lastReqPQAt.IsZero() && now.Sub(s.lastReqPQAt) > dhExchangeTotalTimeout {
		s.unprogressedReqPQ = 0
	}
}

func (s *connDHState) hasPending() bool {
	if s == nil || len(s.states) == 0 {
		return false
	}
	s.pruneExpired(time.Now())
	return len(s.states) > 0
}

func writeDHUnencrypted(ctx context.Context, conn transport.Conn, b *bin.Buffer, data bin.Encoder) error {
	b.Reset()
	if err := data.Encode(b); err != nil {
		return err
	}
	msg := proto.UnencryptedMessage{
		MessageID:   int64(proto.NewMessageID(clock.System.Now(), proto.MessageServerResponse)),
		MessageData: b.Copy(),
	}
	b.Reset()
	if err := msg.Encode(b); err != nil {
		return err
	}
	wctx, cancel := context.WithTimeout(ctx, dhExchangeStepTimeout)
	defer cancel()
	return conn.Send(wctx, b)
}

func readDHUnencrypted(ctx context.Context, conn transport.Conn, b *bin.Buffer, data bin.Decoder) error {
	ackSkipped := 0
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		b.Reset()
		rctx, cancel := context.WithTimeout(ctx, dhExchangeStepTimeout)
		err := conn.Recv(rctx, b)
		cancel()
		if err != nil {
			return err
		}

		// Skip unencrypted TL_msgs_ack sent by Android tgnet during DH exchange (bounded to 3 consecutive).
		if isUnencryptedMsgsAck(b.Buf) {
			ackSkipped++
			if ackSkipped > maxDHMsgsAckSkip {
				return errors.New("too many unencrypted msgs_ack during DH exchange")
			}
			continue
		}

		// Surface encrypted frames to caller (e.g. tdesktop fake req_pq liveness probe or post-DH traffic).
		var keyID [8]byte
		if err := b.PeekN(keyID[:], len(keyID)); err == nil && keyID != ([8]byte{}) {
			return &exchange.UnexpectedEncryptedError{
				AuthKeyID: keyID,
				Frame:     append([]byte(nil), b.Buf...),
			}
		}

		var msg proto.UnencryptedMessage
		if err := msg.Decode(b); err != nil {
			return err
		}
		if proto.MessageID(msg.MessageID).Type() != proto.MessageFromClient {
			return errors.New("bad msg type")
		}
		b.ResetTo(msg.MessageData)
		if id, err := b.PeekID(); err == nil && id == mt.MsgsAckTypeID {
			ackSkipped++
			if ackSkipped > maxDHMsgsAckSkip {
				return errors.New("too many msgs_ack during DH exchange")
			}
			continue
		}
		return data.Decode(b)
	}
}

func generateDHGA(g int, dhPrime *big.Int) (a, ga *big.Int, err error) {
	if err := crypto.CheckGP(g, dhPrime); err != nil {
		return nil, nil, err
	}
	gBig := big.NewInt(int64(g))
	one := big.NewInt(1)
	dhPrimeMinusOne := new(big.Int).Sub(dhPrime, one)
	safetyRangeMin := new(big.Int).Exp(big.NewInt(2), big.NewInt(crypto.RSAKeyBits-64), nil)
	safetyRangeMax := new(big.Int).Sub(dhPrime, safetyRangeMin)
	randMax := new(big.Int).SetBit(big.NewInt(0), crypto.RSAKeyBits, 1)
	for {
		a, err = rand.Int(rand.Reader, randMax)
		if err != nil {
			return nil, nil, err
		}
		ga = new(big.Int).Exp(gBig, a, dhPrime)
		if crypto.InRange(ga, one, dhPrimeMinusOne) && crypto.InRange(ga, safetyRangeMin, safetyRangeMax) {
			return a, ga, nil
		}
	}
}

// runServerDHExchange executes MTProto 2.0 server-side RSA-2048 + DH key exchange
// with full compatibility across Windows tdesktop, Android tgnet (unencrypted
// msgs_ack + negative media-temp DC IDs + pipelined multi-nonce handshakes + random obfs2 DC bytes), and iOS MTProtoKit.
func (g *Gateway) runServerDHExchange(ctx context.Context, conn transport.Conn, defaultDC int) (dhExchangeResult, error) {
	return g.runServerDHExchangeForIP(ctx, conn, defaultDC, "")
}

func (g *Gateway) acquireDHSlot(ctx context.Context) (func(), bool) {
	sem := g.dhSem
	if sem == nil {
		return func() {}, true
	}
	wait := g.dhSemWait
	if wait <= 0 {
		wait = defaultDHSemAcquireWait
	}
	select {
	case sem <- struct{}{}:
		return func() { <-sem }, true
	default:
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case sem <- struct{}{}:
		return func() { <-sem }, true
	case <-timer.C:
		return nil, false
	case <-ctx.Done():
		return nil, false
	}
}

func (g *Gateway) runServerDHExchangeForIP(ctx context.Context, conn transport.Conn, defaultDC int, clientIP string) (dhExchangeResult, error) {
	var last dhExchangeResult
	err := g.runServerDHExchangeBatchForIP(ctx, conn, defaultDC, clientIP, nil, true, func(res dhExchangeResult) {
		last = res
	})
	return last, err
}

// runServerDHExchangeBatchForIP supports both single-handshake clients and Android tgnet's
// beginHandshake(HandshakeTypeAll) which pipelines up to 3 concurrent handshakes (Perm + Temp + MediaTemp)
// over a single TCP connection, routing each step by Nonce while strictly bounding retries and state count.
func (g *Gateway) runServerDHExchangeBatchForIP(
	ctx context.Context,
	conn transport.Conn,
	defaultDC int,
	clientIP string,
	connState *connDHState,
	firstReqPQPreCharged bool,
	onKey func(dhExchangeResult),
) error {
	releaseDH, ok := g.acquireDHSlot(ctx)
	if !ok {
		return errors.New("dh concurrency limit exceeded")
	}
	defer releaseDH()

	dhCtx, dhCancel := context.WithTimeout(ctx, dhExchangeTotalTimeout)
	defer dhCancel()

	wrapKeyNotFound := func(err error) error {
		return &exchange.ServerExchangeError{Code: codec.CodeAuthKeyNotFound, Err: err}
	}
	key := exchange.PrivateKey{RSA: g.rsaKey}
	pq := big.NewInt(0x17ED48941A08F981)
	b := new(bin.Buffer)

	if connState == nil {
		connState = &connDHState{}
	}
	if connState.states == nil {
		connState.states = make(map[bin.Int128]*dhPendingState, maxDHConcurrentNonces)
	}
	states := connState.states
	totalReqPQ := 0
	completedAny := false

	for {
		var msg dhUnencryptedMsg
		if err := readDHUnencrypted(dhCtx, conn, b, &msg); err != nil {
			return err
		}

		now := time.Now()
		connState.pruneExpired(now)

		switch msg.Type {
		case mt.ReqPqRequestTypeID, mt.ReqPqMultiRequestTypeID:
			totalReqPQ++
			connState.unprogressedReqPQ++
			connState.lastReqPQAt = now
			if totalReqPQ > maxDHTotalReqPQPerBatch || connState.unprogressedReqPQ > maxDHConcurrentNonces {
				return errors.New("dh exchange retry limit exceeded")
			}
			// If handleRawConn pre-charged the first req_pq, skip double-charging it; charge every other req_pq.
			needCharge := !(firstReqPQPreCharged && totalReqPQ == 1)
			if needCharge && clientIP != "" && !g.allowDHExchange(clientIP) {
				return errDHRateLimitExceeded
			}
			st, exists := states[msg.Req.Nonce]
			if exists {
				st.retries++
				if st.retries > maxDHResPQRetries {
					return errors.New("dh exchange retry limit exceeded")
				}
				st.createdAt = now
				st.stage = dhStageWaitReqDH
			} else {
				if len(states) >= maxDHConcurrentNonces {
					return errors.New("dh exchange retry limit exceeded")
				}
				serverNonce, err := crypto.RandInt128(rand.Reader)
				if err != nil {
					return fmt.Errorf("generate server nonce: %w", err)
				}
				st = &dhPendingState{
					nonce:       msg.Req.Nonce,
					serverNonce: serverNonce,
					stage:       dhStageWaitReqDH,
					createdAt:   now,
				}
				states[msg.Req.Nonce] = st
			}
			if err := writeDHUnencrypted(dhCtx, conn, b, &mt.ResPQ{
				Pq:          pq.Bytes(),
				Nonce:       st.nonce,
				ServerNonce: st.serverNonce,
				ServerPublicKeyFingerprints: []int64{
					key.Fingerprint(),
				},
			}); err != nil {
				return err
			}

		case mt.ReqDHParamsRequestTypeID:
			st, exists := states[msg.DH.Nonce]
			if !exists || st.stage != dhStageWaitReqDH || msg.DH.ServerNonce != st.serverNonce {
				return wrapKeyNotFound(errors.New("pq_inner_data nonce/server_nonce mismatch"))
			}

			negotiatedDC := defaultDC
			if negotiatedDC < 1 || negotiatedDC > 5 {
				negotiatedDC = g.dcID
			}
			isTempKey := false
			tempExpiresIn := 0

			r, err := crypto.DecodeRSAPad(msg.DH.EncryptedData, key.RSA)
			if err != nil {
				return wrapKeyNotFound(err)
			}
			b.ResetTo(r)

			d, err := mt.DecodePQInnerData(b)
			if err != nil {
				return err
			}
			switch innerDataDC := d.(type) {
			case *mt.PQInnerDataDC:
				ndc := normalizeClientDC(innerDataDC.DC)
				if ndc == 0 {
					return &exchange.ServerExchangeError{
						Code: codec.CodeWrongDC,
						Err:  fmt.Errorf("wrong DC ID: %d", innerDataDC.DC),
					}
				}
				negotiatedDC = ndc
			case *mt.PQInnerDataTempDC:
				ndc := normalizeClientDC(innerDataDC.DC)
				if ndc == 0 {
					return &exchange.ServerExchangeError{
						Code: codec.CodeWrongDC,
						Err:  fmt.Errorf("wrong temp DC ID: %d", innerDataDC.DC),
					}
				}
				negotiatedDC = ndc
				isTempKey = true
				tempExpiresIn = innerDataDC.ExpiresIn
			}
			if d.GetNonce() != st.nonce || d.GetServerNonce() != st.serverNonce {
				return wrapKeyNotFound(errors.New("pq_inner_data nonce/server_nonce mismatch"))
			}

			dhG := 3
			a, ga, err := generateDHGA(dhG, dhOfficialPrime)
			if err != nil {
				return fmt.Errorf("generate g_a: %w", err)
			}
			data := mt.ServerDHInnerData{
				Nonce:       st.nonce,
				ServerNonce: st.serverNonce,
				G:           dhG,
				GA:          ga.Bytes(),
				DhPrime:     dhOfficialPrime.Bytes(),
				ServerTime:  int(clock.System.Now().Unix()),
			}
			b.Reset()
			if err := data.Encode(b); err != nil {
				return err
			}

			newNonce := d.GetNewNonce()
			aesKey, aesIV := crypto.TempAESKeys(newNonce.BigInt(), st.serverNonce.BigInt())
			answer, err := crypto.EncryptExchangeAnswer(rand.Reader, b.Raw(), aesKey, aesIV)
			if err != nil {
				return err
			}

			st.newNonce = newNonce
			st.negotiatedDC = negotiatedDC
			st.isTemp = isTempKey
			st.expiresIn = tempExpiresIn
			st.a = a
			st.aesKey = aesKey
			st.aesIV = aesIV
			st.stage = dhStageWaitSetClient
			connState.unprogressedReqPQ = 0

			if err := writeDHUnencrypted(dhCtx, conn, b, &mt.ServerDHParamsOk{
				Nonce:           st.nonce,
				ServerNonce:     st.serverNonce,
				EncryptedAnswer: answer,
			}); err != nil {
				return err
			}

		case mt.SetClientDHParamsRequestTypeID:
			st, exists := states[msg.Client.Nonce]
			if !exists || st.stage != dhStageWaitSetClient || msg.Client.ServerNonce != st.serverNonce {
				return wrapKeyNotFound(errors.New("client_dh_inner_data nonce/server_nonce mismatch"))
			}

			decrypted, err := crypto.DecryptExchangeAnswer(msg.Client.EncryptedData, st.aesKey, st.aesIV)
			if err != nil {
				return wrapKeyNotFound(fmt.Errorf("decrypt exchange answer: %w", err))
			}
			b.ResetTo(decrypted)

			var clientInnerData mt.ClientDHInnerData
			if err := clientInnerData.Decode(b); err != nil {
				return wrapKeyNotFound(err)
			}
			if clientInnerData.Nonce != st.nonce || clientInnerData.ServerNonce != st.serverNonce {
				return wrapKeyNotFound(errors.New("client_dh_inner_data nonce/server_nonce mismatch"))
			}

			gB := new(big.Int).SetBytes(clientInnerData.GB)
			if !isSafeDHPublicValue(gB, dhOfficialPrime) {
				return wrapKeyNotFound(errors.New("unsafe g_b outside MTProto DH security range"))
			}
			var authKey crypto.Key
			if !crypto.FillBytes(new(big.Int).Exp(gB, st.a, dhOfficialPrime), authKey[:]) {
				return wrapKeyNotFound(errors.New("auth_key is too big"))
			}

			if err := writeDHUnencrypted(dhCtx, conn, b, &mt.DhGenOk{
				Nonce:         st.nonce,
				ServerNonce:   st.serverNonce,
				NewNonceHash1: crypto.NonceHash1(st.newNonce, authKey),
			}); err != nil {
				return err
			}

			res := dhExchangeResult{
				Key:          authKey.WithID(),
				ServerSalt:   crypto.ServerSalt(st.newNonce, st.serverNonce),
				NegotiatedDC: st.negotiatedDC,
				IsTemp:       st.isTemp,
				ExpiresIn:    st.expiresIn,
			}
			delete(states, st.nonce)
			completedAny = true
			connState.unprogressedReqPQ = 0
			if onKey != nil {
				onKey(res)
			}
			if len(states) == 0 {
				return nil
			}

		default:
			if completedAny && len(states) == 0 {
				return nil
			}
			return bin.NewUnexpectedID(msg.Type)
		}
	}
}
