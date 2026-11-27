//go:build integration

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// S4.6-C 固定窗口翻页六项断言：整页边界、翻页拼接连续全集、空尾页游标不动、
// 新增成交不进入旧窗口（显式 until_seq 相对窗口判定并回显）、未来 until_seq
// 返回 400、未来 after_seq 返回空页。
func TestEventsPagingSemantics(t *testing.T) {
	dbURL := os.Getenv("DATABASE_URL")
	if databaseName(dbURL) != "voyage_test" {
		t.Fatal("DATABASE_URL must target voyage_test")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	conn, err := pgx.Connect(ctx, dbURL)
	if err != nil {
		t.Fatal(err)
	}
	wipeMarket(t, ctx, conn, "one-piece-http")
	conn.Close(ctx)
	origin := time.Date(2026, 11, 18, 0, 0, 0, 0, time.UTC)
	cfg := serveConfig{
		DatabaseURL: dbURL, HTTPAddr: "127.0.0.1:0", MarketID: "one-piece-http",
		Dataset: testDataset(), Seed: 7, Start: &origin, Interval: 2 * time.Millisecond,
		Probability: 10000, MaxMove: 20, Budget: 100000000000, Retention: 7, MaxClients: 8,
		SendBuffer: 64 * 1024,
	}
	svc, svcErr := runServe(ctx, cfg)
	if svcErr != nil {
		t.Fatal(svcErr)
	}
	defer cancel()
	waitReady(t, svc.URL)
	base := svc.URL
	svc.pause()
	waitStatus(t, base, "paused", http.StatusOK)
	// 插入 120 条已知连续事件（引擎已停，seqBase 由 FOR UPDATE 锁定）。
	firstSeq := insertBurstN(t, dbURL, 120)
	high := firstSeq + 119

	// 1 整页边界：剩余恰好等于 limit 时 has_more 必须为 false（防翻页死循环）。
	after := firstSeq - 1
	page := getBody(t, fmt.Sprintf("%s/v1/markets/one-piece-http/events?after_seq=%d&limit=120", base, after))
	if page["has_more"] != false {
		t.Fatalf("exact-page has_more=%v，期望 false", page["has_more"])
	}

	// 2 翻页拼接：沿 next_after_seq 翻完窗口，拼接结果恰为 (after, until] 连续全集。
	// 每页最多 pageLimit 条、窗口 high-after 条，正确实现恰好 maxPages 页翻完；
	// 超出即整页末尾多报了 has_more 或游标没有前进，立即失败而不是死循环。
	const pageLimit = 20
	maxPages := int(high-after+pageLimit-1) / pageLimit
	collected := []int64{}
	cursor := after
	var until int64
	for page := 1; ; page++ {
		if page > maxPages {
			t.Fatalf("翻页超过 %d 页仍未结束：已拼接 %d 条，游标 %d", maxPages, len(collected), cursor)
		}
		p := getBody(t, fmt.Sprintf("%s/v1/markets/one-piece-http/events?after_seq=%d&limit=%d", base, cursor, pageLimit))
		until, _ = parseInt64(asString(p["until_seq"]))
		items := p["items"].([]any)
		for _, raw := range items {
			item := raw.(map[string]any)
			seq, _ := parseInt64(asString(item["event_seq"]))
			collected = append(collected, seq)
		}
		if p["has_more"] != true {
			break
		}
		next := asString(p["next_after_seq"])
		cursor, _ = parseInt64(next)
	}
	if int64(len(collected)) != high-after {
		t.Fatalf("拼接 %d 条，期望 %d", len(collected), high-after)
	}
	for i, seq := range collected {
		if seq != after+int64(i)+1 {
			t.Fatalf("第 %d 条 seq=%d，期望 %d", i, seq, after+int64(i)+1)
		}
	}

	// 3 空尾页：after == until_seq 时 items 空、has_more=false、next 回退为 after。
	p := getBody(t, fmt.Sprintf("%s/v1/markets/one-piece-http/events?after_seq=%d&until_seq=%d&limit=20", base, until, until))
	if items := p["items"].([]any); len(items) != 0 {
		t.Fatalf("空尾页 items=%d", len(items))
	}
	if p["has_more"] != false || asString(p["next_after_seq"]) != fmt.Sprint(until) {
		t.Fatalf("空尾页 has_more=%v next=%v", p["has_more"], p["next_after_seq"])
	}

	// 4 新增成交不进入旧窗口：显式 until_seq 回显请求值且相对窗口判定。
	// 新一批首条必须紧接旧窗口上界，否则下面由它推出的水位就不可信。
	firstLive := insertBurstN(t, dbURL, 5)
	if firstLive != until+1 {
		t.Fatalf("新一批首条 %d，期望紧接旧窗口上界 %d", firstLive, until+1)
	}
	p2 := getBody(t, fmt.Sprintf("%s/v1/markets/one-piece-http/events?after_seq=%d&until_seq=%d&limit=5000", base, until-5, until))
	if asString(p2["until_seq"]) != fmt.Sprint(until) {
		t.Fatalf("显式 until 回显 %v，期望 %d", p2["until_seq"], until)
	}
	for _, raw := range p2["items"].([]any) {
		item := raw.(map[string]any)
		seq, _ := parseInt64(asString(item["event_seq"]))
		if seq > until {
			t.Fatalf("新增事件 %d 泄入旧窗口（until=%d）", seq, until)
		}
	}

	// 水位取法与上面一致：引擎已停、期间没有别的提交，由新一批首条与条数推出。
	watermark := firstLive + 4

	// 5 未来 until_seq：晚于已提交水位的显式上界返回 400 bad_cursor（DESIGN §12），
	// 不静默截到水位；等于水位的合法上界已由第 3 步覆盖。
	code, body := getWithStatus(t, fmt.Sprintf("%s/v1/markets/one-piece-http/events?after_seq=%d&until_seq=%d", base, until, watermark+1))
	errItem, _ := body["error"].(map[string]any)
	if code != http.StatusBadRequest || asString(errItem["code"]) != "bad_cursor" {
		t.Fatalf("未来 until_seq 应答 %d %v，期望 400 bad_cursor", code, body)
	}

	// 6 未来 after_seq：晚于已提交水位的游标返回 200 空页（WebSocket 的同一情况
	// 才是 400），游标不动，默认上界回当前水位。
	ahead := watermark + 1
	code, body = getWithStatus(t, fmt.Sprintf("%s/v1/markets/one-piece-http/events?after_seq=%d", base, ahead))
	items, _ := body["items"].([]any)
	if code != http.StatusOK || body["error"] != nil || len(items) != 0 {
		t.Fatalf("未来 after_seq 应答 %d、items %d 条，期望 200 空页：%v", code, len(items), body)
	}
	if body["has_more"] != false || asString(body["until_seq"]) != fmt.Sprint(watermark) || asString(body["next_after_seq"]) != fmt.Sprint(ahead) {
		t.Fatalf("未来 after_seq 空页 has_more=%v until=%v next=%v，期望 false %d %d", body["has_more"], body["until_seq"], body["next_after_seq"], watermark, ahead)
	}
}

// getWithStatus 请求 url 并返回状态码与解析后的 JSON 对象，供同时断言状态码和
// 响应体的用例使用；getBody 只接受 200，拿不到错误码。
func getWithStatus(t *testing.T, url string) (int, map[string]any) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	dec := json.NewDecoder(resp.Body)
	dec.UseNumber()
	var body map[string]any
	if err := dec.Decode(&body); err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, body
}

// insertBurstN 向 one-piece-http 追加 n 条连续成交并推进水位（复刻 insertBurst，参数化条数）。
func insertBurstN(t *testing.T, dbURL string, n int) int64 {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	// 与引擎写步同锁串行：先 FOR UPDATE 市场行，杜绝与在途步的序号竞态。
	var seqBase int64
	if err := tx.QueryRow(ctx, `SELECT last_event_seq FROM market_instances WHERE market_id = 'one-piece-http' FOR UPDATE`).Scan(&seqBase); err != nil {
		t.Fatal(err)
	}
	sql := fmt.Sprintf(`
		INSERT INTO market_events (
			market_id, event_seq, logical_tick, event_time, generated_at, market_date, type,
			instrument_id, price_cents, quantity, turnover_cents
		)
		SELECT m.market_id, $1::bigint + g, m.logical_tick, m.clock_origin, m.clock_origin, m.market_date,
		       'trade', 'codex:chr:1', 1000, 100, 100000
		FROM market_instances m
		CROSS JOIN generate_series(1, %d) AS g
		WHERE m.market_id = 'one-piece-http'`, n)
	if _, err := tx.Exec(ctx, sql, seqBase); err != nil {
		t.Fatal(err)
	}
	// 水位定点设为「基线 + 批大小」，与插入的序号区间严格对应，不留缺口。
	if _, err := tx.Exec(ctx, `UPDATE market_instances SET last_event_seq = $1::bigint WHERE market_id = 'one-piece-http'`, seqBase+int64(n)); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return seqBase + 1
}

func parseInt64(s string) (int64, error) {
	return strconv.ParseInt(s, 10, 64)
}
