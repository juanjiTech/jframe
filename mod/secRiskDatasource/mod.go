// Package secRiskDatasource 是安全风控的数据源模块：从溯源平台“数据管理”读取 api.* / redis.* 数据源的连接配置，
// 并提供按业务划分的类型化客户端（内容安全、号码安全、账号风险、设备风险、IP 风险）。
//
// 本模块不保存任何 ak/sk：凭据在首次调用时用溯源平台 API key 从 /datasource/info 读取，只保存在内存中。
package secRiskDatasource

import (
	"context"
	"sync"
	"time"

	"github.com/juanjiTech/jframe/core/kernel"
	"github.com/juanjiTech/jframe/mod/secRiskDatasource/api"
	"github.com/juanjiTech/jframe/mod/secRiskDatasource/portrait"
)

var _ kernel.Module = (*Mod)(nil)

type Mod struct {
	kernel.UnimplementedModule // 请为所有Module引入UnimplementedModule
	config                     Config
	ds                         *api.Datasource
}

// Config 为模块配置，对应 config.yaml 中的 secRiskDatasource 段。
type Config struct {
	// SuyuanAPIKey 为溯源平台 API key（请求头 X-Sfp-Token），用于读取数据管理的连接配置（含 ak/sk）。
	SuyuanAPIKey string `yaml:"suyuanApiKey" mapstructure:"suyuanApiKey"`
	// SuyuanBaseURL 为溯源平台 API 地址，默认 http://10.11.107.218/api。
	SuyuanBaseURL string `yaml:"suyuanBaseUrl" mapstructure:"suyuanBaseUrl"`
	// TimeoutMs 为单个数据源请求的超时时间（毫秒），默认 10000（与平台 ApiConnector 一致）。
	TimeoutMs int `yaml:"timeoutMs" mapstructure:"timeoutMs"`
	// BNSResolveURL 为通过 noah 解析 BNS 实例的接口地址，默认 noah HTTP 接口。
	BNSResolveURL string `yaml:"bnsResolveUrl" mapstructure:"bnsResolveUrl"`
	// SixinURL 为账号“私信危险用户”查询接口（不在数据管理中），默认见 api.DefaultSixinURL。
	SixinURL string `yaml:"sixinUrl" mapstructure:"sixinUrl"`
	// DevicePortrait 为昊天镜设备画像（PEGA Redis）设置。
	DevicePortrait struct {
		// Enabled 是否启用设备画像查询，默认启用；Redis 不可用时只影响该数据源。
		Enabled *bool `yaml:"enabled" mapstructure:"enabled"`
		// Addr 覆盖数据管理中的 Redis 地址（host:port），一般留空。
		Addr string `yaml:"addr" mapstructure:"addr"`
		// Password 覆盖数据管理中的 Redis 密码，一般留空。
		Password string `yaml:"password" mapstructure:"password"`
		// DB 覆盖数据管理中的库号，一般留空。
		DB *int `yaml:"db" mapstructure:"db"`
	} `yaml:"devicePortrait" mapstructure:"devicePortrait"`
	// Flow 为数据源出站请求的流程控制：并发上限与排队。
	Flow struct {
		// MaxConcurrency 为全部数据源合计的最大并发请求数，默认 64。
		MaxConcurrency int `yaml:"maxConcurrency" mapstructure:"maxConcurrency"`
		// PerDatasource 为单个数据源的默认最大并发请求数，默认 8。
		PerDatasource int `yaml:"perDatasource" mapstructure:"perDatasource"`
		// Datasources 按数据源名覆盖并发上限（数据管理中的 ID，或 sixin_danger_user）。
		Datasources map[string]int `yaml:"datasources" mapstructure:"datasources"`
		// QueueTimeoutMs 为请求排队的最长时间（毫秒），默认 30000；超时的数据源计入 query_errors。
		QueueTimeoutMs int `yaml:"queueTimeoutMs" mapstructure:"queueTimeoutMs"`
	} `yaml:"flow" mapstructure:"flow"`
}

func (m *Mod) Name() string {
	return "secRiskDatasource"
}

// Config 返回模块级别配置结构体指针，结构体以 mapstructure tag 作为配置项名称。
func (m *Mod) Config() any {
	return &m.config
}

// PreInit 在 Init 之前调用，创建数据源并注册到内核；此处不访问网络。
func (m *Mod) PreInit(h *kernel.Hub) error {
	enabled := m.config.DevicePortrait.Enabled == nil || *m.config.DevicePortrait.Enabled
	ds, err := api.Init(h, api.Config{
		SuyuanBaseURL: m.config.SuyuanBaseURL,
		SuyuanAPIKey:  m.config.SuyuanAPIKey,
		Timeout:       time.Duration(m.config.TimeoutMs) * time.Millisecond,
		BNSResolveURL: m.config.BNSResolveURL,
		SixinURL:      m.config.SixinURL,
		Flow: api.FlowConfig{
			MaxConcurrency: m.config.Flow.MaxConcurrency,
			PerDatasource:  m.config.Flow.PerDatasource,
			Datasources:    m.config.Flow.Datasources,
			QueueTimeout:   time.Duration(m.config.Flow.QueueTimeoutMs) * time.Millisecond,
		},
	}, portrait.Config{
		Enabled:  enabled,
		Addr:     m.config.DevicePortrait.Addr,
		Password: m.config.DevicePortrait.Password,
		DB:       m.config.DevicePortrait.DB,
	})
	if err != nil {
		return err
	}
	m.ds = ds
	return nil
}

// Init 在 PreInit 之后调用，检查配置是否完整。
func (m *Mod) Init(h *kernel.Hub) error {
	if m.config.SuyuanAPIKey == "" {
		h.Log.Warn("suyuanApiKey is not configured: datasources in 数据管理 will be unavailable")
	}
	return nil
}

// Start 在 Load 之后调用，后台预热各数据源的连接配置，不阻塞启动。
func (m *Mod) Start(_ *kernel.Hub) error {
	ds := m.ds
	go ds.Check(context.Background())
	return nil
}

// Stop 在应用退出时调用，释放连接。
func (m *Mod) Stop(wg *sync.WaitGroup, _ context.Context) error {
	defer wg.Done()
	m.ds.Close()
	return nil
}
