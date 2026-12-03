package api

import (
	"context"
	"fmt"
	"strings"
)

// PhoneAPI 汇总号码安全相关数据源。
type PhoneAPI struct {
	mobileRisk   *dsClient // api.risk_intel_mobile_risk         风控情报号码情报（联天）
	haoma        *dsClient // api.sec_risk_haoma                 号码安全信息
	passByMobile *dsClient // api.risk_intel_user_info_by_mobile 手机号绑定的 Pass 账号
}

func newPhoneAPI(d *Datasource) *PhoneAPI {
	return &PhoneAPI{
		mobileRisk:   d.newDS("risk_intel_mobile_risk"),
		haoma:        d.newDS("sec_risk_haoma"),
		passByMobile: d.newDS("risk_intel_user_info_by_mobile"),
	}
}

// MobileRisk 是联天风控情报对号码的评分：score/level 为情报侧编码，tags 为风险标签，detail/info 为明细。
type MobileRisk struct {
	Val    string         `json:"val"`
	Score  string         `json:"score"`
	Level  string         `json:"level"`
	Detail map[string]any `json:"detail"`
	Tags   []string       `json:"tags"`
	Info   map[string]any `json:"info"`
}

// MobileRisk 查询风控情报号码情报。
func (a *PhoneAPI) MobileRisk(ctx context.Context, phone string) (*MobileRisk, error) {
	conn, err := a.mobileRisk.load(ctx)
	if err != nil {
		return nil, err
	}
	if err := a.mobileRisk.require(conn, "ak", "sk"); err != nil {
		return nil, err
	}
	ak, sk := conn.param("ak"), conn.param("sk")
	values := md5Signed(ak, sk)
	values["req_id"] = newUUID()
	var out struct {
		Code jsonNumber `json:"code"`
		Msg  string     `json:"msg"`
		Data struct {
			Phone MobileRisk `json:"phone"`
		} `json:"data"`
	}
	if err := postJSON(ctx, a.mobileRisk, values, map[string]string{"req_id": values["req_id"], "phone": phone}, &out); err != nil {
		return nil, err
	}
	if out.Code != 0 {
		return nil, fmt.Errorf("risk_intel_mobile_risk: code %d: %s", int64(out.Code), out.Msg)
	}
	if out.Data.Phone.Tags == nil {
		out.Data.Phone.Tags = []string{}
	}
	return &out.Data.Phone, nil
}

// Haoma 查询号码安全信息（api.sec_risk_haoma），响应 data 原样返回。
func (a *PhoneAPI) Haoma(ctx context.Context, phone string) (map[string]any, error) {
	conn, err := a.haoma.load(ctx)
	if err != nil {
		return nil, err
	}
	if err := a.haoma.require(conn, "ak", "sk", "salt"); err != nil {
		return nil, err
	}
	values, body, err := haomaParams(conn.param("ak"), conn.param("sk"), conn.param("salt"), phone)
	if err != nil {
		return nil, fmt.Errorf("sec_risk_haoma: %w", err)
	}
	// 请求体为签名用的 JSON 字符串本身，与连接配置 data={:data} 一致。
	data, err := a.haoma.execute(ctx, values, body)
	if err != nil {
		return nil, err
	}
	var out struct {
		Errno   jsonNumber     `json:"errno"`
		Code    jsonNumber     `json:"code"`
		Msg     string         `json:"msg"`
		Message string         `json:"message"`
		Data    map[string]any `json:"data"`
	}
	if err := decodeJSON(data, &out); err != nil {
		return nil, fmt.Errorf("sec_risk_haoma: %w", err)
	}
	if out.Data == nil {
		msg := out.Msg
		if msg == "" {
			msg = out.Message
		}
		return nil, fmt.Errorf("sec_risk_haoma: no data (errno=%d, code=%d): %s", int64(out.Errno), int64(out.Code), strings.TrimSpace(msg))
	}
	return out.Data, nil
}

// PassInfoByMobile 查询手机号绑定的 Pass 账号信息。
func (a *PhoneAPI) PassInfoByMobile(ctx context.Context, phone string) (*PassInfo, error) {
	conn, err := a.passByMobile.load(ctx)
	if err != nil {
		return nil, err
	}
	if err := a.passByMobile.require(conn, "ak", "sk"); err != nil {
		return nil, err
	}
	values := md5Signed(conn.param("ak"), conn.param("sk"))
	values["mobile"] = q(phone)
	var out passInfoResponse
	if err := getJSON(ctx, a.passByMobile, values, &out); err != nil {
		return nil, err
	}
	return out.passInfo("risk_intel_user_info_by_mobile")
}
