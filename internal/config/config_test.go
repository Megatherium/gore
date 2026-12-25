package config_test

import (
	"testing"

	"github.com/Megatherium/gore/internal/config"
)

func TestLoadMaxReleases(t *testing.T) {
	t.Run("default", func(t *testing.T) {
		t.Setenv("MAX_RELEASES", "")
		cfg := config.Load()
		if cfg.MaxReleases != 100 {
			t.Fatalf("MaxReleases = %d, want 100", cfg.MaxReleases)
		}
		if config.DefaultMaxReleases != 100 {
			t.Fatalf("DefaultMaxReleases = %d, want 100", config.DefaultMaxReleases)
		}
	})

	t.Run("positive override", func(t *testing.T) {
		t.Setenv("MAX_RELEASES", "42")
		cfg := config.Load()
		if cfg.MaxReleases != 42 {
			t.Fatalf("MaxReleases = %d, want 42", cfg.MaxReleases)
		}
	})

	t.Run("zero means unlimited", func(t *testing.T) {
		t.Setenv("MAX_RELEASES", "0")
		cfg := config.Load()
		if cfg.MaxReleases != 0 {
			t.Fatalf("MaxReleases = %d, want 0", cfg.MaxReleases)
		}
	})

	t.Run("negative falls back to default", func(t *testing.T) {
		t.Setenv("MAX_RELEASES", "-5")
		cfg := config.Load()
		if cfg.MaxReleases != config.DefaultMaxReleases {
			t.Fatalf("MaxReleases = %d, want %d", cfg.MaxReleases, config.DefaultMaxReleases)
		}
	})

	t.Run("invalid falls back to default", func(t *testing.T) {
		t.Setenv("MAX_RELEASES", "abc")
		cfg := config.Load()
		if cfg.MaxReleases != config.DefaultMaxReleases {
			t.Fatalf("MaxReleases = %d, want %d", cfg.MaxReleases, config.DefaultMaxReleases)
		}
	})
}
