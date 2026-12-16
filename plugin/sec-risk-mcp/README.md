# sec-risk-mcp — 安全风控 Claude Code 插件

通过 HTTP MCP 接入 [sec-risk](../../README.md) 安全风控服务：5 个工具 + 5 个对应的 skill（告诉 Claude 何时调用哪个工具、如何解读结果）。

| skill | MCP 工具 | 做什么 |
|---|---|---|
| `url-safety-check` | `mcp__sec-risk__url-safety-check` | URL / 域名是否涉及黄赌诈假仿冒等安全问题 |
| `phone-risk-query` | `mcp__sec-risk__phone-risk-query` | 手机号、座机的骚扰诈骗风险标签（不返回归属地） |
| `account-risk-query` | `mcp__sec-risk__account-risk-query` | 百度账号 UID 的风险标签、私信危险用户名单、黑名单 |
| `device-risk-query` | `mcp__sec-risk__device-risk-query` | CUID 的模拟器 / 改机 / 越狱 / 注入等实时风险因子、昊天镜黑名单 |
| `ip-risk-query` | `mcp__sec-risk__ip-risk-query` | IP 的位置、运营商 / 机房 / 基站、归属机构、威胁情报 |

## 前置条件

- 已部署 sec-risk 服务并能从本机访问，默认地址 `http://127.0.0.1:8080/ai/mcp`
- 一个访问 token：管理员分发的 `mcp.tokens` key，或服务启用 `mcp.apiKeys` 后在主页（`GET /`）自助生成的 `sk-…` Key

## 安装

### 插件市场（推荐）

仓库根目录带 `.claude-plugin/marketplace.json`，整个仓库就是一个插件市场：

```bash
# 本地目录（仓库推送到 git 后可换成 git 地址）
claude plugin marketplace add /data/devhome/baidu/sec-risk
claude plugin install sec-risk-mcp@sec-risk
```

启用插件时会提示填写两项配置，之后可在 `/plugin` 中修改：

| 配置 | 说明 |
|---|---|
| 服务地址 `url` | 默认 `http://127.0.0.1:8080/ai/mcp` |
| 访问 token `token` | 管理员分发的 `mcp.tokens` key，或主页 `sk-…` 自助 Key；按敏感信息存储，会作为请求头 `Authorization` 发送 |

### 开发模式（改 skill 时用）

```bash
claude plugin validate ./plugin/sec-risk-mcp                 # 校验插件结构
claude --plugin-dir ./plugin/sec-risk-mcp                    # 直接加载本地插件
```

开发模式没有安装流程，`.mcp.json` 里的 `${user_config.url}` / `${user_config.token}` 不会有人填写。本地联调的两种做法：

- 先用 `claude mcp add --transport http sec-risk http://127.0.0.1:8080/ai/mcp --header "Authorization: <token>"` 添加 server，再用 `--plugin-dir` 只加载 skill（skill 的 `allowed-tools` 引用 `mcp__sec-risk__*`，server 名必须叫 `sec-risk`）；
- 或者把 `.mcp.json` 中的占位符临时改为固定值 / 环境变量占位（`${SEC_RISK_TOKEN}`），测完还原，不要提交。

## 使用

安装后直接用自然语言提问即可，skill 会引导 Claude 调用对应工具：

- “UID 1000000001 是不是风险账号？”
- “查一下 CUID AAAA1111BBBB2222CCCC3333DDDD4444 有没有改机风险”
- “203.0.113.10 这个 IP 是不是代理 / 机房？”
- “13800138000 有没有骚扰标记？”
- “www.example.com 这个网址安全吗？”

每个工具一次查询一个目标；skill 中写明了输出要求（给出 `verdict`、`tags`，`unknown` 不等于安全，不解读情报侧 level/score 编码，只输出风险标签与必要的基础属性，不输出用户个人数据）。

## 文件结构

```
plugin/sec-risk-mcp/
├── .claude-plugin/plugin.json   插件元数据与用户配置项（url / token）
├── .mcp.json                    HTTP MCP server 定义（服务名 sec-risk）
└── skills/<tool>/SKILL.md       每个工具一个 skill
```

工具的判定规则以服务端 `mod/mcp/tool.go` 的工具描述为准，修改时同步更新对应的 `SKILL.md` 与仓库 `README.md` 的工具表。
