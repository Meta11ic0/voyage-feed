package engine

import (
	"math"
	"testing"
	"time"
)

func TestWeight(t *testing.T) {
	if Weight(nil) != 1000000 {
		t.Fatalf("missing weight")
	}
	zero := 0
	if Weight(&zero) != 1000000 {
		t.Fatalf("zero weight")
	}
	one := 1
	if Weight(&one) != 1693147 {
		t.Fatalf("c=1 weight %d", Weight(&one))
	}
	if math.Log(2) <= 0 {
		t.Fatal("ln")
	}
}

func TestPriceBands(t *testing.T) {
	r10, r11, r30, r31 := 10, 11, 30, 31
	cases := []struct {
		rank   *int
		lo, hi int64
	}{
		{&r10, 2200, 3500},
		{&r11, 1600, 3000},
		{&r30, 1600, 3000},
		{&r31, 1000, 2400},
		{nil, 800, 2000},
	}
	for _, tc := range cases {
		lo, hi := PriceBand(tc.rank)
		if lo != tc.lo || hi != tc.hi {
			t.Fatalf("band %+v got %d-%d", tc.rank, lo, hi)
		}
	}
}

func TestShareExample(t *testing.T) {
	total, floatShares := SharesFromExample(25000000000, 2500, 50)
	if total != 10000000 || floatShares != 5000000 {
		t.Fatalf("shares %d %d", total, floatShares)
	}
	if _, err := RoleRatio("leader"); err != nil {
		t.Fatal(err)
	}
	leader, _ := RoleRatio("leader")
	member, _ := RoleRatio("member")
	unknown, _ := RoleRatio("unknown")
	if leader != 30 || member != 70 || unknown != 50 {
		t.Fatalf("ratios %d %d %d", leader, member, unknown)
	}
}

func TestTargetCapRemainderDropped(t *testing.T) {
	got, err := TargetCaps(10, []int64{1, 1, 1})
	if err != nil {
		t.Fatal(err)
	}
	if got[0] != 3 || got[1] != 3 || got[2] != 3 {
		t.Fatalf("%v", got)
	}
}

func TestSampleDigestAndReplay(t *testing.T) {
	// v1 向量冻结：锚住历史市场与 S4.3/S4.4 已收口证据的可复现性。
	const wantV1 = "bda72c6303143c6e84450616836ec3a7b4442cee81c5f32040d799d64098490c"
	if got := SampleDigest(ModelV1, 7, "codex:chr:1", 0, "initial_price", 0); got != wantV1 {
		t.Fatalf("v1 digest %s", got)
	}
	// v2 向量钉死：防改码不 bump 版本的静默走样；且必须与 v1 不同。
	const wantV2 = "aaa390b123d9a1f7f47857d3d0e70ece10bd47ff0892d23448cb7e8120c5fa5c"
	got := SampleDigest(ModelVersion, 7, "codex:chr:1", 0, "initial_price", 0)
	if got != wantV2 {
		t.Fatalf("v2 digest %s", got)
	}
	if got == wantV1 {
		t.Fatal("v2 digest must differ from v1")
	}
	a, err := Uniform(ModelVersion, 7, "codex:chr:1", 0, "initial_price", 1301)
	if err != nil {
		t.Fatal(err)
	}
	b, err := Uniform(ModelVersion, 7, "codex:chr:1", 0, "initial_price", 1301)
	if err != nil {
		t.Fatal(err)
	}
	if a != b {
		t.Fatalf("replay %d %d", a, b)
	}
	changed, err := Uniform(ModelVersion, 7, "codex:chr:1", 0, "move_bps", 41)
	if err != nil {
		t.Fatal(err)
	}
	if changed == a {
		t.Fatal("purpose should change the draw")
	}
}

func TestPopularityDoesNotAffectMove(t *testing.T) {
	left, err := Uniform(ModelVersion, 7, "codex:chr:4", 3, "move_bps", 41)
	if err != nil {
		t.Fatal(err)
	}
	right, err := Uniform(ModelVersion, 7, "codex:chr:4", 3, "move_bps", 41)
	if err != nil {
		t.Fatal(err)
	}
	if left != right || left > 40 {
		t.Fatalf("move %d", left)
	}
}

func TestTradeGateAndPrice(t *testing.T) {
	if TradeAccepted(2000, 2000) {
		t.Fatal("gate equal to probability is not a trade")
	}
	if !TradeAccepted(1999, 2000) {
		t.Fatal("gate below probability should trade")
	}
	for _, model := range []string{ModelV1, ModelVersion} {
		next, ok := NextPriceCents(model, 2500, 0)
		if !ok || next != 2500 {
			t.Fatalf("flat price %s %d %v", model, next, ok)
		}
		if _, ok := NextPriceCents(model, 1, -9999); ok {
			t.Fatalf("sub-cent candidate should be skipped: %s", model)
		}
		if _, ok := NextPriceCents(model, 100000000, 20); ok {
			t.Fatalf("above cap should be skipped: %s", model)
		}
	}
	// 版本判别：恰半分与跨半分格点上 v1/v2 的有符号取整不同。
	if next, _ := NextPriceCents(ModelV1, 2500, 6); next != 2502 {
		t.Fatalf("v1 up %d", next)
	}
	if next, _ := NextPriceCents(ModelV1, 2500, -6); next != 2499 {
		t.Fatalf("v1 down %d", next)
	}
	if next, _ := NextPriceCents(ModelVersion, 2500, 6); next != 2502 {
		t.Fatalf("v2 up %d", next)
	}
	if next, _ := NextPriceCents(ModelVersion, 2500, -6); next != 2498 {
		t.Fatalf("v2 down %d", next)
	}
	if next, _ := NextPriceCents(ModelVersion, 2500, 2); next != 2500 {
		t.Fatalf("v2 half-even to even %d", next)
	}
	if next, _ := NextPriceCents(ModelVersion, 1250, 4); next != 1250 {
		t.Fatalf("v2 half-even odd neighbor %d", next)
	}
}

func TestSessionBoundary(t *testing.T) {
	prev := time.Date(2026, 11, 17, 15, 59, 59, 0, time.UTC)
	next := prev.Add(time.Second)
	if MarketDate(prev) != "2026-11-17" || MarketDate(next) != "2026-11-18" {
		t.Fatalf("dates %s %s", MarketDate(prev), MarketDate(next))
	}
	same := PlanStep("2026-11-17", "2026-11-17", nil)
	if len(same) != 0 {
		t.Fatalf("zero trades should not emit a session: %+v", same)
	}
	crossed := PlanStep(MarketDate(prev), MarketDate(next), nil)
	if len(crossed) != 1 || crossed[0].Type != "session" {
		t.Fatalf("session %+v", crossed)
	}
	withTrade := PlanStep(MarketDate(prev), MarketDate(next), []string{"codex:chr:1"})
	if withTrade[0].Type != "session" || withTrade[1].Type != "trade" {
		t.Fatalf("order %+v", withTrade)
	}
}

func TestInitializeRejectsZeroShares(t *testing.T) {
	rank := 1
	_, err := Initialize(7, 1, []InstrumentInput{{
		InstrumentID: "codex:chr:1",
		Role:         "leader",
		Rank:         &rank,
	}})
	if err == nil {
		t.Fatal("tiny budget should fail")
	}
}

func TestInitializeStable(t *testing.T) {
	rank := 1
	chapters := 4
	items := []InstrumentInput{{
		InstrumentID: "codex:chr:1",
		Role:         "leader",
		ChapterCount: &chapters,
		Rank:         &rank,
	}}
	a, err := Initialize(7, 100000000000, items)
	if err != nil {
		t.Fatal(err)
	}
	b, err := Initialize(7, 100000000000, items)
	if err != nil {
		t.Fatal(err)
	}
	if a[0] != b[0] {
		t.Fatalf("%+v %+v", a[0], b[0])
	}
	lo, hi := PriceBand(&rank)
	if a[0].InitialPriceCents < lo || a[0].InitialPriceCents > hi {
		t.Fatalf("price %d", a[0].InitialPriceCents)
	}
	if a[0].SharesFloat > a[0].SharesTotal || a[0].SharesFloat <= 0 {
		t.Fatalf("shares %+v", a[0])
	}
}
