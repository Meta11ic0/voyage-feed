package main

// 数据库/可靠性席在 R-09b 复核时写的两个推演用例，原件在 r09b-20261203/review-refs/。R-13 之前的验收器在两种故障下都退出 0，
// R-13 子步 1 起按判据必须非零退出；测试席要求收进仓库的测试集做长期回归。桩没有动，只把断言写成现行判据的失败句：
//  1. writer_outage：窗口开始后写入端很快停摆，连接保持、心跳照常、/status 与 /metrics 读接口正常。C5 判失败。
//  2. stall_recover：窗口中段数据库整体停顿（/status 采样与 /metrics 挂起），在窗口末前约 100 毫秒恢复。恢复后写入端不再前进，
//     C5 判失败；窗口里有慢采样，C6 判失败。
// 桩的 /status 不带 state、/metrics 只有数据库错误一行，所以 C2、C3 在两例里也跟着不通过，这是桩的形状，不是要验证的结论。

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

type reviewStub struct {
	mode       string
	mu         sync.Mutex
	metricHits int
	statusHits int
	high       int64
	firstScrap time.Time
	release    chan struct{}
}

func (s *reviewStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/readyz":
		w.WriteHeader(200)
	case strings.HasSuffix(r.URL.Path, "/status"):
		s.mu.Lock()
		s.statusHits++
		hit := s.statusHits
		s.mu.Unlock()
		// 首次是开跑前读游标；窗口内第 2 次采样（约 t=1 秒）起挂起。
		if s.mode == "stall_recover" && hit >= 3 {
			select {
			case <-s.release:
			case <-r.Context().Done():
				return
			}
		}
		writeStubJSON(w, map[string]any{"last_event_seq": "1", "logical_tick": "1"})
	case r.URL.Path == "/metrics":
		s.mu.Lock()
		s.metricHits++
		n := s.metricHits
		if n == 1 {
			s.firstScrap = time.Now()
		}
		high := s.high
		s.mu.Unlock()
		if s.mode == "stall_recover" && n >= 2 {
			select {
			case <-s.release:
			case <-r.Context().Done():
				return
			}
		}
		var commits uint64
		committed, dispatched := int64(1), int64(1)
		if n >= 2 {
			commits = uint64(high - 1)
			committed, dispatched = high, high
		}
		var b strings.Builder
		for _, bound := range []string{"0.01", "0.025"} {
			fmt.Fprintf(&b, "market_tick_commit_seconds_bucket{le=%q} 0\n", bound)
		}
		for _, bound := range []string{"0.05", "0.1", "0.25", "0.5", "1", "2", "+Inf"} {
			fmt.Fprintf(&b, "market_tick_commit_seconds_bucket{le=%q} %d\n", bound, commits)
		}
		fmt.Fprintf(&b, "market_tick_commit_seconds_count %d\n", commits)
		fmt.Fprintf(&b, "market_event_last_committed %d\nmarket_event_last_dispatched %d\n", committed, dispatched)
		fmt.Fprintf(&b, "market_db_errors_total 7\n")
		for _, name := range scaleTables {
			fmt.Fprintf(&b, "market_db_table_bytes{table=%q} 1\n", name)
		}
		_, _ = w.Write([]byte(b.String()))
	case r.URL.Path == "/v1/stream":
		s.stream(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (s *reviewStub) stream(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer conn.CloseNow()
	readDone := make(chan struct{})
	go func() { defer close(readDone); _, _, _ = conn.Read(r.Context()) }()
	write := func(body any) bool {
		raw, _ := json.Marshal(body)
		ctx, cancel := context.WithTimeout(r.Context(), time.Second)
		defer cancel()
		if conn.Write(ctx, websocket.MessageText, raw) != nil {
			return false
		}
		return true
	}
	if !write(map[string]any{"type": "subscribed", "market_id": "stub", "replay_until_seq": "1"}) {
		return
	}
	send := func(seq int64) bool {
		s.mu.Lock()
		s.high = seq
		s.mu.Unlock()
		stamp := time.Now().UTC().Format("2006-01-02T15:04:05.000Z07:00")
		return write(map[string]any{"type": "trade", "event_seq": strconv.FormatInt(seq, 10), "generated_at": stamp})
	}
	tick := time.NewTicker(2 * time.Millisecond)
	defer tick.Stop()
	// 窗口前约 80 毫秒正常推进 2..40，随后停摆。
	for seq := int64(2); seq <= 40; seq++ {
		if !send(seq) {
			return
		}
		select {
		case <-tick.C:
		case <-readDone:
			return
		case <-r.Context().Done():
			return
		}
	}
	if s.mode == "stall_recover" {
		select {
		case <-s.release:
		case <-readDone:
			return
		case <-r.Context().Done():
			return
		}
		for seq := int64(41); seq <= 45; seq++ {
			if !send(seq) {
				return
			}
		}
	}
	// 连接保持，不再有事件（等价于心跳照常、写入端没有新提交）。
	select {
	case <-readDone:
	case <-r.Context().Done():
	}
}

func TestScaleReviewWriterOutageAndStallRecover(t *testing.T) {
	const stallAdvance = "C5 追平后写入端没有继续前进：宽限 1.0 秒内提交计数只前进 0 次，门槛 2 次。"
	for _, tc := range []struct {
		mode      string
		sentences []string
	}{
		{mode: "writer_outage", sentences: []string{stallAdvance}},
		{mode: "stall_recover", sentences: []string{stallAdvance, "C6 请求 p95 达到 0.100 秒。"}},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			stub := &reviewStub{mode: tc.mode, release: make(chan struct{})}
			srv := httptest.NewServer(stub)
			defer srv.Close()
			if tc.mode == "stall_recover" {
				go func() {
					for {
						stub.mu.Lock()
						set := !stub.firstScrap.IsZero()
						stub.mu.Unlock()
						if set {
							break
						}
						time.Sleep(2 * time.Millisecond)
					}
					time.Sleep(1400 * time.Millisecond)
					close(stub.release)
				}()
			}
			var out strings.Builder
			start := time.Now()
			const window = 1500 * time.Millisecond
			code := verifyScaleRun(srv.URL, "stub", &out, scaleOptions{window: window, clients: 2, catch: 500 * time.Millisecond, grace: time.Second})
			elapsed := time.Since(start)
			t.Logf("模式=%s 退出码=%d 耗时=%v（窗口 1.5 秒）\n%s", tc.mode, code, elapsed.Round(time.Millisecond), out.String())
			// R-13 之后这两种故障在现行验收器上必须非零退出，并按对应的判据报出失败句。
			if code == 0 {
				t.Fatalf("%s：仍退出 0", tc.mode)
			}
			for _, sentence := range tc.sentences {
				if !strings.Contains(out.String(), "\n"+sentence+"\n") {
					t.Fatalf("%s：没有按预期报出「%s」。输出：\n%s", tc.mode, sentence, out.String())
				}
			}
		})
	}
}
