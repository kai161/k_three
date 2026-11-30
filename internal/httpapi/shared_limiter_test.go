package httpapi

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

type sharedEvalCall struct {
	script string
	keys   []string
	args   []any
}

type sharedEvaler struct {
	calls  []sharedEvalCall
	result int64
	err    error
}

func (f *sharedEvaler) Eval(_ context.Context, script string, keys []string, args ...any) (int64, error) {
	f.calls = append(f.calls, sharedEvalCall{
		script: script,
		keys:   append([]string(nil), keys...),
		args:   append([]any(nil), args...),
	})
	return f.result, f.err
}

func TestSharedReplyLimiterEvalContract(t *testing.T) {
	redis := &sharedEvaler{}
	limiter := NewSharedReplyLimiter(redis, 3, 20, "rate-limit-secret")
	const (
		device = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
		ip     = "203.0.113.8"
	)

	if err := limiter.Allow(context.Background(), device, ip); err != nil {
		t.Fatal(err)
	}
	if len(redis.calls) != 1 {
		t.Fatalf("Eval calls = %d, want 1", len(redis.calls))
	}
	call := redis.calls[0]
	const wantScript = `
for i = 1, 2 do
  local current = redis.call("INCR", KEYS[i])
  if current == 1 then redis.call("EXPIRE", KEYS[i], ARGV[3]) end
  if current > tonumber(ARGV[i]) then
    for j = 1, i do redis.call("DECR", KEYS[j]) end
    return i
  end
end
return 0`
	if call.script != wantScript {
		t.Fatalf("script = %q, want %q", call.script, wantScript)
	}
	digest := hmac.New(sha256.New, []byte("rate-limit-secret"))
	_, _ = digest.Write([]byte(ip))
	wantKeys := []string{
		"unwind:reply:device:" + device,
		"unwind:reply:ip:" + hex.EncodeToString(digest.Sum(nil)),
	}
	if !reflect.DeepEqual(call.keys, wantKeys) {
		t.Fatalf("keys = %v, want %v", call.keys, wantKeys)
	}
	for _, key := range call.keys {
		if strings.Contains(key, ip) {
			t.Fatalf("key contains raw IP: %q", key)
		}
	}
	if want := []any{3, 20, 86400}; !reflect.DeepEqual(call.args, want) {
		t.Fatalf("args = %#v, want %#v", call.args, want)
	}
}

func TestSharedReplyLimiterResultMapping(t *testing.T) {
	tests := []struct {
		name    string
		result  int64
		evalErr error
		want    error
	}{
		{name: "allowed", result: 0},
		{name: "device limited", result: 1, want: errRateLimited},
		{name: "IP limited", result: 2, want: errRateLimited},
		{name: "unexpected result", result: 3, want: errLimiterUnavailable},
		{name: "negative result", result: -1, want: errLimiterUnavailable},
		{name: "Redis error", evalErr: errors.New("Redis unavailable"), want: errLimiterUnavailable},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			redis := &sharedEvaler{result: test.result, err: test.evalErr}
			limiter := NewSharedReplyLimiter(redis, 3, 20, "secret")
			err := limiter.Allow(context.Background(), "device-digest", "203.0.113.8")
			if !errors.Is(err, test.want) {
				t.Fatalf("Allow error = %v, want %v", err, test.want)
			}
		})
	}
}

func TestSharedReplyLimiterRejectsNonPositiveLimits(t *testing.T) {
	tests := []struct {
		name        string
		deviceLimit int
		ipLimit     int
	}{
		{name: "zero device limit", deviceLimit: 0, ipLimit: 20},
		{name: "negative device limit", deviceLimit: -1, ipLimit: 20},
		{name: "zero IP limit", deviceLimit: 3, ipLimit: 0},
		{name: "negative IP limit", deviceLimit: 3, ipLimit: -1},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			redis := &sharedEvaler{}
			limiter := NewSharedReplyLimiter(redis, test.deviceLimit, test.ipLimit, "secret")
			if err := limiter.Allow(context.Background(), "device-digest", "203.0.113.8"); !errors.Is(err, errRateLimited) {
				t.Fatalf("Allow error = %v, want errRateLimited", err)
			}
			if len(redis.calls) != 0 {
				t.Fatalf("Eval calls = %d, want 0", len(redis.calls))
			}
		})
	}
}

func TestClientIP(t *testing.T) {
	tests := []struct {
		name       string
		forwarded  string
		remoteAddr string
		want       string
	}{
		{name: "first forwarded address", forwarded: " 203.0.113.8 , 10.0.0.1", remoteAddr: "192.0.2.1:1234", want: "203.0.113.8"},
		{name: "forwarded IPv6", forwarded: "2001:db8::1, 10.0.0.1", remoteAddr: "192.0.2.1:1234", want: "2001:db8::1"},
		{name: "missing forwarded address", remoteAddr: "192.0.2.1:1234", want: "192.0.2.1"},
		{name: "invalid forwarded address", forwarded: "not-an-ip, 10.0.0.1", remoteAddr: "192.0.2.1:1234", want: "192.0.2.1"},
		{name: "empty first forwarded address", forwarded: " , 10.0.0.1", remoteAddr: "192.0.2.1:1234", want: "192.0.2.1"},
		{name: "remote address without port", remoteAddr: "198.51.100.4", want: "198.51.100.4"},
		{name: "remote IPv6 with port", remoteAddr: "[2001:db8::2]:1234", want: "2001:db8::2"},
		{name: "remote IPv6 without port", remoteAddr: "2001:db8::2", want: "2001:db8::2"},
		{name: "bracketed remote IPv6 without port", remoteAddr: "[2001:db8::2]", want: "2001:db8::2"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest("POST", "/api/replies", nil)
			request.RemoteAddr = test.remoteAddr
			if test.forwarded != "" {
				request.Header.Set("X-Forwarded-For", test.forwarded)
			}
			if got := clientIP(request); got != test.want {
				t.Fatalf("clientIP() = %q, want %q", got, test.want)
			}
		})
	}
}
