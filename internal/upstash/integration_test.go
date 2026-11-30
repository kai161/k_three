package upstash

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"unwind/internal/httpapi"
	"unwind/internal/plan"
	"unwind/internal/reply"
)

const (
	integrationDeleteScript = `
local deleted = 0
for i = 1, #KEYS do
  deleted = deleted + redis.call("DEL", KEYS[i])
end
return deleted`
	integrationGetScript = `return tonumber(redis.call("GET", KEYS[1]) or "0")`
	integrationTTLScript = `return redis.call("TTL", KEYS[1])`
)

type integrationGeneratorFunc func(context.Context, int, string) (plan.Reply, error)

func (f integrationGeneratorFunc) Generate(ctx context.Context, day int, text string) (plan.Reply, error) {
	return f(ctx, day, text)
}

type integrationHarness struct {
	url      string
	token    string
	prefix   string
	client   *Client
	mu       sync.Mutex
	usedKeys map[string]struct{}
}

type integrationNamespacedEvaler struct {
	harness *integrationHarness
	client  *Client
	mu      sync.Mutex
	last    []string
}

func newIntegrationHarness(t *testing.T) *integrationHarness {
	t.Helper()
	if testing.Short() {
		t.Skip("SKIP real Upstash integration test: -short excludes real Redis calls")
	}

	url := os.Getenv("UPSTASH_REDIS_REST_URL")
	token := os.Getenv("UPSTASH_REDIS_REST_TOKEN")
	prefix := os.Getenv("UPSTASH_TEST_PREFIX")
	var missing []string
	if url == "" {
		missing = append(missing, "UPSTASH_REDIS_REST_URL")
	}
	if token == "" {
		missing = append(missing, "UPSTASH_REDIS_REST_TOKEN")
	}
	if prefix == "" {
		missing = append(missing, "UPSTASH_TEST_PREFIX")
	}
	if len(missing) > 0 {
		t.Skipf("SKIP real Upstash integration test: missing real test credentials %s; set UPSTASH_REDIS_REST_URL, UPSTASH_REDIS_REST_TOKEN and UPSTASH_TEST_PREFIX together", strings.Join(missing, ", "))
	}

	random := make([]byte, 16)
	if _, err := rand.Read(random); err != nil {
		t.Fatalf("create isolated test prefix: %v", err)
	}
	harness := &integrationHarness{
		url:      url,
		token:    token,
		prefix:   prefix + "integration-" + hex.EncodeToString(random) + ":",
		usedKeys: make(map[string]struct{}),
	}
	harness.client = harness.newClient(token)
	t.Cleanup(func() {
		harness.cleanup(t)
	})
	return harness
}

func (h *integrationHarness) newClient(token string) *Client {
	return New(h.url, token, &http.Client{Timeout: 10 * time.Second})
}

func (h *integrationHarness) namespaced(client *Client) *integrationNamespacedEvaler {
	return &integrationNamespacedEvaler{harness: h, client: client}
}

func (h *integrationHarness) track(keys []string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, key := range keys {
		h.usedKeys[key] = struct{}{}
	}
}

func (h *integrationHarness) cleanup(t *testing.T) {
	t.Helper()
	h.mu.Lock()
	keys := make([]string, 0, len(h.usedKeys))
	for key := range h.usedKeys {
		keys = append(keys, key)
	}
	h.mu.Unlock()
	if len(keys) == 0 {
		return
	}
	sort.Strings(keys)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if _, err := h.client.Eval(ctx, integrationDeleteScript, keys); err != nil {
		t.Errorf("clean up isolated Upstash keys: %v", err)
	}
}

func (h *integrationHarness) integer(t *testing.T, script, key string) int64 {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	value, err := h.client.Eval(ctx, script, []string{key})
	if err != nil {
		t.Fatalf("read isolated Upstash key: %v", err)
	}
	return value
}

func (r *integrationNamespacedEvaler) Eval(ctx context.Context, script string, keys []string, args ...any) (int64, error) {
	namespaced := make([]string, len(keys))
	for i, key := range keys {
		if !strings.HasPrefix(key, "unwind:") {
			return 0, errors.New("integration test refused unexpected key namespace")
		}
		namespaced[i] = r.harness.prefix + key
	}
	r.harness.track(namespaced)
	r.mu.Lock()
	r.last = append(r.last[:0], namespaced...)
	r.mu.Unlock()
	return r.client.Eval(ctx, script, namespaced, args...)
}

func (r *integrationNamespacedEvaler) lastKeys(t *testing.T) []string {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.last) == 0 {
		t.Fatal("production limiter did not emit Redis keys")
	}
	return append([]string(nil), r.last...)
}

func integrationContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func requireIntegrationRateLimited(t *testing.T, err error) {
	t.Helper()
	if err == nil || err.Error() != "too many replies" {
		t.Fatalf("Allow() error = %v, want shared rate-limit rejection", err)
	}
}

func requireIntegrationLimiterKeys(t *testing.T, harness *integrationHarness, got []string, device, ip, secret string) {
	t.Helper()
	digest := hmac.New(sha256.New, []byte(secret))
	_, _ = digest.Write([]byte(ip))
	want := []string{
		harness.prefix + "unwind:reply:device:" + device,
		harness.prefix + "unwind:reply:ip:" + hex.EncodeToString(digest.Sum(nil)),
	}
	if len(got) != 2 {
		t.Fatalf("limiter keys length = %d, want 2: %v", len(got), got)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("limiter keys = %v, want independently derived %v", got, want)
	}
}

func TestIntegrationSharedDailyBudgetAcrossClients(t *testing.T) {
	harness := newIntegrationHarness(t)
	ctx := integrationContext(t)
	location, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, time.November, 30, 12, 0, 0, 0, time.UTC)
	primaryCalls := 0
	primary := integrationGeneratorFunc(func(context.Context, int, string) (plan.Reply, error) {
		primaryCalls++
		return plan.Reply{Source: "ai"}, nil
	})
	firstRedis := harness.namespaced(harness.newClient(harness.token))
	secondRedis := harness.namespaced(harness.newClient(harness.token))
	first := reply.NewSharedDailyBudget(primary, firstRedis, 2, location, func() time.Time { return now })
	second := reply.NewSharedDailyBudget(primary, secondRedis, 2, location, func() time.Time { return now })

	if _, err := first.Generate(ctx, 1, "第一个实例"); err != nil {
		t.Fatalf("first reservation: %v", err)
	}
	if _, err := second.Generate(ctx, 1, "第二个实例"); err != nil {
		t.Fatalf("second reservation: %v", err)
	}
	if _, err := first.Generate(ctx, 1, "第三次预留"); !errors.Is(err, reply.ErrBudgetExceeded) {
		t.Fatalf("third reservation error = %v, want ErrBudgetExceeded", err)
	}
	if _, err := second.Generate(ctx, 1, "后续预留"); !errors.Is(err, reply.ErrBudgetExceeded) {
		t.Fatalf("subsequent reservation error = %v, want ErrBudgetExceeded", err)
	}
	if primaryCalls != 2 {
		t.Fatalf("primary calls = %d, want 2", primaryCalls)
	}

	budgetKey := harness.prefix + "unwind:ai:" + now.In(location).Format("2006-01-02")
	if got := harness.integer(t, integrationGetScript, budgetKey); got != 2 {
		t.Fatalf("shared budget count = %d, want 2", got)
	}
	if ttl := harness.integer(t, integrationTTLScript, budgetKey); ttl <= 0 || ttl > 172800 {
		t.Fatalf("shared budget TTL = %d, want 0 < TTL <= 172800", ttl)
	}
}

func TestIntegrationSharedReplyLimiterDeviceRollback(t *testing.T) {
	harness := newIntegrationHarness(t)
	ctx := integrationContext(t)
	redis := harness.namespaced(harness.newClient(harness.token))
	const (
		device = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
		ip     = "203.0.113.8"
		secret = "integration-rate-limit-secret"
	)
	limiter := httpapi.NewSharedReplyLimiter(redis, 2, 10, secret)

	for attempt := 1; attempt <= 2; attempt++ {
		if err := limiter.Allow(ctx, device, ip); err != nil {
			t.Fatalf("allowed attempt %d: %v", attempt, err)
		}
	}
	for attempt := 3; attempt <= 4; attempt++ {
		requireIntegrationRateLimited(t, limiter.Allow(ctx, device, ip))
	}
	keys := redis.lastKeys(t)
	requireIntegrationLimiterKeys(t, harness, keys, device, ip, secret)
	if got := harness.integer(t, integrationGetScript, keys[0]); got != 2 {
		t.Fatalf("device count after rejected increments = %d, want 2", got)
	}
	if got := harness.integer(t, integrationGetScript, keys[1]); got != 2 {
		t.Fatalf("IP count after device rejection = %d, want 2", got)
	}
}

func TestIntegrationSharedReplyLimiterIPRollback(t *testing.T) {
	harness := newIntegrationHarness(t)
	ctx := integrationContext(t)
	redis := harness.namespaced(harness.newClient(harness.token))
	const (
		device = "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
		ip     = "203.0.113.9"
		secret = "integration-rate-limit-secret"
	)
	limiter := httpapi.NewSharedReplyLimiter(redis, 10, 2, secret)

	for attempt := 1; attempt <= 2; attempt++ {
		if err := limiter.Allow(ctx, device, ip); err != nil {
			t.Fatalf("allowed attempt %d: %v", attempt, err)
		}
	}
	for attempt := 3; attempt <= 4; attempt++ {
		requireIntegrationRateLimited(t, limiter.Allow(ctx, device, ip))
	}
	keys := redis.lastKeys(t)
	requireIntegrationLimiterKeys(t, harness, keys, device, ip, secret)
	if got := harness.integer(t, integrationGetScript, keys[0]); got != 2 {
		t.Fatalf("device count after IP rollback = %d, want 2", got)
	}
	if got := harness.integer(t, integrationGetScript, keys[1]); got != 2 {
		t.Fatalf("IP count after rejected increments = %d, want 2", got)
	}
}

func TestIntegrationSharedDailyBudgetRejectsInvalidToken(t *testing.T) {
	harness := newIntegrationHarness(t)
	ctx := integrationContext(t)
	primaryCalls := 0
	primary := integrationGeneratorFunc(func(context.Context, int, string) (plan.Reply, error) {
		primaryCalls++
		return plan.Reply{Source: "ai"}, nil
	})
	invalidClient := harness.newClient(harness.token + "-invalid")
	budget := reply.NewSharedDailyBudget(primary, harness.namespaced(invalidClient), 1, time.UTC, time.Now)

	if _, err := budget.Generate(ctx, 1, "无效令牌"); !errors.Is(err, reply.ErrBudgetExceeded) {
		t.Fatalf("Generate() error = %v, want ErrBudgetExceeded for invalid token", err)
	}
	if primaryCalls != 0 {
		t.Fatalf("primary calls = %d, want 0", primaryCalls)
	}
}

func TestIntegrationSharedDailyBudgetRejectsNon2xx(t *testing.T) {
	newIntegrationHarness(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = fmt.Fprint(w, `{"error":"unavailable"}`)
	}))
	t.Cleanup(server.Close)
	primaryCalls := 0
	primary := integrationGeneratorFunc(func(context.Context, int, string) (plan.Reply, error) {
		primaryCalls++
		return plan.Reply{Source: "ai"}, nil
	})
	client := New(server.URL, "integration-non2xx-token", server.Client())
	budget := reply.NewSharedDailyBudget(primary, client, 1, time.UTC, time.Now)

	if _, err := budget.Generate(context.Background(), 1, "非成功响应"); !errors.Is(err, reply.ErrBudgetExceeded) {
		t.Fatalf("Generate() error = %v, want ErrBudgetExceeded for non-2xx response", err)
	}
	if primaryCalls != 0 {
		t.Fatalf("primary calls = %d, want 0", primaryCalls)
	}
}
