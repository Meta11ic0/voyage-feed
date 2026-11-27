//go:build integration

package main

// S4.6-A：新程序接续旧二进制写出的 random-v1 市场。旧二进制路径由环境变量
// VOYAGE_OLD_BINARY 给出（可从 S4.6 之前的行情镜像里取出），未设置时跳过。
// 旧二进制发布并运行一个市场后停机，新代码接续。断言：市场行版本保持
// random-v1；首条新事件等于旧水位加一且无缺口；历史事件逐字段摘要不变；
// 已结束 K 线不变；K 线与逐笔回算一致；新旧全链事件都能由 random-v1 规则
// 从种子逐步重放，random-v2 规则一步也对不上。
import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"voyage-feed/dataset"
	"voyage-feed/engine"
	"voyage-feed/store"
)

type legacyTrade struct {
	InstrumentID string
	Price        int64
	Quantity     int64
	Turnover     int64
}

func TestOldBinaryContinuesAsV1(t *testing.T) {
	oldBin := os.Getenv("VOYAGE_OLD_BINARY")
	if oldBin == "" {
		t.Skip("VOYAGE_OLD_BINARY 未设置：需要 S4.6 之前的二进制")
	}
	dbURL := requireTestDB(t)
	const market = "one-piece-legacy-v1"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	admin, err := pgx.Connect(ctx, dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(ctx)
	if err := store.Migrate(ctx, admin); err != nil {
		t.Fatal(err)
	}
	wipeMarket(t, ctx, admin, market)

	datasetPath := writeTinyDataset(t)
	origin := time.Date(2026, 11, 18, 0, 0, 0, 0, time.UTC)
	addr := freeAddr(t)
	base := "http://" + addr

	// ---- 第一代：旧二进制 ----
	old := exec.Command(oldBin, "serve")
	old.Env = []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"),
		"DATABASE_URL=" + dbURL, "HTTP_ADDR=" + addr, "MARKET_ID=" + market,
		"DATASET_PATH=" + datasetPath, "MARKET_SEED=7", "MARKET_START_TIME=2026-11-18T00:00:00Z",
		"TICK_INTERVAL_MS=10", "TRADE_PROBABILITY_BPS=10000", "MAX_MOVE_BPS=20",
		"INITIAL_CAP_BUDGET_CENTS=100000000000", "EVENT_RETENTION_DAYS=7", "MAX_STREAM_CLIENTS=8",
	}
	old.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var oldOut bytes.Buffer
	old.Stdout, old.Stderr = &oldOut, &oldOut
	if err := old.Start(); err != nil {
		t.Fatal(err)
	}
	waitReady(t, base)
	waitDBTick(t, dbURL, market, 400)
	if err := syscall.Kill(-old.Process.Pid, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := old.Wait(); err != nil {
		t.Fatalf("旧进程退出：%v\n%s", err, oldOut.String())
	}
	if !advisoryFree(t, dbURL, market) {
		t.Fatal("旧进程退出后写锁仍被占用")
	}

	modelBefore, tick0, seq0 := legacyHead(t, ctx, admin, market)
	histDigest, histCount := legacyEventsDigest(t, ctx, admin, market, seq0)
	barsBefore := legacyBars(t, ctx, admin, market, seq0)
	t.Logf("旧代码停机：model=%s tick=%d seq=%d 历史事件=%d 行 摘要=%s K线=%d 根", modelBefore, tick0, seq0, histCount, histDigest, len(barsBefore))
	if modelBefore != "random-v1" {
		t.Fatalf("旧二进制写出的模型版本 %q", modelBefore)
	}

	// ---- 第二代：新代码接续 ----
	cfg := serveConfig{
		DatabaseURL: dbURL, HTTPAddr: "127.0.0.1:0", MarketID: market,
		Dataset: tinyDataset(), Seed: 7, Start: &origin, Interval: 10 * time.Millisecond,
		Probability: 10000, MaxMove: 20, Budget: 100000000000, Retention: 7, MaxClients: 8,
	}
	svc, err := runServe(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	waitReady(t, svc.URL)
	waitDBTick(t, dbURL, market, tick0+400)
	svc.pause()
	for i := 0; i < 500; i++ {
		if !stillRunning(t, svc.URL, market) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	modelAfter, tick1, seq1 := legacyHead(t, ctx, admin, market)
	if modelAfter != "random-v1" {
		t.Fatalf("接续后模型版本 %q，应保持 random-v1", modelAfter)
	}
	var first, count, minTick, maxSeq int64
	if err := admin.QueryRow(ctx, `SELECT min(event_seq), count(*), min(logical_tick), max(event_seq) FROM market_events WHERE market_id = $1 AND event_seq > $2`, market, seq0).
		Scan(&first, &count, &minTick, &maxSeq); err != nil {
		t.Fatal(err)
	}
	if first != seq0+1 || count != maxSeq-seq0 || minTick != tick0+1 {
		t.Fatalf("接续断裂：首条 %d（期望 %d）条数 %d 跨度 %d 最小步 %d（期望 %d）", first, seq0+1, count, maxSeq-seq0, minTick, tick0+1)
	}
	digestAfter, countAfter := legacyEventsDigest(t, ctx, admin, market, seq0)
	if digestAfter != histDigest || countAfter != histCount {
		t.Fatalf("历史事件被改写：摘要 %s -> %s，行数 %d -> %d", histDigest, digestAfter, histCount, countAfter)
	}
	// 已结束的 K 线：桶结束时刻不晚于接续后首条事件时间的，逐字段不变。
	firstTime := origin.Add(time.Duration(minTick) * time.Second)
	// 停稳后市场行水位应等于事件表最大序号（无「水位已推进但事件未落」的半步）。
	if seq1 != maxSeq {
		t.Fatalf("停稳后市场行水位 %d 与事件表最大序号 %d 不一致", seq1, maxSeq)
	}
	barsAfter := legacyBars(t, ctx, admin, market, maxSeq)
	afterByKey := map[string]string{}
	for _, line := range barsAfter {
		afterByKey[legacyBarKey(line)] = line
	}
	ended, open := 0, 0
	for _, line := range barsBefore {
		got := afterByKey[legacyBarKey(line)]
		if got == "" {
			t.Fatalf("接续前已存在的 K 线消失：%s", line)
		}
		if !legacyBarStart(t, line).Add(time.Minute).After(firstTime) {
			ended++
			if got != line {
				t.Fatalf("接续前已结束的 K 线变化：\n前 %s\n后 %s", line, got)
			}
		} else {
			open++
			t.Logf("停机时刻所在的未结束分钟桶继续累加（正常）：\n前 %s\n后 %s", line, got)
		}
	}
	t.Logf("新代码接续：model=%s 首条新增=%d 新事件=%d 条 max=%d（市场行水位 %d）最小步=%d；历史 %d 行摘要不变；接续前 %d 根 K 线中已结束 %d 根逐字段不变、未结束 %d 根继续累加，接续后共 %d 根",
		modelAfter, first, count, maxSeq, seq1, minTick, histCount, len(barsBefore), ended, open, len(barsAfter))
	assertBarsMatchTrades(t, dbURL, market)

	// ---- 规则核对：新旧全链事件都能由 random-v1 从种子重放 ----
	raw := tinyDataset()
	rows, err := admin.Query(ctx, `SELECT logical_tick, instrument_id, price_cents, quantity, turnover_cents FROM market_events WHERE market_id = $1 AND type = 'trade' ORDER BY event_seq`, market)
	if err != nil {
		t.Fatal(err)
	}
	actual := map[int64][]legacyTrade{}
	total := 0
	for rows.Next() {
		var item legacyTrade
		var tick int64
		if err := rows.Scan(&tick, &item.InstrumentID, &item.Price, &item.Quantity, &item.Turnover); err != nil {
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
		inputs[i] = engine.InstrumentInput{InstrumentID: item.InstrumentID, Role: item.Role, ChapterCount: item.ChapterCount, Rank: item.PopularityRank}
	}
	rows, err = admin.Query(ctx, `SELECT instrument_id, initial_price_cents FROM instruments WHERE market_id = $1`, market)
	if err != nil {
		t.Fatal(err)
	}
	dbInitial := map[string]int64{}
	for rows.Next() {
		var id string
		var price int64
		if err := rows.Scan(&id, &price); err != nil {
			t.Fatal(err)
		}
		dbInitial[id] = price
	}
	rows.Close()
	// 初始价以库内（旧代码按 v1 写入）为准；v1 初始化向量由 engine 包内的钉值用例负责。
	views := make([]engine.InstrumentView, 0, len(release.Instruments))
	for _, item := range release.Instruments {
		price, ok := dbInitial[item.InstrumentID]
		if !ok || price <= 0 {
			t.Fatalf("%s 库内没有初始价", item.InstrumentID)
		}
		views = append(views, engine.InstrumentView{InstrumentID: item.InstrumentID, InitialPrice: price})
	}
	replay := func(model string, from, upto int64) (int, int) {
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
			for _, want := range draft.Trades {
				price := want.Price
				state[want.InstrumentID] = &price
			}
			if tick < from {
				continue
			}
			got := actual[tick]
			equal := len(draft.Trades) == len(got)
			for i := range draft.Trades {
				want := draft.Trades[i]
				if i < len(got) && (got[i].InstrumentID != want.InstrumentID || got[i].Price != want.Price || got[i].Quantity != want.Quantity || got[i].Turnover != want.Turnover) {
					equal = false
				}
			}
			if equal {
				same++
			} else {
				diff++
			}
		}
		return same, diff
	}
	// 历史段与新段分开统计，定位不一致出现在哪一段。
	histSame, histDiff := replay(engine.ModelV1, 1, tick0)
	newSame, newDiff := replay(engine.ModelV1, tick0+1, tick1)
	v2Same, v2Diff := replay(engine.ModelVersion, tick0+1, tick1)
	t.Logf("重放：逐笔共 %d 条；v1 规则重放历史段(1..%d) 一致 %d 不一致 %d；新段(%d..%d) 一致 %d 不一致 %d；v2 规则重放新段 一致 %d 不一致 %d",
		total, tick0, histSame, histDiff, tick0+1, tick1, newSame, newDiff, v2Same, v2Diff)
	if histDiff != 0 || newDiff != 0 {
		t.Fatalf("random-v1 规则不能逐步重放库内事件（历史段不一致 %d，新段不一致 %d）", histDiff, newDiff)
	}
	if v2Same != 0 {
		t.Fatalf("random-v2 规则有 %d 步与库内新段一致（共 %d 步）：两个版本的抽样流不同，期望一步也不一致", v2Same, tick1-tick0)
	}
	if newSame != int(tick1-tick0) || histSame != int(tick0) {
		t.Fatalf("v1 重放窗口不完整：历史 %d/%d 新段 %d/%d", histSame, tick0, newSame, tick1-tick0)
	}
}

func stillRunning(t *testing.T, base, market string) bool {
	t.Helper()
	body := getBody(t, base+"/v1/markets/"+market+"/status")
	return asString(body["state"]) != "paused"
}

func legacyHead(t *testing.T, ctx context.Context, db *pgx.Conn, market string) (string, int64, int64) {
	t.Helper()
	var model string
	var tick, seq int64
	if err := db.QueryRow(ctx, `SELECT model_version, logical_tick, last_event_seq FROM market_instances WHERE market_id = $1`, market).Scan(&model, &tick, &seq); err != nil {
		t.Fatal(err)
	}
	return model, tick, seq
}

// legacyEventsDigest 对 seq<=until 的全部事件做逐字段摘要。
func legacyEventsDigest(t *testing.T, ctx context.Context, db *pgx.Conn, market string, until int64) (string, int64) {
	t.Helper()
	var digest string
	var count int64
	err := db.QueryRow(ctx, `
		SELECT md5(string_agg(concat_ws('|', event_seq::text, logical_tick::text, event_time::text, generated_at::text, market_date::text, type,
			coalesce(instrument_id,''), coalesce(price_cents::text,''), coalesce(quantity::text,''), coalesce(turnover_cents::text,'')), ',' ORDER BY event_seq)), count(*)
		FROM market_events WHERE market_id = $1 AND event_seq <= $2`, market, until).Scan(&digest, &count)
	if err != nil {
		t.Fatal(err)
	}
	return digest, count
}

func legacyBars(t *testing.T, ctx context.Context, db *pgx.Conn, market string, upto int64) []string {
	t.Helper()
	rows, err := db.Query(ctx, `
		SELECT instrument_id, bucket_start, open_cents, high_cents, low_cents, close_cents, volume, turnover_cents, trade_count, first_event_seq, last_event_seq
		FROM bars_1m WHERE market_id = $1 AND last_event_seq <= $2 ORDER BY instrument_id, bucket_start`, market, upto)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		var start time.Time
		var o, h, l, c, v, to, n, f, la int64
		if err := rows.Scan(&id, &start, &o, &h, &l, &c, &v, &to, &n, &f, &la); err != nil {
			t.Fatal(err)
		}
		out = append(out, fmt.Sprintf("%s|%s|%d %d %d %d|%d|%d|%d|%d|%d", id, start.UTC().Format(time.RFC3339Nano), o, h, l, c, v, to, n, f, la))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func legacyBarParts(t *testing.T, line string) []string {
	t.Helper()
	parts := strings.Split(line, "|")
	if len(parts) != 8 {
		t.Fatalf("K 线行字段数 %d：%s", len(parts), line)
	}
	return parts
}

func legacyBarKey(line string) string {
	parts := strings.Split(line, "|")
	return parts[0] + "|" + parts[1]
}

func legacyBarStart(t *testing.T, line string) time.Time {
	t.Helper()
	stamp, err := time.Parse(time.RFC3339Nano, legacyBarParts(t, line)[1])
	if err != nil {
		t.Fatal(err)
	}
	return stamp
}
