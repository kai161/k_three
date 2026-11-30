package reply

import (
	"context"
	"errors"
	"reflect"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"unwind/internal/plan"
)

type evalCall struct {
	script string
	keys   []string
	args   []any
}

type fakeEvaler struct {
	mu     sync.Mutex
	calls  []evalCall
	result int64
	err    error
	eval   func() (int64, error)
}

func (f *fakeEvaler) Eval(_ context.Context, script string, keys []string, args ...any) (int64, error) {
	f.mu.Lock()
	f.calls = append(f.calls, evalCall{
		script: script,
		keys:   append([]string(nil), keys...),
		args:   append([]any(nil), args...),
	})
	eval := f.eval
	result, err := f.result, f.err
	f.mu.Unlock()
	if eval != nil {
		return eval()
	}
	return result, err
}

func (f *fakeEvaler) Calls() []evalCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]evalCall(nil), f.calls...)
}

func TestSharedDailyBudgetReservesBeforePrimary(t *testing.T) {
	location := time.FixedZone("Asia/Shanghai", 8*60*60)
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	order := make([]string, 0, 2)
	redis := &fakeEvaler{eval: func() (int64, error) {
		order = append(order, "eval")
		return 1, nil
	}}
	primary := generatorFunc(func(_ context.Context, day int, text string) (plan.Reply, error) {
		order = append(order, "primary")
		if day != 3 || text != "今天很累" {
			t.Fatalf("primary received day=%d text=%q", day, text)
		}
		return plan.Reply{Message: "今天辛苦了", Action: "喝杯水", Source: "ai"}, nil
	})
	budget := NewSharedDailyBudget(primary, redis, 7, location, func() time.Time { return now })

	got, err := budget.Generate(context.Background(), 3, "今天很累")
	if err != nil {
		t.Fatal(err)
	}
	if got.Source != "ai" {
		t.Fatalf("response = %+v, want primary response", got)
	}
	if want := []string{"eval", "primary"}; !reflect.DeepEqual(order, want) {
		t.Fatalf("call order = %v, want %v", order, want)
	}
	calls := redis.Calls()
	if len(calls) != 1 {
		t.Fatalf("Eval calls = %d, want 1", len(calls))
	}
	const wantScript = `
local current = redis.call("INCR", KEYS[1])
if current == 1 then redis.call("EXPIRE", KEYS[1], ARGV[2]) end
if current > tonumber(ARGV[1]) then
  redis.call("DECR", KEYS[1])
  return 0
end
return 1`
	if calls[0].script != wantScript {
		t.Fatalf("script = %q, want %q", calls[0].script, wantScript)
	}
	if want := []string{"unwind:ai:2026-11-30"}; !reflect.DeepEqual(calls[0].keys, want) {
		t.Fatalf("keys = %v, want %v", calls[0].keys, want)
	}
	if want := []any{7, 172800}; !reflect.DeepEqual(calls[0].args, want) {
		t.Fatalf("args = %#v, want %#v", calls[0].args, want)
	}
}

func TestSharedDailyBudgetFailsClosed(t *testing.T) {
	tests := []struct {
		name   string
		result int64
		err    error
	}{
		{name: "budget exceeded", result: 0},
		{name: "unexpected result", result: 2},
		{name: "Redis error", err: errors.New("Redis unavailable")},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			primaryCalls := 0
			primary := generatorFunc(func(context.Context, int, string) (plan.Reply, error) {
				primaryCalls++
				return plan.Reply{Source: "ai"}, nil
			})
			redis := &fakeEvaler{result: test.result, err: test.err}
			budget := NewSharedDailyBudget(primary, redis, 1, time.UTC, time.Now)

			if _, err := budget.Generate(context.Background(), 1, "普通烦恼"); !errors.Is(err, ErrBudgetExceeded) {
				t.Fatalf("Generate error = %v, want ErrBudgetExceeded", err)
			}
			if primaryCalls != 0 {
				t.Fatalf("primary calls = %d, want 0", primaryCalls)
			}
			if got := len(redis.Calls()); got != 1 {
				t.Fatalf("Eval calls = %d, want 1", got)
			}
		})
	}
}

func TestSharedDailyBudgetRedisFailureUsesSafeFallback(t *testing.T) {
	primaryCalls := 0
	primary := generatorFunc(func(context.Context, int, string) (plan.Reply, error) {
		primaryCalls++
		return plan.Reply{Source: "ai"}, nil
	})
	redis := &fakeEvaler{err: errors.New("Redis unavailable")}
	budget := NewSharedDailyBudget(primary, redis, 1, time.UTC, time.Now)

	got, err := NewSafe(budget).Generate(context.Background(), 1, "普通烦恼")
	if err != nil {
		t.Fatal(err)
	}
	if got.Source != "human" || got.Message == "" || got.Action == "" {
		t.Fatalf("fallback = %+v, want curated human reply", got)
	}
	if primaryCalls != 0 {
		t.Fatalf("primary calls = %d, want 0", primaryCalls)
	}
}

func TestSharedDailyBudgetUsesShanghaiDayAcrossInstances(t *testing.T) {
	location, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 30, 15, 59, 59, 0, time.UTC)
	redis := &fakeEvaler{result: 1}
	primary := generatorFunc(func(context.Context, int, string) (plan.Reply, error) {
		return plan.Reply{Source: "ai"}, nil
	})
	first := NewSharedDailyBudget(primary, redis, 1, location, func() time.Time { return now })
	second := NewSharedDailyBudget(primary, redis, 2, location, func() time.Time { return now })

	if _, err := first.Generate(context.Background(), 1, "第一个实例"); err != nil {
		t.Fatal(err)
	}
	if _, err := second.Generate(context.Background(), 1, "第二个实例"); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Second)
	if _, err := first.Generate(context.Background(), 1, "上海日界后"); err != nil {
		t.Fatal(err)
	}
	calls := redis.Calls()
	if len(calls) != 3 {
		t.Fatalf("Eval calls = %d, want 3", len(calls))
	}
	want := [][]string{
		{"unwind:ai:2026-11-30"},
		{"unwind:ai:2026-11-30"},
		{"unwind:ai:2026-12-01"},
	}
	for i, call := range calls {
		if !reflect.DeepEqual(call.keys, want[i]) {
			t.Errorf("call %d keys = %v, want %v", i+1, call.keys, want[i])
		}
	}
}

func TestSharedDailyBudgetDoesNotRefundPrimaryFailure(t *testing.T) {
	primaryErr := errors.New("model failed")
	primaryCalls := 0
	primary := generatorFunc(func(context.Context, int, string) (plan.Reply, error) {
		primaryCalls++
		return plan.Reply{}, primaryErr
	})
	redis := &fakeEvaler{result: 1}
	budget := NewSharedDailyBudget(primary, redis, 1, time.UTC, time.Now)

	if _, err := budget.Generate(context.Background(), 1, "普通烦恼"); !errors.Is(err, primaryErr) {
		t.Fatalf("Generate error = %v, want primary error", err)
	}
	if primaryCalls != 1 {
		t.Fatalf("primary calls = %d, want 1", primaryCalls)
	}
	if got := len(redis.Calls()); got != 1 {
		t.Fatalf("Eval calls = %d, want 1; reservation must not be refunded", got)
	}
}

func TestSharedDailyBudgetRejectsNonPositiveLimit(t *testing.T) {
	for _, limit := range []int{0, -1} {
		t.Run(strconv.Itoa(limit), func(t *testing.T) {
			primaryCalls := 0
			primary := generatorFunc(func(context.Context, int, string) (plan.Reply, error) {
				primaryCalls++
				return plan.Reply{Source: "ai"}, nil
			})
			redis := &fakeEvaler{result: 1}
			budget := NewSharedDailyBudget(primary, redis, limit, time.UTC, time.Now)

			if _, err := budget.Generate(context.Background(), 1, "普通烦恼"); !errors.Is(err, ErrBudgetExceeded) {
				t.Fatalf("limit %d: Generate error = %v, want ErrBudgetExceeded", limit, err)
			}
			if primaryCalls != 0 {
				t.Fatalf("limit %d: primary calls = %d, want 0", limit, primaryCalls)
			}
			if got := len(redis.Calls()); got != 0 {
				t.Fatalf("limit %d: Eval calls = %d, want 0", limit, got)
			}
		})
	}
}

func TestSharedDailyBudgetConcurrentCallsShareAtomicLimit(t *testing.T) {
	const (
		workers = 32
		limit   = 5
	)
	var reserved atomic.Int64
	redis := &fakeEvaler{eval: func() (int64, error) {
		if reserved.Add(1) <= limit {
			return 1, nil
		}
		return 0, nil
	}}
	var primaryCalls atomic.Int64
	primary := generatorFunc(func(context.Context, int, string) (plan.Reply, error) {
		primaryCalls.Add(1)
		return plan.Reply{Source: "ai"}, nil
	})
	budgets := []*SharedDailyBudget{
		NewSharedDailyBudget(primary, redis, limit, time.UTC, time.Now),
		NewSharedDailyBudget(primary, redis, limit, time.UTC, time.Now),
	}

	start := make(chan struct{})
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			_, err := budgets[i%len(budgets)].Generate(context.Background(), 1, "普通烦恼")
			if err != nil && !errors.Is(err, ErrBudgetExceeded) {
				errs <- err
				return
			}
			errs <- nil
		}(i)
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Errorf("Generate returned unexpected error: %v", err)
		}
	}
	if got := primaryCalls.Load(); got != limit {
		t.Fatalf("primary calls = %d, want %d", got, limit)
	}
	if got := reserved.Load(); got != workers {
		t.Fatalf("reservations = %d, want %d", got, workers)
	}
	if got := len(redis.Calls()); got != workers {
		t.Fatalf("Eval calls = %d, want %d", got, workers)
	}
}
