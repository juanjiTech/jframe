package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"go.uber.org/zap"
)

// AccountAPI 汇总账号风险相关数据源。
//
// 首选数据源是“私信危险用户名单”（SixinDanger，不在数据管理中，地址来自模块配置）；
// 其余为数据管理 api.* 数据源：账号风险标签、Pass 用户信息、昊天镜&玉门关风控记录、昊天镜名单、
// PASS 马甲号、Pass 三无白号、Pass 手机号归属地、账户画像白名单。
type AccountAPI struct {
	sixinURL       string
	client         *http.Client
	log            *zap.SugaredLogger
	flow           *flowGate // 私信名单接口同样经过流控闸门（数据源名 sixin_danger_user）
	tags           *dsClient // api.risk_passid_tags
	userInfo       *dsClient // api.risk_intel_user_info
	hitHistory     *dsClient // api.htj_ymg_hit_history
	htjList        *dsClient // api.htj_info_list
	majiahao       *dsClient // api.pass_majiahao
	blankUser      *dsClient // api.pass_blankuser_tag
	mobileLocation *dsClient // api.pass_mobile_location
	whitelist      *dsClient // api.account_profile_whitelist
}

// newAccountAPI 中 htjList（昊天镜名单库）与 hitHistory（昊天镜&玉门关风控记录）为与设备、IP 模块共用的客户端。
func newAccountAPI(d *Datasource, htjList, hitHistory *dsClient) *AccountAPI {
	return &AccountAPI{
		sixinURL:       d.cfg.SixinURL,
		client:         &http.Client{Timeout: d.cfg.Timeout},
		log:            d.log.Named("api.sixin_danger_user"),
		flow:           d.flow,
		tags:           d.newDS("risk_passid_tags"),
		userInfo:       d.newDS("risk_intel_user_info"),
		hitHistory:     hitHistory,
		htjList:        htjList,
		majiahao:       d.newDS("pass_majiahao"),
		blankUser:      d.newDS("pass_blankuser_tag"),
		mobileLocation: d.newDS("pass_mobile_location"),
		whitelist:      d.newDS("account_profile_whitelist"),
	}
}

// SixinStatus 是私信危险用户名单对账号的判定：status 为 highrisk / normal，hit_tables 为命中的表。
type SixinStatus struct {
	Status    string   `json:"status"`
	HitTables []string `json:"hit_tables"`
}

// SixinDanger 查询私信危险用户名单（支持一次多个 uid）。返回以 uid 为键的结果，名单中没有记录的 uid 值为 nil。
func (a *AccountAPI) SixinDanger(ctx context.Context, uids []string) (map[string]*SixinStatus, error) {
	if len(uids) == 0 {
		return map[string]*SixinStatus{}, nil
	}
	target := a.sixinURL + "?" + url.Values{"uids": {strings.Join(uids, ",")}}.Encode()
	data, err := doRequest(ctx, a.flow, a.client, a.log, "sixin_danger_user", http.MethodGet, target, nil, nil)
	if err != nil {
		return nil, err
	}
	var out struct {
		Errno   jsonNumber              `json:"errno"`
		Status  string                  `json:"status"`
		Results map[string]*SixinStatus `json:"results"`
	}
	if err := decodeJSON(data, &out); err != nil {
		return nil, fmt.Errorf("sixin_danger_user: %w", err)
	}
	if out.Errno != 0 && out.Results == nil {
		return nil, fmt.Errorf("sixin_danger_user: errno %d status %q", int64(out.Errno), out.Status)
	}
	if out.Results == nil {
		out.Results = map[string]*SixinStatus{}
	}
	for _, s := range out.Results {
		if s != nil && s.HitTables == nil {
			s.HitTables = []string{}
		}
	}
	return out.Results, nil
}

// passTagRuleMapping 与数据管理 api.risk_passid_tags 的函数 get_risk_passid_tags 一致。
var passTagRuleMapping = map[string]string{
	"BAN_BJH":                   "百家号封禁-XTEAM",
	"BLOCK_3650":                "贴吧封禁 10 年-XTEAM",
	"BLOCK_36500":               "贴吧封禁 100 年-XTEAM",
	"BlackJa3":                  "Ja3 指纹黑名单-YMG",
	"MARK_7000":                 "已知爬虫-YMG",
	"MARK_7010":                 "已知爬虫-YMG",
	"RISK_10":                   "高风险流量-YMG",
	"RISK_20":                   "高风险流量-YMG",
	"account_behavior_abnornal": "账号行为异常-HTJ",
	"general_group_control":     "群控设备-HTJ",
	"general_cloud_phone":       "云手机-HTJ",
	"设备异常":                      "设备异常-HTJ",
	"黑产风险":                      "黑产风险-HTJ",
	"RANDOM_LOCATION":           "账号全国漂移",
	"SPAM_LOCATION":             "账号全国漂移",
	"OVERSEAS_PHONE":            "海外手机号",
	"MEANINGLESS_NAME":          "无意义昵称",
	"SPAM_REGISTER":             "垃圾注册",
	"FAKE_JA3":                  "虚假 JA3 指纹",
	"DAY_GTE_30":                "命中风控超过 30天",
}

// RiskTag 是一条账号风险标签。
type RiskTag struct {
	Tag     string `json:"tag"`     // 原始标签编码
	Name    string `json:"name"`    // 中文说明（未收录的编码原样返回）
	Level   string `json:"level"`   // 情报侧等级编码
	Score   string `json:"score"`   // 情报侧分值
	Created string `json:"created"` // 创建时间（北京时间）
	Expired string `json:"expired"` // 过期时间（北京时间）
}

// RiskTags 查询账号的风险标签。
func (a *AccountAPI) RiskTags(ctx context.Context, uid string) ([]RiskTag, error) {
	conn, err := a.tags.load(ctx)
	if err != nil {
		return nil, err
	}
	if err := a.tags.require(conn, "ak", "sk"); err != nil {
		return nil, err
	}
	values := md5Signed(conn.param("ak"), conn.param("sk"))
	values["uid"] = q(uid)
	var out struct {
		Code    jsonNumber `json:"code"`
		Message string     `json:"message"`
		Data    []struct {
			Tag       string     `json:"tag"`
			ExpiredAt jsonNumber `json:"expired_at"`
			Level     jsonNumber `json:"level"`
			CreatedAt jsonNumber `json:"created_at"`
			Score     jsonNumber `json:"score"`
		} `json:"data"`
	}
	if err := getJSON(ctx, a.tags, values, &out); err != nil {
		return nil, err
	}
	if out.Code != 0 {
		return nil, fmt.Errorf("risk_passid_tags: code %d: %s", int64(out.Code), out.Message)
	}
	tags := make([]RiskTag, 0, len(out.Data))
	for _, t := range out.Data {
		name, ok := passTagRuleMapping[t.Tag]
		if !ok {
			name = t.Tag
		}
		tags = append(tags, RiskTag{
			Tag: t.Tag, Name: name, Level: t.Level.String(), Score: t.Score.String(),
			Created: formatUnix(t.CreatedAt, "2006-01-02 15:04:05"), Expired: formatUnix(t.ExpiredAt, "2006-01-02 15:04:05"),
		})
	}
	return tags, nil
}

// passInfoResponse 是 risk-union info-api 的用户信息响应（按 uid 与按手机号两个接口结构相同）。
type passInfoResponse struct {
	Code    jsonNumber  `json:"code"`
	Message string      `json:"message"`
	Data    passInfoRaw `json:"data"`
}

// passInfoRaw 是用户信息接口的原始字段。同一字段在不同接口/账号下可能是字符串、数字或 null（如 gender），统一按 flexString 解析。
type passInfoRaw struct {
	PassID       any        `json:"passid"`
	Username     flexString `json:"username"`
	DisplayName  flexString `json:"displayName"`
	SecureMobile flexString `json:"secureMobile"`
	SecureEmail  flexString `json:"secureEmail"`
	Gender       flexString `json:"gender"`
	RegTimestamp flexString `json:"regTimestamp"`
	UserType     flexString `json:"userType"`
	UserState    flexString `json:"userState"`
	RegType      flexString `json:"regType"`
	MobileStatus flexString `json:"mobileStatus"`
	UserSource   flexString `json:"userSource"`
	CardType     flexString `json:"cardType"`
}

// PassInfo 是 Pass 账号信息（手机号、邮箱由接口侧脱敏）。
type PassInfo struct {
	PassID        any    `json:"passid"`
	Username      string `json:"username"`
	DisplayName   string `json:"display_name"`
	SecureMobile  string `json:"secure_mobile"`
	SecureEmail   string `json:"secure_email"`
	Gender        string `json:"gender"` // 已映射：男 / 女 / 未知
	RegTime       string `json:"reg_time"`
	UserType      string `json:"user_type"`
	UserState     string `json:"user_state"`
	State         string `json:"state"` // 已映射：正常 / 冻结 / 未知
	RegType       string `json:"reg_type"`
	MobileStatus  string `json:"mobile_status"`
	UserSource    string `json:"user_source"`
	CardType      string `json:"card_type"`
	OverseasPhone bool   `json:"overseas_phone"` // 绑定手机号以 00 开头（海外手机号）
}

func (r passInfoResponse) passInfo(ds string) (*PassInfo, error) {
	if r.Code != 0 {
		return nil, fmt.Errorf("%s: code %d: %s", ds, int64(r.Code), r.Message)
	}
	raw := r.Data
	info := PassInfo{
		PassID: raw.PassID, Username: string(raw.Username), DisplayName: string(raw.DisplayName),
		SecureMobile: string(raw.SecureMobile), SecureEmail: string(raw.SecureEmail),
		UserType: string(raw.UserType), UserState: string(raw.UserState), RegType: string(raw.RegType),
		MobileStatus: string(raw.MobileStatus), UserSource: string(raw.UserSource), CardType: string(raw.CardType),
	}
	info.Gender = map[flexString]string{"0": "男", "1": "女", "2": "未知"}[raw.Gender]
	if info.Gender == "" {
		info.Gender = "未知"
	}
	info.State = map[flexString]string{"0": "正常", "2": "冻结"}[raw.UserState]
	if info.State == "" {
		info.State = "未知"
	}
	info.OverseasPhone = strings.HasPrefix(info.SecureMobile, "00")
	if ts, err := strconv.ParseInt(string(raw.RegTimestamp), 10, 64); err == nil && ts > 0 {
		info.RegTime = formatUnix(jsonNumber(ts), "2006-01-02 15:04:05")
	} else {
		info.RegTime = string(raw.RegTimestamp)
	}
	return &info, nil
}

// flexString 兼容接口把同一字段时而返回字符串、时而返回数字或 null 的情况。
type flexString string

func (s *flexString) UnmarshalJSON(b []byte) error {
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	switch x := v.(type) {
	case nil:
		*s = ""
	case string:
		*s = flexString(x)
	case float64:
		*s = flexString(strconv.FormatFloat(x, 'f', -1, 64))
	case bool:
		*s = flexString(strconv.FormatBool(x))
	default:
		return fmt.Errorf("flexString: unsupported value %s", b)
	}
	return nil
}

// PassInfo 查询 Pass 账号信息。
func (a *AccountAPI) PassInfo(ctx context.Context, uid string) (*PassInfo, error) {
	conn, err := a.userInfo.load(ctx)
	if err != nil {
		return nil, err
	}
	if err := a.userInfo.require(conn, "ak", "sk"); err != nil {
		return nil, err
	}
	values := md5Signed(conn.param("ak"), conn.param("sk"))
	values["uid"] = q(uid)
	var out passInfoResponse
	if err := getJSON(ctx, a.userInfo, values, &out); err != nil {
		return nil, err
	}
	return out.passInfo("risk_intel_user_info")
}

// HitRecord 是一条昊天镜/玉门关风控命中记录。
type HitRecord struct {
	PassID     string   `json:"passid"`
	IP         string   `json:"ip"`
	IPLocation string   `json:"ip_location"`
	IDC        string   `json:"idc"`
	JA3        string   `json:"ja3hash"`
	Score      string   `json:"score"`
	RuleHit    []string `json:"rule_hit"`
	Tags       []string `json:"tags"`
	Update     string   `json:"update"` // 北京时间
	Biz        string   `json:"biz"`
	Channel    string   `json:"channel"`
	Action     string   `json:"action"`
	UA         string   `json:"ua"`
	URL        string   `json:"url"`
}

// hitRecordRaw 是风控记录接口的原始字段。
type hitRecordRaw struct {
	PassID     string     `json:"passid"`
	IP         string     `json:"ip"`
	IPLocation string     `json:"ip_location"`
	IDC        string     `json:"idc"`
	JA3        string     `json:"ja3hash"`
	Score      jsonNumber `json:"score"`
	RuleHit    []string   `json:"rule_hit"`
	Tags       []string   `json:"tags"`
	UpdateTS   jsonNumber `json:"update_ts"`
	Biz        string     `json:"biz"`
	Channel    string     `json:"channel"`
	Action     string     `json:"action"`
	UA         string     `json:"ua"`
	URL        string     `json:"url"`
}

func (r hitRecordRaw) convert() HitRecord {
	h := HitRecord{
		PassID: r.PassID, IP: r.IP, IPLocation: r.IPLocation, IDC: r.IDC, JA3: r.JA3, Score: r.Score.String(),
		RuleHit: r.RuleHit, Tags: r.Tags, Update: formatUnix(r.UpdateTS, "2006-01-02 15:04:05"),
		Biz: r.Biz, Channel: r.Channel, Action: r.Action, UA: r.UA, URL: r.URL,
	}
	if h.RuleHit == nil {
		h.RuleHit = []string{}
	}
	if h.Tags == nil {
		h.Tags = []string{}
	}
	return h
}

// HitHistory 是风控记录查询结果：total 为总条数，Records 为本页记录。
type HitHistory struct {
	Total   jsonNumber  `json:"total"`
	Size    int         `json:"size"`
	Page    int         `json:"page"`
	Records []HitRecord `json:"data"`
}

// HitHistory 查询昊天镜&玉门关风控记录（query 为 uid）。
func (a *AccountAPI) HitHistory(ctx context.Context, uid string, page, size int) (*HitHistory, error) {
	return queryHitHistory(ctx, a.hitHistory, uid, page, size)
}

// queryHitHistory 是风控记录（api.htj_ymg_hit_history）的查询实现，账号与 IP 共用同一个数据源客户端。
// query 为 uid 或 IP；size 最大 1000。
func queryHitHistory(ctx context.Context, ds *dsClient, query string, page, size int) (*HitHistory, error) {
	conn, err := ds.load(ctx)
	if err != nil {
		return nil, err
	}
	if err := ds.require(conn, "ak", "sk"); err != nil {
		return nil, err
	}
	if page <= 0 {
		page = 1
	}
	if size <= 0 || size > 1000 {
		size = 1000
	}
	values := md5Signed(conn.param("ak"), conn.param("sk"))
	values["query"] = q(query)
	values["page"], values["size"] = strconv.Itoa(page), strconv.Itoa(size)
	var out struct {
		Code    jsonNumber     `json:"code"`
		Message string         `json:"message"`
		Total   jsonNumber     `json:"total"`
		Size    jsonNumber     `json:"size"`
		Page    jsonNumber     `json:"page"`
		Data    []hitRecordRaw `json:"data"`
	}
	if err := getJSON(ctx, ds, values, &out); err != nil {
		return nil, err
	}
	if out.Code != 0 {
		return nil, fmt.Errorf("htj_ymg_hit_history: code %d: %s", int64(out.Code), out.Message)
	}
	records := make([]HitRecord, 0, len(out.Data))
	for _, r := range out.Data {
		records = append(records, r.convert())
	}
	return &HitHistory{Total: out.Total, Size: int(out.Size), Page: int(out.Page), Records: records}, nil
}

// HTJRecord 是昊天镜名单库的一条记录。
type HTJRecord struct {
	Type     string `json:"type"`   // 名单键类型：cuid / passid
	Val      string `json:"val"`    // 名单键值
	Code     string `json:"code"`   // 名单编码
	Name     string `json:"name"`   // 名单名称
	Status   string `json:"status"` // 状态编码
	Attr     string `json:"attr"`   // black / white
	Level    string `json:"level"`  // H / M / L
	CTime    string `json:"ctime"`
	Deadline string `json:"deadline"`
	Ext      string `json:"ext"`
}

// HTJList 查询昊天镜名单库：key 为 cuid 或 passid，value 为对应的值。
func (a *AccountAPI) HTJList(ctx context.Context, key, value string) ([]HTJRecord, error) {
	return queryHTJList(ctx, a.htjList, key, value)
}

// queryHTJList 是昊天镜名单库（api.htj_info_list）的查询实现，账号与设备共用同一个数据源客户端。
func queryHTJList(ctx context.Context, ds *dsClient, key, value string) ([]HTJRecord, error) {
	conn, err := ds.load(ctx)
	if err != nil {
		return nil, err
	}
	if err := ds.require(conn, "ak", "sk"); err != nil {
		return nil, err
	}
	if key != "cuid" && key != "passid" {
		return nil, fmt.Errorf("htj_info_list: unsupported key %q", key)
	}
	values := md5Signed(conn.param("ak"), conn.param("sk"))
	// 与连接配置 data 模板一致：{"data": {"<key>_<value>": []}}
	body := map[string]any{"data": map[string]any{key + "_" + value: []any{}}}
	var out struct {
		RetCode string `json:"retCode"`
		RetMsg  string `json:"retMsg"`
		Result  struct {
			Stats   map[string]jsonNumber `json:"stats"`
			Records []HTJRecord           `json:"records"`
			Detail  string                `json:"detail"`
		} `json:"result"`
	}
	if err := postJSON(ctx, ds, values, body, &out); err != nil {
		return nil, err
	}
	if out.RetCode != "0" {
		return nil, fmt.Errorf("htj_info_list: retCode %s: %s", out.RetCode, out.RetMsg)
	}
	if out.Result.Records == nil {
		out.Result.Records = []HTJRecord{}
	}
	return out.Result.Records, nil
}

// Majiahao 查询 PASS 马甲号标签（已映射为中文）。没有标签时返回空切片。
func (a *AccountAPI) Majiahao(ctx context.Context, uid string) ([]string, error) {
	conn, err := a.majiahao.load(ctx)
	if err != nil {
		return nil, err
	}
	if err := a.majiahao.require(conn, "ak", "sk"); err != nil {
		return nil, err
	}
	ak, sk := conn.param("ak"), conn.param("sk")
	ts, tk := pandoraTK(ak, sk)
	// 与连接配置 _query = urlencode({"ak","ts","tk","key": uid}) 一致，保持参数顺序。
	values := map[string]string{"_query": "ak=" + q(ak) + "&ts=" + ts + "&tk=" + tk + "&key=" + q(uid)}
	body := map[string]string{"ak": ak, "ts": ts, "tk": tk, "key": uid}
	var out struct {
		ErrNo jsonNumber `json:"ErrNo"`
		Msg   string     `json:"Msg"`
		Data  struct {
			D []string `json:"d"`
		} `json:"Data"`
	}
	if err := postJSON(ctx, a.majiahao, values, body, &out); err != nil {
		return nil, err
	}
	if len(out.Data.D) == 0 {
		if out.ErrNo != 0 && out.ErrNo != 100400 {
			return nil, fmt.Errorf("pass_majiahao: ErrNo %d: %s", int64(out.ErrNo), out.Msg)
		}
		return []string{}, nil
	}
	tags := make([]string, 0, len(out.Data.D))
	for _, code := range out.Data.D {
		name, ok := majiahaoTagMap[code]
		if !ok {
			name = "未知标签" + code
		}
		tags = append(tags, name)
	}
	return tags, nil
}

// majiahaoTagMap 与数据管理 api.pass_majiahao 的函数 pass_majiahao 一致。
var majiahaoTagMap = map[string]string{
	"a": "批量机器行为", "b": "黑因子关联作弊", "c": "作弊注册作弊", "d": "产品线反馈作弊",
	"e": "行为异常作弊", "f": "基于用户信息模型的作弊", "g": "白号实名化异常", "h": "高危涉政",
	"i": "找回密码作弊", "j": "海外作弊注册封禁", "k": "PASS封禁", "l": "团伙图谱马甲",
}

// BlankUser 查询账号是否为 Pass 三无白号（无绑定信息）。无标签时 ok 为 false。
func (a *AccountAPI) BlankUser(ctx context.Context, uid string) (bool, error) {
	conn, err := a.blankUser.load(ctx)
	if err != nil {
		return false, err
	}
	if err := a.blankUser.require(conn, "ak", "sk"); err != nil {
		return false, err
	}
	ak, sk := conn.param("ak"), conn.param("sk")
	ts, tk := pandoraTK(ak, sk)
	values := map[string]string{"uid": q(uid), "ak": ak, "ts": ts, "tk": tk}
	var out struct {
		Data struct {
			Pass string `json:"pass"`
		} `json:"Data"`
	}
	if err := postJSON(ctx, a.blankUser, values, nil, &out); err != nil {
		return false, err
	}
	return out.Data.Pass == "1", nil
}

// MobileLocation 查询 Pass 账号绑定手机号的归属地（国家,省,市）。没有结果时返回 ""。
func (a *AccountAPI) MobileLocation(ctx context.Context, uid string) (string, error) {
	conn, err := a.mobileLocation.load(ctx)
	if err != nil {
		return "", err
	}
	if err := a.mobileLocation.require(conn, "ak", "sk"); err != nil {
		return "", err
	}
	values := md5Signed(conn.param("ak"), conn.param("sk"))
	var out struct {
		Data map[string]string `json:"data"`
	}
	if err := postJSON(ctx, a.mobileLocation, values, map[string]string{"passId": uid}, &out); err != nil {
		return "", err
	}
	parts := make([]string, 0, 3)
	for _, k := range []string{"mobile_country", "mobile_province", "mobile_city"} {
		if v := strings.TrimSpace(out.Data[k]); v != "" {
			parts = append(parts, v)
		}
	}
	return strings.Join(parts, ","), nil
}

// WhitelistStatus 是账户画像白名单的检查结果。
type WhitelistStatus struct {
	IsWhiteUser bool   `json:"is_white_user"`
	Msg         string `json:"msg"`
}

// Whitelist 批量检查账户画像白名单。返回以 uid 为键的结果，接口没有数据的 uid 不在返回值中。
func (a *AccountAPI) Whitelist(ctx context.Context, uids []string) (map[string]WhitelistStatus, error) {
	if len(uids) == 0 {
		return map[string]WhitelistStatus{}, nil
	}
	var out struct {
		Data struct {
			Results map[string]struct {
				Status jsonNumber `json:"status"`
				Msg    string     `json:"msg"`
				Data   *struct {
					IsWhiteUser bool `json:"is_white_user"`
				} `json:"data"`
			} `json:"results"`
		} `json:"data"`
	}
	if err := postJSON(ctx, a.whitelist, map[string]string{}, map[string]any{"uids": uids}, &out); err != nil {
		return nil, err
	}
	result := make(map[string]WhitelistStatus, len(out.Data.Results))
	for uid, r := range out.Data.Results {
		if r.Data == nil {
			continue
		}
		result[uid] = WhitelistStatus{IsWhiteUser: r.Data.IsWhiteUser, Msg: r.Msg}
	}
	return result, nil
}

// String 把兼容数字转成字符串，整数不带小数点。
func (n jsonNumber) String() string {
	return strconv.FormatFloat(float64(n), 'f', -1, 64)
}
