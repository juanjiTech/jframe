package usage

import (
	"path/filepath"
	"testing"
	"time"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(Config{Path: filepath.Join(t.TempDir(), "usage.db")})
	if err != nil {
		t.Fatalf("open usage store: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestSummaryAggregatesByUserAndTool(t *testing.T) {
	s := openTestStore(t)
	s.Record("alice@baidu.com", "ping", "apikey")
	s.Record("alice", "ping", "oauth")
	s.Record("alice", "account-risk-query", "apikey")
	s.Record("bob", "ping", "apikey")
	s.Flush()

	now := time.Now()
	sum, err := s.Summary(t.Context(), []string{"alice", "carol"}, 7, now)
	if err != nil {
		t.Fatalf("summary: %v", err)
	}
	if len(sum.Users) != 2 {
		t.Fatalf("users = %d, want 2（配置顺序、无调用也返回）", len(sum.Users))
	}
	alice := sum.Users[0]
	if alice.User != "alice" || alice.Today != 3 || alice.Total != 3 || alice.Last7 != 3 {
		t.Fatalf("alice = %+v", alice)
	}
	if len(alice.Tools) != 2 || alice.Tools[0].Tool != "ping" || alice.Tools[0].Count != 2 {
		t.Fatalf("alice tools = %+v", alice.Tools)
	}
	if alice.LastAt == "" {
		t.Error("alice 缺少最近调用时间")
	}
	// 鉴权方式拆分：API Key 2 次、OAuth 1 次。
	if len(alice.Methods) != 2 || alice.Methods[0].Method != "apikey" || alice.Methods[0].Count != 2 || alice.Methods[1].Method != "oauth" || alice.Methods[1].Count != 1 {
		t.Fatalf("alice methods = %+v", alice.Methods)
	}
	// 各鉴权方式调用最多的用户。
	if len(sum.Top) != 2 || sum.Top[0].Method != "apikey" || sum.Top[0].User != "alice" || sum.Top[0].Count != 2 || sum.Top[1].Method != "oauth" || sum.Top[1].Count != 1 {
		t.Fatalf("top = %+v", sum.Top)
	}
	carol := sum.Users[1]
	if carol.User != "carol" || carol.Today != 0 || carol.Total != 0 {
		t.Fatalf("carol = %+v", carol)
	}
	// 未列出的用户（bob）不进入合计。
	if sum.Overall.Today != 3 || sum.Overall.Total != 3 {
		t.Fatalf("overall = %+v", sum.Overall)
	}
	points := sum.Daily["alice"]
	if len(points) != 7 {
		t.Fatalf("daily points = %d, want 7", len(points))
	}
	if points[len(points)-1].Day != now.Format(dayLayout) || points[len(points)-1].Count != 3 {
		t.Fatalf("daily last point = %+v", points[len(points)-1])
	}
}

func TestRecordIsSafeAfterClose(t *testing.T) {
	s := openTestStore(t)
	if err := s.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	s.Record("alice", "ping", "apikey") // 关闭后静默丢弃，不 panic
	s.Flush()
	if err := s.Close(); err != nil { // 幂等
		t.Fatalf("second close: %v", err)
	}
}

func TestSummaryWithoutUsers(t *testing.T) {
	s := openTestStore(t)
	sum, err := s.Summary(t.Context(), nil, 7, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(sum.Users) != 0 || sum.Overall.Total != 0 {
		t.Fatalf("空用户列表应返回空大盘：%+v", sum)
	}
}
