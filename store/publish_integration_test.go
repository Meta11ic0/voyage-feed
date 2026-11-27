//go:build integration

package store

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"voyage-feed/dataset"
	"voyage-feed/engine"
)

func TestMigrateIdempotent(t *testing.T) {
	appURL := os.Getenv("DATABASE_URL")
	adminURL := os.Getenv("ADMIN_DATABASE_URL")
	if !strings.Contains(appURL, "/voyage_test") {
		t.Fatal("DATABASE_URL must target voyage_test")
	}
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, adminURL)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(ctx)
	if _, err := admin.Exec(ctx, `SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = 'voyage_test' AND pid <> pg_backend_pid()`); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, `DROP DATABASE IF EXISTS voyage_test`); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, `CREATE DATABASE voyage_test`); err != nil {
		t.Fatal(err)
	}
	if err := admin.Close(ctx); err != nil {
		t.Fatal(err)
	}

	conn, err := pgx.Connect(ctx, appURL)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	var name string
	if err := conn.QueryRow(ctx, `SELECT current_database()`).Scan(&name); err != nil {
		t.Fatal(err)
	}
	if name != "voyage_test" {
		t.Fatalf("database %s", name)
	}
	if err := Migrate(ctx, conn); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(ctx, conn); err != nil {
		t.Fatal(err)
	}
	var versions int
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM schema_migrations`).Scan(&versions); err != nil {
		t.Fatal(err)
	}
	if versions != 1 {
		t.Fatalf("versions %d", versions)
	}

	raw := []byte(`{"schema_version":1,"dataset_id":"one-piece-c1-test","cutoff_chapter":1,"sources":[],"instruments":[{"instrument_id":"codex:chr:1","symbol":"D14001F4649BOP","name":"路飞","sector":"草帽一伙","role":"leader","chapter_count":4,"popularity_rank":1}]}`)
	origin := time.Date(2026, 11, 18, 0, 0, 0, 0, time.UTC)
	cfg := PublishConfig{
		MarketID:            "one-piece-dev",
		Dataset:             raw,
		Seed:                7,
		TradeProbabilityBps: 2000,
		MaxMoveBps:          20,
		CapBudgetCents:      100000000000,
		ClockOrigin:         origin,
	}
	first, err := Publish(ctx, conn, cfg)
	if err != nil || !first.Created {
		t.Fatalf("create %+v %v", first, err)
	}
	second, err := Publish(ctx, conn, cfg)
	if err != nil || second.Created {
		t.Fatalf("idempotent %+v %v", second, err)
	}
	var tick int64
	var price int64
	if err := conn.QueryRow(ctx, `SELECT logical_tick FROM market_instances WHERE market_id = $1`, cfg.MarketID).Scan(&tick); err != nil {
		t.Fatal(err)
	}
	if tick != 0 {
		t.Fatalf("tick %d", tick)
	}
	if err := conn.QueryRow(ctx, `SELECT initial_price_cents FROM instruments WHERE market_id = $1`, cfg.MarketID).Scan(&price); err != nil {
		t.Fatal(err)
	}
	cfg.Seed = 8
	if _, err := Publish(ctx, conn, cfg); err == nil {
		t.Fatal("conflicting seed should fail")
	}
	var priceAfter int64
	if err := conn.QueryRow(ctx, `SELECT initial_price_cents FROM instruments WHERE market_id = $1`, cfg.MarketID).Scan(&priceAfter); err != nil {
		t.Fatal(err)
	}
	if priceAfter != price {
		t.Fatalf("price changed %d %d", price, priceAfter)
	}
}

func TestPublishDevMarket(t *testing.T) {
	if os.Getenv("ACCEPT_VOYAGE") != "1" {
		t.Skip()
	}
	appURL := os.Getenv("DATABASE_URL")
	path := strings.Split(appURL, "?")[0]
	if !strings.HasSuffix(path, "/voyage") {
		t.Fatal("acceptance target must be the voyage database")
	}
	raw, err := os.ReadFile(os.Getenv("DEV_DATASET"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, appURL)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	var name string
	if err := conn.QueryRow(ctx, `SELECT current_database()`).Scan(&name); err != nil {
		t.Fatal(err)
	}
	if name != "voyage" {
		t.Fatalf("database %s", name)
	}
	if err := Migrate(ctx, conn); err != nil {
		t.Fatal(err)
	}
	origin := time.Date(2026, 11, 18, 0, 0, 0, 0, time.UTC)
	cfg := PublishConfig{
		MarketID:            "one-piece-dev",
		Dataset:             raw,
		Seed:                7,
		TradeProbabilityBps: 2000,
		MaxMoveBps:          20,
		CapBudgetCents:      100000000000,
		ClockOrigin:         origin,
	}
	if _, err := Publish(ctx, conn, cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := Publish(ctx, conn, cfg); err != nil {
		t.Fatal(err)
	}
	var count int
	var tick int64
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM instruments WHERE market_id = $1`, cfg.MarketID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 12 {
		t.Fatalf("instruments %d", count)
	}
	if err := conn.QueryRow(ctx, `SELECT logical_tick FROM market_instances WHERE market_id = $1`, cfg.MarketID).Scan(&tick); err != nil {
		t.Fatal(err)
	}
	if tick != 0 {
		t.Fatalf("tick %d", tick)
	}
	assertNullChapter := func(name string) {
		t.Helper()
		var chapters *int
		if err := conn.QueryRow(ctx, `SELECT chapter_count FROM instruments WHERE market_id = $1 AND name = $2`, cfg.MarketID, name).Scan(&chapters); err != nil {
			t.Fatal(err)
		}
		if chapters != nil {
			t.Fatalf("%s chapter %d", name, *chapters)
		}
	}
	assertNullChapter("青雉")
	var brookRank *int
	if err := conn.QueryRow(ctx, `SELECT popularity_rank FROM instruments WHERE market_id = $1 AND name = '布鲁克'`, cfg.MarketID).Scan(&brookRank); err != nil {
		t.Fatal(err)
	}
	if brookRank != nil {
		t.Fatal("brook has a rank")
	}
	var zero int
	if err := conn.QueryRow(ctx, `SELECT chapter_count FROM instruments WHERE market_id = $1 AND name = '开发夹具路人'`, cfg.MarketID).Scan(&zero); err != nil {
		t.Fatal(err)
	}
	if zero != 0 {
		t.Fatalf("zero chapter %d", zero)
	}
	var usopp, sanji int
	var usoppPrice, sanjiPrice int64
	if err := conn.QueryRow(ctx, `SELECT popularity_rank, initial_price_cents FROM instruments WHERE market_id = $1 AND name = '乌索普'`, cfg.MarketID).Scan(&usopp, &usoppPrice); err != nil {
		t.Fatal(err)
	}
	if err := conn.QueryRow(ctx, `SELECT popularity_rank, initial_price_cents FROM instruments WHERE market_id = $1 AND name = '山治'`, cfg.MarketID).Scan(&sanji, &sanjiPrice); err != nil {
		t.Fatal(err)
	}
	if usopp != 11 || sanji != 11 || usoppPrice < 1600 || usoppPrice > 3000 || sanjiPrice < 1600 || sanjiPrice > 3000 {
		t.Fatalf("tie prices %d %d ranks %d %d", usoppPrice, sanjiPrice, usopp, sanji)
	}
}

// S4.6-A：库里的模型版本本程序不认识时发布必须明确拒绝，且不动任何数据。
// 先把市场行标成 random-v1（模拟旧卷里的市场）：同配置再发布幂等、版本不变，
// 改种子仍被拒；再把版本改成 random-v0，带原配置发布也被拒，错误可按
// ErrUnsupportedModel 识别且属永久错误，版本与各表行数不变。
func TestPublishRejectsUnknownModel(t *testing.T) {
	ctx := context.Background()
	conn := openTestDB(t, ctx)
	defer conn.Close(ctx)
	origin := time.Date(2026, 11, 18, 0, 0, 0, 0, time.UTC)
	const market = "one-piece-unknown-model"
	// 不依赖建库用例先跑：上一轮留下的同名市场先清掉。
	clearMarket(t, ctx, conn, market)
	raw := []byte(`{"schema_version":1,"dataset_id":"one-piece-c1-unknown","cutoff_chapter":1,"sources":[],"instruments":[{"instrument_id":"codex:chr:1","symbol":"D14001F4649BOP","name":"甲","sector":"草帽一伙","role":"leader","chapter_count":4,"popularity_rank":1}]}`)
	cfg := PublishConfig{
		MarketID: market, Dataset: raw, Seed: 7, TradeProbabilityBps: 2000,
		MaxMoveBps: 20, CapBudgetCents: 100000000000, ClockOrigin: origin,
	}
	if _, err := Publish(ctx, conn, cfg); err != nil {
		t.Fatal(err)
	}
	setModel := func(model string) {
		t.Helper()
		if _, err := conn.Exec(ctx, `UPDATE market_instances SET model_version = $2 WHERE market_id = $1`, market, model); err != nil {
			t.Fatal(err)
		}
	}
	assertModel := func(want string) {
		t.Helper()
		var model string
		if err := conn.QueryRow(ctx, `SELECT model_version FROM market_instances WHERE market_id = $1`, market).Scan(&model); err != nil {
			t.Fatal(err)
		}
		if model != want {
			t.Fatalf("模型版本 %s，期望 %s", model, want)
		}
	}
	// 四张数据表的行数：被拒绝的发布不得改动其中任何一张。
	counts := func() [4]int {
		t.Helper()
		var out [4]int
		for i, table := range []string{"instruments", "instrument_states", "market_events", "bars_1m"} {
			if err := conn.QueryRow(ctx, `SELECT count(*) FROM `+table+` WHERE market_id = $1`, market).Scan(&out[i]); err != nil {
				t.Fatal(err)
			}
		}
		return out
	}

	setModel(engine.ModelV1)
	result, err := Publish(ctx, conn, cfg)
	if err != nil || result.Created {
		t.Fatalf("v1 市场同配置应幂等：%+v %v", result, err)
	}
	assertModel(engine.ModelV1)
	changed := cfg
	changed.Seed = 8
	if _, err := Publish(ctx, conn, changed); err == nil || !IsPermanent(err) {
		t.Fatalf("v1 市场改种子应被拒绝且属永久错误，得到 %v", err)
	}
	assertModel(engine.ModelV1)

	setModel("random-v0")
	before := counts()
	_, err = Publish(ctx, conn, cfg)
	if err == nil || !errors.Is(err, ErrUnsupportedModel) || !IsPermanent(err) {
		t.Fatalf("未知版本应按 ErrUnsupportedModel 拒绝且属永久错误，得到 %v", err)
	}
	if text := err.Error(); !strings.Contains(text, "不受支持") || !strings.Contains(text, "random-v0") {
		t.Fatalf("拒绝原因应点名版本：%s", text)
	}
	assertModel("random-v0")
	if after := counts(); after != before {
		t.Fatalf("被拒绝的发布改动了数据：%v -> %v", before, after)
	}
}

// S4.6 第三批：发布数据被数据库的约束拒绝（例如发布文件里两个标的同 ID）是永久
// 错误，并且不留半截数据。
func TestPublishRejectsConstraintViolation(t *testing.T) {
	ctx := context.Background()
	conn := openTestDB(t, ctx)
	defer conn.Close(ctx)
	origin := time.Date(2026, 11, 18, 0, 0, 0, 0, time.UTC)
	const market = "one-piece-duplicate-id"
	clearMarket(t, ctx, conn, market)
	var release dataset.Release
	if err := json.Unmarshal([]byte(`{"schema_version":1,"dataset_id":"one-piece-c1-dup","cutoff_chapter":1,"sources":[],"instruments":[{"instrument_id":"codex:chr:1","symbol":"D14001F4649BOP","name":"甲","sector":"草帽一伙","role":"leader","chapter_count":4,"popularity_rank":1}]}`), &release); err != nil {
		t.Fatal(err)
	}
	// 把第一个标的原样再放一遍：写入标的表时撞主键。
	release.Instruments = append(release.Instruments, release.Instruments[0])
	raw, err := json.Marshal(release)
	if err != nil {
		t.Fatal(err)
	}
	_, err = Publish(ctx, conn, PublishConfig{
		MarketID: market, Dataset: raw, Seed: 7, TradeProbabilityBps: 2000,
		MaxMoveBps: 20, CapBudgetCents: 100000000000, ClockOrigin: origin,
	})
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23505" {
		t.Fatalf("重复的标的 ID 应被唯一约束拒绝，得到 %v", err)
	}
	if !IsPermanent(err) {
		t.Fatalf("数据库的约束拒绝应是永久错误，得到 %v", err)
	}
	var markets int
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM market_instances WHERE market_id = $1`, market).Scan(&markets); err != nil {
		t.Fatal(err)
	}
	if markets != 0 {
		t.Fatalf("被拒绝的发布留下了 %d 行市场记录", markets)
	}
}

// clearMarket 删掉一个市场的全部行，让用例不依赖建库用例先跑。
func clearMarket(t *testing.T, ctx context.Context, conn *pgx.Conn, id string) {
	t.Helper()
	for _, query := range []string{
		`DELETE FROM bars_1m WHERE market_id = $1`,
		`DELETE FROM market_events WHERE market_id = $1`,
		`DELETE FROM instrument_states WHERE market_id = $1`,
		`DELETE FROM instruments WHERE market_id = $1`,
		`DELETE FROM market_instances WHERE market_id = $1`,
	} {
		if _, err := conn.Exec(ctx, query, id); err != nil {
			t.Fatal(err)
		}
	}
}
