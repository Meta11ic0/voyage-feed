package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"
)

var errScaleFirst = errors.New("压测首条序号不连续")
var errScaleMillis = errors.New("generated_at 缺少毫秒")

var scaleTables = []string{"market_events", "bars_1m", "instrument_states", "instruments"}

func verifyCommand(args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("verify", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	base := fs.String("base-url", "http://127.0.0.1:8787", "base")
	market := fs.String("market", "one-piece-dev", "market")
	profile := fs.String("profile", "", "profile")
	if err := fs.Parse(args); err != nil {
		fmt.Fprintln(stderr, "verify 参数无效。")
		return 2
	}
	switch *profile {
	case "ready":
		return verifyReady(strings.TrimRight(*base, "/"), stderr)
	case "smoke":
		return verifySmoke(strings.TrimRight(*base, "/"), *market, stderr)
	case "scale":
		return verifyScale(strings.TrimRight(*base, "/"), *market, stderr)
	default:
		fmt.Fprintln(stderr, "verify 需要 --profile ready、smoke 或 scale。")
		return 2
	}
}

func verifyReady(base string, stderr io.Writer) int {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/readyz", nil)
	if err != nil {
		fmt.Fprintln(stderr, "readyz 请求失败。")
		return 1
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		fmt.Fprintln(stderr, "readyz 没有响应。")
		return 1
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintln(stderr, "readyz 未就绪。")
		return 1
	}
	return 0
}

func verifySmoke(base, market string, stderr io.Writer) int {
	return verifySmokeWithin(base, market, stderr, 20*time.Second)
}

func verifySmokeWithin(base, market string, stderr io.Writer, budget time.Duration) int {
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()
	deadline := time.Now().Add(budget)
	for {
		if verifyReady(base, io.Discard) == 0 {
			break
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			fmt.Fprintln(stderr, "smoke 等待就绪超时。")
			return 1
		}
		time.Sleep(20 * time.Millisecond)
	}
	first, err := getJSON(ctx, base+"/v1/markets/"+market+"/status")
	if err != nil {
		fmt.Fprintln(stderr, "status 读取失败。")
		return 1
	}
	startTick, startSeq, ok := smokeWatermark(first)
	if !ok {
		fmt.Fprintln(stderr, "status 水位无效。")
		return 1
	}
	tick, high := startTick, startSeq
	var status map[string]any
	for {
		status, err = getJSON(ctx, base+"/v1/markets/"+market+"/status")
		if err != nil {
			if ctx.Err() != nil {
				fmt.Fprintln(stderr, "水位没有同时上涨。")
				return 1
			}
			fmt.Fprintln(stderr, "status 读取失败。")
			return 1
		}
		nextTick, nextSeq, ok := smokeWatermark(status)
		if !ok {
			fmt.Fprintln(stderr, "status 水位无效。")
			return 1
		}
		if nextTick < tick || nextSeq < high {
			fmt.Fprintln(stderr, "status 水位回退。")
			return 1
		}
		tick, high = nextTick, nextSeq
		if tick > startTick && high > startSeq {
			break
		}
		if ctx.Err() != nil {
			fmt.Fprintln(stderr, "水位没有同时上涨。")
			return 1
		}
		time.Sleep(20 * time.Millisecond)
	}
	snap, err := getJSON(ctx, base+"/v1/markets/"+market+"/snapshot")
	if err != nil {
		fmt.Fprintln(stderr, "snapshot 读取失败。")
		return 1
	}
	if err := smokeHistory(ctx, base+"/v1/markets/"+market+"/events", status["first_retained_seq"]); err != nil {
		fmt.Fprintf(stderr, "events 读取失败：%v。\n", err)
		return 1
	}
	if _, err := getJSON(ctx, base+"/v1/markets/"+market+"/sectors"); err != nil {
		fmt.Fprintln(stderr, "sectors 读取失败。")
		return 1
	}
	symbol := tradedSymbol(snap)
	if symbol == "" {
		fmt.Fprintln(stderr, "快照里没有成交。")
		return 1
	}
	if _, err := getJSON(ctx, base+"/v1/markets/"+market+"/bars?symbol="+symbol+"&interval=1m"); err != nil {
		fmt.Fprintln(stderr, "bars 读取失败。")
		return 1
	}
	asOf := asString(snap["as_of_seq"])
	wsURL := strings.Replace(base, "http", "ws", 1) + "/v1/stream?market_id=" + market + "&after_seq=" + asOf
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		fmt.Fprintln(stderr, "订阅失败。")
		return 1
	}
	events, err := readBusiness(ctx, conn, 5)
	conn.Close(websocket.StatusNormalClosure, "")
	conn.CloseNow()
	if err != nil || len(events) < 5 {
		fmt.Fprintln(stderr, "实时事件不足。")
		return 1
	}
	asOfN, asErr := strconv.ParseInt(asOf, 10, 64)
	firstN, firstErr := strconv.ParseInt(asString(events[0]["event_seq"]), 10, 64)
	if asErr != nil || firstErr != nil || firstN != asOfN+1 {
		fmt.Fprintln(stderr, "快照后首条序号不连续。")
		return 1
	}
	for i := 1; i < len(events); i++ {
		prev, errPrev := strconv.ParseInt(asString(events[i-1]["event_seq"]), 10, 64)
		cur, errCur := strconv.ParseInt(asString(events[i]["event_seq"]), 10, 64)
		if errPrev != nil || errCur != nil || cur != prev+1 {
			fmt.Fprintln(stderr, "实时事件序号不连续。")
			return 1
		}
	}
	last := events[len(events)-1]
	lastN, _ := strconv.ParseInt(asString(last["event_seq"]), 10, 64)
	againURL := strings.Replace(base, "http", "ws", 1) + "/v1/stream?market_id=" + market + "&after_seq=" + asString(last["event_seq"])
	conn, _, err = websocket.Dial(ctx, againURL, nil)
	if err != nil {
		fmt.Fprintln(stderr, "重连失败。")
		return 1
	}
	defer conn.CloseNow()
	more, err := readBusiness(ctx, conn, 1)
	if err != nil || len(more) == 0 {
		fmt.Fprintln(stderr, "重连没有补到事件。")
		return 1
	}
	gotN, gotErr := strconv.ParseInt(asString(more[0]["event_seq"]), 10, 64)
	if gotErr != nil || gotN != lastN+1 {
		fmt.Fprintln(stderr, "重连首条序号不连续。")
		return 1
	}
	want := more[0]
	for want["type"] != "trade" {
		extra, err := readBusiness(ctx, conn, 1)
		if err != nil || len(extra) == 0 || len(more) >= 20 {
			fmt.Fprintln(stderr, "重连没有读到成交。")
			return 1
		}
		more = append(more, extra[0])
		want = extra[0]
	}
	seq := asString(want["event_seq"])
	prev, _ := strconv.ParseInt(seq, 10, 64)
	page, err := getJSON(ctx, fmt.Sprintf("%s/v1/markets/%s/events?after_seq=%d&limit=20", base, market, prev-1))
	if err != nil {
		fmt.Fprintln(stderr, "重连对照失败。")
		return 1
	}
	if !sameEvent(want, findEvent(page, seq)) {
		fmt.Fprintln(stderr, "重连事件与 REST 不一致。")
		return 1
	}
	if !millisStamp(asString(want["generated_at"])) {
		fmt.Fprintln(stderr, "generated_at 小数不足三位。")
		return 1
	}
	fmt.Fprintf(stderr, "smoke 通过 tick=%d seq=%d 首条=%s 重连=%d 对照=trade\n", tick, high, asString(events[0]["event_seq"]), gotN)
	return 0
}

func smokeWatermark(status map[string]any) (tick, seq int64, ok bool) {
	tick, tickErr := strconv.ParseInt(asString(status["logical_tick"]), 10, 64)
	seq, seqErr := strconv.ParseInt(asString(status["last_event_seq"]), 10, 64)
	return tick, seq, tickErr == nil && seqErr == nil && tick >= 0 && seq >= 0
}

func smokeHistory(ctx context.Context, url string, retainedValue any) error {
	retained, err := strconv.ParseInt(asString(retainedValue), 10, 64)
	if err != nil || retained < 1 {
		return errors.New("保留水位无效")
	}
	const maxAttempts = 4
	for attempt := 1; ; attempt++ {
		_, err := getJSON(ctx, fmt.Sprintf("%s?after_seq=%d&limit=5", url, retained-1))
		var expired *expiredHistoryCursor
		if attempt == maxAttempts || !errors.As(err, &expired) || expired.retained <= retained {
			return err
		}
		retained = expired.retained
	}
}

type scaleOptions struct {
	window  time.Duration
	clients int
	catch   time.Duration
}

func verifyScale(base, market string, stderr io.Writer) int {
	return verifyScaleRun(base, market, stderr, scaleOptions{window: 60 * time.Second, clients: 10, catch: 5 * time.Second})
}

func containerHardware() string {
	mem := "unknown"
	if raw, err := os.ReadFile("/proc/meminfo"); err == nil {
		for _, line := range strings.Split(string(raw), "\n") {
			if strings.HasPrefix(line, "MemTotal:") {
				mem = strings.TrimSpace(strings.TrimPrefix(line, "MemTotal:"))
				break
			}
		}
	}
	cgroup := "unknown"
	for _, path := range []string{"/sys/fs/cgroup/memory.max", "/sys/fs/cgroup/memory/memory.limit_in_bytes"} {
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		cgroup = strings.TrimSpace(string(raw))
		break
	}
	return fmt.Sprintf("视角=容器 nproc=%d mem_total=%s cgroup_memory=%s", runtime.NumCPU(), mem, cgroup)
}

var commitHistBounds = [...]float64{0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2, math.Inf(1)}

type histSnap struct {
	bounds []float64
	counts []uint64
	count  uint64
}

func histCount(text string) (uint64, bool) {
	if text == "" {
		return 0, false
	}
	for _, c := range text {
		if c < '0' || c > '9' {
			return 0, false
		}
	}
	count, err := strconv.ParseUint(text, 10, 64)
	return count, err == nil
}
func validHist(snap histSnap) bool {
	if len(snap.bounds) != len(commitHistBounds) || len(snap.counts) != len(commitHistBounds) {
		return false
	}
	for i, bound := range snap.bounds {
		if bound != commitHistBounds[i] || i > 0 && snap.counts[i] < snap.counts[i-1] {
			return false
		}
	}
	return snap.count == snap.counts[len(snap.counts)-1]
}
func parseHist(body string) (histSnap, bool) {
	var snap histSnap
	seenCount := false
	const prefix = "market_tick_commit_seconds_bucket{le=\""
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(line, "market_tick_commit_seconds_count") {
			fields := strings.Fields(line)
			if seenCount || len(fields) != 2 || fields[0] != "market_tick_commit_seconds_count" {
				return snap, false
			}
			count, ok := histCount(fields[1])
			if !ok {
				return snap, false
			}
			snap.count = count
			seenCount = true
			continue
		}
		if !strings.HasPrefix(line, "market_tick_commit_seconds_bucket") {
			continue
		}
		if !strings.HasPrefix(line, prefix) {
			return snap, false
		}
		parts := strings.SplitN(strings.TrimPrefix(line, prefix), "\"} ", 2)
		if len(parts) != 2 {
			return snap, false
		}
		var bound float64
		if parts[0] == "+Inf" {
			bound = math.Inf(1)
		} else {
			parsed, err := strconv.ParseFloat(parts[0], 64)
			if err != nil || math.IsNaN(parsed) || math.IsInf(parsed, 0) {
				return snap, false
			}
			bound = parsed
		}
		count, ok := histCount(strings.TrimSpace(parts[1]))
		if !ok {
			return snap, false
		}
		snap.bounds = append(snap.bounds, bound)
		snap.counts = append(snap.counts, count)
	}
	return snap, seenCount && validHist(snap)
}

func histWindow(start, end histSnap) (p95 float64, total uint64, kind string) {
	if !validHist(start) || !validHist(end) {
		return math.Inf(1), 0, "missing"
	}
	delta := make([]uint64, len(end.counts))
	for i := range end.counts {
		if start.bounds[i] != end.bounds[i] {
			return math.Inf(1), 0, "missing"
		}
		if end.counts[i] < start.counts[i] {
			return 0, 0, "restart"
		}
		delta[i] = end.counts[i] - start.counts[i]
		if i > 0 && delta[i] < delta[i-1] {
			return 0, 0, "restart"
		}
	}
	total = delta[len(delta)-1]
	if end.count < start.count || end.count-start.count != total {
		return 0, 0, "restart"
	}
	if total == 0 {
		return 0, 0, "empty"
	}
	need := 0.95 * float64(total)
	p95 = math.Inf(1)
	for i, count := range delta {
		if float64(count) >= need {
			return end.bounds[i], total, "ok"
		}
	}
	return p95, total, "ok"
}

func gaugePair(body string) (committed, dispatched int64, ok bool) {
	ok = true
	for _, line := range strings.Split(body, "\n") {
		switch {
		case strings.HasPrefix(line, "market_event_last_committed "):
			v, err := strconv.ParseInt(strings.TrimSpace(strings.TrimPrefix(line, "market_event_last_committed ")), 10, 64)
			if err != nil {
				ok = false
			} else {
				committed = v
			}
		case strings.HasPrefix(line, "market_event_last_dispatched "):
			v, err := strconv.ParseInt(strings.TrimSpace(strings.TrimPrefix(line, "market_event_last_dispatched ")), 10, 64)
			if err != nil {
				ok = false
			} else {
				dispatched = v
			}
		}
	}
	if !strings.Contains(body, "market_event_last_committed ") || !strings.Contains(body, "market_event_last_dispatched ") {
		ok = false
	}
	return committed, dispatched, ok
}

func parseTableBytes(body string) map[string]int64 {
	out := map[string]int64{}
	const prefix = "market_db_table_bytes{table=\""
	for _, line := range strings.Split(body, "\n") {
		if !strings.HasPrefix(line, prefix) {
			continue
		}
		rest := strings.TrimPrefix(line, prefix)
		parts := strings.SplitN(rest, "\"} ", 2)
		if len(parts) != 2 {
			continue
		}
		value, err := strconv.ParseInt(strings.TrimSpace(parts[1]), 10, 64)
		if err != nil {
			continue
		}
		out[parts[0]] = value
	}
	return out
}

func millisStamp(stamp string) bool {
	dot := strings.LastIndex(stamp, ".")
	if dot < 0 || dot+1 >= len(stamp) {
		return false
	}
	n := 0
	for _, c := range stamp[dot+1:] {
		if c < '0' || c > '9' {
			break
		}
		n++
	}
	return n >= 3
}

func getText(ctx context.Context, url string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	return string(body), err
}

func percentile(values []float64, p float64) float64 {
	if len(values) == 0 {
		return math.Inf(1)
	}
	sorted := append([]float64(nil), values...)
	sort.Float64s(sorted)
	index := int(math.Ceil(p*float64(len(sorted)))) - 1
	if index < 0 {
		index = 0
	}
	if index >= len(sorted) {
		index = len(sorted) - 1
	}
	return sorted[index]
}

type expiredHistoryCursor struct {
	retained int64
}

func (e *expiredHistoryCursor) Error() string {
	return fmt.Sprintf("保留水位已推进到 %d", e.retained)
}

func getJSON(ctx context.Context, url string) (map[string]any, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusGone {
		var body struct {
			Error struct {
				Code    string            `json:"code"`
				Details map[string]string `json:"details"`
			} `json:"error"`
		}
		if json.NewDecoder(resp.Body).Decode(&body) == nil && body.Error.Code == "cursor_expired" {
			retained, err := strconv.ParseInt(body.Error.Details["first_retained_seq"], 10, 64)
			if err == nil && retained > 0 {
				return nil, &expiredHistoryCursor{retained: retained}
			}
		}
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}
	dec := json.NewDecoder(resp.Body)
	dec.UseNumber()
	var body map[string]any
	err = dec.Decode(&body)
	return body, err
}

func readBusiness(ctx context.Context, conn *websocket.Conn, need int) ([]map[string]any, error) {
	var out []map[string]any
	for len(out) < need {
		_, payload, err := conn.Read(ctx)
		if err != nil {
			return out, err
		}
		var body map[string]any
		if err := json.Unmarshal(payload, &body); err != nil {
			return out, err
		}
		kind := asString(body["type"])
		if kind == "trade" || kind == "session" {
			out = append(out, body)
		}
	}
	return out, nil
}

func tradedSymbol(snap map[string]any) string {
	items, _ := snap["items"].([]any)
	for _, raw := range items {
		item, _ := raw.(map[string]any)
		if item["last_price_cents"] != nil {
			return asString(item["symbol"])
		}
	}
	return ""
}

func findEvent(page map[string]any, seq string) map[string]any {
	items, _ := page["items"].([]any)
	for _, raw := range items {
		item, _ := raw.(map[string]any)
		if asString(item["event_seq"]) == seq {
			return item
		}
	}
	return nil
}

func sameEvent(left, right map[string]any) bool {
	if left == nil || right == nil {
		return false
	}
	for _, key := range []string{
		"market_id", "event_seq", "type", "symbol", "logical_tick", "market_date",
		"event_time", "generated_at", "price_cents", "quantity", "turnover_cents",
	} {
		if asString(left[key]) != asString(right[key]) {
			return false
		}
	}
	return true
}

func asString(value any) string {
	switch typed := value.(type) {
	case string:
		return typed
	case json.Number:
		return typed.String()
	default:
		return ""
	}
}
