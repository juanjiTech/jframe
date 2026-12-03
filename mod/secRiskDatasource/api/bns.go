package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"sync"
	"time"
)

const (
	bnsRefresh = 180 * time.Second // ApiConnector 超过 180s 重新解析 BNS
	// noahAPI 通过 noah HTTP 接口解析 BNS（Python 侧用 /noah/bin/get_instance_by_service）。
	noahAPI = "http://bns.noah.baidu.com/webfoot/index.php?r=webfoot/ApiInstanceInfo&serviceName="
	// bnsLookupRetries 为 noah 接口返回失败（如 “query too frequently”）时的重试次数与间隔。
	bnsLookupRetries = 2
	bnsLookupBackoff = 300 * time.Millisecond
)

// bnsLookup 返回 BNS 下可用实例的 "host:port"。
type bnsLookup func(ctx context.Context, client *http.Client, name string) ([]string, error)

// noahLookup 构造通过 noah HTTP 接口解析 BNS 的函数，只保留 status 为 "0" 的实例。
// noah 对同一服务的解析有频率限制，失败时按 bnsLookupRetries 重试。
func noahLookup(api string) bnsLookup {
	return func(ctx context.Context, client *http.Client, name string) ([]string, error) {
		var (
			hosts []string
			err   error
		)
		for try := 0; ; try++ {
			hosts, err = noahInstances(ctx, client, api, name)
			if err == nil || try >= bnsLookupRetries {
				return hosts, err
			}
			if !sleepContext(ctx, time.Duration(try+1)*bnsLookupBackoff) {
				return nil, ctx.Err()
			}
		}
	}
}

func noahInstances(ctx context.Context, client *http.Client, api, name string) ([]string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, api+url.QueryEscape(name), nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
		Data    []struct {
			HostName string `json:"hostName"`
			Port     string `json:"port"`
			Status   string `json:"status"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxBodyBytes)).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode noah response (status %d): %w", resp.StatusCode, err)
	}
	if !out.Success {
		return nil, errors.New(out.Message)
	}
	hosts := make([]string, 0, len(out.Data))
	for _, inst := range out.Data {
		if inst.Status == "0" && inst.HostName != "" && inst.Port != "" {
			hosts = append(hosts, inst.HostName+":"+inst.Port)
		}
	}
	return hosts, nil
}

// sleepContext 等待 d；ctx 先结束时返回 false。
func sleepContext(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// bnsRegistry 按 BNS 名共享解析器：多个数据源常指向同一个 BNS（如 risk-union 的 info-api），
// 共用后一个 BNS 只解析一次，避免触发 noah 的频率限制。
type bnsRegistry struct {
	lookup bnsLookup
	mu     sync.Mutex
	named  map[string]*bnsResolver
}

func (r *bnsRegistry) get(name string, client *http.Client) *bnsResolver {
	r.mu.Lock()
	defer r.mu.Unlock()
	if res, ok := r.named[name]; ok {
		return res
	}
	res := &bnsResolver{name: name, lookup: r.lookup, client: client}
	r.named[name] = res
	return res
}

// bnsResolver 缓存一个 BNS 的实例列表。
type bnsResolver struct {
	name    string
	lookup  bnsLookup
	client  *http.Client
	mu      sync.Mutex
	hosts   []string
	updated time.Time
}

// pick 随机返回一个实例。实例列表超过 180s 时重新解析；重新解析失败时沿用旧列表。
func (r *bnsResolver) pick(ctx context.Context) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.hosts) == 0 || time.Since(r.updated) > bnsRefresh {
		hosts, err := r.lookup(ctx, r.client, r.name)
		switch {
		case err == nil && len(hosts) > 0:
			r.hosts, r.updated = hosts, time.Now()
		case len(r.hosts) == 0:
			if err == nil {
				err = errors.New("no enabled instance")
			}
			return "", fmt.Errorf("resolve bns %s: %w", r.name, err)
		}
	}
	return r.hosts[rand.IntN(len(r.hosts))], nil
}
