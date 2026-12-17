package usage

import (
	"path/filepath"
	"strings"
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

func TestSummaryAggregatesAllUsers(t *testing.T) {
	s := openTestStore(t)
	s.Record("alice@baidu.com", "ping", "apikey")
	s.Record("alice", "ping", "oauth")
	s.Record("alice", "account-risk-query", "apikey")
	s.Record("bob", "ping", "apikey")
	s.Flush()

	now := time.Now()
	sum, err := s.Summary(t.Context(), 7, now)
	if err != nil {
		t.Fatalf("summary: %v", err)
	}
	if len(sum.Users) != 2 {
		t.Fatalf("users = %d, want 2（全部用户按累计降序）", len(sum.Users))
	}
	alice := sum.Users[0]
	if alice.Today != 3 || alice.Total != 3 || alice.Last7 != 3 {
		t.Fatalf("alice = %+v", alice)
	}
	// 输出半匿名化：保留前两位，不出现完整用户名。
	if alice.User == "alice" || alice.User[:2] != "al" {
		t.Fatalf("alice user = %q, want masked", alice.User)
	}
	if MaskUser("alice") != alice.User {
		t.Fatalf("mask mismatch: %q vs %q", MaskUser("alice"), alice.User)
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
	if len(sum.Top) != 2 || sum.Top[0].Method != "apikey" || sum.Top[0].User != MaskUser("alice") || sum.Top[0].Count != 2 || sum.Top[1].Method != "oauth" || sum.Top[1].Count != 1 {
		t.Fatalf("top = %+v", sum.Top)
	}
	// 全部用户都进入合计（alice 3 + bob 1）。
	if sum.Overall.Today != 4 || sum.Overall.Total != 4 {
		t.Fatalf("overall = %+v", sum.Overall)
	}
	points := sum.Daily[MaskUser("alice")]
	if len(points) != 7 {
		t.Fatalf("daily points = %d, want 7", len(points))
	}
	if points[len(points)-1].Day != now.Format(dayLayout) || points[len(points)-1].Count != 3 {
		t.Fatalf("daily last point = %+v", points[len(points)-1])
	}
}

func TestMaskUserIsStableAndHidesAccount(t *testing.T) {
	a := MaskUser("qianyicheng")
	if a == "qianyicheng" || !strings.HasPrefix(a, "qi***") || a != MaskUser("qianyicheng") {
		t.Fatalf("mask = %q", a)
	}
	if MaskUser("huangzheng01") == a {
		t.Fatal("不同用户不应得到相同结果")
	}
	if MaskUser("") != "" {
		t.Fatal("空用户应返回空串")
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

func TestSummaryWithoutData(t *testing.T) {
	s := openTestStore(t)
	sum, err := s.Summary(t.Context(), 7, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(sum.Users) != 0 || sum.Overall.Total != 0 {
		t.Fatalf("空库应返回空大盘：%+v", sum)
	}
}
