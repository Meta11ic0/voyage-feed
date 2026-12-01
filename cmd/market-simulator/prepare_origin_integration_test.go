//go:build integration

package main

import (
	"context"
	"crypto/rand"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"voyage-feed/store"
)

// 运行层默认不传起点，后续启动读取持久起点；显式冲突仍立即永久失败。
func TestPrepareMarketDefaultOriginPersists(t *testing.T) {
	dbURL := requireTestDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	market := "origin-" + strings.ToLower(rand.Text())
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		wipeMarket(t, cleanup, conn, market)
	}()
	cfg := serveConfig{DatabaseURL: dbURL, MarketID: market, Dataset: testDataset(), Seed: 7, Probability: 2000, MaxMove: 20, Budget: 100000000000}
	if err := prepareOnce(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	var original time.Time
	if err := conn.QueryRow(ctx, "SELECT clock_origin FROM market_instances WHERE market_id=$1", market).Scan(&original); err != nil {
		t.Fatal(err)
	}
	if err := prepareOnce(ctx, cfg); err != nil {
		t.Fatalf("未显式配置起点的再次启动失败: %v", err)
	}
	var got time.Time
	if err := conn.QueryRow(ctx, "SELECT clock_origin FROM market_instances WHERE market_id=$1", market).Scan(&got); err != nil || !got.Equal(original) {
		t.Fatalf("持久起点改变: %v %v", got, err)
	}
	cfg.Start = &original
	if err := prepareOnce(ctx, cfg); err != nil {
		t.Fatalf("显式相同起点: %v", err)
	}
	conflict := original.Add(time.Second)
	cfg.Start = &conflict
	if err := prepareOnce(ctx, cfg); !store.IsPermanent(err) {
		t.Fatalf("显式起点冲突未永久拒绝: %v", err)
	}
}
