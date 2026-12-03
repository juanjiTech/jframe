package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/juanjiTech/jframe/mod/secRiskDatasource/suyuan"
	"go.uber.org/zap"
)

// credentialRetry 为连接配置读取失败后的最短重试间隔，避免平台不可用时每次调用都去请求。
const credentialRetry = 30 * time.Second

// errMissingParam 表示连接配置里缺少必需的参数（平台侧配置变更或数据源不匹配）。
var errMissingParam = errors.New("datasource connector param missing")

// connector 是 /datasource/info 返回的 connector_conf 中用到的字段，语义与平台 ApiConnector 一致。
type connector struct {
	TargetURL string       `json:"target_url"`
	Method    string       `json:"method"`
	Headers   []connHeader `json:"headers"`
	Params    []connParam  `json:"params"`
	Data      string       `json:"data"`
}

type connHeader struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

type connParam struct {
	Name    string `json:"name"`
	Type    string `json:"type"` // "python" 表示由平台执行代码计算（签名、时间戳等），本项目在 Go 中实现
	Value   any    `json:"value"`
	Default any    `json:"default"`
}

// param 返回静态参数（非 python）的字符串值，不存在时返回 ""。
func (c *connector) param(name string) string {
	for _, p := range c.Params {
		if p.Name != name || p.Type == "python" {
			continue
		}
		return paramString(p.Value, p.Default)
	}
	return ""
}

// paramString 把连接配置里的标量参数转成字符串，与 Python str() 的结果一致。
func paramString(value, def any) string {
	v := value
	if v == nil || v == "" {
		v = def
	}
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case float64:
		if x == math.Trunc(x) {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'f', -1, 64)
	case json.Number:
		return x.String()
	case bool:
		return strconv.FormatBool(x)
	default:
		raw, _ := json.Marshal(v)
		return strings.Trim(string(raw), `"`)
	}
}

// header 返回连接配置中的静态请求头。
func (c *connector) header(key string) string {
	for _, h := range c.Headers {
		if strings.EqualFold(h.Key, key) {
			return h.Value
		}
	}
	return ""
}

// dsClient 是一个数据管理 api.<id> 数据源的客户端：连接配置懒加载，请求按 target_url 模板执行。
type dsClient struct {
	id       string // 数据管理中的数据源 ID，如 "risk_passid_tags"
	cfg      Config
	log      *zap.SugaredLogger
	suyuan   *suyuan.Client
	client   *http.Client
	registry *bnsRegistry // 同一个 Datasource 内按 BNS 名共享
	flow     *flowGate    // 出站请求的流控闸门，nil 表示不限流

	mu       sync.Mutex
	conn     *connector
	resolver *bnsResolver // target_url 为 bns:// 时非空
	lastErr  error
	lastTry  time.Time
}

// load 返回连接配置。读取失败后至少间隔 credentialRetry 再重试，成功后一直缓存。
func (d *dsClient) load(ctx context.Context) (*connector, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.conn != nil {
		return d.conn, nil
	}
	if d.lastErr != nil && time.Since(d.lastTry) < credentialRetry {
		return nil, d.lastErr
	}
	d.lastTry = time.Now()
	info, err := d.suyuan.DatasourceInfo(ctx, "api", d.id)
	if err != nil {
		d.lastErr = fmt.Errorf("load connector of api.%s: %w", d.id, err)
		return nil, d.lastErr
	}
	var conn connector
	if err := json.Unmarshal(info.ConnectorConf, &conn); err != nil {
		d.lastErr = fmt.Errorf("decode connector_conf of api.%s: %w", d.id, err)
		return nil, d.lastErr
	}
	if conn.TargetURL == "" {
		d.lastErr = fmt.Errorf("api.%s: target_url is empty", d.id)
		return nil, d.lastErr
	}
	var resolver *bnsResolver
	if name, ok := bnsName(conn.TargetURL); ok {
		resolver = d.registry.get(name, d.client)
	}
	d.conn, d.resolver, d.lastErr = &conn, resolver, nil
	return d.conn, nil
}

// bnsName 返回连接配置使用的 BNS 名（非 bns:// 地址返回 ""）。
func (d *dsClient) bnsName() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.resolver == nil {
		return ""
	}
	return d.resolver.name
}

// status 返回连接配置的加载状态，不触发读取，也不包含任何凭据。
func (d *dsClient) status() ConnectorStatus {
	d.mu.Lock()
	defer d.mu.Unlock()
	s := ConnectorStatus{ID: d.id, Loaded: d.conn != nil}
	if d.resolver != nil {
		s.BNS = d.resolver.name
	}
	if d.lastErr != nil {
		s.Error = d.lastErr.Error()
	}
	return s
}

// require 返回连接配置中的必需静态参数，缺失时报错。
func (d *dsClient) require(conn *connector, names ...string) error {
	for _, n := range names {
		if conn.param(n) == "" {
			return fmt.Errorf("%w: api.%s param %q", errMissingParam, d.id, n)
		}
	}
	return nil
}

// execute 按连接配置发起一次请求。
//
// values 提供 target_url / headers 中所有 {:name} 占位符的取值：签名、时间戳等由调用方用 Go 计算后传入，
// 用户输入（uid、phone、ip 等）须先经 QueryEscape 再放入 values，避免 +、&、# 等字符破坏 query。
// body 为 string 或 []byte 时原样发送（连接配置未指定 Content-Type 时不设置）；其它非 nil 值按 JSON 发送，
// 此时若 headers 未指定 Content-Type 则设为 application/json；nil 表示无请求体。
// target_url 为 bns://<name>/<path> 时先解析实例。
func (d *dsClient) execute(ctx context.Context, values map[string]string, body any) ([]byte, error) {
	conn, err := d.load(ctx)
	if err != nil {
		return nil, err
	}
	target, err := expand(conn.TargetURL, values)
	if err != nil {
		return nil, fmt.Errorf("api.%s target_url: %w", d.id, err)
	}
	method := strings.ToUpper(conn.Method)
	if method == "" {
		method = http.MethodGet
	}
	var raw []byte
	isJSON := false
	switch b := body.(type) {
	case nil:
	case string:
		raw = []byte(b)
	case []byte:
		raw = b
	default:
		if raw, err = json.Marshal(body); err != nil {
			return nil, err
		}
		isJSON = true
	}
	headers := map[string]string{}
	for _, h := range conn.Headers {
		v, err := expand(h.Value, values)
		if err != nil {
			return nil, fmt.Errorf("api.%s header %s: %w", d.id, h.Key, err)
		}
		headers[h.Key] = v
	}
	if isJSON && !hasHeader(headers, "Content-Type") {
		headers["Content-Type"] = "application/json"
	}

	log := d.log
	d.mu.Lock()
	resolver := d.resolver
	d.mu.Unlock()
	if resolver != nil {
		host, err := resolver.pick(ctx)
		if err != nil {
			log.Warnw("datasource api unavailable", "datasource", d.id, "bns", resolver.name, "error", err)
			return nil, err
		}
		target = "http://" + host + strings.TrimPrefix(target, "bns://"+resolver.name)
	}
	data, err := doRequest(ctx, d.flow, d.client, log, d.id, method, target, headers, raw)
	return data, err
}

func hasHeader(headers map[string]string, key string) bool {
	for k := range headers {
		if strings.EqualFold(k, key) {
			return true
		}
	}
	return false
}

// bnsName 判断 target_url 是否为 bns:// 地址，返回 BNS 名。
func bnsName(target string) (string, bool) {
	rest, ok := strings.CutPrefix(target, "bns://")
	if !ok {
		return "", false
	}
	name, _, _ := strings.Cut(rest, "/")
	return name, name != ""
}

// expand 把模板中的 {:name} 替换为 values[name]；缺少任一占位符取值时返回错误，避免悄悄用平台测试参数发请求。
func expand(tpl string, values map[string]string) (string, error) {
	var sb strings.Builder
	for {
		start := strings.Index(tpl, "{:")
		if start < 0 {
			sb.WriteString(tpl)
			return sb.String(), nil
		}
		end := strings.Index(tpl[start:], "}")
		if end < 0 {
			return "", fmt.Errorf("%w: unterminated {:...} in template", errMissingParam)
		}
		end += start
		name := tpl[start+2 : end]
		v, ok := values[name]
		if !ok {
			return "", fmt.Errorf("%w: %q", errMissingParam, name)
		}
		sb.WriteString(tpl[:start])
		sb.WriteString(v)
		tpl = tpl[end+1:]
	}
}

// q 对用户输入做 query 转义，用于放入 target_url 的占位符。
func q(v string) string {
	return url.QueryEscape(v)
}

// getJSON 发起 GET 请求并解析 JSON 响应。
func getJSON[T any](ctx context.Context, d *dsClient, values map[string]string, out *T) error {
	data, err := d.execute(ctx, values, nil)
	if err != nil {
		return err
	}
	return decodeJSON(data, out)
}

// postJSON 以 JSON 请求体发起请求并解析 JSON 响应。
func postJSON[T any](ctx context.Context, d *dsClient, values map[string]string, body any, out *T) error {
	data, err := d.execute(ctx, values, body)
	if err != nil {
		return err
	}
	return decodeJSON(data, out)
}

// md5Signed 返回“BNS + md5(ak+ts+sk)”类数据源的公共 query 参数（timestamp、sign、appkey）。
// 与连接配置中的 python 参数 ts/sign 一致：ts 为秒级时间戳，sign = md5(ak + ts + sk)。
func md5Signed(ak, sk string) map[string]string {
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	return map[string]string{"ak": ak, "ts": ts, "sign": md5Hex(ak + ts + sk)}
}
