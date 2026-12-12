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
	"log"
	"net"
	"net/url"
	"strings"
	"sync"
	"time"

	"fadianbao/server/internal/api"
	"fadianbao/server/internal/models"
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

func pruneRateMapLocked(m map[string][]time.Time, cutoff time.Time) {
	if len(m) <= 4096 {
		return
	}
	for k, v := range m {
		kept := pruneTimestamps(v, cutoff)
		if len(kept) == 0 {
			delete(m, k)
		} else {
			m[k] = kept
		}
	}
}

func (g *Gateway) checkSendCodeAllowed(ip, phone string) bool {
	now := time.Now()
	cutoff := now.Add(-authRateWindow)
	g.authRateMu.Lock()
	defer g.authRateMu.Unlock()
	if g.sendCodeHits == nil {
		g.sendCodeHits = make(map[string][]time.Time)
	}
	pruneRateMapLocked(g.sendCodeHits, cutoff)

	ipKey := ""
	if ip != "" {
		ipKey = "ip:" + ip
		hits := pruneTimestamps(g.sendCodeHits[ipKey], cutoff)
		if len(hits) >= authSendCodeMaxPerIPPerMin {
			g.sendCodeHits[ipKey] = hits
			return false
		}
		g.sendCodeHits[ipKey] = append(hits, now)
	}
	if p := strings.ToLower(strings.TrimSpace(phone)); p != "" {
		uKey := "user:" + p
		hits := pruneTimestamps(g.sendCodeHits[uKey], cutoff)
		if len(hits) >= authSendCodeMaxPerKeyPerMin {
			g.sendCodeHits[uKey] = hits
			return false
		}
		g.sendCodeHits[uKey] = append(hits, now)
	}
	return true
}

func (g *Gateway) checkSignInAllowed(ip, login string) bool {
	now := time.Now()
	cutoff := now.Add(-authRateWindow)
	g.authRateMu.Lock()
	defer g.authRateMu.Unlock()
	if g.authFailures == nil {
		return true
	}
	if ip != "" {
		ipKey := "ip:" + ip
		hits := pruneTimestamps(g.authFailures[ipKey], cutoff)
		g.authFailures[ipKey] = hits
		if len(hits) >= authSignInMaxFailuresPerMin {
			return false
		}
	}
	if u := strings.ToLower(strings.TrimSpace(login)); u != "" {
		uKey := "user:" + u
		hits := pruneTimestamps(g.authFailures[uKey], cutoff)
		g.authFailures[uKey] = hits
		if len(hits) >= authSignInMaxFailuresPerMin {
			return false
		}
	}
	return true
}

func (g *Gateway) recordSignInFailure(ip, login string) {
	now := time.Now()
	cutoff := now.Add(-authRateWindow)
	g.authRateMu.Lock()
	defer g.authRateMu.Unlock()
	if g.authFailures == nil {
		g.authFailures = make(map[string][]time.Time)
	}
	pruneRateMapLocked(g.authFailures, cutoff)
	if ip != "" {
		ipKey := "ip:" + ip
		g.authFailures[ipKey] = append(pruneTimestamps(g.authFailures[ipKey], cutoff), now)
	}
	if u := strings.ToLower(strings.TrimSpace(login)); u != "" {
		uKey := "user:" + u
		g.authFailures[uKey] = append(pruneTimestamps(g.authFailures[uKey], cutoff), now)
	}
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
		sendUnifiedAuthCode := func(mobile, inviteCode string, forceSMS bool) (bin.Encoder, bool, error) {
			if g.apiSrv == nil {
				return nil, true, tgerr.New(500, "SMS_SEND_FAILED")
			}
			res, smsErr := g.apiSrv.SendAuthCode(r.ctx, ip, mobile, forceSMS)
			if smsErr != nil {
				return nil, true, mapSMSErr(smsErr)
			}
			norm, _ := api.NormalizeChinaPhone(mobile)
			out := &tg.AuthSentCode{
				PhoneCodeHash: "fdb-sms-auth:" + norm + "|" + strings.TrimSpace(inviteCode),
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
			return &tg.AuthSentCode{
				Type:          &tg.AuthSentCodeTypeSMS{Length: 6},
				PhoneCodeHash: "fdb-sms:" + norm,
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
			hMobile, hInvite, _ := strings.Cut(rest, "|")
			if strings.TrimSpace(hMobile) != "" {
				mobile = strings.TrimSpace(hMobile)
			}
			inviteCode = strings.TrimSpace(hInvite)
		} else if strings.HasPrefix(req.PhoneCodeHash, "fdb-sms:") {
			if hMobile := strings.TrimSpace(strings.TrimPrefix(req.PhoneCodeHash, "fdb-sms:")); hMobile != "" {
				mobile = hMobile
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
		return &tg.AuthSentCode{
			Type:          &tg.AuthSentCodeTypeSMS{Length: 6},
			PhoneCodeHash: "fdb-sms-auth:" + norm + "|" + inviteCode,
			Timeout:       res.CooldownSec,
		}, true, nil

	case tg.AuthCancelCodeRequestTypeID:
		var req tg.AuthCancelCodeRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		mobile := strings.TrimSpace(req.PhoneNumber)
		if strings.HasPrefix(req.PhoneCodeHash, "fdb-sms-auth:") {
			rest := strings.TrimPrefix(req.PhoneCodeHash, "fdb-sms-auth:")
			if hMobile, _, _ := strings.Cut(rest, "|"); strings.TrimSpace(hMobile) != "" {
				mobile = strings.TrimSpace(hMobile)
			}
		}
		if g.apiSrv != nil && mobile != "" {
			g.apiSrv.CancelAuthCode(mobile)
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
			normPhone, inviteCode, _ := strings.Cut(rest, "|")
			normPhone = strings.TrimSpace(normPhone)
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

	case tg.AuthSignUpRequestTypeID:
		var req tg.AuthSignUpRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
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
		return &tg.AuthLoggedOut{}, true, nil

	case tg.AuthResetAuthorizationsRequestTypeID:
		u, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.AuthResetAuthorizationsRequest
		_ = req.Decode(r.buf)
		_, _, _, _, _, _, keepSid := r.session.getClientMeta()
		if keepSid == "" {
			keepSid = mtSessionIDForPermKey(g.permKeyForAuthKey(r.session.AuthKeyID64))
		}
		// P0-6: Unconfirmed new sessions MUST NOT terminate older/confirmed devices!
		if keepSid != "" {
			if curSess, sErr := g.store.GetSessionByID(r.ctx, keepSid); sErr == nil && curSess != nil && curSess.Unconfirmed {
				return nil, true, tgerr.New(406, "FRESH_RESET_AUTHORISATION_FORBIDDEN")
			}
		}
		_ = g.store.RevokeOtherSessions(r.ctx, u.UID, keepSid)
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
		now := time.Now()
		g.qrLoginMu.Lock()
		var existing *qrLoginEntry
		for k, entry := range g.qrLoginTokens {
			if now.After(entry.ExpiresAt) {
				delete(g.qrLoginTokens, k)
				continue
			}
			if entry.WaiterSession == r.session {
				existing = entry
			}
		}
		if existing != nil && existing.AcceptedUID != "" {
			acceptedUID := existing.AcceptedUID
			delete(g.qrLoginTokens, hex.EncodeToString(existing.Token))
			g.qrLoginMu.Unlock()
			u, err := g.store.GetUserByUID(r.ctx, acceptedUID)
			if err == nil && u != nil && u.IsFrozen() {
				return nil, true, tgerr.New(401, "USER_DEACTIVATED_BAN")
			}
			if err != nil || u == nil || u.Status != "active" {
				return nil, true, tgerr.New(401, "AUTH_TOKEN_EXPIRED")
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
		if !allowQRTokenForIP(g.remoteIP(r), now) {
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
			Token:         tok,
			WaiterSession: r.session,
			ExpiresAt:     exp,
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
		g.qrLoginMu.Unlock()

		// Notify waiting Desktop session immediately via UpdateLoginToken so it calls exportLoginToken again!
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
		tokKey := hex.EncodeToString(req.Token)
		now := time.Now()
		g.qrLoginMu.Lock()
		entry, ok := g.qrLoginTokens[tokKey]
		if !ok || entry == nil || now.After(entry.ExpiresAt) || entry.AcceptedUID == "" {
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
		now := int(time.Now().Unix())
		apiID, devModel, sysVer, appVer, plat, createdAt, curDBSid := r.session.getClientMeta()
		if curDBSid == "" {
			curDBSid = mtSessionIDForPermKey(g.permKeyForAuthKey(r.session.AuthKeyID64))
		}
		if plat == "" {
			plat = "FaDianBao"
		}
		if sysVer == "" {
			sysVer = plat
		}
		curAPIID, curAppName, curAppVer, curCleanDev := resolveAuthorizationBranding(apiID, plat, devModel, appVer)
		createdTS := now
		if !createdAt.IsZero() {
			createdTS = int(createdAt.Unix())
		}
		auths := []tg.Authorization{
			{
				Current:       true,
				OfficialApp:   true,
				Hash:          0,
				DeviceModel:   curCleanDev,
				Platform:      plat,
				SystemVersion: sysVer,
				APIID:         curAPIID,
				AppName:       curAppName,
				AppVersion:    curAppVer,
				DateCreated:   createdTS,
				DateActive:    now,
				IP:            "安全加密连接",
				Country:       "安全加密连接",
			},
		}
		for _, s := range sessions {
			if s.RevokedAt != nil || (curDBSid != "" && s.SessionID == curDBSid) {
				continue
			}
			sv := s.SystemVersion
			if sv == "" {
				sv = s.Platform
			}
			sAPIID, sAppName, sAppVer, sCleanDev := resolveAuthorizationBranding(0, s.Platform, s.DeviceName, s.AppVersion)
			auths = append(auths, tg.Authorization{
				Hash:          g.sessionHash(s.SessionID),
				OfficialApp:   true,
				Unconfirmed:   s.Unconfirmed,
				DeviceModel:   sCleanDev,
				Platform:      s.Platform,
				SystemVersion: sv,
				APIID:         sAPIID,
				AppName:       sAppName,
				AppVersion:    sAppVer,
				DateCreated:   int(s.CreatedAt.Unix()),
				DateActive:    int(s.LastActiveAt.Unix()),
				IP:            "安全加密连接",
				Country:       "安全加密连接",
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
		_, _, _, _, _, _, curDBSid := r.session.getClientMeta()
		if curDBSid == "" {
			curDBSid = mtSessionIDForPermKey(g.permKeyForAuthKey(r.session.AuthKeyID64))
		}
		var curSess *models.UserSession
		if curDBSid != "" {
			curSess, _ = g.store.GetSessionByID(r.ctx, curDBSid)
		}
		sessions, _ := g.store.ListSessions(r.ctx, u.UID)
		for _, s := range sessions {
			if s.RevokedAt != nil {
				continue
			}
			if g.sessionHash(s.SessionID) == req.Hash {
				// P0-6: Unconfirmed sessions MUST NOT kick older or confirmed devices!
				if curSess != nil && curSess.Unconfirmed && s.SessionID != curSess.SessionID {
					if !s.Unconfirmed || s.ConfirmedAt != nil || s.CreatedAt.Before(curSess.CreatedAt) {
						return nil, true, tgerr.New(406, "FRESH_RESET_AUTHORISATION_FORBIDDEN")
					}
				}
				_ = g.store.RevokeSession(r.ctx, u.UID, s.SessionID)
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
			_, _, _, _, _, _, curDBSid := r.session.getClientMeta()
			if curDBSid == "" {
				curDBSid = mtSessionIDForPermKey(g.permKeyForAuthKey(r.session.AuthKeyID64))
			}
			// P0-6: Reject confirmation from an unconfirmed session and reject self-confirmation!
			if curDBSid != "" {
				if curSess, sErr := g.store.GetSessionByID(r.ctx, curDBSid); sErr == nil && curSess != nil && curSess.Unconfirmed {
					return nil, true, tgerr.New(406, "FRESH_CHANGE_AUTHORISATION_FORBIDDEN")
				}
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
		days := req.AuthorizationTTLDays
		if days <= 0 {
			days = 365
		}
		_ = g.store.SetAccountTTL(r.ctx, u.UID, days)
		return &tg.BoolTrue{}, true, nil
	}
	return nil, false, nil
}

const maxQRLoginTokens = 5000

var (
	qrRateMu   sync.Mutex
	qrRateByIP = map[string][]time.Time{}
)

func allowQRTokenForIP(ip string, now time.Time) bool {
	if ip == "" {
		ip = "local"
	}
	cutoff := now.Add(-time.Minute)
	qrRateMu.Lock()
	defer qrRateMu.Unlock()
	if len(qrRateByIP) > 4096 {
		for k, ts := range qrRateByIP {
			if len(ts) == 0 || ts[len(ts)-1].Before(cutoff) {
				delete(qrRateByIP, k)
			}
		}
	}
	hist := qrRateByIP[ip]
	kept := hist[:0]
	for _, t := range hist {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	if len(kept) >= 30 {
		qrRateByIP[ip] = kept
		return false
	}
	qrRateByIP[ip] = append(kept, now)
	return true
}

// sanitizeDeviceModel normalizes raw Android/mobile Build strings (e.g. "unknownAndroid SDK built for x86_64").
func sanitizeDeviceModel(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" || strings.EqualFold(s, "unknown") {
		return "发电报客户端"
	}
	low := strings.ToLower(s)
	if strings.HasPrefix(low, "unknownandroid") {
		s = "Android " + strings.TrimSpace(s[len("unknownandroid"):])
	} else if strings.HasPrefix(low, "unknown ") {
		s = strings.TrimSpace(s[len("unknown "):])
	}
	s = strings.Join(strings.Fields(s), " ")
	low = strings.ToLower(s)
	if strings.Contains(low, "android sdk built for") {
		return "Android 设备"
	}
	return s
}

// resolveAuthorizationBranding maps platform/device metadata to distinct non-hardcoded APIIDs,
// localized FaDianBao AppName, accurate AppVersion (never stale 4.5.0), and sanitized DeviceModel.
func resolveAuthorizationBranding(apiID int, platform, deviceModel, appVersion string) (outAPIID int, appName, outAppVer, cleanDevice string) {
	cleanDevice = sanitizeDeviceModel(deviceModel)
	outAppVer = strings.TrimSpace(appVersion)
	if outAppVer == "" || outAppVer == "4.5.0" {
		outAppVer = "4.6.2"
	}
	pLow := strings.ToLower(strings.TrimSpace(platform))
	dLow := strings.ToLower(cleanDevice)

	switch {
	case strings.Contains(pLow, "android") || strings.Contains(dLow, "android"):
		appName = "发电报 Android"
		outAPIID = 21724
	case strings.Contains(pLow, "ios") || strings.Contains(dLow, "iphone") || strings.Contains(dLow, "ipad"):
		appName = "发电报 iOS"
		outAPIID = 10840
	case strings.Contains(pLow, "web") || strings.Contains(dLow, "chrome") || strings.Contains(dLow, "safari") || strings.Contains(dLow, "browser") || strings.Contains(dLow, "firefox") || strings.Contains(dLow, "edge"):
		appName = "发电报网页端"
		outAPIID = 2496
	default:
		appName = "发电报桌面版"
		outAPIID = 2834
	}
	// Preserve caller's explicit non-legacy APIID if provided.
	if apiID > 0 && apiID != 2040 {
		outAPIID = apiID
	}
	return outAPIID, appName, outAppVer, cleanDevice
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
	_, devModel, sysVer, appVer, plat, _, _ := r.session.getClientMeta()
	devModel = sanitizeDeviceModel(devModel)
	if plat == "" {
		plat = "mtproto"
	}
	if appVer == "" || appVer == "4.5.0" {
		appVer = "4.6.2"
	}
	permKeyID := g.permKeyForAuthKey(r.session.AuthKeyID64)
	if permKeyID == 0 {
		permKeyID = r.session.AuthKeyID64
	}
	sid := mtSessionIDForPermKey(permKeyID)
	r.session.setDBSessionID(sid)

	// P0-6: Clear any prior revocation entry for this permKeyID/sessionID upon fresh successful login!
	g.clearRevoked(permKeyID, sid)

	// Check if user already has >=1 older active session -> mark new login unconfirmed for banner!
	hasOlderActive := false
	if existing, err := g.store.ListSessions(r.ctx, uid); err == nil {
		for _, s := range existing {
			if s.RevokedAt == nil && s.SessionID != sid {
				hasOlderActive = true
				break
			}
		}
	}

	now := time.Now()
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
			log.Printf("[mtproto] CreateSession failed after retry uid=%s sid=%s: %v", uid, sid, err2)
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
	return nil
}

// handleBindTempAuthKey implements MTProto 2.0 PFS temporary-to-permanent auth key binding
// (auth.bindTempAuthKey#cdd42a05). The inner payload is encrypted using MTProto v1 KDF
// (crypto.KeysV1 + AES-256-IGE + SHA1 msg_key) under the permanent auth key.
func (g *Gateway) handleBindTempAuthKey(r *reqCtx, req *tg.AuthBindTempAuthKeyRequest) (bin.Encoder, bool, error) {
	if r.session == nil || req.PermAuthKeyID == 0 {
		log.Printf("[mtproto] bindTempAuthKey failed reason=nil_session_or_perm")
		return nil, true, tgerr.New(400, "ENCRYPTED_MESSAGE_INVALID")
	}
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
		log.Printf("[mtproto] bindTempAuthKey failed reason=perm_not_found perm=%d temp=%d", req.PermAuthKeyID, r.session.AuthKeyID64)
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
	if inner.Nonce != req.Nonce ||
		inner.PermAuthKeyID != req.PermAuthKeyID ||
		inner.TempAuthKeyID != r.session.AuthKeyID64 ||
		inner.TempSessionID != r.session.SessionID {
		log.Printf("[mtproto] bindTempAuthKey failed reason=field_mismatch perm=%d temp=%d", req.PermAuthKeyID, r.session.AuthKeyID64)
		return nil, true, tgerr.New(400, "ENCRYPTED_MESSAGE_INVALID")
	}

	g.linkTempToPermKey(r.ctx, r.session, req.PermAuthKeyID)
	log.Printf("[mtproto] bindTempAuthKey ok perm=%d temp=%d", req.PermAuthKeyID, r.session.AuthKeyID64)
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

func (g *Gateway) notifyNewDeviceLogin(r *reqCtx, u *models.User) {
	if u == nil || models.IsSystemUser(u.UID, u.Role) {
		return
	}
	devModel, sysVer := r.session.getDeviceInfo()
	if devModel == "" && r.session != nil {
		var dm, sv, plat string
		_, dm, sv, _, plat, _, _ = r.session.getClientMeta()
		if dm != "" {
			devModel = dm
		} else {
			devModel = plat
		}
		if sysVer == "" {
			sysVer = sv
		}
	}
	title, body := api.FormatLoginAlert(devModel, sysVer, time.Now())
	g.sendServiceNotification(r.ctx, u.UID, title, body, false)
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
	isFriend := false
	if !isSelf && viewerUID != "" && g.store != nil {
		viewer, _ = g.store.GetUserByUID(ctx, viewerUID)
		var friendRow bool
		viewerRemark, _, friendRow, _ = g.store.GetFriendship(ctx, viewerUID, u.UID)
		isFriend = friendRow
	} else if isSelf {
		viewer = u
	}
	isAdminViewer := viewer != nil && models.IsAdminRole(viewer.Role)
	isContact := isSelf || isSelfOrFriend || isFriend

	firstName := strings.TrimSpace(u.Nickname)
	if firstName == "" {
		firstName = u.Username
	}
	if !isSelf && strings.TrimSpace(viewerRemark) != "" {
		firstName = strings.TrimSpace(viewerRemark)
	}

	// Privacy lookup for phoneNumber and lastSeen (admins & self always bypass).
	var phoneRule, lastSeenRule *models.PrivacyRule
	canContactCheck := isContact
	if !isSelf && !isAdminViewer && g.store != nil {
		if !canContactCheck && viewerUID != "" {
			canContactCheck = g.store.IsFriend(ctx, u.UID, viewerUID)
		}
		if rules, err := g.store.GetUserPrivacySettings(ctx, u.UID); err == nil {
			if r, ok := rules[models.PrivacyKeyPhoneNumber]; ok {
				cp := r
				phoneRule = &cp
			}
			if r, ok := rules[models.PrivacyKeyLastSeen]; ok {
				cp := r
				lastSeenRule = &cp
			}
		}
	}

	var status tg.UserStatusClass
	showLastSeen := isSelf || isAdminViewer ||
		(g.isOnlinePresenceAllowedForViewer(ctx, viewerUID) && models.CanViewUserLastSeen(viewer, u, canContactCheck, lastSeenRule))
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
	if !isSelf && !isAdminViewer && !isContact && viewerUID != "" && g.store != nil {
		if settings, err := g.store.GetSettings(ctx); err == nil && !settings.Features.AllowAddContact {
			username = ""
		}
	}

	fileID, avatarMF, hasVideo, _, _, _ := g.resolveUserAvatarMeta(ctx, u)
	res := &tg.User{
		ID:            tgID,
		AccessHash:    g.idMap.AccessHash("user", tgID),
		Self:          isSelf,
		Contact:       isContact && !isSelf,
		MutualContact: isContact && !isSelf,
		Premium:       isSelf || hasVideo,
		FirstName:     firstName,
		Status:        status,
		Verified:      models.IsAdminRole(u.Role),
	}
	if username != "" {
		res.SetUsername(username)
	}
	// Phone visibility: only set Phone flag when visible AND non-empty (NEVER send "" when hidden).
	if models.CanViewUserPhone(viewer, u, canContactCheck, phoneRule) && strings.TrimSpace(u.Phone) != "" {
		res.SetPhone(strings.TrimSpace(u.Phone))
	}
	if fileID != "" {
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
