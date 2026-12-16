package mtproto

import (
	"bytes"
	"context"
	"encoding/binary"
	"hash/crc32"
	"os"
	"path/filepath"
	"testing"

	"fadianbao/server/internal/config"
	"fadianbao/server/internal/models"
)

func makeMTProtoPNGBomb(w, h uint32) []byte {
	var out bytes.Buffer
	out.Write([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'})
	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:4], w)
	binary.BigEndian.PutUint32(ihdr[4:8], h)
	ihdr[8] = 8
	ihdr[9] = 2
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], 13)
	out.Write(lenBuf[:])
	out.WriteString("IHDR")
	out.Write(ihdr)
	crc := crc32.ChecksumIEEE(append([]byte("IHDR"), ihdr...))
	binary.BigEndian.PutUint32(lenBuf[:], crc)
	out.Write(lenBuf[:])
	return out.Bytes()
}

func TestRound19GatekeeperP0AvatarStrippedThumbBombGuard(t *testing.T) {
	mediaDir := t.TempDir()
	gw := &Gateway{cfg: config.Config{MediaDir: mediaDir}}

	bombPath := filepath.Join(mediaDir, "bomb_avatar.png")
	if err := os.WriteFile(bombPath, makeMTProtoPNGBomb(50000, 50000), 0o644); err != nil {
		t.Fatalf("write bomb: %v", err)
	}
	mf := &models.MediaFile{
		FileID:     "m_bomb_test",
		MimeType:   "image/png",
		StorageKey: "bomb_avatar.png",
	}
	if thumb := gw.avatarStrippedThumb(context.Background(), mf); thumb != nil {
		t.Fatalf("P0-1 REGRESSION: avatarStrippedThumb decoded oversize bomb and returned %d bytes", len(thumb))
	}
}
