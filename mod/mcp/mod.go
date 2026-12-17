// Package mcp 是安全风控的 MCP 服务端模块：以 StreamableHTTP 暴露风控工具，
// 供 Claude Code 等客户端通过 HTTP 接入。工具实现见 handler 包，数据来自 secRiskDatasource 模块。
package mcp

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"

	"github.com/juanjiTech/jframe/core/kernel"
	"github.com/juanjiTech/jframe/mod/mcp/apikey"
	"github.com/juanjiTech/jframe/mod/mcp/handler"
	"github.com/juanjiTech/jframe/mod/mcp/usage"
	"github.com/juanjiTech/jframe/mod/secRiskDatasource/api"
	"github.com/juanjiTech/jin"
	"github.com/juanjiTech/jin/render"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

var _ kernel.Module = (*Mod)(nil)

const (
	serverName    = "sec-risk-mcp"
	serverVersion = "v1.0.0"
)

type Mod struct {
	kernel.UnimplementedModule // 请为所有Module引入UnimplementedModule
	config                     Config
	server                     *mcp.Server
	auth                       *handler.Auth
	ds                         *api.Datasource
	keyStore                   *apikey.Store
	usageStore                 *usage.Store
	limiter                    *handler.RateLimiter
}

// Config 为模块配置，对应 config.yaml 中的 mcp 段。
type Config struct {
	// Tokens 为 Authorization 头的 token → 调用者用户名映射；token 由管理员分发，不在代码中保存。
	Tokens map[string]string `yaml:"tokens" mapstructure:"tokens"`
	// AllowAnonymous 为 true 时未认证请求按 anonymous 用户处理，仅建议本地开发使用。
	AllowAnonymous bool `yaml:"allowAnonymous" mapstructure:"allowAnonymous"`
	// ZTSecret 为 Zero Trust 网关注入的 X-Zt-Authorization JWT 的验签密钥（HS256）。
	// 配置后，验签通过且带用户名的网关身份优先于静态 token；为空时不启用。
	ZTSecret string `yaml:"ztSecret" mapstructure:"ztSecret"`
	// ZTUsernameClaim 为 ZT JWT 中用户名的 claim，默认 username。
	ZTUsernameClaim string `yaml:"ztUsernameClaim" mapstructure:"ztUsernameClaim"`
	// OAuth 为 MCP OAuth 授权服务配置：Zero Trust 登录后签发 access token，支持 Claude Code 的 localhost 回调。
	OAuth handler.OAuthConfig `yaml:"oauth" mapstructure:"oauth"`
	// APIKeys 为用户自助签发 API Key（主页 /console）的配置。
	APIKeys struct {
		// Enabled 为 true 时注册主页与管理接口，并允许用 Authorization: sk-… 调用 MCP。
		Enabled bool `yaml:"enabled" mapstructure:"enabled"`
		// Path 为 SQLite 文件路径，默认 config/api-keys.db。
		Path string `yaml:"path" mapstructure:"path"`
		// MaxPerUser 为单个用户的有效 Key 上限，默认 10。
		MaxPerUser int `yaml:"maxPerUser" mapstructure:"maxPerUser"`
		// AllowedUsers 为空时所有已认证用户都可创建 Key；否则只有列出的用户名（ZT claim 中的用户名）可以创建。
		AllowedUsers []string `yaml:"allowedUsers" mapstructure:"allowedUsers"`
	} `yaml:"apiKeys" mapstructure:"apiKeys"`

	// Usage 为调用统计（控制台“调用大盘”）的配置。
	Usage struct {
		// Enabled 为 true 时记录工具调用次数并注册 /console/api/stats。
		Enabled bool `yaml:"enabled" mapstructure:"enabled"`
		// Path 为 SQLite 文件路径，默认 config/usage.db。
		Path string `yaml:"path" mapstructure:"path"`
		// DashboardUsers 为唯一能查看调用大盘的用户；大盘统计全部调用用户（输出半匿名化）。
		DashboardUsers []string `yaml:"dashboardUsers" mapstructure:"dashboardUsers"`
	} `yaml:"usage" mapstructure:"usage"`
}

// Name 返回模块名，必须唯一且不可更改
func (m *Mod) Name() string {
	return "mcp"
}

// Config 返回模块级别配置结构体指针
func (m *Mod) Config() any {
	return &m.config
}

// Init 创建 MCP Server 并注册到内核。
func (m *Mod) Init(h *kernel.Hub) error {
	m.server = mcp.NewServer(&mcp.Implementation{
		Name: serverName, Version: serverVersion,
		Title: "安全风控 MCP",
	}, nil)
	h.Map(&m.server)
	return nil
}

// Load 加载 HTTP 引擎与数据源，注册中间件、工具与 HTTP 路由。
func (m *Mod) Load(h *kernel.Hub) error {
	var http *jin.Engine
	if err := h.Load(&http); err != nil {
		return err
	}
	var ds *api.Datasource
	if err := h.Load(&ds); err != nil {
		return err
	}
	m.ds = ds
	m.auth = &handler.Auth{
		Tokens:          m.config.Tokens,
		AllowAnonymous:  m.config.AllowAnonymous,
		ZTSecret:        m.config.ZTSecret,
		ZTUsernameClaim: m.config.ZTUsernameClaim,
	}
	if len(m.auth.Tokens) == 0 && !m.auth.AllowAnonymous && m.auth.ZTSecret == "" && !m.config.OAuth.Enabled && !m.config.APIKeys.Enabled {
		h.Log.Warn("mcp.tokens is empty, allowAnonymous is false, ztSecret is empty, oauth is disabled and apiKeys is disabled: all MCP requests will be rejected")
	}

	log := h.Log.Named("mcp")
	// 全局频率控制：所有用户统一的单用户间隔（默认 5 秒），只有 ping 不受限。
	m.limiter = handler.NewRateLimiter(handler.DefaultRateLimitInterval)
	log.Infow("per-user rate limit enabled", "interval", m.limiter.Interval().String(), "exempt_tools", handler.PingToolName)
	if m.config.Usage.Enabled {
		us, err := usage.Open(usage.Config{Path: m.config.Usage.Path})
		if err != nil {
			return err
		}
		m.usageStore = us
		log.Infow("usage stats enabled", "path", m.config.Usage.Path, "dashboard_users", m.config.Usage.DashboardUsers)
	}
	if m.config.APIKeys.Enabled {
		store, err := apikey.Open(apikey.Config{
			Path:       m.config.APIKeys.Path,
			MaxPerUser: m.config.APIKeys.MaxPerUser,
		})
		if err != nil {
			return err
		}
		m.keyStore = store
		m.auth.APIKeys = store
		console := handler.NewConsole(handler.Config{Auth: m.auth, Store: store, Log: log, Allowed: handler.AllowedUsers(m.config.APIKeys.AllowedUsers), Usage: m.usageStore, UsageUsers: m.config.Usage.DashboardUsers, RateLimit: m.limiter.Interval()})
		http.GET("/", console.Home)
		http.GET("/console", console.Home)
		http.GET("/console/api/keys", console.List)
		http.POST("/console/api/keys", console.Create)
		http.POST("/console/api/keys/:id/revoke", console.Revoke)
		if m.usageStore != nil {
			http.GET("/console/api/stats", console.Stats)
		}
		log.Infow("self-service API keys enabled", "path", m.config.APIKeys.Path, "max_per_user", store.MaxPerUser())
	}
	if m.config.OAuth.Enabled {
		if m.config.OAuth.Issuer == "" || m.config.OAuth.SigningKey == "" {
			return errors.New("mcp.oauth.issuer and mcp.oauth.signingKey are required when mcp.oauth.enabled is true")
		}
		m.auth.AccessTokenKey = m.config.OAuth.SigningKey
		m.auth.OAuthTTLSeconds = m.config.OAuth.AccessTokenTTLSeconds
		m.auth.ResourceMetadataURL = strings.TrimSuffix(m.config.OAuth.Issuer, "/") + "/.well-known/oauth-protected-resource"
		oauth := handler.NewOAuthServer(m.auth, m.config.OAuth, log)
		http.GET("/.well-known/oauth-protected-resource", oauth.ProtectedResourceMetadata)
		http.GET("/.well-known/oauth-protected-resource/ai/mcp", oauth.ProtectedResourceMetadata)
		http.GET("/.well-known/oauth-authorization-server", oauth.AuthorizationServerMetadata)
		http.POST("/oauth/register", oauth.Register)
		http.GET("/oauth/authorize", oauth.Authorize)
		http.POST("/oauth/token", oauth.Token)
		log.Infow("MCP OAuth enabled", "issuer", m.config.OAuth.Issuer, "resource", m.config.OAuth.Issuer+"/ai/mcp")
	}
	m.server.AddReceivingMiddleware(handler.MiddlewareChain(log, m.auth, m.usageStore, m.limiter))
	LoadTool(m.server, &MCPToolDependency{DS: ds, Log: log})

	http.Any("/ai/mcp", m.auth.HTTPMiddleware(), newStreamableHTTPHandler(m.server).ServeHTTP)
	http.GET("/ai/mcp/status", m.status)
	return nil
}

// Stop 关闭 SQLite 存储：调用统计会先把内存中的计数落库。
func (m *Mod) Stop(wg *sync.WaitGroup, _ context.Context) error {
	defer wg.Done()
	if m.usageStore != nil {
		_ = m.usageStore.Close()
	}
	if m.keyStore != nil {
		_ = m.keyStore.Close()
	}
	return nil
}

// newStreamableHTTPHandler 把 MCP Server 暴露为 StreamableHTTP。请求响应使用 JSON，避免 SSE 单行大小限制。
func newStreamableHTTPHandler(server *mcp.Server) *mcp.StreamableHTTPHandler {
	return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{JSONResponse: true})
}

type statusResponse struct {
	Name        string                `json:"name"`
	Version     string                `json:"version"`
	User        string                `json:"user"`
	Tools       []string              `json:"tools"`
	Datasources []api.ConnectorStatus `json:"datasources"`
	Flow        api.FlowStatus        `json:"flow"`
}

// status 返回服务名、已注册工具、各数据源连接配置的加载状态（不含凭据）与流程控制状态，用于部署后自检。
func (m *Mod) status(c *jin.Context) {
	user, ok := m.auth.UserContext(c.Request.Context(), c.Request.Header.Get("Authorization"), c.Request.Header.Get("X-Zt-Authorization"))
	if !ok {
		m.auth.RejectUnauthorized(c)
		return
	}
	_ = render.WriteJSON(c.Writer, statusResponse{
		Name: serverName, Version: serverVersion, User: user,
		Tools: ToolNames, Datasources: m.ds.Status(), Flow: m.ds.FlowStatus(),
	})
}
