package mtproto

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"testing"

	"github.com/gotd/td/tg"
)

func TestAvailableReactionsOfficialCenterIconAlignment(t *testing.T) {
	gw, _, _, _, _, _, _ := newTestGateway(t)

	// 1. Legacy hash 400101 MUST trigger a full refresh so existing Windows/Android/iOS installs auto-upgrade.
	legacyRes := gw.buildAvailableReactions(2, 400101)
	avail, ok := legacyRes.(*tg.MessagesAvailableReactions)
	if !ok {
		t.Fatalf("expected full MessagesAvailableReactions for legacy hash 400101, got %T", legacyRes)
	}
	if avail.Hash != fdbAvailableReactionsHash || avail.Hash == 400101 {
		t.Fatalf("expected bumped hash %d (!= 400101), got %d", fdbAvailableReactionsHash, avail.Hash)
	}
	if len(avail.Reactions) != len(builtinReactionsList) || len(avail.Reactions) != 18 {
		t.Fatalf("expected 18 canonical reactions, got %d", len(avail.Reactions))
	}

	// 2. Current hash returns NotModified.
	if nm := gw.buildAvailableReactions(2, fdbAvailableReactionsHash); func() bool { _, ok := nm.(*tg.MessagesAvailableReactionsNotModified); return !ok }() {
		t.Fatalf("expected MessagesAvailableReactionsNotModified for current hash %d, got %T", fdbAvailableReactionsHash, nm)
	}

	// 3. Exact semantic DocID checks for key reactions (prevent 👍->👋 and ❤️->❤️‍🔥 regressions).
	wantSemantics := map[string][2]int64{
		"👍":  {900611, 905001},
		"❤️": {900601, 905002},
		"🔥":  {900708, 905003},
		"😂":  {900501, 905004},
		"😮":  {900527, 905005},
		"😢":  {900525, 905006},
		"🎉":  {900714, 905007},
		"👏":  {900613, 905008},
		"🙏":  {900615, 905009},
		"👎":  {900612, 905010},
		"💯":  {900707, 905011},
		"👌":  {900617, 905012},
	}

	availSet := make(map[string]tg.AvailableReaction, len(avail.Reactions))
	stickerFS := BuiltinStickersFS()
	for _, ar := range avail.Reactions {
		availSet[ar.Reaction] = ar

		selDoc, ok := ar.SelectAnimation.(*tg.Document)
		if !ok || selDoc == nil {
			t.Fatalf("reaction %s missing SelectAnimation document", ar.Reaction)
		}
		centerCls, hasCenter := ar.GetCenterIcon()
		if !hasCenter {
			t.Fatalf("reaction %s missing required CenterIcon (breaks Android/iOS)", ar.Reaction)
		}
		centerDoc, ok := centerCls.(*tg.Document)
		if !ok || centerDoc == nil {
			t.Fatalf("reaction %s CenterIcon not *tg.Document", ar.Reaction)
		}
		if centerDoc.ID == selDoc.ID {
			t.Fatalf("reaction %s CenterIcon.ID (%d) must not equal full-bleed SelectAnimation.ID", ar.Reaction, centerDoc.ID)
		}
		if want, checked := wantSemantics[ar.Reaction]; checked {
			if selDoc.ID != want[0] || centerDoc.ID != want[1] {
				t.Fatalf("reaction %s doc mismatch: got select=%d center=%d, want select=%d center=%d",
					ar.Reaction, selDoc.ID, centerDoc.ID, want[0], want[1])
			}
		}

		// Verify MTProto RAM lookup + HTTP BuiltinStickersFS parity.
		rawMT, okMT := lookupBuiltinStickerBytes(centerDoc.ID)
		if !okMT || len(rawMT) == 0 || int64(len(rawMT)) != centerDoc.Size {
			t.Fatalf("reaction %s centerDoc %d missing or size mismatch (raw=%d doc.Size=%d)", ar.Reaction, centerDoc.ID, len(rawMT), centerDoc.Size)
		}
		rawHTTP, err := fs.ReadFile(stickerFS, fmt.Sprintf("%d.tgs", centerDoc.ID))
		if err != nil || !bytes.Equal(rawHTTP, rawMT) {
			t.Fatalf("reaction %s BuiltinStickersFS(%d.tgs) mismatch: err=%v", ar.Reaction, centerDoc.ID, err)
		}

		// Decompress and verify canonical 50%-centered Lottie Precomp transform.
		gr, err := gzip.NewReader(bytes.NewReader(rawMT))
		if err != nil {
			t.Fatalf("reaction %s centerDoc %d invalid gzip: %v", ar.Reaction, centerDoc.ID, err)
		}
		jsonBytes, err := io.ReadAll(gr)
		_ = gr.Close()
		if err != nil {
			t.Fatalf("reaction %s centerDoc %d gzip read: %v", ar.Reaction, centerDoc.ID, err)
		}
		var lottie map[string]any
		if err := json.Unmarshal(jsonBytes, &lottie); err != nil {
			t.Fatalf("reaction %s centerDoc %d invalid JSON: %v", ar.Reaction, centerDoc.ID, err)
		}
		layers, _ := lottie["layers"].([]any)
		if len(layers) != 1 {
			t.Fatalf("reaction %s centerDoc %d expected 1 wrapper Precomp layer, got %d", ar.Reaction, centerDoc.ID, len(layers))
		}
		wrap := layers[0].(map[string]any)
		if wrap["ty"].(float64) != 0 {
			t.Fatalf("reaction %s centerDoc %d wrapper layer ty=%v, want 0 (Precomp)", ar.Reaction, centerDoc.ID, wrap["ty"])
		}
		ks := wrap["ks"].(map[string]any)
		scaleK := ks["s"].(map[string]any)["k"].([]any)
		posK := ks["p"].(map[string]any)["k"].([]any)
		ancK := ks["a"].(map[string]any)["k"].([]any)
		if scaleK[0].(float64) != 50 || scaleK[1].(float64) != 50 {
			t.Fatalf("reaction %s centerDoc %d expected scale [50,50], got %v", ar.Reaction, centerDoc.ID, scaleK)
		}
		if posK[0].(float64) != 256 || posK[1].(float64) != 256 || ancK[0].(float64) != 256 || ancK[1].(float64) != 256 {
			t.Fatalf("reaction %s centerDoc %d expected center (256,256), got p=%v a=%v", ar.Reaction, centerDoc.ID, posK, ancK)
		}
		refID, _ := wrap["refId"].(string)
		assets, _ := lottie["assets"].([]any)
		foundAsset := false
		for _, a := range assets {
			if am, ok := a.(map[string]any); ok && am["id"] == refID {
				if al, ok := am["layers"].([]any); ok && len(al) > 0 {
					foundAsset = true
				}
			}
		}
		if !foundAsset {
			t.Fatalf("reaction %s centerDoc %d missing precomp asset %q with original layers", ar.Reaction, centerDoc.ID, refID)
		}
	}

	// 4. Verify TopReactions is 100% a subset of AvailableReactions (zero "Reaction not found!").
	top := gw.handleMessagesGetTopReactions(&tg.MessagesGetTopReactionsRequest{Limit: 20})
	for _, r := range top.Reactions {
		re, ok := r.(*tg.ReactionEmoji)
		if !ok {
			continue
		}
		if _, exists := availSet[re.Emoticon]; !exists {
			t.Fatalf("TopReaction %q is missing from AvailableReactions!", re.Emoticon)
		}
	}
}
