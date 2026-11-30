package reply

import (
	"context"
	"time"

	"unwind/internal/plan"
)

const sharedBudgetScript = `
local current = redis.call("INCR", KEYS[1])
if current == 1 then redis.call("EXPIRE", KEYS[1], ARGV[2]) end
if current > tonumber(ARGV[1]) then
  redis.call("DECR", KEYS[1])
  return 0
end
return 1`

type evaler interface {
	Eval(ctx context.Context, script string, keys []string, args ...any) (int64, error)
}

// SharedDailyBudget reserves model calls from a shared daily limit before generation.
type SharedDailyBudget struct {
	primary  plan.Generator
	redis    evaler
	limit    int
	location *time.Location
	now      func() time.Time
}

func NewSharedDailyBudget(primary plan.Generator, redis evaler, limit int, location *time.Location, now func() time.Time) *SharedDailyBudget {
	return &SharedDailyBudget{primary: primary, redis: redis, limit: limit, location: location, now: now}
}

func (b *SharedDailyBudget) Generate(ctx context.Context, day int, text string) (plan.Reply, error) {
	if b.limit < 1 {
		return plan.Reply{}, ErrBudgetExceeded
	}
	today := b.now().In(b.location).Format("2006-01-02")
	allowed, err := b.redis.Eval(ctx, sharedBudgetScript, []string{"unwind:ai:" + today}, b.limit, 172800)
	if err != nil || allowed != 1 {
		return plan.Reply{}, ErrBudgetExceeded
	}
	return b.primary.Generate(ctx, day, text)
}
