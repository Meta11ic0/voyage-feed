//go:build integration

package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"voyage-feed/store"
)

// S4.6-A/B：库里的模型版本本程序不认识时，启动必须立即带着明确原因失败。
// 旧实现把它当成临时错误一直重试：进程不监听、不退出、不留日志，
// 容器的自动重启也不会触发。
func TestUnknownModelFailsStartupPromptly(t *testing.T) {
	dbURL := requireTestDB(t)
	const market = "one-piece-unknown"
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dbURL)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(ctx, conn); err != nil {
		t.Fatal(err)
	}
	wipeMarket(t, ctx, conn, market)
	origin := time.Date(2026, 11, 18, 0, 0, 0, 0, time.UTC)
	cfg := serveConfig{
		DatabaseURL: dbURL, HTTPAddr: "127.0.0.1:0", MarketID: market,
		Dataset: testDataset(), Seed: 7, Start: &origin, Interval: time.Second,
		Probability: 10000, MaxMove: 20, Budget: 100000000000, Retention: 7,
	}
	if _, err := store.Publish(ctx, conn, store.PublishConfig{
		MarketID: market, Dataset: cfg.Dataset, Seed: cfg.Seed, TradeProbabilityBps: cfg.Probability,
		MaxMoveBps: cfg.MaxMove, CapBudgetCents: cfg.Budget, ClockOrigin: origin,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `UPDATE market_instances SET model_version = 'random-v0' WHERE market_id = $1`, market); err != nil {
		t.Fatal(err)
	}
	conn.Close(ctx)

	// 准备市场：带着这个永久错误立即返回，不重试。
	pctx, pcancel := context.WithTimeout(ctx, 5*time.Second)
	defer pcancel()
	started := time.Now()
	err = prepareMarket(pctx, cfg)
	if err == nil || !errors.Is(err, store.ErrUnsupportedModel) {
		t.Fatalf("准备市场应按 ErrUnsupportedModel 拒绝，得到 %v", err)
	}
	if errors.Is(err, context.DeadlineExceeded) || time.Since(started) > 2*time.Second {
		t.Fatalf("准备市场在重试永久错误：%v，耗时 %s", err, time.Since(started).Round(time.Millisecond))
	}
	// 启动整体同样立即返回错误，不留下监听。
	sctx, scancel := context.WithTimeout(ctx, 5*time.Second)
	defer scancel()
	started = time.Now()
	svc, err := runServe(sctx, cfg)
	if err == nil || !errors.Is(err, store.ErrUnsupportedModel) || svc != nil {
		t.Fatalf("启动应按 ErrUnsupportedModel 失败，得到 svc=%v err=%v", svc != nil, err)
	}
	if time.Since(started) > 2*time.Second {
		t.Fatalf("启动耗时 %s 才失败", time.Since(started).Round(time.Millisecond))
	}

	// 进程层：以退出码 1 退出并打印原因，不回显连接串。
	code, output := runHelperToExit(t, dbURL, market, writeTinyDataset(t), freeAddr(t))
	if code != 1 {
		t.Fatalf("serve 面对未知模型版本应以退出码 1 退出，得到 %d：\n%s", code, hideURL(output, dbURL))
	}
	if !strings.Contains(output, "不受支持") || !strings.Contains(output, "random-v0") {
		t.Fatalf("退出信息应点名原因与版本：\n%s", hideURL(output, dbURL))
	}
	if strings.Contains(output, dbURL) {
		t.Fatal("退出信息回显了连接串")
	}
}

// runHelperToExit 起一个 serve 辅助进程并等它自行退出，返回退出码与输出。
func runHelperToExit(t *testing.T, dbURL, market, dataset, addr string) (int, string) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestServeHelper$", "--")
	cmd.Env = []string{
		"GO_WANT_HELPER_PROCESS=1",
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + os.Getenv("HOME"),
		"DATABASE_URL=" + dbURL,
		"HTTP_ADDR=" + addr,
		"MARKET_ID=" + market,
		"DATASET_PATH=" + dataset,
		"MARKET_SEED=7",
		"MARKET_START_TIME=2026-11-18T00:00:00Z",
		"TICK_INTERVAL_MS=10",
		"TRADE_PROBABILITY_BPS=10000",
		"MAX_MOVE_BPS=20",
		"INITIAL_CAP_BUDGET_CENTS=100000000000",
		"EVENT_RETENTION_DAYS=7",
		"MAX_STREAM_CLIENTS=8",
	}
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		_ = cmd.Process.Kill()
		<-done
		t.Fatalf("serve 面对未知模型版本 10 秒内没有退出，仍存活：\n%s", hideURL(out.String(), dbURL))
	}
	return cmd.ProcessState.ExitCode(), out.String()
}
