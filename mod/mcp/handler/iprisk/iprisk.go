// Package iprisk 提供风控-IP 风险工具。
package iprisk

import (
	"context"
	"fmt"

	"github.com/juanjiTech/jframe/mod/mcp/handler"
	"github.com/juanjiTech/jframe/mod/secRiskDatasource/api"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Dependency 是数据源依赖。
type Dependency struct {
	IP *api.IPRiskAPI
}

type Input struct {
	IP string `json:"ip" jsonschema:"IPv4 或 IPv6 地址。必需。"`
}

// Result 返回 IP 自身的基础属性（地理位置、运营商、是否机房/基站、归属机构与场景）与威胁情报标签，
// 不含任何用户请求数据（账号、设备、UA、URL、时间、业务规则命中）。
type Result struct {
	IP          string            `json:"ip"`
	Verdict     string            `json:"verdict"`
	Country     string            `json:"country,omitempty"`
	Province    string            `json:"province,omitempty"`
	City        string            `json:"city,omitempty"`
	ISP         string            `json:"isp,omitempty"`
	IDC         string            `json:"idc,omitempty"`          // 是否机房，上游原值
	BaseStation string            `json:"base_station,omitempty"` // 是否基站，上游原值
	Owner       string            `json:"owner,omitempty"`        // 归属机构
	Scene       string            `json:"scene,omitempty"`        // 归属场景
	Tags        []string          `json:"tags"`
	QueryErrors map[string]string `json:"query_errors,omitempty"`
}

// Query 返回 IP 风险工具的处理器：并行查询 IP 的基础属性与威胁情报。
func Query(d *Dependency) func(ctx context.Context, req *mcp.CallToolRequest, in Input) (*mcp.CallToolResult, Result, error) {
	return func(ctx context.Context, _ *mcp.CallToolRequest, in Input) (*mcp.CallToolResult, Result, error) {
		ip, err := handler.NormalizeIP(in.IP)
		if err != nil {
			return nil, Result{}, err
		}
		return nil, d.checkOne(ctx, ip), nil
	}
}

// checkOne 只查 IP 自身的数据源。昊天镜&玉门关风控记录（htj_ymg_hit_history）是请求级流水，
// 按 IP 查到的是经该 IP 发出的用户请求（带账号、设备系统、业务规则），不属于 IP 属性，这里不查。
func (d *Dependency) checkOne(ctx context.Context, ip string) Result {
	r := Result{IP: ip, Tags: []string{}, QueryErrors: map[string]string{}}
	// 各数据源写各自的变量，全部返回后再合并，避免并发写 r。
	var (
		basic      *api.IPBasic
		loc        map[string]any
		threats7d  []api.IPThreat
		threatsAll []api.IPThreat
	)
	errs := handler.RunSources(ctx, []handler.SourceQuery{
		{Name: "ip_info_basic", Run: func(ctx context.Context) error {
			b, err := d.IP.Basic(ctx, ip)
			if err != nil {
				return err
			}
			basic = b
			return nil
		}},
		{Name: "get_ip_address", Run: func(ctx context.Context) error {
			l, err := d.IP.HTJLevel(ctx, ip)
			if err != nil {
				return err
			}
			// Loc 里只取归属信息，忽略 Detail/Info 等明细。
			loc = l.Loc
			return nil
		}},
		{Name: "ip_info_risk", Run: func(ctx context.Context) error {
			t, err := d.IP.Threats(ctx, ip)
			if err != nil {
				return err
			}
			threats7d = t
			return nil
		}},
		{Name: "ip_info_high", Run: func(ctx context.Context) error {
			t, err := d.IP.HighThreats(ctx, ip)
			if err != nil {
				return err
			}
			threatsAll = t
			return nil
		}},
	})
	for name, e := range errs {
		r.QueryErrors[name] = e
	}
	if basic != nil {
		r.Country, r.Province, r.City = basic.Country, basic.Province, basic.City
		r.ISP, r.IDC, r.BaseStation = basic.ISP, basic.IDC, basic.BaseStation
	}
	// 基础情报缺字段时用昊天镜的归属信息补齐。
	r.Country = firstNonEmpty(r.Country, locString(loc, "country"))
	r.Province = firstNonEmpty(r.Province, locString(loc, "province"))
	r.City = firstNonEmpty(r.City, locString(loc, "city"))
	r.ISP = firstNonEmpty(r.ISP, locString(loc, "isp"))
	r.IDC = firstNonEmpty(r.IDC, locString(loc, "idc"))
	r.BaseStation = firstNonEmpty(r.BaseStation, locString(loc, "baseStation"))
	r.Owner = locString(loc, "owner")
	r.Scene = locString(loc, "scene")
	r.Tags = collectThreatTags(threats7d, threatsAll)
	r.Verdict = verdict(r, len(threats7d)+len(threatsAll))
	return r
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// collectThreatTags 汇总威胁情报中的风险描述（去重，不截断）。
func collectThreatTags(lists ...[]api.IPThreat) []string {
	seen := map[string]bool{}
	tags := []string{}
	for _, list := range lists {
		for _, t := range list {
			if t.RiskDesc == "" || seen[t.RiskDesc] {
				continue
			}
			seen[t.RiskDesc] = true
			tags = append(tags, t.RiskDesc)
		}
	}
	return tags
}

// locString 读取 Loc 中的标量字段，忽略嵌套结构。
func locString(loc map[string]any, key string) string {
	v, ok := loc[key]
	if !ok || v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}

// verdict：威胁情报命中为 risk；无命中且至少一个威胁情报数据源查询成功为 normal；否则 unknown。
func verdict(r Result, threats int) string {
	if threats > 0 {
		return handler.VerdictRisk
	}
	_, riskErr := r.QueryErrors["ip_info_risk"]
	_, highErr := r.QueryErrors["ip_info_high"]
	if riskErr && highErr {
		return handler.VerdictUnknown
	}
	return handler.VerdictNormal
}
