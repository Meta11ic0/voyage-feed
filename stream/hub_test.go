package stream

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func seqMsgs(from, to int64) []Message {
	out := make([]Message, 0, to-from+1)
	for i := from; i <= to; i++ {
		out = append(out, Message{Seq: i})
	}
	return out
}

// drain 在短暂超时内排空订阅通道，返回按序收到的消息。
func drain(t *testing.T, sub *Sub) []Message {
	t.Helper()
	var got []Message
	for {
		select {
		case msg, ok := <-sub.Chan():
			if !ok {
				return got
			}
			got = append(got, msg)
		case <-time.After(50 * time.Millisecond):
			return got
		}
	}
}

func expectSlowClosed(t *testing.T, sub *Sub) {
	t.Helper()
	select {
	case _, ok := <-sub.Slow():
		if ok {
			t.Fatal("slow 通道收到值，期望已关闭")
		}
	case <-time.After(time.Second):
		t.Fatal("slow 通道未关闭")
	}
}

func expectNoSlow(t *testing.T, sub *Sub) {
	t.Helper()
	select {
	case _, ok := <-sub.Slow():
		if !ok {
			t.Fatal("slow 通道不应关闭")
		}
		t.Fatal("slow 通道不应有值")
	default:
	}
}

// contiguous 断言消息恰为 from..to 的连续序列，无缺、无重、有序。
func contiguous(t *testing.T, msgs []Message, from, to int64) {
	t.Helper()
	if int64(len(msgs)) != to-from+1 {
		t.Fatalf("收到 %d 条，期望 %d 条（%d..%d）", len(msgs), to-from+1, from, to)
	}
	for i, msg := range msgs {
		if msg.Seq != from+int64(i) {
			t.Fatalf("第 %d 条 seq=%d，期望 %d", i, msg.Seq, from+int64(i))
		}
	}
}

// 缺陷 A 本体：prime 失败后已有订阅，首次成功 flush 跳位会漏发，
// 必须按协议断开订阅而不是静默跳号。
func TestFlushNotStartedKicksSubscribers(t *testing.T) {
	hub := NewHub()
	hub.PrepareSnapshot = func(ctx context.Context, after int64, limit int) (int64, int64, []Message, error) {
		return 100, 1, seqMsgs(99, 100), nil
	}
	hub.Watermark = func(ctx context.Context) (int64, int64, error) { return 105, 1, nil }
	hub.Fetch = func(ctx context.Context, after, until int64, limit int) ([]Message, error) {
		t.Fatal("跳位路径不应 Fetch")
		return nil, nil
	}
	prep := hub.Prepare(context.Background(), 98)
	if prep.Status != 0 || prep.High != 100 {
		t.Fatalf("Prepare 异常：%+v", prep)
	}
	contiguous(t, prep.Replay, 99, 100)
	// 模拟 prime 失败：不调用 prime，直接进入首次 flush。
	hub.flush(context.Background())
	expectSlowClosed(t, prep.Sub)
	if got := hub.Last(); got != 105 {
		t.Fatalf("last=%d，期望 105", got)
	}
	if hub.Clients() != 0 {
		t.Fatalf("订阅应全部断开，剩余 %d", hub.Clients())
	}
}

// 无订阅者时首次 flush 仅跳位，不应有额外动作。
func TestFlushNotStartedNoSubscribers(t *testing.T) {
	hub := NewHub()
	hub.Watermark = func(ctx context.Context) (int64, int64, error) { return 105, 1, nil }
	hub.Fetch = func(ctx context.Context, after, until int64, limit int) ([]Message, error) {
		t.Fatal("无订阅者跳位不应 Fetch")
		return nil, nil
	}
	hub.flush(context.Background())
	if got := hub.Last(); got != 105 {
		t.Fatalf("last=%d，期望 105", got)
	}
}

// 正常启动语义：prime 成功后从高水位往后推送，不重推历史。
func TestPrimeStartsAtHighThenPushesForward(t *testing.T) {
	hub := NewHub()
	water := int64(50)
	hub.Watermark = func(ctx context.Context) (int64, int64, error) { return water, 1, nil }
	hub.PrepareSnapshot = func(ctx context.Context, after int64, limit int) (int64, int64, []Message, error) {
		return water, 1, nil, nil
	}
	hub.Fetch = func(ctx context.Context, after, until int64, limit int) ([]Message, error) {
		if after != 50 {
			t.Fatalf("Fetch after=%d，期望 50（不重推历史）", after)
		}
		return seqMsgs(51, water), nil
	}
	hub.prime(context.Background())
	prep := hub.Prepare(context.Background(), 50)
	if prep.Status != 0 || prep.High != 50 {
		t.Fatalf("Prepare 异常：%+v", prep)
	}
	water = 53
	hub.flush(context.Background())
	expectNoSlow(t, prep.Sub)
	contiguous(t, drain(t, prep.Sub), 51, 53)
}

// 保留边界越过分发游标：断开重连，不 Fetch。
func TestFlushBehindRetentionKicks(t *testing.T) {
	hub := NewHub()
	hub.Watermark = func(ctx context.Context) (int64, int64, error) { return 30, 20, nil }
	hub.PrepareSnapshot = func(ctx context.Context, after int64, limit int) (int64, int64, []Message, error) {
		return 30, 20, seqMsgs(21, 30), nil
	}
	hub.Fetch = func(ctx context.Context, after, until int64, limit int) ([]Message, error) {
		t.Fatal("behind 路径不应 Fetch")
		return nil, nil
	}
	hub.prime(context.Background())
	// 模拟分发游标落后到保留边界之前。
	hub.mu.Lock()
	hub.last = 10
	hub.mu.Unlock()
	prep := hub.Prepare(context.Background(), 19)
	if prep.Status != 0 {
		t.Fatalf("Prepare 异常：%d", prep.Status)
	}
	hub.flush(context.Background())
	expectSlowClosed(t, prep.Sub)
	if got := hub.Last(); got != 30 {
		t.Fatalf("last=%d，期望 30", got)
	}
	if got := drain(t, prep.Sub); len(got) != 0 {
		t.Fatalf("behind 不应投递，收到 %d 条", len(got))
	}
}

// 批次起点不连续（水位与事件两次读取之间发生清理）：断开并对齐，
// 不得投递部分批次。
func TestFlushBatchGapDefence(t *testing.T) {
	hub := NewHub()
	water := int64(10)
	hub.Watermark = func(ctx context.Context) (int64, int64, error) { return water, 1, nil }
	hub.Fetch = func(ctx context.Context, after, until int64, limit int) ([]Message, error) {
		if after != 10 {
			t.Fatalf("Fetch after=%d，期望 10", after)
		}
		// 首条为 15，缺 11..14，模拟清理在两次读取之间越过分发游标。
		return seqMsgs(15, 30), nil
	}
	hub.PrepareSnapshot = func(ctx context.Context, after int64, limit int) (int64, int64, []Message, error) {
		return water, 1, nil, nil
	}
	hub.prime(context.Background())
	prep := hub.Prepare(context.Background(), 10)
	if prep.Status != 0 {
		t.Fatalf("Prepare 异常：%d", prep.Status)
	}
	water = 30
	hub.flush(context.Background())
	expectSlowClosed(t, prep.Sub)
	if got := hub.Last(); got != 30 {
		t.Fatalf("last=%d，期望 30", got)
	}
	if got := drain(t, prep.Sub); len(got) != 0 {
		t.Fatalf("不应投递部分批次，收到 %d 条", len(got))
	}
}

// 超过单批上限时逐批追平，批间衔接连续。订阅通道容量小于总量，
// 需要边投递边消费。
func TestFlushMultiBatchContiguous(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	hub := NewHub()
	water := int64(0)
	hub.Watermark = func(context.Context) (int64, int64, error) { return water, 1, nil }
	hub.PrepareSnapshot = func(context.Context, int64, int) (int64, int64, []Message, error) { return water, 1, nil, nil }
	ack := make(chan int64, 1)
	hub.Fetch = func(ctx context.Context, after, until int64, limit int) ([]Message, error) {
		// 下一批只在上一批确实消费完后返回，不依赖调度时间。
		if after > 0 {
			select {
			case consumed := <-ack:
				if consumed != after {
					return nil, errors.New("消费确认水位不一致")
				}
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		end := after + int64(limit)
		if end > until {
			end = until
		}
		return seqMsgs(after+1, end), nil
	}
	hub.prime(ctx)
	prep := hub.Prepare(ctx, 0)
	if prep.Status != 0 {
		t.Fatalf("Prepare 异常：%d", prep.Status)
	}
	done := make(chan []Message, 1)
	go func() {
		var got []Message
		defer func() { done <- got }()
		for len(got) < 2500 {
			select {
			case msg := <-prep.Sub.Chan():
				got = append(got, msg)
				if len(got) == 1000 || len(got) == 2000 {
					select {
					case ack <- msg.Seq:
					case <-ctx.Done():
						return
					}
				}
			case <-prep.Sub.Slow():
				return
			case <-ctx.Done():
				return
			}
		}
	}()
	water = 2500
	hub.flush(ctx)
	got := <-done
	if ctx.Err() != nil {
		t.Fatalf("多批分发超时: %v", ctx.Err())
	}
	expectNoSlow(t, prep.Sub)
	contiguous(t, got, 1, 2500)
	if last := hub.Last(); last != 2500 {
		t.Fatalf("最终分发水位%d，期望2500", last)
	}
}

// 恢复链路集合等式：被踢前的补发与重连补发合并后恰为 (after, 最终高水位]
// 的连续全集，无缺、无重。覆盖缺陷 A 丢失段被重连补发补齐。
func TestKickRecoveryReplayCoversGap(t *testing.T) {
	hub := NewHub()
	water := int64(100)
	hub.Watermark = func(ctx context.Context) (int64, int64, error) { return water, 1, nil }
	hub.PrepareSnapshot = func(ctx context.Context, after int64, limit int) (int64, int64, []Message, error) {
		return water, 1, seqMsgs(after+1, water), nil
	}
	hub.Fetch = func(ctx context.Context, after, until int64, limit int) ([]Message, error) {
		t.Fatal("本场景不应 Fetch")
		return nil, nil
	}
	first := hub.Prepare(context.Background(), 98)
	if first.Status != 0 || len(first.Replay) != 2 {
		t.Fatalf("首次 Prepare 异常：%+v", first)
	}
	water = 105
	hub.flush(context.Background())
	expectSlowClosed(t, first.Sub)
	second := hub.Prepare(context.Background(), 100)
	if second.Status != 0 {
		t.Fatalf("重连 Prepare 失败：%d", second.Status)
	}
	combined := append(append([]Message{}, first.Replay...), second.Replay...)
	contiguous(t, combined, 99, 105)
}

// 状态码由注入的 PrepareSnapshot 决定，不再走 Watermark+Fetch 两次读取。
func TestPrepareSnapshotStatuses(t *testing.T) {
	ctx := context.Background()
	hub := NewHub()
	if err := hub.Validate(); err == nil {
		t.Fatal("未配置 PrepareSnapshot 时应拒绝启动")
	}
	missing := hub.Prepare(ctx, 0)
	if missing.Status != 503 || missing.Err == nil {
		t.Fatalf("nil PrepareSnapshot 应失败，得到 %d/%v", missing.Status, missing.Err)
	}
	hub.PrepareSnapshot = func(context.Context, int64, int) (int64, int64, []Message, error) {
		return 100, 1, seqMsgs(100, 100), nil
	}
	if err := hub.Validate(); err != nil {
		t.Fatal(err)
	}
	ok := hub.Prepare(ctx, 99)
	if ok.Status != 0 || len(ok.Replay) != 1 || ok.Replay[0].Seq != 100 {
		t.Fatalf("Prepare 异常：%+v", ok)
	}
	hub.Release(ok.Sub)
	hub.PrepareSnapshot = func(context.Context, int64, int) (int64, int64, []Message, error) {
		return 100, 1, nil, nil
	}
	bad := hub.Prepare(ctx, 101)
	if bad.Status != 400 {
		t.Fatalf("期望 400，得到 %d", bad.Status)
	}
	hub.PrepareSnapshot = func(context.Context, int64, int) (int64, int64, []Message, error) {
		return 100, 50, nil, nil
	}
	gone := hub.Prepare(ctx, 10)
	if gone.Status != 410 || gone.Retained != 50 {
		t.Fatalf("期望 410 且 Retained=50，得到 %d/%d", gone.Status, gone.Retained)
	}
	hub.PrepareSnapshot = func(_ context.Context, after int64, limit int) (int64, int64, []Message, error) {
		return after + int64(limit), 1, seqMsgs(after+1, after+int64(limit)), nil
	}
	big := hub.Prepare(ctx, 0)
	if big.Status != 409 {
		t.Fatalf("期望 409，得到 %d", big.Status)
	}
	hub.PrepareSnapshot = func(context.Context, int64, int) (int64, int64, []Message, error) {
		return 0, 0, nil, errors.New("db down")
	}
	unavailable := hub.Prepare(ctx, 0)
	if unavailable.Status != 503 || unavailable.Err == nil {
		t.Fatalf("期望 503 带错误，得到 %d/%v", unavailable.Status, unavailable.Err)
	}
}

// S4.6-C 判别用例：订阅者在 prime 读水位期间到达（启动窗口），建连时水位 100、
// 补发为空；prime 读到 105 时必须断开它——静默跳位会漏发 101-105。重连补发
// 恰为 101-105，下一条实时事件 106 直达，前后拼起来连续。旧实现（prime 仅设
// last）下订阅者不被断开，必挂。
func TestPrimeSuccessKicksStaleBaselineSubscribers(t *testing.T) {
	hub := NewHub()
	water := int64(100)
	priming := true
	var stale *Sub
	hub.PrepareSnapshot = func(ctx context.Context, after int64, limit int) (int64, int64, []Message, error) {
		return water, 1, seqMsgs(after+1, water), nil
	}
	hub.Watermark = func(ctx context.Context) (int64, int64, error) {
		if !priming {
			return water, 1, nil
		}
		priming = false
		// prime 读水位期间到达的首个订阅者：此刻水位仍是 100，补发为空。
		prep := hub.Prepare(ctx, 100)
		if prep.Status != 0 || len(prep.Replay) != 0 {
			t.Fatalf("启动窗口内 Prepare 异常：%+v", prep)
		}
		stale = prep.Sub
		water = 105
		return water, 1, nil
	}
	hub.Fetch = func(ctx context.Context, after, until int64, limit int) ([]Message, error) {
		if after != 105 || until != 106 {
			t.Fatalf("Fetch after=%d until=%d，期望 105 与 106", after, until)
		}
		return seqMsgs(after+1, until), nil
	}
	hub.prime(context.Background())
	expectSlowClosed(t, stale)
	if got := hub.Last(); got != 105 {
		t.Fatalf("last=%d，期望 105", got)
	}
	if hub.Clients() != 0 {
		t.Fatalf("订阅应全部断开，剩余 %d", hub.Clients())
	}
	if got := drain(t, stale); len(got) != 0 {
		t.Fatalf("被断开的订阅不应再收到事件，收到 %d 条", len(got))
	}
	// 重连：从最后连续序号 100 续订，补发恰为 101-105。
	again := hub.Prepare(context.Background(), 100)
	if again.Status != 0 {
		t.Fatalf("重连 Prepare 失败：%d", again.Status)
	}
	contiguous(t, again.Replay, 101, 105)
	// 下一条实时事件 106 直达，且只新收到这一条。
	water = 106
	hub.flush(context.Background())
	expectNoSlow(t, again.Sub)
	live := drain(t, again.Sub)
	contiguous(t, live, 106, 106)
	contiguous(t, append(append([]Message{}, again.Replay...), live...), 101, 106)
}

// 对照：无订阅者时 prime 成功仅对齐；对齐之后才到达、基线不低于 prime 水位的
// 订阅者不会被断开，下一条实时事件 106 直达。
func TestPrimeKeepsLateSubscriberAtWatermark(t *testing.T) {
	hub := NewHub()
	water := int64(105)
	hub.Watermark = func(ctx context.Context) (int64, int64, error) { return water, 1, nil }
	hub.PrepareSnapshot = func(ctx context.Context, after int64, limit int) (int64, int64, []Message, error) {
		return water, 1, seqMsgs(after+1, water), nil
	}
	hub.Fetch = func(ctx context.Context, after, until int64, limit int) ([]Message, error) {
		if after != 105 {
			t.Fatalf("Fetch after=%d，期望 105", after)
		}
		return seqMsgs(after+1, until), nil
	}
	hub.prime(context.Background())
	if got := hub.Last(); got != 105 {
		t.Fatalf("idle prime last=%d，期望 105", got)
	}
	prep := hub.Prepare(context.Background(), 105)
	if prep.Status != 0 || len(prep.Replay) != 0 {
		t.Fatalf("Prepare 异常：%+v", prep)
	}
	water = 106
	hub.flush(context.Background())
	expectNoSlow(t, prep.Sub)
	contiguous(t, drain(t, prep.Sub), 106, 106)
}

// S4.6-C 连接数检查与占位原子化：并发建连时成功数恰为上限，其余返回 503；
// 失败的 Prepare 不占名额，Release 后名额归还。旧实现先数后占，并发下会超限。
func TestPrepareCapacityAtomic(t *testing.T) {
	hub := NewHub()
	hub.MaxClients = 64
	hub.PrepareSnapshot = func(ctx context.Context, after int64, limit int) (int64, int64, []Message, error) {
		return 10, 1, nil, nil
	}
	const attempters = 300
	var wg sync.WaitGroup
	var ok, full atomic.Int64
	subs := make(chan *Sub, attempters)
	start := make(chan struct{})
	for i := 0; i < attempters; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			prep := hub.Prepare(context.Background(), 5)
			switch prep.Status {
			case 0:
				ok.Add(1)
				subs <- prep.Sub
			case 503:
				if !errors.Is(prep.Err, ErrOverCapacity) {
					t.Errorf("超限错误应为 ErrOverCapacity，得到 %v", prep.Err)
				}
				full.Add(1)
			default:
				t.Errorf("意外状态 %d", prep.Status)
			}
		}()
	}
	close(start)
	wg.Wait()
	close(subs)
	if ok.Load() != 64 || full.Load() != attempters-64 {
		t.Fatalf("成功 %d 超限 %d，期望 64 与 %d", ok.Load(), full.Load(), attempters-64)
	}
	if hub.Clients() != 64 {
		t.Fatalf("在线 %d，期望 64", hub.Clients())
	}
	for sub := range subs {
		hub.Release(sub)
	}
	if hub.Clients() != 0 {
		t.Fatalf("全部释放后在线 %d", hub.Clients())
	}
	// 失败的 Prepare 不占名额。
	hub.MaxClients = 1
	if bad := hub.Prepare(context.Background(), 999); bad.Status != 400 || hub.Clients() != 0 {
		t.Fatalf("失败的 Prepare 不应占名额：状态 %d 在线 %d", bad.Status, hub.Clients())
	}
	one := hub.Prepare(context.Background(), 5)
	if one.Status != 0 {
		t.Fatalf("首个订阅状态 %d", one.Status)
	}
	if second := hub.Prepare(context.Background(), 5); second.Status != 503 {
		t.Fatalf("超限应返回 503，得到 %d", second.Status)
	}
	hub.Release(one.Sub)
	if again := hub.Prepare(context.Background(), 5); again.Status != 0 {
		t.Fatalf("释放后应可再次订阅，得到 %d", again.Status)
	}
}
