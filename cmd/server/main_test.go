package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"unwind/internal/reply"
	"unwind/internal/upstash"
)

func TestEnvInt(t *testing.T) {
	t.Setenv("UNWIND_TEST_LIMIT", "")
	if got, err := envInt("UNWIND_TEST_LIMIT", 3); err != nil || got != 3 {
		t.Fatalf("default = %d, err=%v", got, err)
	}
	t.Setenv("UNWIND_TEST_LIMIT", "20")
	if got, err := envInt("UNWIND_TEST_LIMIT", 3); err != nil || got != 20 {
		t.Fatalf("configured = %d, err=%v", got, err)
	}
	t.Setenv("UNWIND_TEST_LIMIT", "invalid")
	if _, err := envInt("UNWIND_TEST_LIMIT", 3); err == nil {
		t.Fatal("invalid integer should fail")
	}
}

func TestReadSharedConfigDisabledWithoutRedis(t *testing.T) {
	clearSharedConfigEnv(t)
	t.Setenv("REQUIRE_SHARED_LIMITS", "false")

	config, err := readSharedConfig()
	if err != nil {
		t.Fatal(err)
	}
	if config.redis != nil {
		t.Fatal("Redis client should be nil in local mode")
	}
	if config.dailyIPReplyLimit != 20 {
		t.Fatalf("IP reply limit = %d, want 20", config.dailyIPReplyLimit)
	}
}

func TestReadSharedConfigRejectsIncompleteConfiguration(t *testing.T) {
	tests := []struct {
		name     string
		required bool
		url      string
		token    string
		secret   string
		missing  string
	}{
		{name: "required URL", required: true, token: "token", secret: "secret", missing: "UPSTASH_REDIS_REST_URL"},
		{name: "required token", required: true, url: "https://redis.example.com", secret: "secret", missing: "UPSTASH_REDIS_REST_TOKEN"},
		{name: "required secret", required: true, url: "https://redis.example.com", token: "token", missing: "RATE_LIMIT_SECRET"},
		{name: "optional partial Redis", url: "https://redis.example.com", secret: "secret", missing: "UPSTASH_REDIS_REST_TOKEN"},
		{name: "optional secret only", secret: "secret", missing: "UPSTASH_REDIS_REST_URL"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			clearSharedConfigEnv(t)
			if test.required {
				t.Setenv("REQUIRE_SHARED_LIMITS", "true")
			}
			t.Setenv("UPSTASH_REDIS_REST_URL", test.url)
			t.Setenv("UPSTASH_REDIS_REST_TOKEN", test.token)
			t.Setenv("RATE_LIMIT_SECRET", test.secret)

			_, err := readSharedConfig()
			if err == nil || !strings.Contains(err.Error(), test.missing) {
				t.Fatalf("error = %v, want missing %s", err, test.missing)
			}
		})
	}
}

func TestReadSharedConfigComplete(t *testing.T) {
	clearSharedConfigEnv(t)
	t.Setenv("UPSTASH_REDIS_REST_URL", "https://redis.example.com")
	t.Setenv("UPSTASH_REDIS_REST_TOKEN", "redis-token")
	t.Setenv("RATE_LIMIT_SECRET", "hmac-secret")
	t.Setenv("PUBLIC_DAILY_IP_REPLY_LIMIT", "37")

	config, err := readSharedConfig()
	if err != nil {
		t.Fatal(err)
	}
	if config.redis == nil {
		t.Fatal("Redis client should be configured")
	}
	if config.rateLimitSecret != "hmac-secret" {
		t.Fatalf("rate limit secret = %q", config.rateLimitSecret)
	}
	if config.dailyIPReplyLimit != 37 {
		t.Fatalf("IP reply limit = %d, want 37", config.dailyIPReplyLimit)
	}
}

func TestReadSharedConfigRejectsInvalidIPLimit(t *testing.T) {
	clearSharedConfigEnv(t)
	t.Setenv("PUBLIC_DAILY_IP_REPLY_LIMIT", "invalid")

	_, err := readSharedConfig()
	if err == nil || !strings.Contains(err.Error(), "PUBLIC_DAILY_IP_REPLY_LIMIT") {
		t.Fatalf("error = %v, want IP limit variable", err)
	}
}

func TestPingSharedConfig(t *testing.T) {
	tests := []struct {
		name       string
		statusCode int
		body       string
		wantError  bool
	}{
		{name: "PONG", statusCode: http.StatusOK, body: `{"result":"PONG"}`},
		{name: "Redis unavailable", statusCode: http.StatusServiceUnavailable, body: `{}`, wantError: true},
		{name: "unexpected response", statusCode: http.StatusOK, body: `{"result":"NOPE"}`, wantError: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(test.statusCode)
				_, _ = w.Write([]byte(test.body))
			}))
			defer server.Close()
			clearSharedConfigEnv(t)
			t.Setenv("UPSTASH_REDIS_REST_URL", server.URL)
			t.Setenv("UPSTASH_REDIS_REST_TOKEN", "redis-token")
			t.Setenv("RATE_LIMIT_SECRET", "hmac-secret")
			config, err := readSharedConfig()
			if err != nil {
				t.Fatal(err)
			}

			err = pingSharedConfig(context.Background(), config)
			if (err != nil) != test.wantError {
				t.Fatalf("Ping error = %v, wantError %t", err, test.wantError)
			}
			if err != nil && (strings.Contains(err.Error(), server.URL) || strings.Contains(err.Error(), "redis-token") || strings.Contains(err.Error(), "hmac-secret")) {
				t.Fatalf("Ping error exposes configuration: %v", err)
			}
		})
	}
}

func TestPingSharedConfigWithoutRedis(t *testing.T) {
	if err := pingSharedConfig(context.Background(), sharedConfig{}); err != nil {
		t.Fatal(err)
	}
}

func TestNewDailyBudget(t *testing.T) {
	location, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name       string
		config     sharedConfig
		wantShared bool
	}{
		{name: "local"},
		{name: "shared", config: sharedConfig{redis: upstash.New("https://redis.example.com", "token", nil)}, wantShared: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			budget := newDailyBudget(nil, 20, test.config, location)
			_, shared := budget.(*reply.SharedDailyBudget)
			if shared != test.wantShared {
				t.Fatalf("shared budget = %t, want %t", shared, test.wantShared)
			}
			if _, local := budget.(*reply.DailyBudget); local == test.wantShared {
				t.Fatalf("local budget = %t, want %t", local, !test.wantShared)
			}
		})
	}
}

func clearSharedConfigEnv(t *testing.T) {
	t.Helper()
	for _, key := range []string{
		"REQUIRE_SHARED_LIMITS",
		"UPSTASH_REDIS_REST_URL",
		"UPSTASH_REDIS_REST_TOKEN",
		"RATE_LIMIT_SECRET",
		"PUBLIC_DAILY_IP_REPLY_LIMIT",
	} {
		t.Setenv(key, "")
	}
}
