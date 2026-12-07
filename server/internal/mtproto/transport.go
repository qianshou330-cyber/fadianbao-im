package mtproto

import (
	"bytes"
	"context"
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

// mtConn wraps a raw TCP connection with auto-detected MTProto framing
// (Obfuscated2 + Abridged/Intermediate/PaddedIntermediate, or plain Abridged/Intermediate/PaddedIntermediate/Full)
// and serializes concurrent writes safely across RPC responses and server-pushed Updates.
type mtConn struct {
	raw     net.Conn
	r       io.Reader
	w       io.Writer
	codec   codec.Codec
	dcID    int
	writeMu sync.Mutex
	readMu  sync.Mutex
	closed  chan struct{}
	once    sync.Once
}

var _ transport.Conn = (*mtConn)(nil)

func acceptMTProtoConn(raw net.Conn) (*mtConn, string, error) {
	_ = raw.SetReadDeadline(time.Now().Add(15 * time.Second))
	defer func() { _ = raw.SetReadDeadline(time.Time{}) }()

	var hdr [4]byte
	if _, err := io.ReadFull(raw, hdr[:1]); err != nil {
		return nil, "", err
	}

	// 1. Plain Abridged (0xEF)
	if hdr[0] == codec.AbridgedClientStart[0] {
		return newMTConn(raw, raw, raw, &codec.Abridged{}), "abridged", nil
	}

	if _, err := io.ReadFull(raw, hdr[1:4]); err != nil {
		return nil, "", err
	}

	// 2. Plain Intermediate (0xEEEEEEEE)
	if hdr == codec.IntermediateClientStart {
		return newMTConn(raw, raw, raw, &codec.Intermediate{}), "intermediate", nil
	}

	// 3. Plain PaddedIntermediate (0xDDDDDDDD)
	if hdr == codec.PaddedIntermediateClientStart {
		return newMTConn(raw, raw, raw, &codec.PaddedIntermediate{}), "padded_intermediate", nil
	}

	// 4. Reject plain HTTP probes cleanly
	s4 := string(hdr[:])
	if s4 == "GET " || s4 == "POST" || s4 == "HEAD" || s4 == "OPTI" {
		_, _ = raw.Write([]byte("HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: 21\r\nConnection: close\r\n\r\nFaDianBao MTProto 2.0"))
		return nil, "", fmt.Errorf("http probe rejected")
	}

	// 5. Try Obfuscated2 (64-byte AES-256-CTR init packet — default for official Telegram Desktop!)
	var init64 [64]byte
	copy(init64[:4], hdr[:])
	if _, err := io.ReadFull(raw, init64[4:]); err != nil {
		return nil, "", err
	}

	preConn := &prefixReadWriter{
		r: io.MultiReader(bytes.NewReader(init64[:]), raw),
		w: raw,
	}
	obfsRW, meta, err := obfuscated2.Accept(preConn, nil)
	if err == nil {
		reqDC := int(int16(meta.DC))
		if reqDC < 0 {
			reqDC = -reqDC
		}
		// Strip test-mode offset (10000) if a client sends test DC ID
		if reqDC > 10000 {
			reqDC -= 10000
		}
		switch meta.Protocol {
		case [4]byte{0xef, 0xef, 0xef, 0xef}:
			c := newMTConn(raw, obfsRW, obfsRW, &codec.Abridged{})
			c.dcID = reqDC
			return c, "obfs2+abridged", nil
		case codec.IntermediateClientStart:
			c := newMTConn(raw, obfsRW, obfsRW, &codec.Intermediate{})
			c.dcID = reqDC
			return c, "obfs2+intermediate", nil
		case codec.PaddedIntermediateClientStart:
			c := newMTConn(raw, obfsRW, obfsRW, &codec.PaddedIntermediate{})
			c.dcID = reqDC
			return c, "obfs2+padded_intermediate", nil
		}
	}

	// 6. Fallback: Plain Full codec (replay all 64 bytes read so far)
	return newMTConn(raw, io.MultiReader(bytes.NewReader(init64[:]), raw), raw, &codec.Full{}), "full", nil
}

type prefixReadWriter struct {
	r io.Reader
	w io.Writer
}

func (p *prefixReadWriter) Read(b []byte) (int, error)  { return p.r.Read(b) }
func (p *prefixReadWriter) Write(b []byte) (int, error) { return p.w.Write(b) }

func newMTConn(raw net.Conn, r io.Reader, w io.Writer, c codec.Codec) *mtConn {
	return &mtConn{
		raw:    raw,
		r:      r,
		w:      w,
		codec:  c,
		closed: make(chan struct{}),
	}
}

func (c *mtConn) Send(ctx context.Context, b *bin.Buffer) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if dl, ok := ctx.Deadline(); ok {
		_ = c.raw.SetWriteDeadline(dl)
		defer func() { _ = c.raw.SetWriteDeadline(time.Time{}) }()
	} else {
		_ = c.raw.SetWriteDeadline(time.Now().Add(20 * time.Second))
		defer func() { _ = c.raw.SetWriteDeadline(time.Time{}) }()
	}
	return c.codec.Write(c.w, b)
}

func (c *mtConn) Recv(ctx context.Context, b *bin.Buffer) error {
	c.readMu.Lock()
	defer c.readMu.Unlock()
	if dl, ok := ctx.Deadline(); ok {
		_ = c.raw.SetReadDeadline(dl)
		defer func() { _ = c.raw.SetReadDeadline(time.Time{}) }()
	}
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

func (c *mtConn) LocalAddr() net.Addr  { return c.raw.LocalAddr() }
func (c *mtConn) RemoteAddr() net.Addr { return c.raw.RemoteAddr() }
