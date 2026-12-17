package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.uber.org/zap"
)

func TestAuthLookup(t *testing.T) {
	a := &Auth{Tokens: map[string]string{"tok-1": "alice"}}
	cases := []struct {
		header string
		user   string
		ok     bool
	}{
		{"tok-1", "alice", true},
		{"Bearer tok-1", "alice", true},
		{" bearer  tok-1 ", "alice", true},
		{"", "", false},
		{"tok-2", "", false},
		{"Bearer", "", false},
	}
	for _, c := range cases {
		user, ok := a.Lookup(c.header)
		if ok != c.ok || user != c.user {
			t.Errorf("Lookup(%q) = %q, %v; want %q, %v", c.header, user, ok, c.user, c.ok)
		}
	}
}

// callToolReq 构造一个带 Authorization 头的工具调用请求。
func callToolReq(token string, args string) *mcp.CallToolRequest {
	h := http.Header{}
	if token != "" {
		h.Set("Authorization", token)
	}
	return &mcp.CallToolRequest{
		Params: &mcp.CallToolParamsRaw{Name: "ping", Arguments: json.RawMessage(args)},
		Extra:  &mcp.RequestExtra{Header: h},
	}
}

func TestMiddlewareAuth(t *testing.T) {
	auth := &Auth{Tokens: map[string]string{"tok-1": "alice"}}
	var gotUser string
	next := func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		gotUser = User(ctx)
		return &mcp.CallToolResult{Content: nil}, nil
	}
	mw := MiddlewareChain(zap.NewNop().Sugar(), auth, nil, nil)(next)

	if _, err := mw(context.Background(), "tools/call", callToolReq("", `{}`)); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("missing token: %v", err)
	}
	if _, err := mw(context.Background(), "tools/call", callToolReq("bad", `{}`)); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("bad token: %v", err)
	}
	// 没有 Extra（非 HTTP 传输）时同样视为未认证。
	if _, err := mw(context.Background(), "tools/call", &mcp.CallToolRequest{Params: &mcp.CallToolParamsRaw{Name: "ping"}}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("no extra: %v", err)
	}
	if _, err := mw(context.Background(), "tools/call", callToolReq("Bearer tok-1", `{}`)); err != nil {
		t.Fatalf("valid token: %v", err)
	}
	if gotUser != "alice" {
		t.Fatalf("user in ctx = %q", gotUser)
	}
	if Logger(context.Background()) == nil {
		t.Fatal("Logger should never be nil")
	}

	auth.AllowAnonymous = true
	if _, err := mw(context.Background(), "tools/call", callToolReq("", `{}`)); err != nil {
		t.Fatalf("anonymous: %v", err)
	}
	if gotUser != "anonymous" {
		t.Fatalf("anonymous user = %q", gotUser)
	}
}

const testZTSecret = "test-zt-secret"

// ztJWT 用指定密钥签发一个 HS256 JWT，模拟 Zero Trust 网关注入的 X-Zt-Authorization。
func ztJWT(t *testing.T, secret string, claims jwt.MapClaims) string {
	t.Helper()
	signed, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(secret))
	if err != nil {
		t.Fatalf("sign jwt: %v", err)
	}
	return signed
}

// extCallToolReq 构造同时带静态 token 与网关身份的请求。
func extCallToolReq(authHeader, ztHeader, args string) *mcp.CallToolRequest {
	h := http.Header{}
	if authHeader != "" {
		h.Set("Authorization", authHeader)
	}
	if ztHeader != "" {
		h.Set("X-Zt-Authorization", ztHeader)
	}
	return &mcp.CallToolRequest{
		Params: &mcp.CallToolParamsRaw{Name: "ping", Arguments: json.RawMessage(args)},
		Extra:  &mcp.RequestExtra{Header: h},
	}
}

func TestZTUser(t *testing.T) {
	auth := &Auth{Tokens: map[string]string{"tok-1": "alice"}, ZTSecret: testZTSecret}
	valid := ztJWT(t, testZTSecret, jwt.MapClaims{
		"iss": "zt", "username": "bob@baidu.com", "exp": time.Now().Add(time.Hour).Unix(),
	})
	expired := ztJWT(t, testZTSecret, jwt.MapClaims{
		"iss": "zt", "username": "bob", "exp": time.Now().Add(-time.Minute).Unix(),
	})
	wrongSig := ztJWT(t, "another-secret", jwt.MapClaims{
		"iss": "zt", "username": "bob", "exp": time.Now().Add(time.Hour).Unix(),
	})
	noUser := ztJWT(t, testZTSecret, jwt.MapClaims{
		"iss": "zt", "exp": time.Now().Add(time.Hour).Unix(),
	})
	noneAlg, err := jwt.NewWithClaims(jwt.SigningMethodNone, jwt.MapClaims{
		"iss": "zt", "username": "bob", "exp": time.Now().Add(time.Hour).Unix(),
	}).SignedString(jwt.UnsafeAllowNoneSignatureType)
	if err != nil {
		t.Fatalf("sign none jwt: %v", err)
	}

	cases := []struct {
		name, authHeader, ztHeader, user string
		ok                               bool
	}{
		{"valid zt", "", valid, "bob", true},
		{"valid zt beats static", "tok-1", valid, "bob", true},
		{"invalid zt falls back to static", "tok-1", "bad", "alice", true},
		{"expired zt", "", expired, "", false},
		{"wrong signature", "", wrongSig, "", false},
		{"no username", "", noUser, "", false},
		{"alg none", "", noneAlg, "", false},
	}
	for _, c := range cases {
		user, ok := auth.User(c.authHeader, c.ztHeader)
		if ok != c.ok || user != c.user {
			t.Errorf("%s: User() = %q, %v; want %q, %v", c.name, user, ok, c.user, c.ok)
		}
	}

	// 未配置密钥时忽略 X-Zt-Authorization。
	disabled := &Auth{Tokens: map[string]string{"tok-1": "alice"}}
	if user, ok := disabled.User("", valid); ok || user != "" {
		t.Errorf("zt disabled should be ignored, got %q, %v", user, ok)
	}
}

func TestMiddlewareZTAuth(t *testing.T) {
	auth := &Auth{Tokens: map[string]string{"tok-1": "alice"}, ZTSecret: testZTSecret}
	var gotUser string
	next := func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		gotUser = User(ctx)
		return &mcp.CallToolResult{Content: nil}, nil
	}
	mw := MiddlewareChain(zap.NewNop().Sugar(), auth, nil, nil)(next)

	valid := ztJWT(t, testZTSecret, jwt.MapClaims{
		"iss": "zt", "username": "bob", "exp": time.Now().Add(time.Hour).Unix(),
	})
	if _, err := mw(context.Background(), "tools/call", extCallToolReq("", valid, `{}`)); err != nil {
		t.Fatalf("valid zt: %v", err)
	}
	if gotUser != "bob" {
		t.Fatalf("user in ctx = %q, want bob", gotUser)
	}

	// 网关身份优先于客户端静态 token。
	if _, err := mw(context.Background(), "tools/call", extCallToolReq("tok-1", valid, `{}`)); err != nil {
		t.Fatalf("zt with static token: %v", err)
	}
	if gotUser != "bob" {
		t.Fatalf("user in ctx = %q, want bob", gotUser)
	}

	// 匿名 ZT token（无 username）不能当作有效身份。
	anonymous := ztJWT(t, testZTSecret, jwt.MapClaims{
		"iss": "zt", "exp": time.Now().Add(time.Hour).Unix(),
	})
	if _, err := mw(context.Background(), "tools/call", extCallToolReq("", anonymous, `{}`)); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("anonymous zt without username: %v", err)
	}
}

func TestRateLimiterPerUser(t *testing.T) {
	rl := NewRateLimiter(5 * time.Second)
	now := time.Now()
	if wait, ok := rl.Allow("alice", now); !ok {
		t.Fatalf("first call should pass, wait=%v", wait)
	}
	if wait, ok := rl.Allow("alice", now.Add(4*time.Second)); ok || wait <= 0 {
		t.Fatalf("second call within interval should be rejected, wait=%v ok=%v", wait, ok)
	}
	// 其他用户不受影响。
	if _, ok := rl.Allow("bob", now.Add(time.Second)); !ok {
		t.Fatal("other users should not be limited")
	}
	// 间隔结束后恢复。
	if _, ok := rl.Allow("alice", now.Add(5*time.Second)); !ok {
		t.Fatal("call after interval should pass")
	}
	// 禁止时提示里带联系人。
	msg := RateLimitMessage(5*time.Second, 3*time.Second)
	if !strings.Contains(msg, "5 秒") || !strings.Contains(msg, RateLimitContact) || !strings.Contains(msg, "3 秒") {
		t.Fatalf("unexpected message: %s", msg)
	}
	if RateLimitLabel(0) != "" || RateLimitLabel(5*time.Second) != "每个用户每 5 秒 1 次" {
		t.Fatalf("unexpected label: %q / %q", RateLimitLabel(0), RateLimitLabel(5*time.Second))
	}
}

func TestMiddlewareRateLimitExemptsPing(t *testing.T) {
	auth := &Auth{Tokens: map[string]string{"tok-1": "alice"}}
	name := "account-risk-query"
	next := func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		return &mcp.CallToolResult{}, nil
	}
	mw := MiddlewareChain(zap.NewNop().Sugar(), auth, nil, NewRateLimiter(5*time.Second))(next)
	req := func(tool string) *mcp.CallToolRequest {
		return &mcp.CallToolRequest{
			Params: &mcp.CallToolParamsRaw{Name: tool, Arguments: json.RawMessage(`{}`)},
			Extra:  &mcp.RequestExtra{Header: http.Header{"Authorization": []string{"tok-1"}}},
		}
	}
	if _, err := mw(context.Background(), "tools/call", req(name)); err != nil {
		t.Fatalf("first business call: %v", err)
	}
	res, err := mw(context.Background(), "tools/call", req(name))
	if err != nil {
		t.Fatalf("second call should return tool result, err=%v", err)
	}
	ctr, ok := res.(*mcp.CallToolResult)
	if !ok || !ctr.IsError || len(ctr.Content) == 0 {
		t.Fatalf("second call should be rate limited, got %#v", res)
	}
	if text, ok := ctr.Content[0].(*mcp.TextContent); !ok || !strings.Contains(text.Text, RateLimitContact) {
		t.Fatalf("rate limited message missing contact: %#v", ctr.Content[0])
	}
	// ping 不受限制，可连续调用。
	for i := 0; i < 3; i++ {
		if _, err := mw(context.Background(), "tools/call", req(PingToolName)); err != nil {
			t.Fatalf("ping call %d: %v", i, err)
		}
	}
}
