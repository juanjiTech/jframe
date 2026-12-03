package api

import (
	"context"
	"fmt"
	"strconv"
	"time"
)

// URLCheckAPI 对应数据管理 api.bsb_url_check（网址安全状态查询，百度网址安全中心）。
// 请求体为原始 URL 字符串，key 已在 target_url 中。
type URLCheckAPI struct {
	gsb *dsClient // api.google_safe_browsing_api（谷歌安全浏览，经内网代理），可选
	bsb *dsClient
}

func newURLCheckAPI(d *Datasource) *URLCheckAPI {
	return &URLCheckAPI{bsb: d.newDS("bsb_url_check"), gsb: d.newDS("google_safe_browsing_api")}
}

// URLStatus 是安全中心对一个 URL 的判定。
//
// Main/Sub/Grand 为主类/子类/细分编码，Range 为匹配范围编码；数据管理中没有编码含义表，这里原样返回。
// 已确认的取值：Main=1 表示安全；Main=0 且 Range=0 表示库中未收录（更新时间为本次查询时间）。
type URLStatus struct {
	URL    string `json:"url"`
	Main   int    `json:"main"`
	Sub    int    `json:"sub"`
	Grand  int    `json:"grand"`
	Range  int    `json:"range"`
	Update string `json:"update"` // 安全中心记录更新时间（北京时间）
	Source string `json:"source"`
}

// Verdict 给出保守结论：safe（库中标记安全）、unsafe（命中风险，编码原样返回）、unknown（未收录）。
func (s URLStatus) Verdict() string {
	switch {
	case s.Main == 1:
		return "safe"
	case s.Main == 0 && s.Range == 0:
		return "unknown"
	default:
		return "unsafe"
	}
}

// Check 查询一个或多个 URL（body 原样发送，与连接配置 data={:url} 一致）。
func (a *URLCheckAPI) Check(ctx context.Context, rawURL string) ([]URLStatus, error) {
	data, err := a.bsb.execute(ctx, map[string]string{}, rawURL)
	if err != nil {
		return nil, err
	}
	var out struct {
		Result []struct {
			URL    string      `json:"url"`
			Main   jsonNumber  `json:"main"`
			Sub    jsonNumber  `json:"sub"`
			Grand  jsonNumber  `json:"grand"`
			Range  jsonNumber  `json:"range"`
			Update jsonNumber  `json:"update"`
			Source interface{} `json:"source"`
		} `json:"result"`
	}
	if err := decodeJSON(data, &out); err != nil {
		return nil, fmt.Errorf("bsb_url_check: %w", err)
	}
	items := make([]URLStatus, 0, len(out.Result))
	for _, r := range out.Result {
		items = append(items, URLStatus{
			URL: r.URL, Main: int(r.Main), Sub: int(r.Sub), Grand: int(r.Grand), Range: int(r.Range),
			Update: formatUnix(r.Update, "2006-01-02 15:04:05"), Source: paramString(r.Source, nil),
		})
	}
	return items, nil
}

// GoogleSafeBrowsing 查询谷歌安全浏览（经内网代理），mode 为 prefix / full。
// 响应结构由代理决定，原样返回；代理不可用时返回错误，调用方应容错。
func (a *URLCheckAPI) GoogleSafeBrowsing(ctx context.Context, rawURL, mode string) (map[string]any, error) {
	if mode == "" {
		mode = "prefix"
	}
	var out map[string]any
	err := postJSON(ctx, a.gsb, map[string]string{}, struct {
		URL  string `json:"url"`
		Mode string `json:"mode"`
	}{rawURL, mode}, &out)
	return out, err
}

// jsonNumber 兼容 JSON 中的数字与数字字符串。
type jsonNumber float64

func (n *jsonNumber) UnmarshalJSON(b []byte) error {
	s := string(b)
	if s == "null" {
		return nil
	}
	if len(s) >= 2 && s[0] == '"' {
		s = s[1 : len(s)-1]
	}
	if s == "" {
		return nil
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return fmt.Errorf("invalid number %q: %w", string(b), err)
	}
	*n = jsonNumber(f)
	return nil
}

// CST 为北京时间（UTC+8），数据源中的时间戳按北京时间格式化，与平台 Python 侧一致。
var CST = time.FixedZone("CST", 8*3600)

// formatUnix 把秒/毫秒时间戳格式化为北京时间字符串，ts 为 0 时返回 ""。
func formatUnix(n jsonNumber, layout string) string {
	if n == 0 {
		return ""
	}
	sec := int64(n)
	if sec >= 1e12 {
		sec /= 1000
	}
	return time.Unix(sec, 0).In(CST).Format(layout)
}
