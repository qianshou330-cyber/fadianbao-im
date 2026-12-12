package mtproto

import (
	"context"
	"testing"

	"fadianbao/server/internal/models"

	"github.com/gotd/td/tg"
)

func appConfigLookupStringArray(cfg *tg.HelpAppConfig, key string) ([]string, bool) {
	if cfg == nil {
		return nil, false
	}
	obj, ok := cfg.Config.(*tg.JSONObject)
	if !ok {
		return nil, false
	}
	for _, kv := range obj.Value {
		if kv.Key != key {
			continue
		}
		arr, ok := kv.Value.(*tg.JSONArray)
		if !ok {
			return nil, false
		}
		out := make([]string, 0, len(arr.Value))
		for _, item := range arr.Value {
			if s, ok := item.(*tg.JSONString); ok {
				out = append(out, s.Value)
			}
		}
		return out, true
	}
	return nil, false
}

func TestRound7MTProtoVoiceDedupIsolationAndInsecureHostsAppConfig(t *testing.T) {
	ctx := context.Background()
	gw, st, _ := newRound3TestGateway(t)

	u1, _ := st.GetUserByUsernameOrPhone(ctx, "test01")
	u2, _ := st.GetUserByUsernameOrPhone(ctx, "test02")
	_ = st.AddFriend(ctx, u1.UID, u2.UID, "")

	sess1 := newTestLiveSession(u1.UID, 71001, 71001)
	u2TGID := gw.idMap.RegisterUser(u2)
	peerU2 := &tg.InputPeerUser{UserID: u2TGID, AccessHash: gw.idMap.AccessHash("user", u2TGID)}

	// 1. Two consecutive identical-byte voice uploads via MTProto commitInputFileWithThumb & MessagesSendMedia
	// MUST allocate TWO distinct file_ids, storage keys, and MTProto doc_ids!
	identicalOgg := []byte("OggS\x00\x02\x00\x00\x00\x00\x00\x00\x00\x00consecutive-identical-voice-bytes-r7")

	sendVoice := func(uploadID, randID int64) (*tg.Document, string) {
		if _, err := callRPC(t, gw, sess1, &tg.UploadSaveFilePartRequest{
			FileID: uploadID, FilePart: 0, Bytes: identicalOgg,
		}); err != nil {
			t.Fatalf("UploadSaveFilePart(%d): %v", uploadID, err)
		}
		res, err := callRPC(t, gw, sess1, &tg.MessagesSendMediaRequest{
			Peer:     peerU2,
			RandomID: randID,
			Media: &tg.InputMediaUploadedDocument{
				File:     &tg.InputFile{ID: uploadID, Parts: 1, Name: "voice.ogg"},
				MimeType: "audio/ogg",
				Attributes: []tg.DocumentAttributeClass{
					&tg.DocumentAttributeFilename{FileName: "voice.ogg"},
					&tg.DocumentAttributeAudio{Voice: true, Duration: 2},
				},
			},
		})
		if err != nil {
			t.Fatalf("MessagesSendMedia(%d): %v", uploadID, err)
		}
		updates, ok := res.(*tg.Updates)
		if !ok {
			t.Fatalf("expected *tg.Updates, got %T", res)
		}
		for _, u := range updates.Updates {
			if nm, ok := u.(*tg.UpdateNewMessage); ok {
				if m, ok := nm.Message.(*tg.Message); ok {
					if md, ok := m.Media.(*tg.MessageMediaDocument); ok {
						if doc, ok := md.Document.(*tg.Document); ok {
							return doc, gw.idMap.ResolveGoFileID(doc.ID)
						}
					}
				}
			}
		}
		t.Fatalf("no Document returned for voice send %d", uploadID)
		return nil, ""
	}

	doc1, fid1 := sendVoice(88101, 98101)
	doc2, fid2 := sendVoice(88102, 98102)

	if fid1 == "" || fid2 == "" || fid1 == fid2 {
		t.Fatalf("MTProto voice uploads MUST produce distinct file_ids, got %q and %q", fid1, fid2)
	}
	if doc1.ID == doc2.ID {
		t.Fatalf("MTProto voice uploads MUST produce distinct doc_ids, both got %d", doc1.ID)
	}
	mf1, _ := st.GetMediaFile(ctx, fid1)
	mf2, _ := st.GetMediaFile(ctx, fid2)
	if mf1 == nil || mf2 == nil || mf1.StorageKey == mf2.StorageKey {
		t.Fatalf("expected distinct voice storage files, got %+v and %+v", mf1, mf2)
	}

	// Also test commitInputFileWithThumb directly for identical voice bytes
	if _, err := callRPC(t, gw, sess1, &tg.UploadSaveFilePartRequest{FileID: 88103, FilePart: 0, Bytes: identicalOgg}); err != nil {
		t.Fatal(err)
	}
	mf3, _, _, err := gw.commitInputFileWithThumb(ctx, u1.UID, &tg.InputFile{ID: 88103, Parts: 1, Name: "voice.ogg"}, nil, "voice", "audio/ogg")
	if err != nil {
		t.Fatalf("commitInputFileWithThumb voice #3: %v", err)
	}
	if mf3.FileID == fid1 || mf3.FileID == fid2 {
		t.Fatalf("commitInputFileWithThumb reused existing voice file_id %q", mf3.FileID)
	}

	// 2. help.getAppConfig emits fdb_miniapp_insecure_hosts as [] when empty, and deduplicated lowercase hosts when enabled
	cfgRes0, err := callRPC(t, gw, sess1, &tg.HelpGetAppConfigRequest{})
	if err != nil {
		t.Fatalf("HelpGetAppConfig (empty): %v", err)
	}
	hosts0, ok := appConfigLookupStringArray(cfgRes0.(*tg.HelpAppConfig), "fdb_miniapp_insecure_hosts")
	if !ok || len(hosts0) != 0 {
		t.Fatalf("expected empty fdb_miniapp_insecure_hosts array, got (%+v, %v)", hosts0, ok)
	}

	_ = st.CreateMiniApp(ctx, &models.MiniApp{
		Slug: "selfsigned_a", Title: "A", BotUsername: "selfsigned_a_bot",
		URL: "https://Legacy.Example.NET:8443/app", Enabled: true, AllowInsecureSSL: true, UseCompatProxy: true,
	})
	_ = st.CreateMiniApp(ctx, &models.MiniApp{
		Slug: "selfsigned_b", Title: "B", BotUsername: "selfsigned_b_bot",
		URL: "https://legacy.example.net/second", Enabled: true, AllowInsecureSSL: true, UseCompatProxy: true,
	})
	_ = st.CreateMiniApp(ctx, &models.MiniApp{
		Slug: "selfsigned_off", Title: "Off", BotUsername: "selfsigned_off_bot",
		URL: "https://disabled.example.net/", Enabled: false, AllowInsecureSSL: true, UseCompatProxy: true,
	})

	cfgRes1, err := callRPC(t, gw, sess1, &tg.HelpGetAppConfigRequest{})
	if err != nil {
		t.Fatalf("HelpGetAppConfig (populated): %v", err)
	}
	hosts1, ok := appConfigLookupStringArray(cfgRes1.(*tg.HelpAppConfig), "fdb_miniapp_insecure_hosts")
	if !ok || len(hosts1) != 1 || hosts1[0] != "legacy.example.net" {
		t.Fatalf("expected [legacy.example.net], got (%+v, %v)", hosts1, ok)
	}
}
