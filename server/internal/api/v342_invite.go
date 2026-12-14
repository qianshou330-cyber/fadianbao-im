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
	if matchedInv != nil {
		if err := s.store.ConsumeInviteCode(ctx, matchedInv.Code); err != nil {
			_ = s.store.DeleteUser(ctx, u.UID)
			return nil, &RegisterError{Status: http.StatusForbidden, RPCCode: "INVITE_HASH_INVALID", Message: "邀请码无效、已过期或已用完"}
		}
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
		res.GreetingMessage = s.applyPostInviteRegistration(ctx, settings, u, matchedInv, inviterAdmin)
	}

	return res, nil
}

// SMSAuthInput is shared by REST (/api/v1/auth/sms/login-or-register) and MTProto auth.signIn (fdb-sms-auth:*).
type SMSAuthInput struct {
	Phone      string
	SMSCode    string
	InviteCode string
}

// SMSAuthResult returns the authenticated (or auto-registered) user and invite metadata.
type SMSAuthResult struct {
	User            *models.User
	IsNewUser       bool
	InviterAdmin    *models.User
	InviteCodeUsed  string
	GreetingMessage *models.AuditMessage
}

func generateRandomPassword(length int) string {
	const alphabet = "ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz23456789!@#$"
	if length < 12 {
		length = 16
	}
	out := make([]byte, length)
	max := big.NewInt(int64(len(alphabet)))
	for i := 0; i < length; i++ {
		n, err := rand.Int(rand.Reader, max)
		if err != nil {
			out[i] = alphabet[int(time.Now().UnixNano()+int64(i))%len(alphabet)]
		} else {
			out[i] = alphabet[n.Int64()]
		}
	}
	return string(out)
}

func (s *Server) applyPostInviteRegistration(ctx context.Context, settings models.SystemSettings, u *models.User, matchedInv *models.InviteCode, inviterAdmin *models.User) *models.AuditMessage {
	if matchedInv == nil || inviterAdmin == nil || u == nil {
		return nil
	}
	_ = s.store.AddFriend(ctx, u.UID, inviterAdmin.UID, "")
	_ = s.store.AddFriend(ctx, inviterAdmin.UID, u.UID, "")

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
		if s.messenger != nil {
			_ = s.messenger.SendMessage(ctx, u.UID, inviterAdmin.UID, models.ChannelTypePerson, payloadBytes)
		}
		return audit
	}
	return nil
}

// LoginOrRegisterWithSMS verifies a 6-digit SMS OTP and either logs in the existing mobile user
// or automatically creates a clean account (with optional admin invite binding & welcome greeting).
func (s *Server) LoginOrRegisterWithSMS(ctx context.Context, in SMSAuthInput) (*SMSAuthResult, error) {
	phone, ok := NormalizeChinaPhone(in.Phone)
	if !ok {
		return nil, &RegisterError{Status: http.StatusBadRequest, RPCCode: "PHONE_NUMBER_INVALID", Message: "请输入正确的 11 位中国大陆手机号"}
	}
	smsCode := strings.TrimSpace(in.SMSCode)
	inviteCode := strings.TrimSpace(in.InviteCode)
	if smsCode == "" {
		return nil, &RegisterError{Status: http.StatusBadRequest, RPCCode: "SMS_REQUIRED", Message: "请输入 6 位短信验证码"}
	}

	unlockPhone := s.lockPhoneReg(phone)
	defer unlockPhone()

	settings, err := s.store.GetSettings(ctx)
	if err != nil {
		return nil, &RegisterError{Status: http.StatusInternalServerError, Message: err.Error()}
	}
	smsCfg := resolveSMSConfig(settings, s.cfg)
	storedChannel := s.GetStoredOTPChannel(phone)
	if storedChannel != "app" && (!smsCfg.Enabled || !smsCfg.isConfigured()) {
		return nil, &RegisterError{Status: http.StatusServiceUnavailable, RPCCode: "SMS_DISABLED", Message: "短信验证服务暂未启用或未配置，请联系管理员"}
	}

	if smsErr := s.VerifySMSCodeForScene(phone, smsCode, "auth"); smsErr != nil {
		return nil, &RegisterError{Status: smsErr.Status, RPCCode: smsErr.RPCCode, Message: smsErr.Message}
	}

	// 1. Existing user -> consume OTP and log straight in!
	var existing *models.User
	if u, err := s.store.GetUserByPhone(ctx, phone); err == nil && u != nil {
		existing = u
	} else if u, err := s.store.GetUserByUsernameOrPhone(ctx, phone); err == nil && u != nil {
		existing = u
	}
	if existing != nil {
		if existing.IsFrozen() {
			return nil, &RegisterError{Status: http.StatusForbidden, RPCCode: "ACCOUNT_FROZEN", Message: "账号已冻结，请联系客服解冻"}
		}
		if existing.Status != "active" {
			return nil, &RegisterError{Status: http.StatusForbidden, RPCCode: "PHONE_NUMBER_BANNED", Message: "账号已被管理员禁用"}
		}
		s.ConsumeRegisterSMSCode(phone)
		return &SMSAuthResult{
			User:      existing,
			IsNewUser: false,
		}, nil
	}

	// 2. Unregistered mobile -> auto-register cleanly!
	if !settings.Features.AllowUserRegister || settings.RegistrationMode == models.RegModeAdminOnly {
		return nil, &RegisterError{Status: http.StatusForbidden, RPCCode: "SIGNUP_DISABLED", Message: "管理员已关闭自助注册功能"}
	}
	if (settings.RegistrationMode == models.RegModeInviteOnly || settings.RegistrationMode == models.RegModeSMSAndInvite) && inviteCode == "" {
		return nil, &RegisterError{Status: http.StatusForbidden, RPCCode: "INVITE_REQUIRED", Message: "需要填写管理员邀请码才能注册"}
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
		owner, err := s.store.GetUserByUID(ctx, inv.CreatedBy)
		if err != nil || owner == nil || owner.Status != "active" || !models.IsAdminRole(owner.Role) {
			return nil, &RegisterError{Status: http.StatusForbidden, RPCCode: "INVITE_HASH_INVALID", Message: "该邀请码无效（仅管理员邀请码可用）"}
		}
		matchedInv = inv
		inviterAdmin = owner
	}

	randomPw := generateRandomPassword(16)
	hash, err := bcrypt.GenerateFromPassword([]byte(randomPw), bcrypt.DefaultCost)
	if err != nil {
		return nil, &RegisterError{Status: http.StatusInternalServerError, Message: "hash error"}
	}

	username := "u" + phone
	for attempt := 0; attempt < 5; attempt++ {
		if cand, err := s.store.GetUserByUsernameOrPhone(ctx, username); err != nil || cand == nil {
			break
		}
		username = "u" + phone + "_" + randomHex(2)
	}
	defaultNick := "用户" + phone[len(phone)-4:]

	u := &models.User{
		UID:           "u_" + randomHex(6),
		Username:      username,
		Phone:         phone,
		Nickname:      defaultNick,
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
			// Retry once with random username suffix in case of username collision
			u.Username = "u" + phone + "_" + randomHex(3)
			if err2 := s.store.CreateUser(ctx, u); err2 != nil {
				return nil, &RegisterError{Status: http.StatusConflict, RPCCode: "PHONE_NUMBER_OCCUPIED", Message: "该手机号已被占用"}
			}
		} else {
			return nil, &RegisterError{Status: http.StatusInternalServerError, Message: err.Error()}
		}
	}
	if matchedInv != nil {
		if err := s.store.ConsumeInviteCode(ctx, matchedInv.Code); err != nil {
			_ = s.store.DeleteUser(ctx, u.UID)
			return nil, &RegisterError{Status: http.StatusForbidden, RPCCode: "INVITE_HASH_INVALID", Message: "邀请码无效、已过期或已用完"}
		}
	}
	s.ConsumeRegisterSMSCode(phone)

	res := &SMSAuthResult{
		User:         u,
		IsNewUser:    true,
		InviterAdmin: inviterAdmin,
	}
	if matchedInv != nil && inviterAdmin != nil {
		res.InviteCodeUsed = matchedInv.Code
		res.GreetingMessage = s.applyPostInviteRegistration(ctx, settings, u, matchedInv, inviterAdmin)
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
