package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// runScaleHandler 用包了一层的处理器跑一次压测验收，返回退出码、输出与耗时。
// 要在桩的响应上做改写（删一行、返回 503）的用例用它。
func runScaleHandler(t *testing.T, handler http.Handler, opt scaleOptions) (int, string, time.Duration) {
	t.Helper()
	srv := httptest.NewServer(handler)
	defer srv.Close()
	var out strings.Builder
	begun := time.Now()
	code := verifyScaleRun(srv.URL, "stub", &out, opt)
	return code, out.String(), time.Since(begun)
}

// scaleDeadlineCut 用真实的上下文状态分类：只有宽限自身的截止算「被切断」，
// 更早的单次时限、HTTP 错误、父取消都不算。
func TestScaleGraceDeadlineClassification(t *testing.T) {
	parent, cancel := context.WithCancel(context.Background())
	defer cancel()
	deadline := time.Now().Add(-time.Millisecond)
	grace, done := context.WithDeadline(parent, deadline)
	defer done()
	for _, tc := range []struct {
		name string
		at   time.Time
		err  error
		want bool
	}{
		{"宽限自身截止", deadline, fmt.Errorf("wrapped: %w", context.DeadlineExceeded), true},
		{"更早的单次时限", deadline.Add(-time.Second), context.DeadlineExceeded, false},
		{"HTTP 失败", deadline, errors.New("status 500"), false},
		{"主动取消", deadline, context.Canceled, false},
	} {
		if got := scaleDeadlineCut(parent, grace, tc.at, tc.err); got != tc.want {
			t.Errorf("%s：得到 %v，应为 %v", tc.name, got, tc.want)
		}
	}
	// 父取消与宽限到期同时发生：不得豁免。
	cancel()
	if scaleDeadlineCut(parent, grace, deadline, context.DeadlineExceeded) {
		t.Fatal("父取消与宽限到期同时发生，不得豁免")
	}
}

// 宽限里已有三次成功读数，末次才被宽限截止切断：只记录，验收通过。
// 读数的节拍不变（第 6 次 /metrics 照常发起），整跑仍在窗口加宽限前后收场；
// C1 的实测区间量到最后一次成功读回的时刻，不是 Tend，也不是被切断那次请求的时刻。
func TestScaleGraceLastReadCutOnly(t *testing.T) {
	stub := newCriteriaStub()
	stub.metricDelay = func(n int) time.Duration {
		if n >= 6 {
			return 2 * time.Second
		}
		return 0
	}
	opt := criteriaOptions()
	opt.grace = 700 * time.Millisecond
	code, out, elapsed := runCriteria(t, stub, opt)
	if code != 0 || !strings.Contains(out, "scale 宽限截止切断末次读数，仅记录。") || !strings.Contains(out, "scale 通过 ") {
		t.Fatalf("末次读数被宽限截止切断应只记录并通过。退出码 %d。输出：\n%s", code, out)
	}
	stub.mu.Lock()
	hits := stub.metricHits
	stub.mu.Unlock()
	if hits != 6 || elapsed < opt.window+opt.grace-50*time.Millisecond || elapsed > opt.window+opt.grace+300*time.Millisecond {
		t.Fatalf("读数的节拍或整跑耗时变了：/metrics %d 次，耗时 %s。输出：\n%s", hits, elapsed, out)
	}
	// 第 1、2 次是起点与结束抓取，第 3 到 5 次是宽限里追平后 0、0.2、0.4 秒的三次成功读数；
	// 第 6 次在 0.6 秒发起，挂到 0.7 秒的截止被切断。C1 的实测区间是 0.5 秒窗口加 0.4 秒。
	line, _ := lineWith(out, "scale 判据 C1 ")
	if !regexp.MustCompile(`次/0\.9秒`).MatchString(line) {
		t.Fatalf("C1 应量到最后一次成功读回的时刻：%s", line)
	}
}

// 单次读数时限先于宽限到期：即使宽限足够长、之后的读数都正常，这一次失败也不能被豁免。
func TestScaleGraceSingleRequestTimeoutFails(t *testing.T) {
	stub := newCriteriaStub()
	stub.metricDelay = func(n int) time.Duration {
		if n == 5 {
			return 2 * time.Second
		}
		return 0
	}
	opt := criteriaOptions()
	opt.grace = 1600 * time.Millisecond
	code, out, _ := runCriteria(t, stub, opt)
	if code == 0 || !strings.Contains(out, "C5 追平后写入端没有继续前进") || strings.Contains(out, "scale 通过 ") {
		t.Fatalf("宽限到期之前的单次读数超时必须判失败。退出码 %d。输出：\n%s", code, out)
	}
}

// 宽限里只有一次成功读数，随后的读数被宽限截止切断：成功读数不足两次，C5 仍判失败，不豁免。
func TestScaleGraceOnlyOneSuccessfulReadFails(t *testing.T) {
	stub := newCriteriaStub()
	stub.metricDelay = func(n int) time.Duration {
		if n >= 4 {
			return 2 * time.Second
		}
		return 0
	}
	code, out, _ := runCriteria(t, stub, criteriaOptions())
	if code == 0 || !strings.Contains(out, "C5 追平后写入端没有继续前进") || strings.Contains(out, "scale 宽限截止切断末次读数，仅记录。") {
		t.Fatalf("只有一次成功读数不能豁免。退出码 %d。输出：\n%s", code, out)
	}
}

// C2 的终值取最新一次 HTTP 成功读回的正文：缺任一行计数就判「终值读不到」，不沿用更早的快照；
// 之后的完整正文可以让它恢复。提交计数另算：缺提交计数只让 C1、C5 失败，两行计数完整时 C2 照常通过。
// 第 n 次 /metrics 从 1 起算：1、2 是起点与结束抓取，3 起是宽限里的读数。
func TestScaleCountersLatestBody(t *testing.T) {
	for _, tc := range []struct {
		name string
		// missing 说明第 n 次 /metrics 的正文要不要被改写。
		missing func(n int) bool
		// missingCount 为真时删的是提交计数那一行，否则删的是数据库错误计数那一行。
		missingCount bool
		wantFail     bool
	}{
		{"基线及之后缺行", func(n int) bool { return n >= 3 }, false, true},
		{"中间缺行后恢复", func(n int) bool { return n == 3 }, false, false},
		{"最后缺行", func(n int) bool { return n >= 5 }, false, true},
		{"提交缺失计数器完整", func(n int) bool { return n >= 3 }, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := newCriteriaStub()
			var hits atomic.Int32
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/metrics" {
					stub.ServeHTTP(w, r)
					return
				}
				n := int(hits.Add(1))
				rec := httptest.NewRecorder()
				stub.ServeHTTP(rec, r)
				body := rec.Body.String()
				if tc.missing(n) {
					prefix := "market_db_errors_total "
					if tc.missingCount {
						prefix = "market_tick_commit_seconds_count "
					}
					var lines []string
					for _, line := range strings.Split(body, "\n") {
						if !strings.HasPrefix(line, prefix) {
							lines = append(lines, line)
						}
					}
					body = strings.Join(lines, "\n")
				}
				fmt.Fprint(w, body)
			})
			opt := criteriaOptions()
			opt.grace = 650 * time.Millisecond
			code, out, _ := runScaleHandler(t, handler, opt)
			c2 := lineStarting(out, "scale 判据 C2 ")
			if tc.wantFail {
				if code == 0 || !strings.HasSuffix(c2, "不通过") || !strings.Contains(out, "C2 终值读不到。") {
					t.Fatalf("最新的正文缺行必须让 C2 失败。退出码 %d。输出：\n%s", code, out)
				}
			} else if c2 == "" || !strings.HasSuffix(c2, " 通过") {
				t.Fatalf("C2 的判据行应存在且通过：%s。输出：\n%s", c2, out)
			}
			if tc.missingCount {
				if code == 0 || !strings.Contains(out, "C1 宽限里读不到") || !strings.Contains(out, "C5 追平后") {
					t.Fatalf("提交计数缺失须让 C1、C5 失败。退出码 %d。输出：\n%s", code, out)
				}
			} else if !tc.wantFail && code != 0 {
				t.Fatalf("完整正文读回后应恢复通过。退出码 %d。输出：\n%s", code, out)
			}
		})
	}
}

// 就绪检查有自己的 2 秒单次时限：/readyz 挂住时约 2 秒就失败，报的是就绪检查自己那句「readyz 没有响应。」，
// 不冒称窗口前的 10 秒超时。
func TestScalePrepareReadyHang(t *testing.T) {
	t.Parallel()
	stub := newCriteriaStub()
	code, out, elapsed := runScaleHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/readyz" {
			<-r.Context().Done()
			return
		}
		stub.ServeHTTP(w, r)
	}), budgetOptions())
	if code == 0 || !strings.Contains(out, "readyz 没有响应。") || strings.Contains(out, "窗口前超时") || elapsed < readyTimeout-200*time.Millisecond || elapsed > 3*time.Second {
		t.Fatalf("就绪检查应在约 2 秒失败并保留原始错误：耗时 %s，退出码 %d。输出：\n%s", elapsed, code, out)
	}
}

// 窗口前阶段的「订阅确认」：两路里有一路的握手一直不返回，到窗口前的 10 秒截止时失败。
// 超时行带阶段与已确认的路数，窗口没有开出。
func TestScalePreparePartialSubscriptions(t *testing.T) {
	if testing.Short() {
		t.Skip("要真跑窗口前的 10 秒时限")
	}
	t.Parallel()
	stub := newCriteriaStub()
	var connections atomic.Int32
	code, out, elapsed := runScaleHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/stream" && connections.Add(1) == 2 {
			<-r.Context().Done()
			return
		}
		stub.ServeHTTP(w, r)
	}), budgetOptions())
	if code == 0 || !strings.Contains(out, "scale 窗口前超时 阶段=订阅确认") || !strings.Contains(out, "已确认=1/2") || strings.Contains(out, "scale T0=") {
		t.Fatalf("部分确认的超时应带阶段与路数，且不开窗。退出码 %d。输出：\n%s", code, out)
	}
	if lines := subscribeFailureLines(out); len(lines) > 0 {
		t.Fatalf("没确认的那一路由窗口前截止统一收场，不应另有订阅失败句：%q。输出：\n%s", lines, out)
	}
	expectWithinBudget(t, "部分确认", elapsed, budgetOptions(), out)
}

// 窗口前阶段用了 9.5 秒仍能开窗：读者继承总上下文，窗口前阶段结束时不中断已经确认的订阅。
// 整跑不超过总预算。
func TestScalePrepareNearDeadlineSucceeds(t *testing.T) {
	if testing.Short() {
		t.Skip("要真跑接近 10 秒的窗口前阶段")
	}
	t.Parallel()
	stub := newCriteriaStub()
	stub.followStream = true
	var statuses atomic.Int32
	opt := criteriaOptions()
	opt.window = time.Second
	code, out, elapsed := runScaleHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/status") && statuses.Add(1) == 1 {
			select {
			case <-time.After(scalePrepareTimeout - 500*time.Millisecond):
			case <-r.Context().Done():
				return
			}
		}
		stub.ServeHTTP(w, r)
	}), opt)
	if code != 0 || !strings.Contains(out, "scale 窗口前完成 ") || !strings.Contains(out, "scale 通过 ") || elapsed < scalePrepareTimeout || elapsed > opt.budget()+500*time.Millisecond {
		t.Fatalf("窗口前阶段接近用满仍应通过，读者要跨过它的结束：耗时 %s，退出码 %d。输出：\n%s", elapsed, code, out)
	}
}

// D10：水位差保留有符号差值，负值另附「超出=N」，非负不带后缀。
func TestScaleGapText(t *testing.T) {
	for _, tc := range []struct {
		delta int64
		want  string
	}{
		{0, "0"},
		{7, "7"},
		{-1, "-1 超出=1"},
		{-261727, "-261727 超出=261727"},
	} {
		if got := scaleGap(tc.delta); got != tc.want {
			t.Errorf("scaleGap(%d) = %q，应为 %q", tc.delta, got, tc.want)
		}
	}
}

// D2、D10：输出用新标签；只有全部判据通过且追平完成才输出「scale 通过」一行，
// 后面跟九条判据的名称与实测值。失败的一跑不得出现这一行。
func TestScaleSuccessAndFailureOutput(t *testing.T) {
	for _, fail := range []bool{false, true} {
		stub := newCriteriaStub()
		if fail {
			stub.noCounters = true
		}
		code, out, _ := runCriteria(t, stub, criteriaOptions())
		if (code == 0) == fail || strings.Contains(out, "scale 通过 ") == fail {
			t.Fatalf("成功行与退出码对不上：fail=%v，退出码 %d。输出：\n%s", fail, code, out)
		}
		for _, field := range []string{"实收序号=", "目标序号=", "目标减实收=", "超出=", "窗口事件数=", "订阅路数=", "每路平均事件数=", "成功采样数=", "窗口末已提交序号=", "合并收到p95（仅记录）="} {
			if !strings.Contains(out, field) {
				t.Fatalf("缺新字段「%s」。输出：\n%s", field, out)
			}
		}
		if !fail {
			summary := lineStarting(out, "scale 通过 ")
			for _, name := range []string{"区间内提交数=", "踢除与数据库错误=", "状态采样=", "结束时就绪=", "追平后前进=", "请求质量=", "事件密度=", "写入延迟=", "每路收到延迟="} {
				if !strings.Contains(summary, name) {
					t.Fatalf("成功行缺「%s」：%s", name, summary)
				}
			}
			// D10：表体积行在判据行与只记录行之后、成功行之前。
			if strings.Index(out, "scale 表 ") < strings.Index(out, "scale 只记录 ") {
				t.Fatalf("表体积应放在判据与只记录行之后。输出：\n%s", out)
			}
		}
	}
}

// D3、D9：确认帧、回放水位与缺号的失败句带路号、期望值与实际值；开窗之后的失败另留进度行。
func TestScaleFrameDiagnostics(t *testing.T) {
	for _, tc := range []struct{ mode, kind, expected, actual string }{
		{"warmup_gap", "序号不连续。", "期望=6", "实际=7"},
		{"catch_gap", "序号不连续。", "期望=12", "实际=13"},
		{"bad_subscribed", "subscribed 确认帧无效。", "期望=subscribed", "heartbeat"},
		{"replay_low", "subscribed 回放水位无效。", "期望=replay_until_seq>=1", "实际=0"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			_, code, out, _ := runScaleScenario(t, tc.mode, 2, 200*time.Millisecond, 300*time.Millisecond)
			for _, text := range []string{tc.kind, tc.expected, tc.actual, "订阅 "} {
				if code == 0 || !strings.Contains(out, text) {
					t.Fatalf("输出缺「%s」。退出码 %d。输出：\n%s", text, code, out)
				}
			}
			if tc.mode == "catch_gap" && !strings.Contains(out, "scale 失败进度 T0=") {
				t.Fatalf("开窗之后的失败须留进度行。输出：\n%s", out)
			}
		})
	}
}

// D3、D9：首条缺号与缺少毫秒的失败句带路号、期望值与实际值，期望值是应收到的序号或时间戳格式。
func TestScaleFirstAndMillisDiagnostics(t *testing.T) {
	t.Run("首条缺号", func(t *testing.T) {
		// smoke 桩的 scale-skip：开跑前读到的序号是 20，流从 22 发起，应收 21。
		code, out := runStub(t, "scale-skip", func(base string, stderr io.Writer) int {
			return verifyScaleRun(base, "stub", stderr, scaleOptions{window: stubWindow, catch: stubCatch, grace: stubGrace, clients: 1})
		})
		if code == 0 {
			t.Fatalf("首条缺号仍退出 0。输出：\n%s", out)
		}
		diag := lineStarting(out, "scale 客户端 1 诊断 ")
		if !strings.Contains(diag, "实收序号=20 ") {
			t.Fatalf("诊断行应带开跑前读到的序号 20：%s。输出：\n%s", diag, out)
		}
		if line := lineStarting(out, "订阅 1 "); line != "订阅 1 压测首条序号不连续。期望=21 实际=22" {
			t.Fatalf("失败句应带路号、期望值与实际值：%s。输出：\n%s", line, out)
		}
	})
	t.Run("缺少毫秒", func(t *testing.T) {
		// smoke 桩在 defect-nomillis 下不发 subscribed 帧，验收器走不到毫秒这一步；这里用会发确认帧的判据桩。
		stub := newCriteriaStub()
		stub.noMillis = true
		opt := scaleOptions{window: 300 * time.Millisecond, clients: 1, catch: 300 * time.Millisecond, grace: 300 * time.Millisecond}
		code, out, _ := runCriteria(t, stub, opt)
		if code == 0 {
			t.Fatalf("缺少毫秒仍退出 0。输出：\n%s", out)
		}
		line := lineStarting(out, "订阅 1 ")
		if !regexp.MustCompile(`^订阅 1 generated_at 缺少毫秒。期望=RFC3339毫秒时间戳 实际=\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}Z$`).MatchString(line) {
			t.Fatalf("失败句应带路号、时间戳格式与只到秒的实际值：%s。输出：\n%s", line, out)
		}
	})
}

// D3、D9：对端关闭时，失败句之后另有一行提示，说明它没有被当成本次验收自己的取消而豁免；
// 不是连接层面的错误（比如事件的时间戳解析不了）不带这行提示。
func TestScalePeerCloseHint(t *testing.T) {
	t.Run("对端关闭", func(t *testing.T) {
		// tail_eof：窗口结束前 30 毫秒服务端直接断开连接，不发关闭帧。
		_, code, out, _ := runScaleScenario(t, "tail_eof", 2, 200*time.Millisecond, 300*time.Millisecond)
		if code == 0 {
			t.Fatalf("对端关闭仍退出 0。输出：\n%s", out)
		}
		failure, hint := lineStarting(out, "订阅 "), lineStarting(out, "scale 连接提示 ")
		if hint != "scale 连接提示 对端关闭/连接中断，未作为自身取消豁免。" || failure == "" || strings.Index(out, failure) > strings.Index(out, hint) {
			t.Fatalf("对端关闭应在失败句之后给连接提示：失败句「%s」，提示「%s」。输出：\n%s", failure, hint, out)
		}
	})
	t.Run("不是连接错误", func(t *testing.T) {
		stub := newCriteriaStub()
		stub.badStamp = true
		opt := scaleOptions{window: 300 * time.Millisecond, clients: 1, catch: 300 * time.Millisecond, grace: 300 * time.Millisecond}
		code, out, _ := runCriteria(t, stub, opt)
		if code == 0 || !strings.Contains(out, "订阅 1 失败：") || strings.Contains(out, "scale 连接提示 ") {
			t.Fatalf("时间戳解析失败不是连接错误，不应带连接提示。退出码 %d。输出：\n%s", code, out)
		}
	})
}

// D6：追平轮询出一次错、之后恢复并追平：验收通过，但错误的次数与原文不能消失。
func TestScalePollErrorRecovery(t *testing.T) {
	stub := newCriteriaStub()
	var hits atomic.Int32
	code, out, _ := runScaleHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/metrics" {
			stub.ServeHTTP(w, r)
			return
		}
		n := hits.Add(1)
		if n == 3 {
			http.Error(w, "temporary", 503)
			return
		}
		rec := httptest.NewRecorder()
		stub.ServeHTTP(rec, r)
		body := rec.Body.String()
		if n == 2 {
			body = strings.Replace(body, "market_event_last_dispatched 50", "market_event_last_dispatched 40", 1)
		}
		fmt.Fprint(w, body)
	}), scaleOptions{window: 500 * time.Millisecond, clients: 2, catch: time.Second, grace: 500 * time.Millisecond})
	if code != 0 || !strings.Contains(out, "scale 追平轮询错误 次数=1") || !strings.Contains(out, "status 503") || !strings.Contains(out, "scale 通过 ") {
		t.Fatalf("追平轮询出错后恢复应通过，并留下错误的次数与原文。退出码 %d。输出：\n%s", code, out)
	}
}

// D11：结束抓取被追平时限切断时，在原始错误之外另有一行说明耗尽的是追平时限。
func TestScaleEndScrapeDeadlineDiagnostic(t *testing.T) {
	_, code, out, _ := runScaleScenario(t, "end_scrape_hang", 2, 200*time.Millisecond, 300*time.Millisecond)
	if code == 0 || !strings.Contains(out, "scale 结束抓取耗尽追平时限 时限=0.300s") || !strings.Contains(out, "scale 失败进度 T0=") || strings.Contains(out, "scale 通过 ") {
		t.Fatalf("结束抓取被追平时限切断时应带说明与进度行。退出码 %d。输出：\n%s", code, out)
	}
}
