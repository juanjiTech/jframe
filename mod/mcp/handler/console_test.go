package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt"
	"github.com/juanjiTech/jframe/mod/mcp/apikey"
	"github.com/juanjiTech/jframe/mod/mcp/usage"
	"github.com/juanjiTech/jin"
	"go.uber.org/zap"
)

// newConsoleServer 构造一个带 Zero Trust 身份、启用 SQLite Key 存储的主页测试服务。
func newConsoleServer(t *testing.T) (*jin.Engine, *apikey.Store, string) {
	t.Helper()
	store, err := apikey.Open(apikey.Config{Path: filepath.Join(t.TempDir(), "keys.db"), MaxPerUser: 2})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	auth := &Auth{Tokens: map[string]string{"static": "script"}, ZTSecret: testZTSecret, APIKeys: store}
	console := NewConsole(Config{Auth: auth, Store: store, Log: zap.NewNop().Sugar()})

	r := jin.New()
	r.GET("/console", console.Home)
	r.GET("/console/api/keys", console.List)
	r.POST("/console/api/keys", console.Create)
	r.POST("/console/api/keys/:id/revoke", console.Revoke)

	zt := ztJWT(t, testZTSecret, mapClaims("alice@baidu.com"))
	return r, store, zt
}

// mapClaims 构造一个只带用户名的 Zero Trust claim。
func mapClaims(username string) jwt.MapClaims {
	return jwt.MapClaims{"iss": "zt", "username": username}
}

func doJSON(t *testing.T, r *jin.Engine, method, path, zt, body string) *httptest.ResponseRecorder {
	t.Helper()
	var rd *strings.Reader
	if body == "" {
		rd = strings.NewReader("")
	} else {
		rd = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, rd)
	if zt != "" {
		req.Header.Set("X-Zt-Authorization", zt)
	}
	if method == http.MethodPost {
		req.Header.Set("X-Requested-With", "sec-risk-console")
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

func TestConsoleRequiresIdentity(t *testing.T) {
	r, _, _ := newConsoleServer(t)
	if rec := doJSON(t, r, http.MethodGet, "/console", "", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("匿名访问主页 = %d", rec.Code)
	}
	if rec := doJSON(t, r, http.MethodGet, "/console/api/keys", "", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("匿名列 key = %d", rec.Code)
	}
}

func TestConsoleCreateListRevoke(t *testing.T) {
	r, store, zt := newConsoleServer(t)

	rec := doJSON(t, r, http.MethodPost, "/console/api/keys", zt, `{"name":"laptop"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("create = %d %s", rec.Code, rec.Body.String())
	}
	var created struct {
		Key    string `json:"key"`
		ID     string `json:"id"`
		Prefix string `json:"prefix"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode: %v %s", err, rec.Body.String())
	}
	// 生成的 key 立刻能用于 MCP 鉴权，并且用户名是 ZT 身份。
	if user, ok := store.Verify(t.Context(), created.Key); !ok || user != "alice" {
		t.Fatalf("新 key 校验 = %q, %v", user, ok)
	}

	rec = doJSON(t, r, http.MethodGet, "/console/api/keys", zt, "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), created.Prefix) {
		t.Fatalf("list = %d %s", rec.Code, rec.Body.String())
	}
	// 列表不返回明文。
	if strings.Contains(rec.Body.String(), created.Key) {
		t.Fatal("列表泄露了明文 key")
	}

	rec = doJSON(t, r, http.MethodPost, "/console/api/keys/"+created.ID+"/revoke", zt, "")
	if rec.Code != http.StatusNoContent {
		t.Fatalf("revoke = %d %s", rec.Code, rec.Body.String())
	}
	if _, ok := store.Verify(t.Context(), created.Key); ok {
		t.Fatal("撤销后 key 仍有效")
	}
}

func TestConsoleHomeRenders(t *testing.T) {
	r, _, zt := newConsoleServer(t)
	rec := doJSON(t, r, http.MethodGet, "/console", zt, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("home = %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{"alice", "Authorization: sk-", "/ai/mcp", "/console/api/keys"} {
		if !strings.Contains(body, want) {
			t.Errorf("主页缺少 %q", want)
		}
	}
	// 页面结构：左侧导航 + 两套鉴权方案；OAuth 未启用时明确标注。
	for _, want := range []string{"使用说明", "生成 API Key", "方案一 · API Key", "方案二 · OAuth 登录", `badge off">未启用`} {
		if !strings.Contains(body, want) {
			t.Errorf("主页缺少 %q", want)
		}
	}
	// 未配置 usage 时不应出现大盘入口。
	if strings.Contains(body, "调用大盘") {
		t.Error("未启用 usage 时不应展示大盘导航")
	}
	if !strings.Contains(body, `id="keycount">0</span>/2`) {
		t.Errorf("主页应显示 Key 用量 0/2")
	}
	if strings.Contains(body, "anonymous") {
		t.Error("未启用匿名时不应展示")
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Errorf("content-type = %q", ct)
	}
}

func TestConsoleRejectsMissingCSRFHeader(t *testing.T) {
	r, _, zt := newConsoleServer(t)
	req := httptest.NewRequest(http.MethodPost, "/console/api/keys", strings.NewReader(`{}`))
	req.Header.Set("X-Zt-Authorization", zt)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("缺少 X-Requested-With 应拒绝，得到 %d", rec.Code)
	}
}

func TestConsoleKeyLimit(t *testing.T) {
	r, _, zt := newConsoleServer(t) // maxPerUser = 2
	for i := 0; i < 2; i++ {
		if rec := doJSON(t, r, http.MethodPost, "/console/api/keys", zt, `{}`); rec.Code != http.StatusOK {
			t.Fatalf("create %d = %d", i, rec.Code)
		}
	}
	if rec := doJSON(t, r, http.MethodPost, "/console/api/keys", zt, `{}`); rec.Code != http.StatusConflict {
		t.Fatalf("超过上限应 409，得到 %d", rec.Code)
	}
}

func TestConsoleAllowedUsers(t *testing.T) {
	store, err := apikey.Open(apikey.Config{Path: filepath.Join(t.TempDir(), "keys.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	auth := &Auth{ZTSecret: testZTSecret, APIKeys: store}
	console := NewConsole(Config{Auth: auth, Store: store, Allowed: AllowedUsers([]string{"alice"})})
	r := jin.New()
	r.POST("/console/api/keys", console.Create)

	alice := ztJWT(t, testZTSecret, mapClaims("alice@baidu.com"))
	if rec := doJSON(t, r, http.MethodPost, "/console/api/keys", alice, `{}`); rec.Code != http.StatusOK {
		t.Fatalf("允许的用户应能创建，得到 %d %s", rec.Code, rec.Body.String())
	}
	bob := ztJWT(t, testZTSecret, mapClaims("bob@baidu.com"))
	if rec := doJSON(t, r, http.MethodPost, "/console/api/keys", bob, `{}`); rec.Code != http.StatusForbidden {
		t.Fatalf("不在白名单的用户应 403，得到 %d", rec.Code)
	}
}

func TestConsoleStatsOnlyForDashboardUsers(t *testing.T) {
	auth := &Auth{Tokens: map[string]string{"static": "script"}, ZTSecret: testZTSecret}
	store, err := apikey.Open(apikey.Config{Path: filepath.Join(t.TempDir(), "keys2.db"), MaxPerUser: 2})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	us, err := usage.Open(usage.Config{Path: filepath.Join(t.TempDir(), "usage.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = us.Close() })
	us.Record("alice@baidu.com", "ping", "apikey")
	us.Record("alice", "account-risk-query", "oauth")
	us.Flush()

	console := NewConsole(Config{Auth: auth, Store: store, Usage: us, UsageUsers: []string{"alice", "qianyicheng"}})
	r := jin.New()
	r.GET("/console", console.Home)
	r.GET("/console/api/stats", console.Stats)

	alice := ztJWT(t, testZTSecret, mapClaims("alice@baidu.com"))
	rec := doJSON(t, r, http.MethodGet, "/console/api/stats", alice, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("stats = %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	// 大盘统计全部用户，用户名半匿名化。
	for _, want := range []string{`"user":"al***`, `"tool":"ping"`, `"today":2`, `"method":"apikey"`, `"top"`} {
		if !strings.Contains(body, want) {
			t.Errorf("stats missing %q: %s", want, body)
		}
	}
	if strings.Contains(body, `"user":"alice"`) {
		t.Error("stats leaked the plain username")
	}
	bob := ztJWT(t, testZTSecret, mapClaims("bob@baidu.com"))
	if rec := doJSON(t, r, http.MethodGet, "/console/api/stats", bob, ""); rec.Code != http.StatusForbidden {
		t.Fatalf("non-dashboard user should be 403, got %d", rec.Code)
	}
	if rec := doJSON(t, r, http.MethodGet, "/console/api/stats", "", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous should be 401, got %d", rec.Code)
	}
	if rec := doJSON(t, r, http.MethodGet, "/console", bob, ""); strings.Contains(rec.Body.String(), "CanViewStats") {
		t.Error("bob should not get stats panel")
	}
	if rec := doJSON(t, r, http.MethodGet, "/console", alice, ""); !strings.Contains(rec.Body.String(), "panel-stats") {
		t.Error("alice should get stats panel")
	}
}

func TestConsoleShowsRateLimitNotice(t *testing.T) {
	store, err := apikey.Open(apikey.Config{Path: filepath.Join(t.TempDir(), "keys3.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	auth := &Auth{Tokens: map[string]string{"static": "script"}, ZTSecret: testZTSecret, APIKeys: store}
	// 未启用限流时不展示说明。
	off := NewConsole(Config{Auth: auth, Store: store})
	r := jin.New()
	r.GET("/console", off.Home)
	zt := ztJWT(t, testZTSecret, mapClaims("alice@baidu.com"))
	if body := doJSON(t, r, http.MethodGet, "/console", zt, "").Body.String(); strings.Contains(body, "调用频率限制") {
		t.Error("rate limit notice should be hidden when disabled")
	}
	// 启用时展示间隔与联系人。
	on := NewConsole(Config{Auth: auth, Store: store, RateLimit: 5 * time.Second})
	r2 := jin.New()
	r2.GET("/console", on.Home)
	body := doJSON(t, r2, http.MethodGet, "/console", zt, "").Body.String()
	for _, want := range []string{"调用频率限制", "每个用户每 5 秒 1 次", RateLimitContact, "ping</code> 除外"} {
		if !strings.Contains(body, want) {
			t.Errorf("console missing %q", want)
		}
	}
}
