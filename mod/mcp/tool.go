package mcp

import (
	"github.com/juanjiTech/jframe/mod/mcp/handler/account"
	"github.com/juanjiTech/jframe/mod/mcp/handler/device"
	"github.com/juanjiTech/jframe/mod/mcp/handler/iprisk"
	"github.com/juanjiTech/jframe/mod/mcp/handler/phone"
	"github.com/juanjiTech/jframe/mod/mcp/handler/ping"
	"github.com/juanjiTech/jframe/mod/mcp/handler/urlcheck"
	"github.com/juanjiTech/jframe/mod/secRiskDatasource/api"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.uber.org/zap"
)

// MCPToolDependency 是全部风控工具依赖的数据源与日志。
type MCPToolDependency struct {
	DS  *api.Datasource
	Log *zap.SugaredLogger
}

// ToolNames 为 LoadTool 注册的全部工具名，顺序即注册顺序。
var ToolNames = []string{"ping", "url-safety-check", "phone-risk-query", "account-risk-query", "device-risk-query", "ip-risk-query"}

// LoadTool 注册全部风控工具。工具描述同时作为 Claude Code skill 的依据，修改时保持同步。
func LoadTool(server *mcp.Server, dependency *MCPToolDependency) {
	log := dependency.Log
	{
		mcp.AddTool(server, &mcp.Tool{
			Name: "ping",
			Description: `MCP 服务连接测试工具。
用于验证 MCP 服务是否正常运行，返回当前连接状态和调用者用户名。
使用场景: 在调用其他工具前，可先调用此工具确认服务连接正常`,
		}, ping.Greeting)
		log.Debug("Registering MCP tools: ping")
	}
	{
		mcp.AddTool(server, &mcp.Tool{
			Name: "url-safety-check",
			Description: `风控-内容安全（URL 安全分析）：通过 URL 或域名，监测网站是否涉及黄赌诈假仿冒等安全问题。
一次查询一个 URL 或域名。只返回 verdict（normal 安全 / risk 不安全 / unknown 不在库中）与安全中心类别编码 main/sub/grand/range，不返回记录明细。
使用场景: 判断链接是否为恶意站点、钓鱼或仿冒网站`,
		}, urlcheck.Check(&urlcheck.Dependency{URL: dependency.DS.URL}))
		log.Debug("Registering MCP tools: url-safety-check")
	}
	{
		mcp.AddTool(server, &mcp.Tool{
			Name: "phone-risk-query",
			Description: `风控-号码安全：根据手机号、座机号码查询是否涉及骚扰、诈骗等风险。
一次查询一个号码。只返回风险标签与 verdict（normal / risk / unknown）；数据管理暂无独立的号码归属地数据源，不返回归属地、绑定账号及号码明细。
使用场景: 判断陌生来电、短信中的号码是否为骚扰或诈骗号码`,
		}, phone.Query(&phone.Dependency{Phone: dependency.DS.Phone}))
		log.Debug("Registering MCP tools: phone-risk-query")
	}
	{
		mcp.AddTool(server, &mcp.Tool{
			Name: "account-risk-query",
			Description: `风控-账号风险：输入百度账号 ID，输出账号风险标签信息。
一次查询一个 uid/passid。数据源包括私信危险用户名单、账户画像白名单、账号风险标签、昊天镜名单库、马甲号标签与三无白号。
只返回 verdict（highrisk 私信危险用户 / risk 命中风险标签或名单 / normal / unknown）与标签列表；不查询账号的请求记录，不返回账号信息、手机号、注册时间、IP、UA、URL 等个人数据。
使用场景: 判断账号是否为风险账号、黑产账号`,
		}, account.Query(&account.Dependency{Account: dependency.DS.Account}))
		log.Debug("Registering MCP tools: account-risk-query")
	}
	{
		mcp.AddTool(server, &mcp.Tool{
			Name: "device-risk-query",
			Description: `风控-设备风险：输入 CUID，输出设备风险信息，包括模拟器、改机、安全黑产工具等风险。
一次查询一个 CUID。查询昊天镜实时风险因子（改机工具、越狱、注入等风险类型，命中为 highrisk，未收录的类型返回原始编码）与昊天镜名单库。
只返回 verdict（highrisk / risk 昊天镜黑名单 / normal / unknown）与标签列表，不返回设备画像（机型、系统、关联账号、常用地、安装包、设备标识等）。
使用场景: 判断设备是否为模拟器、改机、越狱或安装黑产工具的风险设备`,
		}, device.Query(&device.Dependency{Device: dependency.DS.Device}))
		log.Debug("Registering MCP tools: device-risk-query")
	}
	{
		mcp.AddTool(server, &mcp.Tool{
			Name: "ip-risk-query",
			Description: `风控-IP 风险：输入 IP 地址，输出地理位置、归属机构，以及是否为代理、服务器等风险信息。
一次查询一个 IPv4 或 IPv6 地址。基础属性包括国家/省/市、运营商、是否机房/基站、归属机构与场景；风险信息来自近 7 天及近期威胁情报（代理池、爬虫等）。
只返回 verdict（risk 命中威胁情报 / normal / unknown）、基础属性与标签列表；不查询经该 IP 发出的用户请求记录，不返回 UA、URL、时间、账号、设备等用户明细。
使用场景: 判断 IP 是否为代理、机房服务器或爬虫等风险 IP`,
		}, iprisk.Query(&iprisk.Dependency{IP: dependency.DS.IP}))
		log.Debug("Registering MCP tools: ip-risk-query")
	}
}
