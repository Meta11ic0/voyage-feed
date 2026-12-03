package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// 可控阶段桩以metrics读作为T0/结束信号，WS继续消费直到验收主动关闭。
type scaleScenario struct {
	mode                   string
	clients                int
	window                 time.Duration
	mu                     sync.Mutex
	subscribed             int
	connected              int
	warmupFrames           int
	hits                   int
	lastReady              time.Time
	startScrape, endScrape time.Time
	metricsBeforeReady     bool
	started, ended         chan struct{}
	gapAfterEndScrape      bool
	gapBeforeAllSubscribed bool
}

func newScaleScenario(mode string, clients int, window time.Duration) *scaleScenario {
	return &scaleScenario{mode: mode, clients: clients, window: window, started: make(chan struct{}), ended: make(chan struct{})}
}
func (s *scaleScenario) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/readyz":
		w.WriteHeader(200)
	case strings.HasSuffix(r.URL.Path, "/status"):
		writeStubJSON(w, map[string]any{"last_event_seq": "1", "logical_tick": "1"})
	case r.URL.Path == "/metrics":
		s.mu.Lock()
		s.hits++
		hit := s.hits
		if hit == 1 {
			s.startScrape = time.Now()
			s.metricsBeforeReady = s.subscribed != s.clients
			close(s.started)
		}
		if hit == 2 {
			s.endScrape = time.Now()
			close(s.ended)
		}
		s.mu.Unlock()
		if hit == 2 && s.mode == "end_scrape_hang" {
			<-r.Context().Done()
			return
		}
		text := histogramText()
		if hit == 1 {
			text = strings.ReplaceAll(text, " 10\n", " 0\n")
		}
		committed, dispatched := 50, 50
		if s.mode == "fixed_target" && hit == 2 {
			dispatched = 40
		}
		if s.mode == "fixed_target" && hit > 2 {
			committed = 100
		}
		fmt.Fprintf(w, "%smarket_event_last_committed %d\nmarket_event_last_dispatched %d\n", text, committed, dispatched)
		for _, name := range scaleTables {
			fmt.Fprintf(w, "market_db_table_bytes{table=%q} 1\n", name)
		}
	case r.URL.Path == "/v1/stream":
		s.stream(w, r)
	default:
		http.NotFound(w, r)
	}
}
func (s *scaleScenario) stream(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer conn.CloseNow()
	s.mu.Lock()
	index := s.connected
	s.connected++
	s.mu.Unlock()
	// 第二路的确认延迟，第一路必须保持预热消费，不能开始计量窗口。
	if (s.mode == "slow_handshake" || s.mode == "warmup_old_stamp" || s.mode == "warmup_gap") && index == 1 {
		timer := time.NewTimer(120 * time.Millisecond)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-r.Context().Done():
			return
		}
	}
	readDone := make(chan struct{})
	go func() { defer close(readDone); _, _, _ = conn.Read(r.Context()) }()
	write := func(body any) bool {
		raw, _ := json.Marshal(body)
		ctx, cancel := context.WithTimeout(r.Context(), time.Second)
		defer cancel()
		return conn.Write(ctx, websocket.MessageText, raw) == nil
	}
	if s.mode == "bad_subscribed" {
		write(map[string]any{"type": "heartbeat"})
		<-readDone
		return
	}
	s.mu.Lock()
	s.subscribed++
	s.lastReady = time.Now()
	s.mu.Unlock()
	if !write(map[string]any{"type": "subscribed", "market_id": "stub", "replay_until_seq": "1"}) {
		return
	}
	if s.mode == "tail_eof" {
		go func() {
			select {
			case <-s.started:
			case <-readDone:
				return
			}
			timer := time.NewTimer(s.window - 30*time.Millisecond)
			defer timer.Stop()
			select {
			case <-timer.C:
				_ = conn.CloseNow()
			case <-readDone:
			}
		}()
	}
	if s.mode != "warmup_old_stamp" && s.mode != "warmup_gap" {
		// 其余模式等起点抓取完成、窗口即将开始时再发首帧，保证帧落在正式窗口内；
		// 两个预热类用例相反，帧必须出现在全路确认之前。
		select {
		case <-s.started:
		case <-readDone:
			return
		}
	}
	ticker := time.NewTicker(2 * time.Millisecond)
	defer ticker.Stop()
	for seq := int64(2); seq <= 75; seq++ {
		if s.mode == "warmup_gap" && index == 0 && seq == 6 {
			// 预热阶段第 5 帧跳号：应收 6，实发 7。此时第二路还没有确认订阅。
			s.mu.Lock()
			s.gapBeforeAllSubscribed = s.subscribed < s.clients
			s.mu.Unlock()
			seq++
		}
		if s.mode == "catch_gap" && seq == 12 {
			// 追平阶段跳号：等结束抓取完成之后，应收 12，实发 13。
			select {
			case <-s.ended:
			case <-readDone:
				return
			}
			s.mu.Lock()
			s.gapAfterEndScrape = !s.endScrape.IsZero() && time.Now().After(s.endScrape)
			s.mu.Unlock()
			seq++
		}
		if (s.mode == "client_lags" && index == s.clients-1 || s.mode == "catch_timeout") && seq == 45 {
			<-readDone
			return
		}
		inCatch := false
		if s.mode == "catch_success" && seq == 45 {
			select {
			case <-s.ended:
				inCatch = true
			case <-readDone:
				return
			}
		}
		if s.mode == "catch_success" && seq >= 45 {
			inCatch = true
		}
		if s.mode == "fixed_target" && seq == 51 {
			<-readDone
			return
		}
		stamp := time.Now().UTC()
		if s.mode == "warmup_old_stamp" && index == 0 {
			s.mu.Lock()
			warming := s.subscribed < s.clients
			if warming {
				s.warmupFrames++
			}
			s.mu.Unlock()
			if warming {
				stamp = stamp.Add(-3 * time.Second)
			}
		}
		if inCatch {
			stamp = stamp.Add(-3 * time.Second)
		} // catch样本若混入p95，本正例会失败。
		body := map[string]any{"type": "trade", "event_seq": strconv.FormatInt(seq, 10), "generated_at": stamp.Format("2006-01-02T15:04:05.000Z07:00")}
		if !write(body) {
			return
		}
		select {
		case <-ticker.C:
		case <-readDone:
			return
		case <-r.Context().Done():
			return
		}
	}
	<-readDone
}
func runScaleScenario(t *testing.T, mode string, clients int, window, catch time.Duration) (*scaleScenario, int, string, time.Duration) {
	t.Helper()
	scenario := newScaleScenario(mode, clients, window)
	srv := httptest.NewServer(scenario)
	defer srv.Close()
	var out strings.Builder
	start := time.Now()
	code := verifyScaleRun(srv.URL, "stub", &out, scaleOptions{window: window, clients: clients, catch: catch})
	return scenario, code, out.String(), time.Since(start)
}
func TestScaleWindowBeginsAfterAllSubscribed(t *testing.T) {
	scenario, code, out, _ := runScaleScenario(t, "slow_handshake", 2, 200*time.Millisecond, 300*time.Millisecond)
	if code != 0 {
		t.Fatalf("慢握手缩窗或失败: %d %s", code, out)
	}
	scenario.mu.Lock()
	defer scenario.mu.Unlock()
	if scenario.metricsBeforeReady || scenario.endScrape.Sub(scenario.lastReady) < 200*time.Millisecond {
		t.Fatalf("全路确认前已采量或窗口不足: %s", out)
	}
	if !strings.Contains(out, "非严格同瞬间") {
		t.Fatal("缺抓取偏移口径")
	}
}
func TestScaleWindowRejectsLateEOFAndClientLag(t *testing.T) {
	for _, mode := range []string{"tail_eof", "client_lags", "catch_timeout", "bad_subscribed"} {
		t.Run(mode, func(t *testing.T) {
			_, code, out, _ := runScaleScenario(t, mode, 2, 200*time.Millisecond, 250*time.Millisecond)
			if code == 0 {
				t.Fatalf("%s不应通过: %s", mode, out)
			}
			if mode == "tail_eof" && !strings.Contains(out, "订阅") {
				t.Fatalf("尾段断开未作为订阅错误: %s", out)
			}
			if (mode == "client_lags" || mode == "catch_timeout") && !strings.Contains(out, "结束后 5 秒内没有追平。") {
				t.Fatalf("实收落后未判定: %s", out)
			}
		})
	}
}
func TestScaleWindowCatchAndFixedTarget(t *testing.T) {
	for _, mode := range []string{"catch_success", "fixed_target"} {
		t.Run(mode, func(t *testing.T) {
			_, code, out, _ := runScaleScenario(t, mode, 2, 200*time.Millisecond, 400*time.Millisecond)
			if code != 0 {
				t.Fatalf("限内实收追平未通过: %d %s", code, out)
			}
			if mode == "fixed_target" && !strings.Contains(out, "目标=50") {
				t.Fatalf("终点目标漂移: %s", out)
			}
		})
	}
}

// 序号连续性覆盖预热、窗口和追平三个阶段。首条与窗口内的缺号已有用例，这里补预热阶段和追平阶段。
func TestScaleWindowRejectsWarmupAndCatchGaps(t *testing.T) {
	t.Run("预热阶段非首条缺号", func(t *testing.T) {
		scenario, code, out, _ := runScaleScenario(t, "warmup_gap", 2, 200*time.Millisecond, 300*time.Millisecond)
		// 两路并发拨号，先被接受的可能是任何一路，所以不按路号断言。
		if code == 0 || !strings.Contains(out, "序号不连续。") || strings.Contains(out, "首条") {
			t.Fatalf("预热阶段缺号未判失败: %d %s", code, out)
		}
		scenario.mu.Lock()
		defer scenario.mu.Unlock()
		if !scenario.gapBeforeAllSubscribed {
			t.Fatalf("缺号没有发生在第二路确认之前: %s", out)
		}
	})
	t.Run("追平阶段缺号", func(t *testing.T) {
		scenario, code, out, _ := runScaleScenario(t, "catch_gap", 2, 200*time.Millisecond, 300*time.Millisecond)
		if code == 0 || !strings.Contains(out, "序号不连续。") || strings.Contains(out, "首条") {
			t.Fatalf("追平阶段缺号未判失败: %d %s", code, out)
		}
		scenario.mu.Lock()
		defer scenario.mu.Unlock()
		if !scenario.gapAfterEndScrape {
			t.Fatalf("缺号没有发生在结束抓取之后: %s", out)
		}
	})
}

func TestScaleWindowEndScrapeSharesCatchDeadline(t *testing.T) {
	_, code, out, elapsed := runScaleScenario(t, "end_scrape_hang", 1, 150*time.Millisecond, 150*time.Millisecond)
	if code == 0 || !strings.Contains(out, "metrics 读取失败。") {
		t.Fatalf("结束抓取挂起未失败: %s", out)
	}
	if elapsed > time.Second {
		t.Fatalf("结束抓取未受共同截止约束: %v", elapsed)
	}
}

func TestScaleTargetReachedDoesNotExcusePeerEOF(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client := &scaleClient{last: 50}
	// 先到目标、再对端断开，主控尚未完成；错误必须保留。
	client.recordReadError(ctx, io.ErrUnexpectedEOF)
	client.complete = true
	cancel()
	client.recordReadError(ctx, context.Canceled)
	if !errors.Is(client.err, io.ErrUnexpectedEOF) {
		t.Fatalf("自身取消覆盖了更早的对端EOF: %v", client.err)
	}
	// 目标已完成也不允许把后来观察到的明确EOF伪装为自身取消。
	client.err = nil
	client.recordReadError(ctx, io.EOF)
	if !errors.Is(client.err, io.EOF) {
		t.Fatal("完成标记吞掉非取消EOF")
	}
	client.err = nil
	client.recordReadError(ctx, context.Canceled)
	if client.err != nil {
		t.Fatal("自身完成取消应被豁免")
	}
}

// 第二路确认前第一路持续接收老时间戳预热帧，窗口建立后恢复正常时间戳。
func TestScaleWindowWarmupLatencyExcluded(t *testing.T) {
	scenario, code, out, _ := runScaleScenario(t, "warmup_old_stamp", 2, 200*time.Millisecond, 300*time.Millisecond)
	if code != 0 {
		t.Fatalf("预热延迟不应混入正式窗口p95: %d %s", code, out)
	}
	scenario.mu.Lock()
	defer scenario.mu.Unlock()
	if scenario.warmupFrames == 0 {
		t.Fatal("未实际生成老时间戳预热事件")
	}
	if scenario.metricsBeforeReady || scenario.endScrape.Sub(scenario.lastReady) < 200*time.Millisecond {
		t.Fatalf("全路屏障或正式窗口不足: %s", out)
	}
}
