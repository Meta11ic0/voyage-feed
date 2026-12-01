package main

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"voyage-feed/store"
)

// 等待已开始的回调结束后才检查结果，禁止成功返回和关闭旧连接交错到下一阶段。
func runStartupStage(parent context.Context, conn *pgx.Conn, name string, limit, fallback time.Duration, operation func(context.Context) error) error {
	if limit <= 0 {
		limit = fallback
	}
	raw := conn.PgConn().Conn()
	return runStartupOperation(parent, name, limit, func() { _ = raw.Close() }, operation)
}
func runStartupOperation(parent context.Context, name string, limit time.Duration, abort func(), operation func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(parent, limit)
	defer cancel()
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() { defer close(done); abort() })
	err := operation(ctx)
	if !stop() {
		<-done
	}
	if parent.Err() != nil {
		if err != nil {
			return fmt.Errorf("启动%s阶段：%w；操作错误：%s", name, parent.Err(), store.RedactSecrets(err.Error()))
		}
		return fmt.Errorf("启动%s阶段：%w", name, parent.Err())
	}
	if ctx.Err() != nil {
		if err != nil {
			return fmt.Errorf("启动%s阶段：%w；操作错误：%s", name, ctx.Err(), store.RedactSecrets(err.Error()))
		}
		return fmt.Errorf("启动%s阶段：%w", name, ctx.Err())
	}
	if err != nil {
		return fmt.Errorf("启动%s阶段：%w", name, err)
	}
	return nil
}

func closeStartupConnection(conn *pgx.Conn) {
	raw := conn.PgConn().Conn()
	ctx, cancel := context.WithTimeout(context.Background(), startupCloseTimeout)
	defer cancel()
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() { defer close(done); _ = raw.Close() })
	_ = conn.Close(ctx)
	if !stop() {
		<-done
	}
}
