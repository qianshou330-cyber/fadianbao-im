package config

import (
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
)

type Config struct {
	Port                string
	ClusterID           string
	DatabaseURL         string
	DataFile            string
	WuKongAPIURL        string
	PublicWSURL         string
	PublicAPIURL        string
	PublicLinkDomain    string
	SignedRoutesFile    string
	TrustedProxyCIDRs   string
	RateLimitEnabled    bool
	JWTSecret           string
	AdminUsername       string
	AdminPassword       string
	SeedTestAccounts    bool
	TestAccountPassword string
	MediaDir            string
	MaxUploadMB         int64
	ICEServersJSON      string
	AdminDistDir        string
	WebDistDir          string
	ShowcaseDistDir     string
	DownloadsDir        string
	DefaultRegMode      string
	MediaCDNBaseURL         string
	XAccelMediaPrefix       string
	MTProtoListenAddr        string
	MTProtoRSAPrivateKeyFile string
	MTProtoPublicHost        string
	MTProtoPublicPort        int
	CORSAllowedOrigins       string
	SMSEnabled               bool
	SMSGatewayURL            string
	SMSStatusURL             string
	SMSCallURL               string
	SMSUserID                string
	SMSAccount               string
	SMSPassword              string
	SMSTemplate              string
	SMSExtNo                 string
	OSSSyncEnvFile           string
	MiniAppCDNBaseURL        string
	MiniAppSandboxBaseURL    string
	DownloadsCDNBaseURL      string
	WatchdogToken            string
	TURNHost                 string
	TURNPort                 int
	TURNSecret               string
	APNSKeyPath              string
	APNSKeyID                string
	APNSTeamID               string
	APNSBundleID             string
	APNSSandbox              bool
	RouteSignPublicKey       string
	MTProtoMaxConns          int
	MTProtoMaxConnsPerIP     int
	TrustedCDNHeader         string
	OriginAuthSecret         string
	AccessHashSecret         string
	AASAAppIDs               string
	AndroidCertSHA256        string
}

const (
	DefaultRouteSignPublicKey = "3FVtzCDKphxRWY5Z/KaYuhJFmVjUYxxLTbF+c/FWurQ="
	DefaultPublicLinkDomain   = "aiwl2027.com"
)

func Load() Config {
	maxMB, err := strconv.ParseInt(getEnv("MAX_UPLOAD_MB", "500"), 10, 64)
	if err != nil || maxMB <= 0 {
		maxMB = 500
	}
	if maxMB > 2048 {
		maxMB = 2048
	}
	rlRaw := getEnv("RATE_LIMIT_ENABLED", "true")
	rlEnabled := rlRaw != "false" && rlRaw != "0"

	// Production-safe default: do NOT seed default test accounts unless explicitly opted in.
	seedRaw := strings.ToLower(getEnv("SEED_TEST_ACCOUNTS", "false"))
	seedTests := seedRaw == "true" || seedRaw == "1"

	// When WUKONG_API_URL is unset or set to "builtin", run purely on the built-in Go WebSocket Hub.
	wkURL := strings.TrimSpace(os.Getenv("WUKONG_API_URL"))
	if strings.EqualFold(wkURL, "builtin") || strings.EqualFold(wkURL, "none") {
		wkURL = ""
	}

	regMode := strings.TrimSpace(os.Getenv("DEFAULT_REG_MODE"))
	if regMode == "" {
		if strings.EqualFold(strings.TrimSpace(os.Getenv("REGISTER_REQUIRE_INVITE")), "false") {
			regMode = "open"
		}
	}

	mtPort, err := strconv.Atoi(getEnv("MTPROTO_PUBLIC_PORT", "18802"))
	if err != nil || mtPort <= 0 {
		mtPort = 18802
	}

	turnPort, err := strconv.Atoi(getEnv("TURN_PORT", "3478"))
	if err != nil || turnPort <= 0 {
		turnPort = 3478
	}

	mtMaxConns, err := strconv.Atoi(getEnv("MTPROTO_MAX_CONNS", "10000"))
	if err != nil || mtMaxConns <= 0 {
		mtMaxConns = 10000
	}
	mtMaxConnsPerIP, err := strconv.Atoi(getEnv("MTPROTO_MAX_CONNS_PER_IP", "256"))
	if err != nil || mtMaxConnsPerIP <= 0 {
		mtMaxConnsPerIP = 256
	}

	pubAPI := strings.TrimSpace(os.Getenv("PUBLIC_API_URL"))
	if pubAPI == "" {
		pubAPI = strings.TrimSpace(os.Getenv("PUBLIC_BASE_URL"))
	}
	pubLinkDomain := normalizeLinkDomain(os.Getenv("PUBLIC_LINK_DOMAIN"))
	if pubLinkDomain == "" {
		pubLinkDomain = extractLinkDomainFromURL(pubAPI)
	}
	if pubLinkDomain == "" {
		pubLinkDomain = DefaultPublicLinkDomain
	}

	smsEnabledRaw := strings.ToLower(strings.TrimSpace(os.Getenv("SMS_ENABLED")))
	smsEnabled := smsEnabledRaw == "true" || smsEnabledRaw == "1"

	apnsSandboxRaw := strings.ToLower(strings.TrimSpace(os.Getenv("APNS_SANDBOX")))
	apnsSandbox := apnsSandboxRaw == "true" || apnsSandboxRaw == "1"

	miniAppSandboxBase := strings.TrimRight(strings.TrimSpace(os.Getenv("MINIAPP_SANDBOX_BASE_URL")), "/")
	if strings.EqualFold(miniAppSandboxBase, "true") || miniAppSandboxBase == "1" {
		miniAppSandboxBase = "https://app.aiwl2027.com"
	}

	return Config{
		Port:                     getEnv("PORT", "8080"),
		ClusterID:                getEnv("CLUSTER_ID", "fdb-cluster-main"),
		DatabaseURL:              strings.TrimSpace(os.Getenv("DATABASE_URL")),
		DataFile:                 strings.TrimSpace(os.Getenv("DATA_FILE")),
		WuKongAPIURL:             wkURL,
		PublicWSURL:              strings.TrimSpace(os.Getenv("PUBLIC_WS_URL")),
		PublicAPIURL:             pubAPI,
		PublicLinkDomain:         pubLinkDomain,
		SignedRoutesFile:         strings.TrimSpace(os.Getenv("SIGNED_ROUTES_FILE")),
		TrustedProxyCIDRs:        strings.TrimSpace(os.Getenv("TRUSTED_PROXY_CIDRS")),
		RateLimitEnabled:         rlEnabled,
		JWTSecret:                getEnv("JWT_SECRET", "fadianbao-dev-secret-change-in-production"),
		AdminUsername:            getEnv("ADMIN_USERNAME", "admin"),
		AdminPassword:            getEnv("ADMIN_PASSWORD", "Admin123456!"),
		SeedTestAccounts:         seedTests,
		TestAccountPassword:      getEnv("TEST_ACCOUNT_PASSWORD", "Test123456!"),
		MediaDir:                 getEnv("MEDIA_DIR", "./media"),
		MaxUploadMB:              maxMB,
		ICEServersJSON:           getEnv("ICE_SERVERS_JSON", `[{"urls":["stun:stun.miwifi.com:3478","stun:stun.qq.com:3478","stun:stun.chat.bilibili.com:3478"]}]`),
		AdminDistDir:             strings.TrimSpace(os.Getenv("ADMIN_DIST_DIR")),
		WebDistDir:               strings.TrimSpace(os.Getenv("WEB_DIST_DIR")),
		ShowcaseDistDir:          strings.TrimSpace(os.Getenv("SHOWCASE_DIST_DIR")),
		DownloadsDir:             strings.TrimSpace(os.Getenv("DOWNLOADS_DIR")),
		DefaultRegMode:           regMode,
		MediaCDNBaseURL:          strings.TrimRight(strings.TrimSpace(os.Getenv("MEDIA_CDN_BASE_URL")), "/"),
		XAccelMediaPrefix:        strings.TrimRight(strings.TrimSpace(os.Getenv("X_ACCEL_MEDIA_PREFIX")), "/"),
		MTProtoListenAddr:        strings.TrimSpace(os.Getenv("MTPROTO_LISTEN_ADDR")),
		MTProtoRSAPrivateKeyFile: getEnv("MTPROTO_RSA_PRIVATE_KEY_FILE", "/app/keys/mtproto_rsa_private.pem"),
		MTProtoPublicHost:        strings.TrimSpace(os.Getenv("MTPROTO_PUBLIC_HOST")),
		MTProtoPublicPort:        mtPort,
		CORSAllowedOrigins:       strings.TrimSpace(os.Getenv("CORS_ALLOWED_ORIGINS")),
		SMSEnabled:               smsEnabled,
		SMSGatewayURL:            strings.TrimSpace(os.Getenv("SMS_GATEWAY_URL")),
		SMSStatusURL:             strings.TrimSpace(os.Getenv("SMS_STATUS_URL")),
		SMSCallURL:               strings.TrimSpace(os.Getenv("SMS_CALL_URL")),
		SMSUserID:                strings.TrimSpace(os.Getenv("SMS_USERID")),
		SMSAccount:               strings.TrimSpace(os.Getenv("SMS_ACCOUNT")),
		SMSPassword:              strings.TrimSpace(os.Getenv("SMS_PASSWORD")),
		SMSTemplate:              strings.TrimSpace(os.Getenv("SMS_TEMPLATE")),
		SMSExtNo:                 strings.TrimSpace(os.Getenv("SMS_EXTNO")),
		OSSSyncEnvFile:           strings.TrimSpace(os.Getenv("OSS_SYNC_ENV_FILE")),
		MiniAppCDNBaseURL:        strings.TrimRight(strings.TrimSpace(getEnv("MINIAPP_CDN_BASE_URL", "https://app.aiwl2027.com")), "/"),
		MiniAppSandboxBaseURL:    miniAppSandboxBase,
		DownloadsCDNBaseURL:      strings.TrimRight(strings.TrimSpace(os.Getenv("DOWNLOADS_CDN_BASE_URL")), "/"),
		WatchdogToken:            strings.TrimSpace(os.Getenv("WATCHDOG_TOKEN")),
		TURNHost:                 strings.TrimSpace(os.Getenv("TURN_HOST")),
		TURNPort:                 turnPort,
		TURNSecret:               strings.TrimSpace(os.Getenv("TURN_SECRET")),
		APNSKeyPath:              strings.TrimSpace(os.Getenv("APNS_KEY_PATH")),
		APNSKeyID:                strings.TrimSpace(os.Getenv("APNS_KEY_ID")),
		APNSTeamID:               strings.TrimSpace(os.Getenv("APNS_TEAM_ID")),
		APNSBundleID:             strings.TrimSpace(os.Getenv("APNS_BUNDLE_ID")),
		APNSSandbox:              apnsSandbox,
		RouteSignPublicKey:       strings.TrimSpace(getEnv("ROUTE_SIGN_PUBLIC_KEY", DefaultRouteSignPublicKey)),
		MTProtoMaxConns:          mtMaxConns,
		MTProtoMaxConnsPerIP:     mtMaxConnsPerIP,
		TrustedCDNHeader:         strings.TrimSpace(os.Getenv("TRUSTED_CDN_HEADER")),
		OriginAuthSecret:         strings.TrimSpace(os.Getenv("ORIGIN_AUTH_SECRET")),
		AccessHashSecret:         strings.TrimSpace(os.Getenv("ACCESS_HASH_SECRET")),
		AASAAppIDs:               strings.TrimSpace(os.Getenv("AASA_APP_IDS")),
		AndroidCertSHA256:        strings.TrimSpace(os.Getenv("ANDROID_CERT_SHA256")),
	}
}

func (c Config) LinkDomain() string {
	if d := normalizeLinkDomain(c.PublicLinkDomain); d != "" {
		return d
	}
	if d := extractLinkDomainFromURL(c.PublicAPIURL); d != "" {
		return d
	}
	return DefaultPublicLinkDomain
}

func normalizeLinkDomain(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if !strings.Contains(s, "://") {
		s = "https://" + s
	}
	u, err := url.Parse(s)
	if err != nil {
		return ""
	}
	host := strings.ToLower(strings.Trim(strings.TrimSpace(u.Hostname()), "./"))
	return host
}

func extractLinkDomainFromURL(raw string) string {
	host := normalizeLinkDomain(raw)
	if host == "" || host == "localhost" || strings.HasSuffix(host, ".localhost") || !strings.Contains(host, ".") {
		return ""
	}
	if net.ParseIP(host) != nil {
		return ""
	}
	return host
}

func getEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
