// Package usage 按天聚合 MCP 工具调用次数（用户 × 工具 × 鉴权方式 × 日期），
// 供控制台“调用大盘”展示。只记录用户名、工具名与鉴权方式，不记录查询目标与返回内容。
package usage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"
)

const (
	// defaultDBPath 与 API Key 库相同的约定：相对当前工作目录。
	defaultDBPath = "config/usage.db"
	// flushInterval 为内存计数落库的周期；工具调用本身不等待写库。
	flushInterval = 2 * time.Second
	// eventBuffer 为待聚合事件队列长度，满了直接丢弃，避免拖慢调用。
	eventBuffer = 8192
	// maxPending 为单次落库的最大聚合键数，避免事务过长。
	maxPending = 1000
	// dayLayout 为日期维度，按服务器本地时区切分。
	dayLayout = "2006-01-02"
	// retentionDays 为查询窗口上限（大盘只展示最近 7 天，但保留全量累计）。
	retentionDays = 7
	// maxUsers 为“统计全部用户”模式下最多返回的用户数，按累计次数取前 N。
	maxUsers = 200
)

// Config 是调用统计存储的配置。
type Config struct {
	// Path 为 SQLite 文件路径，为空时使用 config/usage.db。
	Path string
}

// Daily 是一条按天、按鉴权方式聚合的调用记录。
// 鉴权方式区分 API Key / OAuth / Zero Trust / 静态 token，用于大盘展示调用习惯。
type Daily struct {
	Username string    `gorm:"primaryKey;size:128;not null"`
	Tool     string    `gorm:"primaryKey;size:128;not null"`
	Method   string    `gorm:"primaryKey;size:16;not null"`
	Day      string    `gorm:"primaryKey;size:10;not null"`
	Count    int64     `gorm:"not null"`
	LastAt   time.Time `gorm:"not null"`
}

// TableName 固定表名，便于运维直接查看。
func (Daily) TableName() string { return "usage_daily" }

type event struct {
	user   string
	tool   string
	method string
	at     time.Time
}

type aggKey struct {
	user   string
	tool   string
	method string
	day    string
}

type aggValue struct {
	count  int64
	lastAt time.Time
}

// Store 是 SQLite 上的调用统计存储：内存聚合 + 定期批量落库。
type Store struct {
	db     *gorm.DB
	events chan event
	flush  chan chan struct{}
	done   chan struct{}
	mu     sync.RWMutex // 保护 closed，避免 Record 与 Close 竞争关闭的 channel
	closed bool
	once   sync.Once
}

// Open 打开（必要时创建）SQLite 文件并建表，同时启动聚合协程。
func Open(cfg Config) (*Store, error) {
	path := strings.TrimSpace(cfg.Path)
	if path == "" {
		path = defaultDBPath
	}
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return nil, fmt.Errorf("create usage db dir: %w", err)
		}
	}
	dsn := path + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)"
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		return nil, fmt.Errorf("open usage db: %w", err)
	}
	if err := db.AutoMigrate(&Daily{}); err != nil {
		return nil, fmt.Errorf("migrate usage db: %w", err)
	}
	s := &Store{
		db:     db,
		events: make(chan event, eventBuffer),
		flush:  make(chan chan struct{}),
		done:   make(chan struct{}),
	}
	go s.loop()
	return s, nil
}

// Close 停止聚合协程并把剩余计数落库，然后关闭数据库连接。
func (s *Store) Close() error {
	s.once.Do(func() {
		s.mu.Lock()
		s.closed = true
		close(s.events)
		s.mu.Unlock()
		<-s.done
	})
	sqlDB, err := s.db.DB()
	if err != nil {
		return err
	}
	return sqlDB.Close()
}

// Record 记录一次工具调用；队列满或已关闭时安全丢弃。
// method 为鉴权方式（apikey / oauth / zt / static），为空时按 static 处理。
func (s *Store) Record(username, tool, method string) {
	if s == nil {
		return
	}
	user := strings.TrimSpace(strings.SplitN(username, "@", 2)[0])
	tool = strings.TrimSpace(tool)
	method = strings.TrimSpace(method)
	if method == "" {
		method = "static"
	}
	if user == "" || tool == "" {
		return
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return
	}
	select {
	case s.events <- event{user: user, tool: tool, method: method, at: time.Now()}:
	default:
	}
}

// Flush 等待已入队的事件落库，返回后 Summary 能看到最新计数。
func (s *Store) Flush() {
	if s == nil {
		return
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return
	}
	ack := make(chan struct{})
	select {
	case s.flush <- ack:
		<-ack
	case <-time.After(2 * time.Second):
	}
}

func (s *Store) loop() {
	defer close(s.done)
	ticker := time.NewTicker(flushInterval)
	defer ticker.Stop()

	pending := make(map[aggKey]*aggValue)
	flush := func() {
		if len(pending) == 0 {
			return
		}
		batch := pending
		pending = make(map[aggKey]*aggValue)
		_ = s.write(batch)
	}
	add := func(e event) {
		k := aggKey{user: e.user, tool: e.tool, method: e.method, day: e.at.Format(dayLayout)}
		if v, ok := pending[k]; ok {
			v.count++
			if e.at.After(v.lastAt) {
				v.lastAt = e.at
			}
		} else {
			pending[k] = &aggValue{count: 1, lastAt: e.at}
		}
	}
	for {
		select {
		case e, ok := <-s.events:
			if !ok {
				flush()
				return
			}
			add(e)
			if len(pending) >= maxPending {
				flush()
			}
		case ack := <-s.flush:
			// 先把队列里已入队的事件全部取走，保证 Flush 返回后查询能看到它们。
			for {
				select {
				case e, ok := <-s.events:
					if !ok {
						flush()
						close(ack)
						return
					}
					add(e)
					continue
				default:
				}
				break
			}
			flush()
			close(ack)
		case <-ticker.C:
			flush()
		}
	}
}

func (s *Store) write(batch map[aggKey]*aggValue) error {
	return s.db.Transaction(func(tx *gorm.DB) error {
		for k, v := range batch {
			row := Daily{Username: k.user, Tool: k.tool, Method: k.method, Day: k.day, Count: v.count, LastAt: v.lastAt}
			err := tx.Clauses(clause.OnConflict{
				Columns: []clause.Column{{Name: "username"}, {Name: "tool"}, {Name: "method"}, {Name: "day"}},
				DoUpdates: clause.Assignments(map[string]any{
					"count":   gorm.Expr("count + ?", v.count),
					"last_at": v.lastAt,
				}),
			}).Create(&row).Error
			if err != nil {
				return err
			}
		}
		return nil
	})
}

// MaskUser 返回半匿名化的用户名：保留前 2 个字符，其余用稳定哈希后缀代替。
// 同一个用户名总是得到同一个结果，既能区分用户，又不在大盘上直接暴露账号。
func MaskUser(user string) string {
	user = strings.TrimSpace(user)
	if user == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(user))
	suffix := hex.EncodeToString(sum[:])[:4]
	prefix := []rune(user)
	if len(prefix) > 2 {
		prefix = prefix[:2]
	} else {
		prefix = prefix[:1]
	}
	return string(prefix) + "***" + suffix
}

// ToolStat 是某个工具在统计窗口内的调用次数。
type ToolStat struct {
	Tool  string `json:"tool"`
	Count int64  `json:"count"`
}

// UserStat 是单个用户的调用概况。
type UserStat struct {
	User    string       `json:"user"`
	Today   int64        `json:"today"`
	Last7   int64        `json:"last7"`
	Total   int64        `json:"total"`
	LastAt  string       `json:"last_at,omitempty"`
	Tools   []ToolStat   `json:"tools"`
	Methods []MethodStat `json:"methods"`
}

// MethodStat 是某种鉴权方式的调用次数。
type MethodStat struct {
	Method string `json:"method"`
	Count  int64  `json:"count"`
}

// TopMethodUser 是某种鉴权方式下调用次数最多的用户。
type TopMethodUser struct {
	Method string `json:"method"`
	User   string `json:"user"`
	Count  int64  `json:"count"`
}

// DailyPoint 是某一天该用户的调用次数（最近 7 天，无调用为 0）。
type DailyPoint struct {
	Day   string `json:"day"`
	Count int64  `json:"count"`
}

// Overall 是所有统计用户的合计。
type Overall struct {
	Today int64 `json:"today"`
	Last7 int64 `json:"last7"`
	Total int64 `json:"total"`
}

// Summary 是控制台大盘的完整数据。
type Summary struct {
	Users       []UserStat              `json:"users"`
	Daily       map[string][]DailyPoint `json:"daily"`
	Overall     Overall                 `json:"overall"`
	Top         []TopMethodUser         `json:"top"` // 按 apikey / oauth / zt / static 各取调用最多的用户
	GeneratedAt string                  `json:"generated_at"`
}

// 鉴权方式标识，与 handler.Auth.UserMethod 返回值一致。
var methodOrder = []string{"apikey", "oauth", "zt", "static"}

// Summary 汇总全部调用用户的调用情况；days 为大盘展示窗口（1..retentionDays），默认 7。
// 输出中的用户名已半匿名化（见 MaskUser），按累计次数降序、最多 maxUsers 个。
func (s *Store) Summary(ctx context.Context, days int, now time.Time) (Summary, error) {
	if days <= 0 || days > retentionDays {
		days = retentionDays
	}
	today := now.Format(dayLayout)
	windowStart := now.AddDate(0, 0, -(days - 1)).Format(dayLayout)

	var rows []Daily
	if err := s.db.WithContext(ctx).Find(&rows).Error; err != nil {
		return Summary{}, err
	}

	order := make([]string, 0, len(rows))
	index := make(map[string]*UserStat, len(rows))
	perUserTools := make(map[string]map[string]int64, len(rows))
	perUserDay := make(map[string]map[string]int64, len(rows))
	perUserMethod := make(map[string]map[string]int64, len(rows))
	perUserLast := make(map[string]time.Time, len(rows))
	addUser := func(u string) *UserStat {
		order = append(order, u)
		st := &UserStat{User: u, Tools: []ToolStat{}}
		index[u] = st
		perUserTools[u] = make(map[string]int64)
		perUserDay[u] = make(map[string]int64)
		perUserMethod[u] = make(map[string]int64)
		perUserLast[u] = time.Time{}
		return st
	}
	stats := make([]UserStat, 0, len(order))

	var overall Overall
	for _, r := range rows {
		u, ok := index[r.Username]
		if !ok {
			u = addUser(r.Username)
		}
		if r.Day == today {
			u.Today += r.Count
			overall.Today += r.Count
		}
		if r.Day >= windowStart && r.Day <= today {
			u.Last7 += r.Count
			overall.Last7 += r.Count
		}
		u.Total += r.Count
		overall.Total += r.Count
		perUserTools[r.Username][r.Tool] += r.Count
		perUserDay[r.Username][r.Day] += r.Count
		perUserMethod[r.Username][r.Method] += r.Count
		if r.LastAt.After(perUserLast[r.Username]) {
			perUserLast[r.Username] = r.LastAt
		}
	}

	// 按累计次数降序，避免列表过长时把活跃用户挤掉。
	sort.Slice(order, func(i, j int) bool {
		if index[order[i]].Total != index[order[j]].Total {
			return index[order[i]].Total > index[order[j]].Total
		}
		return order[i] < order[j]
	})
	if len(order) > maxUsers {
		order = order[:maxUsers]
	}

	// 输出用户名统一半匿名化；masked 同时作为 daily 的键。
	masked := make(map[string]string, len(order))
	used := make(map[string]struct{}, len(order))
	for _, u := range order {
		m := MaskUser(u)
		for {
			if _, clash := used[m]; !clash {
				break
			}
			sum := sha256.Sum256([]byte(u + m))
			m = m + hex.EncodeToString(sum[:])[:1]
		}
		used[m] = struct{}{}
		masked[u] = m
	}

	for _, u := range order {
		st := index[u]
		tools := make([]ToolStat, 0, len(perUserTools[u]))
		for tool, cnt := range perUserTools[u] {
			tools = append(tools, ToolStat{Tool: tool, Count: cnt})
		}
		sort.Slice(tools, func(i, j int) bool {
			if tools[i].Count != tools[j].Count {
				return tools[i].Count > tools[j].Count
			}
			return tools[i].Tool < tools[j].Tool
		})
		st.Tools = tools
		if last := perUserLast[u]; !last.IsZero() {
			st.LastAt = last.Format("2006-01-02 15:04")
		}
		st.Methods = []MethodStat{}
		for _, method := range methodOrder {
			if cnt := perUserMethod[u][method]; cnt > 0 {
				st.Methods = append(st.Methods, MethodStat{Method: method, Count: cnt})
			}
		}
		st.User = masked[u]
		stats = append(stats, *st)
	}

	daily := make(map[string][]DailyPoint, len(order))
	for _, u := range order {
		points := make([]DailyPoint, 0, days)
		for i := days - 1; i >= 0; i-- {
			day := now.AddDate(0, 0, -i).Format(dayLayout)
			points = append(points, DailyPoint{Day: day, Count: perUserDay[u][day]})
		}
		daily[masked[u]] = points
	}

	// 每种鉴权方式下调用次数最多的用户。
	top := make([]TopMethodUser, 0, len(methodOrder))
	for _, method := range methodOrder {
		best := TopMethodUser{Method: method}
		for _, u := range order {
			if cnt := perUserMethod[u][method]; cnt > best.Count {
				best = TopMethodUser{Method: method, User: u, Count: cnt}
			}
		}
		if best.User != "" {
			best.User = masked[best.User]
			top = append(top, best)
		}
	}

	return Summary{
		Users:       stats,
		Daily:       daily,
		Overall:     overall,
		Top:         top,
		GeneratedAt: now.Format("2006-01-02 15:04"),
	}, nil
}
