// Package phone 提供风控-号码安全工具。
package phone

import (
	"context"
	"sync"

	"github.com/juanjiTech/jframe/mod/mcp/handler"
	"github.com/juanjiTech/jframe/mod/secRiskDatasource/api"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Dependency 是工具依赖的数据源。
type Dependency struct {
	Phone *api.PhoneAPI
}

type Input struct {
	Phone string `json:"phone" jsonschema:"手机号或座机号：手机号 11 位，座机可带区号，如 010-12345678。必需。"`
}

// Result 只返回标签，不透传号码详情（归属地、绑定账号、号码安全信息原始字段等）。
type Result struct {
	Phone       string            `json:"phone"`
	Verdict     string            `json:"verdict"`
	Tags        []string          `json:"tags"`
	QueryErrors map[string]string `json:"query_errors,omitempty"`

	// 内部判定状态，不对外输出。
	intelTags []string
	intelOK   bool
	haomaHit  bool
}

// Query 返回号码安全工具的处理器：并行查询号码的风险情报与号码安全信息。
func Query(d *Dependency) func(ctx context.Context, req *mcp.CallToolRequest, in Input) (*mcp.CallToolResult, Result, error) {
	return func(ctx context.Context, _ *mcp.CallToolRequest, in Input) (*mcp.CallToolResult, Result, error) {
		phone, err := handler.NormalizePhone(in.Phone)
		if err != nil {
			return nil, Result{}, err
		}
		return nil, d.checkOne(ctx, phone), nil
	}
}

func (d *Dependency) checkOne(ctx context.Context, phone string) Result {
	r := Result{Phone: phone, Tags: []string{}, QueryErrors: map[string]string{}}
	var mu sync.Mutex
	r.QueryErrors = handler.RunSources(ctx, []handler.SourceQuery{
		{Name: "risk_intel_mobile_risk", Run: func(ctx context.Context) error {
			m, err := d.Phone.MobileRisk(ctx, phone)
			if err != nil {
				return err
			}
			mu.Lock()
			r.intelOK, r.intelTags = true, m.Tags
			mu.Unlock()
			return nil
		}},
		{Name: "sec_risk_haoma", Run: func(ctx context.Context) error {
			h, err := d.Phone.Haoma(ctx, phone)
			if err != nil {
				return err
			}
			mu.Lock()
			r.haomaHit = len(h) > 0
			mu.Unlock()
			return nil
		}},
	})
	r.Tags = handler.AppendUnique(r.Tags, r.intelTags...)
	if r.haomaHit {
		r.Tags = handler.AppendUnique(r.Tags, "号码安全信息命中")
	}
	r.Verdict = verdict(r)
	return r
}

// verdict：联天情报标签或号码安全信息命中为 risk；两个数据源都成功且无命中为 normal；否则 unknown。
func verdict(r Result) string {
	if len(r.intelTags) > 0 || r.haomaHit {
		return handler.VerdictRisk
	}
	if r.intelOK && r.QueryErrors["sec_risk_haoma"] == "" {
		return handler.VerdictNormal
	}
	return handler.VerdictUnknown
}
