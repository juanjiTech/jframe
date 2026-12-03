package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"
)

// waitCounts 轮询直到信号量的在途/排队数达到期望值。
func waitCounts(t *testing.T, s *fairSem, inflight, waiting int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		gotIn, gotWait := s.counts()
		if gotIn == inflight && gotWait == waiting {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("sem counts = (%d, %d), want (%d, %d)", gotIn, gotWait, inflight, waiting)
		}
		time.Sleep(time.Millisecond)
	}
}

// 名额按作用域轮转：A 的队首被放行后，下一个名额给 B，再回到 A。
func TestFairSemRoundRobinBetweenScopes(t *testing.T) {
	s := newFairSem(1)
	a, b := &flowScope{}, &flowScope{}
	if a == b {
		t.Fatal("distinct scopes share an address")
	}

	queued, err := s.acquire(context.Background(), a)
	if err != nil || queued {
		t.Fatalf("first acquire: queued=%v err=%v", queued, err)
	}

	// 依次排队 a2、a3、b1，保证 B 是后到者：没有轮转的话 B 要等 A 的两个请求都完成。
	granted := make(chan string, 3)
	for i, acq := range []struct {
		owner *flowScope
		label string
	}{{a, "a2"}, {a, "a3"}, {b, "b1"}} {
		go func() {
			if _, err := s.acquire(context.Background(), acq.owner); err != nil {
				t.Errorf("%s acquire: %v", acq.label, err)
				return
			}
			granted <- acq.label
		}()
		waitCounts(t, s, 1, i+1)
	}

	for i, want := range []string{"a2", "b1", "a3"} {
		s.release()
		select {
		case got := <-granted:
			if got != want {
				t.Fatalf("grant #%d = %s, want %s", i+1, got, want)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("grant #%d (%s) not delivered", i+1, want)
		}
	}
	s.release()
	waitCounts(t, s, 0, 0)
}

// 排队中 ctx 结束：放弃排队，不占名额，也不影响后续请求。
func TestFairSemCancelWhileQueued(t *testing.T) {
	s := newFairSem(1)
	a, b := &flowScope{}, &flowScope{}
	_, _ = s.acquire(context.Background(), a)

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, err := s.acquire(ctx, b)
		errCh <- err
	}()
	waitCounts(t, s, 1, 1)
	cancel()
	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("queued acquire did not return after cancel")
	}
	waitCounts(t, s, 1, 0)

	s.release()
	waitCounts(t, s, 0, 0)
	// A 的队列已清空：新的请求走快速路径。
	if queued, err := s.acquire(context.Background(), b); err != nil || queued {
		t.Fatalf("acquire after drain: queued=%v err=%v", queued, err)
	}
}

// 多个作用域并发抢名额时，在途数从不超过上限，且全部请求最终都能拿到名额。
func TestFairSemNeverExceedsLimit(t *testing.T) {
	const limit, scopes, perScope = 3, 6, 10
	s := newFairSem(limit)
	var peak atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < scopes; i++ {
		owner := &flowScope{}
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < perScope; j++ {
				if _, err := s.acquire(context.Background(), owner); err != nil {
					t.Errorf("acquire: %v", err)
					return
				}
				inflight, _ := s.counts()
				for {
					old := peak.Load()
					if int32(inflight) <= old || peak.CompareAndSwap(old, int32(inflight)) {
						break
					}
				}
				time.Sleep(time.Millisecond)
				s.release()
			}
		}()
	}
	wg.Wait()
	if peak.Load() > limit {
		t.Fatalf("peak in-flight %d > limit %d", peak.Load(), limit)
	}
	waitCounts(t, s, 0, 0)
}

func TestFlowGateDefaults(t *testing.T) {
	f := newFlowGate(FlowConfig{})
	st := f.status()
	if st.MaxConcurrency != defaultFlowGlobal || st.PerDatasource != defaultFlowLane || st.QueueTimeoutMs != defaultQueueTimeout.Milliseconds() {
		t.Fatalf("defaults not applied: %+v", st)
	}
	if f.cfg.QueueTimeout != defaultQueueTimeout {
		t.Fatalf("queue timeout = %s", f.cfg.QueueTimeout)
	}
}

func TestFlowGateLaneOverrides(t *testing.T) {
	f := newFlowGate(FlowConfig{PerDatasource: 5, Datasources: map[string]int{"haotianjing": 2, "bad": 0}})
	if got := f.laneOf("haotianjing").sem.limit; got != 2 {
		t.Fatalf("override limit = %d, want 2", got)
	}
	if got := f.laneOf("bad").sem.limit; got != 5 {
		t.Fatalf("non-positive override limit = %d, want default 5", got)
	}
	if got := f.laneOf("other").sem.limit; got != 5 {
		t.Fatalf("default limit = %d, want 5", got)
	}
	if f.laneOf("other") != f.laneOf("other") {
		t.Fatal("laneOf returned different lanes for the same name")
	}
}

// 数据源名额：超出 perDatasource 的请求在 queueTimeout 内拿不到名额时返回 ErrQueueTimeout，且不计数。
func TestFlowGateLaneQueueTimeout(t *testing.T) {
	f := newFlowGate(FlowConfig{PerDatasource: 1, QueueTimeout: 50 * time.Millisecond})
	rel1, _, _, err := f.acquire(context.Background(), "ds_a")
	if err != nil {
		t.Fatal(err)
	}
	_, _, _, err = f.acquire(context.Background(), "ds_a")
	if !errors.Is(err, ErrQueueTimeout) {
		t.Fatalf("err = %v, want ErrQueueTimeout", err)
	}
	for _, want := range []string{"api.ds_a", "limit 1", "in-flight 1", "waiting 0"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q lacks %q", err, want)
		}
	}
	st := f.status()
	if st.Datasources["ds_a"].Requests != 1 || st.Datasources["ds_a"].Queued != 0 {
		t.Fatalf("timed-out request was counted: %+v", st.Datasources["ds_a"])
	}
	rel1()
	if st = f.status(); st.Datasources["ds_a"].InFlight != 0 {
		t.Fatalf("slot not released: %+v", st.Datasources["ds_a"])
	}
}

// 全局名额：数据源自己的限额未满，但合计超过 maxConcurrency 时同样排队，错误里标注 all datasources。
func TestFlowGateGlobalLimit(t *testing.T) {
	f := newFlowGate(FlowConfig{MaxConcurrency: 2, PerDatasource: 4, QueueTimeout: 50 * time.Millisecond})
	var rels []func()
	for _, name := range []string{"ds_a", "ds_b"} {
		rel, _, _, err := f.acquire(context.Background(), name)
		if err != nil {
			t.Fatal(err)
		}
		rels = append(rels, rel)
	}
	// ds_b 的限额（4）未满，但全局 2 个名额已被 ds_a、ds_b 各占一个。
	_, _, _, err := f.acquire(context.Background(), "ds_b")
	if !errors.Is(err, ErrQueueTimeout) || !strings.Contains(err.Error(), globalLaneLabel) {
		t.Fatalf("err = %v, want ErrQueueTimeout mentioning %q", err, globalLaneLabel)
	}
	if inflight, waiting := f.laneOf("ds_b").sem.counts(); inflight != 1 || waiting != 0 {
		t.Fatalf("ds_b lane leaked a slot: inflight=%d waiting=%d", inflight, waiting)
	}
	for _, rel := range rels {
		rel()
	}
	st := f.status()
	if st.Global.InFlight != 0 || st.Global.Requests != 2 {
		t.Fatalf("global status = %+v", st.Global)
	}
}

// 零值 ctx（无作用域）与带作用域的 ctx 可以共用闸门；调用方的 ctx 结束时排队请求以 Canceled 返回。
func TestFlowGateCancelReportsCancelled(t *testing.T) {
	f := newFlowGate(FlowConfig{PerDatasource: 1, QueueTimeout: time.Second})
	rel, _, _, _ := f.acquire(context.Background(), "ds_a")
	ctx, cancel := context.WithCancel(WithFlowScope(context.Background()))
	errCh := make(chan error, 1)
	go func() {
		_, _, _, err := f.acquire(ctx, "ds_a")
		errCh <- err
	}()
	waitCounts(t, f.laneOf("ds_a").sem, 1, 1)
	cancel()
	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) || errors.Is(err, ErrQueueTimeout) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("queued acquire did not return after cancel")
	}
	rel()
}

// 通过 doRequest 的完整路径：上游同时收到的请求数不超过 perDatasource，全部请求成功，统计中记录了排队。
func TestDoRequestRespectsFlowLimit(t *testing.T) {
	var cur, peak atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := cur.Add(1)
		for {
			old := peak.Load()
			if n <= old || peak.CompareAndSwap(old, n) {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
		cur.Add(-1)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	log := zap.NewNop().Sugar()
	f := newFlowGate(FlowConfig{PerDatasource: 2, Datasources: map[string]int{"ds_a": 2}})
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := doRequest(context.Background(), f, srv.Client(), log, "ds_a", http.MethodGet, srv.URL+"/x", nil, nil); err != nil {
				t.Errorf("doRequest: %v", err)
			}
		}()
	}
	wg.Wait()
	if peak.Load() > 2 {
		t.Fatalf("upstream saw %d concurrent requests, limit 2", peak.Load())
	}
	st := f.status().Datasources["ds_a"]
	if st.Requests != 6 || st.Queued == 0 || st.QueueWaitMs == 0 || st.InFlight != 0 || st.Waiting != 0 {
		t.Fatalf("lane status = %+v", st)
	}
}

// 排队超时的请求不会发给上游，错误可被 errors.Is 识别。
func TestDoRequestQueueTimeoutDoesNotReachUpstream(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		time.Sleep(150 * time.Millisecond)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	log := zap.NewNop().Sugar()
	f := newFlowGate(FlowConfig{PerDatasource: 1, QueueTimeout: 30 * time.Millisecond})
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	errCh := make(chan error, 2)
	go func() {
		_, err := doRequest(ctx, f, srv.Client(), log, "slow", http.MethodGet, srv.URL, nil, nil)
		errCh <- err
	}()
	waitCounts(t, f.laneOf("slow").sem, 1, 0)
	_, err := doRequest(ctx, f, srv.Client(), log, "slow", http.MethodGet, srv.URL, nil, nil)
	if !errors.Is(err, ErrQueueTimeout) {
		t.Fatalf("err = %v, want ErrQueueTimeout", err)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("first request: %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("upstream hit %d times, want 1 (queued request must not be sent)", hits.Load())
	}
}
