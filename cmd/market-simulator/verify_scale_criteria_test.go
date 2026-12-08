package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// R-13 判据 C1 到 C8 的失败桩，编号与判据、变异同号（评审定稿见 r13r14-20261204/ROUND2-FINAL.md）。
// C8 是原有的「收到事件 p95 小于 1 秒」，按每路口径判定；W1 对应原有的「写入 p95 小于 250 毫秒」。
// 每个桩只让一条判据不满足，断言退出码非零、失败文案指向那一条、其余判据没有被牵连、判据行的通过状态与失败句一致。

// criteriaStub 在健康路径上满足全部判据，各字段用来制造一条判据的失败。字段在起跑前设好，运行中只读。
// 第 n 次 /metrics 从 1 起算：1 是起点抓取，2 是结束抓取，之后是宽限里的基线与轮询。
// 第 n 次 /status 从 1 起算：1 是开跑前读游标，采样从第 2 次起。
type criteriaStub struct {
	mu           sync.Mutex
	metricHits   int
	statusHits   int
	streams      int
	ended        bool
	endedAt      time.Time
	startedAt    time.Time // 起点抓取（第 1 次 /metrics）的时刻
	started      chan struct{}
	sent         int64
	committed    int64                                       // 水位与追平目标；0 表示 50
	followStream bool                                        // 水位取已经发出去的最大序号，长窗口里客户端总能追平
	commits      func(n int) uint64                          // 第 n 次 /metrics 的提交计数；nil 用 stubCommitCount
	slowWrites   bool                                        // 提交直方图里每 10 次有 1 次落在 (0.25, 0.5] 秒
	metricCode   func(n int) int                             // 非 0 时这次 /metrics 以该状态码失败，不返回正文
	metricDelay  func(n int) time.Duration                   // 第 n 次 /metrics 的延时
	graceHang    bool                                        // 第 3 次 /metrics 起挂起不返回
	kicks        func(n int) int64                           // nil 为 0
	dbErrors     func(n int) int64                           // nil 为 0
	noCounters   bool                                        // 不输出两行计数
	state        func(n int) string                          // nil 为 running；返回空串时不带 state 字段
	sample       func(n int) (delay time.Duration, code int) // 第 n 次 /status 的延时与状态码，0 表示 200
	readyCode    int                                         // 结束抓取之后 /readyz 的状态码，0 表示 200
	readyHang    bool                                        // 结束抓取之后 /readyz 挂起
	eventEvery   time.Duration                               // 事件间隔，0 表示 2 毫秒
	sparseClient int                                         // 这一路的事件改用 sparseEvery；-1 表示没有
	sparseEvery  time.Duration
	slowClient   int // 这一路的每批 60 条里扣住 6 条 2 秒再放（真实延迟，不回填时间戳）；-1 表示没有
	// 预算断言用的四个开关（测试席的关闭条件）。
	streamHang   bool          // /v1/stream 的握手一直不返回，订阅一直不就绪
	noSubscribed bool          // 握手成功，但确认帧一帧也不来
	startHang    bool          // 第 1 次 /metrics（起点抓取）一直不返回
	cursorHang   bool          // 第 1 次 /status（开跑前读游标）一直不返回
	futureStamp  time.Duration // 事件时间戳比发出时刻晚这么多，制造时钟倒挂样本
	noMillis     bool          // 事件的 generated_at 只到秒，第一条事件就被判「缺少毫秒」
	badStamp     bool          // 事件的 generated_at 有毫秒但不是合法时间，验收器解析不了
	onSample     func(n int)   // 第 n 次 /status 的通知，在处理器里调用
}

func newCriteriaStub() *criteriaStub {
	return &criteriaStub{started: make(chan struct{}), sparseClient: -1, slowClient: -1}
}

func (s *criteriaStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/readyz":
		s.mu.Lock()
		ended := s.ended
		s.mu.Unlock()
		switch {
		case !ended:
			w.WriteHeader(http.StatusOK)
		case s.readyHang:
			<-r.Context().Done()
		case s.readyCode != 0:
			w.WriteHeader(s.readyCode)
		default:
			w.WriteHeader(http.StatusOK)
		}
	case strings.HasSuffix(r.URL.Path, "/status"):
		s.mu.Lock()
		s.statusHits++
		n := s.statusHits
		s.mu.Unlock()
		if s.cursorHang && n == 1 {
			<-r.Context().Done()
			return
		}
		if s.onSample != nil {
			s.onSample(n)
		}
		// 第 1 次是开跑前读游标，不是采样，故障只加在采样上。
		if s.sample != nil && n >= 2 {
			delay, code := s.sample(n)
			if code != 0 {
				http.Error(w, "stub sample failure", code)
				return
			}
			if delay > 0 {
				select {
				case <-time.After(delay):
				case <-r.Context().Done():
					return
				}
			}
		}
		state := "running"
		if s.state != nil {
			state = s.state(n)
		}
		body := map[string]any{"last_event_seq": "1", "logical_tick": "1"}
		if state != "" {
			body["state"] = state
		}
		writeStubJSON(w, body)
	case r.URL.Path == "/metrics":
		s.mu.Lock()
		s.metricHits++
		n := s.metricHits
		if n == 2 {
			s.ended, s.endedAt = true, time.Now()
		}
		if n == 1 {
			s.startedAt = time.Now()
			close(s.started)
		}
		level := s.committed
		if level == 0 {
			level = 50
		}
		if s.followStream && n >= 2 {
			level = s.sent
		}
		s.mu.Unlock()
		if s.metricCode != nil {
			if code := s.metricCode(n); code != 0 {
				http.Error(w, "stub metrics failure", code)
				return
			}
		}
		if s.startHang && n == 1 {
			<-r.Context().Done()
			return
		}
		if s.graceHang && n >= 3 {
			<-r.Context().Done()
			return
		}
		if s.metricDelay != nil {
			if delay := s.metricDelay(n); delay > 0 {
				select {
				case <-time.After(delay):
				case <-r.Context().Done():
					return
				}
			}
		}
		count := stubCommitCount(n)
		if s.commits != nil {
			count = s.commits(n)
		}
		var kicks, dbErrors int64
		if s.kicks != nil {
			kicks = s.kicks(n)
		}
		if s.dbErrors != nil {
			dbErrors = s.dbErrors(n)
		}
		hist := histogramTextWithCount(count)
		if s.slowWrites {
			hist = slowWriteHist(count)
		}
		fmt.Fprint(w, hist)
		fmt.Fprintf(w, "market_event_last_committed %d\nmarket_event_last_dispatched %d\n", level, level)
		if !s.noCounters {
			fmt.Fprintf(w, "market_stream_disconnects_total %d\nmarket_db_errors_total %d\n", kicks, dbErrors)
		}
		for _, name := range scaleTables {
			fmt.Fprintf(w, "market_db_table_bytes{table=%q} 1\n", name)
		}
	case r.URL.Path == "/v1/stream":
		s.stream(w, r)
	default:
		http.NotFound(w, r)
	}
}

// slowWriteHist 生成每 10 次提交有 1 次落在 (0.25, 0.5] 秒的合法直方图：窗口增量里超过 5% 的提交写入超过 250 毫秒，
// p95 落在 0.5 这一档。
func slowWriteHist(n uint64) string {
	fast := n - (n+9)/10
	var b strings.Builder
	for _, bound := range []string{"0.01", "0.025", "0.05", "0.1", "0.25"} {
		fmt.Fprintf(&b, "market_tick_commit_seconds_bucket{le=%q} %d\n", bound, fast)
	}
	for _, bound := range []string{"0.5", "1", "2", "+Inf"} {
		fmt.Fprintf(&b, "market_tick_commit_seconds_bucket{le=%q} %d\n", bound, n)
	}
	fmt.Fprintf(&b, "market_tick_commit_seconds_count %d\n", n)
	return b.String()
}

// stream 在起点抓取完成之后按节拍发连续事件，直到验收器断开。
func (s *criteriaStub) stream(w http.ResponseWriter, r *http.Request) {
	if s.streamHang {
		// 握手一直不返回，订阅一直不就绪，验收器在窗口前时限到期时判失败。
		<-r.Context().Done()
		return
	}
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer conn.CloseNow()
	readDone := make(chan struct{})
	go func() { defer close(readDone); _, _, _ = conn.Read(r.Context()) }()
	if s.noSubscribed {
		// 握手之后连接已经交给处理器，请求上下文不再随对端断开而取消；等读返回，也就是等验收器断开。
		// 等 r.Context().Done() 的话这里永远等不到，每次跑都留下这个处理器和这条连接。
		<-readDone
		return
	}
	s.mu.Lock()
	s.streams++
	index := s.streams - 1
	s.mu.Unlock()
	write := func(body any) bool {
		raw, _ := json.Marshal(body)
		ctx, cancel := context.WithTimeout(r.Context(), time.Second)
		defer cancel()
		return conn.Write(ctx, websocket.MessageText, raw) == nil
	}
	if !write(map[string]any{"type": "subscribed", "market_id": "stub", "replay_until_seq": "1"}) {
		return
	}
	select {
	case <-s.started:
	case <-readDone:
		return
	}
	event := func(seq int64, stamp time.Time) bool {
		generated := stamp.UTC().Format("2006-01-02T15:04:05.000Z07:00")
		switch {
		case s.noMillis:
			generated = stamp.UTC().Format("2006-01-02T15:04:05Z07:00")
		case s.badStamp:
			generated = "2026-13-45T25:00:00.000Z"
		}
		body := map[string]any{"type": "trade", "event_seq": strconv.FormatInt(seq, 10), "generated_at": generated}
		if !write(body) {
			return false
		}
		s.mu.Lock()
		s.sent = seq
		s.mu.Unlock()
		return true
	}
	if index == s.slowClient {
		// 每批 60 条：54 条立刻发，6 条扣 2 秒再放，时间戳都是批次开始时刻。一批耗时 2 秒，密度每秒 30 条，
		// 其中一成延迟 2 秒：这一路的 p95 是 2 秒，合并值被其余各路稀释后过不了线。
		// 第一批等窗口开始之后再发。窗口的起点是起点抓取完成，而流在起点抓取到达时就放开，
		// 头一批的几十条会跟 T0 抢先后，窗口内事件数在 120 到 174 之间摆（门槛 150，带竞态重复跑会偶发不足）。
		select {
		case <-time.After(100 * time.Millisecond):
		case <-readDone:
			return
		case <-r.Context().Done():
			return
		}
		for base := int64(2); ; base += 60 {
			stamp := time.Now()
			var i int64
			for ; i < 54; i++ {
				if !event(base+i, stamp) {
					return
				}
			}
			select {
			case <-time.After(2 * time.Second):
			case <-readDone:
				return
			case <-r.Context().Done():
				return
			}
			for ; i < 60; i++ {
				if !event(base+i, stamp) {
					return
				}
			}
		}
	}
	every := s.eventEvery
	if index == s.sparseClient {
		every = s.sparseEvery
	}
	if every <= 0 {
		every = 2 * time.Millisecond
	}
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for seq := int64(2); ; seq++ {
		if !event(seq, time.Now().Add(s.futureStamp)) {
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
}

func criteriaOptions() scaleOptions {
	return scaleOptions{window: 500 * time.Millisecond, clients: 2, catch: 500 * time.Millisecond, grace: 500 * time.Millisecond}
}

func runCriteria(t *testing.T, stub *criteriaStub, opt scaleOptions) (int, string, time.Duration) {
	t.Helper()
	srv := httptest.NewServer(stub)
	defer srv.Close()
	var out strings.Builder
	start := time.Now()
	code := verifyScaleRun(srv.URL, "stub", &out, opt)
	return code, out.String(), time.Since(start)
}

// expectFailure 断言这一桩按指定的判据判失败：退出码非零，失败文案逐字是那一条，
// 且没有别的判据跟着失败（except 里列出的例外除外）。
func expectFailure(t *testing.T, name, out string, code int, criterion, message string, except ...string) {
	t.Helper()
	if !strings.Contains(out, "\n"+message+"\n") {
		t.Fatalf("%s：没有按预期报出「%s」。输出：\n%s", name, message, out)
	}
	expectNoCollateral(t, name, out, code, append([]string{criterion}, except...)...)
}

// 失败句的前缀与判据行编号的对应，其余判据两处同名。
var rowOfCriterion = map[string]string{"收到事件": "每路收到p95", "写入": "写入p95"}

// expectNoCollateral 断言退出码非零，且只有列出的判据不通过：失败句与判据行两处都查。
// 判据行的通过状态必须与失败句一致，不能一行写着「通过」、下面又报同一条的失败。
func expectNoCollateral(t *testing.T, name, out string, code int, failed ...string) {
	t.Helper()
	if code == 0 {
		t.Fatalf("%s：退出码 0，应非零。输出：\n%s", name, out)
	}
	if len(failed) == 0 {
		t.Fatalf("%s：没有列出预期不通过的判据", name)
	}
	failedRows := make([]string, 0, len(failed))
	for _, c := range failed {
		if row, ok := rowOfCriterion[c]; ok {
			c = row
		}
		failedRows = append(failedRows, c)
	}
	criteria := []string{"C1", "C2", "C3", "C4", "C5", "C6", "C7", "收到事件", "写入"}
	for _, line := range strings.Split(out, "\n") {
		for _, c := range criteria {
			if strings.HasPrefix(line, c+" ") && !containsString(failed, c) {
				t.Fatalf("%s：判据 %s 被牵连失败：%s\n输出：\n%s", name, c, line, out)
			}
		}
		fields := strings.Fields(strings.TrimPrefix(line, "scale 判据 "))
		if len(fields) < 2 || !strings.HasSuffix(fields[len(fields)-1], "通过") {
			continue
		}
		state := fields[len(fields)-1]
		if containsString(failedRows, fields[0]) != (state == "不通过") {
			t.Fatalf("%s：判据行的通过状态与失败句不一致：%s\n输出：\n%s", name, line, out)
		}
	}
}

func containsString(items []string, want string) bool {
	for _, item := range items {
		if item == want {
			return true
		}
	}
	return false
}

func lineWith(out, prefix string) (string, bool) {
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, prefix) {
			return line, true
		}
	}
	return "", false
}

// 门槛的算术：60 秒窗口的几个数与判据句一致；C1 按实测区间算，追平拖长时门槛跟着涨；
// 10 秒窗口加 2 秒宽限要 12 次，九成只要 11 次（判别桩 S1b 的依据）。
func TestScaleNeed(t *testing.T) {
	cases := []struct {
		ratio, span, every float64
		want               int
	}{
		{scaleCommitRatio, 62.8, 1, 60},
		{scaleCommitRatio, 63.0, 1, 60},
		{scaleCommitRatio, 63.3, 1, 61},
		{scaleCommitRatio, 11.9, 1, 12},
		{scaleCommitRatio, 3.8, 1, 4},
		{scaleSampleRatio, 60, 1, 57},
		{scaleSampleRatio, 1, 0.015, 64},
		{scaleEventsPerSec, 60, 1, 1500},
		{scaleEventsPerSec, 0.5, 1, 13},
		{0.5, 11.9, 1, 6},
	}
	for _, tc := range cases {
		if got := scaleNeed(tc.ratio, tc.span, tc.every); got != tc.want {
			t.Fatalf("scaleNeed(%v, %v, %v) = %d，应为 %d", tc.ratio, tc.span, tc.every, got, tc.want)
		}
	}
	if scaleAdvance != 2 || scaleRequestP95 != 0.1 {
		t.Fatalf("门槛常量被改动：前进 %d，请求 p95 %v", scaleAdvance, scaleRequestP95)
	}
}

// S1c 的算术：60 秒窗口加 3 秒宽限、每秒一次提交时门槛是 60 次。下面的数按「停摆期间一次提交也没有」算。
// 停摆跨过窗口末（Tend 前 3 秒到后 1 秒）：窗口里 57 次，宽限里再 2 次。只量到 Tend 的写法要 57 次，会放过；
// 量到宽限结束是 59 次，不到 60，判失败。同样 4 秒停摆落在窗口中段：窗口里 56 次，宽限里 3 次，同样失败。健康时是窗口里 59 次加宽限里 3 次。
// 实跑的桩是 TestScaleCriteriaS1cStraddleStub。
func TestScaleCriteriaS1cStraddleArithmetic(t *testing.T) {
	need := scaleNeed(scaleCommitRatio, 62.9, 1)
	if need != 60 {
		t.Fatalf("60 秒窗口加 3 秒宽限的门槛应为 60，实际 %d", need)
	}
	for _, tc := range []struct {
		name          string
		window, grace int
	}{
		{"跨窗口末 4 秒", 57, 2},
		{"中段 4 秒", 56, 3},
	} {
		if got := tc.window + tc.grace; got >= need {
			t.Fatalf("%s：区间内 %d 次不应过线（门槛 %d）", tc.name, got, need)
		}
	}
	if healthy := 59 + 3; healthy < need {
		t.Fatalf("健康时 %d 次应过线（门槛 %d）", healthy, need)
	}
}

// 视角如实写：验收器在主机上跑时印「视角=主机」，在容器里跑时印「视角=容器」。
func TestScalePerspectiveLabel(t *testing.T) {
	_, out, _ := runCriteria(t, newCriteriaStub(), criteriaOptions())
	want := "视角=主机 "
	if _, err := os.Stat("/.dockerenv"); err == nil {
		want = "视角=容器 "
	}
	if !strings.Contains(out, want) {
		t.Fatalf("视角标签不如实，应含「%s」。输出：\n%s", want, out)
	}
}

// 健康路径：全部判据都满足，退出 0，每条判据一行，都是「通过」。
func TestScaleCriteriaHealthyPasses(t *testing.T) {
	code, out, _ := runCriteria(t, newCriteriaStub(), criteriaOptions())
	if code != 0 {
		t.Fatalf("健康路径退出码 %d。输出：\n%s", code, out)
	}
	for _, want := range []string{
		"scale 判据 C1 区间内提交数 实测=",
		"scale 判据 C2 踢除与数据库错误 实测=踢除0 数据库错误0 门槛=都是0 通过",
		"scale 判据 C3 状态采样 实测=成功1次 非running0 缺state0 门槛=成功1次 都是running 通过",
		"scale 判据 C4 结束时就绪 实测=200 门槛=200 通过",
		"scale 判据 C5 追平后前进 实测=",
		"scale 判据 C6 请求质量 实测=错误0次 p95=",
		"scale 判据 C7 事件密度 实测=最少第",
		"scale 判据 每路收到p95 ",
		"scale 只记录 起点已提交=",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("判据行缺「%s」。输出：\n%s", want, out)
		}
	}
	if strings.Contains(out, " 不通过\n") || strings.Contains(out, "\nC") {
		t.Fatalf("健康路径报了判据失败。输出：\n%s", out)
	}
}

// S1（C1）：窗口里一次提交都没有，写入端停摆而读路径正常。窗口 3 秒加宽限 1 秒，区间门槛 4 次。
func TestScaleCriteriaS1NoCommits(t *testing.T) {
	stub := newCriteriaStub()
	stub.commits = func(n int) uint64 {
		if n <= 3 {
			return 0
		}
		return 3
	}
	code, out, _ := runCriteria(t, stub, scaleOptions{window: 3 * time.Second, clients: 2, catch: time.Second, grace: time.Second, sampleEvery: 150 * time.Millisecond})
	expectFailure(t, "S1", out, code, "C1", "C1 计量区间内提交数不足：3 次，门槛 4 次。")
}

// S1b（C1 的判别桩，数据库席）：10 秒窗口里只有 9 次提交，九成五判失败，九成会放过去。
// 宽限 2 秒里按每秒一次前进 2 次，C5 通过，只有 C1 不通过。要真跑 12 秒，-short 时跳过。
// 采样间隔 0.5 秒：20 个样本、门槛 19 次，留一次余量（每秒一采时门槛正好等于样本数，没有余量）。
func TestScaleCriteriaS1bDiscriminatesRatio(t *testing.T) {
	if testing.Short() {
		t.Skip("-short：12 秒的慢用例")
	}
	stub := newCriteriaStub()
	stub.followStream = true
	stub.committed = 1
	stub.commits = func(n int) uint64 {
		switch {
		case n == 1:
			return 0
		case n <= 3:
			return 9
		}
		stub.mu.Lock()
		waited := time.Since(stub.endedAt)
		stub.mu.Unlock()
		advance := 0
		for _, mark := range []time.Duration{500 * time.Millisecond, 1500 * time.Millisecond} {
			if waited >= mark {
				advance++
			}
		}
		return uint64(9 + advance)
	}
	code, out, _ := runCriteria(t, stub, scaleOptions{window: 10 * time.Second, clients: 1, catch: time.Second, grace: 2 * time.Second, sampleEvery: 500 * time.Millisecond})
	expectFailure(t, "S1b", out, code, "C1", "C1 计量区间内提交数不足：11 次，门槛 12 次。")
}

// S1c（C1）：停摆跨过窗口末。10 秒窗口里提交 10 次，只量到 Tend 的写法按 9.5 秒要 10 次，会放过；
// 宽限 4.5 秒里再提交 2 次，量到宽限结束约 14.3 秒要 14 次，只有 12 次，判不通过。
// 同样长度的停摆落在窗口中段是 S1b。要真跑 14.5 秒，-short 时跳过。
func TestScaleCriteriaS1cStraddleStub(t *testing.T) {
	if testing.Short() {
		t.Skip("-short：14.5 秒的慢用例")
	}
	stub := newCriteriaStub()
	stub.commits = func(n int) uint64 {
		switch {
		case n == 1:
			return 0
		case n <= 3:
			return 10
		}
		return 12
	}
	code, out, _ := runCriteria(t, stub, scaleOptions{window: 10 * time.Second, clients: 1, catch: time.Second, grace: 4500 * time.Millisecond, sampleEvery: 500 * time.Millisecond})
	expectFailure(t, "S1c", out, code, "C1", "C1 计量区间内提交数不足：12 次，门槛 14 次。")
}

// S1d（C1 的门槛按实测秒数算）：事件每 25 毫秒一条，客户端到 Tend 后约 5.6 秒才追平，计量区间约 11 秒，门槛 11 次。
// 写入端每秒一次、窗口里漏了 2 次，区间里共 9 到 10 次：按实测区间判不通过；
// 只按「窗口加宽限」的 5.5 秒算门槛是 6 次，会放过去。要真跑 11 秒，-short 时跳过。
func TestScaleCriteriaS1dThresholdFollowsMeasuredInterval(t *testing.T) {
	if testing.Short() {
		t.Skip("-short：11 秒的慢用例")
	}
	stub := newCriteriaStub()
	stub.committed = 345
	stub.eventEvery = 25 * time.Millisecond
	stub.commits = func(n int) uint64 {
		if n == 1 {
			return 0
		}
		stub.mu.Lock()
		since := time.Since(stub.startedAt).Seconds()
		stub.mu.Unlock()
		// 提交落在每秒的 0.2 秒处；窗口里 2.2 秒、3.2 秒那两次漏掉。
		ticks := int64(math.Floor(since-0.2)) + 1
		if ticks < 0 {
			ticks = 0
		}
		if since >= 2.2 {
			ticks--
		}
		if since >= 3.2 {
			ticks--
		}
		return uint64(ticks)
	}
	code, out, _ := runCriteria(t, stub, scaleOptions{window: 3 * time.Second, clients: 1, catch: 8 * time.Second, grace: 2500 * time.Millisecond, sampleEvery: 250 * time.Millisecond})
	expectNoCollateral(t, "S1d", out, code, "C1")
	parts := regexp.MustCompile(`C1 计量区间内提交数不足：(\d+) 次，门槛 (\d+) 次。`).FindStringSubmatch(out)
	if parts == nil {
		t.Fatalf("S1d：C1 应按实测区间报提交数不足。输出：\n%s", out)
	}
	count, need := parts[1], parts[2]
	if need != "11" || count != "9" && count != "10" {
		t.Fatalf("S1d：门槛应跟着实测区间涨到 11 次、提交 9 到 10 次，实际 %s 次对门槛 %s 次。输出：\n%s", count, need, out)
	}
}

// S2（C2）：区间里数据库错误加 1。
func TestScaleCriteriaS2DBErrors(t *testing.T) {
	stub := newCriteriaStub()
	stub.dbErrors = func(n int) int64 {
		if n >= 3 {
			return 1
		}
		return 0
	}
	code, out, _ := runCriteria(t, stub, criteriaOptions())
	expectFailure(t, "S2", out, code, "C2", "C2 区间内踢除 0 路，数据库错误加 1。")
}

// S2b（C2）：全部客户端达标之后服务端踢除一路。那时读错误已被豁免，只有计数看得见。
func TestScaleCriteriaS2bKickAfterTarget(t *testing.T) {
	stub := newCriteriaStub()
	stub.kicks = func(n int) int64 {
		if n >= 3 {
			return 1
		}
		return 0
	}
	code, out, _ := runCriteria(t, stub, criteriaOptions())
	expectFailure(t, "S2b", out, code, "C2", "C2 区间内踢除 1 路，数据库错误加 0。")
}

// S2c（C2）：/metrics 缺计数器行，必须判「缺失」，不能当成 0。
func TestScaleCriteriaS2cMissingCounters(t *testing.T) {
	stub := newCriteriaStub()
	stub.noCounters = true
	code, out, _ := runCriteria(t, stub, criteriaOptions())
	expectFailure(t, "S2c", out, code, "C2", "C2 起点抓取里缺踢除或数据库错误计数。")
	if !strings.Contains(out, "实测=踢除缺失 数据库错误缺失 ") {
		t.Fatalf("S2c：判据行应印「缺失」。输出：\n%s", out)
	}
}

// S2d（C2）：终值小于起值，是区间内的服务端重启，不能钳成 0。
func TestScaleCriteriaS2dCountersRegress(t *testing.T) {
	stub := newCriteriaStub()
	stub.dbErrors = func(n int) int64 {
		if n == 1 {
			return 5
		}
		return 0
	}
	code, out, _ := runCriteria(t, stub, criteriaOptions())
	expectFailure(t, "S2d", out, code, "C2", "C2 计数回退，区间内服务端重启。")
}

// S3（C3）：窗口里一次成功采样的状态是 paused。
func TestScaleCriteriaS3NotRunning(t *testing.T) {
	stub := newCriteriaStub()
	stub.state = func(n int) string {
		if n == 2 {
			return "paused"
		}
		return "running"
	}
	code, out, _ := runCriteria(t, stub, criteriaOptions())
	expectFailure(t, "S3", out, code, "C3", "C3 状态不是 running：1 次采样是别的状态，0 次缺 state。")
}

// S3b（C3）：成功采样缺 state 字段。
func TestScaleCriteriaS3bStateMissing(t *testing.T) {
	stub := newCriteriaStub()
	stub.state = func(int) string { return "" }
	code, out, _ := runCriteria(t, stub, criteriaOptions())
	expectFailure(t, "S3b", out, code, "C3", "C3 状态不是 running：0 次采样是别的状态，1 次缺 state。")
}

// S3c（C3、C6）：整窗采样都失败。空过方向：没有样本时状态判据不能跟着空过。
func TestScaleCriteriaS3cAllSamplesFail(t *testing.T) {
	stub := newCriteriaStub()
	stub.sample = func(int) (time.Duration, int) { return 0, 500 }
	code, out, _ := runCriteria(t, stub, criteriaOptions())
	expectFailure(t, "S3c", out, code, "C3", "C3 成功采样不足：0 次，门槛 1 次；不成功 1 次。", "C6")
	if !strings.Contains(out, "\nC6 请求错误 1 次。\n") {
		t.Fatalf("S3c：采样失败应同时是请求错误。输出：\n%s", out)
	}
}

// S3d（C3、C6）：4.5 秒窗口里 1 秒那次采样一直不返回，2 秒后撞上单次时限，算请求错误；
// 之后 3 秒、4 秒两次照常，成功 3 次。真实的 60 秒窗口里读路径停 4 秒会留下两次超时、成功 56 次，同样低于门槛 57。
func TestScaleCriteriaS3dSamplingStall(t *testing.T) {
	stub := newCriteriaStub()
	stub.sample = func(n int) (time.Duration, int) {
		if n == 3 {
			return 10 * time.Second, 0
		}
		return 0, 0
	}
	code, out, elapsed := runCriteria(t, stub, scaleOptions{window: 4500 * time.Millisecond, clients: 2, catch: 500 * time.Millisecond, grace: 500 * time.Millisecond})
	expectFailure(t, "S3d", out, code, "C3", "C3 成功采样不足：3 次，门槛 5 次；不成功 1 次。", "C6")
	if !strings.Contains(out, "\nC6 请求错误 1 次。\n") {
		t.Fatalf("S3d：采样超时应同时是请求错误。输出：\n%s", out)
	}
	if elapsed > 6*time.Second {
		t.Fatalf("S3d：耗时 %s，超出预期。输出：\n%s", elapsed, out)
	}
}

// S3e（C3、C6）：2.5 秒窗口里 1 秒那次采样挂到窗口结束才被取消。到窗口结束已等了 1.5 秒，
// 超过「挂满 1 秒才算不成功」的线，算不成功；成功只剩 1 次。读路径挂死就是这个形态。
func TestScaleCriteriaS3eSampleHungToWindowEnd(t *testing.T) {
	stub := newCriteriaStub()
	stub.sample = func(n int) (time.Duration, int) {
		if n == 3 {
			return 10 * time.Second, 0
		}
		return 0, 0
	}
	code, out, elapsed := runCriteria(t, stub, scaleOptions{window: 2500 * time.Millisecond, clients: 2, catch: 500 * time.Millisecond, grace: 500 * time.Millisecond})
	expectFailure(t, "S3e", out, code, "C3", "C3 成功采样不足：1 次，门槛 3 次；不成功 1 次。", "C6")
	if !strings.Contains(out, "\nC6 请求错误 1 次。\n") {
		t.Fatalf("S3e：挂到窗口结束的采样在 C6 这边也应记成请求错误。输出：\n%s", out)
	}
	if elapsed > 4*time.Second {
		t.Fatalf("S3e：耗时 %s，超出预期。输出：\n%s", elapsed, out)
	}
}

// S3f（C3、C6 的例外）：2.5 秒窗口里 2 秒那次采样挂到窗口结束被取消，到窗口结束只等了 0.5 秒，
// 两边都不算：成功 2 次、不成功 0 次。2.5 秒按每秒一采本来就不满门槛 3 次，C3 仍不通过，这里只看「不成功 0 次」。
func TestScaleCriteriaS3fSampleCancelledAtWindowEndNotCounted(t *testing.T) {
	stub := newCriteriaStub()
	stub.sample = func(n int) (time.Duration, int) {
		if n == 4 {
			return 10 * time.Second, 0
		}
		return 0, 0
	}
	code, out, _ := runCriteria(t, stub, scaleOptions{window: 2500 * time.Millisecond, clients: 2, catch: 500 * time.Millisecond, grace: 500 * time.Millisecond})
	expectFailure(t, "S3f", out, code, "C3", "C3 成功采样不足：2 次，门槛 3 次；不成功 0 次。")
}

// S4（C4）：窗口结束时 /readyz 返回 503。
func TestScaleCriteriaS4NotReadyAtEnd(t *testing.T) {
	stub := newCriteriaStub()
	stub.readyCode = 503
	code, out, _ := runCriteria(t, stub, criteriaOptions())
	expectFailure(t, "S4", out, code, "C4", "C4 窗口结束时未就绪：/readyz 503。")
}

// S4b（C4）：窗口结束时 /readyz 挂起。探测有自己的 1 秒时限，文案分「超时或错误」。
func TestScaleCriteriaS4bReadyHangsAtEnd(t *testing.T) {
	stub := newCriteriaStub()
	stub.readyHang = true
	code, out, elapsed := runCriteria(t, stub, scaleOptions{window: 500 * time.Millisecond, clients: 2, catch: 3 * time.Second, grace: time.Second})
	expectFailure(t, "S4b", out, code, "C4", "C4 窗口结束时未就绪：/readyz 超时或错误。")
	if elapsed > 3*time.Second {
		t.Fatalf("S4b：就绪探测的时限没有约束住，耗时 %s。输出：\n%s", elapsed, out)
	}
}

// S5（C5）：结束抓取之后写入端停摆，宽限里提交计数一次也不前进。
func TestScaleCriteriaS5WriterStopsAfterWindow(t *testing.T) {
	stub := newCriteriaStub()
	stub.commits = func(n int) uint64 {
		if n <= 2 {
			return stubCommitCount(n)
		}
		return 10
	}
	code, out, _ := runCriteria(t, stub, criteriaOptions())
	expectFailure(t, "S5", out, code, "C5", "C5 追平后写入端没有继续前进：宽限 0.5 秒内提交计数只前进 0 次，门槛 2 次。")
}

// S5b（C5）：停摆前恰好再提交 1 次。优雅停机时在途的那一步就是这样，只看「至少前进 1」会误过。
func TestScaleCriteriaS5bExactlyOneAdvance(t *testing.T) {
	stub := newCriteriaStub()
	stub.commits = func(n int) uint64 {
		// 结束抓取与宽限的基线都是 10，之后一直是 11：宽限里恰好只再提交 1 次。
		if n <= 3 {
			return min(stubCommitCount(n), 10)
		}
		return 11
	}
	code, out, _ := runCriteria(t, stub, criteriaOptions())
	expectFailure(t, "S5b", out, code, "C5", "C5 追平后写入端没有继续前进：宽限 0.5 秒内提交计数只前进 1 次，门槛 2 次。")
}

// S5c（C5）：追平后写入端短暂停顿、不到 1 秒就恢复，必须通过。
func TestScaleCriteriaS5cShortStallRecovers(t *testing.T) {
	stub := newCriteriaStub()
	stub.metricDelay = func(n int) time.Duration {
		if n == 4 {
			return 400 * time.Millisecond
		}
		return 0
	}
	code, out, _ := runCriteria(t, stub, scaleOptions{window: 500 * time.Millisecond, clients: 2, catch: 500 * time.Millisecond, grace: time.Second})
	if code != 0 {
		t.Fatalf("S5c：短暂停顿后恢复被判失败（退出码 %d）。输出：\n%s", code, out)
	}
	if !strings.Contains(out, "门槛=2次 通过") {
		t.Fatalf("S5c：C5 应通过。输出：\n%s", out)
	}
}

// S5d（C5）：宽限的截止从追平结束起算，不从基线读回起算（开发席的条件）。基线读回慢了 300 毫秒，
// 提交计数要到追平后 700 毫秒才前进；宽限 600 毫秒，必须判失败。
func TestScaleCriteriaS5dGraceCountsFromCatchUp(t *testing.T) {
	stub := newCriteriaStub()
	stub.metricDelay = func(n int) time.Duration {
		if n == 3 {
			return 300 * time.Millisecond
		}
		return 0
	}
	stub.commits = func(n int) uint64 {
		if n == 1 {
			return 0
		}
		if n <= 4 {
			return 10
		}
		return 20
	}
	code, out, _ := runCriteria(t, stub, scaleOptions{window: 500 * time.Millisecond, clients: 2, catch: 500 * time.Millisecond, grace: 600 * time.Millisecond})
	expectFailure(t, "S5d", out, code, "C5", "C5 追平后写入端没有继续前进：宽限 0.6 秒内提交计数只前进 0 次，门槛 2 次。")
}

// S5e（C5）：宽限里提交计数倒退，是追平之后的服务端重启。C1 量的是同一段，一起判不通过。
func TestScaleCriteriaS5eCountRegressInGrace(t *testing.T) {
	stub := newCriteriaStub()
	stub.commits = func(n int) uint64 {
		if n <= 3 {
			return stubCommitCount(n)
		}
		return 15
	}
	code, out, _ := runCriteria(t, stub, criteriaOptions())
	expectFailure(t, "S5e", out, code, "C5", "C5 追平后写入端没有继续前进：宽限 0.5 秒内有读取失败或计数回退，见「scale 宽限」各行。", "C1")
}

// S5f（C5，三席的从严口径）：宽限里已经前进 10 次、够数之后轮询读取失败，仍判失败：区间的末尾没有量到，C1 一起不通过。
func TestScaleCriteriaS5fReadFailsAfterEnoughAdvance(t *testing.T) {
	stub := newCriteriaStub()
	stub.commits = func(n int) uint64 {
		if n == 3 {
			return 10
		}
		return 20
	}
	stub.metricCode = func(n int) int {
		if n >= 5 {
			return http.StatusServiceUnavailable
		}
		return 0
	}
	code, out, elapsed := runCriteria(t, stub, criteriaOptions())
	expectFailure(t, "S5f", out, code, "C5", "C5 追平后写入端没有继续前进：宽限 0.5 秒内有读取失败或计数回退，见「scale 宽限」各行。", "C1")
	// 真正HTTP失败发生在宽限截止前，前进已够数也不能豁免；仍受整跑预算约束。
	// 余量取 0.25 秒：提前的 HTTP 失败立刻返回，整跑不应超过窗口加追平加宽限加这一点余量。
	if limit := criteriaOptions().window + criteriaOptions().catch + criteriaOptions().grace + 250*time.Millisecond; elapsed > limit {
		t.Fatalf("S5f：耗时 %s，超出窗口加追平加宽限加 0.25 秒（上限 %s）。输出：\n%s", elapsed, limit, out)
	}
}

// S6（C6）：两次采样停 120 毫秒，超过默认的 0.1 秒门槛，其余照常，只让 C6 不通过。
// 采样间隔取 150 毫秒：慢的一次不吞后面的节拍，C3 的样本数不受影响（间隔更短时一次慢采样会吞掉好几个节拍，
// C3 先不通过）。3 秒里 20 个样本；p95 是最近秩法，n 个样本要有 n − ⌈0.95n⌉ + 1 个慢样本才越线，20 个要 2 个。
func TestScaleCriteriaS6RequestP95(t *testing.T) {
	stub := newCriteriaStub()
	stub.sample = func(n int) (time.Duration, int) {
		if n == 8 || n == 16 {
			return 120 * time.Millisecond, 0
		}
		return 0, 0
	}
	code, out, _ := runCriteria(t, stub, scaleOptions{window: 3 * time.Second, clients: 2, catch: time.Second, grace: time.Second, sampleEvery: 150 * time.Millisecond})
	expectFailure(t, "S6", out, code, "C6", "C6 请求 p95 达到 0.100 秒。")
}

// S6b（C6）：只有 1 次采样超过门槛，必须通过，只留下记录。20 个样本要有 2 个慢样本才越线，60 个要 4 个。
func TestScaleCriteriaS6bOneSlowSamplePasses(t *testing.T) {
	stub := newCriteriaStub()
	stub.sample = func(n int) (time.Duration, int) {
		if n == 12 {
			return 120 * time.Millisecond, 0
		}
		return 0, 0
	}
	code, out, _ := runCriteria(t, stub, scaleOptions{window: 3 * time.Second, clients: 2, catch: time.Second, grace: time.Second, sampleEvery: 150 * time.Millisecond})
	if code != 0 {
		t.Fatalf("S6b：单个慢采样被判失败（退出码 %d）。输出：\n%s", code, out)
	}
	if !strings.Contains(out, " 最慢=0.12") {
		t.Fatalf("S6b：应记下最慢一次成功采样。输出：\n%s", out)
	}
}

// W1（写入 p95，原有的门槛）：窗口增量的提交里一成写入超过 250 毫秒，p95 落在 0.5 秒这一档。
func TestScaleCriteriaW1SlowWrites(t *testing.T) {
	stub := newCriteriaStub()
	stub.slowWrites = true
	code, out, _ := runCriteria(t, stub, criteriaOptions())
	expectFailure(t, "W1", out, code, "写入", "写入 p95 达到 250 毫秒。")
}

// S7（C7）：事件密度不足。两路都是每 50 毫秒一条，0.5 秒窗口里约 10 条，门槛 13 条。
func TestScaleCriteriaS7SparseEvents(t *testing.T) {
	stub := newCriteriaStub()
	stub.eventEvery = 50 * time.Millisecond
	stub.committed = 12
	code, out, _ := runCriteria(t, stub, criteriaOptions())
	line, _ := lineWith(out, "C7 事件密度不足：")
	expectFailure(t, "S7", out, code, "C7", line)
	checkSparseLine(t, "S7", line)
}

// S7b（C7）：只有一路密度低，另一路正常。
func TestScaleCriteriaS7bOneSparseClient(t *testing.T) {
	stub := newCriteriaStub()
	stub.sparseClient, stub.sparseEvery = 1, 50*time.Millisecond
	stub.committed = 12
	code, out, _ := runCriteria(t, stub, criteriaOptions())
	line, _ := lineWith(out, "C7 事件密度不足：")
	expectFailure(t, "S7b", out, code, "C7", line)
	checkSparseLine(t, "S7b", line)
}

func checkSparseLine(t *testing.T, name, line string) {
	t.Helper()
	const mark = "路窗口内 "
	got, err := strconv.Atoi(line[strings.Index(line, mark)+len(mark) : strings.Index(line, " 条，")])
	if err != nil || got >= 13 || !strings.HasPrefix(line, "C7 事件密度不足：第 ") {
		t.Fatalf("%s：失败文案应带路号、实际条数与门槛：%s", name, line)
	}
}

// S8（C8，每路收到 p95）：一路每批 60 条里有 6 条被扣 2 秒再放，这一路的 p95 是 2 秒；
// 共三路，合并值里慢样本只占约 3.3%，被稀释后过不了线（两路时正好压在 5% 边界上，不采用）。
// 要真跑 6 秒，-short 时跳过。
func TestScaleCriteriaS8OneSlowClient(t *testing.T) {
	if testing.Short() {
		t.Skip("-short：6 秒的慢用例")
	}
	stub := newCriteriaStub()
	stub.slowClient = 1
	code, out, elapsed := runCriteria(t, stub, scaleOptions{window: 6 * time.Second, clients: 3, catch: time.Second, grace: 500 * time.Millisecond})
	if code == 0 {
		t.Fatalf("S8：单路变慢仍退出 0（合并 p95 被稀释）。输出：\n%s", out)
	}
	line, ok := lineWith(out, "收到事件 p95 达到 1 秒：第 ")
	if !ok || !strings.Contains(line, " 路 2.0") {
		t.Fatalf("S8：应按每路口径报出变慢的那一路。输出：\n%s", out)
	}
	expectNoCollateral(t, "S8", out, code, "收到事件")
	if elapsed > 9*time.Second {
		t.Fatalf("S8：耗时 %s，超出预期。输出：\n%s", elapsed, out)
	}
}

// 宽限里的读取挂起：受宽限截止约束，C5 判失败；C1 量不到区间末尾、C2 没有终值，一起不通过；
// 整跑在「窗口加追平加宽限」内收场。
func TestScaleCriteriaGraceHangEndsWithinGrace(t *testing.T) {
	stub := newCriteriaStub()
	stub.graceHang = true
	code, out, elapsed := runCriteria(t, stub, scaleOptions{window: 300 * time.Millisecond, clients: 2, catch: 300 * time.Millisecond, grace: 400 * time.Millisecond})
	expectFailure(t, "宽限挂起", out, code, "C5", "C5 追平后写入端没有继续前进：宽限 0.4 秒内有读取失败或计数回退，见「scale 宽限」各行。", "C1", "C2")
	if !strings.Contains(out, "\nC2 终值读不到。\n") || !strings.Contains(out, "\nC1 宽限里读不到提交计数或计数回退，量不到宽限结束，见「scale 宽限」各行。\n") {
		t.Fatalf("宽限挂起：C1 与 C2 应一起报读不到。输出：\n%s", out)
	}
	// 预算断言的余量是 0.2 秒，小于单次读数时限 1 秒：宽限里的读数若只受自己的时限约束，整跑会多拖约 0.6 秒（变异 M14）。
	if elapsed > 1200*time.Millisecond {
		t.Fatalf("宽限挂起：耗时 %s，超出窗口加追平加宽限加 0.2 秒（上限 1.2 秒）。输出：\n%s", elapsed, out)
	}
}

// 没追平的那条路径：能量到的判据照常一行一条列出，量不到宽限的 C5 印「未评估」，然后以追平失败收场。
// 整跑在追平截止前后收场，不进宽限；C5 那一行的状态是「不通过」，不能印成「通过」。
func TestScaleCriteriaNotCaughtStillListsJudgements(t *testing.T) {
	stub := newCriteriaStub()
	stub.committed = 1000000
	opt := criteriaOptions()
	code, out, elapsed := runCriteria(t, stub, opt)
	if code == 0 || !strings.Contains(out, "结束后 0.5 秒内没有追平。") {
		t.Fatalf("没追平仍退出 %d。输出：\n%s", code, out)
	}
	for _, want := range []string{"scale 判据 C1 区间内提交数 实测=", "scale 判据 C5 追平后前进 实测=未评估（没有追平） 门槛=2次 不通过", "scale 判据 C4 结束时就绪 实测=200"} {
		if !strings.Contains(out, want) {
			t.Fatalf("没追平的路径缺「%s」。输出：\n%s", want, out)
		}
	}
	if strings.Contains(out, "\nC1 ") {
		t.Fatalf("没追平时 C1 只量到 Tend，数字够就不该另报失败。输出：\n%s", out)
	}
	if limit := opt.window + opt.catch + opt.grace; elapsed > limit {
		t.Fatalf("没追平：耗时 %s，应在追平截止前后收场、不进宽限（上限 %s）。输出：\n%s", elapsed, limit, out)
	}
}

// D1：读者出错时先打印这一路的实收、目标、完成标记与两个时刻，再打印失败原因。
// 追平阶段缺号：结束抓取已完成，目标固定为 50，出错时刻相对 Tend。两路并发拨号，不按路号断言。
func TestScaleCriteriaD1DiagnosticsAfterTarget(t *testing.T) {
	_, code, out, _ := runScaleScenario(t, "catch_gap", 2, 200*time.Millisecond, 300*time.Millisecond)
	if code == 0 {
		t.Fatalf("追平阶段缺号仍退出 0。输出：\n%s", out)
	}
	diag, ok := lineWith(out, "scale 客户端 ")
	if !ok || !strings.Contains(diag, "诊断 ") {
		t.Fatalf("缺诊断行。输出：\n%s", out)
	}
	for _, want := range []string{"实收序号=11 ", "目标序号=50 ", "完成=否 ", "完成时刻=- ", "出错时刻=Tend+"} {
		if !strings.Contains(diag, want) {
			t.Fatalf("诊断行缺「%s」：%s", want, diag)
		}
	}
	if strings.Index(out, diag) > strings.Index(out, "序号不连续。") {
		t.Fatalf("诊断行应在失败原因之前。输出：\n%s", out)
	}
}

// D1：窗口开始之前出错时目标还没定，诊断行印「未定」，时刻印「Tend未定」。两路并发拨号，不按路号断言。
func TestScaleCriteriaD1DiagnosticsBeforeTarget(t *testing.T) {
	_, code, out, _ := runScaleScenario(t, "warmup_gap", 2, 200*time.Millisecond, 300*time.Millisecond)
	if code == 0 {
		t.Fatalf("预热阶段缺号仍退出 0。输出：\n%s", out)
	}
	diag, ok := lineWith(out, "scale 客户端 ")
	if !ok || !strings.Contains(diag, "诊断 ") {
		t.Fatalf("缺诊断行。输出：\n%s", out)
	}
	for _, want := range []string{"目标序号=未定 ", "完成=否 ", "出错时刻=Tend未定"} {
		if !strings.Contains(diag, want) {
			t.Fatalf("诊断行缺「%s」：%s", want, diag)
		}
	}
}

// 窗口前共用10秒；总预算是窗口前、窗口、追平、宽限四段之和，默认78秒。
func TestScaleBudgetArithmetic(t *testing.T) {
	opt := scaleOptions{}.withDefaults()
	if opt.window != 60*time.Second || opt.catch != 5*time.Second || opt.grace != 3*time.Second || opt.clients != 10 {
		t.Fatalf("默认选项被改动：窗口 %s，追平 %s，宽限 %s，订阅 %d 路", opt.window, opt.catch, opt.grace, opt.clients)
	}
	if got := opt.budget(); got != 78*time.Second || got > 80*time.Second {
		t.Fatalf("默认总预算应为78秒且不超过80秒，实际 %s", got)
	}
	if scalePrepareTimeout+opt.window+opt.catch+opt.grace > opt.budget() {
		t.Fatal("四段之和超出总预算")
	}
}

// subscribeFailureLines 列出输出里以「订阅 N 」开头的失败句所在的行。
// 订阅挂住由窗口前的截止统一收场，这时不应另有订阅失败句。
func subscribeFailureLines(out string) []string {
	var lines []string
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "订阅 ") {
			lines = append(lines, line)
		}
	}
	return lines
}

// budgetOptions 是预算用例的选项：窗口与追平都很短，整跑的时长几乎全是那 10 秒的窗口前时限，耗时的断言才分得清这个时限是多少。
func budgetOptions() scaleOptions {
	return scaleOptions{window: 200 * time.Millisecond, clients: 2, catch: 200 * time.Millisecond, grace: 200 * time.Millisecond}
}

// expectWithinBudget 断言窗口前阶段恰好用满窗口前时限（不是总预算）：短于它说明提前退出了，长于它说明有路径不受这个时限约束。
func expectWithinBudget(t *testing.T, name string, elapsed time.Duration, opt scaleOptions, out string) {
	t.Helper()
	limit := scalePrepareTimeout
	if elapsed < limit-500*time.Millisecond || elapsed > limit+3*time.Second {
		t.Fatalf("%s：耗时 %s，应在窗口前时限 %s 上下（下限少 0.5 秒，上限多 3 秒）。输出：\n%s", name, elapsed, limit, out)
	}
}

// 订阅一直不就绪（预算断言）：拨号挂住，或者握手成功但确认帧一直不来。判定失败，并在窗口前时限内收场。
// 这条路径原先完全没有用例。两个场景各真跑 10 秒，-short 时跳过；彼此并行，也和另外两条 10 秒的用例并行。
func TestScaleBudgetSubscribeNeverReady(t *testing.T) {
	if testing.Short() {
		t.Skip("-short：10 秒的慢用例")
	}
	t.Parallel()
	for _, tc := range []struct {
		name string
		set  func(s *criteriaStub)
	}{
		{"拨号挂住", func(s *criteriaStub) { s.streamHang = true }},
		{"收不到确认帧", func(s *criteriaStub) { s.noSubscribed = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stub := newCriteriaStub()
			tc.set(stub)
			code, out, elapsed := runCriteria(t, stub, budgetOptions())
			if code == 0 {
				t.Fatalf("订阅一直不就绪仍退出 0。输出：\n%s", out)
			}
			if !strings.Contains(out, "scale 窗口前超时 阶段=订阅确认") || !strings.Contains(out, "已确认=0/2") {
				t.Fatalf("订阅挂起应统一输出阶段及确认路数：%s", out)
			}
			if strings.Contains(out, "scale T0=") {
				t.Fatalf("订阅没有全部就绪就开了窗口。输出：\n%s", out)
			}
			if lines := subscribeFailureLines(out); len(lines) > 0 {
				t.Fatalf("订阅挂起由窗口前截止统一收场，不应另有订阅失败句：%q。输出：\n%s", lines, out)
			}
			expectWithinBudget(t, tc.name, elapsed, budgetOptions(), out)
		})
	}
}

// 起点抓取挂住（预算断言）：判定「窗口前超时，阶段=起点抓取」，在窗口前时限内收场。真跑 10 秒，-short 时跳过；和另外几条并行。
func TestScaleBudgetStartScrapeHangs(t *testing.T) {
	if testing.Short() {
		t.Skip("-short：10 秒的慢用例")
	}
	t.Parallel()
	stub := newCriteriaStub()
	stub.startHang = true
	code, out, elapsed := runCriteria(t, stub, budgetOptions())
	if code == 0 || !strings.Contains(out, "scale 窗口前超时 阶段=起点抓取") {
		t.Fatalf("起点抓取挂住：应报「scale 窗口前超时 阶段=起点抓取」，退出码 %d。输出：\n%s", code, out)
	}
	if strings.Contains(out, "scale T0=") {
		t.Fatalf("起点抓取没有返回就开了窗口。输出：\n%s", out)
	}
	expectWithinBudget(t, "起点抓取挂住", elapsed, budgetOptions(), out)
}

// 开跑前读游标挂住（预算断言）：判定「窗口前超时，阶段=读取游标」，在窗口前时限内收场。真跑 10 秒，-short 时跳过；和另外几条并行。
func TestScaleBudgetCursorHangs(t *testing.T) {
	if testing.Short() {
		t.Skip("-short：10 秒的慢用例")
	}
	t.Parallel()
	stub := newCriteriaStub()
	stub.cursorHang = true
	code, out, elapsed := runCriteria(t, stub, budgetOptions())
	if code == 0 || !strings.Contains(out, "scale 窗口前超时 阶段=读取游标") {
		t.Fatalf("读游标挂住：应报「scale 窗口前超时 阶段=读取游标」，退出码 %d。输出：\n%s", code, out)
	}
	if strings.Contains(out, "scale T0=") {
		t.Fatalf("读不到游标就开了窗口。输出：\n%s", out)
	}
	expectWithinBudget(t, "读游标挂住", elapsed, budgetOptions(), out)
}

// scaleLockedBuffer 是带锁的输出缓冲：验收器在主控协程里写，桩的处理器在别的协程里读。
type scaleLockedBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *scaleLockedBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *scaleLockedBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// T0 那一行是真实负例的注入人计时用的，必须在窗口一开始就写出：首次采样到达桩的那一刻，输出里已经有这一行。
// 挪到结束抓取之后再写，判据都还过得去，只有这里抓得住。
func TestScaleT0LinePrintedBeforeFirstSample(t *testing.T) {
	var buf scaleLockedBuffer
	stub := newCriteriaStub()
	var sampled, sawT0 atomic.Bool
	stub.onSample = func(n int) {
		if n == 2 {
			sampled.Store(true)
			sawT0.Store(strings.Contains(buf.String(), "scale T0="))
		}
	}
	srv := httptest.NewServer(stub)
	defer srv.Close()
	code := verifyScaleRun(srv.URL, "stub", &buf, criteriaOptions())
	if code != 0 {
		t.Fatalf("健康路径退出码 %d。输出：\n%s", code, buf.String())
	}
	if !sampled.Load() {
		t.Fatalf("桩没有收到采样，这一例分不出 T0 行的时机。输出：\n%s", buf.String())
	}
	if !sawT0.Load() {
		t.Fatalf("首次采样时 T0 行还没有写出。输出：\n%s", buf.String())
	}
}

// 时钟倒挂样本只记录、不判定，但要数对：全部事件的时间戳都比发出时刻晚 1 秒时，窗口内每条事件都是一个倒挂样本。
func TestScaleClockSkewSamplesCounted(t *testing.T) {
	stub := newCriteriaStub()
	stub.futureStamp = time.Second
	code, out, _ := runCriteria(t, stub, criteriaOptions())
	if code != 0 {
		t.Fatalf("时钟倒挂只记录，不应判失败（退出码 %d）。输出：\n%s", code, out)
	}
	line, ok := lineWith(out, "scale 只记录 ")
	if !ok {
		t.Fatalf("缺只记录行。输出：\n%s", out)
	}
	parts := regexp.MustCompile(`时钟倒挂样本=(\d+)`).FindStringSubmatch(line)
	if parts == nil {
		t.Fatalf("只记录行里没有时钟倒挂样本数：%s", line)
	}
	skewed, err := strconv.Atoi(parts[1])
	if err != nil {
		t.Fatalf("时钟倒挂样本数读不出：%s", line)
	}
	events := eventCountOf(t, lineStarting(out, "scale 客户端 1 实收序号=")) + eventCountOf(t, lineStarting(out, "scale 客户端 2 实收序号="))
	if skewed == 0 || skewed != events {
		t.Fatalf("时钟倒挂样本应为窗口内事件数 %d，实际 %d。输出：\n%s", events, skewed, out)
	}
}
