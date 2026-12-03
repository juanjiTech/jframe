package api

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/juanjiTech/jframe/mod/secRiskDatasource/portrait"
	"go.uber.org/zap"
)

// 集成测试访问真实的溯源平台“数据管理”及上游数据源，需要环境变量 SUYUAN_API_KEY；
// 可选 SUYUAN_BASE_URL 覆盖平台地址，SEC_RISK_TEST_* 覆盖测试目标。
//
//	SUYUAN_API_KEY=... go test ./mod/secRiskDatasource/api -run Integration -v
//
// 未设置 SUYUAN_API_KEY 时跳过。

const (
	// 合成测试值，避免把真实账号/设备/网络标识写进仓库与测试日志。
	testUID     = "1000000001"
	testPhone   = "13800138000"
	testIP      = "203.0.113.10"
	testRiskIP  = "203.0.113.11"
	testIP2     = "198.51.100.20"
	testCUID    = "AAAA1111BBBB2222CCCC3333DDDD4444"
	testIOSCUID = "EEEE1111FFFF2222GGGG3333HHHH4444"
)

func integrationDS(t *testing.T) *Datasource {
	t.Helper()
	key := os.Getenv("SUYUAN_API_KEY")
	if key == "" {
		t.Skip("SUYUAN_API_KEY not set")
	}
	d := New(Config{SuyuanBaseURL: os.Getenv("SUYUAN_BASE_URL"), SuyuanAPIKey: key, Timeout: 15 * time.Second},
		zap.NewNop().Sugar(), portrait.Config{Enabled: true})
	t.Cleanup(d.Close)
	return d
}

func integrationCtx(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	return ctx
}

func envOr(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

// dump 记录数据源返回的数据形态；默认只输出字节数，避免把上游的个人信息写进测试日志。
// 需要核对字段时设置 SEC_RISK_DEBUG_DUMP=1（仅在可信本地环境使用）。
func dump(t *testing.T, name string, v any, err error) {
	t.Helper()
	if err != nil {
		t.Errorf("%s: %v", name, err)
		return
	}
	b, err := json.Marshal(v)
	if err != nil {
		t.Errorf("%s: marshal: %v", name, err)
		return
	}
	if os.Getenv("SEC_RISK_DEBUG_DUMP") != "1" {
		t.Logf("%s: ok (%d bytes)", name, len(b))
		return
	}
	if len(b) > 4000 {
		b = append(b[:4000], []byte("...")...)
	}
	t.Logf("%s: %s", name, b)
}

func TestIntegrationConnectors(t *testing.T) {
	d := integrationDS(t)
	ctx := integrationCtx(t)
	for _, c := range d.clients {
		conn, err := c.load(ctx)
		if err != nil {
			t.Errorf("api.%s: %v", c.id, err)
			continue
		}
		// target_url 的 query 可能带固定密钥，只打印主机与路径。
		target := conn.TargetURL
		if u, err := url.Parse(target); err == nil {
			target = u.Scheme + "://" + u.Host + u.Path
		}
		t.Logf("api.%s ok: %s %s params=%d headers=%d", c.id, conn.Method, target, len(conn.Params), len(conn.Headers))
	}
}

func TestIntegrationURL(t *testing.T) {
	d := integrationDS(t)
	ctx := integrationCtx(t)
	for _, u := range []string{"https://www.baidu.com", "tieba.baidu.com", "https://example.invalid/"} {
		s, err := d.URL.Check(ctx, u)
		dump(t, "URL.Check "+u, s, err)
	}
}

func TestIntegrationPhone(t *testing.T) {
	d := integrationDS(t)
	ctx := integrationCtx(t)
	phone := envOr("SEC_RISK_TEST_PHONE", testPhone)
	m, err := d.Phone.MobileRisk(ctx, phone)
	dump(t, "Phone.MobileRisk", m, err)
	h, err := d.Phone.Haoma(ctx, phone)
	dump(t, "Phone.Haoma", h, err)
	p, err := d.Phone.PassInfoByMobile(ctx, phone)
	dump(t, "Phone.PassInfoByMobile", p, err)
}

func TestIntegrationAccount(t *testing.T) {
	d := integrationDS(t)
	ctx := integrationCtx(t)
	uid := envOr("SEC_RISK_TEST_UID", testUID)

	s, err := d.Account.SixinDanger(ctx, []string{uid, "1000000002"})
	dump(t, "Account.SixinDanger", s, err)
	tags, err := d.Account.RiskTags(ctx, uid)
	dump(t, "Account.RiskTags", tags, err)
	p, err := d.Account.PassInfo(ctx, uid)
	dump(t, "Account.PassInfo", p, err)
	h, err := d.Account.HitHistory(ctx, uid, 1, 3)
	dump(t, "Account.HitHistory", h, err)
	l, err := d.Account.HTJList(ctx, "passid", uid)
	dump(t, "Account.HTJList", l, err)
	mj, err := d.Account.Majiahao(ctx, uid)
	dump(t, "Account.Majiahao", mj, err)
	b, err := d.Account.BlankUser(ctx, uid)
	dump(t, "Account.BlankUser", b, err)
	loc, err := d.Account.MobileLocation(ctx, uid)
	dump(t, "Account.MobileLocation", loc, err)
	w, err := d.Account.Whitelist(ctx, []string{uid})
	dump(t, "Account.Whitelist", w, err)
}

func TestIntegrationDevice(t *testing.T) {
	d := integrationDS(t)
	ctx := integrationCtx(t)
	cuid := envOr("SEC_RISK_TEST_CUID", testCUID)
	iosCUID := envOr("SEC_RISK_TEST_IOS_CUID", testIOSCUID)

	f, err := d.Device.Factors(ctx, cuid, "android")
	dump(t, "Device.Factors android", f, err)
	f, err = d.Device.Factors(ctx, iosCUID, "")
	dump(t, "Device.Factors ios(auto)", f, err)
	l, err := d.Device.HTJList(ctx, cuid)
	dump(t, "Device.HTJList", l, err)
	p, err := d.Device.Portrait(ctx, cuid)
	dump(t, "Device.Portrait", p, err)
}

func TestIntegrationIP(t *testing.T) {
	d := integrationDS(t)
	ctx := integrationCtx(t)
	ip := envOr("SEC_RISK_TEST_IP", testIP)

	b, err := d.IP.Basic(ctx, ip)
	dump(t, "IP.Basic", b, err)
	b, err = d.IP.Basic(ctx, "8.8.8.8")
	dump(t, "IP.Basic overseas", b, err)
	h, err := d.IP.HighThreats(ctx, testRiskIP)
	dump(t, "IP.HighThreats", h, err)
	th, err := d.IP.Threats(ctx, testRiskIP)
	dump(t, "IP.Threats", th, err)
	lv, err := d.IP.HTJLevel(ctx, testIP2)
	dump(t, "IP.HTJLevel", lv, err)
	hh, err := d.IP.HitHistory(ctx, testRiskIP, 1, 3)
	dump(t, "IP.HitHistory", hh, err)
}
