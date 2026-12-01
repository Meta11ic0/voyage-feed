//go:build integration

package store

import (
	"context"
	"crypto/rand"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"voyage-feed/engine"
)

func originTestConnections(t *testing.T) (context.Context, *pgx.Conn, func() *pgx.Conn) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	url := os.Getenv("DATABASE_URL")
	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	var db string
	if err := conn.QueryRow(ctx, "SELECT current_database()").Scan(&db); err != nil || db != "voyage_test" {
		conn.Close(ctx)
		t.Fatalf("必须隔离测试库: %q %v", db, err)
	}
	schema := pgx.Identifier{"origin_test_" + rand.Text()}.Sanitize()
	if _, err := conn.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := conn.Exec(cleanup, "DROP SCHEMA "+schema+" CASCADE")
		if err != nil {
			t.Error(err)
		}
		conn.Close(cleanup)
	})
	open := func() *pgx.Conn {
		c, err := pgx.Connect(ctx, url)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.Exec(ctx, "SET search_path TO "+schema); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close(context.Background()) })
		return c
	}
	first := open()
	if err := Migrate(ctx, first); err != nil {
		t.Fatal(err)
	}
	return ctx, first, open
}
func originPublishConfig() PublishConfig {
	return PublishConfig{MarketID: "origin-test", Dataset: []byte(`{"schema_version":1,"dataset_id":"origin-test","instruments":[{"instrument_id":"one","symbol":"ONE","name":"One","role":"unknown"}]}`), Seed: 7, TradeProbabilityBps: 2000, MaxMoveBps: 20, CapBudgetCents: 100000000000}
}
func TestPublishDefaultOriginAndStrictExisting(t *testing.T) {
	ctx, conn, _ := originTestConnections(t)
	cfg := originPublishConfig()
	before := time.Now().UTC().Truncate(time.Second)
	result, err := Publish(ctx, conn, cfg)
	if err != nil || !result.Created {
		t.Fatalf("首次默认发布: %+v %v", result, err)
	}
	after := time.Now().UTC().Truncate(time.Second)
	var origin time.Time
	var date string
	if err := conn.QueryRow(ctx, "SELECT clock_origin,market_date::text FROM market_instances WHERE market_id=$1", cfg.MarketID).Scan(&origin, &date); err != nil {
		t.Fatal(err)
	}
	if origin.Before(before) || origin.After(after) || origin.Nanosecond() != 0 || date != engine.MarketDate(origin) {
		t.Fatalf("默认起点或交易日异常 %v %s", origin, date)
	}
	// 模拟后续进程跨日后重启；已有市场不得重新调用时钟。
	cfg.clockNow = func() time.Time { t.Error("已有市场不应重新采样起点"); return origin.Add(48 * time.Hour) }
	for _, model := range []string{"random-v1", "random-v2"} {
		if _, err := conn.Exec(ctx, "UPDATE market_instances SET model_version=$2 WHERE market_id=$1", cfg.MarketID, model); err != nil {
			t.Fatal(err)
		}
		if result, err := Publish(ctx, conn, cfg); err != nil || result.Created {
			t.Fatalf("默认复用%s: %+v %v", model, result, err)
		}
	}
	cfg.ClockOrigin = origin
	if _, err := Publish(ctx, conn, cfg); err != nil {
		t.Fatalf("显式相同起点: %v", err)
	}
	cfg.ClockOrigin = origin.Add(time.Second)
	if _, err := Publish(ctx, conn, cfg); !IsPermanent(err) {
		t.Fatalf("显式不同起点应永久拒绝: %v", err)
	}
	cfg.ClockOrigin = time.Time{}
	cfg.Seed++
	if _, err := Publish(ctx, conn, cfg); !IsPermanent(err) {
		t.Fatalf("默认起点不应放宽seed检查: %v", err)
	}
	cfg.Seed--
	if _, err := conn.Exec(ctx, "UPDATE market_instances SET model_version='unknown' WHERE market_id=$1", cfg.MarketID); err != nil {
		t.Fatal(err)
	}
	if _, err := Publish(ctx, conn, cfg); !IsPermanent(err) {
		t.Fatalf("未知模型应永久拒绝: %v", err)
	}
}

func TestPublishConcurrentDefaultOriginChosenUnderLock(t *testing.T) {
	ctx, first, open := originTestConnections(t)
	second, blocker := open(), open()
	tx, err := blocker.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(8787,1)"); err != nil {
		t.Fatal(err)
	}
	var samples atomic.Int32
	// 首次采样恰好北京时间跨日后的整秒；若两进程锁外各采样，会得到不同起点。
	want := time.Date(2026, 12, 2, 16, 0, 0, 456789, time.UTC)
	cfg := originPublishConfig()
	cfg.clockNow = func() time.Time { return want.Add(time.Duration(samples.Add(1)-1) * 2 * time.Second) }
	type outcome struct {
		result PublishResult
		err    error
	}
	done := make(chan outcome, 2)
	for _, conn := range []*pgx.Conn{first, second} {
		go func(c *pgx.Conn) { result, err := Publish(ctx, c, cfg); done <- outcome{result, err} }(conn)
	}
	// 两会话都实际进入咨询锁等待后，时钟仍未采样。
	for {
		var waiting int
		if err := blocker.QueryRow(ctx, `SELECT count(*) FROM pg_locks WHERE pid=ANY($1::int[]) AND locktype='advisory' AND NOT granted`, []int32{int32(first.PgConn().PID()), int32(second.PgConn().PID())}).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting == 2 {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("两个发布未进入锁等待")
		case <-time.After(time.Millisecond):
		}
	}
	if samples.Load() != 0 {
		t.Fatalf("锁前已采样%d次", samples.Load())
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	created := 0
	for i := 0; i < 2; i++ {
		select {
		case out := <-done:
			if out.err != nil {
				t.Fatal(out.err)
			}
			if out.result.Created {
				created++
			}
		case <-ctx.Done():
			t.Fatal("并发发布超时")
		}
	}
	if created != 1 || samples.Load() != 1 {
		t.Fatalf("创建=%d 时钟采样=%d", created, samples.Load())
	}
	var origin time.Time
	var date string
	if err := first.QueryRow(ctx, "SELECT clock_origin,market_date::text FROM market_instances WHERE market_id=$1", cfg.MarketID).Scan(&origin, &date); err != nil {
		t.Fatal(err)
	}
	if !origin.Equal(want.Truncate(time.Second)) || date != engine.MarketDate(origin) {
		t.Fatalf("锁内起点/日切不一致: %v %s", origin, date)
	}
}
