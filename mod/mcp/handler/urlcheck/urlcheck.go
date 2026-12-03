// Package urlcheck 提供风控-内容安全（URL 安全分析）工具。
package urlcheck

import (
	"context"
	"fmt"

	"github.com/juanjiTech/jframe/mod/mcp/handler"
	"github.com/juanjiTech/jframe/mod/secRiskDatasource/api"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Dependency 是工具依赖的数据源。
type Dependency struct {
	URL *api.URLCheckAPI
}

type Input struct {
	URL string `json:"url" jsonschema:"待检测的 URL 或域名，如 https://example.com/path 或 example.com。必需。"`
}

// Result 只返回结论与安全中心类别编码（标签），不透传记录明细。
type Result struct {
	URL     string         `json:"url"`
	Verdict string         `json:"verdict"` // normal / risk / unknown
	Codes   map[string]int `json:"codes"`   // 安全中心类别编码 main/sub/grand/range，未收录时为空对象
	Error   string         `json:"error,omitempty"`
}

// Check 返回 URL 安全分析工具的处理器：查询 URL 在百度网址安全中心的状态。
func Check(d *Dependency) func(ctx context.Context, req *mcp.CallToolRequest, in Input) (*mcp.CallToolResult, Result, error) {
	return func(ctx context.Context, _ *mcp.CallToolRequest, in Input) (*mcp.CallToolResult, Result, error) {
		target, err := handler.NormalizeURL(in.URL)
		if err != nil {
			return nil, Result{}, err
		}
		return nil, d.checkOne(ctx, in.URL, target), nil
	}
}

func (d *Dependency) checkOne(ctx context.Context, raw, target string) Result {
	r := Result{URL: raw, Codes: map[string]int{}}
	statuses, err := d.URL.Check(ctx, target)
	if err != nil {
		r.Error = handler.SafeError(err)
		return r
	}
	if len(statuses) == 0 {
		r.Error = fmt.Sprintf("bsb_url_check: 安全中心没有返回 %s 的记录", target)
		return r
	}
	// 安全中心按 URL 匹配，优先取与检测地址完全一致的一条。
	s := statuses[0]
	for _, st := range statuses {
		if st.URL == target || st.URL == raw {
			s = st
			break
		}
	}
	r.Codes = map[string]int{"main": s.Main, "sub": s.Sub, "grand": s.Grand, "range": s.Range}
	switch s.Verdict() {
	case "safe":
		r.Verdict = handler.VerdictNormal
	case "unknown":
		r.Verdict = handler.VerdictUnknown
	default:
		r.Verdict = handler.VerdictRisk
	}
	return r
}
