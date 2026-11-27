//go:build integration

package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"voyage-feed/store"
)

func TestAdvisoryLockConflictExitsNonZero(t *testing.T) {
	if os.Getenv("GO_WANT_HELPER_PROCESS") == "1" {
		return
	}
	dbURL := requireTestDB(t)
	const market = "one-piece-lock"
	ctx := context.Background()
	holder, err := pgx.Connect(ctx, dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close(context.Background())
	if err := store.Migrate(ctx, holder); err != nil {
		t.Fatal(err)
	}
	wipeMarket(t, ctx, holder, market)
	origin := time.Date(2026, 11, 18, 0, 0, 0, 0, time.UTC)
	if _, err := store.Publish(ctx, holder, store.PublishConfig{
		MarketID: market, Dataset: tinyDataset(), Seed: 7, TradeProbabilityBps: 10000,
		MaxMoveBps: 20, CapBudgetCents: 100000000000, ClockOrigin: origin,
	}); err != nil {
		t.Fatal(err)
	}
	var key int64
	if err := holder.QueryRow(ctx, `SELECT writer_lock_key FROM market_instances WHERE market_id = $1`, market).Scan(&key); err != nil {
		t.Fatal(err)
	}
	var locked bool
	if err := holder.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, key).Scan(&locked); err != nil {
		t.Fatal(err)
	}
	if !locked {
		t.Fatal("测试连接没有持有写锁")
	}
	defer holder.Exec(context.Background(), `SELECT pg_advisory_unlock($1)`, key)

	dataset := writeTinyDataset(t)
	addr := freeAddr(t)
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
	listened := make(chan struct{})
	go func() {
		client := &http.Client{Timeout: 100 * time.Millisecond}
		url := "http://" + addr + "/healthz"
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			resp, err := client.Get(url)
			if err == nil {
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					close(listened)
					return
				}
			}
			time.Sleep(time.Millisecond)
		}
	}()
	waitErr := make(chan error, 1)
	go func() { waitErr <- cmd.Wait() }()
	var stopped error
	select {
	case stopped = <-waitErr:
	case <-time.After(20 * time.Second):
		_ = cmd.Process.Kill()
		<-waitErr
		t.Fatal("进程没有因抢锁失败自行退出")
	}
	select {
	case <-listened:
	default:
		t.Fatalf("退出前没有开始监听\n%s", hideURL(out.String(), dbURL))
	}
	state := cmd.ProcessState
	text := hideURL(out.String(), dbURL)
	if state == nil {
		t.Fatalf("没有进程状态：%v\n%s", stopped, text)
	}
	if state.ExitCode() == 0 {
		t.Fatalf("抢锁失败退出码为 0，Wait=%v\n%s", stopped, text)
	}
	if state.ExitCode() < 0 {
		t.Fatalf("进程被信号结束，退出码 %d，Wait=%v\n%s", state.ExitCode(), stopped, text)
	}
	if !strings.Contains(text, "同市场已经启动") {
		t.Fatalf("stderr 没有同市场已经启动，退出码 %d，Wait=%v\n%s", state.ExitCode(), stopped, text)
	}

	probe, err := pgx.Connect(ctx, dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close(ctx)
	var acquired bool
	if err := probe.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, key).Scan(&acquired); err != nil {
		t.Fatal(err)
	}
	if acquired {
		_, _ = probe.Exec(ctx, `SELECT pg_advisory_unlock($1)`, key)
		t.Fatal("退出后写锁已经不在原持有者手上")
	}
	var released bool
	if err := holder.QueryRow(ctx, `SELECT pg_advisory_unlock($1)`, key).Scan(&released); err != nil {
		t.Fatal(err)
	}
	if !released {
		t.Fatal("原持有者已经不再持有写锁")
	}
}

func hideURL(text, dbURL string) string {
	if dbURL == "" {
		return text
	}
	return strings.ReplaceAll(text, dbURL, "DATABASE_URL")
}

// S4.6 第三批：运行中生成器的连接被断开、重连时写锁已被别的会话持有，进程必须以
// 退出码 1 退出并说明两种成因（交容器重启），而不是不停重试或继续写。
func TestReconnectLockConflictExitsNonZero(t *testing.T) {
	if os.Getenv("GO_WANT_HELPER_PROCESS") == "1" {
		return
	}
	dbURL := requireTestDB(t)
	const market = "one-piece-relock-exit"
	addr := freeAddr(t)
	proc, cancel := startHelper(t, dbURL, market, writeTinyDataset(t), addr)
	defer cancel()
	base := "http://" + addr
	waitReady(t, base)
	waitDBTick(t, dbURL, market, 3)
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(ctx)
	var key int64
	if err := admin.QueryRow(ctx, `SELECT writer_lock_key FROM market_instances WHERE market_id = $1`, market).Scan(&key); err != nil {
		t.Fatal(err)
	}
	// 第三方会话接管写锁：先终止生成器的后端，再阻塞等锁。旧会话一结束就由它持有，
	// 进程重连时（至少退避 250 毫秒）只会撞锁。
	holder, err := pgx.Connect(ctx, dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close(ctx)
	if _, err := holder.Exec(ctx, `SELECT pg_terminate_backend(pid) FROM pg_locks WHERE locktype = 'advisory' AND objsubid = 1 AND granted AND ((classid::bigint << 32) | objid::bigint) = $1`, key); err != nil {
		t.Fatal(err)
	}
	if _, err := holder.Exec(ctx, `SET statement_timeout = '5s'`); err != nil {
		t.Fatal(err)
	}
	if _, err := holder.Exec(ctx, `SELECT pg_advisory_lock($1)`, key); err != nil {
		t.Fatal(err)
	}
	defer holder.Exec(context.Background(), `SELECT pg_advisory_unlock($1)`, key)

	waitErr := make(chan error, 1)
	go func() { waitErr <- proc.cmd.Wait() }()
	select {
	case <-waitErr:
	case <-time.After(20 * time.Second):
		_ = proc.cmd.Process.Kill()
		<-waitErr
		t.Fatal("重连撞锁后进程没有退出")
	}
	state := proc.cmd.ProcessState
	text := hideURL(proc.out.String(), dbURL)
	if state == nil || state.ExitCode() != 1 {
		t.Fatalf("重连撞锁应以退出码 1 退出，得到 %v\n%s", state, text)
	}
	if !strings.Contains(text, "同市场已经启动") || !strings.Contains(text, "另一个进程正在写同一市场") {
		t.Fatalf("退出信息应说明锁冲突与两种成因：\n%s", text)
	}
	// 写锁仍在第三方会话手里：进程退出的路上没有误放别人的锁。
	probe, err := pgx.Connect(ctx, dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close(ctx)
	var acquired bool
	if err := probe.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, key).Scan(&acquired); err != nil {
		t.Fatal(err)
	}
	if acquired {
		_, _ = probe.Exec(ctx, `SELECT pg_advisory_unlock($1)`, key)
		t.Fatal("进程退出后写锁被放掉了，第三方会话已不再持有")
	}
	var released bool
	if err := holder.QueryRow(ctx, `SELECT pg_advisory_unlock($1)`, key).Scan(&released); err != nil {
		t.Fatal(err)
	}
	if !released {
		t.Fatal("第三方会话已经不再持有写锁")
	}
}
