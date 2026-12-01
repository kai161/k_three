# 晚安计划 · 免费公测版

一个七天晚间情绪收尾 H5：记录一件消耗自己的事，获得简短回应，通过揉掉或封存完成仪式，并在七天后查看非诊断性的回顾。公测期间七天全部免费，无需激活码。

## 本地启动

需要 Go 1.26、Node.js 和运行中的 PostgreSQL。

```bash
createdb unwind
createdb unwind_test
npm install
PUBLIC_BETA=true PUBLIC_DAILY_REPLY_LIMIT=20 make run
```

打开 `http://localhost:8080`。未配置模型时使用明确标识的人工晚安卡片。生产环境建议使用默认的每日 3 次设备限额，20 次仅用于本地完整流程测试。

## 环境变量

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `DATABASE_URL` | `postgresql:///unwind?host=/tmp` | PostgreSQL 连接 |
| `PORT` | `8080` | HTTP 监听端口 |
| `PUBLIC_BETA` | `true` | 开启后七天免费；设为 `false` 恢复旧付费权益逻辑 |
| `PUBLIC_DAILY_REPLY_LIMIT` | `3` | 单设备每 24 小时回应次数；共享模式下跨实例生效 |
| `PUBLIC_DAILY_IP_REPLY_LIMIT` | `20` | 共享模式下单 IP 每 24 小时回应次数 |
| `UPSTASH_REDIS_REST_URL` | 空 | Upstash Redis REST 地址；与下一项成组配置，优先于 Vercel `KV_*` 组 |
| `UPSTASH_REDIS_REST_TOKEN` | 空 | Upstash Redis REST 写令牌，不得暴露给前端 |
| `KV_REST_API_URL` | 空 | Vercel Upstash 集成自动注入的 REST 地址；未配置 `UPSTASH_*` 组时可直接使用 |
| `KV_REST_API_TOKEN` | 空 | Vercel Upstash 集成自动注入的 REST 写令牌，与上一项成组配置 |
| `RATE_LIMIT_SECRET` | 空 | IP 限流键的 HMAC 密钥，不得暴露给前端 |
| `REQUIRE_SHARED_LIMITS` | `false` | 生产必须设为 `true`；强制模式或部分配置下，Redis URL、令牌和 HMAC 密钥缺一不可 |
| `AI_DAILY_LIMIT` | `100` | 共享模式为全站每日模型调用硬预算；本地模式为单进程预算，耗尽后使用人工文案 |
| `COOKIE_SECURE` | `false` | HTTPS 线上环境必须设为 `true` |
| `AI_BASE_URL` | `https://api.openai.com/v1` | OpenAI 兼容服务根地址 |
| `AI_API_KEY` | 空 | 模型密钥；未配置时使用人工文案 |
| `AI_MODEL` | `gpt-4o-mini` | 模型名称 |
| `ACTIVATION_CODES` | `UNWIND-DEMO` | 仅旧付费模式使用，公测无需配置 |

## 线上发布检查

1. 执行 `go build -o unwind ./cmd/server`，仅需部署二进制；静态资源已嵌入其中，服务启动时自动执行幂等迁移。
2. 在 Vercel Marketplace 创建 Upstash Redis 数据库并关联项目。集成自动注入的 `KV_REST_API_URL` 和 `KV_REST_API_TOKEN` 可直接用于 Production，无需重命名为 `UPSTASH_*`；如同时配置两组，`UPSTASH_REDIS_REST_URL` 和 `UPSTASH_REDIS_REST_TOKEN` 优先。另生成独立的 `RATE_LIMIT_SECRET`，不要复用模型密钥或 Redis 令牌。`KV_REST_API_READ_ONLY_TOKEN` 是只读令牌，不能执行共享脚本所需的 `INCR`/`DECR` 写操作；`REDIS_URL` 和 `KV_URL` 不是 REST 地址且协议不同，本客户端不会读取这三个变量。
3. 生产必须配置 `REQUIRE_SHARED_LIMITS=true`，同时配置 `DATABASE_URL`、`PUBLIC_BETA=true`、`COOKIE_SECURE=true` 和模型密钥。即使不启用 AI，强制模式仍要求完整的 Redis 与 HMAC 密钥配置，避免 API 限流退回单进程内存。
4. 初始建议 `PUBLIC_DAILY_REPLY_LIMIT=3`、`PUBLIC_DAILY_IP_REPLY_LIMIT=20`、`AI_DAILY_LIMIT=20`，再根据真实流量和模型成本调整。
5. 使用 HTTPS 和同源反向代理，将 `/healthz` 作为健康检查；不要把 Redis URL 凭据、令牌、HMAC 密钥、模型密钥或数据库连接串暴露给前端或写入日志。
6. 可在 Vercel 项目安全防护中按需开启 Attack Challenge Mode，并持续观察异常流量、限流响应和模型费用。匿名设备与 IP 限流不是强身份验证，仍须保留全站模型硬预算。

共享模式下，`AI_DAILY_LIMIT` 按 Asia/Shanghai 自然日计算，是所有实例共同消耗的全站硬预算，重启不会重置。本地模式只在 `REQUIRE_SHARED_LIMITS=false` 且两组 Redis REST URL、令牌和 HMAC 密钥全部未配置时启用；模型预算和设备限额均为单进程内存计数，重启会重置，多实例各自计数。部分配置或跨组混配缺项会直接导致启动错误，不会静默退回无共享保护模式。

服务启动时会对已配置的 Upstash 执行 Ping，失败即终止启动。运行中 Redis 异常时，共享模型预算失败关闭，模型调用被阻断并回退到人工文案；共享回应限流返回服务不可用，不会退回内存限流。

## 异常与应急

- 模型 key 泄露或费用异常时，立即在模型提供方撤销 key，并在 Vercel 删除 `AI_API_KEY` 后重新部署；未配置模型时所有普通回应使用人工文案，高风险安全顺序不变。
- Redis 异常时优先修复 Redis 或暂停公测流量，不要通过关闭 `REQUIRE_SHARED_LIMITS` 或删除部分配置绕过启动门禁。人工文案可作为模型不可用时的兜底，但不能替代共享 API 限流。

## 验证

```bash
make test
make coverage
npx playwright install chromium
npm run test:e2e
make smoke
```

`npm run test:e2e` 和 `make smoke` 需要服务以 `PUBLIC_BETA=true PUBLIC_DAILY_REPLY_LIMIT=20` 启动。覆盖率命令使用 `TEST_DATABASE_URL`，默认连接本机 `unwind_test`。

### 真实 Upstash 契约测试

仅在独立的测试 Upstash Redis 上运行，并同时提供以下三个环境变量：

```bash
UPSTASH_REDIS_REST_URL='<测试地址>' \
UPSTASH_REDIS_REST_TOKEN='<测试令牌>' \
UPSTASH_TEST_PREFIX='unwind-test:<随机值>:' \
go test ./internal/upstash -run Integration -count=1 -v
```

测试会在所给前缀后追加每次运行独立的随机命名空间，只清理本次实际使用的 key，并在结束时通过 Lua `DEL` 删除；不要指向正式数据或正式计数 key。任一变量缺失或使用 `go test -short` 时测试会明确 `SKIP`。无凭据下的 `SKIP` 只表示未执行，不代表真实 Upstash Lua 契约已经验证通过。

## 隐私与安全

原始倾诉只用于当次模型请求，不写入数据库。数据库保存匿名设备摘要、情绪标签、仪式、完成时间，以及用户主动提交的第 2/7 天反馈。检测到自伤等高风险内容时不调用模型，而返回现实求助建议。本产品不提供心理诊断或治疗。
