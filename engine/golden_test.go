package engine

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// S4.6-A 钉值向量：v1 初始化与事件重放向量冻结（护住历史市场的重放链），
// v2 向量钉死（防改码不升版本的静默走样），并验证新旧可区分。
// 改动抽样或取整实现必须有意识地更新这里的期望值，并按 DESIGN 升模型版本。
func TestGoldenVectorsV1V2(t *testing.T) {
	one, two, four, eleven := 1, 2, 4, 11
	items := []InstrumentInput{
		{InstrumentID: "codex:chr:1", Role: "leader", ChapterCount: &four, Rank: &one},
		{InstrumentID: "codex:chr:2", Role: "member", ChapterCount: &two, Rank: &eleven},
		{InstrumentID: "codex:chr:3", Role: "unknown"},
	}
	origin := time.Date(2026, 11, 18, 0, 0, 0, 0, time.UTC)
	render := func(model string) string {
		var b strings.Builder
		inits, err := initialize(model, 7, 100000000000, items)
		if err != nil {
			t.Fatal(err)
		}
		for _, it := range inits {
			fmt.Fprintf(&b, "INIT %s %s price=%d cap=%d total=%d float=%d\n", model, it.InstrumentID, it.InitialPriceCents, it.TargetCapCents, it.SharesTotal, it.SharesFloat)
		}
		for tick := int64(1); tick <= 3; tick++ {
			draft, err := GenerateStep(StepInput{
				Seed: 7, Model: model, ProbabilityBps: 10000, MaxMoveBps: 20, Tick: tick,
				PrevDate: "2026-11-18", EventTime: origin.Add(time.Duration(tick) * time.Second),
				Instruments: []InstrumentView{{InstrumentID: "codex:chr:1", InitialPrice: 2500}, {InstrumentID: "codex:chr:4", InitialPrice: 1250}},
			})
			if err != nil {
				t.Fatal(err)
			}
			for _, tr := range draft.Trades {
				fmt.Fprintf(&b, "STEP %s tick=%d %s price=%d qty=%d\n", model, tick, tr.InstrumentID, tr.Price, tr.Quantity)
			}
		}
		return b.String()
	}
	want := map[string]string{
		ModelV1: `INIT random-v1 codex:chr:1 price=2515 cap=45715051550 total=18176958 float=5453087
INIT random-v1 codex:chr:2 price=2249 cap=36765830712 total=16347634 float=11443343
INIT random-v1 codex:chr:3 price=1168 cap=17519117737 total=14999244 float=7499622
STEP random-v1 tick=1 codex:chr:1 price=2504 qty=300
STEP random-v1 tick=1 codex:chr:4 price=1248 qty=100
STEP random-v1 tick=2 codex:chr:1 price=2505 qty=900
STEP random-v1 tick=2 codex:chr:4 price=1250 qty=600
STEP random-v1 tick=3 codex:chr:1 price=2500 qty=1000
STEP random-v1 tick=3 codex:chr:4 price=1250 qty=1000
`,
		ModelVersion: `INIT random-v2 codex:chr:1 price=3263 cap=45715051550 total=14010129 float=4203038
INIT random-v2 codex:chr:2 price=2509 cap=36765830712 total=14653579 float=10257505
INIT random-v2 codex:chr:3 price=1497 cap=17519117737 total=11702817 float=5851408
STEP random-v2 tick=1 codex:chr:1 price=2496 qty=600
STEP random-v2 tick=1 codex:chr:4 price=1249 qty=900
STEP random-v2 tick=2 codex:chr:1 price=2504 qty=100
STEP random-v2 tick=2 codex:chr:4 price=1252 qty=200
STEP random-v2 tick=3 codex:chr:1 price=2502 qty=100
STEP random-v2 tick=3 codex:chr:4 price=1248 qty=600
`,
	}
	for model, expected := range want {
		if got := render(model); got != expected {
			t.Fatalf("%s 向量变化：\n得到\n%s\n期望\n%s", model, got, expected)
		}
	}
	// 新市场的初始化入口必须走当前版本。
	inits, err := Initialize(7, 100000000000, items)
	if err != nil {
		t.Fatal(err)
	}
	current, err := initialize(ModelVersion, 7, 100000000000, items)
	if err != nil {
		t.Fatal(err)
	}
	legacy, err := initialize(ModelV1, 7, 100000000000, items)
	if err != nil {
		t.Fatal(err)
	}
	for i := range inits {
		if inits[i] != current[i] {
			t.Fatalf("Initialize 未走当前版本：%+v vs %+v", inits[i], current[i])
		}
		if inits[i].InitialPriceCents == legacy[i].InitialPriceCents {
			t.Fatalf("%s 新旧版本初始价不应相同", inits[i].InstrumentID)
		}
	}
}
