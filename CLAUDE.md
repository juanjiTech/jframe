# CLAUDE.md — sec-risk 项目 Agent 开发指南

> 本仓库由 jframe 脚手架克隆而来（模块路径仍为 `github.com/juanjiTech/jframe`）。第一部分是 sec-risk 的项目上下文，第二部分保留 jframe 框架指南。

## 渐进式阅读（先少后多）

| 任务 | 先读 | 需要时再读 |
|------|------|------------|
| 改某个风控工具的结果/判定 | `mod/mcp/handler/<tool>/` + `mod/mcp/tool.go` | `mod/secRiskDatasource/api/<domain>.go`、`plugin/sec-risk-mcp/skills/<tool>/SKILL.md` |
| 接入/调整数据源 | `mod/secRiskDatasource/api/connector.go` + 对应 `<domain>.go` | `api/sign.go`、`api/bns.go`、`suyuan/client.go` |
| 调整流程控制（并发上限、排队、超时） | `mod/secRiskDatasource/api/flow.go` + `api/flow_test.go` | `README.md` 的“流程控制”、`mod/secRiskDatasource/mod.go`（配置映射） |
| 改插件 / skill | `plugin/sec-risk-mcp/` | `README.md` 的“接入 Claude Code” |
| 改启动、鉴权、路由 | `cmd/server/`、`mod/mcp/mod.go`、`mod/mcp/handler/middleware.go` | `mod/jinx/mod.go` |
| 新建模块（框架能力） | skill `jframe-module-design` + `go run . create` | `docs/di-reference.md`、本文第二部分 |
| 查可 Load 类型 | `docs/di-reference.md` | 对应 `mod/<infra>/mod.go` |

不要一上来通读全部 Skills references。

---

# 第一部分：sec-risk 项目上下文

## 是什么

安全风控 MCP 服务：把溯源平台（unionquery）“数据管理”中的风控数据源封装成 5 个 MCP 工具（`url-safety-check`、`phone-risk-query`、`account-risk-query`、`device-risk-query`、`ip-risk-query`）加 `ping`，通过 HTTP StreamableHTTP（`POST /ai/mcp`）提供给 Claude Code 等 Agent。功能、接入方式、配置项、已知限制以 `README.md` 为准。

## 启用的模块（`cmd/server/modList/list.go`）

| 模块 | 职责 | DI |
|---|---|---|
| `mod/jinx` | HTTP 引擎；在 **Load** 阶段向 cmux 注册 HTTP 匹配器并创建 `*http.Server`；`/healthz` | Map `*jin.Engine` |
| `mod/secRiskDatasource` | 全部数据源：溯源平台“数据管理”客户端、18 个 `api.*` 数据源、PEGA Redis 设备画像 | PreInit 中 Map `*api.Datasource`；Start 中并发预热 |
| `mod/mcp` | MCP 服务端：鉴权与日志中间件、工具注册、`/ai/mcp`、`/ai/mcp/status` | Init 注册工具；Load 中取 `*api.Datasource`、`*jin.Engine` |

内核把模块存在 map 里，**同一阶段内的执行顺序是随机的**，`ModList` 的先后位置没有意义。被依赖的对象必须在更早的阶段 Map（上表即按此设计：`secRiskDatasource` 在 PreInit 注册，`mcp` 在 Init/Load 取用）。

框架自带的 myDB / rds / uptrace / pyroscope / jinPprof / b2x / grpcGateway 等模块未启用，需要时在 `ModList` 加入并补充配置。

## 代码地图

```
cmd/server/server.go        启动流程：加载配置 → 初始化 logx → TCP 监听 → cmux → 内核 → 模块；panic 时记录并以 1 退出
cmd/server/modList/         模块清单 + list_test.go（真实模块列表 + 假的溯源平台，走完启动与 MCP 握手）
mod/mcp/mod.go              MCP server（StreamableHTTP，JSON 响应模式）、/ai/mcp 与 /ai/mcp/status 路由
mod/mcp/tool.go             ToolNames 与 6 个工具的注册、description（判定规则写在这里）
mod/mcp/handler/middleware.go  token 鉴权（Auth，静态 token / ZT / OAuth / 自助 API Key 共存）、调用日志中间件、HTTP 401 中间件
mod/mcp/handler/oauth.go       MCP OAuth：RFC 9728/8414 元数据、动态注册、ZT 授权、PKCE 换 token
mod/mcp/handler/console.go     自助 API Key 主页：GET / 与管理接口（只操作自己的 Key）
mod/mcp/apikey/store.go        API Key 的 SQLite 存储：SHA-256 哈希、生成/校验缓存/列出/撤销
mod/mcp/handler/validate.go    输入规范化：NormalizeUID/Phone/CUID/IP/URL（一次一个目标）
mod/mcp/handler/common.go      RunSources（并行查数据源，失败写入 query_errors）、SafeError（丢弃上游原文）、ActiveBlack（昊天镜黑名单有效记录）、AppendUnique
mod/mcp/handler/{ping,urlcheck,phone,account,device,iprisk}/   每个工具一个包：Input / Result
mod/secRiskDatasource/mod.go   模块配置与生命周期
mod/secRiskDatasource/suyuan/  溯源平台客户端：/datasource/info 读取连接配置（请求头 X-Sfp-Token）
mod/secRiskDatasource/api/     api.go（Datasource、dsClient、doRequest、Status、FlowStatus）、connector.go（模板渲染与懒加载）、sign.go（签名）、bns.go（noah 解析）
                               flow.go（流程控制：flowGate、fairSem、WithFlowScope、ErrQueueTimeout）
                               content.go / phone.go / account.go / device.go / ip.go（各工具的上游调用）
mod/secRiskDatasource/portrait/ redis.htj_device_portrait 昊天镜设备画像
plugin/sec-risk-mcp/           Claude Code 插件：.claude-plugin/plugin.json、.mcp.json、skills/<tool>/SKILL.md
.claude-plugin/marketplace.json 本仓库作为插件市场的清单
```

## 约定与坑

1. **凭据只存在于内存。** 数据源 ak/sk 在运行时用溯源平台 API key 从 `/datasource/info` 读取；该接口返回的 `connector_conf` **未脱敏**。日志、错误、`/ai/mcp/status`、测试快照都不得输出 `connector_conf`、ak/sk、sign、API key；`doRequest` 只记录 host/path，不记录 query。配置里只有 `suyuanApiKey` 和调用者 token，`config.yaml` 已在 `.gitignore` 中。
2. **日志必须先初始化。** 全局 zap 在 `logx.PreInit()` + `logx.Init(level)` 之前是 no-op，启动阶段的 panic 会被 `server.go` 的 recover 吞掉、进程以 0 退出。`server.go` 已在加载配置后初始化 logx，recover 分支 `os.Exit(1)`；不要改动这个顺序。
3. **cmux 的 Match 必须全部先于 Serve。** `Start` 阶段各模块在独立 goroutine 中并发执行，与 server 的 `tcpMux.Serve()` 竞争，所以 `jinx.Mod` 在 `Load`（同步阶段）注册匹配器。新增需要挂监听的模块时遵循同样规则。
4. **`hub.Map(&x)` 注册的是 `x` 的类型。** `api.Init` 以 `hub.Map(&ds)` 注册，取用方声明 `var ds *api.Datasource; h.Load(&ds)`。
5. **MCP 鉴权在 jin 层返回 HTTP 401。** SDK 的接收中间件只能返回 JSON-RPC 错误（HTTP 200），不利于 curl 排障与监控；`Auth.HTTPMiddleware()` 挂在 `/ai/mcp` 与 `/ai/mcp/status` 上。token → 用户名映射来自配置 `mcp.tokens`。配置 `mcp.ztSecret` 后优先使用 ZT 网关注入并经 HS256 验签的 `X-Zt-Authorization`（用户名 claim 默认 `username`）；配置 `mcp.oauth` 后 `Authorization: Bearer <access token>` 的 `sub` 也可作为用户名。OAuth 的 `/oauth/authorize` 必须保持受 ZT 保护，元数据/注册/token 端点需要在 ZT 路由放行。
6. **三处描述保持一致。** `mod/mcp/tool.go` 的 description、`plugin/sec-risk-mcp/skills/<tool>/SKILL.md`、`README.md` 的工具表：改判定规则时三处同步。
7. **只输出标签与基础属性。** verdict 规则写在 description；`level` / `score` / 类别编码没有含义表，原样输出、不解读；`unknown` 表示查询失败或无数据，不是“安全”；昊天镜名单中过期或非 `black` 的记录不算命中。IP 可返回归属地/运营商/机房/归属机构等基础属性，IP 与账号工具都不查 `htj_ymg_hit_history`（请求级风控流水，属于用户请求数据）；账号、设备、号码不返回个人数据（昵称、手机号、注册时间、登录时间、用户 IP、UA、URL、绑定关系、设备画像），`query_errors` 经 `SafeError` 丢弃上游原文。
8. **单个目标。** 每个工具一次查询一个目标（url / phone / uid / cuid / ip），没有 `detail` 等控制参数；一次调用内对多个数据源并发查询（`RunSources`）。
9. **测试不访问外网。** `mod/mcp/tool_test.go`、`cmd/server/modList/list_test.go`、`api/connector_test.go`、`api/sign_test.go` 使用本地假服务；`api/integration_test.go` 需要 `SUYUAN_API_KEY`，未设置时跳过。
10. **请求日志是审计记录，不含结果。** 日志记录调用者、方法、工具名、查询目标（`args`，即 uid/号码/IP/CUID/URL）与耗时，作为“谁查了什么”的审计线索；不记录工具返回的账号/设备明细。
11. **出站请求一律走 `doRequest`，不要绕过流程控制。** `doRequest` 先经过 `flowGate`（每个数据源 `perDatasource` 个名额，全部数据源合计 `maxConcurrency` 个）再发请求；新增上游调用必须复用它，不要直接用 `http.Client`。名额按作用域轮转，作用域由 `MiddlewareChain` 在每次 `tools/call` 时用 `api.WithFlowScope(ctx)` 创建并随 ctx 传递——handler 内部派生的 ctx 会继承，但用 `context.Background()` 重新发起的请求会落到共享作用域。排队超时返回 `api.ErrQueueTimeout`（`errors.Is` 可判断），请求不会发出，由 `RunSources` 写入 `query_errors`。按数据源名单独设限额时，键是不带 `api.` 前缀的 ID（或 `sixin_danger_user`），与 `/ai/mcp/status` 中 `flow.datasources` 的键一致。
12. **单用户 5 秒一次的全局限流在 `MiddlewareChain` 里。** `handler.RateLimiter` 按用户名记录最近一次业务工具调用时间，间隔为 `handler.DefaultRateLimitInterval`（5s，全服务统一、无配置项）；只有 `ping`（`handler.PingToolName`）豁免，被限流的调用直接返回 `CallToolResult{IsError:true}` 而不发上游请求、也不计入调用大盘。新增工具默认受限，若确需豁免需在 middleware 里显式判断。
13. **零大小结构体不能按指针当 map 键。** `struct{}` 的所有实例地址相同（`runtime.zerobase`），`&flowScope{}` 作为 map 键会把所有调用合并成一个；`flowScope` 因此带了一个 `_ byte` 字段，不要删。

---

# 第二部分：jframe 框架指南

## 项目概述

jframe 是一个基于模块化内核的 Go 应用脚手架框架。所有功能以 `kernel.Module` 为单位组织，通过依赖注入容器 (`inject/v2`) 在模块间传递依赖，实现零耦合。

**仓库:** github.com/juanjiTech/jframe（本仓库 module path 不变）
**Go 版本:** 1.24+
**入口:** `main.go` → `cmd.Execute()` → Cobra 子命令

## 核心架构

### 模块系统

所有功能都封装为 `kernel.Module`（定义在 `core/kernel/module.go`）。

**Module 接口:**

```
Name() string                           — 唯一标识符，同时作为配置 YAML key
Config() any                            — 返回配置结构体指针，nil 表示无配置
PreInit(*Hub) / Init(*Hub) / PostInit(*Hub) / Load(*Hub) — 4 个顺序初始化阶段
Start(*Hub)                             — 在独立 goroutine 中运行（长驻任务）
Stop(*sync.WaitGroup, context.Context)  — 优雅关闭（并发执行，必须 defer wg.Done()）
```

**生命周期执行顺序:**
1. Config 反序列化（遍历所有模块）
2. PreInit（遍历所有模块）— 创建资源，Map 到 DI 容器
3. Init（遍历所有模块）— 校验依赖
4. PostInit（遍历所有模块）— 跨模块装配
5. Load（遍历所有模块）— 注册路由、启用插件
6. Start（每个模块一个 goroutine）— 长驻服务

每个阶段对所有模块执行完毕后才进入下一阶段，但**同一阶段内模块的遍历顺序是随机的**（内核用 map 保存模块）。因此依赖只能跨阶段表达：A 在 PreInit Map，B 在 Init 或更晚阶段 Load。任何阶段的 error 都会让 `StartModule` panic。

所有模块**必须**嵌入 `kernel.UnimplementedModule`，这是 gRPC 风格的前向兼容模式（`mustEmbedUnimplementedModule()` 未导出方法强制嵌入）。

### 依赖注入 (DI)

基于 `github.com/juanjiTech/inject/v2`，一个反射驱动的类型映射容器。

`Hub` 结构体（`core/kernel/module.go`）包装了 `inject.Injector` + `*zap.SugaredLogger`，传入每个生命周期方法。

**核心 DI 操作:**
- `hub.Map(&value)` — 注册依赖（按指针类型作为 key），一个类型只能存一个值
- `hub.Load(&variable)` — 获取依赖（必须检查 error）
- `hub.Invoke(func(dep Type) { ... })` — 函数参数自动注入
- `hub.Value(reflect.Type)` — 底层按类型直接查找

**重要规则:**
- Map 总是传指针：`hub.Map(&db)` 不是 `hub.Map(db)`
- Load 只能获取已被其他模块 Map 过的类型
- 同类型只能存一个值，需要多个相同类型用包装结构体区分
- 内核在所有模块之前 Map 了 `*net.Listener` 和 `cmux.CMux`

### 配置系统

**全局配置:** `conf/vars.go` 的 `GlobalConfig` 结构体，通过 `conf.Get()` 获取；`LoadConfig` 未调用前 `conf.Get()` 为 nil。

**模块配置:** 每个模块的 `Config()` 返回自定义结构体指针。内核在 Config 阶段用 `reflect.StructOf` 动态构建包含 `mapstructure` tag 的结构体，由 Viper 按 `Name()` 自动映射：

```go
// 内核内部操作 (kernel.go)
structType := reflect.StructOf([]reflect.StructField{{
    Name: "Config",
    Type: reflect.TypeOf(moduleConfig),
    Tag:  reflect.StructTag(`mapstructure:"moduleName"`),
}})
instance := reflect.New(structType)
instance.Elem().Field(0).Set(reflect.ValueOf(moduleConfig))
viper.Unmarshal(instance.Interface())
```

**配置来源:** 只有 `config.yaml`（本仓库未开启环境变量覆盖）。全局配置通过 Viper + fsnotify 热重载；模块配置只在 Config 阶段读取一次，修改后需要重启。

Config 结构体字段**必须同时有** `yaml` 和 `mapstructure` tag。

## 项目目录结构

```
cmd/
  init.go                    — Cobra 根命令，注册 server/config/create 子命令
  server/server.go           — 启动流程：加载配置 → logx → TCP 监听 → cmux → 创建内核 → 注册模块 → 启动
  server/modList/list.go     — ★ 模块注册清单 — 新增模块必须在这里添加
  config/config.go           — 生成配置模板命令
  create/createMod.go        — 脚手架命令，基于 mod/example/ 模板生成新模块

conf/
  config.go                  — Viper 加载逻辑 + 热重载
  vars.go                    — GlobalConfig 定义

core/
  kernel/kernel.go           — Engine：DI 容器 + 模块管理 + 生命周期引擎
  kernel/module.go           — Module 接口 + Hub + UnimplementedModule
  logx/logger.go             — Zap 日志封装，支持文件轮转 + CLS 云日志

mod/                         — 所有模块（内置 + 业务）
  example/                   — ★ 模板模块（脚手架源模板）
  jinx/mod.go                — HTTP 服务（jin 框架），PreInit 创建 jin.Engine 并 Map；Load 挂 cmux 匹配器
  secRiskDatasource/         — ★ 风控数据源（本项目业务模块）
  mcp/                       — ★ MCP 服务端与工具（本项目业务模块）
  grpcGateway/mod.go         — gRPC 服务 + grpc-gateway REST 代理（未启用）
  myDB/mod.go                — MySQL (GORM)（未启用）
  pgsql/mod.go               — PostgreSQL (GORM)（未启用）
  rds/mod.go                 — Redis（未启用）
  uptrace/mod.go             — OpenTelemetry 分布式追踪（未启用）
  pyroscope/mod.go           — 持续性能分析（未启用）
  jinPprof/mod.go            — pprof 调试端点（未启用）
  b2x/mod.go                 — Backblaze B2 云存储（未启用）

pkg/                         — 公共工具包（非模块，可被任何模块导入）
  stdao/dao.go               — 泛型 DAO 基类 Std[T]，提供 CRUD + 事务传播
  stdao/model.go             — 基础 Model（ULID 主键 + 时间戳 + 软删除）
  settings/setting.go        — 动态设置 Item[T]（DB + 缓存 + 环境变量覆盖）
  auth/module.go             — JWT 认证 (HS256)
  cors/cors.go               — CORS 中间件
  ctxKey/key.go              — Context Key 常量（UID, OrgID, DbTransaction）
  utils/                     — 加密、ID 生成、分页、校验等工具

plugin/sec-risk-mcp/         — ★ Claude Code 插件（HTTP MCP + skills）
.claude-plugin/              — 插件市场清单
```

## 创建新模块的流程

### 方法 1：CLI 脚手架

```bash
go run . create -n <moduleName>              # 在 mod/<moduleName>/ 下生成
go run . create -n <moduleName> -p <path>    # 指定输出目录
go run . create -n <moduleName> -f           # 强制覆盖
```

脚手架原理（`cmd/create/createMod.go`）：读取 `mod/example/` 的 `embed.FS`，递归复制目录结构，将所有文件内容中的 `example` 替换为新模块名，跳过 `embed.go`。

### 方法 2：手动创建

对于简单模块（如纯服务客户端），可能只需要 `mod.go` 一个文件。

### 注册模块

在 `cmd/server/modList/list.go` 添加：

```go
var ModList = []kernel.Module{
    // ...existing
    &newMod.Mod{},
}
```

**顺序不代表执行顺序。** 同一阶段内的遍历顺序随机，依赖必须跨阶段：如果模块 B 要在 Init 阶段 Load 某依赖，模块 A 必须在 PreInit 阶段 Map 它。

### 添加配置

在 `config.yaml` 和 `config.example.yaml` 中添加模块配置段：

```yaml
moduleName:
    field1: "value"
    field2: 0
```

也可以通过 `go run . config` 自动生成所有模块配置模板。

## DI 容器中已有的共享类型

**维护位置：** [`docs/di-reference.md`](docs/di-reference.md) — 共享类型表、Load 示例与 Map/Load 规则以该文档为准；新增基础设施 Map 时请同步更新。

业务模块优先查该表，在约定阶段 `hub.Load` 取用；若对 Map 时机或配置仍有疑问，可再阅读对应 `mod/<name>/mod.go`。

## 模块分层约定

金标准：`mod/example/`。说明文档：`docs/module-implementation.md`。

```
handler → service → dao → model
Load() 自底向上：NewDao → NewService → NewHandler → 注册路由
```

DAO 使用 `github.com/juanjiTech/jframe/pkg/stdao`（详见 `docs/stdao.md`，勿自行发明另一套 DAO 库）。

## 常用工具包 (pkg/)

### stdao — 泛型 DAO

→ **`docs/stdao.md`** + **`mod/example/dao/item.go`**（`Std[*model.T]`、`Init` AutoMigrate、`GetTxFromCtx`）。  
`create -n <name>` 复制 example 并把 `example` 替换为模块名。

### settings — 动态设置

```go
item := settings.NewItem[int](settings.ItemConfig[int]{
    Key: "module.setting", DefaultValue: 3, Store: gormStore,
})
val := item.Get(ctx)   // 缓存 → DB → 默认值
item.Set(ctx, 5)       // 更新 DB + 缓存
```

### auth — JWT

```go
token, _ := auth.GenerateToken(uid, orgID, secret, expiry)
claims, _ := auth.ParseToken(tokenString, secret)
```

## 构建与部署

```bash
# 开发
go run . server -c config.yaml

# 构建（注入版本号）
go build -ldflags "-X github.com/juanjiTech/jframe/conf.SysVersion=v1.0.0" -o sec-risk .

# Docker
docker build -t sec-risk .
docker compose up -d
```

## Agent 开发注意事项

1. **新功能 = 新模块。** jframe 的一切功能都是模块。不要在 main.go 或 cmd/ 中直接写业务逻辑。
2. **通过 DI 通信。** 不要跨模块调用对方构造函数/内部实现；共享实例用 Hub Map/Load。为 `Load` 类型而 import 对方包是允许的。
3. **生命周期选择很重要。** 参考已有模块选择正确的阶段。最常见的模式：基础设施在 PreInit，业务路由在 Load。
4. **Config 需要双 tag。** `yaml:"field" mapstructure:"field"` 缺一不可。
5. **Map 传指针。** `hub.Map(&x)` 不是 `hub.Map(x)`。Load 也是 `hub.Load(&x)`。
6. **Stop 必须 defer wg.Done()。** 否则关闭流程永远等待。
7. **jin 不是 gin。** HTTP 框架是 `github.com/juanjiTech/jin`（gin 的 fork），**去掉了 binding 包，改用 DI 注入**。Handler 的 `HandlerFunc` 是 `interface{}`，任意函数签名都行，参数通过 `inject.Invoke` 自动注入。`jin/middleware/binding` 提供 `binding.JSON(T{})` 和 `binding.Query(T{})` 中间件，将请求数据解析后 Map 到请求级 DI 容器，handler 直接作为函数参数接收。Query binding 使用 `query:"key"` struct tag。响应用 `c.Render(code, render.JSON{Data: data})`，没有 `c.JSON` 快捷方法。本项目的 MCP 路由用 `http.Any(path, middleware..., handler)` 挂原生 `http.HandlerFunc`。
8. **协议复用。** HTTP 和 gRPC 共享同一 TCP 端口，通过 cmux 区分。
9. **使用 hub.Log。** 不要用 `fmt.Println` 或裸 `zap.S()`，`hub.Log` 自带模块名命名空间。
10. **使用已有 skills。** 设计新模块用 `jframe-module-design`，实现模块代码用 `jframe-module-dev`。
