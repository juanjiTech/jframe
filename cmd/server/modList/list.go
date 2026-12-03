package modList

import (
	"github.com/juanjiTech/jframe/core/kernel"
	"github.com/juanjiTech/jframe/mod/jinx"
	"github.com/juanjiTech/jframe/mod/mcp"
	"github.com/juanjiTech/jframe/mod/secRiskDatasource"
)

// ModList 为启用的模块。内核按阶段遍历、同一阶段内顺序随机，因此这里的先后位置没有意义，
// 依赖关系由各模块的生命周期阶段表达：jinx 与 secRiskDatasource 都在 PreInit 注册 HTTP 引擎与数据源，
// mcp 在 Load 阶段取用二者并注册路由（工具在 Init 阶段注册到 MCP server）。
// 框架自带的 myDB / rds / uptrace / pyroscope / jinPprof / b2x / grpcGateway 等模块本项目未用到，需要时在此加入并补充配置。
var ModList = []kernel.Module{
	&jinx.Mod{},
	&secRiskDatasource.Mod{},
	&mcp.Mod{},
}
