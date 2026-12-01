package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math/big"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
	"voyage-feed/store"

	"github.com/jackc/pgx/v5/pgxpool"

	"voyage-feed/stream"
)

var histBounds = []float64{0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2}

type Server struct {
	MarketID        string
	Interval        time.Duration
	Pool            *pgxpool.Pool
	Hub             *stream.Hub
	Log             *slog.Logger
	mu              sync.Mutex
	lockHeld        bool
	shutting        bool
	wsPingInterval  time.Duration
	wsPongTimeout   time.Duration
	wsNext          uint64
	wsCancels       map[uint64]context.CancelFunc
	lastCommit      time.Time
	lastSeq         int64
	lastTick        int64
	dbErrors        uint64
	disconnect      uint64
	buckets         [8]uint64
	inf             uint64
	sum             float64
	count           uint64
	tables          tableByteCache
	maintainSuccess atomic.Int64
	// pingDB 探测数据库是否可用，默认用连接池；测试可以替换。
	pingDB func(context.Context) error
}

func (s *Server) probeDB(ctx context.Context) error {
	if s.pingDB != nil {
		return s.pingDB(ctx)
	}
	if s.Pool == nil {
		return errors.New("没有配置数据库连接池")
	}
	return s.Pool.Ping(ctx)
}

func (s *Server) Locked() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lockHeld
}

func (s *Server) SetLocked(held bool) {
	s.mu.Lock()
	s.lockHeld = held
	s.mu.Unlock()
}

func (s *Server) SetShuttingDown(down bool) {
	s.mu.Lock()
	s.shutting = down
	if down {
		for _, cancel := range s.wsCancels {
			cancel()
		}
	}
	s.mu.Unlock()
}

// registerStream 与停机标志共锁，包含尚在准备回放的请求。
func (s *Server) registerStream(parent context.Context) (context.Context, func(), bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.shutting {
		return nil, nil, false
	}
	ctx, cancel := context.WithCancel(parent)
	if s.wsCancels == nil {
		s.wsCancels = make(map[uint64]context.CancelFunc)
	}
	s.wsNext++
	id := s.wsNext
	s.wsCancels[id] = cancel
	return ctx, func() { cancel(); s.mu.Lock(); delete(s.wsCancels, id); s.mu.Unlock() }, true
}

func (s *Server) ShuttingDown() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.shutting
}

func (s *Server) Observe(seq, tick int64, elapsed time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastSeq = seq
	s.lastTick = tick
	s.lastCommit = time.Now()
	s.count++
	s.sum += elapsed.Seconds()
	seconds := elapsed.Seconds()
	placed := false
	for i, bound := range histBounds {
		if seconds <= bound {
			s.buckets[i]++
			placed = true
			break
		}
	}
	if !placed {
		s.inf++
	}
}

func (s *Server) NoteDBError() {
	s.mu.Lock()
	s.dbErrors++
	s.mu.Unlock()
}

func (s *Server) NoteDisconnect() {
	s.mu.Lock()
	s.disconnect++
	s.mu.Unlock()
}

func (s *Server) ready() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.lockHeld || s.lastCommit.IsZero() {
		return false
	}
	window := 5 * time.Second
	if three := 3 * s.Interval; three > window {
		window = three
	}
	return time.Since(s.lastCommit) <= window
}

func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeError(w, http.StatusMethodNotAllowed, "method", "只接受 GET", nil)
			return
		}
		switch r.URL.Path {
		case "/healthz":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok\n"))
			return
		case "/readyz":
			s.readyz(w, r)
			return
		case "/metrics":
			s.metrics(w, r)
			return
		case "/v1/stream":
			s.stream(w, r)
			return
		}
		const prefix = "/v1/markets/"
		if len(r.URL.Path) <= len(prefix) || r.URL.Path[:len(prefix)] != prefix {
			writeError(w, http.StatusNotFound, "not_found", "路径不存在", nil)
			return
		}
		rest := r.URL.Path[len(prefix):]
		market, action, ok := splitMarket(rest)
		if !ok || market != s.MarketID {
			writeError(w, http.StatusNotFound, "not_found", "市场不存在", nil)
			return
		}
		switch action {
		case "status":
			s.status(w, r)
		case "instruments":
			s.instruments(w, r)
		case "snapshot":
			s.snapshot(w, r)
		case "events":
			s.events(w, r)
		case "bars":
			s.bars(w, r)
		case "sectors":
			s.sectors(w, r)
		default:
			writeError(w, http.StatusNotFound, "not_found", "路径不存在", nil)
		}
	})
}

func splitMarket(rest string) (string, string, bool) {
	for i := 0; i < len(rest); i++ {
		if rest[i] == '/' {
			if i == 0 || i == len(rest)-1 {
				return "", "", false
			}
			return rest[:i], rest[i+1:], true
		}
	}
	return "", "", false
}

func (s *Server) readyz(w http.ResponseWriter, r *http.Request) {
	// 先看内存里的就绪状态：数据库停顿时 Ping 会挂住，生成器已失去写锁时
	// 探测要能直接答 503，不去碰连接池。
	if !s.ready() {
		http.Error(w, "unavailable\n", http.StatusServiceUnavailable)
		return
	}
	if err := s.probeDB(r.Context()); err != nil {
		s.noteDB(r, err)
		http.Error(w, "unavailable\n", http.StatusServiceUnavailable)
		return
	}
	// Ping 可能耗时：期间失去写锁或停止推进的话，仍应答 503。
	if !s.ready() {
		http.Error(w, "unavailable\n", http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok\n"))
}

// NoteMaintainSuccess 记录最近一次保留期清理成功完成的墙钟秒。
func (s *Server) NoteMaintainSuccess() {
	s.maintainSuccess.Store(time.Now().Unix())
}

// noteDB 记录一次数据库错误。请求上下文已结束（客户端取消或断开）时，
// 错误来自取消而非数据库，不计错误、不打错误日志；错误为空时同样跳过。
func (s *Server) noteDB(r *http.Request, err error) {
	if err == nil || r.Context().Err() != nil {
		return
	}
	s.NoteDBError()
	if s.Log != nil {
		s.Log.Error("数据库不可用", "err", store.RedactSecrets(err.Error()))
	}
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func writeError(w http.ResponseWriter, status int, code, message string, details map[string]string) {
	body := map[string]any{"code": code, "message": message}
	if details != nil {
		body["details"] = details
	}
	writeJSON(w, status, map[string]any{"error": body})
}

func num(v int64) string { return strconv.FormatInt(v, 10) }

func ratio(current, base *big.Int) json.Number {
	if base.Sign() == 0 {
		return json.Number("0")
	}
	rat := new(big.Rat).SetFrac(current, base)
	rat.Sub(rat, big.NewRat(1, 1))
	return json.Number(rat.FloatString(8))
}

func product(a, b int64) string {
	return new(big.Int).Mul(big.NewInt(a), big.NewInt(b)).String()
}
