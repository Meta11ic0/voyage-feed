package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// 时限字段留空时取默认值，显式设置时按设置的来。默认值本身也钉在这里：
// 改动它们等于改动停机和恢复的行为。
func TestRunnerTimeoutDefaults(t *testing.T) {
	r := &Runner{}
	for _, c := range []struct {
		name string
		got  time.Duration
		want time.Duration
	}{
		{"解锁时限", r.unlockTimeout(), DefaultUnlockTimeout},
		{"取锁时限", r.lockTimeout(), DefaultLockTimeout},
		{"拨号时限", r.dialTimeout(), DefaultDialTimeout},
		{"取维护连接时限", r.openTimeout(), DefaultOpenTimeout},
		{"维护时限", r.maintainTimeout(), DefaultMaintainTimeout},
	} {
		if c.got != c.want {
			t.Errorf("%s留空得到 %s，期望默认值 %s", c.name, c.got, c.want)
		}
	}
	if DefaultUnlockTimeout != 2*time.Second || DefaultLockTimeout != 5*time.Second || DefaultDialTimeout != 5*time.Second ||
		DefaultOpenTimeout != 5*time.Second || DefaultMaintainTimeout != 30*time.Second || StepTimeout != 10*time.Second {
		t.Fatalf("默认时限被改动：解锁 %s 取锁 %s 拨号 %s 取维护连接 %s 维护 %s 单步事务 %s",
			DefaultUnlockTimeout, DefaultLockTimeout, DefaultDialTimeout, DefaultOpenTimeout, DefaultMaintainTimeout, StepTimeout)
	}
	explicit := &Runner{
		UnlockTimeout: time.Second, LockTimeout: 2 * time.Second, DialTimeout: 3 * time.Second,
		OpenTimeout: 4 * time.Second, MaintainTimeout: 5 * time.Second,
	}
	if explicit.unlockTimeout() != time.Second || explicit.lockTimeout() != 2*time.Second ||
		explicit.dialTimeout() != 3*time.Second || explicit.openTimeout() != 4*time.Second ||
		explicit.maintainTimeout() != 5*time.Second {
		t.Fatal("显式设置的时限没有生效")
	}
}

// 连接串式与关键字式口令都要脱敏。
func TestRedactSecrets(t *testing.T) {
	cases := []struct{ in, want string }{
		{"postgres://voyage:s3cret-pass@db:5432/voyage", "postgres://redacted@db:5432/voyage"},
		{"host=db password=s3cret-pass user=voyage", "host=db password=redacted user=voyage"},
		{"Password=S3cret;sslmode=disable", "Password=redacted;sslmode=disable"},
		{"host=db password='s3 cret' user=voyage", "host=db password=redacted user=voyage"},
		{`password="s3;cret" sslmode=disable`, "password=redacted sslmode=disable"},
		{"password=ab,cd host=db", "password=redacted host=db"},
		{"postgresql://u:p@h/db?password=XyZ&host=h", "postgresql://redacted@h/db?password=redacted&host=h"},
		{"dial error: connection refused", "dial error: connection refused"},
	}
	for _, c := range cases {
		if got := RedactSecrets(c.in); got != c.want {
			t.Errorf("RedactSecrets(%q) = %q，期望 %q", c.in, got, c.want)
		}
	}
}

// 取维护连接挂起时按时限失败，阶段记为 open，维护状态复位。
func TestMaintainOpenTimeout(t *testing.T) {
	var buf bytes.Buffer
	var phase atomic.Value
	r := &Runner{
		MarketID: "one-piece-step", OpenTimeout: 80 * time.Millisecond,
		Log: slog.New(slog.NewTextHandler(&buf, nil)),
		Open: func(ctx context.Context) (*pgx.Conn, error) {
			<-ctx.Done() // 连接建立挂起，直到时限
			return nil, ctx.Err()
		},
		OnMaintainError: func(p string, err error) { phase.Store(p) },
	}
	started := time.Now()
	done := make(chan struct{})
	go func() {
		r.maintain(context.Background())
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("取维护连接没有时限，维护任务被永久钉住")
	}
	if elapsed := time.Since(started); elapsed < 80*time.Millisecond || elapsed > time.Second {
		t.Fatalf("取维护连接 %s 后失败，期望约 80ms", elapsed.Round(time.Millisecond))
	}
	if p, _ := phase.Load().(string); p != "open" {
		t.Fatalf("失败阶段 %q，期望 open", p)
	}
	if !strings.Contains(buf.String(), "phase=open") {
		t.Fatalf("日志缺少阶段：%s", buf.String())
	}
	r.mu.Lock()
	still := r.maintaining
	r.mu.Unlock()
	if still {
		t.Fatal("失败后 maintaining 未复位")
	}
}

// 清理挂起时按一批的时限失败，阶段记为 maintain，之后还能再次维护。
func TestMaintainBatchTimeout(t *testing.T) {
	var buf bytes.Buffer
	r := &Runner{
		MarketID: "one-piece-step", MaintainTimeout: 100 * time.Millisecond,
		Log:  slog.New(slog.NewTextHandler(&buf, nil)),
		Open: func(context.Context) (*pgx.Conn, error) { return nil, nil },
	}
	r.maintainFunc = func(ctx context.Context, _ *pgx.Conn) error {
		<-ctx.Done() // 清理挂起，直到时限
		return ctx.Err()
	}
	started := time.Now()
	done := make(chan struct{})
	go func() {
		r.maintain(context.Background())
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("清理没有时限，维护任务被永久钉住")
	}
	if elapsed := time.Since(started); elapsed < 100*time.Millisecond || elapsed > time.Second {
		t.Fatalf("清理 %s 后失败，期望约 100ms", elapsed.Round(time.Millisecond))
	}
	if !strings.Contains(buf.String(), "phase=maintain") {
		t.Fatalf("日志缺少阶段：%s", buf.String())
	}
	r.mu.Lock()
	still := r.maintaining
	r.mu.Unlock()
	if still {
		t.Fatal("失败后 maintaining 未复位")
	}
	var ok atomic.Bool
	r.maintainFunc = func(context.Context, *pgx.Conn) error { return nil }
	r.OnMaintainSuccess = func() { ok.Store(true) }
	r.maintain(context.Background())
	if !ok.Load() {
		t.Fatal("时限到之后下一次维护没有成功")
	}
}

// 生成循环里的数据库错误：每次都通知；日志按原因去重——同一条原因只记一条，
// 原因变了立即再记一条，同一条原因持续超过 30 秒再提醒一次；连接串与关键字式
// 口令不落盘；退出期不告警。
func TestFailLogsByCause(t *testing.T) {
	var buf bytes.Buffer
	var noted atomic.Int32
	clock := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	r := &Runner{
		MarketID: "one-piece-step",
		Log:      slog.New(slog.NewTextHandler(&buf, nil)),
		Now:      func() time.Time { return clock },
		OnDBError: func(error) {
			noted.Add(1)
		},
	}
	ctx := context.Background()
	const stepMsg = "生成事务失败，连接已断开，稍后重连"
	const dialMsg = "重连拨号失败，稍后重试"
	stepErr := errors.New("timeout: context deadline exceeded")
	dialErr := fmt.Errorf(`dial postgres://voyage:s3cret-pass@db:5432/voyage failed: password='s3 cret' host=db`)
	lines := func() int { return strings.Count(buf.String(), "level=ERROR") }

	r.fail(ctx, stepMsg, stepErr)
	for i := 0; i < 10; i++ {
		r.fail(ctx, stepMsg, stepErr)
	}
	if got := lines(); got != 1 {
		t.Fatalf("同一条原因重复出现应只记一条，得到 %d 条：%s", got, buf.String())
	}
	// 原因变了：立即再记一条，哪怕上一条还没到 30 秒。
	r.fail(ctx, dialMsg, dialErr)
	for i := 0; i < 10; i++ {
		r.fail(ctx, dialMsg, dialErr)
	}
	if got := lines(); got != 2 {
		t.Fatalf("原因变化后应再记一条且只记一条，得到 %d 条：%s", got, buf.String())
	}
	// 同一条原因持续：30 秒内不重复，满 30 秒提醒一次。
	clock = clock.Add(29 * time.Second)
	r.fail(ctx, dialMsg, dialErr)
	if got := lines(); got != 2 {
		t.Fatalf("29 秒时不应重复告警，得到 %d 条", got)
	}
	clock = clock.Add(2 * time.Second)
	r.fail(ctx, dialMsg, dialErr)
	if got := lines(); got != 3 {
		t.Fatalf("31 秒时应提醒一次，得到 %d 条", got)
	}
	// 去重键由消息和错误原文共同组成：同一个错误换一个阶段、同一个阶段换一个错误，
	// 都算原因变了。
	r.fail(ctx, stepMsg, dialErr)
	if lines() != 4 {
		t.Fatalf("同一个错误换一个阶段应再记一条，得到 %d 条：%s", lines(), buf.String())
	}
	otherErr := errors.New("dial tcp 10.0.0.1:5432: i/o timeout")
	r.fail(ctx, dialMsg, otherErr)
	if lines() != 5 {
		t.Fatalf("同一个阶段换一个错误应再记一条，得到 %d 条：%s", lines(), buf.String())
	}
	text := buf.String()
	if strings.Contains(text, "s3cret-pass") || strings.Contains(text, "s3 cret") || !strings.Contains(text, "redacted@") {
		t.Fatalf("口令未脱敏：%s", text)
	}
	if noted.Load() != 26 {
		t.Fatalf("数据库错误通知 %d 次，期望 26 次（每次都通知）", noted.Load())
	}
	// 退出期不告警。这里必须换一个没记过的原因：原因没变的话会被去重顺带压掉，
	// 就分不清是「退出期不记」还是「同因不重复」。
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	r.fail(canceled, stepMsg, errors.New("退出期才出现的新原因"))
	if lines() != 5 {
		t.Fatalf("退出期不应告警：%s", buf.String())
	}
	// 重新取到写锁后指纹清零：同一个原因紧接着再来，立即再记一条。
	clock = clock.Add(time.Second)
	r.clearFault()
	r.fail(ctx, dialMsg, otherErr)
	if lines() != 6 {
		t.Fatalf("恢复后同一原因再现应再记一条，得到 %d 条：%s", lines(), buf.String())
	}
}
