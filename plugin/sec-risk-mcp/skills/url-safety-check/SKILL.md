---
name: url-safety-check
description: 内容安全（URL 安全分析）。当用户给出 URL、链接或域名，询问它是否安全、是否恶意/钓鱼/仿冒/黄赌诈等站点时使用。调用 sec-risk 服务的 url-safety-check 工具查询百度网址安全中心。
allowed-tools: "mcp__sec-risk__url-safety-check"
---

# 内容安全：URL 安全分析

## 何时使用

- 用户贴出一个链接或域名，问“这个网站安全吗”“是不是钓鱼/仿冒/色情/赌博/诈骗站点”
- 需要判断某个 URL 是否被安全中心标记为不安全

## 如何调用

调用 MCP 工具 `url-safety-check`（服务名 `sec-risk`），只传一个参数：

- `url`：一个 URL 或域名，如 `https://example.com/path` 或 `example.com`。裸域名会按 `https://<域名>/` 查询。

一次只查一个目标，不要传数组。

## 结果解读

返回单个对象，**只含结论与类别编码**：

| 字段 | 含义 |
|---|---|
| `url` | 查询的 URL（原样回显输入） |
| `verdict` | `normal` 安全中心库内标记为安全；`risk` 安全中心判定为不安全；`unknown` 不在安全中心库中，**无法判定** |
| `codes` | 安全中心类别编码 `main` / `sub` / `grand` / `range` 的原始数值 |
| `error` | 查询失败的原因；成功时为空字符串 |

## 输出要求

- 给出 `verdict`，必要时附 `codes`。
- `unknown` 表示“不在安全中心库中”，**不能表述为“安全”**；新站、冷门站点常见这种情况。
- `codes` 是安全中心的原始类别编码，**没有编码含义表**，不要臆测某个数值对应哪类风险。
- `error` 非空时如实说明查询失败，不要给出安全性结论。
