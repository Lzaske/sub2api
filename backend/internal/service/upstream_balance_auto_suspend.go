package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"time"
)

// 余额为 0 / 为负 自动停调。
//
// 硬性口径（任何一条都不许放宽）：
//   - 只有探测本身成功、且读到了明确的剩余金额、且该金额 <= 阈值时才停调；
//     401 / 403 / 网络错误 / unsupported / unknown / 读不到金额一律不动。
//   - unlimited 永远不停调。
//   - 按账号判，不按站点判。
//   - 停调必须走 AccountRepository.SetSchedulable（它会写 scheduler_outbox），
//     绝不直写 accounts 表。
//   - 只恢复自己停的：只有 upstream_monitor_state.auto_suspended_reason =
//     'balance_zero' 的账号才会被自动恢复，恢复后标记立即清掉。
//   - 任何不确定宁可不动（fail-safe = 不停调）。
//
// 标记写在 upstream_monitor_state 的三个纯加法列上（迁移 310）：
// auto_suspended_reason / auto_suspended_at / auto_suspended_balance。
// 没有可用的标记存储时本功能整体不动作：停调了却记不下标记，就永远没法安全恢复，
// 这种情况下宁可不停。

// upstreamBalanceAutoSuspendStore 读写停调标记。实现见
// upstreamBalanceAutoSuspendSQLStore；测试里可以替换成内存实现。
type upstreamBalanceAutoSuspendStore interface {
	// UpstreamBalanceAutoSuspendMarker 返回该账号当前带的停调标记。reason 为空
	// 表示没有标记。
	UpstreamBalanceAutoSuspendMarker(ctx context.Context, accountID int64) (reason string, at *time.Time, balance *float64, err error)
	// MarkUpstreamBalanceAutoSuspended 写入标记。必须是幂等的。
	MarkUpstreamBalanceAutoSuspended(ctx context.Context, accountID int64, reason string, at time.Time, balance float64) error
	// ClearUpstreamBalanceAutoSuspended 只清除本功能自己写下的标记（reason 必须
	// 匹配），因此绝不会抹掉未来其它来源写下的标记。
	ClearUpstreamBalanceAutoSuspended(ctx context.Context, accountID int64, reason string) error
}

// upstreamBalanceAutoSuspendSQLStore 是标记的 Postgres 实现。
type upstreamBalanceAutoSuspendSQLStore struct{ db *sql.DB }

func (s upstreamBalanceAutoSuspendSQLStore) UpstreamBalanceAutoSuspendMarker(
	ctx context.Context, accountID int64,
) (string, *time.Time, *float64, error) {
	var reason sql.NullString
	var at sql.NullTime
	var balance sql.NullFloat64
	err := s.db.QueryRowContext(ctx, `
SELECT auto_suspended_reason, auto_suspended_at, auto_suspended_balance::float8
FROM upstream_monitor_state
WHERE account_id = $1`, accountID).Scan(&reason, &at, &balance)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil, nil, nil
	}
	if err != nil {
		return "", nil, nil, err
	}
	var atPtr *time.Time
	if at.Valid {
		value := at.Time.UTC()
		atPtr = &value
	}
	var balancePtr *float64
	if balance.Valid {
		value := balance.Float64
		balancePtr = &value
	}
	return reason.String, atPtr, balancePtr, nil
}

func (s upstreamBalanceAutoSuspendSQLStore) MarkUpstreamBalanceAutoSuspended(
	ctx context.Context, accountID int64, reason string, at time.Time, balance float64,
) error {
	// 该账号可能还没有采样行（采样器还没跑过），因此用 UPSERT 而不是 UPDATE。
	// 采样器的 UPSERT 不碰这三列，两边互不覆盖。
	_, err := s.db.ExecContext(ctx, `
INSERT INTO upstream_monitor_state(account_id, auto_suspended_reason, auto_suspended_at, auto_suspended_balance, updated_at)
VALUES ($1, $2, $3, $4, NOW())
ON CONFLICT (account_id) DO UPDATE SET
  auto_suspended_reason = EXCLUDED.auto_suspended_reason,
  auto_suspended_at = EXCLUDED.auto_suspended_at,
  auto_suspended_balance = EXCLUDED.auto_suspended_balance,
  updated_at = NOW()`, accountID, reason, at.UTC(), balance)
	return err
}

func (s upstreamBalanceAutoSuspendSQLStore) ClearUpstreamBalanceAutoSuspended(
	ctx context.Context, accountID int64, reason string,
) error {
	_, err := s.db.ExecContext(ctx, `
UPDATE upstream_monitor_state
SET auto_suspended_reason = NULL, auto_suspended_at = NULL, auto_suspended_balance = NULL, updated_at = NOW()
WHERE account_id = $1 AND auto_suspended_reason = $2`, accountID, reason)
	return err
}

// upstreamBalanceAutoSuspendStoreFor 返回可用的标记存储；没有时返回 nil，调用方
// 据此整体不动作。
func (s *UpstreamBillingProbeService) upstreamBalanceAutoSuspendStoreFor() upstreamBalanceAutoSuspendStore {
	if s == nil {
		return nil
	}
	if s.autoSuspendStore != nil {
		return s.autoSuspendStore
	}
	if s.db == nil {
		return nil
	}
	return upstreamBalanceAutoSuspendSQLStore{db: s.db}
}

// upstreamBalanceAutoSuspendDecision 是一次探测后对「停调 / 恢复 / 不动」的判定，
// 纯函数便于单测。
type upstreamBalanceAutoSuspendDecision int

const (
	// upstreamBalanceAutoSuspendNoop 不动：读不到可信金额、探测没成功、开关关闭、
	// unlimited 等。
	upstreamBalanceAutoSuspendNoop upstreamBalanceAutoSuspendDecision = iota
	// upstreamBalanceAutoSuspendStop 余额 <= 阈值，应当停调。
	upstreamBalanceAutoSuspendStop
	// upstreamBalanceAutoSuspendResume 余额回到阈值之上，且本功能停过它，应当恢复。
	upstreamBalanceAutoSuspendResume
	// upstreamBalanceAutoSuspendDropMarker 账号已被别人重新启用：只清标记，不再碰
	// schedulable，避免覆盖管理员的手工决定。
	upstreamBalanceAutoSuspendDropMarker
)

// upstreamBalanceAutoSuspendDecide 只根据「这一轮读到了什么」和「账号/标记现在
// 是什么样」给出判定，不做任何副作用。
//
// balance 必须是这一轮刚写下的余额快照；previousBalance 不参与判定——恢复与否
// 只看本轮读到的金额，不看历史值。
func upstreamBalanceAutoSuspendDecide(
	settings *UpstreamBillingProbeSettings,
	balance *UpstreamBalanceSnapshot,
	account *Account,
	markerReason string,
) (upstreamBalanceAutoSuspendDecision, float64) {
	if !upstreamBalanceStopOnZeroEnabled(settings) {
		return upstreamBalanceAutoSuspendNoop, 0
	}
	if balance == nil || account == nil {
		return upstreamBalanceAutoSuspendNoop, 0
	}
	// 只有「探测成功」的状态才允许动账号。failed / unsupported / unknown /
	// disabled 一律不动：读不到余额时停调等于凭猜测封号。
	switch balance.Status {
	case UpstreamBillingProbeStatusOK,
		UpstreamBillingProbeStatusUnlimited,
		UpstreamBillingProbeStatusExhausted:
	default:
		return upstreamBalanceAutoSuspendNoop, 0
	}
	// unlimited 永远不停调，哪怕它同时带了一个 <= 0 的钱包数字：上游明确说这把
	// Key 不限额，账户是否还有钱是另一件事，猜错会把能用的账号停掉。
	if upstreamBalanceDataIsUnlimited(balance.Data) {
		return upstreamBalanceAutoSuspendNoop, 0
	}
	remaining, ok := upstreamBalanceExplicitRemaining(balance.Data)
	if !ok {
		return upstreamBalanceAutoSuspendNoop, 0
	}
	if math.IsNaN(remaining) || math.IsInf(remaining, 0) {
		return upstreamBalanceAutoSuspendNoop, 0
	}
	threshold := upstreamBalanceStopBelowUSD(settings)
	if remaining <= threshold {
		return upstreamBalanceAutoSuspendStop, remaining
	}
	// 余额回正：只有带本功能标记的账号才恢复。
	if markerReason != upstreamBalanceAutoSuspendReason {
		return upstreamBalanceAutoSuspendNoop, remaining
	}
	if account.Schedulable {
		// 标记还在但账号已经是可调度的：管理员手工重新启用过。只清标记，绝不
		// 再把它停回去，也绝不「恢复」一次本来就没停的账号。
		return upstreamBalanceAutoSuspendDropMarker, remaining
	}
	return upstreamBalanceAutoSuspendResume, remaining
}

// applyUpstreamBalanceAutoSuspend 在余额快照落库之后执行一次停调/恢复判定。
// 任何一步失败都只记日志，不影响探测结果本身。
func (s *UpstreamBillingProbeService) applyUpstreamBalanceAutoSuspend(
	ctx context.Context,
	accountID int64,
	balance *UpstreamBalanceSnapshot,
	now time.Time,
) {
	store := s.upstreamBalanceAutoSuspendStoreFor()
	if store == nil || s == nil || s.accountRepo == nil {
		return
	}
	settings, err := s.getSettings(ctx)
	if err != nil {
		slog.Warn("upstream_balance_auto_suspend_settings_unavailable",
			"source", "upstream_billing_probe", "account_id", accountID, "err", err)
		return
	}
	if !upstreamBalanceStopOnZeroEnabled(settings) {
		// 开关关闭：一条 SQL 都不发，行为与升级前逐字一致。
		return
	}
	markerReason, _, _, err := store.UpstreamBalanceAutoSuspendMarker(ctx, accountID)
	if err != nil {
		slog.Warn("upstream_balance_auto_suspend_marker_read_failed",
			"source", "upstream_billing_probe", "account_id", accountID, "err", err)
		return
	}
	// 重新读一次账号：探测开始时读到的 Schedulable 可能已经过时，而停调/恢复
	// 都要以「此刻」的状态为准。
	account, err := s.accountRepo.GetByID(ctx, accountID)
	if err != nil {
		slog.Warn("upstream_balance_auto_suspend_account_read_failed",
			"source", "upstream_billing_probe", "account_id", accountID, "err", err)
		return
	}
	decision, remaining := upstreamBalanceAutoSuspendDecide(settings, balance, account, markerReason)
	switch decision {
	case upstreamBalanceAutoSuspendStop:
		s.stopAccountForZeroBalance(ctx, store, account, remaining, now)
	case upstreamBalanceAutoSuspendResume:
		s.resumeAccountSuspendedForZeroBalance(ctx, store, account, remaining, now)
	case upstreamBalanceAutoSuspendDropMarker:
		if err := store.ClearUpstreamBalanceAutoSuspended(ctx, accountID, upstreamBalanceAutoSuspendReason); err != nil {
			slog.Warn("upstream_balance_auto_suspend_marker_clear_failed",
				"source", "upstream_billing_probe", "account_id", accountID, "err", err)
		}
	}
}

// stopAccountForZeroBalance 停调一个余额 <= 阈值的账号。
//
// 顺序是「先写标记、再停调」：反过来一旦停调成功而标记写失败，这个账号就再也
// 不会被自动恢复，只能靠人工发现。标记先落地则最坏情况是「有标记但没停成」，
// 下面会立刻把标记清掉。
//
// 已经不可调度的账号绝不写标记：那是别人（管理员手工、过期、冷却）停的，本功能
// 一旦记下标记，余额回正时就会把别人的决定覆盖掉。
func (s *UpstreamBillingProbeService) stopAccountForZeroBalance(
	ctx context.Context,
	store upstreamBalanceAutoSuspendStore,
	account *Account,
	remaining float64,
	now time.Time,
) {
	if !account.Schedulable {
		return
	}
	if err := store.MarkUpstreamBalanceAutoSuspended(ctx, account.ID, upstreamBalanceAutoSuspendReason, now, remaining); err != nil {
		slog.Warn("upstream_balance_auto_suspend_marker_write_failed",
			"source", "upstream_billing_probe", "account_id", account.ID, "err", err)
		return
	}
	if err := s.accountRepo.SetSchedulable(ctx, account.ID, false); err != nil {
		// 停调失败：立刻把刚写的标记撤掉，否则账号还在调度里却带着「已停调」标记。
		if clearErr := store.ClearUpstreamBalanceAutoSuspended(ctx, account.ID, upstreamBalanceAutoSuspendReason); clearErr != nil {
			slog.Warn("upstream_balance_auto_suspend_marker_clear_failed",
				"source", "upstream_billing_probe", "account_id", account.ID, "err", clearErr)
		}
		slog.Warn("upstream_balance_auto_suspend_stop_failed",
			"source", "upstream_billing_probe", "account_id", account.ID, "err", err)
		return
	}
	slog.Info("upstream_balance_auto_suspend_applied",
		"source", "upstream_billing_probe",
		"account_id", account.ID,
		"balance", remaining,
		"reason", upstreamBalanceAutoSuspendReason,
		"observed_at", now.UTC(),
	)
}

// resumeAccountSuspendedForZeroBalance 恢复一个被本功能停掉的账号。
//
// 只在标记匹配时调用（判定已经保证）。账号不是 active 时不恢复：那是管理员停用
// 的账号，把它重新置为可调度会覆盖这个决定。
func (s *UpstreamBillingProbeService) resumeAccountSuspendedForZeroBalance(
	ctx context.Context,
	store upstreamBalanceAutoSuspendStore,
	account *Account,
	remaining float64,
	now time.Time,
) {
	if !account.IsActive() {
		return
	}
	if err := s.accountRepo.SetSchedulable(ctx, account.ID, true); err != nil {
		// 恢复失败：保留标记，下一轮再试。
		slog.Warn("upstream_balance_auto_suspend_resume_failed",
			"source", "upstream_billing_probe", "account_id", account.ID, "err", err)
		return
	}
	if err := store.ClearUpstreamBalanceAutoSuspended(ctx, account.ID, upstreamBalanceAutoSuspendReason); err != nil {
		slog.Warn("upstream_balance_auto_suspend_marker_clear_failed",
			"source", "upstream_billing_probe", "account_id", account.ID, "err", err)
		return
	}
	slog.Info("upstream_balance_auto_suspend_resumed",
		"source", "upstream_billing_probe",
		"account_id", account.ID,
		"balance", remaining,
		"reason", upstreamBalanceAutoSuspendReason,
		"observed_at", now.UTC(),
	)
}

// upstreamBalanceExhaustedNote 是余额耗尽时写进余额快照 last_error 的稳定文本。
// 它同时带上当时读到的金额，页面不点开详情也能看出「为什么被停调」。
func upstreamBalanceExhaustedNote(remaining float64) string {
	return fmt.Sprintf("balance exhausted: remaining %s USD; scheduling auto-suspended", formatUpstreamBalanceAmount(remaining))
}

// upstreamBalanceSuspectedSentinelNote 是只读到 1e8 哨兵、其它信号一个都读不到
// 时的提示。它必须明确「需要人工确认」：哨兵不是余额，猜错就会停掉还有钱的账号。
func upstreamBalanceSuspectedSentinelNote() string {
	return "suspected new-api hard_limit sentinel (1e8) is not a balance; no other signal readable; manual confirmation required"
}

// formatUpstreamBalanceAmount 把金额格式化成稳定文本（保留符号，负数带 -）。
func formatUpstreamBalanceAmount(value float64) string {
	return fmt.Sprintf("%+.8f", value)
}
