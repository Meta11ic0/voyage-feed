package httpapi

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"voyage-feed/stream"
)

// S4.6-B：客户端已取消的请求不计数据库错误、不落错误日志；客户端在线时
// 记一次错误，日志带详情且连接串里的口令已脱敏。
func TestFailDBClientGoneAndRedaction(t *testing.T) {
	var logs bytes.Buffer
	s := &Server{Log: slog.New(slog.NewTextHandler(&logs, nil))}
	dsnErr := errors.New(`failed to connect to "postgres://voyage:s3cret-pass@db:5432/voyage": dial error`)

	gone, cancel := context.WithCancel(context.Background())
	cancel()
	rec := httptest.NewRecorder()
	s.failDB(rec, httptest.NewRequest(http.MethodGet, "/x", nil).WithContext(gone), context.Canceled)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("客户端已取消时应答 %d", rec.Code)
	}
	s.mu.Lock()
	count := s.dbErrors
	s.mu.Unlock()
	if count != 0 || logs.Len() != 0 {
		t.Fatalf("客户端取消被记为数据库错误：计数 %d 日志 %q", count, logs.String())
	}

	rec = httptest.NewRecorder()
	s.failDB(rec, httptest.NewRequest(http.MethodGet, "/x", nil), dsnErr)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "数据库不可用") {
		t.Fatalf("在线请求应答 %d %s", rec.Code, rec.Body.String())
	}
	s.mu.Lock()
	count = s.dbErrors
	s.mu.Unlock()
	text := logs.String()
	if count != 1 {
		t.Fatalf("数据库错误计数 %d，期望 1", count)
	}
	if !strings.Contains(text, "数据库不可用") || !strings.Contains(text, "dial error") {
		t.Fatalf("日志缺少错误详情：%s", text)
	}
	if strings.Contains(text, "s3cret-pass") || !strings.Contains(text, "redacted@") {
		t.Fatalf("日志口令未脱敏：%s", text)
	}
	if strings.Contains(rec.Body.String(), "s3cret-pass") || strings.Contains(rec.Body.String(), "dial error") {
		t.Fatalf("应答不得回显内部错误：%s", rec.Body.String())
	}
}

// S4.6 第二轮修订：错误为空时 failDB 照常回 503，但不计数、不落错误日志。
func TestFailDBNilError(t *testing.T) {
	var logs bytes.Buffer
	s := &Server{Log: slog.New(slog.NewTextHandler(&logs, nil))}
	rec := httptest.NewRecorder()
	s.failDB(rec, httptest.NewRequest(http.MethodGet, "/x", nil), nil)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "数据库不可用") {
		t.Fatalf("空错误应答 %d %s", rec.Code, rec.Body.String())
	}
	s.mu.Lock()
	count := s.dbErrors
	s.mu.Unlock()
	if count != 0 || logs.Len() != 0 {
		t.Fatalf("空错误被记为数据库错误：计数 %d 日志 %q", count, logs.String())
	}
}

// S4.6 第二轮修订：就绪探测先看内存状态。未就绪时直接回 503，不碰连接池，
// 连接池为 nil 也不会 panic，也不记数据库错误。正文沿用 http.Error 的输出，
// 末尾是两个换行。
func TestReadyzUnreadySkipsPool(t *testing.T) {
	api := &Server{}
	rec := httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusServiceUnavailable || rec.Body.String() != "unavailable\n\n" {
		t.Fatalf("未就绪应答 %d %q", rec.Code, rec.Body.String())
	}
	api.mu.Lock()
	count := api.dbErrors
	api.mu.Unlock()
	if count != 0 {
		t.Fatalf("未就绪不应记数据库错误，计数 %d", count)
	}
}

// S4.6 第二轮修订：/v1/stream 用 websocket.Accept 的默认同源策略。跨域、同主机
// 不同端口和 Origin: null 在握手阶段被拒（403）并归还名额；同源和不带 Origin
// （本地程序）握手成功。不连数据库：水位和补发用固定返回值顶替，只断言握手
// 结果，不断言之后的流——没有数据库时它会以关闭码收场，不影响 101。连接在
// 断言后由客户端关闭，服务端要到下一次写入失败才归还名额。
func TestStreamOriginPolicy(t *testing.T) {
	hub := stream.NewHub()
	hub.PrepareSnapshot = func(context.Context, int64, int) (int64, int64, []stream.Message, error) {
		return 10, 1, nil, nil
	}
	api := &Server{MarketID: "m", Interval: time.Second, Hub: hub}
	srv := httptest.NewServer(api.Handler())
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	target := "ws://" + host + "/v1/stream?market_id=m&after_seq=5"
	// origin 为空时不带 Origin 头，同本地程序的连接方式。
	dial := func(origin string) (*http.Response, *websocket.Conn, error) {
		header := http.Header{}
		if origin != "" {
			header.Set("Origin", origin)
		}
		conn, resp, err := websocket.Dial(context.Background(), target, &websocket.DialOptions{HTTPHeader: header})
		return resp, conn, err
	}

	for _, item := range []struct {
		name   string
		origin string
	}{
		{"跨域 Origin", "http://evil.example"},
		{"同主机不同端口", "http://" + host + "1"},
		{"Origin 为 null", "null"},
	} {
		t.Run(item.name, func(t *testing.T) {
			resp, conn, err := dial(item.origin)
			if conn != nil {
				conn.CloseNow()
			}
			got := 0
			if resp != nil {
				got = resp.StatusCode
			}
			if got != http.StatusForbidden {
				t.Fatalf("期望 403，得到 %d err=%v", got, err)
			}
			// 403 写回之后服务端才归还名额，等到归零为止。
			for deadline := time.Now().Add(2 * time.Second); hub.Clients() != 0 && time.Now().Before(deadline); {
				time.Sleep(5 * time.Millisecond)
			}
			if hub.Clients() != 0 {
				t.Fatalf("被拒后名额没有归还，在线 %d", hub.Clients())
			}
		})
	}

	for _, item := range []struct {
		name   string
		origin string
	}{
		{"同源", "http://" + host},
		{"不带 Origin", ""},
	} {
		t.Run(item.name, func(t *testing.T) {
			resp, conn, err := dial(item.origin)
			if err != nil {
				t.Fatalf("应能握手：%v", err)
			}
			if resp.StatusCode != http.StatusSwitchingProtocols {
				conn.CloseNow()
				t.Fatalf("期望 101，得到 %d", resp.StatusCode)
			}
			conn.CloseNow()
		})
	}
}

// S4.6 第三批：就绪探测在 Ping 之后再判一次就绪状态——Ping 期间失去写锁的话
// 仍应答 503；状态没变才回 200。Ping 用替身，不连数据库。
func TestReadyzRechecksAfterProbe(t *testing.T) {
	var probes atomic.Int32
	api := &Server{Interval: time.Second}
	api.pingDB = func(context.Context) error {
		// 第一次 Ping 期间生成器失去写锁。
		if probes.Add(1) == 1 {
			api.SetLocked(false)
		}
		return nil
	}
	get := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		api.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
		return rec
	}
	api.SetLocked(true)
	api.Observe(1, 1, 0)
	if rec := get(); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("Ping 期间失去写锁应答 503，得到 %d %q", rec.Code, rec.Body.String())
	}
	api.SetLocked(true)
	api.Observe(2, 2, 0)
	if rec := get(); rec.Code != http.StatusOK || rec.Body.String() != "ok\n" {
		t.Fatalf("状态未变应答 200，得到 %d %q", rec.Code, rec.Body.String())
	}
}
