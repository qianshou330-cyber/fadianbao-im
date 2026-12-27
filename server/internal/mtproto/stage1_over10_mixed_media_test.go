package mtproto

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"fadianbao/server/internal/models"
	"fadianbao/server/internal/store"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/mt"
	"github.com/gotd/td/proto"
	"github.com/gotd/td/proto/codec"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

func makeStage1JPEG(t *testing.T, seed byte) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 16, 16))
	for y := 0; y < 16; y++ {
		for x := 0; x < 16; x++ {
			img.SetRGBA(x, y, color.RGBA{
				R: seed + byte(x*7),
				G: seed + byte(y*11),
				B: byte((int(seed)*3 + x + y) & 0xff),
				A: 255,
			})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatalf("jpeg.Encode: %v", err)
	}
	return buf.Bytes()
}

func makeStage1MP4(seed byte, size int) []byte {
	hdr := []byte("\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom")
	if size <= len(hdr) {
		return hdr
	}
	out := make([]byte, size)
	copy(out, hdr)
	for i := len(hdr); i < size; i++ {
		out[i] = seed + byte(i%251)
	}
	return out
}

func makeStage1MOV(seed byte, size int) []byte {
	hdr := []byte("\x00\x00\x00\x14ftypqt  \x20\x05\x03\x00qt  ")
	if size <= len(hdr) {
		return hdr
	}
	out := make([]byte, size)
	copy(out, hdr)
	for i := len(hdr); i < size; i++ {
		out[i] = seed + byte(i%241)
	}
	return out
}

// stage1WireClient speaks real encrypted MTProto 2.0 Intermediate framing directly to gw.HandleRawConn.
type stage1WireClient struct {
	t       *testing.T
	rawConn net.Conn
	mc      *mtConn
	cipher  crypto.Cipher
	ak      crypto.AuthKey
	salt    int64
	sessID  int64

	sendMu sync.Mutex
	msgSeq int64
	seqNo  int32

	resMu   sync.Mutex
	waiters map[int64]chan []byte
	pongs   map[int64]chan time.Time
	done    chan struct{}
}

func newStage1WireClient(t *testing.T, gw *Gateway, host string, port int, uid string, sessID int64) *stage1WireClient {
	t.Helper()
	var keyBytes crypto.Key
	if _, err := rand.Read(keyBytes[:]); err != nil {
		t.Fatalf("rand auth key: %v", err)
	}
	ak := keyBytes.WithID()
	entry := gw.saveAuthKeyWithMeta(context.Background(), ak, 42424242, false, 0)
	// Bind authKey directly to uid so first encrypted RPC on handleRawConn inherits authenticated user.
	gw.mu.Lock()
	entry.UserUID = uid
	if gw.userAuthKeys[uid] == nil {
		gw.userAuthKeys[uid] = make(map[int64]struct{})
	}
	gw.userAuthKeys[uid][entry.KeyID64] = struct{}{}
	gw.mu.Unlock()

	rawConn, err := net.DialTimeout("tcp", fmt.Sprintf("%s:%d", host, port), 3*time.Second)
	if err != nil {
		t.Fatalf("dial mtproto tcp: %v", err)
	}
	if _, err := rawConn.Write(codec.IntermediateClientStart[:]); err != nil {
		_ = rawConn.Close()
		t.Fatalf("write intermediate header: %v", err)
	}
	c := &stage1WireClient{
		t:       t,
		rawConn: rawConn,
		mc:      newMTConn(rawConn, rawConn, rawConn, serverIntermediateCodec{}),
		cipher:  crypto.NewClientCipher(rand.Reader),
		ak:      ak,
		salt:    entry.Salt,
		sessID:  sessID,
		msgSeq:  time.Now().UnixNano() &^ 3,
		waiters: make(map[int64]chan []byte),
		pongs:   make(map[int64]chan time.Time),
		done:    make(chan struct{}),
	}
	go c.readLoop()
	return c
}

func (c *stage1WireClient) Close() {
	_ = c.rawConn.Close()
	<-c.done
}

func (c *stage1WireClient) nextMsgID() int64 {
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	c.msgSeq += 4
	return c.msgSeq
}

func (c *stage1WireClient) sendRawPayload(msgID int64, contentRelated bool, payload []byte) error {
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	seq := c.seqNo * 2
	if contentRelated {
		seq = c.seqNo*2 + 1
		c.seqNo++
	}
	frame := &bin.Buffer{}
	if err := c.cipher.Encrypt(c.ak, crypto.EncryptedMessageData{
		Salt:                   c.salt,
		SessionID:              c.sessID,
		MessageID:              msgID,
		SeqNo:                  seq,
		MessageDataLen:         int32(len(payload)),
		MessageDataWithPadding: append([]byte(nil), payload...),
	}, frame); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return c.mc.Send(ctx, frame)
}

func (c *stage1WireClient) sendAsyncRPC(payload []byte) (int64, <-chan []byte, error) {
	msgID := c.nextMsgID()
	ch := make(chan []byte, 1)
	c.resMu.Lock()
	c.waiters[msgID] = ch
	c.resMu.Unlock()
	if err := c.sendRawPayload(msgID, true, payload); err != nil {
		return msgID, nil, err
	}
	return msgID, ch, nil
}

func (c *stage1WireClient) sendPingDelayDisconnect(pingID int64) (time.Duration, error) {
	ch := make(chan time.Time, 1)
	c.resMu.Lock()
	c.pongs[pingID] = ch
	c.resMu.Unlock()

	buf := &bin.Buffer{}
	_ = (&mt.PingDelayDisconnectRequest{PingID: pingID, DisconnectDelay: 75}).Encode(buf)
	msgID := c.nextMsgID()
	start := time.Now()
	if err := c.sendRawPayload(msgID, false, buf.Copy()); err != nil {
		return 0, err
	}
	select {
	case recvAt := <-ch:
		return recvAt.Sub(start), nil
	case <-time.After(3 * time.Second):
		return 0, errors.New("ping_delay_disconnect timeout")
	}
}

func (c *stage1WireClient) readLoop() {
	defer close(c.done)
	for {
		raw := &bin.Buffer{}
		if err := c.mc.Recv(context.Background(), raw); err != nil {
			return
		}
		enc := &crypto.EncryptedMessage{}
		if err := enc.DecodeWithoutCopy(raw); err != nil {
			continue
		}
		plain, err := c.cipher.Decrypt(c.ak, enc)
		if err != nil {
			continue
		}
		c.handleDecrypted(plain.Data())
	}
}

func (c *stage1WireClient) handleDecrypted(data []byte) {
	b := &bin.Buffer{Buf: append([]byte(nil), data...)}
	id, err := b.PeekID()
	if err != nil {
		return
	}
	switch id {
	case proto.MessageContainerTypeID:
		var cont proto.MessageContainer
		if err := cont.Decode(b); err == nil {
			for _, m := range cont.Messages {
				c.handleDecrypted(m.Body)
			}
		}
	case proto.ResultTypeID:
		var res proto.Result
		if err := res.Decode(b); err == nil {
			body := append([]byte(nil), res.Result...)
			c.resMu.Lock()
			ch := c.waiters[res.RequestMessageID]
			delete(c.waiters, res.RequestMessageID)
			c.resMu.Unlock()
			if ch != nil {
				ch <- body
			}
		}
	case mt.PongTypeID:
		var pong mt.Pong
		if err := pong.Decode(b); err == nil {
			c.resMu.Lock()
			ch := c.pongs[pong.PingID]
			delete(c.pongs, pong.PingID)
			c.resMu.Unlock()
			if ch != nil {
				ch <- time.Now()
			}
		}
	}
}

func decodeStage1RPCResult(raw []byte) (*bin.Buffer, *mt.RPCError) {
	b := &bin.Buffer{Buf: append([]byte(nil), raw...)}
	id, err := b.PeekID()
	if err == nil && id == mt.RPCErrorTypeID {
		var rpcErr mt.RPCError
		if dErr := rpcErr.Decode(b); dErr == nil {
			return nil, &rpcErr
		}
	}
	return b, nil
}

func encodeTL(t *testing.T, enc bin.Encoder) []byte {
	t.Helper()
	b := &bin.Buffer{}
	if err := enc.Encode(b); err != nil {
		t.Fatalf("encode %T: %v", enc, err)
	}
	return b.Copy()
}

func encodeLegacyUploadMedia(t *testing.T, peer tg.InputPeerClass, media tg.InputMediaClass) []byte {
	t.Helper()
	b := &bin.Buffer{}
	b.PutID(legacyMessagesUploadMediaRequestTypeID)
	if err := peer.Encode(b); err != nil {
		t.Fatalf("encode peer: %v", err)
	}
	if err := media.Encode(b); err != nil {
		t.Fatalf("encode media: %v", err)
	}
	return b.Copy()
}

func wrapInvokeAfterMsg(depMsgID int64, inner []byte) []byte {
	b := &bin.Buffer{}
	b.PutID(tg.InvokeAfterMsgRequestTypeID)
	b.PutLong(depMsgID)
	b.Put(inner)
	return b.Copy()
}

// stage1HookStore wraps store.Store with mutex-protected hooks so tests can deterministically
// delay Group 1 or cancel connCtx mid-Phase-1 without mutating gw.store concurrently.
type stage1HookStore struct {
	store.Store
	mu                      sync.Mutex
	onSaveMedia             func(ctx context.Context, mf *models.MediaFile)
	onSaveAudit             func(ctx context.Context, msg *models.AuditMessage)
	onUpdateMediaMeta       func(ctx context.Context, mf *models.MediaFile)
	onUpdateMediaMetaErr    func(ctx context.Context, mf *models.MediaFile) error
	onMarkMediaOSSSyncedErr func(ctx context.Context, fileID string, synced bool) error
	onGetSystemKV           func(ctx context.Context, key string)
}

func (s *stage1HookStore) setOnSaveMedia(fn func(ctx context.Context, mf *models.MediaFile)) {
	s.mu.Lock()
	s.onSaveMedia = fn
	s.mu.Unlock()
}

func (s *stage1HookStore) setOnSaveAudit(fn func(ctx context.Context, msg *models.AuditMessage)) {
	s.mu.Lock()
	s.onSaveAudit = fn
	s.mu.Unlock()
}

func (s *stage1HookStore) setOnUpdateMediaMeta(fn func(ctx context.Context, mf *models.MediaFile)) {
	s.mu.Lock()
	s.onUpdateMediaMeta = fn
	s.mu.Unlock()
}

func (s *stage1HookStore) setOnUpdateMediaMetaErr(fn func(ctx context.Context, mf *models.MediaFile) error) {
	s.mu.Lock()
	s.onUpdateMediaMetaErr = fn
	s.mu.Unlock()
}

func (s *stage1HookStore) setOnMarkMediaOSSSyncedErr(fn func(ctx context.Context, fileID string, synced bool) error) {
	s.mu.Lock()
	s.onMarkMediaOSSSyncedErr = fn
	s.mu.Unlock()
}

func (s *stage1HookStore) setOnGetSystemKV(fn func(ctx context.Context, key string)) {
	s.mu.Lock()
	s.onGetSystemKV = fn
	s.mu.Unlock()
}

func (s *stage1HookStore) SaveMediaFile(ctx context.Context, mf *models.MediaFile) error {
	s.mu.Lock()
	fn := s.onSaveMedia
	s.mu.Unlock()
	if fn != nil {
		fn(ctx, mf)
	}
	return s.Store.SaveMediaFile(ctx, mf)
}

func (s *stage1HookStore) SaveAuditMessage(ctx context.Context, msg *models.AuditMessage) error {
	s.mu.Lock()
	fn := s.onSaveAudit
	s.mu.Unlock()
	if fn != nil {
		fn(ctx, msg)
	}
	return s.Store.SaveAuditMessage(ctx, msg)
}

func (s *stage1HookStore) MarkMediaOSSSynced(ctx context.Context, fileID string, synced bool) error {
	s.mu.Lock()
	fnErr := s.onMarkMediaOSSSyncedErr
	s.mu.Unlock()
	if fnErr != nil {
		if err := fnErr(ctx, fileID, synced); err != nil {
			return err
		}
	}
	return s.Store.MarkMediaOSSSynced(ctx, fileID, synced)
}

func (s *stage1HookStore) UpdateMediaFileMetadata(ctx context.Context, mf *models.MediaFile) error {
	s.mu.Lock()
	fn := s.onUpdateMediaMeta
	fnErr := s.onUpdateMediaMetaErr
	s.mu.Unlock()
	if fn != nil {
		fn(ctx, mf)
	}
	if fnErr != nil {
		if err := fnErr(ctx, mf); err != nil {
			return err
		}
	}
	return s.Store.UpdateMediaFileMetadata(ctx, mf)
}

func (s *stage1HookStore) GetSystemKV(ctx context.Context, key string) (string, error) {
	s.mu.Lock()
	fn := s.onGetSystemKV
	s.mu.Unlock()
	if fn != nil {
		fn(ctx, key)
	}
	return s.Store.GetSystemKV(ctx, key)
}

func TestStage1_Case1_Over10MixedMediaSavedMessages_InvokeAfterMsg_AndPingRTT(t *testing.T) {
	gw, memStore, _, _, host, port, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	// Verify SRV-1a payload classification for legacy 0x519bc2b1 and oversized InvokeAfterMsgs bound.
	legacySample := encodeLegacyUploadMedia(t, &tg.InputPeerSelf{}, &tg.InputMediaUploadedPhoto{
		File: &tg.InputFile{ID: 1, Parts: 1, Name: "p.jpg"},
	})
	if !isAsyncMediaSendPayload(legacySample) {
		t.Fatalf("SRV-1a: legacy 0x519bc2b1 messages.uploadMedia must be classified as async media send payload")
	}
	oversizedIAM := &bin.Buffer{}
	oversizedIAM.PutID(tg.InvokeAfterMsgsRequestTypeID)
	oversizedIAM.PutVectorHeader(maxInvokeAfterMsgs + 5)
	for i := 0; i < maxInvokeAfterMsgs+5; i++ {
		oversizedIAM.PutLong(int64(i + 1))
	}
	oversizedIAM.Put(legacySample)
	if isAsyncMediaSendPayload(oversizedIAM.Buf) {
		t.Fatalf("SRV-1a: InvokeAfterMsgs with count > maxInvokeAfterMsgs must return false in isAsyncMediaSendPayload")
	}

	// Verify SRV-5 helpers directly before wire test.
	mutedMovDoc := &tg.InputMediaUploadedDocument{
		NosoundVideo: true,
		File:         &tg.InputFileBig{ID: 555, Parts: 1, Name: "muted.mov"},
		MimeType:     "video/quicktime",
		Attributes: []tg.DocumentAttributeClass{
			&tg.DocumentAttributeVideo{Duration: 3, W: 720, H: 1280},
			&tg.DocumentAttributeFilename{FileName: "muted.mov"},
		},
	}
	if isGIFUploadedDocument(mutedMovDoc) {
		t.Fatalf("SRV-5: muted ordinary video (NosoundVideo=true without DocumentAttributeAnimated) must NOT be classified as GIF")
	}
	if !isDirectUploadCompatible(&models.MediaFile{Kind: "video", MimeType: "video/quicktime"}, "gif", "video/quicktime") {
		t.Fatalf("SRV-5: isDirectUploadCompatible must accept video/quicktime for gif target")
	}
	if !isDirectUploadCompatible(&models.MediaFile{Kind: "video", MimeType: "video/quicktime"}, "video", "video/quicktime") {
		t.Fatalf("SRV-5: isDirectUploadCompatible must accept video/quicktime for video target")
	}

	u1, err := memStore.GetUserByUsernameOrPhone(ctx, "test01")
	if err != nil || u1 == nil {
		t.Fatalf("get test01: %v", err)
	}

	// Delay the first SaveAuditMessage call briefly (35ms) so Group 2 (sent immediately after Group 1
	// with InvokeAfterMsg) genuinely races against Group 1 and proves connRPCTracker enforces ordering
	// while PingDelayDisconnect stays unblocked (<100ms).
	var auditCalls atomic.Int32
	gw.store = &stage1HookStore{
		Store: memStore,
		onSaveAudit: func(_ context.Context, _ *models.AuditMessage) {
			if auditCalls.Add(1) == 1 {
				time.Sleep(35 * time.Millisecond)
			}
		},
	}

	wire := newStage1WireClient(t, gw, host, port, u1.UID, 81001)
	defer wire.Close()

	// Seed 15 mixed items:
	//   Group 1 (0..9):
	//     0..4: JPEGs (0..1 via Android legacy 0x519bc2b1, 2..4 via standard uploadMedia)
	//     5: muted .mov (NosoundVideo=true, MTProto upload)
	//     6: >2 MiB muted .mov direct upload (RegisterDirectUploadMedia, video/quicktime, NosoundVideo=true)
	//     7: >2 MiB .mp4 direct upload (RegisterDirectUploadMedia, video/mp4)
	//     8..9: .mp4 MTProto uploads
	//   Group 2 (10..14):
	//     10..12: JPEGs (10 via legacy 0x519bc2b1)
	//     13: muted .mov (NosoundVideo=true, MTProto upload)
	//     14: .mp4 MTProto upload
	const totalItems = 15
	type uploadJob struct {
		idx       int
		isLegacy  bool
		isMutedMV bool
		reqBytes  []byte
	}
	jobs := make([]uploadJob, 0, totalItems)

	registerDirect := func(mtFID int64, fileID, mimeType, fileName string, size int64) {
		mf := &models.MediaFile{
			FileID:      fileID,
			UploaderUID: u1.UID,
			Kind:        "video",
			MimeType:    mimeType,
			FileName:    fileName,
			StorageKey:  fileID + ".mov",
			SizeBytes:   size,
			Width:       720,
			Height:      1280,
			DurationMS:  4000,
			CreatedAt:   time.Now(),
		}
		if mimeType == "video/mp4" {
			mf.StorageKey = fileID + ".mp4"
		}
		if err := memStore.SaveMediaFile(ctx, mf); err != nil {
			t.Fatalf("SaveMediaFile direct %s: %v", fileID, err)
		}
		gw.RegisterDirectUploadMedia(u1.UID, mtFID, mf)
	}

	for i := 0; i < totalItems; i++ {
		fid := int64(710001 + i)
		switch i {
		case 0, 1, 2, 3, 4, 10, 11, 12:
			jpg := makeStage1JPEG(t, byte(10+i))
			if err := gw.storeUploadPart(ctx, u1.UID, fid, 0, 1, jpg); err != nil {
				t.Fatalf("storeUploadPart jpg %d: %v", i, err)
			}
			media := &tg.InputMediaUploadedPhoto{
				File: &tg.InputFile{ID: fid, Parts: 1, Name: fmt.Sprintf("photo_%d.jpg", i)},
			}
			isLeg := i == 0 || i == 1 || i == 10
			var payload []byte
			if isLeg {
				payload = encodeLegacyUploadMedia(t, &tg.InputPeerSelf{}, media)
			} else {
				payload = encodeTL(t, &tg.MessagesUploadMediaRequest{Peer: &tg.InputPeerSelf{}, Media: media})
			}
			jobs = append(jobs, uploadJob{idx: i, isLegacy: isLeg, reqBytes: payload})

		case 5, 13:
			mov := makeStage1MOV(byte(40+i), 4096)
			if err := gw.storeUploadPart(ctx, u1.UID, fid, 0, 1, mov); err != nil {
				t.Fatalf("storeUploadPart mov %d: %v", i, err)
			}
			media := &tg.InputMediaUploadedDocument{
				NosoundVideo: true,
				File:         &tg.InputFile{ID: fid, Parts: 1, Name: fmt.Sprintf("muted_%d.mov", i)},
				MimeType:     "video/quicktime",
				Attributes: []tg.DocumentAttributeClass{
					&tg.DocumentAttributeVideo{Duration: 4, W: 720, H: 1280},
					&tg.DocumentAttributeFilename{FileName: fmt.Sprintf("muted_%d.mov", i)},
				},
			}
			jobs = append(jobs, uploadJob{
				idx:       i,
				isMutedMV: true,
				reqBytes:  encodeTL(t, &tg.MessagesUploadMediaRequest{Peer: &tg.InputPeerSelf{}, Media: media}),
			})

		case 6:
			registerDirect(fid, "mf_s1_direct_muted_mov", "video/quicktime", "direct_muted.mov", 3<<20)
			media := &tg.InputMediaUploadedDocument{
				NosoundVideo: true,
				File:         &tg.InputFileBig{ID: fid, Parts: 6, Name: "direct_muted.mov"},
				MimeType:     "video/quicktime",
				Attributes: []tg.DocumentAttributeClass{
					&tg.DocumentAttributeVideo{Duration: 4, W: 720, H: 1280},
					&tg.DocumentAttributeFilename{FileName: "direct_muted.mov"},
				},
			}
			jobs = append(jobs, uploadJob{
				idx:       i,
				isMutedMV: true,
				reqBytes:  encodeTL(t, &tg.MessagesUploadMediaRequest{Peer: &tg.InputPeerSelf{}, Media: media}),
			})

		case 7:
			registerDirect(fid, "mf_s1_direct_mp4", "video/mp4", "direct_clip.mp4", 3<<20)
			media := &tg.InputMediaUploadedDocument{
				File:     &tg.InputFileBig{ID: fid, Parts: 6, Name: "direct_clip.mp4"},
				MimeType: "video/mp4",
				Attributes: []tg.DocumentAttributeClass{
					&tg.DocumentAttributeVideo{Duration: 6, W: 1080, H: 1920},
					&tg.DocumentAttributeFilename{FileName: "direct_clip.mp4"},
				},
			}
			jobs = append(jobs, uploadJob{
				idx:      i,
				reqBytes: encodeTL(t, &tg.MessagesUploadMediaRequest{Peer: &tg.InputPeerSelf{}, Media: media}),
			})

		default:
			mp4 := makeStage1MP4(byte(70+i), 4096)
			if err := gw.storeUploadPart(ctx, u1.UID, fid, 0, 1, mp4); err != nil {
				t.Fatalf("storeUploadPart mp4 %d: %v", i, err)
			}
			media := &tg.InputMediaUploadedDocument{
				File:     &tg.InputFile{ID: fid, Parts: 1, Name: fmt.Sprintf("clip_%d.mp4", i)},
				MimeType: "video/mp4",
				Attributes: []tg.DocumentAttributeClass{
					&tg.DocumentAttributeVideo{Duration: 5, W: 1280, H: 720},
					&tg.DocumentAttributeFilename{FileName: fmt.Sprintf("clip_%d.mp4", i)},
				},
			}
			jobs = append(jobs, uploadJob{
				idx:      i,
				reqBytes: encodeTL(t, &tg.MessagesUploadMediaRequest{Peer: &tg.InputPeerSelf{}, Media: media}),
			})
		}
	}

	// Burst ALL 15 uploadMedia RPCs concurrently (including 3 legacy 0x519bc2b1 + direct uploads)
	// AND fire PingDelayDisconnect simultaneously.
	uploadChs := make([]<-chan []byte, totalItems)
	for i, j := range jobs {
		_, ch, err := wire.sendAsyncRPC(j.reqBytes)
		if err != nil {
			t.Fatalf("send uploadMedia #%d: %v", i, err)
		}
		uploadChs[i] = ch
	}
	pingRTT1, err := wire.sendPingDelayDisconnect(910001)
	if err != nil {
		t.Fatalf("ping during 15x uploadMedia burst failed: %v", err)
	}
	if pingRTT1 >= 100*time.Millisecond {
		t.Fatalf("SRV-1a: PingDelayDisconnect RTT during 15x uploadMedia burst too high: %v (want <100ms)", pingRTT1)
	}

	uploadedMedia := make([]tg.InputMediaClass, totalItems)
	for i, ch := range uploadChs {
		var raw []byte
		select {
		case raw = <-ch:
		case <-time.After(10 * time.Second):
			t.Fatalf("timeout waiting for uploadMedia #%d", i)
		}
		b, rpcErr := decodeStage1RPCResult(raw)
		if rpcErr != nil {
			t.Fatalf("uploadMedia #%d (legacy=%v) failed with RPC error %d %s", i, jobs[i].isLegacy, rpcErr.ErrorCode, rpcErr.ErrorMessage)
		}
		mm, err := tg.DecodeMessageMedia(b)
		if err != nil {
			t.Fatalf("decode MessageMedia #%d: %v", i, err)
		}
		switch v := mm.(type) {
		case *tg.MessageMediaPhoto:
			p := v.Photo.(*tg.Photo)
			uploadedMedia[i] = &tg.InputMediaPhoto{
				ID: &tg.InputPhoto{ID: p.ID, AccessHash: p.AccessHash, FileReference: p.FileReference},
			}
		case *tg.MessageMediaDocument:
			d := v.Document.(*tg.Document)
			if jobs[i].isMutedMV {
				for _, attr := range d.Attributes {
					if _, isAnim := attr.(*tg.DocumentAttributeAnimated); isAnim {
						t.Fatalf("SRV-5: muted .mov item #%d was mislabeled with DocumentAttributeAnimated (GIF)!", i)
					}
				}
			}
			uploadedMedia[i] = &tg.InputMediaDocument{
				ID: &tg.InputDocument{ID: d.ID, AccessHash: d.AccessHash, FileReference: d.FileReference},
			}
		default:
			t.Fatalf("unexpected MessageMedia #%d: %T", i, mm)
		}
	}

	// Build Group 1 (10 items) and Group 2 (5 items) targeting Saved Messages (&tg.InputPeerSelf{}).
	makeSingleMedia := func(idx int, rid int64) tg.InputSingleMedia {
		return tg.InputSingleMedia{
			Media:    uploadedMedia[idx],
			RandomID: rid,
			Message:  fmt.Sprintf("item-%02d", idx),
		}
	}
	g1Items := make([]tg.InputSingleMedia, 10)
	for i := 0; i < 10; i++ {
		g1Items[i] = makeSingleMedia(i, int64(820001+i))
	}
	g2Items := make([]tg.InputSingleMedia, 5)
	for i := 0; i < 5; i++ {
		g2Items[i] = makeSingleMedia(10+i, int64(820101+i))
	}

	g1Payload := encodeTL(t, &tg.MessagesSendMultiMediaRequest{
		Peer:       &tg.InputPeerSelf{},
		MultiMedia: g1Items,
	})
	g1MsgID, g1Ch, err := wire.sendAsyncRPC(g1Payload)
	if err != nil {
		t.Fatalf("send Group 1: %v", err)
	}

	g2Inner := encodeTL(t, &tg.MessagesSendMultiMediaRequest{
		Peer:       &tg.InputPeerSelf{},
		MultiMedia: g2Items,
	})
	_, g2Ch, err := wire.sendAsyncRPC(wrapInvokeAfterMsg(g1MsgID, g2Inner))
	if err != nil {
		t.Fatalf("send Group 2 InvokeAfterMsg: %v", err)
	}

	// Send PingDelayDisconnect while Group 1 (delayed 35ms) and Group 2 (waiting on Group 1) are in flight!
	pingRTT2, err := wire.sendPingDelayDisconnect(910002)
	if err != nil {
		t.Fatalf("ping during Group 1+2 sendMultiMedia failed: %v", err)
	}
	if pingRTT2 >= 100*time.Millisecond {
		t.Fatalf("SRV-1a: PingDelayDisconnect RTT during sendMultiMedia too high: %v (want <100ms)", pingRTT2)
	}

	decodeUpdates := func(label string, ch <-chan []byte) *tg.Updates {
		var raw []byte
		select {
		case raw = <-ch:
		case <-time.After(10 * time.Second):
			t.Fatalf("timeout waiting for %s", label)
		}
		b, rpcErr := decodeStage1RPCResult(raw)
		if rpcErr != nil {
			t.Fatalf("%s failed with RPC error %d %s", label, rpcErr.ErrorCode, rpcErr.ErrorMessage)
		}
		u, err := tg.DecodeUpdates(b)
		if err != nil {
			t.Fatalf("decode Updates for %s: %v", label, err)
		}
		upds, ok := u.(*tg.Updates)
		if !ok {
			t.Fatalf("%s expected *tg.Updates, got %T", label, u)
		}
		return upds
	}

	g1Upds := decodeUpdates("Group 1", g1Ch)
	g2Upds := decodeUpdates("Group 2", g2Ch)

	extractOrdered := func(label string, upds *tg.Updates, wantCount int) (ids []int, ptsList []int, groupedID int64, msgs []*tg.Message) {
		seenNewMsg := false
		msgIDCount := 0
		for idx, u := range upds.Updates {
			switch v := u.(type) {
			case *tg.UpdateMessageID:
				if seenNewMsg {
					t.Fatalf("SRV-2b: %s UpdateMessageID at index %d appeared AFTER UpdateNewMessage!", label, idx)
				}
				msgIDCount++
			case *tg.UpdateNewMessage:
				seenNewMsg = true
				m, ok := v.Message.(*tg.Message)
				if !ok {
					t.Fatalf("%s expected *tg.Message, got %T", label, v.Message)
				}
				ids = append(ids, m.ID)
				ptsList = append(ptsList, v.Pts)
				msgs = append(msgs, m)
				if groupedID == 0 {
					groupedID = m.GroupedID
				} else if m.GroupedID != groupedID {
					t.Fatalf("%s inconsistent GroupedID: got %d want %d", label, m.GroupedID, groupedID)
				}
			}
		}
		if msgIDCount != wantCount || len(ids) != wantCount {
			t.Fatalf("%s count mismatch: msgIDCount=%d newMsgCount=%d want=%d", label, msgIDCount, len(ids), wantCount)
		}
		if groupedID == 0 {
			t.Fatalf("%s expected non-zero GroupedID for %d-item album", label, wantCount)
		}
		return ids, ptsList, groupedID, msgs
	}

	g1IDs, g1Pts, g1GroupID, _ := extractOrdered("Group 1", g1Upds, 10)
	g2IDs, g2Pts, g2GroupID, _ := extractOrdered("Group 2", g2Upds, 5)

	if g1GroupID == g2GroupID {
		t.Fatalf("Group 1 and Group 2 must have distinct GroupedIDs (both %d)", g1GroupID)
	}
	allIDs := append(append([]int(nil), g1IDs...), g2IDs...)
	allPts := append(append([]int(nil), g1Pts...), g2Pts...)
	for i := 1; i < len(allIDs); i++ {
		if allIDs[i] != allIDs[i-1]+1 {
			t.Fatalf("SRV-2a/2b: non-contiguous TGMsgID at index %d: allIDs=%v", i, allIDs)
		}
		if allPts[i] != allPts[i-1]+1 {
			t.Fatalf("SRV-2a/2b: non-contiguous Pts at index %d: allPts=%v", i, allPts)
		}
	}

	// Verify persisted audit records for muted .mov items are stored as video (MsgTypeVideoNote=9, not GIF/file)!
	chKey := auditChannelKey(u1.UID, u1.UID, models.ChannelTypePerson)
	audits, err := memStore.ListChannelMessages(ctx, chKey, models.ChannelTypePerson, 50)
	if err != nil {
		t.Fatalf("ListChannelMessages: %v", err)
	}
	if len(audits) != totalItems {
		t.Fatalf("expected %d persisted Saved Messages audit rows, got %d", totalItems, len(audits))
	}
	byText := make(map[string]models.AuditMessage, len(audits))
	for _, a := range audits {
		var pm map[string]any
		_ = json.Unmarshal([]byte(a.PayloadJSON), &pm)
		if txt, _ := pm["text"].(string); txt != "" {
			byText[txt] = a
		}
	}
	for _, mutedIdx := range []int{5, 6, 13} {
		label := fmt.Sprintf("item-%02d", mutedIdx)
		a, ok := byText[label]
		if !ok {
			t.Fatalf("missing persisted audit row for muted .mov %s", label)
		}
		if a.MsgType != models.MsgTypeVideoNote {
			t.Fatalf("SRV-5: muted .mov %s stored with MsgType=%d, want MsgTypeVideoNote (%d)", label, a.MsgType, models.MsgTypeVideoNote)
		}
		var pm map[string]any
		_ = json.Unmarshal([]byte(a.PayloadJSON), &pm)
		if anim, _ := pm["is_animated"].(bool); anim {
			t.Fatalf("SRV-5: muted .mov %s must NOT set is_animated=true in payload", label)
		}
	}
}

func TestStage1_Case2_Over10Boundary_10Plus1_AndSingleItemSendMultiMedia(t *testing.T) {
	gw, memStore, _, _, host, port, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	u1, err := memStore.GetUserByUsernameOrPhone(ctx, "test01")
	if err != nil || u1 == nil {
		t.Fatalf("get test01: %v", err)
	}
	wire := newStage1WireClient(t, gw, host, port, u1.UID, 82001)
	defer wire.Close()

	// Upload 11 items directly into g.uploads
	g1Items := make([]tg.InputSingleMedia, 10)
	for i := 0; i < 10; i++ {
		fid := int64(720001 + i)
		if err := gw.storeUploadPart(ctx, u1.UID, fid, 0, 1, makeStage1JPEG(t, byte(100+i))); err != nil {
			t.Fatalf("storeUploadPart %d: %v", i, err)
		}
		g1Items[i] = tg.InputSingleMedia{
			Media: &tg.InputMediaUploadedPhoto{
				File: &tg.InputFile{ID: fid, Parts: 1, Name: fmt.Sprintf("b10_%d.jpg", i)},
			},
			RandomID: int64(830001 + i),
		}
	}
	const item11FID int64 = 720099
	if err := gw.storeUploadPart(ctx, u1.UID, item11FID, 0, 1, makeStage1JPEG(t, 200)); err != nil {
		t.Fatalf("storeUploadPart item 11: %v", err)
	}

	g1MsgID, g1Ch, err := wire.sendAsyncRPC(encodeTL(t, &tg.MessagesSendMultiMediaRequest{
		Peer:       &tg.InputPeerSelf{},
		MultiMedia: g1Items,
	}))
	if err != nil {
		t.Fatalf("send 10-item album: %v", err)
	}
	item11Inner := encodeTL(t, &tg.MessagesSendMediaRequest{
		Peer: &tg.InputPeerSelf{},
		Media: &tg.InputMediaUploadedPhoto{
			File: &tg.InputFile{ID: item11FID, Parts: 1, Name: "item11.jpg"},
		},
		RandomID: 830099,
	})
	_, item11Ch, err := wire.sendAsyncRPC(wrapInvokeAfterMsg(g1MsgID, item11Inner))
	if err != nil {
		t.Fatalf("send item 11 standalone sendMedia: %v", err)
	}

	readUpds := func(label string, ch <-chan []byte) *tg.Updates {
		var raw []byte
		select {
		case raw = <-ch:
		case <-time.After(10 * time.Second):
			t.Fatalf("timeout waiting for %s", label)
		}
		b, rpcErr := decodeStage1RPCResult(raw)
		if rpcErr != nil {
			t.Fatalf("%s RPC error %d %s", label, rpcErr.ErrorCode, rpcErr.ErrorMessage)
		}
		u, err := tg.DecodeUpdates(b)
		if err != nil {
			t.Fatalf("decode %s: %v", label, err)
		}
		return u.(*tg.Updates)
	}

	g1Upds := readUpds("Group 1 (10)", g1Ch)
	item11Upds := readUpds("Item 11 (standalone)", item11Ch)

	var g1LastID, g1LastPts int
	for _, u := range g1Upds.Updates {
		if nm, ok := u.(*tg.UpdateNewMessage); ok {
			m := nm.Message.(*tg.Message)
			if m.GroupedID == 0 {
				t.Fatalf("10-item album message %d missing GroupedID", m.ID)
			}
			g1LastID = m.ID
			g1LastPts = nm.Pts
		}
	}
	var item11ID, item11Pts int
	for _, u := range item11Upds.Updates {
		if nm, ok := u.(*tg.UpdateNewMessage); ok {
			m := nm.Message.(*tg.Message)
			if m.GroupedID != 0 {
				t.Fatalf("Item 11 standalone sendMedia must have GroupedID=0, got %d", m.GroupedID)
			}
			item11ID = m.ID
			item11Pts = nm.Pts
		}
	}
	if item11ID != g1LastID+1 || item11Pts != g1LastPts+1 {
		t.Fatalf("10+1 boundary non-contiguous: g1Last=(id=%d,pts=%d) item11=(id=%d,pts=%d)", g1LastID, g1LastPts, item11ID, item11Pts)
	}

	// Also verify 1-item MessagesSendMultiMediaRequest omits grouped_id (SRV-2b)!
	const singleMMFID int64 = 720111
	if err := gw.storeUploadPart(ctx, u1.UID, singleMMFID, 0, 1, makeStage1JPEG(t, 211)); err != nil {
		t.Fatalf("storeUploadPart singleMM: %v", err)
	}
	_, singleCh, err := wire.sendAsyncRPC(encodeTL(t, &tg.MessagesSendMultiMediaRequest{
		Peer: &tg.InputPeerSelf{},
		MultiMedia: []tg.InputSingleMedia{{
			Media:    &tg.InputMediaUploadedPhoto{File: &tg.InputFile{ID: singleMMFID, Parts: 1, Name: "single.jpg"}},
			RandomID: 830111,
		}},
	}))
	if err != nil {
		t.Fatalf("send 1-item sendMultiMedia: %v", err)
	}
	singleUpds := readUpds("1-item sendMultiMedia", singleCh)
	var singleMsg *tg.Message
	for _, u := range singleUpds.Updates {
		if nm, ok := u.(*tg.UpdateNewMessage); ok {
			singleMsg = nm.Message.(*tg.Message)
		}
	}
	if singleMsg == nil {
		t.Fatalf("missing UpdateNewMessage for 1-item sendMultiMedia")
	}
	if singleMsg.GroupedID != 0 {
		t.Fatalf("SRV-2b: 1-item sendMultiMedia MUST omit grouped_id (GroupedID=0), got %d", singleMsg.GroupedID)
	}
	if singleMsg.ID != item11ID+1 {
		t.Fatalf("expected contiguous ID %d after item11, got %d", item11ID+1, singleMsg.ID)
	}

	// Verify scheduled 2-item album emits ALL UpdateMessageID before ALL UpdateNewScheduledMessage!
	for i := 0; i < 2; i++ {
		if err := gw.storeUploadPart(ctx, u1.UID, int64(720201+i), 0, 1, makeStage1JPEG(t, byte(220+i))); err != nil {
			t.Fatalf("storeUploadPart sched %d: %v", i, err)
		}
	}
	schedReq := &tg.MessagesSendMultiMediaRequest{
		Peer: &tg.InputPeerSelf{},
		MultiMedia: []tg.InputSingleMedia{
			{Media: &tg.InputMediaUploadedPhoto{File: &tg.InputFile{ID: 720201, Parts: 1, Name: "s0.jpg"}}, RandomID: 830201},
			{Media: &tg.InputMediaUploadedPhoto{File: &tg.InputFile{ID: 720202, Parts: 1, Name: "s1.jpg"}}, RandomID: 830202},
		},
	}
	schedReq.SetScheduleDate(int(time.Now().Add(2 * time.Hour).Unix()))
	_, schedCh, err := wire.sendAsyncRPC(encodeTL(t, schedReq))
	if err != nil {
		t.Fatalf("send scheduled album: %v", err)
	}
	schedUpds := readUpds("scheduled 2-item album", schedCh)
	seenSched := false
	schedMsgIDs, schedNews := 0, 0
	for idx, u := range schedUpds.Updates {
		switch u.(type) {
		case *tg.UpdateMessageID:
			if seenSched {
				t.Fatalf("SRV-2b: scheduled album UpdateMessageID at index %d appeared AFTER UpdateNewScheduledMessage", idx)
			}
			schedMsgIDs++
		case *tg.UpdateNewScheduledMessage:
			seenSched = true
			schedNews++
		}
	}
	if schedMsgIDs != 2 || schedNews != 2 {
		t.Fatalf("scheduled album expected 2 UpdateMessageID + 2 UpdateNewScheduledMessage, got %d + %d", schedMsgIDs, schedNews)
	}
}

func TestStage1_Case3_Phase1Disconnect_ZeroGhostCommit_UploadPreserved_AndCleanRetry(t *testing.T) {
	gw, memStore, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	bg := context.Background()

	// Install hookStore BEFORE any session login / hub bridge activity so gw.store is never mutated concurrently.
	hookStore := &stage1HookStore{Store: memStore}
	gw.store = hookStore

	s1, u1 := signInTestSession(t, gw, 83001, "test01", "Test123456!")

	// Item 0: Spilled >=4 MiB video (9 * 512KB = 4.5 MiB -> triggers directLayout spill on disk!)
	// plus a client thumbnail upload buffer (proving BOTH File and Thumb survive Phase 1 disconnect
	// AND proving canDirectRename=false keeps buf.spillFile intact for retry!).
	const bigVideoFID int64 = 730001
	const thumbFID int64 = 730002
	const photo2FID int64 = 730003

	const partSz = 512 * 1024
	const totalParts = 9
	bigVideo := makeStage1MP4(33, totalParts*partSz)
	for p := 0; p < totalParts; p++ {
		if err := gw.storeUploadPart(bg, u1.UID, bigVideoFID, p, totalParts, bigVideo[p*partSz:(p+1)*partSz]); err != nil {
			t.Fatalf("storeUploadPart big video part %d: %v", p, err)
		}
	}
	// Confirm bigVideo entered directLayout spilled mode on disk.
	gw.uploadsMu.Lock()
	bigBuf := gw.uploads[uploadKey{UploaderUID: u1.UID, FileID: bigVideoFID}]
	gw.uploadsMu.Unlock()
	if bigBuf == nil {
		t.Fatalf("expected spilled buffer for bigVideoFID")
	}
	bigBuf.mu.Lock()
	wasSpilled := bigBuf.spillFile != nil && bigBuf.directLayout && bigBuf.spillPath != ""
	origSpillPath := bigBuf.spillPath
	bigBuf.mu.Unlock()
	if !wasSpilled {
		t.Fatalf("expected bigVideoFID to spill with directLayout=true")
	}

	thumbBytes := makeStage1JPEG(t, 44)
	if err := gw.storeUploadPart(bg, u1.UID, thumbFID, 0, 1, thumbBytes); err != nil {
		t.Fatalf("storeUploadPart thumb: %v", err)
	}
	photo2Bytes := makeStage1JPEG(t, 55)
	if err := gw.storeUploadPart(bg, u1.UID, photo2FID, 0, 1, photo2Bytes); err != nil {
		t.Fatalf("storeUploadPart photo2: %v", err)
	}

	// Hook SaveMediaFile so that after item 0's MediaFile saves (still in Phase 1!), when item 1 enters
	// SaveMediaFile we pause and cancel connCtx (simulating TCP disconnect mid-Phase-1!).
	var saveMediaCalls atomic.Int32
	cancelReady := make(chan struct{})
	cancelDone := make(chan struct{})
	hookStore.setOnSaveMedia(func(_ context.Context, _ *models.MediaFile) {
		if saveMediaCalls.Add(1) == 2 {
			close(cancelReady)
			<-cancelDone
		}
	})

	ptsBefore := gw.currentUserPts(u1.UID)
	chKey := auditChannelKey(u1.UID, u1.UID, models.ChannelTypePerson)

	buildAlbumReq := func() *tg.MessagesSendMultiMediaRequest {
		docMedia := &tg.InputMediaUploadedDocument{
			File:     &tg.InputFileBig{ID: bigVideoFID, Parts: totalParts, Name: "big_clip.mp4"},
			MimeType: "video/mp4",
			Attributes: []tg.DocumentAttributeClass{
				&tg.DocumentAttributeVideo{Duration: 8, W: 1280, H: 720},
				&tg.DocumentAttributeFilename{FileName: "big_clip.mp4"},
			},
		}
		docMedia.SetThumb(&tg.InputFile{ID: thumbFID, Parts: 1, Name: "thumb.jpg"})
		return &tg.MessagesSendMultiMediaRequest{
			Peer: &tg.InputPeerSelf{},
			MultiMedia: []tg.InputSingleMedia{
				{Media: docMedia, RandomID: 930001, Message: "big-video"},
				{
					Media:    &tg.InputMediaUploadedPhoto{File: &tg.InputFile{ID: photo2FID, Parts: 1, Name: "p2.jpg"}},
					RandomID: 930002,
					Message:  "photo-2",
				},
			},
		}
	}

	// Dispatch attempt 1 through connSendMediaPool with cancellable connCtx (NO context.WithoutCancel!).
	connCtx, cancelConn := context.WithCancel(bg)
	pool := newConnSendMediaPool(sendMediaWorkerPoolSize, sendMediaQueueCapacity)
	req1Buf := &bin.Buffer{Buf: encodeTL(t, buildAlbumReq())}
	attempt1ErrCh := make(chan error, 1)
	if !pool.trySubmit(func() {
		sendCtx, sendCancel := context.WithTimeout(withSessionDC(connCtx, gw.connDC(s1)), 180*time.Second)
		defer sendCancel()
		_, err := gw.dispatchRPC(&reqCtx{
			ctx:     sendCtx,
			session: s1,
			msgID:   9300001,
			buf:     req1Buf,
		}, tg.MessagesSendMultiMediaRequestTypeID)
		attempt1ErrCh <- err
	}) {
		t.Fatalf("trySubmit attempt 1 failed unexpectedly")
	}

	select {
	case <-cancelReady:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for Phase 1 item 1 SaveMediaFile hook")
	}
	// Simulate client TCP disconnect mid-Phase-1!
	cancelConn()
	close(cancelDone)
	pool.closeAndWait()

	attempt1Err := <-attempt1ErrCh
	if !errors.Is(attempt1Err, errRequestCanceled) && !errors.Is(attempt1Err, context.Canceled) {
		t.Fatalf("SRV-1b: expected errRequestCanceled on Phase 1 disconnect, got: %v", attempt1Err)
	}

	// Assert ZERO ghost commit: 0 audit rows, 0 PTS advance, 0 randIDCache entry!
	auditsAfterCancel, err := memStore.ListChannelMessages(bg, chKey, models.ChannelTypePerson, 20)
	if err != nil {
		t.Fatalf("ListChannelMessages after cancel: %v", err)
	}
	if len(auditsAfterCancel) != 0 {
		t.Fatalf("SRV-1b GHOST COMMIT: expected 0 audit rows after Phase 1 disconnect, got %d", len(auditsAfterCancel))
	}
	if ptsAfterCancel := gw.currentUserPts(u1.UID); ptsAfterCancel != ptsBefore {
		t.Fatalf("SRV-1b GHOST PTS: expected pts=%d unchanged after Phase 1 disconnect, got %d", ptsBefore, ptsAfterCancel)
	}
	compRandKey := fmt.Sprintf("%s:%d", u1.UID, batchRandomIDKey([]int64{930001, 930002}))
	gw.randIDMu.Lock()
	_, hasCachedRand := gw.randIDCache[compRandKey]
	gw.randIDMu.Unlock()
	if hasCachedRand {
		t.Fatalf("SRV-1b: randIDCache must NOT contain entry after canceled Phase 1")
	}

	// Assert ALL 3 upload buffers (spilled >=4MiB video + thumb + photo2) survived Phase 1 disconnect intact!
	gw.uploadsMu.Lock()
	survBig := gw.uploads[uploadKey{UploaderUID: u1.UID, FileID: bigVideoFID}]
	survThumb := gw.uploads[uploadKey{UploaderUID: u1.UID, FileID: thumbFID}]
	survPhoto2 := gw.uploads[uploadKey{UploaderUID: u1.UID, FileID: photo2FID}]
	gw.uploadsMu.Unlock()
	if survBig == nil || survThumb == nil || survPhoto2 == nil {
		t.Fatalf("SRV-3: upload buffers must be preserved after Phase 1 disconnect (big=%v thumb=%v photo2=%v)",
			survBig != nil, survThumb != nil, survPhoto2 != nil)
	}
	survBig.mu.Lock()
	stillHasSpill := survBig.spillFile != nil && survBig.spillPath == origSpillPath && len(survBig.partLocs) == totalParts
	survBig.mu.Unlock()
	if !stillHasSpill {
		t.Fatalf("SRV-3: canDirectRename=false invariant violated! spilled >=4MiB buffer lost spillFile/partLocs after Phase 1")
	}
	if _, statErr := os.Stat(origSpillPath); statErr != nil {
		t.Fatalf("SRV-3: spilled file %q must still exist on disk before retry: %v", origSpillPath, statErr)
	}

	// Also verify handleUploadMedia 60s direct-upload idempotency TTL (SRV-3):
	// After handleUploadMedia succeeds, ossBackedUploads entry stays peekable with ExpiresAt <= now+60s,
	// so retrying messages.uploadMedia with the same direct file_id succeeds cleanly!
	const directRetryFID int64 = 730099
	directMF := &models.MediaFile{
		FileID:      "mf_s1_case3_direct",
		UploaderUID: u1.UID,
		Kind:        "video",
		MimeType:    "video/mp4",
		FileName:    "retry_direct.mp4",
		StorageKey:  "mf_s1_case3_direct.mp4",
		SizeBytes:   3 << 20,
		CreatedAt:   time.Now(),
	}
	_ = memStore.SaveMediaFile(bg, directMF)
	gw.RegisterDirectUploadMedia(u1.UID, directRetryFID, directMF)

	upDirectReq := &tg.MessagesUploadMediaRequest{
		Peer: &tg.InputPeerSelf{},
		Media: &tg.InputMediaUploadedDocument{
			File:     &tg.InputFileBig{ID: directRetryFID, Parts: 6, Name: "retry_direct.mp4"},
			MimeType: "video/mp4",
			Attributes: []tg.DocumentAttributeClass{
				&tg.DocumentAttributeVideo{Duration: 4, W: 720, H: 1280},
			},
		},
	}
	if _, err := callRPC(t, gw, s1, upDirectReq); err != nil {
		t.Fatalf("handleUploadMedia direct #1: %v", err)
	}
	if peeked := gw.peekDirectUploadMedia(u1.UID, directRetryFID); peeked == nil {
		t.Fatalf("SRV-3: handleUploadMedia must preserve ossBackedUploads for 60s idempotency window (got nil)")
	}
	gw.ossBackedMu.Lock()
	exp := gw.ossBackedUploads[uploadKey{UploaderUID: u1.UID, FileID: directRetryFID}].ExpiresAt
	gw.ossBackedMu.Unlock()
	if rem := time.Until(exp); rem <= 0 || rem > ossBackedUploadIdempotencyTTL+2*time.Second {
		t.Fatalf("SRV-3: expected shortened direct-upload TTL <= 60s, got remaining=%v", rem)
	}
	if _, err := callRPC(t, gw, s1, upDirectReq); err != nil {
		t.Fatalf("SRV-3: retried handleUploadMedia within 60s window must succeed idempotently, got: %v", err)
	}

	// Retry the exact same 2-item album on a fresh live connCtx -> 100% success, 0 duplicates, and buffers cleanly released!
	hookStore.setOnSaveMedia(nil)
	retryRes, retryErr := callRPC(t, gw, s1, buildAlbumReq())
	if retryErr != nil {
		t.Fatalf("SRV-3: clean retry of 2-item album after Phase 1 disconnect failed: %v", retryErr)
	}
	retryUpds, ok := retryRes.(*tg.Updates)
	if !ok {
		t.Fatalf("expected *tg.Updates on retry, got %T", retryRes)
	}
	newMsgCount := 0
	for _, u := range retryUpds.Updates {
		if _, isNM := u.(*tg.UpdateNewMessage); isNM {
			newMsgCount++
		}
	}
	if newMsgCount != 2 {
		t.Fatalf("expected 2 messages on clean retry, got %d", newMsgCount)
	}
	auditsAfterRetry, _ := memStore.ListChannelMessages(bg, chKey, models.ChannelTypePerson, 20)
	if len(auditsAfterRetry) != 2 {
		t.Fatalf("expected exactly 2 audit messages after retry (zero duplicates), got %d", len(auditsAfterRetry))
	}

	// Verify deferred upload buffers (bigVideoFID, thumbFID, photo2FID) were ALL released after Phase 2 committed!
	gw.uploadsMu.Lock()
	remUploads := len(gw.uploads)
	remCount := gw.userUploadCount[u1.UID]
	gw.uploadsMu.Unlock()
	if remUploads != 0 || remCount != 0 {
		t.Fatalf("SRV-3: expected all deferred upload buffers released after Phase 2 commit, got len(uploads)=%d userUploadCount=%d",
			remUploads, remCount)
	}

	// Also verify handleSendMedia Phase 1 disconnect -> 0 ghost commits + upload buffer preserved -> clean retry!
	const singleDiscFID int64 = 730155
	if err := gw.storeUploadPart(bg, u1.UID, singleDiscFID, 0, 1, makeStage1JPEG(t, 77)); err != nil {
		t.Fatalf("storeUploadPart singleDiscFID: %v", err)
	}
	smCancelReady := make(chan struct{})
	smCancelDone := make(chan struct{})
	var smSaveMediaCalls atomic.Int32
	hookStore.setOnSaveMedia(func(_ context.Context, _ *models.MediaFile) {
		if smSaveMediaCalls.Add(1) == 1 {
			close(smCancelReady)
			<-smCancelDone
		}
	})
	ptsBeforeSM := gw.currentUserPts(u1.UID)
	smReq := &tg.MessagesSendMediaRequest{
		Peer:     &tg.InputPeerSelf{},
		Media:    &tg.InputMediaUploadedPhoto{File: &tg.InputFile{ID: singleDiscFID, Parts: 1, Name: "sm.jpg"}},
		RandomID: 930155,
	}
	smCtx, smCancel := context.WithCancel(bg)
	smErrCh := make(chan error, 1)
	go func() {
		_, err := gw.dispatchRPC(&reqCtx{
			ctx:     smCtx,
			session: s1,
			msgID:   9300155,
			buf:     &bin.Buffer{Buf: encodeTL(t, smReq)},
		}, tg.MessagesSendMediaRequestTypeID)
		smErrCh <- err
	}()
	select {
	case <-smCancelReady:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for handleSendMedia SaveMediaFile hook")
	}
	smCancel()
	close(smCancelDone)
	if err := <-smErrCh; !errors.Is(err, errRequestCanceled) && !errors.Is(err, context.Canceled) {
		t.Fatalf("SRV-1b: handleSendMedia disconnect expected errRequestCanceled, got %v", err)
	}
	if ptsAfterSM := gw.currentUserPts(u1.UID); ptsAfterSM != ptsBeforeSM {
		t.Fatalf("SRV-1b: handleSendMedia disconnect advanced PTS (%d -> %d)", ptsBeforeSM, ptsAfterSM)
	}
	gw.uploadsMu.Lock()
	_, smBufPreserved := gw.uploads[uploadKey{UploaderUID: u1.UID, FileID: singleDiscFID}]
	gw.uploadsMu.Unlock()
	if !smBufPreserved {
		t.Fatalf("SRV-3: handleSendMedia disconnect must preserve g.uploads[%d] for retry", singleDiscFID)
	}
	hookStore.setOnSaveMedia(nil)
	if _, err := callRPC(t, gw, s1, smReq); err != nil {
		t.Fatalf("SRV-3: handleSendMedia clean retry after disconnect failed: %v", err)
	}
	gw.uploadsMu.Lock()
	_, smBufStillThere := gw.uploads[uploadKey{UploaderUID: u1.UID, FileID: singleDiscFID}]
	gw.uploadsMu.Unlock()
	if smBufStillThere {
		t.Fatalf("SRV-3: handleSendMedia must release g.uploads[%d] after Phase 2 commit", singleDiscFID)
	}
}

func TestStage1_Case4_StoreUploadPart_40xErrorNoSlotLeak_64Cap_AndPartialSurvives420(t *testing.T) {
	gw, _, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	if maxConcurrentUploadsPerUser != 64 {
		t.Fatalf("SRV-4: expected maxConcurrentUploadsPerUser=64, got %d", maxConcurrentUploadsPerUser)
	}

	uid := "u_s1_case4"
	gw.cfg.MaxUploadMB = 4 // single file cap = 4 MiB, per-user cap = 8 MiB
	defer gw.cleanupAllUploads()

	// 1. Verify 64 concurrent active uploads succeed and 65th returns 420 FLOOD_WAIT_5.
	smallPart := bytes.Repeat([]byte{'A'}, 1024)
	for i := 0; i < maxConcurrentUploadsPerUser; i++ {
		if err := gw.storeUploadPart(ctx, uid, int64(740001+i), 0, 1, smallPart); err != nil {
			t.Fatalf("SRV-4: active upload #%d/%d should succeed, got: %v", i+1, maxConcurrentUploadsPerUser, err)
		}
	}
	capErr65 := gw.storeUploadPart(ctx, uid, 749999, 0, 1, smallPart)
	var capTE *tgerr.Error
	if !errors.As(capErr65, &capTE) || capTE.Code != 420 || capTE.Message != "FLOOD_WAIT_5" {
		t.Fatalf("SRV-4: 65th concurrent upload expected 420 FLOOD_WAIT_5, got: %v", capErr65)
	}
	gw.cleanupAllUploads()

	// 2. Seed a 7.5 MiB active upload + a 1-part valid partial upload (256 KiB -> total 7.75 MiB, leaving 256 KiB under 8 MiB cap).
	const filler1FID int64 = 741001
	const filler2FID int64 = 741002
	const partialFID int64 = 741003
	chunk1MB := bytes.Repeat([]byte{'F'}, 1<<20)
	for p := 0; p < 4; p++ {
		if err := gw.storeUploadPart(ctx, uid, filler1FID, p, 4, chunk1MB); err != nil {
			t.Fatalf("seed filler1 part %d: %v", p, err)
		}
	}
	for p := 0; p < 3; p++ {
		if err := gw.storeUploadPart(ctx, uid, filler2FID, p, 4, chunk1MB); err != nil {
			t.Fatalf("seed filler2 part %d: %v", p, err)
		}
	}
	if err := gw.storeUploadPart(ctx, uid, filler2FID, 3, 4, bytes.Repeat([]byte{'F'}, 512<<10)); err != nil {
		t.Fatalf("seed filler2 part 3: %v", err)
	}
	if err := gw.storeUploadPart(ctx, uid, partialFID, 0, 2, bytes.Repeat([]byte{'P'}, 256<<10)); err != nil {
		t.Fatalf("seed partialFID part 0: %v", err)
	}

	// 2a. Non-empty partial upload hitting transient 420 FLOOD_WAIT_3 MUST survive (NOT evicted!).
	part1Err := gw.storeUploadPart(ctx, uid, partialFID, 1, 2, bytes.Repeat([]byte{'P'}, 512<<10))
	var te *tgerr.Error
	if !errors.As(part1Err, &te) || te.Code != 420 || te.Message != "FLOOD_WAIT_3" {
		t.Fatalf("SRV-4: expected 420 FLOOD_WAIT_3 on partial upload exceeding per-user cap, got: %v", part1Err)
	}
	gw.uploadsMu.Lock()
	partialBuf := gw.uploads[uploadKey{UploaderUID: uid, FileID: partialFID}]
	gw.uploadsMu.Unlock()
	if partialBuf == nil {
		t.Fatalf("SRV-4: non-empty partial upload buffer was wrongly evicted on transient 420 FLOOD_WAIT_3")
	}

	// 2b. Fire 40 consecutive failing storeUploadPart calls on NEW fileIDs hitting curUserBytes > maxUserBytes -> 420 FLOOD_WAIT_3.
	for i := 0; i < 40; i++ {
		err := gw.storeUploadPart(ctx, uid, int64(742000+i), 0, 1, bytes.Repeat([]byte{'X'}, 512<<10))
		var rpcErr *tgerr.Error
		if !errors.As(err, &rpcErr) || rpcErr.Code != 420 || rpcErr.Message != "FLOOD_WAIT_3" {
			t.Fatalf("SRV-4: burst #%d expected 420 FLOOD_WAIT_3, got: %v", i, err)
		}
	}
	gw.uploadsMu.Lock()
	countAfter40QuotaFails := gw.userUploadCount[uid]
	gw.uploadsMu.Unlock()
	if countAfter40QuotaFails != 3 {
		t.Fatalf("SRV-4 SLOT LEAK: after 40x 420 FLOOD_WAIT_3 on fresh fileIDs expected userUploadCount=3 (seed files only), got %d",
			countAfter40QuotaFails)
	}

	// Release the 3 seed files cleanly.
	gw.releaseUploadBuffer(uid, filler1FID)
	gw.releaseUploadBuffer(uid, filler2FID)
	gw.releaseUploadBuffer(uid, partialFID)

	// 3. Fire 40 consecutive failing storeUploadPart calls hitting FILE_TOO_BIG (single-part > 4 MiB).
	oversized := make([]byte, (4<<20)+1024)
	for i := 0; i < 40; i++ {
		err := gw.storeUploadPart(ctx, uid, int64(743000+i), 0, 1, oversized)
		if !tgerr.Is(err, "FILE_TOO_BIG") {
			t.Fatalf("SRV-4: oversize #%d expected 400 FILE_TOO_BIG, got: %v", i, err)
		}
	}

	// 4. Trigger spillWriteOff overflow (> maxBytes*2 + uploadSpillThresholdBytes = 12 MiB) on an irregular spilled file
	// by overwriting part 0 repeatedly with non-direct parts until spillWriteOff exceeds cap -> MUST set evictOversize=true and evict!
	gw.cfg.MaxUploadMB = 1 // maxBytes = 1 MiB, spillWriteOff cap = 1*2 + 4 = 6 MiB
	const spillOverflowFID int64 = 744001
	// Seed a spilled upload buffer directly on disk via irregular chunks > 4 MiB? Actually with MaxUploadMB=5:
	gw.cfg.MaxUploadMB = 5 // maxBytes = 5 MiB, uploadSpillThresholdBytes = 4 MiB, spillWriteOff cap = 14 MiB
	halfMB := make([]byte, 512<<10)
	// Write 9 parts of 512KB (4.5 MiB) -> opens direct-offset spill file (spillWriteOff = 9*512KB = 4.5 MiB).
	for p := 0; p < 9; p++ {
		if err := gw.storeUploadPart(ctx, uid, spillOverflowFID, p, 9, halfMB); err != nil {
			t.Fatalf("seed spillOverflow part %d: %v", p, err)
		}
	}
	gw.uploadsMu.Lock()
	spBuf := gw.uploads[uploadKey{UploaderUID: uid, FileID: spillOverflowFID}]
	gw.uploadsMu.Unlock()
	spBuf.mu.Lock()
	spillTmpPath := spBuf.spillPath
	spBuf.mu.Unlock()
	// Now repeatedly rewrite part 0 with an irregular size (500KB != 512KB), advancing spillWriteOff
	// while keeping buf.totalBytes <= 4.5 MiB (< 5 MiB maxBytes) until spillWriteOff > 14 MiB!
	irregChunk := make([]byte, 500<<10)
	var spillErr error
	for attempt := 0; attempt < 30; attempt++ {
		if err := gw.storeUploadPart(ctx, uid, spillOverflowFID, 0, 9, irregChunk); err != nil {
			spillErr = err
			break
		}
	}
	if !tgerr.Is(spillErr, "FILE_TOO_BIG") {
		t.Fatalf("SRV-4: expected spillWriteOff overflow 400 FILE_TOO_BIG, got: %v", spillErr)
	}
	if spillTmpPath != "" {
		if _, statErr := os.Stat(spillTmpPath); !os.IsNotExist(statErr) {
			t.Fatalf("SRV-4: spillWriteOff overflow did not clean up temp spill file %q (err=%v)", spillTmpPath, statErr)
		}
	}

	// Final zero-leak assertion across ALL 40+40+spill error paths!
	gw.uploadsMu.Lock()
	finalUserCount := gw.userUploadCount[uid]
	finalUploadsLen := len(gw.uploads)
	finalUserBytes := gw.userUploadBytes[uid]
	gw.uploadsMu.Unlock()
	if finalUserCount != 0 || finalUploadsLen != 0 || finalUserBytes != 0 || gw.globalUploadBytes.Load() != 0 {
		t.Fatalf("SRV-4 SLOT/QUOTA LEAK: userUploadCount=%d len(uploads)=%d userBytes=%d globalBytes=%d",
			finalUserCount, finalUploadsLen, finalUserBytes, gw.globalUploadBytes.Load())
	}
}

func TestStage1_Bonus_PoolSaturation_TopLevelAndContainer_AndCompositeRandomID(t *testing.T) {
	gw, memStore, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	_, u1 := signInTestSession(t, gw, 85001, "test01", "Test123456!")
	ls, ak, clientMC, closePipe := attachLivePushPipe(t, gw, u1.UID, 85002)
	defer closePipe()

	readNextRPCError := func(t *testing.T, wantReqMsgID int64) *mt.RPCError {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			buf := readPushedTL(t, gw, ak, clientMC, time.Until(deadline))
			id, err := buf.PeekID()
			if err != nil {
				continue
			}
			if id == proto.ResultTypeID {
				var res proto.Result
				if err := res.Decode(buf); err == nil && res.RequestMessageID == wantReqMsgID {
					_, rpcErr := decodeStage1RPCResult(res.Result)
					return rpcErr
				}
			}
		}
		t.Fatalf("timed out waiting for RPCError for reqMsgID=%d", wantReqMsgID)
		return nil
	}

	// --- Bonus A1: Top-level saturation + immediate 420 FLOOD_WAIT_3 + tracker cleanup ---
	t.Run("top_level_pool_saturation_flood_wait_3", func(t *testing.T) {
		pool := newConnSendMediaPool(1, 1)
		tracker := newConnRPCTracker()
		gate := make(chan struct{})
		workerStarted := make(chan struct{})

		// Occupy 1 active worker + 1 queue slot.
		f1 := tracker.begin(101)
		if !pool.trySubmit(func() {
			defer f1()
			close(workerStarted)
			<-gate
		}) {
			t.Fatalf("expected slot 1 accepted")
		}
		<-workerStarted
		f2 := tracker.begin(102)
		if !pool.trySubmit(func() {
			defer f2()
		}) {
			t.Fatalf("expected queue slot 2 accepted")
		}

		// 3rd submission MUST fail non-blocking, release tracker, and reply 420 FLOOD_WAIT_3!
		const satMsgID int64 = 103
		f3 := tracker.begin(satMsgID)
		rc := &reqCtx{
			ctx:           ctx,
			session:       ls,
			reqConn:       ls.getConn(),
			msgID:         satMsgID,
			sendMediaPool: pool,
			rpcTracker:    tracker,
		}
		start := time.Now()
		submitted := pool.trySubmit(func() { defer f3() })
		if submitted {
			t.Fatalf("expected 3rd trySubmit to return false on saturated (1 worker / 1 queue) pool")
		}
		f3()
		gw.sendPoolSaturatedFloodWait(rc, ctx)
		if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
			t.Fatalf("saturated pool fallback blocked caller for %v", elapsed)
		}

		// Verify tracker entry for 103 was released immediately.
		tracker.mu.Lock()
		_, stillTracked := tracker.inFlight[satMsgID]
		tracker.mu.Unlock()
		if stillTracked {
			t.Fatalf("SRV-1a/2a: tracker entry for rejected msgID=%d was not released!", satMsgID)
		}

		rpcErr := readNextRPCError(t, satMsgID)
		if rpcErr == nil || rpcErr.ErrorCode != 420 || rpcErr.ErrorMessage != "FLOOD_WAIT_3" {
			t.Fatalf("SRV-1a: expected 420 FLOOD_WAIT_3 on top-level saturation, got: %+v", rpcErr)
		}

		close(gate)
		pool.closeAndWait()

		// Confirm lazy workers exited cleanly after draining.
		pool.mu.Lock()
		activeAfter := pool.active
		pool.mu.Unlock()
		if activeAfter != 0 {
			t.Fatalf("expected lazy workers to exit after drain, got active=%d", activeAfter)
		}
	})

	// --- Bonus A2: MessageContainer saturation -> immediate 420 FLOOD_WAIT_3 without blocking dispatchEnvelope ---
	t.Run("message_container_pool_saturation_flood_wait_3", func(t *testing.T) {
		pool := newConnSendMediaPool(1, 1)
		tracker := newConnRPCTracker()
		gate := make(chan struct{})
		workerStarted := make(chan struct{})

		// Pre-fill active worker + queue slot so the container's async media send hits saturation immediately.
		f0 := tracker.begin(201)
		if !pool.trySubmit(func() {
			defer f0()
			close(workerStarted)
			<-gate
		}) {
			t.Fatalf("pre-fill worker failed")
		}
		<-workerStarted
		f1 := tracker.begin(202)
		if !pool.trySubmit(func() { defer f1() }) {
			t.Fatalf("pre-fill queue failed")
		}

		const contChildMsgID int64 = 203
		mediaReqBytes := encodeTL(t, &tg.MessagesSendMediaRequest{
			Peer:     &tg.InputPeerSelf{},
			Media:    &tg.InputMediaUploadedPhoto{File: &tg.InputFile{ID: 799999, Parts: 1, Name: "sat.jpg"}},
			RandomID: 850203,
		})
		cont := &proto.MessageContainer{
			Messages: []proto.Message{
				{ID: contChildMsgID, SeqNo: 1, Bytes: len(mediaReqBytes), Body: mediaReqBytes},
			},
		}
		contBuf := &bin.Buffer{}
		if err := cont.Encode(contBuf); err != nil {
			t.Fatalf("encode MessageContainer: %v", err)
		}

		start := time.Now()
		err := gw.dispatchEnvelope(&reqCtx{
			ctx:           ctx,
			session:       ls,
			reqConn:       ls.getConn(),
			msgID:         200,
			buf:           contBuf,
			sendMediaPool: pool,
			rpcTracker:    tracker,
		})
		if err != nil {
			t.Fatalf("dispatchEnvelope(MessageContainer): %v", err)
		}
		if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
			t.Fatalf("SRV-1a: MessageContainer dispatch blocked on saturated pool for %v", elapsed)
		}
		tracker.mu.Lock()
		_, stillTracked := tracker.inFlight[contChildMsgID]
		tracker.mu.Unlock()
		if stillTracked {
			t.Fatalf("SRV-1a/2a: container child msgID=%d tracker entry leaked on saturation!", contChildMsgID)
		}

		rpcErr := readNextRPCError(t, contChildMsgID)
		if rpcErr == nil || rpcErr.ErrorCode != 420 || rpcErr.ErrorMessage != "FLOOD_WAIT_3" {
			t.Fatalf("SRV-1a: expected 420 FLOOD_WAIT_3 on MessageContainer saturation, got: %+v", rpcErr)
		}

		close(gate)
		pool.closeAndWait()
	})

	// --- Bonus A3: Concurrent trySubmit + closeAndWait race stress ---
	t.Run("pool_concurrent_trySubmit_closeAndWait_race_free", func(t *testing.T) {
		pool := newConnSendMediaPool(4, 16)
		var ran atomic.Int64
		var wg sync.WaitGroup
		for gIdx := 0; gIdx < 16; gIdx++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := 0; i < 40; i++ {
					pool.trySubmit(func() {
						ran.Add(1)
					})
				}
			}()
		}
		time.Sleep(time.Millisecond)
		pool.closeAndWait()
		wg.Wait()
		if pool.trySubmit(func() { t.Errorf("task executed after closeAndWait") }) {
			t.Fatalf("trySubmit must return false after closeAndWait")
		}
	})

	// --- Bonus B: Composite FNV-1a batchRandomIDKey & doWithRandomID ---
	t.Run("composite_fnv1a_batchRandomIDKey_and_doWithRandomID", func(t *testing.T) {
		if got := batchRandomIDKey(nil); got != 0 {
			t.Fatalf("empty batchRandomIDKey want 0, got %d", got)
		}
		if got := batchRandomIDKey([]int64{4242}); got != 4242 {
			t.Fatalf("single batchRandomIDKey want 4242, got %d", got)
		}
		if got := batchRandomIDKey([]int64{0, 0, 0}); got != 0 {
			t.Fatalf("all-zero multi batchRandomIDKey want 0, got %d", got)
		}
		k1 := batchRandomIDKey([]int64{990001, 990002})
		k2 := batchRandomIDKey([]int64{990001, 990003})
		if k1 == 0 || k2 == 0 || k1 == k2 {
			t.Fatalf("expected distinct non-zero composite keys for differing 2nd random_id: k1=%d k2=%d", k1, k2)
		}

		// Send two 2-item albums sharing MultiMedia[0].RandomID=990001 but differing in MultiMedia[1].RandomID.
		s2, u2 := signInTestSession(t, gw, 85099, "test02", "Test123456!")
		for i := 0; i < 4; i++ {
			if err := gw.storeUploadPart(ctx, u2.UID, int64(750001+i), 0, 1, makeStage1JPEG(t, byte(150+i))); err != nil {
				t.Fatalf("storeUploadPart %d: %v", i, err)
			}
		}
		batch1 := &tg.MessagesSendMultiMediaRequest{
			Peer: &tg.InputPeerSelf{},
			MultiMedia: []tg.InputSingleMedia{
				{Media: &tg.InputMediaUploadedPhoto{File: &tg.InputFile{ID: 750001, Parts: 1, Name: "a0.jpg"}}, RandomID: 990001},
				{Media: &tg.InputMediaUploadedPhoto{File: &tg.InputFile{ID: 750002, Parts: 1, Name: "a1.jpg"}}, RandomID: 990002},
			},
		}
		batch2 := &tg.MessagesSendMultiMediaRequest{
			Peer: &tg.InputPeerSelf{},
			MultiMedia: []tg.InputSingleMedia{
				{Media: &tg.InputMediaUploadedPhoto{File: &tg.InputFile{ID: 750003, Parts: 1, Name: "b0.jpg"}}, RandomID: 990001},
				{Media: &tg.InputMediaUploadedPhoto{File: &tg.InputFile{ID: 750004, Parts: 1, Name: "b1.jpg"}}, RandomID: 990003},
			},
		}
		res1, err := callRPC(t, gw, s2, batch1)
		if err != nil {
			t.Fatalf("batch1: %v", err)
		}
		res2, err := callRPC(t, gw, s2, batch2)
		if err != nil {
			t.Fatalf("batch2 (sharing RandomID[0], differing RandomID[1]): %v", err)
		}
		// Replay exact batch1 -> must hit idempotency cache (no duplicate messages)!
		res1Dup, err := callRPC(t, gw, s2, batch1)
		if err != nil {
			t.Fatalf("batch1 idempotent replay: %v", err)
		}

		firstID := func(u bin.Encoder) int {
			for _, upd := range u.(*tg.Updates).Updates {
				if nm, ok := upd.(*tg.UpdateNewMessage); ok {
					return nm.Message.(*tg.Message).ID
				}
			}
			return 0
		}
		if firstID(res1) == firstID(res2) {
			t.Fatalf("SRV-2b: batch2 was falsely deduplicated onto batch1 (both firstID=%d)!", firstID(res1))
		}
		if firstID(res1) != firstID(res1Dup) {
			t.Fatalf("SRV-2b: identical batch1 replay did not return cached ID (%d vs %d)", firstID(res1), firstID(res1Dup))
		}

		chKey := auditChannelKey(u2.UID, u2.UID, models.ChannelTypePerson)
		audits, err := memStore.ListChannelMessages(ctx, chKey, models.ChannelTypePerson, 20)
		if err != nil {
			t.Fatalf("ListChannelMessages u2: %v", err)
		}
		if len(audits) != 4 {
			t.Fatalf("SRV-2b: expected exactly 4 messages across 2 distinct batches + 1 replay, got %d", len(audits))
		}
	})
}

func wrapGzipPacked(t *testing.T, inner []byte) []byte {
	t.Helper()
	var gzBuf bytes.Buffer
	gzw := gzip.NewWriter(&gzBuf)
	if _, err := gzw.Write(inner); err != nil {
		t.Fatalf("gzip write: %v", err)
	}
	if err := gzw.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	b := &bin.Buffer{}
	b.PutID(proto.GZIPTypeID)
	b.PutBytes(gzBuf.Bytes())
	return b.Copy()
}

func wrapInvokeWithLayer(layer int, inner []byte) []byte {
	b := &bin.Buffer{}
	b.PutID(tg.InvokeWithLayerRequestTypeID)
	b.PutInt(layer)
	b.Put(inner)
	return b.Copy()
}

func wrapInvokeWithoutUpdates(inner []byte) []byte {
	b := &bin.Buffer{}
	b.PutID(tg.InvokeWithoutUpdatesRequestTypeID)
	b.Put(inner)
	return b.Copy()
}

func wrapInvokeAfterMsgs(depIDs []int64, inner []byte) []byte {
	b := &bin.Buffer{}
	b.PutID(tg.InvokeAfterMsgsRequestTypeID)
	b.PutVectorHeader(len(depIDs))
	for _, id := range depIDs {
		b.PutLong(id)
	}
	b.Put(inner)
	return b.Copy()
}

func TestStage1_Iter2_GzipPacked_AsyncRouting_AndWirePingRTT(t *testing.T) {
	// 1. Unit matrix: GzipPacked wrapping legacy 0x519bc2b1, InvokeAfterMsg(SendMultiMedia),
	//    nested InvokeWithLayer(GzipPacked(...)), >8 KiB payload, corrupt gzip, oversized/negative InvokeAfterMsgs.
	legacySample := encodeLegacyUploadMedia(t, &tg.InputPeerSelf{}, &tg.InputMediaUploadedPhoto{
		File: &tg.InputFile{ID: 10, Parts: 1, Name: "p.jpg"},
	})
	sendMM := encodeTL(t, &tg.MessagesSendMultiMediaRequest{
		Peer: &tg.InputPeerSelf{},
		MultiMedia: []tg.InputSingleMedia{{
			Media:    &tg.InputMediaUploadedPhoto{File: &tg.InputFile{ID: 11, Parts: 1, Name: "a.jpg"}},
			RandomID: 1001,
		}},
	})
	sendMedia := encodeTL(t, &tg.MessagesSendMediaRequest{
		Peer:     &tg.InputPeerSelf{},
		Media:    &tg.InputMediaUploadedPhoto{File: &tg.InputFile{ID: 12, Parts: 1, Name: "b.jpg"}},
		RandomID: 1002,
	})
	sendMsg := encodeTL(t, &tg.MessagesSendMessageRequest{
		Peer:     &tg.InputPeerSelf{},
		Message:  "plain text",
		RandomID: 1003,
	})

	if !isAsyncMediaSendPayload(wrapGzipPacked(t, legacySample)) {
		t.Fatalf("Chal-A P1-1: GzipPacked(0x519bc2b1) must return true")
	}
	if !isAsyncMediaSendPayload(wrapGzipPacked(t, wrapInvokeAfterMsg(999, sendMM))) {
		t.Fatalf("Chal-A P1-1: GzipPacked(InvokeAfterMsg(g1, MessagesSendMultiMedia)) must return true")
	}
	if !isAsyncMediaSendPayload(wrapInvokeWithLayer(236, wrapGzipPacked(t, wrapInvokeAfterMsg(999, sendMedia)))) {
		t.Fatalf("Chal-A P1-1: InvokeWithLayer(GzipPacked(InvokeAfterMsg(..., MessagesSendMedia))) must return true")
	}
	// Large (>16 KiB) compressed SendMultiMedia must still classify via bounded 8 KiB prefix!
	largeMM := encodeTL(t, &tg.MessagesSendMultiMediaRequest{
		Peer: &tg.InputPeerSelf{},
		MultiMedia: []tg.InputSingleMedia{{
			Media:    &tg.InputMediaUploadedPhoto{File: &tg.InputFile{ID: 13, Parts: 1, Name: "big.jpg"}},
			Message:  string(bytes.Repeat([]byte("A"), 20000)),
			RandomID: 1004,
		}},
	})
	if !isAsyncMediaSendPayload(wrapGzipPacked(t, wrapInvokeAfterMsg(999, largeMM))) {
		t.Fatalf("Chal-A P1-1: >8 KiB GzipPacked(InvokeAfterMsg(SendMultiMedia)) must still classify true via bounded prefix")
	}
	if isAsyncMediaSendPayload(wrapGzipPacked(t, sendMsg)) {
		t.Fatalf("GzipPacked(MessagesSendMessage) must return false")
	}
	// Corrupt / truncated gzip -> false, 0 panics
	corruptGzip := &bin.Buffer{}
	corruptGzip.PutID(proto.GZIPTypeID)
	corruptGzip.PutBytes([]byte{0x1f, 0x8b, 0x08, 0x00, 0xde, 0xad, 0xbe, 0xef})
	if isAsyncMediaSendPayload(corruptGzip.Copy()) {
		t.Fatalf("corrupt gzip must return false")
	}
	// Oversized & negative InvokeAfterMsgs inside GzipPacked -> false, 0 panics
	oversizedDeps := make([]int64, maxInvokeAfterMsgs+3)
	for i := range oversizedDeps {
		oversizedDeps[i] = int64(i + 1)
	}
	if isAsyncMediaSendPayload(wrapGzipPacked(t, wrapInvokeAfterMsgs(oversizedDeps, sendMM))) {
		t.Fatalf("GzipPacked(InvokeAfterMsgs(n > maxInvokeAfterMsgs)) must return false")
	}
	negIAM := &bin.Buffer{}
	negIAM.PutID(tg.InvokeAfterMsgsRequestTypeID)
	negIAM.PutID(bin.TypeVector)
	negIAM.PutInt(-1)
	negIAM.Put(sendMM)
	if isAsyncMediaSendPayload(wrapGzipPacked(t, negIAM.Copy())) {
		t.Fatalf("GzipPacked(InvokeAfterMsgs(n < 0)) must return false")
	}

	// 2. Live encrypted TCP wire test: BOTH GzipPacked(0x519bc2b1) AND GzipPacked(InvokeAfterMsg(g1, SendMultiMedia))
	//    must run async in sendMediaPool and NEVER stall PingDelayDisconnect on handleRawConn!
	gw, memStore, _, _, host, port, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()
	u1, err := memStore.GetUserByUsernameOrPhone(ctx, "test01")
	if err != nil || u1 == nil {
		t.Fatalf("get test01: %v", err)
	}

	var saveMediaCount atomic.Int32
	var auditCount atomic.Int32
	gw.store = &stage1HookStore{
		Store: memStore,
		onSaveMedia: func(_ context.Context, _ *models.MediaFile) {
			if saveMediaCount.Add(1) == 1 {
				time.Sleep(350 * time.Millisecond)
			}
		},
		onSaveAudit: func(_ context.Context, _ *models.AuditMessage) {
			if auditCount.Add(1) == 1 {
				time.Sleep(350 * time.Millisecond)
			}
		},
	}

	wire := newStage1WireClient(t, gw, host, port, u1.UID, 91001)
	defer wire.Close()

	// 2a. GzipPacked(legacy 0x519bc2b1 messages.uploadMedia) delayed 350ms -> PingDelayDisconnect <100ms!
	const gzLegFID int64 = 911099
	if err := gw.storeUploadPart(ctx, u1.UID, gzLegFID, 0, 1, makeStage1JPEG(t, 19)); err != nil {
		t.Fatalf("storeUploadPart gzLegFID: %v", err)
	}
	gzLegPayload := wrapGzipPacked(t, encodeLegacyUploadMedia(t, &tg.InputPeerSelf{}, &tg.InputMediaUploadedPhoto{
		File: &tg.InputFile{ID: gzLegFID, Parts: 1, Name: "gz_leg.jpg"},
	}))
	_, gzLegCh, err := wire.sendAsyncRPC(gzLegPayload)
	if err != nil {
		t.Fatalf("send GzipPacked(0x519bc2b1): %v", err)
	}
	pingLegRTT, err := wire.sendPingDelayDisconnect(919000)
	if err != nil {
		t.Fatalf("PingDelayDisconnect during GzipPacked(0x519bc2b1) failed: %v", err)
	}
	if pingLegRTT >= 100*time.Millisecond {
		t.Fatalf("Chal-A P1-1: PingDelayDisconnect stalled by GzipPacked(0x519bc2b1): RTT=%v (want <100ms)", pingLegRTT)
	}
	select {
	case raw := <-gzLegCh:
		b, rpcErr := decodeStage1RPCResult(raw)
		if rpcErr != nil {
			t.Fatalf("GzipPacked(0x519bc2b1) RPC error %d %s", rpcErr.ErrorCode, rpcErr.ErrorMessage)
		}
		if _, err := tg.DecodeMessageMedia(b); err != nil {
			t.Fatalf("decode GzipPacked(0x519bc2b1) result: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("timeout waiting for GzipPacked(0x519bc2b1)")
	}

	// 2b. GzipPacked(InvokeAfterMsg(g1, MessagesSendMultiMedia)) while G1 delayed 350ms -> PingDelayDisconnect <100ms!
	for i := 0; i < 4; i++ {
		if err := gw.storeUploadPart(ctx, u1.UID, int64(911001+i), 0, 1, makeStage1JPEG(t, byte(20+i))); err != nil {
			t.Fatalf("storeUploadPart %d: %v", i, err)
		}
	}

	g1Payload := encodeTL(t, &tg.MessagesSendMultiMediaRequest{
		Peer: &tg.InputPeerSelf{},
		MultiMedia: []tg.InputSingleMedia{
			{Media: &tg.InputMediaUploadedPhoto{File: &tg.InputFile{ID: 911001, Parts: 1, Name: "g1a.jpg"}}, RandomID: 912001},
			{Media: &tg.InputMediaUploadedPhoto{File: &tg.InputFile{ID: 911002, Parts: 1, Name: "g1b.jpg"}}, RandomID: 912002},
		},
	})
	g1MsgID, g1Ch, err := wire.sendAsyncRPC(g1Payload)
	if err != nil {
		t.Fatalf("send g1: %v", err)
	}

	g2Inner := encodeTL(t, &tg.MessagesSendMultiMediaRequest{
		Peer: &tg.InputPeerSelf{},
		MultiMedia: []tg.InputSingleMedia{
			{Media: &tg.InputMediaUploadedPhoto{File: &tg.InputFile{ID: 911003, Parts: 1, Name: "g2a.jpg"}}, RandomID: 912003},
			{Media: &tg.InputMediaUploadedPhoto{File: &tg.InputFile{ID: 911004, Parts: 1, Name: "g2b.jpg"}}, RandomID: 912004},
		},
	})
	_, g2Ch, err := wire.sendAsyncRPC(wrapGzipPacked(t, wrapInvokeAfterMsg(g1MsgID, g2Inner)))
	if err != nil {
		t.Fatalf("send gzip-packed g2: %v", err)
	}

	pingRTT, err := wire.sendPingDelayDisconnect(919001)
	if err != nil {
		t.Fatalf("PingDelayDisconnect during gzip-packed sendMultiMedia failed: %v", err)
	}
	if pingRTT >= 100*time.Millisecond {
		t.Fatalf("Chal-A P1-1: PingDelayDisconnect stalled by GzipPacked(InvokeAfterMsg(SendMultiMedia)): RTT=%v (want <100ms)", pingRTT)
	}

	readIDs := func(label string, ch <-chan []byte) []int {
		select {
		case raw := <-ch:
			b, rpcErr := decodeStage1RPCResult(raw)
			if rpcErr != nil {
				t.Fatalf("%s RPC error %d %s", label, rpcErr.ErrorCode, rpcErr.ErrorMessage)
			}
			u, err := tg.DecodeUpdates(b)
			if err != nil {
				t.Fatalf("decode %s: %v", label, err)
			}
			var ids []int
			for _, upd := range u.(*tg.Updates).Updates {
				if nm, ok := upd.(*tg.UpdateNewMessage); ok {
					ids = append(ids, nm.Message.(*tg.Message).ID)
				}
			}
			return ids
		case <-time.After(10 * time.Second):
			t.Fatalf("timeout waiting for %s", label)
			return nil
		}
	}
	g1IDs := readIDs("G1", g1Ch)
	g2IDs := readIDs("G2", g2Ch)
	if len(g1IDs) != 2 || len(g2IDs) != 2 || g1IDs[1]+1 != g2IDs[0] {
		t.Fatalf("Chal-A P1-1: expected contiguous ordered IDs across G1 -> GzipPacked(InvokeAfterMsg(G2)), got G1=%v G2=%v", g1IDs, g2IDs)
	}
}

func TestStage1_Iter2_SendMediaPool_PerTaskPanicRecovery(t *testing.T) {
	pool := newConnSendMediaPool(1, 8)
	tracker := newConnRPCTracker()

	startGate := make(chan struct{})
	task1Entered := make(chan struct{})
	var ranAfterPanic atomic.Int32

	f1 := tracker.begin(501)
	if !pool.trySubmit(func() {
		defer f1()
		close(task1Entered)
		<-startGate
		panic("iter2_injected_worker_panic")
	}) {
		t.Fatalf("trySubmit task 1 failed")
	}
	<-task1Entered

	// Task 2 waits on 501 (proving defer f1() ran during panic unwind) and executes on the same worker!
	f2 := tracker.begin(502)
	if !pool.trySubmit(func() {
		defer f2()
		if err := tracker.wait(context.Background(), 502, 501); err != nil {
			t.Errorf("wait(501) returned unexpected error: %v", err)
		}
		ranAfterPanic.Add(1)
	}) {
		t.Fatalf("trySubmit task 2 failed")
	}
	f3 := tracker.begin(503)
	if !pool.trySubmit(func() {
		defer f3()
		ranAfterPanic.Add(1)
	}) {
		t.Fatalf("trySubmit task 3 failed")
	}

	close(startGate)
	pool.closeAndWait()

	if got := ranAfterPanic.Load(); got != 2 {
		t.Fatalf("Chal-A P1-2: worker failed to drain remaining queued tasks after panic: ran=%d want=2", got)
	}
	pool.mu.Lock()
	active, count := pool.active, pool.count
	pool.mu.Unlock()
	if active != 0 || count != 0 {
		t.Fatalf("Chal-A P1-2: expected pool active=0 count=0 after closeAndWait, got active=%d count=%d", active, count)
	}
	tracker.mu.Lock()
	remInFlight := len(tracker.inFlight)
	tracker.mu.Unlock()
	if remInFlight != 0 {
		t.Fatalf("Chal-A P1-2: expected rpcTracker.inFlight empty after panic recovery, got %d entries", remInFlight)
	}
}

func TestStage1_Iter2_InvokeAfterMsg_SyncRPC_OffReadLoop_AndOrdering(t *testing.T) {
	// 1. Unit checks for hasInFlightInvokeAfterDep
	tracker := newConnRPCTracker()
	sendMsgRaw := encodeTL(t, &tg.MessagesSendMessageRequest{
		Peer:     &tg.InputPeerSelf{},
		Message:  "follow-up",
		RandomID: 920001,
	})
	if hasInFlightInvokeAfterDep(wrapInvokeAfterMsg(777, sendMsgRaw), 778, tracker) {
		t.Fatalf("fast path violated: expected false when no dep is in-flight")
	}
	finishDep := tracker.begin(777)
	if !hasInFlightInvokeAfterDep(wrapInvokeAfterMsg(777, sendMsgRaw), 778, tracker) {
		t.Fatalf("Chal-A P1-3: expected true when InvokeAfterMsg dep 777 is in-flight")
	}
	if !hasInFlightInvokeAfterDep(wrapGzipPacked(t, wrapInvokeAfterMsg(777, sendMsgRaw)), 778, tracker) {
		t.Fatalf("Chal-A P1-3: expected true for GzipPacked(InvokeAfterMsg(777, sendMessage))")
	}
	if !hasInFlightInvokeAfterDep(wrapInvokeAfterMsgs([]int64{111, 777}, sendMsgRaw), 778, tracker) {
		t.Fatalf("Chal-A P1-3: expected true for InvokeAfterMsgs([111, 777], sendMessage)")
	}
	if hasInFlightInvokeAfterDep(wrapInvokeAfterMsg(777, sendMsgRaw), 777, tracker) {
		t.Fatalf("self-dependency must return false")
	}
	oversized := make([]int64, maxInvokeAfterMsgs+1)
	oversized[0] = 777
	if hasInFlightInvokeAfterDep(wrapInvokeAfterMsgs(oversized, sendMsgRaw), 778, tracker) {
		t.Fatalf("oversized InvokeAfterMsgs must return false so sync envelope guard fires")
	}
	finishDep()
	if hasInFlightInvokeAfterDep(wrapInvokeAfterMsg(777, sendMsgRaw), 778, tracker) {
		t.Fatalf("expected false once dep 777 finished")
	}

	// 2. Live encrypted TCP wire test: delayed sendMedia (350ms) -> InvokeAfterMsg(m1, sendMessage) -> PingDelayDisconnect
	gw, memStore, _, _, host, port, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()
	u1, err := memStore.GetUserByUsernameOrPhone(ctx, "test01")
	if err != nil || u1 == nil {
		t.Fatalf("get test01: %v", err)
	}

	var saveCalls atomic.Int32
	gw.store = &stage1HookStore{
		Store: memStore,
		onSaveAudit: func(_ context.Context, _ *models.AuditMessage) {
			n := saveCalls.Add(1)
			if n == 1 || n == 3 {
				// Delay media #1 (top-level test) and media #2 (MessageContainer test) by 350ms.
				time.Sleep(350 * time.Millisecond)
			}
		},
	}

	wire := newStage1WireClient(t, gw, host, port, u1.UID, 92001)
	defer wire.Close()

	// Part A: Top-level handleRawConn frames
	const fid1 int64 = 921001
	if err := gw.storeUploadPart(ctx, u1.UID, fid1, 0, 1, makeStage1JPEG(t, 61)); err != nil {
		t.Fatalf("storeUploadPart fid1: %v", err)
	}
	m1Payload := encodeTL(t, &tg.MessagesSendMediaRequest{
		Peer:     &tg.InputPeerSelf{},
		Media:    &tg.InputMediaUploadedPhoto{File: &tg.InputFile{ID: fid1, Parts: 1, Name: "m1.jpg"}},
		RandomID: 922001,
	})
	m1ID, m1Ch, err := wire.sendAsyncRPC(m1Payload)
	if err != nil {
		t.Fatalf("send m1: %v", err)
	}
	m2Inner := encodeTL(t, &tg.MessagesSendMessageRequest{
		Peer:     &tg.InputPeerSelf{},
		Message:  "follow-up after media",
		RandomID: 922002,
	})
	_, m2Ch, err := wire.sendAsyncRPC(wrapInvokeAfterMsg(m1ID, m2Inner))
	if err != nil {
		t.Fatalf("send m2 InvokeAfterMsg: %v", err)
	}
	pingRTT, err := wire.sendPingDelayDisconnect(929001)
	if err != nil {
		t.Fatalf("PingDelayDisconnect during InvokeAfterMsg(sendMessage) failed: %v", err)
	}
	if pingRTT >= 100*time.Millisecond {
		t.Fatalf("Chal-A P1-3: PingDelayDisconnect stalled by sync InvokeAfterMsg(m1, sendMessage): RTT=%v (want <100ms)", pingRTT)
	}

	extractSingleMsgID := func(label string, ch <-chan []byte) int {
		select {
		case raw := <-ch:
			b, rpcErr := decodeStage1RPCResult(raw)
			if rpcErr != nil {
				t.Fatalf("%s RPC error %d %s", label, rpcErr.ErrorCode, rpcErr.ErrorMessage)
			}
			u, err := tg.DecodeUpdates(b)
			if err != nil {
				t.Fatalf("decode %s: %v", label, err)
			}
			switch v := u.(type) {
			case *tg.Updates:
				for _, upd := range v.Updates {
					if nm, ok := upd.(*tg.UpdateNewMessage); ok {
						return nm.Message.(*tg.Message).ID
					}
				}
			case *tg.UpdateShortSentMessage:
				return v.ID
			}
			t.Fatalf("%s unexpected updates type %T", label, u)
			return 0
		case <-time.After(10 * time.Second):
			t.Fatalf("timeout waiting for %s", label)
			return 0
		}
	}
	msg1ID := extractSingleMsgID("m1 sendMedia", m1Ch)
	msg2ID := extractSingleMsgID("m2 sendMessage", m2Ch)
	if msg2ID != msg1ID+1 {
		t.Fatalf("Chal-A P1-3: expected follow-up sendMessage strictly after sendMedia (m1=%d m2=%d)", msg1ID, msg2ID)
	}

	// Part B: Same scenario packed inside a proto.MessageContainer!
	const fid2 int64 = 921002
	if err := gw.storeUploadPart(ctx, u1.UID, fid2, 0, 1, makeStage1JPEG(t, 62)); err != nil {
		t.Fatalf("storeUploadPart fid2: %v", err)
	}
	cMediaID := wire.nextMsgID()
	cTextID := wire.nextMsgID()
	cMediaCh := make(chan []byte, 1)
	cTextCh := make(chan []byte, 1)
	wire.resMu.Lock()
	wire.waiters[cMediaID] = cMediaCh
	wire.waiters[cTextID] = cTextCh
	wire.resMu.Unlock()

	cMediaBody := encodeTL(t, &tg.MessagesSendMediaRequest{
		Peer:     &tg.InputPeerSelf{},
		Media:    &tg.InputMediaUploadedPhoto{File: &tg.InputFile{ID: fid2, Parts: 1, Name: "c1.jpg"}},
		RandomID: 922003,
	})
	cTextBody := wrapInvokeAfterMsg(cMediaID, encodeTL(t, &tg.MessagesSendMessageRequest{
		Peer:     &tg.InputPeerSelf{},
		Message:  "container follow-up after media",
		RandomID: 922004,
	}))
	cont := &proto.MessageContainer{
		Messages: []proto.Message{
			{ID: cMediaID, SeqNo: 1, Bytes: len(cMediaBody), Body: cMediaBody},
			{ID: cTextID, SeqNo: 3, Bytes: len(cTextBody), Body: cTextBody},
		},
	}
	if err := wire.sendRawPayload(wire.nextMsgID(), false, encodeTL(t, cont)); err != nil {
		t.Fatalf("send container: %v", err)
	}
	pingRTT2, err := wire.sendPingDelayDisconnect(929002)
	if err != nil {
		t.Fatalf("PingDelayDisconnect during container InvokeAfterMsg(sendMessage) failed: %v", err)
	}
	if pingRTT2 >= 100*time.Millisecond {
		t.Fatalf("Chal-A P1-3: PingDelayDisconnect stalled by container InvokeAfterMsg(sendMessage): RTT=%v (want <100ms)", pingRTT2)
	}
	cMsg1ID := extractSingleMsgID("container sendMedia", cMediaCh)
	cMsg2ID := extractSingleMsgID("container sendMessage", cTextCh)
	if cMsg2ID != cMsg1ID+1 {
		t.Fatalf("Chal-A P1-3: container follow-up sendMessage out of order (c1=%d c2=%d)", cMsg1ID, cMsg2ID)
	}
}

func TestStage1_Iter2_GzipPacked_MessageContainer_OuterMsgID_NoSelfHang(t *testing.T) {
	// 1. Unit checks for isMessageContainerPayload with GzipPacked wrapping
	plainCont := encodeTL(t, &proto.MessageContainer{})
	if !isMessageContainerPayload(plainCont) {
		t.Fatalf("plain MessageContainer must return true")
	}
	if !isMessageContainerPayload(wrapGzipPacked(t, plainCont)) {
		t.Fatalf("Chal-A P2-1: GzipPacked(MessageContainer) must return true")
	}
	if !isMessageContainerPayload(wrapGzipPacked(t, wrapGzipPacked(t, plainCont))) {
		t.Fatalf("Chal-A P2-1: nested GzipPacked(GzipPacked(MessageContainer)) must return true")
	}
	pingBody := encodeTL(t, &mt.PingRequest{PingID: 1})
	if isMessageContainerPayload(wrapGzipPacked(t, pingBody)) {
		t.Fatalf("GzipPacked(Ping) must return false")
	}
	badGz := &bin.Buffer{}
	badGz.PutID(proto.GZIPTypeID)
	badGz.PutBytes([]byte{0x1f, 0x8b, 0xff})
	if isMessageContainerPayload(badGz.Copy()) {
		t.Fatalf("corrupt gzip must return false")
	}

	// 2. Live encrypted TCP wire test: GzipPacked(MessageContainer(msgID=C, [InvokeAfterMsg(C, Ping)]))
	//    AND InvokeWithoutUpdates(GzipPacked(MessageContainer(msgID=C2, [InvokeAfterMsg(C2, Ping)])))
	//    -> immediate Pong reply (<200ms), NEVER a 30s hang!
	gw, memStore, _, _, host, port, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()
	u1, err := memStore.GetUserByUsernameOrPhone(ctx, "test01")
	if err != nil || u1 == nil {
		t.Fatalf("get test01: %v", err)
	}
	wire := newStage1WireClient(t, gw, host, port, u1.UID, 93001)
	defer wire.Close()

	runCase := func(name string, pingID int64, wrapOuter func([]byte) []byte) {
		t.Helper()
		outerID := wire.nextMsgID()
		childID := wire.nextMsgID()
		pongCh := make(chan time.Time, 1)
		wire.resMu.Lock()
		wire.pongs[pingID] = pongCh
		wire.resMu.Unlock()

		childBody := wrapInvokeAfterMsg(outerID, encodeTL(t, &mt.PingRequest{PingID: pingID}))
		contBytes := encodeTL(t, &proto.MessageContainer{
			Messages: []proto.Message{{
				ID:    childID,
				SeqNo: 0,
				Bytes: len(childBody),
				Body:  childBody,
			}},
		})
		start := time.Now()
		if err := wire.sendRawPayload(outerID, false, wrapOuter(contBytes)); err != nil {
			t.Fatalf("%s sendRawPayload: %v", name, err)
		}
		select {
		case recvAt := <-pongCh:
			if rtt := recvAt.Sub(start); rtt >= 500*time.Millisecond {
				t.Fatalf("Chal-A P2-1 (%s): outer container msgID hung child InvokeAfterMsg for %v", name, rtt)
			}
		case <-time.After(1 * time.Second):
			t.Fatalf("Chal-A P2-1 (%s): child InvokeAfterMsg(outerContainerID) hung (>1s, would stall 30s)!", name)
		}
	}

	runCase("GzipPacked(MessageContainer)", 939001, func(b []byte) []byte {
		return wrapGzipPacked(t, b)
	})
	runCase("InvokeWithoutUpdates(GzipPacked(MessageContainer))", 939002, func(b []byte) []byte {
		return wrapInvokeWithoutUpdates(wrapGzipPacked(t, b))
	})
}

func TestStage1_Iter2_UploadBuffer_ReleasePending_ConcurrentCommitAndPart_ZeroLeak(t *testing.T) {
	gw, memStore, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	bg := context.Background()

	hookStore := &stage1HookStore{Store: memStore}
	gw.store = hookStore
	_, u1 := signInTestSession(t, gw, 94001, "test01", "Test123456!")

	// Subtest A: Attempt 1 unwinding commitInputFileWithPreCheckOpts(deferCleanup=true) while Attempt 2 commits & calls releaseUploadBuffer!
	t.Run("concurrent_commit_and_releaseUploadBuffer_zero_leak", func(t *testing.T) {
		const vidFID int64 = 941001
		const partSz = 512 * 1024
		const totalParts = 8 // 4 MiB -> triggers directLayout spill on disk
		bigMP4 := makeStage1MP4(88, totalParts*partSz)
		for p := 0; p < totalParts; p++ {
			if err := gw.storeUploadPart(bg, u1.UID, vidFID, p, totalParts, bigMP4[p*partSz:(p+1)*partSz]); err != nil {
				t.Fatalf("storeUploadPart %d: %v", p, err)
			}
		}

		gw.uploadsMu.Lock()
		buf := gw.uploads[uploadKey{UploaderUID: u1.UID, FileID: vidFID}]
		gw.uploadsMu.Unlock()
		if buf == nil {
			t.Fatalf("expected uploadBuffer for vidFID")
		}
		buf.mu.Lock()
		spillPath := buf.spillPath
		buf.mu.Unlock()
		if spillPath == "" {
			t.Fatalf("expected spilled temp file on disk")
		}

		inFile := &tg.InputFileBig{ID: vidFID, Parts: totalParts, Name: "retry_leak.mp4"}

		// Hook SaveMediaFile: pause ONLY Attempt 1 while it holds buf.committing == 1.
		attempt1Parked := make(chan struct{})
		releaseAttempt1 := make(chan struct{})
		var saveCalls atomic.Int32
		hookStore.setOnSaveMedia(func(_ context.Context, _ *models.MediaFile) {
			if saveCalls.Add(1) == 1 {
				close(attempt1Parked)
				<-releaseAttempt1
			}
		})

		ctx1, cancel1 := context.WithCancel(bg)
		err1Ch := make(chan error, 1)
		go func() {
			_, _, _, err := gw.commitInputFileWithPreCheckOpts(ctx1, u1.UID, inFile, nil, "video", "video/mp4", true, nil, true)
			err1Ch <- err
		}()

		select {
		case <-attempt1Parked:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for Attempt 1 to enter SaveMediaFile")
		}

		// Simulate disconnect on Attempt 1 while it is still unwinding inside commitInputFileWithPreCheckOpts.
		cancel1()

		// Attempt 2 runs concurrently on fresh ctx2, succeeds, and Phase 2 calls releaseUploadBuffer while Attempt 1 still has committing==1!
		if _, _, _, err := gw.commitInputFileWithPreCheckOpts(bg, u1.UID, inFile, nil, "video", "video/mp4", true, nil, true); err != nil {
			t.Fatalf("Attempt 2 commitInputFileWithPreCheckOpts failed: %v", err)
		}
		gw.releaseUploadBuffer(u1.UID, vidFID)

		// Verify releasePending was set and buf wasn't deleted out from under Attempt 1 yet.
		gw.uploadsMu.Lock()
		stillPresent := gw.uploads[uploadKey{UploaderUID: u1.UID, FileID: vidFID}] == buf
		pendingFlag := buf.releasePending
		gw.uploadsMu.Unlock()
		if !stillPresent || !pendingFlag {
			t.Fatalf("Chal-B P1-1: expected releasePending=true while Attempt 1 committing==1 (present=%v pending=%v)", stillPresent, pendingFlag)
		}

		// Let Attempt 1 unwind!
		close(releaseAttempt1)
		<-err1Ch
		hookStore.setOnSaveMedia(nil)

		// Once Attempt 1 finishes unwinding, slot + bytes + FD + disk spill file MUST all be zero/deleted!
		gw.uploadsMu.Lock()
		remUploads := len(gw.uploads)
		remCount := gw.userUploadCount[u1.UID]
		remUserBytes := gw.userUploadBytes[u1.UID]
		gw.uploadsMu.Unlock()
		if remUploads != 0 || remCount != 0 || remUserBytes != 0 || gw.globalUploadBytes.Load() != 0 {
			t.Fatalf("Chal-B P1-1 LEAK: len(uploads)=%d userUploadCount=%d userUploadBytes=%d globalUploadBytes=%d",
				remUploads, remCount, remUserBytes, gw.globalUploadBytes.Load())
		}
		if _, statErr := os.Stat(spillPath); !os.IsNotExist(statErr) {
			t.Fatalf("Chal-B P1-1 LEAK: spill file %q still exists on disk (statErr=%v)", spillPath, statErr)
		}
	})

	// Subtest B: Late storeUploadPart succeeding while buf.releasePending==true cleans up cleanly!
	t.Run("late_storeUploadPart_and_readUploadedFileBytes_honor_releasePending", func(t *testing.T) {
		const lateFID int64 = 941002
		const thumbFID int64 = 941003
		if err := gw.storeUploadPart(bg, u1.UID, lateFID, 0, 2, bytes.Repeat([]byte{'L'}, 2048)); err != nil {
			t.Fatalf("seed lateFID: %v", err)
		}
		// Hold buf.inFlight artificially via ioMu.RLock? Better: directly verify concurrent storeUploadPart
		// with inFlight>0 + releaseUploadBuffer using a real concurrent goroutine holding ioMu.Lock briefly!
		gw.uploadsMu.Lock()
		lateBuf := gw.uploads[uploadKey{UploaderUID: u1.UID, FileID: lateFID}]
		gw.uploadsMu.Unlock()
		lateBuf.ioMu.Lock() // Force late storeUploadPart to block at buf.ioMu.RLock() after incrementing buf.inFlight++
		partDone := make(chan error, 1)
		go func() {
			partDone <- gw.storeUploadPart(bg, u1.UID, lateFID, 1, 2, bytes.Repeat([]byte{'M'}, 2048))
		}()
		// Wait until storeUploadPart has incremented buf.inFlight.
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			gw.uploadsMu.Lock()
			inf := lateBuf.inFlight
			gw.uploadsMu.Unlock()
			if inf > 0 {
				break
			}
			time.Sleep(time.Millisecond)
		}
		// Phase 2 calls releaseUploadBuffer while late duplicate storeUploadPart has inFlight == 1!
		gw.releaseUploadBuffer(u1.UID, lateFID)
		lateBuf.ioMu.Unlock() // Let late storeUploadPart succeed cleanly!
		if err := <-partDone; err != nil {
			t.Fatalf("late storeUploadPart failed: %v", err)
		}

		// Also verify readUploadedFileBytesOpts(deferCleanup=true) unwinding after releaseUploadBuffer!
		if err := gw.storeUploadPart(bg, u1.UID, thumbFID, 0, 1, makeStage1JPEG(t, 91)); err != nil {
			t.Fatalf("seed thumbFID: %v", err)
		}
		gw.uploadsMu.Lock()
		thumbBuf := gw.uploads[uploadKey{UploaderUID: u1.UID, FileID: thumbFID}]
		gw.uploadsMu.Unlock()
		thumbBuf.ioMu.Lock()
		readDone := make(chan error, 1)
		go func() {
			_, err := gw.readUploadedFileBytesOpts(u1.UID, &tg.InputFile{ID: thumbFID, Parts: 1, Name: "t.jpg"}, 2<<20, true)
			readDone <- err
		}()
		deadline = time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			gw.uploadsMu.Lock()
			c := thumbBuf.committing
			gw.uploadsMu.Unlock()
			if c > 0 {
				break
			}
			time.Sleep(time.Millisecond)
		}
		gw.releaseUploadBuffer(u1.UID, thumbFID)
		thumbBuf.ioMu.Unlock()
		if err := <-readDone; err != nil {
			t.Fatalf("readUploadedFileBytesOpts failed: %v", err)
		}

		gw.uploadsMu.Lock()
		remUploads := len(gw.uploads)
		remCount := gw.userUploadCount[u1.UID]
		remUserBytes := gw.userUploadBytes[u1.UID]
		gw.uploadsMu.Unlock()
		if remUploads != 0 || remCount != 0 || remUserBytes != 0 || gw.globalUploadBytes.Load() != 0 {
			t.Fatalf("Chal-B P1-1 LEAK after late part + thumb read: uploads=%d count=%d userBytes=%d globalBytes=%d",
				remUploads, remCount, remUserBytes, gw.globalUploadBytes.Load())
		}
	})
}

func TestStage1_Iter2_HandleUploadMedia_60sDirectRetry_CustomThumb(t *testing.T) {
	gw, memStore, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	bg := context.Background()

	var saveMediaCalls atomic.Int32
	hookStore := &stage1HookStore{
		Store: memStore,
		onSaveMedia: func(_ context.Context, _ *models.MediaFile) {
			saveMediaCalls.Add(1)
		},
	}
	gw.store = hookStore
	s1, u1 := signInTestSession(t, gw, 95001, "test01", "Test123456!")

	// Subtest A: Video (!isolateDirectThumb) — Call 1 attaches ThumbKey/PosterKey; Call 2 retry within 60s
	// preserves ThumbKey/PosterKey in mediaMetaCache (zero cache poisoning) AND userUploadCount == 0!
	t.Run("video_direct_thumb_60s_retry_preserves_mediaMetaCache", func(t *testing.T) {
		const vidFID int64 = 951001
		const thumbFID int64 = 951002
		vidMF := &models.MediaFile{
			FileID:      "mf_iter2_dt_vid",
			UploaderUID: u1.UID,
			Kind:        "video",
			MimeType:    "video/mp4",
			FileName:    "clip.mp4",
			StorageKey:  "mf_iter2_dt_vid.mp4",
			SizeBytes:   3 << 20,
			Width:       720,
			Height:      1280,
			DurationMS:  5000,
			CreatedAt:   time.Now(),
		}
		if err := memStore.SaveMediaFile(bg, vidMF); err != nil {
			t.Fatalf("SaveMediaFile vidMF: %v", err)
		}
		gw.RegisterDirectUploadMedia(u1.UID, vidFID, vidMF)
		if err := gw.storeUploadPart(bg, u1.UID, thumbFID, 0, 1, makeStage1JPEG(t, 121)); err != nil {
			t.Fatalf("storeUploadPart video thumb: %v", err)
		}

		docIn := &tg.InputMediaUploadedDocument{
			File:     &tg.InputFileBig{ID: vidFID, Parts: 6, Name: "clip.mp4"},
			MimeType: "video/mp4",
			Attributes: []tg.DocumentAttributeClass{
				&tg.DocumentAttributeVideo{Duration: 5, W: 720, H: 1280},
				&tg.DocumentAttributeFilename{FileName: "clip.mp4"},
			},
		}
		docIn.SetThumb(&tg.InputFile{ID: thumbFID, Parts: 1, Name: "thumb.jpg"})
		req := &tg.MessagesUploadMediaRequest{Peer: &tg.InputPeerSelf{}, Media: docIn}

		res1, err := callRPC(t, gw, s1, req)
		if err != nil {
			t.Fatalf("video handleUploadMedia #1: %v", err)
		}
		doc1 := res1.(*tg.MessageMediaDocument).Document.(*tg.Document)
		if len(doc1.Thumbs) == 0 {
			t.Fatalf("expected >=1 thumb on Call 1 video uploadMedia")
		}
		cached1, ok := gw.mediaMetaCache.Get(vidMF.FileID)
		if !ok || cached1.ThumbKey != vidMF.FileID+".thumb.jpg" || cached1.PosterKey != vidMF.FileID+".thumb.jpg" {
			t.Fatalf("unexpected mediaMetaCache after Call 1: ok=%v mf=%+v", ok, cached1)
		}
		gw.uploadsMu.Lock()
		cnt1 := gw.userUploadCount[u1.UID]
		gw.uploadsMu.Unlock()
		if cnt1 != 0 {
			t.Fatalf("expected userUploadCount=0 after Call 1, got %d", cnt1)
		}

		// Call 2 retry within 60s (thumb upload buffer already released on Call 1!)
		res2, err := callRPC(t, gw, s1, req)
		if err != nil {
			t.Fatalf("video handleUploadMedia #2 retry: %v", err)
		}
		doc2 := res2.(*tg.MessageMediaDocument).Document.(*tg.Document)
		if len(doc2.Thumbs) == 0 {
			t.Fatalf("Chal-B P1-2: Call 2 retry lost video thumbs")
		}
		cached2, ok := gw.mediaMetaCache.Get(vidMF.FileID)
		if !ok || cached2.ThumbKey != vidMF.FileID+".thumb.jpg" || cached2.PosterKey != vidMF.FileID+".thumb.jpg" {
			t.Fatalf("Chal-B P1-2 CACHE POISONING: Call 2 retry overwrote mediaMetaCache: ok=%v ThumbKey=%q PosterKey=%q",
				ok, cached2.ThumbKey, cached2.PosterKey)
		}
		gw.uploadsMu.Lock()
		cnt2 := gw.userUploadCount[u1.UID]
		gw.uploadsMu.Unlock()
		if cnt2 != 0 {
			t.Fatalf("expected userUploadCount=0 after Call 2, got %d", cnt2)
		}
	})

	// Subtest B: File & Sticker (isolateDirectThumb) — Call 1 attaches thumb & releases thumb buffer (userUploadCount==0);
	// Call 2 retry within 60s returns the EXACT SAME MediaFile with 1 thumb intact & zero duplicate DB rows!
	t.Run("isolateDirectThumb_file_and_sticker_60s_retry_idempotent_with_thumb", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			docFID   int64
			thumbFID int64
			fileID   string
			mime     string
			fileName string
			attrs    []tg.DocumentAttributeClass
		}{
			{
				name:     "file",
				docFID:   952001,
				thumbFID: 952002,
				fileID:   "mf_iter2_iso_file",
				mime:     "application/pdf",
				fileName: "report.pdf",
				attrs:    []tg.DocumentAttributeClass{&tg.DocumentAttributeFilename{FileName: "report.pdf"}},
			},
			{
				name:     "sticker",
				docFID:   952011,
				thumbFID: 952012,
				fileID:   "mf_iter2_iso_sticker",
				mime:     "image/webp",
				fileName: "st.webp",
				attrs: []tg.DocumentAttributeClass{
					&tg.DocumentAttributeSticker{Alt: "😀", Stickerset: &tg.InputStickerSetEmpty{}},
					&tg.DocumentAttributeFilename{FileName: "st.webp"},
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				kind := tc.name
				baseMF := &models.MediaFile{
					FileID:      tc.fileID,
					UploaderUID: u1.UID,
					Kind:        kind,
					MimeType:    tc.mime,
					FileName:    tc.fileName,
					StorageKey:  tc.fileID + ".bin",
					SizeBytes:   256 << 10,
					Width:       512,
					Height:      512,
					CreatedAt:   time.Now(),
				}
				if err := memStore.SaveMediaFile(bg, baseMF); err != nil {
					t.Fatalf("SaveMediaFile %s: %v", tc.name, err)
				}
				gw.RegisterDirectUploadMedia(u1.UID, tc.docFID, baseMF)
				if err := gw.storeUploadPart(bg, u1.UID, tc.thumbFID, 0, 1, makeStage1JPEG(t, 133)); err != nil {
					t.Fatalf("storeUploadPart thumb %s: %v", tc.name, err)
				}

				docIn := &tg.InputMediaUploadedDocument{
					File:       &tg.InputFileBig{ID: tc.docFID, Parts: 1, Name: tc.fileName},
					MimeType:   tc.mime,
					Attributes: tc.attrs,
				}
				docIn.SetThumb(&tg.InputFile{ID: tc.thumbFID, Parts: 1, Name: "t.jpg"})
				req := &tg.MessagesUploadMediaRequest{Peer: &tg.InputPeerSelf{}, Media: docIn}

				savesBefore := saveMediaCalls.Load()
				res1, err := callRPC(t, gw, s1, req)
				if err != nil {
					t.Fatalf("%s handleUploadMedia #1: %v", tc.name, err)
				}
				doc1 := res1.(*tg.MessageMediaDocument).Document.(*tg.Document)
				if len(doc1.Thumbs) != 1 {
					t.Fatalf("%s Call 1 expected 1 thumb, got %d", tc.name, len(doc1.Thumbs))
				}
				savesAfter1 := saveMediaCalls.Load()
				if savesAfter1 != savesBefore+1 {
					t.Fatalf("%s expected exactly 1 SaveMediaFile for isolated clone, got %d", tc.name, savesAfter1-savesBefore)
				}
				gw.uploadsMu.Lock()
				cnt1 := gw.userUploadCount[u1.UID]
				gw.uploadsMu.Unlock()
				if cnt1 != 0 {
					t.Fatalf("%s Call 1 expected userUploadCount=0, got %d", tc.name, cnt1)
				}

				// Call 2 retry within 60s -> MUST return exact SAME MediaFile (doc2.ID == doc1.ID), 1 thumb intact,
				// 0 duplicate SaveMediaFile calls, and userUploadCount == 0!
				res2, err := callRPC(t, gw, s1, req)
				if err != nil {
					t.Fatalf("%s handleUploadMedia #2 retry: %v", tc.name, err)
				}
				doc2 := res2.(*tg.MessageMediaDocument).Document.(*tg.Document)
				if len(doc2.Thumbs) != 1 {
					t.Fatalf("Chal-B P1-2 (%s): Call 2 retry lost thumbnail! got %d thumbs (want 1)", tc.name, len(doc2.Thumbs))
				}
				if doc2.ID != doc1.ID {
					t.Fatalf("Chal-B P1-2 (%s): Call 2 retry did not reuse isolated MediaFile (doc1.ID=%d doc2.ID=%d)", tc.name, doc1.ID, doc2.ID)
				}
				if savesAfter2 := saveMediaCalls.Load(); savesAfter2 != savesAfter1 {
					t.Fatalf("Chal-B P1-2 (%s): Call 2 retry created duplicate DB MediaFile row (%d -> %d)", tc.name, savesAfter1, savesAfter2)
				}
				gw.uploadsMu.Lock()
				cnt2 := gw.userUploadCount[u1.UID]
				gw.uploadsMu.Unlock()
				if cnt2 != 0 {
					t.Fatalf("%s Call 2 expected userUploadCount=0, got %d", tc.name, cnt2)
				}
			})
		}
	})
}

func TestStage1_Iter2_IsDirectUploadCompatible_GifTightening(t *testing.T) {
	cases := []struct {
		kind string
		mime string
		want bool
	}{
		{"gif", "image/jpeg", false},
		{"gif", "application/octet-stream", false},
		{"gif", "image/png", false},
		{"gif", "", false},
		{"gif", "image/gif", true},
		{"gif", "video/mp4", true},
		{"gif", "video/quicktime", true},
		{"gif", "video/webm", true},
		{"video", "video/mp4", true},
		{"video", "video/quicktime", true},
		{"video", "video/webm", true},
		{"video", "image/jpeg", false},
		{"image", "image/gif", true},
		{"image", "image/jpeg", false},
		{"file", "application/octet-stream", false},
	}
	for _, tc := range cases {
		got := isDirectUploadCompatible(&models.MediaFile{Kind: tc.kind, MimeType: tc.mime}, "gif", tc.mime)
		if got != tc.want {
			t.Fatalf("Chal-B P2-1: isDirectUploadCompatible(kind=%q, mime=%q, target=gif) = %v, want %v",
				tc.kind, tc.mime, got, tc.want)
		}
	}
}

func wrapInvokeWithMessagesRange(minID, maxID int, inner []byte) []byte {
	b := &bin.Buffer{}
	b.PutID(tg.InvokeWithMessagesRangeRequestTypeID)
	mr := tg.MessageRange{MinID: minID, MaxID: maxID}
	_ = mr.Encode(b)
	b.Put(inner)
	return b.Copy()
}

func wrapInvokeWithTakeout(takeoutID int64, inner []byte) []byte {
	b := &bin.Buffer{}
	b.PutID(tg.InvokeWithTakeoutRequestTypeID)
	b.PutLong(takeoutID)
	b.Put(inner)
	return b.Copy()
}

func makePrefixedZeroGzipPayload(t *testing.T, typeID uint32, uncompressedSize int) []byte {
	t.Helper()
	raw := make([]byte, uncompressedSize)
	hdr := &bin.Buffer{}
	hdr.PutID(typeID)
	copy(raw, hdr.Buf)
	return wrapGzipPacked(t, raw)
}

func TestStage1_Iter3_AntiDDoS_AsyncGzipBomb_DepthBomb_And_ContainerTOCTOU(t *testing.T) {
	// 1. Exact wrapper peek depth parity with maxEnvelopeRecursionDepth (6) across all 3 peek functions
	t.Run("peek_depth_parity_exact_6_vs_7", func(t *testing.T) {
		sendMM := encodeTL(t, &tg.MessagesSendMultiMediaRequest{
			Peer: &tg.InputPeerSelf{},
			MultiMedia: []tg.InputSingleMedia{{
				Media:    &tg.InputMediaUploadedPhoto{File: &tg.InputFile{ID: 1, Parts: 1, Name: "a.jpg"}},
				RandomID: 101,
			}},
		})
		wrapLayers := func(n int, inner []byte) []byte {
			cur := inner
			for i := 0; i < n; i++ {
				cur = wrapInvokeWithLayer(236, cur)
			}
			return cur
		}
		if !isAsyncMediaSendPayload(wrapLayers(maxEnvelopeRecursionDepth, sendMM)) {
			t.Fatalf("Iter3 P1-1: %d wrapper layers around SendMultiMedia must return true", maxEnvelopeRecursionDepth)
		}
		if isAsyncMediaSendPayload(wrapLayers(maxEnvelopeRecursionDepth+1, sendMM)) {
			t.Fatalf("Iter3 P1-1: %d wrapper layers (> maxEnvelopeRecursionDepth) around SendMultiMedia must return false", maxEnvelopeRecursionDepth+1)
		}

		tracker := newConnRPCTracker()
		finishDep := tracker.begin(7001)
		defer finishDep()
		pingRaw := encodeTL(t, &mt.PingRequest{PingID: 1})
		if !hasInFlightInvokeAfterDep(wrapInvokeAfterMsg(7001, wrapLayers(maxEnvelopeRecursionDepth-1, pingRaw)), 7002, tracker) {
			t.Fatalf("Iter3 P1-1: total %d wrappers (InvokeAfterMsg + %d layers) must return true", maxEnvelopeRecursionDepth, maxEnvelopeRecursionDepth-1)
		}
		if hasInFlightInvokeAfterDep(wrapInvokeAfterMsg(7001, wrapLayers(maxEnvelopeRecursionDepth, pingRaw)), 7002, tracker) {
			t.Fatalf("Iter3 P1-1: total %d wrappers (InvokeAfterMsg + %d layers) must return false", maxEnvelopeRecursionDepth+1, maxEnvelopeRecursionDepth)
		}

		plainCont := encodeTL(t, &proto.MessageContainer{})
		wrapGz := func(n int, inner []byte) []byte {
			cur := inner
			for i := 0; i < n; i++ {
				cur = wrapGzipPacked(t, cur)
			}
			return cur
		}
		if !isMessageContainerPayload(wrapGz(maxEnvelopeRecursionDepth, plainCont)) {
			t.Fatalf("Iter3 P1-1: %d GzipPacked layers around MessageContainer must return true", maxEnvelopeRecursionDepth)
		}
		if isMessageContainerPayload(wrapGz(maxEnvelopeRecursionDepth+1, plainCont)) {
			t.Fatalf("Iter3 P1-1: %d GzipPacked layers around MessageContainer must return false", maxEnvelopeRecursionDepth+1)
		}
	})

	gw, memStore, _, _, host, port, cleanup := newTestGateway(t)
	defer cleanup()
	bg := context.Background()
	hookStore := &stage1HookStore{Store: memStore}
	gw.store = hookStore
	u1, err := memStore.GetUserByUsernameOrPhone(bg, "test01")
	if err != nil || u1 == nil {
		t.Fatalf("get test01: %v", err)
	}

	waitDisconnect := func(t *testing.T, label string, w *stage1WireClient) {
		t.Helper()
		select {
		case <-w.done:
		case <-time.After(5 * time.Second):
			t.Fatalf("Iter3 P1-1 (%s): expected TCP disconnect on errEnvelopeLimitExceeded, but connection stayed open!", label)
		}
	}

	// 2. Live wire GzipPacked(13 MiB prefixed with MessagesSendMultiMediaRequestTypeID) -> MUST disconnect TCP!
	t.Run("live_wire_async_13MiB_gzip_bomb_SendMultiMedia_disconnects", func(t *testing.T) {
		bomb := makePrefixedZeroGzipPayload(t, tg.MessagesSendMultiMediaRequestTypeID, 13<<20)
		if !isAsyncMediaSendPayload(bomb) {
			t.Fatalf("expected 13 MiB SendMultiMedia gzip bomb to route via async sendMediaPool")
		}
		wire := newStage1WireClient(t, gw, host, port, u1.UID, 96001)
		defer wire.Close()
		if err := wire.sendRawPayload(wire.nextMsgID(), true, bomb); err != nil {
			t.Fatalf("send 13 MiB gzip bomb: %v", err)
		}
		waitDisconnect(t, "async 13MiB gzip bomb", wire)
	})

	// 3. Live wire 8x InvokeWithLayer(MessagesSendMultiMedia) & InvokeAfterMsg(m1, 8x InvokeWithLayer(Ping))
	//    & async MessageContainer child exceeding depth 6 -> ALL MUST disconnect TCP!
	t.Run("live_wire_depth_bombs_disconnect", func(t *testing.T) {
		wrap8 := func(inner []byte) []byte {
			cur := inner
			for i := 0; i < 8; i++ {
				cur = wrapInvokeWithLayer(236, cur)
			}
			return cur
		}

		// 3a: 8x InvokeWithLayer(MessagesSendMultiMedia)
		w1 := newStage1WireClient(t, gw, host, port, u1.UID, 96011)
		defer w1.Close()
		sendMM := encodeTL(t, &tg.MessagesSendMultiMediaRequest{Peer: &tg.InputPeerSelf{}})
		if err := w1.sendRawPayload(w1.nextMsgID(), true, wrap8(sendMM)); err != nil {
			t.Fatalf("send 8x layer SendMultiMedia: %v", err)
		}
		waitDisconnect(t, "8x InvokeWithLayer(SendMultiMedia)", w1)

		// 3b: InvokeAfterMsg(m1, 8x InvokeWithLayer(Ping)) while m1 is briefly in-flight
		const fid int64 = 961001
		if err := gw.storeUploadPart(bg, u1.UID, fid, 0, 1, makeStage1JPEG(t, 44)); err != nil {
			t.Fatalf("storeUploadPart: %v", err)
		}
		var onceDelay atomic.Int32
		hookStore.setOnSaveAudit(func(_ context.Context, _ *models.AuditMessage) {
			if onceDelay.Add(1) == 1 {
				time.Sleep(60 * time.Millisecond)
			}
		})
		defer hookStore.setOnSaveAudit(nil)

		w2 := newStage1WireClient(t, gw, host, port, u1.UID, 96012)
		defer w2.Close()
		m1Payload := encodeTL(t, &tg.MessagesSendMediaRequest{
			Peer:     &tg.InputPeerSelf{},
			Media:    &tg.InputMediaUploadedPhoto{File: &tg.InputFile{ID: fid, Parts: 1, Name: "d.jpg"}},
			RandomID: 962001,
		})
		m1ID, _, err := w2.sendAsyncRPC(m1Payload)
		if err != nil {
			t.Fatalf("send m1: %v", err)
		}
		ping8 := wrapInvokeAfterMsg(m1ID, wrap8(encodeTL(t, &mt.PingRequest{PingID: 969})))
		if err := w2.sendRawPayload(w2.nextMsgID(), true, ping8); err != nil {
			t.Fatalf("send InvokeAfterMsg(m1, 8x layer Ping): %v", err)
		}
		waitDisconnect(t, "InvokeAfterMsg(m1, 8x InvokeWithLayer(Ping))", w2)

		// 3c: Async container child with 6x InvokeWithLayer(SendMultiMedia) -> child.depth=1+6=7 > 6
		w3 := newStage1WireClient(t, gw, host, port, u1.UID, 96013)
		defer w3.Close()
		child6 := sendMM
		for i := 0; i < maxEnvelopeRecursionDepth; i++ {
			child6 = wrapInvokeWithLayer(236, child6)
		}
		cont := &proto.MessageContainer{
			Messages: []proto.Message{{
				ID:    w3.nextMsgID(),
				SeqNo: 1,
				Bytes: len(child6),
				Body:  child6,
			}},
		}
		if err := w3.sendRawPayload(w3.nextMsgID(), false, encodeTL(t, cont)); err != nil {
			t.Fatalf("send container with depth-7 async child: %v", err)
		}
		waitDisconnect(t, "async container depth-7 child", w3)
	})

	// 4. Single MessageContainer with 16 GzipPacked(2 MiB prefixed with MessagesSendMultiMediaRequestTypeID) children:
	//    - MUST abort with errEnvelopeLimitExceeded, call closeConn(), and keep cumulative decompressedBytes
	//      tightly bounded near 12 MiB (NOT 32 MiB!)
	//    - AND MUST disconnect live encrypted TCP wire!
	t.Run("container_16x_2MiB_gzip_toctou_bounded_near_12MiB_and_disconnects", func(t *testing.T) {
		childBomb := makePrefixedZeroGzipPayload(t, tg.MessagesSendMultiMediaRequestTypeID, 2<<20)
		msgs := make([]proto.Message, 16)
		for i := range msgs {
			msgs[i] = proto.Message{
				ID:    int64(963001 + i*4),
				SeqNo: i*2 + 1,
				Bytes: len(childBomb),
				Body:  childBomb,
			}
		}
		contRaw := encodeTL(t, &proto.MessageContainer{Messages: msgs})

		// 4a. Direct dispatchEnvelope verification measuring exact atomic decompressedBytes & closeConn() call
		s1, _ := signInTestSession(t, gw, 96021, "test01", "Test123456!")
		connCtx, cancelConn := context.WithCancel(bg)
		defer cancelConn()
		var closeCalled atomic.Bool
		pool := newConnSendMediaPool(sendMediaWorkerPoolSize, sendMediaQueueCapacity)
		tracker := newConnRPCTracker()
		decompressed := &atomic.Int64{}
		rc := &reqCtx{
			ctx:               connCtx,
			connCtx:           connCtx,
			closeConn:         func() { closeCalled.Store(true); cancelConn() },
			session:           s1,
			msgID:             963000,
			buf:               &bin.Buffer{Buf: append([]byte(nil), contRaw...)},
			sendMediaPool:     pool,
			rpcTracker:        tracker,
			decompressedBytes: decompressed,
		}
		_ = gw.dispatchEnvelope(rc)
		pool.closeAndWait()

		if !closeCalled.Load() {
			t.Fatalf("Iter3 P1-1: 16x 2MiB MessageContainer MUST invoke closeConn() on errEnvelopeLimitExceeded")
		}
		totalDecomp := decompressed.Load()
		const maxAllowedOvershoot = int64(sendMediaWorkerPoolSize) * (32 << 10)
		if totalDecomp <= maxFrameDecompressedBytes {
			t.Fatalf("expected cumulative decompressedBytes to cross %d to trigger abort, got %d", maxFrameDecompressedBytes, totalDecomp)
		}
		if totalDecomp > int64(maxFrameDecompressedBytes)+maxAllowedOvershoot {
			t.Fatalf("Iter3 P1-1 TOCTOU AMPLIFICATION: 16x 2MiB container decompressed %d bytes (> %d ceiling, cap=%d)",
				totalDecomp, int64(maxFrameDecompressedBytes)+maxAllowedOvershoot, maxFrameDecompressedBytes)
		}

		// 4b. Live encrypted TCP wire verification -> MUST disconnect TCP!
		w4 := newStage1WireClient(t, gw, host, port, u1.UID, 96022)
		defer w4.Close()
		if err := w4.sendRawPayload(w4.nextMsgID(), false, contRaw); err != nil {
			t.Fatalf("send 16x 2MiB container on live wire: %v", err)
		}
		waitDisconnect(t, "16x 2MiB gzip container TOCTOU", w4)
	})
}

func TestStage1_Iter3_DirectThumb_ConcurrentRetry_ZeroThumbLoss_ZeroCachePoison(t *testing.T) {
	gw, memStore, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	bg := context.Background()

	var saveMediaCalls atomic.Int32
	hookStore := &stage1HookStore{
		Store: memStore,
		onSaveMedia: func(_ context.Context, _ *models.MediaFile) {
			saveMediaCalls.Add(1)
		},
	}
	gw.store = hookStore
	s1, u1 := signInTestSession(t, gw, 97001, "test01", "Test123456!")

	invokeUploadMedia := func(ctx context.Context, req *tg.MessagesUploadMediaRequest) (bin.Encoder, error) {
		buf := &bin.Buffer{}
		if err := req.Encode(buf); err != nil {
			return nil, err
		}
		id, err := buf.PeekID()
		if err != nil {
			return nil, err
		}
		return gw.dispatchRPC(&reqCtx{
			ctx:     ctx,
			session: s1,
			msgID:   time.Now().UnixNano(),
			buf:     buf,
		}, id)
	}

	// 1. Direct video (!isolateDirectThumb) + custom MTProto Thumb:
	//    Reproduce BOTH concurrent overlap inside UpdateMediaFileMetadata AND stale peek parked in GetSystemKV
	//    while Call 1 finishes and deletes g.uploads[thumbFID] -> ZERO mediaMetaCache poisoning!
	t.Run("video_concurrent_retry_zero_cache_poison", func(t *testing.T) {
		for _, mode := range []string{"overlap_in_UpdateMediaFileMetadata", "overlap_in_GetSystemKV"} {
			t.Run(mode, func(t *testing.T) {
				var vidFID, thumbFID int64
				fileID := "mf_iter3_vid_" + mode
				if mode == "overlap_in_UpdateMediaFileMetadata" {
					vidFID, thumbFID = 971001, 971002
				} else {
					vidFID, thumbFID = 971011, 971012
				}
				vidMF := &models.MediaFile{
					FileID:      fileID,
					UploaderUID: u1.UID,
					Kind:        "video",
					MimeType:    "video/mp4",
					FileName:    "clip.mp4",
					StorageKey:  fileID + ".mp4",
					SizeBytes:   3 << 20,
					Width:       720,
					Height:      1280,
					DurationMS:  5000,
					CreatedAt:   time.Now(),
				}
				if err := memStore.SaveMediaFile(bg, vidMF); err != nil {
					t.Fatalf("SaveMediaFile vidMF: %v", err)
				}
				gw.RegisterDirectUploadMedia(u1.UID, vidFID, vidMF)
				if err := gw.storeUploadPart(bg, u1.UID, thumbFID, 0, 1, makeStage1JPEG(t, 141)); err != nil {
					t.Fatalf("storeUploadPart video thumb: %v", err)
				}

				makeReq := func() *tg.MessagesUploadMediaRequest {
					docIn := &tg.InputMediaUploadedDocument{
						File:     &tg.InputFileBig{ID: vidFID, Parts: 6, Name: "clip.mp4"},
						MimeType: "video/mp4",
						Attributes: []tg.DocumentAttributeClass{
							&tg.DocumentAttributeVideo{Duration: 5, W: 720, H: 1280},
							&tg.DocumentAttributeFilename{FileName: "clip.mp4"},
						},
					}
					docIn.SetThumb(&tg.InputFile{ID: thumbFID, Parts: 1, Name: "thumb.jpg"})
					return &tg.MessagesUploadMediaRequest{Peer: &tg.InputPeerSelf{}, Media: docIn}
				}

				type callRes struct {
					res bin.Encoder
					err error
				}
				ch1 := make(chan callRes, 1)
				ch2 := make(chan callRes, 1)

				if mode == "overlap_in_UpdateMediaFileMetadata" {
					call1Paused := make(chan struct{})
					releaseCall1 := make(chan struct{})
					var updCount atomic.Int32
					hookStore.setOnUpdateMediaMeta(func(_ context.Context, mf *models.MediaFile) {
						if mf.FileID == fileID && updCount.Add(1) == 1 {
							close(call1Paused)
							<-releaseCall1
						}
					})
					defer hookStore.setOnUpdateMediaMeta(nil)

					go func() {
						r, err := invokeUploadMedia(bg, makeReq())
						ch1 <- callRes{r, err}
					}()
					select {
					case <-call1Paused:
					case <-time.After(5 * time.Second):
						t.Fatalf("timeout waiting for Call 1 in UpdateMediaFileMetadata")
					}
					// Launch Call 2 while Call 1 holds directThumbInFlight inside UpdateMediaFileMetadata!
					go func() {
						r, err := invokeUploadMedia(bg, makeReq())
						ch2 <- callRes{r, err}
					}()
					time.Sleep(30 * time.Millisecond)
					close(releaseCall1)
				} else {
					// Exact Challenger B race: Call 2 parks in GetSystemKV AFTER peeking stale empty ThumbKey/PosterKey;
					// Call 1 runs to FULL COMPLETION (deleting g.uploads[thumbFID]); THEN Call 2 resumes!
					call2Parked := make(chan struct{})
					releaseCall2 := make(chan struct{})
					var kvHits atomic.Int32
					ttlKey := "ttl_media_file:" + fileID
					hookStore.setOnGetSystemKV(func(_ context.Context, key string) {
						if key == ttlKey && kvHits.Add(1) == 1 {
							close(call2Parked)
							<-releaseCall2
						}
					})
					defer hookStore.setOnGetSystemKV(nil)

					go func() {
						r, err := invokeUploadMedia(bg, makeReq())
						ch2 <- callRes{r, err}
					}()
					select {
					case <-call2Parked:
					case <-time.After(5 * time.Second):
						t.Fatalf("timeout waiting for Call 2 in GetSystemKV")
					}
					// Run Call 1 completely while Call 2 is parked with stale directMF!
					r1, err1 := invokeUploadMedia(bg, makeReq())
					ch1 <- callRes{r1, err1}
					close(releaseCall2)
				}

				r1 := <-ch1
				r2 := <-ch2
				if r1.err != nil {
					t.Fatalf("Call 1 failed: %v", r1.err)
				}
				if r2.err != nil {
					t.Fatalf("Call 2 failed: %v", r2.err)
				}
				doc1 := r1.res.(*tg.MessageMediaDocument).Document.(*tg.Document)
				doc2 := r2.res.(*tg.MessageMediaDocument).Document.(*tg.Document)
				if len(doc1.Thumbs) == 0 || len(doc2.Thumbs) == 0 {
					t.Fatalf("Iter3 P1-2 (%s): expected thumbs on both calls (doc1=%d doc2=%d)", mode, len(doc1.Thumbs), len(doc2.Thumbs))
				}
				cached, ok := gw.mediaMetaCache.Get(fileID)
				if !ok || cached.ThumbKey != fileID+".thumb.jpg" || cached.PosterKey != fileID+".thumb.jpg" {
					t.Fatalf("Iter3 P1-2 (%s) CACHE POISONED: ok=%v ThumbKey=%q PosterKey=%q", mode, ok, cached.ThumbKey, cached.PosterKey)
				}
				gw.uploadsMu.Lock()
				cnt := gw.userUploadCount[u1.UID]
				gw.uploadsMu.Unlock()
				if cnt != 0 {
					t.Fatalf("Iter3 P1-2 (%s): expected userUploadCount=0, got %d", mode, cnt)
				}
			})
		}
	})

	// 2. Direct file & sticker (isolateDirectThumb) + custom MTProto Thumb:
	//    Concurrent overlapping retries MUST return exact same doc.ID with 1 thumb intact,
	//    dbSaves == 1 (0 duplicate orphan rows), and userUploadCount == 0!
	t.Run("isolateDirectThumb_file_and_sticker_concurrent_retry_exact_same_doc", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			docFID   int64
			thumbFID int64
			fileID   string
			mime     string
			fileName string
			attrs    []tg.DocumentAttributeClass
		}{
			{
				name:     "file",
				docFID:   972001,
				thumbFID: 972002,
				fileID:   "mf_iter3_iso_file",
				mime:     "application/pdf",
				fileName: "contract.pdf",
				attrs:    []tg.DocumentAttributeClass{&tg.DocumentAttributeFilename{FileName: "contract.pdf"}},
			},
			{
				name:     "sticker",
				docFID:   972011,
				thumbFID: 972012,
				fileID:   "mf_iter3_iso_sticker",
				mime:     "image/webp",
				fileName: "pack.webp",
				attrs: []tg.DocumentAttributeClass{
					&tg.DocumentAttributeSticker{Alt: "🔥", Stickerset: &tg.InputStickerSetEmpty{}},
					&tg.DocumentAttributeFilename{FileName: "pack.webp"},
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				baseMF := &models.MediaFile{
					FileID:      tc.fileID,
					UploaderUID: u1.UID,
					Kind:        tc.name,
					MimeType:    tc.mime,
					FileName:    tc.fileName,
					StorageKey:  tc.fileID + ".bin",
					SizeBytes:   256 << 10,
					Width:       512,
					Height:      512,
					CreatedAt:   time.Now(),
				}
				if err := memStore.SaveMediaFile(bg, baseMF); err != nil {
					t.Fatalf("SaveMediaFile %s: %v", tc.name, err)
				}
				gw.RegisterDirectUploadMedia(u1.UID, tc.docFID, baseMF)
				if err := gw.storeUploadPart(bg, u1.UID, tc.thumbFID, 0, 1, makeStage1JPEG(t, 155)); err != nil {
					t.Fatalf("storeUploadPart thumb %s: %v", tc.name, err)
				}

				makeReq := func() *tg.MessagesUploadMediaRequest {
					docIn := &tg.InputMediaUploadedDocument{
						File:       &tg.InputFileBig{ID: tc.docFID, Parts: 1, Name: tc.fileName},
						MimeType:   tc.mime,
						Attributes: tc.attrs,
					}
					docIn.SetThumb(&tg.InputFile{ID: tc.thumbFID, Parts: 1, Name: "t.jpg"})
					return &tg.MessagesUploadMediaRequest{Peer: &tg.InputPeerSelf{}, Media: docIn}
				}

				call1Paused := make(chan struct{})
				releaseCall1 := make(chan struct{})
				var updCount atomic.Int32
				hookStore.setOnUpdateMediaMeta(func(_ context.Context, _ *models.MediaFile) {
					if updCount.Add(1) == 1 {
						close(call1Paused)
						<-releaseCall1
					}
				})
				defer hookStore.setOnUpdateMediaMeta(nil)

				savesBefore := saveMediaCalls.Load()
				type callRes struct {
					res bin.Encoder
					err error
				}
				ch1 := make(chan callRes, 1)
				ch2 := make(chan callRes, 1)

				go func() {
					r, err := invokeUploadMedia(bg, makeReq())
					ch1 <- callRes{r, err}
				}()
				select {
				case <-call1Paused:
				case <-time.After(5 * time.Second):
					t.Fatalf("%s: timeout waiting for Call 1 in UpdateMediaFileMetadata", tc.name)
				}
				// Launch Call 2 while Call 1 is paused mid-UpdateMediaFileMetadata!
				go func() {
					r, err := invokeUploadMedia(bg, makeReq())
					ch2 <- callRes{r, err}
				}()
				time.Sleep(30 * time.Millisecond)
				close(releaseCall1)

				r1 := <-ch1
				r2 := <-ch2
				if r1.err != nil {
					t.Fatalf("%s Call 1 failed: %v", tc.name, r1.err)
				}
				if r2.err != nil {
					t.Fatalf("%s Call 2 failed: %v", tc.name, r2.err)
				}
				doc1 := r1.res.(*tg.MessageMediaDocument).Document.(*tg.Document)
				doc2 := r2.res.(*tg.MessageMediaDocument).Document.(*tg.Document)
				dbSaves := saveMediaCalls.Load() - savesBefore
				if doc1.ID != doc2.ID {
					t.Fatalf("Iter3 P1-2 (%s): concurrent retries diverged! doc1.ID=%d doc2.ID=%d", tc.name, doc1.ID, doc2.ID)
				}
				if len(doc1.Thumbs) != 1 || len(doc2.Thumbs) != 1 {
					t.Fatalf("Iter3 P1-2 (%s): thumb loss! doc1.Thumbs=%d doc2.Thumbs=%d (want 1, 1)", tc.name, len(doc1.Thumbs), len(doc2.Thumbs))
				}
				if dbSaves != 1 {
					t.Fatalf("Iter3 P1-2 (%s): duplicate DB SaveMediaFile! dbSaves=%d (want 1)", tc.name, dbSaves)
				}
				gw.uploadsMu.Lock()
				cnt := gw.userUploadCount[u1.UID]
				gw.uploadsMu.Unlock()
				if cnt != 0 {
					t.Fatalf("Iter3 P1-2 (%s): expected userUploadCount=0, got %d", tc.name, cnt)
				}
			})
		}
	})

	// 3. View-once (skipDedup == true) stays 100% outside directThumbInFlight & IsolatedByThumb,
	//    and canceling a waiting caller cleanly exits with errRequestCanceled and zero flight leaks!
	t.Run("view_once_isolated_and_waiter_ctx_cancel_clean", func(t *testing.T) {
		const voFID int64 = 973001
		const voThumbFID int64 = 973002
		voMF := &models.MediaFile{
			FileID:      "mf_iter3_vo_file",
			UploaderUID: u1.UID,
			Kind:        "file",
			MimeType:    "application/pdf",
			FileName:    "secret.pdf",
			StorageKey:  "mf_iter3_vo_file.bin",
			SizeBytes:   64 << 10,
			CreatedAt:   time.Now(),
		}
		if err := memStore.SaveMediaFile(bg, voMF); err != nil {
			t.Fatalf("SaveMediaFile voMF: %v", err)
		}
		gw.RegisterDirectUploadMedia(u1.UID, voFID, voMF)
		if err := gw.storeUploadPart(bg, u1.UID, voThumbFID, 0, 1, makeStage1JPEG(t, 166)); err != nil {
			t.Fatalf("storeUploadPart voThumb: %v", err)
		}

		// Hold directThumbInFlight for (u1.UID, voFID) to prove:
		// (a) a view-once (skipDedup=true) call does NOT block on directThumbInFlight and does NOT populate IsolatedByThumb;
		// (b) a normal waiter whose ctx is canceled immediately returns errRequestCanceled!
		releaseHold, waited, err := gw.acquireDirectThumbFlight(bg, uploadKey{UploaderUID: u1.UID, FileID: voFID})
		if err != nil || waited {
			t.Fatalf("acquireDirectThumbFlight holder: waited=%v err=%v", waited, err)
		}

		voDoc := &tg.InputMediaUploadedDocument{
			File:       &tg.InputFileBig{ID: voFID, Parts: 1, Name: "secret.pdf"},
			MimeType:   "application/pdf",
			Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeFilename{FileName: "secret.pdf"}},
		}
		voDoc.SetThumb(&tg.InputFile{ID: voThumbFID, Parts: 1, Name: "t.jpg"})
		voDoc.SetTTLSeconds(15)
		voDone := make(chan error, 1)
		go func() {
			_, err := invokeUploadMedia(bg, &tg.MessagesUploadMediaRequest{Peer: &tg.InputPeerSelf{}, Media: voDoc})
			voDone <- err
		}()
		select {
		case err := <-voDone:
			if err != nil {
				t.Fatalf("view-once uploadMedia failed: %v", err)
			}
		case <-time.After(3 * time.Second):
			releaseHold()
			t.Fatalf("Iter3 P1-2: view-once (skipDedup=true) unexpectedly blocked on directThumbInFlight!")
		}

		cancelCtx, cancelWaiter := context.WithCancel(bg)
		waitErrCh := make(chan error, 1)
		go func() {
			_, _, err := gw.acquireDirectThumbFlight(cancelCtx, uploadKey{UploaderUID: u1.UID, FileID: voFID})
			waitErrCh <- err
		}()
		time.Sleep(20 * time.Millisecond)
		cancelWaiter()
		select {
		case err := <-waitErrCh:
			if !errors.Is(err, errRequestCanceled) {
				t.Fatalf("expected errRequestCanceled on canceled waiter, got %v", err)
			}
		case <-time.After(3 * time.Second):
			releaseHold()
			t.Fatalf("canceled directThumbInFlight waiter did not exit promptly")
		}
		releaseHold()

		gw.ossBackedMu.Lock()
		inFlightLen := len(gw.directThumbInFlight)
		stub := gw.ossBackedUploads[uploadKey{UploaderUID: u1.UID, FileID: voFID}]
		gw.ossBackedMu.Unlock()
		if inFlightLen != 0 {
			t.Fatalf("expected directThumbInFlight map empty after release, got %d", inFlightLen)
		}
		if stub.MediaFile == nil || stub.MediaFile.ThumbKey != "" || len(stub.IsolatedByThumb) != 0 {
			t.Fatalf("view-once (skipDedup=true) must NOT pollute stub ThumbKey or IsolatedByThumb: %+v", stub)
		}
	})
}

func TestStage1_Iter3_InvokeWithMessagesRange_Takeout_And_ContainerConnCtx(t *testing.T) {
	// 1. Unit checks for InvokeWithMessagesRange & InvokeWithTakeout in peek switches
	t.Run("peek_InvokeWithMessagesRange_and_InvokeWithTakeout", func(t *testing.T) {
		sendMedia := encodeTL(t, &tg.MessagesSendMediaRequest{
			Peer:     &tg.InputPeerSelf{},
			Media:    &tg.InputMediaUploadedPhoto{File: &tg.InputFile{ID: 1, Parts: 1, Name: "p.jpg"}},
			RandomID: 1,
		})
		sendMM := encodeTL(t, &tg.MessagesSendMultiMediaRequest{Peer: &tg.InputPeerSelf{}})
		legacyUpload := encodeLegacyUploadMedia(t, &tg.InputPeerSelf{}, &tg.InputMediaUploadedPhoto{
			File: &tg.InputFile{ID: 2, Parts: 1, Name: "l.jpg"},
		})
		sendMsg := encodeTL(t, &tg.MessagesSendMessageRequest{Peer: &tg.InputPeerSelf{}, Message: "hi", RandomID: 2})
		contWithMedia := encodeTL(t, &proto.MessageContainer{
			Messages: []proto.Message{{ID: 8801, SeqNo: 1, Bytes: len(sendMedia), Body: sendMedia}},
		})

		if !isAsyncMediaSendPayload(wrapInvokeWithMessagesRange(1, 100, sendMedia)) {
			t.Fatalf("Iter3 P2-1: InvokeWithMessagesRange(SendMedia) must return true")
		}
		if !isAsyncMediaSendPayload(wrapInvokeWithTakeout(555, sendMM)) {
			t.Fatalf("Iter3 P2-1: InvokeWithTakeout(SendMultiMedia) must return true")
		}
		if !isAsyncMediaSendPayload(wrapInvokeWithTakeout(555, wrapInvokeWithMessagesRange(1, 50, legacyUpload))) {
			t.Fatalf("Iter3 P2-1: InvokeWithTakeout(InvokeWithMessagesRange(0x519bc2b1)) must return true")
		}
		if isAsyncMediaSendPayload(wrapInvokeWithMessagesRange(1, 100, sendMsg)) {
			t.Fatalf("InvokeWithMessagesRange(SendMessage) must return false")
		}
		// Depth parity: 6x InvokeWithTakeout(SendMedia) == true, 7x == false
		six := sendMedia
		for i := 0; i < maxEnvelopeRecursionDepth; i++ {
			six = wrapInvokeWithTakeout(int64(i+1), six)
		}
		if !isAsyncMediaSendPayload(six) {
			t.Fatalf("6x InvokeWithTakeout(SendMedia) must return true")
		}
		if isAsyncMediaSendPayload(wrapInvokeWithTakeout(99, six)) {
			t.Fatalf("7x InvokeWithTakeout(SendMedia) must return false")
		}

		tracker := newConnRPCTracker()
		finishDep := tracker.begin(8800)
		defer finishDep()
		if !hasInFlightInvokeAfterDep(wrapInvokeWithMessagesRange(1, 100, wrapInvokeAfterMsg(8800, sendMsg)), 8802, tracker) {
			t.Fatalf("Iter3 P2-1: InvokeWithMessagesRange(InvokeAfterMsg(active, SendMessage)) must return true")
		}
		if !hasInFlightInvokeAfterDep(wrapInvokeWithTakeout(555, wrapInvokeAfterMsg(8800, sendMsg)), 8803, tracker) {
			t.Fatalf("Iter3 P2-1: InvokeWithTakeout(InvokeAfterMsg(active, SendMessage)) must return true")
		}
		if hasInFlightInvokeAfterDep(wrapInvokeAfterMsg(8800, wrapInvokeWithMessagesRange(1, 100, contWithMedia)), 8804, tracker) {
			t.Fatalf("Iter3 P2-1: InvokeAfterMsg(active, InvokeWithMessagesRange(MessageContainer)) must return false")
		}
		if hasInFlightInvokeAfterDep(wrapInvokeAfterMsg(8800, wrapInvokeWithTakeout(555, contWithMedia)), 8805, tracker) {
			t.Fatalf("Iter3 P2-1: InvokeAfterMsg(active, InvokeWithTakeout(MessageContainer)) must return false")
		}
	})

	gw, memStore, _, _, host, port, cleanup := newTestGateway(t)
	defer cleanup()
	bg := context.Background()
	hookStore := &stage1HookStore{Store: memStore}
	gw.store = hookStore
	u1, err := memStore.GetUserByUsernameOrPhone(bg, "test01")
	if err != nil || u1 == nil {
		t.Fatalf("get test01: %v", err)
	}

	// 2. Live wire InvokeAfterMsg(m1, InvokeWithMessagesRange(range, MessageContainer([sendMedia]))):
	//    Child sendMedia MUST succeed cleanly (zero silent cancel by outer sendCancel) in strict order after m1!
	t.Run("live_wire_InvokeAfterMsg_InvokeWithMessagesRange_MessageContainer_sendMedia", func(t *testing.T) {
		const fid1, fid2 int64 = 981001, 981002
		if err := gw.storeUploadPart(bg, u1.UID, fid1, 0, 1, makeStage1JPEG(t, 171)); err != nil {
			t.Fatalf("storeUploadPart fid1: %v", err)
		}
		if err := gw.storeUploadPart(bg, u1.UID, fid2, 0, 1, makeStage1JPEG(t, 172)); err != nil {
			t.Fatalf("storeUploadPart fid2: %v", err)
		}

		var auditN atomic.Int32
		hookStore.setOnSaveAudit(func(_ context.Context, _ *models.AuditMessage) {
			if auditN.Add(1) == 1 {
				time.Sleep(120 * time.Millisecond)
			}
		})
		defer hookStore.setOnSaveAudit(nil)

		wire := newStage1WireClient(t, gw, host, port, u1.UID, 98001)
		defer wire.Close()

		m1Payload := encodeTL(t, &tg.MessagesSendMediaRequest{
			Peer:     &tg.InputPeerSelf{},
			Media:    &tg.InputMediaUploadedPhoto{File: &tg.InputFile{ID: fid1, Parts: 1, Name: "first.jpg"}},
			Message:  "iter3-first",
			RandomID: 982001,
		})
		m1ID, m1Ch, err := wire.sendAsyncRPC(m1Payload)
		if err != nil {
			t.Fatalf("send m1: %v", err)
		}

		childID := wire.nextMsgID()
		childCh := make(chan []byte, 1)
		wire.resMu.Lock()
		wire.waiters[childID] = childCh
		wire.resMu.Unlock()

		childBody := encodeTL(t, &tg.MessagesSendMediaRequest{
			Peer:     &tg.InputPeerSelf{},
			Media:    &tg.InputMediaUploadedPhoto{File: &tg.InputFile{ID: fid2, Parts: 1, Name: "second.jpg"}},
			Message:  "iter3-container-child",
			RandomID: 982002,
		})
		contBytes := encodeTL(t, &proto.MessageContainer{
			Messages: []proto.Message{{
				ID:    childID,
				SeqNo: 3,
				Bytes: len(childBody),
				Body:  childBody,
			}},
		})
		wrapped := wrapInvokeAfterMsg(m1ID, wrapInvokeWithMessagesRange(1, 500, contBytes))
		if err := wire.sendRawPayload(wire.nextMsgID(), false, wrapped); err != nil {
			t.Fatalf("send InvokeAfterMsg(InvokeWithMessagesRange(MessageContainer)): %v", err)
		}

		extractMsgID := func(label string, ch <-chan []byte) int {
			select {
			case raw := <-ch:
				b, rpcErr := decodeStage1RPCResult(raw)
				if rpcErr != nil {
					t.Fatalf("%s RPC error %d %s", label, rpcErr.ErrorCode, rpcErr.ErrorMessage)
				}
				u, err := tg.DecodeUpdates(b)
				if err != nil {
					t.Fatalf("decode %s: %v", label, err)
				}
				for _, upd := range u.(*tg.Updates).Updates {
					if nm, ok := upd.(*tg.UpdateNewMessage); ok {
						return nm.Message.(*tg.Message).ID
					}
				}
				t.Fatalf("%s missing UpdateNewMessage", label)
				return 0
			case <-time.After(5 * time.Second):
				t.Fatalf("Iter3 P2-1 (%s): timed out waiting for reply (silently canceled?)", label)
				return 0
			}
		}

		id1 := extractMsgID("m1", m1Ch)
		id2 := extractMsgID("container child sendMedia", childCh)
		if id2 != id1+1 {
			t.Fatalf("Iter3 P2-1: expected container child sendMedia strictly after m1 (id1=%d id2=%d)", id1, id2)
		}
	})

	// 3. Direct dispatchEnvelope test proving async MessageContainer children derive context from r.connCtx,
	//    so canceling the outer per-RPC r.ctx immediately after dispatchEnvelope returns NEVER cancels the child!
	t.Run("container_async_child_uses_connCtx_survives_outer_sendCancel", func(t *testing.T) {
		const fid3 int64 = 981003
		if err := gw.storeUploadPart(bg, u1.UID, fid3, 0, 1, makeStage1JPEG(t, 173)); err != nil {
			t.Fatalf("storeUploadPart fid3: %v", err)
		}
		s2, _ := signInTestSession(t, gw, 98002, "test01", "Test123456!")
		var savedTarget atomic.Bool
		hookStore.setOnSaveAudit(func(_ context.Context, msg *models.AuditMessage) {
			if bytes.Contains([]byte(msg.PayloadJSON), []byte("iter3-connctx-child")) {
				savedTarget.Store(true)
			}
		})
		hookStore.setOnSaveMedia(func(_ context.Context, _ *models.MediaFile) {
			time.Sleep(80 * time.Millisecond)
		})
		defer func() {
			hookStore.setOnSaveAudit(nil)
			hookStore.setOnSaveMedia(nil)
		}()

		childBody := encodeTL(t, &tg.MessagesSendMediaRequest{
			Peer:     &tg.InputPeerSelf{},
			Media:    &tg.InputMediaUploadedPhoto{File: &tg.InputFile{ID: fid3, Parts: 1, Name: "connctx.jpg"}},
			Message:  "iter3-connctx-child",
			RandomID: 982003,
		})
		contRaw := encodeTL(t, &proto.MessageContainer{
			Messages: []proto.Message{{
				ID:    983001,
				SeqNo: 1,
				Bytes: len(childBody),
				Body:  childBody,
			}},
		})

		connCtx, cancelConn := context.WithCancel(bg)
		defer cancelConn()
		outerSendCtx, outerSendCancel := context.WithTimeout(connCtx, 180*time.Second)
		pool := newConnSendMediaPool(4, 16)
		tracker := newConnRPCTracker()

		rc := &reqCtx{
			ctx:           outerSendCtx,
			connCtx:       connCtx,
			session:       s2,
			msgID:         983000,
			buf:           &bin.Buffer{Buf: contRaw},
			sendMediaPool: pool,
			rpcTracker:    tracker,
		}
		if err := gw.dispatchEnvelope(rc); err != nil {
			outerSendCancel()
			t.Fatalf("dispatchEnvelope(container): %v", err)
		}
		// Immediately cancel the outer per-RPC context (simulating an async outer worker's defer sendCancel())!
		outerSendCancel()
		pool.closeAndWait()

		if !savedTarget.Load() {
			t.Fatalf("Iter3 P2-1: async MessageContainer child was prematurely canceled by outer sendCancel instead of using r.connCtx!")
		}
	})
}

func TestStage1_Iter4_DirectThumb_UpdateErr_HardConsume_And_ThumblessCache(t *testing.T) {
	gw, memStore, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	bg := context.Background()

	hookStore := &stage1HookStore{Store: memStore}
	gw.store = hookStore

	s1, u1 := signInTestSession(t, gw, 99101, "test01", "Test123456!")
	rpSelf, err := gw.resolveInputPeer(bg, u1, &tg.InputPeerSelf{})
	if err != nil {
		t.Fatalf("resolveInputPeer self: %v", err)
	}

	invokeUploadMedia := func(ctx context.Context, req *tg.MessagesUploadMediaRequest) (bin.Encoder, error) {
		res, _, err := gw.handleUploadMedia(&reqCtx{ctx: ctx, session: s1, msgID: 99110}, u1, req)
		return res, err
	}
	invokeSendMedia := func(ctx context.Context, req *tg.MessagesSendMediaRequest) (*tg.Updates, error) {
		res, _, err := gw.handleSendMedia(&reqCtx{ctx: ctx, session: s1, msgID: 99111}, u1, rpSelf, req)
		return res, err
	}

	// Subtest A ([Iter3 P1-1]):
	// UpdateMediaFileMetadata (ctx cancel AND transient DB error) and MarkMediaOSSSynced error
	// MUST abort cleanly, remove newly written unpersisted .thumb.jpg (without deleting any
	// pre-existing persisted thumb file), NOT poison ossBackedUploads/IsolatedByThumb/mediaMetaCache,
	// preserve g.uploads[thumbFID], and allow waiting/retried Call 2 on live ctx2 to persist
	// ThumbKey (+ PosterKey for video) + ThumbSizeBytes > 0 so buildThumbPhotoSizes returns 1 thumb
	// even after local SSD eviction + mediaMetaCache clear!
	t.Run("P1_1_UpdateMediaFileMetadata_ctx_cancel_and_db_err", func(t *testing.T) {
		type caseSpec struct {
			name     string
			kind     string // "video" or "file"
			failMode string // "ctx_cancel", "db_err", "oss_synced_err"
			docFID   int64
			thumbFID int64
			fileID   string
			mime     string
			fileName string
			attrs    []tg.DocumentAttributeClass
		}
		cases := []caseSpec{
			{
				name:     "video_ctx_cancel",
				kind:     "video",
				failMode: "ctx_cancel",
				docFID:   992001,
				thumbFID: 992002,
				fileID:   "mf_iter4_p1_1_vid_cancel",
				mime:     "video/mp4",
				fileName: "clip_cancel.mp4",
				attrs: []tg.DocumentAttributeClass{
					&tg.DocumentAttributeVideo{Duration: 6, W: 720, H: 1280},
					&tg.DocumentAttributeFilename{FileName: "clip_cancel.mp4"},
				},
			},
			{
				name:     "video_db_err",
				kind:     "video",
				failMode: "db_err",
				docFID:   992011,
				thumbFID: 992012,
				fileID:   "mf_iter4_p1_1_vid_dberr",
				mime:     "video/mp4",
				fileName: "clip_dberr.mp4",
				attrs: []tg.DocumentAttributeClass{
					&tg.DocumentAttributeVideo{Duration: 6, W: 720, H: 1280},
					&tg.DocumentAttributeFilename{FileName: "clip_dberr.mp4"},
				},
			},
			{
				name:     "file_ctx_cancel",
				kind:     "file",
				failMode: "ctx_cancel",
				docFID:   992021,
				thumbFID: 992022,
				fileID:   "mf_iter4_p1_1_file_cancel",
				mime:     "application/pdf",
				fileName: "doc_cancel.pdf",
				attrs:    []tg.DocumentAttributeClass{&tg.DocumentAttributeFilename{FileName: "doc_cancel.pdf"}},
			},
			{
				name:     "file_db_err",
				kind:     "file",
				failMode: "db_err",
				docFID:   992031,
				thumbFID: 992032,
				fileID:   "mf_iter4_p1_1_file_dberr",
				mime:     "application/pdf",
				fileName: "doc_dberr.pdf",
				attrs:    []tg.DocumentAttributeClass{&tg.DocumentAttributeFilename{FileName: "doc_dberr.pdf"}},
			},
			{
				name:     "video_mark_oss_synced_err",
				kind:     "video",
				failMode: "oss_synced_err",
				docFID:   992041,
				thumbFID: 992042,
				fileID:   "mf_iter4_p1_1_vid_osserr",
				mime:     "video/mp4",
				fileName: "clip_osserr.mp4",
				attrs: []tg.DocumentAttributeClass{
					&tg.DocumentAttributeVideo{Duration: 6, W: 720, H: 1280},
					&tg.DocumentAttributeFilename{FileName: "clip_osserr.mp4"},
				},
			},
		}

		for idx, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				baseMF := &models.MediaFile{
					FileID:      tc.fileID,
					UploaderUID: u1.UID,
					Kind:        tc.kind,
					MimeType:    tc.mime,
					FileName:    tc.fileName,
					StorageKey:  tc.fileID + ".bin",
					SizeBytes:   3 << 20,
					Width:       720,
					Height:      1280,
					OSSSynced:   true,
					CreatedAt:   time.Now(),
				}
				if err := memStore.SaveMediaFile(bg, baseMF); err != nil {
					t.Fatalf("SaveMediaFile %s: %v", tc.name, err)
				}
				gw.RegisterDirectUploadMedia(u1.UID, tc.docFID, baseMF)
				if err := gw.storeUploadPart(bg, u1.UID, tc.thumbFID, 0, 1, makeStage1JPEG(t, byte(180+idx))); err != nil {
					t.Fatalf("storeUploadPart thumb %s: %v", tc.name, err)
				}

				makeReq := func() *tg.MessagesUploadMediaRequest {
					docIn := &tg.InputMediaUploadedDocument{
						File:       &tg.InputFileBig{ID: tc.docFID, Parts: 1, Name: tc.fileName},
						MimeType:   tc.mime,
						Attributes: tc.attrs,
					}
					docIn.SetThumb(&tg.InputFile{ID: tc.thumbFID, Parts: 1, Name: "thumb.jpg"})
					return &tg.MessagesUploadMediaRequest{Peer: &tg.InputPeerSelf{}, Media: docIn}
				}

				// Phase 1: Single Call 1 fails -> verify exact post-error invariants before any retry runs!
				var failedFileID atomic.Value
				ctx1, cancel1 := context.WithCancel(bg)
				defer cancel1()

				if tc.failMode == "oss_synced_err" {
					var ossHits atomic.Int32
					hookStore.setOnMarkMediaOSSSyncedErr(func(_ context.Context, fid string, _ bool) error {
						if ossHits.Add(1) == 1 {
							failedFileID.Store(fid)
							return errors.New("simulated transient MarkMediaOSSSynced error")
						}
						return nil
					})
					defer hookStore.setOnMarkMediaOSSSyncedErr(nil)
				} else {
					var updHits atomic.Int32
					hookStore.setOnUpdateMediaMetaErr(func(_ context.Context, mf *models.MediaFile) error {
						if updHits.Add(1) == 1 {
							failedFileID.Store(mf.FileID)
							if tc.failMode == "ctx_cancel" {
								cancel1()
								return context.Canceled
							}
							return errors.New("simulated transient UpdateMediaFileMetadata DB error")
						}
						return nil
					})
					defer hookStore.setOnUpdateMediaMetaErr(nil)
				}

				_, err1 := invokeUploadMedia(ctx1, makeReq())
				if tc.failMode == "ctx_cancel" {
					if !errors.Is(err1, errRequestCanceled) {
						t.Fatalf("%s: expected errRequestCanceled on Call 1 ctx cancel, got %v", tc.name, err1)
					}
				} else {
					if err1 == nil {
						t.Fatalf("%s: expected non-nil error on Call 1 DB failure, got nil", tc.name)
					}
				}

				// Assert unpersisted .thumb.jpg removed on disk!
				fID1, _ := failedFileID.Load().(string)
				if fID1 == "" {
					t.Fatalf("%s: hook did not capture Call 1 FileID", tc.name)
				}
				unpersistedThumbPath := filepath.Join(gw.mediaDirPath(), fID1+".thumb.jpg")
				if _, statErr := os.Stat(unpersistedThumbPath); !errors.Is(statErr, os.ErrNotExist) {
					t.Fatalf("%s: unpersisted thumb file %s must be removed on DB error/cancel, statErr=%v", tc.name, unpersistedThumbPath, statErr)
				}
				// Assert ossBackedUploads / IsolatedByThumb / mediaMetaCache NOT poisoned!
				gw.ossBackedMu.Lock()
				stubAfterFail := gw.ossBackedUploads[uploadKey{UploaderUID: u1.UID, FileID: tc.docFID}]
				gw.ossBackedMu.Unlock()
				if stubAfterFail.MediaFile == nil || stubAfterFail.MediaFile.ThumbKey != "" || stubAfterFail.MediaFile.PosterKey != "" {
					t.Fatalf("%s: ossBackedUploads poisoned after Call 1 error: %+v", tc.name, stubAfterFail.MediaFile)
				}
				if len(stubAfterFail.IsolatedByThumb) != 0 {
					t.Fatalf("%s: IsolatedByThumb poisoned after Call 1 error: len=%d", tc.name, len(stubAfterFail.IsolatedByThumb))
				}
				if cached, ok := gw.mediaMetaCache.Get(fID1); ok && cached != nil && (cached.ThumbKey != "" || cached.PosterKey != "") {
					t.Fatalf("%s: mediaMetaCache poisoned after Call 1 error: %+v", tc.name, cached)
				}
				// Assert g.uploads[thumbFID] preserved for waiting/retried Call 2!
				gw.uploadsMu.Lock()
				_, thumbStillPresent := gw.uploads[uploadKey{UploaderUID: u1.UID, FileID: tc.thumbFID}]
				gw.uploadsMu.Unlock()
				if !thumbStillPresent {
					t.Fatalf("%s: g.uploads[thumbFID] was prematurely deleted on Call 1 error", tc.name)
				}

				// Phase 2: Now run concurrent Call 1B (fails while Call 2 waits on directThumbInFlight) + Call 2 (live ctx2)!
				// Reset hooks for concurrent overlap check.
				hookStore.setOnMarkMediaOSSSyncedErr(nil)
				hookStore.setOnUpdateMediaMetaErr(nil)

				ctx1b, cancel1b := context.WithCancel(bg)
				defer cancel1b()
				call1Entered := make(chan struct{})
				releaseCall1 := make(chan struct{})
				var updCalls atomic.Int32
				var call1bFileID atomic.Value

				if tc.failMode == "oss_synced_err" {
					var ossCalls atomic.Int32
					hookStore.setOnMarkMediaOSSSyncedErr(func(_ context.Context, fid string, _ bool) error {
						if ossCalls.Add(1) == 1 {
							call1bFileID.Store(fid)
							close(call1Entered)
							<-releaseCall1
							return errors.New("concurrent MarkMediaOSSSynced transient err")
						}
						return nil
					})
					hookStore.setOnUpdateMediaMetaErr(func(_ context.Context, _ *models.MediaFile) error {
						updCalls.Add(1)
						return nil
					})
				} else {
					hookStore.setOnUpdateMediaMetaErr(func(_ context.Context, mf *models.MediaFile) error {
						n := updCalls.Add(1)
						if n == 1 {
							call1bFileID.Store(mf.FileID)
							close(call1Entered)
							<-releaseCall1
							if tc.failMode == "ctx_cancel" {
								cancel1b()
								return context.Canceled
							}
							return errors.New("concurrent UpdateMediaFileMetadata transient err")
						}
						return nil
					})
				}

				type callRes struct {
					res bin.Encoder
					err error
				}
				ch1 := make(chan callRes, 1)
				ch2 := make(chan callRes, 1)

				go func() {
					r, err := invokeUploadMedia(ctx1b, makeReq())
					ch1 <- callRes{r, err}
				}()
				select {
				case <-call1Entered:
				case <-time.After(5 * time.Second):
					t.Fatalf("%s: timeout waiting for Call 1B to enter store hook", tc.name)
				}
				// Launch waiting Call 2 on live bg ctx while Call 1B holds directThumbInFlight!
				go func() {
					r, err := invokeUploadMedia(bg, makeReq())
					ch2 <- callRes{r, err}
				}()
				time.Sleep(30 * time.Millisecond)
				close(releaseCall1)

				r1 := <-ch1
				r2 := <-ch2
				if tc.failMode == "ctx_cancel" {
					if !errors.Is(r1.err, errRequestCanceled) {
						t.Fatalf("%s: concurrent Call 1B expected errRequestCanceled, got %v", tc.name, r1.err)
					}
				} else if r1.err == nil {
					t.Fatalf("%s: concurrent Call 1B expected error, got nil", tc.name)
				}
				if r2.err != nil {
					t.Fatalf("%s: waiting Call 2 on live ctx failed: %v", tc.name, r2.err)
				}

				wantUpdCalls := int32(2)
				if tc.failMode == "oss_synced_err" {
					wantUpdCalls = 1 // Call 1B aborted at MarkMediaOSSSynced before UpdateMediaFileMetadata; Call 2 ran UpdateMediaFileMetadata
				}
				if got := updCalls.Load(); got != wantUpdCalls {
					t.Fatalf("%s: expected updCalls=%d, got %d", tc.name, wantUpdCalls, got)
				}

				doc2 := r2.res.(*tg.MessageMediaDocument).Document.(*tg.Document)
				if len(doc2.Thumbs) != 1 {
					t.Fatalf("%s: expected 1 thumb on Call 2 response, got %d", tc.name, len(doc2.Thumbs))
				}
				goFID2 := gw.idMap.ResolveGoFileID(doc2.ID)
				if tc.kind == "file" {
					// Call 1B's isolated unpersisted thumb file MUST NOT linger on disk!
					fID1b, _ := call1bFileID.Load().(string)
					if fID1b != "" && fID1b != goFID2 {
						if _, statErr := os.Stat(filepath.Join(gw.mediaDirPath(), fID1b+".thumb.jpg")); !errors.Is(statErr, os.ErrNotExist) {
							t.Fatalf("%s: Call 1B isolated unpersisted thumb %s lingered on disk: %v", tc.name, fID1b+".thumb.jpg", statErr)
						}
					}
				}
				dbMF, err := memStore.GetMediaFile(bg, goFID2)
				if err != nil || dbMF == nil {
					t.Fatalf("%s: GetMediaFile(%s): mf=%v err=%v", tc.name, goFID2, dbMF, err)
				}
				if dbMF.ThumbKey == "" || dbMF.ThumbSizeBytes <= 0 {
					t.Fatalf("%s: DB ThumbKey/ThumbSizeBytes missing after Call 2: %+v", tc.name, dbMF)
				}
				if tc.kind == "video" && (dbMF.PosterKey == "" || dbMF.PosterSizeBytes <= 0) {
					t.Fatalf("%s: DB PosterKey/PosterSizeBytes missing for video after Call 2: %+v", tc.name, dbMF)
				}

				// Simulate 7-day local SSD eviction + mediaMetaCache clear: buildThumbPhotoSizes MUST still return 1 thumb!
				_ = os.Remove(filepath.Join(gw.mediaDirPath(), dbMF.ThumbKey))
				gw.mediaMetaCache.Delete(goFID2)
				reloaded, err := gw.getMediaFileCached(bg, goFID2)
				if err != nil || reloaded == nil {
					t.Fatalf("%s: getMediaFileCached after eviction: %v", tc.name, err)
				}
				thumbsAfterEvict := gw.buildThumbPhotoSizes(reloaded, reloaded.Width, reloaded.Height)
				if len(thumbsAfterEvict) != 1 {
					t.Fatalf("%s: after SSD eviction + cache clear, buildThumbPhotoSizes returned %d thumbs (want 1)", tc.name, len(thumbsAfterEvict))
				}

				gw.ossBackedMu.Lock()
				inFlightLen := len(gw.directThumbInFlight)
				gw.ossBackedMu.Unlock()
				gw.uploadsMu.Lock()
				upCnt := gw.userUploadCount[u1.UID]
				gw.uploadsMu.Unlock()
				if inFlightLen != 0 || upCnt != 0 {
					t.Fatalf("%s: leak detected: directThumbInFlight=%d userUploadCount=%d", tc.name, inFlightLen, upCnt)
				}
			})
		}

		// Edge check: pre-existing persisted ThumbKey on disk MUST NOT be deleted when attaching PosterKey fails!
		t.Run("preexisting_persisted_thumb_preserved_on_poster_update_err", func(t *testing.T) {
			const vidFID, thumbFID int64 = 992051, 992052
			const fid = "mf_iter4_preexisting_thumb"
			tKey := fid + ".thumb.jpg"
			tPath := filepath.Join(gw.mediaDirPath(), tKey)
			if err := os.MkdirAll(gw.mediaDirPath(), 0o755); err != nil {
				t.Fatalf("MkdirAll: %v", err)
			}
			origThumbBytes := makeStage1JPEG(t, 199)
			if err := os.WriteFile(tPath, origThumbBytes, 0o644); err != nil {
				t.Fatalf("WriteFile preexisting thumb: %v", err)
			}
			mf := &models.MediaFile{
				FileID:         fid,
				UploaderUID:    u1.UID,
				Kind:           "video",
				MimeType:       "video/mp4",
				FileName:       "preexist.mp4",
				StorageKey:     fid + ".mp4",
				ThumbKey:       tKey,
				ThumbSizeBytes: int64(len(origThumbBytes)),
				PosterKey:      "", // triggers needThumbAttach for video
				SizeBytes:      2 << 20,
				Width:          640,
				Height:         480,
				CreatedAt:      time.Now(),
			}
			if err := memStore.SaveMediaFile(bg, mf); err != nil {
				t.Fatalf("SaveMediaFile: %v", err)
			}
			gw.RegisterDirectUploadMedia(u1.UID, vidFID, mf)
			if err := gw.storeUploadPart(bg, u1.UID, thumbFID, 0, 1, makeStage1JPEG(t, 200)); err != nil {
				t.Fatalf("storeUploadPart: %v", err)
			}
			hookStore.setOnUpdateMediaMetaErr(func(_ context.Context, _ *models.MediaFile) error {
				return errors.New("poster update failed")
			})
			defer hookStore.setOnUpdateMediaMetaErr(nil)

			docIn := &tg.InputMediaUploadedDocument{
				File:     &tg.InputFileBig{ID: vidFID, Parts: 1, Name: "preexist.mp4"},
				MimeType: "video/mp4",
				Attributes: []tg.DocumentAttributeClass{
					&tg.DocumentAttributeVideo{Duration: 4, W: 640, H: 480},
				},
			}
			docIn.SetThumb(&tg.InputFile{ID: thumbFID, Parts: 1, Name: "thumb.jpg"})
			if _, err := invokeUploadMedia(bg, &tg.MessagesUploadMediaRequest{Peer: &tg.InputPeerSelf{}, Media: docIn}); err == nil {
				t.Fatalf("expected UpdateMediaFileMetadata error to fail uploadMedia")
			}
			if _, statErr := os.Stat(tPath); statErr != nil {
				t.Fatalf("pre-existing persisted thumb %s was mistakenly deleted on PosterKey update error: %v", tPath, statErr)
			}
			// Clean up test upload buffer so subsequent subtests start at userUploadCount==0.
			gw.releaseUploadBuffer(u1.UID, thumbFID)
		})
	})

	// Subtest B ([Iter3 P1-2]):
	// Call 2 passes initial peek and either parks before or blocks on directThumbInFlight while
	// Call 1 (handleSendMedia) finishes Phase 2 and hard-consumes ossBackedUploads[key] + releases
	// g.uploads[thumbFID] -> Call 2 wakes, observes refreshed == nil, and returns 400 FILE_INVALID
	// (for BOTH handleUploadMedia and second handleSendMedia with fresh random_id), with dbSaves == 1
	// (0 duplicate orphan DB rows), 0 corrupted 0-thumb returns, len(directThumbInFlight) == 0,
	// and userUploadCount == 0!
	t.Run("P1_2_post_hard_consume_refreshed_nil_rejected", func(t *testing.T) {
		type mediaCase struct {
			name     string
			kind     string
			mime     string
			fileName string
			attrs    []tg.DocumentAttributeClass
			baseFID  int64
		}
		mediaCases := []mediaCase{
			{
				name:     "file",
				kind:     "file",
				mime:     "application/pdf",
				fileName: "hc_file.pdf",
				attrs:    []tg.DocumentAttributeClass{&tg.DocumentAttributeFilename{FileName: "hc_file.pdf"}},
				baseFID:  993100,
			},
			{
				name:     "sticker",
				kind:     "sticker",
				mime:     "image/webp",
				fileName: "hc_sticker.webp",
				attrs: []tg.DocumentAttributeClass{
					&tg.DocumentAttributeSticker{Alt: "⭐", Stickerset: &tg.InputStickerSetEmpty{}},
					&tg.DocumentAttributeFilename{FileName: "hc_sticker.webp"},
				},
				baseFID: 993200,
			},
			{
				name:     "video",
				kind:     "video",
				mime:     "video/mp4",
				fileName: "hc_video.mp4",
				attrs: []tg.DocumentAttributeClass{
					&tg.DocumentAttributeVideo{Duration: 5, W: 720, H: 1280},
					&tg.DocumentAttributeFilename{FileName: "hc_video.mp4"},
				},
				baseFID: 993300,
			},
		}

		for mIdx, mc := range mediaCases {
			for cIdx, call2Kind := range []string{"uploadMedia", "second_sendMedia"} {
				for wIdx, waitMode := range []string{"wait_in_GetSystemKV", "block_on_directThumbInFlight"} {
					subName := fmt.Sprintf("%s_%s_%s", mc.name, call2Kind, waitMode)
					t.Run(subName, func(t *testing.T) {
						offset := int64(cIdx*20 + wIdx*10)
						docFID := mc.baseFID + offset + 1
						thumbFID := mc.baseFID + offset + 2
						fileID := fmt.Sprintf("mf_iter4_p1_2_%s_%d_%d", mc.name, cIdx, wIdx)

						baseMF := &models.MediaFile{
							FileID:      fileID,
							UploaderUID: u1.UID,
							Kind:        mc.kind,
							MimeType:    mc.mime,
							FileName:    mc.fileName,
							StorageKey:  fileID + ".bin",
							SizeBytes:   512 << 10,
							Width:       512,
							Height:      512,
							CreatedAt:   time.Now(),
						}
						if err := memStore.SaveMediaFile(bg, baseMF); err != nil {
							t.Fatalf("SaveMediaFile: %v", err)
						}
						gw.RegisterDirectUploadMedia(u1.UID, docFID, baseMF)
						if err := gw.storeUploadPart(bg, u1.UID, thumbFID, 0, 1, makeStage1JPEG(t, byte(210+mIdx*5+cIdx*2+wIdx))); err != nil {
							t.Fatalf("storeUploadPart thumb: %v", err)
						}

						makeMedia := func() *tg.InputMediaUploadedDocument {
							docIn := &tg.InputMediaUploadedDocument{
								File:       &tg.InputFileBig{ID: docFID, Parts: 1, Name: mc.fileName},
								MimeType:   mc.mime,
								Attributes: mc.attrs,
							}
							docIn.SetThumb(&tg.InputFile{ID: thumbFID, Parts: 1, Name: "t.jpg"})
							return docIn
						}

						var saveMediaCalls atomic.Int32
						hookStore.setOnSaveMedia(func(_ context.Context, _ *models.MediaFile) {
							saveMediaCalls.Add(1)
						})
						defer hookStore.setOnSaveMedia(nil)

						call2ErrCh := make(chan error, 1)
						launchCall2 := func() {
							go func() {
								if call2Kind == "uploadMedia" {
									_, err := invokeUploadMedia(bg, &tg.MessagesUploadMediaRequest{
										Peer:  &tg.InputPeerSelf{},
										Media: makeMedia(),
									})
									call2ErrCh <- err
								} else {
									_, err := invokeSendMedia(bg, &tg.MessagesSendMediaRequest{
										Peer:     &tg.InputPeerSelf{},
										Media:    makeMedia(),
										RandomID: docFID*100 + 2,
									})
									call2ErrCh <- err
								}
							}()
						}

						var send1Upd *tg.Updates
						var send1Err error

						if waitMode == "wait_in_GetSystemKV" {
							// Call 2 passes initial peekDirectUploadMedia (line 1254) and parks in GetSystemKV
							// while Call 1 (handleSendMedia) runs to full Phase 2 completion & hard-consumes the stub.
							call2Parked := make(chan struct{})
							releaseCall2 := make(chan struct{})
							var kvHits atomic.Int32
							ttlKey := "ttl_media_file:" + fileID
							hookStore.setOnGetSystemKV(func(_ context.Context, key string) {
								if key == ttlKey && kvHits.Add(1) == 1 {
									close(call2Parked)
									<-releaseCall2
								}
							})
							defer hookStore.setOnGetSystemKV(nil)

							launchCall2()
							select {
							case <-call2Parked:
							case <-time.After(5 * time.Second):
								t.Fatalf("%s: timeout waiting for Call 2 in GetSystemKV", subName)
							}
							send1Upd, send1Err = invokeSendMedia(bg, &tg.MessagesSendMediaRequest{
								Peer:     &tg.InputPeerSelf{},
								Media:    makeMedia(),
								RandomID: docFID*100 + 1,
							})
							close(releaseCall2)
						} else {
							// Hold directThumbInFlight[key] so Call 2 passes initial peek + GetSystemKV and blocks
							// directly on <-ch inside acquireDirectThumbFlight; run real handleSendMedia to
							// hard-consume ossBackedUploads[key] + release thumbFID, then wake Call 2 from <-ch.
							releaseHold, waited, fErr := gw.acquireDirectThumbFlight(bg, uploadKey{UploaderUID: u1.UID, FileID: docFID})
							if fErr != nil || waited {
								t.Fatalf("%s: acquireDirectThumbFlight setup failed: waited=%v err=%v", subName, waited, fErr)
							}
							call2PassedKV := make(chan struct{})
							var kvOnce sync.Once
							ttlKey := "ttl_media_file:" + fileID
							hookStore.setOnGetSystemKV(func(_ context.Context, key string) {
								if key == ttlKey {
									kvOnce.Do(func() { close(call2PassedKV) })
								}
							})
							defer hookStore.setOnGetSystemKV(nil)

							launchCall2()
							select {
							case <-call2PassedKV:
							case <-time.After(5 * time.Second):
								releaseHold()
								t.Fatalf("%s: timeout waiting for Call 2 to pass GetSystemKV", subName)
							}
							// Give Call 2 a brief scheduling turn to enter acquireDirectThumbFlight and block on <-ch.
							time.Sleep(30 * time.Millisecond)

							// Run real Call 1 handleSendMedia (thumb-less so it does not wait on our test holder),
							// which runs Phase 1 + Phase 2 and hard-consumes ossBackedUploads[key] via handleSendMedia!
							noThumbMedia := &tg.InputMediaUploadedDocument{
								File:       &tg.InputFileBig{ID: docFID, Parts: 1, Name: mc.fileName},
								MimeType:   mc.mime,
								Attributes: mc.attrs,
							}
							send1Upd, send1Err = invokeSendMedia(bg, &tg.MessagesSendMediaRequest{
								Peer:     &tg.InputPeerSelf{},
								Media:    noThumbMedia,
								RandomID: docFID*100 + 1,
							})
							// Also release thumbFID as a thumb-bearing Call 1 Phase 2 does.
							gw.releaseUploadBuffer(u1.UID, thumbFID)
							// Now unblock Call 2 from <-ch inside acquireDirectThumbFlight!
							releaseHold()
						}

						if send1Err != nil || send1Upd == nil {
							t.Fatalf("%s: Call 1 handleSendMedia failed: upd=%v err=%v", subName, send1Upd, send1Err)
						}
						if waitMode == "wait_in_GetSystemKV" {
							// Verify Call 1 thumb-bearing sendMedia persisted 1 thumb intact in DB (and wire Thumbs for file/video).
							foundDoc := false
							for _, u := range send1Upd.Updates {
								if nm, ok := u.(*tg.UpdateNewMessage); ok {
									if m, ok := nm.Message.(*tg.Message); ok {
										if md, ok := m.Media.(*tg.MessageMediaDocument); ok {
											if d, ok := md.Document.(*tg.Document); ok {
												foundDoc = true
												goFID1 := gw.idMap.ResolveGoFileID(d.ID)
												dbMF1, gErr := memStore.GetMediaFile(bg, goFID1)
												if gErr != nil || dbMF1 == nil || dbMF1.ThumbKey == "" || dbMF1.ThumbSizeBytes <= 0 {
													t.Fatalf("%s: Call 1 DB MediaFile missing persisted thumb: goFID=%s mf=%+v err=%v", subName, goFID1, dbMF1, gErr)
												}
												if ts := gw.buildThumbPhotoSizes(dbMF1, dbMF1.Width, dbMF1.Height); len(ts) != 1 {
													t.Fatalf("%s: Call 1 buildThumbPhotoSizes expected 1 thumb, got %d", subName, len(ts))
												}
												if mc.kind != "sticker" && len(d.Thumbs) != 1 {
													t.Fatalf("%s: Call 1 handleSendMedia expected 1 wire thumb, got %d", subName, len(d.Thumbs))
												}
											}
										}
									}
								}
							}
							if !foundDoc {
								t.Fatalf("%s: Call 1 handleSendMedia response missing document", subName)
							}
						}

						var err2 error
						select {
						case err2 = <-call2ErrCh:
						case <-time.After(5 * time.Second):
							t.Fatalf("%s: timeout waiting for Call 2", subName)
						}
						var te *tgerr.Error
						if !errors.As(err2, &te) || te.Code != 400 || te.Message != "FILE_INVALID" {
							t.Fatalf("%s: Iter4 P1-2 expected Call 2 to return 400 FILE_INVALID after hard-consume, got %v", subName, err2)
						}

						if mc.kind == "file" || mc.kind == "sticker" {
							wantSaves := int32(1)
							if waitMode == "block_on_directThumbInFlight" {
								wantSaves = 0 // thumb-less Call 1 reused baseMF; Call 2 MUST NOT insert any orphan row!
							}
							if got := saveMediaCalls.Load(); got != wantSaves {
								t.Fatalf("%s: Iter4 P1-2 duplicate orphan DB row! dbSaves=%d (want %d)", subName, got, wantSaves)
							}
						}

						gw.ossBackedMu.Lock()
						inFlightLen := len(gw.directThumbInFlight)
						gw.ossBackedMu.Unlock()
						gw.uploadsMu.Lock()
						upCnt := gw.userUploadCount[u1.UID]
						gw.uploadsMu.Unlock()
						if inFlightLen != 0 || upCnt != 0 {
							t.Fatalf("%s: leak after rejection: directThumbInFlight=%d userUploadCount=%d", subName, inFlightLen, upCnt)
						}
					})
				}
			}
		}
	})

	// Subtest C ([Iter3 P2-1]):
	// Thumb-less direct video (thumbIn == nil) racing with thumb-bearing direct video MUST NOT
	// regress mediaMetaCache back to empty ThumbKey/PosterKey (tested both while direct stub is
	// still live after handleUploadMedia AND after direct stub is hard-consumed by handleSendMedia).
	t.Run("P2_1_thumbless_direct_video_preserves_mediaMetaCache", func(t *testing.T) {
		for mIdx, call2Mode := range []string{"live_stub_uploadMedia", "consumed_stub_sendMedia"} {
			t.Run(call2Mode, func(t *testing.T) {
				vidFID := int64(994001 + mIdx*10)
				thumbFID := int64(994002 + mIdx*10)
				fileID := fmt.Sprintf("mf_iter4_p2_1_vid_%d", mIdx)

				vidMF := &models.MediaFile{
					FileID:      fileID,
					UploaderUID: u1.UID,
					Kind:        "video",
					MimeType:    "video/mp4",
					FileName:    "race_vid.mp4",
					StorageKey:  fileID + ".mp4",
					SizeBytes:   3 << 20,
					Width:       720,
					Height:      1280,
					OSSSynced:   true,
					CreatedAt:   time.Now(),
				}
				if err := memStore.SaveMediaFile(bg, vidMF); err != nil {
					t.Fatalf("SaveMediaFile: %v", err)
				}
				gw.RegisterDirectUploadMedia(u1.UID, vidFID, vidMF)
				if err := gw.storeUploadPart(bg, u1.UID, thumbFID, 0, 1, makeStage1JPEG(t, byte(230+mIdx))); err != nil {
					t.Fatalf("storeUploadPart thumb: %v", err)
				}

				call1Parked := make(chan struct{})
				releaseCall1 := make(chan struct{})
				var kvHits atomic.Int32
				ttlKey := "ttl_media_file:" + fileID
				hookStore.setOnGetSystemKV(func(_ context.Context, key string) {
					if key == ttlKey && kvHits.Add(1) == 1 {
						close(call1Parked)
						<-releaseCall1
					}
				})
				defer hookStore.setOnGetSystemKV(nil)

				// Call 1: thumb-less direct video (thumbIn == nil) pauses AFTER initial peek (stale empty ThumbKey/PosterKey).
				ch1 := make(chan error, 1)
				go func() {
					noThumbDoc := &tg.InputMediaUploadedDocument{
						File:     &tg.InputFileBig{ID: vidFID, Parts: 1, Name: "race_vid.mp4"},
						MimeType: "video/mp4",
						Attributes: []tg.DocumentAttributeClass{
							&tg.DocumentAttributeVideo{Duration: 5, W: 720, H: 1280},
							&tg.DocumentAttributeFilename{FileName: "race_vid.mp4"},
						},
					}
					_, err := invokeUploadMedia(bg, &tg.MessagesUploadMediaRequest{
						Peer:  &tg.InputPeerSelf{},
						Media: noThumbDoc,
					})
					ch1 <- err
				}()
				select {
				case <-call1Parked:
				case <-time.After(5 * time.Second):
					t.Fatalf("%s: timeout waiting for thumb-less Call 1 to park in GetSystemKV", call2Mode)
				}

				// Call 2: thumb-bearing direct video persists & publishes ThumbKey/PosterKey (and hard-consumes stub in sendMedia mode).
				withThumbDoc := &tg.InputMediaUploadedDocument{
					File:     &tg.InputFileBig{ID: vidFID, Parts: 1, Name: "race_vid.mp4"},
					MimeType: "video/mp4",
					Attributes: []tg.DocumentAttributeClass{
						&tg.DocumentAttributeVideo{Duration: 5, W: 720, H: 1280},
						&tg.DocumentAttributeFilename{FileName: "race_vid.mp4"},
					},
				}
				withThumbDoc.SetThumb(&tg.InputFile{ID: thumbFID, Parts: 1, Name: "t.jpg"})

				if call2Mode == "live_stub_uploadMedia" {
					res2, err2 := invokeUploadMedia(bg, &tg.MessagesUploadMediaRequest{
						Peer:  &tg.InputPeerSelf{},
						Media: withThumbDoc,
					})
					if err2 != nil {
						close(releaseCall1)
						t.Fatalf("%s: thumb-bearing Call 2 uploadMedia failed: %v", call2Mode, err2)
					}
					doc2 := res2.(*tg.MessageMediaDocument).Document.(*tg.Document)
					if len(doc2.Thumbs) != 1 {
						close(releaseCall1)
						t.Fatalf("%s: thumb-bearing Call 2 expected 1 thumb, got %d", call2Mode, len(doc2.Thumbs))
					}
				} else {
					if _, err2 := invokeSendMedia(bg, &tg.MessagesSendMediaRequest{
						Peer:     &tg.InputPeerSelf{},
						Media:    withThumbDoc,
						RandomID: vidFID*100 + 7,
					}); err2 != nil {
						close(releaseCall1)
						t.Fatalf("%s: thumb-bearing Call 2 sendMedia failed: %v", call2Mode, err2)
					}
					if gw.peekDirectUploadMedia(u1.UID, vidFID) != nil {
						close(releaseCall1)
						t.Fatalf("%s: expected direct stub to be hard-consumed by handleSendMedia", call2Mode)
					}
				}

				// Verify mediaMetaCache has non-empty ThumbKey & PosterKey BEFORE thumb-less Call 1 resumes.
				before, okBefore := gw.mediaMetaCache.Get(fileID)
				if !okBefore || before == nil || before.ThumbKey != fileID+".thumb.jpg" || before.PosterKey != fileID+".thumb.jpg" {
					close(releaseCall1)
					t.Fatalf("%s: expected populated cache before Call 1 resumes, got ok=%v mf=%+v", call2Mode, okBefore, before)
				}

				// Resume thumb-less Call 1 and verify mediaMetaCache retains non-empty ThumbKey & PosterKey!
				close(releaseCall1)
				if err1 := <-ch1; err1 != nil {
					t.Fatalf("%s: thumb-less Call 1 failed: %v", call2Mode, err1)
				}
				after, okAfter := gw.mediaMetaCache.Get(fileID)
				if !okAfter || after == nil || after.ThumbKey != fileID+".thumb.jpg" || after.PosterKey != fileID+".thumb.jpg" {
					t.Fatalf("%s: Iter4 P2-1 CACHE REGRESSED! ok=%v ThumbKey=%q PosterKey=%q", call2Mode, okAfter, after.ThumbKey, after.PosterKey)
				}
				if after.OSSSynced != before.OSSSynced {
					t.Fatalf("%s: Iter4 P2-1 OSSSynced regressed! before=%v after=%v", call2Mode, before.OSSSynced, after.OSSSynced)
				}
			})
		}
	})
}
