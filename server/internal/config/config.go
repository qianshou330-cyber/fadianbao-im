package config

import (
	"os"
	"strconv"
)

type Config struct {
	Port              string
	ClusterID         string
	DatabaseURL       string
	WuKongAPIURL      string
	PublicWSURL       string
	PublicAPIURL      string
	SignedRoutesFile  string
	TrustedProxyCIDRs string
	RateLimitEnabled  bool
	JWTSecret         string
	AdminUsername     string
	AdminPassword     string
	MediaDir          string
	MaxUploadMB       int64
}

func Load() Config {
	maxMB, err := strconv.ParseInt(getEnv("MAX_UPLOAD_MB", "50"), 10, 64)
	if err != nil || maxMB <= 0 {
		maxMB = 50
	}
	rlRaw := getEnv("RATE_LIMIT_ENABLED", "true")
	rlEnabled := rlRaw != "false" && rlRaw != "0"
	return Config{
		Port:              getEnv("PORT", "8080"),
		ClusterID:         getEnv("CLUSTER_ID", "fdb-cluster-main"),
		DatabaseURL:       getEnv("DATABASE_URL", ""),
		WuKongAPIURL:      getEnv("WUKONG_API_URL", "http://127.0.0.1:5001"),
		PublicWSURL:       getEnv("PUBLIC_WS_URL", "ws://127.0.0.1:5200"),
		PublicAPIURL:      getEnv("PUBLIC_API_URL", "http://127.0.0.1:8080"),
		SignedRoutesFile:  getEnv("SIGNED_ROUTES_FILE", ""),
		TrustedProxyCIDRs: getEnv("TRUSTED_PROXY_CIDRS", ""),
		RateLimitEnabled:  rlEnabled,
		JWTSecret:         getEnv("JWT_SECRET", "fadianbao-dev-secret-change-in-production"),
		AdminUsername:     getEnv("ADMIN_USERNAME", "admin"),
		AdminPassword:     getEnv("ADMIN_PASSWORD", "Admin123456!"),
		MediaDir:          getEnv("MEDIA_DIR", "./media"),
		MaxUploadMB:       maxMB,
	}
}

func getEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
