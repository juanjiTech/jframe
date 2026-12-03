// Package device 提供风控-设备风险工具。
package device

import (
	"context"

	"github.com/juanjiTech/jframe/mod/mcp/handler"
	"github.com/juanjiTech/jframe/mod/secRiskDatasource/api"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Dependency 是工具依赖的数据源。
type Dependency struct {
	Device *api.DeviceAPI
}

type Input struct {
	CUID string `json:"cuid" jsonschema:"设备 CUID，可带 \"|\" 后缀。必需。"`
}

// Result 只返回标签，不透传设备画像（机型、系统、关联账号、常用地、安装包、设备标识等）。
type Result struct {
	CUID        string            `json:"cuid"`
	Verdict     string            `json:"verdict"`
	Tags        []string          `json:"tags"`
	QueryErrors map[string]string `json:"query_errors,omitempty"`

	// 内部判定状态，不对外输出。
	riskHits  []string
	htjList   []api.HTJRecord
	factorsOK bool
}

// riskTypeName 为昊天镜实时风险因子的类型编码到中文名的映射，只收录已在线上返回中确认的编码。
var riskTypeName = map[string]string{
	"jailbreak":   "越狱",
	"modify_tool": "改机工具",
	"inject":      "注入",
}

// Query 返回设备风险工具的处理器：并行查询 CUID 的昊天镜实时风险因子与名单库。
func Query(d *Dependency) func(ctx context.Context, req *mcp.CallToolRequest, in Input) (*mcp.CallToolResult, Result, error) {
	return func(ctx context.Context, _ *mcp.CallToolRequest, in Input) (*mcp.CallToolResult, Result, error) {
		cuid, err := handler.NormalizeCUID(in.CUID)
		if err != nil {
			return nil, Result{}, err
		}
		return nil, d.checkOne(ctx, cuid), nil
	}
}

func (d *Dependency) checkOne(ctx context.Context, cuid string) Result {
	r := Result{CUID: cuid, Tags: []string{}, QueryErrors: map[string]string{}}
	errs := handler.RunSources(ctx, []handler.SourceQuery{
		{Name: "haotianjing", Run: func(ctx context.Context) error {
			f, err := d.Device.Factors(ctx, cuid, "")
			if err != nil {
				return err
			}
			r.factorsOK = true
			for _, key := range f.Hits {
				name, ok := riskTypeName[key]
				if !ok {
					name = key
				}
				r.riskHits = handler.AppendUnique(r.riskHits, name)
			}
			return nil
		}},
		{Name: "htj_info_list", Run: func(ctx context.Context) error {
			list, err := d.Device.HTJList(ctx, cuid)
			if err != nil {
				return err
			}
			r.htjList = list
			return nil
		}},
	})
	for name, e := range errs {
		r.QueryErrors[name] = e
	}
	r.Tags = handler.AppendUnique(r.Tags, r.riskHits...)
	for _, rec := range handler.ActiveBlackRecords(r.htjList) {
		r.Tags = handler.AppendUnique(r.Tags, rec.Name)
	}
	r.Verdict = verdict(r)
	return r
}

// verdict：实时风险因子命中为 highrisk；昊天镜黑名单命中为 risk；无命中且风险因子查询成功为 normal；否则 unknown。
func verdict(r Result) string {
	if len(r.riskHits) > 0 {
		return handler.VerdictHighRisk
	}
	if active, _ := handler.ActiveBlack(r.htjList); active > 0 {
		return handler.VerdictRisk
	}
	if r.factorsOK {
		return handler.VerdictNormal
	}
	return handler.VerdictUnknown
}
