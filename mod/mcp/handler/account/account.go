// Package account 提供风控-账号风险工具。
package account

import (
	"context"

	"github.com/juanjiTech/jframe/mod/mcp/handler"
	"github.com/juanjiTech/jframe/mod/secRiskDatasource/api"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Dependency 是工具依赖的数据源。
type Dependency struct {
	Account *api.AccountAPI
}

// hitLimit 为每个账号查询的风控记录条数上限，只从中提取标签，不输出记录明细。
const hitLimit = 5

type Input struct {
	UID string `json:"uid" jsonschema:"百度账号 UID（passid）。必需。"`
}

// Result 只返回标签，不透传账号明细（昵称、手机号、注册时间、IP/UA/URL 等）。
type Result struct {
	UID         string            `json:"uid"`
	Verdict     string            `json:"verdict"`
	Tags        []string          `json:"tags"`
	QueryErrors map[string]string `json:"query_errors,omitempty"`

	// 内部判定状态，不对外输出。
	sixin       string
	sixinTables []string
	whitelist   bool
	riskTags    []api.RiskTag
	htjList     []api.HTJRecord
	majiahao    []string
	blank       bool
	hitTotal    int64
	hitTags     []string
}

// Query 返回账号风险工具的处理器：先批量查私信危险用户名单与白名单，再并行查明细数据源。
func Query(d *Dependency) func(ctx context.Context, req *mcp.CallToolRequest, in Input) (*mcp.CallToolResult, Result, error) {
	return func(ctx context.Context, _ *mcp.CallToolRequest, in Input) (*mcp.CallToolResult, Result, error) {
		uid, err := handler.NormalizeUID(in.UID)
		if err != nil {
			return nil, Result{}, err
		}
		r := Result{UID: uid, Tags: []string{}, QueryErrors: map[string]string{}}
		uids := []string{uid}

		// 首选数据源：私信危险用户名单（批量）与账户画像白名单（批量）。
		var (
			sixin     map[string]*api.SixinStatus
			whitelist map[string]api.WhitelistStatus
		)
		batchErrs := handler.RunSources(ctx, []handler.SourceQuery{
			{Name: "sixin_danger_user", Run: func(ctx context.Context) error {
				var err error
				sixin, err = d.Account.SixinDanger(ctx, uids)
				return err
			}},
			{Name: "account_profile_whitelist", Run: func(ctx context.Context) error {
				var err error
				whitelist, err = d.Account.Whitelist(ctx, uids)
				return err
			}},
		})
		if s := sixin[uid]; s != nil {
			r.sixin, r.sixinTables = s.Status, s.HitTables
		} else if batchErrs["sixin_danger_user"] == "" {
			r.sixin = "normal"
		}
		if w, ok := whitelist[uid]; ok {
			r.whitelist = w.IsWhiteUser
		}
		for name, e := range batchErrs {
			r.QueryErrors[name] = e
		}

		d.fillDetail(ctx, &r)
		finish(&r)
		return nil, r, nil
	}
}

// fillDetail 并行查询单个账号的明细数据源，只保留标签与判定状态。
func (d *Dependency) fillDetail(ctx context.Context, r *Result) {
	errs := handler.RunSources(ctx, []handler.SourceQuery{
		{Name: "risk_passid_tags", Run: func(ctx context.Context) error {
			tags, err := d.Account.RiskTags(ctx, r.UID)
			if err != nil {
				return err
			}
			r.riskTags = tags
			return nil
		}},
		{Name: "htj_info_list", Run: func(ctx context.Context) error {
			list, err := d.Account.HTJList(ctx, "passid", r.UID)
			if err != nil {
				return err
			}
			r.htjList = list
			return nil
		}},
		{Name: "pass_majiahao", Run: func(ctx context.Context) error {
			tags, err := d.Account.Majiahao(ctx, r.UID)
			if err != nil {
				return err
			}
			r.majiahao = tags
			return nil
		}},
		{Name: "pass_blankuser_tag", Run: func(ctx context.Context) error {
			blank, err := d.Account.BlankUser(ctx, r.UID)
			if err != nil {
				return err
			}
			r.blank = blank
			return nil
		}},
		{Name: "htj_ymg_hit_history", Run: func(ctx context.Context) error {
			h, err := d.Account.HitHistory(ctx, r.UID, 1, hitLimit)
			if err != nil {
				return err
			}
			r.hitTotal = int64(h.Total)
			for _, rec := range h.Records {
				r.hitTags = handler.AppendUnique(r.hitTags, rec.RuleHit...)
				r.hitTags = handler.AppendUnique(r.hitTags, rec.Tags...)
			}
			return nil
		}},
	})
	for name, e := range errs {
		r.QueryErrors[name] = e
	}
}

// finish 生成标签与结论：只输出标签字符串，不输出任何原始明细。
func finish(r *Result) {
	r.Tags = []string{}
	r.Tags = handler.AppendUnique(r.Tags, r.sixinTables...)
	if r.sixin == "highrisk" && len(r.sixinTables) == 0 {
		r.Tags = handler.AppendUnique(r.Tags, "私信危险用户名单命中")
	}
	if r.whitelist {
		r.Tags = handler.AppendUnique(r.Tags, "账户画像白名单")
	}
	for _, t := range r.riskTags {
		name := t.Name
		if name == "" {
			name = t.Tag
		}
		r.Tags = handler.AppendUnique(r.Tags, name)
	}
	for _, rec := range handler.ActiveBlackRecords(r.htjList) {
		r.Tags = handler.AppendUnique(r.Tags, rec.Name)
	}
	r.Tags = handler.AppendUnique(r.Tags, r.majiahao...)
	if r.blank {
		r.Tags = handler.AppendUnique(r.Tags, "Pass 三无白号")
	}
	r.Tags = handler.AppendUnique(r.Tags, r.hitTags...)
	r.Verdict = verdict(r)
}

// verdict：私信危险用户名单命中为 highrisk；风险标签、昊天镜黑名单、马甲号标签、三无白号、风控记录任一命中为 risk；
// 无命中且私信名单查询成功为 normal；否则 unknown。
func verdict(r *Result) string {
	if r.sixin == "highrisk" {
		return handler.VerdictHighRisk
	}
	if hasRiskSignal(r) {
		return handler.VerdictRisk
	}
	if r.sixin != "" {
		return handler.VerdictNormal
	}
	return handler.VerdictUnknown
}

func hasRiskSignal(r *Result) bool {
	if len(r.riskTags) > 0 || len(r.majiahao) > 0 || r.blank || r.hitTotal > 0 {
		return true
	}
	active, _ := handler.ActiveBlack(r.htjList)
	return active > 0
}
