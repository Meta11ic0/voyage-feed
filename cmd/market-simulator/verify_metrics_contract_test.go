package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"voyage-feed/httpapi"
	"voyage-feed/internal/metricsread"
)

// 契约测试（R-13 子步 1，测试席提的验证项，HTTP 这一层）：经真实的 Handler 取 /metrics，用不同的取值驱动，
// 验收器的解析函数读回的必须等于驱动的值。桩和验收器是按同一份理解写的，指标名读错时两边会一致地错，
// 所以要用服务端自己的输出把关。与 httpapi 包内的 TestVerifierReadsRealMetrics 互补：那边直接读处理器的正文
// 并对照服务器自己的字段，这边多盖住路由与响应头。不接连接池时只少表体积那几行。
func TestScaleMetricsContractWithRealHandler(t *testing.T) {
	server := &httpapi.Server{MarketID: "contract"}
	server.SetLocked(true)
	const base = 162400
	// 九次提交各落一个桶，最后两次在 2 秒以上，记进 +Inf。
	for i, d := range []time.Duration{5 * time.Millisecond, 20 * time.Millisecond, 40 * time.Millisecond, 80 * time.Millisecond, 200 * time.Millisecond, 400 * time.Millisecond, 800 * time.Millisecond, 1500 * time.Millisecond, 2500 * time.Millisecond} {
		server.Observe(base+int64(i)+1, int64(i+1), d)
	}
	srv := httptest.NewServer(server.Handler())
	defer srv.Close()
	read := func() string {
		t.Helper()
		resp, err := http.Get(srv.URL + "/metrics")
		if err != nil {
			t.Fatalf("读真实的 /metrics：%v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "text/plain; version=0.0.4" {
			t.Fatalf("状态 %d，Content-Type %q", resp.StatusCode, resp.Header.Get("Content-Type"))
		}
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}
	before := read()
	start, ok := parseHist(before)
	if !ok {
		t.Fatalf("真实输出里的提交直方图解析不出来：\n%s", before)
	}
	if start.Count != 9 || len(start.Counts) != len(commitHistBounds) || len(start.Bounds) != len(commitHistBounds) {
		t.Fatalf("真实直方图读成 count=%d、%d 个桶（验收器认 %d 个）：\n%s", start.Count, len(start.Counts), len(commitHistBounds), before)
	}
	for i, want := range []uint64{1, 2, 3, 4, 5, 6, 7, 8, 9} {
		if start.Counts[i] != want || start.Bounds[i] != commitHistBounds[i] {
			t.Fatalf("第 %d 个桶读成 %v 次 %d，应为 %v 次 %d", i, start.Bounds[i], start.Counts[i], commitHistBounds[i], want)
		}
	}
	if count, ok := metricCounter(before, "market_tick_commit_seconds_count"); !ok || count != 9 {
		t.Fatalf("真实输出里的 _count 读出来是 %d（可用 %v），应为 9", count, ok)
	}
	if committed, dispatched, ok := gaugePair(before); !ok || committed != base+9 || dispatched != 0 {
		t.Fatalf("真实输出里的两行水位读成 %d、%d（可用 %v），应为 %d、0", committed, dispatched, ok, base+9)
	}
	if pair, ok := counters(before); !ok || pair != (counterPair{}) {
		t.Fatalf("还没有出错时两行计数读成 %+v（可用 %v），应为 0、0", pair, ok)
	}

	server.NoteDBError()
	server.NoteDBError()
	server.NoteDisconnect() // 两个计数取不同的值，交换了会被发现
	server.NoteMaintainSuccess()
	for i := 0; i < 7; i++ {
		server.Observe(base+10+int64(i), int64(10+i), 30*time.Millisecond)
	}
	after := read()
	end, ok := parseHist(after)
	if !ok || end.Count != 16 {
		t.Fatalf("改动后的直方图读成 %+v（可用 %v）", end, ok)
	}
	if pair, ok := counters(after); !ok || pair != (counterPair{kicks: 1, dbErrors: 2}) {
		t.Fatalf("两行计数读成 %+v（可用 %v），应为踢除 1、数据库错误 2", pair, ok)
	}
	if committed, dispatched, ok := gaugePair(after); !ok || committed != base+16 || dispatched != 0 {
		t.Fatalf("两行水位读成 %d、%d（可用 %v），应为 %d、0", committed, dispatched, ok, base+16)
	}
	if v, ok := metricCounter(after, "market_maintain_last_success_unix"); !ok || v <= 0 {
		t.Fatalf("market_maintain_last_success_unix 读成 %d（可用 %v），应为正数", v, ok)
	}
	if v, ok := metricCounter(after, "market_db_errors_total_x"); ok {
		t.Fatalf("不存在的计数读成 %d ok=%v，应读成缺失", v, ok)
	}
	if p95, total, kind := histWindow(start, end); kind != "ok" || total != 7 || p95 != 0.05 {
		t.Fatalf("窗口读成 p95=%v 次数=%d 类别=%s，应为 0.05、7、ok", p95, total, kind)
	}
}

// 只缺「已发送」的数值行时必须读成缺失：TYPE 说明行里有同一个名字，不能拿来充数（测试席发现的弱点）。
func TestGaugePairRequiresNumericLines(t *testing.T) {
	body := "market_event_last_committed 30\n# TYPE market_event_last_dispatched gauge\n"
	if _, dispatched, ok := gaugePair(body); ok {
		t.Fatalf("缺已发送数值行时读成 已发送=%d ok=%v，应为缺失", dispatched, ok)
	}
	if _, _, ok := gaugePair("# TYPE market_event_last_committed gauge\nmarket_event_last_dispatched 30\n"); ok {
		t.Fatal("缺已提交数值行时应为缺失")
	}
	if committed, dispatched, ok := gaugePair("# TYPE market_event_last_dispatched gauge\nmarket_event_last_committed 30\nmarket_event_last_dispatched 30\n"); !ok || committed != 30 || dispatched != 30 {
		t.Fatalf("带说明行的完整正文读成 %d、%d（可用 %v）", committed, dispatched, ok)
	}
	if _, _, ok := metricsread.Gauges("market_event_last_committed 30\nmarket_event_last_dispatched 30 extra\n"); ok {
		t.Fatal("数值行多一个字段时应为缺失")
	}
}
