// Package suyuan 是溯源平台（unionquery）“数据管理”的只读 HTTP 客户端。
//
// 本项目不把 ak/sk 等凭据写进代码或配置：启动后用平台 API key（请求头 X-Sfp-Token）读取
// api.* / redis.* 数据源的连接配置，只保存在内存中。平台对 API key 做了路径白名单，
// 当前只允许 /datasource/info，因此不能在这里枚举数据源列表。
package suyuan

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// BaseURL 为溯源平台 API 地址。
const BaseURL = "http://10.11.107.218/api"

// maxBodyBytes 限制读取平台响应的大小，避免异常响应占满内存。
const maxBodyBytes = 8 << 20

// ErrPermission 表示平台拒绝了请求（API key 无权限或无效）。
var ErrPermission = errors.New("suyuan platform permission denied")

// Client 是溯源平台数据管理接口客户端。
type Client struct {
	baseURL string
	token   string
	client  *http.Client
}

// New 创建客户端。baseURL 为空时使用 BaseURL；timeout <= 0 时使用 10s。
func New(baseURL, token string, timeout time.Duration) *Client {
	if baseURL == "" {
		baseURL = BaseURL
	}
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	return &Client{
		baseURL: baseURL,
		token:   token,
		client:  &http.Client{Timeout: timeout},
	}
}

// Info 是 /datasource/info 返回的 data 字段。
type Info struct {
	ID            string          `json:"id"`
	Name          string          `json:"name"`
	Product       json.RawMessage `json:"product"` // 可能是字符串或 {label,value} 对象
	Type          string          `json:"type"`
	ConnectorConf json.RawMessage `json:"connector_conf"`
}

// DatasourceInfo 读取数据管理中一个数据源的完整配置（含凭据）。
// dsType 为数据源类型（api、redis 等），id 为数据源 ID。
func (c *Client) DatasourceInfo(ctx context.Context, dsType, id string) (*Info, error) {
	if c.token == "" {
		return nil, errors.New("suyuanApiKey is not configured")
	}
	target := c.baseURL + "/datasource/info?" + url.Values{"type": {dsType}, "id": {id}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Sfp-Token", c.token)
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("get datasource %s.%s: %w", dsType, id, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	if err != nil {
		return nil, fmt.Errorf("read datasource %s.%s (status %d): %w", dsType, id, resp.StatusCode, err)
	}
	var out struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
		Data    Info   `json:"data"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("decode datasource %s.%s (status %d): %w", dsType, id, resp.StatusCode, err)
	}
	if !out.Success {
		if resp.StatusCode == http.StatusForbidden || strings.Contains(out.Message, "Permission denied") {
			return nil, fmt.Errorf("%w: %s.%s: %s", ErrPermission, dsType, id, out.Message)
		}
		return nil, fmt.Errorf("get datasource %s.%s: %s", dsType, id, out.Message)
	}
	if len(out.Data.ConnectorConf) == 0 {
		return nil, fmt.Errorf("datasource %s.%s has no connector_conf", dsType, id)
	}
	info := out.Data
	return &info, nil
}
