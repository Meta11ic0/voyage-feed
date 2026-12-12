//go:build integration

package store

import (
	"context"
	"reflect"
	"testing"
	"time"
)

// Same market/fixture is restored before each run; the diagnostic must not change data.
func TestRetentionTraceSameData(t *testing.T) {
	ctx := context.Background()
	conn := openTestDB(t, ctx)
	defer conn.Close(ctx)
	const market = "one-piece-trace"
	origin := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	var original []int64
	for _, enabled := range []bool{false, true} {
		resetMarket(t, ctx, conn, market, 7, 200, origin)
		_, err := conn.Exec(ctx, `INSERT INTO market_events
   (market_id,event_seq,logical_tick,event_time,generated_at,market_date,type)
   SELECT $1,seq,seq,CASE WHEN seq<=5001 THEN $2::timestamptz ELSE $3::timestamptz END,
   $3::timestamptz,'2026-12-01','session' FROM generate_series(1,5002) seq`, market, origin.Add(-48*time.Hour), origin)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = conn.Exec(ctx, `UPDATE market_instances SET logical_tick=10,last_event_seq=5002 WHERE market_id=$1`, market); err != nil {
			t.Fatal(err)
		}
		var trace *RetentionTrace
		var round *retentionRound
		var mem *traceMemory
		if enabled {
			mem = &traceMemory{}
			trace = newRetentionTrace(mem, 256, "integration")
			round = trace.newRound(market, 60)
		}
		if err = maintain(ctx, conn, market, 1, DefaultMaintainTimeout, round); err != nil {
			t.Fatal(err)
		}
		if enabled {
			round.end("maintain", nil)
			if err = trace.Seal(ctx, true); err != nil {
				t.Fatal(err)
			}
			events := mem.events(t)
			var deleted []int64
			for _, e := range events {
				if e.Type == "batch" {
					deleted = append(deleted, e.Deleted)
					if !e.Valid {
						t.Fatalf("invalid actual bounds %+v", e)
					}
				}
			}
			if !reflect.DeepEqual(deleted, []int64{5000, 1, 0}) {
				t.Fatalf("batch sequence %v", deleted)
			}
		}
		got := make([]int64, 5)
		if err = conn.QueryRow(ctx, `SELECT logical_tick,last_event_seq,first_retained_seq,
   (SELECT count(*) FROM market_events WHERE market_id=$1),
   (SELECT count(*) FROM bars_1m WHERE market_id=$1)
   FROM market_instances WHERE market_id=$1`, market).Scan(&got[0], &got[1], &got[2], &got[3], &got[4]); err != nil {
			t.Fatal(err)
		}
		if !enabled {
			original = got
		} else if !reflect.DeepEqual(got, original) {
			t.Fatalf("trace changed data %v != %v", got, original)
		}
		if !reflect.DeepEqual(got, []int64{10, 5002, 5002, 1, 0}) {
			t.Fatalf("unexpected watermark %v", got)
		}
	}
}
