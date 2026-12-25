package config

import (
	"os"
	"path/filepath"
	"strconv"
	"time"
)

// DefaultMaxReleases is the default cap on eligible releases fetched per repository.
const DefaultMaxReleases = 100

// Config holds runtime configuration settings.
type Config struct {
	Port          string
	Host          string
	GpgPrivateKey string
	GpgPassphrase string
	GpgPublicKey  string
	GitHubToken   string
	CacheTTL      time.Duration
	CacheDir      string
	MaxReleases   int
}

// Load loads configuration from environment variables with sensible defaults.
func Load() *Config {
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}

	host := os.Getenv("HOST")
	if host == "" {
		host = "0.0.0.0"
	}

	cacheTTLSeconds := 86400
	if ttlStr := os.Getenv("CACHE_TTL"); ttlStr != "" {
		if val, err := strconv.Atoi(ttlStr); err == nil && val > 0 {
			cacheTTLSeconds = val
		}
	}

	maxReleases := DefaultMaxReleases
	if maxStr := os.Getenv("MAX_RELEASES"); maxStr != "" {
		if val, err := strconv.Atoi(maxStr); err == nil && val >= 0 {
			maxReleases = val
		}
	}

	// XDG Cache Home fallback: "${XDG_CACHE_HOME:-$HOME/.cache}/gore"
	cacheDir := os.Getenv("CACHE_DIR")
	if cacheDir == "" {
		xdgCache := os.Getenv("XDG_CACHE_HOME")
		if xdgCache == "" {
			home := os.Getenv("HOME")
			xdgCache = filepath.Join(home, ".cache")
		}
		cacheDir = filepath.Join(xdgCache, "gore")
	}

	return &Config{
		Port:          port,
		Host:          host,
		GpgPrivateKey: os.Getenv("GPG_PRIVATE_KEY"),
		GpgPassphrase: os.Getenv("GPG_PASSPHRASE"),
		GpgPublicKey:  os.Getenv("GPG_PUBLIC_KEY"),
		GitHubToken:   os.Getenv("GITHUB_TOKEN"),
		CacheTTL:      time.Duration(cacheTTLSeconds) * time.Second,
		CacheDir:      cacheDir,
		MaxReleases:   maxReleases,
	}
}
