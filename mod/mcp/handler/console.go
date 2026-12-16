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
	"github.com/juanjiTech/jin"
	"github.com/juanjiTech/jin/render"
	"go.uber.org/zap"
)

// Console 是自助 API Key 的主页与管理接口。
// 身份来自 Zero Trust 网关注入的 X-Zt-Authorization（或配置的静态 token / OAuth token），
// 任何已认证用户只能查看、创建和撤销自己的 Key。
type Console struct {
	auth    *Auth
	store   *apikey.Store
	log     *zap.SugaredLogger
	allowed func(string) bool
}

// NewConsole 创建主页处理器；allowed 为 nil 时所有已认证用户都可以创建 Key。
func NewConsole(auth *Auth, store *apikey.Store, log *zap.SugaredLogger, allowed func(string) bool) *Console {
	if log == nil {
		log = zap.NewNop().Sugar()
	}
	return &Console{auth: auth, store: store, log: log, allowed: allowed}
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
  --border:#d0d7de;--border-soft:#e5e7eb;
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
  --border:#30363d;--border-soft:#21262d;
  --code-bg:#262c36;--pre-bg:#161b22;--th-fg:#8b949e;
  --btn-bg:#21262d;--btn-fg:#e6edf3;
  --accent:#388bfd;--accent-fg:#fff;--danger:#f85149;
  --badge-bg:rgba(56,139,253,.18);--badge-fg:#79c0ff;
  --ok-bg:rgba(46,160,67,.18);--ok-fg:#7ee787;
  --off-bg:#21262d;--off-fg:#8b949e;
  --warn-bg:rgba(187,128,9,.18);--warn-fg:#e3b341;
  --newkey-bg:rgba(46,160,67,.12);--newkey-border:#3fb950;--newkey-code-bg:#0d1117;
}}
body{font-family:system-ui,-apple-system,"PingFang SC",sans-serif;max-width:900px;margin:40px auto;padding:0 24px;line-height:1.65;color:var(--fg);background:var(--bg)}
h1{font-size:26px;margin-bottom:4px}
h2{font-size:18px;margin-top:32px;border-bottom:1px solid var(--border);padding-bottom:6px}
.muted{color:var(--muted)}
code,pre{font-family:ui-monospace,SFMono-Regular,Menlo,monospace}
code{background:var(--code-bg);padding:2px 5px;border-radius:4px;font-size:.92em}
pre{background:var(--pre-bg);border:1px solid var(--border);border-radius:8px;padding:12px 14px;overflow-x:auto;font-size:13px}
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
.row{display:flex;gap:8px;align-items:center;flex-wrap:wrap;margin:10px 0}
.newkey{background:var(--newkey-bg);border:1px solid var(--newkey-border);border-radius:8px;padding:12px;margin-top:12px;display:none}
.newkey code{background:var(--newkey-code-bg);font-size:13px;word-break:break-all}
.badge{display:inline-block;font-size:12px;padding:1px 8px;border-radius:999px;background:var(--badge-bg);color:var(--badge-fg);white-space:nowrap}
.badge.ok{background:var(--ok-bg);color:var(--ok-fg)}
.badge.off{background:var(--off-bg);color:var(--off-fg)}
.badge.warn{background:var(--warn-bg);color:var(--warn-fg)}
#msg{color:var(--danger);margin-left:8px}
</style></head><body>
<h1>sec-risk MCP</h1>
<p class="muted">安全风控 MCP 服务 · 当前身份：<strong>{{.User}}</strong></p>

<h2>支持的鉴权方式</h2>
<p class="muted">多种方式共存，客户端任选其一；除 Zero Trust 外都放在 <code>Authorization</code> 头里。</p>
<table>
<tr><th>方式</th><th>请求头</th><th>说明</th><th>状态</th></tr>
<tr><td>API Key（本页签发）</td><td><code>Authorization: sk-…</code><br><span class="muted">也接受 <code>Bearer sk-…</code></span></td><td>自助生成、可随时撤销，与静态 token 使用同一个头</td><td><span class="badge ok">已启用</span></td></tr>
<tr><td>Zero Trust</td><td><code>X-Zt-Authorization: &lt;jwt&gt;</code></td><td>网关注入并验签（HS256，claim <code>{{if .ZTClaim}}{{.ZTClaim}}{{else}}username{{end}}</code>），浏览器访问自动带上</td><td>{{if .ZTEnabled}}<span class="badge ok">已启用</span>{{else}}<span class="badge off">未配置 ztSecret</span>{{end}}</td></tr>
<tr><td>OAuth access token</td><td><code>Authorization: Bearer &lt;jwt&gt;</code></td><td>浏览器授权后由客户端自动换取，<code>sub</code> 为用户名{{if .OAuthTTL}}，有效期 {{.OAuthTTL}}{{end}}</td><td>{{if .OAuthEnabled}}<span class="badge ok">已启用</span>{{else}}<span class="badge off">未启用 oauth</span>{{end}}</td></tr>
<tr><td>静态 token</td><td><code>Authorization: &lt;token&gt;</code></td><td>管理员在 <code>config.yaml</code> 的 <code>mcp.tokens</code> 中分发</td><td>{{if .StaticTokenCount}}<span class="badge ok">{{.StaticTokenCount}} 个</span>{{else}}<span class="badge off">未配置</span>{{end}}</td></tr>
{{if .AllowAnonymous}}<tr><td>匿名</td><td>—</td><td>allowAnonymous 已开启，仅建议本地开发</td><td><span class="badge warn">已开启</span></td></tr>{{end}}
</table>

<h2>我的 API Key <span class="muted" style="font-size:14px;font-weight:400">（<span id="keycount">0</span>/{{.MaxPerUser}}）</span></h2>
<p class="muted">明文只在创建时显示一次；撤销立即生效，使用该 Key 的客户端会马上失去访问权限。单次鉴权结果缓存 30 秒，最近使用时间每 5 分钟更新一次。</p>
<div class="row">
<input id="keyname" placeholder="用途备注（可选，如 laptop-claude）" size="34" maxlength="64">
<button class="primary" id="create"{{if not .CanCreate}} disabled{{end}}>生成 Key</button>
<span id="msg"></span>
</div>
{{if not .CanCreate}}<p class="muted">当前账号不在 <code>mcp.apiKeys.allowedUsers</code> 白名单中，只能查看和撤销已有的 Key。</p>{{end}}
<div class="newkey" id="newkey">新 Key（请立即复制，关闭后无法再查看）：<br>
<code id="newkeyval"></code> <button class="link accent" id="copykey">复制</button></div>
<table><thead><tr><th>前缀</th><th>备注</th><th>创建时间</th><th>最近使用</th><th></th></tr></thead>
<tbody id="keys"><tr><td colspan="5" class="muted">加载中…</td></tr></tbody></table>

<h2>接入示例</h2>
<p class="muted">把 <code>&lt;key&gt;</code> 换成本页生成的 Key；Key 与静态 token 使用同一个请求头，二者可共存。</p>
<pre># 健康自检（返回你的用户名与各数据源状态）
curl -s -H "Authorization: &lt;key&gt;" {{.BaseURL}}/status

# Claude Code：直接添加 MCP server
claude mcp add --transport http sec-risk {{.BaseURL}} --header "Authorization: &lt;key&gt;"

# 安装插件时填写
#   服务地址：{{.BaseURL}}
#   访问 token：&lt;key&gt;</pre>

<script>
const H = {"Content-Type": "application/json", "X-Requested-With": "sec-risk-console"};
const $ = id => document.getElementById(id);
const esc = s => String(s).replace(/[&<>"']/g, c => ({"&":"&amp;","<":"&lt;",">":"&gt;",'"':"&quot;","'":"&#39;"}[c]));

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

$("create").onclick = createKey;
$("copykey").onclick = () => navigator.clipboard.writeText($("newkeyval").textContent);
loadKeys();
</script>
</body></html>`))
