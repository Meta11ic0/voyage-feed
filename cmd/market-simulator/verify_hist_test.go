package main

import (
	"fmt"
	"strings"
	"testing"
)

func histogramText() string {
	var b strings.Builder
	for _, bound := range []string{"0.01", "0.025", "0.05", "0.1", "0.25", "0.5", "1", "2", "+Inf"} {
		fmt.Fprintf(&b, "market_tick_commit_seconds_bucket{le=%q} 10\n", bound)
	}
	b.WriteString("market_tick_commit_seconds_count 10\n")
	return b.String()
}
func histogramCorruption(mode, text string) string {
	const first = "market_tick_commit_seconds_bucket{le=\"0.01\"} "
	switch mode {
	case "missing_bucket":
		return strings.Replace(text, "market_tick_commit_seconds_bucket{le=\"0.1\"} 10\n", "", 1)
	case "missing_inf":
		return strings.Replace(text, "market_tick_commit_seconds_bucket{le=\"+Inf\"} 10\n", "", 1)
	case "duplicate_bucket":
		return text + first + "10\n"
	case "out_of_order":
		return strings.Replace(strings.Replace(strings.Replace(text, "le=\"0.01\"", "le=\"SWAP\"", 1), "le=\"0.025\"", "le=\"0.01\"", 1), "le=\"SWAP\"", "le=\"0.025\"", 1)
	case "nan_bound":
		return strings.Replace(text, "le=\"0.25\"", "le=\"NaN\"", 1)
	case "negative_bound":
		return strings.Replace(text, "le=\"0.25\"", "le=\"-0.25\"", 1)
	case "changed_bound":
		return strings.Replace(text, "le=\"0.25\"", "le=\"0.2\"", 1)
	case "negative_bucket":
		return strings.Replace(text, "le=\"0.1\"} 10", "le=\"0.1\"} -1", 1)
	case "fractional_bucket":
		return strings.Replace(text, "le=\"0.1\"} 10", "le=\"0.1\"} 1.5", 1)
	case "overflow_bucket":
		return strings.Replace(text, "le=\"0.1\"} 10", "le=\"0.1\"} 18446744073709551616", 1)
	case "nonmonotonic":
		return strings.Replace(text, "le=\"0.1\"} 10", "le=\"0.1\"} 11", 1)
	case "missing_count":
		return strings.Replace(text, "market_tick_commit_seconds_count 10\n", "", 1)
	case "duplicate_count":
		return text + "market_tick_commit_seconds_count 10\n"
	case "negative_count":
		return strings.Replace(text, "seconds_count 10", "seconds_count -1", 1)
	case "fractional_count":
		return strings.Replace(text, "seconds_count 10", "seconds_count 1.5", 1)
	case "overflow_count":
		return strings.Replace(text, "seconds_count 10", "seconds_count 18446744073709551616", 1)
	case "count_mismatch":
		return strings.Replace(text, "seconds_count 10", "seconds_count 11", 1)
	}
	return text
}

var histogramBadModes = []string{"missing_bucket", "missing_inf", "duplicate_bucket", "out_of_order", "nan_bound", "negative_bound", "changed_bound", "negative_bucket", "fractional_bucket", "overflow_bucket", "nonmonotonic", "missing_count", "duplicate_count", "negative_count", "fractional_count", "overflow_count", "count_mismatch"}

func TestParseHistRequiresCompleteCumulativeSnapshot(t *testing.T) {
	good := histogramText()
	if _, ok := parseHist(good); !ok {
		t.Fatal("完整直方图被拒绝")
	}
	// sum未参与判定，其无效文本不能破坏所用指标。
	if _, ok := parseHist(good + "market_tick_commit_seconds_sum NaN\n"); !ok {
		t.Fatal("不应校验未使用sum")
	}
	for _, mode := range histogramBadModes {
		t.Run(mode, func(t *testing.T) {
			if _, ok := parseHist(histogramCorruption(mode, good)); ok {
				t.Fatal("非法直方图通过")
			}
		})
	}
}
func TestHistWindowRejectsChangedBoundsAndNonCumulativeDeltas(t *testing.T) {
	start := histSnap{bounds: append([]float64(nil), commitHistBounds[:]...), counts: []uint64{1, 2, 3, 4, 5, 6, 7, 8, 9}, count: 9}
	end := histSnap{bounds: append([]float64(nil), commitHistBounds[:]...), counts: []uint64{3, 3, 4, 5, 6, 7, 8, 9, 10}, count: 10}
	if _, _, kind := histWindow(start, end); kind != "restart" {
		t.Fatalf("非累计差值 %s", kind)
	}
	end.bounds[4] = 0.2
	if _, _, kind := histWindow(start, end); kind != "missing" {
		t.Fatalf("同长度变界 %s", kind)
	}
	end.bounds = append([]float64(nil), commitHistBounds[:]...)
	end.count = 11
	if _, _, kind := histWindow(start, end); kind != "missing" {
		t.Fatalf("count与Inf不一致 %s", kind)
	}
}
