// Package handler 定义 MCP 工具与 HTTP 辅助接口。
package handler

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/juanjiTech/jframe/mod/secRiskDatasource/api"
	"go.uber.org/zap"
)

// 风控工具统一的结论取值。各工具的判定规则见其工具描述。
const (
	VerdictHighRisk = "highrisk" // 命中明确的高危信号
	VerdictRisk     = "risk"     // 命中风险标签、名单或威胁情报
	VerdictNormal   = "normal"   // 数据源查询成功且未命中任何风险
	VerdictUnknown  = "unknown"  // 数据源查询失败或无数据，无法判定
)

// 三态字段的取值：数据源没有返回结果或查询失败时为 unknown。
const (
	Yes     = "yes"
	No      = "no"
	Unknown = "unknown"
)

// maxTargets 为一次查询允许的目标数上限（url / 手机号 / uid / cuid / ip）。
const maxTargets = 20

// SourceQuery 是一个数据源的查询任务。
type SourceQuery struct {
	Name string // 数据源名称，作为 query_errors 的键
	Run  func(ctx context.Context) error
}

// RunSources 并发执行全部数据源查询，返回失败的数据源及原因。
// 单个数据源失败不影响其它数据源，调用方把失败项写入输出的 query_errors。
func RunSources(ctx context.Context, queries []SourceQuery) map[string]string {
	var (
		mu   sync.Mutex
		wg   sync.WaitGroup
		errs = map[string]string{}
	)
	for _, s := range queries {
		wg.Add(1)
		go func(s SourceQuery) {
			defer wg.Done()
			if err := s.Run(ctx); err != nil {
				mu.Lock()
				errs[s.Name] = SafeError(err)
				mu.Unlock()
			}
		}(s)
	}
	wg.Wait()
	return errs
}

// SafeError 返回不含上游原文的错误简述。上游 msg/响应体可能回显查询目标或数据片段，
// 不能原样写入 query_errors 或工具输出。
func SafeError(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, api.ErrQueueTimeout) {
		return "查询排队超时"
	}
	var statusErr *api.StatusError
	if errors.As(err, &statusErr) {
		return statusErr.Error()
	}
	return "查询失败"
}

// Truncate 截断过长的字符串（风控记录中的 URL、UA 可达数千字符）。
func Truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// JoinNonEmpty 以 "、" 连接非空字符串。
func JoinNonEmpty(parts ...string) string {
	kept := make([]string, 0, len(parts))
	for _, p := range parts {
		if p != "" {
			kept = append(kept, p)
		}
	}
	return strings.Join(kept, "、")
}

// FailedSources 返回查询失败的数据源名称（按名称排序，"、" 连接），用于生成稳定的摘要。
func FailedSources(errs map[string]string, exclude ...string) string {
	names := make([]string, 0, len(errs))
	for name := range errs {
		if slices.Contains(exclude, name) {
			continue
		}
		names = append(names, name)
	}
	slices.Sort(names)
	return strings.Join(names, "、")
}

// ParseCST 解析数据源返回的北京时间字符串（2006-01-02 15:04:05）。
func ParseCST(s string) (time.Time, error) {
	return time.ParseInLocation("2006-01-02 15:04:05", s, api.CST)
}

// ActiveBlackRecords 返回昊天镜名单库中未过期（deadline 不早于当前北京时间）的黑名单记录。
// deadline 无法解析的记录视为已过期。
func ActiveBlackRecords(records []api.HTJRecord) []api.HTJRecord {
	now := time.Now().In(api.CST)
	active := make([]api.HTJRecord, 0, len(records))
	for _, rec := range records {
		if rec.Attr != "black" {
			continue
		}
		if deadline, err := ParseCST(rec.Deadline); err != nil || deadline.Before(now) {
			continue
		}
		active = append(active, rec)
	}
	return active
}

// ActiveBlack 统计未过期的黑名单记录数，以及按等级（H / M / L，未分级为 ""）的分布。
func ActiveBlack(records []api.HTJRecord) (active int, levels map[string]int) {
	activeRecords := ActiveBlackRecords(records)
	levels = map[string]int{}
	for _, rec := range activeRecords {
		levels[strings.ToUpper(rec.Level)]++
	}
	return len(activeRecords), levels
}

// AppendUnique 把 values 追加到 dst，跳过空字符串与已存在的值（保持首次出现顺序）。
func AppendUnique(dst []string, values ...string) []string {
	seen := make(map[string]bool, len(dst)+len(values))
	for _, v := range dst {
		seen[v] = true
	}
	for _, v := range values {
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		dst = append(dst, v)
	}
	return dst
}

// Scalar 把接口返回的任意标量转成字符串（nil 为空字符串）。
func Scalar(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case fmt.Stringer:
		return x.String()
	default:
		return fmt.Sprint(x)
	}
}

type ctxKey int

const (
	ctxKeyUser ctxKey = iota
	ctxKeyLogger
)

func withUser(ctx context.Context, user string) context.Context {
	return context.WithValue(ctx, ctxKeyUser, user)
}

func withLogger(ctx context.Context, log *zap.SugaredLogger) context.Context {
	return context.WithValue(ctx, ctxKeyLogger, log)
}

// User 返回当前调用者（Authorization token 对应的用户名），未认证时为 ""。
func User(ctx context.Context) string {
	v, _ := ctx.Value(ctxKeyUser).(string)
	return v
}

// Logger 返回带调用者信息的日志器。
func Logger(ctx context.Context) *zap.SugaredLogger {
	if l, ok := ctx.Value(ctxKeyLogger).(*zap.SugaredLogger); ok && l != nil {
		return l
	}
	return zap.NewNop().Sugar()
}
