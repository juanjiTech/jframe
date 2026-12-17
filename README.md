# sec-risk — 安全风控 MCP 服务

基于 [jframe](https://github.com/juanjiTech/jframe) 的安全风控 MCP 服务（Go）：把溯源平台（unionquery）“数据管理”中的风控类数据源封装成 5 个 MCP 工具，通过 HTTP（MCP StreamableHTTP）提供给 Claude Code 等 Agent 使用。

- 一个二进制、一个端口：`sec-risk server -c config.yaml`
- 不保存任何数据源凭据：ak/sk 在运行时用溯源平台 API key 从 `/datasource/info` 读取，只放在内存
- 自带 Claude Code 插件（`plugin/sec-risk-mcp`）：5 个工具 + 5 个对应的 skill，一条命令安装

## 功能

| 工具 | 输入 | 结论 `verdict` | 数据来源（数据管理中的 ID） |
|---|---|---|---|
| `url-safety-check` 内容安全（URL 安全分析） | `url`：一个 URL 或域名 | `normal` 库内安全 / `risk` 不安全 / `unknown` 不在库中 | `api.bsb_url_check`（百度网址安全中心） |
| `phone-risk-query` 号码安全 | `phone`：一个手机号或座机号 | `risk` / `normal` / `unknown` | `api.risk_intel_mobile_risk`（联天号码情报）、`api.sec_risk_haoma` |
| `account-risk-query` 账号风险 | `uid`：一个百度账号 UID | `highrisk` 私信危险用户 / `risk` / `normal` / `unknown` | 私信危险用户名单（`sixinUrl`）、`api.account_profile_whitelist`、`api.risk_passid_tags`、`api.htj_info_list`、`api.pass_majiahao`、`api.pass_blankuser_tag`（不查 `api.htj_ymg_hit_history`：那是账号的请求记录） |
| `device-risk-query` 设备风险 | `cuid`：一个设备 CUID | `highrisk` 实时风险因子命中 / `risk` 昊天镜黑名单 / `normal` / `unknown` | `api.haotianjing`（昊天镜实时风险因子）、`api.htj_info_list` |
| `ip-risk-query` IP 风险 | `ip`：一个 IPv4 / IPv6 地址 | `risk` / `normal` / `unknown` | `api.ip_info_basic`、`api.get_ip_address`、`api.ip_info_risk`、`api.ip_info_high`（不查 `api.htj_ymg_hit_history`：按 IP 查到的是用户请求记录） |

另有 `ping` 用于连接测试。

每次调用查询一个目标，**只返回风险标签与必要的基础属性**：`{目标, verdict, tags, query_errors}`；IP 另返回 `country` / `province` / `city` / `isp` / `idc` / `base_station` / `owner` / `scene`，号码风险查询不返回归属地（数据管理没有独立的号码归属地数据源）。`tags` 为命中的风险标签/名单名称（如 `三方极速脱端`、`已知爬虫-YMG`、`代理池IP`、`改机工具`），`query_errors` 为失败的数据源及原因（不含上游原文）。不返回账号信息（昵称、手机号、注册时间）、绑定账号、设备画像（机型、系统、关联账号、常用地、安装包）、UA、URL、时间、风控记录明细等任何用户个人数据。各数据源并行查询，单个数据源失败不影响其它数据源。判定规则写在工具描述里（`mod/mcp/tool.go`），与插件 skill（`plugin/sec-risk-mcp/skills/`）保持一致。

## 快速开始

```bash
# 构建（Go 1.24+；依赖都在公共仓库，内网需 GOPROXY 指向 https://goproxy.baidu-int.com,direct）
go build -o sec-risk .

# 配置：复制示例，填入溯源平台 API key 与调用者 token
cp config.example.yaml config.yaml

# 启动（默认 8080 端口；JIN_MODE=release 关闭 jin 框架的路由调试输出）
JIN_MODE=release ./sec-risk server -c config.yaml

# 自检：未带 token 应返回 401；带 token 返回工具列表与各数据源连接配置的加载状态
curl -s -o /dev/null -w "%{http_code}\n" http://127.0.0.1:8080/healthz
curl -s -H "Authorization: <token>" http://127.0.0.1:8080/ai/mcp/status
```

`datasources[].loaded` 为 `false` 表示连接配置尚未读取（启动后后台预热，或首次调用时读取），`error` 非空表示读取失败（常见原因：API key 无效、无该数据源权限）。状态列表只包含 18 个 `api.*` 数据源，不含 Redis 设备画像。

## 接入 Claude Code

### 方式一：安装插件（推荐）

插件 = HTTP MCP server 配置 + 5 个 skill（告诉 Claude 何时调用哪个工具、如何解读 verdict）。本仓库同时是一个插件市场（`.claude-plugin/marketplace.json`）：

```bash
# 本地目录作为市场
claude plugin marketplace add /data/devhome/baidu/sec-risk
claude plugin install sec-risk-mcp@sec-risk
```

仓库推送到 git 后也可以用仓库地址代替目录：`claude plugin marketplace add <git 地址>`。

启用插件时会要求填写两项配置：**服务地址**（默认 `http://127.0.0.1:8080/ai/mcp`）和 **访问 token**（服务端 `config.yaml` 里 `mcp.tokens` 的 key，敏感存储）。之后 MCP 工具以 `mcp__sec-risk__<工具名>` 出现，例如 `mcp__sec-risk__account-risk-query`。

### 方式二：只添加 MCP server

```bash
claude mcp add --transport http sec-risk http://<host>:8080/ai/mcp --header "Authorization: <token>"
```

### 方式三：OAuth 登录（浏览器授权，不需要手工 token）

服务端启用 `mcp.oauth` 后，Claude Code 会自动完成动态注册、PKCE 授权与 token 交换：

```bash
claude mcp add --transport http sec-risk https://risk-control.n.baidu-int.com/ai/mcp
claude mcp login sec-risk
```

浏览器跳到 Zero Trust 登录页；登录后网关注入身份，服务端校验 `X-Zt-Authorization` 中的用户名，签发一次性授权码并 302 回 Claude Code 的 `http://localhost:<port>/callback`。access token 是服务端签发的 HS256 JWT（`sub` 为用户名，默认 1 小时），日志按该用户名审计。

Zero Trust 路由需要放行 `/.well-known/oauth-protected-resource`（含 `/ai/mcp` 后缀）、`/.well-known/oauth-authorization-server`、`/oauth/register`、`/oauth/token`；`/oauth/authorize` 必须保持受 ZT 保护（登录在这一步完成）。只允许 `http://localhost` / `http://127.0.0.1` / `http://[::1]` 回调，强制 PKCE S256，授权码一次性、60 秒过期。

### 方式四：自助 API Key（主页生成，随时撤销）

启用 `mcp.apiKeys` 后，浏览器打开服务主页 `GET /`（Zero Trust 登录后），可在页面上为自己的账号生成、查看和撤销 Key：

```bash
claude mcp add --transport http sec-risk https://risk-control.n.baidu-int.com/ai/mcp --header "Authorization: sk-..."
```

Key 与静态 token 使用同一个 `Authorization` 头，因此对客户端而言与方式二完全等价；区别是 Key 由用户在页面上自助管理、可随时撤销。Key 只以 SHA-256 哈希存入 SQLite（`mcp.apiKeys.path`，纯 Go 驱动、无需 CGO），明文仅在生成时显示一次；`maxPerUser` 限制单个用户的有效 Key 数，`allowedUsers` 可限定哪些 ZT 用户名能创建 Key（为空表示所有已认证用户）。

主页与管理接口依赖网关注入的 `X-Zt-Authorization`：`/` 与 `/console/api/*` 需要在 ZT 路由放行（用户身份由网关提供，服务端验签后只允许操作自己的 Key）。写操作额外要求请求头 `X-Requested-With: sec-risk-console`，避免跨站表单携带网关注入的身份发起请求。

主页左侧导航分三块：**使用说明**（API Key 与 OAuth 两种方案的配置、Ducc / Claude Code 用法、调用频率限制说明）、**生成 API Key**、**调用大盘**（仅 `mcp.usage.dashboardUsers` 中的用户可见）。调用大盘按天统计**全部用户**的工具调用次数与鉴权方式（API Key / OAuth / Zero Trust / 静态 token），只记录“谁、用什么方式、调了哪个工具、多少次”，不记录查询目标与返回内容；大盘上的用户名半匿名化（保留前两位 + 稳定哈希后缀，同一账号每次一致）；统计写入异步批量落库，不影响工具调用延迟。

### 调用频率限制

服务端对**每个用户**做全局频率控制：同一用户两次业务工具调用之间至少间隔 **5 秒**（`mod/mcp/handler/ratelimit.go` 的 `DefaultRateLimitInterval`，全服务统一，不可按用户配置）。被限流的调用直接返回工具结果 `isError: true`，内容为“调用过于频繁：单用户每 5 秒只能调用一次，请在 N 秒后重试。如需更高调用频率，请联系 huangzheng01。”，不会发起任何上游查询，也不计入调用大盘。

- 只有 `ping` 不受限制，客户端可随时自检连通性。
- 浏览器里的控制台页面（主页、Key 管理、调用大盘）不受限制。
- 限流状态在内存中按用户名记录，重启清零；多实例部署时各实例独立计数。
- 主页“使用说明”中展示该限制与联系人。

### 方式五：只要 skill

把 `plugin/sec-risk-mcp/skills/` 下的 5 个目录复制到 `~/.claude/skills/`（或项目的 `.claude/skills/`），再按方式二添加 MCP server。skill 中 `allowed-tools` 引用的工具名 `mcp__sec-risk__*` 要求 server 名为 `sec-risk`。

## HTTP 接口

| 方法与路径 | 鉴权 | 说明 |
|---|---|---|
| `GET /healthz` | 无 | 健康检查，返回 200 |
| `GET /`、`GET /console` | 需要 | 控制台主页：使用说明、API Key 管理；`mcp.usage.dashboardUsers` 中的用户额外看到调用大盘（启用 `mcp.apiKeys` 后注册） |
| `GET /console/api/keys` | 需要 | 列出当前用户的有效 Key（只有前缀、备注、时间；不含明文与哈希） |
| `POST /console/api/keys` | 需要 + `X-Requested-With` | 生成一个 Key，明文仅在响应中出现一次 |
| `POST /console/api/keys/:id/revoke` | 需要 + `X-Requested-With` | 撤销自己的 Key，立即生效 |
| `GET /console/api/stats` | 需要（仅 `mcp.usage.dashboardUsers`） | 调用大盘 JSON：各用户今日 / 近 7 天 / 累计次数、工具分布、鉴权方式与各方式调用最多的用户（启用 `mcp.usage` 后注册） |
| `GET /ai/mcp/status` | 需要 | 服务名、版本、调用者、工具列表、各数据源加载状态（不含凭据）、流程控制的配置与状态 `flow` |
| `POST /ai/mcp` | 需要 | MCP StreamableHTTP 端点（JSON 响应模式）。请求头 `Authorization: <token>`（可带 `Bearer` 前缀）、`Content-Type: application/json`、`Accept: application/json, text/event-stream`；`initialize` 响应头返回 `Mcp-Session-Id`，后续请求带上 |
| `GET /.well-known/oauth-protected-resource` | 无 | OAuth 受保护资源元数据（RFC 9728），同时支持 `/ai/mcp` 后缀 |
| `GET /.well-known/oauth-authorization-server` | 无 | OAuth 授权服务元数据（RFC 8414） |
| `POST /oauth/register` | 无 | 动态客户端注册（RFC 7591），只接受 loopback 回调 |
| `GET /oauth/authorize` | ZT 登录 | 校验 ZT 身份与 PKCE，302 到客户端 localhost 回调 |
| `POST /oauth/token` | 无 | 授权码 + PKCE 换本服务签发的 access token |

鉴权失败返回 HTTP 401 `{"error":"unauthorized: invalid token"}`；启用 OAuth 时同时返回 `WWW-Authenticate: Bearer resource_metadata="..."`，Claude Code 据此发起授权。token 与用户名的映射在 `config.yaml` 的 `mcp.tokens`。日志（stdout 与 `Log.LogPath`）记录每次调用的用户、方法、工具名、查询目标与耗时，作为“谁查了什么”的审计线索；不记录返回的账号/设备明细，也不记录任何数据源凭据。

curl 直接调用（握手 → 列工具）：

```bash
BASE=http://127.0.0.1:8080; H=(-H "Authorization: <token>" -H "Content-Type: application/json" -H "Accept: application/json, text/event-stream")
curl -s "${H[@]}" $BASE/ai/mcp -d '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"curl","version":"0"}}}' -D - | grep -i mcp-session-id   # 取出 session id
curl -s "${H[@]}" -H "Mcp-Session-Id: <session>" $BASE/ai/mcp -d '{"jsonrpc":"2.0","method":"notifications/initialized"}'
curl -s "${H[@]}" -H "Mcp-Session-Id: <session>" $BASE/ai/mcp -d '{"jsonrpc":"2.0","id":2,"method":"tools/list"}'
curl -s "${H[@]}" -H "Mcp-Session-Id: <session>" $BASE/ai/mcp -d '{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"account-risk-query","arguments":{"uid":"1000000001"}}}'
```

## 配置

完整示例见 [`config.example.yaml`](config.example.yaml)，关键项：

| 配置 | 说明 |
|---|---|
| `Port` | HTTP 监听端口 |
| `Log.LogPath` / `Log.Level` | 日志文件（同时输出到 stdout）与级别 |
| `mcp.tokens` | Authorization 头的 token → 调用者用户名；token 由管理员分发，不要提交到仓库（`.gitignore` 已忽略 `config.yaml`） |
| `mcp.allowAnonymous` | 为 true 时未认证请求按 `anonymous` 处理，仅建议本地开发 |
| `mcp.oauth.enabled` | 启用 MCP OAuth 授权服务（元数据、动态注册、ZT 登录、PKCE） |
| `mcp.oauth.issuer` | 对外访问地址（MCP URL 的 origin），用于元数据与 token 的 `iss` |
| `mcp.oauth.signingKey` | access token 的 HS256 签名密钥；启用时必填，`openssl rand -hex 32` 生成 |
| `mcp.oauth.accessTokenTTLSeconds` / `codeTTLSeconds` | access token 默认 3600 秒，授权码默认 60 秒 |
| `mcp.apiKeys.enabled` / `path` / `maxPerUser` / `allowedUsers` | 自助 API Key：主页与管理接口、SQLite 文件（默认 `config/api-keys.db`）、单用户上限（默认 10）、允许创建的用户名（空为不限制） |
| `mcp.usage.enabled` / `path` / `dashboardUsers` | 调用统计：记录调用次数并注册 `/console/api/stats`、SQLite 文件（默认 `config/usage.db`）、唯一有权查看大盘的用户名（大盘统计全部用户，用户名半匿名化） |
| `secRiskDatasource.suyuanApiKey` | 溯源平台 API key（请求头 `X-Sfp-Token`），用于读取数据管理的连接配置；需要 `/datasource/info` 权限 |
| `secRiskDatasource.suyuanBaseUrl` | 溯源平台 API 地址，默认 `http://10.11.107.218/api` |
| `secRiskDatasource.timeoutMs` | 单个数据源请求超时，默认 10000 |
| `secRiskDatasource.sixinUrl` | 账号“私信危险用户名单”接口（不在数据管理中） |
| `secRiskDatasource.devicePortrait` | 昊天镜设备画像（PEGA Redis）开关与连接信息覆盖 |
| `secRiskDatasource.flow` | 流程控制：`maxConcurrency` 全部数据源合计并发上限（默认 64）、`perDatasource` 单数据源并发上限（默认 8）、`datasources` 按数据源覆盖、`queueTimeoutMs` 排队超时（默认 30000） |

全局配置（`Port`、`Log` 等）修改后自动热重载；`mcp`、`secRiskDatasource` 两组模块配置只在启动时读取，修改后需要重启。配置文件中没有环境变量覆盖机制，token 与 API key 只从配置文件读取。

## 架构

```
Claude Code / 其它 Agent
        │  HTTP  (Authorization: <token>)
        ▼
mod/jinx            jin HTTP 引擎（/healthz、/ai/mcp/status、/ai/mcp）
mod/mcp             MCP 服务端：鉴权与日志中间件 → 5 个工具（handler/ 下每工具一个包）
mod/secRiskDatasource
  ├─ suyuan/        溯源平台“数据管理”客户端：/datasource/info 读取连接配置（含 ak/sk）
  ├─ api/           18 个 api.* 数据源客户端：按 connector_conf 的 target_url/headers/params 模板发请求，
  │                 签名（md5(ak+ts+sk)、crc32 tk、AES）在 Go 中实现；BNS 地址经 noah 解析并缓存
  └─ portrait/      redis.htj_device_portrait（昊天镜设备画像）
```

启用的模块只有 `jinx`、`secRiskDatasource`、`mcp`（`cmd/server/modList/list.go`）。框架自带的 myDB / rds / uptrace 等模块未启用。

数据源连接配置在首次调用时读取并缓存（失败后 30s 内不重试），启动后在后台并发预热；BNS 实例每 180s 重新解析。

### 流程控制

一次工具调用会对单个目标并行查询多个数据源，多个会话同时调用时请求数成倍放大。所有发往上游的请求（`api.*` 数据源与私信危险用户名单接口）都先经过 `mod/secRiskDatasource/api/flow.go` 的闸门，超出的请求在本地排队，不会打给上游：

- **每个数据源**最多同时 `perDatasource`（默认 8）个请求在途，**全部数据源合计**最多 `maxConcurrency`（默认 64）个；`datasources` 可以按数据源名单独设置（键为数据管理中的 ID 或 `sixin_danger_user`）。
- 名额按**工具调用**轮转分配：同一次调用内的请求在自己的队列里先到先得，多个调用之间依次轮转，一次调用不会挤占另一个会话的单目标查询。
- 排队超过 `queueTimeoutMs`（默认 30s）或调用方断开时，该请求不再发送，对应数据源记入结果的 `query_errors`，例如 `datasource api queue timeout: api.risk_passid_tags waited 30s for a slot (limit 8, in-flight 8, waiting 12)`。
- 每条上游请求的日志带 `queue_ms`（排队时长）。`/ai/mcp/status` 的 `flow` 给出配置、全局（`global`）与各数据源（`datasources`，只包含启动后用过的）的 `limit` / `in_flight` / `waiting`，以及累计的 `requests` / `queued` / `queue_wait_ms`：
  ```json
  "flow": {
    "max_concurrency": 64, "per_datasource": 8, "queue_timeout_ms": 30000,
    "global": {"limit": 64, "in_flight": 0, "waiting": 0, "requests": 16, "queued": 0, "queue_wait_ms": 0},
    "datasources": {
      "sixin_danger_user": {"limit": 8, "in_flight": 0, "waiting": 0, "requests": 1, "queued": 0, "queue_wait_ms": 0},
      "risk_passid_tags": {"limit": 8, "in_flight": 0, "waiting": 0, "requests": 2, "queued": 0, "queue_wait_ms": 0}
    }
  }
  ```

## 开发

```bash
go build ./... && go vet ./cmd/... ./mod/jinx/... ./mod/mcp/... ./mod/secRiskDatasource/...
go test ./cmd/... ./mod/jinx/... ./mod/mcp/... ./mod/secRiskDatasource/...   # 不访问外网
make build | test | test-race | vet | run | docker                             # 见 Makefile
```

- `mod/mcp/tool_test.go`：用内存传输 + 本地假的溯源平台/上游服务，覆盖 5 个工具的结果与错误路径。
- `cmd/server/modList/list_test.go`：用真实模块列表走完内核启动、依赖注入、路由挂载，并通过 HTTP 完成 MCP 握手与 `tools/list`。
- `mod/secRiskDatasource/api/integration_test.go`：真实数据源的集成测试，需要 `SUYUAN_API_KEY` 环境变量，未设置时跳过。
- 新增数据源：在 `mod/secRiskDatasource/api/` 对应文件 `d.newDS("<id>")` 创建客户端，按平台 `connector_conf` 的模板填充 `values`（用户输入用 `q()` 转义）；在工具里用 `handler.RunSources` 并行加入，失败写进 `query_errors`。
- 新增工具：在 `handler/<tool>/` 实现 `Input`/`Result`，在 `mod/mcp/tool.go` 注册并加入 `ToolNames`，同步更新 `plugin/sec-risk-mcp/skills/` 与本文件的工具表。

给 AI 助手的项目约定见 [CLAUDE.md](CLAUDE.md)。

## 部署

```bash
# 内网构建需指定 Go 代理；--build-arg VERSION=... 可注入版本号
docker build --build-arg GOPROXY=https://goproxy.baidu-int.com,direct -t sec-risk .
mkdir -p config && cp config.example.yaml config/config.yaml   # 填好 token 与 API key，Port 保持 8080
docker compose up -d                  # 宿主机 19080 → 容器 8080，挂载 ./config，/healthz 健康检查
```

镜像以非 root 用户运行，容器内读取 `/Serve/config/config.yaml`。启动失败（配置错误、端口占用、模块初始化 panic）会以非零码退出并打印原因，`restart: unless-stopped` 会据此重启。

## 已知限制

- 数据管理没有独立的“按手机号查归属地”数据源：本服务不返回号码归属地，也不通过绑定账号间接获取（避免透出用户个人数据）。
- 多个情报接口的 `level` / `score` / 类别编码（百度网址安全中心 `main/sub/grand`、昊天镜 IP 等级、联天情报、账号风险标签等级）没有编码含义表，服务原样返回数值，不做解读。
- 昊天镜实时风险因子只确认了 `jailbreak`（越狱）、`modify_tool`（改机工具）、`inject`（注入）三种类型；“模拟器”没有确认对应的编码，未命中只能说“未命中已收录类型”。
- 账户画像白名单接口对不在名单中的账号不返回条目，此时 `whitelist` 为 `unknown`。
- 流程控制只限制同时在途的请求数，不重试；调用频率由单用户 5 秒一次的全局限流兜底（`ping` 除外）。上游偶发的 502 会以 `查询失败` 写入 `query_errors`。
- `api.threaten_ip_uid_portrait`（玉门关风控标签）与 `api.ymg_threat_ip_info` 调研时接口不可用/签名被拒，未接入。
- OAuth 登录依赖 Zero Trust 路由放行 `/.well-known/oauth-*`、`/oauth/register`、`/oauth/token`；`/oauth/authorize` 必须保持受 ZT 保护，否则拿不到可信用户名。
