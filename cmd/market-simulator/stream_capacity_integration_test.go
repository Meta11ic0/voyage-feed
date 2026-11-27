//go:build integration

package main

import (
	"context"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/jackc/pgx/v5"

	"voyage-feed/store"
)

// S4.6-C 连接数上限：并发建连时成功数恰为上限，其余返回现有 503；
// 升级失败的请求（非 WebSocket 握手）与客户端断开（用例用 CloseNow 直接断开，
// 不走关闭握手）都释放名额。
func TestStreamCapacityAndRelease(t *testing.T) {
	dbURL := os.Getenv("DATABASE_URL")
	if databaseName(dbURL) != "voyage_test" {
		t.Fatal("DATABASE_URL must target voyage_test")
	}
	const market = "one-piece-capacity"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	conn, err := pgx.Connect(ctx, dbURL)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(ctx, conn); err != nil {
		t.Fatal(err)
	}
	wipeMarket(t, ctx, conn, market)
	conn.Close(ctx)
	origin := time.Date(2026, 11, 18, 0, 0, 0, 0, time.UTC)
	cfg := serveConfig{
		DatabaseURL: dbURL, HTTPAddr: "127.0.0.1:0", MarketID: market,
		Dataset: testDataset(), Seed: 7, Start: &origin, Interval: 2 * time.Millisecond,
		Probability: 10000, MaxMove: 20, Budget: 100000000000, Retention: 7, MaxClients: 2,
	}
	svc, err := runServe(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	waitReady(t, svc.URL)
	streamPath := func() string {
		asOf := asString(getBody(t, svc.URL+"/v1/markets/"+market+"/snapshot")["as_of_seq"])
		return "/v1/stream?market_id=" + market + "&after_seq=" + asOf
	}
	dial := func() (*websocket.Conn, error) {
		dctx, dcancel := context.WithTimeout(ctx, 5*time.Second)
		defer dcancel()
		c, _, err := websocket.Dial(dctx, strings.Replace(svc.URL, "http", "ws", 1)+streamPath(), nil)
		return c, err
	}

	// 升级失败释放名额：普通 GET 不是 WebSocket 握手，Prepare 已占位但升级必然失败。
	for i := 0; i < 3; i++ {
		if code := statusCode(t, svc.URL+streamPath()); code < 400 || code == http.StatusServiceUnavailable {
			t.Fatalf("非握手请求应答 %d，期望握手失败类状态码且不是 503", code)
		}
	}

	// 并发超限：10 路同时建连，上限 2，其余必须是 503。
	type outcome struct {
		conn *websocket.Conn
		err  error
	}
	results := make(chan outcome, 10)
	start := make(chan struct{})
	for i := 0; i < 10; i++ {
		go func() {
			<-start
			c, err := dial()
			results <- outcome{conn: c, err: err}
		}()
	}
	close(start)
	var held []*websocket.Conn
	for i := 0; i < 10; i++ {
		out := <-results
		if out.err == nil {
			held = append(held, out.conn)
			continue
		}
		// 库的拨号错误以文案带出握手状态码；只认状态码 503，不依赖其余措辞。
		if !strings.Contains(out.err.Error(), "101 but got 503") {
			t.Fatalf("超限建连应得到 503，得到 %v", out.err)
		}
	}
	if len(held) != 2 {
		t.Fatalf("同时在线 %d，期望恰为上限 2（失败用例是否泄漏名额见上）", len(held))
	}
	for _, c := range held {
		c.CloseNow()
	}

	// 断开后名额归还：在时限内必须能再次订阅。
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		c, err := dial()
		if err == nil {
			c.CloseNow()
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("连接断开后名额没有归还")
}
