package config

import (
	"fmt"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/k-wa-wa/nuage-device-farm/internal/domain"
)

// ServerConfig は予約サーバーの起動設定である。
// 必須設定が欠落している場合は既定値で続行せずエラーを返す。
type ServerConfig struct {
	ListenAddr        string
	PostgresDSN       string
	PolicyPath        string
	CallersPath       string
	SPIFFEJWKSURL     string
	SPIFFEJWTAudience string
	RelayJWTFile      string
	RelayURLOverride  string
	LeaseIdleTTL      time.Duration
	QueueWaitTTL      time.Duration
	QueueClaimTTL     time.Duration
	HealthInterval    time.Duration
	ReconcileInterval time.Duration
	StaticDir         string
}

// LoadServerConfig は環境変数から予約サーバー設定を読み込む。
func LoadServerConfig() (ServerConfig, error) {
	listenAddr := envOrDefault("LISTEN_ADDR", ":8080")
	dsn, err := requireEnv("POSTGRES_DSN")
	if err != nil {
		return ServerConfig{}, err
	}
	policyPath, err := requireEnv("POLICY_CONFIG_PATH")
	if err != nil {
		return ServerConfig{}, err
	}
	callersPath, err := requireEnv("CALLERS_CONFIG_PATH")
	if err != nil {
		return ServerConfig{}, err
	}
	jwksURL, err := requireEnv("SPIFFE_JWKS_URL")
	if err != nil {
		return ServerConfig{}, err
	}
	aud, err := requireEnv("SPIFFE_JWT_AUDIENCE")
	if err != nil {
		return ServerConfig{}, err
	}
	relayJWTFile, err := requireEnv("RELAY_JWT_FILE")
	if err != nil {
		return ServerConfig{}, err
	}
	leaseTTL, err := parseDurationEnv("LEASE_IDLE_TTL", 60*time.Minute)
	if err != nil {
		return ServerConfig{}, err
	}
	queueWaitTTL, err := parseDurationEnv("QUEUE_WAIT_TTL", 5*time.Minute)
	if err != nil {
		return ServerConfig{}, err
	}
	queueClaimTTL, err := parseDurationEnv("QUEUE_CLAIM_TTL", 2*time.Minute)
	if err != nil {
		return ServerConfig{}, err
	}
	healthInterval, err := parseDurationEnv("HEALTH_CHECK_INTERVAL", 30*time.Second)
	if err != nil {
		return ServerConfig{}, err
	}
	reconcileInterval, err := parseDurationEnv("RECONCILE_INTERVAL", 5*time.Second)
	if err != nil {
		return ServerConfig{}, err
	}
	return ServerConfig{
		ListenAddr:        listenAddr,
		PostgresDSN:       dsn,
		PolicyPath:        policyPath,
		CallersPath:       callersPath,
		SPIFFEJWKSURL:     jwksURL,
		SPIFFEJWTAudience: aud,
		RelayJWTFile:      relayJWTFile,
		RelayURLOverride:  strings.TrimSpace(os.Getenv("RELAY_URL_OVERRIDE")),
		LeaseIdleTTL:      leaseTTL,
		QueueWaitTTL:      queueWaitTTL,
		QueueClaimTTL:     queueClaimTTL,
		HealthInterval:    healthInterval,
		ReconcileInterval: reconcileInterval,
		StaticDir:         strings.TrimSpace(os.Getenv("STATIC_DIR")),
	}, nil
}

// RelayConfig は中継役（egress-gateway）の起動設定である。
type RelayConfig struct {
	ListenAddr             string
	PolicyPath             string
	SPIFFEJWKSURL          string
	SPIFFEJWTAudience      string
	AllowedServerSPIFFEIDs []string
	MDNSScanCIDR           netip.Prefix
	MDNSPort               int
	MDNSTimeout            time.Duration
	DialTimeout            time.Duration
}

// LoadRelayConfig は環境変数から中継役設定を読み込む。
func LoadRelayConfig() (RelayConfig, error) {
	listenAddr := envOrDefault("LISTEN_ADDR", ":8090")
	policyPath, err := requireEnv("POLICY_CONFIG_PATH")
	if err != nil {
		return RelayConfig{}, err
	}
	jwksURL, err := requireEnv("SPIFFE_JWKS_URL")
	if err != nil {
		return RelayConfig{}, err
	}
	aud, err := requireEnv("SPIFFE_JWT_AUDIENCE")
	if err != nil {
		return RelayConfig{}, err
	}
	allowedRaw, err := requireEnv("ALLOWED_SERVER_SPIFFE_IDS")
	if err != nil {
		return RelayConfig{}, err
	}
	var allowedIDs []string
	for _, part := range strings.Split(allowedRaw, ",") {
		id := strings.TrimSpace(part)
		if id == "" {
			continue
		}
		if !strings.HasPrefix(id, "spiffe://") {
			return RelayConfig{}, fmt.Errorf("ALLOWED_SERVER_SPIFFE_IDS に不正な値 %q がある", id)
		}
		allowedIDs = append(allowedIDs, id)
	}
	if len(allowedIDs) == 0 {
		return RelayConfig{}, fmt.Errorf("ALLOWED_SERVER_SPIFFE_IDS が空である")
	}
	scanCIDRRaw, err := requireEnv("MDNS_SCAN_CIDR")
	if err != nil {
		return RelayConfig{}, err
	}
	scanCIDR, err := netip.ParsePrefix(scanCIDRRaw)
	if err != nil {
		return RelayConfig{}, fmt.Errorf("MDNS_SCAN_CIDR が不正である: %w", err)
	}
	mdnsPort := 5353
	if v := strings.TrimSpace(os.Getenv("MDNS_PORT")); v != "" {
		p, err := strconv.Atoi(v)
		if err != nil || p <= 0 || p > 65535 {
			return RelayConfig{}, fmt.Errorf("MDNS_PORT が不正である: %q", v)
		}
		mdnsPort = p
	}
	mdnsTimeout, err := parseDurationEnv("MDNS_TIMEOUT", 3*time.Second)
	if err != nil {
		return RelayConfig{}, err
	}
	dialTimeout, err := parseDurationEnv("DIAL_TIMEOUT", 5*time.Second)
	if err != nil {
		return RelayConfig{}, err
	}
	return RelayConfig{
		ListenAddr:             listenAddr,
		PolicyPath:             policyPath,
		SPIFFEJWKSURL:          jwksURL,
		SPIFFEJWTAudience:      aud,
		AllowedServerSPIFFEIDs: allowedIDs,
		MDNSScanCIDR:           scanCIDR,
		MDNSPort:               mdnsPort,
		MDNSTimeout:            mdnsTimeout,
		DialTimeout:            dialTimeout,
	}, nil
}

// ValidateRelayPolicy は中継役のスキャン CIDR がポリシーに収まっているかを検証する。
func ValidateRelayPolicy(cfg RelayConfig, policy domain.Policy) error {
	if err := policy.Validate(); err != nil {
		return err
	}
	if !policy.IsPrefixAllowed(cfg.MDNSScanCIDR) {
		return fmt.Errorf("%w: MDNS_SCAN_CIDR %s が allowed_cidrs の範囲外である", domain.ErrInvalidPolicy, cfg.MDNSScanCIDR)
	}
	return nil
}

func requireEnv(key string) (string, error) {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return "", fmt.Errorf("環境変数 %s が未設定である", key)
	}
	return v, nil
}

func envOrDefault(key, def string) string {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def
	}
	return v
}

func parseDurationEnv(key string, def time.Duration) (time.Duration, error) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return def, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("環境変数 %s の期間 %q が不正である", key, raw)
	}
	return d, nil
}
