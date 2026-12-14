package mtproto

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/mtproxy/obfuscated2"
	"github.com/gotd/td/proto/codec"
	"github.com/gotd/td/transport"
)

const (
	defaultMTProtoHandshakeTimeout = 4 * time.Second
	defaultMTProtoIdleReadTimeout  = 300 * time.Second
	defaultMTProtoWriteTimeout     = 45 * time.Second
	maxMTProtoPacketSize           = 8 << 20 // 8 MiB hard frame ceiling (prevents 64MB OOM DoS before allocation)
)

// serverAbridgedCodec implements server-side MTProto Abridged framing:
//   - strips optional bit-7 QuickAck flag (0x80) BEFORE checking the 0x7f 3-byte extended length marker
//     (fixes iOS/Android 12s actualization ping / msgs_ack stall caused by gotd client codec treating 0x96 >= 127)
//   - strictly enforces 0 < byteLen <= maxMTProtoPacketSize BEFORE allocating buffer memory
type serverAbridgedCodec struct{}

func (serverAbridgedCodec) WriteHeader(w io.Writer) error {
	_, err := w.Write(codec.AbridgedClientStart[:])
	return err
}

func (serverAbridgedCodec) ReadHeader(r io.Reader) error {
	var b [1]byte
	if _, err := io.ReadFull(r, b[:]); err != nil {
		return err
	}
	if b[0] != codec.AbridgedClientStart[0] {
		return codec.ErrProtocolHeaderMismatch
	}
	return nil
}

func (serverAbridgedCodec) Write(w io.Writer, b *bin.Buffer) error {
	n := b.Len()
	if n <= 0 || n%4 != 0 || n > maxMTProtoPacketSize {
		return fmt.Errorf("abridged write invalid length: %d", n)
	}
	words := n / 4
	if words < 0x7f {
		var hdr [1]byte
		hdr[0] = byte(words)
		if _, err := w.Write(hdr[:]); err != nil {
			return err
		}
	} else {
		var hdr [4]byte
		hdr[0] = 0x7f
		hdr[1] = byte(words)
		hdr[2] = byte(words >> 8)
		hdr[3] = byte(words >> 16)
		if _, err := w.Write(hdr[:]); err != nil {
			return err
		}
	}
	_, err := w.Write(b.Buf)
	return err
}

func (serverAbridgedCodec) Read(r io.Reader, b *bin.Buffer) error {
	var first [1]byte
	if _, err := io.ReadFull(r, first[:]); err != nil {
		return err
	}
	// Strip optional bit-7 QuickAck request flag before comparing against 0x7f.
	h := first[0] & 0x7f
	var wordLen uint32
	if h == 0x7f {
		var ext [3]byte
		if _, err := io.ReadFull(r, ext[:]); err != nil {
			return err
		}
		wordLen = uint32(ext[0]) | uint32(ext[1])<<8 | uint32(ext[2])<<16
	} else {
		wordLen = uint32(h)
	}
	byteLen := int64(wordLen) * 4
	if byteLen <= 0 || byteLen > maxMTProtoPacketSize {
		return fmt.Errorf("abridged packet size out of range: %d", byteLen)
	}
	b.ResetN(int(byteLen))
	_, err := io.ReadFull(r, b.Buf)
	return err
}

// serverIntermediateCodec implements server-side MTProto Intermediate framing:
//   - strips optional bit-31 QuickAck flag (0x80000000)
//   - enforces 4 <= n <= maxMTProtoPacketSize BEFORE allocating
type serverIntermediateCodec struct{}

func (serverIntermediateCodec) WriteHeader(w io.Writer) error {
	_, err := w.Write(codec.IntermediateClientStart[:])
	return err
}

func (serverIntermediateCodec) ReadHeader(r io.Reader) error {
	var b [4]byte
	if _, err := io.ReadFull(r, b[:]); err != nil {
		return err
	}
	if b != codec.IntermediateClientStart {
		return codec.ErrProtocolHeaderMismatch
	}
	return nil
}

func (serverIntermediateCodec) Write(w io.Writer, b *bin.Buffer) error {
	n := b.Len()
	if n < 4 || n > maxMTProtoPacketSize {
		return fmt.Errorf("intermediate write invalid length: %d", n)
	}
	var hdr [4]byte
	binary.LittleEndian.PutUint32(hdr[:], uint32(n))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	_, err := w.Write(b.Buf)
	return err
}

func (serverIntermediateCodec) Read(r io.Reader, b *bin.Buffer) error {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return err
	}
	u := binary.LittleEndian.Uint32(hdr[:])
	n := int(u & 0x7fffffff)
	if n < 4 || n > maxMTProtoPacketSize {
		return fmt.Errorf("intermediate packet size out of range: %d", n)
	}
	b.ResetN(n)
	_, err := io.ReadFull(r, b.Buf)
	return err
}

// serverPaddedIntermediateCodec implements server-side MTProto PaddedIntermediate framing:
//   - strips bit-31 QuickAck flag and enforces 4 <= n <= maxMTProtoPacketSize BEFORE allocating
//   - strips official Telegram 0..15B random transport padding cleanly on both encrypted (authKeyID != 0)
//     and unencrypted DH handshake (authKeyID == 0) frames
//   - emits 0..3B random padding on server writes (>=20B) so both official Telegram (0..15B) and gotd clients decode cleanly
type serverPaddedIntermediateCodec struct{}

func (serverPaddedIntermediateCodec) WriteHeader(w io.Writer) error {
	_, err := w.Write(codec.PaddedIntermediateClientStart[:])
	return err
}

func (serverPaddedIntermediateCodec) ReadHeader(r io.Reader) error {
	var b [4]byte
	if _, err := io.ReadFull(r, b[:]); err != nil {
		return err
	}
	if b != codec.PaddedIntermediateClientStart {
		return codec.ErrProtocolHeaderMismatch
	}
	return nil
}

func (serverPaddedIntermediateCodec) Write(w io.Writer, b *bin.Buffer) error {
	n := b.Len()
	if n < 4 || n > maxMTProtoPacketSize {
		return fmt.Errorf("padded_intermediate write invalid length: %d", n)
	}
	var pad [3]byte
	padLen := 0
	if n >= 20 {
		var rb [1]byte
		_, _ = rand.Read(rb[:])
		padLen = int(rb[0] & 0x03) // 0..3 random bytes (compatible with both official 0..15B and gotd n%4)
		if padLen > 0 {
			_, _ = rand.Read(pad[:padLen])
		}
	}
	var hdr [4]byte
	binary.LittleEndian.PutUint32(hdr[:], uint32(n+padLen))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	if _, err := w.Write(b.Buf); err != nil {
		return err
	}
	if padLen > 0 {
		_, err := w.Write(pad[:padLen])
		return err
	}
	return nil
}

func stripPaddedIntermediateTransportPadding(buf []byte) []byte {
	n := len(buf)
	if n < 20 {
		return buf
	}
	authKeyID := binary.LittleEndian.Uint64(buf[:8])
	if authKeyID != 0 {
		// Encrypted MTProto 2.0 frame: 8B auth_key_id + 16B msg_key + 16*k encrypted_data + 0..15B random padding.
		if n >= 24 {
			if pad := (n - 24) % 16; pad > 0 {
				return buf[:n-pad]
			}
		}
		return buf
	}
	// Unencrypted MTProto frame: 8B zero auth_key_id + 8B msg_id + 4B msg_data_len + msg_data + 0..15B random padding.
	msgDataLen := int(binary.LittleEndian.Uint32(buf[16:20]))
	if msgDataLen >= 0 {
		exact := 20 + msgDataLen
		if exact <= n && n-exact < 16 {
			return buf[:exact]
		}
	}
	return buf
}

func (serverPaddedIntermediateCodec) Read(r io.Reader, b *bin.Buffer) error {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return err
	}
	u := binary.LittleEndian.Uint32(hdr[:])
	n := int(u & 0x7fffffff)
	if n < 4 || n > maxMTProtoPacketSize {
		return fmt.Errorf("padded_intermediate packet size out of range: %d", n)
	}
	b.ResetN(n)
	if _, err := io.ReadFull(r, b.Buf); err != nil {
		return err
	}
	b.Buf = stripPaddedIntermediateTransportPadding(b.Buf)
	return nil
}

// ProbeMTProtoFramingLoopback runs a fast in-memory self-check of server-side Abridged QuickAck (0x80),
// Intermediate QuickAck (0x80000000), PaddedIntermediate 0..15B padding stripping, and >8MB OOM rejection.
func ProbeMTProtoFramingLoopback(_ context.Context) (bool, string) {
	// 1. Abridged QuickAck 0x80 | 22 == 0x96 (88-byte packet)
	payload88 := bytes.Repeat([]byte{0x42}, 88)
	var abRaw bytes.Buffer
	abRaw.WriteByte(0x80 | byte(len(payload88)/4))
	abRaw.Write(payload88)
	var out bin.Buffer
	if err := (serverAbridgedCodec{}).Read(&abRaw, &out); err != nil {
		return false, "abridged quickack 0x96 read failed: " + err.Error()
	}
	if !bytes.Equal(out.Buf, payload88) {
		return false, fmt.Sprintf("abridged quickack mismatch: got %d bytes", len(out.Buf))
	}

	// 2. Abridged >8MB rejection before allocation (0x7f + 0xffffff words = 64MB)
	var oomRaw bytes.Buffer
	oomRaw.Write([]byte{0x7f, 0xff, 0xff, 0xff})
	if err := (serverAbridgedCodec{}).Read(&oomRaw, &out); err == nil {
		return false, "abridged 64MB frame was not rejected"
	}

	// 3. Intermediate QuickAck bit 31
	var intRaw bytes.Buffer
	var intHdr [4]byte
	binary.LittleEndian.PutUint32(intHdr[:], 0x80000000|uint32(len(payload88)))
	intRaw.Write(intHdr[:])
	intRaw.Write(payload88)
	if err := (serverIntermediateCodec{}).Read(&intRaw, &out); err != nil || !bytes.Equal(out.Buf, payload88) {
		return false, fmt.Sprintf("intermediate quickack failed: err=%v len=%d", err, len(out.Buf))
	}

	// 4. PaddedIntermediate 0..15B random padding on both encrypted (authKeyID != 0) and unencrypted (authKeyID == 0)
	encFrame := make([]byte, 24+32) // 8B authKeyID + 16B msgKey + 32B AES blocks
	binary.LittleEndian.PutUint64(encFrame[:8], 0x1122334455667788)
	for padLen := 0; padLen < 16; padLen++ {
		var pRaw bytes.Buffer
		var ph [4]byte
		binary.LittleEndian.PutUint32(ph[:], uint32(len(encFrame)+padLen))
		pRaw.Write(ph[:])
		pRaw.Write(encFrame)
		if padLen > 0 {
			pRaw.Write(bytes.Repeat([]byte{0xAB}, padLen))
		}
		if err := (serverPaddedIntermediateCodec{}).Read(&pRaw, &out); err != nil || !bytes.Equal(out.Buf, encFrame) {
			return false, fmt.Sprintf("padded_intermediate encrypted pad=%d failed: err=%v len=%d", padLen, err, len(out.Buf))
		}
	}
	unencFrame := make([]byte, 20+20) // 8B zero + 8B msgID + 4B len(20) + 20B body
	binary.LittleEndian.PutUint32(unencFrame[16:20], 20)
	for padLen := 0; padLen < 16; padLen++ {
		var pRaw bytes.Buffer
		var ph [4]byte
		binary.LittleEndian.PutUint32(ph[:], uint32(len(unencFrame)+padLen))
		pRaw.Write(ph[:])
		pRaw.Write(unencFrame)
		if padLen > 0 {
			pRaw.Write(bytes.Repeat([]byte{0xCD}, padLen))
		}
		if err := (serverPaddedIntermediateCodec{}).Read(&pRaw, &out); err != nil || !bytes.Equal(out.Buf, unencFrame) {
			return false, fmt.Sprintf("padded_intermediate unencrypted pad=%d failed: err=%v len=%d", padLen, err, len(out.Buf))
		}
	}
	return true, "abridged(0x80/8MB-cap), intermediate(0x80000000), padded_intermediate(0..15B) ok"
}

var _ = errors.New

// HAProxy PROXY Protocol v2 12-byte binary signature: "\r\n\r\n\x00\r\nQUIT\n"
var proxyProtoV2Sig = [12]byte{0x0D, 0x0A, 0x0D, 0x0A, 0x00, 0x0D, 0x0A, 0x51, 0x55, 0x49, 0x54, 0x0A}

// mtConn wraps a raw TCP (or WebSocket NetConn) connection with auto-detected MTProto framing
// (Obfuscated2 + Abridged/Intermediate/PaddedIntermediate, or plain Abridged/Intermediate/PaddedIntermediate/Full)
// and serializes concurrent writes safely across RPC responses and server-pushed Updates.
type mtConn struct {
	raw            net.Conn
	r              io.Reader
	w              io.Writer
	codec          codec.Codec
	dcID           int
	realRemoteAddr net.Addr
	idleTimeoutNs  atomic.Int64
	writeMu        sync.Mutex
	readMu         sync.Mutex
	closed         chan struct{}
	once           sync.Once
}

var _ transport.Conn = (*mtConn)(nil)

type acceptOptions struct {
	handshakeTimeout time.Duration
	idleReadTimeout  time.Duration
	trustedProxyFn   func(net.Addr) bool
}

func acceptMTProtoConn(raw net.Conn) (*mtConn, string, error) {
	return acceptMTProtoConnWithOptions(raw, acceptOptions{})
}

func acceptMTProtoConnWithOptions(raw net.Conn, opts acceptOptions) (*mtConn, string, error) {
	hsTimeout := opts.handshakeTimeout
	if hsTimeout <= 0 {
		hsTimeout = defaultMTProtoHandshakeTimeout
	}
	idleTimeout := opts.idleReadTimeout
	if idleTimeout <= 0 {
		idleTimeout = defaultMTProtoIdleReadTimeout
	}

	_ = raw.SetReadDeadline(time.Now().Add(hsTimeout))
	defer func() { _ = raw.SetReadDeadline(time.Time{}) }()

	var stream io.Reader = raw
	var realRemote net.Addr

	// Optional PROXY Protocol v2 header (strictly gated by TRUSTED_PROXY_CIDRS).
	if opts.trustedProxyFn != nil && opts.trustedProxyFn(raw.RemoteAddr()) {
		var first [1]byte
		if _, err := io.ReadFull(raw, first[:]); err != nil {
			return nil, "", err
		}
		if first[0] == proxyProtoV2Sig[0] {
			var rest [15]byte
			if _, err := io.ReadFull(raw, rest[:]); err != nil {
				return nil, "", err
			}
			var hdr16 [16]byte
			hdr16[0] = first[0]
			copy(hdr16[1:], rest[:])
			if bytes.Equal(hdr16[:12], proxyProtoV2Sig[:]) {
				ver := hdr16[12] >> 4
				cmd := hdr16[12] & 0x0F
				famProto := hdr16[13]
				addrLen := int(binary.BigEndian.Uint16(hdr16[14:16]))
				if ver != 2 || addrLen > 2048 {
					return nil, "", fmt.Errorf("invalid proxy protocol v2 header")
				}
				addrBuf := make([]byte, addrLen)
				if addrLen > 0 {
					if _, err := io.ReadFull(raw, addrBuf); err != nil {
						return nil, "", err
					}
				}
				if cmd == 0x01 { // PROXY command
					switch famProto {
					case 0x11: // AF_INET + STREAM (TCP4)
						if len(addrBuf) >= 12 {
							ip := make(net.IP, 4)
							copy(ip, addrBuf[0:4])
							port := int(binary.BigEndian.Uint16(addrBuf[8:10]))
							realRemote = &net.TCPAddr{IP: ip, Port: port}
						}
					case 0x21: // AF_INET6 + STREAM (TCP6)
						if len(addrBuf) >= 36 {
							ip := make(net.IP, 16)
							copy(ip, addrBuf[0:16])
							port := int(binary.BigEndian.Uint16(addrBuf[32:34]))
							realRemote = &net.TCPAddr{IP: ip, Port: port}
						}
					}
				}
			} else {
				// Not PROXY v2: replay the 16 bytes read so far into normal MTProto detection.
				stream = io.MultiReader(bytes.NewReader(hdr16[:]), raw)
			}
		} else {
			stream = io.MultiReader(bytes.NewReader(first[:]), raw)
		}
	}

	var hdr [4]byte
	if _, err := io.ReadFull(stream, hdr[:1]); err != nil {
		return nil, "", err
	}

	wrap := func(r io.Reader, w io.Writer, c codec.Codec, dc int) *mtConn {
		mc := newMTConn(raw, r, w, c)
		mc.dcID = dc
		mc.realRemoteAddr = realRemote
		mc.setIdleTimeout(idleTimeout)
		return mc
	}

	// 1. Plain Abridged (0xEF)
	if hdr[0] == codec.AbridgedClientStart[0] {
		return wrap(stream, raw, serverAbridgedCodec{}, 0), "abridged", nil
	}

	if _, err := io.ReadFull(stream, hdr[1:4]); err != nil {
		return nil, "", err
	}

	// 2. Plain Intermediate (0xEEEEEEEE)
	if hdr == codec.IntermediateClientStart {
		return wrap(stream, raw, serverIntermediateCodec{}, 0), "intermediate", nil
	}

	// 3. Plain PaddedIntermediate (0xDDDDDDDD)
	if hdr == codec.PaddedIntermediateClientStart {
		return wrap(stream, raw, serverPaddedIntermediateCodec{}, 0), "padded_intermediate", nil
	}

	// 4. Drop plain HTTP probes silently (zero brand/protocol banner leak!)
	s4 := string(hdr[:])
	if s4 == "GET " || s4 == "POST" || s4 == "HEAD" || s4 == "OPTI" || s4 == "PUT " || s4 == "DELE" {
		return nil, "", fmt.Errorf("http probe rejected")
	}

	// 5. Try Obfuscated2 (64-byte AES-256-CTR init packet — default for official Telegram Desktop!)
	var init64 [64]byte
	copy(init64[:4], hdr[:])
	if _, err := io.ReadFull(stream, init64[4:]); err != nil {
		return nil, "", err
	}

	preConn := &prefixReadWriter{
		r: io.MultiReader(bytes.NewReader(init64[:]), stream),
		w: raw,
	}
	obfsRW, meta, err := obfuscated2.Accept(preConn, nil)
	if err == nil {
		reqDC := normalizeClientDC(int(int16(meta.DC)))
		switch meta.Protocol {
		case [4]byte{0xef, 0xef, 0xef, 0xef}:
			return wrap(obfsRW, obfsRW, serverAbridgedCodec{}, reqDC), "obfs2+abridged", nil
		case codec.IntermediateClientStart:
			return wrap(obfsRW, obfsRW, serverIntermediateCodec{}, reqDC), "obfs2+intermediate", nil
		case codec.PaddedIntermediateClientStart:
			return wrap(obfsRW, obfsRW, serverPaddedIntermediateCodec{}, reqDC), "obfs2+padded_intermediate", nil
		}
	}

	// 6. Fallback: Plain Full codec bounded to 8 MiB (replay all 64 bytes read so far)
	return wrap(io.MultiReader(bytes.NewReader(init64[:]), stream), raw, &serverFullCodec{}, 0), "full", nil
}

// serverFullCodec wraps codec.Full and enforces maxMTProtoPacketSize (8 MiB) BEFORE allocating memory (P0-D7).
type serverFullCodec struct {
	inner codec.Full
}

func (c *serverFullCodec) WriteHeader(w io.Writer) error { return c.inner.WriteHeader(w) }
func (c *serverFullCodec) ReadHeader(r io.Reader) error  { return c.inner.ReadHeader(r) }
func (c *serverFullCodec) Write(w io.Writer, b *bin.Buffer) error {
	if b.Len() > maxMTProtoPacketSize {
		return fmt.Errorf("full write invalid length: %d", b.Len())
	}
	return c.inner.Write(w, b)
}
func (c *serverFullCodec) Read(r io.Reader, b *bin.Buffer) error {
	var lenHdr [4]byte
	if _, err := io.ReadFull(r, lenHdr[:]); err != nil {
		return err
	}
	totalLen := int(binary.LittleEndian.Uint32(lenHdr[:]))
	// Full codec frame = 4B length + 4B seqno + payload + 4B crc32 (min 12 bytes, max maxMTProtoPacketSize + 12)
	if totalLen < 12 || totalLen > maxMTProtoPacketSize+12 {
		return fmt.Errorf("full read length out of bounds: %d", totalLen)
	}
	return c.inner.Read(io.MultiReader(bytes.NewReader(lenHdr[:]), r), b)
}

type prefixReadWriter struct {
	r io.Reader
	w io.Writer
}

func (p *prefixReadWriter) Read(b []byte) (int, error)  { return p.r.Read(b) }
func (p *prefixReadWriter) Write(b []byte) (int, error) { return p.w.Write(b) }

func newMTConn(raw net.Conn, r io.Reader, w io.Writer, c codec.Codec) *mtConn {
	mc := &mtConn{
		raw:    raw,
		r:      r,
		w:      w,
		codec:  c,
		closed: make(chan struct{}),
	}
	mc.idleTimeoutNs.Store(int64(defaultMTProtoIdleReadTimeout))
	return mc
}

func (c *mtConn) setIdleTimeout(d time.Duration) {
	if c == nil || d <= 0 {
		return
	}
	c.idleTimeoutNs.Store(int64(d))
}

func (c *mtConn) getIdleTimeout() time.Duration {
	if c == nil {
		return defaultMTProtoIdleReadTimeout
	}
	if ns := c.idleTimeoutNs.Load(); ns > 0 {
		return time.Duration(ns)
	}
	return defaultMTProtoIdleReadTimeout
}

func (c *mtConn) Send(ctx context.Context, b *bin.Buffer) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if ctx != nil {
		if dl, ok := ctx.Deadline(); ok {
			_ = c.raw.SetWriteDeadline(dl)
			defer func() { _ = c.raw.SetWriteDeadline(time.Time{}) }()
			return c.codec.Write(c.w, b)
		}
	}
	_ = c.raw.SetWriteDeadline(time.Now().Add(defaultMTProtoWriteTimeout))
	defer func() { _ = c.raw.SetWriteDeadline(time.Time{}) }()
	return c.codec.Write(c.w, b)
}

func (c *mtConn) Recv(ctx context.Context, b *bin.Buffer) error {
	c.readMu.Lock()
	defer c.readMu.Unlock()
	if ctx != nil {
		if dl, ok := ctx.Deadline(); ok {
			_ = c.raw.SetReadDeadline(dl)
			defer func() { _ = c.raw.SetReadDeadline(time.Time{}) }()
			return c.codec.Read(c.r, b)
		}
	}
	idle := c.getIdleTimeout()
	_ = c.raw.SetReadDeadline(time.Now().Add(idle))
	defer func() { _ = c.raw.SetReadDeadline(time.Time{}) }()
	return c.codec.Read(c.r, b)
}

func (c *mtConn) Close() error {
	var err error
	c.once.Do(func() {
		close(c.closed)
		err = c.raw.Close()
	})
	return err
}

func (c *mtConn) LocalAddr() net.Addr { return c.raw.LocalAddr() }
func (c *mtConn) RemoteAddr() net.Addr {
	if c.realRemoteAddr != nil {
		return c.realRemoteAddr
	}
	return c.raw.RemoteAddr()
}
