package handler

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt"
	"github.com/juanjiTech/jin"
	"github.com/juanjiTech/jin/render"
	"go.uber.org/zap"
)

const (
	defaultAccessTokenTTL = time.Hour
	defaultCodeTTL        = time.Minute
	oauthScope            = "mcp"
	maxOAuthClients       = 10000
	clientTTL             = 24 * time.Hour
)

// OAuthConfig 是 MCP OAuth 授权服务的配置，对应 config.yaml 中 mcp.oauth 段。
type OAuthConfig struct {
	// Enabled 为 true 时注册 OAuth 元数据、注册、授权与 token 端点。
	Enabled bool `yaml:"enabled" mapstructure:"enabled"`
	// Issuer 是本服务的对外访问地址（MCP URL 的 origin），用于生成元数据与 token 的 iss。
	Issuer string `yaml:"issuer" mapstructure:"issuer"`
	// SigningKey 是签发 access token 的 HS256 密钥；启用时必填。
	SigningKey string `yaml:"signingKey" mapstructure:"signingKey"`
	// AccessTokenTTLSeconds 是 access token 有效期，默认 3600 秒。
	AccessTokenTTLSeconds int `yaml:"accessTokenTTLSeconds" mapstructure:"accessTokenTTLSeconds"`
	// CodeTTLSeconds 是授权码有效期，默认 60 秒。
	CodeTTLSeconds int `yaml:"codeTTLSeconds" mapstructure:"codeTTLSeconds"`
}

// OAuthServer 实现 MCP 客户端所需的 OAuth 2.1 授权服务子集：
// RFC 9728 受保护资源元数据、动态客户端注册、授权码 + PKCE（S256）与 token 交换。
// 用户身份来自 Zero Trust 网关注入并验签的 X-Zt-Authorization，授权成功后跳转回客户端的
// localhost 回调地址（Claude Code 的 callback），因此不需要用户再输入 token。
type OAuthServer struct {
	auth      *Auth
	cfg       OAuthConfig
	log       *zap.SugaredLogger
	accessTTL time.Duration
	codeTTL   time.Duration

	mu      sync.Mutex
	clients map[string]oauthClient
	codes   map[string]oauthCode
}

type oauthClient struct {
	id           string
	name         string
	redirectURIs []string
	createdAt    time.Time
}

type oauthCode struct {
	clientID    string
	redirectURI string
	challenge   string
	username    string
	scope       string
	expiresAt   time.Time
}

// NewOAuthServer 创建授权服务实例并填充默认有效期。
func NewOAuthServer(auth *Auth, cfg OAuthConfig, log *zap.SugaredLogger) *OAuthServer {
	if cfg.AccessTokenTTLSeconds <= 0 {
		cfg.AccessTokenTTLSeconds = int(defaultAccessTokenTTL.Seconds())
	}
	if cfg.CodeTTLSeconds <= 0 {
		cfg.CodeTTLSeconds = int(defaultCodeTTL.Seconds())
	}
	if log == nil {
		log = zap.NewNop().Sugar()
	}
	return &OAuthServer{
		auth:      auth,
		cfg:       cfg,
		log:       log,
		accessTTL: time.Duration(cfg.AccessTokenTTLSeconds) * time.Second,
		codeTTL:   time.Duration(cfg.CodeTTLSeconds) * time.Second,
		clients:   make(map[string]oauthClient),
		codes:     make(map[string]oauthCode),
	}
}

func (s *OAuthServer) issuer() string {
	return strings.TrimSuffix(strings.TrimSpace(s.cfg.Issuer), "/")
}

func (s *OAuthServer) resource() string {
	return s.issuer() + "/ai/mcp"
}

// ProtectedResourceMetadata 返回 RFC 9728 元数据，告诉 MCP 客户端授权服务在哪里。
func (s *OAuthServer) ProtectedResourceMetadata(c *jin.Context) {
	_ = render.WriteJSON(c.Writer, map[string]any{
		"resource":                 s.resource(),
		"authorization_servers":    []string{s.issuer()},
		"bearer_methods_supported": []string{"header"},
	})
}

// AuthorizationServerMetadata 返回 RFC 8414 授权服务元数据。
func (s *OAuthServer) AuthorizationServerMetadata(c *jin.Context) {
	issuer := s.issuer()
	_ = render.WriteJSON(c.Writer, map[string]any{
		"issuer":                                issuer,
		"authorization_endpoint":                issuer + "/oauth/authorize",
		"token_endpoint":                        issuer + "/oauth/token",
		"registration_endpoint":                 issuer + "/oauth/register",
		"response_types_supported":              []string{"code"},
		"grant_types_supported":                 []string{"authorization_code"},
		"code_challenge_methods_supported":      []string{"S256"},
		"token_endpoint_auth_methods_supported": []string{"none"},
		"scopes_supported":                      []string{oauthScope},
	})
}

type registerRequest struct {
	RedirectURIs            []string `json:"redirect_uris"`
	ClientName              string   `json:"client_name"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
}

// Register 实现 RFC 7591 动态客户端注册。只接受 localhost / 127.0.0.1 / ::1 回调，
// 且为公共客户端（无 client_secret），配合 PKCE 使用。
func (s *OAuthServer) Register(c *jin.Context) {
	var req registerRequest
	body := http.MaxBytesReader(c.Writer, c.Request.Body, 64<<10)
	if err := json.NewDecoder(body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		s.writeError(c, http.StatusBadRequest, "invalid_client_metadata", "invalid JSON body")
		return
	}
	if len(req.RedirectURIs) == 0 {
		s.writeError(c, http.StatusBadRequest, "invalid_redirect_uri", "redirect_uris is required")
		return
	}
	for _, raw := range req.RedirectURIs {
		if !isLoopbackRedirect(raw) {
			s.writeError(c, http.StatusBadRequest, "invalid_redirect_uri", "only http://localhost, http://127.0.0.1 or http://[::1] redirect URIs are allowed")
			return
		}
	}
	id, err := randomToken(24)
	if err != nil {
		s.writeError(c, http.StatusInternalServerError, "server_error", "failed to generate client_id")
		return
	}
	now := time.Now()
	s.mu.Lock()
	s.pruneLocked(now)
	if len(s.clients) >= maxOAuthClients {
		s.mu.Unlock()
		s.writeError(c, http.StatusTooManyRequests, "temporarily_unavailable", "too many registered clients")
		return
	}
	s.clients[id] = oauthClient{id: id, name: req.ClientName, redirectURIs: append([]string(nil), req.RedirectURIs...), createdAt: now}
	s.mu.Unlock()

	c.Status(http.StatusCreated)
	_ = render.WriteJSON(c.Writer, map[string]any{
		"client_id":                  id,
		"client_id_issued_at":        now.Unix(),
		"client_name":                req.ClientName,
		"redirect_uris":              req.RedirectURIs,
		"grant_types":                []string{"authorization_code"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": "none",
	})
}

// Authorize 校验客户端、回调地址与 PKCE，并要求请求带有验签通过的 Zero Trust 用户身份。
// 通过后签发一次性授权码，302 跳转回客户端注册的 localhost 回调地址。
func (s *OAuthServer) Authorize(c *jin.Context) {
	q := c.Request.URL.Query()
	clientID := q.Get("client_id")
	redirectURI := q.Get("redirect_uri")
	state := q.Get("state")

	if q.Get("response_type") != "code" {
		s.writeError(c, http.StatusBadRequest, "unsupported_response_type", "only response_type=code is supported")
		return
	}
	client, ok := s.client(clientID)
	if !ok {
		s.writeError(c, http.StatusBadRequest, "invalid_client", "unknown client_id; register via /oauth/register")
		return
	}
	if !client.hasRedirect(redirectURI) {
		s.writeError(c, http.StatusBadRequest, "invalid_request", "redirect_uri is not registered for this client")
		return
	}
	if resource := q.Get("resource"); resource != "" && resource != s.resource() {
		s.redirectError(c, redirectURI, state, "invalid_target", "unsupported resource")
		return
	}
	challenge := q.Get("code_challenge")
	if challenge == "" || q.Get("code_challenge_method") != "S256" {
		s.redirectError(c, redirectURI, state, "invalid_request", "PKCE with code_challenge_method=S256 is required")
		return
	}

	// 关键身份校验：只有经过 Zero Trust 登录、由网关注入且验签通过的用户才签发授权码。
	username, ok := s.auth.ztUsername(c.Request.Header.Get("X-Zt-Authorization"))
	if !ok {
		s.log.Warnw("oauth authorize rejected: no trusted Zero Trust identity", "client_id", clientID)
		s.writeError(c, http.StatusUnauthorized, "login_required", "Zero Trust login is required to authorize this client")
		return
	}

	code, err := randomToken(32)
	if err != nil {
		s.writeError(c, http.StatusInternalServerError, "server_error", "failed to generate authorization code")
		return
	}
	scope := q.Get("scope")
	if scope == "" {
		scope = oauthScope
	}
	now := time.Now()
	s.mu.Lock()
	s.pruneLocked(now)
	s.codes[code] = oauthCode{
		clientID: clientID, redirectURI: redirectURI, challenge: challenge,
		username: username, scope: scope, expiresAt: now.Add(s.codeTTL),
	}
	s.mu.Unlock()

	s.log.Infow("oauth authorization code issued", "user", username, "client_id", clientID, "redirect_uri", redirectURI)
	s.redirect(c, redirectURI, state, code)
}

// Token 用授权码 + PKCE verifier 换取本服务签发的 access token（HS256 JWT，sub 为用户名）。
func (s *OAuthServer) Token(c *jin.Context) {
	if err := c.Request.ParseForm(); err != nil {
		s.tokenError(c, "invalid_request", "cannot parse form body")
		return
	}
	f := c.Request.PostForm
	if f.Get("grant_type") != "authorization_code" {
		s.tokenError(c, "unsupported_grant_type", "only authorization_code is supported")
		return
	}
	clientID := f.Get("client_id")
	redirectURI := f.Get("redirect_uri")
	code := f.Get("code")
	verifier := f.Get("code_verifier")

	client, ok := s.client(clientID)
	if !ok {
		s.tokenError(c, "invalid_client", "unknown client_id")
		return
	}
	if !client.hasRedirect(redirectURI) {
		s.tokenError(c, "invalid_grant", "redirect_uri is not registered for this client")
		return
	}

	// 授权码一次性使用：无论校验是否通过都立即作废，避免重复兑换与暴力尝试。
	s.mu.Lock()
	rec, ok := s.codes[code]
	if ok {
		delete(s.codes, code)
	}
	s.mu.Unlock()
	if !ok || time.Now().After(rec.expiresAt) || rec.clientID != clientID || rec.redirectURI != redirectURI {
		s.tokenError(c, "invalid_grant", "authorization code is invalid, expired or already used")
		return
	}
	if !verifyPKCE(verifier, rec.challenge) {
		s.log.Warnw("oauth token rejected: PKCE verification failed", "client_id", clientID)
		s.tokenError(c, "invalid_grant", "PKCE verification failed")
		return
	}

	accessToken, err := s.signAccessToken(rec.username, rec.scope)
	if err != nil {
		s.log.Errorw("oauth token signing failed", "error", err)
		s.tokenError(c, "server_error", "failed to sign access token")
		return
	}
	s.log.Infow("oauth access token issued", "user", rec.username, "client_id", clientID)

	c.Writer.Header().Set("Cache-Control", "no-store")
	c.Writer.Header().Set("Pragma", "no-cache")
	_ = render.WriteJSON(c.Writer, map[string]any{
		"access_token": accessToken,
		"token_type":   "Bearer",
		"expires_in":   int(s.accessTTL.Seconds()),
		"scope":        rec.scope,
	})
}

func (s *OAuthServer) signAccessToken(username, scope string) (string, error) {
	jti, err := randomToken(16)
	if err != nil {
		return "", err
	}
	now := time.Now()
	claims := jwt.MapClaims{
		"iss":   s.issuer(),
		"sub":   username,
		"aud":   s.resource(),
		"iat":   now.Unix(),
		"exp":   now.Add(s.accessTTL).Unix(),
		"jti":   jti,
		"scope": scope,
	}
	return jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(s.cfg.SigningKey))
}

func (s *OAuthServer) client(id string) (oauthClient, bool) {
	if id == "" {
		return oauthClient{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cl, ok := s.clients[id]
	return cl, ok
}

func (cl oauthClient) hasRedirect(raw string) bool {
	if raw == "" {
		return false
	}
	for _, u := range cl.redirectURIs {
		if safeEqual(u, raw) {
			return true
		}
	}
	return false
}

func (s *OAuthServer) pruneLocked(now time.Time) {
	for id, cl := range s.clients {
		if now.Sub(cl.createdAt) > clientTTL {
			delete(s.clients, id)
		}
	}
	for code, rec := range s.codes {
		if now.After(rec.expiresAt) {
			delete(s.codes, code)
		}
	}
}

func (s *OAuthServer) redirect(c *jin.Context, redirectURI, state, code string) {
	u, err := url.Parse(redirectURI)
	if err != nil {
		s.writeError(c, http.StatusBadRequest, "invalid_request", "invalid redirect_uri")
		return
	}
	q := u.Query()
	q.Set("code", code)
	if state != "" {
		q.Set("state", state)
	}
	u.RawQuery = q.Encode()
	http.Redirect(c.Writer, c.Request, u.String(), http.StatusFound)
}

func (s *OAuthServer) redirectError(c *jin.Context, redirectURI, state, code, desc string) {
	u, err := url.Parse(redirectURI)
	if err != nil {
		s.writeError(c, http.StatusBadRequest, code, desc)
		return
	}
	q := u.Query()
	q.Set("error", code)
	q.Set("error_description", desc)
	if state != "" {
		q.Set("state", state)
	}
	u.RawQuery = q.Encode()
	http.Redirect(c.Writer, c.Request, u.String(), http.StatusFound)
}

func (s *OAuthServer) writeError(c *jin.Context, status int, code, desc string) {
	c.Writer.Header().Set("Cache-Control", "no-store")
	c.Status(status)
	_ = render.WriteJSON(c.Writer, map[string]string{"error": code, "error_description": desc})
}

func (s *OAuthServer) tokenError(c *jin.Context, code, desc string) {
	s.writeError(c, http.StatusBadRequest, code, desc)
}

// isLoopbackRedirect 只允许 RFC 8252 的 loopback 回调（http，localhost/127.0.0.1/::1），
// 防止授权码被重定向到任意站点。
func isLoopbackRedirect(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.User != nil || u.Fragment != "" {
		return false
	}
	switch strings.ToLower(u.Hostname()) {
	case "localhost", "127.0.0.1", "::1":
		return true
	}
	return false
}

// verifyPKCE 校验 RFC 7636 S256：BASE64URL(SHA256(verifier)) == challenge。
func verifyPKCE(verifier, challenge string) bool {
	if len(verifier) < 43 || len(verifier) > 128 {
		return false
	}
	sum := sha256.Sum256([]byte(verifier))
	expected := base64.RawURLEncoding.EncodeToString(sum[:])
	return subtle.ConstantTimeCompare([]byte(expected), []byte(challenge)) == 1
}

func randomToken(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("read random: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func safeEqual(a, b string) bool {
	return len(a) == len(b) && subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}
