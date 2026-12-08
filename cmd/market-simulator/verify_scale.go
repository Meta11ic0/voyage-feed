package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"voyage-feed/internal/metricsread"

	"github.com/coder/websocket"
)

// 压测判据的门槛（PLAN 的 R-13；评审定稿见 RECORD 2026-12-04 13:59 条）。编号 C1 到 C7，
// 与失败桩、变异同号。比例类门槛按窗口时长折算、向上取整，60 秒窗口的对应值写在注释里。
const (
	scaleCommitRatio    = 0.95            // C1：起点抓取到宽限结束的提交次数不少于这段秒数乘这个比例，60 秒窗口加 3 秒宽限至少 60 次
	scaleSampleRatio    = 0.95            // C3：成功的 /status 采样不少于应采次数乘这个比例，每秒一采时至少 57 次
	scaleAdvance        = 2               // C5：追平后的宽限内提交计数至少前进这么多次
	scaleEventsPerSec   = 25.0            // C7：每路窗口内事件数不少于窗口秒数乘这个数，60 秒窗口至少 1500 条
	scaleRequestP95     = 0.1             // C6：/status 请求 p95 门槛，秒
	scaleSampleTimeout  = 2 * time.Second // 单次采样超过它算不成功
	scaleSampleHung     = time.Second     // 挂到窗口结束、且到窗口结束已等了这么久的采样算不成功
	scaleReadyTimeout   = time.Second     // C4：窗口结束时探测 /readyz 的时限
	scalePollEvery      = 200 * time.Millisecond
	scalePollTimeout    = time.Second
	scalePrepareTimeout = 10 * time.Second
)

type scaleOptions struct {
	window      time.Duration
	clients     int
	catch       time.Duration
	grace       time.Duration // C5：追平完成后观察提交计数是否仍在前进的宽限
	sampleEvery time.Duration // /status 采样间隔；桩测试调短它，样本数才够 p95 的算术有意义
	requestP95  float64       // C6：/status 请求 p95 门槛，秒
}

func (o scaleOptions) withDefaults() scaleOptions {
	if o.window <= 0 {
		o.window = 60 * time.Second
	}
	if o.clients <= 0 {
		o.clients = 10
	}
	if o.catch <= 0 {
		o.catch = 5 * time.Second
	}
	if o.grace <= 0 {
		o.grace = 3 * time.Second
	}
	if o.sampleEvery <= 0 {
		o.sampleEvery = time.Second
	}
	if o.requestP95 <= 0 {
		o.requestP95 = scaleRequestP95
	}
	return o
}

// scaleNeed 给出「不少于 span 里按 every 应发生的次数的 ratio，向上取整」的门槛，至少 1。
// 乘积因浮点误差略高于整数时不能多要一次，所以先减去一个远小于任何真实余量的量。
func scaleNeed(ratio, span, every float64) int {
	if every <= 0 {
		every = 1
	}
	n := int(math.Ceil(ratio*span/every - 1e-9))
	if n < 1 {
		n = 1
	}
	return n
}

type scaleClient struct {
	mu           sync.Mutex
	last         int64
	windowEvents int
	lags         []float64
	clockSkew    int // 延迟小于 0 的样本数：收到时刻早于生成时刻，是时钟倒挂，只记录
	err          error
	errAt        time.Time
	complete     bool
	completedAt  time.Time
	cancel       context.CancelFunc
}

// 仅豁免验收器已经标记完成且明确由自身取消引发的错误。
// 库在上下文取消时会关闭连接：读者正阻塞在读上时得到 context.Canceled，处在两次读之间时下一次 Read 得到 net.ErrClosed，
// 两者都是自身取消的表现；对端断开给出的是关闭帧错误或 EOF，不在豁免之列。
func (c *scaleClient) recordReadError(ctx context.Context, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	ownCancel := errors.Is(err, context.Canceled) || errors.Is(err, net.ErrClosed)
	if c.complete && ownCancel && ctx.Err() != nil {
		return
	}
	c.err = err
	c.errAt = time.Now()
}

type scaleWindow struct {
	sync.RWMutex
	start, end time.Time
}

type counterPair struct{ kicks, dbErrors int64 }

// metricCounter 读出一行「名字 数值」的计数；缺行、多字段或不是非负整数都算缺失，不当成 0。
// 解析在 internal/metricsread，httpapi 的契约测试读的是同一个包。
func metricCounter(body, name string) (int64, bool) { return metricsread.Counter(body, name) }

// counters 读出 C2 用的两行计数：分发器踢除订阅的次数与数据库错误次数。缺任一行算缺失。
func counters(body string) (counterPair, bool) {
	kicks, dbErrors, ok := metricsread.Counters(body)
	return counterPair{kicks: kicks, dbErrors: dbErrors}, ok
}

// verdicts 收齐所有判据的失败项再按编号一次打印（R-14 的 D14）。结构性错误仍在出现处立即返回。
type verdicts []string

func (v *verdicts) add(format string, args ...any) {
	*v = append(*v, fmt.Sprintf(format, args...))
}

// scaleSamples 是窗口内 /status 采样的事实。只由采样协程写；读它之前先等采样协程退出。
type scaleSamples struct {
	ok         []float64 // 成功采样的耗时，秒
	failed     int       // 不成功的采样：出错、超过时限、挂到窗口结束且已等满 scaleSampleHung
	errors     []string  // 最多记 5 条失败原文
	notRunning int       // 成功采样里 state 不是 running 的次数
	noState    int       // 成功采样里缺 state 的次数
	stalled    int       // logical_tick 连续未前进的最大次数
	slowest    float64   // 最慢一次成功采样，秒
}

func (s *scaleSamples) fail(err error, begun, start time.Time) {
	s.failed++
	if len(s.errors) < 5 {
		s.errors = append(s.errors, fmt.Sprintf("t=%.1fs %v", begun.Sub(start).Seconds(), err))
	}
}

func (o scaleOptions) budget() time.Duration {
	return scalePrepareTimeout + o.window + o.catch + o.grace
}

// scaleDeadlineCut 只识别由宽限自身截止切断的在途请求。父取消或更早的单次时限均不能豁免。
func scaleDeadlineCut(parent, grace context.Context, requestDeadline time.Time, err error) bool {
	deadline, ok := grace.Deadline()
	return ok && requestDeadline.Equal(deadline) && errors.Is(err, context.DeadlineExceeded) &&
		errors.Is(grace.Err(), context.DeadlineExceeded) && parent.Err() == nil
}

func scaleGap(delta int64) string {
	if delta < 0 {
		return fmt.Sprintf("%d 超出=%d", delta, -delta)
	}
	return strconv.FormatInt(delta, 10)
}

// isScaleNetworkError 判断是不是连接层面的错误：对端关闭、连接被重置、拨号失败等。
func isScaleNetworkError(err error) bool {
	var n net.Error
	return errors.As(err, &n)
}

// scaleFrameError 是读者能自己判明的帧错误：kind 是 R-14 诊断用的那句话，expected 与 actual 给人和用例核对。
type scaleFrameError struct {
	kind             error
	expected, actual string
}

func (e *scaleFrameError) Error() string {
	return fmt.Sprintf("%v：期望=%s 实际=%s", e.kind, e.expected, e.actual)
}

func (e *scaleFrameError) Unwrap() error { return e.kind }

func verifyScaleRun(base, market string, stderr io.Writer, opt scaleOptions) (result int) {
	opt = opt.withDefaults()
	begun := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), opt.budget())
	defer cancel()
	prepareCtx, prepareCancel := context.WithDeadline(ctx, begun.Add(scalePrepareTimeout))
	defer prepareCancel()
	confirmed := 0
	prepareStage := "就绪检查"
	prepareTimedOut := func() bool {
		if prepareCtx.Err() == nil {
			return false
		}
		fmt.Fprintf(stderr, "scale 窗口前超时 阶段=%s 耗时=%.3fs 已确认=%d/%d\n", prepareStage, time.Since(begun).Seconds(), confirmed, opt.clients)
		return true
	}
	// 就绪检查自己的失败（2 秒内没有等到 200）保留它原来那句话；只有窗口前的截止先到，才报统一的超时行。
	prepareReadyCtx, prepareReadyCancel := context.WithTimeout(prepareCtx, readyTimeout)
	prepareReadyErr := readyProbe(prepareReadyCtx, base)
	prepareReadyCancel()
	if prepareReadyErr != nil {
		if !prepareTimedOut() {
			fmt.Fprintln(stderr, prepareReadyErr)
		}
		return 1
	}
	prepareStage = "读取游标"
	fmt.Fprintf(stderr, "scale 硬件 %s\n", containerHardware())
	status, err := getJSON(prepareCtx, base+"/v1/markets/"+market+"/status")
	if err != nil {
		if !prepareTimedOut() {
			fmt.Fprintf(stderr, "status 读取失败：%v。\n", err)
		}
		return 1
	}
	after := asString(status["last_event_seq"])
	cursor, err := strconv.ParseInt(after, 10, 64)
	if err != nil || cursor < 0 {
		fmt.Fprintln(stderr, "status 序号无效。")
		return 1
	}
	clients := make([]*scaleClient, opt.clients)
	ready, changed := make(chan int, opt.clients), make(chan struct{}, 1)
	signal := func() {
		select {
		case changed <- struct{}{}:
		default:
		}
	}
	var workers sync.WaitGroup
	var window scaleWindow
	// T0、Tend 与追平目标在订阅准备之后才定，诊断行在这之前就会引用它们（R-14 的 D1）。
	var start, end time.Time
	var target int64
	wsURL := strings.Replace(base, "http", "ws", 1) + "/v1/stream?market_id=" + market + "&after_seq=" + after
	for i := range clients {
		readCtx, readCancel := context.WithCancel(ctx)
		item := &scaleClient{last: cursor, cancel: readCancel}
		clients[i] = item
		workers.Add(1)
		go func(index int, item *scaleClient) {
			defer workers.Done()
			fail := func(err error) { item.recordReadError(readCtx, err); signal() }

			conn, _, err := websocket.Dial(readCtx, wsURL, nil)
			if err != nil {
				fail(err)
				return
			}
			defer conn.CloseNow()
			_, payload, err := conn.Read(readCtx)
			if err != nil {
				fail(err)
				return
			}
			var subscribed map[string]any
			if json.Unmarshal(payload, &subscribed) != nil || asString(subscribed["type"]) != "subscribed" || asString(subscribed["market_id"]) != market {
				fail(&scaleFrameError{errScaleSubscribed, "subscribed且market_id=" + market, string(payload)})
				return
			}
			high, err := strconv.ParseInt(asString(subscribed["replay_until_seq"]), 10, 64)
			if err != nil || high < cursor {
				fail(&scaleFrameError{errScaleReplay, fmt.Sprintf("replay_until_seq>=%d", cursor), asString(subscribed["replay_until_seq"])})
				return
			}
			ready <- index
			first := true
			for {
				_, payload, err := conn.Read(readCtx)
				received := time.Now()
				if err != nil {
					fail(err)
					return
				}
				var body map[string]any
				if json.Unmarshal(payload, &body) != nil {
					fail(fmt.Errorf("事件无法解析"))
					return
				}
				kind := asString(body["type"])
				if kind != "trade" && kind != "session" {
					continue
				}
				seq, err := strconv.ParseInt(asString(body["event_seq"]), 10, 64)
				item.mu.Lock()
				last := item.last
				item.mu.Unlock()
				if err != nil {
					fail(&scaleFrameError{errScaleSequence, strconv.FormatInt(last+1, 10), asString(body["event_seq"])})
					return
				}
				if seq != last+1 {
					if first {
						fail(&scaleFrameError{errScaleFirst, strconv.FormatInt(last+1, 10), strconv.FormatInt(seq, 10)})
					} else {
						fail(&scaleFrameError{errScaleSequence, strconv.FormatInt(last+1, 10), strconv.FormatInt(seq, 10)})
					}
					return
				}
				first = false
				stamp := asString(body["generated_at"])
				if !millisStamp(stamp) {
					fail(&scaleFrameError{errScaleMillis, "RFC3339毫秒时间戳", stamp})
					return
				}
				when, err := time.Parse(time.RFC3339Nano, stamp)
				if err != nil {
					fail(err)
					return
				}
				window.RLock()
				start, end := window.start, window.end
				window.RUnlock()
				item.mu.Lock()
				item.last = seq
				if !start.IsZero() && !received.Before(start) && received.Before(end) {
					lag := received.Sub(when).Seconds()
					if lag < 0 {
						lag = 0
						item.clockSkew++
					}
					item.windowEvents++
					item.lags = append(item.lags, lag)
				}
				item.mu.Unlock()
				signal()
			}
		}(i, item)
	}
	// 所有退出路径都停止本次验收的读者并等待结束，只有主控完成标记可豁免取消。
	defer func() {
		for _, item := range clients {
			item.mu.Lock()
			item.complete = true
			item.mu.Unlock()
			item.cancel()
		}
		workers.Wait()
	}()
	relEnd := func(at time.Time) string {
		if at.IsZero() {
			return "-"
		}
		if end.IsZero() {
			return "Tend未定"
		}
		return fmt.Sprintf("Tend%+.3fs", at.Sub(end).Seconds())
	}
	clientFailure := func() bool {
		for i, item := range clients {
			item.mu.Lock()
			err := item.err
			if err == nil {
				item.mu.Unlock()
				continue
			}
			// 同一次持锁取出诊断要用的几个值，解锁后再打印（R-14 的 D1）。读者协程不打印。
			last, complete := item.last, item.complete
			completedAt, errAt := item.completedAt, item.errAt
			item.mu.Unlock()
			goal := "未定"
			if target > 0 {
				goal = strconv.FormatInt(target, 10)
			}
			done, doneAt := "否", "-"
			if complete {
				done, doneAt = "是", relEnd(completedAt)
			}
			fmt.Fprintf(stderr, "scale 客户端 %d 诊断 实收序号=%d 目标序号=%s 完成=%s 完成时刻=%s 出错时刻=%s\n", i+1, last, goal, done, doneAt, relEnd(errAt))
			var frameErr *scaleFrameError
			switch {
			case errors.As(err, &frameErr):
				fmt.Fprintf(stderr, "订阅 %d %v。期望=%s 实际=%s\n", i+1, frameErr.kind, frameErr.expected, frameErr.actual)
			default:
				fmt.Fprintf(stderr, "订阅 %d 失败：%v。\n", i+1, err)
				if ctx.Err() == nil && (errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) || websocket.CloseStatus(err) != -1 || isScaleNetworkError(err)) {
					fmt.Fprintln(stderr, "scale 连接提示 对端关闭/连接中断，未作为自身取消豁免。")
				}
			}
			return true
		}
		return false
	}
	defer func() {
		if result == 0 || start.IsZero() {
			return
		}
		fmt.Fprintf(stderr, "scale 失败进度 T0=%s Tend=%s\n", start.UTC().Format(time.RFC3339Nano), end.UTC().Format(time.RFC3339Nano))
		for i, item := range clients {
			item.mu.Lock()
			last, n := item.last, item.windowEvents
			item.mu.Unlock()
			fmt.Fprintf(stderr, "scale 失败进度 客户端=%d 实收序号=%d 窗口事件数=%d\n", i+1, last, n)
		}
	}()
	prepareStage = "订阅确认"
	for confirmed < opt.clients {
		if prepareTimedOut() {
			return 1
		}
		select {
		case <-ready:
			confirmed++
		case <-changed:
			if prepareTimedOut() {
				return 1
			}
			if clientFailure() {
				return 1
			}
		case <-prepareCtx.Done():
			prepareTimedOut()
			return 1
		}
	}
	if clientFailure() {
		return 1
	}
	prepareStage = "起点抓取"
	startScrape := time.Now()
	startBody, err := getText(prepareCtx, base+"/metrics")
	if err != nil {
		if !prepareTimedOut() {
			fmt.Fprintf(stderr, "metrics 读取失败：%v。\n", err)
		}
		return 1
	}
	startHist, ok := parseHist(startBody)
	if !ok {
		fmt.Fprintln(stderr, "写入直方图缺失。")
		return 1
	}
	if prepareTimedOut() {
		return 1
	}
	fmt.Fprintf(stderr, "scale 窗口前完成 耗时=%.3fs 已确认=%d/%d 总预算=%.3fs\n", time.Since(begun).Seconds(), confirmed, opt.clients, opt.budget().Seconds())
	prepareCancel()
	start = time.Now()
	end = start.Add(opt.window)
	// 窗口一开始就打印 T0 与 Tend：真实负例的注入人要靠它计时。
	fmt.Fprintf(stderr, "scale T0=%s Tend=%s\n", start.UTC().Format(time.RFC3339Nano), end.UTC().Format(time.RFC3339Nano))
	window.Lock()
	window.start = start
	window.end = end
	window.Unlock()
	catchCtx, catchCancel := context.WithDeadline(ctx, end.Add(opt.catch))
	defer catchCancel()
	sampleCtx, sampleCancel := context.WithCancel(ctx)
	sampleDone := make(chan struct{})
	var samples scaleSamples
	go func() {
		defer close(sampleDone)
		ticker := time.NewTicker(opt.sampleEvery)
		defer ticker.Stop()
		lastTick, streak := int64(-1), 0
		for {
			begun := time.Now()
			if !begun.Before(end) {
				return
			}
			// 每次采样有自己的时限：读路径挂住时后面的采样还能继续（C3）。
			sctx, scancel := context.WithTimeout(sampleCtx, scaleSampleTimeout)
			body, err := getJSON(sctx, base+"/v1/markets/"+market+"/status")
			finished := time.Now()
			scancel()
			if sampleCtx.Err() != nil || !finished.Before(end) {
				// 窗口结束才返回的那一次：到窗口结束已等满 scaleSampleHung 的算不成功；
				// 窗口末前几毫秒才发起、被窗口结束取消的那一次两边都不算（C3 与 C6 共用这条例外）。
				if err != nil && begun.Before(end) && end.Sub(begun) >= scaleSampleHung {
					samples.fail(err, begun, start)
				}
				return
			}
			if err != nil {
				samples.fail(err, begun, start)
			} else {
				took := finished.Sub(begun).Seconds()
				samples.ok = append(samples.ok, took)
				if took > samples.slowest {
					samples.slowest = took
				}
				switch asString(body["state"]) {
				case "running":
				case "":
					samples.noState++
				default:
					samples.notRunning++
				}
				if tick, err := strconv.ParseInt(asString(body["logical_tick"]), 10, 64); err == nil {
					if tick == lastTick {
						streak++
					} else {
						streak = 0
					}
					if streak > samples.stalled {
						samples.stalled = streak
					}
					lastTick = tick
				}
			}
			select {
			case <-sampleCtx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	stopSample := sync.OnceFunc(func() { sampleCancel(); <-sampleDone })
	defer stopSample()
	timer := time.NewTimer(time.Until(end))
	defer timer.Stop()
	windowDone := false
	for !windowDone {
		select {
		case <-timer.C:
			windowDone = true
		case <-changed:
			if clientFailure() {
				return 1
			}
		case <-ctx.Done():
			fmt.Fprintln(stderr, "验收窗口超时。")
			return 1
		}
	}
	sampleCancel()
	// 此请求与之后的服务端及逐客户端追平共用固定的结束截止。
	endScrape := time.Now()
	endBody, err := getText(catchCtx, base+"/metrics")
	endScrapeDone := time.Now()
	if err != nil {
		fmt.Fprintf(stderr, "metrics 读取失败：%v。\n", err)
		if errors.Is(err, context.DeadlineExceeded) && catchCtx.Err() != nil {
			fmt.Fprintf(stderr, "scale 结束抓取耗尽追平时限 时限=%.3fs\n", opt.catch.Seconds())
		}
		return 1
	}
	committed, dispatched, valid := gaugePair(endBody)
	if !valid || committed <= 0 || dispatched < 0 {
		fmt.Fprintln(stderr, "水位指标缺失或非法。")
		return 1
	}
	target = committed
	endHist, ok := parseHist(endBody)
	if !ok {
		fmt.Fprintln(stderr, "写入直方图缺失。")
		return 1
	}
	writeP95, windowCommits, kind := histWindow(startHist, endHist)
	switch kind {
	case "restart":
		fmt.Fprintln(stderr, "窗口内重启。")
		return 1
	case "missing":
		fmt.Fprintln(stderr, "写入直方图缺失。")
		return 1
	}
	// C4：窗口一结束就探一次就绪。单独设时限，不与追平共用 5 秒截止；文案分 503 与超时或错误。
	readyCtx, readyCancel := context.WithTimeout(ctx, scaleReadyTimeout)
	_, readyErr := getText(readyCtx, base+"/readyz")
	readyCancel()
	readyAtEnd := "200"
	if readyErr != nil {
		if code := strings.TrimPrefix(readyErr.Error(), "status "); readyErr.Error() != code {
			readyAtEnd = code
		} else {
			readyAtEnd = "超时或错误"
		}
	}
	fmt.Fprintf(stderr, "scale 指标抓取偏移 起点=[%.6f,0]s 结束=[%.6f,%.6f]s；方括号是相对 T0、Tend 的「请求发起、请求完成」两个偏移，起点第二个数恒为 0，因为 T0 定义为起点抓取完成；计数抓取与时间边界非严格同瞬间\n", startScrape.Sub(start).Seconds(), endScrape.Sub(end).Seconds(), endScrapeDone.Sub(end).Seconds())
	finalDispatched := dispatched
	serverCaught := dispatched >= target
	var serverCompletedAt time.Time
	if serverCaught {
		serverCompletedAt = endScrapeDone
	}
	nextPoll := time.NewTimer(0)
	defer nextPoll.Stop()
	pollErrors := 0
	var pollErrorDetails []string
	printPollErrors := sync.OnceFunc(func() {
		if pollErrors == 0 {
			return
		}
		fmt.Fprintf(stderr, "scale 追平轮询错误 次数=%d\n", pollErrors)
		for _, detail := range pollErrorDetails {
			fmt.Fprintln(stderr, detail)
		}
	})
	defer printPollErrors()
	caught := false
	for {
		if clientFailure() {
			return 1
		}
		clientsCaught := true
		for _, item := range clients {
			item.mu.Lock()
			reached := item.last >= target
			if reached && !item.complete {
				item.complete = true
				item.completedAt = time.Now()
				item.cancel()
			}
			item.mu.Unlock()
			if !reached {
				clientsCaught = false
			}
		}
		if serverCaught && clientsCaught && catchCtx.Err() == nil {
			caught = true
			break
		}
		if catchCtx.Err() != nil {
			break
		}
		select {
		case <-catchCtx.Done():
		case <-changed:
		case <-nextPoll.C:
			if !serverCaught {
				body, err := getText(catchCtx, base+"/metrics")
				if err == nil {
					currentCommitted, last, ok := gaugePair(body)
					if !ok || currentCommitted <= 0 || last < 0 {
						fmt.Fprintln(stderr, "追平轮询水位指标缺失或非法。")
						return 1
					}
					finalDispatched = last
					serverCaught = last >= target
					if serverCaught {
						serverCompletedAt = time.Now()
					}
				} else {
					pollErrors++
					if len(pollErrorDetails) < 5 {
						pollErrorDetails = append(pollErrorDetails, fmt.Sprintf("scale 追平轮询错误 t=%.3fs 原因=%v", time.Since(end).Seconds(), err))
					}
				}
			}
			nextPoll.Reset(scalePollEvery)
		}
	}
	if caught {
		workers.Wait()
		if clientFailure() {
			return 1
		}
	}
	stopSample()
	// 逐路汇总：本路窗口内的事件数与本路的收到 p95。延迟小于 0 的样本是时钟倒挂，截到 0 并计数，只记录。
	var total, skewed int
	var minEvents, minEventsClient int
	var worstP95 float64
	var worstP95Client int
	var lags []float64
	for i, item := range clients {
		item.mu.Lock()
		last, count, completedAt := item.last, item.windowEvents, item.completedAt
		clientLags := append([]float64(nil), item.lags...)
		skew := item.clockSkew
		item.mu.Unlock()
		elapsed := "未追平"
		if !completedAt.IsZero() {
			elapsed = fmt.Sprintf("%.6fs", completedAt.Sub(end).Seconds())
		}
		clientP95 := percentile(clientLags, .95)
		fmt.Fprintf(stderr, "scale 客户端 %d 实收序号=%d 目标序号=%d 目标减实收=%s 追平耗时=%s 收到p95=%.3fs 窗口事件数=%d\n", i+1, last, target, scaleGap(target-last), elapsed, clientP95, count)
		if count == 0 {
			fmt.Fprintln(stderr, "压测期间没有事件。")
			return 1
		}
		if worstP95Client == 0 || clientP95 > worstP95 {
			worstP95, worstP95Client = clientP95, i+1
		}
		if minEventsClient == 0 || count < minEvents {
			minEvents, minEventsClient = count, i+1
		}
		total += count
		skewed += skew
		lags = append(lags, clientLags...)
	}
	sizes := parseTableBytes(endBody)
	for _, name := range scaleTables {
		_, found := sizes[name]
		if !found {
			fmt.Fprintln(stderr, "表体积指标缺失。")
			return 1
		}
	}
	reqP95, reqN := percentile(samples.ok, .95), len(samples.ok)
	for i, detail := range samples.errors {
		fmt.Fprintf(stderr, "scale 请求错误 %d %s\n", i+1, detail)
	}
	serverElapsed := "未追平"
	if !serverCompletedAt.IsZero() {
		serverElapsed = fmt.Sprintf("%.6fs", serverCompletedAt.Sub(end).Seconds())
	}
	fmt.Fprintf(stderr, "scale 服务端 目标序号=%d 追平后已发送序号=%d 目标减已发送=%s 追平耗时=%s\n", target, finalDispatched, scaleGap(target-finalDispatched), serverElapsed)
	fmt.Fprintf(stderr, "scale 订阅路数=%d 窗口秒数=%.3f 每路平均事件数=%d 成功采样数=%d 请求错误=%d 请求p95=%.3fs 写入p95上限=%.3fs 合并收到p95（仅记录）=%.3fs 窗口末已提交序号=%d 窗口末已发送序号=%d\n", opt.clients, opt.window.Seconds(), total/opt.clients, reqN, samples.failed, reqP95, writeP95, percentile(lags, .95), committed, dispatched)

	// 宽限从追平结束起算，不从基线读回起算。基线是宽限里的第一次读数，之后每 200 毫秒读一次，读到截止为止，
	// 不提前结束：C1 的计量区间要到宽限结束，跨过窗口末的停摆才不会只按窗口里那一段算。
	// 宽限里的每次读数都受宽限截止约束。C5 看基线到末次读数之间提交计数前进了多少；
	// C2 的终值取宽限内最后一次 HTTP 成功读回的正文；缺计数行也替换有效标记。
	var advance, baseCount, lastCount int64
	graceFailed, regressed := false, false
	reads := 0
	intervalEnd := endScrapeDone
	startCount, _ := metricCounter(startBody, "market_tick_commit_seconds_count")
	commitsSeen := int64(windowCommits)
	startCounters, startCountersOK := counters(startBody)
	finalCounters, finalCountersOK := counters(endBody)
	if caught {
		caughtAt := time.Now()
		graceCtx, graceCancel := context.WithDeadline(ctx, caughtAt.Add(opt.grace))
		defer graceCancel()
		// scrape 读一次 /metrics：提交计数给 C1 与 C5，两行计数给 C2，各自判断有没有读到。
		scrape := func() (count int64, countOK bool, pair counterPair, countersOK bool, cut bool, err error) {
			pctx, pcancel := context.WithTimeout(graceCtx, scalePollTimeout)
			defer pcancel()
			body, err := getText(pctx, base+"/metrics")
			if err != nil {
				deadline, _ := pctx.Deadline()
				return 0, false, counterPair{}, false, scaleDeadlineCut(ctx, graceCtx, deadline, err), err
			}
			count, countOK = metricCounter(body, "market_tick_commit_seconds_count")
			pair, countersOK = counters(body)
			return count, countOK, pair, countersOK, false, nil
		}
		poll := time.NewTimer(0)
		defer poll.Stop()
	reading:
		for {
			select {
			case <-graceCtx.Done():
				break reading
			case <-poll.C:
			}
			count, countOK, pair, countersOK, cut, err := scrape()
			if cut && reads >= 2 {
				fmt.Fprintln(stderr, "scale 宽限截止切断末次读数，仅记录。")
				break reading
			}
			if err == nil {
				finalCounters, finalCountersOK = pair, countersOK
			}
			if err != nil || !countOK {
				graceFailed = true
				if reads == 0 {
					// 区间的末尾一次都没读到：结束抓取那次数值不能充当终值。
					if err != nil {
						finalCountersOK = false
					}
					fmt.Fprintf(stderr, "scale 宽限 基线读取失败：%v\n", err)
				} else {
					fmt.Fprintf(stderr, "scale 宽限 轮询读取失败：%v\n", err)
				}
			} else {
				if reads > 0 && count < lastCount {
					regressed = true
					fmt.Fprintln(stderr, "scale 宽限 提交计数回退。")
				}
				if reads == 0 {
					baseCount = count
				}
				lastCount = count
				commitsSeen = count - startCount
				intervalEnd = time.Now()
				reads++
			}
			poll.Reset(scalePollEvery)
		}
		if reads >= 2 {
			advance = lastCount - baseCount
		} else {
			graceFailed = true
		}
	}

	// ---- 判据逐条评估：一行一条，通过时也列；不通过的另按编号写一句带实测值的话。 ----
	// C1 的时长取两次读数之间的实际秒数：追平慢时区间变长，门槛跟着涨。
	seconds := intervalEnd.Sub(startScrape).Seconds()
	needCommits := scaleNeed(scaleCommitRatio, seconds, 1)
	needSamples := scaleNeed(scaleSampleRatio, opt.window.Seconds(), opt.sampleEvery.Seconds())
	needEvents := scaleNeed(scaleEventsPerSec, opt.window.Seconds(), 1)
	startCommitted, _, _ := gaugePair(startBody)
	kickDelta, dbDelta := int64(-1), int64(-1)
	kickText, dbText := "缺失", "缺失"
	if startCountersOK && finalCountersOK {
		kickDelta, dbDelta = finalCounters.kicks-startCounters.kicks, finalCounters.dbErrors-startCounters.dbErrors
		kickText, dbText = strconv.FormatInt(kickDelta, 10), strconv.FormatInt(dbDelta, 10)
	}
	type judged struct {
		id, name, measured, need string
		pass                     bool
	}
	var rows []judged
	judge := func(id, name, measured, need string, pass bool) {
		rows = append(rows, judged{id, name, measured, need, pass})
	}
	var v verdicts
	// C1 区间内提交数：计量区间从起点抓取到宽限结束；没追平时量不到宽限，只到 Tend。
	c1Pass := true
	switch {
	case caught && (graceFailed || regressed):
		v.add("C1 宽限里读不到提交计数或计数回退，量不到宽限结束，见「scale 宽限」各行。")
		c1Pass = false
	case commitsSeen == 0:
		v.add("C1 计量区间内无提交。")
		c1Pass = false
	case commitsSeen < int64(needCommits):
		if caught {
			v.add("C1 计量区间内提交数不足：%d 次，门槛 %d 次。", commitsSeen, needCommits)
		} else {
			v.add("C1 只量到 Tend（没有追平）：提交 %d 次，门槛 %d 次。", commitsSeen, needCommits)
		}
		c1Pass = false
	}
	judge("C1", "区间内提交数", fmt.Sprintf("%d次/%.1f秒", commitsSeen, seconds), fmt.Sprintf("%d次", needCommits), c1Pass)
	// C2 踢除与数据库错误：从起点抓取到宽限结束
	switch {
	case !startCountersOK:
		v.add("C2 起点抓取里缺踢除或数据库错误计数。")
	case !finalCountersOK:
		v.add("C2 终值读不到。")
	case kickDelta < 0 || dbDelta < 0:
		v.add("C2 计数回退，区间内服务端重启。")
	case kickDelta != 0 || dbDelta != 0:
		v.add("C2 区间内踢除 %d 路，数据库错误加 %d。", kickDelta, dbDelta)
	}
	judge("C2", "踢除与数据库错误", "踢除"+kickText+" 数据库错误"+dbText, "都是0", startCountersOK && finalCountersOK && kickDelta == 0 && dbDelta == 0)
	// C3 状态采样与读路径连续性
	if samples.notRunning > 0 || samples.noState > 0 {
		v.add("C3 状态不是 running：%d 次采样是别的状态，%d 次缺 state。", samples.notRunning, samples.noState)
	}
	if reqN < needSamples {
		v.add("C3 成功采样不足：%d 次，门槛 %d 次；不成功 %d 次。", reqN, needSamples, samples.failed)
	}
	judge("C3", "状态采样", fmt.Sprintf("成功%d次 非running%d 缺state%d", reqN, samples.notRunning, samples.noState), fmt.Sprintf("成功%d次 都是running", needSamples),
		samples.notRunning == 0 && samples.noState == 0 && reqN >= needSamples)
	// C4 结束时的就绪探测
	if readyAtEnd != "200" {
		v.add("C4 窗口结束时未就绪：/readyz %s。", readyAtEnd)
	}
	judge("C4", "结束时就绪", readyAtEnd, "200", readyAtEnd == "200")
	// C5 追平后写入端仍在前进；没追平时量不到宽限。
	// 登记的边界：宽限里已前进满 2 次之后写入端再停摆（计数不动、读数正常）不在判定内。
	switch {
	case !caught:
	case graceFailed || regressed:
		v.add("C5 追平后写入端没有继续前进：宽限 %.1f 秒内有读取失败或计数回退，见「scale 宽限」各行。", opt.grace.Seconds())
	case advance < scaleAdvance:
		v.add("C5 追平后写入端没有继续前进：宽限 %.1f 秒内提交计数只前进 %d 次，门槛 %d 次。", opt.grace.Seconds(), advance, scaleAdvance)
	}
	c5Measured := "未评估（没有追平）"
	if caught {
		c5Measured = fmt.Sprintf("%d次/%.1f秒", advance, opt.grace.Seconds())
	}
	judge("C5", "追平后前进", c5Measured, fmt.Sprintf("%d次", scaleAdvance), caught && !graceFailed && !regressed && advance >= scaleAdvance)
	// C6 请求质量
	if samples.failed > 0 {
		v.add("C6 请求错误 %d 次。", samples.failed)
	}
	if reqN == 0 || math.IsNaN(reqP95) || math.IsInf(reqP95, 0) {
		v.add("C6 请求样本为空或请求 p95 不是有限数。")
	} else if reqP95 >= opt.requestP95 {
		v.add("C6 请求 p95 达到 %.3f 秒。", opt.requestP95)
	}
	judge("C6", "请求质量", fmt.Sprintf("错误%d次 p95=%.3fs 最慢=%.3fs", samples.failed, reqP95, samples.slowest), fmt.Sprintf("错误0次 p95<%.3fs", opt.requestP95),
		samples.failed == 0 && reqN > 0 && !math.IsNaN(reqP95) && !math.IsInf(reqP95, 0) && reqP95 < opt.requestP95)
	// C7 事件密度
	if int64(minEvents) < int64(needEvents) {
		v.add("C7 事件密度不足：第 %d 路窗口内 %d 条，门槛 %d 条（压测口径 1500 标的、每步 2%% 成交概率，期望约每秒 30 条）。", minEventsClient, minEvents, needEvents)
	}
	judge("C7", "事件密度", fmt.Sprintf("最少第%d路%d条", minEventsClient, minEvents), fmt.Sprintf("%d条", needEvents), int64(minEvents) >= int64(needEvents))
	// 原有的两条门槛：写入 p95；收到 p95 按每路判定，合并值只输出。
	if writeP95 >= .25 {
		v.add("写入 p95 达到 250 毫秒。")
	}
	judge("写入p95", "写入延迟", fmt.Sprintf("%.3fs", writeP95), "<0.250s", writeP95 < .25)
	if worstP95 >= 1 {
		v.add("收到事件 p95 达到 1 秒：第 %d 路 %.3fs。", worstP95Client, worstP95)
	}
	judge("每路收到p95", "每路收到延迟", fmt.Sprintf("最差第%d路%.3fs", worstP95Client, worstP95), "<1.000s", worstP95 < 1)

	printPollErrors()
	for _, row := range rows {
		state := "通过"
		if !row.pass {
			state = "不通过"
		}
		fmt.Fprintf(stderr, "scale 判据 %s %s 实测=%s 门槛=%s %s\n", row.id, row.name, row.measured, row.need, state)
	}
	fmt.Fprintf(stderr, "scale 只记录 起点已提交=%d logical_tick连续未前进最多=%d次 时钟倒挂样本=%d\n", startCommitted, samples.stalled, skewed)
	for _, line := range v {
		fmt.Fprintln(stderr, line)
	}
	if readyAtEnd != "200" && kickDelta >= 0 && dbDelta != 0 {
		fmt.Fprintln(stderr, "归因提示：就绪探测自己 Ping 失败也会让数据库错误加一，C4 与 C2 同时不通过时先看 C4。")
	}
	for _, name := range scaleTables {
		fmt.Fprintf(stderr, "scale 表 %s 字节=%d\n", name, sizes[name])
	}
	if !caught {
		fmt.Fprintf(stderr, "结束后 %g 秒内没有追平。\n", opt.catch.Seconds())
		return 1
	}
	if len(v) > 0 {
		return 1
	}
	fmt.Fprint(stderr, "scale 通过")
	for _, row := range rows {
		fmt.Fprintf(stderr, " %s=%s", row.name, row.measured)
	}
	fmt.Fprintln(stderr)
	return 0
}
