// Package api 是 HTTP API 类数据源的客户端，一个数据源一个文件，对应溯源平台“数据管理”中的 api.* 数据源。
// 行为与平台的 Python ApiConnector 一致：默认超时 10s，BNS 每 180s 重新解析并随机选实例，
// 非 200 的响应体同样返回给调用方。
//
// 签名数据源（BNS + md5(ak+ts+sk)、pandora crc32 tk、号码安全 AES 等）不在代码中保存 ak/sk：
// 首次调用时用溯源平台 API key（请求头 X-Sfp-Token）从 /datasource/info 读取连接配置，
// 只保存在内存中；读取失败时至少间隔 credentialRetry 再重试。
package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/juanjiTech/jframe/core/kernel"
	"github.com/juanjiTech/jframe/mod/secRiskDatasource/portrait"
	"github.com/juanjiTech/jframe/mod/secRiskDatasource/suyuan"
	"go.uber.org/zap"
	"golang.org/x/sync/errgroup"
)

// Config 来自 secRiskDatasource 模块配置。
type Config struct {
	// SuyuanBaseURL 为溯源平台 API 地址，默认 suyuan.BaseURL。
	SuyuanBaseURL string
	// SuyuanAPIKey 为溯源平台 API key，用于读取数据源的连接配置（含 ak/sk）。
	SuyuanAPIKey string
	// Timeout 为单个数据源请求的超时时间，默认 10s（ApiConnector timeout_ms 默认 10000）。
	Timeout time.Duration
	// BNSResolveURL 为通过 noah 解析 BNS 实例的接口地址，默认 noahAPI。
	BNSResolveURL string
	// SixinURL 为账号“私信危险用户”查询接口（不在数据管理中），默认 DefaultSixinURL。
	SixinURL string
	// Flow 为出站请求的流程控制（并发上限与排队），零值使用默认配置。
	Flow FlowConfig
}

const (
	defaultTimeout = 10 * time.Second
	maxBodyBytes   = 32 << 20
	// DefaultSixinURL 是账号风险的首选数据源：私信危险用户名单（支持多 uid，逗号分隔）。
	DefaultSixinURL = "http://huangzheng01.bcc-szzj.baidu.com/hz/check_sixin_danger_user_multi.php"
)

func (c Config) withDefaults() Config {
	if c.Timeout <= 0 {
		c.Timeout = defaultTimeout
	}
	if c.BNSResolveURL == "" {
		c.BNSResolveURL = noahAPI
	}
	if c.SixinURL == "" {
		c.SixinURL = DefaultSixinURL
	}
	return c
}

// ErrRequest 表示请求没有拿到响应（连接失败、超时等），调用方可用 errors.Is 区分。
var ErrRequest = errors.New("datasource api request failed")

// StatusError 表示拿到了非 200 响应。响应体与 ApiConnector 一样照常返回，调用方据此判断结果是否可用。
type StatusError struct {
	Name   string
	Path   string
	Status int
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("datasource api %s %s: status %d", e.Name, e.Path, e.Status)
}

// Datasource 是全部风控数据源的集合，注册到内核供 MCP 工具使用。
type Datasource struct {
	cfg    Config
	log    *zap.SugaredLogger
	suyuan *suyuan.Client
	bns    *bnsRegistry
	flow   *flowGate // 全部出站请求共用的流控闸门

	clients []*dsClient

	Portrait *portrait.Portrait
	URL      *URLCheckAPI
	Phone    *PhoneAPI
	Account  *AccountAPI
	Device   *DeviceAPI
	IP       *IPRiskAPI
}

// New 创建全部数据源。此处不访问网络，连接配置在首次调用时读取。
func New(cfg Config, log *zap.SugaredLogger, portraitCfg portrait.Config) *Datasource {
	cfg = cfg.withDefaults()
	d := &Datasource{
		cfg:    cfg,
		log:    log,
		suyuan: suyuan.New(cfg.SuyuanBaseURL, cfg.SuyuanAPIKey, cfg.Timeout),
		bns:    &bnsRegistry{lookup: noahLookup(cfg.BNSResolveURL), named: map[string]*bnsResolver{}},
		flow:   newFlowGate(cfg.Flow),
	}
	// 账号与设备共用昊天镜名单库，账号与 IP 共用风控记录，各自只创建一个客户端。
	htjList := d.newDS("htj_info_list")
	hitHistory := d.newDS("htj_ymg_hit_history")
	d.Portrait = portrait.New(d.suyuan, portraitCfg, log)
	d.URL = newURLCheckAPI(d)
	d.Phone = newPhoneAPI(d)
	d.Account = newAccountAPI(d, htjList, hitHistory)
	d.Device = newDeviceAPI(d, htjList, d.Portrait)
	d.IP = newIPRiskAPI(d, hitHistory)
	return d
}

// Close 释放数据源持有的连接。
func (d *Datasource) Close() {
	d.Portrait.Close()
}

// newDS 创建一个数据管理 api.<id> 的客户端。
func (d *Datasource) newDS(id string) *dsClient {
	c := &dsClient{
		id:       id,
		cfg:      d.cfg,
		log:      d.log.Named("api." + id),
		suyuan:   d.suyuan,
		client:   &http.Client{Timeout: d.cfg.Timeout},
		registry: d.bns,
		flow:     d.flow,
	}
	d.clients = append(d.clients, c)
	return c
}

// Check 预热全部数据源的连接配置（最多 4 个并发），只报告状态，不阻止启动。
func (d *Datasource) Check(ctx context.Context) {
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(4)
	for _, c := range d.clients {
		g.Go(func() error {
			if _, err := c.load(gctx); err != nil {
				d.log.Warnw("load datasource connector failed, will retry on call", "datasource", c.id, "error", err)
			} else {
				d.log.Infow("datasource connector loaded", "datasource", c.id, "bns", c.bnsName())
			}
			return nil
		})
	}
	_ = g.Wait()
}

// ConnectorStatus 是单个数据源连接配置的加载状态，不含任何凭据。
type ConnectorStatus struct {
	ID     string `json:"id"`            // 数据管理中的数据源 ID
	Loaded bool   `json:"loaded"`        // 连接配置是否已从数据管理读取
	BNS    string `json:"bns,omitempty"` // 目标为 BNS 时的服务名
	Error  string `json:"error,omitempty"`
}

// Status 返回全部数据源连接配置的加载状态（按 ID 排序），不触发读取。
func (d *Datasource) Status() []ConnectorStatus {
	out := make([]ConnectorStatus, 0, len(d.clients))
	for _, c := range d.clients {
		out = append(out, c.status())
	}
	slices.SortFunc(out, func(a, b ConnectorStatus) int { return strings.Compare(a.ID, b.ID) })
	return out
}

// FlowStatus 返回流程控制的配置与状态：各数据源的并发上限、在途与排队数、累计请求数与排队时长。
func (d *Datasource) FlowStatus() FlowStatus {
	return d.flow.status()
}

// Init 创建数据源并注册到内核。注册类型为 *Datasource，使用方以 var ds *Datasource; hub.Load(&ds) 获取。
func Init(hub *kernel.Hub, cfg Config, portraitCfg portrait.Config) (*Datasource, error) {
	ds := New(cfg, hub.Log.Named("datasource"), portraitCfg)
	hub.Map(&ds)
	return ds, nil
}

// doRequest 先经过流控闸门（flow 为 nil 时不限流）再发送请求并读取响应体，记录数据源、地址、状态码、耗时、大小与排队时长
// （不记录含签名的 query）。与 ApiConnector 一致，非 200 的响应体照常返回，同时返回 *StatusError 并记 Warn；
// 没有拿到响应时返回 ErrRequest；排队超时返回 ErrQueueTimeout（请求没有发出）。
func doRequest(ctx context.Context, flow *flowGate, client *http.Client, log *zap.SugaredLogger, name, method, target string, headers map[string]string, body []byte) ([]byte, error) {
	queueFields := []any{}
	if flow != nil {
		release, _, waited, err := flow.acquire(ctx, name)
		if err != nil {
			log.Warnw("datasource api request not sent", "datasource", name, "error", err)
			return nil, err
		}
		defer release()
		queueFields = []any{"queue_ms", waited.Milliseconds()}
	}
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, reader)
	if err != nil {
		// 原始错误可能带完整 target_url（含 ak/sign），不透传。
		return nil, fmt.Errorf("%w: %s: invalid request", ErrRequest, name)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	host, path := req.URL.Host, req.URL.Path
	begin := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		// *url.Error 带完整 URL（含 sign），只保留底层错误。
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		log.Warnw("datasource api request failed", append([]any{"datasource", name, "host", host, "path", path,
			"elapsed_ms", time.Since(begin).Milliseconds(), "error", err}, queueFields...)...)
		return nil, fmt.Errorf("%w: %s %s: %w", ErrRequest, name, path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	fields := []any{"datasource", name, "host", host, "path", path, "status", resp.StatusCode,
		"elapsed_ms", time.Since(begin).Milliseconds(), "bytes", len(data)}
	fields = append(fields, queueFields...)
	if err != nil {
		log.Warnw("datasource api read body failed", append(fields, "error", err)...)
		return nil, fmt.Errorf("%w: %s %s: read body: %w", ErrRequest, name, path, err)
	}
	if resp.StatusCode != http.StatusOK {
		// 响应体可能回显查询目标或数据片段，不写日志、不向上返回。
		log.Warnw("datasource api non-200 response", fields...)
		return data, &StatusError{Name: name, Path: path, Status: resp.StatusCode}
	}
	log.Infow("datasource api request", fields...)
	return data, nil
}

func truncate(b []byte, n int) string {
	if len(b) <= n {
		return string(b)
	}
	return string(b[:n]) + "..."
}

// decodeJSON 解析响应体；JSON 中的数字保持 json.Number，避免大整数（如时间戳毫秒）失真。
func decodeJSON(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("decode response: %w", err)
	}
	return nil
}
