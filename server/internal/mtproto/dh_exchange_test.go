package mtproto

import (
	"context"
	"crypto/rand"
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/clock"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/exchange"
	"github.com/gotd/td/mt"
	"github.com/gotd/td/proto"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/transport"
)

// androidAckInjectorConn wraps a transport.Conn and mimics Android tgnet's
// Handshake::sendAckRequest behavior: every time the client reads an unencrypted
// server handshake packet (resPQ, server_DH_params_ok, dh_gen_ok), the client
// immediately sends an unencrypted TL_msgs_ack (0x62d6b459) on the wire.
type androidAckInjectorConn struct {
	transport.Conn
	msgIDGen *proto.MessageIDGen
}

func (c *androidAckInjectorConn) Recv(ctx context.Context, b *bin.Buffer) error {
	if err := c.Conn.Recv(ctx, b); err != nil {
		return err
	}
	// If unencrypted server message, immediately send unencrypted TL_msgs_ack just like Android tgnet.
	if b.Len() >= 20 {
		peek := &bin.Buffer{Buf: append([]byte(nil), b.Buf...)}
		var msg proto.UnencryptedMessage
		if err := msg.Decode(peek); err == nil {
			var ackBody bin.Buffer
			ack := &mt.MsgsAck{MsgIDs: []int64{msg.MessageID}}
			if err := ack.Encode(&ackBody); err == nil {
				unenc := proto.UnencryptedMessage{
					MessageID:   c.msgIDGen.New(proto.MessageFromClient),
					MessageData: ackBody.Copy(),
				}
				var wire bin.Buffer
				if err := unenc.Encode(&wire); err == nil {
					_ = c.Conn.Send(ctx, &wire)
				}
			}
		}
	}
	return nil
}

func TestNormalizeClientDC(t *testing.T) {
	cases := []struct {
		in   int
		want int
	}{
		{2, 2},
		{-2, 2},
		{10002, 2},
		{-10004, 4},
		{18706, 0},
		{4035, 0},
		{0, 0},
		{6, 0},
		{-6, 0},
	}
	for _, tc := range cases {
		if got := normalizeClientDC(tc.in); got != tc.want {
			t.Fatalf("normalizeClientDC(%d) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

func TestAndroidTgnetDHWithUnencryptedMsgsAckAndNegativeTempDC(t *testing.T) {
	_, _, _, privKey, host, port, cleanup := newTestGateway(t)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	addr := net.JoinHostPort(host, strconv.Itoa(port))
	pubKeys := []exchange.PublicKey{{RSA: &privKey.PublicKey}}
	cip := crypto.NewClientCipher(rand.Reader)
	msgIDGen := proto.NewMessageIDGen(clock.System.Now)

	// Case 1: Random obfs2 DC bytes (18706) + interleaved unencrypted TL_msgs_ack + permanent DC=4
	raw1 := dialObfs2Abridged(t, addr, 18706)
	defer raw1.Close()
	c1 := &androidAckInjectorConn{Conn: raw1, msgIDGen: msgIDGen}
	res1, err := exchange.NewExchanger(c1, 4).
		WithClock(clock.System).
		WithRand(rand.Reader).
		Client(pubKeys).
		Run(ctx)
	if err != nil {
		t.Fatalf("Android tgnet permanent DH (obfs2 dc=18706, inner dc=4, with msgs_ack) failed: %v", err)
	}
	var seq1 int32
	_, cfgBytes1 := sendEncryptedRPC(t, ctx, raw1, cip, res1.AuthKey, res1.ServerSalt, int64(0x1020304050607080), &seq1, msgIDGen, &tg.HelpGetConfigRequest{})
	var cfg1 tg.Config
	if err := cfg1.Decode(&bin.Buffer{Buf: cfgBytes1}); err != nil {
		t.Fatalf("Case 1 encrypted help.getConfig after DH+msgs_ack failed: %v", err)
	}

	// Case 2: Random obfs2 DC bytes (4035) + interleaved unencrypted TL_msgs_ack + media temp DC=-2
	raw2 := dialObfs2Abridged(t, addr, 4035)
	defer raw2.Close()
	c2 := &androidAckInjectorConn{Conn: raw2, msgIDGen: msgIDGen}
	res2, err := exchange.NewExchanger(c2, -2).
		WithClock(clock.System).
		WithRand(rand.Reader).
		WithTempMode(86400).
		Client(pubKeys).
		Run(ctx)
	if err != nil {
		t.Fatalf("Android tgnet media temp DH (obfs2 dc=4035, inner dc=-2, with msgs_ack) failed: %v", err)
	}
	var seq2 int32
	_, cfgBytes2 := sendEncryptedRPC(t, ctx, raw2, cip, res2.AuthKey, res2.ServerSalt, int64(0x2030405060708090), &seq2, msgIDGen, &tg.HelpGetConfigRequest{})
	var cfg2 tg.Config
	if err := cfg2.Decode(&bin.Buffer{Buf: cfgBytes2}); err != nil {
		t.Fatalf("Case 2 encrypted help.getConfig after media-temp DH+msgs_ack failed: %v", err)
	}
}

func TestIOSBindTempAuthKeyZeroSaltTimeFix(t *testing.T) {
	_, _, _, privKey, host, port, cleanup := newTestGateway(t)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	addr := net.JoinHostPort(host, strconv.Itoa(port))
	pubKeys := []exchange.PublicKey{{RSA: &privKey.PublicKey}}
	cip := crypto.NewClientCipher(rand.Reader)
	msgIDGen := proto.NewMessageIDGen(clock.System.Now)

	// 1. Permanent DH key on DC 1
	permConn := dialObfs2Abridged(t, addr, 1)
	defer permConn.Close()
	permRes, err := exchange.NewExchanger(permConn, 1).
		WithClock(clock.System).
		WithRand(rand.Reader).
		Client(pubKeys).
		Run(ctx)
	if err != nil {
		t.Fatalf("iOS permanent DH failed: %v", err)
	}

	// 2. Temporary DH key on DC 1, then reuse the same TCP connection for _bindMtProto
	tempConn := dialObfs2Abridged(t, addr, 1)
	defer tempConn.Close()
	tempRes, err := exchange.NewExchanger(tempConn, 1).
		WithClock(clock.System).
		WithRand(rand.Reader).
		WithTempMode(86400).
		Client(pubKeys).
		Run(ctx)
	if err != nil {
		t.Fatalf("iOS temporary DH failed: %v", err)
	}

	// 3. Replicate MTProtoKit MTProto.m:923 + 1427: send encrypted ping with Salt=0
	sessID := int64(0x3141592653589793)
	pingMsgID := msgIDGen.New(proto.MessageFromClient)
	var pingBody bin.Buffer
	if err := (&mt.PingRequest{PingID: 987654321}).Encode(&pingBody); err != nil {
		t.Fatalf("encode ping: %v", err)
	}
	var out bin.Buffer
	if err := cip.Encrypt(tempRes.AuthKey, crypto.EncryptedMessageData{
		SessionID:              sessID,
		Salt:                   0, // intentionally 0 as sent by MTProtoKit _bindMtProto
		MessageID:              pingMsgID,
		SeqNo:                  0,
		MessageDataLen:         int32(pingBody.Len()),
		MessageDataWithPadding: pingBody.Copy(),
	}, &out); err != nil {
		t.Fatalf("encrypt salt=0 ping: %v", err)
	}
	if err := tempConn.Send(ctx, &out); err != nil {
		t.Fatalf("send salt=0 ping: %v", err)
	}

	// 4. Server MUST reply with mt.BadServerSalt (error 48) carrying non-zero NewServerSalt
	var respBuf bin.Buffer
	if err := tempConn.Recv(ctx, &respBuf); err != nil {
		t.Fatalf("recv after salt=0 ping: %v", err)
	}
	encResp := &crypto.EncryptedMessage{}
	if err := encResp.DecodeWithoutCopy(&respBuf); err != nil {
		t.Fatalf("decode encrypted bad_server_salt: %v", err)
	}
	plainResp, err := cip.Decrypt(tempRes.AuthKey, encResp)
	if err != nil {
		t.Fatalf("decrypt bad_server_salt: %v", err)
	}
	var badSalt mt.BadServerSalt
	if err := badSalt.Decode(&bin.Buffer{Buf: plainResp.Data()}); err != nil {
		t.Fatalf("expected mt.BadServerSalt (#edab447b) for Salt=0 ping, got decode err=%v raw=%x", err, plainResp.Data())
	}
	if badSalt.ErrorCode != 48 || badSalt.BadMsgID != pingMsgID || badSalt.NewServerSalt == 0 {
		t.Fatalf("unexpected BadServerSalt payload: %+v (want code=48, badMsgID=%d, non-zero salt)", badSalt, pingMsgID)
	}

	// 5. Using the returned NewServerSalt, help.getConfig succeeds immediately on the same connection
	var seq int32
	_, cfgBytes := sendEncryptedRPC(t, ctx, tempConn, cip, tempRes.AuthKey, badSalt.NewServerSalt, sessID, &seq, msgIDGen, &tg.HelpGetConfigRequest{})
	var cfg tg.Config
	if err := cfg.Decode(&bin.Buffer{Buf: cfgBytes}); err != nil {
		t.Fatalf("help.getConfig with adopted NewServerSalt failed: %v", err)
	}
	_ = permRes
}

