package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"voyage-feed/dataset"
	"voyage-feed/engine"
)

type PublishConfig struct {
	MarketID            string
	Dataset             []byte
	Seed                uint64
	TradeProbabilityBps int
	MaxMoveBps          int
	CapBudgetCents      int64
	ClockOrigin         time.Time        // 零值表示未显式指定：已有市场复用，新市场锁内采样。
	clockNow            func() time.Time // 测试注入，生产默认time.Now；仅创建新默认市场调用。
}

type PublishResult struct {
	Created bool
}

// ErrUnsupportedModel 表示库里保存的模型版本本程序不认识。它是永久错误：
// 调用方不应重试，只能换新的市场 ID。
var ErrUnsupportedModel = errors.New("市场模型版本不受支持")

// PermanentError 标记重试也不会成功的错误：配置或数据问题，调用方应直接退出。
// Publish 自己判定的问题一律经 Permanent 包装，调用方不必再靠文案猜。
type PermanentError struct {
	Err error
}

func (e *PermanentError) Error() string { return e.Err.Error() }

func (e *PermanentError) Unwrap() error { return e.Err }

// Permanent 把 err 包装成永久错误；err 为空时返回空。
func Permanent(err error) error {
	if err == nil {
		return nil
	}
	return &PermanentError{Err: err}
}

// IsPermanent 判断 err（或其包装链上的错误）是否为永久错误。
func IsPermanent(err error) bool {
	var target *PermanentError
	return errors.As(err, &target)
}

// Rejected 判断 err 是否为数据库的明确拒绝：完整性约束违反（SQLSTATE 类 23）、
// 认证失败（类 28）、库不存在（3D000）、权限不足（42501）。不改配置或数据，
// 重试多少次结果都一样，调用方不应重试。连不上、正在关闭、拿不到锁之类不在此列。
func Rejected(err error) bool {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return false
	}
	return strings.HasPrefix(pgErr.Code, "23") || strings.HasPrefix(pgErr.Code, "28") ||
		pgErr.Code == "3D000" || pgErr.Code == "42501"
}

// rejected 写发布数据时数据库的明确拒绝是永久错误：问题在发布文件或库本身。
func rejected(err error) error {
	if Rejected(err) {
		return Permanent(err)
	}
	return err
}

func Publish(ctx context.Context, conn *pgx.Conn, cfg PublishConfig) (PublishResult, error) {
	var release dataset.Release
	if err := json.Unmarshal(cfg.Dataset, &release); err != nil {
		return PublishResult{}, Permanent(fmt.Errorf("发布文件无法解析：%w", err))
	}
	if release.SchemaVersion != 1 {
		return PublishResult{}, Permanent(fmt.Errorf("不支持的发布版本"))
	}
	if len(release.Instruments) == 0 {
		return PublishResult{}, Permanent(fmt.Errorf("发布文件没有标的"))
	}
	sum := sha256.Sum256(cfg.Dataset)
	fingerprint := hex.EncodeToString(sum[:])
	inputs := make([]engine.InstrumentInput, len(release.Instruments))
	for i, item := range release.Instruments {
		inputs[i] = engine.InstrumentInput{
			InstrumentID: item.InstrumentID,
			Role:         item.Role,
			ChapterCount: item.ChapterCount,
			Rank:         item.PopularityRank,
		}
	}
	inits, err := engine.Initialize(cfg.Seed, cfg.CapBudgetCents, inputs)
	if err != nil {
		return PublishResult{}, Permanent(err)
	}
	initByID := map[string]engine.InstrumentInit{}
	for _, item := range inits {
		initByID[item.InstrumentID] = item
	}

	tx, err := conn.Begin(ctx)
	if err != nil {
		return PublishResult{}, err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(8787, 1)"); err != nil {
		return PublishResult{}, err
	}
	var existing struct {
		found       bool
		fingerprint string
		seed        string
		model       string
		prob        int
		move        int
		budget      int64
		origin      time.Time
	}
	err = tx.QueryRow(ctx, `
		SELECT dataset_sha256, seed::text, model_version, trade_probability_bps, max_move_bps, cap_budget_cents, clock_origin
		FROM market_instances WHERE market_id = $1`, cfg.MarketID).Scan(
		&existing.fingerprint, &existing.seed, &existing.model, &existing.prob, &existing.move, &existing.budget, &existing.origin,
	)
	if err == nil {
		existing.found = true
	} else if err != pgx.ErrNoRows {
		return PublishResult{}, err
	}
	origin := cfg.ClockOrigin.UTC().Truncate(time.Second)
	if cfg.ClockOrigin.IsZero() {
		if existing.found {
			origin = existing.origin.UTC().Truncate(time.Second)
		} else {
			now := cfg.clockNow
			if now == nil {
				now = time.Now
			}
			origin = now().UTC().Truncate(time.Second)
		}
	}
	if existing.found {
		if !engine.IsSupportedModel(existing.model) {
			return PublishResult{}, Permanent(fmt.Errorf("%w：%s，请创建新的市场 ID", ErrUnsupportedModel, existing.model))
		}
		if !sameConfig(existing.fingerprint, existing.seed, existing.prob, existing.move, existing.budget, existing.origin, fingerprint, cfg, origin) {
			return PublishResult{}, Permanent(fmt.Errorf("市场配置与已保存值不一致，请创建新的市场 ID"))
		}
		if err := tx.Commit(ctx); err != nil {
			return PublishResult{}, err
		}
		return PublishResult{Created: false}, nil
	}
	marketDate := engine.MarketDate(origin)
	if _, err := tx.Exec(ctx, `
		INSERT INTO market_instances (
			market_id, dataset_sha256, dataset_id, model_version, seed,
			trade_probability_bps, max_move_bps, cap_budget_cents, clock_origin,
			logical_tick, last_event_seq, market_date
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,0,0,$10)`,
		cfg.MarketID, fingerprint, release.DatasetID, engine.ModelVersion, strconv.FormatUint(cfg.Seed, 10),
		cfg.TradeProbabilityBps, cfg.MaxMoveBps, cfg.CapBudgetCents, origin, marketDate,
	); err != nil {
		return PublishResult{}, rejected(err)
	}
	for _, item := range release.Instruments {
		init, ok := initByID[item.InstrumentID]
		if !ok {
			return PublishResult{}, fmt.Errorf("缺少初始化结果 %s", item.InstrumentID)
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO instruments (
				market_id, instrument_id, symbol, name, sector, role, chapter_count, popularity_rank,
				initial_price_cents, target_cap_cents, shares_total, shares_float
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`,
			cfg.MarketID, item.InstrumentID, item.Symbol, item.Name, item.Sector, item.Role,
			item.ChapterCount, item.PopularityRank, init.InitialPriceCents, init.TargetCapCents, init.SharesTotal, init.SharesFloat,
		); err != nil {
			return PublishResult{}, rejected(err)
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO instrument_states (
				market_id, instrument_id, prev_close_cents, day_volume, day_turnover_cents
			) VALUES ($1,$2,$3,0,0)`,
			cfg.MarketID, item.InstrumentID, init.InitialPriceCents,
		); err != nil {
			return PublishResult{}, rejected(err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return PublishResult{}, err
	}
	return PublishResult{Created: true}, nil
}

func sameConfig(fingerprint, seed string, prob, move int, budget int64, origin time.Time, wantFingerprint string, cfg PublishConfig, wantOrigin time.Time) bool {
	seedText := stringsTrimNumeric(seed)
	return fingerprint == wantFingerprint &&
		seedText == strconv.FormatUint(cfg.Seed, 10) &&
		prob == cfg.TradeProbabilityBps &&
		move == cfg.MaxMoveBps &&
		budget == cfg.CapBudgetCents &&
		origin.UTC().Truncate(time.Second).Equal(wantOrigin)
}

func stringsTrimNumeric(seed string) string {
	for len(seed) > 1 && seed[0] == '0' {
		seed = seed[1:]
	}
	if i := indexByte(seed, '.'); i >= 0 {
		seed = seed[:i]
	}
	if seed == "" {
		return "0"
	}
	return seed
}

func indexByte(s string, c byte) int {
	for i := 0; i < len(s); i++ {
		if s[i] == c {
			return i
		}
	}
	return -1
}
