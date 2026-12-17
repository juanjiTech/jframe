package handler

import (
	"fmt"
	"sync"
	"time"
)

// DefaultRateLimitInterval 为默认的单用户调用间隔：同一用户每 5 秒只能调用一次业务工具。
// 这是全服务统一的全局策略，所有用户共用同一个间隔，只有 ping 不受限制。
const DefaultRateLimitInterval = 5 * time.Second

// RateLimiter 按用户限制工具调用频率：同一用户两次工具调用之间至少间隔 interval。
// 只记录最近一次调用时间，内存开销与用户数成正比；用户量很大时会在 Allow 中清理过期条目。
type RateLimiter struct {
	interval time.Duration

	mu   sync.Mutex
	last map[string]time.Time
}

// NewRateLimiter 创建限流器；interval <= 0 时不做限制。
func NewRateLimiter(interval time.Duration) *RateLimiter {
	return &RateLimiter{interval: interval, last: make(map[string]time.Time)}
}

// Interval 返回限流间隔，为 0 表示未启用。
func (r *RateLimiter) Interval() time.Duration {
	if r == nil {
		return 0
	}
	return r.interval
}

// Allow 判断用户此刻能否调用，返回还需等待的时长。
// 允许时更新最近调用时间，因此同一用户的并发请求里只有一个能通过。
func (r *RateLimiter) Allow(user string, now time.Time) (time.Duration, bool) {
	if r == nil || r.interval <= 0 {
		return 0, true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.last) > 4096 {
		// 长时间未调用的用户可以从表中移除，避免 map 无限增长。
		for u, at := range r.last {
			if now.Sub(at) >= r.interval {
				delete(r.last, u)
			}
		}
	}
	prev, ok := r.last[user]
	if ok {
		if wait := r.interval - now.Sub(prev); wait > 0 {
			return wait, false
		}
	}
	r.last[user] = now
	return 0, true
}

// RateLimitContact 为需要更高调用频率时的联系人，显示在主页与错误提示中。
const RateLimitContact = "huangzheng01"

// RateLimitMessage 返回给调用者的提示，包含重试等待与提额联系方式。
func RateLimitMessage(interval, wait time.Duration) string {
	return fmt.Sprintf("调用过于频繁：单用户每 %s 只能调用一次，请在 %s 后重试。如需更高调用频率，请联系 %s。",
		humanSeconds(interval), humanWait(wait), RateLimitContact)
}

// RateLimitLabel 返回主页展示的限流文案，如“每个用户每 5 秒 1 次”。
func RateLimitLabel(interval time.Duration) string {
	if interval <= 0 {
		return ""
	}
	return "每个用户每 " + humanSeconds(interval) + " 1 次"
}

// humanSeconds 把间隔格式化为“5 秒”这类文案。
func humanSeconds(d time.Duration) string {
	if d%time.Second == 0 {
		return fmt.Sprintf("%d 秒", int64(d/time.Second))
	}
	return d.String()
}

// humanWait 把等待时长向上取整到秒，避免提示“0 秒”。
func humanWait(d time.Duration) string {
	secs := int64((d + time.Second - 1) / time.Second)
	if secs < 1 {
		secs = 1
	}
	return fmt.Sprintf("%d 秒", secs)
}
