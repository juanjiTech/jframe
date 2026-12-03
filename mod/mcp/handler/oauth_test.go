package handler

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt"
	"github.com/juanjiTech/jin"
	"go.uber.org/zap"
)

func TestIsLoopbackRedirect(t *testing.T) {
	cases := map[string]bool{
		"http://localhost:12345/callback":    true,
		"http://127.0.0.1:54321/callback":    true,
		"http://[::1]:54321/callback":        true,
		"http://localhost/callback":          true,
		"https://localhost:12345/callback":   false,
		"http://evil.example.com/callback":   false,
		"http://127.0.0.1.evil.com/callback": false,
		"http://user@127.0.0.1:1/callback":   false,
		"http://localhost:12345/callback#x":  false,
		"not a url":                          false,
	}
	for raw, want := range cases {
		if got := isLoopbackRedirect(raw); got != want {
			t.Errorf("isLoopbackRedirect(%q) = %v, want %v", raw, got, want)
		}
	}
}

func TestVerifyPKCE(t *testing.T) {
	verifier := strings.Repeat("a", 43)
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	if !verifyPKCE(verifier, challenge) {
		t.Fatal("valid PKCE rejected")
	}
	if verifyPKCE(verifier, challenge+"x") {
		t.Fatal("wrong challenge accepted")
	}
	if verifyPKCE("short", challenge) {
		t.Fatal("short verifier accepted")
	}
}

// TestOAuthFlow 走完 动态注册 → ZT 授权 → localhost 回调 → PKCE 换 token → 用 token 调用 MCP 的完整链路。
func TestOAuthFlow(t *testing.T) {
	const (
		ztSecret   = "test-zt-secret"
		signingKey = "test-oauth-signing-key"
		issuer     = "https://risk-control.example.com"
		redirect   = "http://127.0.0.1:54321/callback"
	)
	auth := &Auth{
		Tokens:         map[string]string{"static-token": "alice"},
		ZTSecret:       ztSecret,
		AccessTokenKey: signingKey,
	}
	srv := NewOAuthServer(auth, OAuthConfig{Enabled: true, Issuer: issuer, SigningKey: signingKey}, zap.NewNop().Sugar())

	r := jin.New()
	r.POST("/oauth/register", srv.Register)
	r.GET("/oauth/authorize", srv.Authorize)
	r.POST("/oauth/token", srv.Token)

	// 1. 动态客户端注册，只接受 loopback 回调。
	register := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/oauth/register", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(rec, req)
		return rec
	}
	rec := register(`{"redirect_uris":["https://evil.example.com/callback"]}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("non-loopback registration status = %d, want 400", rec.Code)
	}
	rec = register(`{"redirect_uris":["` + redirect + `"],"client_name":"claude-code"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("registration status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var registered struct {
		ClientID string `json:"client_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &registered); err != nil || registered.ClientID == "" {
		t.Fatalf("client_id missing: %v, body = %s", err, rec.Body.String())
	}

	verifier := strings.Repeat("v", 43)
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])

	authorizeURL := func() string {
		q := url.Values{
			"response_type":         {"code"},
			"client_id":             {registered.ClientID},
			"redirect_uri":          {redirect},
			"state":                 {"state-1"},
			"code_challenge":        {challenge},
			"code_challenge_method": {"S256"},
			"scope":                 {"mcp"},
			"resource":              {issuer + "/ai/mcp"},
		}
		return "/oauth/authorize?" + q.Encode()
	}
	zt := ztJWT(t, ztSecret, jwt.MapClaims{
		"iss": "zt", "username": "bob@baidu.com", "exp": time.Now().Add(time.Hour).Unix(),
	})

	// 2. 没有 ZT 身份时拒绝签发授权码（确保用户已登录）。
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, authorizeURL(), nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("authorize without zt status = %d, want 401", rec.Code)
	}

	// 3. 带 ZT 身份时 302 回 localhost，并带 code 与 state。
	getCode := func() string {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, authorizeURL(), nil)
		req.Header.Set("X-Zt-Authorization", zt)
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusFound {
			t.Fatalf("authorize status = %d, body = %s", rec.Code, rec.Body.String())
		}
		loc, err := url.Parse(rec.Header().Get("Location"))
		if err != nil {
			t.Fatalf("parse location: %v", err)
		}
		if loc.Host != "127.0.0.1:54321" || loc.Path != "/callback" {
			t.Fatalf("redirect = %s, want loopback callback", loc)
		}
		if loc.Query().Get("state") != "state-1" {
			t.Fatalf("state = %q", loc.Query().Get("state"))
		}
		if code := loc.Query().Get("code"); code != "" {
			return code
		}
		t.Fatal("authorization code missing")
		return ""
	}

	exchange := func(code, verifier string) *httptest.ResponseRecorder {
		form := url.Values{
			"grant_type":    {"authorization_code"},
			"client_id":     {registered.ClientID},
			"redirect_uri":  {redirect},
			"code":          {code},
			"code_verifier": {verifier},
		}
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.ServeHTTP(rec, req)
		return rec
	}

	// 4. 正确 verifier 换 token；授权码只能使用一次。
	code := getCode()
	rec = exchange(code, verifier)
	if rec.Code != http.StatusOK {
		t.Fatalf("token status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var tokenResp struct {
		AccessToken string `json:"access_token"`
		TokenType   string `json:"token_type"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &tokenResp); err != nil || tokenResp.AccessToken == "" {
		t.Fatalf("access_token missing: %v, body = %s", err, rec.Body.String())
	}
	if tokenResp.TokenType != "Bearer" || tokenResp.ExpiresIn != 3600 {
		t.Fatalf("token response = %+v", tokenResp)
	}
	if got := exchange(code, verifier).Code; got != http.StatusBadRequest {
		t.Fatalf("replayed code status = %d, want 400", got)
	}

	// 5. 错误 verifier 不能换 token。
	rec = exchange(getCode(), strings.Repeat("w", 43))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("wrong verifier status = %d, want 400", rec.Code)
	}

	// 6. access token 的 sub 就是 ZT 用户名，可直接用于 MCP 鉴权；静态 token 仍可用。
	if user, ok := auth.User("Bearer "+tokenResp.AccessToken, ""); !ok || user != "bob" {
		t.Fatalf("access token user = %q, %v; want bob, true", user, ok)
	}
	if user, ok := auth.User("static-token", ""); !ok || user != "alice" {
		t.Fatalf("static token user = %q, %v; want alice, true", user, ok)
	}
	if _, ok := auth.User("Bearer not.a.jwt", ""); ok {
		t.Fatal("invalid access token accepted")
	}
}
