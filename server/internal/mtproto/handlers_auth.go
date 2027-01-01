package mtproto

import (
	"context"
	"crypto/aes"
	"crypto/rand"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/url"
	"strings"
	"time"

	"fadianbao/server/internal/api"
	"fadianbao/server/internal/models"
	"fadianbao/server/internal/store"
	"fadianbao/server/internal/wshub"

	"github.com/gotd/ige"
	"github.com/gotd/td/bin"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/proto"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"golang.org/x/crypto/bcrypt"
)

const (
	authSignInMaxFailuresPerMin = 15
	authSendCodeMaxPerIPPerMin  = 60
	authSendCodeMaxPerKeyPerMin = 30
	authRateWindow              = time.Minute
)

func (g *Gateway) sessionHash(sessionID string) int64 {
	id := fnvPositive64("sess", sessionID, 1_000_000, 900_000_000_000)
	return g.idMap.AccessHash("sess", id)
}

func (g *Gateway) remoteIP(r *reqCtx) string {
	if r == nil || r.session == nil {
		return ""
	}
	c := r.session.getConn()
	if c == nil || c.RemoteAddr() == nil {
		return ""
	}
	host, _, err := net.SplitHostPort(c.RemoteAddr().String())
	if err != nil {
		return c.RemoteAddr().String()
	}
	return host
}

func pruneTimestamps(list []time.Time, cutoff time.Time) []time.Time {
	n := 0
	for _, ts := range list {
		if ts.After(cutoff) {
			list[n] = ts
			n++
		}
	}
	return list[:n]
}

func (g *Gateway) checkSendCodeAllowed(ip, phone string) bool {
	if g.sendCodeLimiter == nil {
		return true
	}
	if ip != "" && !g.sendCodeLimiter.Allow("ip:"+ip, authRateWindow, authSendCodeMaxPerIPPerMin) {
		return false
	}
	if p := strings.ToLower(strings.TrimSpace(phone)); p != "" {
		if !g.sendCodeLimiter.Allow("user:"+p, authRateWindow, authSendCodeMaxPerKeyPerMin) {
			return false
		}
	}
	return true
}

func (g *Gateway) checkSignInAllowed(ip, login string) bool {
	if g.authFailLimiter == nil {
		return true
	}
	if ip != "" && g.authFailLimiter.Count("ip:"+ip, authRateWindow) >= authSignInMaxFailuresPerMin {
		return false
	}
	if u := strings.ToLower(strings.TrimSpace(login)); u != "" {
		if g.authFailLimiter.Count("user:"+u, authRateWindow) >= authSignInMaxFailuresPerMin {
			return false
		}
	}
	return true
}

func (g *Gateway) recordSignInFailure(ip, login string) {
	if g.authFailLimiter == nil {
		return
	}
	if ip != "" {
		g.authFailLimiter.Record("ip:"+ip, authRateWindow)
	}
	if u := strings.ToLower(strings.TrimSpace(login)); u != "" {
		g.authFailLimiter.Record("user:"+u, authRateWindow)
	}
}

func (g *Gateway) checkSignUpAllowed(ip string) bool {
	if ip == "" || g.signUpLimiter == nil {
		return true
	}
	return g.signUpLimiter.Allow("signup:"+ip, authRateWindow, 10)
}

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
		// P0-MTP-3: Unconfirmed (or missing/revoked) sessions MUST NOT export authorization to mint a fresh session.
		curSess, _, cErr := g.requireConfirmedSession(r.ctx, r.session, u.UID, "FRESH_CHANGE_AUTHORISATION_FORBIDDEN")
		if cErr != nil {
			return nil, true, cErr
		}
		rawTok := make([]byte, 24)
		if _, err := rand.Read(rawTok); err != nil {
			return nil, true, tgerr.New(500, "AUTH_EXPORT_FAILED")
		}
		tokKey := hex.EncodeToString(rawTok)
		tgID := g.idMap.RegisterUser(u)
		g.saveAuthExport(tokKey, u.UID, tgID, curSess.Unconfirmed)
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
		uid, expectedID, exportedUnconfirmed, ok := g.consumeAuthExport(tokKey)
		if !ok || (req.ID != 0 && expectedID != 0 && req.ID != expectedID) {
			return nil, true, tgerr.New(400, "AUTH_BYTES_INVALID")
		}
		u, err := g.store.GetUserByUID(r.ctx, uid)
		if err != nil || u == nil {
			return nil, true, tgerr.New(401, "AUTH_KEY_UNREGISTERED")
		}
		if u.IsFrozen() {
			return nil, true, tgerr.New(401, "USER_DEACTIVATED_BAN")
		}
		if u.Status != "active" {
			return nil, true, tgerr.New(401, "AUTH_KEY_UNREGISTERED")
		}
		g.bindSessionUser(r.ctx, r.session, u.UID)
		if err := g.recordImportedAuthSession(r, u.UID, exportedUnconfirmed); err != nil {
			g.bindSessionUser(r.ctx, r.session, "")
			return nil, true, tgerr.New(500, "AUTH_SESSION_SAVE_FAILED")
		}
		return &tg.AuthAuthorization{
			User: g.mapUser(r.ctx, u, u.UID, true),
		}, true, nil

	case tg.AuthSendCodeRequestTypeID:
		var req tg.AuthSendCodeRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		ip := g.remoteIP(r)
		if !g.checkSendCodeAllowed(ip, req.PhoneNumber) {
			return nil, true, tgerr.New(420, "FLOOD_WAIT_60")
		}
		rawPhone := strings.TrimSpace(req.PhoneNumber)
		lowPhone := strings.ToLower(rawPhone)
		mapSMSErr := func(smsErr *api.SMSError) error {
			rpcCode := smsErr.RPCCode
			if rpcCode == "" {
				rpcCode = "SMS_SEND_FAILED"
			}
			code := smsErr.Status
			if strings.HasPrefix(rpcCode, "FLOOD_WAIT_") {
				code = 420
			} else if rpcCode == "PHONE_NUMBER_OCCUPIED" || code == 409 {
				code = 400
			}
			return tgerr.New(code, rpcCode)
		}
		newCodeHashNonce := func() string {
			var b [8]byte
			_, _ = rand.Read(b[:])
			return hex.EncodeToString(b[:])
		}
		sendUnifiedAuthCode := func(mobile, inviteCode string, forceSMS bool) (bin.Encoder, bool, error) {
			if g.apiSrv == nil {
				return nil, true, tgerr.New(500, "SMS_SEND_FAILED")
			}
			res, smsErr := g.apiSrv.SendAuthCode(r.ctx, ip, mobile, forceSMS)
			if smsErr != nil {
				return nil, true, mapSMSErr(smsErr)
			}
			norm, _ := api.NormalizeChinaPhone(mobile)
			hash := "fdb-sms-auth:" + norm + "|" + strings.TrimSpace(inviteCode) + "|" + newCodeHashNonce()
			g.apiSrv.BindAuthCodeHash(norm, hash)
			out := &tg.AuthSentCode{
				PhoneCodeHash: hash,
				Timeout:       res.CooldownSec,
			}
			if res.DeliveryChannel == "app" {
				out.Type = &tg.AuthSentCodeTypeApp{Length: 6}
				if res.CanFallbackSMS {
					out.SetNextType(&tg.AuthCodeTypeSMS{})
				}
			} else {
				out.Type = &tg.AuthSentCodeTypeSMS{Length: 6}
			}
			return out, true, nil
		}
		if strings.HasPrefix(lowPhone, "sms-auth:") {
			rest := strings.TrimSpace(rawPhone[len("sms-auth:"):])
			mobile, inviteCode, _ := strings.Cut(rest, "|")
			return sendUnifiedAuthCode(strings.TrimSpace(mobile), strings.TrimSpace(inviteCode), false)
		}
		if strings.HasPrefix(lowPhone, "sms:") {
			rest := strings.TrimSpace(rawPhone[len("sms:"):])
			if strings.Contains(rest, "|") {
				mobile, inviteCode, _ := strings.Cut(rest, "|")
				return sendUnifiedAuthCode(strings.TrimSpace(mobile), strings.TrimSpace(inviteCode), false)
			}
			if g.apiSrv == nil {
				return nil, true, tgerr.New(500, "SMS_SEND_FAILED")
			}
			cooldown, smsErr := g.apiSrv.SendRegisterSMSCode(r.ctx, ip, rest)
			if smsErr != nil {
				return nil, true, mapSMSErr(smsErr)
			}
			norm, _ := api.NormalizeChinaPhone(rest)
			hash := "fdb-sms:" + norm + "|" + newCodeHashNonce()
			g.apiSrv.BindAuthCodeHash(norm, hash)
			return &tg.AuthSentCode{
				Type:          &tg.AuthSentCodeTypeSMS{Length: 6},
				PhoneCodeHash: hash,
				Timeout:       cooldown,
			}, true, nil
		}
		if norm, ok := api.NormalizeChinaPhone(rawPhone); ok {
			return sendUnifiedAuthCode(norm, "", false)
		}
		return &tg.AuthSentCode{
			Type:          &tg.AuthSentCodeTypeApp{Length: 6},
			PhoneCodeHash: "fdb-login",
			Timeout:       300,
		}, true, nil

	case tg.AuthResendCodeRequestTypeID:
		var req tg.AuthResendCodeRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		ip := g.remoteIP(r)
		mobile := strings.TrimSpace(req.PhoneNumber)
		inviteCode := ""
		if strings.HasPrefix(req.PhoneCodeHash, "fdb-sms-auth:") {
			rest := strings.TrimPrefix(req.PhoneCodeHash, "fdb-sms-auth:")
			parts := strings.SplitN(rest, "|", 3)
			if len(parts) > 0 && strings.TrimSpace(parts[0]) != "" {
				mobile = strings.TrimSpace(parts[0])
			}
			if len(parts) > 1 {
				inviteCode = strings.TrimSpace(parts[1])
			}
		} else if strings.HasPrefix(req.PhoneCodeHash, "fdb-sms:") {
			rest := strings.TrimPrefix(req.PhoneCodeHash, "fdb-sms:")
			parts := strings.SplitN(rest, "|", 2)
			if len(parts) > 0 && strings.TrimSpace(parts[0]) != "" {
				mobile = strings.TrimSpace(parts[0])
			}
		}
		if g.apiSrv == nil {
			return nil, true, tgerr.New(500, "SMS_SEND_FAILED")
		}
		res, smsErr := g.apiSrv.SendAuthCode(r.ctx, ip, mobile, true)
		if smsErr != nil {
			rpcCode := smsErr.RPCCode
			if rpcCode == "" {
				rpcCode = "SMS_SEND_FAILED"
			}
			code := smsErr.Status
			if strings.HasPrefix(rpcCode, "FLOOD_WAIT_") {
				code = 420
			} else if rpcCode == "PHONE_NUMBER_OCCUPIED" || code == 409 {
				code = 400
			}
			return nil, true, tgerr.New(code, rpcCode)
		}
		norm, _ := api.NormalizeChinaPhone(mobile)
		var nb [8]byte
		_, _ = rand.Read(nb[:])
		hash := "fdb-sms-auth:" + norm + "|" + inviteCode + "|" + hex.EncodeToString(nb[:])
		g.apiSrv.BindAuthCodeHash(norm, hash)
		return &tg.AuthSentCode{
			Type:          &tg.AuthSentCodeTypeSMS{Length: 6},
			PhoneCodeHash: hash,
			Timeout:       res.CooldownSec,
		}, true, nil

	case tg.AuthCancelCodeRequestTypeID:
		var req tg.AuthCancelCodeRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		hash := strings.TrimSpace(req.PhoneCodeHash)
		if hash == "" {
			return nil, true, tgerr.New(400, "PHONE_CODE_HASH_EMPTY")
		}
		mobile := strings.TrimSpace(req.PhoneNumber)
		if strings.HasPrefix(hash, "fdb-sms-auth:") {
			rest := strings.TrimPrefix(hash, "fdb-sms-auth:")
			parts := strings.SplitN(rest, "|", 3)
			if len(parts) > 0 && strings.TrimSpace(parts[0]) != "" {
				mobile = strings.TrimSpace(parts[0])
			}
		} else if strings.HasPrefix(hash, "fdb-sms:") {
			rest := strings.TrimPrefix(hash, "fdb-sms:")
			parts := strings.SplitN(rest, "|", 2)
			if len(parts) > 0 && strings.TrimSpace(parts[0]) != "" {
				mobile = strings.TrimSpace(parts[0])
			}
		}
		if g.apiSrv == nil || mobile == "" {
			return nil, true, tgerr.New(400, "PHONE_NUMBER_INVALID")
		}
		// Round 25 (R25-SRV-10): Require exact constant-time bound PhoneCodeHash match + per-IP rate limit
		// so unauthenticated callers cannot DoS another user's pending login OTP.
		canceled, rateLimited := g.apiSrv.CancelAuthCodeWithHash(mobile, hash, g.remoteIP(r))
		if rateLimited {
			return nil, true, tgerr.New(420, "FLOOD_WAIT_60")
		}
		if !canceled {
			return nil, true, tgerr.New(400, "PHONE_CODE_INVALID")
		}
		return &tg.BoolTrue{}, true, nil

	case tg.AuthSignInRequestTypeID:
		var req tg.AuthSignInRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		ip := g.remoteIP(r)
		if strings.HasPrefix(req.PhoneCodeHash, "fdb-sms-auth:") {
			rest := strings.TrimPrefix(req.PhoneCodeHash, "fdb-sms-auth:")
			parts := strings.SplitN(rest, "|", 3)
			normPhone := ""
			inviteCode := ""
			if len(parts) > 0 {
				normPhone = strings.TrimSpace(parts[0])
			}
			if len(parts) > 1 {
				inviteCode = strings.TrimSpace(parts[1])
			}
			if normPhone == "" {
				normPhone = strings.TrimSpace(req.PhoneNumber)
			}
			if !g.checkSignInAllowed(ip, normPhone) {
				return nil, true, tgerr.New(420, "FLOOD_WAIT_60")
			}
			if g.apiSrv == nil {
				return nil, true, tgerr.New(500, "SIGNUP_SERVICE_UNAVAILABLE")
			}
			res, err := g.apiSrv.LoginOrRegisterWithSMS(r.ctx, api.SMSAuthInput{
				Phone:      normPhone,
				SMSCode:    strings.TrimSpace(req.PhoneCode),
				InviteCode: strings.TrimSpace(inviteCode),
			})
			if err != nil {
				g.recordSignInFailure(ip, normPhone)
				var regErr *api.RegisterError
				if errors.As(err, &regErr) {
					rpcCode := regErr.RPCCode
					if rpcCode == "ACCOUNT_FROZEN" {
						return nil, true, tgerr.New(401, "USER_DEACTIVATED_BAN")
					}
					if rpcCode == "" {
						rpcCode = "PHONE_CODE_INVALID"
					}
					code := regErr.Status
					if strings.HasPrefix(rpcCode, "FLOOD_WAIT_") {
						code = 420
					} else if rpcCode == "PHONE_NUMBER_OCCUPIED" || code == 409 {
						code = 400
					}
					return nil, true, tgerr.New(code, rpcCode)
				}
				return nil, true, tgerr.New(400, "PHONE_CODE_INVALID")
			}
			g.idMap.RegisterUser(res.User)
			if !res.IsNewUser {
				enabled2FA, err2FA := g.has2FAEnabled(r.ctx, res.User.UID)
				if err2FA != nil {
					return nil, true, tgerr.New(500, "INTERNAL")
				}
				if enabled2FA {
					r.session.setPending2FAUID(res.User.UID)
					log.Printf("[mtproto] auth.signIn(sms-auth) requires 2FA uid=%s remote=%s key=%d", res.User.UID, ip, r.session.AuthKeyID64)
					return nil, true, tgerr.New(401, "SESSION_PASSWORD_NEEDED")
				}
			}
			g.bindSessionUser(r.ctx, r.session, res.User.UID)
			if err := g.recordMTProtoUserSession(r, res.User.UID); err != nil {
				g.bindSessionUser(r.ctx, r.session, "")
				return nil, true, tgerr.New(500, "AUTH_SESSION_SAVE_FAILED")
			}
			g.notifyNewDeviceLogin(r, res.User)
			log.Printf("[mtproto] auth.signIn(sms-auth) ok uid=%s new=%v remote=%s key=%d", res.User.UID, res.IsNewUser, ip, r.session.AuthKeyID64)
			return &tg.AuthAuthorization{
				User: g.mapUser(r.ctx, res.User, res.User.UID, true),
			}, true, nil
		}

		login := strings.TrimSpace(req.PhoneNumber)
		password := req.PhoneCode
		if !g.checkSignInAllowed(ip, login) {
			return nil, true, tgerr.New(420, "FLOOD_WAIT_60")
		}
		if login == "" || password == "" {
			g.recordSignInFailure(ip, login)
			return nil, true, tgerr.New(400, "PHONE_CODE_INVALID")
		}
		u, err := g.store.GetUserByUsernameOrPhone(r.ctx, login)
		if err != nil || u == nil {
			if normPhone, ok := api.NormalizeChinaPhone(login); ok && normPhone != login {
				u, err = g.store.GetUserByUsernameOrPhone(r.ctx, normPhone)
			}
		}
		if err != nil || u == nil {
			g.recordSignInFailure(ip, login)
			return nil, true, tgerr.New(400, "PHONE_NUMBER_UNOCCUPIED")
		}
		if u.IsFrozen() {
			g.recordSignInFailure(ip, login)
			return nil, true, tgerr.New(401, "USER_DEACTIVATED_BAN")
		}
		if u.Status != "active" {
			g.recordSignInFailure(ip, login)
			return nil, true, tgerr.New(400, "PHONE_NUMBER_BANNED")
		}
		if err := bcrypt.CompareHashAndPassword([]byte(u.PasswordHash), []byte(password)); err != nil {
			g.recordSignInFailure(ip, login)
			return nil, true, tgerr.New(400, "PHONE_CODE_INVALID")
		}
		enabled2FA, err2FA := g.has2FAEnabled(r.ctx, u.UID)
		if err2FA != nil {
			return nil, true, tgerr.New(500, "INTERNAL")
		}
		if enabled2FA {
			r.session.setPending2FAUID(u.UID)
			log.Printf("[mtproto] auth.signIn requires 2FA uid=%s remote=%s key=%d", u.UID, ip, r.session.AuthKeyID64)
			return nil, true, tgerr.New(401, "SESSION_PASSWORD_NEEDED")
		}
		g.bindSessionUser(r.ctx, r.session, u.UID)
		if err := g.recordMTProtoUserSession(r, u.UID); err != nil {
			g.bindSessionUser(r.ctx, r.session, "")
			return nil, true, tgerr.New(500, "AUTH_SESSION_SAVE_FAILED")
		}
		g.notifyNewDeviceLogin(r, u)
		log.Printf("[mtproto] auth.signIn ok uid=%s remote=%s key=%d", u.UID, ip, r.session.AuthKeyID64)
		return &tg.AuthAuthorization{
			User: g.mapUser(r.ctx, u, u.UID, true),
		}, true, nil

	case tg.AuthCheckPasswordRequestTypeID:
		var req tg.AuthCheckPasswordRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		pendingUID := r.session.getPending2FAUID()
		if pendingUID == "" {
			return nil, true, tgerr.New(401, "AUTH_KEY_UNREGISTERED")
		}
		ip := g.remoteIP(r)
		if !g.checkSignInAllowed(ip, "2fa:"+pendingUID) {
			return nil, true, tgerr.New(420, "FLOOD_WAIT_60")
		}
		if err := g.verifyInputCheckPasswordSRP(r.ctx, pendingUID, req.Password); err != nil {
			g.recordSignInFailure(ip, "2fa:"+pendingUID)
			return nil, true, err
		}
		u, err := g.store.GetUserByUID(r.ctx, pendingUID)
		if err == nil && u != nil && u.IsFrozen() {
			r.session.setPending2FAUID("")
			return nil, true, tgerr.New(401, "USER_DEACTIVATED_BAN")
		}
		if err != nil || u == nil || u.Status != "active" {
			r.session.setPending2FAUID("")
			return nil, true, tgerr.New(401, "AUTH_KEY_UNREGISTERED")
		}
		g.idMap.RegisterUser(u)
		r.session.setPending2FAUID("")
		g.bindSessionUser(r.ctx, r.session, u.UID)
		if err := g.recordMTProtoUserSession(r, u.UID); err != nil {
			g.bindSessionUser(r.ctx, r.session, "")
			return nil, true, tgerr.New(500, "AUTH_SESSION_SAVE_FAILED")
		}
		g.notifyNewDeviceLogin(r, u)
		log.Printf("[mtproto] auth.checkPassword ok uid=%s remote=%s key=%d", u.UID, ip, r.session.AuthKeyID64)
		return &tg.AuthAuthorization{
			User: g.mapUser(r.ctx, u, u.UID, true),
		}, true, nil

	case tg.AuthSignUpRequestTypeID:
		var req tg.AuthSignUpRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if !g.checkSignUpAllowed(g.remoteIP(r)) {
			return nil, true, tgerr.New(420, "FLOOD_WAIT_60")
		}
		username := strings.TrimSpace(req.PhoneNumber)
		phone := ""
		smsCode := ""
		inviteCode := ""
		if strings.HasPrefix(req.PhoneCodeHash, "fdb-signup-v2:") {
			if vals, err := url.ParseQuery(strings.TrimPrefix(req.PhoneCodeHash, "fdb-signup-v2:")); err == nil {
				phone = strings.TrimSpace(vals.Get("phone"))
				smsCode = strings.TrimSpace(vals.Get("code"))
				inviteCode = strings.TrimSpace(vals.Get("invite"))
			}
		} else {
			inviteCode = strings.TrimSpace(strings.TrimPrefix(req.PhoneCodeHash, "fdb-signup:"))
		}
		nickname := strings.TrimSpace(req.FirstName)
		password := req.LastName
		if username == "" && phone == "" {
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
			Phone:      phone,
			SMSCode:    smsCode,
			Nickname:   nickname,
			Password:   password,
			InviteCode: inviteCode,
		})
		if err != nil {
			var regErr *api.RegisterError
			if errors.As(err, &regErr) {
				if regErr.RPCCode != "" {
					code := regErr.Status
					if strings.HasPrefix(regErr.RPCCode, "FLOOD_WAIT_") {
						code = 420
					} else if regErr.RPCCode == "PHONE_NUMBER_OCCUPIED" || code == 409 {
						code = 400
					}
					return nil, true, tgerr.New(code, regErr.RPCCode)
				}
				switch {
				case strings.Contains(regErr.Message, "已被占用"), strings.Contains(regErr.Message, "已被注册"):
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
		if err := g.recordMTProtoUserSession(r, res.User.UID); err != nil {
			g.bindSessionUser(r.ctx, r.session, "")
			return nil, true, tgerr.New(500, "AUTH_SESSION_SAVE_FAILED")
		}
		g.notifyNewDeviceLogin(r, res.User)
		return &tg.AuthAuthorization{
			User: g.mapUser(r.ctx, res.User, res.User.UID, true),
		}, true, nil

	case tg.AuthLogOutRequestTypeID:
		var req tg.AuthLogOutRequest
		_ = req.Decode(r.buf)
		permID := g.permKeyForAuthKey(r.session.AuthKeyID64)
		uid := r.session.getUserUID()
		var dbSid string
		if uid != "" {
			_, _, _, _, _, _, dbSid = r.session.getClientMeta()
			if dbSid == "" && permID != 0 {
				dbSid = mtSessionIDForPermKey(permID)
			}
			if dbSid != "" {
				_ = g.store.RevokeSession(r.ctx, uid, dbSid)
			}
		}
		if permID != 0 {
			_ = g.store.UnbindMTProtoKeysByPermID(r.ctx, permID)
		}
		if permID != 0 || dbSid != "" {
			g.markRevoked(permID, dbSid)
			g.unbindAndDisconnectPermKeySiblings(r.ctx, permID, r.session)
		}
		g.bindSessionUser(r.ctx, r.session, "")
		r.session.setPending2FAUID("")
		return &tg.AuthLoggedOut{}, true, nil

	case tg.AuthResetAuthorizationsRequestTypeID:
		u, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.AuthResetAuthorizationsRequest
		_ = req.Decode(r.buf)
		// P0-6 / P0-MTP-3: Fail-closed — missing, revoked, or unconfirmed sessions MUST NOT terminate other devices!
		_, keepSid, cErr := g.requireConfirmedSession(r.ctx, r.session, u.UID, "FRESH_RESET_AUTHORISATION_FORBIDDEN")
		if cErr != nil {
			return nil, true, cErr
		}
		_ = g.store.RevokeOtherSessions(r.ctx, u.UID, keepSid)
		g.InvalidateAuthCacheForUser(u.UID)
		if g.hub != nil {
			g.hub.KickOtherSessions(u.UID, keepSid, "revoked_by_user")
		}
		g.kickOtherUserSessions(r.ctx, u.UID, r.session)
		return &tg.BoolTrue{}, true, nil

	// A5: QR Code Login (Desktop exports token -> Mobile scans & accepts -> Desktop receives UpdateLoginToken & completes login)
	case tg.AuthExportLoginTokenRequestTypeID:
		var req tg.AuthExportLoginTokenRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if g.store != nil {
			if sys, sErr := g.store.GetSettings(r.ctx); sErr == nil && !sys.Features.AllowQRLogin {
				return nil, true, tgerr.New(403, "QR_LOGIN_DISABLED_BY_ADMIN")
			}
		}
		now := time.Now()
		waiterPerm := g.permKeyForAuthKey(r.session.AuthKeyID64)
		if waiterPerm == 0 {
			waiterPerm = r.session.AuthKeyID64
		}
		g.qrLoginMu.Lock()
		var acceptedEntry *qrLoginEntry
		for k, entry := range g.qrLoginTokens {
			if entry == nil || now.After(entry.ExpiresAt) {
				delete(g.qrLoginTokens, k)
				continue
			}
			if entry.IsWebOrigin {
				continue
			}
			if (entry.WaiterSession == r.session || (waiterPerm != 0 && entry.WaiterPermAuthKeyID == waiterPerm)) && entry.AcceptedUID != "" {
				if acceptedEntry == nil || entry.ExpiresAt.After(acceptedEntry.ExpiresAt) {
					acceptedEntry = entry
				}
			}
		}
		if acceptedEntry != nil {
			acceptedUID := acceptedEntry.AcceptedUID
			// SRV-R31-09: Clear ALL sibling MTProto QR tokens belonging to this waiter session/perm key.
			for k, entry := range g.qrLoginTokens {
				if entry == nil || entry.IsWebOrigin {
					continue
				}
				if entry.WaiterSession == r.session || (waiterPerm != 0 && entry.WaiterPermAuthKeyID == waiterPerm) {
					delete(g.qrLoginTokens, k)
				}
			}
			g.qrLoginMu.Unlock()
			u, err := g.store.GetUserByUID(r.ctx, acceptedUID)
			if err == nil && u != nil && u.IsFrozen() {
				return nil, true, tgerr.New(401, "USER_DEACTIVATED_BAN")
			}
			if err != nil || u == nil || u.Status != "active" {
				return nil, true, tgerr.New(401, "AUTH_TOKEN_EXPIRED")
			}
			enabled2FA, err2FA := g.has2FAEnabled(r.ctx, u.UID)
			if err2FA != nil {
				return nil, true, tgerr.New(500, "INTERNAL")
			}
			if enabled2FA {
				r.session.setPending2FAUID(u.UID)
				return nil, true, tgerr.New(401, "SESSION_PASSWORD_NEEDED")
			}
			g.bindSessionUser(r.ctx, r.session, u.UID)
			if err := g.recordMTProtoUserSession(r, u.UID); err != nil {
				g.bindSessionUser(r.ctx, r.session, "")
				return nil, true, tgerr.New(500, "AUTH_SESSION_SAVE_FAILED")
			}
			g.notifyNewDeviceLogin(r, u)
			return &tg.AuthLoginTokenSuccess{
				Authorization: &tg.AuthAuthorization{
					User: g.mapUser(r.ctx, u, u.UID, true),
				},
			}, true, nil
		}
		// P0-6: Enforce per-IP rate limit and 5000-entry memory cap on QR login tokens.
		if !g.allowQRTokenForIP(g.remoteIP(r)) {
			g.qrLoginMu.Unlock()
			return nil, true, tgerr.New(420, "FLOOD_WAIT_60")
		}
		if len(g.qrLoginTokens) >= maxQRLoginTokens {
			g.qrLoginMu.Unlock()
			return nil, true, tgerr.New(420, "FLOOD_WAIT_30")
		}
		tok := make([]byte, 32)
		if _, err := rand.Read(tok); err != nil {
			g.qrLoginMu.Unlock()
			return nil, true, tgerr.New(500, "AUTH_TOKEN_FAILED")
		}
		exp := now.Add(60 * time.Second)
		g.qrLoginTokens[hex.EncodeToString(tok)] = &qrLoginEntry{
			Token:               tok,
			WaiterSession:       r.session,
			WaiterPermAuthKeyID: waiterPerm,
			IsWebOrigin:         false,
			ExpiresAt:           exp,
		}
		g.qrLoginMu.Unlock()
		return &tg.AuthLoginToken{
			Expires: int(exp.Unix()),
			Token:   tok,
		}, true, nil

	case tg.AuthAcceptLoginTokenRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_qr_login") {
			return nil, true, tgerr.New(403, "QR_LOGIN_DISABLED_BY_ADMIN")
		}
		// Security (P0-6 / P0-MTP-3): fail-closed — an unconfirmed or missing session MUST NOT authorize another device via QR login!
		if _, _, cErr := g.requireConfirmedSession(r.ctx, r.session, me.UID, "FRESH_ACCEPT_AUTHORISATION_FORBIDDEN"); cErr != nil {
			return nil, true, cErr
		}
		var req tg.AuthAcceptLoginTokenRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		tokKey := hex.EncodeToString(req.Token)
		now := time.Now()
		g.qrLoginMu.Lock()
		entry, ok := g.qrLoginTokens[tokKey]
		if !ok || entry == nil || now.After(entry.ExpiresAt) {
			delete(g.qrLoginTokens, tokKey)
			g.qrLoginMu.Unlock()
			return nil, true, tgerr.New(400, "AUTH_TOKEN_EXPIRED")
		}
		if entry.AcceptedUID != "" && entry.AcceptedUID != me.UID {
			g.qrLoginMu.Unlock()
			return nil, true, tgerr.New(400, "AUTH_TOKEN_ALREADY_ACCEPTED")
		}
		entry.AcceptedUID = me.UID
		waiter := entry.WaiterSession
		waiterPerm := entry.WaiterPermAuthKeyID
		g.qrLoginMu.Unlock()

		// Notify waiting Desktop session (including reconnected socket on same perm key) via UpdateLoginToken!
		if (waiter == nil || waiter.getConn() == nil) && waiterPerm != 0 {
			g.mu.RLock()
			for _, ls := range g.liveSessions {
				if ls != nil && ls.getConn() != nil && g.permKeyForAuthKeyLocked(ls.AuthKeyID64) == waiterPerm {
					waiter = ls
					break
				}
			}
			g.mu.RUnlock()
		}
		if waiter != nil && waiter.getConn() != nil {
			_ = g.sendEncrypted(r.ctx, waiter, proto.MessageFromServer, true, &tg.UpdateShort{
				Update: &tg.UpdateLoginToken{},
				Date:   int(now.Unix()),
			})
		}
		var devModel, sysVer, appVer, plat string
		var apiID int
		if waiter != nil {
			apiID, devModel, sysVer, appVer, plat, _, _ = waiter.getClientMeta()
		}
		if plat == "" {
			plat = "Desktop"
		}
		if sysVer == "" {
			sysVer = plat
		}
		outAPIID, appName, outAppVer, cleanDev := resolveAuthorizationBranding(apiID, plat, devModel, appVer)
		if cleanDev == "发电报客户端" {
			cleanDev = "发电报扫码客户端"
		}
		return &tg.Authorization{
			OfficialApp:   true,
			Hash:          g.sessionHash(tokKey),
			DeviceModel:   cleanDev,
			Platform:      plat,
			SystemVersion: sysVer,
			APIID:         outAPIID,
			AppName:       appName,
			AppVersion:    outAppVer,
			DateCreated:   int(now.Unix()),
			DateActive:    int(now.Unix()),
			IP:            "安全加密连接",
			Country:       "安全加密连接",
		}, true, nil

	case tg.AuthImportLoginTokenRequestTypeID:
		var req tg.AuthImportLoginTokenRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if g.store != nil {
			if sys, sErr := g.store.GetSettings(r.ctx); sErr == nil && !sys.Features.AllowQRLogin {
				return nil, true, tgerr.New(403, "QR_LOGIN_DISABLED_BY_ADMIN")
			}
		}
		tokKey := hex.EncodeToString(req.Token)
		now := time.Now()
		callerPerm := g.permKeyForAuthKey(r.session.AuthKeyID64)
		if callerPerm == 0 {
			callerPerm = r.session.AuthKeyID64
		}
		g.qrLoginMu.Lock()
		entry, ok := g.qrLoginTokens[tokKey]
		if !ok || entry == nil || now.After(entry.ExpiresAt) {
			g.qrLoginMu.Unlock()
			return nil, true, tgerr.New(400, "AUTH_TOKEN_EXPIRED")
		}
		// SRV-R31-03: Reject Web-origin tokens and unbound/mismatched MTProto waiters WITHOUT deleting Web entries.
		if entry.IsWebOrigin || entry.WaiterPermAuthKeyID == 0 || callerPerm == 0 || entry.WaiterPermAuthKeyID != callerPerm {
			g.qrLoginMu.Unlock()
			return nil, true, tgerr.New(400, "AUTH_TOKEN_INVALID")
		}
		if entry.AcceptedUID == "" {
			g.qrLoginMu.Unlock()
			return nil, true, tgerr.New(400, "AUTH_TOKEN_EXPIRED")
		}
		acceptedUID := entry.AcceptedUID
		delete(g.qrLoginTokens, tokKey)
		g.qrLoginMu.Unlock()

		u, err := g.store.GetUserByUID(r.ctx, acceptedUID)
		if err == nil && u != nil && u.IsFrozen() {
			return nil, true, tgerr.New(401, "USER_DEACTIVATED_BAN")
		}
		if err != nil || u == nil || u.Status != "active" {
			return nil, true, tgerr.New(401, "AUTH_TOKEN_EXPIRED")
		}
		enabled2FA, err2FA := g.has2FAEnabled(r.ctx, u.UID)
		if err2FA != nil {
			return nil, true, tgerr.New(500, "INTERNAL")
		}
		if enabled2FA {
			r.session.setPending2FAUID(u.UID)
			return nil, true, tgerr.New(401, "SESSION_PASSWORD_NEEDED")
		}
		g.bindSessionUser(r.ctx, r.session, u.UID)
		if err := g.recordMTProtoUserSession(r, u.UID); err != nil {
			g.bindSessionUser(r.ctx, r.session, "")
			return nil, true, tgerr.New(500, "AUTH_SESSION_SAVE_FAILED")
		}
		g.notifyNewDeviceLogin(r, u)
		return &tg.AuthLoginTokenSuccess{
			Authorization: &tg.AuthAuthorization{
				User: g.mapUser(r.ctx, u, u.UID, true),
			},
		}, true, nil

	case tg.AccountGetWebAuthorizationsRequestTypeID:
		if _, err := g.requireAuth(r); err != nil {
			return nil, true, err
		}
		var req tg.AccountGetWebAuthorizationsRequest
		_ = req.Decode(r.buf)
		return &tg.AccountWebAuthorizations{
			Authorizations: []tg.WebAuthorization{},
			Users:          []tg.UserClass{},
		}, true, nil

	case tg.AccountGetAuthorizationsRequestTypeID:
		u, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.AccountGetAuthorizationsRequest
		_ = req.Decode(r.buf)
		sessions, _ := g.store.ListSessions(r.ctx, u.UID)
		nowTime := time.Now()
		now := int(nowTime.Unix())
		apiID, devModel, sysVer, appVer, plat, createdAt, curDBSid := r.session.getClientMeta()
		if curDBSid == "" {
			curDBSid = mtSessionIDForPermKey(g.permKeyForAuthKey(r.session.AuthKeyID64))
		}
		// P0-3: Fall back to matching DB user_sessions row when liveSession meta is empty after reconnect!
		if curDBSid != "" {
			for i := range sessions {
				if sessions[i].SessionID == curDBSid {
					if devModel == "" && strings.TrimSpace(sessions[i].DeviceName) != "" {
						devModel = sessions[i].DeviceName
					}
					if plat == "" && strings.TrimSpace(sessions[i].Platform) != "" {
						plat = sessions[i].Platform
					}
					if sysVer == "" && strings.TrimSpace(sessions[i].SystemVersion) != "" {
						sysVer = sessions[i].SystemVersion
					}
					if appVer == "" && strings.TrimSpace(sessions[i].AppVersion) != "" {
						appVer = sessions[i].AppVersion
					}
					if createdAt.IsZero() && !sessions[i].CreatedAt.IsZero() {
						createdAt = sessions[i].CreatedAt
					}
					r.session.hydrateMissingMeta(apiID, devModel, sysVer, appVer, "", plat)
					break
				}
			}
		}
		cleanCurDev, cleanCurPlat := api.SanitizeDeviceDisplay(devModel, sysVer, plat)
		curAPIID, curAppName, curAppVer, curBrandedDev := resolveAuthorizationBranding(apiID, cleanCurPlat, cleanCurDev, appVer)
		curSysVer := strings.TrimSpace(sysVer)
		if curSysVer == "" || strings.EqualFold(curSysVer, "linux") || strings.EqualFold(curSysVer, "mtproto") {
			curSysVer = cleanCurPlat
		}
		createdTS := now
		if !createdAt.IsZero() {
			createdTS = int(createdAt.Unix())
		}
		curAuthSettings := g.loadSessionAuthSettings(r.ctx, u.UID, curDBSid)
		auths := []tg.Authorization{
			{
				Current:                   true,
				OfficialApp:               true,
				EncryptedRequestsDisabled: curAuthSettings.EncryptedRequestsDisabled,
				CallRequestsDisabled:      curAuthSettings.CallRequestsDisabled,
				Hash:                      0,
				DeviceModel:               curBrandedDev,
				Platform:                  cleanCurPlat,
				SystemVersion:             curSysVer,
				APIID:                     curAPIID,
				AppName:                   curAppName,
				AppVersion:                curAppVer,
				DateCreated:               createdTS,
				DateActive:                now,
				IP:                        "安全加密连接",
				Country:                   "安全加密连接",
			},
		}
		staleCutoff := nowTime.Add(-30 * 24 * time.Hour)
		unconfCutoff := nowTime.Add(-24 * time.Hour)
		histAuxCutoff := nowTime.Add(-1 * time.Hour)
		seenSID := map[string]struct{}{}
		if curDBSid != "" {
			seenSID[curDBSid] = struct{}{}
		}
		var toRevoke []string
		for _, s := range sessions {
			if s.RevokedAt != nil {
				continue
			}
			// Round 25 (R25-SRV-08): Hide cross-DC auxiliary media sessions from active device list.
			if models.IsAuxiliarySession(s) {
				continue
			}
			if _, dup := seenSID[s.SessionID]; dup {
				continue
			}
			seenSID[s.SessionID] = struct{}{}
			// Prune ghost/expired sessions (>30d inactive, unconfirmed >24h, or historical idle auxiliary >1h).
			lastAct := s.LastActiveAt
			if lastAct.IsZero() {
				lastAct = s.CreatedAt
			}
			isHistAuxIdle := models.IsHistoricalAuxiliarySession(s) && !lastAct.IsZero() && lastAct.Before(histAuxCutoff)
			if (!lastAct.IsZero() && lastAct.Before(staleCutoff)) ||
				(s.Unconfirmed && !s.CreatedAt.IsZero() && s.CreatedAt.Before(unconfCutoff)) ||
				isHistAuxIdle {
				toRevoke = append(toRevoke, s.SessionID)
				continue
			}
			cleanDev, cleanPlat := api.SanitizeDeviceDisplay(s.DeviceName, s.SystemVersion, s.Platform)
			sv := strings.TrimSpace(s.SystemVersion)
			if sv == "" || strings.EqualFold(sv, "linux") || strings.EqualFold(sv, "mtproto") {
				sv = cleanPlat
			}
			sAPIID, sAppName, sAppVer, sBrandedDev := resolveAuthorizationBranding(0, cleanPlat, cleanDev, s.AppVersion)
			sAuthSettings := g.loadSessionAuthSettings(r.ctx, u.UID, s.SessionID)
			auths = append(auths, tg.Authorization{
				Hash:                      g.sessionHash(s.SessionID),
				OfficialApp:               true,
				Unconfirmed:               s.Unconfirmed,
				EncryptedRequestsDisabled: sAuthSettings.EncryptedRequestsDisabled,
				CallRequestsDisabled:      sAuthSettings.CallRequestsDisabled,
				DeviceModel:               sBrandedDev,
				Platform:                  cleanPlat,
				SystemVersion:             sv,
				APIID:                     sAPIID,
				AppName:                   sAppName,
				AppVersion:                sAppVer,
				DateCreated:               int(s.CreatedAt.Unix()),
				DateActive:                int(lastAct.Unix()),
				IP:                        "安全加密连接",
				Country:                   "安全加密连接",
			})
		}
		if len(toRevoke) > 0 {
			uidCopy := u.UID
			batch := toRevoke
			go func() {
				pctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				for _, sidCopy := range batch {
					_ = g.store.RevokeSession(pctx, uidCopy, sidCopy)
				}
			}()
		}
		ttlDays := 365
		if d, err := g.store.GetSessionTTL(r.ctx, u.UID); err == nil && d > 0 {
			ttlDays = d
		}
		return &tg.AccountAuthorizations{
			AuthorizationTTLDays: ttlDays,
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
		curSess, curDBSid, sErr := g.currentSessionRecord(r.ctx, r.session, u.UID)
		sessions, _ := g.store.ListSessions(r.ctx, u.UID)
		for _, s := range sessions {
			if s.RevokedAt != nil {
				continue
			}
			if g.sessionHash(s.SessionID) == req.Hash {
				// P0-6 / P0-MTP-3: Fail-closed — missing/invalid caller session cannot kick other devices;
				// unconfirmed sessions may only kick themselves or newer unconfirmed sessions!
				if s.SessionID != curDBSid {
					if sErr != nil || curSess == nil || curSess.UID != u.UID || curSess.RevokedAt != nil {
						return nil, true, tgerr.New(406, "FRESH_RESET_AUTHORISATION_FORBIDDEN")
					}
					if curSess.Unconfirmed {
						if !s.Unconfirmed || s.ConfirmedAt != nil || s.CreatedAt.Before(curSess.CreatedAt) {
							return nil, true, tgerr.New(406, "FRESH_RESET_AUTHORISATION_FORBIDDEN")
						}
					}
				}
				_ = g.store.RevokeSession(r.ctx, u.UID, s.SessionID)
				g.InvalidateAuthCacheForSession(s.SessionID)
				if g.hub != nil {
					g.hub.KickSession(u.UID, s.SessionID, "revoked_by_user")
				}
				g.kickMTProtoSession(r.ctx, u.UID, s.SessionID, s.PermAuthKeyID)
				break
			}
		}
		return &tg.BoolTrue{}, true, nil

	case tg.AccountChangeAuthorizationSettingsRequestTypeID:
		u, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.AccountChangeAuthorizationSettingsRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if req.Confirmed {
			// P0-6 / P0-MTP-3: Fail-closed — reject confirmation from missing, revoked, or unconfirmed sessions!
			_, curDBSid, cErr := g.requireConfirmedSession(r.ctx, r.session, u.UID, "FRESH_CHANGE_AUTHORISATION_FORBIDDEN")
			if cErr != nil {
				return nil, true, cErr
			}
			sessions, _ := g.store.ListSessions(r.ctx, u.UID)
			for _, s := range sessions {
				if s.RevokedAt != nil {
					continue
				}
				if g.sessionHash(s.SessionID) == req.Hash {
					if s.SessionID == curDBSid && s.Unconfirmed {
						return nil, true, tgerr.New(406, "FRESH_CHANGE_AUTHORISATION_FORBIDDEN")
					}
					_ = g.store.ConfirmSession(r.ctx, u.UID, s.SessionID)
					dismissUpd := &tg.UpdateNewAuthorization{
						Unconfirmed: false,
						Hash:        req.Hash,
					}
					g.pushUpdatesToUsers([]string{u.UID}, sessionKey{}, func(_ context.Context, _ string) tg.UpdatesClass {
						return &tg.UpdateShort{Update: dismissUpd, Date: int(time.Now().Unix())}
					})
					if g.hub != nil {
						payload, _ := json.Marshal(map[string]any{
							"session_id": s.SessionID,
							"hash":       req.Hash,
							"confirmed":  true,
						})
						g.hub.PushToUIDs([]string{u.UID}, wshub.Event{
							Type:      "session.authorization_confirmed",
							TargetUID: u.UID,
							Payload:   payload,
							Timestamp: time.Now().UnixMilli(),
						})
					}
					break
				}
			}
		}
		encVal, hasEnc := req.GetEncryptedRequestsDisabled()
		callVal, hasCall := req.GetCallRequestsDisabled()
		if hasEnc || hasCall {
			targetSID := ""
			if req.Hash == 0 {
				_, _, _, _, _, _, curDBSid := r.session.getClientMeta()
				if curDBSid == "" {
					curDBSid = mtSessionIDForPermKey(g.permKeyForAuthKey(r.session.AuthKeyID64))
				}
				targetSID = curDBSid
			} else {
				sessions, _ := g.store.ListSessions(r.ctx, u.UID)
				for _, s := range sessions {
					if s.RevokedAt != nil {
						continue
					}
					if g.sessionHash(s.SessionID) == req.Hash {
						targetSID = s.SessionID
						break
					}
				}
			}
			if targetSID == "" {
				return nil, true, tgerr.New(400, "HASH_INVALID")
			}
			st := g.loadSessionAuthSettings(r.ctx, u.UID, targetSID)
			if hasEnc {
				st.EncryptedRequestsDisabled = encVal
			}
			if hasCall {
				st.CallRequestsDisabled = callVal
			}
			if err := g.saveSessionAuthSettings(r.ctx, u.UID, targetSID, st); err != nil {
				return nil, true, tgerr.New(500, "AUTH_SETTINGS_SAVE_FAILED")
			}
		}
		return &tg.BoolTrue{}, true, nil

	case tg.AccountSetAuthorizationTTLRequestTypeID:
		u, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.AccountSetAuthorizationTTLRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if err := g.store.SetSessionTTL(r.ctx, u.UID, req.AuthorizationTTLDays); err != nil {
			return nil, true, tgerr.New(500, "SESSION_TTL_SAVE_FAILED")
		}
		return &tg.BoolTrue{}, true, nil
	}
	return nil, false, nil
}

type storedSessionAuthSettings struct {
	CallRequestsDisabled      bool `json:"call_requests_disabled,omitempty"`
	EncryptedRequestsDisabled bool `json:"encrypted_requests_disabled,omitempty"`
}

func (g *Gateway) loadSessionAuthSettings(ctx context.Context, uid, sid string) storedSessionAuthSettings {
	var out storedSessionAuthSettings
	if g.store == nil || uid == "" || sid == "" {
		return out
	}
	if raw, err := g.store.GetSystemKV(ctx, "auth_settings:"+uid+":"+sid); err == nil && strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &out)
	}
	return out
}

func (g *Gateway) saveSessionAuthSettings(ctx context.Context, uid, sid string, st storedSessionAuthSettings) error {
	if g.store == nil || uid == "" || sid == "" {
		return nil
	}
	raw, _ := json.Marshal(st)
	return g.store.SetSystemKV(ctx, "auth_settings:"+uid+":"+sid, string(raw))
}

const maxQRLoginTokens = 5000

func (g *Gateway) allowQRTokenForIP(ip string) bool {
	if ip == "" {
		ip = "local"
	}
	if g.qrLimiter == nil {
		return true
	}
	return g.qrLimiter.Allow(ip, time.Minute, 30)
}

// sanitizeDeviceModel normalizes raw Android/mobile/technical Build strings into clean user-facing labels.
func sanitizeDeviceModel(raw string) string {
	dev, _ := api.SanitizeDeviceDisplay(raw, "", "")
	return dev
}

// resolveAuthorizationBranding maps platform/device metadata to distinct accurate APIIDs
// (preserving Windows 2040, macOS 2834, Android 21724, iOS 10840, Web 2496),
// localized FaDianBao AppName, accurate AppVersion (models.ServerVersion), and sanitized DeviceModel.
func resolveAuthorizationBranding(apiID int, platform, deviceModel, appVersion string) (outAPIID int, appName, outAppVer, cleanDevice string) {
	cleanDevice, cleanPlat := api.SanitizeDeviceDisplay(deviceModel, "", platform)
	outAppVer = strings.TrimSpace(appVersion)
	if outAppVer == "" || outAppVer == "4.5.0" || outAppVer == "4.6.2" || outAppVer == "4.6.3" {
		outAppVer = models.ServerVersion
	}
	pLow := strings.ToLower(strings.TrimSpace(cleanPlat + " " + platform))
	dLow := strings.ToLower(strings.TrimSpace(cleanDevice + " " + deviceModel))

	switch {
	case strings.Contains(pLow, "android") || strings.Contains(dLow, "android"):
		appName = "发电报 Android"
		outAPIID = 21724
	case strings.Contains(pLow, "ios") || strings.Contains(dLow, "iphone") || strings.Contains(dLow, "ipad"):
		appName = "发电报 iOS"
		outAPIID = 10840
	case apiID == 2496 ||
		strings.Contains(pLow, "web") || strings.Contains(pLow, "网页") ||
		strings.Contains(dLow, "web") || strings.Contains(dLow, "网页") ||
		strings.Contains(dLow, "chrome") || strings.Contains(dLow, "safari") ||
		strings.Contains(dLow, "browser") || strings.Contains(dLow, "firefox") || strings.Contains(dLow, "edge"):
		appName = "发电报网页端"
		outAPIID = 2496
	case strings.Contains(pLow, "mac") || strings.Contains(pLow, "darwin") || strings.Contains(dLow, "macbook") || strings.Contains(dLow, "imac"):
		appName = "发电报桌面版"
		outAPIID = 2834
	default:
		appName = "发电报桌面版"
		outAPIID = 2040
	}
	// Preserve caller's explicit APIID (keeping Windows Desktop 2040, while correcting mobile/web/macOS that sent legacy 2040).
	if apiID > 0 && (apiID != 2040 || outAPIID == 2040) {
		outAPIID = apiID
	}
	return outAPIID, appName, outAppVer, cleanDevice
}

// ProbeReconnectDeviceMeta verifies reconnect metadata branding and Windows apiID preservation (Inspector Probe 12).
func (g *Gateway) ProbeReconnectDeviceMeta(_ context.Context) (bool, string) {
	winAPI, _, winVer, winDev := resolveAuthorizationBranding(2040, "Windows", "Windows PC", "")
	if winAPI != 2040 {
		return false, fmt.Sprintf("Windows apiID=2040 was overwritten to %d", winAPI)
	}
	if winVer != models.ServerVersion {
		return false, fmt.Sprintf("expected default AppVersion %s, got %q", models.ServerVersion, winVer)
	}
	andAPI, _, _, andDev := resolveAuthorizationBranding(0, "android", "unknownAndroid SDK built for x86_64", "")
	if andAPI != 21724 || strings.Contains(strings.ToLower(andDev), "unknown") || strings.Contains(strings.ToLower(andDev), "sdk built") {
		return false, fmt.Sprintf("Android branding/sanitization failed: apiID=%d dev=%q", andAPI, andDev)
	}
	iosAPI, _, _, _ := resolveAuthorizationBranding(0, "iOS", "iPhone 15 Pro", "")
	if iosAPI != 10840 {
		return false, fmt.Sprintf("iOS apiID mismatch: got %d", iosAPI)
	}
	return true, fmt.Sprintf("win=%d(%s) android=%d(%s) ios=%d ver=%s", winAPI, winDev, andAPI, andDev, iosAPI, winVer)
}

func (g *Gateway) unbindAndDisconnectPermKeySiblings(ctx context.Context, permID int64, exclude *liveSession) {
	if permID == 0 {
		return
	}
	var toClose []*liveSession
	g.mu.Lock()
	for _, sess := range g.liveSessions {
		if sess == nil || sess == exclude {
			continue
		}
		if g.permKeyForAuthKeyLocked(sess.AuthKeyID64) == permID {
			toClose = append(toClose, sess)
		}
	}
	g.mu.Unlock()
	for _, s := range toClose {
		g.bindSessionUser(ctx, s, "")
		if c := s.getConn(); c != nil && c.raw != nil {
			_ = c.raw.Close()
		}
	}
}

func (g *Gateway) recordMTProtoUserSession(r *reqCtx, uid string) error {
	if r == nil || r.session == nil || uid == "" || g.store == nil {
		return nil
	}
	_, rawDevModel, sysVer, appVer, rawPlat, _, _ := r.session.getClientMeta()
	devModel, plat := api.SanitizeDeviceDisplay(rawDevModel, sysVer, rawPlat)
	if appVer == "" || appVer == "4.5.0" || appVer == "4.6.2" || appVer == "4.6.3" || appVer == "4.6.4" || appVer == "4.6.5" || appVer == "4.6.6" || appVer == "4.6.7" || appVer == "4.6.8" {
		appVer = models.ServerVersion
	}
	permKeyID := g.permKeyForAuthKey(r.session.AuthKeyID64)
	if permKeyID == 0 {
		permKeyID = r.session.AuthKeyID64
	}
	sid := mtSessionIDForPermKey(permKeyID)
	r.session.setDBSessionID(sid)

	// P0-6: Clear any prior revocation entry for this permKeyID/sessionID upon fresh successful login!
	g.clearRevoked(permKeyID, sid)

	// Check if user already has >=1 older active non-auxiliary session -> mark new login unconfirmed for banner!
	now := time.Now()
	hasOlderActive := false
	if existing, err := g.store.ListSessions(r.ctx, uid); err == nil {
		for _, s := range existing {
			if s.RevokedAt != nil || s.SessionID == sid || models.IsAuxiliarySession(s) {
				continue
			}
			if s.Unconfirmed && !s.CreatedAt.IsZero() && now.Sub(s.CreatedAt) > 24*time.Hour {
				continue
			}
			if models.IsHistoricalAuxiliarySession(s) {
				lastAct := s.LastActiveAt
				if lastAct.IsZero() {
					lastAct = s.CreatedAt
				}
				if !lastAct.IsZero() && now.Sub(lastAct) > time.Hour {
					continue
				}
			}
			hasOlderActive = true
			break
		}
	}

	var confirmedAt *time.Time
	if !hasOlderActive {
		c := now
		confirmedAt = &c
	}
	sessRec := &models.UserSession{
		SessionID:     sid,
		UID:           uid,
		DeviceName:    devModel,
		Platform:      plat,
		SystemVersion: sysVer,
		AppVersion:    appVer,
		IPAddr:        g.remoteIP(r),
		PermAuthKeyID: permKeyID,
		Unconfirmed:   hasOlderActive,
		ConfirmedAt:   confirmedAt,
		CreatedAt:     now,
		LastActiveAt:  now,
	}
	if err := g.store.CreateSession(r.ctx, sessRec); err != nil {
		time.Sleep(50 * time.Millisecond)
		if err2 := g.store.CreateSession(r.ctx, sessRec); err2 != nil {
			log.Printf("[mtproto] CreateSession failed after retry uid=%s sid=%s: %v", uid, api.TruncateSID(sid), err2)
			return err2
		}
	}

	if hasOlderActive {
		h := g.sessionHash(sid)
		upd := &tg.UpdateNewAuthorization{
			Unconfirmed: true,
			Hash:        h,
		}
		upd.SetDate(int(now.Unix()))
		upd.SetDevice(devModel)
		upd.SetLocation("安全加密连接")
		g.pushUpdatesToUsers([]string{uid}, r.session.key(), func(_ context.Context, _ string) tg.UpdatesClass {
			return &tg.UpdateShort{
				Update: upd,
				Date:   int(now.Unix()),
			}
		})
		if g.hub != nil {
			evPayload, _ := json.Marshal(map[string]any{
				"origin":         "mtproto",
				"session_id":     sid,
				"hash":           h,
				"device_name":    devModel,
				"platform":       plat,
				"system_version": sysVer,
				"location":       "安全加密连接",
				"unconfirmed":    true,
				"created_at":     now.UTC().Format(time.RFC3339),
			})
			g.hub.PushToOtherSessions(uid, sid, wshub.Event{
				Type:      "session.new_authorization",
				TargetUID: uid,
				Payload:   evPayload,
				Timestamp: now.UnixMilli(),
			})
		}
	}
	// v4.6.4: Push UpdateConfig post-login asynchronously so AuthAuthorization returns first
	// without blocking unbuffered sockets, and clients refresh server config/appConfig & DC table.
	if conn := r.session.getConn(); conn != nil {
		sess := r.session
		ts := int(now.Unix())
		go func() {
			pctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = g.sendEncryptedOnConn(pctx, sess, conn, proto.MessageFromServer, true, &tg.UpdateShort{
				Update: &tg.UpdateConfig{},
				Date:   ts,
			})
		}()
	}
	return nil
}

func (g *Gateway) currentSessionRecord(ctx context.Context, sess *liveSession, uid string) (*models.UserSession, string, error) {
	if sess == nil || g.store == nil {
		return nil, "", errors.New("session not found")
	}
	_, _, _, _, _, _, curDBSid := sess.getClientMeta()
	if curDBSid == "" {
		curDBSid = mtSessionIDForPermKey(g.permKeyForAuthKey(sess.AuthKeyID64))
	}
	if curDBSid == "" {
		return nil, "", errors.New("session not found")
	}
	rec, err := g.store.GetSessionByID(ctx, curDBSid)
	if err != nil || rec == nil || rec.UID != uid || rec.RevokedAt != nil {
		return nil, curDBSid, errors.New("session not found")
	}
	return rec, curDBSid, nil
}

func (g *Gateway) requireConfirmedSession(ctx context.Context, sess *liveSession, uid, errCode string) (*models.UserSession, string, error) {
	rec, sid, err := g.currentSessionRecord(ctx, sess, uid)
	if err != nil || rec == nil || rec.Unconfirmed {
		return nil, sid, tgerr.New(406, errCode)
	}
	return rec, sid, nil
}

// recordImportedAuthSession persists an auxiliary user_sessions row for cross-DC auth.importAuthorization so imported
// auth keys remain tracked by P0-6 / session-revocation while staying hidden from device lists (R25-SRV-08).
func (g *Gateway) recordImportedAuthSession(r *reqCtx, uid string, unconfirmed bool) error {
	if g.store == nil || r == nil || r.session == nil || uid == "" {
		return nil
	}
	permKeyID := g.permKeyForAuthKey(r.session.AuthKeyID64)
	if permKeyID == 0 {
		permKeyID = r.session.AuthKeyID64
	}
	_, devModel, sysVer, appVer, _, _, sid := r.session.getClientMeta()
	if sid == "" {
		sid = mtSessionIDForPermKey(permKeyID)
		r.session.setDBSessionID(sid)
	}
	if devModel == "" {
		devModel = "FaDianBao Client"
	}
	// Mark imported cross-DC media sessions as auxiliary so account.getAuthorizations & GET /account/sessions
	// exclude them, while keeping permKeyID tracking and cascade revocation on RevokeOtherSessions intact.
	plat := "MTProto-Aux"
	now := time.Now()
	var confirmedAt *time.Time
	if !unconfirmed {
		c := now
		confirmedAt = &c
	}
	return g.store.CreateSession(r.ctx, &models.UserSession{
		SessionID:     sid,
		UID:           uid,
		DeviceName:    devModel,
		Platform:      plat,
		SystemVersion: sysVer,
		AppVersion:    appVer,
		IPAddr:        g.remoteIP(r),
		PermAuthKeyID: permKeyID,
		IsAuxiliary:   true,
		Unconfirmed:   unconfirmed,
		ConfirmedAt:   confirmedAt,
		CreatedAt:     now,
		LastActiveAt:  now,
	})
}

// handleBindTempAuthKey implements MTProto 2.0 PFS temporary-to-permanent auth key binding
// (auth.bindTempAuthKey#cdd42a05). The inner payload is encrypted using MTProto v1 KDF
// (crypto.KeysV1 + AES-256-IGE + SHA1 msg_key) under the permanent auth key.
func (g *Gateway) handleBindTempAuthKey(r *reqCtx, req *tg.AuthBindTempAuthKeyRequest) (bin.Encoder, bool, error) {
	if r.session == nil || req.PermAuthKeyID == 0 {
		log.Printf("[mtproto] bindTempAuthKey failed reason=nil_session_or_perm")
		return nil, true, tgerr.New(400, "ENCRYPTED_MESSAGE_INVALID")
	}
	// P1-MTP-1: Refresh TTL for active unbound DH keys during PFS bind so long idle login screens never drop keys.
	g.touchUnboundAuthKey(req.PermAuthKeyID)
	g.touchUnboundAuthKey(r.session.AuthKeyID64)
	enc := req.EncryptedMessage
	// Wire format: perm_auth_key_id(8) + msg_key(16) + aes_ige_blocks(>=48, multiple of 16)
	if len(enc) < 24+48 || (len(enc)-24)%aes.BlockSize != 0 {
		log.Printf("[mtproto] bindTempAuthKey failed reason=bad_len len=%d perm=%d temp=%d", len(enc), req.PermAuthKeyID, r.session.AuthKeyID64)
		return nil, true, tgerr.New(400, "ENCRYPTED_MESSAGE_INVALID")
	}
	encPermID := int64(binary.LittleEndian.Uint64(enc[0:8]))
	if encPermID != req.PermAuthKeyID {
		log.Printf("[mtproto] bindTempAuthKey failed reason=perm_mismatch enc=%d req=%d", encPermID, req.PermAuthKeyID)
		return nil, true, tgerr.New(400, "ENCRYPTED_MESSAGE_INVALID")
	}
	permEntry, ok, lookupErr := g.lookupAuthKey(r.ctx, req.PermAuthKeyID)
	if lookupErr != nil {
		log.Printf("[mtproto] bindTempAuthKey transient lookup err perm=%d err=%v", req.PermAuthKeyID, lookupErr)
		return nil, true, tgerr.New(500, "INTERNAL")
	}
	if !ok || permEntry == nil {
		// SRV-P0-01 (Contract A): Permanent auth key is confirmed absent in store (lookupErr == nil).
		// Return 400 ENCRYPTED_MESSAGE_INVALID per tgnet/MTProtoKit/tdesktop PFS spec so stale clients
		// reset their dead perm key cleanly instead of looping infinitely on TEMP_AUTH_KEY_EMPTY.
		// Transient DB errors still return 500 INTERNAL (:1449), and post-decryption temp/session
		// mismatches still return 400 TEMP_AUTH_KEY_EMPTY (:1503).
		nowSec := time.Now().Unix()
		lastSec := g.permNotFoundLogAt.Load()
		if nowSec-lastSec >= 5 && g.permNotFoundLogAt.CompareAndSwap(lastSec, nowSec) {
			log.Printf("[mtproto] bindTempAuthKey perm_not_found perm=%d temp=%d", req.PermAuthKeyID, r.session.AuthKeyID64)
		}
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
		log.Printf("[mtproto] bindTempAuthKey failed reason=bad_msglen msgLen=%d plainLen=%d perm=%d temp=%d", msgLen, len(plain), req.PermAuthKeyID, r.session.AuthKeyID64)
		return nil, true, tgerr.New(400, "ENCRYPTED_MESSAGE_INVALID")
	}
	expectedMsgKey := crypto.MessageKeyV1(plain[:32+msgLen])
	if subtle.ConstantTimeCompare(expectedMsgKey[:], msgKey[:]) != 1 {
		log.Printf("[mtproto] bindTempAuthKey failed reason=mac_mismatch perm=%d temp=%d", req.PermAuthKeyID, r.session.AuthKeyID64)
		return nil, true, tgerr.New(400, "ENCRYPTED_MESSAGE_INVALID")
	}

	var inner crypto.BindAuthKeyInner
	innerBuf := &bin.Buffer{Buf: plain[32 : 32+msgLen]}
	if err := inner.Decode(innerBuf); err != nil {
		log.Printf("[mtproto] bindTempAuthKey failed reason=inner_decode err=%v", err)
		return nil, true, tgerr.New(400, "ENCRYPTED_MESSAGE_INVALID")
	}
	if inner.Nonce != req.Nonce || inner.PermAuthKeyID != req.PermAuthKeyID {
		log.Printf("[mtproto] bindTempAuthKey failed reason=perm_or_nonce_mismatch perm=%d innerPerm=%d temp=%d", req.PermAuthKeyID, inner.PermAuthKeyID, r.session.AuthKeyID64)
		return nil, true, tgerr.New(400, "ENCRYPTED_MESSAGE_INVALID")
	}
	if inner.TempAuthKeyID != r.session.AuthKeyID64 || inner.TempSessionID != r.session.SessionID {
		// Cryptographic proof under permEntry.Key (AES-IGE + SHA1 MAC + nonce + permID) already succeeded.
		// Never return 400 ENCRYPTED_MESSAGE_INVALID for a tempKey/sessionID transport race, because
		// tgnet treats ENCRYPTED_MESSAGE_INVALID on auth.bindTempAuthKey as permanent key corruption
		// and force-logs out the user. Returning TEMP_AUTH_KEY_EMPTY rejects the bind safely and
		// instructs the client to cleanly re-run only the temporary handshake.
		log.Printf("[mtproto] bindTempAuthKey rejected reason=temp_or_session_mismatch perm=%d outerTemp=%d innerTemp=%d outerSess=%d innerSess=%d",
			req.PermAuthKeyID, r.session.AuthKeyID64, inner.TempAuthKeyID, r.session.SessionID, inner.TempSessionID)
		return nil, true, tgerr.New(400, "TEMP_AUTH_KEY_EMPTY")
	}

	g.linkTempToPermKey(r.ctx, r.session, req.PermAuthKeyID)
	log.Printf("[mtproto] bindTempAuthKey ok perm=%d temp=%d", req.PermAuthKeyID, r.session.AuthKeyID64)
	return &tg.BoolTrue{}, true, nil
}

func (g *Gateway) has2FAEnabled(ctx context.Context, uid string) (bool, error) {
	if g == nil || g.store == nil || strings.TrimSpace(uid) == "" {
		return false, nil
	}
	pw, err := g.store.GetUser2FAPassword(ctx, uid)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	return pw != nil && pw.Enabled && len(pw.Verifier) > 0, nil
}

func (g *Gateway) isUserOnline(uid string) bool {
	if g.hub != nil && g.hub.IsOnline(uid) {
		return true
	}
	g.mu.RLock()
	defer g.mu.RUnlock()
	for _, ls := range g.sessionsByUser[uid] {
		if ls != nil && !ls.withoutUpdates.Load() && !ls.isClientOffline() {
			return true
		}
	}
	return false
}

func (g *Gateway) notifyNewDeviceLogin(r *reqCtx, u *models.User) {
	if u == nil || models.IsSystemUser(u.UID, u.Role) {
		return
	}
	devModel, sysVer := r.session.getDeviceInfo()
	var plat string
	if r.session != nil {
		var dm, sv string
		_, dm, sv, _, plat, _, _ = r.session.getClientMeta()
		if devModel == "" {
			devModel = dm
		}
		if sysVer == "" {
			sysVer = sv
		}
	}
	cleanDev, cleanPlat := api.SanitizeDeviceDisplay(devModel, sysVer, plat)
	title, body := api.FormatLoginAlert(cleanDev, cleanPlat, time.Now())
	g.sendServiceNotification(r.ctx, u.UID, title, body, false)
}

func normalizeTGPhone(raw string) string {
	p := strings.TrimSpace(raw)
	p = strings.TrimPrefix(p, "+")
	var digits strings.Builder
	for _, r := range p {
		if r >= '0' && r <= '9' {
			digits.WriteRune(r)
		}
	}
	d := digits.String()
	if len(d) == 11 && d[0] == '1' && d[1] >= '3' && d[1] <= '9' {
		return "86" + d
	}
	if d != "" {
		return d
	}
	return strings.TrimSpace(raw)
}

func (g *Gateway) mapUser(ctx context.Context, u *models.User, viewerUID string, isSelfOrFriend bool) *tg.User {
	tgID := g.idMap.RegisterUser(u)
	if models.IsSystemUser(u.UID, u.Role) {
		res := &tg.User{
			ID:         models.SystemServiceTGID,
			AccessHash: g.idMap.AccessHash("user", models.SystemServiceTGID),
			Verified:   true,
			Support:    true,
			FirstName:  models.SystemServiceNickname,
			Username:   models.SystemServiceUsername,
			Photo:      g.brandUserProfilePhoto(ctx, brandPhotoID777000),
			Status:     &tg.UserStatusEmpty{},
		}
		res.SetAccessHash(res.AccessHash)
		res.SetFirstName(models.SystemServiceNickname)
		res.SetUsername(models.SystemServiceUsername)
		res.SetPhoto(res.Photo)
		res.SetStatus(&tg.UserStatusEmpty{})
		return res
	}
	isSelf := viewerUID != "" && u.UID == viewerUID
	var viewer *models.User
	var viewerRemark string
	viewerHasTarget := false
	targetHasViewer := false
	blockedByTarget := false
	if !isSelf && viewerUID != "" && g.store != nil {
		viewer, _ = g.store.GetUserByUID(ctx, viewerUID)
		var friendRow bool
		viewerRemark, _, friendRow, _ = g.store.GetFriendship(ctx, viewerUID, u.UID)
		viewerHasTarget = friendRow
		targetHasViewer = g.store.HasContact(ctx, u.UID, viewerUID)
	} else if isSelf {
		viewer = u
	}
	isAdminViewer := viewer != nil && models.IsAdminRole(viewer.Role)
	if !isSelf && !isAdminViewer && viewerUID != "" && g.store != nil {
		blockedByTarget = g.store.IsBlocked(ctx, u.UID, viewerUID)
	}
	_ = isSelfOrFriend
	isMutual := viewerHasTarget && targetHasViewer

	firstName := strings.TrimSpace(u.Nickname)
	if firstName == "" {
		firstName = u.Username
	}
	if !isSelf && strings.TrimSpace(viewerRemark) != "" {
		firstName = strings.TrimSpace(viewerRemark)
	}

	// Privacy lookup for phoneNumber, lastSeen, and profilePhoto (admins & self always bypass).
	// P0-5: Target's "contacts only" privacy strictly requires HasContact(target, viewer)!
	var phoneRule, lastSeenRule, profilePhotoRule *models.PrivacyRule
	canContactCheck := isSelf || targetHasViewer
	if !isSelf && !isAdminViewer && g.store != nil {
		if rules := g.getUserPrivacyCached(ctx, u.UID); rules != nil {
			if r, ok := rules[models.PrivacyKeyPhoneNumber]; ok {
				cp := r
				phoneRule = &cp
			}
			if r, ok := rules[models.PrivacyKeyLastSeen]; ok {
				cp := r
				lastSeenRule = &cp
			}
			if r, ok := rules[models.PrivacyKeyProfilePhoto]; ok {
				cp := r
				profilePhotoRule = &cp
			}
		}
	}

	var status tg.UserStatusClass
	showLastSeen := isSelf || isAdminViewer ||
		(!blockedByTarget && g.isOnlinePresenceAllowedForViewer(ctx, viewerUID) && models.CanViewUserLastSeen(viewer, u, canContactCheck, lastSeenRule))
	if !showLastSeen {
		status = &tg.UserStatusEmpty{}
	} else if g.isUserOnline(u.UID) {
		status = &tg.UserStatusOnline{Expires: int(time.Now().Unix()) + 300}
	} else if u.LastSeenAt != nil && !u.LastSeenAt.IsZero() {
		status = &tg.UserStatusOffline{WasOnline: int(u.LastSeenAt.Unix())}
	} else {
		status = &tg.UserStatusRecently{}
	}

	username := u.Username
	// Admins ALWAYS get phone & username ignoring privacy and admin_bypass_flags.
	// Regular non-contacts respect allow_add_contact=false.
	if !isSelf && !isAdminViewer && !viewerHasTarget && !targetHasViewer && viewerUID != "" && g.store != nil {
		if settings, err := g.store.GetSettings(ctx); err == nil && !settings.Features.AllowAddContact {
			username = ""
		}
	}

	fileID, avatarMF, hasVideo, _, _, _ := g.resolveUserAvatarMeta(ctx, u)
	res := &tg.User{
		ID:            tgID,
		AccessHash:    g.idMap.AccessHash("user", tgID),
		Self:          isSelf,
		Contact:       viewerHasTarget && !isSelf,
		MutualContact: isMutual && !isSelf,
		Premium:       false, // Round 12: remove fake Premium badge; native clients play video avatars directly from HasVideo/VideoSizes.
		FirstName:     firstName,
		Status:        status,
		Verified:      models.IsAdminRole(u.Role),
	}
	if username != "" {
		res.SetUsername(username)
	}
	// Phone visibility: only set Phone flag when visible AND non-empty (NEVER send "" when hidden).
	if !blockedByTarget && models.CanViewUserPhone(viewer, u, canContactCheck, phoneRule) && strings.TrimSpace(u.Phone) != "" {
		res.SetPhone(normalizeTGPhone(u.Phone))
	}
	// P2-2 & P1-PRIV-1: Hide profile photo when blocked by target OR denied by PrivacyKeyProfilePhoto (admins/self bypass).
	canViewPhoto := isSelf || isAdminViewer || (!blockedByTarget && models.CanViewUserProfilePhoto(viewer, u, canContactCheck, profilePhotoRule))
	if canViewPhoto && fileID != "" {
		pid := g.idMap.FileID(fileID)
		up := &tg.UserProfilePhoto{
			HasVideo: hasVideo,
			PhotoID:  pid,
			DCID:     g.dcFromCtx(ctx),
		}
		if stripped := g.avatarStrippedThumb(ctx, avatarMF); len(stripped) > 3 {
			up.SetStrippedThumb(stripped)
		}
		res.Photo = up
	}
	if !blockedByTarget && viewerUID != "" && g.store != nil && !models.IsSystemUser(u.UID, u.Role) {
		settings, sErr := g.store.GetSettings(ctx)
		allowStories := sErr != nil || settings.Features.AllowStories || (isAdminViewer && settings.AdminBypassFlags)
		if allowStories {
			if activeMap, aErr := g.store.ListUsersWithActiveStories(ctx, viewerUID, []string{u.UID}); aErr == nil {
				if st, ok := activeMap[u.UID]; ok && st.StoryID != "" {
					if maxID := g.idMap.MsgID(st.StoryID); maxID > 0 {
						rs := tg.RecentStory{}
						rs.SetMaxID(maxID)
						res.SetStoriesMaxID(rs)
					}
				}
			}
		}
	}
	return res
}

func isValidMediaVariantSegmentMT(seg string) bool {
	switch strings.ToLower(strings.TrimSpace(seg)) {
	case "", "orig", "m", "x", "s", "l", "thumb", "poster", "preview", "raw", "faststart":
		return true
	default:
		return false
	}
}

func hasUnsafeURLCharsOrTraversalMT(raw string, parsed *url.URL) bool {
	if raw == "" || parsed == nil {
		return true
	}
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c < 0x20 || c == 0x7f || c == '\\' {
			return true
		}
	}
	if parsed.Opaque != "" {
		return true
	}
	if parsed.Scheme != "" {
		if !strings.EqualFold(parsed.Scheme, "http") && !strings.EqualFold(parsed.Scheme, "https") {
			return true
		}
		if parsed.Host == "" {
			return true
		}
	} else if parsed.Host != "" {
		// Reject protocol-relative //host/... URLs.
		return true
	}
	escPath := strings.ToLower(parsed.EscapedPath())
	if strings.Contains(escPath, "%2e") || strings.Contains(escPath, "%2f") || strings.Contains(escPath, "%5c") {
		return true
	}
	for _, seg := range strings.Split(parsed.Path, "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

func extractMediaFileIDFromURL(rawURL string) string {
	raw := strings.TrimSpace(rawURL)
	if raw == "" {
		return ""
	}
	parsed, err := url.Parse(raw)
	if err != nil || hasUnsafeURLCharsOrTraversalMT(raw, parsed) {
		return ""
	}
	p := parsed.Path
	if strings.HasPrefix(p, "/api/v1/media/") {
		if !strings.HasPrefix(parsed.EscapedPath(), "/api/v1/media/") ||
			(parsed.RawPath != "" && !strings.HasPrefix(parsed.RawPath, "/api/v1/media/")) {
			return ""
		}
		rest := strings.TrimPrefix(p, "/api/v1/media/")
		if rest == "" || strings.HasPrefix(rest, "/") {
			return ""
		}
		segs := strings.Split(rest, "/")
		if len(segs) > 2 {
			return ""
		}
		fid := strings.TrimSpace(segs[0])
		if fid == "" || fid == "." || fid == ".." || strings.ContainsAny(fid, " \t\r\n?#\\") {
			return ""
		}
		if len(segs) == 2 && !isValidMediaVariantSegmentMT(segs[1]) {
			return ""
		}
		return fid
	}
	if parsed.Scheme == "" && parsed.Host == "" && parsed.RawQuery == "" && parsed.Fragment == "" &&
		parsed.Path == raw && !strings.ContainsAny(raw, "/\\?# \t\r\n:") && len(raw) >= 6 {
		return raw
	}
	return ""
}

// RegisterWebQRLoginToken registers a REST-created QR login token in the shared MTProto QR table
// so native Android/iOS/Desktop clients scanning tg://login?token=... via auth.acceptLoginToken
// can authorize the waiting Web session seamlessly.
func (g *Gateway) RegisterWebQRLoginToken(rawTok []byte, ttl time.Duration) error {
	if g == nil || len(rawTok) < 16 {
		return fmt.Errorf("invalid qr token")
	}
	if ttl <= 0 {
		ttl = 60 * time.Second
	}
	now := time.Now()
	tokCopy := append([]byte(nil), rawTok...)
	tokKey := hex.EncodeToString(tokCopy)
	g.qrLoginMu.Lock()
	defer g.qrLoginMu.Unlock()
	for k, e := range g.qrLoginTokens {
		if e == nil || now.After(e.ExpiresAt) {
			delete(g.qrLoginTokens, k)
		}
	}
	if len(g.qrLoginTokens) >= maxQRLoginTokens {
		return fmt.Errorf("too many active qr login tokens")
	}
	g.qrLoginTokens[tokKey] = &qrLoginEntry{
		Token:               tokCopy,
		WaiterSession:       nil,
		WaiterPermAuthKeyID: 0,
		IsWebOrigin:         true,
		ExpiresAt:           now.Add(ttl),
	}
	return nil
}

// ConsumeWebQRLoginToken checks the status of a shared QR login token ("pending", "expired", or "authorized").
// When authorized, it atomically consumes the token and returns the approving user's UID.
func (g *Gateway) ConsumeWebQRLoginToken(rawTok []byte) (uid string, status string) {
	if g == nil || len(rawTok) < 16 {
		return "", "expired"
	}
	tokKey := hex.EncodeToString(rawTok)
	now := time.Now()
	g.qrLoginMu.Lock()
	defer g.qrLoginMu.Unlock()
	entry, ok := g.qrLoginTokens[tokKey]
	if !ok || entry == nil || now.After(entry.ExpiresAt) {
		delete(g.qrLoginTokens, tokKey)
		return "", "expired"
	}
	// SRV-R31-03: Strictly reject MTProto-origin tokens WITHOUT deleting them!
	if !entry.IsWebOrigin || entry.WaiterPermAuthKeyID != 0 || entry.WaiterSession != nil {
		return "", "expired"
	}
	if entry.AcceptedUID == "" {
		return "", "pending"
	}
	acceptedUID := entry.AcceptedUID
	delete(g.qrLoginTokens, tokKey)
	return acceptedUID, "authorized"
}

// AcceptWebQRLoginToken allows an authenticated REST client to approve a QR login token.
func (g *Gateway) AcceptWebQRLoginToken(rawTok []byte, uid string) error {
	if g == nil || len(rawTok) < 16 || strings.TrimSpace(uid) == "" {
		return fmt.Errorf("AUTH_TOKEN_EXPIRED")
	}
	tokKey := hex.EncodeToString(rawTok)
	now := time.Now()
	g.qrLoginMu.Lock()
	entry, ok := g.qrLoginTokens[tokKey]
	if !ok || entry == nil || now.After(entry.ExpiresAt) {
		delete(g.qrLoginTokens, tokKey)
		g.qrLoginMu.Unlock()
		return fmt.Errorf("AUTH_TOKEN_EXPIRED")
	}
	if entry.AcceptedUID != "" && entry.AcceptedUID != uid {
		g.qrLoginMu.Unlock()
		return fmt.Errorf("AUTH_TOKEN_ALREADY_ACCEPTED")
	}
	entry.AcceptedUID = uid
	waiter := entry.WaiterSession
	waiterPerm := entry.WaiterPermAuthKeyID
	g.qrLoginMu.Unlock()

	if (waiter == nil || waiter.getConn() == nil) && waiterPerm != 0 {
		g.mu.RLock()
		for _, ls := range g.liveSessions {
			if ls != nil && ls.getConn() != nil && g.permKeyForAuthKeyLocked(ls.AuthKeyID64) == waiterPerm {
				waiter = ls
				break
			}
		}
		g.mu.RUnlock()
	}
	if waiter != nil && waiter.getConn() != nil {
		_ = g.sendEncrypted(context.Background(), waiter, proto.MessageFromServer, true, &tg.UpdateShort{
			Update: &tg.UpdateLoginToken{},
			Date:   int(now.Unix()),
		})
	}
	return nil
}

