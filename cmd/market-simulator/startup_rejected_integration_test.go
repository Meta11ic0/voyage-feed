//go:build integration

package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"voyage-feed/dataset"
	"voyage-feed/store"
)

// S4.6 第三批：数据库明确拒绝时，启动立即带着原因失败，而不是无声地一直重试
// （进程不监听、不退出、不留日志）。连不上仍然重试。
func TestStartupFailsFastWhenDatabaseRejects(t *testing.T) {
	dbURL := requireTestDB(t)
	origin := time.Date(2026, 11, 18, 0, 0, 0, 0, time.UTC)
	configFor := func(dsn, market string) serveConfig {
		return serveConfig{
			DatabaseURL: dsn, HTTPAddr: "127.0.0.1:0", MarketID: market,
			Dataset: testDataset(), Seed: 7, Start: &origin, Interval: time.Second,
			Probability: 10000, MaxMove: 20, Budget: 100000000000, Retention: 7,
		}
	}
	// rejectsPromptly 断言准备市场与启动都立即带着数据库的拒绝原因返回。
	rejectsPromptly := func(t *testing.T, cfg serveConfig, wantCode string) error {
		t.Helper()
		pctx, pcancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer pcancel()
		started := time.Now()
		err := prepareMarket(pctx, cfg)
		if err == nil {
			t.Fatal("数据库已拒绝，准备市场却成功了")
		}
		elapsed := time.Since(started)
		if errors.Is(err, context.DeadlineExceeded) || elapsed > 3*time.Second {
			t.Fatalf("准备市场在重试数据库的拒绝：%v，耗时 %s", err, elapsed.Round(time.Millisecond))
		}
		if temporary(err) {
			t.Fatalf("数据库的拒绝被判成可重试：%v", err)
		}
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != wantCode {
			t.Fatalf("期望 SQLSTATE %s，得到 %v", wantCode, err)
		}
		// 整个启动同样立即返回，不留下监听。
		sctx, scancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer scancel()
		if svc, err := runServe(sctx, cfg); err == nil || svc != nil {
			t.Fatalf("启动应带着拒绝原因失败，得到 svc=%v err=%v", svc != nil, err)
		}
		return err
	}

	t.Run("口令错误", func(t *testing.T) {
		rejectsPromptly(t, configFor(withPassword(dbURL, "not-the-password"), "one-piece-rejected-pw"), "28P01")
	})
	t.Run("库不存在", func(t *testing.T) {
		rejectsPromptly(t, configFor(withDatabase(dbURL, "voyage_missing"), "one-piece-rejected-db"), "3D000")
	})
	t.Run("发布文件里两个标的同 ID", func(t *testing.T) {
		cfg := configFor(dbURL, "one-piece-rejected-dup")
		// 把第一个标的原样再放一遍：写入标的表时撞主键。
		var release dataset.Release
		if err := json.Unmarshal(cfg.Dataset, &release); err != nil {
			t.Fatal(err)
		}
		release.Instruments = append(release.Instruments, release.Instruments[0])
		raw, err := json.Marshal(release)
		if err != nil {
			t.Fatal(err)
		}
		cfg.Dataset = raw
		err = rejectsPromptly(t, cfg, "23505")
		if !store.IsPermanent(err) {
			t.Fatalf("约束冲突应是永久错误，得到 %v", err)
		}
		// 没有留下半截数据。
		conn, err := pgx.Connect(context.Background(), dbURL)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close(context.Background())
		var markets, instruments int
		if err := conn.QueryRow(context.Background(), `SELECT count(*) FROM market_instances WHERE market_id = $1`, cfg.MarketID).Scan(&markets); err != nil {
			t.Fatal(err)
		}
		if err := conn.QueryRow(context.Background(), `SELECT count(*) FROM instruments WHERE market_id = $1`, cfg.MarketID).Scan(&instruments); err != nil {
			t.Fatal(err)
		}
		if markets != 0 || instruments != 0 {
			t.Fatalf("被拒绝的发布留下了数据：市场 %d 标的 %d", markets, instruments)
		}
	})

	t.Run("连不上仍然重试", func(t *testing.T) {
		// 没人监听的端口：准备市场一直重试到上下文结束，而不是当成永久错误。
		cfg := configFor("postgres://voyage:x@127.0.0.1:1/voyage_test?sslmode=disable&connect_timeout=1", "one-piece-unreachable")
		pctx, pcancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer pcancel()
		started := time.Now()
		err := prepareMarket(pctx, cfg)
		if err == nil || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("连不上时应一直重试到上下文结束，得到 %v", err)
		}
		if elapsed := time.Since(started); elapsed < 1500*time.Millisecond {
			t.Fatalf("连不上时没有重试到上下文结束，%s 就返回了", elapsed.Round(time.Millisecond))
		}
	})
}

// withPassword 把连接串里的口令换成给定的值，用于制造认证失败。
func withPassword(dsn, password string) string {
	target, err := url.Parse(dsn)
	if err != nil {
		return dsn
	}
	target.User = url.UserPassword(target.User.Username(), password)
	return target.String()
}

// 真实库上的权限不足：只能读的角色在发布时被数据库以 42501 拒绝。启动立即带着原因
// 失败，不留半截数据，日志里没有口令。
func TestStartupFailsFastOnInsufficientPrivilege(t *testing.T) {
	dbURL := requireTestDB(t)
	const role, password = "vf_readonly_probe", "vf-readonly-probe-pw"
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(context.Background())
	if err := store.Migrate(ctx, admin); err != nil {
		t.Fatal(err)
	}
	// PostgreSQL 不会在 DROP ROLE 时自动收回授权：上一次运行若被中断，同名角色会带着
	// 授权留下来，先收回再删。清理必须在连接还开着的时候做。
	cleanup := func(strict bool) {
		for _, query := range []string{
			`REVOKE SELECT ON ALL TABLES IN SCHEMA public FROM ` + role,
			`REVOKE USAGE ON SCHEMA public FROM ` + role,
			`DROP ROLE IF EXISTS ` + role,
		} {
			if _, err := admin.Exec(context.Background(), query); err != nil && strict {
				t.Errorf("清理探针角色失败：%v（%s）", err, query)
			}
		}
	}
	cleanup(false)
	created := false
	defer func() {
		if created {
			cleanup(true)
		}
	}()
	for _, query := range []string{
		`CREATE ROLE ` + role + ` LOGIN PASSWORD '` + password + `'`,
		`GRANT USAGE ON SCHEMA public TO ` + role,
		`GRANT SELECT ON ALL TABLES IN SCHEMA public TO ` + role,
	} {
		if _, err := admin.Exec(ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	created = true
	target, err := url.Parse(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	target.User = url.UserPassword(role, password)
	origin := time.Date(2026, 11, 18, 0, 0, 0, 0, time.UTC)
	const market = "one-piece-readonly-probe"
	cfg := serveConfig{
		DatabaseURL: target.String(), HTTPAddr: "127.0.0.1:0", MarketID: market,
		Dataset: testDataset(), Seed: 7, Start: &origin, Interval: time.Second,
		Probability: 10000, MaxMove: 20, Budget: 100000000000, Retention: 7,
	}
	logs := captureLogs(t)
	pctx, pcancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer pcancel()
	started := time.Now()
	err = prepareMarket(pctx, cfg)
	elapsed := time.Since(started)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
		t.Fatalf("期望真实库返回 42501，得到 %v", err)
	}
	if temporary(err) {
		t.Fatal("权限不足被判成可重试")
	}
	if elapsed > 3*time.Second {
		t.Fatalf("权限不足时准备市场耗时 %s，应立即失败", elapsed.Round(time.Millisecond))
	}
	var markets int
	if err := admin.QueryRow(ctx, `SELECT count(*) FROM market_instances WHERE market_id = $1`, market).Scan(&markets); err != nil {
		t.Fatal(err)
	}
	if markets != 0 {
		t.Fatalf("被拒绝的发布留下了 %d 行市场记录", markets)
	}
	// 整个启动同样立即失败，不留监听。
	sctx, scancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer scancel()
	if svc, err := runServe(sctx, cfg); err == nil || svc != nil {
		t.Fatalf("启动应带着拒绝原因失败：svc=%v err=%v", svc != nil, err)
	}
	if strings.Contains(logs(), password) {
		t.Fatal("日志泄露了探针角色的口令")
	}
}

// 准备市场期间「暂时连不上」：首次失败记一条「数据库尚未就绪」，期间同一原因不重复，
// 日志里没有口令。
func TestPrepareRetryLogWhileUnreachable(t *testing.T) {
	logs := captureLogs(t)
	origin := time.Date(2026, 11, 18, 0, 0, 0, 0, time.UTC)
	const password = "not-a-real-pw"
	cfg := serveConfig{
		DatabaseURL: "postgres://voyage:" + password + "@127.0.0.1:1/voyage_test?sslmode=disable&connect_timeout=1",
		HTTPAddr:    "127.0.0.1:0", MarketID: "one-piece-unreachable", Dataset: testDataset(), Seed: 7, Start: &origin,
		Interval: time.Second, Probability: 10000, MaxMove: 20, Budget: 100000000000, Retention: 7,
	}
	pctx, pcancel := context.WithTimeout(context.Background(), 2500*time.Millisecond)
	defer pcancel()
	started := time.Now()
	err := prepareMarket(pctx, cfg)
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(started) < 1500*time.Millisecond {
		t.Fatalf("连不上时应一直重试到上下文结束，得到 %v（%s）", err, time.Since(started).Round(time.Millisecond))
	}
	text := logs()
	if n := strings.Count(text, "level=WARN"); n != 1 {
		t.Fatalf("2.5 秒内应恰有一条重试日志，得到 %d 条：%s", n, text)
	}
	if !strings.Contains(text, "数据库尚未就绪") || strings.Contains(text, password) {
		t.Fatalf("重试日志应说明数据库尚未就绪且不含口令：%s", text)
	}
}
