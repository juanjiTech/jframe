package handler

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/golang-jwt/jwt"
	"github.com/juanjiTech/jframe/mod/mcp/apikey"
	"github.com/juanjiTech/jframe/mod/secRiskDatasource/api"
	"github.com/juanjiTech/jin"
	"github.com/juanjiTech/jin/render"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.uber.org/zap"
)

// ErrUnauthorized 表示 Authorization 头缺失或 token 无效。
var ErrUnauthorized = errors.New("unauthorized: invalid token")

// Auth 是 MCP 端点的 token 认证配置：Authorization 头的 token → 用户名。
// Token 来自配置文件 mcp.tokens，不在代码中保存。
type Auth struct {
	// Tokens 为 token → 用户名映射。
	Tokens map[string]string
	// AllowAnonymous 为 true 时未认证请求按 anonymous 用户处理（仅建议本地开发使用）。
	AllowAnonymous bool
	// ZTSecret 为 Zero Trust 网关注入的 X-Zt-Authorization JWT 的验签密钥（HS256）。
	// 配置后，验签通过且带用户名的网关身份优先于客户端自带的 Authorization token；
	// 网关会覆盖客户端自带的同名头，因此该身份可作为“谁在用”的审计依据。
	ZTSecret string
	// ZTUsernameClaim 为 ZT JWT 中用户名的 claim，默认为 username。
	ZTUsernameClaim string
	// AccessTokenKey 为本服务签发的 OAuth access token 的验签密钥（HS256）。
	// 配置后，Authorization: Bearer <access token> 中的 sub 作为调用者用户名。
	AccessTokenKey string
	// APIKeys 为用户自助签发的 API Key 存储（SQLite）。
	// 配置后，Authorization: sk-… 的 Key 也可作为调用者身份，与其他方式共存。
	APIKeys *apikey.Store
	// OAuthTTLSeconds 为 OAuth access token 的有效期（秒），仅用于主页展示；0 表示未配置。
	OAuthTTLSeconds int
	// ResourceMetadataURL 为 OAuth 受保护资源元数据地址；401 时写入 WWW-Authenticate，供 MCP 客户端发现授权服务。
	ResourceMetadataURL string
}

// Lookup 把 Authorization 头的值（可带 Bearer 前缀，不区分大小写）映射为用户名。
func (a *Auth) Lookup(header string) (string, bool) {
	token := strings.TrimSpace(header)
	if len(token) >= 7 && strings.EqualFold(token[:7], "Bearer ") {
		token = token[7:]
	}
	token = strings.TrimSpace(token)
	if token == "" {
		return "", false
	}
	user, ok := a.Tokens[token]
	return user, ok
}

// ztUsername 校验 Zero Trust 网关注入的 JWT 并返回其中的用户名。
// 只接受 HS256 签名；签名无效、已过期或缺少用户名时返回 false。
func (a *Auth) ztUsername(token string) (string, bool) {
	if a.ZTSecret == "" {
		return "", false
	}
	token = strings.TrimSpace(token)
	if len(token) >= 7 && strings.EqualFold(token[:7], "Bearer ") {
		token = strings.TrimSpace(token[7:])
	}
	if token == "" {
		return "", false
	}
	parsed, err := jwt.Parse(token, func(t *jwt.Token) (any, error) {
		if t.Method != jwt.SigningMethodHS256 {
			return nil, ErrUnauthorized
		}
		return []byte(a.ZTSecret), nil
	})
	if err != nil || !parsed.Valid {
		return "", false
	}
	claims, ok := parsed.Claims.(jwt.MapClaims)
	if !ok {
		return "", false
	}
	claim := a.ZTUsernameClaim
	if claim == "" {
		claim = "username"
	}
	raw, _ := claims[claim].(string)
	username := strings.TrimSpace(strings.SplitN(raw, "@", 2)[0])
	if username == "" {
		return "", false
	}
	return username, true
}

// oauthUsername 校验本服务签发的 OAuth access token，并返回 sub 中的用户名。
// 只接受 HS256 签名；静态 token 不是 JWT，解析失败后由 Lookup 处理。
func (a *Auth) oauthUsername(header string) (string, bool) {
	if a.AccessTokenKey == "" {
		return "", false
	}
	token := strings.TrimSpace(header)
	if len(token) >= 7 && strings.EqualFold(token[:7], "Bearer ") {
		token = strings.TrimSpace(token[7:])
	}
	// 快速排除静态 token，避免为每个请求做一次 JWT 解析。
	if !strings.Contains(token, ".") {
		return "", false
	}
	parsed, err := jwt.Parse(token, func(t *jwt.Token) (any, error) {
		if t.Method != jwt.SigningMethodHS256 {
			return nil, ErrUnauthorized
		}
		return []byte(a.AccessTokenKey), nil
	})
	if err != nil || !parsed.Valid {
		return "", false
	}
	claims, ok := parsed.Claims.(jwt.MapClaims)
	if !ok {
		return "", false
	}
	sub, _ := claims["sub"].(string)
	username := strings.TrimSpace(strings.SplitN(sub, "@", 2)[0])
	if username == "" {
		return "", false
	}
	return username, true
}

// User 返回调用者用户名，实现见 UserContext；没有请求上下文时使用 context.Background()。
func (a *Auth) User(authHeader, ztHeader string) (string, bool) {
	return a.UserContext(context.Background(), authHeader, ztHeader)
}

// 鉴权方式标识，用于调用统计区分 API Key / OAuth / Zero Trust / 静态 token。
const (
	AuthMethodAPIKey    = "apikey"
	AuthMethodOAuth     = "oauth"
	AuthMethodZT        = "zt"
	AuthMethodStatic    = "static"
	AuthMethodAnonymous = "anonymous"
)

// PingToolName 为连通性检查工具名；ping 不参与单用户频率限制，避免客户端自检被限流。
const PingToolName = "ping"

// UserContext 返回调用者用户名：优先使用 Zero Trust 网关身份（验签通过时），
// 其次为 OAuth access token，再次为 Authorization 头的静态 token 或自助 API Key，最后在 AllowAnonymous 时返回 anonymous。
func (a *Auth) UserContext(ctx context.Context, authHeader, ztHeader string) (string, bool) {
	user, _, ok := a.UserMethod(ctx, authHeader, ztHeader)
	return user, ok
}

// UserMethod 与 UserContext 相同，但额外返回命中的鉴权方式（apikey / oauth / zt / static / anonymous）。
func (a *Auth) UserMethod(ctx context.Context, authHeader, ztHeader string) (string, string, bool) {
	if user, ok := a.ztUsername(ztHeader); ok {
		return user, AuthMethodZT, true
	}
	if user, ok := a.oauthUsername(authHeader); ok {
		return user, AuthMethodOAuth, true
	}
	if user, ok := a.Lookup(authHeader); ok {
		return user, AuthMethodStatic, true
	}
	if user, ok := a.apiKeyUser(ctx, authHeader); ok {
		return user, AuthMethodAPIKey, true
	}
	if a.AllowAnonymous {
		return "anonymous", AuthMethodAnonymous, true
	}
	return "", "", false
}

// apiKeyUser 校验自助签发的 API Key（Authorization: sk-…），返回其所属用户名。
// 未启用存储或不是 sk- 前缀时直接跳过，不影响静态 token 的查找。
func (a *Auth) apiKeyUser(ctx context.Context, header string) (string, bool) {
	if a.APIKeys == nil {
		return "", false
	}
	token := strings.TrimSpace(header)
	if len(token) >= 7 && strings.EqualFold(token[:7], "Bearer ") {
		token = strings.TrimSpace(token[7:])
	}
	if !strings.HasPrefix(token, apikey.KeyPrefix) {
		return "", false
	}
	return a.APIKeys.Verify(ctx, token)
}

// RejectUnauthorized 返回 HTTP 401，并在启用 OAuth 时带上 WWW-Authenticate，
// 让 MCP 客户端据此发现受保护资源元数据并发起授权流程。
func (a *Auth) RejectUnauthorized(c *jin.Context) {
	if a.ResourceMetadataURL != "" {
		c.Writer.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata="%s"`, a.ResourceMetadataURL))
	}
	c.Status(http.StatusUnauthorized)
	_ = render.WriteJSON(c.Writer, map[string]string{"error": ErrUnauthorized.Error()})
	c.Abort()
}

// HTTPMiddleware 在请求进入 MCP 协议处理器前校验 Authorization，未认证时直接返回 HTTP 401。
// MCP 中间件只能返回 JSON-RPC 错误（HTTP 状态码为 200），不便于用 curl 排障与监控告警。
func (a *Auth) HTTPMiddleware() jin.HandlerFunc {
	return func(c *jin.Context) {
		if _, ok := a.User(c.Request.Header.Get("Authorization"), c.Request.Header.Get("X-Zt-Authorization")); ok {
			return
		}
		a.RejectUnauthorized(c)
	}
}

// UsageRecorder 记录一次工具调用（用户 + 工具名 + 鉴权方式），用于控制台调用大盘。
// 只记录调用事实，不记录查询目标与返回内容。
type UsageRecorder interface {
	Record(user, tool, method string)
}

// MiddlewareChain 做认证、限流与调用日志，并把用户名、日志器放入 ctx（User / Logger 取用）。
// usage 为 nil 时不统计调用次数；limiter 为 nil 或不启用时不限制调用频率。
func MiddlewareChain(log *zap.SugaredLogger, auth *Auth, usage UsageRecorder, limiter *RateLimiter) mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			var header, ztHeader string
			if extra := req.GetExtra(); extra != nil {
				header = extra.Header.Get("Authorization")
				ztHeader = extra.Header.Get("X-Zt-Authorization")
			}
			user, authMethod, ok := auth.UserMethod(ctx, header, ztHeader)
			if !ok {
				log.Warnw("mcp request unauthorized", "method", method)
				return nil, ErrUnauthorized
			}

			logger := log.With("user", user, "method", method)
			if ss, ok := req.GetSession().(*mcp.ServerSession); ok && ss != nil {
				logger = logger.With("session_id", ss.ID())
			}
			if ctr, ok := req.(*mcp.CallToolRequest); ok {
				// 单用户频率限制：每个用户每 interval 只能调用一次工具，超出的直接返回提示，不占用数据源名额。
				// ping 是连通性检查，不计入限流。
				if limiter != nil && ctr.Params.Name != PingToolName {
					if wait, allowed := limiter.Allow(user, time.Now()); !allowed {
						// 不记录这次调用：被拒绝的请求没有实际查询任何数据。
						logger.Warnw("mcp tool rate limited", "tool_name", ctr.Params.Name, "retry_after_ms", wait.Milliseconds())
						return &mcp.CallToolResult{
							IsError: true,
							Content: []mcp.Content{&mcp.TextContent{Text: RateLimitMessage(limiter.Interval(), wait)}},
						}, nil
					}
				}
				// 一次工具调用是一个流控作用域：其中的数据源请求在自己的队列里排队，多个调用之间轮转分配名额。
				ctx = api.WithFlowScope(ctx)
				logger.Infow("mcp tool calling", "tool_name", ctr.Params.Name, "args", string(ctr.Params.Arguments))
				if usage != nil {
					usage.Record(user, ctr.Params.Name, authMethod)
				}
			}

			start := time.Now()
			result, err := next(withLogger(withUser(ctx, user), logger), method, req)
			fields := []any{"duration_ms", time.Since(start).Milliseconds(), "has_result", result != nil}
			if err != nil {
				logger.Errorw("mcp method failed", append(fields, "error", err)...)
				return result, err
			}
			if ctr, ok := result.(*mcp.CallToolResult); ok {
				fields = append(fields, "is_error", ctr.IsError)
			}
			logger.Infow("mcp method completed", fields...)
			return result, nil
		}
	}
}
