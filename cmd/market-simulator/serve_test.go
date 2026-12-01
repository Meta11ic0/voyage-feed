package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"voyage-feed/httpapi"
	"voyage-feed/store"
)

func TestPrepareMarketRejectsInvalidDatabaseURL(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	err := prepareMarket(ctx, serveConfig{
		DatabaseURL: "postgres://voyage:private-test-value@127.0.0.1:invalid/voyage_test",
	})
	if err == nil || err.Error() != "环境变量 DATABASE_URL 格式无效。" || ctx.Err() != nil {
		t.Fatal("invalid DSN must fail immediately with a fixed diagnostic")
	}
}

func TestStartupDialTimeout(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	ctx, cancel := context.WithTimeout(context.Background(), startupDialTimeout+3*time.Second)
	defer cancel()
	url := "postgres://voyage@" + listener.Addr().String() + "/voyage_test?sslmode=disable"
	started := time.Now()
	conn, err := connectAtStartup(ctx, url)
	elapsed := time.Since(started)
	if conn != nil {
		_ = conn.Close(context.Background())
	}
	if !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil ||
		elapsed < startupDialTimeout || elapsed > startupDialTimeout+2*time.Second {
		t.Fatalf("startup dial error=%v elapsed=%s parent error=%v", err, elapsed, ctx.Err())
	}
}

func TestGenExitAction(t *testing.T) {
	if code, msg := genExitAction(nil); code != 0 || msg != "" {
		t.Fatalf("nil run error must be no-op, got %d %q", code, msg)
	}
	// 锁冲突：退出码 1，信息点名两种成因。
	code, msg := genExitAction(store.ErrMarketLocked)
	if code != 1 || !strings.HasPrefix(msg, "同市场已经启动") || !strings.Contains(msg, "另一个进程") || !strings.Contains(msg, "上一条连接") {
		t.Fatalf("lock conflict %d %q", code, msg)
	}
	// 认的是哨兵而不是文案：同文案的普通错误按意外退出处理。
	code, msg = genExitAction(errors.New("同市场已经启动"))
	if code != 1 || !strings.Contains(msg, "生成器意外退出") {
		t.Fatalf("lookalike error must be treated as unexpected, got %d %q", code, msg)
	}
	// 脱敏：连接串与关键字式口令不得进入退出信息。
	code, msg = genExitAction(errors.New(`failed to connect to "postgres://voyage:s3cret-pass@db:5432/voyage": timeout`))
	if code != 1 || strings.Contains(msg, "s3cret-pass") || !strings.Contains(msg, "redacted@") {
		t.Fatalf("exit message must redact credentials, got %d %q", code, msg)
	}
	code, msg = genExitAction(errors.New("password=s3cret-pass refused"))
	if code != 1 || strings.Contains(msg, "s3cret-pass") {
		t.Fatalf("exit message must redact keyword credentials, got %d %q", code, msg)
	}
	code, msg = genExitAction(errors.New("connection refused"))
	if code != 1 || !strings.Contains(msg, "生成器意外退出") || !strings.Contains(msg, "connection refused") {
		t.Fatalf("unexpected error must exit 1 with detail, got %d %q", code, msg)
	}
}

// 准备市场时的错误分类：本程序判定的配置或数据问题是永久错误，不重试；
// 数据库连不上是临时错误，重试。永久错误靠标记识别，不靠文案里的字。
func TestTemporaryClassification(t *testing.T) {
	permanent := []error{
		fmt.Errorf("%w：%s，请创建新的市场 ID", store.ErrUnsupportedModel, "random-v0"),
		store.Permanent(errors.New("文案里没有任何标记词")),
		store.Permanent(fmt.Errorf("发布文件无法解析：%w", errors.New("unexpected end of JSON input"))),
		errors.New("市场配置与已保存值不一致，请创建新的市场 ID"),
		errors.New("环境变量 MARKET_START_TIME 与已保存起点冲突。"),
		errors.New("数据集文件 /app/data/dev.json 无法读取。"),
		errors.New("发布文件没有标的"),
		errors.New("codex:chr:1 初始价无效"),
		// 数据库的明确拒绝：约束冲突、口令错误、库不存在、权限不足。
		&pgconn.PgError{Code: "23505", Message: "duplicate key value violates unique constraint"},
		&pgconn.PgError{Code: "28P01", Message: `password authentication failed for user "voyage"`},
		&pgconn.PgError{Code: "3D000", Message: `database "voyage" does not exist`},
		&pgconn.PgError{Code: "42501", Message: `permission denied for table market_instances`},
		fmt.Errorf("迁移 001_init：%w", &pgconn.PgError{Code: "23505"}),
	}
	for _, err := range permanent {
		if temporary(err) {
			t.Errorf("永久错误被判成可重试：%v", err)
		}
	}
	retryable := []error{
		errors.New("failed to connect to `user=postgres database=voyage`: dial error (connection refused)"),
		fmt.Errorf("迁移 001_init：%w", errors.New("connection reset by peer")),
		// 数据库暂时不可用：正在关闭、正在启动、迁移锁被占，都该重试。
		&pgconn.PgError{Code: "57P01", Message: "terminating connection due to administrator command"},
		&pgconn.PgError{Code: "57P03", Message: "the database system is starting up"},
		&pgconn.PgError{Code: "55P03", Message: "lock not available"},
		&pgconn.PgError{Code: "08006", Message: "connection failure"},
	}
	for _, err := range retryable {
		if !temporary(err) {
			t.Errorf("数据库错误被判成永久错误：%v", err)
		}
	}
	if temporary(nil) {
		t.Fatal("nil 错误不应重试")
	}
}

// 停机预算须小于容器停止宽限：三份 compose 的 stop_grace_period 逐个核对。
// 预算是三段之和：等在途事务、等 HTTP 收尾、等连接池关闭。
func TestShutdownBudgetWithinGrace(t *testing.T) {
	budget := genStopWait + httpShutdownTimeout + poolCloseTimeout
	if budget != 13*time.Second {
		t.Fatalf("停机预算 %s，期望 13s（10+2+1）；改动须连同 compose 的停止宽限一起评审", budget)
	}
	if genStopWait != store.StepTimeout {
		t.Fatalf("等在途事务 %s 与单步事务时限 %s 对不上", genStopWait, store.StepTimeout)
	}
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("找不到 go.mod")
		}
		dir = parent
	}
	pattern := regexp.MustCompile(`stop_grace_period:\s*([0-9a-z]+)`)
	for _, name := range []string{"compose.yaml", "compose.full.yaml", "compose.scale.yaml"} {
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("读不到 %s：%v", name, err)
		}
		graces := pattern.FindAllStringSubmatch(string(raw), -1)
		if len(graces) == 0 {
			t.Fatalf("%s 没有 stop_grace_period", name)
		}
		for _, g := range graces {
			grace, err := time.ParseDuration(g[1])
			if err != nil {
				t.Fatalf("%s 的 stop_grace_period %q 解析失败：%v", name, g[1], err)
			}
			if budget >= grace {
				t.Fatalf("%s：停机预算 %s 不小于停止宽限 %s", name, budget, grace)
			}
		}
	}
}

// closeWithin：关闭立即完成时不等待；关闭挂起时到时限即返回。
func TestCloseWithin(t *testing.T) {
	started := time.Now()
	closeWithin(time.Second, func() {})
	if elapsed := time.Since(started); elapsed > 500*time.Millisecond {
		t.Fatalf("立即完成的关闭等了 %s", elapsed)
	}
	release := make(chan struct{})
	defer close(release)
	started = time.Now()
	closeWithin(200*time.Millisecond, func() { <-release })
	if elapsed := time.Since(started); elapsed < 200*time.Millisecond || elapsed > time.Second {
		t.Fatalf("挂起的关闭 %s 后返回，期望约 200ms", elapsed.Round(time.Millisecond))
	}
}

// 请求头限时：残缺的请求头到 readHeaderTimeout 后被服务端断开。
func TestReadHeaderTimeout(t *testing.T) {
	srv := newHTTPServer(&httpapi.Server{MarketID: "one-piece-dev"})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve(ln)
	defer srv.Close()
	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	started := time.Now()
	if _, err := conn.Write([]byte("GET /healthz HTTP/1.1\r\nHost:")); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(readHeaderTimeout + 3*time.Second))
	if _, err := conn.Read(make([]byte, 1)); err == nil {
		t.Fatal("残缺请求头没有被断开")
	} else if ne, ok := err.(net.Error); ok && ne.Timeout() {
		t.Fatal("到客户端时限连接仍未被服务端断开：请求头没有限时")
	}
	if elapsed := time.Since(started); elapsed < readHeaderTimeout-200*time.Millisecond || elapsed > readHeaderTimeout+3*time.Second {
		t.Fatalf("残缺请求头 %s 后被断开，期望约 %s", elapsed.Round(time.Millisecond), readHeaderTimeout)
	}
}
