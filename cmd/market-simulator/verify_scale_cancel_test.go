package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// 以下用例针对一处自身取消被误判的缺口：主控标记完成并取消订阅时，读者若正处在两次读之间，
// 库在取消时已经关闭连接，之后的 Read 可能返回 net.ErrClosed 而不是 context.Canceled。

// 自身取消的豁免只有「已标记完成且上下文已取消」时的 context.Canceled 与 net.ErrClosed（含库的包装）；
// 未完成时的同类错误、完成后的对端关闭错误都照常记录。
func TestScaleOwnCancelErrClosedNotAFailure(t *testing.T) {
	cancelled, cancel := context.WithCancel(context.Background())
	cancel() // 读者的上下文已经取消
	live := context.Background()
	cases := []struct {
		name   string
		client *scaleClient
		ctx    context.Context
		err    error
		exempt bool
	}{
		{name: "完成后自身取消的 net.ErrClosed", client: &scaleClient{complete: true}, ctx: cancelled, err: net.ErrClosed, exempt: true},
		{name: "完成后自身取消，读负载时的包装", client: &scaleClient{complete: true}, ctx: cancelled, err: fmt.Errorf("failed to read: %w", net.ErrClosed), exempt: true},
		{name: "完成后自身取消，包装过的 Canceled", client: &scaleClient{complete: true}, ctx: cancelled, err: fmt.Errorf("failed to acquire lock: %w", context.Canceled), exempt: true},
		{name: "未完成的 net.ErrClosed", client: &scaleClient{}, ctx: live, err: net.ErrClosed},
		{name: "未完成但上下文已取消的 net.ErrClosed", client: &scaleClient{}, ctx: cancelled, err: net.ErrClosed},
		{name: "未完成的 Canceled", client: &scaleClient{}, ctx: live, err: context.Canceled},
		{name: "未完成但上下文已取消的 Canceled", client: &scaleClient{}, ctx: cancelled, err: context.Canceled},
		{name: "完成后自身取消时的 io.EOF", client: &scaleClient{complete: true}, ctx: cancelled, err: io.EOF},
		{name: "完成后自身取消时的意外 EOF", client: &scaleClient{complete: true}, ctx: cancelled, err: io.ErrUnexpectedEOF},
		{name: "完成后自身取消时的关闭帧错误", client: &scaleClient{complete: true}, ctx: cancelled, err: websocket.CloseError{Code: websocket.StatusNormalClosure}},
		{name: "已完成但上下文未取消的 net.ErrClosed", client: &scaleClient{complete: true}, ctx: live, err: net.ErrClosed},
		{name: "已完成但上下文未取消的 Canceled", client: &scaleClient{complete: true}, ctx: live, err: context.Canceled},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.client.recordReadError(tc.ctx, tc.err)
			if tc.exempt && tc.client.err != nil {
				t.Fatalf("自身取消被记成失败: %v", tc.client.err)
			}
			if !tc.exempt && !errors.Is(tc.client.err, tc.err) {
				t.Fatalf("错误被吞掉，应记下 %v，实际 %v", tc.err, tc.client.err)
			}
		})
	}
}

// 库在自身取消时会关闭连接：阻塞中的读得到 context.Canceled，连接关闭后的读得到 net.ErrClosed。
// 两种都是自身取消的表现，交给 recordReadError 都不能记成订阅失败。
func TestScaleOwnCancelReadErrorFromLibrary(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"type":"subscribed"}`))
		<-r.Context().Done()
	}))
	defer srv.Close()
	sawErrClosed := false
	for i := 0; i < 20; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		// 先读完服务端已经写出的那一帧，再让下一次读阻塞在网络上。
		if _, _, err := conn.Read(ctx); err != nil {
			cancel()
			conn.CloseNow()
			t.Fatalf("首帧读取失败: %v", err)
		}
		blocked := make(chan error, 1)
		go func() {
			_, _, err := conn.Read(ctx)
			blocked <- err
		}()
		time.Sleep(2 * time.Millisecond)
		cancel()
		// 负载下这次读可能还没真正阻塞，所以取消类错误都接受；要验证的是连接关闭之后再读的结果。
		if err := <-blocked; !errors.Is(err, context.Canceled) && !errors.Is(err, net.ErrClosed) {
			conn.CloseNow()
			t.Fatalf("阻塞中的读在自身取消后应得到取消类错误，实际: %v", err)
		}
		client := &scaleClient{complete: true}
		_, _, after := conn.Read(ctx)
		client.recordReadError(ctx, after)
		if client.err != nil {
			conn.CloseNow()
			t.Fatalf("自身关闭后的读错误被记成订阅失败: %v", client.err)
		}
		sawErrClosed = sawErrClosed || errors.Is(after, net.ErrClosed)
		conn.CloseNow()
	}
	if !sawErrClosed {
		t.Fatal("20 次里没有出现 net.ErrClosed，用例没有覆盖到要防的分支")
	}
}

// backlogStub 在窗口内正常发帧；结束抓取完成后背靠背补发一批帧，
// 让读者在处理帧的间隙里达到目标并被主控取消。
type backlogStub struct {
	mu     sync.Mutex
	hits   int
	sent   int
	ended  chan struct{}
	target int
	burst  int
}

func (s *backlogStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/readyz":
		w.WriteHeader(http.StatusOK)
	case strings.HasSuffix(r.URL.Path, "/status"):
		writeStubJSON(w, map[string]any{"last_event_seq": "1", "logical_tick": "1"})
	case r.URL.Path == "/metrics":
		s.mu.Lock()
		s.hits++
		if s.hits == 2 {
			close(s.ended)
		}
		s.mu.Unlock()
		text := histogramText()
		if s.hits == 1 {
			text = strings.ReplaceAll(text, " 10\n", " 0\n")
		}
		fmt.Fprint(w, text)
		fmt.Fprintf(w, "market_event_last_committed %d\nmarket_event_last_dispatched %d\n", s.target, s.target)
		for _, name := range scaleTables {
			fmt.Fprintf(w, "market_db_table_bytes{table=%q} 1\n", name)
		}
	case r.URL.Path == "/v1/stream":
		s.stream(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (s *backlogStub) stream(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer conn.CloseNow()
	send := func(raw string, ctx context.Context) bool {
		if conn.Write(ctx, websocket.MessageText, []byte(raw)) != nil {
			return false
		}
		s.mu.Lock()
		s.sent++
		s.mu.Unlock()
		return true
	}
	if !send(`{"type":"subscribed","market_id":"stub","replay_until_seq":"1"}`, r.Context()) {
		return
	}
	// 事件帧带一段解析慢的填充（转义字符串），总体积低于库默认的 32 KB 单帧上限。
	pad := `,"pad":"` + strings.Repeat(`\u00e9`, 5300) + `"`
	frame := func(seq int64, ctx context.Context) bool {
		raw := `{"type":"trade","event_seq":"` + strconv.FormatInt(seq, 10) + `","generated_at":"` + time.Now().UTC().Format("2006-01-02T15:04:05.000Z07:00") + `"` + pad + `}`
		return send(raw, ctx)
	}
	burstCtx, cancelBurst := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancelBurst()
	ticker := time.NewTicker(2 * time.Millisecond)
	defer ticker.Stop()
	for seq := int64(2); ; seq++ {
		select {
		case <-s.ended:
			// 结束抓取已完成，目标已固定；从这里起背靠背补发，不再等节拍。
			for q := seq; q <= seq+int64(s.burst); q++ {
				if !frame(q, burstCtx) {
					return
				}
			}
			<-r.Context().Done()
			return
		case <-ticker.C:
		}
		if !frame(seq, r.Context()) {
			return
		}
	}
}

// 追平阶段背靠背补发时，读者在两帧之间被主控取消，必须按自身完成处理，不能判成订阅失败。
// 这是补充用例：未修复的代码每次只有很小的概率误判，确定性的保障在前两条用例。
func TestScaleWindowBacklogOwnCancelIsNotFailure(t *testing.T) {
	for i := 1; i <= 8; i++ {
		stub := &backlogStub{ended: make(chan struct{}), target: 100, burst: 80}
		srv := httptest.NewServer(stub)
		var out strings.Builder
		code := verifyScaleRun(srv.URL, "stub", &out, scaleOptions{window: 100 * time.Millisecond, catch: 2 * time.Second, clients: 1})
		srv.Close()
		stub.mu.Lock()
		sent := stub.sent
		stub.mu.Unlock()
		if sent < stub.target {
			t.Fatalf("第 %d 次：桩只发出 %d 帧，没有进入背靠背补发", i, sent)
		}
		if code != 0 {
			t.Fatalf("第 %d 次：追平阶段的自身取消被判成失败（退出码 %d）：%s", i, code, out.String())
		}
	}
}

// closeAfterTargetStub 把帧发到目标序号后由对端关闭连接；
// 结束抓取等客户端回完关闭帧才返回，所以主控固定目标时读者已经记下了对端关闭。
type closeAfterTargetStub struct {
	mu      sync.Mutex
	hits    int
	target  int
	closed  chan struct{}
	started chan struct{}
}

func (s *closeAfterTargetStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/readyz":
		w.WriteHeader(http.StatusOK)
	case strings.HasSuffix(r.URL.Path, "/status"):
		writeStubJSON(w, map[string]any{"last_event_seq": "1", "logical_tick": "1"})
	case r.URL.Path == "/metrics":
		s.mu.Lock()
		s.hits++
		hit := s.hits
		if hit == 1 {
			close(s.started)
		}
		s.mu.Unlock()
		if hit == 2 {
			<-s.closed
		}
		text := histogramText()
		if hit == 1 {
			text = strings.ReplaceAll(text, " 10\n", " 0\n")
		}
		fmt.Fprint(w, text)
		fmt.Fprintf(w, "market_event_last_committed %d\nmarket_event_last_dispatched %d\n", s.target, s.target)
		for _, name := range scaleTables {
			fmt.Fprintf(w, "market_db_table_bytes{table=%q} 1\n", name)
		}
	case r.URL.Path == "/v1/stream":
		s.stream(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (s *closeAfterTargetStub) stream(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	write := func(body any) bool {
		raw, _ := json.Marshal(body)
		ctx, cancel := context.WithTimeout(r.Context(), time.Second)
		defer cancel()
		return conn.Write(ctx, websocket.MessageText, raw) == nil
	}
	if !write(map[string]any{"type": "subscribed", "market_id": "stub", "replay_until_seq": "1"}) {
		conn.CloseNow()
		return
	}
	ticker := time.NewTicker(2 * time.Millisecond)
	defer ticker.Stop()
	<-s.started // 等窗口开始（起点抓取）再发帧，保证帧落在正式窗口内。
	for seq := int64(2); seq <= int64(s.target); seq++ {
		if !write(map[string]any{"type": "trade", "event_seq": strconv.FormatInt(seq, 10), "generated_at": time.Now().UTC().Format("2006-01-02T15:04:05.000Z07:00")}) {
			return
		}
		<-ticker.C
	}
	// 已发到目标即由对端关闭连接：发关闭帧并等客户端回关闭帧，客户端的读者在这一步读到关闭错误。
	// 等到确认之后才放行结束抓取，保证主控固定目标时读者已经记下对端关闭。
	_ = conn.Close(websocket.StatusNormalClosure, "stub")
	close(s.closed)
}

// 客户端已经读到目标序号之后对端关闭连接，属于远端关闭，必须仍然判失败。
func TestScaleWindowPeerCloseAfterTargetStillFails(t *testing.T) {
	for i := 1; i <= 5; i++ {
		stub := &closeAfterTargetStub{target: 40, closed: make(chan struct{}), started: make(chan struct{})}
		srv := httptest.NewServer(stub)
		var out strings.Builder
		code := verifyScaleRun(srv.URL, "stub", &out, scaleOptions{window: 100 * time.Millisecond, catch: time.Second, clients: 1})
		srv.Close()
		// 同时要求输出里有「订阅失败」，避免因为别的原因退出非零而假通过。
		if code == 0 || !strings.Contains(out.String(), "订阅 1 失败") {
			t.Fatalf("第 %d 次：达到目标后的对端关闭被吞掉（退出码 %d）：%s", i, code, out.String())
		}
	}
}
