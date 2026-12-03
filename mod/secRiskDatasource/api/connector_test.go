package api

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/juanjiTech/jframe/mod/secRiskDatasource/portrait"
	"github.com/juanjiTech/jframe/mod/secRiskDatasource/suyuan"
	"go.uber.org/zap"
)

func TestExpand(t *testing.T) {
	got, err := expand("/x?uid={:uid}&sign={:sign}", map[string]string{"uid": "123", "sign": "abc"})
	if err != nil || got != "/x?uid=123&sign=abc" {
		t.Fatalf("expand = %q, %v", got, err)
	}
	if _, err := expand("/x?uid={:uid}", map[string]string{}); !errors.Is(err, errMissingParam) {
		t.Fatalf("expected errMissingParam, got %v", err)
	}
	if _, err := expand("/x?uid={:uid", map[string]string{"uid": "1"}); err == nil {
		t.Fatal("expected error for unterminated placeholder")
	}
	if got, _ := expand("/plain", nil); got != "/plain" {
		t.Fatalf("expand plain = %q", got)
	}
}

func TestBNSName(t *testing.T) {
	if name, ok := bnsName("bns://group.a.b.c.all/v1/x?q=1"); !ok || name != "group.a.b.c.all" {
		t.Fatalf("bnsName = %q %v", name, ok)
	}
	if _, ok := bnsName("http://host/path"); ok {
		t.Fatal("http url should not be bns")
	}
	if _, ok := bnsName("bns://"); ok {
		t.Fatal("empty bns name should not match")
	}
}

func TestURLStatusVerdict(t *testing.T) {
	cases := []struct {
		s    URLStatus
		want string
	}{
		{URLStatus{Main: 1, Sub: 1, Grand: 2189, Range: 2}, "safe"},
		{URLStatus{Main: 0, Range: 0, Grand: 2191}, "unknown"},
		{URLStatus{Main: 2, Range: 1}, "unsafe"},
	}
	for _, c := range cases {
		if got := c.s.Verdict(); got != c.want {
			t.Errorf("%+v verdict = %s, want %s", c.s, got, c.want)
		}
	}
}

func TestFormatUnix(t *testing.T) {
	if got := formatUnix(1700000000, "2006-01-02 15:04:05"); got != "2023-11-15 06:13:20" {
		t.Fatalf("seconds: %s", got)
	}
	if got := formatUnix(1700000000123, "2006-01-02 15:04:05"); got != "2023-11-15 06:13:20" {
		t.Fatalf("milliseconds: %s", got)
	}
	if got := formatUnix(0, "2006-01-02 15:04:05"); got != "" {
		t.Fatalf("zero: %q", got)
	}
}

func TestJSONNumberUnmarshal(t *testing.T) {
	var out struct {
		A jsonNumber `json:"a"`
		B jsonNumber `json:"b"`
		C jsonNumber `json:"c"`
		D jsonNumber `json:"d"`
	}
	if err := decodeJSON([]byte(`{"a": "0", "b": 12, "c": null, "d": 1795264978844}`), &out); err != nil {
		t.Fatal(err)
	}
	if out.A != 0 || out.B != 12 || out.C != 0 || out.D != 1795264978844 {
		t.Fatalf("unexpected: %+v", out)
	}
	if out.B.String() != "12" || out.A.String() != "0" {
		t.Fatalf("String: %s %s", out.A.String(), out.B.String())
	}
}

// fakePlatform 用 httptest 模拟溯源平台 /datasource/info，返回给定 connector_conf。
func fakePlatform(t *testing.T, conf string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/datasource/info" || r.Header.Get("X-Sfp-Token") != "test-token" {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"success": false, "message": "Permission denied"}`))
			return
		}
		_, _ = w.Write([]byte(`{"success": true, "data": {"id": "x", "connector_conf": ` + conf + `}}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestDatasourceInfoPermissionDenied(t *testing.T) {
	srv := fakePlatform(t, `{}`)
	c := suyuan.New(srv.URL, "wrong", 0)
	_, err := c.DatasourceInfo(context.Background(), "api", "x")
	if !errors.Is(err, suyuan.ErrPermission) {
		t.Fatalf("expected ErrPermission, got %v", err)
	}
	c = suyuan.New(srv.URL, "test-token", 0)
	info, err := c.DatasourceInfo(context.Background(), "api", "x")
	if err != nil || info.ID != "x" {
		t.Fatalf("DatasourceInfo = %+v, %v", info, err)
	}
}

func portraitDisabled() portrait.Config { return portrait.Config{Enabled: false} }

// TestExecuteTemplates 覆盖：连接配置懒加载、{:name} 替换、header 替换、原始字符串体与 JSON 体、URL 解析。
func TestExecuteTemplates(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch r.URL.Path {
		case "/raw": // bsb_url_check：body 为原始 URL 字符串
			_, _ = w.Write([]byte(`{"result":[{"url":"` + string(body) + `","main":1,"sub":1,"grand":2189,"range":2,"update":"1700000000"}]}`))
		default: // ip_info_basic：Bearer 头 + query 中的 ip
			_, _ = w.Write([]byte(`{"code":200,"data":{"country":"中国","ip":"` + r.URL.Query().Get("ip") + `","auth":"` + r.Header.Get("Authorization") + `"}}`))
		}
	}))
	defer upstream.Close()

	platform := fakePlatform(t, `{"target_url":"`+upstream.URL+`/raw?key=K","method":"post","params":[{"name":"url","value":"www.baidu.com"}],"data":"{:url}"}`)
	d := New(Config{SuyuanBaseURL: platform.URL, SuyuanAPIKey: "test-token"}, zap.NewNop().Sugar(), portraitDisabled())
	statuses, err := d.URL.Check(context.Background(), "http://www.baidu.com")
	if err != nil {
		t.Fatal(err)
	}
	if len(statuses) != 1 || statuses[0].URL != "http://www.baidu.com" || statuses[0].Verdict() != "safe" || statuses[0].Update != "2023-11-15 06:13:20" {
		t.Fatalf("URL.Check = %+v", statuses)
	}
}

// TestExecuteHeadersAndQuery 覆盖静态 header（Bearer）与 {:ip} 占位符替换、用户输入的 query 转义。
func TestExecuteHeadersAndQuery(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/ip-info/basic" {
			t.Errorf("path = %s", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"code":200,"data":{"country":"中国","ip":"` + r.URL.Query().Get("ip") + `","auth":"` + r.Header.Get("Authorization") + `"}}`))
	}))
	defer upstream.Close()
	platform := fakePlatform(t, `{"target_url":"`+upstream.URL+`/v1/ip-info/basic?ip={:ip}","headers":[{"key":"Authorization","value":"Bearer T"}]}`)
	d := New(Config{SuyuanBaseURL: platform.URL, SuyuanAPIKey: "test-token"}, zap.NewNop().Sugar(), portraitDisabled())
	basic, err := d.IP.Basic(context.Background(), "2001:db8::1")
	if err != nil {
		t.Fatal(err)
	}
	if basic.IP != "2001:db8::1" || basic.Country != "中国" || basic.Overseas {
		t.Fatalf("IP.Basic = %+v", basic)
	}
}

// TestExecuteMissingParamAndStatus 覆盖缺少占位符取值与非 200 响应。
func TestExecuteMissingParamAndStatus(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(`{"ErrNo":502}`))
	}))
	defer upstream.Close()
	platform := fakePlatform(t, `{"target_url":"`+upstream.URL+`/x?uid={:uid}","method":"post"}`)
	d := New(Config{SuyuanBaseURL: platform.URL, SuyuanAPIKey: "test-token"}, zap.NewNop().Sugar(), portraitDisabled())
	ds := d.newDS("demo")
	if _, err := ds.execute(context.Background(), map[string]string{}, nil); !errors.Is(err, errMissingParam) {
		t.Fatalf("expected errMissingParam, got %v", err)
	}
	data, err := ds.execute(context.Background(), map[string]string{"uid": "1"}, nil)
	var se *StatusError
	if !errors.As(err, &se) || se.Status != http.StatusBadGateway || string(data) != `{"ErrNo":502}` {
		t.Fatalf("expected StatusError with body, got %v, %s", err, data)
	}
	// 连接配置只读取一次：平台此时不可用也不影响已加载的数据源。
	platform.Close()
	if _, err := ds.execute(context.Background(), map[string]string{"uid": "1"}, nil); err == nil {
		t.Fatal("expected non-200 error")
	}
}

// TestExecuteBNS 覆盖 bns:// 地址：通过自定义 lookup 解析实例，并把实例写进请求地址。
func TestExecuteBNS(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"data":{"raw":"` + r.URL.RawQuery + `","ct":"` + r.Header.Get("Content-Type") + `"}}`))
	}))
	defer upstream.Close()
	platform := fakePlatform(t, `{"target_url":"bns://group.demo.all/v1/x?uid={:uid}&ts={:ts}","method":"get","headers":[{"key":"Content-Type","value":"application/json"}]}`)
	d := New(Config{SuyuanBaseURL: platform.URL, SuyuanAPIKey: "test-token"}, zap.NewNop().Sugar(), portraitDisabled())
	ds := d.newDS("demo")
	host := strings.TrimPrefix(upstream.URL, "http://")
	lookups := 0
	d.bns.lookup = func(ctx context.Context, client *http.Client, name string) ([]string, error) {
		lookups++
		if name != "group.demo.all" {
			t.Errorf("bns name = %s", name)
		}
		return []string{host}, nil
	}
	var out struct {
		Data struct {
			Raw string `json:"raw"`
			CT  string `json:"ct"`
		} `json:"data"`
	}
	if err := getJSON(context.Background(), ds, map[string]string{"uid": "42", "ts": "1"}, &out); err != nil {
		t.Fatal(err)
	}
	if out.Data.Raw != "uid=42&ts=1" || out.Data.CT != "application/json" {
		t.Fatalf("unexpected upstream call: %+v", out.Data)
	}
	if ds.bnsName() != "group.demo.all" {
		t.Fatalf("bnsName = %s", ds.bnsName())
	}
	// 同名 BNS 的数据源共享解析器：第二个数据源（同一平台配置）不再触发解析。
	ds2 := d.newDS("demo2")
	if err := getJSON(context.Background(), ds2, map[string]string{"uid": "42", "ts": "1"}, &out); err != nil {
		t.Fatal(err)
	}
	if lookups != 1 {
		t.Fatalf("bns lookups = %d, want 1", lookups)
	}
}
