// Package portrait 读取昊天镜设备画像，对应数据管理 redis.htj_device_portrait（PEGA Redis）。
//
// Redis 地址、密码同样来自数据管理（/datasource/info?type=redis&id=htj_device_portrait），不写入配置；
// 读取失败时至少间隔 retryInterval 再重试。配置中显式填写 addr 时优先使用配置。
package portrait

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/juanjiTech/jframe/mod/secRiskDatasource/suyuan"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
)

// Config 来自 secRiskDatasource 模块配置。
type Config struct {
	// Addr 覆盖数据管理中的 Redis 地址（host:port），为空时从数据管理读取。
	Addr string
	// Password 覆盖数据管理中的密码。
	Password string
	// DB 覆盖数据管理中的库号；nil 表示使用数据管理中的库号。
	DB *int
	// Timeout 为单次查询超时，默认 5s。
	Timeout time.Duration
	// Enabled 为 false 时不查询设备画像。
	Enabled bool
}

// datasourceID 为数据管理中的 redis 数据源 ID。
const datasourceID = "htj_device_portrait"

// keyPrefix 为画像 key 前缀：device_portrait_<cuid>。
const keyPrefix = "device_portrait_"

const retryInterval = 30 * time.Second

// maxListItems 限制返回结果中列表字段的最大长度，避免超长集合撑爆上下文。
const maxListItems = 100

// Portrait 是设备画像客户端。
type Portrait struct {
	suyuan *suyuan.Client
	cfg    Config
	log    *zap.SugaredLogger

	mu      sync.Mutex
	rdb     *redis.Client
	lastErr error
	lastTry time.Time
}

// New 创建设备画像客户端。
func New(sy *suyuan.Client, cfg Config, log *zap.SugaredLogger) *Portrait {
	if cfg.Timeout <= 0 {
		cfg.Timeout = 5 * time.Second
	}
	return &Portrait{suyuan: sy, cfg: cfg, log: log.Named("portrait." + datasourceID), rdb: nil}
}

// redisConnector 是数据管理中的 redis 连接配置。
type redisConnector struct {
	Host     string `json:"host"`
	Port     any    `json:"port"`
	Password string `json:"password"`
	DB       any    `json:"db"`
}

// client 懒加载 Redis 客户端。
func (p *Portrait) client(ctx context.Context) (*redis.Client, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.rdb != nil {
		return p.rdb, nil
	}
	if p.lastErr != nil && time.Since(p.lastTry) < retryInterval {
		return nil, p.lastErr
	}
	p.lastTry = time.Now()
	rdb, err := p.connect(ctx)
	if err != nil {
		p.lastErr = fmt.Errorf("connect redis.%s: %w", datasourceID, err)
		return nil, p.lastErr
	}
	p.rdb, p.lastErr = rdb, nil
	return rdb, nil
}

func (p *Portrait) connect(ctx context.Context) (*redis.Client, error) {
	opts := &redis.Options{DialTimeout: p.cfg.Timeout, ReadTimeout: p.cfg.Timeout, WriteTimeout: p.cfg.Timeout}
	if p.cfg.Addr != "" {
		opts.Addr = p.cfg.Addr
		opts.Password = p.cfg.Password
		if p.cfg.DB != nil {
			opts.DB = *p.cfg.DB
		}
	} else {
		info, err := p.suyuan.DatasourceInfo(ctx, "redis", datasourceID)
		if err != nil {
			return nil, err
		}
		var conn redisConnector
		if err := json.Unmarshal(info.ConnectorConf, &conn); err != nil {
			return nil, fmt.Errorf("decode connector_conf: %w", err)
		}
		if conn.Host == "" {
			return nil, errors.New("host is empty in connector_conf")
		}
		opts.Addr = conn.Host + ":" + scalarString(conn.Port, "6379")
		opts.Password = conn.Password
		opts.DB = int(scalarInt(conn.DB, 0))
	}
	rdb := redis.NewClient(opts)
	pingCtx, cancel := context.WithTimeout(ctx, p.cfg.Timeout)
	defer cancel()
	if err := rdb.Ping(pingCtx).Err(); err != nil {
		_ = rdb.Close()
		return nil, err
	}
	p.log.Infow("device portrait redis connected", "addr", opts.Addr, "db", opts.DB)
	return rdb, nil
}

// Close 释放连接。
func (p *Portrait) Close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.rdb != nil {
		_ = p.rdb.Close()
		p.rdb = nil
	}
}

// Get 返回设备画像，字段名已由数字 ID 还原；没有画像时返回 nil。
func (p *Portrait) Get(ctx context.Context, cuid string) (map[string]any, error) {
	if !p.cfg.Enabled {
		return nil, nil
	}
	cuid, _, _ = strings.Cut(cuid, "|")
	rdb, err := p.client(ctx)
	if err != nil {
		return nil, err
	}
	queryCtx, cancel := context.WithTimeout(ctx, p.cfg.Timeout)
	defer cancel()
	raw, err := rdb.Get(queryCtx, keyPrefix+cuid).Result()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	if err != nil {
		p.log.Warnw("device portrait get failed", "error", err)
		return nil, fmt.Errorf("get %s: %w", keyPrefix+cuid, err)
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	var numbered map[string]any
	if err := dec.Decode(&numbered); err != nil {
		return nil, fmt.Errorf("decode device portrait %s: %w", cuid, err)
	}
	if numbered == nil {
		return nil, nil
	}
	portrait := make(map[string]any, len(numbered))
	for id, value := range numbered {
		name, ok := fieldNames[id]
		if !ok {
			name = id
		}
		portrait[name] = limitList(value)
	}
	return portrait, nil
}

// limitList 截断过长的列表字段，并在截断时追加原始长度说明。
func limitList(v any) any {
	list, ok := v.([]any)
	if !ok || len(list) <= maxListItems {
		return v
	}
	return map[string]any{"count": len(list), "items": list[:maxListItems], "truncated": true}
}

func scalarString(v any, def string) string {
	switch x := v.(type) {
	case string:
		return x
	case float64:
		return fmt.Sprintf("%d", int64(x))
	case json.Number:
		return x.String()
	default:
		return def
	}
}

func scalarInt(v any, def int) int64 {
	switch x := v.(type) {
	case float64:
		return int64(x)
	case json.Number:
		n, _ := x.Int64()
		return n
	default:
		return int64(def)
	}
}

// fieldNames 为设备画像字段 ID → 字段名，版本 v20261103，与数据管理函数 get_device_portrait 一致。
var fieldNames = map[string]string{
	"1": "cuid", "2": "manufactory", "3": "model", "4": "os", "5": "disktotal", "6": "diskfree",
	"7": "release_time", "8": "price", "9": "org_os", "10": "price_modified", "11": "low_end_mobile",
	"12": "active_time", "13": "first_active_date", "14": "lastest_active_date", "15": "active_days",
	"16": "pkg_nums", "17": "pkgs_set", "18": "active_days_recent_30days", "19": "activities_nums_recent_30days",
	"20": "passid_nums", "21": "passids_set", "22": "ip_pr_nums", "23": "ip_pr_sets", "24": "ip_ci_nums",
	"25": "ip_ci_sets", "26": "ip_usual_pr", "27": "ip_usual_ci", "28": "ip_cu_his", "29": "ip_pr_his",
	"30": "ip_ci_his", "31": "ip_locs", "32": "ip_cu_recent", "33": "ip_pr_recent", "34": "ip_ci_recent",
	"35": "app_nums", "36": "total_wifi_count", "37": "total_wifi_set", "38": "wifi_usual",
	"39": "recent_30d_wifi_set", "40": "recent_30d_usual_wifi", "41": "recent_7d_wifi_set",
	"42": "recent_7d_usual_wifi", "43": "map_transportation_user", "44": "e_commerce_user",
	"45": "conent_pay_user", "46": "map_hotel_user", "47": "robotaxi_user", "48": "wenku_vip",
	"49": "aiqicha_vip", "50": "du_vip", "51": "common_interest", "52": "common_interest_conf",
	"53": "vertical_interest", "54": "freq_passid", "55": "black_app",
}
