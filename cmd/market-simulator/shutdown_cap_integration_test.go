//go:build integration

package main

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// S4.6 停机上界（三）的对照：清理挂在数据库里时停机。保留期清理的删除被第三方
// 行锁挡住，清理事务因此持有市场行锁，生成器的下一步也跟着挡住。此时停机信号的
// 取消请求能即时送到数据库：清理立刻结束、被挡的一步随即提交，停机不必等上限。
// 取消请求送不到数据库的停顿情形见挂起用例里的事务在途停机。
func TestShutdownUnblockedWhenMaintainStuck(t *testing.T) {
	dbURL := requireTestDB(t)
	const market = "one-piece-stop-maintain"
	cancel, svc := startManaged(t, dbURL, market)
	defer cancel()
	waitDBTick(t, dbURL, market, 3)

	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	// 放几条早已过保留期的逐笔：序号取负，不与真实序号冲突，也不会被任何游标读到。
	// 保留期按模拟时钟算（起点加逻辑步），所以时间要取模拟起点之前，而不是墙钟。
	var instrument string
	if err := conn.QueryRow(ctx, `SELECT instrument_id FROM instruments WHERE market_id = $1 ORDER BY instrument_id LIMIT 1`, market).Scan(&instrument); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `
		INSERT INTO market_events (market_id, event_seq, logical_tick, event_time, generated_at, market_date, type, instrument_id, price_cents, quantity, turnover_cents)
		SELECT m.market_id, -g, 0, m.clock_origin - interval '10 days' - g * interval '1 second', now(),
		       (m.clock_origin - interval '10 days')::date, 'trade', $2, 100, 100, 10000
		FROM market_instances m, generate_series(1, 5) g
		WHERE m.market_id = $1`, market, instrument); err != nil {
		t.Fatal(err)
	}
	// 第三方事务锁住其中一行，清理的删除会挡在这里。
	hold, err := pgx.Connect(ctx, dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Close(ctx)
	htx, err := hold.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer htx.Rollback(ctx)
	if _, err := htx.Exec(ctx, `SELECT event_seq FROM market_events WHERE market_id = $1 AND event_seq = -5 FOR UPDATE`, market); err != nil {
		t.Fatal(err)
	}
	// 等到清理真的被挡住：库内有一个会话在等锁，正在执行删除过期逐笔的语句。
	deadline := time.Now().Add(5 * time.Second)
	for {
		var waiting int
		if err := conn.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE '%DELETE FROM market_events%'`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("清理没有去删过期的逐笔，或者没有被行锁挡住")
		}
		time.Sleep(50 * time.Millisecond)
	}

	started := time.Now()
	cancel()
	waitDone(t, svc.done, 3*time.Second, "清理被挡住时停机")
	if elapsed := time.Since(started); elapsed > 3*time.Second {
		t.Fatalf("停机耗时 %s：取消请求能送达时不应等停机上限", elapsed.Round(time.Millisecond))
	}
	if !advisoryFree(t, dbURL, market) {
		t.Fatal("停机后写锁应已释放")
	}
}
