package mtproto

import (
	"context"
	"crypto/aes"
	"crypto/rand"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"fadianbao/server/internal/api"
	"fadianbao/server/internal/models"

	"github.com/gotd/ige"
	"github.com/gotd/td/bin"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"golang.org/x/crypto/bcrypt"
)

func (g *Gateway) handleAuthRPC(r *reqCtx, id uint32) (bin.Encoder, bool, error) {
	switch id {
	case tg.AuthBindTempAuthKeyRequestTypeID:
		var req tg.AuthBindTempAuthKeyRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		return g.handleBindTempAuthKey(r, &req)

	case tg.AuthDropTempAuthKeysRequestTypeID:
		var req tg.AuthDropTempAuthKeysRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		g.dropTempAuthKeys(r.ctx, r.session, req.ExceptAuthKeys)
		return &tg.BoolTrue{}, true, nil

	case tg.AuthExportAuthorizationRequestTypeID:
		u, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.AuthExportAuthorizationRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		rawTok := make([]byte, 24)
		if _, err := rand.Read(rawTok); err != nil {
			return nil, true, tgerr.New(500, "AUTH_EXPORT_FAILED")
		}
		tokKey := hex.EncodeToString(rawTok)
		tgID := g.idMap.RegisterUser(u)
		g.saveAuthExport(tokKey, u.UID, tgID)
		return &tg.AuthExportedAuthorization{
			ID:    tgID,
			Bytes: rawTok,
		}, true, nil

	case tg.AuthImportAuthorizationRequestTypeID:
		var req tg.AuthImportAuthorizationRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		tokKey := hex.EncodeToString(req.Bytes)
		uid, expectedID, ok := g.consumeAuthExport(tokKey)
		if !ok || (req.ID != 0 && expectedID != 0 && req.ID != expectedID) {
			return nil, true, tgerr.New(400, "AUTH_BYTES_INVALID")
		}
		u, err := g.store.GetUserByUID(r.ctx, uid)
		if err != nil || u == nil || u.Status != "active" {
			return nil, true, tgerr.New(401, "AUTH_KEY_UNREGISTERED")
		}
		g.bindSessionUser(r.ctx, r.session, u.UID)
		return &tg.AuthAuthorization{
			User: g.mapUser(r.ctx, u, u.UID, true),
		}, true, nil

	case tg.AuthSendCodeRequestTypeID:
		var req tg.AuthSendCodeRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		return &tg.AuthSentCode{
			Type:          &tg.AuthSentCodeTypeApp{Length: 6},
			PhoneCodeHash: "fdb-login",
			Timeout:       300,
		}, true, nil

	case tg.AuthSignInRequestTypeID:
		var req tg.AuthSignInRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		login := strings.TrimSpace(req.PhoneNumber)
		password := req.PhoneCode
		if login == "" || password == "" {
			return nil, true, tgerr.New(400, "PHONE_CODE_INVALID")
		}
		u, err := g.store.GetUserByUsernameOrPhone(r.ctx, login)
		if err != nil || u == nil {
			return nil, true, tgerr.New(400, "PHONE_NUMBER_UNOCCUPIED")
		}
		if u.Status != "active" {
			return nil, true, tgerr.New(400, "PHONE_NUMBER_BANNED")
		}
		if err := bcrypt.CompareHashAndPassword([]byte(u.PasswordHash), []byte(password)); err != nil {
			return nil, true, tgerr.New(400, "PHONE_CODE_INVALID")
		}
		g.bindSessionUser(r.ctx, r.session, u.UID)
		return &tg.AuthAuthorization{
			User: g.mapUser(r.ctx, u, u.UID, true),
		}, true, nil

	case tg.AuthSignUpRequestTypeID:
		var req tg.AuthSignUpRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		username := strings.TrimSpace(req.PhoneNumber)
		inviteCode := strings.TrimSpace(strings.TrimPrefix(req.PhoneCodeHash, "fdb-signup:"))
		nickname := strings.TrimSpace(req.FirstName)
		password := req.LastName
		if username == "" {
			return nil, true, tgerr.New(400, "PHONE_NUMBER_INVALID")
		}
		if len(password) < 6 {
			return nil, true, tgerr.New(400, "PASSWORD_TOO_SHORT")
		}
		if g.apiSrv == nil {
			return nil, true, tgerr.New(500, "SIGNUP_SERVICE_UNAVAILABLE")
		}
		res, err := g.apiSrv.RegisterUserWithInvite(r.ctx, api.RegisterInput{
			Username:   username,
			Nickname:   nickname,
			Password:   password,
			InviteCode: inviteCode,
		})
		if err != nil {
			var regErr *api.RegisterError
			if errors.As(err, &regErr) {
				switch {
				case strings.Contains(regErr.Message, "已被占用"):
					return nil, true, tgerr.New(400, "PHONE_NUMBER_OCCUPIED")
				case strings.Contains(regErr.Message, "需要填写管理员邀请码"):
					return nil, true, tgerr.New(400, "INVITE_REQUIRED")
				case strings.Contains(regErr.Message, "邀请码"):
					return nil, true, tgerr.New(400, "INVITE_HASH_INVALID")
				case strings.Contains(regErr.Message, "关闭自助注册"), strings.Contains(regErr.Message, "仅允许管理员创建"):
					return nil, true, tgerr.New(403, "SIGNUP_DISABLED")
				default:
					return nil, true, tgerr.New(400, "SIGNUP_FAILED")
				}
			}
			return nil, true, tgerr.New(400, "SIGNUP_FAILED")
		}
		g.idMap.RegisterUser(res.User)
		g.bindSessionUser(r.ctx, r.session, res.User.UID)
		return &tg.AuthAuthorization{
			User: g.mapUser(r.ctx, res.User, res.User.UID, true),
		}, true, nil

	case tg.AuthLogOutRequestTypeID:
		var req tg.AuthLogOutRequest
		_ = req.Decode(r.buf)
		g.bindSessionUser(r.ctx, r.session, "")
		return &tg.AuthLoggedOut{}, true, nil

	case tg.AuthExportLoginTokenRequestTypeID:
		var req tg.AuthExportLoginTokenRequest
		_ = req.Decode(r.buf)
		return nil, true, tgerr.New(400, "QR_LOGIN_DISABLED_USE_PASSWORD")

	case tg.AccountGetAuthorizationsRequestTypeID:
		u, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.AccountGetAuthorizationsRequest
		_ = req.Decode(r.buf)
		sessions, _ := g.store.ListSessions(r.ctx, u.UID)
		now := int(time.Now().Unix())
		auths := []tg.Authorization{
			{
				Current:       true,
				OfficialApp:   true,
				Hash:          0,
				DeviceModel:   "发电报原生桌面端",
				Platform:      "Windows",
				SystemVersion: "Windows x64",
				APIID:         2040,
				AppName:       "FaDianBao",
				AppVersion:    "4.0.0",
				DateCreated:   now,
				DateActive:    now,
				IP:            "127.0.0.1",
				Country:       "私有加密节点",
			},
		}
		for _, s := range sessions {
			if s.RevokedAt != nil {
				continue
			}
			auths = append(auths, tg.Authorization{
				Hash:          g.idMap.AccessHash("sess", g.idMap.FileID(s.SessionID)),
				DeviceModel:   s.DeviceName,
				Platform:      s.Platform,
				SystemVersion: s.Platform,
				APIID:         2040,
				AppName:       "发电报",
				AppVersion:    "3.4.2",
				DateCreated:   int(s.CreatedAt.Unix()),
				DateActive:    int(s.LastActiveAt.Unix()),
				IP:            s.IPAddr,
				Country:       "私有节点",
			})
		}
		return &tg.AccountAuthorizations{
			AuthorizationTTLDays: 365,
			Authorizations:       auths,
		}, true, nil

	case tg.AccountResetAuthorizationRequestTypeID:
		u, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.AccountResetAuthorizationRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		sessions, _ := g.store.ListSessions(r.ctx, u.UID)
		for _, s := range sessions {
			if s.RevokedAt != nil {
				continue
			}
			h := g.idMap.AccessHash("sess", g.idMap.FileID(s.SessionID))
			if h == req.Hash {
				_ = g.store.RevokeSession(r.ctx, u.UID, s.SessionID)
				if g.hub != nil {
					g.hub.KickSession(u.UID, s.SessionID, "revoked_by_user")
				}
				break
			}
		}
		return &tg.BoolTrue{}, true, nil
	}
	return nil, false, nil
}

// handleBindTempAuthKey implements MTProto 2.0 PFS temporary-to-permanent auth key binding
// (auth.bindTempAuthKey#cdd42a05). The inner payload is encrypted using MTProto v1 KDF
// (crypto.KeysV1 + AES-256-IGE + SHA1 msg_key) under the permanent auth key.
func (g *Gateway) handleBindTempAuthKey(r *reqCtx, req *tg.AuthBindTempAuthKeyRequest) (bin.Encoder, bool, error) {
	if r.session == nil || req.PermAuthKeyID == 0 {
		return nil, true, tgerr.New(400, "ENCRYPTED_MESSAGE_INVALID")
	}
	enc := req.EncryptedMessage
	// Wire format: perm_auth_key_id(8) + msg_key(16) + aes_ige_blocks(>=48, multiple of 16)
	if len(enc) < 24+48 || (len(enc)-24)%aes.BlockSize != 0 {
		return nil, true, tgerr.New(400, "ENCRYPTED_MESSAGE_INVALID")
	}
	encPermID := int64(binary.LittleEndian.Uint64(enc[0:8]))
	if encPermID != req.PermAuthKeyID {
		return nil, true, tgerr.New(400, "ENCRYPTED_MESSAGE_INVALID")
	}
	permEntry, ok := g.lookupAuthKey(r.ctx, req.PermAuthKeyID)
	if !ok || permEntry == nil {
		return nil, true, tgerr.New(400, "ENCRYPTED_MESSAGE_INVALID")
	}

	var msgKey bin.Int128
	copy(msgKey[:], enc[8:24])
	aesKey, aesIV := crypto.KeysV1(permEntry.Key.Value, msgKey)
	block, err := aes.NewCipher(aesKey[:])
	if err != nil {
		return nil, true, tgerr.New(400, "ENCRYPTED_MESSAGE_INVALID")
	}
	ct := enc[24:]
	plain := make([]byte, len(ct))
	ige.DecryptBlocks(block, aesIV[:], plain, ct)

	// Plaintext envelope: random(16) + msg_id(8) + seq_no(4) + msg_len(4) + body + padding(0..15)
	msgLen := int(binary.LittleEndian.Uint32(plain[28:32]))
	if msgLen < 40 || 32+msgLen > len(plain) || len(plain)-(32+msgLen) >= aes.BlockSize {
		return nil, true, tgerr.New(400, "ENCRYPTED_MESSAGE_INVALID")
	}
	expectedMsgKey := crypto.MessageKeyV1(plain[:32+msgLen])
	if subtle.ConstantTimeCompare(expectedMsgKey[:], msgKey[:]) != 1 {
		return nil, true, tgerr.New(400, "ENCRYPTED_MESSAGE_INVALID")
	}

	var inner crypto.BindAuthKeyInner
	innerBuf := &bin.Buffer{Buf: plain[32 : 32+msgLen]}
	if err := inner.Decode(innerBuf); err != nil {
		return nil, true, tgerr.New(400, "ENCRYPTED_MESSAGE_INVALID")
	}
	if inner.Nonce != req.Nonce ||
		inner.PermAuthKeyID != req.PermAuthKeyID ||
		inner.TempAuthKeyID != r.session.AuthKeyID64 ||
		inner.TempSessionID != r.session.SessionID {
		return nil, true, tgerr.New(400, "ENCRYPTED_MESSAGE_INVALID")
	}

	g.linkTempToPermKey(r.ctx, r.session, req.PermAuthKeyID)
	return &tg.BoolTrue{}, true, nil
}

func (g *Gateway) isUserOnline(uid string) bool {
	if g.hub != nil && g.hub.IsOnline(uid) {
		return true
	}
	g.mu.RLock()
	defer g.mu.RUnlock()
	return len(g.sessionsByUser[uid]) > 0
}

func (g *Gateway) mapUser(ctx context.Context, u *models.User, viewerUID string, isSelfOrFriend bool) *tg.User {
	tgID := g.idMap.RegisterUser(u)
	isSelf := viewerUID != "" && u.UID == viewerUID
	isContact := isSelf || isSelfOrFriend
	if !isContact && viewerUID != "" && g.store != nil {
		isContact = g.store.IsFriend(ctx, viewerUID, u.UID)
	}
	firstName := strings.TrimSpace(u.Nickname)
	if firstName == "" {
		firstName = u.Username
	}
	var status tg.UserStatusClass
	if g.isUserOnline(u.UID) {
		status = &tg.UserStatusOnline{Expires: int(time.Now().Unix()) + 300}
	} else if u.LastSeenAt != nil && !u.LastSeenAt.IsZero() {
		status = &tg.UserStatusOffline{WasOnline: int(u.LastSeenAt.Unix())}
	} else {
		status = &tg.UserStatusRecently{}
	}

	username := u.Username
	// Enforce allow_add_contact=false: hide non-friend usernames from regular members in groups
	if !isSelf && !isContact && viewerUID != "" && g.store != nil {
		if settings, err := g.store.GetSettings(ctx); err == nil {
			if !settings.Features.AllowAddContact {
				viewer, _ := g.store.GetUserByUID(ctx, viewerUID)
				if viewer == nil || !models.IsAdminRole(viewer.Role) || !settings.AdminBypassFlags {
					username = ""
				}
			}
		}
	}

	res := &tg.User{
		ID:         tgID,
		AccessHash: g.idMap.AccessHash("user", tgID),
		Self:       isSelf,
		Contact:    isContact && !isSelf,
		MutualContact: isContact && !isSelf,
		FirstName:  firstName,
		Username:   username,
		Phone:      u.Phone,
		Status:     status,
		Verified:   models.IsAdminRole(u.Role),
	}
	if fileID := extractMediaFileIDFromURL(u.AvatarURL); fileID != "" {
		pid := g.idMap.FileID(fileID)
		res.Photo = &tg.UserProfilePhoto{
			PhotoID: pid,
			DCID:    g.dcFromCtx(ctx),
		}
	}
	return res
}

func extractMediaFileIDFromURL(rawURL string) string {
	s := strings.TrimSpace(rawURL)
	if s == "" {
		return ""
	}
	if idx := strings.Index(s, "/api/v1/media/"); idx >= 0 {
		rest := s[idx+len("/api/v1/media/"):]
		if q := strings.IndexAny(rest, "?#/"); q >= 0 {
			rest = rest[:q]
		}
		return strings.TrimSpace(rest)
	}
	if !strings.Contains(s, "/") && len(s) >= 6 {
		return s
	}
	return ""
}
