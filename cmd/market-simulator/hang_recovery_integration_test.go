//go:build integration

package main

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/jackc/pgx/v5"

	"voyage-feed/store"
)

// freezeProxy 是测试内的双向转发代理。freeze 置位后两个方向的数据只缓存不转发，
// 解冻后按序补发；任一侧关闭即关闭另一侧，使连接的建立与断开不受冻结影响，
// 只模拟「请求发出后迟迟没有响应」。
type freezeProxy struct {
	ln     net.Listener
	target string
	freeze atomic.Bool
	mu     sync.Mutex
	conns  map[*proxyConn]*proxyConn
	lastID int64
}

// proxyConn 记录一条转发连接两个方向的读写与缓存字节数，供失败时定位。
type proxyConn struct {
	id                 int64
	toServer, toClient lane
}

type lane struct {
	read, written, pending atomic.Int64
}

func startFreezeProxy(t *testing.T, target string) *freezeProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &freezeProxy{ln: ln, target: target, conns: map[*proxyConn]*proxyConn{}}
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
			pc := &proxyConn{id: atomic.AddInt64(&p.lastID, 1)}
			p.mu.Lock()
			p.conns[pc] = pc
			p.mu.Unlock()
			go pump(c, up, &p.freeze, &pc.toClient, func() { p.mu.Lock(); delete(p.conns, pc); p.mu.Unlock() })
			go pump(up, c, &p.freeze, &pc.toServer, nil)
		}
	}()
	return p
}

// pump 把 src 读到的数据写到 dst；统计只用于失败定位。onDone 在连接收尾时调用。
func pump(dst, src net.Conn, freeze *atomic.Bool, stat *lane, onDone func()) {
	defer func() {
		src.Close()
		dst.Close()
		if onDone != nil {
			onDone()
		}
	}()
	var pending []byte
	buf := make([]byte, 32*1024)
	for {
		if len(pending) > 0 && !freeze.Load() {
			if _, err := dst.Write(pending); err != nil {
				return
			}
			stat.written.Add(int64(len(pending)))
			pending = nil
			stat.pending.Store(0)
		}
		if freeze.Load() {
			// 冻结中只缓存；设短读超时以便周期性检查是否解冻。
			_ = src.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
			n, err := src.Read(buf)
			pending = append(pending, buf[:n]...)
			if n > 0 {
				stat.read.Add(int64(n))
				stat.pending.Store(int64(len(pending)))
			}
			if err != nil {
				if ne, ok := err.(net.Error); ok && ne.Timeout() {
					continue
				}
				return
			}
			continue
		}
		_ = src.SetReadDeadline(time.Time{})
		n, err := src.Read(buf)
		pending = append(pending, buf[:n]...)
		if n > 0 {
			stat.read.Add(int64(n))
		}
		if err != nil {
			return
		}
	}
}

func (p *freezeProxy) describe() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var b strings.Builder
	ids := make([]*proxyConn, 0, len(p.conns))
	for pc := range p.conns {
		ids = append(ids, pc)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i].id < ids[j].id })
	for _, pc := range ids {
		fmt.Fprintf(&b, "  conn=%d 客户端→服务端 读=%d 写=%d 缓存=%d；服务端→客户端 读=%d 写=%d 缓存=%d\n",
			pc.id, pc.toServer.read.Load(), pc.toServer.written.Load(), pc.toServer.pending.Load(),
			pc.toClient.read.Load(), pc.toClient.written.Load(), pc.toClient.pending.Load())
	}
	return b.String()
}

type syncBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func upWithin(t *testing.T, url string, limit time.Duration) bool {
	t.Helper()
	deadline := time.Now().Add(limit)
	for time.Now().Before(deadline) {
		if statusCode(t, url) == http.StatusOK {
			return true
		}
		time.Sleep(50 * time.Millisecond)
	}
	return false
}

// dumpSessions 打印本库全部会话，供恢复失败时定位卡点。
func dumpSessions(t *testing.T, ctx context.Context, db *pgx.Conn) {
	t.Helper()
	rows, err := db.Query(ctx, `SELECT pid, state, COALESCE(wait_event_type, '-'), COALESCE(wait_event, '-'), COALESCE(left(query, 70), '-') FROM pg_stat_activity WHERE datname = current_database() ORDER BY pid`)
	if err != nil {
		t.Logf("pg_stat_activity 读取失败：%v", err)
		return
	}
	defer rows.Close()
	var text strings.Builder
	for rows.Next() {
		var pid int64
		var state, waitType, waitEvent, query string
		if err := rows.Scan(&pid, &state, &waitType, &waitEvent, &query); err != nil {
			t.Fatal(err)
		}
		query = strings.ReplaceAll(query, "\n", " ")
		fmt.Fprintf(&text, "  pid=%d state=%s wait=%s/%s query=%s\n", pid, state, waitType, waitEvent, query)
	}
	t.Logf("pg_stat_activity：\n%s", text.String())
}

// waitMaintainAdvance 等 /metrics 里最近一次维护成功时间超过 prev，返回新值。
func waitMaintainAdvance(t *testing.T, base string, prev int64) int64 {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		body, err := getText(context.Background(), base+"/metrics")
		if err == nil {
			for _, line := range strings.Split(body, "\n") {
				if value, ok := strings.CutPrefix(line, "market_maintain_last_success_unix "); ok {
					if n, err := parseInt64(strings.TrimSpace(value)); err == nil && n > prev {
						return n
					}
				}
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("维护成功时间在 20 秒内没有超过 %d", prev)
	return 0
}

// hangEnv 是一个全部数据库连接都经过冻结代理的服务，外加一条直连库的观察连接。
// 直连观察不经代理，冻结期间照常可用。
type hangEnv struct {
	proxy  *freezeProxy
	cancel context.CancelFunc
	svc    *service
	direct *pgx.Conn
	market string
	key    int64
	// secret 是连接串里的 用户:口令@ 段，用于核对日志不泄密。
	secret string
}

// startHangEnv 起一个全部数据库连接都经过冻结代理的服务，步间隔由 interval 指定。
func startHangEnv(t *testing.T, market string, interval time.Duration) *hangEnv {
	t.Helper()
	dbURL := os.Getenv("DATABASE_URL")
	if databaseName(dbURL) != "voyage_test" {
		t.Fatal("DATABASE_URL must target voyage_test")
	}
	target, err := url.Parse(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	password, hasPassword := target.User.Password()
	secret := target.User.Username()
	if hasPassword {
		secret += ":" + password
	}
	secret += "@"
	proxy := startFreezeProxy(t, target.Host)
	t.Cleanup(func() { proxy.ln.Close() })
	proxyURL := "postgres://" + target.User.String() + "@" + proxy.ln.Addr().String() + target.Path + "?sslmode=disable"

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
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
		DatabaseURL: proxyURL, HTTPAddr: "127.0.0.1:0", MarketID: market,
		Dataset: testDataset(), Seed: 7, Start: &origin, Interval: interval,
		Probability: 10000, MaxMove: 20, Budget: 100000000000, Retention: 7,
	}
	svc, err := runServe(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	waitReady(t, svc.URL)
	direct, err := pgx.Connect(ctx, dbURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { direct.Close(context.Background()) })
	var key int64
	if err := direct.QueryRow(ctx, `SELECT writer_lock_key FROM market_instances WHERE market_id = $1`, market).Scan(&key); err != nil {
		t.Fatal(err)
	}
	return &hangEnv{proxy: proxy, cancel: cancel, svc: svc, direct: direct, market: market, key: key, secret: secret}
}

func (e *hangEnv) readyURL() string  { return e.svc.URL + "/readyz" }
func (e *hangEnv) statusURL() string { return e.svc.URL + "/v1/markets/" + e.market + "/status" }

// lockFree 试取一次写锁并立即释放：取得到说明写锁当前无人持有。
func (e *hangEnv) lockFree(t *testing.T) bool {
	t.Helper()
	var locked bool
	if err := e.direct.QueryRow(context.Background(), `SELECT pg_try_advisory_lock($1)`, e.key).Scan(&locked); err != nil {
		t.Fatal(err)
	}
	if locked {
		if _, err := e.direct.Exec(context.Background(), `SELECT pg_advisory_unlock($1)`, e.key); err != nil {
			t.Fatal(err)
		}
	}
	return locked
}

// watermark 直连库读持久水位。
func (e *hangEnv) watermark(t *testing.T) (tick, seq int64) {
	t.Helper()
	if err := e.direct.QueryRow(context.Background(), `SELECT logical_tick, last_event_seq FROM market_instances WHERE market_id = $1`, e.market).Scan(&tick, &seq); err != nil {
		t.Fatal(err)
	}
	return tick, seq
}

// waitLockFree 等到写锁无人持有，返回自 since 起经过的时间；超过 limit 仍未释放即失败。
func (e *hangEnv) waitLockFree(t *testing.T, since time.Time, limit time.Duration) time.Duration {
	t.Helper()
	deadline := time.Now().Add(limit)
	for time.Now().Before(deadline) {
		if e.lockFree(t) {
			return time.Since(since)
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("冻结 %s 后写锁仍未释放：锁状态不确定的连接没有被关闭", limit.Round(time.Second))
	return 0
}

// probeCode 发一条读请求并等它返回（最长 limit），返回状态码；请求失败返回 0。
func probeCode(url string, limit time.Duration) int {
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0
	}
	resp.Body.Close()
	return resp.StatusCode
}

// captureLogs 把默认日志器换成内存缓冲，返回读取当前日志的函数；用例结束时恢复。
func captureLogs(t *testing.T) func() string {
	t.Helper()
	var logs syncBuffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return logs.String
}

// assertNoSecret 核对日志不泄口令：连接串里的口令段不得出现，关键字式口令只允许脱敏后的键名。
func assertNoSecret(t *testing.T, text, secret string) {
	t.Helper()
	if secret != "@" && strings.Contains(text, secret) {
		t.Fatal("日志泄露了连接口令")
	}
	for _, match := range regexp.MustCompile(`(?i)password=[^\s]*`).FindAllString(text, -1) {
		if !strings.HasSuffix(strings.ToLower(match), "password=redacted") {
			t.Fatalf("日志里的关键字式口令未脱敏：%s", match)
		}
	}
}

// S4.6-B 挂起注入（端到端）：服务的全部数据库连接经过测试内的冻结代理。
// 代理只模拟「请求发出后迟迟没有响应」，连接的建立与断开不受冻结影响；
// 「断开延迟才传到数据库」的情形不在本用例覆盖内。检查：事务超时后写锁
// 释放、就绪状态、恢复后重新持锁、事件接续、维护继续、恢复后的请求突发、日志。
func TestHangRecoveryThroughFrozenProxy(t *testing.T) {
	logs := captureLogs(t)
	e := startHangEnv(t, "one-piece-hang", 2*time.Millisecond)

	maintainBefore := waitMaintainAdvance(t, e.svc.URL, 0)
	_, h0 := e.watermark(t)
	if e.lockFree(t) {
		t.Fatal("运行中写锁应归生成器")
	}

	// ---- 冻结：请求发出后没有响应 ----
	e.proxy.freeze.Store(true)
	frozenAt := time.Now()
	// 两条长探测在冻结中发出：它们挂在连接池上，解冻后才返回。返回码取决于
	// 解冻时刻生成器是否已恢复，200 与 503 都合理，只排除其他值。
	firstSeen := make(chan int, 2)
	for i := 0; i < 2; i++ {
		go func() { firstSeen <- probeCode(e.readyURL(), 90*time.Second) }()
	}
	// 就绪状态（冻结中）：此时生成器的在途事务还没超时，仍持有写锁，
	// 就绪探测卡在连接池的 Ping 上，1 秒内得不到 200。
	if code := statusCode(t, e.readyURL()); code == http.StatusOK {
		t.Fatal("冻结期间就绪探测不应返回 200")
	}

	// 写锁归属（冻结中）：事务时限到后，锁状态不确定的连接必须被关闭并释放写锁。
	// 时限 10 秒；若等驱动的异步关闭自行收尾，写锁要多占约 15 秒。
	lockFreeAfter := e.waitLockFree(t, frozenAt, 20*time.Second)
	if lockFreeAfter > 15*time.Second {
		t.Fatalf("写锁在冻结后 %s 才释放，旧会话未被及时断开", lockFreeAfter.Round(time.Millisecond))
	}
	// 就绪状态（冻结中）：失去写锁后应答 503。这个应答只看内存里的持锁状态，
	// 不依赖数据库；停顿期间 Ping 会挂住，那属于读路径没有时限的已知边界。
	if code := statusCode(t, e.readyURL()); code != http.StatusServiceUnavailable {
		t.Fatalf("生成器失去写锁后就绪探测应答 503，得到 %d", code)
	}
	// 继续冻结 7 秒：让停顿持续到 17 秒以上。断言的是停顿期间没有误恢复；
	// 重连拨号的时限本身由 store 的用例直接验证，这里不靠睡眠后的日志断言。
	time.Sleep(7 * time.Second)
	if !e.lockFree(t) {
		t.Fatal("冻结期间生成器不应重新取得写锁")
	}
	if code := statusCode(t, e.readyURL()); code == http.StatusOK {
		t.Fatal("冻结期间就绪探测不应恢复 200")
	}

	// ---- 解冻：恢复 ----
	e.proxy.freeze.Store(false)
	recoverStart := time.Now()
	if !upWithin(t, e.readyURL(), 40*time.Second) {
		dumpSessions(t, context.Background(), e.direct)
		t.Logf("恢复失败时代理连接：\n%s", e.proxy.describe())
		t.Logf("恢复失败时的日志：\n%s", logs())
		t.Fatal("解冻后 40 秒内没有恢复就绪")
	}
	recoveredAfter := time.Since(recoverStart)
	firstCodes := []int{<-firstSeen, <-firstSeen}
	for _, code := range firstCodes {
		if code != http.StatusOK && code != http.StatusServiceUnavailable {
			t.Fatalf("冻结中发出的长探测返回 %d，期望 200 或 503", code)
		}
	}
	t.Logf("冻结 %s 后写锁释放；解冻后 %s 恢复就绪；冻结中发出的长探测返回 %v", lockFreeAfter.Round(time.Millisecond), recoveredAfter.Round(time.Millisecond), firstCodes)

	// 恢复后生成器重新持锁。
	if e.lockFree(t) {
		t.Fatal("恢复后写锁应重新归生成器")
	}
	// 事件接续：从持久水位继续，首条新事件为 h0+1 且无缺口。
	watch := time.Now().Add(10 * time.Second)
	for {
		_, seq := e.watermark(t)
		if seq > h0+50 {
			break
		}
		if time.Now().After(watch) {
			t.Fatalf("恢复后水位 %d 没有越过 %d", seq, h0+50)
		}
		time.Sleep(20 * time.Millisecond)
	}
	var first, count, last int64
	if err := e.direct.QueryRow(context.Background(), `SELECT min(event_seq), count(*), max(event_seq) FROM market_events WHERE market_id = $1 AND event_seq > $2`, e.market, h0).
		Scan(&first, &count, &last); err != nil {
		t.Fatal(err)
	}
	if first != h0+1 || count != last-h0 {
		t.Fatalf("事件接续断裂：首条 %d（期望 %d）条数 %d（期望 %d）", first, h0+1, count, last-h0)
	}
	// 下次维护：恢复后的下一次触发成功。
	waitMaintainAdvance(t, e.svc.URL, maintainBefore)

	// 恢复后的请求突发：停顿期间被取消的请求不应在连接池里留下坏连接。
	var bad atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			url := e.statusURL()
			if i%2 == 0 {
				url = e.readyURL()
			}
			if code := probeCode(url, 2*time.Second); code != http.StatusOK {
				bad.Add(1)
			}
		}(i)
	}
	wg.Wait()
	if bad.Load() != 0 {
		t.Fatalf("恢复后的 100 个请求里有 %d 个不是 200", bad.Load())
	}
	// 一次订阅连读 5 条业务帧：回放与实时接续照常。
	snap, err := getJSON(context.Background(), e.svc.URL+"/v1/markets/"+e.market+"/snapshot")
	if err != nil {
		t.Fatal(err)
	}
	asOf, err := strconv.ParseInt(asString(snap["as_of_seq"]), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	wsCtx, wsCancel := context.WithTimeout(context.Background(), 5*time.Second)
	conn, _, err := websocket.Dial(wsCtx, strings.Replace(e.svc.URL, "http", "ws", 1)+"/v1/stream?market_id="+e.market+"&after_seq="+strconv.FormatInt(asOf-2, 10), nil)
	if err != nil {
		wsCancel()
		t.Fatal(err)
	}
	frames, err := readBusiness(wsCtx, conn, 5)
	conn.CloseNow()
	wsCancel()
	if err != nil {
		t.Fatalf("恢复后的订阅读取失败：%v", err)
	}
	for i, body := range frames {
		seq, err := strconv.ParseInt(asString(body["event_seq"]), 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		if seq != asOf-2+int64(i)+1 {
			t.Fatalf("恢复后订阅第 %d 条序号 %d，期望 %d", i+1, seq, asOf-2+int64(i)+1)
		}
	}

	// 日志：不泄口令；事务超时走的连接关闭路径有如实说明；错误日志按原因去重
	// （事务超时一条、拨号时限一条，之后不再重复）；恢复有记录；客户端取消不算数据库错误。
	text := logs()
	assertNoSecret(t, text, e.secret)
	for _, c := range []struct {
		frag  string
		count int
	}{
		{"持锁连接已被数据库驱动关闭，写锁随连接断开释放", 1},
		{"生成事务失败，连接已断开", 1},
		// 拨号时限与事务超时是两个原因，原因变了会再记一条；之后同一原因不再重复。
		{"重连拨号失败", 1},
		{"生成器已重新取得写锁", 1},
		{"释放写锁失败", 0},
		{"context canceled", 0},
	} {
		if got := strings.Count(text, c.frag); got != c.count {
			t.Errorf("日志里「%s」出现 %d 次，期望 %d 次", c.frag, got, c.count)
		}
	}
	if t.Failed() {
		t.Logf("日志：\n%s", text)
	}
}

// 生成器因数据库错误失去写锁后，到重新取到锁之前，就绪探测必须应答 503——
// 即使最近一次提交还在 5 秒窗口内。守住的是 serve 里「数据库错误即清除持锁标志」
// 这条接线；接口层单测只覆盖 readyz 依赖持锁标志，覆盖不到接线本身。
func TestReadyDropsWhenGeneratorLosesLock(t *testing.T) {
	dbURL := requireTestDB(t)
	const market = "one-piece-ready-unlock"
	cancel, svc := startManaged(t, dbURL, market)
	defer cancel()
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(ctx)
	// 终止生成器的后端：下一步事务失败，生成器释放写锁、退避后才重连取锁。
	if _, err := admin.Exec(ctx, `SELECT pg_terminate_backend(pid) FROM pg_locks WHERE locktype = 'advisory' AND objsubid = 1 AND granted AND ((classid::bigint << 32) | objid::bigint) = (SELECT writer_lock_key FROM market_instances WHERE market_id = $1)`, market); err != nil {
		t.Fatal(err)
	}
	readyURL := svc.URL + "/readyz"
	deadline := time.Now().Add(5 * time.Second)
	saw503 := false
	for time.Now().Before(deadline) {
		if statusCode(t, readyURL) == http.StatusServiceUnavailable {
			saw503 = true
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !saw503 {
		t.Fatal("生成器失去写锁到重新取锁之间，就绪探测没有应答 503")
	}
	if !upWithin(t, readyURL, 10*time.Second) {
		t.Fatal("重新取到写锁后就绪探测没有恢复 200")
	}
}

// 停机时连接完好、数据库停顿、解锁挂起：收尾按时限放弃并断开，写锁随连接释放，
// 水位不变，退出期没有错误日志。步间隔取 2 秒，保证停机时没有在途事务。
func TestShutdownWhileUnlockStalls(t *testing.T) {
	dbURL := os.Getenv("DATABASE_URL")
	if databaseName(dbURL) != "voyage_test" {
		t.Fatal("DATABASE_URL must target voyage_test")
	}
	logs := captureLogs(t)
	e := startHangEnv(t, "one-piece-hang-unlock", 2*time.Second)
	beforeTick, beforeSeq := e.watermark(t)
	e.proxy.freeze.Store(true)
	started := time.Now()
	e.cancel()
	waitDone(t, e.svc.done, 14*time.Second, "解锁挂起时停机")
	elapsed := time.Since(started)
	// 仍在冻结时写锁就该释放。
	deadline := time.Now().Add(6 * time.Second)
	for !e.lockFree(t) {
		if time.Now().After(deadline) {
			e.proxy.freeze.Store(false)
			t.Fatal("停机完成 6 秒后写锁仍被占用")
		}
		time.Sleep(50 * time.Millisecond)
	}
	freeAfter := time.Since(started)
	e.proxy.freeze.Store(false)
	afterTick, afterSeq := e.watermark(t)
	text := logs()
	if elapsed > 5*time.Second {
		t.Fatalf("停机耗时 %s，超过解锁时限加连接池关闭上限的合理范围", elapsed.Round(time.Millisecond))
	}
	if afterTick != beforeTick || afterSeq != beforeSeq {
		t.Fatalf("停机后水位变化：%d/%d -> %d/%d", beforeTick, beforeSeq, afterTick, afterSeq)
	}
	if strings.Count(text, "解锁未完成，连接已被数据库驱动关闭，写锁随连接断开释放") != 1 || strings.Contains(text, "level=ERROR") {
		t.Fatalf("日志应恰有一条解锁未完成的说明、退出期没有错误日志：%s", text)
	}
	t.Logf("停机耗时 %s；仍在冻结时写锁释放于 %s", elapsed.Round(time.Millisecond), freeAfter.Round(time.Millisecond))
}

// S4.6 停机上界（一）：写锁已释放后停机。数据库停顿期间停机须在容器停止宽限
// 内完成：停顿时分发循环每 250 毫秒有一条查询在途，关闭连接池会等这些连接
// 归还，而驱动的取消流程收尾最长约 15 秒，不设上限时停机约 15 秒。
// 断言在数据库仍处于冻结时发停止信号；停机断言成立后解冻让协程收尾，
// 再核对写锁已释放、持久水位未变。
func TestShutdownDuringStallWithinGrace(t *testing.T) {
	e := startHangEnv(t, "one-piece-hang-stop", 2*time.Millisecond)
	e.proxy.freeze.Store(true)
	e.waitLockFree(t, time.Now(), 20*time.Second)
	beforeTick, beforeSeq := e.watermark(t)
	// 仍在冻结：发一条会挂在连接池上的读请求，确保停机时有借出的连接。
	stuck := make(chan int, 1)
	go func() { stuck <- probeCode(e.statusURL(), 60*time.Second) }()
	time.Sleep(300 * time.Millisecond)

	started := time.Now()
	e.cancel()
	waitDone(t, e.svc.done, 14*time.Second, "停顿中停机")
	elapsed := time.Since(started)

	// 解冻让协程收尾，再核对停机结果。
	e.proxy.freeze.Store(false)
	if code := <-stuck; code != http.StatusOK && code != http.StatusServiceUnavailable {
		t.Fatalf("停顿中发出的读请求返回 %d", code)
	}
	if !e.lockFree(t) {
		t.Fatal("停机后写锁应已释放")
	}
	afterTick, afterSeq := e.watermark(t)
	if afterTick != beforeTick || afterSeq != beforeSeq {
		t.Fatalf("停机后持久水位变化：%d/%d -> %d/%d", beforeTick, beforeSeq, afterTick, afterSeq)
	}
	t.Logf("写锁释放后停机耗时 %s", elapsed.Round(time.Millisecond))
}

// S4.6 停机上界（二）：事务在途时停机，这是停机预算的最坏情形。在途的一步
// 要等到单步事务时限（10 秒），HTTP 收尾最多 2 秒，关闭连接池最多 1 秒，
// 合计 13 秒，须小于容器停止宽限 15 秒；去掉连接池关闭的上限后这里约 15 秒。
func TestShutdownWhileStallHoldsTransaction(t *testing.T) {
	e := startHangEnv(t, "one-piece-hang-stop-tx", 2*time.Millisecond)
	_, seq := e.watermark(t)
	wsctx, wscancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer wscancel()
	ws, _, err := websocket.Dial(wsctx, "ws"+strings.TrimPrefix(e.svc.URL, "http")+"/v1/stream?market_id="+e.market+"&after_seq="+strconv.FormatInt(seq, 10), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.CloseNow()
	if _, _, err := ws.Read(wsctx); err != nil {
		t.Fatal(err)
	}
	e.proxy.freeze.Store(true)
	// 两条读请求挂在处理器里：HTTP 收尾要等到它的 2 秒上限。
	stuck := make(chan int, 2)
	for i := 0; i < 2; i++ {
		go func() { stuck <- probeCode(e.readyURL(), 60*time.Second) }()
	}
	time.Sleep(300 * time.Millisecond) // 让下一步事务进入在途状态

	started := time.Now()
	e.cancel()
	readCtx, readCancel := context.WithTimeout(context.Background(), time.Second)
	defer readCancel()
	for {
		if _, _, err := ws.Read(readCtx); err != nil {
			if readCtx.Err() != nil {
				t.Fatalf("事务等待期间WS未提前关闭: %v", err)
			}
			break
		}
	}
	waitDone(t, e.svc.done, 14*time.Second, "事务在途时停机")
	elapsed := time.Since(started)
	if elapsed < 9*time.Second {
		t.Fatalf("停机耗时 %s，没有等到在途事务的时限", elapsed.Round(time.Millisecond))
	}
	beforeTick, beforeSeq := e.watermark(t)

	e.proxy.freeze.Store(false)
	for i := 0; i < 2; i++ {
		if code := <-stuck; code != http.StatusOK && code != http.StatusServiceUnavailable {
			t.Fatalf("停顿中发出的读请求返回 %d", code)
		}
	}
	time.Sleep(500 * time.Millisecond)
	if !e.lockFree(t) {
		t.Fatal("停机后写锁应已释放")
	}
	afterTick, afterSeq := e.watermark(t)
	if afterTick != beforeTick || afterSeq != beforeSeq {
		t.Fatalf("停机后持久水位变化：%d/%d -> %d/%d", beforeTick, beforeSeq, afterTick, afterSeq)
	}
	t.Logf("事务在途时停机耗时 %s", elapsed.Round(time.Millisecond))
}
