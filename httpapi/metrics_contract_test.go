package httpapi

import (
	"testing"
	"time"

	"voyage-feed/internal/metricsread"
)

// 契约测试：验收器解析 /metrics 的函数（internal/metricsread）读的是这里真实处理器的输出。
// 处理器改了指标名、桶或数字格式，或者验收器的解析改坏，这里都会失败，不用等真实压测。
// 期望值直接取服务器自己的字段，不另写一份。不需要数据库：没有连接池时处理器不输出表体积。
// 做法来自测试席的样例（RECORD 2026-12-04 R-13 子步 1），两个计数取不同的值，交换了会被发现。
func TestVerifierReadsRealMetrics(t *testing.T) {
	s := &Server{MarketID: "m", Interval: time.Second}
	s.SetLocked(true)
	const base = 162400
	// 九次提交各落一个桶，最后两次在 2 秒以上，记进 +Inf。
	for i, d := range []time.Duration{5 * time.Millisecond, 20 * time.Millisecond, 40 * time.Millisecond, 80 * time.Millisecond, 200 * time.Millisecond, 400 * time.Millisecond, 800 * time.Millisecond, 1500 * time.Millisecond, 2500 * time.Millisecond} {
		s.Observe(base+int64(i)+1, int64(i+1), d)
	}
	before := metricsBody(s)
	s.NoteDBError()
	s.NoteDBError()
	s.NoteDisconnect() // 两个计数取不同的值，交换了会被发现
	s.NoteMaintainSuccess()
	for i := 0; i < 7; i++ {
		s.Observe(base+10+int64(i), int64(10+i), 30*time.Millisecond)
	}
	after := metricsBody(s)

	start, ok := metricsread.ParseHistogram(before)
	if !ok {
		t.Fatalf("验收器读不出改动前的直方图：\n%s", before)
	}
	end, ok := metricsread.ParseHistogram(after)
	if !ok {
		t.Fatalf("验收器读不出改动后的直方图：\n%s", after)
	}
	if end.Count != s.count || start.Count != 9 {
		t.Fatalf("提交次数读成 %d 与 %d，服务器是 %d", start.Count, end.Count, s.count)
	}
	if len(end.Bounds) != len(histBounds)+1 || len(end.Counts) != len(histBounds)+1 {
		t.Fatalf("桶读成 %d 个，服务器是 %d 个加 +Inf", len(end.Bounds), len(histBounds))
	}
	var cumulative uint64
	for i, bound := range histBounds {
		if end.Bounds[i] != bound {
			t.Fatalf("第 %d 个桶读成 %v，服务器是 %v", i, end.Bounds[i], bound)
		}
		cumulative += s.buckets[i]
		if end.Counts[i] != cumulative {
			t.Fatalf("桶 %v 的累计次数读成 %d，服务器是 %d", bound, end.Counts[i], cumulative)
		}
	}
	cumulative += s.inf
	if end.Bounds[len(histBounds)] <= 2 || end.Counts[len(histBounds)] != cumulative {
		t.Fatalf("+Inf 桶读成 %v 次 %d，服务器是 %d", end.Bounds[len(histBounds)], end.Counts[len(histBounds)], cumulative)
	}

	committed, dispatched, ok := metricsread.Gauges(after)
	if !ok || committed != s.lastSeq || dispatched != 0 {
		t.Fatalf("序号读成 已提交=%d 已发送=%d ok=%v，服务器是 %d 与 0", committed, dispatched, ok, s.lastSeq)
	}
	if v, ok := metricsread.Counter(after, "market_maintain_last_success_unix"); !ok || v != s.maintainSuccess.Load() {
		t.Fatalf("维护成功时间读成 %d ok=%v，服务器是 %d", v, ok, s.maintainSuccess.Load())
	}
	kicks, dbErrors, ok := metricsread.Counters(after)
	if !ok || kicks != int64(s.disconnect) || dbErrors != int64(s.dbErrors) {
		t.Fatalf("计数读成 踢除=%d 数据库错误=%d ok=%v，服务器是 %d 与 %d", kicks, dbErrors, ok, s.disconnect, s.dbErrors)
	}
	// 缺行必须读成「缺失」，不能当成 0。
	if v, ok := metricsread.Counter(after, "market_db_errors_total_x"); ok {
		t.Fatalf("不存在的计数读成 %d ok=%v", v, ok)
	}

	p95, total, kind := metricsread.Window(start, end)
	if kind != "ok" || total != 7 || p95 != 0.05 {
		t.Fatalf("窗口读成 p95=%v 次数=%d 类别=%s，应为 0.05、7、ok", p95, total, kind)
	}
}
