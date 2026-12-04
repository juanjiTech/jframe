package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/juanjiTech/jframe/mod/mcp/handler"
	"github.com/juanjiTech/jframe/mod/mcp/handler/account"
	"github.com/juanjiTech/jframe/mod/mcp/handler/device"
	"github.com/juanjiTech/jframe/mod/mcp/handler/iprisk"
	"github.com/juanjiTech/jframe/mod/mcp/handler/phone"
	"github.com/juanjiTech/jframe/mod/mcp/handler/urlcheck"
	"github.com/juanjiTech/jframe/mod/secRiskDatasource/api"
	"github.com/juanjiTech/jframe/mod/secRiskDatasource/portrait"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.uber.org/zap"
)

// 模拟环境中的测试目标：以 2 结尾的是有风险的，其余是干净的。
const (
	cleanUID   = "10001"
	riskyUID   = "10002"
	noInfoUID  = "10003" // Pass 账号信息接口返回 500
	cleanPhone = "13800138000"
	cleanCUID  = "AAAA1111BBBB2222CCCC3333DDDD4444"
	riskyCUID  = "EEEE1111FFFF2222GGGG3333HHHH4444"
	cleanIP    = "1.1.1.1"
	riskyIP    = "2.2.2.2"
)

const (
	fakeAK   = "1234567890abcdef" // 号码安全数据源用 ak 作 AES key，需 16 字节
	fakeSK   = "1234567890abcdefghij"
	fakeSalt = "salt"
)

// fakeEnv 模拟溯源平台 /datasource/info、各数据源上游与私信危险用户名单接口。
type fakeEnv struct {
	ds       *api.Datasource
	fail     map[string]bool // 路径 → 返回 500
	sixinErr bool
}

func (e *fakeEnv) connectorConf(upstream, id string) string {
	signed := upstream + "/" + id + "?sign={:sign}&timestamp={:ts}&appkey={:ak}"
	aksk := `{"name":"ak","value":"` + fakeAK + `"},{"name":"sk","value":"` + fakeSK + `"}`
	switch id {
	case "bsb_url_check":
		return `{"target_url":"` + upstream + `/bsb_url_check","method":"post","params":[]}`
	case "risk_intel_mobile_risk":
		return `{"target_url":"` + signed + `","method":"post","params":[` + aksk + `]}`
	case "sec_risk_haoma":
		return `{"target_url":"` + upstream + `/sec_risk_haoma?appkey={:ak}&checkStr={:checkStr}&s={:s}&nonce={:ts}","method":"post","data":"{:data}","params":[{"name":"ak","value":"` + fakeAK + `"},{"name":"sk","value":"` + fakeSK + `"},{"name":"salt","value":"` + fakeSalt + `"}]}`
	case "risk_intel_user_info_by_mobile":
		return `{"target_url":"` + upstream + `/risk_intel_user_info_by_mobile?mobile={:mobile}&sign={:sign}&timestamp={:ts}&appkey={:ak}","params":[` + aksk + `]}`
	case "pass_mobile_location":
		return `{"target_url":"` + signed + `","method":"post","params":[` + aksk + `]}`
	case "risk_passid_tags":
		return `{"target_url":"` + upstream + `/risk_passid_tags?uid={:uid}&sign={:sign}&timestamp={:ts}&appkey={:ak}","params":[` + aksk + `]}`
	case "risk_intel_user_info":
		return `{"target_url":"` + upstream + `/risk_intel_user_info?passid={:uid}&sign={:sign}&timestamp={:ts}&appkey={:ak}","params":[` + aksk + `]}`
	case "htj_info_list":
		return `{"target_url":"` + signed + `","method":"post","params":[` + aksk + `]}`
	case "htj_ymg_hit_history":
		return `{"target_url":"` + upstream + `/htj_ymg_hit_history?query={:query}&page={:page}&size={:size}&sign={:sign}&timestamp={:ts}&appkey={:ak}","method":"get","params":[` + aksk + `]}`
	case "pass_majiahao":
		return `{"target_url":"` + upstream + `/pass_majiahao?{:_query}","method":"post","params":[` + aksk + `]}`
	case "pass_blankuser_tag":
		return `{"target_url":"` + upstream + `/pass_blankuser_tag?uid={:uid}&ak={:ak}&ts={:ts}&tk={:tk}","method":"post","params":[` + aksk + `]}`
	case "account_profile_whitelist":
		return `{"target_url":"` + upstream + `/account_profile_whitelist","method":"post","params":[]}`
	case "haotianjing":
		return `{"target_url":"` + signed + `","method":"post","params":[` + aksk + `]}`
	case "ip_info_basic":
		return `{"target_url":"` + upstream + `/ip_info_basic?ip={:ip}","params":[]}`
	case "ip_info_high":
		return `{"target_url":"` + upstream + `/ip_info_high","method":"post","params":[]}`
	case "ip_info_risk":
		return `{"target_url":"` + upstream + `/ip_info_risk?ip={:ip}&days_ago=7","params":[]}`
	case "get_ip_address":
		return `{"target_url":"` + signed + `","method":"post","params":[` + aksk + `]}`
	}
	return ""
}

func newFakeEnv(t *testing.T) *fakeEnv {
	t.Helper()
	e := &fakeEnv{fail: map[string]bool{}}
	upstream := httptest.NewServer(http.HandlerFunc(e.serve))
	t.Cleanup(upstream.Close)
	platform := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/datasource/info" || r.Header.Get("X-Sfp-Token") != "test-token" || r.URL.Query().Get("type") != "api" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		conf := e.connectorConf(upstream.URL, r.URL.Query().Get("id"))
		if conf == "" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = fmt.Fprintf(w, `{"success":true,"data":{"id":%q,"connector_conf":%s}}`, r.URL.Query().Get("id"), conf)
	}))
	t.Cleanup(platform.Close)
	sixin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if e.sixinErr {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		uids := strings.Split(r.URL.Query().Get("uids"), ",")
		results := map[string]any{}
		for _, uid := range uids {
			if uid == riskyUID {
				results[uid] = map[string]any{"status": "highrisk", "hit_tables": []string{"三方极速脱端"}}
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"errno": 0, "status": "success", "results": results})
	}))
	t.Cleanup(sixin.Close)
	e.ds = api.New(api.Config{SuyuanBaseURL: platform.URL, SuyuanAPIKey: "test-token", SixinURL: sixin.URL + "/check"},
		zap.NewNop().Sugar(), portrait.Config{Enabled: false})
	return e
}

// serve 按路径识别数据源，按查询目标返回预置数据。
func (e *fakeEnv) serve(w http.ResponseWriter, r *http.Request) {
	if e.fail[r.URL.Path] {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	body, _ := io.ReadAll(r.Body)
	q := r.URL.Query()
	write := func(s string) { _, _ = w.Write([]byte(s)) }
	passInfo := func(uid string) string {
		return `{"passid":` + uid + `,"username":"u` + uid + `","displayName":"用户` + uid + `","secureMobile":"138****8000","secureEmail":"","gender":1,"regTimestamp":1700000000,"userType":"1","userState":"0","regType":"1","mobileStatus":"1","userSource":"","cardType":"0"}`
	}
	hitRecord := func(uid, ip string) string {
		return `{"passid":"` + uid + `","ip":"` + ip + `","ip_location":"中国,北京,北京","score":90,"rule_hit":["r1"],"tags":["t1"],"update_ts":1700000000,"biz":"tieba","action":"1","ua":"Mozilla/5.0","url":"https://www.example.com/a?b=1"}`
	}
	switch r.URL.Path {
	case "/bsb_url_check":
		switch string(body) {
		case "https://bad.example.com":
			write(`{"result":[{"url":"https://bad.example.com","main":2,"sub":3,"grand":2001,"range":1,"update":1700000000}]}`)
		case "https://safe.example.com/":
			write(`{"result":[{"url":"https://safe.example.com/","main":1,"sub":0,"grand":0,"range":0,"update":1700000000}]}`)
		default:
			write(`{"result":[{"url":` + strconv.Quote(string(body)) + `,"main":0,"sub":0,"grand":0,"range":0,"update":1700000000}]}`)
		}
	case "/risk_intel_mobile_risk":
		phoneID := jsonField(body, "phone")
		if phoneID == cleanPhone {
			write(`{"code":0,"data":{"phone":{"val":"` + phoneID + `","score":"0","level":"0","tags":[]}}}`)
			return
		}
		write(`{"code":0,"data":{"phone":{"val":"` + phoneID + `","score":"80","level":"3","tags":["诈骗"],"detail":{},"info":{}}}}`)
	case "/sec_risk_haoma":
		write(`{"status":200,"msg":"success","data":{}}`)
	case "/risk_intel_user_info_by_mobile":
		if q.Get("mobile") == cleanPhone {
			write(`{"code":0,"message":"ok","data":` + passInfo(cleanUID) + `}`)
			return
		}
		write(`{"code":0,"message":"ok","data":{}}`)
	case "/pass_mobile_location":
		write(`{"data":{"mobile_country":"中国","mobile_province":"山东","mobile_city":"青岛"}}`)
	case "/risk_passid_tags":
		if q.Get("uid") == riskyUID {
			write(`{"code":0,"data":[{"tag":"MARK_7000","expired_at":1893456000,"level":1,"created_at":1700000000,"score":95},{"tag":"UNKNOWN_X","expired_at":1893456000,"level":2,"created_at":1700000000,"score":10}]}`)
			return
		}
		write(`{"code":0,"data":[]}`)
	case "/risk_intel_user_info":
		if q.Get("passid") == noInfoUID {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		write(`{"code":0,"message":"ok","data":` + passInfo(q.Get("passid")) + `}`)
	case "/htj_info_list":
		if strings.Contains(string(body), riskyUID) {
			write(`{"retCode":"0","result":{"records":[{"type":"passid","val":"` + riskyUID + `","code":"tb_flow_rk","name":"贴吧刷流量","status":"1","attr":"black","level":"H","deadline":"2099-01-01 00:00:00"},{"type":"passid","val":"` + riskyUID + `","code":"x","name":"已过期","attr":"black","level":"L","deadline":"2001-01-01 00:00:00"},{"type":"passid","val":"` + riskyUID + `","code":"y","name":"白名单","attr":"white","level":"","deadline":"2099-01-01 00:00:00"}]}}`)
			return
		}
		if strings.Contains(string(body), riskyCUID) {
			write(`{"retCode":"0","result":{"records":[{"type":"cuid","val":"` + riskyCUID + `","code":"c_mod","name":"改机设备","status":"1","attr":"black","level":"M","deadline":"2099-01-01 00:00:00"}]}}`)
			return
		}
		write(`{"retCode":"0","result":{"records":[]}}`)
	case "/htj_ymg_hit_history":
		if query := q.Get("query"); query == riskyUID || query == riskyIP {
			write(`{"code":0,"total":2,"size":1000,"page":1,"data":[` + hitRecord(riskyUID, riskyIP) + `]}`)
			return
		}
		write(`{"code":0,"total":0,"size":1000,"page":1,"data":[]}`)
	case "/pass_majiahao":
		if strings.Contains(q.Get("key"), riskyUID) || strings.Contains(string(body), riskyUID) {
			write(`{"ErrNo":0,"Msg":"","Data":{"d":["a","zz"]}}`)
			return
		}
		write(`{"ErrNo":100400,"Msg":"tag not exist","Data":{}}`)
	case "/pass_blankuser_tag":
		if q.Get("uid") == riskyUID {
			write(`{"Data":{"pass":"1"}}`)
			return
		}
		write(`{"Data":{"pass":"0"}}`)
	case "/account_profile_whitelist":
		write(`{"data":{"results":{"` + cleanUID + `":{"status":0,"msg":"ok","data":{"is_white_user":true}},"` + riskyUID + `":{"status":0,"msg":"ok","data":{"is_white_user":false}}}}}`)
	case "/haotianjing":
		if strings.Contains(string(body), riskyCUID) {
			write(`{"code":0,"data":{"os":"android","zid":"z1","x":"x1","sid":"s1","rt":{"inject":"H","modify_tool":"H","future_key":"H"},"t":["inject","modify_tool","future_key"],"iptag":[],"iparea":{"ip":"` + riskyIP + `"}}}`)
			return
		}
		write(`{"code":0,"data":{"os":"ios","rt":{},"t":[]}}`)
	case "/ip_info_basic":
		ip := q.Get("ip")
		if ip == "9.9.9.9" {
			write(`{"code":0,"data":{"ip":"9.9.9.9","country":"美国","province":"California","city":"Los Angeles","isp":"Google","idc":"","base_station":""}}`)
			return
		}
		write(`{"code":0,"data":{"ip":"` + ip + `","country":"中国","province":"广东","city":"深圳","isp":"电信","idc":"","base_station":"深圳基站"}}`)
	case "/ip_info_high":
		if strings.Contains(string(body), riskyIP) {
			write(`{"code":0,"data":[{"ip":"` + riskyIP + `","event_day":"2025-11-28","source":"ymg","risk_type":"proxy","risk_level":6,"risk_score":60,"create_ts":1700000000,"risk_desc":"代理池IP"}]}`)
			return
		}
		write(`{"code":0,"data":[]}`)
	case "/ip_info_risk":
		if q.Get("ip") == riskyIP {
			write(`{"code":0,"data":[{"ip":"` + riskyIP + `","event_day":"2025-11-29","source":"hg","risk_type":"crawler","risk_level":"5","risk_score":"50","create_ts":1700000000,"risk_desc":"近7天天级高频爬虫"}]}`)
			return
		}
		write(`{"code":0,"data":[]}`)
	case "/get_ip_address":
		ip := jsonField(body, "ip")
		if ip == "3.3.3.3" {
			write(`{"code":0,"msg":"ok","data":{"ip":{"val":"3.3.3.3","score":"0","level":"1","loc":{"country":"中国","province":"上海","city":"上海","isp":"联通","idc":1,"baseStation":0,"scene":"IDC","owner":"未知","latitude":"31.2","longitude":"121.4"},"detail":{},"tags":[],"info":{}}}}`)
			return
		}
		write(`{"code":0,"msg":"ok","data":{"ip":{"val":"` + ip + `","score":"0","level":"4","loc":{"scene":"机构专线","owner":"东方有线"},"detail":{},"tags":[],"info":{}}}}`)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// jsonField 读取 JSON 对象里一个字符串字段（fake 上游用，不做严格校验）。
func jsonField(data []byte, key string) string {
	var m map[string]any
	if json.Unmarshal(data, &m) != nil {
		return ""
	}
	s, _ := m[key].(string)
	return s
}

// newTestSession 用内存传输把 LoadTool 注册的工具接到一个 MCP 客户端上。
func newTestSession(t *testing.T, env *fakeEnv) *mcp.ClientSession {
	t.Helper()
	server := mcp.NewServer(&mcp.Implementation{Name: "sec-risk-mcp", Version: "v1.0.0"}, nil)
	LoadTool(server, &MCPToolDependency{DS: env.ds, Log: zap.NewNop().Sugar()})
	ct, st := mcp.NewInMemoryTransports()
	if _, err := server.Connect(context.Background(), st, nil); err != nil {
		t.Fatal(err)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil)
	session, err := client.Connect(context.Background(), ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

// callTool 调用工具并把结构化结果解析到 out。
func callTool(t *testing.T, s *mcp.ClientSession, name string, args any, out any) *mcp.CallToolResult {
	t.Helper()
	res, err := s.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("CallTool %s: %v", name, err)
	}
	if out != nil && res.StructuredContent != nil {
		raw, _ := json.Marshal(res.StructuredContent)
		if err := json.Unmarshal(raw, out); err != nil {
			t.Fatalf("decode %s result: %v\n%s", name, err, raw)
		}
	}
	return res
}

func TestListTools(t *testing.T) {
	s := newTestSession(t, newFakeEnv(t))
	var names []string
	for tool, err := range s.Tools(context.Background(), nil) {
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, tool.Name)
		if tool.Description == "" || tool.InputSchema == nil {
			t.Errorf("tool %s lacks description or schema", tool.Name)
		}
	}
	slices.Sort(names)
	want := slices.Clone(ToolNames)
	slices.Sort(want)
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("tools = %v, want %v", names, ToolNames)
	}
}

func TestPing(t *testing.T) {
	s := newTestSession(t, newFakeEnv(t))
	var res struct {
		Ping string `json:"ping"`
		User string `json:"user"`
	}
	callTool(t, s, "ping", map[string]any{}, &res)
	if !strings.Contains(res.Ping, "service is sec-risk-mcp") || res.User != handler.Unknown {
		t.Fatalf("ping = %+v", res)
	}
}

func TestToolRejectsBadInput(t *testing.T) {
	s := newTestSession(t, newFakeEnv(t))
	cases := []struct {
		tool string
		args map[string]any
	}{
		{"account-risk-query", map[string]any{"uid": ""}},
		{"account-risk-query", map[string]any{"uid": "abc"}},
		{"phone-risk-query", map[string]any{"phone": "123"}},
		{"device-risk-query", map[string]any{"cuid": "中文"}},
		{"ip-risk-query", map[string]any{"ip": "1.1.1.256"}},
		{"url-safety-check", map[string]any{"url": "ftp://x.com"}},
	}
	for _, c := range cases {
		res := callTool(t, s, c.tool, c.args, nil)
		if !res.IsError {
			t.Errorf("%s(%v) should return an error result", c.tool, c.args)
		}
	}
}

func TestURLSafetyCheck(t *testing.T) {
	s := newTestSession(t, newFakeEnv(t))
	cases := []struct {
		url     string
		verdict string
		main    int
	}{
		{"bad.example.com", "risk", 2},
		{"https://safe.example.com/", "normal", 1},
		{"unknown.example.org", "unknown", 0},
	}
	for _, c := range cases {
		var r urlcheck.Result
		callTool(t, s, "url-safety-check", map[string]any{"url": c.url}, &r)
		if r.Verdict != c.verdict || r.Error != "" {
			t.Errorf("%s = %s / %q; want %s", c.url, r.Verdict, r.Error, c.verdict)
		}
		if r.Codes == nil || r.Codes["main"] != c.main {
			t.Errorf("%s codes = %v; want main=%d", c.url, r.Codes, c.main)
		}
		if r.URL != c.url {
			t.Errorf("url = %q; want %q", r.URL, c.url)
		}
	}

	env := newFakeEnv(t)
	env.fail["/bsb_url_check"] = true
	s = newTestSession(t, env)
	var out urlcheck.Result
	callTool(t, s, "url-safety-check", map[string]any{"url": "x.example.com"}, &out)
	if out.Error == "" || out.Verdict != "" {
		t.Errorf("upstream failure should set error, got %+v", out)
	}
}

func TestPhoneRiskQuery(t *testing.T) {
	s := newTestSession(t, newFakeEnv(t))
	var out phone.Result
	callTool(t, s, "phone-risk-query", map[string]any{"phone": "+86 138-0013-8000"}, &out)
	if out.Phone != cleanPhone {
		t.Fatalf("phone = %q", out.Phone)
	}
	if out.Verdict != "normal" || len(out.Tags) != 0 {
		t.Errorf("clean = %s / %v", out.Verdict, out.Tags)
	}
	callTool(t, s, "phone-risk-query", map[string]any{"phone": "13900139000"}, &out)
	if out.Verdict != "risk" || strings.Join(out.Tags, ",") != "诈骗" {
		t.Errorf("risky = %s / %v", out.Verdict, out.Tags)
	}

	env := newFakeEnv(t)
	env.fail["/risk_intel_mobile_risk"] = true
	env.fail["/sec_risk_haoma"] = true
	s = newTestSession(t, env)
	callTool(t, s, "phone-risk-query", map[string]any{"phone": cleanPhone}, &out)
	if out.Verdict != "unknown" || len(out.QueryErrors) != 2 {
		t.Errorf("all risk sources failed: %s / %v", out.Verdict, out.QueryErrors)
	}
}

func TestAccountRiskQuery(t *testing.T) {
	s := newTestSession(t, newFakeEnv(t))
	var clean account.Result
	callTool(t, s, "account-risk-query", map[string]any{"uid": cleanUID}, &clean)
	if clean.Verdict != "normal" || strings.Join(clean.Tags, ",") != "账户画像白名单" {
		t.Errorf("clean = %s / %v", clean.Verdict, clean.Tags)
	}

	var risky account.Result
	callTool(t, s, "account-risk-query", map[string]any{"uid": riskyUID}, &risky)
	if risky.Verdict != "highrisk" || len(risky.QueryErrors) != 0 {
		t.Errorf("risky = %s / %v", risky.Verdict, risky.QueryErrors)
	}
	for _, want := range []string{"三方极速脱端", "已知爬虫-YMG", "UNKNOWN_X", "贴吧刷流量", "批量机器行为", "未知标签zz", "Pass 三无白号"} {
		if !slices.Contains(risky.Tags, want) {
			t.Errorf("risky tags miss %q: %v", want, risky.Tags)
		}
	}
	// 账号的请求级风控流水（rule_hit r1 / tags t1）属于用户请求数据，不得出现。
	for _, bad := range []string{"r1", "t1"} {
		if slices.Contains(risky.Tags, bad) {
			t.Errorf("risky tags leak request data %q: %v", bad, risky.Tags)
		}
	}

	// 私信危险用户名单不可用时结论为 risk（其他数据源照常返回）。
	env := newFakeEnv(t)
	env.sixinErr = true
	s = newTestSession(t, env)
	callTool(t, s, "account-risk-query", map[string]any{"uid": riskyUID}, &risky)
	if risky.Verdict != "risk" || risky.QueryErrors["sixin_danger_user"] == "" {
		t.Errorf("sixin down: %s / %v", risky.Verdict, risky.QueryErrors)
	}
}

func TestDeviceRiskQuery(t *testing.T) {
	s := newTestSession(t, newFakeEnv(t))
	var clean device.Result
	callTool(t, s, "device-risk-query", map[string]any{"cuid": cleanCUID + "|3"}, &clean)
	if clean.CUID != cleanCUID || clean.Verdict != "normal" || len(clean.Tags) != 0 {
		t.Errorf("clean = %s / %s / %v", clean.CUID, clean.Verdict, clean.Tags)
	}

	var risky device.Result
	callTool(t, s, "device-risk-query", map[string]any{"cuid": riskyCUID}, &risky)
	if risky.Verdict != "highrisk" || strings.Join(risky.Tags, ",") != "注入,改机工具,future_key,改机设备" {
		t.Errorf("risky = %s / %v", risky.Verdict, risky.Tags)
	}

	env := newFakeEnv(t)
	env.fail["/haotianjing"] = true
	s = newTestSession(t, env)
	callTool(t, s, "device-risk-query", map[string]any{"cuid": cleanCUID}, &risky)
	if risky.Verdict != "unknown" || len(risky.Tags) != 0 || risky.QueryErrors["haotianjing"] == "" {
		t.Errorf("factors down: %s / %v / %v", risky.Verdict, risky.Tags, risky.QueryErrors)
	}
}

func TestIPRiskQuery(t *testing.T) {
	s := newTestSession(t, newFakeEnv(t))
	var out iprisk.Result
	callTool(t, s, "ip-risk-query", map[string]any{"ip": cleanIP}, &out)
	if out.Verdict != "normal" || len(out.Tags) != 0 {
		t.Errorf("clean = %s / %v", out.Verdict, out.Tags)
	}
	if out.Country != "中国" || out.Province != "广东" || out.City != "深圳" || out.ISP != "电信" || out.BaseStation != "深圳基站" || out.Owner != "东方有线" || out.Scene != "机构专线" {
		t.Errorf("clean attrs = %+v", out)
	}

	callTool(t, s, "ip-risk-query", map[string]any{"ip": riskyIP}, &out)
	if out.Verdict != "risk" {
		t.Errorf("risky verdict = %s", out.Verdict)
	}
	// 只有威胁情报标签：经该 IP 发出的用户请求记录（rule_hit r1 / tags t1）不得出现。
	if strings.Join(out.Tags, ",") != "近7天天级高频爬虫,代理池IP" {
		t.Errorf("risky tags = %v", out.Tags)
	}
	if out.Country != "中国" || out.City != "深圳" || out.ISP != "电信" || out.Owner != "东方有线" {
		t.Errorf("risky attrs = %+v", out)
	}

	callTool(t, s, "ip-risk-query", map[string]any{"ip": "::ffff:9.9.9.9"}, &out)
	if out.IP != "9.9.9.9" || out.Verdict != "normal" || len(out.Tags) != 0 {
		t.Errorf("mapped = %s / %s / %v", out.IP, out.Verdict, out.Tags)
	}
	if out.Country != "美国" || out.City != "Los Angeles" || out.ISP != "Google" {
		t.Errorf("mapped attrs = %+v", out)
	}

	env := newFakeEnv(t)
	env.fail["/ip_info_risk"] = true
	env.fail["/ip_info_high"] = true
	s = newTestSession(t, env)
	callTool(t, s, "ip-risk-query", map[string]any{"ip": cleanIP}, &out)
	if out.Verdict != "unknown" || len(out.QueryErrors) != 2 {
		t.Errorf("threat intel down: %s / %v", out.Verdict, out.QueryErrors)
	}

	// 基础情报不可用时，地理位置与运营商由昊天镜归属信息补齐。
	env = newFakeEnv(t)
	env.fail["/ip_info_basic"] = true
	s = newTestSession(t, env)
	out = iprisk.Result{}
	callTool(t, s, "ip-risk-query", map[string]any{"ip": "3.3.3.3"}, &out)
	if out.Country != "中国" || out.Province != "上海" || out.City != "上海" || out.ISP != "联通" || out.IDC != "1" || out.BaseStation != "0" {
		t.Errorf("fallback attrs = %+v", out)
	}
	if out.Verdict != "normal" || out.QueryErrors["ip_info_basic"] == "" {
		t.Errorf("basic down: %s / %v", out.Verdict, out.QueryErrors)
	}
}

// IP 与账号工具都不得请求风控流水（htj_ymg_hit_history 是用户请求数据）。
func TestToolsDoNotTouchHitHistory(t *testing.T) {
	env := newFakeEnv(t)
	env.fail["/htj_ymg_hit_history"] = true
	s := newTestSession(t, env)

	var ipOut iprisk.Result
	res := callTool(t, s, "ip-risk-query", map[string]any{"ip": riskyIP}, &ipOut)
	if len(ipOut.QueryErrors) != 0 {
		t.Errorf("ip: hit history must not be queried: %v", ipOut.QueryErrors)
	}
	raw, _ := json.Marshal(res.StructuredContent)
	for _, bad := range []string{"r1", "t1", "Mozilla", "example.com", riskyUID, "tieba", "1700000000"} {
		if strings.Contains(string(raw), bad) {
			t.Errorf("ip result leaks request data %q: %s", bad, raw)
		}
	}

	var accOut account.Result
	res = callTool(t, s, "account-risk-query", map[string]any{"uid": riskyUID}, &accOut)
	if len(accOut.QueryErrors) != 0 {
		t.Errorf("account: hit history must not be queried: %v", accOut.QueryErrors)
	}
	raw, _ = json.Marshal(res.StructuredContent)
	for _, bad := range []string{`"r1"`, `"t1"`, "Mozilla", "example.com", riskyIP, "tieba", "1700000000"} {
		if strings.Contains(string(raw), bad) {
			t.Errorf("account result leaks request data %q: %s", bad, raw)
		}
	}
}

func TestSourceTimeoutIsReported(t *testing.T) {
	env := newFakeEnv(t)
	env.ds = api.New(api.Config{SuyuanBaseURL: "http://127.0.0.1:1", SuyuanAPIKey: "test-token", Timeout: 200 * time.Millisecond},
		zap.NewNop().Sugar(), portrait.Config{Enabled: false})
	s := newTestSession(t, env)
	var out iprisk.Result
	callTool(t, s, "ip-risk-query", map[string]any{"ip": cleanIP}, &out)
	if out.Verdict != "unknown" || len(out.QueryErrors) != 4 || len(out.Tags) != 0 {
		t.Errorf("platform down: %s / %d / %v", out.Verdict, len(out.QueryErrors), out.Tags)
	}
}
