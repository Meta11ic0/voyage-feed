//go:build integration

package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"voyage-feed/store"
)

// 进程被强杀、没有任何收尾之后，以同一库、同一市场重启：全靠数据库回滚未提交事务
// 和会话结束释放写锁。重启后首条新增事件等于强杀时停稳水位加一、最小步加一、没有
// 缺口，强杀前的事件不被改写。
func TestSigkillContinuation(t *testing.T) {
	if os.Getenv("GO_WANT_HELPER_PROCESS") == "1" {
		return
	}
	dbURL := requireTestDB(t)
	const market = "one-piece-sigkill"
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dbURL)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(ctx, conn); err != nil {
		t.Fatal(err)
	}
	wipeMarket(t, ctx, conn, market)
	conn.Close(ctx)

	dataset := writeTinyDataset(t)
	addr := freeAddr(t)
	base := "http://" + addr
	start := func() *exec.Cmd {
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
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		var out bytes.Buffer
		cmd.Stdout = &out
		cmd.Stderr = &out
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		return cmd
	}

	first := start()
	waitReady(t, base)
	waitDBTick(t, dbURL, market, 60)
	if err := syscall.Kill(-first.Process.Pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	_ = first.Wait()
	// 停稳：写锁随会话结束释放，水位不再变化。
	deadline := time.Now().Add(10 * time.Second)
	for !advisoryFree(t, dbURL, market) {
		if time.Now().After(deadline) {
			t.Fatal("强杀 10 秒后写锁仍被占用")
		}
		time.Sleep(50 * time.Millisecond)
	}
	tick1, seq1 := marketWatermark(t, dbURL, market)
	time.Sleep(200 * time.Millisecond)
	assertTick(t, dbURL, market, tick1, seq1)
	stopped := eventSignature(t, dbURL, market, seq1)

	second := start()
	waitReady(t, base)
	waitDBTick(t, dbURL, market, tick1+30)
	if err := syscall.Kill(-second.Process.Pid, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	_ = second.Wait()
	minSeq, maxSeq, count, minTick := newEventStats(t, dbURL, market, seq1)
	if minSeq != seq1+1 || minTick != tick1+1 || count != maxSeq-seq1 {
		t.Fatalf("强杀后接续断裂：首条 %d（期望 %d）最小步 %d（期望 %d）条数 %d 跨度 %d", minSeq, seq1+1, minTick, tick1+1, count, maxSeq-seq1)
	}
	if eventSignature(t, dbURL, market, seq1) != stopped {
		t.Fatal("强杀前的事件在重启后被改写")
	}
}

// assertTick 核对市场的持久水位。
func assertTick(t *testing.T, dbURL, market string, wantTick, wantSeq int64) {
	t.Helper()
	tick, seq := marketWatermark(t, dbURL, market)
	if tick != wantTick || seq != wantSeq {
		t.Fatalf("水位 %d/%d，期望 %d/%d", tick, seq, wantTick, wantSeq)
	}
}
