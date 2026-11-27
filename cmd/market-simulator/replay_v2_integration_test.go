//go:build integration

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"voyage-feed/dataset"
	"voyage-feed/engine"
	"voyage-feed/store"
)

type replayTrade struct {
	InstrumentID string
	Price        int64
	Quantity     int64
}

// S4.6-A v2 重放验证：新建市场的模型版本必须是 random-v2，且库内逐笔可仅凭
// 发布文件、种子、模型版本和配置由引擎独立重放逐笔复现（不经 store 写入路径）。
// 同一配置改用 random-v1 标签重放则一步也不与库内逐笔相同，证明事件出自 v2 抽样流。
func TestV2MarketReplayFromSeed(t *testing.T) {
	dbURL := os.Getenv("DATABASE_URL")
	if databaseName(dbURL) != "voyage_test" {
		t.Fatal("DATABASE_URL must target voyage_test")
	}
	const market = "one-piece-replay-v2"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	conn, err := pgx.Connect(ctx, dbURL)
	if err != nil {
		t.Fatal(err)
	}
	// 空库先迁移：与 serve 的启动顺序一致，不假定表已存在。
	if err := store.Migrate(ctx, conn); err != nil {
		t.Fatal(err)
	}
	wipeMarket(t, ctx, conn, market)
	conn.Close(ctx)

	raw := testDataset()
	origin := time.Date(2026, 11, 18, 0, 0, 0, 0, time.UTC)
	cfg := serveConfig{
		DatabaseURL: dbURL, HTTPAddr: "127.0.0.1:0", MarketID: market,
		Dataset: raw, Seed: 7, Start: &origin, Interval: 2 * time.Millisecond,
		Probability: 10000, MaxMove: 20, Budget: 100000000000, Retention: 7, MaxClients: 8,
	}
	svc, err := runServe(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	waitReady(t, svc.URL)
	statusURL := svc.URL + "/v1/markets/" + market + "/status"
	deadline := time.Now().Add(15 * time.Second)
	for {
		body := getBody(t, statusURL)
		if tick, _ := parseInt64(asString(body["logical_tick"])); tick >= 400 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("市场在时限内没有推进到 400 步")
		}
		time.Sleep(20 * time.Millisecond)
	}
	svc.pause()
	for {
		if asString(getBody(t, statusURL)["state"]) == "paused" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("生成器没有停下来")
		}
		time.Sleep(10 * time.Millisecond)
	}

	db, err := pgx.Connect(ctx, dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close(ctx)
	var model string
	var lastTick int64
	var probability, maxMove int
	if err := db.QueryRow(ctx, `SELECT model_version, logical_tick, trade_probability_bps, max_move_bps FROM market_instances WHERE market_id = $1`, market).
		Scan(&model, &lastTick, &probability, &maxMove); err != nil {
		t.Fatal(err)
	}
	if model != engine.ModelVersion {
		t.Fatalf("新建市场模型版本 %q，期望 %q", model, engine.ModelVersion)
	}
	if probability != cfg.Probability || maxMove != cfg.MaxMove {
		t.Fatalf("配置落库不一致：概率 %d 幅度 %d", probability, maxMove)
	}
	// 窗口不跨模拟日，重放无需处理跨日重置。
	if lastTick >= 57600 {
		t.Fatalf("窗口跨日：%d 步", lastTick)
	}

	rows, err := db.Query(ctx, `SELECT instrument_id, initial_price_cents FROM instruments WHERE market_id = $1`, market)
	if err != nil {
		t.Fatal(err)
	}
	initial := map[string]int64{}
	for rows.Next() {
		var id string
		var price int64
		if err := rows.Scan(&id, &price); err != nil {
			t.Fatal(err)
		}
		initial[id] = price
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}

	rows, err = db.Query(ctx, `SELECT logical_tick, instrument_id, price_cents, quantity FROM market_events WHERE market_id = $1 AND type = 'trade' ORDER BY event_seq`, market)
	if err != nil {
		t.Fatal(err)
	}
	actual := map[int64][]replayTrade{}
	total := 0
	for rows.Next() {
		var tick int64
		var item replayTrade
		if err := rows.Scan(&tick, &item.InstrumentID, &item.Price, &item.Quantity); err != nil {
			t.Fatal(err)
		}
		actual[tick] = append(actual[tick], item)
		total++
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}

	var release dataset.Release
	if err := json.Unmarshal(raw, &release); err != nil {
		t.Fatal(err)
	}
	inputs := make([]engine.InstrumentInput, len(release.Instruments))
	for i, item := range release.Instruments {
		inputs[i] = engine.InstrumentInput{
			InstrumentID: item.InstrumentID, Role: item.Role,
			ChapterCount: item.ChapterCount, Rank: item.PopularityRank,
		}
	}
	inits, err := engine.Initialize(cfg.Seed, cfg.Budget, inputs)
	if err != nil {
		t.Fatal(err)
	}
	views := make([]engine.InstrumentView, 0, len(inits))
	for _, item := range inits {
		// 初始价以库内发布结果为准，并与引擎 v2 初始化向量交叉核对。
		if initial[item.InstrumentID] != item.InitialPriceCents {
			t.Fatalf("%s 初始价库内 %d、重放 %d", item.InstrumentID, initial[item.InstrumentID], item.InitialPriceCents)
		}
		views = append(views, engine.InstrumentView{InstrumentID: item.InstrumentID, InitialPrice: item.InitialPriceCents})
	}

	replay := func(model string, upto int64) (int, int) {
		state := make(map[string]*int64)
		same, diff := 0, 0
		for tick := int64(1); tick <= upto; tick++ {
			step := make([]engine.InstrumentView, len(views))
			copy(step, views)
			for i := range step {
				step[i].LastPrice = state[step[i].InstrumentID]
			}
			draft, err := engine.GenerateStep(engine.StepInput{
				Seed: cfg.Seed, Model: model, ProbabilityBps: cfg.Probability, MaxMoveBps: cfg.MaxMove,
				Tick: tick, PrevDate: engine.MarketDate(origin.Add(time.Duration(tick-1) * time.Second)),
				EventTime: origin.Add(time.Duration(tick) * time.Second), Instruments: step,
			})
			if err != nil {
				t.Fatal(err)
			}
			got := actual[tick]
			equal := len(draft.Trades) == len(got)
			for i := range draft.Trades {
				want := draft.Trades[i]
				if i < len(got) && (got[i].InstrumentID != want.InstrumentID || got[i].Price != want.Price || got[i].Quantity != want.Quantity) {
					equal = false
				}
				price := want.Price
				state[want.InstrumentID] = &price
			}
			if equal {
				same++
			} else {
				diff++
			}
		}
		return same, diff
	}
	if total < 400 {
		t.Fatalf("逐笔样本过少：%d", total)
	}
	if _, diff := replay(engine.ModelVersion, lastTick); diff != 0 {
		t.Fatalf("v2 重放有 %d 步与库内逐笔不一致", diff)
	}
	// 版本判别：同配置做一次忠实的 random-v1 重放。版本串参与每次抽样摘要，两套
	// 抽样流互不相同，所以判别条件是「没有任何一步与库内逐笔相同」，而不只是
	// 「不全窗口一致」：抽样流部分串用（如某个用途漏掉版本串）时，v1 重放会有
	// 部分步骤相同，只盯全窗口拦不住。种子、数据集与配置固定，实测整个模拟日
	// 57600 步内 random-v1 重放与库内逐笔一致的步数为 0。
	same, _ := replay(engine.ModelV1, lastTick)
	if same != 0 {
		t.Fatalf("random-v1 重放有 %d/%d 步与库内逐笔一致，两个版本的抽样流没有分开", same, lastTick)
	}
	fmt.Fprintf(os.Stderr, "replay v2 市场=%s 步数=%d 逐笔=%d 逐步一致；random-v1 重放 %d/%d 步一致\n", market, lastTick, total, same, lastTick)
}
