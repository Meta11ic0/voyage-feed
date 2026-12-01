package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/coder/websocket"

	"voyage-feed/stream"
)

const (
	wsWriteTimeout        = 3 * time.Second
	wsDefaultPingInterval = 15 * time.Second
	wsDefaultPongTimeout  = 5 * time.Second
)

// 测试可缩短心跳周期；运行中配置保持只读。
func (s *Server) pingTiming() (time.Duration, time.Duration) {
	interval, timeout := s.wsPingInterval, s.wsPongTimeout
	if interval <= 0 {
		interval = wsDefaultPingInterval
	}
	if timeout <= 0 {
		timeout = wsDefaultPongTimeout
	}
	return interval, timeout
}

func (s *Server) stream(w http.ResponseWriter, r *http.Request) {
	ctx, release, ok := s.registerStream(r.Context())
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "shutting_down", "服务正在停止", nil)
		return
	}
	defer release()
	r = r.WithContext(ctx)
	query := r.URL.Query()
	if query.Get("market_id") != s.MarketID {
		writeError(w, http.StatusNotFound, "not_found", "市场不存在", nil)
		return
	}
	after, err := strconv.ParseInt(query.Get("after_seq"), 10, 64)
	if query.Get("after_seq") == "" || err != nil {
		writeError(w, http.StatusBadRequest, "bad_cursor", "after_seq 无效", nil)
		return
	}
	prep := s.Hub.Prepare(r.Context(), after)
	if prep.Status != 0 {
		s.writeStreamStatus(w, r, prep)
		return
	}
	sub, high, replay := prep.Sub, prep.High, prep.Replay
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		s.Hub.Release(sub)
		return
	}
	defer conn.CloseNow()
	defer s.Hub.Release(sub)
	// 取消时立即强关，覆盖阻塞写、空闲连接与关闭握手。
	go func() { <-ctx.Done(); _ = conn.CloseNow() }()
	go func() { defer release(); s.readOnly(ctx, conn) }()
	var slowOnce sync.Once
	closeSlow := func() {
		slowOnce.Do(func() {
			timer := time.AfterFunc(100*time.Millisecond, release)
			defer timer.Stop()
			_ = conn.Close(websocket.StatusTryAgainLater, "队列已满")
			release()
		})
	}
	go func() {
		select {
		case <-ctx.Done():
		case <-sub.Slow():
			closeSlow()
		}
	}()
	write := func(body []byte) error {
		writeCtx, cancel := context.WithTimeout(ctx, wsWriteTimeout)
		defer cancel()
		return conn.Write(writeCtx, websocket.MessageText, body)
	}
	subscribed, _ := json.Marshal(map[string]any{
		"type": "subscribed", "market_id": s.MarketID, "replay_until_seq": strconv.FormatInt(high, 10),
	})
	if !s.writeFrame(write, conn, sub, subscribed) {
		return
	}
	for _, item := range replay {
		if !s.writeFrame(write, conn, sub, item.Body) {
			return
		}
	}
	go func() { defer release(); s.ping(ctx, conn) }()
	heart := time.NewTicker(5 * time.Second)
	defer heart.Stop()
	for {
		select {
		case <-sub.Slow():
			closeSlow()
			return
		default:
		}
		select {
		case <-ctx.Done():
			_ = conn.CloseNow()
			return
		case <-sub.Slow():
			closeSlow()
			return
		case <-heart.C:
			if !s.writeFrame(write, conn, sub, s.heartbeat()) {
				return
			}
		case msg := <-sub.Chan():
			if msg.Seq <= high {
				continue
			}
			if !s.writeFrame(write, conn, sub, msg.Body) {
				return
			}
		}
	}
}

func (s *Server) writeFrame(write func([]byte) error, conn *websocket.Conn, sub *stream.Sub, body []byte) bool {
	if err := write(body); err != nil {
		return false
	}
	return true
}

func (s *Server) writeStreamStatus(w http.ResponseWriter, r *http.Request, prep stream.PrepareResult) {
	switch {
	case errors.Is(prep.Err, stream.ErrOverCapacity):
		writeError(w, http.StatusServiceUnavailable, "over_capacity", "订阅已满", nil)
	case prep.Status == http.StatusGone:
		writeError(w, http.StatusGone, "cursor_expired", "游标早于可查询范围", map[string]string{"first_retained_seq": num(prep.Retained)})
	case prep.Status == http.StatusConflict:
		writeError(w, http.StatusConflict, "replay_too_large", "续订缺口超过 1024，请先查询历史", nil)
	case prep.Status == http.StatusBadRequest:
		writeError(w, http.StatusBadRequest, "bad_cursor", "after_seq 晚于已提交序号", nil)
	default:
		s.failDB(w, r, prep.Err)
	}
}

func (s *Server) heartbeat() []byte {
	s.mu.Lock()
	seq := s.lastSeq
	tick := s.lastTick
	s.mu.Unlock()
	body, _ := json.Marshal(map[string]any{
		"type": "heartbeat", "last_event_seq": num(seq), "logical_tick": num(tick),
		"server_time": time.Now().UTC().Format(time.RFC3339),
	})
	return body
}

func (s *Server) readOnly(ctx context.Context, conn *websocket.Conn) {
	for {
		_, _, err := conn.Read(ctx)
		if err != nil {
			return
		}
		_ = conn.Close(websocket.StatusPolicyViolation, "只读连接")
		return
	}
}

func (s *Server) ping(ctx context.Context, conn *websocket.Conn) {
	interval, timeout := s.pingTiming()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			pctx, cancel := context.WithTimeout(ctx, timeout)
			err := conn.Ping(pctx)
			cancel()
			if err != nil {
				return
			}
		}
	}
}
