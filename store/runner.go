package store

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

// dsnUserinfo 匹配 scheme://user:password@，日志里换成 scheme://redacted@。
var dsnUserinfo = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)[^/\s:@]+:[^@\s/]+@`)

// keywordPassword 匹配关键字式口令 password=…（不分大小写），日志里只留键名。
// 不带引号时到空白、分号或 & 为止（libpq 的值里逗号是合法字符）；带单引号或
// 双引号时整段匹配。pgx 自己的报错已不含口令，这里是第二道防线。
var keywordPassword = regexp.MustCompile(`(?i)(password=)(?:'[^']*'|"[^"]*"|[^\s;&]+)`)

// 各路径的默认时限。Runner 的同名字段为零时取这里的值。改动 StepTimeout 须连同
// cmd/market-simulator 的停机预算一起看：停机时要等在途的这一步走完。
const (
	DefaultUnlockTimeout   = 2 * time.Second
	DefaultLockTimeout     = 5 * time.Second
	DefaultDialTimeout     = 5 * time.Second
	DefaultOpenTimeout     = 5 * time.Second
	DefaultMaintainTimeout = 30 * time.Second
)

// StepTimeout 是单个逻辑步事务的时限。它不从停机信号派生：停机时在途的
// 这一步仍可在这个时限内提交或回滚。
const StepTimeout = 10 * time.Second

// ErrMarketLocked 表示写锁已被别的会话持有：可能是另一个进程，也可能是本进程
// 上一条尚未被数据库回收的连接。
var ErrMarketLocked = errors.New("同市场已经启动")

type Runner struct {
	// RetentionTrace仅供独立实验；默认nil保持原路径。
	RetentionTrace  *RetentionTrace
	maintainTrigger int64
	MarketID        string
	Interval        time.Duration
	RetentionDays   int
	Hooks           Hooks
	Notify          chan struct{}
	Open            func(context.Context) (*pgx.Conn, error)
	Dial            func(context.Context) (*pgx.Conn, error)
	// 时限字段为零时取对应的 Default… 值；测试用短时限验证各路径确有时限。
	UnlockTimeout     time.Duration
	LockTimeout       time.Duration
	DialTimeout       time.Duration
	OpenTimeout       time.Duration
	MaintainTimeout   time.Duration
	OnLock            func()
	OnStop            func()
	OnDBError         func(error)
	OnCommit          func(StepResult, time.Duration)
	OnMaintainError   func(phase string, err error)
	OnMaintainSuccess func()
	Log               *slog.Logger
	Now               func() time.Time
	Sleep             func(context.Context, time.Duration)
	// maintainFunc 仅测试替换清理。生产为空，逐批清理过期逐笔。
	maintainFunc func(context.Context, *pgx.Conn) error
	mu           sync.Mutex
	maintaining  bool
	maintainDone chan struct{}
	// lastFault、lastFaultAt 是最近一条故障日志的指纹与时间，用于日志去重。
	lastFault   string
	lastFaultAt time.Time
}

// faultLogInterval 是同一原因的故障持续期间，两条错误日志之间的最小间隔。
const faultLogInterval = 30 * time.Second

func (r *Runner) Run(ctx context.Context, conn *pgx.Conn) error {
	if r.Now == nil {
		r.Now = time.Now
	}
	if r.Sleep == nil {
		r.Sleep = sleepCtx
	}
	if r.Notify == nil {
		r.Notify = make(chan struct{}, 1)
	}
	if r.RetentionDays <= 0 {
		r.RetentionDays = 7
	}
	defer r.waitMaintain()
	key, err := r.lock(ctx, conn)
	if err != nil {
		// 取锁查询挂到时限时驱动已把连接标记为关闭：立即断开，调用方随后的
		// Close 不必再等驱动的取消流程。锁冲突时连接完好，这里不做任何事。
		dropNow(conn)
		return err
	}
	held := conn
	if r.OnLock != nil {
		r.OnLock()
	}
	defer func() {
		if held != nil {
			r.release(held, key)
			r.closeHeld(held)
			held = nil
		}
		if r.OnStop != nil {
			r.OnStop()
		}
	}()
	backoff := 250 * time.Millisecond
	// failing 为真表示正处于一段故障中，用来在重新取到写锁时记一条恢复日志。
	failing := false
	for {
		if ctx.Err() != nil {
			return nil
		}
		if held == nil {
			if r.Dial == nil {
				return fmt.Errorf("数据库连接已关闭")
			}
			next, dialErr := r.dial(ctx)
			if dialErr != nil {
				r.fail(ctx, "重连拨号失败，稍后重试", dialErr)
				failing = true
				r.Sleep(ctx, backoff)
				backoff = nextBackoff(backoff)
				continue
			}
			var lockErr error
			key, lockErr = r.lock(ctx, next)
			if lockErr != nil {
				next.Close(context.Background())
				// 取锁查询可能已在服务端生效而应答未归：立即断开，不留旧会话占锁。
				dropNow(next)
				if errors.Is(lockErr, ErrMarketLocked) {
					return lockErr
				}
				r.fail(ctx, "重连后取锁失败，稍后重试", lockErr)
				failing = true
				r.Sleep(ctx, backoff)
				backoff = nextBackoff(backoff)
				continue
			}
			held = next
			if failing {
				failing = false
				r.clearFault()
				r.logger().Info("生成器已重新取得写锁，从持久水位接续", "market_id", r.MarketID)
			}
			if r.OnLock != nil {
				r.OnLock()
			}
		}
		started := r.Now()
		stepCtx, cancel := context.WithTimeout(context.Background(), StepTimeout)
		result, err := CommitNext(stepCtx, held, r.MarketID, r.Hooks)
		cancel()
		if err != nil {
			if errors.Is(err, ErrStoppedAfterCommit) {
				return err
			}
			if r.Dial != nil {
				r.release(held, key)
				r.closeHeld(held)
				held = nil
				r.fail(ctx, "生成事务失败，连接已断开，稍后重连", err)
				failing = true
			}
			if ctx.Err() != nil {
				return nil
			}
			r.Sleep(ctx, backoff)
			backoff = nextBackoff(backoff)
			continue
		}
		backoff = 250 * time.Millisecond
		select {
		case r.Notify <- struct{}{}:
		default:
		}
		if r.OnCommit != nil {
			r.OnCommit(result, r.Now().Sub(started))
		}
		if engineMaintain(result.Tick) && r.Open != nil {
			r.startMaintain(ctx, result.Tick)
		}
		wait := r.Interval - r.Now().Sub(started)
		if wait > 0 {
			r.Sleep(ctx, wait)
		}
	}
}

// release 收尾一条持锁连接。连接已被驱动关闭（通常是事务超时取消）时显式
// 解锁必然失败，直接断开并说明写锁随连接断开释放；连接仍可用时尽力显式
// 解锁，到时限即放弃并断开。写锁是会话级的，随连接断开释放。
func (r *Runner) release(conn *pgx.Conn, key int64) {
	if conn == nil {
		return
	}
	if conn.PgConn().IsClosed() {
		dropNow(conn)
		r.logger().Warn("持锁连接已被数据库驱动关闭，写锁随连接断开释放", "market_id", r.MarketID)
		return
	}
	// 解锁是尽力而为：半开连接不能把停机或重连路径无限挂起。
	unlockCtx, cancel := context.WithTimeout(context.Background(), r.unlockTimeout())
	defer cancel()
	var released bool
	err := conn.QueryRow(unlockCtx, `SELECT pg_advisory_unlock($1)`, key).Scan(&released)
	switch {
	case err == nil && released:
	case conn.PgConn().IsClosed():
		dropNow(conn)
		r.logger().Warn("解锁未完成，连接已被数据库驱动关闭，写锁随连接断开释放", "market_id", r.MarketID)
	default:
		if conn.PgConn().IsClosed() {
			dropNow(conn)
		} else {
			// 连接仍可用：显式关闭，日志说「已断开」就要真的断开，写锁随会话结束释放。
			r.closeHeld(conn)
		}
		r.logger().Error("释放写锁失败，已断开连接", "market_id", r.MarketID, "err", unlockDetail(err))
	}
}

// closeHeld 关闭一条持锁连接，最多等 2 秒：停机与重连路径不能被半开连接拖住。
func (r *Runner) closeHeld(conn *pgx.Conn) {
	ctx, cancel := context.WithTimeout(context.Background(), DefaultUnlockTimeout)
	defer cancel()
	_ = conn.Close(ctx)
}

// dropNow 在 pgx 已把连接标记为关闭（异步关闭进行中）时立即断开底层连接。
// pgx 的异步关闭会先尝试取消请求，最长 15 秒后才关闭 socket，期间服务端
// 会话及其持有的写锁可能仍在。直接断开让服务端回滚未提交事务并释放写锁。
// 它只保证断开立即发出：断开传不到数据库时不起作用，那时写锁要等数据库
// 回收该会话才释放。
func dropNow(conn *pgx.Conn) {
	if conn != nil && conn.PgConn().IsClosed() {
		_ = conn.PgConn().Conn().Close()
	}
}

func unlockDetail(err error) string {
	if err == nil {
		return "数据库返回未持有该写锁"
	}
	text := RedactSecrets(err.Error())
	lower := strings.ToLower(text)
	if strings.Contains(text, "://") || strings.Contains(lower, "password=") || strings.Contains(lower, "postgres://") {
		return "数据库错误已省略连接信息"
	}
	return text
}

func (r *Runner) noteDB(err error) {
	if r.OnDBError != nil && err != nil {
		r.OnDBError(err)
	}
}

// fail 每次都通知数据库错误；日志按原因去重：同一段故障里原因不变时只在首次与
// 之后每 30 秒各记一条，原因变了立即再记一条。退出期不记。
func (r *Runner) fail(ctx context.Context, msg string, err error) {
	r.noteDB(err)
	if err == nil || ctx.Err() != nil {
		return
	}
	text := msg + "：" + RedactSecrets(err.Error())
	now := r.Now
	if now == nil {
		now = time.Now
	}
	at := now()
	r.mu.Lock()
	same := r.lastFault == text
	due := at.Sub(r.lastFaultAt) >= faultLogInterval
	if same && !due {
		r.mu.Unlock()
		return
	}
	r.lastFault, r.lastFaultAt = text, at
	r.mu.Unlock()
	r.logger().Error(msg, "market_id", r.MarketID, "err", RedactSecrets(err.Error()))
}

// clearFault 在重新取到写锁后调用：新一段故障从零开始计日志，同一个原因再现时立即再记。
func (r *Runner) clearFault() {
	r.mu.Lock()
	r.lastFault = ""
	r.mu.Unlock()
}

func (r *Runner) logger() *slog.Logger {
	if r.Log != nil {
		return r.Log
	}
	return slog.Default()
}

// lock 取本市场的写锁。整条链路限时：pg_try_advisory_lock 不阻塞，
// 风险在前面的行读挂起。
func (r *Runner) lock(ctx context.Context, conn *pgx.Conn) (int64, error) {
	lockCtx, cancel := context.WithTimeout(ctx, r.lockTimeout())
	defer cancel()
	var key int64
	if err := conn.QueryRow(lockCtx, `SELECT writer_lock_key FROM market_instances WHERE market_id = $1`, r.MarketID).Scan(&key); err != nil {
		return 0, err
	}
	var locked bool
	if err := conn.QueryRow(lockCtx, `SELECT pg_try_advisory_lock($1)`, key).Scan(&locked); err != nil {
		return 0, err
	}
	if !locked {
		return 0, ErrMarketLocked
	}
	return key, nil
}

// dial 限时重连：半开或被吞的连接不能把恢复路径无限挂起。
func (r *Runner) dial(ctx context.Context) (*pgx.Conn, error) {
	dialCtx, cancel := context.WithTimeout(ctx, r.dialTimeout())
	defer cancel()
	return r.Dial(dialCtx)
}

func (r *Runner) unlockTimeout() time.Duration {
	return orDefault(r.UnlockTimeout, DefaultUnlockTimeout)
}

func (r *Runner) lockTimeout() time.Duration {
	return orDefault(r.LockTimeout, DefaultLockTimeout)
}

func (r *Runner) dialTimeout() time.Duration {
	return orDefault(r.DialTimeout, DefaultDialTimeout)
}

func (r *Runner) openTimeout() time.Duration {
	return orDefault(r.OpenTimeout, DefaultOpenTimeout)
}

func (r *Runner) maintainTimeout() time.Duration {
	return orDefault(r.MaintainTimeout, DefaultMaintainTimeout)
}

func orDefault(value, fallback time.Duration) time.Duration {
	if value > 0 {
		return value
	}
	return fallback
}

func nextBackoff(current time.Duration) time.Duration {
	if current < 5*time.Second {
		current *= 2
	}
	if current > 5*time.Second {
		return 5 * time.Second
	}
	return current
}

func engineMaintain(tick int64) bool {
	return tick > 0 && tick%60 == 0
}

func (r *Runner) startMaintain(ctx context.Context, trigger ...int64) {
	r.mu.Lock()
	if r.maintaining {
		r.mu.Unlock()
		return
	}
	r.maintaining = true
	if r.RetentionTrace != nil && len(trigger) > 0 {
		r.maintainTrigger = trigger[0]
	}
	r.maintainDone = make(chan struct{})
	r.mu.Unlock()
	go r.maintain(ctx)
}

func (r *Runner) maintain(ctx context.Context) {
	defer func() {
		r.mu.Lock()
		r.maintaining = false
		done := r.maintainDone
		r.mu.Unlock()
		if done != nil {
			close(done)
		}
	}()
	var round *retentionRound
	var outcome error
	phase := "open"
	if r.RetentionTrace != nil {
		round = r.RetentionTrace.newRound(r.MarketID, r.maintainTrigger)
		defer func() { round.end(phase, outcome) }()
	}
	openCtx, openCancel := context.WithTimeout(ctx, r.openTimeout())
	conn, err := r.Open(openCtx)
	openCancel()
	if err != nil {
		outcome = err
		r.noteMaintain(ctx, "open", err)
		return
	}
	if conn != nil {
		defer conn.Close(context.Background())
	}
	phase = "maintain"
	if fn := r.maintainFunc; fn != nil {
		// 测试替身：整次调用受一批清理的时限约束。
		callCtx, cancel := context.WithTimeout(ctx, r.maintainTimeout())
		defer cancel()
		err = fn(callCtx, conn)
	} else {
		err = maintain(ctx, conn, r.MarketID, r.RetentionDays, r.maintainTimeout(), round)
	}
	outcome = err
	if err != nil {
		dropNow(conn)
		r.noteMaintain(ctx, "maintain", err)
		return
	}
	if r.OnMaintainSuccess != nil {
		r.OnMaintainSuccess()
	}
}

// waitMaintain 让 Run 在返回前等在途清理结束，使 OnMaintainError 能在进程退出前落盘。
// 停机方另有 10 秒硬上限，这里不再套第二段超时。
func (r *Runner) waitMaintain() {
	r.mu.Lock()
	running := r.maintaining
	done := r.maintainDone
	r.mu.Unlock()
	if !running || done == nil {
		return
	}
	<-done
}

func (r *Runner) noteMaintain(ctx context.Context, phase string, err error) {
	if err == nil || ctx.Err() != nil {
		return
	}
	safe := errors.New(RedactSecrets(err.Error()))
	r.logger().Error("保留期维护失败", "market_id", r.MarketID, "phase", phase, "err", safe.Error())
	if r.OnMaintainError != nil {
		r.OnMaintainError(phase, safe)
	}
}

// RedactSecrets 把连接串里的用户口令段替换为 redacted@，关键字式口令只留键名，
// 供各包落日志前调用。
func RedactSecrets(text string) string {
	text = dsnUserinfo.ReplaceAllString(text, "${1}redacted@")
	return keywordPassword.ReplaceAllString(text, "${1}redacted")
}

func sleepCtx(ctx context.Context, d time.Duration) {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}
