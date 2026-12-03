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

// hitLimit / tagLimit 为每个 IP 查询的风控记录条数与标签数上限。
const (
	hitLimit = 5
	tagLimit = 10
)

type Input struct {
	IP string `json:"ip" jsonschema:"IPv4 或 IPv6 地址。必需。"`
}

// Result 返回风险标签与不指向具体用户的基础属性（地理位置、运营商、是否机房、归属机构），
// 不透传 UA、URL、时间、账号等风控记录明细。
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

// Query 返回 IP 风险工具的处理器：并行查询 IP 的基础属性、威胁情报与风控记录。
func Query(d *Dependency) func(ctx context.Context, req *mcp.CallToolRequest, in Input) (*mcp.CallToolResult, Result, error) {
	return func(ctx context.Context, _ *mcp.CallToolRequest, in Input) (*mcp.CallToolResult, Result, error) {
		ip, err := handler.NormalizeIP(in.IP)
		if err != nil {
			return nil, Result{}, err
		}
		return nil, d.checkOne(ctx, ip), nil
	}
}

func (d *Dependency) checkOne(ctx context.Context, ip string) Result {
	r := Result{IP: ip, Tags: []string{}, QueryErrors: map[string]string{}}
	var (
		threats7d  []api.IPThreat
		threatsAll []api.IPThreat
		hitTotal   int64
	)
	errs := handler.RunSources(ctx, []handler.SourceQuery{
		{Name: "ip_info_basic", Run: func(ctx context.Context) error {
			b, err := d.IP.Basic(ctx, ip)
			if err != nil {
				return err
			}
			r.Country, r.Province, r.City = b.Country, b.Province, b.City
			r.ISP, r.IDC, r.BaseStation = b.ISP, b.IDC, b.BaseStation
			return nil
		}},
		{Name: "get_ip_address", Run: func(ctx context.Context) error {
			l, err := d.IP.HTJLevel(ctx, ip)
			if err != nil {
				return err
			}
			// Loc 里只取归属信息，忽略 Detail/Info 等明细。
			if r.Country == "" {
				r.Country = locString(l.Loc, "country")
			}
			if r.Province == "" {
				r.Province = locString(l.Loc, "province")
			}
			if r.ISP == "" {
				r.ISP = locString(l.Loc, "isp")
			}
			if r.IDC == "" {
				r.IDC = locString(l.Loc, "idc")
			}
			r.Owner = locString(l.Loc, "owner")
			r.Scene = locString(l.Loc, "scene")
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
		{Name: "htj_ymg_hit_history", Run: func(ctx context.Context) error {
			h, err := d.IP.HitHistory(ctx, ip, 1, hitLimit)
			if err != nil {
				return err
			}
			hitTotal = int64(h.Total)
			for _, rec := range h.Records {
				r.Tags = handler.AppendUnique(r.Tags, rec.RuleHit...)
				r.Tags = handler.AppendUnique(r.Tags, rec.Tags...)
			}
			return nil
		}},
	})
	for name, e := range errs {
		r.QueryErrors[name] = e
	}
	r.Tags = handler.AppendUnique(r.Tags, collectThreatTags(threats7d, threatsAll)...)
	r.Verdict = verdict(r, len(threats7d)+len(threatsAll), hitTotal)
	return r
}

// collectThreatTags 汇总威胁情报中的风险描述（去重，最多 tagLimit 个）。
func collectThreatTags(lists ...[]api.IPThreat) []string {
	seen := map[string]bool{}
	tags := []string{}
	for _, list := range lists {
		for _, t := range list {
			if t.RiskDesc == "" || seen[t.RiskDesc] || len(tags) >= tagLimit {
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

// verdict：威胁情报或风控记录任一命中为 risk；无命中且至少一个威胁情报数据源查询成功为 normal；否则 unknown。
func verdict(r Result, threats int, hitTotal int64) string {
	if threats > 0 || hitTotal > 0 {
		return handler.VerdictRisk
	}
	_, riskErr := r.QueryErrors["ip_info_risk"]
	_, highErr := r.QueryErrors["ip_info_high"]
	if riskErr && highErr {
		return handler.VerdictUnknown
	}
	return handler.VerdictNormal
}
