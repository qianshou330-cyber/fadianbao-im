package mtproto

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/binary"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"fadianbao/server/internal/api"
	"fadianbao/server/internal/config"
	"fadianbao/server/internal/models"
	"fadianbao/server/internal/routesign"
	"fadianbao/server/internal/store"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/mt"
	"github.com/gotd/td/proto"
	"github.com/gotd/td/proto/codec"
	"github.com/gotd/td/tg"
)

// countingStore wraps store.MemoryStore to assert DB read/write amplification bounds in Anti-DDoS tests.
type countingStore struct {
	*store.MemoryStore
	getAuthKeyCalls    atomic.Int64
	saveAuthKeyCalls   atomic.Int64
	listUsersCalls     atomic.Int64
	resolveMsgIDCalls  atomic.Int64
}

func (c *countingStore) GetMTProtoAuthKey(ctx context.Context, keyID int64) (*models.MTProtoAuthKey, error) {
	c.getAuthKeyCalls.Add(1)
	return c.MemoryStore.GetMTProtoAuthKey(ctx, keyID)
}

func (c *countingStore) UpsertMTProtoAuthKey(ctx context.Context, rec *models.MTProtoAuthKey) error {
	c.saveAuthKeyCalls.Add(1)
	return c.MemoryStore.UpsertMTProtoAuthKey(ctx, rec)
}

func (c *countingStore) ListAllUsersForSync(ctx context.Context, limit int) ([]models.User, error) {
	c.listUsersCalls.Add(1)
	return c.MemoryStore.ListAllUsersForSync(ctx, limit)
}

func (c *countingStore) ResolveMTProtoMsgID(ctx context.Context, tgMsgID int) (string, error) {
	c.resolveMsgIDCalls.Add(1)
	return c.MemoryStore.ResolveMTProtoMsgID(ctx, tgMsgID)
}

func newCountingAntiDDoSGateway(t *testing.T) (*Gateway, *countingStore, func()) {
	t.Helper()
	mem := store.NewMemoryStore()
	cs := &countingStore{MemoryStore: mem}
	cfg := config.Config{
		Port:                "0",
		ClusterID:           "fdb-r14-antiddos",
		JWTSecret:           "r14-antiddos-jwt-secret",
		AdminUsername:       "admin",
		AdminPassword:       "Admin123456!",
		SeedTestAccounts:    true,
		TestAccountPassword: "Test123456!",
		MediaDir:            t.TempDir(),
		PublicAPIURL:        "http://127.0.0.1:8080",
	}
	apiSrv := api.NewServer(cfg, cs, nil)
	ctx := context.Background()
	if err := apiSrv.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}
	if err := apiSrv.EnsureTestAccounts(ctx); err != nil {
		t.Fatalf("ensure test accounts: %v", err)
	}
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa generate: %v", err)
	}
	gw, err := NewGateway(cfg, cs, apiSrv.Hub(), apiSrv, &Options{
		RSAKey:     rsaKey,
		DCID:       2,
		PublicHost: "origin.fallback.example",
		PublicPort: 443,
	})
	if err != nil {
		t.Fatalf("NewGateway: %v", err)
	}
	return gw, cs, func() {}
}

func writeIntermediateUnencrypted(t *testing.T, mc *mtConn, obj bin.Encoder) error {
	t.Helper()
	payload := &bin.Buffer{}
	if err := obj.Encode(payload); err != nil {
		t.Fatalf("encode unencrypted payload: %v", err)
	}
	msg := proto.UnencryptedMessage{
		MessageID:   time.Now().UnixNano() &^ 3,
		MessageData: payload.Copy(),
	}
	frame := &bin.Buffer{}
	if err := msg.Encode(frame); err != nil {
		t.Fatalf("encode unencrypted wrapper: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	return mc.Send(ctx, frame)
}

// Vector 1: Single-connection DH infinite loop & msgs_ack flood MUST be bounded and disconnect!
func TestRound14AntiDDoS_V1_DHInfiniteLoopBounded(t *testing.T) {
	gw, _, cleanup := newCountingAntiDDoSGateway(t)
	defer cleanup()

	// 1a. Repeated req_pq_multi retries > maxDHResPQRetries (2) MUST close the connection.
	{
		serverRaw, clientRaw := net.Pipe()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan struct{})
		go func() {
			defer close(done)
			gw.HandleRawConn(ctx, serverRaw)
		}()

		// Send Intermediate header (0xeeeeeeee)
		if _, err := clientRaw.Write(codec.IntermediateClientStart[:]); err != nil {
			t.Fatalf("write intermediate header: %v", err)
		}
		clientMC := newMTConn(clientRaw, clientRaw, clientRaw, serverIntermediateCodec{})

		// Initial req_pq_multi + maxDHResPQRetries (2) = 3 total ResPQ responses allowed; 4th MUST fail & close.
		resPQCount := 0
		disconnected := false
		for i := 0; i < 6; i++ {
			var nonce bin.Int128
			nonce[0] = byte(i + 1)
			if err := writeIntermediateUnencrypted(t, clientMC, &mt.ReqPqMultiRequest{Nonce: nonce}); err != nil {
				disconnected = true
				break
			}
			rctx, rcancel := context.WithTimeout(context.Background(), 2*time.Second)
			respBuf := &bin.Buffer{}
			err := clientMC.Recv(rctx, respBuf)
			rcancel()
			if err != nil {
				disconnected = true
				break
			}
			resPQCount++
		}
		_ = clientRaw.Close()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatalf("HandleRawConn did not terminate after excessive DH retries")
		}
		if !disconnected {
			t.Fatalf("P0-D1 REGRESSION: server failed to disconnect single-conn req_pq_multi loop!")
		}
		if resPQCount > maxDHResPQRetries+1 {
			t.Fatalf("P0-D1 REGRESSION: server answered %d ResPQ (> max %d)", resPQCount, maxDHResPQRetries+1)
		}
	}

	// 1b. > maxDHMsgsAckSkip (3) consecutive unencrypted msgs_ack during DH MUST disconnect!
	{
		serverRaw, clientRaw := net.Pipe()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan struct{})
		go func() {
			defer close(done)
			gw.HandleRawConn(ctx, serverRaw)
		}()
		_, _ = clientRaw.Write(codec.IntermediateClientStart[:])
		clientMC := newMTConn(clientRaw, clientRaw, clientRaw, serverIntermediateCodec{})

		var nonce bin.Int128
		nonce[0] = 0x42
		if err := writeIntermediateUnencrypted(t, clientMC, &mt.ReqPqMultiRequest{Nonce: nonce}); err != nil {
			t.Fatalf("send initial req_pq_multi: %v", err)
		}
		rctx, rcancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = clientMC.Recv(rctx, &bin.Buffer{})
		rcancel()

		// Now flood 5 consecutive unencrypted msgs_ack packets (limit is 3).
		for i := 0; i < 5; i++ {
			_ = writeIntermediateUnencrypted(t, clientMC, &mt.MsgsAck{MsgIDs: []int64{int64(i + 1)}})
		}
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			_ = clientRaw.Close()
			t.Fatalf("P0-D1 REGRESSION: server did not disconnect after >3 unencrypted msgs_ack during DH")
		}
		_ = clientRaw.Close()
	}
}

// Vector 2: Pre-handshake slowloris MUST consume per-IP slot on Accept BEFORE handshake and reap quickly!
func TestRound14AntiDDoS_V2_PreHandshakeSlotAndSlowloris(t *testing.T) {
	gw, _, cleanup := newCountingAntiDDoSGateway(t)
	defer cleanup()
	gw.maxConnsPerIP = 4
	gw.handshakeTimeout = 180 * time.Millisecond

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = gw.Serve(ctx, ln) }()
	defer ln.Close()

	// Open 4 silent slowloris TCP connections (send 0 bytes).
	slowConns := make([]net.Conn, 0, 4)
	for i := 0; i < 4; i++ {
		c, err := net.DialTimeout("tcp", ln.Addr().String(), time.Second)
		if err != nil {
			t.Fatalf("dial slowloris %d: %v", i, err)
		}
		slowConns = append(slowConns, c)
	}
	defer func() {
		for _, c := range slowConns {
			_ = c.Close()
		}
	}()
	time.Sleep(40 * time.Millisecond)

	// 5th connection from the SAME IP MUST be dropped immediately on Accept (before sending any handshake bytes)!
	c5, err := net.DialTimeout("tcp", ln.Addr().String(), time.Second)
	if err == nil {
		_ = c5.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
		var one [1]byte
		_, rerr := c5.Read(one[:])
		_ = c5.Close()
		if rerr == nil {
			t.Fatalf("P0-D2 REGRESSION: 5th connection bypassed pre-handshake maxConnsPerIP=4 cap!")
		}
		var netErr net.Error
		if errors.As(rerr, &netErr) && netErr.Timeout() {
			t.Fatalf("P0-D2 REGRESSION: 5th connection stayed open instead of immediate pre-handshake rejection!")
		}
	}

	// Wait for fast handshakeTimeout (180ms) to reap the 4 silent slowloris slots.
	time.Sleep(320 * time.Millisecond)

	// Now a legitimate connection completing handshake (Intermediate + ReqPqMulti) MUST succeed immediately!
	good, err := net.DialTimeout("tcp", ln.Addr().String(), time.Second)
	if err != nil {
		t.Fatalf("dial good client after slowloris reap: %v", err)
	}
	defer good.Close()
	if _, err := good.Write(codec.IntermediateClientStart[:]); err != nil {
		t.Fatalf("good write header: %v", err)
	}
	goodMC := newMTConn(good, good, good, serverIntermediateCodec{})
	var nonce bin.Int128
	nonce[0] = 0x77
	if err := writeIntermediateUnencrypted(t, goodMC, &mt.ReqPqMultiRequest{Nonce: nonce}); err != nil {
		t.Fatalf("good send ReqPqMulti: %v", err)
	}
	rctx, rcancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer rcancel()
	resp := &bin.Buffer{}
	if err := goodMC.Recv(rctx, resp); err != nil {
		t.Fatalf("expected healthy client to receive ResPQ after slowloris slots reaped, got: %v", err)
	}
}

// Vector 3: Unknown authKeyID flood disconnects at 3rd hit + negative cache & 10/s IP rate limit protect DB!
func TestRound14AntiDDoS_V3_UnknownAuthKeyFloodAndNegCache(t *testing.T) {
	gw, cs, cleanup := newCountingAntiDDoSGateway(t)
	defer cleanup()

	// 3a. Single connection sending 10 frames with unknown authKeyID MUST disconnect after 3 hits!
	{
		serverRaw, clientRaw := net.Pipe()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan struct{})
		go func() {
			defer close(done)
			gw.HandleRawConn(ctx, serverRaw)
		}()
		_, _ = clientRaw.Write(codec.IntermediateClientStart[:])
		clientMC := newMTConn(clientRaw, clientRaw, clientRaw, serverIntermediateCodec{})

		unknownID := uint64(0x1122334455667788)
		err404Count := 0
		closedEarly := false
		for i := 0; i < 10; i++ {
			fakeFrame := &bin.Buffer{Buf: make([]byte, 32)}
			binary.LittleEndian.PutUint64(fakeFrame.Buf[:8], unknownID)
			sctx, scancel := context.WithTimeout(context.Background(), time.Second)
			err := clientMC.Send(sctx, fakeFrame)
			scancel()
			if err != nil {
				closedEarly = true
				break
			}
			rctx, rcancel := context.WithTimeout(context.Background(), time.Second)
			resp := &bin.Buffer{}
			rerr := clientMC.Recv(rctx, resp)
			rcancel()
			if rerr != nil {
				closedEarly = true
				break
			}
			err404Count++
		}
		_ = clientRaw.Close()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatalf("HandleRawConn did not close after 3 unknown authKeyIDs")
		}
		if !closedEarly || err404Count != maxUnknownAuthKeyHitsPerConn {
			t.Fatalf("P0-D3 REGRESSION: expected disconnect after exactly %d unknown hits, got closed=%v count=%d",
				maxUnknownAuthKeyHitsPerConn, closedEarly, err404Count)
		}
		// Because of the negative cache, all 3 lookups for unknownID MUST hit DB only ONCE!
		if got := cs.getAuthKeyCalls.Load(); got != 1 {
			t.Fatalf("P0-D3 NEG-CACHE REGRESSION: expected 1 DB lookup for repeated unknown key, got %d", got)
		}
	}

	// 3b. Flooding 50 DISTINCT random unknown authKeyIDs from the same IP MUST be capped at <= 10 DB queries/sec!
	before := cs.getAuthKeyCalls.Load()
	for i := 1; i <= 50; i++ {
		_, _, _ = gw.lookupAuthKeyForIP(context.Background(), int64(8800000+i), "203.0.113.55")
	}
	delta := cs.getAuthKeyCalls.Load() - before
	if delta > maxUnknownAuthKeyLookupsPerIPSec {
		t.Fatalf("P0-D3 IP-LIMIT REGRESSION: expected <= %d DB lookups/sec per IP, got %d", maxUnknownAuthKeyLookupsPerIPSec, delta)
	}
}

// Vector 6: Unbound authKeys stay memory-only until login + single-conn SessionID cap (8) + per-authKey cap (16)!
func TestRound14AntiDDoS_V6_SessionIDOOMAndUnboundKeyMemoryOnly(t *testing.T) {
	gw, cs, cleanup := newCountingAntiDDoSGateway(t)
	defer cleanup()

	// 6a. Saving an unbound authKey MUST NOT write to DB (prevents anonymous DH DB flooding)!
	var keyBytes crypto.Key
	_, _ = rand.Read(keyBytes[:])
	ak := keyBytes.WithID()
	beforeSave := cs.saveAuthKeyCalls.Load()
	entry := gw.saveAuthKeyWithMeta(context.Background(), ak, 99887766, false, 0)
	if after := cs.saveAuthKeyCalls.Load(); after != beforeSave {
		t.Fatalf("P0-D6 REGRESSION: unbound authKey triggered %d DB writes before login!", after-beforeSave)
	}
	if got, ok, err := gw.lookupAuthKeyForIP(context.Background(), entry.KeyID64, "127.0.0.1"); err != nil || !ok || got == nil {
		t.Fatalf("expected unbound authKey retrievable from memory LRU cache")
	}

	// 6b. Single TCP connection sending > maxSessionsPerConn (8) distinct SessionIDs MUST disconnect at the 9th!
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen V6: %v", err)
	}
	defer ln.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		srvConn, err := ln.Accept()
		if err != nil {
			return
		}
		gw.HandleRawConn(ctx, srvConn)
	}()

	clientRaw, err := net.DialTimeout("tcp", ln.Addr().String(), time.Second)
	if err != nil {
		t.Fatalf("dial V6: %v", err)
	}
	defer clientRaw.Close()
	if _, err := clientRaw.Write(codec.IntermediateClientStart[:]); err != nil {
		t.Fatalf("write intermediate header: %v", err)
	}
	clientMC := newMTConn(clientRaw, clientRaw, clientRaw, serverIntermediateCodec{})
	clientCipher := crypto.NewClientCipher(rand.Reader)

	// Continuously drain server responses (NewSessionCreated + Pong) so writes never block.
	readClosed := make(chan struct{})
	go func() {
		defer close(readClosed)
		for {
			rctx, rcancel := context.WithTimeout(ctx, 2*time.Second)
			err := clientMC.Recv(rctx, &bin.Buffer{})
			rcancel()
			if err != nil {
				return
			}
		}
	}()

	sendEncryptedPing := func(sessID int64, pingID int64) error {
		payload := &bin.Buffer{}
		_ = (&mt.PingRequest{PingID: pingID}).Encode(payload)
		frame := &bin.Buffer{}
		if err := clientCipher.Encrypt(ak, crypto.EncryptedMessageData{
			Salt:                   entry.Salt,
			SessionID:              sessID,
			MessageID:              (time.Now().UnixNano() &^ 3) + 4,
			SeqNo:                  1,
			MessageDataLen:         int32(payload.Len()),
			MessageDataWithPadding: payload.Copy(),
		}, frame); err != nil {
			return err
		}
		sctx, scancel := context.WithTimeout(context.Background(), time.Second)
		defer scancel()
		return clientMC.Send(sctx, frame)
	}

	// First 8 distinct SessionIDs succeed.
	for i := 1; i <= maxSessionsPerConn; i++ {
		if err := sendEncryptedPing(int64(7000+i), int64(i)); err != nil {
			t.Fatalf("send ping session %d failed unexpectedly: %v", i, err)
		}
		time.Sleep(15 * time.Millisecond)
	}
	// Verify server kept connection alive through all 8 sessions.
	select {
	case <-done:
		t.Fatalf("server unexpectedly closed connection within maxSessionsPerConn=%d", maxSessionsPerConn)
	default:
	}
	// 9th distinct SessionID on the SAME TCP connection MUST close the connection!
	_ = sendEncryptedPing(int64(7999), 999)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		_ = clientRaw.Close()
		t.Fatalf("P0-D6 REGRESSION: server did not disconnect after 9th SessionID on single TCP conn!")
	}
	_ = clientRaw.Close()
	<-readClosed

	// 6c. Per-authKey liveSession cap (maxLiveSessionsPerAuthKey = 16) rejects 17th active session!
	dummyRawA, dummyRawB := net.Pipe()
	defer dummyRawA.Close()
	defer dummyRawB.Close()
	activeConn := newMTConn(dummyRawA, dummyRawA, dummyRawA, serverIntermediateCodec{})
	for i := 1; i <= maxLiveSessionsPerAuthKey; i++ {
		s, _ := gw.ensureLiveSession(int64(80000+i), entry, activeConn)
		if s == nil {
			t.Fatalf("expected live session %d within cap %d", i, maxLiveSessionsPerAuthKey)
		}
	}
	if over, _ := gw.ensureLiveSession(89999, entry, activeConn); over != nil {
		t.Fatalf("P0-D6 REGRESSION: 17th active liveSession bypassed maxLiveSessionsPerAuthKey=%d!", maxLiveSessionsPerAuthKey)
	}
}

// Vector 7: MessageContainer (200), InvokeAfterMsgs (100), 8-layer nesting, GZIP zip bomb (>12MiB), and Full codec >8MiB!
func TestRound14AntiDDoS_V7_ContainerDepthGzipAndFullCodecBombs(t *testing.T) {
	gw, _, cleanup := newCountingAntiDDoSGateway(t)
	defer cleanup()
	sess := newTestLiveSession("u_r14_bomb", 99001, 9900101)

	runEnvelope := func(buf *bin.Buffer) error {
		return gw.dispatchEnvelope(&reqCtx{
			ctx:     context.Background(),
			session: sess,
			msgID:   time.Now().UnixNano(),
			buf:     buf,
		})
	}

	// 7a. MessageContainer with 200 items (> maxContainerMessages = 160)
	{
		b := &bin.Buffer{}
		b.PutID(proto.MessageContainerTypeID)
		b.PutInt(200)
		err := runEnvelope(b)
		if !errors.Is(err, errEnvelopeLimitExceeded) {
			t.Fatalf("P0-D7 REGRESSION: 200-item MessageContainer must return errEnvelopeLimitExceeded, got %v", err)
		}
	}

	// 7b. InvokeAfterMsgs with 100 msgIDs (> maxInvokeAfterMsgs = 64)
	{
		b := &bin.Buffer{}
		b.PutID(tg.InvokeAfterMsgsRequestTypeID)
		b.PutVectorHeader(100)
		for i := 0; i < 100; i++ {
			b.PutLong(int64(i + 1))
		}
		_ = (&mt.PingRequest{PingID: 1}).Encode(b)
		err := runEnvelope(b)
		if !errors.Is(err, errEnvelopeLimitExceeded) {
			t.Fatalf("P0-D7 REGRESSION: 100-item InvokeAfterMsgs must return errEnvelopeLimitExceeded, got %v", err)
		}
	}

	// 7c. 8-layer nested InvokeWithLayer wrapper bomb (> maxEnvelopeNestingDepth = 6)
	{
		inner := &bin.Buffer{}
		_ = (&mt.PingRequest{PingID: 42}).Encode(inner)
		for d := 0; d < 8; d++ {
			wrapped := &bin.Buffer{}
			wrapped.PutID(tg.InvokeWithLayerRequestTypeID)
			wrapped.PutInt(236)
			wrapped.Put(inner.Buf)
			inner = wrapped
		}
		err := runEnvelope(inner)
		if !errors.Is(err, errEnvelopeLimitExceeded) {
			t.Fatalf("P0-D7 REGRESSION: 8-layer nested wrapper bomb must return errEnvelopeLimitExceeded, got %v", err)
		}
	}

	// 7d. GZIP zip bomb: 13 MiB of zeros compresses to ~13 KB, MUST fail > maxGzipDecompressedBytes (12 MiB)!
	{
		var gzBuf bytes.Buffer
		zw := gzip.NewWriter(&gzBuf)
		chunk := make([]byte, 1<<20) // 1 MiB zero chunk
		for i := 0; i < 13; i++ {
			_, _ = zw.Write(chunk)
		}
		_ = zw.Close()

		b := &bin.Buffer{}
		b.PutID(proto.GZIPTypeID)
		b.PutBytes(gzBuf.Bytes())
		err := runEnvelope(b)
		if !errors.Is(err, errEnvelopeLimitExceeded) {
			t.Fatalf("P0-D7 GZIP BOMB REGRESSION: 13MiB gzip bomb must return errEnvelopeLimitExceeded, got %v", err)
		}
	}

	// 7e. serverFullCodec rejects > maxMTProtoPacketSize (8 MiB) BEFORE allocating!
	{
		var hdr [4]byte
		binary.LittleEndian.PutUint32(hdr[:], uint32(maxMTProtoPacketSize+1024))
		fc := &serverFullCodec{}
		out := &bin.Buffer{}
		if err := fc.Read(bytes.NewReader(hdr[:]), out); err == nil {
			t.Fatalf("P0-D7 FULL CODEC REGRESSION: >8MiB frame length header must be rejected immediately")
		}
	}
}

// Vector 8: users.getUsers with 1,000 bogus IDs MUST truncate to <= 200 AND singleflight + 30s cooldown limits DB scans!
func TestRound14AntiDDoS_V8_UsersGetUsersTruncationAndSingleflight(t *testing.T) {
	gw, cs, cleanup := newCountingAntiDDoSGateway(t)
	defer cleanup()

	s1, _ := signInTestSession(t, gw, 96801, "test01", "Test123456!")
	bogus := make([]tg.InputUserClass, 1000)
	for i := range bogus {
		bogus[i] = &tg.InputUser{UserID: int64(99900000 + i), AccessHash: 12345}
	}

	beforeScans := cs.listUsersCalls.Load()
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := callRPC(t, gw, s1, &tg.UsersGetUsersRequest{ID: bogus})
			if err != nil {
				t.Errorf("UsersGetUsers failed: %v", err)
				return
			}
			vec, ok := res.(*tg.UserClassVector)
			if !ok {
				t.Errorf("expected UserClassVector, got %T", res)
				return
			}
			if len(vec.Elems) > 200 {
				t.Errorf("P0-D8 REGRESSION: returned %d users > cap 200", len(vec.Elems))
			}
		}()
	}
	wg.Wait()

	scans := cs.listUsersCalls.Load() - beforeScans
	if scans > 1 {
		t.Fatalf("P0-D8 SINGLEFLIGHT REGRESSION: expected <= 1 ListAllUsersForSync scan across 8x1000 bogus IDs, got %d", scans)
	}
}

// Vector 10: HelpGetConfig puts signed routesEndpoints sorted by Priority BEFORE publicHost, Static=true, DC 1..5!
func TestRound14AntiDDoS_V10_HelpGetConfigRouteFailoverOrder(t *testing.T) {
	gw, _, cleanup := newCountingAntiDDoSGateway(t)
	defer cleanup()
	s1, _ := signInTestSession(t, gw, 96901, "test01", "Test123456!")

	gw.routesMu.Lock()
	gw.routesEndpoints = []routesign.Endpoint{
		{ID: "backup", MTProtoHost: "relay-b.example.com", MTProtoPort: 5443, Priority: 20},
		{ID: "primary", MTProtoHost: "relay-a.example.com", MTProtoPort: 443, Priority: 5},
	}
	gw.routesMu.Unlock()

	res, err := callRPC(t, gw, s1, &tg.HelpGetConfigRequest{})
	if err != nil {
		t.Fatalf("HelpGetConfig: %v", err)
	}
	cfg := res.(*tg.Config)
	// Expect 3 endpoints * 5 DCs = 15 DCOptions in strict priority order: relay-a (5), relay-b (20), origin.fallback.example.
	if len(cfg.DCOptions) != 15 {
		t.Fatalf("expected 15 DCOptions (3 endpoints x DC 1..5), got %d", len(cfg.DCOptions))
	}
	wantHosts := []string{"relay-a.example.com", "relay-b.example.com", "origin.fallback.example"}
	wantPorts := []int{443, 5443, 443}
	for epIdx := 0; epIdx < 3; epIdx++ {
		for dc := 1; dc <= 5; dc++ {
			opt := cfg.DCOptions[epIdx*5+(dc-1)]
			if opt.IPAddress != wantHosts[epIdx] || opt.Port != wantPorts[epIdx] || opt.ID != dc || !opt.Static {
				t.Fatalf("DCOption[%d] mismatch: got host=%s port=%d dc=%d static=%v; want host=%s port=%d dc=%d static=true",
					epIdx*5+(dc-1), opt.IPAddress, opt.Port, opt.ID, opt.Static, wantHosts[epIdx], wantPorts[epIdx], dc)
			}
		}
	}
}

// Vector 11 (P1-1): Layer 236 messages.getMessages, channels.getMessages, channels.getChannels, messages.getChats,
// and messages.readMessageContents MUST enforce maxMTProtoBatchIDs (200) and IDMapper.ResolveGoMsgID MUST negative-cache misses.
func TestRound14AntiDDoS_V11_Layer236BatchCapsAndMsgMissNegCache(t *testing.T) {
	gw, cs, cleanup := newCountingAntiDDoSGateway(t)
	defer cleanup()
	s1, _ := signInTestSession(t, gw, 96911, "test01", "Test123456!")

	// 11a. Layer 236 messages.getMessages with 250 IDs MUST reject with MESSAGES_TOO_MANY before hitting DB.
	overIDs := make([]tg.InputMessageClass, 250)
	for i := range overIDs {
		overIDs[i] = &tg.InputMessageID{ID: 880000 + i}
	}
	beforeDB := cs.resolveMsgIDCalls.Load()
	if _, err := callRPC(t, gw, s1, &tg.MessagesGetMessagesRequest{ID: overIDs}); err == nil {
		t.Fatalf("P1-1 REGRESSION: messages.getMessages accepted 250 IDs (> maxMTProtoBatchIDs=200)")
	}
	if got := cs.resolveMsgIDCalls.Load() - beforeDB; got != 0 {
		t.Fatalf("P1-1 REGRESSION: rejected messages.getMessages still hit DB %d times", got)
	}

	// 11b. Layer 236 channels.getMessages with 250 IDs MUST reject with MESSAGES_TOO_MANY.
	if _, err := callRPC(t, gw, s1, &tg.ChannelsGetMessagesRequest{
		Channel: &tg.InputChannel{ChannelID: 12345, AccessHash: 0},
		ID:      overIDs,
	}); err == nil {
		t.Fatalf("P1-1 REGRESSION: channels.getMessages accepted 250 IDs (> maxMTProtoBatchIDs=200)")
	}

	// 11c. Deduplication + ResolveGoMsgID 30s negative cache: sending 200 duplicate bogus IDs across 3 calls hits DB at most ONCE!
	dupIDs := make([]tg.InputMessageClass, 200)
	for i := range dupIDs {
		dupIDs[i] = &tg.InputMessageID{ID: 99912345}
	}
	beforeDup := cs.resolveMsgIDCalls.Load()
	for round := 0; round < 3; round++ {
		if _, err := callRPC(t, gw, s1, &tg.MessagesGetMessagesRequest{ID: dupIDs}); err != nil {
			t.Fatalf("messages.getMessages round %d: %v", round, err)
		}
	}
	if got := cs.resolveMsgIDCalls.Load() - beforeDup; got > 1 {
		t.Fatalf("P1-1 NEGATIVE CACHE REGRESSION: expected <= 1 DB ResolveMTProtoMsgID call for 3x200 repeated bogus IDs, got %d", got)
	}

	// 11d. messages.readMessageContents with 500 bogus IDs MUST cap to <= 200 unique lookups.
	readIDs := make([]int, 500)
	for i := range readIDs {
		readIDs[i] = 770000 + i
	}
	beforeRead := cs.resolveMsgIDCalls.Load()
	if _, err := callRPC(t, gw, s1, &tg.MessagesReadMessageContentsRequest{ID: readIDs}); err != nil {
		t.Fatalf("messages.readMessageContents: %v", err)
	}
	if got := cs.resolveMsgIDCalls.Load() - beforeRead; got > maxMTProtoBatchIDs {
		t.Fatalf("P1-1 REGRESSION: readMessageContents issued %d DB lookups (> cap %d)", got, maxMTProtoBatchIDs)
	}

	// 11e. channels.getChannels & messages.getChats with 500 IDs MUST complete cleanly within cap.
	chIDs := make([]tg.InputChannelClass, 500)
	chatIDs := make([]int64, 500)
	for i := range chIDs {
		chIDs[i] = &tg.InputChannel{ChannelID: int64(500000 + i)}
		chatIDs[i] = int64(500000 + i)
	}
	if _, err := callRPC(t, gw, s1, &tg.ChannelsGetChannelsRequest{ID: chIDs}); err != nil {
		t.Fatalf("channels.getChannels: %v", err)
	}
	if _, err := callRPC(t, gw, s1, &tg.MessagesGetChatsRequest{ID: chatIDs}); err != nil {
		t.Fatalf("messages.getChats: %v", err)
	}
}

// Vector 12 (P1-2): Global DH concurrency semaphore MUST cap simultaneous distributed RSA/DH handshakes and fail fast.
func TestRound14AntiDDoS_V12_GlobalDHSemaphoreBounded(t *testing.T) {
	gw, _, cleanup := newCountingAntiDDoSGateway(t)
	defer cleanup()
	gw.dhSem = make(chan struct{}, 2)
	gw.dhSemWait = 60 * time.Millisecond

	// Saturate both global DH slots (simulating distributed IPs executing RSA/DH simultaneously).
	gw.dhSem <- struct{}{}
	gw.dhSem <- struct{}{}

	serverRaw, clientRaw := net.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		gw.HandleRawConn(ctx, serverRaw)
	}()

	_, _ = clientRaw.Write(codec.IntermediateClientStart[:])
	clientMC := newMTConn(clientRaw, clientRaw, clientRaw, serverIntermediateCodec{})
	var nonce bin.Int128
	nonce[0] = 0x7F
	start := time.Now()
	_ = writeIntermediateUnencrypted(t, clientMC, &mt.ReqPqMultiRequest{Nonce: nonce})

	// Expect fast rejection & disconnect once dhSemWait (60ms) expires, well before 1s!
	select {
	case <-done:
	case <-time.After(1 * time.Second):
		_ = clientRaw.Close()
		<-gw.dhSem
		<-gw.dhSem
		t.Fatalf("P1-2 REGRESSION: 3rd concurrent DH handshake was NOT rejected when global dhSem(2) was saturated")
	}
	if elapsed := time.Since(start); elapsed > 600*time.Millisecond {
		t.Fatalf("P1-2 REGRESSION: DH semaphore rejection took too long (%v)", elapsed)
	}
	_ = clientRaw.Close()

	// Release global DH slots and confirm subsequent DH exchange succeeds cleanly.
	<-gw.dhSem
	<-gw.dhSem
	rel, ok := gw.acquireDHSlot(context.Background())
	if !ok {
		t.Fatalf("P1-2 REGRESSION: acquireDHSlot failed after slots were released")
	}
	rel()
}

