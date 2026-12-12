package store

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// RetentionTrace 是实验量具，不参与数据库事务正确性或错误计数。
// 只在显式开启时构造；零值不可用。调用Seal前必须停止生产者。
type RetentionTrace struct {
	mu                                                               sync.Mutex
	queue                                                            chan RetentionTraceEvent
	sealed                                                           chan struct{}
	done                                                             chan struct{}
	runID                                                            string
	now                                                              func() time.Time
	closed, invalid                                                  bool
	failure                                                          error
	rounds, started, completed, produced, enqueued, emitted, dropped uint64
}

// RetentionTraceEvent v1的时间差单位为ns。持锁界只在明确成功提交时存在。
type RetentionTraceEvent struct {
	Type              string     `json:"type"`
	RunID             string     `json:"run_id"`
	Sequence          uint64     `json:"sequence,omitempty"`
	Round             uint64     `json:"round,omitempty"`
	Batch             uint64     `json:"batch,omitempty"`
	MarketID          string     `json:"market_id,omitempty"`
	TriggerTick       int64      `json:"trigger_tick,omitempty"`
	LockedTick        int64      `json:"locked_tick,omitempty"`
	Cutoff            *time.Time `json:"cutoff,omitempty"`
	At                time.Time  `json:"at"`
	Phase             string     `json:"phase,omitempty"`
	Result            string     `json:"result,omitempty"`
	RollbackConfirmed bool       `json:"rollback_confirmed,omitempty"`
	Deleted           int64      `json:"deleted"`
	Empty             bool       `json:"empty,omitempty"`
	LockRequestAt     *time.Time `json:"lock_request_at,omitempty"`
	LockReplyNS       *int64     `json:"lock_reply_ns,omitempty"`
	CommitCallNS      *int64     `json:"commit_call_ns,omitempty"`
	CommitReplyNS     *int64     `json:"commit_reply_ns,omitempty"`
	LowerNS           *int64     `json:"hold_lower_ns,omitempty"`
	UpperNS           *int64     `json:"hold_upper_ns,omitempty"`
	Valid             bool       `json:"valid"`
	Rounds            uint64     `json:"rounds,omitempty"`
	Started           uint64     `json:"started,omitempty"`
	Completed         uint64     `json:"completed,omitempty"`
	Produced          uint64     `json:"produced,omitempty"`
	Enqueued          uint64     `json:"enqueued,omitempty"`
	Emitted           uint64     `json:"emitted,omitempty"`
	Dropped           uint64     `json:"dropped,omitempty"`
}

type traceFile interface {
	io.Writer
	Sync() error
	Close() error
}

// NewRetentionTrace refuses existing paths, including symlinks. Parent dirs must exist.
func NewRetentionTrace(path string) (*RetentionTrace, error) {
	if !filepath.IsAbs(path) {
		return nil, fmt.Errorf("诊断路径必须是绝对路径")
	}
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return nil, fmt.Errorf("无法生成诊断ID")
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return nil, fmt.Errorf("无法新建诊断文件")
	}
	return newRetentionTrace(f, 256, hex.EncodeToString(id[:])), nil
}

func newRetentionTrace(f traceFile, capacity int, runID string) *RetentionTrace {
	t := &RetentionTrace{queue: make(chan RetentionTraceEvent, capacity), sealed: make(chan struct{}), done: make(chan struct{}), runID: runID, now: time.Now}
	go t.write(f)
	return t
}

// enqueue只在事务结束/回滚尝试后执行；不等待文件系统。
func (t *RetentionTrace) enqueue(e RetentionTraceEvent) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.produced++
	e.Sequence = t.produced
	e.RunID = t.runID
	if t.closed {
		t.dropped++
		t.invalid = true
		return
	}
	select {
	case t.queue <- e:
		t.enqueued++
	default:
		t.dropped++
		t.invalid = true
	}
}

func (t *RetentionTrace) fail(err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.invalid = true
	if t.failure == nil {
		t.failure = err
	}
}

func (t *RetentionTrace) write(f traceFile) {
	defer close(t.done)
	defer func() {
		if err := f.Close(); err != nil {
			t.fail(err)
		}
	}()
	w := bufio.NewWriter(f)
	enc := json.NewEncoder(w)
	write := func(e RetentionTraceEvent) bool {
		if err := enc.Encode(e); err != nil {
			t.fail(err)
			return false
		}
		return true
	}
	if !write(RetentionTraceEvent{Type: "header", RunID: t.runID, At: time.Now().UTC(), Result: "retention-trace-v1"}) {
		return
	}
	emit := func(e RetentionTraceEvent) bool {
		if !write(e) {
			return false
		}
		t.mu.Lock()
		t.emitted++
		t.mu.Unlock()
		return true
	}
	for {
		select {
		case e := <-t.queue:
			if !emit(e) {
				return
			}
		case <-t.sealed:
			for {
				select {
				case e := <-t.queue:
					if !emit(e) {
						return
					}
				default:
					goto drained
				}
			}
		}
	}
drained:
	t.mu.Lock()
	footer := RetentionTraceEvent{Type: "footer", RunID: t.runID, At: time.Now().UTC(), Valid: !t.invalid && t.started == t.completed && t.produced == t.enqueued && t.enqueued == t.emitted, Rounds: t.rounds, Started: t.started, Completed: t.completed, Produced: t.produced, Enqueued: t.enqueued, Emitted: t.emitted, Dropped: t.dropped}
	if !footer.Valid {
		t.invalid = true
	}
	t.mu.Unlock()
	if !write(footer) {
		return
	}
	if err := w.Flush(); err != nil {
		t.fail(err)
		return
	}
	if err := f.Sync(); err != nil {
		t.fail(err)
	}
}

// Seal不扩展调用方停机预算。返回nil才确认flush/sync/close和完整性通过。
// producersStopped=false永久使测量无效；队列不关闭，晚到生产者只使测量无效。
func (t *RetentionTrace) Seal(ctx context.Context, producersStopped bool) error {
	t.mu.Lock()
	if !producersStopped {
		t.invalid = true
	}
	if !t.closed {
		t.closed = true
		close(t.sealed)
	}
	t.mu.Unlock()
	select {
	case <-t.done:
		t.mu.Lock()
		defer t.mu.Unlock()
		if t.failure != nil {
			return fmt.Errorf("诊断写入未完成: %w", t.failure)
		}
		if t.invalid {
			return errors.New("诊断数据不完整")
		}
		return nil
	case <-ctx.Done():
		t.fail(ctx.Err())
		return ctx.Err()
	}
}

type retentionRound struct {
	trace  *RetentionTrace
	id     uint64
	market string
	tick   int64
	batch  uint64
}

func (t *RetentionTrace) newRound(market string, tick int64) *retentionRound {
	t.mu.Lock()
	t.rounds++
	id := t.rounds
	t.mu.Unlock()
	r := &retentionRound{trace: t, id: id, market: market, tick: tick}
	t.enqueue(r.event("round_start"))
	return r
}
func (r *retentionRound) event(kind string) RetentionTraceEvent {
	return RetentionTraceEvent{Type: kind, Round: r.id, MarketID: r.market, TriggerTick: r.tick, At: r.trace.now().UTC()}
}
func (r *retentionRound) end(phase string, err error) {
	e := r.event("round_end")
	e.Phase = phase
	e.Result = "success"
	if err != nil {
		e.Result = "error"
	}
	r.trace.enqueue(e)
}

type retentionBatch struct {
	round      *retentionRound
	event      RetentionTraceEvent
	s, b, c, d time.Time
}

func (r *retentionRound) next() *retentionBatch {
	r.batch++
	r.trace.mu.Lock()
	r.trace.started++
	r.trace.mu.Unlock()
	e := r.event("batch")
	e.Batch = r.batch
	e.Phase = "begin"
	e.Result = "error"
	return &retentionBatch{round: r, event: e}
}
func (b *retentionBatch) finish() {
	e := b.event
	if !b.s.IsZero() {
		at := b.s.UTC()
		e.LockRequestAt = &at
	}
	if !b.b.IsZero() {
		ns := b.b.Sub(b.s).Nanoseconds()
		e.LockReplyNS = &ns
	}
	if !b.c.IsZero() {
		ns := b.c.Sub(b.s).Nanoseconds()
		e.CommitCallNS = &ns
	}
	if !b.d.IsZero() {
		ns := b.d.Sub(b.s).Nanoseconds()
		e.CommitReplyNS = &ns
	}
	if e.Result == "committed" && e.RollbackConfirmed && !b.s.IsZero() && !b.b.Before(b.s) && !b.c.Before(b.b) && !b.d.Before(b.c) {
		lower, upper := b.c.Sub(b.b).Nanoseconds(), b.d.Sub(b.s).Nanoseconds()
		e.LowerNS = &lower
		e.UpperNS = &upper
		e.Valid = true
	} else if e.Result == "committed" {
		b.round.trace.fail(errors.New("诊断时序无效"))
	}
	b.round.trace.mu.Lock()
	b.round.trace.completed++
	b.round.trace.mu.Unlock()
	b.round.trace.enqueue(e)
}

// RunID用于外部Seal成功回执关联，不包含连接信息。
func (t *RetentionTrace) RunID() string { return t.runID }
