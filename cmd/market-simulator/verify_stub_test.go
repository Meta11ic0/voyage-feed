package main

import (
	"context"
	"encoding/json"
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

// 失败桩的窗口与追平时限取 500 毫秒量级：窗口只须保证客户端读到事件，失败与否由桩的数据决定。
// 10 毫秒级窗口在 CPU 负载下会在拨号完成前结束，误报「压测期间没有事件」。
const (
	stubWindow = 500 * time.Millisecond
	stubCatch  = 500 * time.Millisecond
	// 桩测试里追平后的宽限：读到截止为止，不再提前结束，所以给短一点。
	stubGrace = 300 * time.Millisecond
)

func TestSmokeStubNormal(t *testing.T) {
	_, stderr := runStub(t, "normal", func(base string, stderr io.Writer) int {
		return verifySmokeWithin(base, "stub", stderr, 3*time.Second)
	})
	if !strings.Contains(stderr, "smoke 通过") || !strings.Contains(stderr, "对照=trade") {
		t.Fatalf("摘要：%s", stderr)
	}
}

func TestSmokeStubTickOnly(t *testing.T) {
	_, stderr := runStub(t, "tick-only", func(base string, stderr io.Writer) int {
		code := verifySmokeWithin(base, "stub", stderr, 350*time.Millisecond)
		if code == 0 {
			t.Fatal("只动时钟时应失败")
		}
		return code
	})
	if !strings.Contains(stderr, "水位没有同时上涨。") {
		t.Fatalf("stderr：%s", stderr)
	}
}

func TestSmokeStubInvalidOrDecreasingWatermark(t *testing.T) {
	for mode, want := range map[string]string{
		"invalid-start-tick": "status 水位无效。",
		"invalid-next-seq":   "status 水位无效。",
		"tick-retreat":       "status 水位回退。",
		"seq-retreat":        "status 水位回退。",
	} {
		t.Run(mode, func(t *testing.T) {
			code, stderr := runStub(t, mode, func(base string, stderr io.Writer) int {
				return verifySmokeWithin(base, "stub", stderr, 3*time.Second)
			})
			if code == 0 || !strings.Contains(stderr, want) {
				t.Fatalf("exit %d stderr %s", code, stderr)
			}
		})
	}
}

func TestSmokeStubRetainedHistory(t *testing.T) {
	stub := &feedStub{mode: "normal"}
	var mu sync.Mutex
	var cursors []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/status"):
			mu.Lock()
			stub.statusHits++
			hit := stub.statusHits
			mu.Unlock()
			tick, seq := "1", "3"
			if hit > 1 {
				tick, seq = "2", "4"
			}
			writeStubJSON(w, map[string]string{"logical_tick": tick, "last_event_seq": seq, "first_retained_seq": "3"})
			return
		case strings.HasSuffix(r.URL.Path, "/events") && r.URL.Query().Get("limit") == "5":
			after := r.URL.Query().Get("after_seq")
			mu.Lock()
			cursors = append(cursors, after)
			mu.Unlock()
			if after != "3" {
				writeStubExpired(w, "4")
				return
			}
		}
		stub.ServeHTTP(w, r)
	}))
	defer srv.Close()
	var stderr strings.Builder
	code := verifySmokeWithin(srv.URL, "stub", &stderr, 3*time.Second)
	mu.Lock()
	defer mu.Unlock()
	if code != 0 || strings.Join(cursors, ",") != "2,3" {
		t.Fatalf("exit %d cursors %v stderr %s", code, cursors, &stderr)
	}
}

func TestSmokeHistoryRetryBound(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   int
		boundary func(after int) string
		attempts int
	}{
		{"advancing boundary", http.StatusGone, func(after int) string { return strconv.Itoa(after + 2) }, 4},
		{"unchanged boundary", http.StatusGone, func(after int) string { return strconv.Itoa(after + 1) }, 1},
		{"invalid boundary", http.StatusGone, func(int) string { return "invalid" }, 1},
		{"non-410 error", http.StatusServiceUnavailable, nil, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			attempts := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				attempts++
				mu.Unlock()
				if tc.boundary == nil {
					w.WriteHeader(tc.status)
					return
				}
				after, _ := strconv.Atoi(r.URL.Query().Get("after_seq"))
				writeStubExpired(w, tc.boundary(after))
			}))
			defer srv.Close()
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			err := smokeHistory(ctx, srv.URL, "5")
			mu.Lock()
			defer mu.Unlock()
			if err == nil || attempts != tc.attempts {
				t.Fatalf("attempts %d, err %v", attempts, err)
			}
		})
	}
}

func writeStubExpired(w http.ResponseWriter, retained string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusGone)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{
		"code": "cursor_expired", "details": map[string]string{"first_retained_seq": retained},
	}})
}

func TestSmokeStubSkipReplay(t *testing.T) {
	_, stderr := runStub(t, "skip-replay", func(base string, stderr io.Writer) int {
		code := verifySmokeWithin(base, "stub", stderr, 3*time.Second)
		if code == 0 {
			t.Fatal("补发跳号时应失败")
		}
		return code
	})
	if !strings.Contains(stderr, "快照后首条序号不连续。") {
		t.Fatalf("stderr：%s", stderr)
	}
}

func TestSmokeStubSkipReconnect(t *testing.T) {
	_, stderr := runStub(t, "skip-reconnect", func(base string, stderr io.Writer) int {
		code := verifySmokeWithin(base, "stub", stderr, 3*time.Second)
		if code == 0 {
			t.Fatal("重连跳号时应失败")
		}
		return code
	})
	if !strings.Contains(stderr, "重连首条序号不连续。") {
		t.Fatalf("stderr：%s", stderr)
	}
}

func TestScaleStubNormal(t *testing.T) {
	_, stderr := runStub(t, "scale", func(base string, stderr io.Writer) int {
		return verifyScaleRun(base, "stub", stderr, scaleOptions{grace: stubGrace, window: 700 * time.Millisecond, clients: 2, catch: 300 * time.Millisecond})
	})
	for _, part := range []string{"视角=", "nproc=", "mem_total=", "cgroup_memory=", "目标减实收=", "表 market_events 字节=", "成功采样数=", "写入p95上限="} {
		if !strings.Contains(stderr, part) {
			t.Fatalf("缺少 %s：%s", part, stderr)
		}
	}
}

func TestScaleStubSkipsFirst(t *testing.T) {
	_, stderr := runStub(t, "scale-skip", func(base string, stderr io.Writer) int {
		code := verifyScaleRun(base, "stub", stderr, scaleOptions{grace: stubGrace, window: 2 * time.Second, clients: 2, catch: 200 * time.Millisecond})
		if code == 0 {
			t.Fatal("压测首条跳号时应失败")
		}
		return code
	})
	if !strings.Contains(stderr, "压测首条序号不连续。") {
		t.Fatalf("stderr：%s", stderr)
	}
}

func TestHistWindow(t *testing.T) {
	bounds := append([]float64(nil), commitHistBounds[:]...)
	start := histSnap{Bounds: bounds, Counts: make([]uint64, len(bounds)), Count: 0}
	if _, _, kind := histWindow(start, start); kind != "empty" {
		t.Fatalf("空窗口 %s", kind)
	}
	restart := histSnap{Bounds: bounds, Counts: []uint64{0, 0, 0, 0, 0, 0, 0, 0, 1}, Count: 1}
	if _, _, kind := histWindow(restart, start); kind != "restart" {
		t.Fatalf("回退窗口 %s", kind)
	}
	end := histSnap{Bounds: bounds, Counts: []uint64{0, 0, 0, 1, 10, 10, 10, 10, 10}, Count: 10}
	if p95, total, kind := histWindow(start, end); kind != "ok" || total != 10 || p95 != 0.25 {
		t.Fatalf("p95=%v total=%d kind=%s", p95, total, kind)
	}
}

// startStub 起一个指定模式的桩，用例结束时关闭；返回桩本身，供用例回看桩内计数。
func startStub(t *testing.T, mode string) (*feedStub, string) {
	t.Helper()
	stub := &feedStub{mode: mode}
	srv := httptest.NewServer(stub)
	t.Cleanup(srv.Close)
	return stub, srv.URL
}

// runStub 起桩跑一次验收，带回退出码与输出；normal 与 scale 两个正常模式必须以 0 退出。
func runStub(t *testing.T, mode string, run func(string, io.Writer) int) (int, string) {
	t.Helper()
	_, base := startStub(t, mode)
	var buf strings.Builder
	code := run(base, &buf)
	if mode == "normal" || mode == "scale" {
		if code != 0 {
			t.Fatalf("exit %d stderr %s", code, buf.String())
		}
	}
	return code, buf.String()
}

type feedStub struct {
	mode       string
	mu         sync.Mutex
	statusHits int
	metricHits int
	wsHits     int
	events     map[int64]map[string]any
}

func (s *feedStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/readyz":
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	case strings.HasSuffix(r.URL.Path, "/status"):
		s.mu.Lock()
		s.statusHits++
		hit := s.statusHits
		s.mu.Unlock()
		if s.mode == "scale-samplehang2" && hit == 3 {
			// 第一次 /status 是开跑前读游标；采样器在 0 秒和 1 秒各发一次。
			// 这里让 1 秒那次采样挂起不返回，直到验收结束窗口、取消请求。
			select {
			case <-r.Context().Done():
			case <-time.After(20 * time.Second):
			}
			return
		}
		tick, seq, broken := s.nextStatus()
		if broken {
			http.Error(w, "stub sample failure", http.StatusInternalServerError)
			return
		}
		writeStubJSON(w, map[string]any{"logical_tick": tick, "last_event_seq": seq, "first_retained_seq": "1", "state": "running"})
	case strings.HasSuffix(r.URL.Path, "/snapshot"):
		writeStubJSON(w, map[string]any{
			"as_of_seq": "4",
			"items":     []any{map[string]any{"symbol": "D14001F4649BOP", "last_price_cents": "100"}},
		})
	case strings.HasSuffix(r.URL.Path, "/events"):
		after, _ := strconv.ParseInt(r.URL.Query().Get("after_seq"), 10, 64)
		items := make([]any, 0, 5)
		for seq := after + 1; seq <= after+5; seq++ {
			body := s.event(seq)
			if s.mode == "defect-turnover" {
				// 只让 REST 侧的成交额偏离 WS 帧，制造 11 字段对照失败。
				diverged := map[string]any{}
				for k, v := range body {
					diverged[k] = v
				}
				diverged["turnover_cents"] = "99999"
				body = diverged
			}
			items = append(items, body)
		}
		writeStubJSON(w, map[string]any{"items": items})
	case strings.HasSuffix(r.URL.Path, "/sectors") || strings.HasSuffix(r.URL.Path, "/bars"):
		writeStubJSON(w, map[string]any{"items": []any{}})
	case r.URL.Path == "/metrics":
		s.writeMetrics(w, r)
	case r.URL.Path == "/v1/stream":
		s.stream(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (s *feedStub) nextStatus() (tick, seq string, broken bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// 采样失败模式：首读起点成功。scale-sample500 其后每次采样都返回 500；scale-sample500once 只让第一次采样失败。
	if s.mode == "scale-sample500" && s.statusHits > 1 || s.mode == "scale-sample500once" && s.statusHits == 3 {
		return "", "", true
	}
	if s.mode == "scale" || s.mode == "scale-skip" {
		return "8", "20", false
	}
	if s.statusHits == 1 {
		if s.mode == "invalid-start-tick" {
			return "-1", "1", false
		}
		return "1", "1", false
	}
	switch s.mode {
	case "tick-only":
		return "2", "1", false
	case "invalid-next-seq":
		return "3", "1e4", false
	case "tick-retreat":
		return "0", "4", false
	case "seq-retreat":
		return "3", "0", false
	}
	return "3", "4", false
}

func (s *feedStub) writeMetrics(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.metricHits++
	n := s.metricHits
	s.mu.Unlock()
	if s.mode == "scale-metricshang" && n > 1 || s.mode == "scale-pollhang" && n > 2 {
		// 窗口后的指标读取挂起不返回，只等请求被取消：验收须靠自己的时限收场。
		select {
		case <-r.Context().Done():
		case <-time.After(30 * time.Second):
		}
		return
	}
	filled := stubCommitCount(n)
	w.Header().Set("Content-Type", "text/plain")
	var b strings.Builder
	if s.mode == "scale-p95flat" && n > 1 {
		// 末取时把 0.25 桶也填满：窗口差值 p95 恰落 0.25 桶（等于门槛）。
		b.WriteString("market_tick_commit_seconds_bucket{le=\"0.01\"} 0\n")
		b.WriteString("market_tick_commit_seconds_bucket{le=\"0.025\"} 0\n")
		b.WriteString("market_tick_commit_seconds_bucket{le=\"0.05\"} 0\n")
		b.WriteString("market_tick_commit_seconds_bucket{le=\"0.1\"} 0\n")
		b.WriteString("market_tick_commit_seconds_bucket{le=\"0.25\"} 10\n")
		b.WriteString("market_tick_commit_seconds_bucket{le=\"0.5\"} 10\n")
		b.WriteString("market_tick_commit_seconds_bucket{le=\"1\"} 10\n")
		b.WriteString("market_tick_commit_seconds_bucket{le=\"2\"} 10\n")
		b.WriteString("market_tick_commit_seconds_bucket{le=\"+Inf\"} 10\nmarket_tick_commit_seconds_count 10\n")
		s.writeGauge(&b, n)
		for _, name := range scaleTables {
			b.WriteString("market_db_table_bytes{table=\"" + name + "\"} 1\n")
		}
		_, _ = w.Write([]byte(b.String()))
		return
	}
	if s.mode == "scale-nogauge" && n > 1 {
		// 末取缺水位行：判失败。
		b.WriteString("market_tick_commit_seconds_bucket{le=\"+Inf\"} 10\nmarket_tick_commit_seconds_count 10\n")
		b.WriteString("# EOF\n")
		_, _ = w.Write([]byte(b.String()))
		return
	}
	if s.mode == "scale-pollhist" && n > 2 {
		// 追平轮询的响应带一份更大的直方图（计数落在 0.25 桶）：写入 p95 必须仍取窗口末那一次抓取。
		// 计数随读取次数前进，判据 C5 在这个模式里也能看到提交计数在涨。
		count := 100 + 10*(n-3)
		var poll strings.Builder
		for _, bound := range []string{"0.01", "0.025", "0.05", "0.1"} {
			poll.WriteString("market_tick_commit_seconds_bucket{le=\"" + bound + "\"} 0\n")
		}
		for _, bound := range []string{"0.25", "0.5", "1", "2", "+Inf"} {
			poll.WriteString("market_tick_commit_seconds_bucket{le=\"" + bound + "\"} " + strconv.Itoa(count) + "\n")
		}
		poll.WriteString("market_tick_commit_seconds_count " + strconv.Itoa(count) + "\n")
		s.writeGauge(&poll, n)
		for _, name := range scaleTables {
			poll.WriteString("market_db_table_bytes{table=\"" + name + "\"} 4096\n")
		}
		_, _ = io.WriteString(w, poll.String())
		return
	}
	for _, bound := range []string{"0.01", "0.025", "0.05"} {
		b.WriteString("market_tick_commit_seconds_bucket{le=\"" + bound + "\"} 0\n")
	}
	for _, bound := range []string{"0.1", "0.25", "0.5", "1", "2", "+Inf"} {
		b.WriteString("market_tick_commit_seconds_bucket{le=\"" + bound + "\"} " + strconv.FormatUint(filled, 10) + "\n")
	}
	b.WriteString("market_tick_commit_seconds_count " + strconv.FormatUint(filled, 10) + "\n")
	s.writeGauge(&b, n)
	for _, name := range scaleTables {
		b.WriteString("market_db_table_bytes{table=\"" + name + "\"} 4096\n")
	}
	text := b.String()
	if n > 1 && strings.HasPrefix(s.mode, "scale-hist-") {
		text = histogramCorruption(strings.TrimPrefix(s.mode, "scale-hist-"), text)
	}
	_, _ = io.WriteString(w, text)
}

// writeGauge 写出已提交、已发送两行水位。第 2 次读取起是窗口后的读取，各失败模式在此制造偏离。
func (s *feedStub) writeGauge(b *strings.Builder, n int) {
	committed, dispatched := "30", "30"
	switch s.mode {
	case "scale-nocatch":
		// 窗口后已发送水位始终落后：追平必然超时。
		dispatched = "20"
	case "scale-pollhist":
		// 窗口末已发送落后 10，迫使进入追平轮询；第 3 次读取起已发送到达目标 40。
		if n > 2 {
			committed, dispatched = "50", "40"
		} else {
			committed, dispatched = "40", "30"
		}
	case "scale-rising":
		// 窗口末已发送落后 10，须进入追平轮询；此后每次读取已提交再涨 10，已发送停在窗口末的已提交 40。
		if n > 2 {
			committed, dispatched = strconv.Itoa(20+10*n), "40"
		} else {
			committed, dispatched = "40", "30"
		}
	case "scale-pollhang", "scale-pollgaugetext":
		// 窗口末取值同上，迫使进入追平轮询；轮询期的读取分别挂起、水位行非数字。
		if n > 2 && s.mode == "scale-pollgaugetext" {
			committed, dispatched = "abc", "abc"
		} else {
			committed, dispatched = "40", "30"
		}
	case "scale-gaugezero":
		committed, dispatched = "0", "0"
	case "scale-gaugeneg":
		dispatched = "-1"
	case "scale-gaugetext":
		// 已发送行非数字：解析失败置 ok=false，已发送取零值，三子里只有「缺失」这一子命中。
		dispatched = "abc"
	case "scale-gaugemissing":
		// 只缺已发送的数值行，留一行 TYPE 说明：按「正文里有这个名字」判断存在的写法会被说明行糊弄过去。
		b.WriteString("market_event_last_committed " + committed + "\n# TYPE market_event_last_dispatched gauge\n" + stubCounters)
		return
	}
	b.WriteString("market_event_last_committed " + committed + "\nmarket_event_last_dispatched " + dispatched + "\n" + stubCounters)
}

func (s *feedStub) stream(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer conn.CloseNow()
	after, _ := strconv.ParseInt(r.URL.Query().Get("after_seq"), 10, 64)
	s.mu.Lock()
	s.wsHits++
	hits := s.wsHits
	mode := s.mode
	s.mu.Unlock()
	start := after + 1
	if mode == "skip-replay" && hits == 1 {
		start = after + 2
	}
	if mode == "skip-reconnect" && hits > 1 {
		start = after + 2
	}
	if mode == "scale-skip" {
		start = after + 2
	}
	errc := make(chan struct{}, 1)
	go func() {
		for {
			if _, _, err := conn.Read(context.Background()); err != nil {
				errc <- struct{}{}
				return
			}
		}
	}()
	if strings.HasPrefix(mode, "scale") {
		raw, _ := json.Marshal(map[string]any{"type": "subscribed", "market_id": "stub", "replay_until_seq": strconv.FormatInt(after, 10)})
		if err := conn.Write(r.Context(), websocket.MessageText, raw); err != nil {
			return
		}
		ticker := time.NewTicker(2 * time.Millisecond)
		defer ticker.Stop()
		for i := 0; i < 50; i++ {
			seq := start + int64(i)
			if mode == "scale-midskip" && i >= 2 {
				seq++
			}
			raw, _ := json.Marshal(s.event(seq))
			writeCtx, cancel := context.WithTimeout(r.Context(), time.Second)
			err := conn.Write(writeCtx, websocket.MessageText, raw)
			cancel()
			if err != nil {
				return
			}
			select {
			case <-errc:
				return
			case <-r.Context().Done():
				return
			case <-ticker.C:
			}
		}
		select {
		case <-errc:
		case <-r.Context().Done():
		}
		return
	}
	for i := 0; i < 8; i++ {
		seq := start + int64(i)
		if mode == "scale-midskip" && i >= 2 {
			seq++ // 第三帧起整体后移一格：中段缺一个序号，首条仍紧接游标。
		}
		raw, _ := json.Marshal(s.event(seq))
		writeCtx, cancel := context.WithTimeout(r.Context(), time.Second)
		err := conn.Write(writeCtx, websocket.MessageText, raw)
		cancel()
		if err != nil {
			return
		}
	}
	select {
	case <-errc:
	case <-r.Context().Done():
	}
}

func (s *feedStub) event(seq int64) map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.events == nil {
		s.events = map[int64]map[string]any{}
	}
	if existing, ok := s.events[seq]; ok {
		return existing
	}
	// defect 模式：WS 帧与缓存共用体的 generated_at 去毫秒。
	if s.mode == "defect-nomillis" {
		body := s.buildEvent(seq)
		body["generated_at"] = time.Now().UTC().Format("2006-01-02T15:04:05Z")
		s.events[seq] = body
		return body
	}
	body := s.buildEvent(seq)
	if s.mode == "scale-slowevent" {
		// 事件时间戳比墙钟早两秒：产生到收到的时距 p95 远超 1 秒门槛。
		body["generated_at"] = time.Now().UTC().Add(-2 * time.Second).Format("2006-01-02T15:04:05.000Z07:00")
	}
	s.events[seq] = body
	return body
}

func (s *feedStub) buildEvent(seq int64) map[string]any {
	return map[string]any{
		"market_id":      "stub",
		"type":           "trade",
		"event_seq":      strconv.FormatInt(seq, 10),
		"symbol":         "D14001F4649BOP",
		"logical_tick":   strconv.FormatInt(seq, 10),
		"market_date":    "2026-11-18",
		"event_time":     "2026-11-18T00:00:01Z",
		"generated_at":   time.Now().UTC().Format("2006-01-02T15:04:05.000Z07:00"),
		"price_cents":    "100",
		"quantity":       "100",
		"turnover_cents": "10000",
		"schema_version": 1,
	}
}

func writeStubJSON(w http.ResponseWriter, body any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(body)
}

// S4.6-C：verify 判定器的两枚 defect 桩——11 字段对照被改值必挂、
// generated_at 缺毫秒精度必挂。normal 自洽由 TestSmokeStubNormal 守护。
func TestSmokeStubTurnoverMismatch(t *testing.T) {
	code, stderr := runStub(t, "defect-turnover", func(base string, stderr io.Writer) int {
		return verifySmokeWithin(base, "stub", stderr, 3*time.Second)
	})
	if code == 0 {
		t.Fatalf("退出码 0，应非零。stderr：%s", stderr)
	}
	if !strings.Contains(stderr, "REST 不一致") {
		t.Fatalf("stderr：%s", stderr)
	}
}

func TestSmokeStubNoMillis(t *testing.T) {
	code, stderr := runStub(t, "defect-nomillis", func(base string, stderr io.Writer) int {
		return verifySmokeWithin(base, "stub", stderr, 3*time.Second)
	})
	if code == 0 {
		t.Fatalf("退出码 0，应非零。stderr：%s", stderr)
	}
	if !strings.Contains(stderr, "小数不足三位") {
		t.Fatalf("stderr：%s", stderr)
	}
}

// S4.6-C Scale 判定收紧的失败桩：写入 p95 恰达 250ms 门槛、水位缺失，均须非零退出。
func TestScaleStubWriteP95AtThreshold(t *testing.T) {
	code, stderr := runStub(t, "scale-p95flat", func(base string, stderr io.Writer) int {
		return verifyScaleRun(base, "stub", stderr, scaleOptions{grace: stubGrace, window: stubWindow, clients: 1, catch: 700 * time.Millisecond})
	})
	if code == 0 {
		t.Fatalf("退出码 0，应非零。stderr：%s", stderr)
	}
	if !strings.Contains(stderr, "写入 p95 达到 250 毫秒") {
		t.Fatalf("stderr：%s", stderr)
	}
}

func TestScaleStubMissingGauge(t *testing.T) {
	code, stderr := runStub(t, "scale-nogauge", func(base string, stderr io.Writer) int {
		return verifyScaleRun(base, "stub", stderr, scaleOptions{grace: stubGrace, window: stubWindow, clients: 1, catch: 700 * time.Millisecond})
	})
	if code == 0 {
		t.Fatalf("退出码 0，应非零。stderr：%s", stderr)
	}
	if !strings.Contains(stderr, "水位指标缺失") {
		t.Fatalf("stderr：%s", stderr)
	}
}

// S4.6-C 追平超时失败桩：窗口后已发送水位始终落后于窗口末已提交水位，须判失败。
func TestScaleStubNeverCatchesUp(t *testing.T) {
	code, stderr := runStub(t, "scale-nocatch", func(base string, stderr io.Writer) int {
		return verifyScaleRun(base, "stub", stderr, scaleOptions{grace: stubGrace, window: stubWindow, clients: 1, catch: stubCatch})
	})
	if code == 0 {
		t.Fatalf("退出码 0，应非零。stderr：%s", stderr)
	}
	if !strings.Contains(stderr, "没有追平") {
		t.Fatalf("stderr：%s", stderr)
	}
}

// S4.6-R2 追平期时限：窗口结束后指标读取挂起，验收须在「窗口结束起 catch」内非零退出并写明原因。
func TestScaleStubMetricsHangAfterWindow(t *testing.T) {
	cases := []struct {
		name   string
		mode   string
		reason string
	}{
		{name: "窗口末读取挂起", mode: "scale-metricshang", reason: "metrics 读取失败："},
		{name: "追平轮询挂起", mode: "scale-pollhang", reason: "结束后 0.5 秒内没有追平。"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var elapsed time.Duration
			code, stderr := runStub(t, tc.mode, func(base string, stderr io.Writer) int {
				start := time.Now()
				got := verifyScaleRun(base, "stub", stderr, scaleOptions{grace: stubGrace, window: stubWindow, clients: 1, catch: stubCatch})
				elapsed = time.Since(start)
				return got
			})
			if code == 0 {
				t.Fatalf("退出码 0，应非零。stderr：%s", stderr)
			}
			if !strings.Contains(stderr, tc.reason) {
				t.Fatalf("stderr：%s", stderr)
			}
			// 挂起的读取由时限取消；多出 2 秒余量仍未结束，说明时限没有约束到这次读取。
			if elapsed > stubWindow+stubCatch+2*time.Second {
				t.Fatalf("耗时 %s，超出窗口加时限加 2 秒。stderr：%s", elapsed, stderr)
			}
		})
	}
}

// S4.6-R2 固定追平目标：目标取窗口末已提交水位；轮询期间已提交继续上涨，已发送到达目标即判追平。
func TestScaleStubCatchTargetFixed(t *testing.T) {
	stub, base := startStub(t, "scale-rising")
	var buf strings.Builder
	code := verifyScaleRun(base, "stub", &buf, scaleOptions{grace: stubGrace, window: stubWindow, clients: 1, catch: stubCatch})
	stderr := buf.String()
	if code != 0 {
		t.Fatalf("退出码 %d，应为 0。stderr：%s", code, stderr)
	}
	// 窗口末已发送 30 落后已提交 40，验收必须轮询；第 3 次读取时已发送 40 到达目标，最新已提交已涨到 50。
	// 追平后判据 C5 还要读两次：第 4 次是宽限的基线，第 5 次看到提交计数前进 10 就停。
	if !strings.Contains(stderr, "窗口末已提交序号=40 窗口末已发送序号=30") {
		t.Fatalf("stderr：%s", stderr)
	}
	stub.mu.Lock()
	hits := stub.metricHits
	stub.mu.Unlock()
	if hits != 5 {
		t.Fatalf("指标读取 %d 次，应为起点、窗口末、一次追平轮询、宽限基线与一次宽限轮询。stderr：%s", hits, stderr)
	}
	if !strings.Contains(stderr, "scale 判据 C5 追平后前进 实测=10次/") {
		t.Fatalf("宽限内没有看到提交计数前进。stderr：%s", stderr)
	}
}

// 写入 p95 取窗口末那一次抓取的直方图：追平轮询的响应即使带更大的直方图，也不能替换它。
func TestScaleStubWriteP95FromEndScrape(t *testing.T) {
	code, stderr := runStub(t, "scale-pollhist", func(base string, out io.Writer) int {
		return verifyScaleRun(base, "stub", out, scaleOptions{grace: stubGrace, window: stubWindow, clients: 1, catch: stubCatch})
	})
	if code != 0 || !strings.Contains(stderr, "写入p95上限=0.100s") {
		t.Fatalf("写入 p95 没有取窗口末的抓取（退出码 %d）：%s", code, stderr)
	}
}

// 采样错误记录：/status 采样返回 500 须计入请求错误，输出带失败的偏移与原文。
// R-13 之后请求错误是判据 C6，必须为 0，有一例就非零退出；成功采样不足则同时报 C3。
// 采样每秒一次，窗口收得晚会多采到一例，所以例数断言留了这个余量。
func TestScaleStubSampleError(t *testing.T) {
	t.Run("全部失败", func(t *testing.T) {
		code, stderr := runStub(t, "scale-sample500", func(base string, stderr io.Writer) int {
			return verifyScaleRun(base, "stub", stderr, scaleOptions{grace: stubGrace, window: stubWindow, clients: 1, catch: stubCatch})
		})
		if code == 0 {
			t.Fatalf("退出码 0，应非零。stderr：%s", stderr)
		}
		if !strings.Contains(stderr, "请求样本为空或请求 p95 不是有限数。") {
			t.Fatalf("stderr：%s", stderr)
		}
		if !hasSampleError(stderr, 1) || !strings.Contains(stderr, "成功采样数=0") || strings.Contains(stderr, "请求错误=0") {
			t.Fatalf("stderr：%s", stderr)
		}
		if !strings.Contains(stderr, "C6 请求错误") || !strings.Contains(stderr, "C3 成功采样不足") {
			t.Fatalf("没有按判据编号报出请求错误与采样不足。stderr：%s", stderr)
		}
	})
	t.Run("部分失败", func(t *testing.T) {
		// 窗口 1.5 秒：0 秒那次采样成功、1 秒那次 500。失败必须恰好 1 例；
		// 成功只有 1 次，不到 1.5 秒窗口的门槛 2 次，所以 C3 与 C6 都要报。
		code, stderr := runStub(t, "scale-sample500once", func(base string, stderr io.Writer) int {
			return verifyScaleRun(base, "stub", stderr, scaleOptions{grace: stubGrace, window: 1500 * time.Millisecond, clients: 1, catch: stubCatch})
		})
		if code == 0 {
			t.Fatalf("有请求错误仍退出 0。stderr：%s", stderr)
		}
		if !hasSampleError(stderr, 1) || !strings.Contains(stderr, "请求错误=1") || strings.Contains(stderr, "成功采样数=0") {
			t.Fatalf("stderr：%s", stderr)
		}
		if !strings.Contains(stderr, "C6 请求错误 1 次。") || !strings.Contains(stderr, "C3 成功采样不足：1 次，门槛 2 次") {
			t.Fatalf("没有按判据编号报出请求错误与采样不足。stderr：%s", stderr)
		}
	})
}

// hasSampleError 判断输出是否记下了第 n 例采样失败的偏移与原文（status 500）。
func hasSampleError(out string, n int) bool {
	return strings.Contains(out, "scale 请求错误 "+strconv.Itoa(n)+" t=") && strings.Contains(out, "s status 500\n")
}

// S4.6-R2 非法水位：已提交为 0、已发送为负、已发送非数字，窗口末读取须非零退出并写明原因；
// 追平轮询期读到非数字水位走另一条只差前缀的原因，一并覆盖。
func TestScaleStubInvalidGauge(t *testing.T) {
	cases := []struct {
		name   string
		mode   string
		reason string
	}{
		{name: "已提交为 0", mode: "scale-gaugezero", reason: "水位指标缺失或非法。"},
		{name: "已发送为负", mode: "scale-gaugeneg", reason: "水位指标缺失或非法。"},
		{name: "已发送非数字", mode: "scale-gaugetext", reason: "水位指标缺失或非法。"},
		{name: "缺已发送数值行", mode: "scale-gaugemissing", reason: "水位指标缺失或非法。"},
		{name: "轮询期非数字", mode: "scale-pollgaugetext", reason: "追平轮询水位指标缺失或非法。"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, stderr := runStub(t, tc.mode, func(base string, stderr io.Writer) int {
				return verifyScaleRun(base, "stub", stderr, scaleOptions{grace: stubGrace, window: stubWindow, clients: 1, catch: stubCatch})
			})
			if code == 0 {
				t.Fatalf("退出码 0，应非零。stderr：%s", stderr)
			}
			// 连同换行整行匹配：窗口末与追平轮询两条原因只差前缀，不能互相顶替。
			if !strings.Contains(stderr, "\n"+tc.reason+"\n") {
				t.Fatalf("stderr：%s", stderr)
			}
		})
	}
}

// 收到事件 p95 小于 1 秒是必验门槛：事件时间戳早两秒时必须判失败。
func TestScaleStubReceiveP95AtThreshold(t *testing.T) {
	code, stderr := runStub(t, "scale-slowevent", func(base string, out io.Writer) int {
		return verifyScaleRun(base, "stub", out, scaleOptions{grace: stubGrace, window: 700 * time.Millisecond, clients: 1, catch: 300 * time.Millisecond})
	})
	if code == 0 || !strings.Contains(stderr, "收到事件 p95 达到 1 秒：第 1 路 ") {
		t.Fatalf("退出码 %d，stderr：%s", code, stderr)
	}
}

// 压测中段缺一个序号时必须判失败（首条仍紧接游标，所以拦它的是中段连续性检查）。
func TestScaleStubMidStreamGap(t *testing.T) {
	code, stderr := runStub(t, "scale-midskip", func(base string, out io.Writer) int {
		return verifyScaleRun(base, "stub", out, scaleOptions{grace: stubGrace, window: 700 * time.Millisecond, clients: 1, catch: 300 * time.Millisecond})
	})
	if code == 0 || !strings.Contains(stderr, "订阅 1 序号不连续。") {
		t.Fatalf("退出码 %d，stderr：%s", code, stderr)
	}
}

// 窗口结束时仍在途、且到窗口结束没等满 1 秒的采样请求，被验收自己取消，两边都不算：第一轮压测
// 「请求错误=1」的误报就是它造成的。窗口 1.05 秒：0 秒那次采样成功计入，1 秒那次挂在途中，
// 到窗口结束只等了 0.05 秒就被取消。窗口不用 1.3 秒：那时采样门槛是 2 次，这一例既不算成功
// 也不算失败，成功只有 1 次，判据 C3 会判失败。
func TestScaleStubOwnCancelNotAFailure(t *testing.T) {
	code, stderr := runStub(t, "scale-samplehang2", func(base string, out io.Writer) int {
		return verifyScaleRun(base, "stub", out, scaleOptions{grace: stubGrace, window: 1050 * time.Millisecond, clients: 1, catch: 300 * time.Millisecond})
	})
	if code != 0 || !strings.Contains(stderr, "请求错误=0 ") || strings.Contains(stderr, "scale 请求错误") {
		t.Fatalf("退出码 %d，stderr：%s", code, stderr)
	}
}

func TestScaleStubRejectsMalformedHistogram(t *testing.T) {
	for _, mode := range histogramBadModes {
		t.Run(mode, func(t *testing.T) {
			code, stderr := runStub(t, "scale-hist-"+mode, func(base string, out io.Writer) int {
				return verifyScaleRun(base, "stub", out, scaleOptions{grace: stubGrace, window: 200 * time.Millisecond, clients: 1, catch: 300 * time.Millisecond})
			})
			if code == 0 || !strings.Contains(stderr, "写入直方图缺失。") {
				t.Fatalf("非法直方图退出%d: %s", code, stderr)
			}
		})
	}
}
