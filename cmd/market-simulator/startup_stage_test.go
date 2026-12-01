package main

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"voyage-feed/store"
)

func TestStartupStageDefaults(t *testing.T) {
	if startupMigrationTimeout != 30*time.Second || startupPublishTimeout != 30*time.Second || startupCloseTimeout != 2*time.Second || startupDialTimeout != 5*time.Second {
		t.Fatal("启动默认时限改变")
	}
}
func TestStartupStageWaitsForAbortCallback(t *testing.T) {
	parent, cancel := context.WithCancel(context.Background())
	defer cancel()
	entered, allow := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- runStartupOperation(parent, "发布", time.Second, func() { close(entered); <-allow }, func(ctx context.Context) error { <-ctx.Done(); return nil })
	}()
	cancel()
	<-entered
	select {
	case err := <-done:
		t.Fatalf("关闭回调未结束却已返回: %v", err)
	default:
	}
	close(allow)
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "发布") {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("未在关闭回调后返回")
	}
}
func TestStartupStageSuccessfulCompletionStopsAbort(t *testing.T) {
	var aborts atomic.Int32
	parent, cancel := context.WithCancel(context.Background())
	if err := runStartupOperation(parent, "迁移", time.Second, func() { aborts.Add(1) }, func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
	}
	cancel()
	if aborts.Load() != 0 {
		t.Fatal("成功阶段留下关闭回调")
	}
}
func TestStartupStageTimeoutAndPermanentIdentity(t *testing.T) {
	err := runStartupOperation(context.Background(), "迁移", 10*time.Millisecond, func() {}, func(ctx context.Context) error { <-ctx.Done(); return nil })
	if !errors.Is(err, context.DeadlineExceeded) || !temporary(err) {
		t.Fatalf("阶段超时未保留重试身份: %v", err)
	}
	sentinel := errors.New("invalid configuration")
	err = runStartupOperation(context.Background(), "发布", time.Second, func() { t.Error("未到期应停止关闭回调") }, func(context.Context) error { return store.Permanent(sentinel) })
	if !errors.Is(err, sentinel) || !store.IsPermanent(err) || temporary(err) {
		t.Fatalf("永久错误身份丢失: %v", err)
	}
}

func TestStartupStageCancellationKeepsRedactedOperationError(t *testing.T) {
	parent, cancel := context.WithCancel(context.Background())
	cancel()
	err := runStartupOperation(parent, "迁移", time.Second, func() {}, func(context.Context) error { return errors.New("database rejected password=stage-secret-value") })
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "database rejected") || strings.Contains(err.Error(), "stage-secret-value") {
		t.Fatalf("取消错误丢失诊断或泄漏口令: %v", err)
	}
}
