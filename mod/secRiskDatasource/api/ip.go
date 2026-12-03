package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
)

// IPRiskAPI 汇总 IP 风险相关数据源。
type IPRiskAPI struct {
	basic      *dsClient // api.ip_info_basic       IP情报基础信息（安全能力）
	high       *dsClient // api.ip_info_high        IP高级情报：近 N 天全部威胁（安全能力）
	threat     *dsClient // api.ip_info_risk        IP威胁情报：近 7 天（安全能力）
	htjLevel   *dsClient // api.get_ip_address      昊天镜 IP 风险等级（联天）
	hitHistory *dsClient // api.htj_ymg_hit_history 昊天镜&玉门关风控记录，与账号共用
}

func newIPRiskAPI(d *Datasource, hitHistory *dsClient) *IPRiskAPI {
	return &IPRiskAPI{
		basic:      d.newDS("ip_info_basic"),
		high:       d.newDS("ip_info_high"),
		threat:     d.newDS("ip_info_risk"),
		htjLevel:   d.newDS("get_ip_address"),
		hitHistory: hitHistory,
	}
}

// IPBasic 是 IP 基础情报：地理位置、运营商、是否机房/基站、是否境外。
type IPBasic struct {
	IP             string `json:"ip"`
	Country        string `json:"country"`
	Province       string `json:"province"`
	City           string `json:"city"`
	OwnerDomain    string `json:"owner_domain"`
	ISP            string `json:"isp"`
	IDC            string `json:"idc"`
	BaseStation    string `json:"base_station"`
	Latitude       string `json:"latitude"`
	Longitude      string `json:"longitude"`
	Timezone       string `json:"timezone"`
	CountryCode    string `json:"country_code"`
	ContinentCode  string `json:"continent_code"`
	ChinaAdminCode string `json:"china_admin_code"`
	Overseas       bool   `json:"overseas"` // 国家已知且不是中国
}

// Basic 查询 IP 基础情报。
func (a *IPRiskAPI) Basic(ctx context.Context, ip string) (*IPBasic, error) {
	var out struct {
		Code jsonNumber `json:"code"`
		Data *IPBasic   `json:"data"`
	}
	if err := getJSON(ctx, a.basic, map[string]string{"ip": q(ip)}, &out); err != nil {
		return nil, err
	}
	if out.Data == nil {
		return nil, fmt.Errorf("ip_info_basic: no data (code %d)", int64(out.Code))
	}
	out.Data.Overseas = out.Data.Country != "" && out.Data.Country != "中国"
	return out.Data, nil
}

// IPThreat 是一条 IP 威胁情报记录。RiskLevel/RiskScore 为情报侧编码，RiskDesc 为中文描述。
type IPThreat struct {
	EventDay   string `json:"event_day"`
	Source     string `json:"source"` // 情报来源：hg / htj / ymg / wxlr 等
	RiskType   string `json:"risk_type"`
	Scene      string `json:"scene"`
	RiskLevel  string `json:"risk_level"`
	RiskScore  string `json:"risk_score"`
	RiskDesc   string `json:"risk_desc"`
	CreateTime string `json:"create_time"`
}

// threats 查询 ip_info_high / ip_info_risk 的公共实现。
func (a *IPRiskAPI) threats(ctx context.Context, ds *dsClient, values map[string]string, body any) ([]IPThreat, error) {
	var out struct {
		Code jsonNumber `json:"code"`
		Data []struct {
			IP         string     `json:"ip"`
			EventDay   string     `json:"event_day"`
			Source     string     `json:"source"`
			RiskType   string     `json:"risk_type"`
			Scene      any        `json:"scene"`
			RiskLevel  any        `json:"risk_level"`
			RiskScore  any        `json:"risk_score"`
			CreateTime jsonNumber `json:"create_ts"`
			RiskDesc   string     `json:"risk_desc"`
		} `json:"data"`
	}
	if err := postJSON(ctx, ds, values, body, &out); err != nil {
		return nil, err
	}
	items := make([]IPThreat, 0, len(out.Data))
	for _, t := range out.Data {
		items = append(items, IPThreat{
			EventDay: t.EventDay, Source: t.Source, RiskType: t.RiskType, Scene: scalarString(t.Scene),
			RiskLevel: scalarString(t.RiskLevel), RiskScore: scalarString(t.RiskScore),
			CreateTime: formatUnix(t.CreateTime, "2006-01-02 15:04:05"), RiskDesc: t.RiskDesc,
		})
	}
	return items, nil
}

// HighThreats 查询 IP 高级情报（全部威胁，时间范围由数据管理连接配置决定，当前为近 2 天）。
func (a *IPRiskAPI) HighThreats(ctx context.Context, ip string) ([]IPThreat, error) {
	return a.threats(ctx, a.high, map[string]string{"ip": q(ip)}, map[string]any{"ips": []string{ip}})
}

// Threats 查询 IP 威胁情报（时间范围由数据管理连接配置决定，当前为近 7 天）。
func (a *IPRiskAPI) Threats(ctx context.Context, ip string) ([]IPThreat, error) {
	// 接口为 GET，没有请求体。
	return a.threats(ctx, a.threat, map[string]string{"ip": q(ip)}, nil)
}

// HTJIPLevel 是昊天镜对 IP 的风险等级与归属信息。
type HTJIPLevel struct {
	Val    string         `json:"val"`
	Score  string         `json:"score"`
	Level  string         `json:"level"` // 昊天镜等级编码
	Loc    map[string]any `json:"loc"`   // owner / country / province / isp / scene / idc / baseStation / 经纬度
	Detail map[string]any `json:"detail"`
	Tags   []any          `json:"tags"`
	Info   map[string]any `json:"info"`
}

// HTJLevel 查询昊天镜 IP 风险等级。
func (a *IPRiskAPI) HTJLevel(ctx context.Context, ip string) (*HTJIPLevel, error) {
	conn, err := a.htjLevel.load(ctx)
	if err != nil {
		return nil, err
	}
	if err := a.htjLevel.require(conn, "ak", "sk"); err != nil {
		return nil, err
	}
	values := md5Signed(conn.param("ak"), conn.param("sk"))
	values["req_id"] = newUUID()
	body := map[string]string{"req_id": values["req_id"], "ip": ip, "ipQueryStyle": "all"}
	var out struct {
		Code jsonNumber `json:"code"`
		Msg  string     `json:"msg"`
		Data struct {
			IP *HTJIPLevel `json:"ip"`
		} `json:"data"`
	}
	if err := postJSON(ctx, a.htjLevel, values, body, &out); err != nil {
		return nil, err
	}
	if out.Code != 0 {
		return nil, fmt.Errorf("get_ip_address: code %d: %s", int64(out.Code), out.Msg)
	}
	if out.Data.IP == nil {
		return nil, errors.New("get_ip_address: no ip data")
	}
	if out.Data.IP.Tags == nil {
		out.Data.IP.Tags = []any{}
	}
	return out.Data.IP, nil
}

// HitHistory 查询该 IP 的昊天镜&玉门关风控记录（query 为 IP）。
func (a *IPRiskAPI) HitHistory(ctx context.Context, ip string, page, size int) (*HitHistory, error) {
	return queryHitHistory(ctx, a.hitHistory, ip, page, size)
}

// scalarString 把接口里的任意标量转成字符串。
func scalarString(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case json.Number:
		return x.String()
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(x)
	default:
		return fmt.Sprint(x)
	}
}
