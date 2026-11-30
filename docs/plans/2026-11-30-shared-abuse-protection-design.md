# 公测共享防刷与模型预算设计

## 背景

当前匿名设备与模型每日预算都保存在单进程内存中。Vercel 多实例、实例重启以及清除 Cookie 都能绕过这些计数，不能把 `AI_DAILY_LIMIT` 当作全站模型费用硬上限。

## 目标

- 全站每日模型调用预算跨实例共享，超额后不再调用模型。
- 同时使用 IP 与设备维度限制回应请求，降低更换 Cookie 后的滥用。
- Redis 故障时模型调用失败关闭，产品回退到人工晚安卡片或明确的暂不可用提示。
- 正常用户不被人机验证码打断；攻击发生时使用 Vercel Attack Challenge Mode。
- 本地开发保留内存实现，不强制依赖外部 Redis。

## 方案选择

采用 Upstash Redis REST API 与原子 Lua 脚本。Neon PostgreSQL 虽能减少一套基础设施，但高频计数写入会增加数据库负载和请求延迟；仅使用 Vercel Firewall 又无法提供精确的全站模型预算。Firewall 作为 Redis 之外的补充防线，不替代应用预算。

## 组件与数据流

### 共享限流存储

新增一个不引入第三方 Go 运行时依赖的 Upstash REST 客户端，使用 `UPSTASH_REDIS_REST_URL` 和 `UPSTASH_REDIS_REST_TOKEN` 认证。计数通过 `EVAL` 执行短 Lua 脚本，在同一原子操作中完成检查、递增和首次过期时间设置，避免多实例下的先读后写竞态。

Redis key 只包含匿名设备摘要和带密钥的 IP HMAC，不保存原始 IP。`RATE_LIMIT_SECRET` 用于 IP HMAC，生产环境必须配置独立随机值，不复用模型或数据库凭据。

### 回应请求限流

`POST /api/replies` 在调用业务服务前执行共享限流：

- 单设备每 24 小时最多 3 次，沿用 `PUBLIC_DAILY_REPLY_LIMIT`。
- 单 IP 每 24 小时最多 20 次，新增 `PUBLIC_DAILY_IP_REPLY_LIMIT`。
- 保留现有单设备每分钟 10 次的本地突发限制。
- IP 优先取 Vercel 覆盖写入的 `X-Forwarded-For` 首个地址，本地开发回退到 `RemoteAddr`。
- 超过限额返回 HTTP 429，文案不再固定暗示“一分钟后”。
- 共享存储调用失败返回 HTTP 503，不进入模型调用链。

### 全站模型预算

模型生成器外增加共享预算装饰器，高风险内容仍在进入该装饰器之前分流，因此不消耗模型预算。

- `AI_DAILY_LIMIT` 表示全站每个自然日的模型调用硬上限，初始生产配置建议 20，稳定后再提高。
- 自然日按 Asia/Shanghai 计算，每日 key 设置合理过期时间。
- 调用模型前原子预留一次额度；模型请求失败不退还，因为上游可能已经产生费用，采取成本保守策略。
- 超额或 Redis 故障都返回预算错误，由现有人工晚安卡片兜底，不再调用模型。
- 多实例与实例重启不影响已经消耗的计数。

### 启动约束

生产配置 `REQUIRE_SHARED_LIMITS=true` 时：

- 必须完整配置 Upstash REST 地址、令牌和 `RATE_LIMIT_SECRET`，否则服务启动失败。
- 启动时执行 Redis 连通性检查，错误配置不会以内存限流降级上线。

本地未开启该开关时继续使用当前内存限流和内存预算，保持现有开发及测试方式。

### 人机验证

不在 H5 内嵌入图片验证码。发现异常攻击时，由管理员在 Vercel 控制台临时开启 Attack Challenge Mode；正常公测期间保持关闭。该功能用于挑战浏览器流量，不能替代应用层的全站模型硬预算。

## 配置

新增环境变量：

- `UPSTASH_REDIS_REST_URL`
- `UPSTASH_REDIS_REST_TOKEN`
- `RATE_LIMIT_SECRET`
- `REQUIRE_SHARED_LIMITS`
- `PUBLIC_DAILY_IP_REPLY_LIMIT`，默认 20

`AI_DAILY_LIMIT` 在启用共享存储后表示全站预算，未启用时仍保留单进程含义。部署文档必须明确两种模式的差别。

## 错误处理与隐私

- Redis 超时、非 2xx、错误响应及非法响应都按共享存储不可用处理，不记录令牌。
- 原始倾诉仍不写入数据库或 Redis；Redis 仅保存计数 key。
- 不记录原始 IP，设备仍只保存现有匿名摘要。
- 模型预算失败继续使用人工卡片；请求限流失败向用户显示明确的频率或暂不可用提示。

## 验证

- 先写失败测试，覆盖 Upstash 命令、认证、响应解析、超时和错误路径。
- 覆盖设备超限、IP 超限、更换 Cookie、全站预算超额、Redis 故障失败关闭以及并发原子计数契约。
- 运行 Go 全量测试、`go vet`、构建、前端测试、HTTP 冒烟和 Playwright 回归，保持总覆盖率不低于 70%。
- 使用测试 Upstash 实例验证真实 REST/Lua 行为，再进行 Vercel Preview 或生产小流量验收。
- 验收全站预算时采用独立低额度测试值，避免消耗正式模型额度；不通过清除生产计数伪造成功。

## 上线与应急

1. 创建与 Vercel 函数相近区域的 Upstash Redis。
2. 配置 Preview/Production 环境变量并开启 `REQUIRE_SHARED_LIMITS=true`。
3. 初始设置 `AI_DAILY_LIMIT=20`，确认模型平台也配置了独立公测密钥、速率限制和费用告警。
4. 验证共享计数、超额人工兜底和 Redis 故障行为后再扩大邀请范围。
5. 异常攻击时开启 Vercel Attack Challenge Mode，并保留撤销模型密钥和重新部署人工兜底模式的应急预案。
