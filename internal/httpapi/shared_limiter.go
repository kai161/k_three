package httpapi

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net"
	"net/http"
	"strings"
)

const sharedReplyLimiterScript = `
for i = 1, 2 do
  local current = redis.call("INCR", KEYS[i])
  if current == 1 then redis.call("EXPIRE", KEYS[i], ARGV[3]) end
  if current > tonumber(ARGV[i]) then
    for j = 1, i do redis.call("DECR", KEYS[j]) end
    return i
  end
end
return 0`

type evaler interface {
	Eval(ctx context.Context, script string, keys []string, args ...any) (int64, error)
}

// SharedReplyLimiter limits replies across router instances by device and IP.
type SharedReplyLimiter interface {
	Allow(context.Context, string, string) error
}

type sharedReplyLimiter struct {
	redis       evaler
	deviceLimit int
	ipLimit     int
	secret      string
}

func NewSharedReplyLimiter(redis evaler, deviceLimit, ipLimit int, secret string) SharedReplyLimiter {
	return &sharedReplyLimiter{redis: redis, deviceLimit: deviceLimit, ipLimit: ipLimit, secret: secret}
}

func (l *sharedReplyLimiter) Allow(ctx context.Context, deviceID, ip string) error {
	if l.deviceLimit < 1 || l.ipLimit < 1 {
		return errRateLimited
	}
	digest := hmac.New(sha256.New, []byte(l.secret))
	_, _ = digest.Write([]byte(ip))
	keys := []string{
		"unwind:reply:device:" + deviceID,
		"unwind:reply:ip:" + hex.EncodeToString(digest.Sum(nil)),
	}
	result, err := l.redis.Eval(ctx, sharedReplyLimiterScript, keys, l.deviceLimit, l.ipLimit, 86400)
	if err != nil {
		return errLimiterUnavailable
	}
	switch result {
	case 0:
		return nil
	case 1, 2:
		return errRateLimited
	default:
		return errLimiterUnavailable
	}
}

func clientIP(request *http.Request) string {
	forwarded := strings.TrimSpace(strings.Split(request.Header.Get("X-Forwarded-For"), ",")[0])
	if net.ParseIP(forwarded) != nil {
		return forwarded
	}
	remote := strings.TrimSpace(request.RemoteAddr)
	if host, _, err := net.SplitHostPort(remote); err == nil {
		return host
	}
	if strings.HasPrefix(remote, "[") && strings.HasSuffix(remote, "]") {
		return remote[1 : len(remote)-1]
	}
	return remote
}
