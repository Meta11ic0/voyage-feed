package engine

import (
	"math"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestGenerateReplayAndFlat(t *testing.T) {
	in := StepInput{
		Seed: 7, Model: ModelV1, ProbabilityBps: 10000, MaxMoveBps: 20, Tick: 1,
		PrevDate: "2026-11-17", EventTime: time.Date(2026, 11, 17, 16, 0, 0, 0, time.UTC),
		Instruments: []InstrumentView{{InstrumentID: "codex:chr:2", InitialPrice: 2500}, {InstrumentID: "codex:chr:1", InitialPrice: 2500}},
	}
	a, err := GenerateStep(in)
	if err != nil {
		t.Fatal(err)
	}
	b, err := GenerateStep(in)
	if err != nil {
		t.Fatal(err)
	}
	if len(a.Trades) != 2 || a.Trades[0].InstrumentID != "codex:chr:1" || a.Trades[1].InstrumentID != "codex:chr:2" {
		t.Fatalf("%+v", a.Trades)
	}
	if a.Trades[0] != b.Trades[0] || !a.CrossDay {
		t.Fatalf("replay %+v", a)
	}
	foundFlat := false
	for tick := int64(1); tick < 400 && !foundFlat; tick++ {
		in.Tick = tick
		in.PrevDate = MarketDate(in.EventTime)
		draft, err := GenerateStep(in)
		if err != nil {
			t.Fatal(err)
		}
		for _, trade := range draft.Trades {
			if trade.Price == 2500 {
				foundFlat = true
			}
		}
	}
	if !foundFlat {
		t.Fatal("expected a flat trade")
	}
}

func TestGenerateSkipAndZero(t *testing.T) {
	in := StepInput{
		Seed: 7, Model: ModelV1, ProbabilityBps: 10000, MaxMoveBps: 20,
		PrevDate: "2026-11-18", EventTime: time.Date(2026, 11, 18, 1, 0, 1, 0, time.UTC),
		Instruments: []InstrumentView{
			{InstrumentID: "codex:chr:1", InitialPrice: 2500},
			{InstrumentID: "codex:chr:9", InitialPrice: 100000000},
		},
	}
	skipped := false
	for tick := int64(1); tick < 300; tick++ {
		in.Tick = tick
		draft, err := GenerateStep(in)
		if err != nil {
			t.Fatal(err)
		}
		ids := map[string]bool{}
		for _, trade := range draft.Trades {
			ids[trade.InstrumentID] = true
		}
		if ids["codex:chr:1"] && !ids["codex:chr:9"] {
			skipped = true
			break
		}
	}
	if !skipped {
		t.Fatal("expected the capped instrument to be skipped")
	}
	in.ProbabilityBps = 1
	in.Instruments = []InstrumentView{{InstrumentID: "codex:chr:1", InitialPrice: 2500}}
	zero := false
	for tick := int64(1); tick < 80; tick++ {
		in.Tick = tick
		draft, err := GenerateStep(in)
		if err != nil {
			t.Fatal(err)
		}
		if len(draft.Trades) == 0 && !draft.CrossDay {
			zero = true
			break
		}
	}
	if !zero {
		t.Fatal("expected a zero-trade step")
	}
}

func TestGenerateOverflow(t *testing.T) {
	in := StepInput{
		Seed: 7, Model: ModelV1, ProbabilityBps: 10000, MaxMoveBps: 20, Tick: 1,
		PrevDate: "2026-11-18", EventTime: time.Date(2026, 11, 18, 1, 0, 1, 0, time.UTC),
		Instruments: []InstrumentView{{
			InstrumentID: "codex:chr:1", InitialPrice: 2500, DayTurnover: math.MaxInt64 - 1,
		}},
	}
	if _, err := GenerateStep(in); err == nil {
		t.Fatal("expected overflow")
	}
}

func TestEqualProbabilityDoesNotTrade(t *testing.T) {
	if TradeAccepted(2000, 2000) {
		t.Fatal("equal gate trades")
	}
}

func TestShouldMaintain(t *testing.T) {
	if ShouldMaintain(59) || !ShouldMaintain(60) || !ShouldMaintain(120) || ShouldMaintain(0) {
		t.Fatal("maintain ticks")
	}
}

// 未知模型版本在生成层入口即被拒绝，不再静默按 v2 算式产出草稿。
func TestGenerateRejectsUnsupportedModel(t *testing.T) {
	for _, model := range []string{"random-v0", "random-v9", ""} {
		in := StepInput{
			Seed: 7, Model: model, ProbabilityBps: 10000, MaxMoveBps: 20, Tick: 1,
			PrevDate: "2026-11-17", EventTime: time.Date(2026, 11, 17, 16, 0, 0, 0, time.UTC),
			Instruments: []InstrumentView{{InstrumentID: "codex:chr:1", InitialPrice: 2500}},
		}
		draft, err := GenerateStep(in)
		if err == nil {
			t.Fatalf("模型版本 %q 应被拒绝，得到草稿 %+v", model, draft.Trades)
		}
		if !strings.Contains(err.Error(), "不受支持") {
			t.Fatalf("模型版本 %q 的错误文案应含「不受支持」：%v", model, err)
		}
		if model != "" && !strings.Contains(err.Error(), model) {
			t.Fatalf("模型版本 %q 的错误文案应含版本串：%v", model, err)
		}
		if draft.MarketDate != "" || draft.CrossDay || len(draft.Trades) != 0 {
			t.Fatalf("模型版本 %q 被拒绝时不应产出草稿：%+v", model, draft)
		}
	}
	// 入口即拒绝：没有标的时同样报错。
	if _, err := GenerateStep(StepInput{Model: "random-v0", MaxMoveBps: 20}); err == nil {
		t.Fatal("没有标的时未知模型版本也应被拒绝")
	}
}

func TestGenerateV2ReplayAndStreamsDiffer(t *testing.T) {
	// v2 同参重放一致。
	in := StepInput{
		Seed: 7, Model: ModelVersion, ProbabilityBps: 10000, MaxMoveBps: 20, Tick: 1,
		PrevDate: "2026-11-17", EventTime: time.Date(2026, 11, 17, 16, 0, 0, 0, time.UTC),
		Instruments: []InstrumentView{{InstrumentID: "codex:chr:1", InitialPrice: 2500}},
	}
	a, err := GenerateStep(in)
	if err != nil {
		t.Fatal(err)
	}
	b, err := GenerateStep(in)
	if err != nil {
		t.Fatal(err)
	}
	if len(a.Trades) != 1 || a.Trades[0] != b.Trades[0] {
		t.Fatalf("v2 replay %+v vs %+v", a.Trades, b.Trades)
	}
	// 版本判别：版本串进入抽样 payload，同参数下 v1 与 v2 的抽样流整体不同。
	// 在多标的多 tick 窗口上逐步比较草稿，断言存在不一致的 tick。判别力来自
	// 抽样流整体不同，单个 tick 恰好同价同量的概率不为零，所以不在单 tick 上断言。
	v2 := in
	v2.Instruments = []InstrumentView{
		{InstrumentID: "codex:chr:1", InitialPrice: 2500}, {InstrumentID: "codex:chr:2", InitialPrice: 1250},
		{InstrumentID: "codex:chr:3", InitialPrice: 999}, {InstrumentID: "codex:chr:4", InitialPrice: 3263},
		{InstrumentID: "codex:chr:5", InitialPrice: 3333}, {InstrumentID: "codex:chr:6", InitialPrice: 10001},
		{InstrumentID: "codex:chr:7", InitialPrice: 7777}, {InstrumentID: "codex:chr:8", InitialPrice: 500},
	}
	v1 := v2
	v1.Model = ModelV1
	const ticks = 240
	differ := 0
	for tick := int64(1); tick <= ticks; tick++ {
		v1.Tick = tick
		v2.Tick = tick
		legacy, err := GenerateStep(v1)
		if err != nil {
			t.Fatal(err)
		}
		current, err := GenerateStep(v2)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(legacy, current) {
			differ++
		}
	}
	if differ == 0 {
		t.Fatalf("v1 与 v2 在 %d 个标的、%d 个 tick 上的草稿完全一致，期望抽样流可区分", len(v1.Instruments), ticks)
	}
}

// random-v2 半分取偶的对称性：同一价格 p 配变动基点 ±k，涨跌两个方向取整后的
// 增量之和必须为零。半分格点（p×k 是 5000 的奇数倍，即余数绝对值为 5000）
// 上另断言增量落在偶数邻位——「远离零」「截断」同样对称，对称性本身区分不了
// 它们与半分取偶。价格覆盖到接近上限的大价；超出上限的价格两个方向一致被拒。
func TestNextPriceV2Symmetry(t *testing.T) {
	var halfEven, halfOdd int
	for _, tc := range []struct {
		price int64
		moves int
	}{
		{999, 5000}, {625, 64}, {1250, 64}, {2500, 64}, {3750, 64}, {5000, 64}, {3263, 64},
		{50006250, 64}, {99361250, 64},
	} {
		p := tc.price
		for k := 1; k <= tc.moves; k++ {
			up, okUp := NextPriceCents(ModelVersion, p, k)
			down, okDown := NextPriceCents(ModelVersion, p, -k)
			if !okUp || !okDown {
				t.Fatalf("p=%d k=%d 应在价格范围内：涨 %v 跌 %v", p, k, okUp, okDown)
			}
			if up-p != -(down - p) {
				t.Fatalf("p=%d k=%d 涨跌增量不对称：%d 与 %d", p, k, up-p, down-p)
			}
			if n := p * int64(k); n%5000 == 0 && (n/5000)%2 != 0 {
				// 两邻位奇偶相反，取偶数者的增量必为偶数；按截断商的奇偶分开计数。
				if n/10000%2 == 0 {
					halfEven++
				} else {
					halfOdd++
				}
				if (up-p)%2 != 0 {
					t.Fatalf("半分格点 p=%d k=%d 的增量 %d 不在偶数邻位", p, k, up-p)
				}
			}
		}
	}
	if halfEven == 0 || halfOdd == 0 {
		t.Fatalf("半分格点未覆盖截断商为偶（%d）与为奇（%d）两类", halfEven, halfOdd)
	}
	for _, p := range []int64{1000000001, 1 << 40} {
		for _, k := range []int{1, 5000} {
			if _, ok := NextPriceCents(ModelVersion, p, k); ok {
				t.Fatalf("超上限价 p=%d k=%d 应被跳过", p, k)
			}
			if _, ok := NextPriceCents(ModelVersion, p, -k); ok {
				t.Fatalf("超上限价 p=%d k=%d 应被跳过", p, -k)
			}
		}
	}
}
