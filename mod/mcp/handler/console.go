package handler

import (
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/juanjiTech/jframe/mod/mcp/apikey"
	"github.com/juanjiTech/jframe/mod/mcp/usage"
	"github.com/juanjiTech/jin"
	"github.com/juanjiTech/jin/render"
	"go.uber.org/zap"
)

// Console 是自助 API Key 的主页与管理接口。
// 身份来自 Zero Trust 网关注入的 X-Zt-Authorization（或配置的静态 token / OAuth token），
// 任何已认证用户只能查看、创建和撤销自己的 Key。
type Console struct {
	auth       *Auth
	store      *apikey.Store
	log        *zap.SugaredLogger
	allowed    func(string) bool
	usage      *usage.Store
	usageUsers []string
	rateLimit  time.Duration
}

// Config 是主页处理器的依赖；Usage 为 nil 时不展示调用大盘。
type Config struct {
	Auth       *Auth
	Store      *apikey.Store
	Log        *zap.SugaredLogger
	Allowed    func(string) bool // nil 表示所有已认证用户都可以创建 Key
	Usage      *usage.Store      // 调用统计存储
	UsageUsers []string          // 唯一有权查看调用大盘的用户
	RateLimit  time.Duration     // 单用户调用间隔，0 表示不展示限流说明
}

// NewConsole 创建主页处理器；Allowed 为 nil 时所有已认证用户都可以创建 Key。
func NewConsole(cfg Config) *Console {
	log := cfg.Log
	if log == nil {
		log = zap.NewNop().Sugar()
	}
	return &Console{
		auth:       cfg.Auth,
		store:      cfg.Store,
		log:        log,
		allowed:    cfg.Allowed,
		usage:      cfg.Usage,
		usageUsers: dedupeUsers(cfg.UsageUsers),
		rateLimit:  cfg.RateLimit,
	}
}

// dedupeUsers 去掉空白与重复的用户名，保持配置顺序。
func dedupeUsers(users []string) []string {
	seen := make(map[string]struct{}, len(users))
	out := make([]string, 0, len(users))
	for _, u := range users {
		u = strings.TrimSpace(u)
		if u == "" {
			continue
		}
		if _, ok := seen[u]; ok {
			continue
		}
		seen[u] = struct{}{}
		out = append(out, u)
	}
	return out
}

// csrfHeader 是管理接口要求的自定义请求头。
// 鉴权身份由网关注入，浏览器无法伪造；但跨站表单仍会带上网关身份，
// 因此写操作额外要求一个跨域无法携带的请求头（CORS 只放行 Authorization）。
const csrfHeader = "X-Requested-With"

// Home 渲染主页：鉴权方式说明 + 连接示例 + 自己的 Key 管理。
// 鉴权方式按实际配置展示，避免页面宣称支持而服务端并未启用。
func (h *Console) Home(c *jin.Context) {
	user, ok := h.identity(c)
	if !ok {
		c.Status(http.StatusUnauthorized)
		c.Writer.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(c.Writer, loginPage)
		return
	}
	data := map[string]any{
		"User":       user,
		"BaseURL":    baseURL(c),
		"MaxPerUser": h.store.MaxPerUser(),
		"CanCreate":  h.canCreate(user),
		// 与 Auth.UserContext 的判定顺序一致，只展示真正启用的方式。
		"ZTEnabled":        h.auth.ZTSecret != "",
		"ZTClaim":          h.auth.ZTUsernameClaim,
		"OAuthEnabled":     h.auth.AccessTokenKey != "",
		"OAuthTTL":         humanTTL(h.auth.OAuthTTLSeconds),
		"StaticTokenCount": len(h.auth.Tokens),
		"AllowAnonymous":   h.auth.AllowAnonymous,
		"CanViewStats":     h.canViewStats(user),
		"RateLimit":        RateLimitLabel(h.rateLimit),
		"RateLimitContact": RateLimitContact,
	}
	c.Writer.Header().Set("Content-Type", "text/html; charset=utf-8")
	c.Writer.Header().Set("Cache-Control", "no-store")
	if err := consoleTemplate.Execute(c.Writer, data); err != nil {
		h.log.Errorw("render console", "error", err)
	}
}

type keyView struct {
	ID         string `json:"id"`
	Prefix     string `json:"prefix"`
	Name       string `json:"name"`
	CreatedAt  string `json:"created_at"`
	LastUsedAt string `json:"last_used_at,omitempty"`
}

// List 返回当前用户的有效 Key（不含明文与哈希）。
func (h *Console) List(c *jin.Context) {
	user, ok := h.identity(c)
	if !ok {
		h.unauthorized(c)
		return
	}
	recs, err := h.store.List(c.Request.Context(), user)
	if err != nil {
		h.fail(c, err)
		return
	}
	views := make([]keyView, 0, len(recs))
	for _, r := range recs {
		v := keyView{ID: r.ID, Prefix: r.Prefix, Name: r.Name, CreatedAt: r.CreatedAt.Format("2006-01-02 15:04")}
		if r.LastUsedAt != nil {
			v.LastUsedAt = r.LastUsedAt.Format("2006-01-02 15:04")
		}
		views = append(views, v)
	}
	_ = render.WriteJSON(c.Writer, map[string]any{"keys": views, "max": h.store.MaxPerUser()})
}

// Create 为用户签发一个新 Key，明文仅在响应中返回一次。
func (h *Console) Create(c *jin.Context) {
	user, ok := h.identity(c)
	if !ok {
		h.unauthorized(c)
		return
	}
	if !h.csrfOK(c) {
		h.writeError(c, http.StatusForbidden, "missing X-Requested-With header")
		return
	}
	if !h.canCreate(user) {
		h.writeError(c, http.StatusForbidden, "this user is not allowed to create API keys")
		return
	}
	var req struct {
		Name string `json:"name"`
	}
	body := http.MaxBytesReader(c.Writer, c.Request.Body, 4<<10)
	if err := json.NewDecoder(body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		h.writeError(c, http.StatusBadRequest, "invalid JSON body")
		return
	}
	key, rec, err := h.store.Create(c.Request.Context(), user, req.Name)
	if errors.Is(err, apikey.ErrTooManyKeys) {
		h.writeError(c, http.StatusConflict, "too many active keys; revoke one first")
		return
	}
	if err != nil {
		h.fail(c, err)
		return
	}
	h.log.Infow("api key issued", "user", user, "key_id", rec.ID, "prefix", rec.Prefix, "name", rec.Name)
	_ = render.WriteJSON(c.Writer, map[string]any{
		"key":        key,
		"id":         rec.ID,
		"prefix":     rec.Prefix,
		"created_at": rec.CreatedAt.Format("2006-01-02 15:04"),
	})
}

// Revoke 撤销当前用户自己的 Key。
func (h *Console) Revoke(c *jin.Context) {
	user, ok := h.identity(c)
	if !ok {
		h.unauthorized(c)
		return
	}
	if !h.csrfOK(c) {
		h.writeError(c, http.StatusForbidden, "missing X-Requested-With header")
		return
	}
	id, _ := c.Params.Get("id")
	done, err := h.store.Revoke(c.Request.Context(), user, strings.TrimSpace(id))
	if err != nil {
		h.fail(c, err)
		return
	}
	if !done {
		h.writeError(c, http.StatusNotFound, "key not found")
		return
	}
	h.log.Infow("api key revoked", "user", user, "key_id", id)
	c.Status(http.StatusNoContent)
}

func (h *Console) identity(c *jin.Context) (string, bool) {
	user, ok := h.auth.UserContext(c.Request.Context(), c.Request.Header.Get("Authorization"), c.Request.Header.Get("X-Zt-Authorization"))
	if !ok || user == "anonymous" {
		return "", false
	}
	return user, true
}

func (h *Console) canCreate(user string) bool {
	if h.allowed == nil {
		return true
	}
	return h.allowed(user)
}

// canViewStats 只有配置在 usage.dashboardUsers 中的用户能查看大盘；大盘本身统计全部用户。
func (h *Console) canViewStats(user string) bool {
	if h.usage == nil {
		return false
	}
	for _, u := range h.usageUsers {
		if u == user {
			return true
		}
	}
	return false
}

// Stats 返回调用大盘：配置用户的今日 / 近 7 天 / 累计次数、每日趋势与工具分布。
// 仅统计工具调用的次数，不含查询目标与返回内容。
func (h *Console) Stats(c *jin.Context) {
	user, ok := h.identity(c)
	if !ok {
		h.unauthorized(c)
		return
	}
	if !h.canViewStats(user) {
		h.writeError(c, http.StatusForbidden, "this user cannot view usage stats")
		return
	}
	h.usage.Flush()
	// 统计覆盖全部调用用户，输出已半匿名化；usageUsers 只决定谁有权查看。
	sum, err := h.usage.Summary(c.Request.Context(), 7, time.Now())
	if err != nil {
		h.fail(c, err)
		return
	}
	_ = render.WriteJSON(c.Writer, sum)
}

func (h *Console) csrfOK(c *jin.Context) bool {
	return strings.EqualFold(strings.TrimSpace(c.Request.Header.Get(csrfHeader)), "sec-risk-console")
}

func (h *Console) unauthorized(c *jin.Context) {
	c.Status(http.StatusUnauthorized)
	_ = render.WriteJSON(c.Writer, map[string]string{"error": ErrUnauthorized.Error()})
}

func (h *Console) writeError(c *jin.Context, status int, msg string) {
	c.Status(status)
	_ = render.WriteJSON(c.Writer, map[string]string{"error": msg})
}

func (h *Console) fail(c *jin.Context, err error) {
	h.log.Errorw("console request failed", "error", err)
	h.writeError(c, http.StatusInternalServerError, "internal error")
}

// baseURL 拼出对外访问的 MCP 地址，用于页面里的连接示例。
func baseURL(c *jin.Context) string {
	return origin(c) + "/ai/mcp"
}

// origin 拼出对外访问的 origin（协议 + 主机），兼容反向代理带来的 X-Forwarded-* 头。
func origin(c *jin.Context) string {
	scheme := "http"
	if p := c.Request.Header.Get("X-Forwarded-Proto"); p != "" {
		scheme = strings.SplitN(p, ",", 2)[0]
	} else if c.Request.TLS != nil {
		scheme = "https"
	}
	host := c.Request.Header.Get("X-Forwarded-Host")
	if host == "" {
		host = c.Request.Host
	}
	return scheme + "://" + host
}

// humanTTL 把秒数转换成便于阅读的有效期，例如 3600 → "1 小时"；0 返回空串。
func humanTTL(seconds int) string {
	if seconds <= 0 {
		return ""
	}
	d := time.Duration(seconds) * time.Second
	switch {
	case d%(24*time.Hour) == 0:
		return fmt.Sprintf("%d 天", d/(24*time.Hour))
	case d%time.Hour == 0:
		return fmt.Sprintf("%d 小时", d/time.Hour)
	default:
		return d.String()
	}
}

// AllowedUsers 把配置里的用户名列表转换成判断函数；空列表表示不限制。
func AllowedUsers(users []string) func(string) bool {
	set := make(map[string]struct{}, len(users))
	for _, u := range users {
		if u = strings.TrimSpace(u); u != "" {
			set[u] = struct{}{}
		}
	}
	if len(set) == 0 {
		return nil
	}
	return func(user string) bool {
		_, ok := set[user]
		return ok
	}
}

const loginPage = `<!doctype html>
<html lang="zh-CN"><head><meta charset="utf-8"><title>sec-risk 鉴权</title>
<meta name="viewport" content="width=device-width,initial-scale=1">
<style>
:root{color-scheme:light dark;--bg:#fff;--fg:#1f2328;--muted:#656d76;--code-bg:#f3f4f6}
@media (prefers-color-scheme:dark){:root{--bg:#0d1117;--fg:#e6edf3;--muted:#8b949e;--code-bg:#21262d}}
body{font-family:system-ui,-apple-system,"PingFang SC",sans-serif;max-width:680px;margin:12vh auto;padding:0 24px;line-height:1.7;color:var(--fg);background:var(--bg)}
.muted{color:var(--muted)}
code{background:var(--code-bg);padding:2px 5px;border-radius:4px}
</style></head>
<body><h1>需要登录</h1>
<p>本页依赖 Zero Trust 网关注入的身份，请通过统一网关地址访问并完成登录。</p>
<p class="muted">如果你是管理员或脚本调用，可在请求头中携带 <code>Authorization: &lt;token&gt;</code>。</p>
</body></html>`

var consoleTemplate = template.Must(template.New("console").Parse(`<!doctype html>
<html lang="zh-CN"><head>
<meta charset="utf-8"><title>sec-risk MCP</title>
<meta name="viewport" content="width=device-width,initial-scale=1">
<style>
:root{
  color-scheme:light dark;
  --bg:#fff;--fg:#1f2328;--muted:#656d76;
  --border:#d0d7de;--border-soft:#e5e7eb;--side-bg:#f6f8fa;
  --code-bg:#f3f4f6;--pre-bg:#f6f8fa;--th-fg:#57606a;
  --btn-bg:#f6f8fa;--btn-fg:#1f2328;
  --accent:#1f6feb;--accent-fg:#fff;--danger:#cf222e;
  --badge-bg:#ddf4ff;--badge-fg:#0969da;
  --ok-bg:#dafbe1;--ok-fg:#1a7f37;
  --off-bg:#eaeef2;--off-fg:#57606a;
  --warn-bg:#fff8c5;--warn-fg:#9a6700;
  --newkey-bg:#dafbe1;--newkey-border:#4ac26b;--newkey-code-bg:#fff;
}
@media (prefers-color-scheme:dark){:root{
  --bg:#0d1117;--fg:#e6edf3;--muted:#8b949e;
  --border:#30363d;--border-soft:#21262d;--side-bg:#010409;
  --code-bg:#262c36;--pre-bg:#161b22;--th-fg:#8b949e;
  --btn-bg:#21262d;--btn-fg:#e6edf3;
  --accent:#388bfd;--accent-fg:#fff;--danger:#f85149;
  --badge-bg:rgba(56,139,253,.18);--badge-fg:#79c0ff;
  --ok-bg:rgba(46,160,67,.18);--ok-fg:#7ee787;
  --off-bg:#21262d;--off-fg:#8b949e;
  --warn-bg:rgba(187,128,9,.18);--warn-fg:#e3b341;
  --newkey-bg:rgba(46,160,67,.12);--newkey-border:#3fb950;--newkey-code-bg:#0d1117;
}}
*{box-sizing:border-box}
body{font-family:system-ui,-apple-system,"PingFang SC",sans-serif;margin:0;color:var(--fg);background:var(--bg);line-height:1.65}
.layout{display:flex;min-height:100vh}
.sidebar{width:212px;flex:none;background:var(--side-bg);border-right:1px solid var(--border);padding:22px 14px;display:flex;flex-direction:column;gap:4px;position:sticky;top:0;height:100vh}
.brand{font-size:16px;font-weight:700;letter-spacing:.2px;padding:0 10px 2px}
.who{font-size:12px;color:var(--muted);padding:0 10px 16px;border-bottom:1px solid var(--border-soft);margin-bottom:12px;word-break:break-all}
.nav{font:inherit;font-size:14px;text-align:left;padding:9px 10px;border-radius:7px;border:1px solid transparent;background:none;color:var(--fg);cursor:pointer}
.nav:hover{background:var(--btn-bg);border-color:var(--border-soft)}
.nav.active{background:var(--accent);border-color:var(--accent);color:var(--accent-fg)}
.sidebar .foot{margin-top:auto;font-size:11px;color:var(--muted);padding:0 10px}
.content{flex:1;min-width:0;padding:34px 40px 64px;max-width:980px}
h1{font-size:23px;margin:0 0 6px}
h2{font-size:17px;margin:28px 0 10px;border-bottom:1px solid var(--border);padding-bottom:6px}
h3{font-size:15px;margin:22px 0 8px}
p{margin:8px 0}
.muted{color:var(--muted)}
.card h2{margin-top:0}
.cards{display:grid;grid-template-columns:repeat(auto-fit,minmax(280px,1fr));gap:14px;margin:16px 0}
.card{border:1px solid var(--border);border-radius:10px;padding:16px 18px;background:var(--bg)}
.card.stat{padding:14px 16px}
.card .num{font-size:26px;font-weight:700;line-height:1.2}
.card .sub{font-size:12px;color:var(--muted)}
code,pre{font-family:ui-monospace,SFMono-Regular,Menlo,monospace}
code{background:var(--code-bg);padding:2px 5px;border-radius:4px;font-size:.92em}
pre{background:var(--pre-bg);border:1px solid var(--border);border-radius:8px;padding:12px 14px;overflow-x:auto;font-size:13px;line-height:1.55}
ol,ul{padding-left:22px;margin:8px 0}
li{margin:4px 0}
table{border-collapse:collapse;width:100%;font-size:14px}
th,td{text-align:left;padding:8px 10px;border-bottom:1px solid var(--border-soft);vertical-align:top}
th{font-weight:600;color:var(--th-fg)}
button{font:inherit;padding:5px 12px;border-radius:6px;border:1px solid var(--border);background:var(--btn-bg);color:var(--btn-fg);cursor:pointer}
button.primary{background:var(--accent);border-color:var(--accent);color:var(--accent-fg)}
button.link{border:none;background:none;color:var(--danger);padding:0 4px}
button.link.accent{color:var(--accent)}
button:disabled{opacity:.5;cursor:not-allowed}
input{font:inherit;padding:5px 9px;border:1px solid var(--border);border-radius:6px;background:var(--bg);color:var(--fg)}
input::placeholder{color:var(--muted)}
.row{display:flex;gap:8px;align-items:center;flex-wrap:wrap;margin:12px 0}
.newkey{background:var(--newkey-bg);border:1px solid var(--newkey-border);border-radius:8px;padding:12px;margin-top:12px;display:none}
.newkey code{background:var(--newkey-code-bg);font-size:13px;word-break:break-all}
.badge{display:inline-block;font-size:12px;padding:1px 8px;border-radius:999px;background:var(--badge-bg);color:var(--badge-fg);white-space:nowrap;vertical-align:middle}
.badge.ok{background:var(--ok-bg);color:var(--ok-fg)}
.badge.off{background:var(--off-bg);color:var(--off-fg)}
.badge.warn{background:var(--warn-bg);color:var(--warn-fg)}
#msg{color:var(--danger);margin-left:8px}
.bars{background:var(--pre-bg);border:1px solid var(--border);border-radius:8px;padding:12px 14px;margin:10px 0 16px}
.bars .title{font-size:13px;font-weight:600}
.bars .title .muted{font-weight:400}
.bar-row{display:flex;align-items:flex-end;gap:10px;height:104px;margin-top:10px}
.bar{flex:1;height:100%;display:flex;flex-direction:column;justify-content:flex-end;align-items:center;gap:4px;min-width:0}
.bar i{display:block;width:100%;background:var(--accent);border-radius:4px 4px 0 0;min-height:2px}
.bar b{font-size:11px;font-weight:600}
.bar span{font-size:11px;color:var(--muted);white-space:nowrap}
@media (max-width:760px){
  .layout{display:block}
  .sidebar{width:auto;height:auto;position:static;flex-direction:row;flex-wrap:wrap;align-items:center;padding:12px 14px}
  .brand{padding:0 6px}.who{display:none;border:none;margin:0;padding:0}
  .sidebar .foot{display:none}
  .nav{padding:6px 10px}
  .content{padding:22px 18px 56px}
}
</style></head><body>
<div class="layout">
<aside class="sidebar">
  <div class="brand">sec-risk MCP</div>
  <div class="who">当前身份：<strong>{{.User}}</strong></div>
  <button class="nav active" data-panel="guide">使用说明</button>
  <button class="nav" data-panel="keys">生成 API Key</button>
  {{if .CanViewStats}}<button class="nav" data-panel="stats">调用大盘</button>{{end}}
  <div class="foot">安全风控 MCP 服务</div>
</aside>

<main class="content">

<section id="panel-guide">
<h1>使用说明</h1>
<p class="muted">sec-risk 把风控数据源封装成 6 个 MCP 工具（账号 / 设备 / 号码 / IP / URL 风险 + ping），在 Ducc 或 Claude Code 中直接用自然语言调用。先选一种鉴权方式，再把服务加进客户端。</p>
{{if .RateLimit}}
<div class="card" style="margin:16px 0">
<h2>调用频率限制 <span class="badge warn">全局</span></h2>
<p>为避免上游风控服务压力过大，服务端对每个用户做了全局频率控制：<strong>{{.RateLimit}}</strong>（<code>ping</code> 除外），超出时工具直接返回“调用过于频繁”的提示，不会发起查询。</p>
<p>确实需要更高调用频率（例如批量脚本或压测），请联系 <strong>{{.RateLimitContact}}</strong> 申请调整。</p>
</div>
{{end}}

<div class="cards">
<div class="card">
<h2>方案一 · API Key <span class="badge ok">推荐</span></h2>
<p>长期有效、可随时撤销，适合脚本与多人共用的机器。</p>
<ol>
<li>点左侧「生成 API Key」，复制 <code>sk-…</code>（只显示一次）。</li>
<li>把服务加进客户端：</li>
</ol>
<pre># Ducc
ducc mcp add --transport http sec-risk {{.BaseURL}} \
  --header "Authorization: sk-…"

# Claude Code
claude mcp add --transport http sec-risk {{.BaseURL}} \
  --header "Authorization: sk-…"</pre>
<p class="muted">也可以直接写配置文件（<code>~/.claude.json</code> 或项目里的 <code>.mcp.json</code>）：</p>
<pre>{
  "mcpServers": {
    "sec-risk": {
      "type": "http",
      "url": "{{.BaseURL}}",
      "headers": { "Authorization": "sk-…" }
    }
  }
}</pre>
</div>

<div class="card">
<h2>方案二 · OAuth 登录 {{if .OAuthEnabled}}<span class="badge ok">已启用</span>{{else}}<span class="badge off">未启用</span>{{end}}</h2>
{{if .OAuthEnabled}}
<p>不用生成 Key：浏览器走一次 Zero Trust 登录，access token 由客户端自动携带{{if .OAuthTTL}}，有效期 {{.OAuthTTL}}{{end}}。</p>
<pre>ducc mcp add --transport http sec-risk {{.BaseURL}}
ducc mcp login sec-risk

# Claude Code
claude mcp add --transport http sec-risk {{.BaseURL}}
claude mcp login sec-risk</pre>
<p class="muted">浏览器完成登录后回调 <code>http://localhost:&lt;port&gt;</code>；token 过期后重新执行 <code>login</code> 即可。多账号时加 <code>--username &lt;你的账号&gt;</code>。</p>
{{else}}
<p class="muted">服务端未启用 OAuth，请使用方案一。</p>
{{end}}
</div>
</div>

<h2>在 Ducc / Claude Code 里怎么用</h2>
<ol>
<li>确认连接：<code>ducc mcp list --username &lt;你的账号&gt;</code>，列表里出现 <code>sec-risk … ✓ Connected</code>。</li>
<li>直接用自然语言提需求，Agent 会自动选工具，例如：
<pre>用 sec-risk 查一下 uid 1234567 的账号风险
查一下 IP 1.2.3.4 的归属地和风险
这个链接安全吗：https://example.com/x</pre></li>
<li>工具名（一次只查一个目标）：<code>account-risk-query</code>、<code>device-risk-query</code>、<code>phone-risk-query</code>、<code>ip-risk-query</code>、<code>url-safety-check</code>、<code>ping</code>。</li>
<li>结果显示风险标签与基础属性；<code>unknown</code> 表示查询失败或无数据，不代表安全。</li>
</ol>

<h2>常见问题</h2>
<table>
<tr><th>现象</th><th>处理</th></tr>
<tr><td>401 unauthorized</td><td>Key 已撤销或复制不完整；重新生成一个。</td></tr>
<tr><td>浏览器打开本页 302</td><td>需通过 Zero Trust 网关地址访问并完成登录。</td></tr>
<tr><td>工具返回 unknown</td><td>查询失败或无数据，不代表安全。</td></tr>
<tr><td>连接显示 Failed</td><td>检查服务地址是否带 <code>/ai/mcp</code>，以及 token 是否有效。</td></tr>
</table>

<p class="muted" style="margin-top:24px">当前服务地址：<code>{{.BaseURL}}</code>{{if .StaticTokenCount}} · 另有 {{.StaticTokenCount}} 个管理员分发的静态 token 可用{{end}}</p>
</section>

<section id="panel-keys" hidden>
<h1>生成 API Key</h1>
<p class="muted">Key 只显示一次；撤销后使用该 Key 的客户端立即失去访问权限。额度：<span id="keycount">0</span>/{{.MaxPerUser}}。</p>
<div class="row">
<input id="keyname" placeholder="用途备注（可选，如 laptop-ducc）" size="32" maxlength="64">
<button class="primary" id="create"{{if not .CanCreate}} disabled{{end}}>生成 Key</button>
<span id="msg"></span>
</div>
{{if not .CanCreate}}<p class="muted">当前账号不在 <code>mcp.apiKeys.allowedUsers</code> 白名单中，只能查看和撤销已有的 Key。</p>{{end}}
<div class="newkey" id="newkey">新 Key（请立即复制，关闭后无法再查看）：<br>
<code id="newkeyval"></code> <button class="link accent" id="copykey">复制</button></div>
<table><thead><tr><th>前缀</th><th>备注</th><th>创建时间</th><th>最近使用</th><th></th></tr></thead>
<tbody id="keys"><tr><td colspan="5" class="muted">加载中…</td></tr></tbody></table>
<p class="muted">单次鉴权结果缓存 30 秒，最近使用时间每 5 分钟更新一次。</p>
</section>

{{if .CanViewStats}}
<section id="panel-stats" hidden>
<h1>调用大盘</h1>
<p class="muted">按天聚合全部用户的工具调用次数与鉴权方式（按累计次数取前 200）。用户名已半匿名化（保留前两位 + 哈希后缀），同一账号每次显示一致。不记录查询目标与返回内容。</p>
<div class="cards" id="statcards"><div class="card muted">加载中…</div></div>

<h2>调用方式与高频用户</h2>
<div class="cards" id="statmethods"><div class="card muted">加载中…</div></div>

<h2>近 7 天调用</h2>
<div id="statbars"><p class="muted">加载中…</p></div>

<h2>工具调用习惯</h2>
<table><thead><tr><th>用户</th><th>工具</th><th>次数</th></tr></thead>
<tbody id="statstools"><tr><td colspan="3" class="muted">加载中…</td></tr></tbody></table>
<p class="muted">按用户内调用次数降序。只统计调用次数与鉴权方式，不记录查询目标与返回内容。</p>
<p class="muted" id="statstime"></p>
</section>
{{end}}

</main>
</div>

<script>
const H = {"Content-Type": "application/json", "X-Requested-With": "sec-risk-console"};
const $ = id => document.getElementById(id);
const esc = s => String(s).replace(/[&<>"']/g, c => ({"&":"&amp;","<":"&lt;",">":"&gt;",'"':"&quot;","'":"&#39;"}[c]));

// 左侧导航切换面板
document.querySelectorAll(".nav").forEach(b => b.onclick = () => {
  document.querySelectorAll(".nav").forEach(x => x.classList.toggle("active", x === b));
  document.querySelectorAll(".content > section").forEach(s => s.hidden = s.id !== "panel-" + b.dataset.panel);
  if (b.dataset.panel === "stats") loadStats();
});

function setCount(n) { $("keycount").textContent = n; }

async function loadKeys() {
  const r = await fetch("/console/api/keys", {credentials: "same-origin"});
  if (!r.ok) { $("keys").innerHTML = '<tr><td colspan="5" class="muted">加载失败（' + r.status + '）</td></tr>'; return; }
  const data = await r.json();
  setCount((data.keys || []).length);
  if (!data.keys || !data.keys.length) {
    $("keys").innerHTML = '<tr><td colspan="5" class="muted">还没有 Key，点上面的按钮生成一个</td></tr>';
    return;
  }
  $("keys").innerHTML = data.keys.map(k =>
    '<tr><td><code>' + esc(k.prefix) + '…</code></td>' +
    '<td>' + (k.name ? esc(k.name) : '<span class="muted">—</span>') + '</td>' +
    '<td>' + esc(k.created_at) + '</td>' +
    '<td>' + (k.last_used_at ? esc(k.last_used_at) : '<span class="muted">未使用</span>') + '</td>' +
    '<td><button class="link" data-id="' + esc(k.id) + '">撤销</button></td></tr>').join("");
  $("keys").querySelectorAll("button[data-id]").forEach(b => b.onclick = () => revoke(b.dataset.id));
}

async function createKey() {
  $("msg").textContent = "";
  const r = await fetch("/console/api/keys", {method: "POST", headers: H, credentials: "same-origin",
    body: JSON.stringify({name: $("keyname").value.trim()})});
  if (!r.ok) { const e = await r.json().catch(() => ({})); $("msg").textContent = e.error || ("HTTP " + r.status); return; }
  const data = await r.json();
  $("newkeyval").textContent = data.key;
  $("newkey").style.display = "block";
  $("keyname").value = "";
  loadKeys();
}

async function revoke(id) {
  if (!confirm("撤销后使用该 Key 的客户端会立即失去访问权限，确定？")) return;
  const r = await fetch("/console/api/keys/" + encodeURIComponent(id) + "/revoke", {method: "POST", headers: H, credentials: "same-origin"});
  if (!r.ok) { const e = await r.json().catch(() => ({})); $("msg").textContent = e.error || ("HTTP " + r.status); }
  loadKeys();
}

async function loadStats() {
  const r = await fetch("/console/api/stats", {credentials: "same-origin"});
  if (!r.ok) { $("statcards").innerHTML = '<div class="card muted">加载失败（' + r.status + '）</div>'; return; }
  const d = await r.json();

  const daily = d.daily || {};
  const METHOD_LABEL = {apikey: "API Key", oauth: "OAuth Token", zt: "Zero Trust", static: "共享 Token"};
  const methodName = m => METHOD_LABEL[m] || m;

  // 用户使用频次：今日 / 近 7 天 / 累计，并给出日均与峰值。
  const o = d.overall || {};
  let cards = '<div class="card stat"><div class="sub">今日调用（合计）</div><div class="num">' + (o.today || 0) + '</div></div>' +
    '<div class="card stat"><div class="sub">近 7 天（合计）</div><div class="num">' + (o.last7 || 0) + '</div>' +
    '<div class="sub">日均 ' + ((o.last7 || 0) / 7).toFixed(1) + ' 次</div></div>' +
    '<div class="card stat"><div class="sub">累计调用（合计）</div><div class="num">' + (o.total || 0) + '</div></div>';
  (d.users || []).forEach(u => {
    const pts = daily[u.user] || [];
    const peak = pts.length ? Math.max(...pts.map(p => p.count)) : 0;
    const methods = (u.methods || []).map(m => methodName(m.method) + ' ' + m.count).join(' · ');
    cards += '<div class="card stat"><div class="sub">' + esc(u.user) + ' · 今日 / 近 7 天 / 累计</div>' +
      '<div class="num">' + u.today + ' <span class="muted" style="font-size:16px">/ ' + u.last7 + ' / ' + u.total + '</span></div>' +
      '<div class="sub">日均 ' + (u.last7 / 7).toFixed(1) + ' 次 · 峰值 ' + peak + ' 次/日</div>' +
      '<div class="sub">' + (methods ? '方式：' + esc(methods) : '暂无调用记录') + '</div>' +
      '<div class="sub">' + (u.last_at ? '最近调用 ' + esc(u.last_at) : '') + '</div></div>';
  });
  $("statcards").innerHTML = cards;

  // 调用方式：各方式的累计次数与调用最多的用户。
  const methodTotal = {};
  (d.users || []).forEach(u => (u.methods || []).forEach(m => { methodTotal[m.method] = (methodTotal[m.method] || 0) + m.count; }));
  const tops = d.top || [];
  let mcards = "";
  ["apikey", "oauth", "zt", "static"].forEach(m => {
    const hit = tops.find(t => t.method === m);
    if (!hit) return;
    mcards += '<div class="card stat"><div class="sub">' + methodName(m) + ' · 累计 ' + (methodTotal[m] || 0) + ' 次</div>' +
      '<div class="num">' + esc(hit.user) + '</div>' +
      '<div class="sub">该方式调用最多：' + hit.count + ' 次</div></div>';
  });
  $("statmethods").innerHTML = mcards || '<div class="card muted">还没有调用记录。</div>';

  let bars = "";
  (d.users || []).forEach(u => {
    const pts = daily[u.user] || [];
    if (!pts.length) return;
    const max = Math.max(1, ...pts.map(p => p.count));
    bars += '<div class="bars"><div class="title">' + esc(u.user) + ' <span class="muted">近 7 天：' + u.last7 + ' 次</span></div><div class="bar-row">' +
      pts.map(p => {
        const h = Math.round(p.count / max * 78);
        return '<div class="bar" title="' + esc(p.day) + '：' + p.count + ' 次"><b>' + p.count + '</b><i style="height:' + (p.count ? Math.max(h, 3) : 2) + 'px;' + (p.count ? '' : 'background:var(--border)') + '"></i><span>' + esc(p.day.slice(5)) + '</span></div>';
      }).join("") + '</div></div>';
  });
  $("statbars").innerHTML = bars || '<p class="muted">近 7 天没有调用记录。</p>';

  let rows = "";
  (d.users || []).forEach(u => {
    if (!u.tools || !u.tools.length) {
      rows += '<tr><td>' + esc(u.user) + '</td><td class="muted">—</td><td>0</td></tr>';
      return;
    }
    u.tools.forEach(t => {
      rows += '<tr><td>' + esc(u.user) + '</td><td><code>' + esc(t.tool) + '</code></td><td>' + t.count + '</td></tr>';
    });
  });
  $("statstools").innerHTML = rows;
  $("statstime").textContent = d.generated_at ? "统计时间：" + d.generated_at : "";
}

$("create").onclick = createKey;
$("copykey").onclick = () => navigator.clipboard.writeText($("newkeyval").textContent);
loadKeys();
</script>
</body></html>`))
