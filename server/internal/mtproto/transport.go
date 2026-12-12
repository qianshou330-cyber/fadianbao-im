package mtproto

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"sync"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/mtproxy/obfuscated2"
	"github.com/gotd/td/proto/codec"
	"github.com/gotd/td/transport"
)

const (
	defaultMTProtoHandshakeTimeout = 10 * time.Second
	defaultMTProtoIdleReadTimeout  = 90 * time.Second
	defaultMTProtoWriteTimeout     = 45 * time.Second
)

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
	idleTimeout    time.Duration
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
		mc.idleTimeout = idleTimeout
		return mc
	}

	// 1. Plain Abridged (0xEF)
	if hdr[0] == codec.AbridgedClientStart[0] {
		return wrap(stream, raw, &codec.Abridged{}, 0), "abridged", nil
	}

	if _, err := io.ReadFull(stream, hdr[1:4]); err != nil {
		return nil, "", err
	}

	// 2. Plain Intermediate (0xEEEEEEEE)
	if hdr == codec.IntermediateClientStart {
		return wrap(stream, raw, &codec.Intermediate{}, 0), "intermediate", nil
	}

	// 3. Plain PaddedIntermediate (0xDDDDDDDD)
	if hdr == codec.PaddedIntermediateClientStart {
		return wrap(stream, raw, &codec.PaddedIntermediate{}, 0), "padded_intermediate", nil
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
			return wrap(obfsRW, obfsRW, &codec.Abridged{}, reqDC), "obfs2+abridged", nil
		case codec.IntermediateClientStart:
			return wrap(obfsRW, obfsRW, &codec.Intermediate{}, reqDC), "obfs2+intermediate", nil
		case codec.PaddedIntermediateClientStart:
			return wrap(obfsRW, obfsRW, &codec.PaddedIntermediate{}, reqDC), "obfs2+padded_intermediate", nil
		}
	}

	// 6. Fallback: Plain Full codec (replay all 64 bytes read so far)
	return wrap(io.MultiReader(bytes.NewReader(init64[:]), stream), raw, &codec.Full{}, 0), "full", nil
}

type prefixReadWriter struct {
	r io.Reader
	w io.Writer
}

func (p *prefixReadWriter) Read(b []byte) (int, error)  { return p.r.Read(b) }
func (p *prefixReadWriter) Write(b []byte) (int, error) { return p.w.Write(b) }

func newMTConn(raw net.Conn, r io.Reader, w io.Writer, c codec.Codec) *mtConn {
	return &mtConn{
		raw:         raw,
		r:           r,
		w:           w,
		codec:       c,
		idleTimeout: defaultMTProtoIdleReadTimeout,
		closed:      make(chan struct{}),
	}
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
	idle := c.idleTimeout
	if idle <= 0 {
		idle = defaultMTProtoIdleReadTimeout
	}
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
