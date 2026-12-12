package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

func DeleteExpiredBatch(ctx context.Context, conn *pgx.Conn, marketID string, retentionDays int) (int64, error) {
	return deleteExpiredBatch(ctx, conn, marketID, retentionDays, nil)
}

type retentionBeginner interface {
	Begin(context.Context) (pgx.Tx, error)
}

func deleteExpiredBatch(ctx context.Context, conn retentionBeginner, marketID string, retentionDays int, observation *retentionBatch) (int64, error) {
	if observation != nil {
		defer observation.finish()
	}
	tx, err := conn.Begin(ctx)
	if err != nil {
		return 0, err
	}
	if observation == nil {
		defer tx.Rollback(ctx)
	} else {
		defer func() {
			err := tx.Rollback(ctx)
			observation.event.RollbackConfirmed = err == nil || (observation.event.Result == "committed" && errors.Is(err, pgx.ErrTxClosed))
		}()
		observation.event.Phase = "lock"
		observation.s = observation.round.trace.now()
	}
	var origin time.Time
	var tick, lastSeq int64
	if err := tx.QueryRow(ctx, `
		SELECT clock_origin, logical_tick, last_event_seq
		FROM market_instances WHERE market_id = $1 FOR UPDATE`, marketID).Scan(&origin, &tick, &lastSeq); err != nil {
		return 0, err
	}
	if observation != nil {
		observation.b = observation.round.trace.now()
		observation.event.LockedTick = tick
		observation.event.Phase = "delete"
	}
	cutoff := origin.UTC().Add(time.Duration(tick)*time.Second - time.Duration(retentionDays)*24*time.Hour)
	if observation != nil {
		observation.event.Cutoff = &cutoff
	}
	tag, err := tx.Exec(ctx, `
		DELETE FROM market_events
		WHERE market_id = $1 AND event_seq IN (
			SELECT event_seq FROM market_events
			WHERE market_id = $1
			  AND event_time < $2
			  AND event_seq < COALESCE((
			      SELECT min(event_seq) FROM market_events
			      WHERE market_id = $1 AND event_time >= $2
			  ), 9223372036854775807)
			ORDER BY event_seq
			LIMIT 5000
		)`, marketID, cutoff)
	if err != nil {
		return 0, err
	}
	if observation != nil {
		observation.event.Phase = "min"
	}
	var remain *int64
	if err := tx.QueryRow(ctx, `SELECT min(event_seq) FROM market_events WHERE market_id = $1`, marketID).Scan(&remain); err != nil {
		return 0, err
	}
	watermark := lastSeq + 1
	if remain != nil {
		watermark = *remain
	}
	if observation != nil {
		observation.event.Phase = "update"
	}
	if _, err := tx.Exec(ctx, `UPDATE market_instances SET first_retained_seq = $2 WHERE market_id = $1`, marketID, watermark); err != nil {
		return 0, err
	}
	if observation != nil {
		observation.event.Phase = "commit"
		observation.c = observation.round.trace.now()
	}
	if err := tx.Commit(ctx); err != nil {
		if observation != nil {
			observation.event.Result = "commit_unknown"
		}
		return 0, err
	}
	if observation != nil {
		observation.d = observation.round.trace.now()
		observation.event.Result = "committed"
		observation.event.Deleted = tag.RowsAffected()
		observation.event.Empty = tag.RowsAffected() == 0
	}
	return tag.RowsAffected(), nil
}

// Maintain 逐批清理过期逐笔直到没有过期数据，每一批各自受 batchTimeout 约束：
// 某一批挂起不会把整次维护钉死，多批积压也不会按总时长被截断。
func Maintain(ctx context.Context, conn *pgx.Conn, marketID string, retentionDays int, batchTimeout time.Duration) error {
	return maintain(ctx, conn, marketID, retentionDays, batchTimeout, nil)
}

func maintain(ctx context.Context, conn retentionBeginner, marketID string, retentionDays int, batchTimeout time.Duration, round *retentionRound) error {
	for {
		var observation *retentionBatch
		if round != nil {
			observation = round.next()
		}
		batchCtx, cancel := context.WithTimeout(ctx, batchTimeout)
		n, err := deleteExpiredBatch(batchCtx, conn, marketID, retentionDays, observation)
		cancel()
		if err != nil {
			return err
		}
		if n == 0 {
			return nil
		}
	}
}
