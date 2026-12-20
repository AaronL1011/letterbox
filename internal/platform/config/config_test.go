package config

import (
	"log/slog"
	"strings"
	"testing"
	"time"
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestDefaults(t *testing.T) {
	c, err := LoadFrom(env(nil))
	if err != nil {
		t.Fatal(err)
	}
	if c.Env != Prod || c.Addr != ":8080" || c.LogLevel != slog.LevelInfo || c.ShutdownTimeout != 10*time.Second {
		t.Fatalf("unexpected defaults: %+v", c)
	}
	if c.Secure() {
		t.Fatal("default public URL is http; Secure() should be false")
	}
}

func TestOverrides(t *testing.T) {
	c, err := LoadFrom(env(map[string]string{
		"APP_ENV": "dev", "APP_ADDR": "127.0.0.1:9000", "APP_LOG_LEVEL": "debug",
		"APP_PUBLIC_URL": "https://app.example.com", "APP_SHUTDOWN_TIMEOUT": "3s",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if !c.Dev() || !c.Secure() || c.Addr != "127.0.0.1:9000" || c.LogLevel != slog.LevelDebug || c.ShutdownTimeout != 3*time.Second {
		t.Fatalf("overrides not applied: %+v", c)
	}
}

func TestInvalidReportsEveryProblem(t *testing.T) {
	_, err := LoadFrom(env(map[string]string{
		"APP_ENV": "staging", "APP_LOG_LEVEL": "loud", "APP_PUBLIC_URL": "nope", "APP_SHUTDOWN_TIMEOUT": "soon",
	}))
	if err == nil {
		t.Fatal("expected an error")
	}
	for _, key := range []string{"APP_ENV", "APP_LOG_LEVEL", "APP_PUBLIC_URL", "APP_SHUTDOWN_TIMEOUT"} {
		if !strings.Contains(err.Error(), key) {
			t.Errorf("error should mention %s: %v", key, err)
		}
	}
}
