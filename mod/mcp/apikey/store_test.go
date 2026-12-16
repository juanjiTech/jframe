package apikey

import (
	"context"
	"path/filepath"
	"testing"
)

func openTestStore(t *testing.T, max int) *Store {
	t.Helper()
	s, err := Open(Config{Path: filepath.Join(t.TempDir(), "keys.db"), MaxPerUser: max})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestCreateVerifyRevoke(t *testing.T) {
	s := openTestStore(t, 3)
	ctx := context.Background()

	key, rec, err := s.Create(ctx, "alice", "laptop")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if len(key) <= len(KeyPrefix) || rec.Prefix == key {
		t.Fatalf("key %q / prefix %q 不符合预期", key, rec.Prefix)
	}
	if rec.Hash == key || rec.Hash == "" {
		t.Fatalf("明文不应入库: %+v", rec)
	}

	if user, ok := s.Verify(ctx, key); !ok || user != "alice" {
		t.Fatalf("verify = %q, %v", user, ok)
	}
	if _, ok := s.Verify(ctx, "sk-not-a-real-key"); ok {
		t.Fatal("随机 key 不应通过")
	}
	// 撤销后缓存立即失效。
	if done, err := s.Revoke(ctx, "alice", rec.ID); err != nil || !done {
		t.Fatalf("revoke = %v, %v", done, err)
	}
	if _, ok := s.Verify(ctx, key); ok {
		t.Fatal("撤销后不应通过")
	}
	// 别人的 key 不能撤销。
	_, other, err := s.Create(ctx, "bob", "")
	if err != nil {
		t.Fatalf("create bob: %v", err)
	}
	if done, err := s.Revoke(ctx, "alice", other.ID); err != nil || done {
		t.Fatalf("跨用户撤销 = %v, %v", done, err)
	}
}

func TestCreateLimit(t *testing.T) {
	s := openTestStore(t, 2)
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		if _, _, err := s.Create(ctx, "alice", ""); err != nil {
			t.Fatalf("create %d: %v", i, err)
		}
	}
	if _, _, err := s.Create(ctx, "alice", ""); err != ErrTooManyKeys {
		t.Fatalf("第三个 key 应被拒绝，得到 %v", err)
	}
	// 其他用户不受影响。
	if _, _, err := s.Create(ctx, "bob", ""); err != nil {
		t.Fatalf("create bob: %v", err)
	}
}

func TestListOnlyOwnActiveKeys(t *testing.T) {
	s := openTestStore(t, 5)
	ctx := context.Background()
	_, a1, _ := s.Create(ctx, "alice", "one")
	_, _, _ = s.Create(ctx, "bob", "bob-key")
	_, a3, _ := s.Create(ctx, "alice", "two")
	if _, err := s.Revoke(ctx, "alice", a3.ID); err != nil {
		t.Fatal(err)
	}
	recs, err := s.List(ctx, "alice")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(recs) != 1 || recs[0].ID != a1.ID {
		t.Fatalf("list = %+v", recs)
	}
}
