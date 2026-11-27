//go:build integration

package store

// S4.6-B 各路径时限的判别用例（集成）：取锁、解锁、重连拨号、维护各有上限；
// 连接已被驱动关闭时直接断开并如实说明；停顿后重新取得写锁并继续推进。

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// hangProxy 是测试内的双向转发代理：freeze 置位后两个方向的数据只缓存不转发，
// 解冻后按序补发；任一侧关闭即关闭另一侧，使连接的建立与断开不受冻结影响，
// 只模拟「请求发出后迟迟没有响应」。
type hangProxy struct {
	ln     net.Listener
	freeze atomic.Bool
}

func startHangProxy(t *testing.T, target string) *hangProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &hangProxy{ln: ln}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			up, err := net.Dial("tcp", target)
			if err != nil {
				c.Close()
				continue
			}
			go relay(c, up, &p.freeze)
			go relay(up, c, &p.freeze)
		}
	}()
	return p
}

// relay 把 src 读到的数据写到 dst；冻结期间只缓存不转发。
func relay(dst, src net.Conn, freeze *atomic.Bool) {
	defer src.Close()
	defer dst.Close()
	var pending []byte
	buf := make([]byte, 32*1024)
	for {
		if len(pending) > 0 && !freeze.Load() {
			if _, err := dst.Write(pending); err != nil {
				return
			}
			pending = nil
		}
		if freeze.Load() {
			// 设短读超时，以便周期性检查是否解冻。
			_ = src.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
		} else {
			_ = src.SetReadDeadline(time.Time{})
		}
		n, err := src.Read(buf)
		pending = append(pending, buf[:n]...)
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				continue
			}
			return
		}
	}
}

// proxyTestDB 起一个挂起代理，返回测试库地址和经代理的连接串。
func proxyTestDB(t *testing.T) (direct, proxied string, proxy *hangProxy) {
	t.Helper()
	direct = os.Getenv("DATABASE_URL")
	if !strings.Contains(direct, "/voyage_test") {
		t.Fatal("DATABASE_URL must target voyage_test")
	}
	target, err := url.Parse(direct)
	if err != nil {
		t.Fatal(err)
	}
	proxy = startHangProxy(t, target.Host)
	t.Cleanup(func() { proxy.ln.Close() })
	proxied = "postgres://" + target.User.String() + "@" + proxy.ln.Addr().String() + target.Path + "?sslmode=disable"
	return direct, proxied, proxy
}

// 取锁链路限时：行读挂起时按取锁时限返回错误，不留无限等待；留空取默认 5 秒。
// 时限到后底层连接立即断开，调用方随后的 Close 不被驱动的取消流程拖住。
func TestRunnerLockTimeoutBound(t *testing.T) {
	_, proxied, proxy := proxyTestDB(t)
	for _, tc := range []struct {
		name     string
		timeout  time.Duration
		min, max time.Duration
	}{
		{"短时限", 300 * time.Millisecond, 250 * time.Millisecond, 2 * time.Second},
		{"默认 5 秒", 0, 4500 * time.Millisecond, 9 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			proxy.freeze.Store(false)
			conn, err := pgx.Connect(ctx, proxied)
			if err != nil {
				t.Fatal(err)
			}
			proxy.freeze.Store(true) // 此刻起应答不再转发
			runner := &Runner{MarketID: "one-piece-lock-timeout", LockTimeout: tc.timeout}
			pid := conn.PgConn().PID()
			started := time.Now()
			err = runner.Run(ctx, conn)
			elapsed := time.Since(started)
			if err == nil || errors.Is(err, ErrMarketLocked) {
				t.Fatalf("挂起的取锁应超时返回错误，得到 %v", err)
			}
			if elapsed < tc.min || elapsed > tc.max {
				t.Fatalf("取锁 %s 后返回，期望 %s–%s", elapsed.Round(time.Millisecond), tc.min, tc.max)
			}
			// 旧会话必须随之结束。驱动在超时时已把连接标记为关闭，单看 Close 返回得
			// 快说明不了问题：取消请求送不到数据库时，不立即断开的话会话要多留约 15 秒。
			waitSessionGone(t, ctx, pid, 3*time.Second)
		})
	}
}

// 解锁收尾：连接已被驱动关闭时直接断开并说明写锁随连接断开释放，不再记
// 「释放写锁失败」；连接可用时正常解锁、不留日志；解锁挂起时按时限放弃
// 并断开，写锁随连接释放。
func TestRunnerReleaseClosesStalledConn(t *testing.T) {
	ctx := context.Background()
	conn := openTestDB(t, ctx)
	defer conn.Close(ctx)
	origin := time.Date(2026, 11, 18, 0, 0, 0, 0, time.UTC)
	const market = "one-piece-release"
	resetMarket(t, ctx, conn, market, 7, 10000, origin)
	var key int64
	if err := conn.QueryRow(ctx, `SELECT writer_lock_key FROM market_instances WHERE market_id = $1`, market).Scan(&key); err != nil {
		t.Fatal(err)
	}
	lockFree := func() bool {
		var locked bool
		if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, key).Scan(&locked); err != nil {
			t.Fatal(err)
		}
		if locked {
			if _, err := conn.Exec(ctx, `SELECT pg_advisory_unlock($1)`, key); err != nil {
				t.Fatal(err)
			}
		}
		return locked
	}
	// hold 用一条独立连接占住本市场的写锁。
	hold := func(t *testing.T, dsn string) *pgx.Conn {
		t.Helper()
		held, err := pgx.Connect(ctx, dsn)
		if err != nil {
			t.Fatal(err)
		}
		var locked bool
		if err := held.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, key).Scan(&locked); err != nil || !locked {
			t.Fatalf("占住写锁失败：%v", err)
		}
		return held
	}
	waitLockFree := func(t *testing.T) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for !lockFree() {
			if time.Now().After(deadline) {
				t.Fatal("连接断开 3 秒后写锁仍未释放")
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	newRunner := func(timeout time.Duration) (*Runner, *bytes.Buffer) {
		var buf bytes.Buffer
		return &Runner{MarketID: market, UnlockTimeout: timeout, Log: slog.New(slog.NewTextHandler(&buf, nil))}, &buf
	}

	// release 调用 release 并要求它在 5 秒内返回：解锁时限回归时用例直接失败，
	// 而不是挂到整个测试的超时。
	release := func(t *testing.T, r *Runner, conn *pgx.Conn, key int64) time.Duration {
		t.Helper()
		done := make(chan struct{})
		go func() {
			r.release(conn, key)
			close(done)
		}()
		started := time.Now()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("release 在 5 秒内没有返回")
		}
		return time.Since(started)
	}

	t.Run("连接已被驱动关闭", func(t *testing.T) {
		held := hold(t, os.Getenv("DATABASE_URL"))
		held.Close(ctx)
		r, buf := newRunner(0)
		if elapsed := release(t, r, held, key); elapsed > time.Second {
			t.Fatalf("已关闭的连接上解锁耗时 %s", elapsed.Round(time.Millisecond))
		}
		text := buf.String()
		if !strings.Contains(text, "写锁随连接断开释放") || strings.Contains(text, "释放写锁失败") {
			t.Fatalf("日志应说明写锁随连接断开释放，不应记解锁失败：%s", text)
		}
	})
	t.Run("连接可用", func(t *testing.T) {
		held := hold(t, os.Getenv("DATABASE_URL"))
		defer held.Close(ctx)
		r, buf := newRunner(0)
		release(t, r, held, key)
		if buf.Len() != 0 {
			t.Fatalf("正常解锁不应留日志：%s", buf.String())
		}
		if !lockFree() {
			t.Fatal("正常解锁后写锁应释放")
		}
	})
	t.Run("连接可用但未持有该锁", func(t *testing.T) {
		held := hold(t, os.Getenv("DATABASE_URL"))
		r, buf := newRunner(0)
		if elapsed := release(t, r, held, key+1); elapsed > time.Second { // 本会话没持有这把锁：数据库返回未持有
			t.Fatalf("未持有时解锁耗时 %s", elapsed.Round(time.Millisecond))
		}
		if !held.PgConn().IsClosed() {
			t.Fatal("解锁失败后连接应已断开")
		}
		text := buf.String()
		if !strings.Contains(text, "释放写锁失败，已断开连接") || !strings.Contains(text, "未持有该写锁") {
			t.Fatalf("日志应说明解锁失败、已断开连接及原因：%s", text)
		}
		waitLockFree(t)
	})
	_, proxied, proxy := proxyTestDB(t)
	for _, tc := range []struct {
		name     string
		timeout  time.Duration
		min, max time.Duration
	}{
		{"解锁挂起·短时限", 300 * time.Millisecond, 250 * time.Millisecond, 2 * time.Second},
		{"解锁挂起·默认 2 秒", 0, 1500 * time.Millisecond, 4 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proxy.freeze.Store(false)
			held := hold(t, proxied)
			if lockFree() {
				t.Fatal("经代理占住的写锁应处于持有状态")
			}
			proxy.freeze.Store(true)
			r, buf := newRunner(tc.timeout)
			elapsed := release(t, r, held, key)
			if elapsed < tc.min || elapsed > tc.max {
				t.Fatalf("解锁 %s 后放弃，期望 %s–%s", elapsed.Round(time.Millisecond), tc.min, tc.max)
			}
			text := buf.String()
			if strings.Contains(text, "释放写锁失败") || !strings.Contains(text, "写锁随连接断开释放") {
				t.Fatalf("解锁挂起应说明写锁随连接断开释放，不应记解锁失败：%s", text)
			}
			if !held.PgConn().IsClosed() {
				t.Fatal("解锁放弃后连接应已断开")
			}
			waitLockFree(t)
		})
	}
}

// 重连拨号限时与停顿恢复：事务失败断开后，拨号挂起时按拨号时限放弃并退避，
// 同一段故障只记一条错误日志；拨号恢复后重新取到写锁、记一条恢复日志并从
// 持久水位继续推进；退出后写锁释放。留空的拨号时限为默认 5 秒。
func TestRunnerDialTimeoutAndRecover(t *testing.T) {
	ctx := context.Background()
	conn := openTestDB(t, ctx)
	defer conn.Close(ctx)
	origin := time.Date(2026, 11, 18, 0, 0, 0, 0, time.UTC)
	const market = "one-piece-redial"
	for _, tc := range []struct {
		name    string
		timeout time.Duration
		hang    int
	}{
		{"短时限挂起两次后恢复", 400 * time.Millisecond, 2},
		{"默认 5 秒挂起一次后恢复", 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetMarket(t, ctx, conn, market, 7, 10000, origin)
			var key int64
			if err := conn.QueryRow(ctx, `SELECT writer_lock_key FROM market_instances WHERE market_id = $1`, market).Scan(&key); err != nil {
				t.Fatal(err)
			}
			writer, err := pgx.Connect(ctx, os.Getenv("DATABASE_URL"))
			if err != nil {
				t.Fatal(err)
			}
			runCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			var mu sync.Mutex
			var windows []time.Duration // 每次拨号拿到的剩余时限
			var dials int
			var reacquired *pgx.Conn // 重连后取到的那条连接
			var logs bytes.Buffer
			runner := &Runner{
				MarketID: market, Interval: 0, DialTimeout: tc.timeout,
				Log: slog.New(slog.NewTextHandler(&logs, nil)),
				Dial: func(dialCtx context.Context) (*pgx.Conn, error) {
					deadline, ok := dialCtx.Deadline()
					if !ok {
						return nil, errors.New("拨号没有时限")
					}
					mu.Lock()
					dials++
					n := dials
					windows = append(windows, time.Until(deadline))
					mu.Unlock()
					if n <= tc.hang {
						<-dialCtx.Done() // 拨号挂起，直到时限
						return nil, dialCtx.Err()
					}
					next, err := pgx.Connect(dialCtx, os.Getenv("DATABASE_URL"))
					mu.Lock()
					reacquired = next
					mu.Unlock()
					return next, err
				},
				Sleep: func(context.Context, time.Duration) {},
			}
			done := make(chan error, 1)
			go func() { done <- runner.Run(runCtx, writer) }()
			waitTick(t, ctx, conn, market, 3)
			// 终止写连接的后端：下一步事务失败，进入重连。
			if _, err := conn.Exec(ctx, `SELECT pg_terminate_backend($1)`, writer.PgConn().PID()); err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(20 * time.Second)
			for {
				var tick int64
				if err := conn.QueryRow(ctx, `SELECT logical_tick FROM market_instances WHERE market_id = $1`, market).Scan(&tick); err != nil {
					t.Fatal(err)
				}
				if tick >= 12 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("恢复后步号停在 %d，没有继续推进", tick)
				}
				time.Sleep(10 * time.Millisecond)
			}
			cancel()
			if err := <-done; err != nil {
				t.Fatalf("Run 返回 %v", err)
			}
			mu.Lock()
			gotDials, gotWindows := dials, append([]time.Duration(nil), windows...)
			mu.Unlock()
			if gotDials != tc.hang+1 {
				t.Fatalf("拨号 %d 次，期望 %d", gotDials, tc.hang+1)
			}
			want := tc.timeout
			if want == 0 {
				want = DefaultDialTimeout
			}
			for i, window := range gotWindows[:tc.hang] {
				if window > want || window < want-50*time.Millisecond {
					t.Fatalf("第 %d 次拨号拿到的时限 %s，期望约 %s", i+1, window.Round(time.Millisecond), want)
				}
			}
			text := logs.String()
			for _, c := range []struct {
				frag  string
				count int
			}{
				{"生成事务失败，连接已断开", 1},
				// 事务超时与拨号时限是两个不同的原因，各记一条；同一原因的重复不再记。
				{"重连拨号失败", 1},
				{"写锁随连接断开释放", 1},
				{"生成器已重新取得写锁", 1},
			} {
				if strings.Count(text, c.frag) != c.count {
					t.Errorf("日志里「%s」出现 %d 次，期望 %d 次。日志：\n%s", c.frag, strings.Count(text, c.frag), c.count, text)
				}
			}
			var locked bool
			if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, key).Scan(&locked); err != nil || !locked {
				t.Fatalf("Run 返回后写锁应已释放：%v", err)
			}
			if _, err := conn.Exec(ctx, `SELECT pg_advisory_unlock($1)`, key); err != nil {
				t.Fatal(err)
			}
			// 退出时关闭自己持有的连接：重连后取到的那条不能留着。
			mu.Lock()
			left := reacquired
			mu.Unlock()
			if left == nil {
				t.Fatal("没有拿到重连后的连接可核对")
			}
			// 旧会话必须结束：此刻它不能还在。
			waitSessionGone(t, ctx, left.PgConn().PID(), 3*time.Second)
		})
	}
}

// 维护时限：一批清理被第三方持有的行锁挡住时按维护时限失败（留空为 30 秒），
// 阶段记为 maintain，维护状态复位；超时的连接被断开，库内不再有等行锁的会话；
// 行锁释放后下一次维护成功。
func TestRunnerMaintainTimeout(t *testing.T) {
	for _, tc := range []struct {
		name     string
		timeout  time.Duration
		min, max time.Duration
	}{
		{"短时限", 300 * time.Millisecond, 250 * time.Millisecond, 3 * time.Second},
		{"默认 30 秒", 0, 30 * time.Second, 33 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			conn := openTestDB(t, ctx)
			defer conn.Close(ctx)
			origin := time.Date(2026, 11, 18, 0, 0, 0, 0, time.UTC)
			const market = "one-piece-maintain-timeout"
			resetMarket(t, ctx, conn, market, 7, 10000, origin)

			// 第三方事务持有市场行锁，清理的第一条查询会挡在这里。
			hold, err := pgx.Connect(ctx, os.Getenv("DATABASE_URL"))
			if err != nil {
				t.Fatal(err)
			}
			defer hold.Close(ctx)
			htx, err := hold.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer htx.Rollback(ctx)
			if _, err := htx.Exec(ctx, `SELECT market_id FROM market_instances WHERE market_id = $1 FOR UPDATE`, market); err != nil {
				t.Fatal(err)
			}

			var buf bytes.Buffer
			var phase atomic.Value
			r := &Runner{
				MarketID: market, RetentionDays: 7, MaintainTimeout: tc.timeout,
				Log:  slog.New(slog.NewTextHandler(&buf, nil)),
				Open: func(c context.Context) (*pgx.Conn, error) { return pgx.Connect(c, os.Getenv("DATABASE_URL")) },
				OnMaintainError: func(p string, err error) {
					phase.Store(p)
				},
			}
			started := time.Now()
			r.startMaintain(ctx)
			r.mu.Lock()
			done := r.maintainDone
			r.mu.Unlock()
			select {
			case <-done:
			case <-time.After(40 * time.Second):
				t.Fatal("维护 40 秒内没有结束")
			}
			elapsed := time.Since(started)
			if elapsed < tc.min || elapsed > tc.max {
				t.Fatalf("维护 %s 后失败，期望 %s–%s", elapsed.Round(time.Millisecond), tc.min, tc.max)
			}
			if p, _ := phase.Load().(string); p != "maintain" {
				t.Fatalf("失败阶段 %v，期望 maintain", phase.Load())
			}
			if !strings.Contains(buf.String(), "phase=maintain") {
				t.Fatalf("日志缺少阶段：%s", buf.String())
			}
			r.mu.Lock()
			still := r.maintaining
			r.mu.Unlock()
			if still {
				t.Fatal("失败后 maintaining 未复位")
			}
			// 超时的连接已断开：等行锁的会话随之消失。
			deadline := time.Now().Add(3 * time.Second)
			for {
				var waiting int
				if err := conn.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&waiting); err != nil {
					t.Fatal(err)
				}
				if waiting == 0 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("维护超时 3 秒后仍有 %d 个会话在等行锁", waiting)
				}
				time.Sleep(50 * time.Millisecond)
			}
			// 行锁释放后下一次维护成功。
			if err := htx.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			ok := make(chan struct{}, 1)
			r.OnMaintainSuccess = func() { ok <- struct{}{} }
			r.startMaintain(ctx)
			select {
			case <-ok:
			case <-time.After(5 * time.Second):
				t.Fatal("行锁释放后 5 秒内没有维护成功")
			}
		})
	}
}

// waitSessionGone 等数据库里的一个会话结束；超过 limit 仍在即失败。
func waitSessionGone(t *testing.T, ctx context.Context, pid uint32, limit time.Duration) {
	t.Helper()
	admin, err := pgx.Connect(ctx, os.Getenv("DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(ctx)
	deadline := time.Now().Add(limit)
	for {
		var alive int
		if err := admin.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE pid = $1`, pid).Scan(&alive); err != nil {
			t.Fatal(err)
		}
		if alive == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("会话 %d 在 %s 后仍在数据库里", pid, limit)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// 重连时写锁已被别的会话持有：Run 返回 ErrMarketLocked（调用方据此退出），不再重试，
// 水位停在失去连接的位置。
func TestRunnerRelockConflictReturnsLocked(t *testing.T) {
	ctx := context.Background()
	admin := openTestDB(t, ctx)
	defer admin.Close(ctx)
	origin := time.Date(2026, 11, 18, 0, 0, 0, 0, time.UTC)
	const market = "one-piece-relock-conflict"
	resetMarket(t, ctx, admin, market, 7, 10000, origin)
	var key int64
	if err := admin.QueryRow(ctx, `SELECT writer_lock_key FROM market_instances WHERE market_id = $1`, market).Scan(&key); err != nil {
		t.Fatal(err)
	}
	writer, err := pgx.Connect(ctx, os.Getenv("DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	other, err := pgx.Connect(ctx, os.Getenv("DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close(ctx)
	r := &Runner{
		MarketID: market, Interval: 0, LockTimeout: time.Second,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Dial: func(dialCtx context.Context) (*pgx.Conn, error) {
			return pgx.Connect(dialCtx, os.Getenv("DATABASE_URL"))
		},
		Sleep: func(context.Context, time.Duration) {},
	}
	done := make(chan error, 1)
	go func() { done <- r.Run(ctx, writer) }()
	waitTick(t, ctx, admin, market, 3)
	// 第三方会话接管写锁：先终止生成器的后端，紧接着阻塞等锁——旧会话一结束就由
	// 本会话持有。生成器重连前至少退避 250 毫秒，抢不过这条紧挨着的语句。
	if _, err := other.Exec(ctx, `SELECT pg_terminate_backend(pid) FROM pg_locks WHERE locktype = 'advisory' AND objsubid = 1 AND granted AND ((classid::bigint << 32) | objid::bigint) = $1`, key); err != nil {
		t.Fatal(err)
	}
	if _, err := other.Exec(ctx, `SET statement_timeout = '5s'`); err != nil {
		t.Fatal(err)
	}
	if _, err := other.Exec(ctx, `SELECT pg_advisory_lock($1)`, key); err != nil {
		t.Fatal(err)
	}
	defer other.Exec(context.Background(), `SELECT pg_advisory_unlock($1)`, key)
	select {
	case err := <-done:
		if !errors.Is(err, ErrMarketLocked) {
			t.Fatalf("重连撞锁应以 ErrMarketLocked 返回，得到 %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("重连撞锁后 Run 没有返回")
	}
	var tick, seq int64
	if err := admin.QueryRow(ctx, `SELECT logical_tick, last_event_seq FROM market_instances WHERE market_id = $1`, market).Scan(&tick, &seq); err != nil {
		t.Fatal(err)
	}
	time.Sleep(400 * time.Millisecond)
	assertTick(t, ctx, admin, market, tick, seq)
	var events int
	if err := admin.QueryRow(ctx, `SELECT count(*) FROM market_events WHERE market_id = $1`, market).Scan(&events); err != nil {
		t.Fatal(err)
	}
	if int64(events) != seq {
		t.Fatalf("事件 %d 条与水位 %d 对不上", events, seq)
	}
}

// 一段 Run 里先后出现两次故障：重新取到写锁后日志指纹清零，第二次故障即使原因与
// 第一次相同也立即再记一条（守住 Run 里调用 clearFault 的那一处）。
func TestRunnerLogsAgainAfterRecovery(t *testing.T) {
	ctx := context.Background()
	admin := openTestDB(t, ctx)
	defer admin.Close(ctx)
	origin := time.Date(2026, 11, 18, 0, 0, 0, 0, time.UTC)
	const market = "one-piece-twice"
	resetMarket(t, ctx, admin, market, 7, 10000, origin)
	writer, err := pgx.Connect(ctx, os.Getenv("DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	r := &Runner{
		MarketID: market, Interval: 0,
		Log: slog.New(slog.NewTextHandler(&logs, nil)),
		Dial: func(dialCtx context.Context) (*pgx.Conn, error) {
			return pgx.Connect(dialCtx, os.Getenv("DATABASE_URL"))
		},
		Sleep: func(context.Context, time.Duration) {},
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- r.Run(runCtx, writer) }()
	// breakOnce 终止生成器当前的后端，等它重连并再推进 20 步。
	breakOnce := func() {
		t.Helper()
		var before int64
		if err := admin.QueryRow(ctx, `SELECT logical_tick FROM market_instances WHERE market_id = $1`, market).Scan(&before); err != nil {
			t.Fatal(err)
		}
		var pid uint32
		if err := admin.QueryRow(ctx, `SELECT pid FROM pg_locks WHERE locktype = 'advisory' AND objsubid = 1 AND granted AND ((classid::bigint << 32) | objid::bigint) = (SELECT writer_lock_key FROM market_instances WHERE market_id = $1)`, market).Scan(&pid); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.Exec(ctx, `SELECT pg_terminate_backend($1)`, pid); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(10 * time.Second)
		for {
			var tick int64
			if err := admin.QueryRow(ctx, `SELECT logical_tick FROM market_instances WHERE market_id = $1`, market).Scan(&tick); err != nil {
				t.Fatal(err)
			}
			if tick >= before+20 {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("终止后端后步号停在 %d，没有恢复", tick)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	waitTick(t, ctx, admin, market, 3)
	breakOnce()
	breakOnce()
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run 返回 %v", err)
	}
	text := logs.String()
	if strings.Count(text, "生成事务失败，连接已断开") != 2 || strings.Count(text, "生成器已重新取得写锁") != 2 {
		t.Fatalf("两次故障各应记一条事务失败与一条恢复：%s", text)
	}
}

// grantHangProxy 是单向扣留代理。pgx 执行一条新语句分两趟：先发 Parse 等应答，再发
// Bind+Execute+Sync。代理看到取锁语句的 Parse 时只记下，等这条连接的下一趟（Bind
// 那一趟）才扣住服务端的全部应答。于是取锁查询在数据库里真的执行了（写锁已被这个
// 会话持有），客户端却等不到应答。扣留开始之后新建的连接（驱动的取消请求走的就是
// 这种连接）数据一律吞掉不转发，模拟「取消请求送不到数据库、只有断开能传到」。
// 任一侧关闭即关闭另一侧。
type grantHangProxy struct {
	ln    net.Listener
	hold  atomic.Bool // 扣住服务端应答
	armed atomic.Bool // 已扣住取锁语句的应答
}

// grantHangConn 是一条经代理的连接的状态。
type grantHangConn struct {
	// original 为真表示这条连接建立于扣留开始之前：客户端数据照常转发。
	// 之后新建的连接（取消请求）数据吞掉。
	original     bool
	sawLockParse atomic.Bool // 这条连接上已转发过取锁语句的 Parse
}

func startGrantHangProxy(t *testing.T, target string) *grantHangProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &grantHangProxy{ln: ln}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			up, err := net.Dial("tcp", target)
			if err != nil {
				c.Close()
				continue
			}
			state := &grantHangConn{original: !p.armed.Load()}
			go p.toServer(up, c, state)
			go p.toClient(c, up)
		}
	}()
	return p
}

func (p *grantHangProxy) toServer(dst, src net.Conn, state *grantHangConn) {
	defer src.Close()
	defer dst.Close()
	buf := make([]byte, 32*1024)
	for {
		n, err := src.Read(buf)
		if n > 0 {
			if !state.original {
				continue // 取消请求送不到数据库
			}
			if state.sawLockParse.Load() && buf[0] == 'B' {
				// 先扣留再转发：Bind 那一趟的应答一个字节都回不来。
				p.hold.Store(true)
				p.armed.Store(true)
			} else if bytes.Contains(buf[:n], []byte("pg_try_advisory_lock")) {
				state.sawLockParse.Store(true)
			}
			if _, werr := dst.Write(buf[:n]); werr != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

func (p *grantHangProxy) toClient(dst, src net.Conn) {
	defer src.Close()
	defer dst.Close()
	var pending []byte
	buf := make([]byte, 32*1024)
	for {
		if len(pending) > 0 && !p.hold.Load() {
			if _, err := dst.Write(pending); err != nil {
				return
			}
			pending = nil
		}
		if p.hold.Load() {
			_ = src.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
		} else {
			_ = src.SetReadDeadline(time.Time{})
		}
		n, err := src.Read(buf)
		pending = append(pending, buf[:n]...)
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				continue
			}
			return
		}
	}
}

// 取锁查询已在数据库生效、应答被扣住：取锁到时限后，旧会话必须立即结束并释放
// 写锁。启动取锁与重连后取锁两处都要这样；后者做不到的话，下一次重连会撞上
// 自己的旧会话、以「同市场已经启动」退出。
func TestRunnerLockGrantedThenHangDropsSession(t *testing.T) {
	direct := os.Getenv("DATABASE_URL")
	if !strings.Contains(direct, "/voyage_test") {
		t.Fatal("DATABASE_URL must target voyage_test")
	}
	target, err := url.Parse(direct)
	if err != nil {
		t.Fatal(err)
	}
	proxy := startGrantHangProxy(t, target.Host)
	t.Cleanup(func() { proxy.ln.Close() })
	proxied := "postgres://" + target.User.String() + "@" + proxy.ln.Addr().String() + target.Path + "?sslmode=disable"
	ctx := context.Background()
	admin := openTestDB(t, ctx)
	defer admin.Close(ctx)
	origin := time.Date(2026, 11, 18, 0, 0, 0, 0, time.UTC)
	const market = "one-piece-grant-hang"
	resetMarket(t, ctx, admin, market, 7, 10000, origin)
	var key int64
	if err := admin.QueryRow(ctx, `SELECT writer_lock_key FROM market_instances WHERE market_id = $1`, market).Scan(&key); err != nil {
		t.Fatal(err)
	}
	// lockFree 试取一次写锁并立即释放：取得到说明写锁当前无人持有。
	// 失败断言属于调用它的那个子用例，不落在父用例上。
	lockFree := func(t *testing.T, db *pgx.Conn) bool {
		t.Helper()
		var locked bool
		if err := db.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, key).Scan(&locked); err != nil {
			t.Fatal(err)
		}
		if locked {
			if _, err := db.Exec(ctx, `SELECT pg_advisory_unlock($1)`, key); err != nil {
				t.Fatal(err)
			}
		}
		return locked
	}
	waitLockFree := func(t *testing.T, since time.Time, limit time.Duration) {
		t.Helper()
		for !lockFree(t, admin) {
			if time.Since(since) > limit {
				t.Fatalf("取锁开始 %s 后写锁仍被旧会话持有", limit)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	reset := func() {
		proxy.hold.Store(false)
		proxy.armed.Store(false)
	}

	t.Run("启动取锁", func(t *testing.T) {
		reset()
		conn, err := pgx.Connect(ctx, proxied)
		if err != nil {
			t.Fatal(err)
		}
		r := &Runner{MarketID: market, LockTimeout: 300 * time.Millisecond, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
		started := time.Now()
		err = r.Run(ctx, conn)
		if !proxy.armed.Load() {
			t.Fatalf("场景没有构造出来：代理没有见到取锁语句（err=%v）", err)
		}
		if err == nil || errors.Is(err, ErrMarketLocked) {
			t.Fatalf("应答被扣住时取锁应超时返回错误，得到 %v", err)
		}
		waitLockFree(t, started, 3*time.Second)
	})

	t.Run("重连后取锁", func(t *testing.T) {
		reset()
		writer, err := pgx.Connect(ctx, direct)
		if err != nil {
			t.Fatal(err)
		}
		runCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		var mu sync.Mutex
		var dials int
		var stalePID uint32 // 经过扣留代理的那条连接在数据库里的会话号
		var logs bytes.Buffer
		r := &Runner{
			MarketID: market, Interval: 0, LockTimeout: 300 * time.Millisecond,
			Log: slog.New(slog.NewTextHandler(&logs, nil)),
			Dial: func(dialCtx context.Context) (*pgx.Conn, error) {
				mu.Lock()
				dials++
				n := dials
				mu.Unlock()
				if n == 1 {
					// 第一次重连经过扣留代理：取锁生效、应答被扣住。
					next, err := pgx.Connect(dialCtx, proxied)
					if err == nil {
						mu.Lock()
						stalePID = next.PgConn().PID()
						mu.Unlock()
					}
					return next, err
				}
				return pgx.Connect(dialCtx, direct)
			},
			Sleep: func(context.Context, time.Duration) {},
		}
		done := make(chan error, 1)
		go func() { done <- r.Run(runCtx, writer) }()
		waitTick(t, ctx, admin, market, 3)
		if _, err := admin.Exec(ctx, `SELECT pg_terminate_backend($1)`, writer.PgConn().PID()); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(20 * time.Second)
		for {
			var tick int64
			if err := admin.QueryRow(ctx, `SELECT logical_tick FROM market_instances WHERE market_id = $1`, market).Scan(&tick); err != nil {
				t.Fatal(err)
			}
			if tick >= 12 {
				break
			}
			select {
			case err := <-done:
				t.Fatalf("重连取锁被扣住后不应撞上自己的旧会话而退出：%v", err)
			default:
			}
			if time.Now().After(deadline) {
				t.Fatalf("恢复后步号停在 %d，没有继续推进", tick)
			}
			time.Sleep(10 * time.Millisecond)
		}
		cancel()
		if err := <-done; err != nil {
			t.Fatalf("Run 返回 %v", err)
		}
		mu.Lock()
		gotDials, gone := dials, stalePID
		mu.Unlock()
		if gone == 0 {
			t.Fatal("没有拿到经过扣留代理的连接可核对")
		}
		// 被扣住的那条旧会话在取锁超时后就该结束：此刻它不能还在，写锁也要已释放。
		giveUp := time.Now().Add(3 * time.Second)
		for {
			var alive int
			if err := admin.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE pid = $1`, gone).Scan(&alive); err != nil {
				t.Fatal(err)
			}
			if alive == 0 {
				break
			}
			if time.Now().After(giveUp) {
				t.Fatalf("被扣住应答的旧会话 %d 在恢复后仍然活着", gone)
			}
			time.Sleep(20 * time.Millisecond)
		}
		if !lockFree(t, admin) {
			t.Fatal("Run 返回后写锁应已释放")
		}
		if !proxy.armed.Load() {
			t.Fatal("场景没有构造出来：重连没有经过扣留代理")
		}
		if gotDials != 2 {
			t.Fatalf("拨号 %d 次，期望 2 次（一次被扣住、一次恢复）", gotDials)
		}
		text := logs.String()
		if strings.Count(text, "重连后取锁失败，稍后重试") != 1 || strings.Count(text, "生成器已重新取得写锁") != 1 {
			t.Fatalf("日志应有一条取锁失败与一条恢复：%s", text)
		}
	})
}
