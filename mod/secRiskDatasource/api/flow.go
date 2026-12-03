package api

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

// 流程控制：限制同时发往上游数据源的请求数，超出的请求排队等待，而不是一股脑打给风控服务。
//
//   - 每个数据源（api.<id>，以及不在数据管理中的 sixin_danger_user）有自己的并发上限，全部数据源合计受全局上限约束；
//   - 名额按“调用”轮转分配：一次 MCP 工具调用是一个作用域（WithFlowScope），同一次调用内的请求在自己的队列里先到先得，
//     多个调用之间依次轮转，一次调用发出再多请求也不会挤占其他调用；
//   - 排队时长受 queueTimeout 与 ctx 约束，超时的请求不发给上游，直接返回 ErrQueueTimeout 并计入 query_errors。
//
// 入口在 doRequest：所有出站请求都先经过这里的闸门。

// ErrQueueTimeout 表示请求排队等待并发名额超时，没有发给上游。
var ErrQueueTimeout = errors.New("datasource api queue timeout")

// FlowConfig 为流程控制配置，来自模块配置 secRiskDatasource.flow。
type FlowConfig struct {
	// MaxConcurrency 为全部数据源合计的最大并发请求数，默认 64。
	MaxConcurrency int
	// PerDatasource 为单个数据源的默认最大并发请求数，默认 8。
	PerDatasource int
	// Datasources 按数据源名覆盖并发上限（数据管理中的 ID，或 sixin_danger_user）。
	Datasources map[string]int
	// QueueTimeout 为请求排队的最长时间，默认 30s。
	QueueTimeout time.Duration
}

const (
	defaultFlowGlobal   = 64
	defaultFlowLane     = 8
	defaultQueueTimeout = 30 * time.Second
	globalLaneLabel     = "all datasources"
)

func (c FlowConfig) withDefaults() FlowConfig {
	if c.MaxConcurrency <= 0 {
		c.MaxConcurrency = defaultFlowGlobal
	}
	if c.PerDatasource <= 0 {
		c.PerDatasource = defaultFlowLane
	}
	if c.QueueTimeout <= 0 {
		c.QueueTimeout = defaultQueueTimeout
	}
	return c
}

// 作用域：同一次调用内的请求共用一个。

// flowScope 是流控的作用域标识，按指针区分。必须带一个字段：空结构体的所有实例地址相同（runtime.zerobase），
// 不能作为 map 键。
type flowScope struct{ _ byte }

type flowScopeKey struct{}

var sharedScope = &flowScope{} // 未设置作用域的 ctx（如启动预热）共用

// WithFlowScope 返回带新流控作用域的 ctx：之后在其中发出的全部请求作为同一个调用参与名额轮转。
func WithFlowScope(ctx context.Context) context.Context {
	return context.WithValue(ctx, flowScopeKey{}, &flowScope{})
}

func scopeOf(ctx context.Context) *flowScope {
	if s, ok := ctx.Value(flowScopeKey{}).(*flowScope); ok && s != nil {
		return s
	}
	return sharedScope
}

// fairSem 是按作用域轮转的计数信号量：名额空出时依次分给排队中的各个作用域，同一作用域内先到先得。
// 一次调用发出再多请求，也只是在自己的队列里排，不会挤占其他调用。
type fairSem struct {
	mu       sync.Mutex
	limit    int
	inflight int
	waiting  int
	queues   map[*flowScope][]*waiter
	ring     []*flowScope // 有排队请求的作用域，按首次排队顺序轮转
	next     int
}

type waiter struct {
	ch      chan struct{}
	granted bool
}

func newFairSem(limit int) *fairSem {
	return &fairSem{limit: limit, queues: map[*flowScope][]*waiter{}}
}

// acquire 占用一个名额，返回本次是否经过排队；ctx 结束时放弃排队并返回错误。
func (s *fairSem) acquire(ctx context.Context, owner *flowScope) (bool, error) {
	s.mu.Lock()
	if s.inflight < s.limit && len(s.ring) == 0 {
		s.inflight++
		s.mu.Unlock()
		return false, nil
	}
	w := &waiter{ch: make(chan struct{})}
	q := s.queues[owner]
	if len(q) == 0 {
		s.ring = append(s.ring, owner)
	}
	s.queues[owner] = append(q, w)
	s.waiting++
	s.mu.Unlock()

	select {
	case <-w.ch:
		return true, nil
	case <-ctx.Done():
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if w.granted {
		// 名额已经转给了这个请求，转交下一个。
		s.releaseLocked()
		return true, ctx.Err()
	}
	q = s.queues[owner]
	for i, x := range q {
		if x == w {
			q = append(q[:i], q[i+1:]...)
			break
		}
	}
	s.waiting--
	if len(q) > 0 {
		s.queues[owner] = q
		return true, ctx.Err()
	}
	delete(s.queues, owner)
	for i, o := range s.ring {
		if o == owner {
			s.removeRing(i)
			break
		}
	}
	return true, ctx.Err()
}

func (s *fairSem) release() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.releaseLocked()
}

// releaseLocked 把名额交给轮到的调用作用域的队首请求；没有排队时归还名额。
func (s *fairSem) releaseLocked() {
	if len(s.ring) == 0 {
		s.inflight--
		return
	}
	if s.next >= len(s.ring) {
		s.next = 0
	}
	owner := s.ring[s.next]
	q := s.queues[owner]
	w := q[0]
	if len(q) == 1 {
		delete(s.queues, owner)
		s.removeRing(s.next)
	} else {
		s.queues[owner] = q[1:]
		s.next++
	}
	s.waiting--
	w.granted = true
	close(w.ch)
}

func (s *fairSem) removeRing(i int) {
	s.ring = append(s.ring[:i], s.ring[i+1:]...)
	if i < s.next {
		s.next--
	}
}

func (s *fairSem) counts() (inflight, waiting int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inflight, s.waiting
}

// 闸门：数据源名额 + 全局名额。

// lane 是一个数据源（或全局）的并发名额与统计。
type lane struct {
	label string // 日志与错误中的名称，如 "api.risk_passid_tags"
	sem   *fairSem

	requests   atomic.Int64 // 已获得名额的请求数
	queued     atomic.Int64 // 其中经过排队的请求数
	queueWaitN atomic.Int64 // 排队等待的总时长（纳秒）
}

func newLane(label string, limit int) *lane {
	return &lane{label: label, sem: newFairSem(limit)}
}

// flowGate 是数据源出站请求的流控闸门：先占数据源名额，再占全局名额。
type flowGate struct {
	cfg    FlowConfig
	global *lane
	mu     sync.Mutex
	lanes  map[string]*lane
}

func newFlowGate(cfg FlowConfig) *flowGate {
	cfg = cfg.withDefaults()
	return &flowGate{cfg: cfg, global: newLane(globalLaneLabel, cfg.MaxConcurrency), lanes: map[string]*lane{}}
}

// laneOf 返回发往 name 的请求使用的名额；首次使用时按配置创建。
func (f *flowGate) laneOf(name string) *lane {
	f.mu.Lock()
	defer f.mu.Unlock()
	if l, ok := f.lanes[name]; ok {
		return l
	}
	limit := f.cfg.PerDatasource
	if n, ok := f.cfg.Datasources[name]; ok && n > 0 {
		limit = n
	}
	l := newLane("api."+name, limit)
	f.lanes[name] = l
	return l
}

// acquire 为发往 name 的请求占用数据源名额与全局名额，返回释放函数、是否经过排队与排队时长。
func (f *flowGate) acquire(ctx context.Context, name string) (release func(), queued bool, waited time.Duration, err error) {
	ctx, cancel := context.WithTimeout(ctx, f.cfg.QueueTimeout)
	defer cancel()
	owner := scopeOf(ctx)
	l := f.laneOf(name)
	begin := time.Now()

	q1, err := l.sem.acquire(ctx, owner)
	if err != nil {
		return nil, false, 0, queueError(ctx, l, begin)
	}
	q2, err := f.global.sem.acquire(ctx, owner)
	if err != nil {
		l.sem.release()
		return nil, false, 0, queueError(ctx, f.global, begin)
	}
	waited = time.Since(begin)
	l.requests.Add(1)
	f.global.requests.Add(1)
	if q1 {
		l.queued.Add(1)
		l.queueWaitN.Add(int64(waited))
	}
	if q2 {
		f.global.queued.Add(1)
		f.global.queueWaitN.Add(int64(waited))
	}
	return func() { f.global.sem.release(); l.sem.release() }, q1 || q2, waited, nil
}

// queueError 把排队失败转换成带现场信息的错误：排队超时为 ErrQueueTimeout，其它情况为调用方取消了 ctx。
func queueError(ctx context.Context, l *lane, begin time.Time) error {
	inflight, waiting := l.sem.counts()
	waited := time.Since(begin).Round(time.Millisecond)
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("%w: %s waited %s for a slot (limit %d, in-flight %d, waiting %d)",
			ErrQueueTimeout, l.label, waited, l.sem.limit, inflight, waiting)
	}
	return fmt.Errorf("datasource api queue cancelled: %s after %s (limit %d, in-flight %d, waiting %d): %w",
		l.label, waited, l.sem.limit, inflight, waiting, ctx.Err())
}

// LaneStatus 是一个数据源（或全局）的流控状态与累计统计。
type LaneStatus struct {
	Limit       int   `json:"limit"`         // 并发上限
	InFlight    int   `json:"in_flight"`     // 正在占用名额的请求数
	Waiting     int   `json:"waiting"`       // 排队中的请求数
	Requests    int64 `json:"requests"`      // 已获得名额的请求数
	Queued      int64 `json:"queued"`        // 其中经过排队的请求数
	QueueWaitMs int64 `json:"queue_wait_ms"` // 经过排队的请求的等待总时长（毫秒）
}

// FlowStatus 是流程控制的配置与状态，用于 /ai/mcp/status。
type FlowStatus struct {
	MaxConcurrency int                   `json:"max_concurrency"`
	PerDatasource  int                   `json:"per_datasource"`
	QueueTimeoutMs int64                 `json:"queue_timeout_ms"`
	Global         LaneStatus            `json:"global"`
	Datasources    map[string]LaneStatus `json:"datasources"` // 只包含进程启动后用过的数据源
}

func (l *lane) status() LaneStatus {
	inflight, waiting := l.sem.counts()
	return LaneStatus{
		Limit: l.sem.limit, InFlight: inflight, Waiting: waiting,
		Requests: l.requests.Load(), Queued: l.queued.Load(), QueueWaitMs: l.queueWaitN.Load() / int64(time.Millisecond),
	}
}

func (f *flowGate) status() FlowStatus {
	f.mu.Lock()
	out := FlowStatus{
		MaxConcurrency: f.cfg.MaxConcurrency, PerDatasource: f.cfg.PerDatasource,
		QueueTimeoutMs: f.cfg.QueueTimeout.Milliseconds(),
		Global:         f.global.status(),
		Datasources:    make(map[string]LaneStatus, len(f.lanes)),
	}
	for name, l := range f.lanes {
		out.Datasources[name] = l.status()
	}
	f.mu.Unlock()
	return out
}
