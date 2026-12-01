package httpapi

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"voyage-feed/stream"
)

func TestStreamShutdownCancelsPreparation(t *testing.T) {
	entered := make(chan struct{})
	hub := stream.NewHub()
	hub.PrepareSnapshot = func(ctx context.Context, _ int64, _ int) (int64, int64, []stream.Message, error) {
		close(entered)
		<-ctx.Done()
		return 0, 0, nil, ctx.Err()
	}
	api := &Server{MarketID: "m", Hub: hub}
	done := make(chan struct{})
	go func() {
		defer close(done)
		api.stream(httptest.NewRecorder(), httptest.NewRequest("GET", "/v1/stream?market_id=m&after_seq=0", nil))
	}()
	<-entered
	api.SetShuttingDown(true)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("停机未取消回放准备")
	}
	if hub.Clients() != 0 {
		t.Fatal("订阅名额未释放")
	}
}

func TestStreamRegistrationShutdownRace(t *testing.T) {
	for i := 0; i < 100; i++ {
		api := &Server{}
		var wg sync.WaitGroup
		wg.Add(1)
		go func() { defer wg.Done(); api.SetShuttingDown(true) }()
		ctx, release, ok := api.registerStream(context.Background())
		wg.Wait()
		if ok {
			select {
			case <-ctx.Done():
			default:
				t.Fatal("停机漏取消并发登记")
			}
			release()
		}
		if _, _, ok := api.registerStream(context.Background()); ok {
			t.Fatal("停机仍接收登记")
		}
	}
}

func TestStreamShutdownClosesIdleConnection(t *testing.T) {
	hub := stream.NewHub()
	hub.PrepareSnapshot = func(context.Context, int64, int) (int64, int64, []stream.Message, error) { return 0, 1, nil, nil }
	api := &Server{MarketID: "m", Hub: hub}
	srv := httptest.NewServer(api.Handler())
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/v1/stream?market_id=m&after_seq=0", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	if _, _, err = conn.Read(ctx); err != nil {
		t.Fatal(err)
	}
	api.SetShuttingDown(true)
	if _, _, err = conn.Read(ctx); err == nil || ctx.Err() != nil {
		t.Fatalf("停机未及时关闭连接: %v, context=%v", err, ctx.Err())
	}
	deadline := time.Now().Add(time.Second)
	for hub.Clients() != 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if hub.Clients() != 0 {
		t.Fatal("空闲连接未释放")
	}
	rec := httptest.NewRecorder()
	api.stream(rec, httptest.NewRequest(http.MethodGet, "/v1/stream?market_id=m&after_seq=0", nil))
	if rec.Code != 503 {
		t.Fatalf("停机新订阅状态 %d", rec.Code)
	}
}

// 不读取客户端使 32MiB 回放帧堵住，必须由每帧真实截止终止。
func TestStreamReplayWriteDeadline(t *testing.T) {
	hub := stream.NewHub()
	hub.PrepareSnapshot = func(context.Context, int64, int) (int64, int64, []stream.Message, error) {
		return 1, 1, []stream.Message{{Seq: 1, Body: []byte(strings.Repeat("x", 32<<20))}}, nil
	}
	api := &Server{MarketID: "m", Hub: hub}
	srv := httptest.NewUnstartedServer(api.Handler())
	srv.Listener = smallWriteListener{srv.Listener}
	srv.Start()
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	start := time.Now()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/v1/stream?market_id=m&after_seq=0", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		api.mu.Lock()
		active := len(api.wsCancels)
		api.mu.Unlock()
		if active == 0 && hub.Clients() == 0 {
			elapsed := time.Since(start)
			if elapsed < 2500*time.Millisecond || elapsed > 4500*time.Millisecond {
				t.Fatalf("慢写截止耗时 %v", elapsed)
			}
			if hub.Clients() != 0 {
				t.Fatal("慢写后未释放订阅")
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("慢写连接超过发送时限仍未结束")
}

type smallWriteListener struct{ net.Listener }

func (l smallWriteListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if tcp, ok := conn.(*net.TCPConn); ok {
		_ = tcp.SetWriteBuffer(1024)
	}
	return conn, err
}

// prime 要求已有连接重建时，可写连接应收到1013；客户端立即读取关闭帧。
func TestStreamWritableRecoveryClose(t *testing.T) {
	hub := stream.NewHub()
	hub.PrepareSnapshot = func(context.Context, int64, int) (int64, int64, []stream.Message, error) { return 0, 1, nil, nil }
	hub.Watermark = func(context.Context) (int64, int64, error) { return 0, 1, nil }
	api := &Server{MarketID: "m", Hub: hub}
	srv := httptest.NewServer(api.Handler())
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/v1/stream?market_id=m&after_seq=0", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	if _, _, err = conn.Read(ctx); err != nil {
		t.Fatal(err)
	}
	go hub.Run(ctx)
	if _, _, err = conn.Read(ctx); websocket.CloseStatus(err) != websocket.StatusTryAgainLater {
		t.Fatalf("可写恢复断开期望1013: %v", err)
	}
}

func TestStreamPeerDisconnectReleasesImmediately(t *testing.T) {
	hub := stream.NewHub()
	hub.PrepareSnapshot = func(context.Context, int64, int) (int64, int64, []stream.Message, error) { return 0, 1, nil, nil }
	api := &Server{MarketID: "m", Hub: hub}
	srv := httptest.NewServer(api.Handler())
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/v1/stream?market_id=m&after_seq=0", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = conn.Read(ctx); err != nil {
		t.Fatal(err)
	}
	_ = conn.CloseNow()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		api.mu.Lock()
		active := len(api.wsCancels)
		api.mu.Unlock()
		if active == 0 && hub.Clients() == 0 {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("对端断开后未立即释放生命周期及订阅，仍等待心跳")
}

func TestStreamTimingDefaults(t *testing.T) {
	api := &Server{}
	interval, timeout := api.pingTiming()
	if interval != 15*time.Second || timeout != 5*time.Second || wsWriteTimeout != 3*time.Second {
		t.Fatalf("协议时限改变: ping=%v pong=%v write=%v", interval, timeout, wsWriteTimeout)
	}
}

func waitStreamReleased(t *testing.T, api *Server, hub *stream.Hub) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		api.mu.Lock()
		active := len(api.wsCancels)
		api.mu.Unlock()
		if active == 0 && hub.Clients() == 0 {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("连接生命周期或订阅未在一秒内释放")
}

// 先读取subscribed，再停止读，客户端不会处理ping及发送pong。
func TestStreamPingFailureReleasesConnection(t *testing.T) {
	hub := stream.NewHub()
	hub.PrepareSnapshot = func(context.Context, int64, int) (int64, int64, []stream.Message, error) { return 0, 1, nil, nil }
	api := &Server{MarketID: "m", Hub: hub, wsPingInterval: 20 * time.Millisecond, wsPongTimeout: 40 * time.Millisecond}
	srv := httptest.NewServer(api.Handler())
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/v1/stream?market_id=m&after_seq=0", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	if _, _, err = conn.Read(ctx); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	waitStreamReleased(t, api, hub)
	if elapsed := time.Since(started); elapsed < 30*time.Millisecond {
		t.Fatalf("未等pong截止即断开: %v", elapsed)
	}
}

// 在真实回放帧进入Write后触发停机，不等三秒写时限。
func TestStreamShutdownDuringReplayWrite(t *testing.T) {
	for _, mode := range []string{"shutdown", "peer_disconnect"} {
		t.Run(mode, func(t *testing.T) { testStreamStopDuringReplayWrite(t, mode) })
	}
}
func testStreamStopDuringReplayWrite(t *testing.T, mode string) {
	hub := stream.NewHub()
	hub.PrepareSnapshot = func(context.Context, int64, int) (int64, int64, []stream.Message, error) {
		return 1, 1, []stream.Message{{Seq: 1, Body: []byte(strings.Repeat("x", 32<<20))}}, nil
	}
	api := &Server{MarketID: "m", Hub: hub}
	entered := make(chan struct{})
	srv := httptest.NewUnstartedServer(api.Handler())
	srv.Listener = observedWriteListener{Listener: srv.Listener, entered: entered}
	srv.Start()
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/v1/stream?market_id=m&after_seq=0", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("回放未进入实际写入")
	}
	if mode == "shutdown" {
		api.SetShuttingDown(true)
	} else {
		_ = conn.CloseNow()
	}
	waitStreamReleased(t, api, hub)
}

type observedWriteListener struct {
	net.Listener
	entered chan struct{}
}

func (l observedWriteListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	if tcp, ok := conn.(*net.TCPConn); ok {
		_ = tcp.SetWriteBuffer(1024)
	}
	return &observedWriteConn{Conn: conn, entered: l.entered}, nil
}

type observedWriteConn struct {
	net.Conn
	entered chan struct{}
	once    sync.Once
}

func (c *observedWriteConn) Write(p []byte) (int, error) {
	if len(p) > 16<<10 {
		c.once.Do(func() { close(c.entered) })
	}
	return c.Conn.Write(p)
}
