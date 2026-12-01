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

func TestReadSharedConfigParsesBoolean(t *testing.T) {
	tests := []struct {
		name     string
		value    string
		required bool
	}{
		{name: "uppercase true", value: "TRUE", required: true},
		{name: "capitalized true", value: "True", required: true},
		{name: "numeric true", value: "1", required: true},
		{name: "short true", value: "t", required: true},
		{name: "uppercase false", value: "FALSE"},
		{name: "capitalized false", value: "False"},
		{name: "numeric false", value: "0"},
		{name: "short false", value: "f"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			clearSharedConfigEnv(t)
			t.Setenv("REQUIRE_SHARED_LIMITS", test.value)

			config, err := readSharedConfig()
			if test.required {
				if err == nil || !strings.Contains(err.Error(), "UPSTASH_REDIS_REST_URL") {
					t.Fatalf("error = %v, want required shared configuration", err)
				}
				return
			}
			if err != nil || config.redis != nil {
				t.Fatalf("config = %+v, err = %v, want local mode", config, err)
			}
		})
	}
}

func TestReadSharedConfigWhitespaceBooleanDefaultsFalse(t *testing.T) {
	clearSharedConfigEnv(t)
	t.Setenv("REQUIRE_SHARED_LIMITS", " \t ")

	config, err := readSharedConfig()
	if err != nil || config.redis != nil {
		t.Fatalf("config = %+v, err = %v, want local mode", config, err)
	}
}

func TestReadSharedConfigRejectsInvalidBooleanWithoutCredentials(t *testing.T) {
	clearSharedConfigEnv(t)
	t.Setenv("REQUIRE_SHARED_LIMITS", "yes")

	config, err := readSharedConfig()
	if err == nil || !strings.Contains(err.Error(), "REQUIRE_SHARED_LIMITS") {
		t.Fatalf("error = %v, want invalid boolean error", err)
	}
	if config.redis != nil {
		t.Fatal("invalid boolean must not enable local or shared mode")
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

func TestReadSharedConfigVercelKVOnly(t *testing.T) {
	clearSharedConfigEnv(t)
	t.Setenv("REQUIRE_SHARED_LIMITS", "true")
	t.Setenv("KV_REST_API_URL", "https://kv.example.com")
	t.Setenv("KV_REST_API_TOKEN", "kv-token")
	t.Setenv("RATE_LIMIT_SECRET", "hmac-secret")

	config, err := readSharedConfig()
	if err != nil {
		t.Fatal(err)
	}
	if config.redis == nil {
		t.Fatal("Vercel KV configuration should enable shared mode")
	}
}

func TestReadSharedConfigPrefersUpstashConfiguration(t *testing.T) {
	upstashServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if got := request.Header.Get("Authorization"); got != "Bearer upstash-token" {
			t.Errorf("Authorization = %q, want UPSTASH token", got)
		}
		_, _ = w.Write([]byte(`{"result":"PONG"}`))
	}))
	defer upstashServer.Close()
	kvServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("KV endpoint must not be used when UPSTASH configuration exists")
		_, _ = w.Write([]byte(`{"result":"PONG"}`))
	}))
	defer kvServer.Close()
	clearSharedConfigEnv(t)
	t.Setenv("UPSTASH_REDIS_REST_URL", upstashServer.URL)
	t.Setenv("UPSTASH_REDIS_REST_TOKEN", "upstash-token")
	t.Setenv("KV_REST_API_URL", kvServer.URL)
	t.Setenv("KV_REST_API_TOKEN", "kv-token")
	t.Setenv("RATE_LIMIT_SECRET", "hmac-secret")

	config, err := readSharedConfig()
	if err != nil {
		t.Fatal(err)
	}
	if err := pingSharedConfig(context.Background(), config); err != nil {
		t.Fatal(err)
	}
}

func TestReadSharedConfigRejectsMixedIncompleteConfiguration(t *testing.T) {
	tests := []struct {
		name         string
		upstashURL   string
		upstashToken string
		kvURL        string
		kvToken      string
		missing      string
	}{
		{
			name:       "UPSTASH group takes priority over complete KV fallback",
			upstashURL: "https://upstash.example.com",
			kvURL:      "https://kv.example.com",
			kvToken:    "kv-token",
			missing:    "UPSTASH_REDIS_REST_TOKEN",
		},
		{
			name:    "partial KV group",
			kvURL:   "https://kv.example.com",
			missing: "KV_REST_API_TOKEN",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			clearSharedConfigEnv(t)
			t.Setenv("UPSTASH_REDIS_REST_URL", test.upstashURL)
			t.Setenv("UPSTASH_REDIS_REST_TOKEN", test.upstashToken)
			t.Setenv("KV_REST_API_URL", test.kvURL)
			t.Setenv("KV_REST_API_TOKEN", test.kvToken)
			t.Setenv("RATE_LIMIT_SECRET", "hmac-secret")

			_, err := readSharedConfig()
			if err == nil || !strings.Contains(err.Error(), test.missing) {
				t.Fatalf("error = %v, want missing %s", err, test.missing)
			}
		})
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

func TestReadSharedConfigRejectsNonPositiveLimits(t *testing.T) {
	tests := []struct {
		name        string
		deviceLimit string
		ipLimit     string
		want        string
	}{
		{name: "zero device", deviceLimit: "0", ipLimit: "20", want: "PUBLIC_DAILY_REPLY_LIMIT"},
		{name: "negative device", deviceLimit: "-1", ipLimit: "20", want: "PUBLIC_DAILY_REPLY_LIMIT"},
		{name: "zero IP", deviceLimit: "3", ipLimit: "0", want: "PUBLIC_DAILY_IP_REPLY_LIMIT"},
		{name: "negative IP", deviceLimit: "3", ipLimit: "-1", want: "PUBLIC_DAILY_IP_REPLY_LIMIT"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			clearSharedConfigEnv(t)
			t.Setenv("UPSTASH_REDIS_REST_URL", "https://redis.example.com")
			t.Setenv("UPSTASH_REDIS_REST_TOKEN", "redis-token")
			t.Setenv("RATE_LIMIT_SECRET", "hmac-secret")
			t.Setenv("PUBLIC_DAILY_REPLY_LIMIT", test.deviceLimit)
			t.Setenv("PUBLIC_DAILY_IP_REPLY_LIMIT", test.ipLimit)

			_, err := readSharedConfig()
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %v, want %s validation", err, test.want)
			}
		})
	}
}

func TestReadSharedConfigLocalReplyLimitCompatibility(t *testing.T) {
	tests := []struct {
		name  string
		value string
		want  int
	}{
		{name: "default", want: 3},
		{name: "zero retains router fallback", value: "0", want: 0},
		{name: "negative retains router fallback", value: "-1", want: -1},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			clearSharedConfigEnv(t)
			t.Setenv("REQUIRE_SHARED_LIMITS", "false")
			t.Setenv("PUBLIC_DAILY_REPLY_LIMIT", test.value)

			config, err := readSharedConfig()
			if err != nil || config.redis != nil {
				t.Fatalf("config = %+v, err = %v, want local mode", config, err)
			}
			if config.dailyReplyLimit != test.want {
				t.Fatalf("device limit = %d, want %d", config.dailyReplyLimit, test.want)
			}
		})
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
		"KV_REST_API_URL",
		"KV_REST_API_TOKEN",
		"RATE_LIMIT_SECRET",
		"PUBLIC_DAILY_REPLY_LIMIT",
		"PUBLIC_DAILY_IP_REPLY_LIMIT",
	} {
		t.Setenv(key, "")
	}
}
