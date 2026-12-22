package api

import (
	"context"
	"crypto/md5"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math/big"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"fadianbao/server/internal/config"
	"fadianbao/server/internal/models"
)

const (
	smsCodeTTL          = 5 * time.Minute
	smsCooldownDuration = 60 * time.Second
	smsMaxVerifyTries   = 5
	smsMaxPhonePerDay   = 10
	smsMaxIPPerHour     = 30
	smsMaxLogEntries    = 100
)

var chinaTimeZone = time.FixedZone("CST", 8*3600)

// SMSError carries an HTTP status code, an MTProto RPC error token, and a Chinese user message.
type SMSError struct {
	Status        int
	RPCCode       string
	Message       string
	RetryAfterSec int
}

func (e *SMSError) Error() string { return e.Message }

type SMSLogEntry struct {
	ID          string    `json:"id"`
	PhoneMasked string    `json:"phone_masked"`
	Scene       string    `json:"scene"`
	Status      string    `json:"status"` // success | failed | report
	TaskID      string    `json:"task_id,omitempty"`
	RemainPoint int64     `json:"remain_point,omitempty"`
	Message     string    `json:"message,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
}

type AuthCodeResult struct {
	DeliveryChannel string `json:"delivery_channel"` // "app" | "sms"
	CanFallbackSMS  bool   `json:"can_fallback_sms"`
	CooldownSec     int    `json:"cooldown_sec"`
	ExpiresInSec    int    `json:"expires_in_sec"`
}

type smsCodeEntry struct {
	Code          string
	PhoneCodeHash string
	Scene         string
	Channel       string // "app" | "sms"
	SentAt        time.Time
	ExpiresAt     time.Time
	Attempts      int
	InFlight      bool
}

type SMSManager struct {
	mu           sync.Mutex
	codes        map[string]*smsCodeEntry
	phoneDaily   map[string][]time.Time
	ipHourly     map[string][]time.Time
	cancelIPHits map[string][]time.Time
	logs         []SMSLogEntry
	httpClient   *http.Client
	allowLocalFn func() bool
	nowFn        func() time.Time
}

func newSMSManager() *SMSManager {
	m := &SMSManager{
		codes:        make(map[string]*smsCodeEntry),
		phoneDaily:   make(map[string][]time.Time),
		ipHourly:     make(map[string][]time.Time),
		cancelIPHits: make(map[string][]time.Time),
		logs:         make([]SMSLogEntry, 0, 32),
		nowFn:        time.Now,
	}
	m.configureSSRFTransport(defaultSafeDialContext, nil)
	return m
}

func (m *SMSManager) configureSSRFTransport(dialFn translateDialFunc, allowLocalFn func() bool) {
	if dialFn == nil {
		dialFn = defaultSafeDialContext
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.allowLocalFn = allowLocalFn
	m.httpClient = &http.Client{
		Timeout: 15 * time.Second,
		Transport: &http.Transport{
			DialContext:           dialFn,
			ResponseHeaderTimeout: 15 * time.Second,
			DisableKeepAlives:     true,
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return fmt.Errorf("too many redirects")
			}
			scheme := strings.ToLower(strings.TrimSpace(req.URL.Scheme))
			if scheme != "http" && scheme != "https" {
				return fmt.Errorf("disallowed redirect scheme")
			}
			allowLocal := allowLocalFn != nil && allowLocalFn()
			if !allowLocal && isSSRFBlockedHostname(req.URL.Hostname()) {
				return errProxySSRFBlocked
			}
			return nil
		},
	}
}

func (m *SMSManager) now() time.Time {
	if m.nowFn != nil {
		return m.nowFn()
	}
	return time.Now()
}

const smsMaxTrackedKeys = 20000

func (m *SMSManager) enforceMapBoundsLocked(now time.Time) {
	if len(m.codes) > smsMaxTrackedKeys {
		for phone, entry := range m.codes {
			if entry == nil || (!entry.InFlight && now.After(entry.ExpiresAt)) || (entry.InFlight && now.Sub(entry.SentAt) > 2*time.Minute) {
				delete(m.codes, phone)
			}
		}
		for len(m.codes) > smsMaxTrackedKeys {
			for k := range m.codes {
				delete(m.codes, k)
				break
			}
		}
	}
	if len(m.phoneDaily) > smsMaxTrackedKeys {
		dayCutoff := now.Add(-24 * time.Hour)
		for phone, hits := range m.phoneDaily {
			kept := pruneTimeWindow(hits, dayCutoff)
			if len(kept) == 0 {
				delete(m.phoneDaily, phone)
			} else {
				m.phoneDaily[phone] = kept
			}
		}
		for len(m.phoneDaily) > smsMaxTrackedKeys {
			for k := range m.phoneDaily {
				delete(m.phoneDaily, k)
				break
			}
		}
	}
	if len(m.ipHourly) > smsMaxTrackedKeys {
		hourCutoff := now.Add(-time.Hour)
		for ip, hits := range m.ipHourly {
			kept := pruneTimeWindow(hits, hourCutoff)
			if len(kept) == 0 {
				delete(m.ipHourly, ip)
			} else {
				m.ipHourly[ip] = kept
			}
		}
		for len(m.ipHourly) > smsMaxTrackedKeys {
			for k := range m.ipHourly {
				delete(m.ipHourly, k)
				break
			}
		}
	}
}

// Prune removes expired verification codes and stale rate-limit windows so memory remains bounded.
func (m *SMSManager) Prune() {
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	for phone, entry := range m.codes {
		if entry == nil || (!entry.InFlight && now.After(entry.ExpiresAt)) || (entry.InFlight && now.Sub(entry.SentAt) > 2*time.Minute) {
			delete(m.codes, phone)
		}
	}
	dayCutoff := now.Add(-24 * time.Hour)
	for phone, hits := range m.phoneDaily {
		kept := pruneTimeWindow(hits, dayCutoff)
		if len(kept) == 0 {
			delete(m.phoneDaily, phone)
		} else {
			m.phoneDaily[phone] = kept
		}
	}
	hourCutoff := now.Add(-time.Hour)
	for ip, hits := range m.ipHourly {
		kept := pruneTimeWindow(hits, hourCutoff)
		if len(kept) == 0 {
			delete(m.ipHourly, ip)
		} else {
			m.ipHourly[ip] = kept
		}
	}
}

// NormalizeChinaPhone trims spaces/hyphens and optional +86/86/0086 prefix, validating a 11-digit mainland mobile.
func NormalizeChinaPhone(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	s = strings.ReplaceAll(s, " ", "")
	s = strings.ReplaceAll(s, "-", "")
	s = strings.TrimPrefix(s, "+")
	if strings.HasPrefix(s, "0086") && len(s) == 15 {
		s = s[4:]
	} else if strings.HasPrefix(s, "86") && len(s) == 13 {
		s = s[2:]
	}
	if len(s) != 11 || s[0] != '1' || s[1] < '3' || s[1] > '9' {
		return "", false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return "", false
		}
	}
	return s, true
}

func MaskPhone(phone string) string {
	if len(phone) == 11 {
		return phone[:3] + "****" + phone[7:]
	}
	if len(phone) <= 4 {
		return "****"
	}
	return phone[:2] + "****" + phone[len(phone)-2:]
}

func generateNumericSMSCode() string {
	n, err := rand.Int(rand.Reader, big.NewInt(1000000))
	if err != nil {
		return fmt.Sprintf("%06d", time.Now().UnixNano()%1000000)
	}
	return fmt.Sprintf("%06d", n.Int64())
}

func smsGatewaySign(account, password, timestamp string) string {
	sum := md5.Sum([]byte(account + password + timestamp))
	return strings.ToLower(hex.EncodeToString(sum[:]))
}

func smsWebhookSign(account, timeStr string) string {
	sum := md5.Sum([]byte(account + timeStr + account))
	return strings.ToUpper(hex.EncodeToString(sum[:]))
}

func RenderSMSTemplate(tpl, code string) string {
	t := strings.TrimSpace(tpl)
	if t == "" {
		return fmt.Sprintf("您的验证码是%s，5分钟内有效。请勿泄露给他人。", code)
	}
	if strings.Contains(t, "{code}") {
		return strings.ReplaceAll(t, "{code}", code)
	}
	if strings.Contains(t, "%") {
		return strings.Replace(t, "%", code, 1)
	}
	return t + code
}

// normalizeSMSActionURL strips any existing ?action=... query parameter so the caller
// can cleanly POST action=send / action=overage to the base v2sms.aspx endpoint.
func normalizeSMSActionURL(rawURL string) string {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return ""
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	q := u.Query()
	q.Del("action")
	u.RawQuery = q.Encode()
	return u.String()
}

type resolvedSMSConfig struct {
	Enabled    bool
	GatewayURL string
	StatusURL  string
	CallURL    string
	UserID     string
	Account    string
	Password   string
	Template   string
	ExtNo      string
}

func resolveSMSConfig(settings models.SystemSettings, cfg config.Config) resolvedSMSConfig {
	out := resolvedSMSConfig{
		Enabled:    settings.SMSEnabled || cfg.SMSEnabled,
		GatewayURL: strings.TrimSpace(settings.SMSGatewayURL),
		StatusURL:  strings.TrimSpace(settings.SMSStatusURL),
		CallURL:    strings.TrimSpace(settings.SMSCallURL),
		UserID:     strings.TrimSpace(settings.SMSUserID),
		Account:    strings.TrimSpace(settings.SMSAccount),
		Password:   strings.TrimSpace(settings.SMSPassword),
		Template:   strings.TrimSpace(settings.SMSTemplate),
		ExtNo:      strings.TrimSpace(settings.SMSExtNo),
	}
	// If explicitly saved in DB as false while gateway URL is configured in DB, honor DB toggle.
	if settings.SMSGatewayURL != "" {
		out.Enabled = settings.SMSEnabled
	}
	if out.GatewayURL == "" {
		out.GatewayURL = cfg.SMSGatewayURL
	}
	if out.StatusURL == "" {
		out.StatusURL = cfg.SMSStatusURL
	}
	if out.CallURL == "" {
		out.CallURL = cfg.SMSCallURL
	}
	if out.UserID == "" {
		out.UserID = cfg.SMSUserID
	}
	if out.Account == "" {
		out.Account = cfg.SMSAccount
	}
	if out.Password == "" {
		out.Password = cfg.SMSPassword
	}
	if out.Template == "" {
		out.Template = cfg.SMSTemplate
	}
	if out.ExtNo == "" {
		out.ExtNo = cfg.SMSExtNo
	}
	return out
}

func (c resolvedSMSConfig) isConfigured() bool {
	return c.GatewayURL != "" && c.UserID != "" && c.Account != "" && c.Password != ""
}

func parseFlexInt64(raw json.RawMessage) int64 {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return 0
	}
	s = strings.Trim(s, `"`)
	n, _ := strconv.ParseInt(s, 10, 64)
	return n
}

func parseFlexString(raw json.RawMessage) string {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return ""
	}
	var out string
	if err := json.Unmarshal(raw, &out); err == nil {
		return out
	}
	return strings.Trim(s, `"`)
}

type smsSendResponse struct {
	ReturnStatus  string          `json:"ReturnStatus"`
	Message       string          `json:"Message"`
	RemainPoint   json.RawMessage `json:"RemainPoint"`
	TaskID        json.RawMessage `json:"TaskID"`
	SuccessCounts json.RawMessage `json:"SuccessCounts"`
}

type smsOverageResponse struct {
	ReturnStatus string          `json:"ReturnStatus"`
	Message      string          `json:"Message"`
	Payinfo      string          `json:"Payinfo"`
	Overage      json.RawMessage `json:"Overage"`
	SendTotal    json.RawMessage `json:"SendTotal"`
}

func (m *SMSManager) appendLog(entry SMSLogEntry) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if entry.ID == "" {
		entry.ID = "sms_" + randomHex(6)
	}
	if entry.CreatedAt.IsZero() {
		entry.CreatedAt = m.now()
	}
	m.logs = append([]SMSLogEntry{entry}, m.logs...)
	if len(m.logs) > smsMaxLogEntries {
		m.logs = m.logs[:smsMaxLogEntries]
	}
}

func (m *SMSManager) listLogs() []SMSLogEntry {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]SMSLogEntry, len(m.logs))
	copy(out, m.logs)
	return out
}

func pruneTimeWindow(list []time.Time, cutoff time.Time) []time.Time {
	n := 0
	for _, t := range list {
		if t.After(cutoff) {
			list[n] = t
			n++
		}
	}
	return list[:n]
}

func (m *SMSManager) postForm(ctx context.Context, targetURL string, form url.Values) ([]byte, error) {
	parsed, err := url.Parse(strings.TrimSpace(targetURL))
	if err != nil || parsed.Host == "" {
		return nil, fmt.Errorf("invalid sms gateway url")
	}
	scheme := strings.ToLower(strings.TrimSpace(parsed.Scheme))
	if scheme != "http" && scheme != "https" {
		return nil, fmt.Errorf("sms gateway url must use http or https")
	}
	m.mu.Lock()
	allowLocal := m.allowLocalFn != nil && m.allowLocalFn()
	client := m.httpClient
	m.mu.Unlock()
	if !allowLocal && isSSRFBlockedHostname(parsed.Hostname()) {
		return nil, errProxySSRFBlocked
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, parsed.String(), strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return body, fmt.Errorf("sms gateway HTTP %d", resp.StatusCode)
	}
	return body, nil
}

func (m *SMSManager) dispatchGatewaySMS(ctx context.Context, cfg resolvedSMSConfig, mobile, content string) (taskID string, remain int64, err error) {
	baseURL := normalizeSMSActionURL(cfg.GatewayURL)
	ts := m.now().In(chinaTimeZone).Format("20060102150405")
	sign := smsGatewaySign(cfg.Account, cfg.Password, ts)

	form := url.Values{}
	form.Set("action", "send")
	form.Set("rt", "json")
	form.Set("userid", cfg.UserID)
	form.Set("timestamp", ts)
	form.Set("sign", sign)
	form.Set("mobile", mobile)
	form.Set("content", content)
	form.Set("sendTime", "")
	form.Set("extno", cfg.ExtNo)

	body, err := m.postForm(ctx, baseURL, form)
	if err != nil {
		return "", 0, err
	}
	var parsed smsSendResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", 0, fmt.Errorf("invalid sms gateway json: %w", err)
	}
	taskID = parseFlexString(parsed.TaskID)
	remain = parseFlexInt64(parsed.RemainPoint)
	if !strings.EqualFold(strings.TrimSpace(parsed.ReturnStatus), "Success") {
		msg := strings.TrimSpace(parsed.Message)
		if msg == "" {
			msg = "短信网关返回失败"
		}
		return taskID, remain, fmt.Errorf("%s", msg)
	}
	return taskID, remain, nil
}

// IsSMSRegisterRequired returns true when the current system settings require SMS verification on registration.
func IsSMSRegisterRequired(settings models.SystemSettings, cfg config.Config) bool {
	resolved := resolveSMSConfig(settings, cfg)
	if !resolved.Enabled {
		return false
	}
	return settings.RegistrationMode == models.RegModeSMSOpen || settings.RegistrationMode == models.RegModeSMSAndInvite
}

// hasActiveLoggedInDevice reports whether uid has at least one active WebSocket, MTProto,
// recently active (<=30 days) primary session row, or bound MTProto auth key capable of receiving 777000 login codes.
func (s *Server) hasActiveLoggedInDevice(ctx context.Context, uid string) bool {
	if uid == "" {
		return false
	}
	if s.hub != nil && s.hub.IsOnline(uid) {
		return true
	}
	if s.mtprotoUserOnlineFn != nil && s.mtprotoUserOnlineFn(uid) {
		return true
	}
	if s.store != nil {
		recencyCutoff := time.Now().UTC().Add(-30 * 24 * time.Hour)
		if sessions, err := s.store.ListSessions(ctx, uid); err == nil {
			primaryCount := 0
			for _, sess := range sessions {
				if sess.RevokedAt != nil || models.IsAuxiliarySession(sess) {
					continue
				}
				primaryCount++
				lastAct := sess.LastActiveAt
				if lastAct.IsZero() {
					lastAct = sess.CreatedAt
				}
				if lastAct.IsZero() || lastAct.After(recencyCutoff) {
					return true
				}
			}
			// If primary sessions exist in DB and ALL of them are older than 30 days (or revoked), do not hijack SMS!
			if primaryCount > 0 {
				return false
			}
		}
		if hasKey, err := s.store.HasBoundMTProtoAuthKey(ctx, uid); err == nil && hasKey {
			return true
		}
	}
	return false
}

// GetStoredOTPChannel returns the delivery channel ("app" | "sms" | "") of the active OTP for rawPhone.
func (s *Server) GetStoredOTPChannel(rawPhone string) string {
	phone, ok := NormalizeChinaPhone(rawPhone)
	if !ok || s.sms == nil {
		return ""
	}
	now := s.sms.now()
	s.sms.mu.Lock()
	defer s.sms.mu.Unlock()
	entry, exists := s.sms.codes[phone]
	if !exists || entry == nil || entry.InFlight || now.After(entry.ExpiresAt) {
		return ""
	}
	return entry.Channel
}

// BindAuthCodeHash binds the server-issued PhoneCodeHash to the pending OTP for rawPhone (R25-SRV-10).
func (s *Server) BindAuthCodeHash(rawPhone, phoneCodeHash string) {
	phone, ok := NormalizeChinaPhone(rawPhone)
	if !ok || s.sms == nil || strings.TrimSpace(phoneCodeHash) == "" {
		return
	}
	s.sms.mu.Lock()
	defer s.sms.mu.Unlock()
	if entry, exists := s.sms.codes[phone]; exists && entry != nil {
		entry.PhoneCodeHash = strings.TrimSpace(phoneCodeHash)
	}
}

// CancelAuthCodeWithHash invalidates a pending login OTP ONLY when phoneCodeHash matches the bound
// PhoneCodeHash in constant time and the caller IP/session is within rate limits (R25-SRV-10).
func (s *Server) CancelAuthCodeWithHash(rawPhone, phoneCodeHash, rateKey string) (canceled bool, rateLimited bool) {
	if s.sms == nil {
		return false, false
	}
	now := s.sms.now()
	rk := strings.TrimSpace(rateKey)
	if rk == "" {
		rk = "unknown"
	}
	s.sms.mu.Lock()
	defer s.sms.mu.Unlock()
	if s.sms.cancelIPHits == nil {
		s.sms.cancelIPHits = make(map[string][]time.Time)
	}
	hits := pruneTimeWindow(s.sms.cancelIPHits[rk], now.Add(-time.Minute))
	if len(hits) >= 20 {
		s.sms.cancelIPHits[rk] = hits
		return false, true
	}
	s.sms.cancelIPHits[rk] = append(hits, now)
	if len(s.sms.cancelIPHits) > smsMaxTrackedKeys {
		for k, v := range s.sms.cancelIPHits {
			if len(pruneTimeWindow(v, now.Add(-time.Minute))) == 0 {
				delete(s.sms.cancelIPHits, k)
			}
		}
	}

	phone, ok := NormalizeChinaPhone(rawPhone)
	hash := strings.TrimSpace(phoneCodeHash)
	if !ok || hash == "" {
		return false, false
	}
	entry, exists := s.sms.codes[phone]
	if !exists || entry == nil || entry.PhoneCodeHash == "" {
		return false, false
	}
	if subtle.ConstantTimeCompare([]byte(entry.PhoneCodeHash), []byte(hash)) != 1 {
		return false, false
	}
	delete(s.sms.codes, phone)
	return true, false
}

// CancelAuthCode invalidates any pending login OTP for rawPhone (internal/test helper).
func (s *Server) CancelAuthCode(rawPhone string) {
	if phone, ok := NormalizeChinaPhone(rawPhone); ok && s.sms != nil {
		s.sms.mu.Lock()
		delete(s.sms.codes, phone)
		s.sms.mu.Unlock()
	}
}

// sendInApp777000OTP generates a 6-digit OTP and delivers it exclusively via 777000 Service Notifications
// without touching the external SMS gateway (works even when SMS gateway is disabled).
func (s *Server) sendInApp777000OTP(ctx context.Context, clientIP, phone, uid string, canFallbackSMS bool) (*AuthCodeResult, *SMSError) {
	now := s.sms.now()
	ip := strings.TrimSpace(clientIP)
	s.sms.mu.Lock()
	prevEntry, hadPrev := s.sms.codes[phone]
	if hadPrev && prevEntry != nil {
		elapsed := now.Sub(prevEntry.SentAt)
		if prevEntry.InFlight || elapsed < smsCooldownDuration {
			remainSec := int((smsCooldownDuration - elapsed).Seconds())
			if remainSec < 1 {
				remainSec = 1
			}
			s.sms.mu.Unlock()
			return nil, &SMSError{
				Status:        http.StatusTooManyRequests,
				RPCCode:       fmt.Sprintf("FLOOD_WAIT_%d", remainSec),
				Message:       fmt.Sprintf("验证码发送过于频繁，请 %d 秒后重试", remainSec),
				RetryAfterSec: remainSec,
			}
		}
	}
	dayHits := pruneTimeWindow(s.sms.phoneDaily[phone], now.Add(-24*time.Hour))
	s.sms.phoneDaily[phone] = dayHits
	if len(dayHits) >= smsMaxPhonePerDay {
		s.sms.mu.Unlock()
		return nil, &SMSError{Status: http.StatusTooManyRequests, RPCCode: "FLOOD_WAIT_3600", Message: "该手机号今日获取验证码次数已达上限，请明天再试", RetryAfterSec: 3600}
	}
	if ip != "" {
		ipHits := pruneTimeWindow(s.sms.ipHourly[ip], now.Add(-time.Hour))
		s.sms.ipHourly[ip] = ipHits
		if len(ipHits) >= smsMaxIPPerHour {
			s.sms.mu.Unlock()
			return nil, &SMSError{Status: http.StatusTooManyRequests, RPCCode: "FLOOD_WAIT_600", Message: "当前网络请求验证码过于频繁，请稍后再试", RetryAfterSec: 600}
		}
	}
	code := generateNumericSMSCode()
	newEntry := &smsCodeEntry{
		Code:      code,
		Scene:     "auth",
		Channel:   "app",
		SentAt:    now,
		ExpiresAt: now.Add(smsCodeTTL),
		Attempts:  0,
		InFlight:  true,
	}
	s.sms.codes[phone] = newEntry
	s.sms.mu.Unlock()

	if _, notifyErr := s.SendServiceNotification(
		ctx,
		uid,
		"",
		fmt.Sprintf("登录验证码：%s（5 分钟内有效）。\n连接方式：安全加密连接\n\n请勿将此验证码告知任何人，如非本人操作请忽略本通知。", code),
		false,
	); notifyErr != nil {
		s.sms.mu.Lock()
		if s.sms.codes[phone] == newEntry {
			if hadPrev && prevEntry != nil {
				s.sms.codes[phone] = prevEntry
			} else {
				delete(s.sms.codes, phone)
			}
		}
		s.sms.mu.Unlock()
		s.sms.appendLog(SMSLogEntry{
			PhoneMasked: MaskPhone(phone),
			Scene:       "auth_app_777000",
			Status:      "failed",
			Message:     notifyErr.Error(),
		})
		return nil, &SMSError{Status: http.StatusBadGateway, RPCCode: "SMS_SEND_FAILED", Message: "官方安全通知验证码发送失败，请稍后重试"}
	}

	s.sms.mu.Lock()
	s.sms.enforceMapBoundsLocked(now)
	newEntry.InFlight = false
	s.sms.codes[phone] = newEntry
	s.sms.phoneDaily[phone] = append(s.sms.phoneDaily[phone], now)
	if ip != "" {
		s.sms.ipHourly[ip] = append(s.sms.ipHourly[ip], now)
	}
	s.sms.mu.Unlock()

	s.sms.appendLog(SMSLogEntry{
		PhoneMasked: MaskPhone(phone),
		Scene:       "auth_app_777000",
		Status:      "success",
		Message:     "delivered_via_777000",
	})
	return &AuthCodeResult{
		DeliveryChannel: "app",
		CanFallbackSMS:  canFallbackSMS,
		CooldownSec:     int(smsCooldownDuration.Seconds()),
		ExpiresInSec:    int(smsCodeTTL.Seconds()),
	}, nil
}

// sendSMSCodeInternal enforces atomic concurrency lock, 60s cooldown, daily/hourly caps, dispatches SMS via gateway,
// and stores the single-use 5-minute OTP. When allowUpgradeFromApp is true (forceSMS fallback), an active "app"-channel
// cooldown is bypassed so users can immediately switch from 777000 to SMS.
func (s *Server) sendSMSCodeInternal(ctx context.Context, clientIP, phone, scene, notifyUID string, smsCfg resolvedSMSConfig, allowUpgradeFromApp bool) (int, *SMSError) {
	now := s.sms.now()
	ip := strings.TrimSpace(clientIP)
	s.sms.mu.Lock()
	prevEntry, hadPrev := s.sms.codes[phone]
	if hadPrev && prevEntry != nil {
		bypassAppCooldown := allowUpgradeFromApp && !prevEntry.InFlight && prevEntry.Channel == "app"
		if !bypassAppCooldown {
			elapsed := now.Sub(prevEntry.SentAt)
			if prevEntry.InFlight || elapsed < smsCooldownDuration {
				remainSec := int((smsCooldownDuration - elapsed).Seconds())
				if remainSec < 1 {
					remainSec = 1
				}
				s.sms.mu.Unlock()
				return 0, &SMSError{
					Status:        http.StatusTooManyRequests,
					RPCCode:       fmt.Sprintf("FLOOD_WAIT_%d", remainSec),
					Message:       fmt.Sprintf("验证码发送过于频繁，请 %d 秒后重试", remainSec),
					RetryAfterSec: remainSec,
				}
			}
		}
	}
	dayHits := pruneTimeWindow(s.sms.phoneDaily[phone], now.Add(-24*time.Hour))
	s.sms.phoneDaily[phone] = dayHits
	if len(dayHits) >= smsMaxPhonePerDay {
		s.sms.mu.Unlock()
		return 0, &SMSError{Status: http.StatusTooManyRequests, RPCCode: "FLOOD_WAIT_3600", Message: "该手机号今日获取验证码次数已达上限，请明天再试", RetryAfterSec: 3600}
	}
	if ip != "" {
		ipHits := pruneTimeWindow(s.sms.ipHourly[ip], now.Add(-time.Hour))
		s.sms.ipHourly[ip] = ipHits
		if len(ipHits) >= smsMaxIPPerHour {
			s.sms.mu.Unlock()
			return 0, &SMSError{Status: http.StatusTooManyRequests, RPCCode: "FLOOD_WAIT_600", Message: "当前网络请求验证码过于频繁，请稍后再试", RetryAfterSec: 600}
		}
	}
	// Reserve in-flight cooldown slot BEFORE calling the remote SMS gateway to prevent concurrent bombing!
	placeholder := &smsCodeEntry{
		Scene:     scene,
		Channel:   "sms",
		SentAt:    now,
		ExpiresAt: now.Add(smsCodeTTL),
		InFlight:  true,
	}
	s.sms.codes[phone] = placeholder
	s.sms.mu.Unlock()

	code := generateNumericSMSCode()
	content := RenderSMSTemplate(smsCfg.Template, code)
	taskID, remain, sendErr := s.sms.dispatchGatewaySMS(ctx, smsCfg, phone, content)
	if sendErr != nil {
		// Roll back reserved slot so legitimate user can retry cleanly after transient gateway failure.
		s.sms.mu.Lock()
		if s.sms.codes[phone] == placeholder {
			if hadPrev && prevEntry != nil {
				s.sms.codes[phone] = prevEntry
			} else {
				delete(s.sms.codes, phone)
			}
		}
		s.sms.mu.Unlock()

		s.sms.appendLog(SMSLogEntry{
			PhoneMasked: MaskPhone(phone),
			Scene:       scene,
			Status:      "failed",
			TaskID:      taskID,
			RemainPoint: remain,
			Message:     sendErr.Error(),
		})
		log.Printf("[SMS] send %s code to %s failed: %v", scene, MaskPhone(phone), sendErr)
		return 0, &SMSError{Status: http.StatusBadGateway, RPCCode: "SMS_SEND_FAILED", Message: "短信验证码发送失败，请稍后重试"}
	}

	s.sms.mu.Lock()
	s.sms.enforceMapBoundsLocked(now)
	s.sms.codes[phone] = &smsCodeEntry{
		Code:      code,
		Scene:     scene,
		Channel:   "sms",
		SentAt:    now,
		ExpiresAt: now.Add(smsCodeTTL),
		Attempts:  0,
		InFlight:  false,
	}
	s.sms.phoneDaily[phone] = append(s.sms.phoneDaily[phone], now)
	if ip != "" {
		s.sms.ipHourly[ip] = append(s.sms.ipHourly[ip], now)
	}
	s.sms.mu.Unlock()

	s.sms.appendLog(SMSLogEntry{
		PhoneMasked: MaskPhone(phone),
		Scene:       scene,
		Status:      "success",
		TaskID:      taskID,
		RemainPoint: remain,
		Message:     "ok",
	})
	if strings.TrimSpace(notifyUID) != "" {
		_, _ = s.SendServiceNotification(
			ctx,
			notifyUID,
			"",
			fmt.Sprintf("登录验证码：%s（5 分钟内有效）。\n连接方式：安全加密连接\n\n请勿将此验证码告知任何人，如非本人操作请忽略本通知。", code),
			false,
		)
	}
	return int(smsCooldownDuration.Seconds()), nil
}

// SendAuthCode delivers a 6-digit login/register OTP:
// - Existing active user with an active logged-in device AND !forceSMS -> 777000 in-app ("app"), no SMS cost!
// - New user OR no active logged-in device OR forceSMS == true -> external SMS gateway ("sms").
func (s *Server) SendAuthCode(ctx context.Context, clientIP, rawPhone string, forceSMS bool) (*AuthCodeResult, *SMSError) {
	phone, ok := NormalizeChinaPhone(rawPhone)
	if !ok {
		return nil, &SMSError{Status: http.StatusBadRequest, RPCCode: "PHONE_NUMBER_INVALID", Message: "请输入正确的 11 位中国大陆手机号"}
	}
	settings, err := s.store.GetSettings(ctx)
	if err != nil {
		return nil, &SMSError{Status: http.StatusInternalServerError, RPCCode: "SMS_SEND_FAILED", Message: "读取系统配置失败"}
	}
	smsCfg := resolveSMSConfig(settings, s.cfg)
	smsAvailable := smsCfg.Enabled && smsCfg.isConfigured()

	var existing *models.User
	if u, err := s.store.GetUserByPhone(ctx, phone); err == nil && u != nil {
		existing = u
	} else if u, err := s.store.GetUserByUsernameOrPhone(ctx, phone); err == nil && u != nil {
		existing = u
	}
	notifyUID := ""
	if existing != nil {
		if existing.IsFrozen() {
			return nil, &SMSError{Status: http.StatusForbidden, RPCCode: "ACCOUNT_FROZEN", Message: "账号已冻结，请联系客服解冻"}
		}
		if existing.Status != "active" {
			return nil, &SMSError{Status: http.StatusForbidden, RPCCode: "PHONE_NUMBER_BANNED", Message: "该账号已被管理员禁用"}
		}
		notifyUID = existing.UID
		if !forceSMS && s.hasActiveLoggedInDevice(ctx, existing.UID) {
			return s.sendInApp777000OTP(ctx, clientIP, phone, existing.UID, smsAvailable)
		}
	} else {
		if !settings.Features.AllowUserRegister || settings.RegistrationMode == models.RegModeAdminOnly {
			return nil, &SMSError{Status: http.StatusForbidden, RPCCode: "SIGNUP_DISABLED", Message: "管理员已关闭自助注册功能"}
		}
	}

	if !smsAvailable {
		return nil, &SMSError{Status: http.StatusServiceUnavailable, RPCCode: "SMS_DISABLED", Message: "服务端未启用或未完整配置短信验证码通道"}
	}
	cooldown, smsErr := s.sendSMSCodeInternal(ctx, clientIP, phone, "auth", notifyUID, smsCfg, forceSMS)
	if smsErr != nil {
		return nil, smsErr
	}
	return &AuthCodeResult{
		DeliveryChannel: "sms",
		CanFallbackSMS:  false,
		CooldownSec:     cooldown,
		ExpiresInSec:    int(smsCodeTTL.Seconds()),
	}, nil
}

// SendAuthSMSCode preserves backwards compatibility with legacy callers expecting (cooldownSec, *SMSError).
func (s *Server) SendAuthSMSCode(ctx context.Context, clientIP, rawPhone string) (int, *SMSError) {
	res, smsErr := s.SendAuthCode(ctx, clientIP, rawPhone, false)
	if smsErr != nil {
		return 0, smsErr
	}
	return res.CooldownSec, nil
}

// SendRegisterSMSCode validates mobile, enforces anti-bombing limits, sends the 6-digit SMS via v2sms.aspx,
// and stores the single-use 5-minute verification code. Shared by HTTP API and MTProto auth.sendCode.
func (s *Server) SendRegisterSMSCode(ctx context.Context, clientIP, rawPhone string) (int, *SMSError) {
	phone, ok := NormalizeChinaPhone(rawPhone)
	if !ok {
		return 0, &SMSError{Status: http.StatusBadRequest, RPCCode: "PHONE_NUMBER_INVALID", Message: "请输入正确的 11 位中国大陆手机号"}
	}
	settings, err := s.store.GetSettings(ctx)
	if err != nil {
		return 0, &SMSError{Status: http.StatusInternalServerError, RPCCode: "SMS_SEND_FAILED", Message: "读取系统配置失败"}
	}
	if !settings.Features.AllowUserRegister || settings.RegistrationMode == models.RegModeAdminOnly {
		return 0, &SMSError{Status: http.StatusForbidden, RPCCode: "SIGNUP_DISABLED", Message: "管理员已关闭自助注册功能"}
	}
	if settings.RegistrationMode != models.RegModeSMSOpen && settings.RegistrationMode != models.RegModeSMSAndInvite {
		return 0, &SMSError{Status: http.StatusForbidden, RPCCode: "SMS_NOT_REQUIRED", Message: "当前注册模式不需要短信验证码"}
	}
	smsCfg := resolveSMSConfig(settings, s.cfg)
	if !smsCfg.Enabled || !smsCfg.isConfigured() {
		return 0, &SMSError{Status: http.StatusServiceUnavailable, RPCCode: "SMS_DISABLED", Message: "服务端未启用或未完整配置短信验证码通道"}
	}
	// Reject already-registered mobile numbers before spending SMS balance.
	if existing, err := s.store.GetUserByUsernameOrPhone(ctx, phone); err == nil && existing != nil {
		return 0, &SMSError{Status: http.StatusConflict, RPCCode: "PHONE_NUMBER_OCCUPIED", Message: "该手机号已被注册，请直接登录或更换手机号"}
	}
	if existing, err := s.store.GetUserByPhone(ctx, phone); err == nil && existing != nil {
		return 0, &SMSError{Status: http.StatusConflict, RPCCode: "PHONE_NUMBER_OCCUPIED", Message: "该手机号已被注册，请直接登录或更换手机号"}
	}

	return s.sendSMSCodeInternal(ctx, clientIP, phone, "register", "", smsCfg, false)
}

// VerifySMSCodeForScene validates the 6-digit OTP against the expected scene ("register" or "auth")
// without consuming it yet (so downstream conflicts don't burn a valid code).
func (s *Server) VerifySMSCodeForScene(rawPhone, code, expectedScene string) *SMSError {
	phone, ok := NormalizeChinaPhone(rawPhone)
	if !ok {
		return &SMSError{Status: http.StatusBadRequest, RPCCode: "PHONE_NUMBER_INVALID", Message: "请输入正确的 11 位中国大陆手机号"}
	}
	code = strings.TrimSpace(code)
	if code == "" {
		return &SMSError{Status: http.StatusBadRequest, RPCCode: "SMS_REQUIRED", Message: "请输入 6 位短信验证码"}
	}
	now := s.sms.now()
	s.sms.mu.Lock()
	defer s.sms.mu.Unlock()
	entry, exists := s.sms.codes[phone]
	if !exists || entry == nil || entry.InFlight || entry.Code == "" || now.After(entry.ExpiresAt) {
		if exists && entry != nil && !entry.InFlight {
			delete(s.sms.codes, phone)
		}
		return &SMSError{Status: http.StatusBadRequest, RPCCode: "PHONE_CODE_EXPIRED", Message: "短信验证码已过期或未发送，请重新获取"}
	}
	if expectedScene != "" && entry.Scene != "" && !strings.EqualFold(entry.Scene, expectedScene) {
		return &SMSError{Status: http.StatusBadRequest, RPCCode: "PHONE_CODE_INVALID", Message: "验证码用途不匹配，请重新获取"}
	}
	if entry.Attempts >= smsMaxVerifyTries {
		delete(s.sms.codes, phone)
		return &SMSError{Status: http.StatusBadRequest, RPCCode: "PHONE_CODE_EXPIRED", Message: "验证码输错次数过多已失效，请重新获取"}
	}
	if subtle.ConstantTimeCompare([]byte(entry.Code), []byte(code)) != 1 {
		entry.Attempts++
		if entry.Attempts >= smsMaxVerifyTries {
			delete(s.sms.codes, phone)
			return &SMSError{Status: http.StatusBadRequest, RPCCode: "PHONE_CODE_EXPIRED", Message: "验证码输错次数过多已失效，请重新获取"}
		}
		return &SMSError{Status: http.StatusBadRequest, RPCCode: "PHONE_CODE_INVALID", Message: "短信验证码错误，请核对后重试"}
	}
	return nil
}

// VerifyRegisterSMSCode validates the 6-digit registration SMS code (scene="register") without consuming it yet.
func (s *Server) VerifyRegisterSMSCode(rawPhone, code string) *SMSError {
	return s.VerifySMSCodeForScene(rawPhone, code, "register")
}

// ConsumeRegisterSMSCode removes a verified SMS code after account creation succeeds so it can never be replayed.
func (s *Server) ConsumeRegisterSMSCode(rawPhone string) {
	if phone, ok := NormalizeChinaPhone(rawPhone); ok {
		s.sms.mu.Lock()
		delete(s.sms.codes, phone)
		s.sms.mu.Unlock()
	}
}

func (s *Server) handleSendRegisterSMS(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Phone    string `json:"phone"`
		Scene    string `json:"scene"`
		ForceSMS bool   `json:"force_sms"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	ip := s.clientIP(r)
	scene := strings.ToLower(strings.TrimSpace(req.Scene))
	if scene == "register" {
		cooldown, smsErr := s.SendRegisterSMSCode(r.Context(), ip, req.Phone)
		if smsErr != nil {
			payload := map[string]any{
				"error": smsErr.Message,
				"code":  smsErr.RPCCode,
			}
			if smsErr.RetryAfterSec > 0 {
				payload["retry_after_sec"] = smsErr.RetryAfterSec
			}
			writeJSON(w, smsErr.Status, payload)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":               true,
			"scene":            "register",
			"delivery_channel": "sms",
			"can_fallback_sms": false,
			"cooldown_sec":     cooldown,
			"expires_in_sec":   int(smsCodeTTL.Seconds()),
		})
		return
	}

	res, smsErr := s.SendAuthCode(r.Context(), ip, req.Phone, req.ForceSMS)
	if smsErr != nil {
		payload := map[string]any{
			"error": smsErr.Message,
			"code":  smsErr.RPCCode,
		}
		if smsErr.RetryAfterSec > 0 {
			payload["retry_after_sec"] = smsErr.RetryAfterSec
		}
		writeJSON(w, smsErr.Status, payload)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":               true,
		"scene":            "auth",
		"delivery_channel": res.DeliveryChannel,
		"can_fallback_sms": res.CanFallbackSMS,
		"cooldown_sec":     res.CooldownSec,
		"expires_in_sec":   res.ExpiresInSec,
	})
}

func (s *Server) handleAdminSMSOverage(w http.ResponseWriter, r *http.Request) {
	settings, err := s.store.GetSettings(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	smsCfg := resolveSMSConfig(settings, s.cfg)
	if !smsCfg.isConfigured() {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"ok":      false,
			"message": "请先配置并保存短信网关地址、企业ID、账号与密码",
		})
		return
	}
	baseURL := normalizeSMSActionURL(smsCfg.GatewayURL)
	ts := s.sms.now().In(chinaTimeZone).Format("20060102150405")
	sign := smsGatewaySign(smsCfg.Account, smsCfg.Password, ts)

	form := url.Values{}
	form.Set("action", "overage")
	form.Set("rt", "json")
	form.Set("userid", smsCfg.UserID)
	form.Set("timestamp", ts)
	form.Set("sign", sign)

	body, err := s.sms.postForm(r.Context(), baseURL, form)
	if err != nil {
		log.Printf("[SMS] query overage failed: %v", err)
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"ok":      false,
			"message": "查询短信余额失败，请检查网关网络连通性",
		})
		return
	}
	var parsed smsOverageResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"ok":      false,
			"message": "解析余额响应失败",
		})
		return
	}
	if !strings.EqualFold(strings.TrimSpace(parsed.ReturnStatus), "Success") {
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"ok":      false,
			"message": parsed.Message,
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"payinfo":    parsed.Payinfo,
		"overage":    parseFlexInt64(parsed.Overage),
		"send_total": parseFlexInt64(parsed.SendTotal),
		"message":    parsed.Message,
	})
}

func (s *Server) handleAdminSMSTest(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Phone string `json:"phone"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	phone, ok := NormalizeChinaPhone(req.Phone)
	if !ok {
		writeErr(w, http.StatusBadRequest, "请输入正确的 11 位中国大陆手机号")
		return
	}
	settings, err := s.store.GetSettings(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	smsCfg := resolveSMSConfig(settings, s.cfg)
	if !smsCfg.isConfigured() {
		writeErr(w, http.StatusBadRequest, "请先完整配置并保存短信网关参数")
		return
	}
	code := generateNumericSMSCode()
	content := RenderSMSTemplate(smsCfg.Template, code)
	taskID, remain, sendErr := s.sms.dispatchGatewaySMS(r.Context(), smsCfg, phone, content)
	if sendErr != nil {
		s.sms.appendLog(SMSLogEntry{
			PhoneMasked: MaskPhone(phone),
			Scene:       "admin_test",
			Status:      "failed",
			TaskID:      taskID,
			RemainPoint: remain,
			Message:     sendErr.Error(),
		})
		log.Printf("[SMS] admin test send to %s failed: %v", MaskPhone(phone), sendErr)
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"ok":      false,
			"message": "测试短信发送失败，请查看短信日志与网关配置",
		})
		return
	}
	s.sms.appendLog(SMSLogEntry{
		PhoneMasked: MaskPhone(phone),
		Scene:       "admin_test",
		Status:      "success",
		TaskID:      taskID,
		RemainPoint: remain,
		Message:     "测试发送成功",
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":           true,
		"task_id":      taskID,
		"remain_point": remain,
		"message":      "测试验证码短信已成功提交至网关",
	})
}

func (s *Server) handleAdminSMSLogs(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"logs": s.sms.listLogs(),
	})
}

const smsWebhookMaxSkew = 10 * time.Minute

func isFreshSMSWebhookTime(timeStr string, now time.Time) bool {
	ts := strings.TrimSpace(timeStr)
	if ts == "" {
		return false
	}
	var parsed time.Time
	if len(ts) == 14 {
		if t, err := time.ParseInLocation("20060102150405", ts, chinaTimeZone); err == nil {
			parsed = t
		}
	}
	if parsed.IsZero() {
		if n, err := strconv.ParseInt(ts, 10, 64); err == nil {
			if n > 1e12 {
				parsed = time.UnixMilli(n)
			} else {
				parsed = time.Unix(n, 0)
			}
		}
	}
	if parsed.IsZero() {
		if t, err := time.Parse(time.RFC3339, ts); err == nil {
			parsed = t
		}
	}
	if parsed.IsZero() {
		return false
	}
	diff := now.Sub(parsed)
	if diff < 0 {
		diff = -diff
	}
	return diff <= smsWebhookMaxSkew
}

// handleSMSReportWebhook receives status report callbacks (POST JSON) from the SMS gateway,
// verifying Sign == MD5_UPPER(Account + Time + Account) + +-10m timestamp freshness and replying literal "OK".
func (s *Server) handleSMSReportWebhook(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Account string          `json:"Account"`
		Time    json.RawMessage `json:"Time"`
		Sign    string          `json:"Sign"`
		Datas   []struct {
			Mobile string `json:"Mobile"`
			Status string `json:"Status"`
			MsgId  string `json:"MsgId"`
			Desc   string `json:"Desc"`
		} `json:"Datas"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	settings, _ := s.store.GetSettings(r.Context())
	smsCfg := resolveSMSConfig(settings, s.cfg)
	timeStr := parseFlexString(body.Time)
	expected := smsWebhookSign(smsCfg.Account, timeStr)
	if smsCfg.Account == "" || !strings.EqualFold(strings.TrimSpace(body.Sign), expected) || strings.TrimSpace(body.Account) != smsCfg.Account {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	if !isFreshSMSWebhookTime(timeStr, s.sms.now()) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	for _, d := range body.Datas {
		status := "report_ok"
		if d.Status != "10" {
			status = "report_fail"
		}
		s.sms.appendLog(SMSLogEntry{
			PhoneMasked: MaskPhone(d.Mobile),
			Scene:       "status_report",
			Status:      status,
			TaskID:      d.MsgId,
			Message:     d.Desc,
		})
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("OK"))
}

// handleSMSMOWebhook receives inbound MO reply callbacks (POST JSON) from the SMS gateway.
func (s *Server) handleSMSMOWebhook(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Account string          `json:"Account"`
		Time    json.RawMessage `json:"Time"`
		Sign    string          `json:"Sign"`
		Datas   []struct {
			Mobile  string `json:"Mobile"`
			Content string `json:"Content"`
			Extno   string `json:"Extno"`
		} `json:"Datas"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	settings, _ := s.store.GetSettings(r.Context())
	smsCfg := resolveSMSConfig(settings, s.cfg)
	timeStr := parseFlexString(body.Time)
	expected := smsWebhookSign(smsCfg.Account, timeStr)
	if smsCfg.Account == "" || !strings.EqualFold(strings.TrimSpace(body.Sign), expected) || strings.TrimSpace(body.Account) != smsCfg.Account {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	if !isFreshSMSWebhookTime(timeStr, s.sms.now()) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	for _, d := range body.Datas {
		s.sms.appendLog(SMSLogEntry{
			PhoneMasked: MaskPhone(d.Mobile),
			Scene:       "mo_reply",
			Status:      "received",
			Message:     d.Content,
		})
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("OK"))
}
