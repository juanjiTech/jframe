package api

import (
	"context"
	"fmt"
	"strings"

	"github.com/juanjiTech/jframe/mod/secRiskDatasource/portrait"
)

// DeviceAPI 汇总设备风险相关数据源。
type DeviceAPI struct {
	factors  *dsClient          // api.haotianjing   昊天镜查询接口（设备风险因子）
	htjList  *dsClient          // api.htj_info_list 昊天镜名单库（key=cuid），与账号共用
	portrait *portrait.Portrait // redis.htj_device_portrait 昊天镜设备画像（PEGA Redis）
}

func newDeviceAPI(d *Datasource, htjList *dsClient, p *portrait.Portrait) *DeviceAPI {
	return &DeviceAPI{factors: d.newDS("haotianjing"), htjList: htjList, portrait: p}
}

// DeviceFactors 是昊天镜对一个设备的实时风险因子。
//
// RiskTypes 为风险类型到结果的映射（如 jailbreak/modify_tool/inject → "H" 表示命中），Hits 为命中的风险类型列表，
// 模拟器、改机、注入、越狱等风险都体现在这里；OS/ZID/XID/SID 为设备基础信息，IPTags/IPArea 为设备 IP 侧信息。
type DeviceFactors struct {
	OS        string            `json:"os"`
	ZID       string            `json:"zid"`
	XID       string            `json:"xid"`
	SID       string            `json:"sid"`
	RiskTypes map[string]string `json:"rt"`
	Hits      []string          `json:"t"`
	IPTags    []any             `json:"iptag"`
	IPArea    map[string]any    `json:"iparea"`
}

// Factors 查询昊天镜设备风险因子。platform 为 android / ios；为空时按平台函数规则判断：cuid 长度 > 50 视为 iOS。
func (a *DeviceAPI) Factors(ctx context.Context, cuid, platform string) (*DeviceFactors, error) {
	cuid, _, _ = strings.Cut(cuid, "|")
	if platform == "" {
		platform = "android"
		if len(cuid) > 50 {
			platform = "ios"
		}
	}
	conn, err := a.factors.load(ctx)
	if err != nil {
		return nil, err
	}
	if err := a.factors.require(conn, "ak", "sk"); err != nil {
		return nil, err
	}
	values := md5Signed(conn.param("ak"), conn.param("sk"))
	var out struct {
		Code jsonNumber `json:"code"`
		Msg  string     `json:"msg"`
		Data struct {
			IPArea map[string]any    `json:"iparea"`
			RT     map[string]string `json:"rt"`
			ZID    string            `json:"zid"`
			T      []string          `json:"t"`
			OS     string            `json:"os"`
			X      string            `json:"x"`
			SID    string            `json:"sid"`
			IPTag  []any             `json:"iptag"`
		} `json:"data"`
	}
	body := map[string]string{"app": platform, "c": cuid}
	if err := postJSON(ctx, a.factors, values, body, &out); err != nil {
		return nil, err
	}
	if out.Code != 0 {
		return nil, fmt.Errorf("haotianjing: code %d: %s", int64(out.Code), out.Msg)
	}
	if out.Data.RT == nil {
		out.Data.RT = map[string]string{}
	}
	if out.Data.T == nil {
		out.Data.T = []string{}
	}
	if out.Data.IPTag == nil {
		out.Data.IPTag = []any{}
	}
	if out.Data.IPArea == nil {
		out.Data.IPArea = map[string]any{}
	}
	return &DeviceFactors{
		OS: out.Data.OS, ZID: out.Data.ZID, XID: out.Data.X, SID: out.Data.SID,
		RiskTypes: out.Data.RT, Hits: out.Data.T, IPTags: out.Data.IPTag, IPArea: out.Data.IPArea,
	}, nil
}

// HTJList 查询昊天镜名单库中的设备记录（key 固定为 cuid）。
func (a *DeviceAPI) HTJList(ctx context.Context, cuid string) ([]HTJRecord, error) {
	cuid, _, _ = strings.Cut(cuid, "|")
	return queryHTJList(ctx, a.htjList, "cuid", cuid)
}

// Portrait 查询昊天镜设备画像（PEGA Redis），字段已由数字 ID 还原为名称；没有画像时返回 nil。
func (a *DeviceAPI) Portrait(ctx context.Context, cuid string) (map[string]any, error) {
	return a.portrait.Get(ctx, cuid)
}
