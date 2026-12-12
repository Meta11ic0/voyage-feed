//go:build integration

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func TestRetentionTraceServiceShutdown(t *testing.T) {
	db := requireTestDB(t)
	const market = "one-piece-trace-serve"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	conn, err := pgx.Connect(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	wipeMarket(t, ctx, conn, market)
	conn.Close(ctx)
	path := filepath.Join(t.TempDir(), "trace.jsonl")
	cfg := serveConfig{DatabaseURL: db, HTTPAddr: "127.0.0.1:0", MarketID: market, Dataset: testDataset(), Seed: 7,
		Interval: 2 * time.Millisecond, Probability: 10000, MaxMove: 20, Budget: 100000000000, Retention: 7, MaxClients: 8, RetentionTracePath: path}
	svc, err := runServe(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	waitDBTick(t, db, market, 125)
	start := time.Now()
	cancel()
	waitDone(t, svc.done, 3*time.Second, "诊断启用停机")
	if time.Since(start) > 3*time.Second {
		t.Fatal("trace extended clean shutdown")
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	var last map[string]any
	count := 0
	for scanner.Scan() {
		if err = json.Unmarshal(scanner.Bytes(), &last); err != nil {
			t.Fatal(err)
		}
		count++
	}
	if err = scanner.Err(); err != nil {
		t.Fatal(err)
	}
	if count < 5 || last["type"] != "footer" || last["valid"] != true {
		t.Fatalf("incomplete trace %+v", last)
	}
	if !advisoryFree(t, db, market) {
		t.Fatal("writer lock retained after shutdown")
	}
}
