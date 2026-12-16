package modList

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt"
	"github.com/juanjiTech/jframe/conf"
	"github.com/juanjiTech/jframe/core/kernel"
	"github.com/juanjiTech/jframe/mod/mcp"
	"github.com/soheilhy/cmux"
)

// TestModListBoots 用真实的模块列表走完内核启动流程（配置解析、依赖注入、路由挂载），
// 再通过 HTTP 完成 MCP 握手与工具列举，验证各模块能在内核中正确装配。
// 数据管理接口用本地假服务代替，不访问外部网络。
func TestModListBoots(t *testing.T) {
	var infoCalls atomic.Int32
	platform := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/datasource/info" || r.Header.Get("X-Sfp-Token") != "test-token" {
			http.Error(w, `{"success":false,"message":"Permission denied"}`, http.StatusForbidden)
			return
		}
		infoCalls.Add(1)
		_, _ = fmt.Fprintf(w, `{"success":true,"data":{"id":%q,"connector_conf":{"target_url":"http://127.0.0.1:1/unused"}}}`, r.URL.Query().Get("id"))
	}))
	defer platform.Close()

	// 模块配置与生产一致：写入配置文件，由 conf.LoadConfig / kernel 从 viper 读取。
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	keyDBPath := filepath.Join(t.TempDir(), "api-keys.db")
	config := fmt.Sprintf(`
mcp:
    tokens:
        wire-token: wire-tester
    ztSecret: zt-test-secret
    apiKeys:
        enabled: true
        path: %q
secRiskDatasource:
    suyuanApiKey: test-token
    suyuanBaseUrl: %s
    timeoutMs: 2000
`, keyDBPath, platform.URL)
	if err := os.WriteFile(configPath, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := conf.LoadConfig(configPath); err != nil {
		t.Fatal(err)
	}

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	tcpMux := cmux.New(lis)
	k := kernel.New(kernel.Config{})
	k.Map(&lis, &tcpMux)
	k.RegMod(ModList...)
	k.Init()
	if err := k.StartModule(); err != nil {
		t.Fatal(err)
	}
	go func() { _ = tcpMux.Serve() }()
	defer func() {
		if err := k.Stop(); err != nil {
			t.Errorf("stop kernel: %v", err)
		}
		tcpMux.Close()
	}()
	base := "http://" + lis.Addr().String()

	post := func(body string, headers map[string]string) (int, http.Header, string) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, base+"/ai/mcp", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST /ai/mcp: %v", err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, resp.Header, string(raw)
	}
	initialize := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"0"}}}`
	auth := map[string]string{"Authorization": "wire-token"}

	if status, _, body := post(initialize, nil); status != http.StatusUnauthorized || !strings.Contains(body, "unauthorized") {
		t.Fatalf("initialize without token: status %d body %s", status, body)
	}
	status, header, body := post(initialize, auth)
	if status != http.StatusOK || !strings.Contains(body, `"name":"sec-risk-mcp"`) {
		t.Fatalf("initialize: status %d body %s", status, body)
	}
	session := map[string]string{"Authorization": "wire-token", "Mcp-Session-Id": header.Get("Mcp-Session-Id")}
	if session["Mcp-Session-Id"] == "" {
		t.Fatal("initialize response has no Mcp-Session-Id header")
	}
	if status, _, body := post(`{"jsonrpc":"2.0","method":"notifications/initialized"}`, session); status != http.StatusAccepted {
		t.Fatalf("notifications/initialized: status %d body %s", status, body)
	}
	_, _, body = post(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`, session)
	var listed struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(body), &listed); err != nil {
		t.Fatalf("tools/list body: %v %s", err, body)
	}
	names := make([]string, 0, len(listed.Result.Tools))
	for _, tool := range listed.Result.Tools {
		names = append(names, tool.Name)
	}
	want := slices.Clone(mcp.ToolNames)
	slices.Sort(want)
	if !slices.Equal(names, want) {
		t.Fatalf("tools/list = %v, want %v", names, want)
	}

	// 状态接口：无 token 401；有 token 返回调用者与各数据源的加载状态。
	resp, err := http.Get(base + "/ai/mcp/status")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status without token: %d", resp.StatusCode)
	}
	type connector struct {
		ID     string `json:"id"`
		Loaded bool   `json:"loaded"`
		Error  string `json:"error"`
	}
	var statusResponse struct {
		User        string      `json:"user"`
		Tools       []string    `json:"tools"`
		Datasources []connector `json:"datasources"`
		Flow        struct {
			MaxConcurrency int `json:"max_concurrency"`
			PerDatasource  int `json:"per_datasource"`
			QueueTimeoutMs int `json:"queue_timeout_ms"`
		} `json:"flow"`
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		req, _ := http.NewRequest(http.MethodGet, base+"/ai/mcp/status", nil)
		req.Header.Set("Authorization", "Bearer wire-token")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status: %d %s", resp.StatusCode, raw)
		}
		if err := json.Unmarshal(raw, &statusResponse); err != nil {
			t.Fatalf("status body: %v %s", err, raw)
		}
		allLoaded := true
		for _, c := range statusResponse.Datasources {
			if c.Error != "" {
				t.Fatalf("datasource %s failed to load: %s", c.ID, c.Error)
			}
			allLoaded = allLoaded && c.Loaded
		}
		if allLoaded || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if statusResponse.User != "wire-tester" || !slices.Equal(statusResponse.Tools, mcp.ToolNames) {
		t.Fatalf("status = %s %v", statusResponse.User, statusResponse.Tools)
	}
	ids := make([]string, 0, len(statusResponse.Datasources))
	for _, c := range statusResponse.Datasources {
		if !c.Loaded {
			t.Errorf("datasource %s not loaded", c.ID)
		}
		ids = append(ids, c.ID)
	}
	slices.Sort(ids)
	if len(ids) == 0 || len(slices.Compact(ids)) != len(ids) {
		t.Fatalf("datasource ids should be non-empty and unique: %v", ids)
	}
	// 每个数据源只应创建一个客户端，预热时各读取一次连接配置。
	if got := infoCalls.Load(); int(got) != len(ids) {
		t.Fatalf("platform /datasource/info called %d times for %d datasources", got, len(ids))
	}
	// 未配置 flow 时使用默认的并发上限与排队超时。
	if f := statusResponse.Flow; f.MaxConcurrency != 64 || f.PerDatasource != 8 || f.QueueTimeoutMs != 30000 {
		t.Fatalf("flow defaults = %+v", f)
	}

	// 自助 API Key：用 Zero Trust 身份在主页签一个 Key，再用它调用 MCP，验证两条路径共存。
	zt := signedZT(t, "zt-test-secret", "carol@baidu.com")
	consoleReq := func(method, path string) *http.Response {
		t.Helper()
		req, err := http.NewRequest(method, base+path, strings.NewReader(`{"name":"e2e"}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Zt-Authorization", zt)
		req.Header.Set("X-Requested-With", "sec-risk-console")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		return resp
	}
	if resp, err := http.Get(base + "/"); err != nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("匿名访问主页应 401: %v %v", err, resp.StatusCode)
	} else {
		_ = resp.Body.Close()
	}
	resp = consoleReq(http.MethodPost, "/console/api/keys")
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("create key: %d %s", resp.StatusCode, raw)
	}
	var issued struct {
		Key string `json:"key"`
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err := json.Unmarshal(raw, &issued); err != nil || !strings.HasPrefix(issued.Key, "sk-") {
		t.Fatalf("issued key: %v %s", err, raw)
	}
	// 与静态 token 相同的 Authorization 头，Key 也能走通 MCP 握手。
	status, _, body = post(initialize, map[string]string{"Authorization": "Bearer " + issued.Key})
	if status != http.StatusOK || !strings.Contains(body, `"name":"sec-risk-mcp"`) {
		t.Fatalf("initialize with api key: status %d body %s", status, body)
	}
	resp = consoleReq(http.MethodGet, "/console/api/keys")
	raw, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	// 列表按 ZT 身份过滤：carol 只看到自己的 key，看不到 script 用户。
	if strings.Contains(string(raw), "wire-tester") {
		t.Fatalf("list leaked other users' keys: %s", raw)
	}
}

// signedZT 用 HS256 签一个带 username 的 Zero Trust JWT，模拟网关注入的身份。
func signedZT(t *testing.T, secret, username string) string {
	t.Helper()
	tok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"iss": "zt", "username": username, "exp": time.Now().Add(time.Hour).Unix(),
	}).SignedString([]byte(secret))
	if err != nil {
		t.Fatalf("sign zt jwt: %v", err)
	}
	return tok
}
