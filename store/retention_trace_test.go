package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type traceMemory struct {
	mu sync.Mutex
	bytes.Buffer
	writeErr, syncErr, closeErr error
	blocked                     <-chan struct{}
}

func (m *traceMemory) Write(b []byte) (int, error) {
	if m.blocked != nil {
		<-m.blocked
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.writeErr != nil {
		return 0, m.writeErr
	}
	return m.Buffer.Write(b)
}
func (m *traceMemory) Sync() error  { return m.syncErr }
func (m *traceMemory) Close() error { return m.closeErr }
func (m *traceMemory) events(t *testing.T) []RetentionTraceEvent {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	dec := json.NewDecoder(bytes.NewReader(m.Buffer.Bytes()))
	var out []RetentionTraceEvent
	for {
		var e RetentionTraceEvent
		err := dec.Decode(&e)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, e)
	}
	return out
}

type traceTx struct {
	pgx.Tx
	phaseErr             string
	rollbackErr          error
	calls                []string
	cutoffs              []time.Time
	n                    int64
	offset               time.Duration
	lockHeld, rolledBack bool
}
type traceBegin struct {
	tx  *traceTx
	err error
}

func (b traceBegin) Begin(context.Context) (pgx.Tx, error) {
	b.tx.calls = append(b.tx.calls, "begin")
	return b.tx, b.err
}

type traceRow struct {
	tx    *traceTx
	phase string
}

var traceInjected = errors.New("injected database error")

func (r traceRow) Scan(dest ...any) error {
	t := r.tx
	if t.phaseErr == r.phase {
		return traceInjected
	}
	if r.phase == "lock" {
		t.offset += 100 * time.Millisecond
		t.lockHeld = true
		*dest[0].(*time.Time) = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
		*dest[1].(*int64) = 86401
		*dest[2].(*int64) = 6000
	} else {
		t.offset += 2 * time.Millisecond
		v := int64(5001)
		*dest[0].(**int64) = &v
	}
	return nil
}
func (t *traceTx) QueryRow(_ context.Context, q string, _ ...any) pgx.Row {
	phase := "min"
	if strings.Contains(q, "FOR UPDATE") {
		phase = "lock"
	}
	t.calls = append(t.calls, phase)
	return traceRow{t, phase}
}
func (t *traceTx) Exec(_ context.Context, q string, args ...any) (pgconn.CommandTag, error) {
	phase := "update"
	if strings.Contains(q, "DELETE FROM") {
		phase = "delete"
		t.cutoffs = append(t.cutoffs, args[1].(time.Time))
	}
	t.calls = append(t.calls, phase)
	if t.phaseErr == phase {
		return pgconn.CommandTag{}, traceInjected
	}
	t.offset += 2 * time.Millisecond
	if phase == "delete" {
		return pgconn.NewCommandTag("DELETE " + strconv.FormatInt(t.n, 10)), nil
	}
	return pgconn.NewCommandTag("UPDATE 1"), nil
}
func (t *traceTx) Commit(context.Context) error {
	t.calls = append(t.calls, "commit")
	t.offset += 2 * time.Millisecond
	if t.phaseErr == "commit" {
		return traceInjected
	}
	t.lockHeld = false
	return nil
}
func (t *traceTx) Rollback(context.Context) error {
	t.calls = append(t.calls, "rollback")
	t.rolledBack = true
	if t.rollbackErr == nil || errors.Is(t.rollbackErr, pgx.ErrTxClosed) {
		t.lockHeld = false
	}
	return t.rollbackErr
}

func TestRetentionTraceTransactionMatrix(t *testing.T) {
	for _, phase := range []string{"", "begin", "lock", "delete", "min", "update", "commit", "rollback"} {
		t.Run(phase, func(t *testing.T) {
			tx := &traceTx{n: 5000}
			begin := traceBegin{tx: tx}
			if phase == "begin" {
				begin.err = traceInjected
			} else if phase == "rollback" {
				tx.phaseErr = "delete"
				tx.rollbackErr = traceInjected
			} else {
				tx.phaseErr = phase
			}
			mem := &traceMemory{}
			tr := newRetentionTrace(mem, 256, "known")
			base := time.Now()
			tr.now = func() time.Time { return base.Add(tx.offset) }
			round := tr.newRound("test", 60)
			obs := round.next()
			n, err := deleteExpiredBatch(context.Background(), begin, "test", 1, obs)
			round.end("maintain", err)
			if phase == "" {
				if err != nil || n != 5000 {
					t.Fatalf("success %d %v", n, err)
				}
			} else if err != traceInjected || n != 0 {
				t.Fatalf("failure %d %v", n, err)
			}
			if err := tr.Seal(context.Background(), true); err != nil {
				t.Fatal(err)
			}
			es := mem.events(t)
			if len(es) != 5 {
				t.Fatalf("events %+v", es)
			}
			e := es[2]
			if e.Type != "batch" || e.Batch != 1 || e.Round != 1 {
				t.Fatalf("identity %+v", e)
			}
			if phase == "" {
				if !e.Valid || e.Deleted != 5000 || *e.LowerNS != int64(6*time.Millisecond) || *e.UpperNS != int64(108*time.Millisecond) {
					t.Fatalf("bounds %+v", e)
				}
				if !e.RollbackConfirmed || tx.lockHeld {
					t.Fatal("not released")
				}
			} else {
				if e.Valid || e.LowerNS != nil || e.UpperNS != nil || e.Deleted != 0 {
					t.Fatalf("false success %+v", e)
				}
				if phase == "commit" && e.Result != "commit_unknown" {
					t.Fatalf("commit %+v", e)
				}
				if phase == "rollback" && e.RollbackConfirmed {
					t.Fatal("false rollback confirmation")
				}
			}
			if phase != "begin" && !tx.rolledBack {
				t.Fatal("missing rollback attempt")
			}
		})
	}
}

func TestRetentionTraceDefaultSQLAndEmpty(t *testing.T) {
	for _, n := range []int64{0, 5000} {
		plain := &traceTx{n: n}
		if _, err := deleteExpiredBatch(context.Background(), traceBegin{tx: plain}, "test", 1, nil); err != nil {
			t.Fatal(err)
		}
		mem := &traceMemory{}
		tr := newRetentionTrace(mem, 256, "known")
		round := tr.newRound("test", 60)
		enabled := &traceTx{n: n, rollbackErr: pgx.ErrTxClosed}
		if _, err := deleteExpiredBatch(context.Background(), traceBegin{tx: enabled}, "test", 1, round.next()); err != nil {
			t.Fatal(err)
		}
		round.end("maintain", nil)
		if err := tr.Seal(context.Background(), true); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(plain.calls, enabled.calls) || !reflect.DeepEqual(plain.cutoffs, enabled.cutoffs) {
			t.Fatalf("behavior changed %v %v", plain.calls, enabled.calls)
		}
		e := mem.events(t)[2]
		if e.Empty != (n == 0) || e.Deleted != n || !e.Valid {
			t.Fatalf("empty batch %+v", e)
		}
	}
}

func TestRetentionTraceWriteFailures(t *testing.T) {
	for _, phase := range []string{"write", "sync", "close"} {
		t.Run(phase, func(t *testing.T) {
			m := &traceMemory{}
			switch phase {
			case "write":
				m.writeErr = traceInjected
			case "sync":
				m.syncErr = traceInjected
			case "close":
				m.closeErr = traceInjected
			}
			tr := newRetentionTrace(m, 256, "known")
			r := tr.newRound("test", 60)
			r.end("open", nil)
			if err := tr.Seal(context.Background(), true); err == nil {
				t.Fatal("false complete")
			}
		})
	}
}

func TestRetentionTraceQueueAndBoundedSeal(t *testing.T) {
	block := make(chan struct{})
	m := &traceMemory{blocked: block}
	tr := newRetentionTrace(m, 1, "known")
	// Enough output to exceed bufio capacity and block the writer.
	for i := 0; i < 300; i++ {
		tr.enqueue(RetentionTraceEvent{Type: strings.Repeat("x", 500)})
	}
	started := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := tr.Seal(ctx, true); err == nil {
		t.Fatal("blocked writer passed")
	}
	if time.Since(started) > time.Second {
		t.Fatal("unbounded seal")
	}
	tr.enqueue(RetentionTraceEvent{Type: "late"}) // channel must remain open.
	close(block)
	ctx2, cancel2 := context.WithTimeout(context.Background(), time.Second)
	defer cancel2()
	if err := tr.Seal(ctx2, true); err == nil {
		t.Fatal("lost events passed")
	}
}

func TestRetentionTraceSealRace(t *testing.T) {
	m := &traceMemory{}
	tr := newRetentionTrace(m, 256, "known")
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				tr.enqueue(RetentionTraceEvent{Type: "late"})
			}
		}()
	}
	if err := tr.Seal(context.Background(), false); err == nil {
		t.Fatal("running producers passed")
	}
	wg.Wait()
	if err := tr.Seal(context.Background(), true); err == nil {
		t.Fatal("invalidity cleared")
	}
}

func TestRetentionTraceFileRefusesOverwrite(t *testing.T) {
	if _, err := NewRetentionTrace("relative"); err == nil {
		t.Fatal("relative path accepted")
	}
	path := t.TempDir() + "/trace.jsonl"
	tr, err := NewRetentionTrace(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewRetentionTrace(path); err == nil {
		t.Fatal("overwrite accepted")
	}
	if err := tr.Seal(context.Background(), true); err != nil {
		t.Fatal(err)
	}
}
