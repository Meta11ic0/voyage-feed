package engine

import (
	"time"
)

var beijing = time.FixedZone("UTC+8", 8*3600)

func MarketDate(t time.Time) string {
	return t.In(beijing).Format("2006-01-02")
}

func TradeAccepted(gate uint64, probabilityBps int) bool {
	return gate < uint64(probabilityBps)
}

// NextPriceCents 按市场行的模型版本计算下一价：random-v1 沿用历史算式
// （正数域就近向上取整，旧市场重放链不变）；random-v2 起对有符号增量
// 半分取偶——q、r 为 prev×bps 对 10000 的截断商与带符号余，恰半分时在
// 两邻位中取偶数者，使对称基点区间下取整幅值成对相消、E[Δ]≡0。
func NextPriceCents(model string, prev int64, bps int) (int64, bool) {
	var next int64
	if model == ModelV1 {
		next = (prev*int64(10000+bps) + 5000) / 10000
	} else {
		q := prev * int64(bps) / 10000
		r := prev*int64(bps) - q*10000
		delta := q
		switch {
		case r == 5000 || r == -5000:
			if q%2 != 0 {
				if r > 0 {
					delta = q + 1
				} else {
					delta = q - 1
				}
			}
		case 2*r > 10000:
			delta = q + 1
		case 2*r < -10000:
			delta = q - 1
		}
		next = prev + delta
	}
	if next < 1 || next > 100000000 {
		return 0, false
	}
	return next, true
}

type PlanEvent struct {
	Type         string
	InstrumentID string
}

func PlanStep(prevDate, nextDate string, tradeIDs []string) []PlanEvent {
	out := make([]PlanEvent, 0, len(tradeIDs)+1)
	if prevDate != nextDate {
		out = append(out, PlanEvent{Type: "session"})
	}
	for _, id := range tradeIDs {
		out = append(out, PlanEvent{Type: "trade", InstrumentID: id})
	}
	return out
}
