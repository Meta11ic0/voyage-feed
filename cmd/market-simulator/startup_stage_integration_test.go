//go:build integration

package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"voyage-feed/store"
)

func startupStageFixture(t *testing.T) (context.Context, string, *pgx.Conn, serveConfig) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	t.Cleanup(cancel)
	dsn := requireTestDB(t)
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(ctx, conn); err != nil {
		t.Fatal(err)
	}
	cfg := serveConfig{DatabaseURL: dsn, MarketID: "stage-" + strings.ToLower(rand.Text()), Dataset: testDataset(), Seed: 7, Probability: 2000, MaxMove: 20, Budget: 100000000000, MigrationTimeout: 100 * time.Millisecond, PublishTimeout: 100 * time.Millisecond}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		wipeMarket(t, cleanup, conn, cfg.MarketID)
		conn.Close(cleanup)
	})
	return ctx, dsn, conn, cfg
}

func TestStartupStagesFrozenTransport(t *testing.T) {
	for _, phase := range []string{"迁移", "发布"} {
		t.Run(phase, func(t *testing.T) {
			ctx, dsn, direct, cfg := startupStageFixture(t)
			target, err := url.Parse(dsn)
			if err != nil {
				t.Fatal(err)
			}
			proxy := startFreezeProxy(t, target.Host)
			defer proxy.ln.Close()
			target.Host = proxy.ln.Addr().String()
			conn, err := pgx.Connect(ctx, target.String())
			if err != nil {
				t.Fatal(err)
			}
			defer closeStartupConnection(conn)
			pid := conn.PgConn().PID()
			proxy.freeze.Store(true)
			started := time.Now()
			err = runStartupStage(ctx, conn, phase, 100*time.Millisecond, time.Second, func(stage context.Context) error {
				if phase == "迁移" {
					return store.Migrate(stage, conn)
				}
				_, err := store.Publish(stage, conn, store.PublishConfig{MarketID: cfg.MarketID, Dataset: cfg.Dataset, Seed: cfg.Seed, TradeProbabilityBps: cfg.Probability, MaxMoveBps: cfg.MaxMove, CapBudgetCents: cfg.Budget})
				return err
			})
			if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), phase) || ctx.Err() != nil || time.Since(started) > time.Second {
				t.Fatalf("黑洞阶段未及时超时: %v %v", err, time.Since(started))
			}
			// raw关闭必须传递到代理上游，不能留着服务端会话或锁。
			deadline := time.Now().Add(time.Second)
			for {
				var alive bool
				if err := direct.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE pid=$1)", pid).Scan(&alive); err != nil {
					t.Fatal(err)
				}
				if !alive {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("黑洞后仍遗留独占会话")
				}
				time.Sleep(time.Millisecond)
			}
			if err := prepareOnce(ctx, cfg); err != nil {
				t.Fatalf("故障后新连接无法继续: %v", err)
			}
		})
	}
}

func TestStartupStageLockTimeoutsAndRetry(t *testing.T) {
	for _, phase := range []string{"迁移", "发布"} {
		t.Run(phase, func(t *testing.T) {
			ctx, _, conn, cfg := startupStageFixture(t)
			tx, err := conn.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx)
			if phase == "迁移" {
				_, err = tx.Exec(ctx, "SELECT pg_advisory_xact_lock(8787,1)")
			} else {
				_, err = tx.Exec(ctx, "LOCK TABLE market_instances IN ACCESS EXCLUSIVE MODE")
			}
			if err != nil {
				t.Fatal(err)
			}
			started := time.Now()
			err = prepareOnce(ctx, cfg)
			if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), phase) || !temporary(err) || time.Since(started) > time.Second {
				t.Fatalf("%s阶段锁超时未有界: %v %v", phase, err, time.Since(started))
			}
			if err := tx.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			if err := prepareMarket(ctx, cfg); err != nil {
				t.Fatalf("释放锁后未恢复: %v", err)
			}
		})
	}
}

// 只丢服务端COMMIT完成帧及之后响应，事务确实已提交，客户端必须超时后幂等重试。
func TestStartupPublishLostCommitResponseIsIdempotent(t *testing.T) {
	testStartupPublishTransportFailure(t, true)
}
func TestStartupPublishMidTransactionRollback(t *testing.T) {
	testStartupPublishTransportFailure(t, false)
}
func testStartupPublishTransportFailure(t *testing.T, dropCommit bool) {
	ctx, dsn, direct, cfg := startupStageFixture(t)
	target, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	backendAddr := target.Host
	committed := make(chan struct{})
	go func() {
		client, err := ln.Accept()
		if err != nil {
			return
		}
		defer client.Close()
		backend, err := net.Dial("tcp", backendAddr)
		if err != nil {
			return
		}
		defer backend.Close()
		go func() { _, _ = io.Copy(backend, client); _ = backend.Close() }()
		dropped := false
		inserts := 0
		for {
			header := make([]byte, 5)
			if _, err := io.ReadFull(backend, header); err != nil {
				return
			}
			size := int(binary.BigEndian.Uint32(header[1:])) - 4
			if size < 0 || size > 32<<20 {
				return
			}
			payload := make([]byte, size)
			if _, err := io.ReadFull(backend, payload); err != nil {
				return
			}
			if header[0] == 'C' && bytes.HasPrefix(payload, []byte("INSERT ")) {
				inserts++
			}
			// Publish依次插入market与首个instrument；第二个INSERT完成意味着已有真实部分写入。
			dropNow := dropCommit && header[0] == 'C' && bytes.Equal(payload, []byte("COMMIT\x00")) || !dropCommit && header[0] == 'C' && bytes.HasPrefix(payload, []byte("INSERT ")) && inserts == 2
			if dropNow && !dropped {
				dropped = true
				close(committed)
			}
			if dropped {
				continue
			}
			if _, err := client.Write(append(header, payload...)); err != nil {
				return
			}
		}
	}()
	target.Host = ln.Addr().String()
	query := target.Query()
	query.Set("sslmode", "disable")
	target.RawQuery = query.Encode()
	conn, err := pgx.Connect(ctx, target.String())
	if err != nil {
		t.Fatal(err)
	}
	defer closeStartupConnection(conn)
	err = runStartupStage(ctx, conn, "发布", 100*time.Millisecond, time.Second, func(stage context.Context) error {
		_, err := store.Publish(stage, conn, store.PublishConfig{MarketID: cfg.MarketID, Dataset: cfg.Dataset, Seed: cfg.Seed, TradeProbabilityBps: cfg.Probability, MaxMoveBps: cfg.MaxMove, CapBudgetCents: cfg.Budget})
		return err
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("丢失事务响应未超时: %v", err)
	}
	select {
	case <-committed:
	default:
		t.Fatal("没有实际丢弃指定事务响应")
	}
	if !dropCommit {
		deadline := time.Now().Add(time.Second)
		for {
			var alive bool
			if err := direct.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE pid=$1)", conn.PgConn().PID()).Scan(&alive); err != nil {
				t.Fatal(err)
			}
			if !alive {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("发布中途失败后会话未关闭")
			}
			time.Sleep(time.Millisecond)
		}
		for _, table := range []string{"market_instances", "instruments", "instrument_states"} {
			var count int
			if err := direct.QueryRow(ctx, "SELECT count(*) FROM "+table+" WHERE market_id=$1", cfg.MarketID).Scan(&count); err != nil || count != 0 {
				t.Fatalf("发布中途失败残留%s=%d err=%v", table, count, err)
			}
		}
		if err := prepareOnce(ctx, cfg); err != nil {
			t.Fatalf("中途回滚后新连接重试失败: %v", err)
		}
		var count int
		if err := direct.QueryRow(ctx, "SELECT count(*) FROM instruments WHERE market_id=$1", cfg.MarketID).Scan(&count); err != nil || count == 0 {
			t.Fatalf("回滚重试未完成标的发布: count=%d err=%v", count, err)
		}
		return
	}
	var original time.Time
	if err := direct.QueryRow(ctx, "SELECT clock_origin FROM market_instances WHERE market_id=$1", cfg.MarketID).Scan(&original); err != nil {
		t.Fatalf("事务并未实际提交: %v", err)
	}
	if err := prepareOnce(ctx, cfg); err != nil {
		t.Fatalf("丢失提交应答后重试不幂等: %v", err)
	}
	var count int
	var got time.Time
	if err := direct.QueryRow(ctx, "SELECT count(*),min(clock_origin) FROM market_instances WHERE market_id=$1", cfg.MarketID).Scan(&count, &got); err != nil || count != 1 || !got.Equal(original) {
		t.Fatalf("重试改变发布状态: count=%d origin=%v err=%v", count, got, err)
	}
}

func TestStartupStageParentCancellation(t *testing.T) {
	for _, phase := range []string{"迁移", "发布"} {
		t.Run(phase, func(t *testing.T) {
			ctx, dsn, conn, cfg := startupStageFixture(t)
			target, err := url.Parse(dsn)
			if err != nil {
				t.Fatal(err)
			}
			appName := "cancel-" + cfg.MarketID
			query := target.Query()
			query.Set("application_name", appName)
			target.RawQuery = query.Encode()
			cfg.DatabaseURL = target.String()
			// 此例必须由父取消结束，不允许阶段自身100ms超时代劳。
			cfg.MigrationTimeout = 5 * time.Second
			cfg.PublishTimeout = 5 * time.Second
			tx, err := conn.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx)
			if phase == "迁移" {
				_, err = tx.Exec(ctx, "SELECT pg_advisory_xact_lock(8787,1)")
			} else {
				_, err = tx.Exec(ctx, "LOCK TABLE market_instances IN ACCESS EXCLUSIVE MODE")
			}
			if err != nil {
				t.Fatal(err)
			}
			parent, cancel := context.WithCancel(ctx)
			defer cancel()
			result := make(chan error, 1)
			go func() { result <- prepareMarket(parent, cfg) }()
			for {
				if _, err := conn.Exec(ctx, "SELECT pg_stat_clear_snapshot()"); err != nil {
					t.Fatal(err)
				}
				var waiting bool
				if err := conn.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_locks l JOIN pg_stat_activity a ON a.pid=l.pid WHERE a.application_name=$1 AND NOT l.granted)`, appName).Scan(&waiting); err != nil {
					t.Fatal(err)
				}
				if waiting {
					break
				}
				select {
				case err := <-result:
					t.Fatalf("父取消前已退出: %v", err)
				case <-ctx.Done():
					t.Fatal("未进入锁等待")
				case <-time.After(time.Millisecond):
				}
			}
			start := time.Now()
			cancel()
			select {
			case err := <-result:
				if !errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || time.Since(start) > time.Second {
					t.Fatalf("父取消未优先返回: %v %v", err, time.Since(start))
				}
			case <-time.After(time.Second):
				t.Fatal("父取消阶段未及时结束")
			}
		})
	}
}

func TestStartupNormalScalePublicationBudget(t *testing.T) {
	_, _, conn, cfg := startupStageFixture(t)
	raw, err := os.ReadFile("../../data/scale.json")
	if err != nil {
		t.Fatal(err)
	}
	cfg.Dataset = raw
	cfg.MigrationTimeout = 0
	cfg.PublishTimeout = 0
	ctx, cancel := context.WithTimeout(context.Background(), startupPublishTimeout+startupDialTimeout)
	defer cancel()
	start := time.Now()
	if err := prepareOnce(ctx, cfg); err != nil {
		t.Fatalf("1500标的默认预算误拒绝正常发布: %v", err)
	}
	if elapsed := time.Since(start); elapsed >= startupPublishTimeout {
		t.Fatalf("正常发布耗时超默认发布预算: %v", elapsed)
	}
	var count int
	if err := conn.QueryRow(ctx, "SELECT count(*) FROM instruments WHERE market_id=$1", cfg.MarketID).Scan(&count); err != nil || count != 1500 {
		t.Fatalf("正常压测样本发布count=%d err=%v", count, err)
	}
	t.Logf("1500标的默认启动及发布耗时 %v", time.Since(start))
}
