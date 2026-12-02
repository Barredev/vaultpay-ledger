package config

import (
	"log/slog"
	"testing"
	"time"
)

func TestLoad_Defaults(t *testing.T) {
	t.Setenv("HTTP_ADDR", "")
	t.Setenv("DATABASE_URL", "")
	t.Setenv("REDIS_ADDR", "")
	t.Setenv("REDIS_DB", "")
	t.Setenv("LOG_LEVEL", "")
	t.Setenv("SHUTDOWN_TIMEOUT", "")
	t.Setenv("RATE_LIMIT_ENABLED", "")
	t.Setenv("RATE_LIMIT_REQUESTS", "")
	t.Setenv("RATE_LIMIT_WINDOW", "")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}

	if cfg.HTTPAddr != ":8080" {
		t.Errorf("HTTPAddr = %q, want %q", cfg.HTTPAddr, ":8080")
	}
	if cfg.LogLevel != slog.LevelInfo {
		t.Errorf("LogLevel = %v, want %v", cfg.LogLevel, slog.LevelInfo)
	}
	if cfg.ShutdownTimeout != 10*time.Second {
		t.Errorf("ShutdownTimeout = %v, want %v", cfg.ShutdownTimeout, 10*time.Second)
	}
	if !cfg.RateLimitEnabled {
		t.Errorf("RateLimitEnabled = false, want true")
	}
	if cfg.RateLimitRequests != 100 {
		t.Errorf("RateLimitRequests = %d, want 100", cfg.RateLimitRequests)
	}
	if cfg.RateLimitWindow != time.Minute {
		t.Errorf("RateLimitWindow = %v, want %v", cfg.RateLimitWindow, time.Minute)
	}
}

func TestLoad_InvalidValues(t *testing.T) {
	tests := []struct {
		name string
		key  string
		val  string
	}{
		{name: "invalid redis db", key: "REDIS_DB", val: "not-a-number"},
		{name: "invalid shutdown timeout", key: "SHUTDOWN_TIMEOUT", val: "abc"},
		{name: "invalid log level", key: "LOG_LEVEL", val: "verbose"},
		{name: "invalid rate limit enabled", key: "RATE_LIMIT_ENABLED", val: "maybe"},
		{name: "non-positive rate limit requests", key: "RATE_LIMIT_REQUESTS", val: "0"},
		{name: "negative rate limit requests", key: "RATE_LIMIT_REQUESTS", val: "-5"},
		{name: "non-positive rate limit window", key: "RATE_LIMIT_WINDOW", val: "0s"},
		{name: "invalid rate limit window", key: "RATE_LIMIT_WINDOW", val: "soon"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(tc.key, tc.val)
			if _, err := Load(); err == nil {
				t.Fatalf("Load() expected error for %s=%q, got nil", tc.key, tc.val)
			}
		})
	}
}
