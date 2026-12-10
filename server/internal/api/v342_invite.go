package api

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"strings"
	"time"

	"fadianbao/server/internal/models"
	"fadianbao/server/internal/store"
	"fadianbao/server/internal/wshub"

	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"
)

// RegisterInput is shared by both REST (/api/v1/auth/register) and MTProto (auth.signUp).
type RegisterInput struct {
	Username   string
	Phone      string
	SMSCode    string
	Nickname   string
	Password   string
	InviteCode string
}

// RegisterResult returns the newly created user, matched admin inviter (if any), and auto-greeting message.
type RegisterResult struct {
	User            *models.User
	InviterAdmin    *models.User
	InviteCodeUsed  string
	GreetingMessage *models.AuditMessage
}

// RegisterError carries an HTTP status code, optional MTProto RPCCode, and user-facing message for REST & MTProto.
type RegisterError struct {
	Status  int
	RPCCode string
	Message string
}

func (e *RegisterError) Error() string {
	return e.Message
}

func randomSixDigits() string {
	n, err := rand.Int(rand.Reader, big.NewInt(900000))
	if err != nil {
		return fmt.Sprintf("%06d", 100000+(time.Now().UnixNano()%900000))
	}
	return fmt.Sprintf("%06d", 100000+n.Int64())
}

func renderInviteGreeting(template string, newUser *models.User, code string) string {
	tpl := strings.TrimSpace(template)
	if tpl == "" {
		tpl = models.DefaultInviteGreetingTemplate
	}
	nick := strings.TrimSpace(newUser.Nickname)
	if nick == "" {
		nick = newUser.Username
	}
	r := strings.NewReplacer(
		"{nickname}", nick,
		"{username}", newUser.Username,
		"{code}", code,
	)
	return r.Replace(tpl)
}

// RegisterUserWithInvite validates commercial registration rules (SMS verification & admin-only invite codes),
// creates the member account, atomically consumes the SMS code & invite code, automatically establishes
// mutual friendship with the inviting admin (bypassing allow_add_contact=false), and sends an
// automatic greeting message from the newly registered user to that admin in real time.
func (s *Server) RegisterUserWithInvite(ctx context.Context, in RegisterInput) (*RegisterResult, error) {
	username := strings.TrimSpace(in.Username)
	nickname := strings.TrimSpace(in.Nickname)
	rawPhone := strings.TrimSpace(in.Phone)
	smsCode := strings.TrimSpace(in.SMSCode)
	inviteCode := strings.TrimSpace(in.InviteCode)

	phone := ""
	if rawPhone != "" {
		norm, ok := NormalizeChinaPhone(rawPhone)
		if !ok {
			return nil, &RegisterError{Status: http.StatusBadRequest, RPCCode: "PHONE_NUMBER_INVALID", Message: "请输入正确的 11 位中国大陆手机号"}
		}
		phone = norm
	}
	if username == "" && phone != "" {
		username = phone
	}
	if username == "" || len(in.Password) < 6 {
		return nil, &RegisterError{Status: http.StatusBadRequest, RPCCode: "PASSWORD_TOO_SHORT", Message: "账号/手机号不能为空且密码至少 6 位"}
	}
	if nickname == "" {
		nickname = username
	}

	settings, err := s.store.GetSettings(ctx)
	if err != nil {
		return nil, &RegisterError{Status: http.StatusInternalServerError, Message: err.Error()}
	}
	if !settings.Features.AllowUserRegister {
		return nil, &RegisterError{Status: http.StatusForbidden, RPCCode: "SIGNUP_DISABLED", Message: "管理员已关闭自助注册功能"}
	}
	if settings.RegistrationMode == models.RegModeAdminOnly {
		return nil, &RegisterError{Status: http.StatusForbidden, RPCCode: "SIGNUP_DISABLED", Message: "当前仅允许管理员创建账号"}
	}

	// Serialize concurrent registration attempts for the same phone to prevent SMS replay / duplicate races.
	if phone != "" {
		unlockPhone := s.lockPhoneReg(phone)
		defer unlockPhone()
	}

	smsVerified := false
	modeNeedsSMS := settings.RegistrationMode == models.RegModeSMSOpen || settings.RegistrationMode == models.RegModeSMSAndInvite
	if modeNeedsSMS {
		smsCfg := resolveSMSConfig(settings, s.cfg)
		if !smsCfg.Enabled || !smsCfg.isConfigured() {
			return nil, &RegisterError{Status: http.StatusServiceUnavailable, RPCCode: "SMS_DISABLED", Message: "短信验证服务暂未启用或未配置，请联系管理员"}
		}
		if phone == "" || smsCode == "" {
			return nil, &RegisterError{Status: http.StatusBadRequest, RPCCode: "SMS_REQUIRED", Message: "请先输入手机号并填写 6 位短信验证码"}
		}
		if smsErr := s.VerifyRegisterSMSCode(phone, smsCode); smsErr != nil {
			return nil, &RegisterError{Status: smsErr.Status, RPCCode: smsErr.RPCCode, Message: smsErr.Message}
		}
		smsVerified = true
	} else if phone != "" && smsCode != "" {
		// Optional SMS verification even if registration_mode is open/invite_only
		if smsErr := s.VerifyRegisterSMSCode(phone, smsCode); smsErr != nil {
			return nil, &RegisterError{Status: smsErr.Status, RPCCode: smsErr.RPCCode, Message: smsErr.Message}
		}
		smsVerified = true
	}

	if (settings.RegistrationMode == models.RegModeInviteOnly || settings.RegistrationMode == models.RegModeSMSAndInvite) && inviteCode == "" {
		return nil, &RegisterError{Status: http.StatusForbidden, RPCCode: "INVITE_REQUIRED", Message: "需要填写管理员邀请码才能注册"}
	}

	if phone != "" {
		if existing, err := s.store.GetUserByUsernameOrPhone(ctx, phone); err == nil && existing != nil {
			return nil, &RegisterError{Status: http.StatusConflict, RPCCode: "PHONE_NUMBER_OCCUPIED", Message: "该手机号已被注册"}
		}
		if existing, err := s.store.GetUserByPhone(ctx, phone); err == nil && existing != nil {
			return nil, &RegisterError{Status: http.StatusConflict, RPCCode: "PHONE_NUMBER_OCCUPIED", Message: "该手机号已被注册"}
		}
	}

	var matchedInv *models.InviteCode
	var inviterAdmin *models.User

	if inviteCode != "" {
		inv, err := s.store.GetInviteCode(ctx, inviteCode)
		if err != nil || inv == nil || !inv.Enabled || inv.UsedCount >= inv.MaxUses {
			return nil, &RegisterError{Status: http.StatusForbidden, RPCCode: "INVITE_HASH_INVALID", Message: "邀请码无效、已过期或已用完"}
		}
		if inv.ExpiresAt != nil && inv.ExpiresAt.Before(time.Now()) {
			return nil, &RegisterError{Status: http.StatusForbidden, RPCCode: "INVITE_HASH_INVALID", Message: "邀请码已过期"}
		}
		// Only active admins own valid invite codes; regular users have no invite codes.
		owner, err := s.store.GetUserByUID(ctx, inv.CreatedBy)
		if err != nil || owner == nil || owner.Status != "active" || !models.IsAdminRole(owner.Role) {
			return nil, &RegisterError{Status: http.StatusForbidden, RPCCode: "INVITE_HASH_INVALID", Message: "该邀请码无效（仅管理员邀请码可用）"}
		}
		matchedInv = inv
		inviterAdmin = owner
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(in.Password), bcrypt.DefaultCost)
	if err != nil {
		return nil, &RegisterError{Status: http.StatusInternalServerError, Message: "hash error"}
	}

	u := &models.User{
		UID:           "u_" + randomHex(6),
		Username:      username,
		Phone:         phone,
		Nickname:      nickname,
		PasswordHash:  string(hash),
		Role:          models.RoleMember,
		Status:        "active",
		OnlinePrivacy: "everyone",
	}
	if matchedInv != nil && inviterAdmin != nil {
		u.InvitedByUID = inviterAdmin.UID
		u.InvitedByCode = matchedInv.Code
	}

	if err := s.store.CreateUser(ctx, u); err != nil {
		if errors.Is(err, store.ErrConflict) {
			return nil, &RegisterError{Status: http.StatusConflict, RPCCode: "PHONE_NUMBER_OCCUPIED", Message: "该用户名或手机号已被占用"}
		}
		return nil, &RegisterError{Status: http.StatusInternalServerError, Message: err.Error()}
	}
	if smsVerified {
		s.ConsumeRegisterSMSCode(phone)
	}

	res := &RegisterResult{
		User:         u,
		InviterAdmin: inviterAdmin,
	}

	if matchedInv != nil && inviterAdmin != nil {
		res.InviteCodeUsed = matchedInv.Code
		// Consume invite code AFTER CreateUser succeeds so username conflicts never waste uses.
		if err := s.store.ConsumeInviteCode(ctx, matchedInv.Code); err != nil {
			// Best-effort: if concurrent race exhausted max_uses, still keep registration consistent.
			_ = err
		}
		// 1. Automatically establish mutual friendship with the admin (bypassing allow_add_contact=false).
		_ = s.store.AddFriend(ctx, u.UID, inviterAdmin.UID, "")

		// Push new user profile to online admin so admin client resolves name/avatar immediately.
		if s.hub != nil {
			uCopy := *u
			uCopy.PasswordHash = ""
			userPayload, _ := json.Marshal(map[string]any{
				"user":              uCopy,
				"auto_added_friend": true,
				"invite_code":       matchedInv.Code,
			})
			s.hub.PushToUIDs([]string{inviterAdmin.UID}, wshub.Event{
				Type:      "user.updated",
				FromUID:   u.UID,
				Payload:   userPayload,
				Timestamp: time.Now().UnixMilli(),
			})
		}

		// 2. Automatically send greeting DM from the newly registered user to the admin.
		greetingText := renderInviteGreeting(settings.InviteGreetingTemplate, u, matchedInv.Code)
		msgID := uuid.NewString()
		payloadMap := map[string]any{
			"type":              models.MsgTypeText,
			"text":              greetingText,
			"message_id":        msgID,
			"from_uid":          u.UID,
			"from_name":         u.Nickname,
			"from_username":     u.Username,
			"auto_added_friend": true,
			"invite_code":       matchedInv.Code,
			"sent_at":           time.Now().UTC().Format(time.RFC3339),
		}
		payloadBytes, _ := json.Marshal(payloadMap)
		audit := &models.AuditMessage{
			MessageID:   msgID,
			ChannelID:   auditChannelKey(u.UID, inviterAdmin.UID, models.ChannelTypePerson),
			ChannelType: models.ChannelTypePerson,
			FromUID:     u.UID,
			MsgType:     models.MsgTypeText,
			PayloadJSON: string(payloadBytes),
		}
		if err := s.store.SaveAuditMessage(ctx, audit); err == nil {
			res.GreetingMessage = audit
			if s.messenger != nil {
				_ = s.messenger.SendMessage(ctx, u.UID, inviterAdmin.UID, models.ChannelTypePerson, payloadBytes)
			}
		}
	}

	return res, nil
}

// handleMyInviteCode returns the authenticated admin's personal 6-digit invite code.
// Regular members (non-admin) have NO invite codes and are strictly rejected with 403.
func (s *Server) handleMyInviteCode(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	u, err := s.store.GetUserByUID(r.Context(), claims.UID)
	if err != nil || u == nil {
		writeErr(w, http.StatusNotFound, "user not found")
		return
	}
	if !models.IsAdminRole(u.Role) {
		writeErr(w, http.StatusForbidden, "仅管理员拥有专属邀请码")
		return
	}
	primary, err := s.store.EnsureAdminInviteCode(r.Context(), u.UID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	allMine, _ := s.store.ListInviteCodesByCreator(r.Context(), u.UID)
	settings, _ := s.store.GetSettings(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{
		"invite":            primary,
		"invites":           allMine,
		"registration_mode": settings.RegistrationMode,
		"greeting_template": settings.InviteGreetingTemplate,
	})
}
