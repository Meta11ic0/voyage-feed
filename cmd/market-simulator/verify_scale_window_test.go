package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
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
	startDone              time.Time // 起点抓取返回的时刻；只有抓取变慢的两个模式有值
	sentBefore, sentIn     int       // 起点抓取返回之前、返回之后到结束抓取之前发出的帧数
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
		writeStubJSON(w, map[string]any{"last_event_seq": "1", "logical_tick": "1", "state": "running"})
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
		if hit == 1 && (s.mode == "start_scrape_delay" || s.mode == "warmup_only") {
			// 起点抓取晚 300 毫秒才返回；这期间流照常发帧，帧都落在预热阶段，不能算进窗口（T0 是抓取完成的时刻）。
			timer := time.NewTimer(300 * time.Millisecond)
			defer timer.Stop()
			select {
			case <-timer.C:
			case <-r.Context().Done():
				return
			}
			s.mu.Lock()
			s.startDone = time.Now()
			s.mu.Unlock()
		}
		if hit == 2 && s.mode == "end_scrape_hang" {
			<-r.Context().Done()
			return
		}
		text := histogramTextWithCount(stubCommitCount(hit)) + stubCounters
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
	replayUntil := "1"
	if s.mode == "replay_low" {
		replayUntil = "0" // 小于开跑前读到的游标 1
	}
	if !write(map[string]any{"type": "subscribed", "market_id": "stub", "replay_until_seq": replayUntil}) {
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
		// 其余模式等起点抓取开始再发首帧；窗口在抓取返回之后才建立，边界附近帧按接收时刻归属；
		// 两个预热类用例相反，帧必须出现在全路确认之前。
		select {
		case <-s.started:
		case <-readDone:
			return
		}
	}
	ticker := time.NewTicker(2 * time.Millisecond)
	defer ticker.Stop()
	limit := int64(75)
	switch s.mode {
	case "start_scrape_delay":
		limit = 1000 // 窗口 0.5 秒要 250 帧上下，75 帧不够
	case "warmup_only":
		limit = 101 // 100 帧在 300 毫秒的抓取期间全部发完，窗口里一条都没有
	}
	for seq := int64(2); seq <= limit; seq++ {
		if s.mode == "start_scrape_delay" || s.mode == "warmup_only" {
			s.mu.Lock()
			switch {
			case s.startDone.IsZero():
				s.sentBefore++
			case s.endScrape.IsZero():
				s.sentIn++
			}
			s.mu.Unlock()
		}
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
	code := verifyScaleRun(srv.URL, "stub", &out, scaleOptions{window: window, clients: clients, catch: catch, grace: 500 * time.Millisecond})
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
			const window, catch = 200 * time.Millisecond, 250 * time.Millisecond
			_, code, out, elapsed := runScaleScenario(t, mode, 2, window, catch)
			if code == 0 {
				t.Fatalf("%s不应通过: %s", mode, out)
			}
			if mode == "tail_eof" && !strings.Contains(out, "订阅") {
				t.Fatalf("尾段断开未作为订阅错误: %s", out)
			}
			if (mode == "client_lags" || mode == "catch_timeout") && !strings.Contains(out, "结束后 0.25 秒内没有追平。") {
				t.Fatalf("实收落后未判定: %s", out)
			}
			// 预算断言: 没追平的路径在追平截止前后收场，不进宽限（宽限 500 毫秒，见 runScaleScenario）。
			if (mode == "client_lags" || mode == "catch_timeout") && elapsed > window+catch+500*time.Millisecond {
				t.Fatalf("%s: 耗时 %v，没追平的路径不进宽限（上限 %v）: %s", mode, elapsed, window+catch+500*time.Millisecond, out)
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
			if mode == "fixed_target" && !strings.Contains(out, "目标序号=50") {
				t.Fatalf("终点目标漂移: %s", out)
			}
			// 追平轮询把服务端的已发送水位更新到目标；这一行不能停在结束抓取时的旧值（R-09b 遗留的缺口 M32）。
			if mode == "fixed_target" && !strings.Contains(out, "scale 服务端 目标序号=50 追平后已发送序号=50 目标减已发送=0") {
				t.Fatalf("服务端行的最终已发送没有随轮询更新: %s", out)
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
	if code == 0 || !strings.Contains(out, "metrics 读取失败：") {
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

// 起点抓取晚 300 毫秒才返回（R-09b 遗留的缺口 M14）：T0 是抓取完成的时刻。这期间流照常发帧，
// 帧不能算进窗口；偏移行如实印出起点抓取的偏移。窗口内事件数对照桩自己记的「抓取返回之后发出」的帧数。
func TestScaleWindowStartsAfterStartScrapeDone(t *testing.T) {
	scenario, code, out, _ := runScaleScenario(t, "start_scrape_delay", 1, 500*time.Millisecond, 300*time.Millisecond)
	scenario.mu.Lock()
	before, inWindow := scenario.sentBefore, scenario.sentIn
	scenario.mu.Unlock()
	if code != 0 {
		t.Fatalf("起点抓取变慢不应判失败: %d %s", code, out)
	}
	parts := regexp.MustCompile(`起点=\[(-?[\d.]+),0\]s`).FindStringSubmatch(out)
	if parts == nil {
		t.Fatalf("缺抓取偏移行: %s", out)
	}
	if offset, _ := strconv.ParseFloat(parts[1], 64); offset > -0.25 {
		t.Fatalf("T0 应是起点抓取完成的时刻，起点抓取的偏移却读成 %.3f 秒: %s", offset, out)
	}
	if before < 50 {
		t.Fatalf("桩在抓取期间只发了 %d 帧，这一例分不出 T0 取在哪里", before)
	}
	got := eventCountOf(t, lineStarting(out, "scale 客户端 1 实收序号="))
	if inWindow-got > 5 || got-inWindow > 5 {
		t.Fatalf("窗口内事件 %d 条，桩在 T0 之后发出 %d 条（抓取期间另有 %d 条）: %s", got, inWindow, before, out)
	}
}

// 预热阶段的帧不能算进窗口内事件数（R-09b 遗留的缺口 M17）：帧全部发在起点抓取返回之前，
// 窗口里一条都没有，必须判失败。
func TestScaleWindowIgnoresWarmupFramesInEventCount(t *testing.T) {
	scenario, code, out, _ := runScaleScenario(t, "warmup_only", 1, 300*time.Millisecond, 300*time.Millisecond)
	scenario.mu.Lock()
	before, inWindow := scenario.sentBefore, scenario.sentIn
	scenario.mu.Unlock()
	if code == 0 || !strings.Contains(out, "压测期间没有事件。") {
		t.Fatalf("预热帧被算进了窗口内事件数（窗口内 %d 条、预热 %d 条）: %d %s", inWindow, before, code, out)
	}
	if before < 50 || inWindow != 0 {
		t.Fatalf("桩没有把帧都发在预热阶段: 预热 %d、窗口内 %d", before, inWindow)
	}
}

// subscribed 的回放水位小于开跑前读到的游标，必须判失败（R-09b 遗留的缺口 M16）。
func TestScaleWindowRejectsLowReplayWatermark(t *testing.T) {
	_, code, out, _ := runScaleScenario(t, "replay_low", 1, 200*time.Millisecond, 250*time.Millisecond)
	if code == 0 || !strings.Contains(out, "订阅 1 subscribed 回放水位无效。") {
		t.Fatalf("回放水位低于游标未判失败: %d %s", code, out)
	}
}

func lineStarting(out, prefix string) string {
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, prefix) {
			return line
		}
	}
	return ""
}

// eventCountOf 读出逐路汇总行末尾「窗口事件数=N」的 N。
func eventCountOf(t *testing.T, line string) int {
	t.Helper()
	mark := "窗口事件数="
	i := strings.LastIndex(line, mark)
	if i < 0 {
		t.Fatalf("汇总行缺事件数：%s", line)
	}
	n, err := strconv.Atoi(line[i+len(mark):])
	if err != nil {
		t.Fatalf("汇总行的事件数读不出：%s", line)
	}
	return n
}
