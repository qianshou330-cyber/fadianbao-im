package mtproto

import (
	"context"
	"errors"
	"strings"
	"time"

	"fadianbao/server/internal/api"
	"fadianbao/server/internal/models"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"golang.org/x/crypto/bcrypt"
)

func (g *Gateway) handleAuthRPC(r *reqCtx, id uint32) (bin.Encoder, bool, error) {
	switch id {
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
		_ = g.store.DeleteMTProtoAuthKey(r.ctx, r.session.AuthKeyID64)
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
		if _, err := g.requireAuth(r); err != nil {
			return nil, true, err
		}
		var req tg.AccountResetAuthorizationRequest
		_ = req.Decode(r.buf)
		return &tg.BoolTrue{}, true, nil
	}
	return nil, false, nil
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
			DCID:    g.dcID,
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
