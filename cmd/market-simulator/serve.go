package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"voyage-feed/httpapi"
	"voyage-feed/store"
	"voyage-feed/stream"
)

type serveConfig struct {
	DatabaseURL        string
	HTTPAddr           string
	MarketID           string
	DatasetPath        string
	Dataset            []byte
	Seed               uint64
	Start              *time.Time
	Interval           time.Duration
	Probability        int
	MaxMove            int
	Budget             int64
	Retention          int
	MaxClients         int
	SendBuffer         int
	MigrationTimeout   time.Duration
	PublishTimeout     time.Duration
	RetentionTracePath string
}

var marketIDPattern = regexp.MustCompile(`^[a-z0-9-]{1,48}$`)

func serveCommand(args []string, stderr io.Writer) int {
	if len(args) != 0 {
		fmt.Fprintln(stderr, "serve 不接受参数。")
		return 2
	}
	cfg, err := configFromEnv()
	if err != nil {
		fmt.Fprintln(stderr, err.Error())
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	svc, err := runServe(ctx, cfg)
	if err != nil {
		if ctx.Err() != nil {
			return 0
		}
		fmt.Fprintln(stderr, store.RedactSecrets(err.Error()))
		return 1
	}
	<-ctx.Done()
	<-svc.done
	return 0
}

// 停机预算：等在途事务、等 HTTP 收尾、等连接池关闭，合计 13 秒，须小于三份
// compose 的 stop_grace_period（15 秒）。改动任何一项都要连着看那个宽限。
const (
	genStopWait             = 10 * time.Second
	httpShutdownTimeout     = 2 * time.Second
	poolCloseTimeout        = 1 * time.Second
	readHeaderTimeout       = 5 * time.Second
	startupDialTimeout      = 5 * time.Second
	startupMigrationTimeout = 30 * time.Second
	startupPublishTimeout   = 30 * time.Second
	startupCloseTimeout     = 2 * time.Second
)

// genExitAction 把生成器的返回错误映射为进程处置：0 表示正常收尾无需动作，
// 1 表示退出交容器重启（锁冲突与其余意外错误均退出，后者附脱敏详情）。
func genExitAction(runErr error) (int, string) {
	if runErr == nil {
		return 0, ""
	}
	if errors.Is(runErr, store.ErrMarketLocked) {
		// 两种成因都提示：另一个进程在写同一市场，或本进程上一条连接
		// 尚未被数据库回收（断开没有传到数据库）。
		return 1, runErr.Error() + "：另一个进程正在写同一市场，或本进程上一条连接尚未被数据库回收"
	}
	return 1, fmt.Sprintf("生成器意外退出，交容器重启：%s", store.RedactSecrets(runErr.Error()))
}

type service struct {
	URL    string
	done   chan struct{}
	pause  func()
	resume func() error
}

func configFromEnv() (serveConfig, error) {
	cfg := serveConfig{
		DatabaseURL: os.Getenv("DATABASE_URL"),
		HTTPAddr:    getenv("HTTP_ADDR", ":8787"),
		MarketID:    getenv("MARKET_ID", "one-piece-dev"),
		DatasetPath: getenv("DATASET_PATH", "/app/data/dev.json"),
		Interval:    time.Second,
		Probability: 200,
		MaxMove:     20,
		Budget:      100000000000,
		Retention:   7,
		MaxClients:  64,
	}
	if cfg.DatabaseURL == "" {
		return cfg, fmt.Errorf("serve 需要环境变量 DATABASE_URL。")
	}
	if !marketIDPattern.MatchString(cfg.MarketID) {
		return cfg, fmt.Errorf("环境变量 MARKET_ID 无效。")
	}
	var err error
	if cfg.Seed, err = parseUintEnv("MARKET_SEED", "7"); err != nil {
		return cfg, err
	}
	intervalMS, err := parseIntEnv("TICK_INTERVAL_MS", "1000", 10, 60000)
	if err != nil {
		return cfg, err
	}
	cfg.Interval = time.Duration(intervalMS) * time.Millisecond
	if cfg.Probability, err = parseIntEnv("TRADE_PROBABILITY_BPS", "200", 1, 10000); err != nil {
		return cfg, err
	}
	if cfg.MaxMove, err = parseIntEnv("MAX_MOVE_BPS", "20", 1, 1000); err != nil {
		return cfg, err
	}
	budget, err := parseUintEnv("INITIAL_CAP_BUDGET_CENTS", "100000000000")
	if err != nil || budget < 1 || budget > 10000000000000 {
		return cfg, fmt.Errorf("环境变量 INITIAL_CAP_BUDGET_CENTS 无效。")
	}
	cfg.Budget = int64(budget)
	if cfg.Retention, err = parseIntEnv("EVENT_RETENTION_DAYS", "7", 1, 30); err != nil {
		return cfg, err
	}
	if cfg.MaxClients, err = parseIntEnv("MAX_STREAM_CLIENTS", "64", 1, 512); err != nil {
		return cfg, err
	}
	cfg.RetentionTracePath = os.Getenv("VF_R10_RETENTION_TRACE_PATH")
	if cfg.RetentionTracePath != "" && !filepath.IsAbs(cfg.RetentionTracePath) {
		return cfg, fmt.Errorf("环境变量 VF_R10_RETENTION_TRACE_PATH 必须是绝对路径。")
	}
	if raw := os.Getenv("MARKET_START_TIME"); raw != "" {
		parsed, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			return cfg, fmt.Errorf("环境变量 MARKET_START_TIME 无效。")
		}
		value := parsed.UTC().Truncate(time.Second)
		cfg.Start = &value
	}
	return cfg, nil
}

func getenv(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

func parseIntEnv(key, fallback string, min, max int) (int, error) {
	raw := getenv(key, fallback)
	value, err := strconv.Atoi(raw)
	if err != nil || value < min || value > max {
		return 0, fmt.Errorf("环境变量 %s 无效。", key)
	}
	return value, nil
}

func parseUintEnv(key, fallback string) (uint64, error) {
	raw := getenv(key, fallback)
	value, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("环境变量 %s 无效。", key)
	}
	return value, nil
}

func runServe(ctx context.Context, cfg serveConfig) (*service, error) {
	if err := prepareMarket(ctx, cfg); err != nil {
		return nil, err
	}
	pool, err := pgxpool.New(ctx, cfg.DatabaseURL)
	if err != nil {
		return nil, err
	}
	hub := stream.NewHub()
	api := &httpapi.Server{
		MarketID: cfg.MarketID, Interval: cfg.Interval, Pool: pool, Hub: hub,
		Log: slog.Default(),
	}
	hub.MaxClients = cfg.MaxClients
	hub.Fetch = api.Fetch
	hub.Watermark = api.Watermark
	hub.PrepareSnapshot = api.PrepareSnapshot
	hub.OnDBError = api.NoteDBError
	hub.OnSlow = api.NoteDisconnect
	if err := hub.Validate(); err != nil {
		pool.Close()
		return nil, err
	}
	listener, err := net.Listen("tcp", cfg.HTTPAddr)
	if err != nil {
		pool.Close()
		return nil, err
	}
	if cfg.SendBuffer > 0 {
		listener = bufListener{Listener: listener, size: cfg.SendBuffer}
	}
	var retentionTrace *store.RetentionTrace
	if cfg.RetentionTracePath != "" {
		retentionTrace, err = store.NewRetentionTrace(cfg.RetentionTracePath)
		if err != nil {
			_ = listener.Close()
			closePoolWithin(pool, poolCloseTimeout)
			return nil, err
		}
	}
	srv := newHTTPServer(api)
	type generation struct {
		cancel context.CancelFunc
		done   chan struct{}
	}
	var genMu sync.Mutex
	var current *generation
	startGen := func() error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		genMu.Lock()
		defer genMu.Unlock()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if current != nil {
			return nil
		}
		conn, err := connectAtStartup(ctx, cfg.DatabaseURL)
		if err != nil {
			api.NoteDBError()
			return err
		}
		gctx, cancel := context.WithCancel(ctx)
		handle := &generation{cancel: cancel, done: make(chan struct{})}
		runner := &store.Runner{
			MarketID: cfg.MarketID, Interval: cfg.Interval, RetentionDays: cfg.Retention, Notify: hub.Notify,
			Log: slog.Default(), RetentionTrace: retentionTrace,
			Dial: func(dialCtx context.Context) (*pgx.Conn, error) {
				return pgx.Connect(dialCtx, cfg.DatabaseURL)
			},
			Open: func(openCtx context.Context) (*pgx.Conn, error) {
				return pgx.Connect(openCtx, cfg.DatabaseURL)
			},
			OnLock: func() { api.SetLocked(true) },
			OnStop: func() { api.SetLocked(false) },
			OnDBError: func(error) {
				api.NoteDBError()
				api.SetLocked(false)
			},
			OnMaintainSuccess: api.NoteMaintainSuccess,
			OnCommit: func(result store.StepResult, elapsed time.Duration) {
				api.Observe(result.LastSeq, result.Tick, elapsed)
			},
		}
		current = handle
		go func() {
			runErr := runner.Run(gctx, conn)
			// 初始抢锁失败时连接还没放进 held，这里关掉这次尝试。
			// 重连失败时 Run 已关掉 next 和仍打开的旧连接，再关一次原连接没有效果。
			conn.Close(context.Background())
			genMu.Lock()
			if current == handle {
				current = nil
			}
			genMu.Unlock()
			close(handle.done)
			if gctx.Err() != nil {
				return
			}
			if action, msg := genExitAction(runErr); action > 0 {
				// 锁冲突立即退出；其他意外错误同样退出交容器重启，
				// 不留 HTTP 可答而生成器缺失的僵尸窗口。
				fmt.Fprintln(os.Stderr, msg)
				os.Exit(action)
			}
		}()
		return nil
	}
	if err := startGen(); err != nil {
		if retentionTrace != nil {
			drain, cancel := context.WithTimeout(context.Background(), httpShutdownTimeout)
			_ = retentionTrace.Seal(drain, false)
			cancel()
		}
		_ = listener.Close()
		closePoolWithin(pool, poolCloseTimeout)
		return nil, err
	}
	go srv.Serve(listener)
	go hub.Run(ctx)
	done := make(chan struct{})
	go func() {
		<-ctx.Done()
		api.SetShuttingDown(true)
		genMu.Lock()
		handle := current
		genMu.Unlock()
		producersStopped := true
		if handle != nil {
			handle.cancel()
			timer := time.NewTimer(genStopWait)
			select {
			case <-handle.done:
				timer.Stop()
			case <-timer.C:
				producersStopped = false
			}
		}
		shut, cancel := context.WithTimeout(context.Background(), httpShutdownTimeout)
		if retentionTrace == nil {
			_ = srv.Shutdown(shut)
		} else {
			drainDone := make(chan struct{})
			go func() {
				defer close(drainDone)
				if err := retentionTrace.Seal(shut, producersStopped); err != nil {
					slog.Default().Warn("清理诊断无效，须核对外部落盘状态", "run_id", retentionTrace.RunID())
				} else {
					slog.Default().Info("清理诊断写入完成", "run_id", retentionTrace.RunID())
				}
			}()
			_ = srv.Shutdown(shut)
			select {
			case <-drainDone:
			case <-shut.Done():
			}
		}
		cancel()
		closePoolWithin(pool, poolCloseTimeout)
		close(done)
	}()
	return &service{
		URL:  "http://" + listener.Addr().String(),
		done: done,
		pause: func() {
			genMu.Lock()
			handle := current
			genMu.Unlock()
			if handle != nil {
				handle.cancel()
			}
		},
		resume: func() error {
			deadline := time.Now().Add(5 * time.Second)
			for time.Now().Before(deadline) {
				genMu.Lock()
				idle := current == nil
				genMu.Unlock()
				if idle && !api.Locked() {
					return startGen()
				}
				time.Sleep(10 * time.Millisecond)
			}
			return fmt.Errorf("生成器没有停下来")
		},
	}, nil
}

type bufListener struct {
	net.Listener
	size int
}

func (b bufListener) Accept() (net.Conn, error) {
	conn, err := b.Listener.Accept()
	if err != nil {
		return nil, err
	}
	if tcp, ok := conn.(*net.TCPConn); ok {
		_ = tcp.SetWriteBuffer(b.size)
	}
	return conn, nil
}

// prepareRetryLogInterval 是准备市场期间两条「数据库尚未就绪」日志之间的最小间隔。
const prepareRetryLogInterval = 30 * time.Second

func prepareMarket(ctx context.Context, cfg serveConfig) error {
	if _, err := pgx.ParseConfig(cfg.DatabaseURL); err != nil {
		return fmt.Errorf("环境变量 DATABASE_URL 格式无效。")
	}
	backoff := 250 * time.Millisecond
	var lastLog time.Time
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		err := prepareOnce(ctx, cfg)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !temporary(err) {
			return err
		}
		// 走到这里的只剩「数据库暂时连不上」：等是正常的，但等久了不能一声不吭。
		// 首次失败记一条，之后每 30 秒提醒一次。
		if lastLog.IsZero() || time.Since(lastLog) >= prepareRetryLogInterval {
			slog.Default().Warn("数据库尚未就绪，准备市场失败，稍后重试", "market_id", cfg.MarketID, "err", store.RedactSecrets(err.Error()))
			lastLog = time.Now()
		}
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		if backoff < 5*time.Second {
			backoff *= 2
		}
	}
}

func connectAtStartup(ctx context.Context, databaseURL string) (*pgx.Conn, error) {
	dialCtx, cancel := context.WithTimeout(ctx, startupDialTimeout)
	defer cancel()
	return pgx.Connect(dialCtx, databaseURL)
}

func prepareOnce(ctx context.Context, cfg serveConfig) error {
	conn, err := connectAtStartup(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer closeStartupConnection(conn)
	if err := runStartupStage(ctx, conn, "迁移", cfg.MigrationTimeout, startupMigrationTimeout, func(stage context.Context) error { return store.Migrate(stage, conn) }); err != nil {
		return err
	}
	var origin time.Time
	if cfg.Start != nil {
		origin = *cfg.Start
	}
	raw := cfg.Dataset
	if raw == nil {
		raw, err = os.ReadFile(cfg.DatasetPath)
		if err != nil {
			return store.Permanent(fmt.Errorf("数据集文件 %s 无法读取。", cfg.DatasetPath))
		}
	}
	return runStartupStage(ctx, conn, "发布", cfg.PublishTimeout, startupPublishTimeout, func(stage context.Context) error {
		_, err := store.Publish(stage, conn, store.PublishConfig{
			MarketID: cfg.MarketID, Dataset: raw, Seed: cfg.Seed, TradeProbabilityBps: cfg.Probability,
			MaxMoveBps: cfg.MaxMove, CapBudgetCents: cfg.Budget, ClockOrigin: origin,
		})
		return err
	})
}

// newHTTPServer 构造 HTTP 服务。请求头限时：残缺或慢速的请求头不能长期占住连接。
func newHTTPServer(api *httpapi.Server) *http.Server {
	return &http.Server{Handler: api.Handler(), ReadHeaderTimeout: readHeaderTimeout}
}

// closePoolWithin 关闭连接池，最多等 limit。数据库停顿期间有查询在途时，借出的
// 连接要等驱动取消请求收尾（最长约 15 秒）才归还，不能让它拖过容器停止宽限；
// 到时限后在途连接随进程退出一并断开。
func closePoolWithin(pool *pgxpool.Pool, limit time.Duration) {
	closeWithin(limit, pool.Close)
}

func closeWithin(limit time.Duration, shutdown func()) {
	closed := make(chan struct{})
	go func() {
		shutdown()
		close(closed)
	}()
	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case <-closed:
	case <-timer.C:
	}
}

// temporary 判断准备市场时的错误是否该重试。重试也不会成功的有三类：本程序自己
// 判定的配置或数据问题（以 store.Permanent 标记，未知模型版本的哨兵同属此类）、
// 数据库的明确拒绝（口令错误、库不存在、约束冲突、权限不足）、文案里带旧标记词的；
// 其余按「数据库暂时连不上」重试。
func temporary(err error) bool {
	if err == nil {
		return false
	}
	if store.IsPermanent(err) || errors.Is(err, store.ErrUnsupportedModel) || store.Rejected(err) {
		return false
	}
	text := err.Error()
	if strings.Contains(text, "不一致") || strings.Contains(text, "冲突") || strings.Contains(text, "无效") || strings.Contains(text, "无法读取") || strings.Contains(text, "没有标的") {
		return false
	}
	return true
}
