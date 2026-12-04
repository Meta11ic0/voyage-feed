// Package metricsread 读行情服务 /metrics 与 /status 的输出。
//
// 验收器（cmd/market-simulator）用它解析；httpapi 的契约测试用同一个包去读真实处理器的输出，
// 这样「服务端改了名字或格式、验收器的解析跟着失配」会被单元测试直接抓到，不用等真实压测。
// 这里只放纯函数，不访问网络和数据库。
package metricsread

import (
	"encoding/json"
	"math"
	"strconv"
	"strings"
)

// Bounds 是提交直方图的桶上界，最后一项是正无穷。与服务端的桶逐个相等才认为直方图合法；
// 这里故意不引用 httpapi，验收器要能发现服务端换了桶。
var Bounds = [...]float64{0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2, math.Inf(1)}

// Histogram 是一次抓取里的提交直方图。
type Histogram struct {
	Bounds []float64
	Counts []uint64 // 与 Bounds 对应的累计次数
	Count  uint64   // market_tick_commit_seconds_count
}

// Digits 把一串十进制数字读成无符号整数；空串或含其它字符都算读不出。
func Digits(text string) (uint64, bool) {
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

// Valid 判断直方图是否完整：桶与 Bounds 逐个相等，累计次数不减，count 等于最后一个桶。
func (h Histogram) Valid() bool {
	if len(h.Bounds) != len(Bounds) || len(h.Counts) != len(Bounds) {
		return false
	}
	for i, bound := range h.Bounds {
		if bound != Bounds[i] || i > 0 && h.Counts[i] < h.Counts[i-1] {
			return false
		}
	}
	return h.Count == h.Counts[len(h.Counts)-1]
}

// ParseHistogram 读 /metrics 的正文。桶、count 缺失、非法或顺序不对都返回 false。
func ParseHistogram(body string) (Histogram, bool) {
	var snap Histogram
	seenCount := false
	const prefix = "market_tick_commit_seconds_bucket{le=\""
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(line, "market_tick_commit_seconds_count") {
			fields := strings.Fields(line)
			if seenCount || len(fields) != 2 || fields[0] != "market_tick_commit_seconds_count" {
				return snap, false
			}
			count, ok := Digits(fields[1])
			if !ok {
				return snap, false
			}
			snap.Count = count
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
		count, ok := Digits(strings.TrimSpace(parts[1]))
		if !ok {
			return snap, false
		}
		snap.Bounds = append(snap.Bounds, bound)
		snap.Counts = append(snap.Counts, count)
	}
	return snap, seenCount && snap.Valid()
}

// Window 给出两次抓取之间的提交次数与写入 p95 的桶上界。
// kind 是 ok、missing（任一份不合法）、restart（计数倒退或桶变了）或 empty（窗口内没有提交）。
func Window(start, end Histogram) (p95 float64, total uint64, kind string) {
	if !start.Valid() || !end.Valid() {
		return math.Inf(1), 0, "missing"
	}
	delta := make([]uint64, len(end.Counts))
	for i := range end.Counts {
		if start.Bounds[i] != end.Bounds[i] {
			return math.Inf(1), 0, "missing"
		}
		if end.Counts[i] < start.Counts[i] {
			return 0, 0, "restart"
		}
		delta[i] = end.Counts[i] - start.Counts[i]
		if i > 0 && delta[i] < delta[i-1] {
			return 0, 0, "restart"
		}
	}
	total = delta[len(delta)-1]
	if end.Count < start.Count || end.Count-start.Count != total {
		return 0, 0, "restart"
	}
	if total == 0 {
		return 0, 0, "empty"
	}
	need := 0.95 * float64(total)
	p95 = math.Inf(1)
	for i, count := range delta {
		if float64(count) >= need {
			return end.Bounds[i], total, "ok"
		}
	}
	return p95, total, "ok"
}

// Gauges 读已提交与已分发的最后序号。两行数值行缺任一行或非法，ok 为 false。
// 只认行首的数值行：「# TYPE market_event_last_dispatched gauge」这样的说明行不算。
func Gauges(body string) (committed, dispatched int64, ok bool) {
	ok = true
	var seenCommitted, seenDispatched bool
	for _, line := range strings.Split(body, "\n") {
		switch {
		case strings.HasPrefix(line, "market_event_last_committed "):
			seenCommitted = true
			v, err := strconv.ParseInt(strings.TrimSpace(strings.TrimPrefix(line, "market_event_last_committed ")), 10, 64)
			if err != nil {
				ok = false
			} else {
				committed = v
			}
		case strings.HasPrefix(line, "market_event_last_dispatched "):
			seenDispatched = true
			v, err := strconv.ParseInt(strings.TrimSpace(strings.TrimPrefix(line, "market_event_last_dispatched ")), 10, 64)
			if err != nil {
				ok = false
			} else {
				dispatched = v
			}
		}
	}
	return committed, dispatched, ok && seenCommitted && seenDispatched
}

// TableBytes 读各表体积。读不出的行跳过。
func TableBytes(body string) map[string]int64 {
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

// Counter 读一行「名字 数值」的计数；缺行、多字段或不是非负整数都算缺失，不当成 0。
func Counter(body, name string) (int64, bool) {
	for _, line := range strings.Split(body, "\n") {
		if !strings.HasPrefix(line, name+" ") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 || fields[0] != name {
			return 0, false
		}
		v, err := strconv.ParseInt(fields[1], 10, 64)
		return v, err == nil && v >= 0
	}
	return 0, false
}

// Counters 读验收器用的两行计数：分发器踢除订阅的次数与数据库错误次数。缺任一行算缺失。
func Counters(body string) (kicks, dbErrors int64, ok bool) {
	kicks, okKicks := Counter(body, "market_stream_disconnects_total")
	dbErrors, okDB := Counter(body, "market_db_errors_total")
	return kicks, dbErrors, okKicks && okDB
}

// AsString 把 JSON 里的字符串或数字读成字符串；其它类型读成空串。
// /status 的数字字段按设计是十进制字符串，服务端改成 JSON 数字时这里仍读得出。
func AsString(value any) string {
	switch typed := value.(type) {
	case string:
		return typed
	case json.Number:
		return typed.String()
	default:
		return ""
	}
}

// Watermark 读 /status 的逻辑步与最后序号。
func Watermark(status map[string]any) (tick, seq int64, ok bool) {
	tick, tickErr := strconv.ParseInt(AsString(status["logical_tick"]), 10, 64)
	seq, seqErr := strconv.ParseInt(AsString(status["last_event_seq"]), 10, 64)
	return tick, seq, tickErr == nil && seqErr == nil && tick >= 0 && seq >= 0
}

// State 读 /status 的 state；缺字段时是空串。
func State(status map[string]any) string { return AsString(status["state"]) }
