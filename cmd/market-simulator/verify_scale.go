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

	"github.com/coder/websocket"
)

type scaleClient struct {
	mu           sync.Mutex
	last         int64
	windowEvents int
	lags         []float64
	err          error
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
}

type scaleWindow struct {
	sync.RWMutex
	start, end time.Time
}

func verifyScaleRun(base, market string, stderr io.Writer, opt scaleOptions) int {
	if opt.window <= 0 {
		opt.window = 60 * time.Second
	}
	if opt.clients <= 0 {
		opt.clients = 10
	}
	if opt.catch <= 0 {
		opt.catch = 5 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), opt.window+opt.catch+15*time.Second)
	defer cancel()
	if verifyReady(base, stderr) != 0 {
		return 1
	}
	fmt.Fprintf(stderr, "scale 硬件 %s\n", containerHardware())
	status, err := getJSON(ctx, base+"/v1/markets/"+market+"/status")
	if err != nil {
		fmt.Fprintln(stderr, "status 读取失败。")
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
				fail(fmt.Errorf("subscribed 确认帧无效"))
				return
			}
			high, err := strconv.ParseInt(asString(subscribed["replay_until_seq"]), 10, 64)
			if err != nil || high < cursor {
				fail(fmt.Errorf("subscribed 回放水位无效"))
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
					fail(err)
					return
				}
				if seq != last+1 {
					if first {
						fail(errScaleFirst)
					} else {
						fail(fmt.Errorf("序号不连续"))
					}
					return
				}
				first = false
				stamp := asString(body["generated_at"])
				if !millisStamp(stamp) {
					fail(errScaleMillis)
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
	clientFailure := func() bool {
		for i, item := range clients {
			item.mu.Lock()
			err := item.err
			item.mu.Unlock()
			if err == nil {
				continue
			}
			switch {
			case errors.Is(err, errScaleFirst):
				fmt.Fprintln(stderr, "压测首条序号不连续。")
			case errors.Is(err, errScaleMillis):
				fmt.Fprintln(stderr, "generated_at 缺少毫秒。")
			case strings.Contains(err.Error(), "序号不连续"):
				fmt.Fprintf(stderr, "订阅 %d 序号不连续。\n", i+1)
			default:
				fmt.Fprintf(stderr, "订阅 %d 失败：%v。\n", i+1, err)
			}
			return true
		}
		return false
	}
	for count := 0; count < opt.clients; {
		select {
		case <-ready:
			count++
		case <-changed:
			if clientFailure() {
				return 1
			}
		case <-ctx.Done():
			fmt.Fprintln(stderr, "订阅准备超时。")
			return 1
		}
	}
	if clientFailure() {
		return 1
	}
	startScrape := time.Now()
	startBody, err := getText(ctx, base+"/metrics")
	if err != nil {
		fmt.Fprintln(stderr, "metrics 读取失败。")
		return 1
	}
	startHist, ok := parseHist(startBody)
	if !ok {
		fmt.Fprintln(stderr, "写入直方图缺失。")
		return 1
	}
	start := time.Now()
	end := start.Add(opt.window)
	window.Lock()
	window.start = start
	window.end = end
	window.Unlock()
	catchCtx, catchCancel := context.WithDeadline(ctx, end.Add(opt.catch))
	defer catchCancel()
	var reqMu sync.Mutex
	var samples []float64
	var reqErrors []string
	reqFailed := 0
	sampleCtx, sampleCancel := context.WithCancel(ctx)
	sampleDone := make(chan struct{})
	go func() {
		defer close(sampleDone)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			begun := time.Now()
			if !begun.Before(end) {
				return
			}
			_, err := getJSON(sampleCtx, base+"/v1/markets/"+market+"/status")
			finished := time.Now()
			if sampleCtx.Err() != nil || begun.Before(start) || !finished.Before(end) {
				return
			}
			reqMu.Lock()
			if err != nil {
				reqFailed++
				if len(reqErrors) < 5 {
					reqErrors = append(reqErrors, fmt.Sprintf("t=%.1fs %v", begun.Sub(start).Seconds(), err))
				}
			} else {
				samples = append(samples, finished.Sub(begun).Seconds())
			}
			reqMu.Unlock()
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
		fmt.Fprintln(stderr, "metrics 读取失败。")
		return 1
	}
	committed, dispatched, valid := gaugePair(endBody)
	if !valid || committed <= 0 || dispatched < 0 {
		fmt.Fprintln(stderr, "水位指标缺失或非法。")
		return 1
	}
	target := committed
	endHist, ok := parseHist(endBody)
	if !ok {
		fmt.Fprintln(stderr, "写入直方图缺失。")
		return 1
	}
	writeP95, _, kind := histWindow(startHist, endHist)
	switch kind {
	case "restart":
		fmt.Fprintln(stderr, "窗口内重启。")
		return 1
	case "empty":
		fmt.Fprintln(stderr, "窗口内无提交。")
		return 1
	case "missing":
		fmt.Fprintln(stderr, "写入直方图缺失。")
		return 1
	}
	fmt.Fprintf(stderr, "scale T0=%s Tend=%s\n", start.UTC().Format(time.RFC3339Nano), end.UTC().Format(time.RFC3339Nano))
	fmt.Fprintf(stderr, "scale 指标抓取偏移 起点=[%.6f,0]s 结束=[%.6f,%.6f]s；计数抓取与时间边界非严格同瞬间\n", startScrape.Sub(start).Seconds(), endScrape.Sub(end).Seconds(), endScrapeDone.Sub(end).Seconds())
	finalDispatched := dispatched
	serverCaught := dispatched >= target
	var serverCompletedAt time.Time
	if serverCaught {
		serverCompletedAt = endScrapeDone
	}
	nextPoll := time.NewTimer(0)
	defer nextPoll.Stop()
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
				}
			}
			nextPoll.Reset(200 * time.Millisecond)
		}
	}
	if caught {
		workers.Wait()
		if clientFailure() {
			return 1
		}
	}
	stopSample()
	var total int
	var lags []float64
	for i, item := range clients {
		item.mu.Lock()
		last, count, completedAt := item.last, item.windowEvents, item.completedAt
		clientLags := append([]float64(nil), item.lags...)
		item.mu.Unlock()
		elapsed := "未追平"
		if !completedAt.IsZero() {
			elapsed = fmt.Sprintf("%.6fs", completedAt.Sub(end).Seconds())
		}
		fmt.Fprintf(stderr, "scale 客户端 %d 实收=%d 目标=%d 水位差=%d 追平耗时=%s\n", i+1, last, target, target-last, elapsed)
		if count == 0 {
			fmt.Fprintln(stderr, "压测期间没有事件。")
			return 1
		}
		total += count
		lags = append(lags, clientLags...)
	}
	sizes := parseTableBytes(endBody)
	for _, name := range scaleTables {
		value, found := sizes[name]
		if !found {
			fmt.Fprintln(stderr, "表体积指标缺失。")
			return 1
		}
		fmt.Fprintf(stderr, "scale 表 %s 字节=%d\n", name, value)
	}
	reqMu.Lock()
	reqP95, reqN := percentile(samples, .95), len(samples)
	failures := reqFailed
	details := append([]string(nil), reqErrors...)
	reqMu.Unlock()
	for i, detail := range details {
		fmt.Fprintf(stderr, "scale 请求错误 %d %s\n", i+1, detail)
	}
	receiveP95 := percentile(lags, .95)
	serverElapsed := "未追平"
	if !serverCompletedAt.IsZero() {
		serverElapsed = fmt.Sprintf("%.6fs", serverCompletedAt.Sub(end).Seconds())
	}
	fmt.Fprintf(stderr, "scale 服务端 目标=%d 最终已发送=%d 水位差=%d 追平耗时=%s\n", target, finalDispatched, target-finalDispatched, serverElapsed)
	fmt.Fprintf(stderr, "scale 订阅=%d 秒=%.0f 事件=%d 请求样本=%d 请求错误=%d 请求p95=%.3fs 写入p95上限=%.3fs 收到p95=%.3fs 已提交=%d 已发送=%d\n", opt.clients, opt.window.Seconds(), total/opt.clients, reqN, failures, reqP95, writeP95, receiveP95, committed, dispatched)
	if !caught {
		fmt.Fprintln(stderr, "结束后 5 秒内没有追平。")
		return 1
	}
	if writeP95 >= .25 {
		fmt.Fprintln(stderr, "写入 p95 达到 250 毫秒。")
		return 1
	}
	if receiveP95 >= 1 {
		fmt.Fprintln(stderr, "收到事件 p95 达到 1 秒。")
		return 1
	}
	if reqN == 0 || math.IsNaN(reqP95) || math.IsInf(reqP95, 0) {
		fmt.Fprintln(stderr, "请求样本为空或请求 p95 不是有限数。")
		return 1
	}
	return 0
}
