package config

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

type Config struct {
	Passphrase      string
	DBDriver        string
	DBDSN           string
	DataDir         string
	Port            int
	MaxConcurrent   int
	MaxAttempts     int
	DownloadTimeout int
	StallTimeout    int
	DevMode         bool
	ViteProxy       string
	TrustedProxies  []*net.IPNet
	InsecureCookie  bool
}

func Load() (*Config, error) {
	trusted, err := parseTrustedProxies(os.Getenv("BULK_LOADER_TRUSTED_PROXIES"))
	if err != nil {
		return nil, fmt.Errorf("parse BULK_LOADER_TRUSTED_PROXIES: %w", err)
	}

	cfg := &Config{
		Passphrase:      os.Getenv("BULK_LOADER_PASSPHRASE"),
		DBDriver:        getEnvOrDefault("BULK_LOADER_DB_DRIVER", "sqlite"),
		DBDSN:           os.Getenv("BULK_LOADER_DB_DSN"),
		DataDir:         getEnvOrDefault("BULK_LOADER_DATA_DIR", "./data"),
		Port:            getEnvIntOrDefault("BULK_LOADER_PORT", 8080),
		MaxConcurrent:   getEnvIntOrDefault("BULK_LOADER_MAX_CONCURRENT", 3),
		MaxAttempts:     getEnvIntOrDefault("BULK_LOADER_MAX_ATTEMPTS", 5),
		DownloadTimeout: getEnvIntOrDefault("BULK_LOADER_DOWNLOAD_TIMEOUT", 3600),
		StallTimeout:    getEnvIntOrDefault("BULK_LOADER_STALL_TIMEOUT", 120),
		DevMode:         os.Getenv("BULK_LOADER_DEV_MODE") == "true",
		ViteProxy:       os.Getenv("BULK_LOADER_VITE_PROXY"),
		TrustedProxies:  trusted,
		InsecureCookie:  os.Getenv("BULK_LOADER_INSECURE_COOKIE") == "true",
	}

	if cfg.MaxConcurrent < 1 {
		return nil, fmt.Errorf("BULK_LOADER_MAX_CONCURRENT must be at least 1, got %d", cfg.MaxConcurrent)
	}
	if cfg.MaxAttempts < 1 {
		return nil, fmt.Errorf("BULK_LOADER_MAX_ATTEMPTS must be at least 1, got %d", cfg.MaxAttempts)
	}

	if cfg.StallTimeout < 1 {
		return nil, fmt.Errorf("BULK_LOADER_STALL_TIMEOUT must be at least 1, got %d", cfg.StallTimeout)
	}

	if err := os.MkdirAll(cfg.DataDir, 0755); err != nil {
		return nil, fmt.Errorf("create data directory: %w", err)
	}

	if err := os.MkdirAll(filepath.Join(cfg.DataDir, "downloads"), 0755); err != nil {
		return nil, fmt.Errorf("create downloads directory: %w", err)
	}

	return cfg, nil
}

func parseTrustedProxies(raw string) ([]*net.IPNet, error) {
	var nets []*net.IPNet
	for entry := range strings.SplitSeq(raw, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		cidr := entry
		if !strings.Contains(cidr, "/") {
			if strings.Contains(cidr, ":") {
				cidr += "/128"
			} else {
				cidr += "/32"
			}
		}
		_, ipNet, err := net.ParseCIDR(cidr)
		if err != nil {
			return nil, fmt.Errorf("invalid trusted proxy entry %q", entry)
		}
		nets = append(nets, ipNet)
	}
	return nets, nil
}

func (c *Config) IsTrustedProxy(remoteAddr string) bool {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	for _, n := range c.TrustedProxies {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

func (c *Config) DatabasePath() string {
	return filepath.Join(c.DataDir, "bulk-loader.db")
}

func (c *Config) DownloadsPath() string {
	return filepath.Join(c.DataDir, "downloads")
}

func getEnvOrDefault(key, defaultValue string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return defaultValue
}

func getEnvIntOrDefault(key string, defaultValue int) int {
	if v := os.Getenv(key); v != "" {
		if i, err := strconv.Atoi(v); err == nil {
			return i
		}
	}
	return defaultValue
}
