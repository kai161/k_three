# 公测共享防刷与模型预算实现计划

> **致 Claude：** 必须使用子技能 dev-executing-plans 逐任务执行此计划。

**目标：** 用 Upstash Redis 实现跨 Vercel 实例的 IP/设备回应限流和全站模型每日硬预算，超额或 Redis 故障时停止模型调用。

**架构：** 通过标准库实现 Upstash REST `EVAL`/`PING` 客户端，以短 Lua 脚本原子完成计数、限额检查和过期设置。HTTP 层增加共享 IP/设备限流，模型生成器外增加共享预算装饰器；本地未开启强制共享保护时保留现有内存实现。

**技术栈：** Go 1.26、`net/http`、`encoding/json`、Upstash Redis REST/Lua、现有 PostgreSQL/Neon、Go 测试与 Playwright。

---

## 契约与边界

- 设计依据：`docs/plans/2026-11-30-shared-abuse-protection-design.md`。
- 不修改原始倾诉的隐私约定，不把倾诉文本或原始 IP 写入 Redis。
- `PUBLIC_DAILY_REPLY_LIMIT=3` 为单设备 24 小时限额；新增 `PUBLIC_DAILY_IP_REPLY_LIMIT=20`。
- `AI_DAILY_LIMIT` 在共享模式下是全站自然日预算，按 Asia/Shanghai 分日；模型失败后不退款预留额度。
- `REQUIRE_SHARED_LIMITS=true` 时，缺少 Redis 配置、密钥或启动连通检查失败必须终止启动。
- 高风险内容在共享模型预算之前分流，不消耗模型预算。
- 不在产品内嵌验证码；攻击时由管理员开启 Vercel Attack Challenge Mode。

### 任务 1：Upstash REST 客户端

**文件：**
- 创建：`internal/upstash/client.go`
- 测试：`internal/upstash/client_test.go`

**步骤 1：编写失败的客户端测试**

使用 `httptest.Server` 验证：

- 请求方法为 POST，路径保留 Upstash 根地址，Bearer token 正确。
- `Eval(ctx, script, keys, args...)` 发送 JSON 数组：`["EVAL", script, len(keys), key..., arg...]`。
- `{"result":1}` 和 `{"result":"1"}` 都解析为 `int64(1)`。
- 非 2xx、`{"error":"denied"}`、非法 JSON、非整数 result 都返回错误。
- `Ping` 发送 `["PING"]` 并接受 `{"result":"PONG"}`。
- 客户端超时或服务端不可达时返回错误，不在错误文本中包含 token。

核心断言示例：

```go
func TestClientEval(t *testing.T) {
    server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        if r.Header.Get("Authorization") != "Bearer secret" {
            t.Error("missing bearer token")
        }
        body, _ := io.ReadAll(r.Body)
        var command []any
        if err := json.Unmarshal(body, &command); err != nil {
            t.Fatal(err)
        }
        if command[0] != "EVAL" || command[2] != float64(1) || command[3] != "key" {
            t.Fatalf("unexpected command: %#v", command)
        }
        _ = json.NewEncoder(w).Encode(map[string]any{"result": 1})
    }))
    defer server.Close()

    client := New(server.URL, "secret", server.Client())
    got, err := client.Eval(context.Background(), "return 1", []string{"key"})
    if err != nil || got != 1 {
        t.Fatalf("Eval() = %d, %v", got, err)
    }
}
```

**步骤 2：运行测试确认失败**

运行：`go test ./internal/upstash`
预期：FAIL，目录或 `New` 尚不存在。

**步骤 3：实现最小客户端**

```go
type Client struct {
    baseURL string
    token   string
    http    *http.Client
}

func New(baseURL, token string, client *http.Client) *Client {
    if client == nil {
        client = &http.Client{Timeout: 5 * time.Second}
    }
    return &Client{baseURL: strings.TrimRight(baseURL, "/"), token: token, http: client}
}

func (c *Client) Eval(ctx context.Context, script string, keys []string, args ...any) (int64, error) {
    command := []any{"EVAL", script, len(keys)}
    for _, key := range keys {
        command = append(command, key)
    }
    command = append(command, args...)
    result, err := c.do(ctx, command)
    if err != nil {
        return 0, err
    }
    var number json.Number
    if err := json.Unmarshal(result, &number); err == nil {
        return number.Int64()
    }
    var text string
    if err := json.Unmarshal(result, &text); err != nil {
        return 0, errors.New("upstash returned an invalid integer")
    }
    value, err := strconv.ParseInt(text, 10, 64)
    if err != nil {
        return 0, errors.New("upstash returned an invalid integer")
    }
    return value, nil
}
```

`do` 必须限制响应体大小、检查 HTTP 状态和 Upstash `error` 字段，并返回不含 token 的稳定错误。`Ping` 复用 `do`。

**步骤 4：运行测试确认通过**

运行：`go test ./internal/upstash`
预期：PASS。

**步骤 5：提交代码**

```bash
git add internal/upstash/client.go internal/upstash/client_test.go
git commit -m "feat: 添加 Upstash REST 客户端"
```

### 任务 2：全站共享模型预算

**文件：**
- 创建：`internal/reply/shared_budget.go`
- 测试：`internal/reply/shared_budget_test.go`
- 修改：`internal/reply/budget.go`

**步骤 1：编写失败的预算测试**

定义测试 fake，记录 script、keys、args，并可返回 0、1 或错误。覆盖：

- 允许时先预留额度，再调用 primary。
- 超额返回 `ErrBudgetExceeded`，primary 调用次数不增加。
- Redis 错误返回 `ErrBudgetExceeded` 或可由 `errors.Is` 识别的共享存储错误，primary 不调用。
- key 使用 Asia/Shanghai 的 `unwind:ai:YYYY-MM-DD`，不同实例使用同一 key。
- primary 失败时计数预留不退还，即只调用一次 Eval，无补偿命令。

```go
type evalFunc func(context.Context, string, []string, ...any) (int64, error)

func (f evalFunc) Eval(ctx context.Context, script string, keys []string, args ...any) (int64, error) {
    return f(ctx, script, keys, args...)
}
```

预算接口只依赖小型 `evaler` 接口，不暴露 HTTP 细节。

**步骤 2：运行测试确认失败**

运行：`go test ./internal/reply -run Shared`
预期：FAIL，共享预算类型未定义。

**步骤 3：实现原子预算**

```go
const sharedBudgetScript = `
local current = redis.call("INCR", KEYS[1])
if current == 1 then redis.call("EXPIRE", KEYS[1], ARGV[2]) end
if current > tonumber(ARGV[1]) then
  redis.call("DECR", KEYS[1])
  return 0
end
return 1`

func (b *SharedDailyBudget) Generate(ctx context.Context, day int, text string) (plan.Reply, error) {
    today := b.now().In(b.location).Format("2006-01-02")
    allowed, err := b.redis.Eval(ctx, sharedBudgetScript, []string{"unwind:ai:" + today}, b.limit, 172800)
    if err != nil || allowed != 1 {
        return plan.Reply{}, ErrBudgetExceeded
    }
    return b.primary.Generate(ctx, day, text)
}
```

构造函数接收 primary、evaler、limit、location 和可注入时钟；limit 小于 1 时直接视为预算耗尽。不要修改现有人工卡片兜底逻辑。

**步骤 4：运行测试确认通过**

运行：`go test ./internal/reply`
预期：PASS，现有 `DailyBudget` 测试保持通过。

**步骤 5：提交代码**

```bash
git add internal/reply/shared_budget.go internal/reply/shared_budget_test.go internal/reply/budget.go
git commit -m "feat: 添加全站共享模型每日预算"
```

### 任务 3：IP 与设备共享限流

**文件：**
- 创建：`internal/httpapi/shared_limiter.go`
- 测试：`internal/httpapi/shared_limiter_test.go`
- 修改：`internal/httpapi/router.go`
- 修改：`internal/httpapi/router_test.go`
- 修改：`internal/httpapi/handler.go`

**步骤 1：编写失败的限流测试**

覆盖：

- 同一 device 和 IP 的两个 key 都传给 Lua，deviceLimit=3、ipLimit=20、TTL=86400。
- IP 经 `RATE_LIMIT_SECRET` HMAC-SHA256 后进入 key，key 不含原 IP。
- Lua 返回 0 表示允许，1 表示设备超限，2 表示 IP 超限，都映射为 `errRateLimited`。
- Redis 错误映射为 `errLimiterUnavailable`。
- `X-Forwarded-For: 203.0.113.8, 10.0.0.1` 取第一个地址；本地无该头时从 `RemoteAddr` 取 IP。
- 两个 Router 实例注入同一 fake 时共享相同 key 契约，不再依赖各自内存 Map。
- 共享限流失败时不会调用生成器，429 与 503 响应文案准确。

Lua 契约：

```lua
for i = 1, 2 do
  local current = redis.call("INCR", KEYS[i])
  if current == 1 then redis.call("EXPIRE", KEYS[i], ARGV[3]) end
  if current > tonumber(ARGV[i]) then
    for j = 1, i do redis.call("DECR", KEYS[j]) end
    return i
  end
end
return 0
```

**步骤 2：运行测试确认失败**

运行：`go test ./internal/httpapi -run 'Shared|ClientIP'`
预期：FAIL，共享限流器及 IP 解析未定义。

**步骤 3：实现共享限流与 Router 注入**

在 `Config` 增加：

```go
type SharedReplyLimiter interface {
    Allow(context.Context, string, string) error
}

type Config struct {
    PublicBeta      bool
    DailyReplyLimit int
    SharedLimiter   SharedReplyLimiter
}
```

`handleReply` 在现有每日内存限流位置优先执行：

```go
if r.sharedLimiter != nil {
    if err := r.sharedLimiter.Allow(request.Context(), deviceID(request), clientIP(request)); err != nil {
        writeError(w, err)
        return
    }
} else if r.dailyLimiter != nil && !r.dailyLimiter.Allow(deviceID(request)) {
    writeError(w, errRateLimited)
    return
}
```

保留每分钟突发限制。`errorStatus` 将 `errLimiterUnavailable` 映射为 503；429 文案改为“回应次数已达到上限，请稍后再试。”，503 文案为“服务暂时不可用，请稍后重试。”。

**步骤 4：运行测试确认通过**

运行：`go test ./internal/httpapi`
预期：PASS，原有公测路由测试不回归。

**步骤 5：提交代码**

```bash
git add internal/httpapi/shared_limiter.go internal/httpapi/shared_limiter_test.go internal/httpapi/router.go internal/httpapi/router_test.go internal/httpapi/handler.go
git commit -m "feat: 添加 IP 与设备共享回应限流"
```

### 任务 4：生产装配、启动门禁与文档

**文件：**
- 修改：`cmd/server/main.go`
- 修改：`cmd/server/main_test.go`
- 修改：`README.md`
- 修改：`scripts/smoke.sh`

**步骤 1：编写失败的配置测试**

提取可单测的共享配置读取函数，覆盖：

- `REQUIRE_SHARED_LIMITS=false` 且未配置 Redis 时返回 nil 客户端，本地行为不变。
- 开关为 true 时，缺少 URL、token 或 `RATE_LIMIT_SECRET` 任一值都返回明确错误。
- Redis 完整配置时返回客户端，并使用共享预算和共享限流。
- `PUBLIC_DAILY_IP_REPLY_LIMIT` 默认 20，非法整数返回错误。

**步骤 2：运行测试确认失败**

运行：`go test ./cmd/server`
预期：FAIL，共享配置读取函数未定义。

**步骤 3：实现生产装配**

- 创建 Upstash 客户端后执行 `Ping`，强制模式下 Ping 失败终止启动。
- AI 存在且共享客户端存在时使用 `NewSharedDailyBudget`，否则保留 `NewDailyBudget`。
- 将共享限流器注入 `httpapi.Config`。
- 强制模式无论是否配置 AI，都要求 Redis 和 `RATE_LIMIT_SECRET` 完整，避免 API 限流退回内存。
- 不在日志中输出 URL 用户信息、token、HMAC 密钥或数据库连接串。

README 增加 Upstash 创建、Vercel 环境变量、Attack Challenge Mode 和应急说明，并明确共享/本地两种 `AI_DAILY_LIMIT` 语义。

**步骤 4：运行测试与本地回归**

运行：

```bash
TEST_DATABASE_URL='postgresql:///unwind_test?host=/tmp' go test ./...
go vet ./...
go build ./...
npm test
```

预期：全部 PASS；本地无 Redis 的现有测试和开发启动不受影响。

**步骤 5：提交代码**

```bash
git add cmd/server/main.go cmd/server/main_test.go README.md scripts/smoke.sh
git commit -m "feat: 启用生产共享防刷启动门禁"
```

### 任务 5：真实 Upstash 契约与端到端验证

**文件：**
- 创建：`internal/upstash/integration_test.go`
- 修改：`e2e/product-flow.spec.mjs`（仅在需要覆盖 429/503 页面行为时）
- 修改：`README.md`

**步骤 1：编写真实 Upstash 集成测试**

仅当 `UPSTASH_REDIS_REST_URL`、`UPSTASH_REDIS_REST_TOKEN` 和 `UPSTASH_TEST_PREFIX` 同时存在时运行，否则 `t.Skip`。使用随机测试前缀，不操作正式计数 key，结束时通过 Lua `DEL` 清理。

验证：

- 两个客户端实例使用相同预算 key，limit=2 时第三次预留失败。
- 新 key 首次写入具有 TTL。
- 设备或 IP 超限时脚本回滚本次增量，后续不会持续穿透。
- 无效 token 和非 2xx 均返回错误，模型 fake 不被调用。

**步骤 2：先运行无凭据测试**

运行：`go test ./internal/upstash -run Integration -v`
预期：SKIP，并明确缺少真实测试凭据，不能宣称 Lua 已在线验证。

**步骤 3：配置测试 Upstash 后执行真实契约**

运行：

```bash
UPSTASH_REDIS_REST_URL='<测试地址>' \
UPSTASH_REDIS_REST_TOKEN='<测试令牌>' \
UPSTASH_TEST_PREFIX='unwind-test:<随机值>:' \
go test ./internal/upstash -run Integration -v
```

预期：PASS；若用户尚未提供凭据，保留为明确待办，不绕过。

**步骤 4：执行完整本地回归**

使用无 `web/` 子目录的独立临时目录启动真实二进制，并设置 `PUBLIC_DAILY_REPLY_LIMIT=20`：

```bash
make smoke
npm run test:e2e
make coverage
```

预期：七天 HTTP 冒烟和 2 条 Playwright 测试通过，总覆盖率不低于 70%。

**步骤 5：提交代码**

```bash
git add internal/upstash/integration_test.go e2e/product-flow.spec.mjs README.md
git commit -m "test: 添加 Upstash 共享限流契约验证"
```

### 任务 6：Vercel 配置与线上验收

**步骤 1：创建和配置资源**

- 在 Vercel Storage/Marketplace 创建 Upstash Redis，区域尽量靠近函数区域。
- 设置 `UPSTASH_REDIS_REST_URL`、`UPSTASH_REDIS_REST_TOKEN`、独立随机 `RATE_LIMIT_SECRET`。
- 设置 `REQUIRE_SHARED_LIMITS=true`、`PUBLIC_DAILY_IP_REPLY_LIMIT=20`、`AI_DAILY_LIMIT=20`。
- 在模型平台确认独立公测 key、速率限制和费用告警。

**步骤 2：部署后验证**

- `/healthz` 和首页正常。
- 用人工兜底或低模型额度完成第一天真实流程。
- 在独立测试 key 上验证两个函数实例共享预算，不删除正式计数来伪造通过。
- 验证 Redis 故障时不再调用模型，IP/设备超限返回正确提示。
- 检查 Vercel 与 Upstash 日志不含 token、原始 IP 或原始倾诉。

**步骤 3：记录结果并决定公测范围**

只有真实 Upstash 契约、生产配置和模型预算行为均验证后，才将“全站模型硬预算”标记为完成。异常攻击时临时开启 Attack Challenge Mode；平时关闭。

**步骤 4：最终提交与推送**

提交剩余文档或测试调整，经用户确认 commit message 后推送 `main`。推送成功不等于线上验证通过，必须分别报告部署状态和真实请求结果。
